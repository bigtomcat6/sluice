package app

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"sluice/internal/catalog"
	"sluice/internal/config"
	"sluice/internal/configured"
	"sluice/internal/control"
	"sluice/internal/coreruntime"
	"sluice/internal/credentials"
	"sluice/internal/failurediag"
	"sluice/internal/gateway"
	"sluice/internal/imagecapability"
	"sluice/internal/lifecycle"
	"sluice/internal/managedselection"
	"sluice/internal/mistralkey"
	"sluice/internal/modelcatalog"
	"sluice/internal/opendesign"
	"sluice/internal/platform"
	"sluice/internal/processrss"
	"sluice/internal/protocol"
	"sluice/internal/quota"
	"sluice/internal/reasoningcarry"
	"sluice/internal/requestbudget"
	"sluice/internal/session"
	"sluice/internal/store"
	"sluice/internal/strictselection"
)

// Fixed serve-time bounds. None of these is configuration.
const (
	shutdownGrace           = 30 * time.Second
	retentionInterval       = time.Hour
	serverReadHeaderTimeout = 10 * time.Second
	serverReadTimeout       = 30 * time.Second
	serverIdleTimeout       = 120 * time.Second
)

// The exact data-plane routes.
const dataHealthzPath = "/healthz"

// snapshotProducer is the lifecycle surface serve needs from the snapshot
// producer: the control read boundary plus an explicit stop/join. The
// production *SnapshotProducer implements it; tests may inject a deterministic
// producer.
type snapshotProducer interface {
	control.SnapshotSource
	Start(context.Context)
	Stop()
	Wait(context.Context) error
}

// serveRuntime composes and owns one foreground router lifecycle. The grace,
// listener and clock seams are narrow test hooks; production fixes them to the
// constants above. newRoutingDispatcher/newRoutingProducer are nil in production and let
// lifecycle tests build offline components over this runtime's own store and
// queue.
// TestMain disables the implicit transport; focused tests inject a fake.
var disableStartupImageRefreshForTest bool

// disableStartupCatalogRefreshForTest is set by the in-package test environment
// so the suite never performs the public models.dev download. Integration
// harnesses use the existing isolated ROUTER_TEST_INSTANCE mode instead. The
// downloader itself is covered directly in internal/modelcatalog.
var disableStartupCatalogRefreshForTest bool

type serveRuntime struct {
	privacyAncestor       func(string) (*os.Root, error)
	newPrivacyRuntime     func(context.Context, string) (*privacyRuntime, error)
	privacyControlBound   func(http.Handler)          // test observation, before first listen
	privacyControlObserve func(string, *http.Request) // test-only operation boundary
	loaded                config.Loaded
	newRoutingDispatcher  func(config.Loaded, *store.Store, *store.CompletionQueue, []byte, *session.Runtime) (*Dispatcher, error)
	newRoutingProducer    func(config.Loaded, string, *store.Store, *Dispatcher, *store.CompletionQueue, *session.Runtime) (snapshotProducer, error)
	// openStore, when non-nil, replaces store.Open for lifecycle tests that need
	// to exercise the store-open boundary (including a known migration failure)
	// without a real database. Production leaves it nil and uses store.Open.
	openStore func(string) (*store.Store, error)
	// cleanupRouterKeyStage and readRouterSnapshot, when non-nil, replace the
	// encrypted-key staging cleanup and the path-based router reader. Production
	// leaves them nil; tests use them to exercise the pre-store key-state
	// boundary without constructing an encrypted document.
	cleanupRouterKeyStage func(string) error
	readRouterSnapshot    func(string) (credentials.RouterDocument, string, error)
	// readAccounts and loadCatalog, when non-nil, replace the strict accounts
	// reader and the catalog loader for lifecycle tests. Production leaves them
	// nil.
	readAccounts func(string) (credentials.AccountFile, error)
	loadCatalog  func() ([]catalog.Template, error)
	// imageTransport is the narrowed refresh transport seam for lifecycle
	// tests; production leaves it nil and uses the bounded outbound transport.
	imageTransport http.RoundTripper
	// catalogTransport is the narrow catalog-metadata seam for lifecycle tests;
	// production leaves it nil and uses the bounded outbound transport.
	catalogTransport http.RoundTripper
	// catalogAutoRefresh opts a test fixture into the startup models.dev check.
	// runServeRouting sets it for production; direct test fixtures default off
	// so the suite stays offline.
	catalogAutoRefresh bool
	configPath         string
	stateDir           string
	stdout             io.Writer
	stderr             io.Writer
	grace              time.Duration
	listen             func(network, addr string) (net.Listener, error)
	now                func() time.Time
	retention          func(context.Context, *store.Store, func() time.Time, chan<- struct{})
	awaitActivation    lifecycle.OperationID
	// memoryWatch, when set by a test, replaces the production memory watcher
	// so shutdown ordering can be observed deterministically. Production leaves
	// it nil and builds the real watcher below.
	memoryWatch memoryWatcher
	// receiptWriter is the narrow publication seam for deterministic ordering
	// tests. Production leaves it nil and uses writeMaintenanceReceipt.
	receiptWriter func(string, lifecycle.ExitReceipt) error
	// afterIdleStop is a deterministic interleaving seam between the Gate's
	// committed idle decision and drain publication. Production leaves it nil.
	afterIdleStop func()
	// afterDrainDecision runs after the Gate has selected the winning drain
	// mode and before any publication effect. Production leaves it nil.
	afterDrainDecision func()
}

// runServe validates the loaded configuration and runs the core lifecycle.
func (e cliEnv) runServe(args []string) int {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fs.SetOutput(e.stderr)
	awaitText := fs.String("await-activation", "", "bind a candidate to its activation operation")
	if err := fs.Parse(args); err != nil {
		return ExitInput
	}
	if fs.NArg() != 0 {
		fmt.Fprintln(e.stderr, "usage: sluice serve [--await-activation OPERATION_ID]")
		return ExitInput
	}
	var await lifecycle.OperationID
	awaitSpecified := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "await-activation" {
			awaitSpecified = true
		}
	})
	if awaitSpecified {
		operation, err := lifecycle.ParseOperationID(*awaitText)
		if err != nil {
			return e.fail(ExitInput, "await-activation requires a 32-character lowercase hexadecimal operation ID")
		}
		await = operation
	}
	if code := e.prepareRootCreation(); code != ExitSuccess {
		return code
	}
	configPath, stateDir, err := e.paths()
	if err != nil {
		return e.fail(ExitInput, "could not resolve the config path")
	}
	if err := coreruntime.ValidateFixtureCorePaths(configPath, stateDir); err != nil {
		return e.fail(ExitInput, "fixture Core paths are not isolated")
	}
	if err := coreruntime.AdmitFixtureEntry(Version, Commit, false); err != nil {
		return e.failTyped(ExitUnavailable, "fixture Core entry is not admitted", err)
	}
	cfg, err := loadRoutingConfig(configPath)
	if err != nil {
		return e.failConfig(err)
	}
	return e.runServeRouting(cfg, configPath, stateDir, await)
}

func (e cliEnv) runServeRouting(cfg config.Loaded, configPath, stateDir string, await lifecycle.OperationID) int {
	if !canonicalDataAddr(cfg.Server.DataAddr) || !canonicalDataAddr(cfg.Server.ControlAddr) {
		return e.fail(ExitInput, "both listeners must be IPv4 127.0.0.1 with a valid port")
	}
	now := time.Now
	if clock := testClock(stateDir); clock != nil {
		now = clock
	}
	r := &serveRuntime{
		privacyAncestor:    e.deps.privacyAncestor,
		loaded:             cfg,
		configPath:         configPath,
		stateDir:           stateDir,
		stdout:             e.stdout,
		stderr:             e.stderr,
		grace:              shutdownGrace,
		listen:             net.Listen,
		now:                now,
		awaitActivation:    await,
		catalogAutoRefresh: true,
	}
	return r.run(e.ctx)
}

// testClock is a test-only scheduling seam. It is available only in the
// already-isolated ROUTER_TEST_INSTANCE mode and only from a file inside that
// test's state directory. Production and ordinary test runs never read it.
func testClock(stateDir string) func() time.Time {
	if os.Getenv("ROUTER_TEST_INSTANCE") != "1" {
		return nil
	}
	path := os.Getenv("ROUTER_TEST_CLOCK_FILE")
	if path == "" {
		return nil
	}
	absPath, err := filepath.Abs(path)
	if err != nil {
		return nil
	}
	absState, err := filepath.Abs(stateDir)
	if err != nil {
		return nil
	}
	rel, err := filepath.Rel(absState, absPath)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return nil
	}
	read := func() (time.Time, bool) {
		raw, err := os.ReadFile(absPath)
		if err != nil {
			return time.Time{}, false
		}
		at, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(string(raw)))
		if err != nil {
			return time.Time{}, false
		}
		return at, true
	}
	at, ok := read()
	if !ok {
		return nil
	}
	var mu sync.Mutex
	return func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		if next, ok := read(); ok {
			at = next
		}
		return at
	}
}

// wireFinalizeOperationCounters binds the dispatcher's per-window finalize
// counters before the store-operation logger's tick goroutine starts. The
// dispatcher owns the only writers; the logger drains atomics, so shutdown
// order is: join the handlers and queue writers, stop and flush the logger,
// then close the store.
func wireFinalizeOperationCounters(logger *storeOperationLogger, dispatcher *Dispatcher) {
	if logger == nil || dispatcher == nil {
		return
	}
	logger.gateWaits = dispatcher.TakeFinalizeGateWaits
	logger.finalize = dispatcher.TakeFinalizeOutcomes
}

// run performs startup in the reviewed order and unwinds every partially
// acquired resource in reverse. It returns once shutdown has completed.
func (r *serveRuntime) run(ctx context.Context) int {
	// Published paths must also work for a GUI launched from a different directory.
	for _, path := range []*string{&r.configPath, &r.stateDir} {
		if *path != "" {
			absolute, err := filepath.Abs(*path)
			if err != nil {
				return r.fail(ExitInput, "could not resolve Core paths")
			}
			*path = absolute
		}
	}
	cfg := r.loaded
	if cfg.SchemaVersion != 4 || cfg.Graph == nil || !canonicalDataAddr(cfg.Server.DataAddr) || !canonicalDataAddr(cfg.Server.ControlAddr) || cfg.Server.DataAddr == cfg.Server.ControlAddr {
		return r.fail(ExitInput, "the loaded routing configuration is invalid")
	}
	if r.grace <= 0 {
		r.grace = shutdownGrace
	}
	if r.listen == nil {
		r.listen = net.Listen
	}
	if r.now == nil {
		r.now = time.Now
	}
	var testRoot string
	if supervisorTestMode() {
		testRoot = os.Getenv("ROUTER_TEST_RUNTIME_ROOT")
	}
	if testRoot != "" {
		home, homeErr := os.UserHomeDir()
		if homeErr != nil || home == "" {
			return r.fail(ExitUnavailable, "the test runtime home is unavailable")
		}
		resolvedRoot, validateErr := platform.ValidateTestRuntimeRoot(home, testRoot)
		if validateErr != nil {
			return r.failPlatform(validateErr)
		}
		testRoot = resolvedRoot
		releaseRoot, err := platform.AcquireTestCoreLock(testRoot)
		if err != nil {
			return r.failPlatform(err)
		}
		defer func() { _ = releaseRoot() }()
	}
	userRelease, err := acquireUserInstance(r.stderr)
	if err != nil {
		return ExitUnavailable
	}
	defer userRelease()
	started := r.now().UTC().UnixMilli()
	surface, err := newLifecycleSurface(r.configPath, r.stateDir, started, r.awaitActivation)
	if err != nil {
		return r.fail(ExitUnavailable, "the Core lifecycle identity could not be verified")
	}
	// Capture the host premise before EnsureState can create a missing parent
	// chain. A directory created by that helper is not OS provisioning evidence.
	var privacyAncestor *os.Root
	if r.newPrivacyRuntime == nil {
		provision := r.privacyAncestor
		if provision == nil {
			provision = provisionPrivacyAncestor
		}
		privacyAncestor, _ = provision(r.stateDir)
		defer func() {
			if privacyAncestor != nil {
				_ = privacyAncestor.Close()
			}
		}()
	}

	// 1. State validation creates/validates the private directory and secrets.
	if err := platform.EnsureState(r.stateDir); err != nil {
		return r.failPlatform(err)
	}
	// 2. Instance lock: only one router may own this state directory.
	release, err := platform.AcquireLock(r.stateDir)
	if err != nil {
		return r.failPlatform(err)
	}
	// The runtime-only image evidence overlay performs no I/O here: a standby
	// Core never reads a credential, contacts an upstream or writes state.
	imageStore := imagecapability.NewStore(r.stateDir)
	releaseLockOnReturn := true
	defer func() {
		if releaseLockOnReturn {
			_ = release()
		}
	}()
	// 2b. Remove a staged key-migration copy left by an interrupted offline
	// protect/unprotect run. The stage is meaningful only while that command
	// holds this lock; it must never be mistaken for the live document.
	cleanupKeyStage := r.cleanupRouterKeyStage
	if cleanupKeyStage == nil {
		cleanupKeyStage = credentials.CleanupRouterKeyStage
	}
	if err := cleanupKeyStage(r.stateDir); err != nil {
		return r.fail(ExitUnavailable, "an interrupted encrypted-key migration could not be cleaned up; no state was changed")
	}
	logFile := newCoreLog(r.stateDir, r.stderr)
	defer logFile.Close()
	r.stderr = logFile

	// 3. Three independent Router secrets.
	dataToken, err := platform.ReadSecret(r.stateDir, platform.SecretDataToken)
	if err != nil {
		return r.failPlatform(err)
	}
	controlToken, err := platform.ReadSecret(r.stateDir, platform.SecretControlToken)
	if err != nil {
		return r.failPlatform(err)
	}
	hmacKey, err := platform.ReadSecret(r.stateDir, platform.SecretSessionHMACKey)
	if err != nil {
		return r.failPlatform(err)
	}

	// 4. Strict provider accounts and the frozen catalog. Reading the accounts
	// document is structural only: a missing environment variable or key is not
	// resolved merely to start. A bad document rejects startup and is never
	// modified. The accounts path is resolved to an absolute path once and
	// reused by the reader, the View and the Router.
	loadCatalog := r.loadCatalog
	if loadCatalog == nil {
		loadCatalog = catalog.Load
	}
	templates, err := loadCatalog()
	if err != nil {
		return r.fail(ExitUnavailable, "the provider catalog could not be loaded")
	}
	routerPath, pathErr := ensureAbsPath(filepath.Join(r.stateDir, "router.json"))
	if pathErr != nil {
		return r.fail(ExitUnavailable, "the router path could not be resolved")
	}
	// Preserve the pre-store rejection boundary: a structurally invalid or
	// incomplete protected router document fails before any state is opened or
	// listener bound. The path reader owns the encrypted-key codec, so a
	// missing or tampered credential-key file is rejected here rather than
	// after store.Open. A missing router document is left to the normal
	// first-init/view path.
	readRouter := r.readRouterSnapshot
	if readRouter == nil {
		readRouter = credentials.ReadRouterSnapshot
	}
	_, routerPresent, err := readPresentRouterDocument(routerPath, readRouter)
	if err != nil {
		return r.fail(ExitInput, "router configuration is invalid")
	}

	// Privacy assembly starts the live runtime, so it must happen only after
	// the path-aware router preflight above has authenticated any protected
	// document. Its installer cannot admit work until the completed Gate is
	// published, and an early caller is safely refused without racing that
	// publication.
	var mutationGate atomic.Pointer[lifecycle.Gate]
	acquireMutation := mutationAcquirer(&mutationGate)
	buildPrivacy := r.newPrivacyRuntime
	if buildPrivacy == nil {
		buildPrivacy = func(ctx context.Context, state string) (*privacyRuntime, error) {
			return assemblePrivacyRuntimeWithDeps(ctx, state, privacyAncestor, defaultPrivacyAssemblyDeps(acquireMutation))
		}
	}
	privacyCore, err := buildPrivacy(ctx, r.stateDir)
	if privacyAncestor != nil {
		_ = privacyAncestor.Close()
		privacyAncestor = nil
	}
	if err != nil || privacyCore == nil {
		if privacyCore != nil {
			_ = privacyCore.Close(context.Background())
		}
		return r.fail(ExitUnavailable, "privacy runtime could not be composed")
	}
	defer func() { _ = privacyCore.Close(context.Background()) }()

	// 5. Durable store, then recovery of any interrupted request.
	var st *store.Store
	if r.openStore != nil {
		st, err = r.openStore(filepath.Join(r.stateDir, platform.DatabaseName))
	} else {
		st, err = store.Open(filepath.Join(r.stateDir, platform.DatabaseName))
	}
	if err != nil {
		return r.failStore(err)
	}
	closeStoreOnReturn := true
	defer func() {
		if closeStoreOnReturn {
			_ = st.Close()
		}
	}()
	if err := st.RecoverInterrupted(ctx); err != nil {
		return r.failStore(err)
	}
	// Start the incremental UTC-day usage prefix only after recovery has
	// finalized interrupted rows: it must warm from the same Serve context and
	// is joined by Store.Close before either read pool closes.
	st.StartSnapshotUsageCache(ctx)

	// 5b. Upgrade a version 1-5 router document before the first view compile:
	// the conversion reads the stored endpoint selections, which recovery and
	// the migrations must have finalized first. The converted candidate must
	// compile before its report/commit barrier is crossed.
	validateUpgrade := func(doc credentials.RouterDocument) error {
		revision, err := randomViewRevision()
		if err != nil {
			return err
		}
		_, err = compileRouterDocumentWithStore(cfg, routerPath, templates, doc, revision, imageStore)
		return err
	}
	if upgraded, err := upgradeRouterDocument(ctx, routerPath, st.LoadEndpointSelection, r.now(), nil, validateUpgrade); err != nil {
		if upgraded && errors.Is(err, errRouterUpgradeDurabilityUnconfirmed) {
			return r.fail(ExitUnavailable, "router.json upgrade was committed but its durability is unconfirmed; backups preserved")
		}
		return r.fail(ExitUnavailable, "router configuration could not be upgraded")
	}

	// 5c. Provider keys are protected automatically before the runtime view is
	// built. The conversion is based on the final committed bytes: first
	// reconcile the allocation publication against the exact post-upgrade
	// bytes, then seal a plaintext v6/v7 document, then verify the protected
	// snapshot again. A missing document keeps the existing first-start error
	// path below.
	logger := newRequestLogger(r.stderr)
	var view *configured.View
	if routerPresent {
		view, _, err = protectStartupRouterKeysWithStore(ctx, st, cfg, routerPath, templates, logger, readRouter, nil, imageStore)
		switch {
		case errors.Is(err, errStartupRouterSnapshot):
			return r.fail(ExitInput, "router configuration is invalid")
		case errors.Is(err, errStartupRouterAllocation):
			return r.fail(ExitUnavailable, "allocation publication could not be reconciled; router.json was not converted")
		case errors.Is(err, errStartupRouterProtection):
			return r.fail(ExitUnavailable, "provider key protection could not be completed or confirmed; restart sluice serve to retry")
		case errors.Is(err, errStartupRouterVerify):
			return r.fail(ExitUnavailable, "protected router configuration could not be verified; restart sluice serve to retry")
		case err != nil:
			return r.fail(ExitUnavailable, "provider keys could not be protected")
		}
	}
	if view == nil {
		view, err = routerViewWithStore(cfg, r.stateDir, templates, imageStore)
		if err != nil {
			return r.fail(ExitInput, "router configuration is invalid")
		}
	}

	// 6. Compile the single immutable View and build the one Runtime every
	// consumer shares. Only account structure and references participate; no
	// startup key resolution happens here.
	runtime := session.NewRuntime(view)

	// 7. Bounded completion queue and the single dispatcher.
	q := store.NewCompletionQueue(st, func() { logger.Warn("telemetry_degraded") })
	gate := lifecycle.NewGate(r.now, completionPersistence(q), surface.startup)
	mutationGate.Store(gate)
	surface.attach(gate)
	shutdownQueueOnReturn := true
	var stopStoreOperations func()
	defer func() {
		if shutdownQueueOnReturn {
			cleanupCtx, cancel := context.WithTimeout(context.Background(), r.grace)
			defer cancel()
			_ = q.Shutdown(cleanupCtx)
			_ = q.Shutdown(context.Background())
			if stopStoreOperations != nil {
				stopStoreOperations()
			}
		}
	}()
	var dispatcher *Dispatcher
	var producer snapshotProducer
	if r.newRoutingDispatcher != nil {
		dispatcher, err = r.newRoutingDispatcher(cfg, st, q, hmacKey, runtime)
	} else {
		hooks := routerMutationHooks(cfg, routerPath, r.configPath, templates, imageStore, func() *SnapshotProducer {
			p, _ := producer.(*SnapshotProducer)
			return p
		})
		hooks.now = r.now
		hooks.acquirePrimaryMutation = acquireMutation
		if os.Getenv("ROUTER_TEST_INSTANCE") == "1" && os.Getenv("ROUTER_TEST_CLOCK_FILE") != "" {
			// A file-driven test clock cannot fire a wall-clock timer for fake
			// time, so the isolated test mode polls the coordinator instead.
			hooks.afterFunc = func(_ time.Duration, fn func()) func() {
				timer := time.AfterFunc(20*time.Millisecond, fn)
				return func() { timer.Stop() }
			}
		}
		dispatcher, err = newRoutingDispatcher(cfg, st, q, hmacKey, runtime, hooks)
	}
	if err != nil || dispatcher == nil {
		return r.fail(ExitUnavailable, "the router core could not be composed")
	}
	if dispatcher.attachPrivacy(privacyCore.service, privacyCore.journal) != nil {
		return r.fail(ExitUnavailable, "privacy runtime could not be attached")
	}
	dispatcher.logger = logger
	dispatcher.imageEvidence = imageStore
	carry, carryErr := reasoningcarry.Open(r.stateDir)
	if carryErr != nil {
		logger.Warn("reasoning_carry_unavailable")
	}
	dispatcher.reasoningCarry = carry

	// 7b. The private failure-diagnostics sidecar is best effort and separate
	// from router.db. It opens only after the store and queue are usable, so a
	// startup refusal never creates evidence files. Any failure here leaves
	// history evidence unavailable without changing routing or responses.
	diag, diagErr := failurediag.Open(r.stateDir)
	if diagErr != nil {
		logger.Warn("failure_diagnostics_unavailable")
	} else {
		dispatcher.failureDiagnostics = diag
	}
	diagnosticsClosed := diag == nil
	closeDiagnostics := func(ctx context.Context) {
		if diagnosticsClosed {
			return
		}
		diagnosticsClosed = true
		if closeErr := diag.Close(ctx); closeErr != nil {
			// The shutdown worker completes independently of this deadline, so
			// joining it again never leaves the database open on return.
			_ = diag.Close(context.Background())
		}
	}
	defer func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), r.grace)
		defer cancel()
		closeDiagnostics(cleanupCtx)
	}()

	// The background root exists before any later fallible startup step so a
	// worker that has already started is always cancelled and joined before the
	// queue or store is closed.
	bgCtx, cancelBackground := context.WithCancel(context.Background())
	refreshTransport := r.imageTransport
	if refreshTransport == nil {
		refreshTransport = configuredRoundTripper(http.DefaultTransport)
		if transport, ok := refreshTransport.(*http.Transport); ok {
			// Prevent net/http retries on reused connections or HTTP/2 streams.
			transport.DisableKeepAlives = true
			transport.Protocols = new(http.Protocols)
			transport.Protocols.SetHTTP1(true)
		}
	}
	imageRefresh := imagecapability.NewRefresher(imagecapability.Deps{
		Store:           imageStore,
		Current:         runtime.Load,
		Resolve:         credentials.Resolve,
		AcquireMutation: acquireMutation,
		LockPublication: func() func() {
			runtime.MutationMu.Lock()
			return runtime.MutationMu.Unlock
		},
		DisableHTTP: r.imageTransport == nil && (disableStartupImageRefreshForTest || os.Getenv("ROUTER_TEST_INSTANCE") == "1"),
		Transport:   refreshTransport,
		Now:         r.now,
		Logf:        func(format string, args ...any) { logger.Warn(fmt.Sprintf(format, args...)) },
	})
	reconcileImageState := func(view *configured.View) {
		if err := imageStore.Reconcile(view); err != nil {
			logger.Warn("image_capability_state_reconcile_failed")
		}
	}
	runtime.SetConfigPublicationObserver(reconcileImageState)
	var startImageOnce sync.Once
	// The caller holds MutationMu even across the gate opening on activation.
	// No configuration can publish between the initial view and the load, and
	// every later view is reconciled before the next publication can proceed.
	startImageStateLocked := func() {
		startImageOnce.Do(func() {
			end, err := acquireMutation()
			if err != nil {
				return
			}
			defer end()
			if err := imageStore.Load(); err != nil {
				logger.Warn("image_capability_state_unreadable")
			}
			reconcileImageState(runtime.Load())
			imageRefresh.Start(bgCtx)
		})
	}
	defer func() {
		cancelBackground()
		_ = imageRefresh.Shutdown(context.Background())
	}()
	// Keep minute windows ticking through drain: handlers and the queue can
	// still produce outcomes after the other background workers are cancelled.
	storeOperations := newStoreOperationLogger(logger, st.TakeOperationTimings)
	wireFinalizeOperationCounters(storeOperations, dispatcher)
	stopStoreOperations = storeOperations.start()
	if err := dispatcher.router.RestorePins(bgCtx, r.now()); err != nil {
		cancelBackground()
		return r.fail(ExitUnavailable, "route pins could not be restored")
	}
	primaryDone := make(chan struct{})
	go func() {
		defer close(primaryDone)
		dispatcher.RunPrimaries(bgCtx)
	}()
	defer func() {
		// Cancel before the join, or the join would wait for a coordinator
		// that only exits on cancellation.
		cancelBackground()
		<-primaryDone
	}()

	// 8. Snapshot producer and the two exact handlers.
	if r.newRoutingProducer != nil {
		producer, err = r.newRoutingProducer(cfg, r.configPath, st, dispatcher, q, runtime)
	} else {
		producer, err = newRoutingSnapshotProducer(cfg, r.configPath, st, dispatcher, q, runtime)
	}
	if err != nil {
		if errors.Is(err, control.ErrSnapshotStaticBudget) {
			return r.fail(ExitUnavailable, "control_snapshot_static_budget")
		}
		return r.fail(ExitUnavailable, "the snapshot producer could not be composed")
	}
	if concrete, ok := producer.(*SnapshotProducer); ok && concrete != nil {
		concrete.now = r.now
		concrete.logger = logger
	}
	defer func() { producer.Stop(); _ = producer.Wait(context.Background()) }()
	for _, startup := range dispatcher.router.StartupSelections() {
		logger.Info("startup_selection", "endpoint", startup.Selection.EndpointID, "provider", startup.Selection.ProviderID, "selection_generation", strconv.FormatInt(startup.Selection.Generation, 10), "reset_from", startup.PreviousInvalid)
	}

	// The request-cancel root is deliberately independent of ctx: an arriving
	// signal only starts draining. Active requests keep running until the
	// shared shutdown deadline expires, at which point cancelRequests runs.
	requestCtx, cancelRequests := context.WithCancel(f2bRequestBase(ctx))
	defer cancelRequests()

	handler := &dataHandler{
		runtime:           runtime,
		hostPort:          cfg.Server.DataAddr,
		token:             string(dataToken),
		dispatcher:        dispatcher,
		limiter:           gateway.NewLimiter(maxConcurrentRequests(view)),
		processCtx:        requestCtx,
		telemetryDegraded: q.TelemetryDegraded,
		gate:              gate,
	}
	// Any later configuration publication applies the new global concurrency
	// to the same limiter; the startup value came from the compiled view.
	runtime.SetGlobalLimitObserver(handler.limiter.SetMax)
	// The strict selection control plane is opt-in and in-memory. Its capability
	// and bindings die with this Core; no ordinary routing state is reused.
	strictAuthority := strictselection.NewAuthority()
	handler.strict = strictAuthority
	// The managed selection authority is additive and memory-only. It shares the
	// ordinary data pipeline for every real send; only candidate selection is
	// fixed by a claimed binding.
	managedAuthority := managedselection.NewAuthority()
	handler.managed = managedAuthority
	// Every failover attempt shares the authoritative lifecycle admission state.
	dispatcher.draining = func() bool { return !gate.Ready() }
	dispatcher.drainWake = handler.queueDrainSignal()
	switcher := switchForControl(dispatcher.router)
	refreshSnapshot := func(ctx context.Context) {
		dispatcher.syncHealthConfig()
		dispatcher.WakePrimaries()
		if p, ok := producer.(*SnapshotProducer); ok {
			p.generate(ctx)
		}
	}
	// The OpenDesign login/quota feature owns its own private binding document.
	// An unsafe or corrupt document disables only this feature with one fixed
	// diagnostic; inference, configuration and the legacy readers keep working.
	legacyQuota := quota.New()
	// The request attribution registry shares that same quota service's direct
	// whoami client for the lifetime of this Core.
	restoreMistralLookup := mistralkey.SetLookup(legacyQuota.MistralKeyKind)
	defer func() { mistralkey.SetLookup(restoreMistralLookup) }()
	// quotaSampler is installed after the shared query exists. The manager's
	// invalidation callback may fire only after composition, so a nil sampler
	// here simply means the feature is unavailable.
	var quotaSampler *quotaSampling
	openDesignClient := opendesign.NewClient()
	openDesignManager, managerErr := opendesign.NewManager(opendesign.ManagerDeps{
		Client:   openDesignClient,
		StateDir: r.stateDir,
		Now:      r.now,
		// Cache invalidation only. Durable sampling retirement happens after
		// the configuration commit, so a failed write cannot break continuity.
		Invalidate: legacyQuota.Invalidate,
		Diagnostic: func(d opendesign.Diagnostic) { logger.Warn(d.String()) },
	})
	if managerErr != nil {
		logger.Warn("quota_accounts_unavailable")
	}
	if openDesignManager != nil {
		// Shutdown clears in-memory device secrets. It is local only and never
		// revokes a remote authorization.
		defer openDesignManager.Close()
	}
	coordinator := newQuotaCoordinator(runtime, legacyQuota, openDesignManager, openDesignClient)
	if !disableStartupImageRefreshForTest && os.Getenv("ROUTER_TEST_INSTANCE") != "1" {
		sampler, sampleErr := newQuotaSampling(bgCtx, st, runtime, legacyQuota, cfg.QuotaSampleInterval, r.now, func(message string, args ...any) {
			logger.Warn(message, args...)
		})
		if sampleErr != nil {
			// Sampling is additive evidence. Its unavailable key or schema path
			// must not change inference, control reads or the freeze.
			logger.Warn("quota_sampling_unavailable")
		} else {
			quotaSampler = sampler
			sampler.BindManager(openDesignManager)
			sampler.BindQuery(coordinator.Query)
			legacyQuota.SetCompletionObserver(sampler.Observe)
			coordinator.sampling = sampler
			sampler.order = dispatcher.router.QuotaEvidenceOrder
			runtime.SetQuotaPublicationObserver(sampler.Publish)
			dispatcher.router.SetQuotaSequence(sampler.SequenceForAttempt)
			// Establish persisted sequences from the current verified config
			// before the first listener accepts work. This uses local credential
			// and binding reads only, never a vendor request.
			sampler.Seed(bgCtx)
			sampler.Start(bgCtx)
			defer sampler.Close()
		}
	}
	// The account-wide quota freeze reuses this same reader. It is composed only
	// after the private binding feature so its lookups see the final provider
	// specs, and it owns no credential, request body or control token.
	dispatcher.quotaFreeze = quotaFreezeWiring(runtime, coordinator.Query, r.now, bgCtx, func(provider, window string, until time.Time) {
		logger.Warn("quota_account_frozen", "provider", provider, "window", window, "until", until.UTC().Format(time.RFC3339))
	})
	if dispatcher.quotaFreeze != nil {
		// A hard denial that takes over a pending 429 read must be able to drop
		// that provider's cached physical result before its fresh hard read.
		dispatcher.quotaFreeze.invalidate = legacyQuota.Invalidate
		dispatcher.quotaFreeze.Start()
		defer dispatcher.quotaFreeze.Close()
	}
	selectionMutation := withSelectionMutationLease(gate, selectionControlPinner(coordinator.WrapSelection(switcher), func(ctx context.Context) {
		if p, ok := producer.(*SnapshotProducer); ok {
			// Publish through the existing generation lock before acknowledging use.
			p.generate(ctx)
		}
	}, logger))
	var usageCache *usageCacheService
	controlHandler := control.NewConfigurationHandler(producer, string(controlToken), cfg.Server.ControlAddr, selectionMutation, withMutationLease(coordinator.WrapConfiguration(configurationForControl(dispatcher.router, runtime, routerPath, templates, refreshSnapshot, dispatcher.health)), gate))
	controlHandler = control.WithQuota(controlHandler, quotaForControl(runtime, coordinator.Query))
	controlHandler = control.WithQuotaAuth(controlHandler, coordinator.AuthAPI())
	if p, ok := producer.(*SnapshotProducer); ok {
		// A typed-nil *failurediag.Store would still satisfy the read interface,
		// so only a successfully opened sidecar is offered as evidence.
		var historyAPI control.HistoryAPI
		if diag != nil {
			historyAPI, err = historyForControl(st, p.epoch, time.Now, diag)
		} else {
			historyAPI, err = historyForControl(st, p.epoch, time.Now)
		}
		if err != nil {
			return r.fail(1, "history control unavailable")
		}
		controlHandler = control.WithHistory(controlHandler, historyAPI)
		usageCache = newUsageCacheService(bgCtx, st, p.epoch, r.now)
		usageAPI, err := usageForControl(st, p.epoch, time.Now, usageCache)
		if err != nil {
			return r.fail(1, "usage control unavailable")
		}
		controlHandler = control.WithUsage(controlHandler, usageAPI)
		controlHandler = control.WithConcurrency(controlHandler, concurrencyForControl(st, runtime))
		controlHandler = control.WithProviderRecency(controlHandler, providerRecencyForControl(st, runtime, control.MaxProviderRecencyItems))
		activity := NewClientActivityCollector(p.epoch, time.UnixMilli(started), time.Now)
		handler.activity = activity
		controlHandler = control.WithClientActivity(controlHandler, activity.Snapshot)
		controlHandler = control.WithRuntimeImageRefusals(controlHandler, runtimeImageRefusalsForControl(dispatcher))
		controlHandler = control.WithFailover(controlHandler, dispatcher.healthForControl(p.epoch))
	}
	catalogHTTP := r.catalogTransport
	if catalogHTTP == nil {
		catalogHTTP = configuredRoundTripper(http.DefaultTransport)
	}
	catalogService := modelcatalog.NewService(modelcatalog.Dependencies{Transport: catalogHTTP, CacheDir: filepath.Join(r.stateDir, "catalog"), AcquireMutation: acquireMutation})
	// The one-time models.dev download must start only once the lifecycle
	// admits mutations: an --await-activation Core is not active yet, so its
	// startup check runs from the activation callback instead. Failures keep
	// the old cache and are not retried automatically within an hour. Test
	// runs never reach the public network; the downloader is exercised
	// directly in internal/modelcatalog.
	var startCatalogRefreshOnce sync.Once
	startCatalogRefreshLocked := func() {
		startCatalogRefreshOnce.Do(func() {
			if !r.catalogAutoRefresh || disableStartupCatalogRefreshForTest || os.Getenv("ROUTER_TEST_INSTANCE") == "1" {
				return
			}
			catalogService.AutoRefreshAsync()
		})
	}
	defer func() { _ = catalogService.Shutdown(context.Background()) }()
	controlHandler = control.WithModelCatalog(controlHandler, catalogForControl(runtime, catalogService, credentials.Resolve, templates, cfg.OpenCodeAuthFile))
	controlHandler = control.WithQuotaValue(controlHandler, quotaValueForControl(st, quotaSampler, catalogService))
	controlHandler = control.WithQuotaExpiring(controlHandler, quotaExpiringForControl(runtime, legacyQuota, quotaSampler, st, catalogService, r.now))
	controlHandler = control.WithUsageValue(controlHandler, usageValueForControl(st, runtime, catalogService, r.now))
	privacyHandler := newPrivacyControl(privacyCore.service, privacyCore.journal).(*privacyControl)
	privacyHandler.observe = r.privacyControlObserve
	controlHandler = control.WithPrivacy(controlHandler, privacyHandler)
	controlHandler = control.WithProcessStatus(controlHandler, func() control.ProcessStatus {
		return processStatus(privacyCore.backend, processrss.Read)
	})
	stopRequested := make(chan struct{})
	var stopOnce sync.Once
	var stopResult control.ShutdownResult
	var automaticStop bool
	var automaticOperation lifecycle.OperationID
	var manualOperation lifecycle.OperationID
	beginDrain := func(operation lifecycle.OperationID, automatic bool) {
		stopOnce.Do(func() {
			// The Gate is the only authority for the winning drain decision. A
			// manual request attempts its atomic transition first; if it loses to
			// an already committed idle stop it adopts that operation instead of
			// masking the automatic receipt. Effects below stay outside the Gate.
			if !automatic {
				if gate.BeginDrain() {
					// This manual decision won before any idle stop committed.
				} else if view := gate.Snapshot(); view.Phase == lifecycle.PhaseDraining && view.OperationID != nil {
					automatic, operation = true, *view.OperationID
				}
			}
			if automatic {
				automaticStop = true
				automaticOperation = operation
			} else if operation != "" {
				manualOperation = operation
			}
			// The Gate has now selected the winning drain decision. Wake queued
			// requests immediately, before any potentially blocking effect
			// below, so a queued request can never be granted and dispatched
			// while shutdown is still paused in an effect step.
			handler.wakeQueue()
			if r.afterDrainDecision != nil {
				r.afterDrainDecision()
			}
			privacyHandler.beginDrain()
			handler.beginDrain()
			runtime.DecisionRW.RLock()
			n := runtime.InflightRequestsLocked()
			runtime.DecisionRW.RUnlock()
			stopResult = control.ShutdownResult{State: "draining", Inflight: n}
			if p, ok := producer.(*SnapshotProducer); ok {
				p.freezeDraining(n)
			}
			close(stopRequested)
		})
	}
	controlHandler = control.WithCore(controlHandler, control.CoreAPI{
		Identity: func() string { return fmt.Sprintf("%d:%d", os.Getpid(), started) },
		Shutdown: func() control.ShutdownResult {
			beginDrain("", false)
			return stopResult
		},
		ShutdownOperation: func(operation lifecycle.OperationID) control.ShutdownResult {
			beginDrain(operation, false)
			return stopResult
		},
		Logs: func(n int) control.LogResult { return tailCoreLog(r.stateDir, n) }, Draining: stopRequested,
	})
	controlHandler = control.WithMutationAdmission(controlHandler, acquireMutation)
	controlHandler = control.WithLifecycle(controlHandler, control.LifecycleAPI{
		Get: surface.core,
		StopIfIdle: func(request lifecycle.StopIfIdleRequest) (lifecycle.StopResult, error) {
			result, err := gate.TryStopIfIdle(request)
			if err == nil {
				if r.afterIdleStop != nil {
					r.afterIdleStop()
				}
				// Publication and signal happen after the Gate decision and
				// outside its mutex. The automatic path has no 30-second
				// force-cancel grace.
				beginDrain(request.OperationID, true)
			}
			return result, err
		},
		Activate: func(id lifecycle.OperationID) error {
			runtime.MutationMu.Lock()
			defer runtime.MutationMu.Unlock()
			if err := gate.Activate(id); err != nil {
				return err
			}
			startImageStateLocked()
			startCatalogRefreshLocked()
			return nil
		},
	})
	controlHandler = control.WithStrictSelection(controlHandler, &control.StrictSelectionAPI{
		Authority: strictAuthority, View: func() *configured.View { return runtime.Load() },
		HostPort: cfg.Server.ControlAddr, ControlToken: string(controlToken), Freezer: dispatcher,
	})
	// The managed wrapper is outside the strict namespace wrapper: it owns only
	// /api/v3/opencode-managed and delegates every other path unchanged.
	controlHandler = control.WithManagedSelection(controlHandler, &control.ManagedSelectionAPI{
		Authority: managedAuthority, View: func() *configured.View { return runtime.Load() },
		Freezer: managedFreezer{dispatcher}, HostPort: cfg.Server.ControlAddr, ControlToken: string(controlToken),
		DataEndpoint: "http://" + cfg.Server.DataAddr,
	})
	if p, ok := producer.(*SnapshotProducer); ok {
		p.ready = gate.Ready
		p.core = func() control.CoreIdentity {
			return control.CoreIdentity{PID: os.Getpid(), StartedAt: started, Version: Version, Commit: Commit, Test: os.Getenv("ROUTER_TEST_INSTANCE") == "1", State: coreStateForPhase(gate.Phase())}
		}
	}

	// Both exact handlers, including privacy admission, are bound before the
	// first listener can become externally visible.
	if r.privacyControlBound != nil {
		r.privacyControlBound(controlHandler)
	}
	dataLn, err := r.listen("tcp4", cfg.Server.DataAddr)
	if err != nil {
		return r.fail(ExitUnavailable, "the data listener could not be bound")
	}
	controlLn, err := r.listen("tcp4", cfg.Server.ControlAddr)
	if err != nil {
		_ = dataLn.Close()
		return r.fail(ExitUnavailable, "the control listener could not be bound")
	}
	if os.Getenv("ROUTER_TEST_INSTANCE") != "1" {
		cleanup, err := platform.WriteInstance(platform.Instance{PID: os.Getpid(), StartedAt: started, Version: Version, Commit: Commit, ControlAddr: cfg.Server.ControlAddr, DataAddr: cfg.Server.DataAddr, StateDir: r.stateDir})
		if err != nil {
			dataLn.Close()
			controlLn.Close()
			return r.fail(ExitUnavailable, "instance identity could not be written")
		}
		defer cleanup()
	} else if testRoot != "" {
		cleanup, err := platform.WriteTestInstance(testRoot, platform.Instance{
			PID: os.Getpid(), StartedAt: started, Version: Version, Commit: Commit,
			ControlAddr: cfg.Server.ControlAddr, DataAddr: cfg.Server.DataAddr,
			StateDir: r.stateDir, Test: true,
		})
		if err != nil {
			dataLn.Close()
			controlLn.Close()
			return r.fail(ExitUnavailable, "test instance identity could not be written")
		}
		defer cleanup()
	}
	dataSrv := newDataHTTPServer(handler)
	dataSrv.DisableGeneralOptionsHandler = true
	controlSrv := newControlHTTPServer(bgCtx, controlHandler)

	// 8. Start the snapshot producer, memory observation, retention
	// maintenance and both servers.
	memoryWatch := r.memoryWatch
	if memoryWatch == nil {
		memoryWatch = coreMemoryWatch(logger, privacyCore, gate, st, r.stateDir, r.now)
	}
	memoryWatch.Start(bgCtx)
	defer memoryWatch.StopAndWait()
	producer.Start(bgCtx)
	if gate.Ready() {
		runtime.MutationMu.Lock()
		startImageStateLocked()
		startCatalogRefreshLocked()
		runtime.MutationMu.Unlock()
	}
	runRetention := r.retention
	if runRetention == nil {
		// Retention runs with the same cache service so a batch that changes
		// retained usage evidence rebuilds the affected ready days immediately.
		// The same serial tick also expires private reasoning carry records.
		runRetention = func(ctx context.Context, st *store.Store, now func() time.Time, done chan<- struct{}) {
			retentionLoop(ctx, st, now, done, carry, usageCache)
		}
	}
	retentionDone := make(chan struct{})
	go runRetention(bgCtx, st, r.now, retentionDone)

	errCh := make(chan error, 2)
	go func() { errCh <- dataSrv.Serve(dataLn) }()
	go func() { errCh <- controlSrv.Serve(controlLn) }()
	fmt.Fprintf(r.stdout, "sluice serving data=%s control=%s\n", cfg.Server.DataAddr, cfg.Server.ControlAddr)

	var serveErr error
	select {
	case <-ctx.Done():
	case <-stopRequested:
	case err := <-errCh:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			serveErr = err
		}
	}

	// Shutdown begins: atomically stop new admission and stop background work.
	// The one architecture-defined grace window is established and the server
	// drain starts immediately; retention is not waited for first. Every owned
	// producer is joined affirmatively only after the drain/expiry decision.
	beginDrain("", false)
	cancelBackground()
	if quotaSampler != nil {
		// Stop passive rounds immediately; completion admission stays open
		// while control and admitted requests still drain.
		quotaSampler.StopRounds()
	}
	// Cancel memory maintenance now, but do not wait here: the shared HTTP
	// drain/grace deadline must start immediately. The watcher is joined before
	// the privacy runtime and store it reads are closed.
	memoryWatch.Stop()
	producer.Stop()

	// Manual shutdown keeps the original shared 30-second grace and may
	// force-cancel at its deadline. Automatic maintenance exit is distinct: it
	// never uses that deadline and never force-cancels user work.
	var shutdownCtx context.Context
	var cancelShutdown context.CancelFunc
	if automaticStop {
		shutdownCtx, cancelShutdown = context.WithCancel(context.Background())
	} else {
		deadline := time.Now().Add(r.grace)
		shutdownCtx, cancelShutdown = context.WithDeadline(context.Background(), deadline)
	}
	defer cancelShutdown()
	shutdownDone := make(chan struct{})
	go func() {
		// Keep control available for idempotent shutdown acknowledgements during data drain.
		_ = dataSrv.Shutdown(shutdownCtx)
		_ = controlSrv.Shutdown(shutdownCtx)
		close(shutdownDone)
	}()
	select {
	case <-shutdownDone:
	case <-shutdownCtx.Done():
	}
	// Inspect the deadline after the select: completion and expiry can become
	// ready simultaneously, so never rely on the select branch alone. The
	// observed expiry is the single authority for BOTH force-cancellation and
	// the final classification: a grace window that elapsed while an in-flight
	// request had to be force-cancelled is never a clean stop, even if the
	// completion queue later drains cleanly on its own.
	deadlineExpired := !automaticStop && shutdownCtx.Err() != nil
	if deadlineExpired {
		cancelRequests()
		_ = dataSrv.Close()
		_ = controlSrv.Close()
	}
	<-shutdownDone

	// Affirmative joins, no second timer, before any state is released. The
	// primary coordinator has already been cancelled above.
	<-primaryDone
	<-retentionDone
	if usageCache != nil {
		usageCache.Wait()
	}
	producerErr := producer.Wait(context.Background())
	// A refresh may outlive a canceled HTTP waiter while persisting metadata.
	// Cancel and join the actual flights before any clean receipt or state
	// release, preserving the original timeout as an unclean shutdown outcome.
	catalogErr := catalogService.Shutdown(shutdownCtx)
	if catalogErr != nil {
		_ = catalogService.Shutdown(context.Background())
	}
	imageErr := imageRefresh.Shutdown(shutdownCtx)
	if imageErr != nil {
		_ = imageRefresh.Shutdown(context.Background())
	}
	handler.drain()
	// Control and admitted requests have settled. Stop the quota freeze's own
	// scheduler, give shared readers a bounded chance to publish their final
	// completions, then close sampler admission and drain the recorder before
	// the store closes. A vendor that remains blocked beyond this bound is not
	// waited on indefinitely.
	if dispatcher.quotaFreeze != nil {
		dispatcher.quotaFreeze.Close()
	}
	quotaWaitCtx, cancelQuotaWait := context.WithTimeout(context.Background(), quotaSampleDrainTimeout)
	_ = legacyQuota.Wait(quotaWaitCtx)
	cancelQuotaWait()
	if quotaSampler != nil {
		quotaSampler.Close()
	}
	privacyHandler.drain()

	// Flush terminal metadata before closing the store. The drain starts now,
	// independently of the watcher join, so it gets the remainder of the shared
	// shutdown deadline. A timed-out first attempt leaves the single writer
	// cancelled; join it affirmatively so the store is never closed under an
	// active queue worker. The watcher is joined before the privacy runtime it
	// samples; privacy teardown must not wait for a slow queue drain.
	queueDone := make(chan error, 1)
	go func() { queueDone <- q.Shutdown(shutdownCtx) }()

	memoryWatch.StopAndWait()
	if r.privacyControlObserve != nil {
		r.privacyControlObserve("runtime_close", nil)
	}
	privacyErr := privacyCore.Close(shutdownCtx)
	if privacyErr != nil {
		_ = privacyCore.Close(context.Background())
	}
	// The control server has stopped accepting history reads, so the private
	// evidence sidecar can release its database before the main store closes.
	// Its outcome is diagnostic-only and never changes the exit classification.
	// Use a fresh bound: an already expired request deadline must not skip the
	// sidecar's own chance to drain its small queue.
	diagCtx, cancelDiag := context.WithTimeout(context.Background(), r.grace)
	closeDiagnostics(diagCtx)
	cancelDiag()

	queueErr := <-queueDone
	if queueErr != nil {
		_ = q.Shutdown(context.Background())
	}
	shutdownQueueOnReturn = false

	// All handlers and queue writers have joined; flush the final window before
	// closing the store and log file.
	stopStoreOperations()

	if err := st.Close(); err != nil {
		closeStoreOnReturn = false
		return r.failStore(err)
	}
	closeStoreOnReturn = false

	// A successful automatic maintenance exit publishes its clean proof only
	// after every producer/handler/queue/store resource is joined and before the
	// original user/state locks are released. A failed write leaves no clean
	// proof and the process reports a degraded exit.
	var receiptErr error
	receiptMode := ""
	receiptOperation := lifecycle.OperationID("")
	if automaticStop {
		receiptMode, receiptOperation = lifecycle.ExitModeMaintenance, automaticOperation
	} else if manualOperation != "" {
		receiptMode, receiptOperation = lifecycle.ExitModeManualStop, manualOperation
	}
	if receiptMode != "" && serveErr == nil && producerErr == nil && queueErr == nil && privacyErr == nil && catalogErr == nil && imageErr == nil && !deadlineExpired {
		receipt := lifecycle.ExitReceipt{
			Version:           maintenanceReceiptV,
			OperationID:       receiptOperation,
			Identity:          surface.identity,
			Build:             surface.build,
			LaunchFingerprint: surface.launchFingerprint,
			Mode:              receiptMode,
			Clean:             true,
		}
		if automaticStop {
			writeReceipt := r.receiptWriter
			if writeReceipt == nil {
				writeReceipt = writeMaintenanceReceipt
			}
			receiptErr = writeReceipt(r.stateDir, receipt)
		} else {
			// Manual shutdown preserves its existing success semantics. Its
			// receipt, when present, records ownership only and its mode cannot
			// authorize an automatic resume.
			_ = writeExitReceipt(r.stateDir, receipt)
		}
	}

	// A post-rename publication failure can leave a clean proof in place. Do
	// not release authorization until invalidation is confirmed; retry without
	// a timeout for as long as the proof may remain.
	if errors.Is(receiptErr, errReceiptProofRetained) {
		dir := filepath.Join(r.stateDir, maintenanceDirName)
		target := receiptPath(r.stateDir, automaticOperation)
		for {
			if err := invalidateReceipt(dir, target); err == nil {
				break
			}
			time.Sleep(receiptRetryInterval)
		}
	}

	if err := release(); err != nil {
		releaseLockOnReturn = false
		return r.fail(ExitUnavailable, "the instance lock could not be released")
	}
	releaseLockOnReturn = false

	if receiptErr != nil {
		return r.fail(ExitUnavailable, "the maintenance receipt could not be written")
	}
	if serveErr != nil {
		return r.fail(ExitUnavailable, "a router listener stopped unexpectedly")
	}
	if producerErr != nil || queueErr != nil || privacyErr != nil || catalogErr != nil || imageErr != nil || deadlineExpired {
		// The store and lock are already safely released; report the degraded
		// shutdown without leaking a token or raw error.
		return r.fail(ExitUnavailable, "the router did not stop cleanly")
	}
	return ExitSuccess
}

// maxConcurrentRequests resolves the startup global request concurrency from
// the compiled view. The configured value is already validated at the private
// document boundary, and a missing declaration uses the fixed default.
func maxConcurrentRequests(view *configured.View) int {
	if view == nil || view.Graph() == nil {
		return gateway.MaxConcurrentRequests
	}
	return view.Graph().MaxConcurrentRequests()
}

// The producer is composed after the dispatcher; only mutation-time validation
// dereferences it. Projection runs inside the session's decision WRITE section.
func routerMutationHooks(cfg config.Loaded, routerPath, configPath string, templates []catalog.Template, imageStore *imagecapability.Store, producer func() *SnapshotProducer) seams {
	return seams{
		routerPath: routerPath,
		compileCandidate: func(doc credentials.RouterDocument, revision string) (*configured.View, error) {
			return compileRouterDocumentWithStore(cfg, routerPath, templates, doc, revision, imageStore)
		},
		validateCandidate: func(candidate *configured.View) error {
			p := producer()
			if p == nil {
				return control.ErrSnapshotStaticBudget
			}
			return validateRoutingStaticSnapshotBudget(cfg, candidate, configPath, p.routingStaticProjection(time.Now().UTC(), candidate, true))
		},
	}
}

func selectionControlPinner(pinner control.SelectionPinner, refresh func(context.Context), logger *slog.Logger) control.SelectionPinner {
	if pinner == nil {
		return nil
	}
	after := func(ctx context.Context, result control.SelectionResult, err error) {
		if err == nil && refresh != nil {
			refresh(ctx)
		}
		if err == nil && result.Changed && logger != nil {
			logger.Info("selection", "endpoint", result.Endpoint, "previous", result.Previous, "current", result.Current, "generation", result.Generation)
		}
	}
	return selectionPinnerFuncs{
		pin: func(ctx context.Context, endpoint, provider, revision string) (control.SelectionResult, error) {
			result, err := pinner.Pin(ctx, endpoint, provider, revision)
			after(ctx, result, err)
			return result, err
		},
		unpin: func(ctx context.Context, endpoint string) (control.SelectionResult, error) {
			result, err := pinner.Unpin(ctx, endpoint)
			after(ctx, result, err)
			return result, err
		},
	}
}

// newDataHTTPServer builds the data-plane server with the fixed, reviewed
// transport bounds. It sets no WriteTimeout, so long SSE responses are never
// cut off by a short global write deadline.
func newDataHTTPServer(handler http.Handler) *http.Server {
	return &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: serverReadHeaderTimeout,
		ReadTimeout:       serverReadTimeout,
		IdleTimeout:       serverIdleTimeout,
		MaxHeaderBytes:    config.MaxRequestHeaderBytes,
	}
}

// newControlHTTPServer builds the control-plane server with the same fixed
// bounds as the data plane. Only events inherit the background-work drain
// signal; ordinary control requests retain their normal HTTP lifecycle.
func newControlHTTPServer(eventsCtx context.Context, handler http.Handler) *http.Server {
	return &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet && r.URL.Path == "/api/v3/events" {
				ctx, cancel := context.WithCancel(r.Context())
				stop := context.AfterFunc(eventsCtx, cancel)
				defer stop()
				defer cancel()
				r = r.WithContext(ctx)
			}
			handler.ServeHTTP(w, r)
		}),
		ReadHeaderTimeout: serverReadHeaderTimeout,
		ReadTimeout:       serverReadTimeout,
		IdleTimeout:       serverIdleTimeout,
		MaxHeaderBytes:    config.MaxRequestHeaderBytes,
	}
}

// shutdownServers shuts every server down concurrently under one deadline and
// returns once all Shutdown calls have returned.
func shutdownServers(ctx context.Context, servers ...*http.Server) {
	var wg sync.WaitGroup
	for _, srv := range servers {
		wg.Add(1)
		go func(s *http.Server) {
			defer wg.Done()
			_ = s.Shutdown(ctx)
		}(srv)
	}
	wg.Wait()
}

// retentionLoop is the single serial retention maintenance goroutine. It never
// overlaps a previous tick and stops with its context. The same tick expires
// private sealed-reasoning carry records.
func retentionLoop(ctx context.Context, st *store.Store, now func() time.Time, done chan<- struct{}, carry *reasoningcarry.Store, cache ...*usageCacheService) {
	defer close(done)
	ticker := time.NewTicker(retentionInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			drainRetention(ctx, st, now, cache...)
			_, _ = carry.Prune(now().UTC())
		}
	}
}

// drainRetention removes eligible terminal rows in bounded batches until none
// remain or the context is cancelled. It deletes only terminal rows, never an
// inflight request. When a batch changes archived usage evidence it also
// revalidates the running cache jobs, so a day whose source revisions or row
// just changed is rebuilt immediately instead of waiting for a 409.
func drainRetention(ctx context.Context, st *store.Store, now func() time.Time, cache ...*usageCacheService) {
	var svc *usageCacheService
	if len(cache) > 0 {
		svc = cache[0]
	}
	for {
		removed, err := st.RunRetention(ctx, now().UTC().UnixMilli())
		if err != nil {
			return
		}
		pruned, err := st.RunUsageCalendarRetention(ctx, now().UTC().UnixMilli())
		if err != nil {
			return
		}
		expired, err := st.RunUsageUTCRetention(ctx, now().UTC().UnixMilli())
		if err != nil {
			return
		}
		// Quota samples share the durable 1000-day UTC fact window. The store
		// API deletes one bounded batch per call; the existing serial drain
		// keeps calling until the backlog is empty.
		purged, err := st.PurgeQuotaSamplesBefore(ctx, now().UTC().Add(-time.Duration(store.UsageHistoryRetentionDays)*24*time.Hour))
		if err != nil || removed+pruned+expired+int(purged) == 0 {
			return
		}
		if svc != nil && removed+expired > 0 {
			svc.revalidateAfterRetention(ctx)
		}
		select {
		case <-ctx.Done():
			return
		default:
		}
	}
}

// completionPersistence adapts the completion queue's reviewed in-memory
// activity projection to the lifecycle contract. It is called only under the
// Gate mutex, which is the single Gate -> activityMu nesting.
func completionPersistence(q *store.CompletionQueue) func() lifecycle.PersistenceState {
	return func() lifecycle.PersistenceState {
		if q == nil {
			return lifecycle.PersistenceState{}
		}
		activity := q.Activity()
		return lifecycle.PersistenceState{Pending: activity.Pending, Degraded: activity.Degraded}
	}
}

// dataHandler is the thin inbound data HTTP edge. It enforces only transport
// and admission policy; all routing, credential, persistence and relay policy
// stays in the existing Dispatcher.
type dataHandler struct {
	activity          *ClientActivityCollector
	runtime           *session.Runtime
	hostPort          string
	token             string
	dispatcher        *Dispatcher
	limiter           *gateway.Limiter
	processCtx        context.Context
	telemetryDegraded func() bool
	strict            *strictselection.Authority
	managed           *managedselection.Authority

	// gate is the single admission and natural-idle boundary shared with the
	// lifecycle control surface. gateMu only protects lazy construction for
	// transport tests that build a bare handler; production assigns it before
	// serving. A zero gate keeps the reviewed HTTP edge usable in isolation.
	gateMu sync.Mutex
	gate   *lifecycle.Gate

	// joinMu/joinCond/active are resource-join bookkeeping only. Admission and
	// the idle decision live in Gate; this count exists so handler.drain can
	// affirmatively join every admitted dispatch (including one whose lease has
	// not yet been returned). leases pairs each accepted dispatch with exactly
	// one idempotent lifecycle lease.
	joinMu   sync.Mutex
	joinCond *sync.Cond
	active   int
	leases   []*lifecycle.Lease

	// drainCh is created with the admission Gate and closed exactly once when
	// this handler beginDrain runs. Queued requests select on it, so shutdown
	// never waits for their full queue bound. drainOnce keeps repeated
	// beginDrain calls (manual and automatic paths) from closing it twice.
	drainCh   chan struct{}
	drainOnce sync.Once

	// queueWait, when positive, replaces the fixed queue wait bound. It is a
	// narrow per-handler test hook; production leaves it zero.
	queueWait time.Duration

	// afterAdmission, when non-nil, runs after tryEnter and before the body is
	// read. It is a narrow per-handler test hook; production leaves it nil.
	afterAdmission func()

	// requestLimits, when positive, replaces the request chain bounds. It is a
	// narrow per-handler test hook; production leaves it zero.
	requestLimits requestbudget.Limits
}

func (h *dataHandler) admissionGate() *lifecycle.Gate {
	h.gateMu.Lock()
	defer h.gateMu.Unlock()
	h.initAdmissionLocked()
	return h.gate
}

// initAdmissionLocked creates the lazy Gate and drain wake channel together so
// every handler path sees both. It requires gateMu held.
func (h *dataHandler) initAdmissionLocked() {
	if h.drainCh == nil {
		h.drainCh = make(chan struct{})
	}
	if h.gate == nil {
		h.gate = lifecycle.NewGate(time.Now, nil, lifecycle.Startup{})
	}
}

// queueDrainSignal returns the handler-owned drain wake channel. It is safe to
// call concurrently with beginDrain.
func (h *dataHandler) queueDrainSignal() <-chan struct{} {
	h.gateMu.Lock()
	defer h.gateMu.Unlock()
	h.initAdmissionLocked()
	return h.drainCh
}

// queueDraining reports whether the handler-owned drain wake has fired without
// blocking. The admission Gate remains the authority for the phase.
func (h *dataHandler) queueDraining() bool {
	select {
	case <-h.queueDrainSignal():
		return true
	default:
		return false
	}
}

// wakeQueue closes the handler-owned drain wake channel exactly once. Queued
// requests select on it, so shutdown never waits for their full queue bound.
// beginDrain and the serveRuntime drain-decision path both call it.
func (h *dataHandler) wakeQueue() {
	h.gateMu.Lock()
	h.initAdmissionLocked()
	drain := h.drainCh
	h.gateMu.Unlock()
	h.drainOnce.Do(func() { close(drain) })
}

// beginDrain atomically closes admission for the shutdown path. The same Gate
// also arbitrates automatic idle stops; there is no second admission flag. The
// handler-owned wake channel closes before the Gate transition so no request
// that is already waiting can be granted a slot and dispatched during shutdown.
func (h *dataHandler) beginDrain() {
	h.wakeQueue()
	h.admissionGate().BeginDrain()
}

// tryEnter is the single dispatch admission point. The Gate decision and the
// join registration are ordered so a concurrent drain cannot observe zero while
// an accepted request is between admission and registration.
func (h *dataHandler) tryEnter() bool {
	gate := h.admissionGate()
	h.joinMu.Lock()
	defer h.joinMu.Unlock()
	lease, err := gate.Enter(lifecycle.Data)
	if err != nil {
		return false
	}
	if h.joinCond == nil {
		h.joinCond = sync.NewCond(&h.joinMu)
	}
	h.leases = append(h.leases, lease)
	h.active++
	return true
}

// leave ends exactly one admitted lease and records that its handler returned.
func (h *dataHandler) leave() {
	h.joinMu.Lock()
	defer h.joinMu.Unlock()
	if n := len(h.leases); n > 0 {
		lease := h.leases[n-1]
		h.leases = h.leases[:n-1]
		lease.End()
	}
	if h.active > 0 {
		h.active--
	}
	if h.active == 0 && h.joinCond != nil {
		h.joinCond.Broadcast()
	}
}

// drain blocks until every in-flight dispatch handler has exited. It has no
// deadline: safety and integrity beat returning while resources are active.
func (h *dataHandler) drain() {
	h.joinMu.Lock()
	if h.joinCond == nil {
		h.joinCond = sync.NewCond(&h.joinMu)
	}
	for h.active > 0 {
		h.joinCond.Wait()
	}
	h.joinMu.Unlock()
}

// ready reports local admission readiness atomically. It is safe under
// DecisionRW and never takes the Gate mutex. Telemetry degradation is
// display-only.
func (h *dataHandler) ready() bool {
	return h.admissionGate().Ready()
}

func (h *dataHandler) view() *configured.View {
	if h.runtime == nil {
		return nil
	}
	return h.runtime.Load()
}

func (h *dataHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	view := h.view()
	if view != nil && h.dispatcher != nil {
		rc, routeErr := configured.DataResource(r.RequestURI)
		modelRequest := routeErr == nil && rc.Resource != "models" || routeErr != nil && r.Method == http.MethodPost && r.RequestURI != dataHealthzPath
		if modelRequest {
			ctx, facts, finishLog := beginRequestLog(r.Context(), h.dispatcher.logger, "")
			defer finishLog()
			if routeErr == nil {
				facts.protocol = string(rc.Protocol)
				if facts.protocol == "" {
					facts.protocol = string(protocol.OpenAIChat)
				}
			}
			w = &requestLogWriter{ResponseWriter: w, facts: facts}
			r = r.WithContext(ctx)
		}
	}
	if !dataHostAllowed(r, h.hostPort) || !dataOriginAllowed(r, h.hostPort) {
		writeDataError(w, http.StatusForbidden, "forbidden", "the request host or origin is not allowed")
		return
	}
	h.serveConfigured(w, r, view)
}

// The configured edge consumes raw RequestURI after authentication, without a
// ServeMux, URL cleaning, redirects or a legacy/default route fallback.
func (h *dataHandler) serveConfigured(w http.ResponseWriter, r *http.Request, view *configured.View) {
	if r.RequestURI == dataHealthzPath {
		if r.Method != http.MethodGet {
			writeDataMethodNotAllowed(w, http.MethodGet)
			return
		}
		h.serveHealth(w)
		return
	}
	// Path syntax is safe to identify before authentication, but no business
	// body is read until dataCredential has accepted exactly one carrier.
	rc, routeErr := configured.DataResource(r.RequestURI)
	managedFrozen, authorized := h.authorizeData(r, rc)
	if !authorized {
		w.Header().Set("WWW-Authenticate", `Bearer realm="model-router"`)
		message := "a valid data token is required"
		if dataTokenAbsent(r.Header) {
			message = "no data token was sent; check the client's API key or token file reference"
		}
		writeDataErrorFor(w, rc.Protocol, http.StatusUnauthorized, "unauthorized", message)
		return
	}
	client, headerErr := parseClientHeader(r.Header)
	if headerErr != nil {
		writeDataErrorFor(w, rc.Protocol, 400, "client_header_invalid", "the client observation header is invalid")
		return
	}
	var ticket *ClientTicket
	if h.activity != nil {
		ticket = h.activity.ObserveStart(client)
		r = r.WithContext(context.WithValue(r.Context(), clientTicketKey{}, ticket))
		defer func() {
			outcome := "failed"
			if r.Context().Err() != nil {
				outcome = "cancelled"
			}
			if h.processCtx != nil && h.processCtx.Err() != nil {
				outcome = "interrupted"
			}
			ticket.Finish(outcome)
		}()
	}
	if view == nil {
		writeDataErrorFor(w, rc.Protocol, http.StatusServiceUnavailable, "router_unavailable", "the router core is unavailable")
		return
	}
	if routeErr != nil {
		writeConfiguredRouteError(w, routeErr)
		return
	}
	if rc.Resource == "models" {
		if r.Method != http.MethodGet {
			writeDataMethodNotAllowedFor(w, rc.Protocol, http.MethodGet)
			return
		}
		if !h.tryEnter() {
			writeDataErrorFor(w, rc.Protocol, http.StatusServiceUnavailable, "router_draining", "the router is shutting down")
			return
		}
		defer h.leave()
		ticket.Accept("", "")
		defer ticket.Finish("completed")
		w.Header().Set("Content-Type", "application/json")
		models := []any{}
		graph := view.Graph()
		for _, ep := range graph.Endpoints() {
			if !graph.ServesConversation(ep.ID) {
				continue
			}
			models = append(models, map[string]any{"id": ep.ID, "object": "model", "owned_by": "local", "limit": map[string]int64{"context": ep.Limit.Context, "output": ep.Limit.Output}})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"object": "list", "data": models})
		return
	}
	if r.Method != http.MethodPost {
		writeDataMethodNotAllowedFor(w, rc.Protocol, http.MethodPost)
		return
	}
	h.serveChatContext(w, r, &rc, managedFrozen)
}

func writeConfiguredRouteError(w http.ResponseWriter, err error) {
	var routeErr *configured.Error
	if errors.As(err, &routeErr) {
		switch routeErr.Code {
		case "invalid_path":
			writeDataError(w, http.StatusBadRequest, "invalid_path", "the request path is invalid")
			return
		case "not_found":
			writeDataError(w, http.StatusNotFound, "not_found", "the requested path is not available")
			return
		}
	}
	writeDataError(w, http.StatusInternalServerError, "internal_error", "an internal error occurred")
}

// serveHealth is unauthenticated but still Host/Origin checked above. It
// reports only liveness and local admission readiness, and answers 503 when
// admission is unavailable (draining).
func (h *dataHandler) serveHealth(w http.ResponseWriter) {
	ready := h.ready()
	status := http.StatusOK
	if !ready {
		status = http.StatusServiceUnavailable
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, `{"alive":true,"ready":`+strconv.FormatBool(ready)+`}`)
}

func (h *dataHandler) serveChatContext(w http.ResponseWriter, r *http.Request, rc *configured.RequestContext, managedFrozen *managedselection.Frozen) {
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		writeDataErrorFor(w, rc.Protocol, http.StatusUnsupportedMediaType, "unsupported_media_type", "Content-Type must be application/json")
		return
	}
	if status, code, message := protocolRequestHeaders(r, rc.Protocol); status != 0 {
		writeDataErrorFor(w, rc.Protocol, status, code, message)
		return
	}
	handle, strict, handleOK := strictExecutionHandle(r.Header)
	if managedFrozen != nil && strict {
		writeDataErrorFor(w, rc.Protocol, http.StatusBadRequest, "invalid_request", "a managed receipt and a strict handle cannot be combined")
		return
	}
	if strict && !handleOK {
		writeDataErrorFor(w, rc.Protocol, http.StatusBadRequest, "strict_handle_invalid", "the strict execution handle is invalid")
		return
	}
	if strict && (rc.Protocol != protocol.OpenAIChat && rc.Protocol != protocol.OpenAIResponses) {
		writeDataErrorFor(w, rc.Protocol, http.StatusBadRequest, "strict_unsupported", strictMessage("strict_unsupported"))
		return
	}
	if strict && h.strict == nil {
		writeDataErrorFor(w, rc.Protocol, http.StatusServiceUnavailable, "strict_unavailable", "strict selection is unavailable")
		return
	}
	bounds := h.requestBounds()
	if r.ContentLength > bounds.HardCapLimit() {
		writeDataErrorFor(w, rc.Protocol, http.StatusRequestEntityTooLarge, "request_too_large", "the request body is too large")
		return
	}
	// The request's shared byte reservation starts before the body is read and
	// is released exactly once after the whole dispatch, so admission, validation,
	// assembly, conversion and masking all charge one live-request budget.
	limits, hold := requestAdmission(bounds)
	defer hold.Release()
	// The business lease is acquired after cheap transport/auth/route rejection
	// and before the body is read, then held through limiter acquisition,
	// dispatch, response writing and completion enqueue.
	if !h.tryEnter() {
		writeDataErrorFor(w, rc.Protocol, http.StatusServiceUnavailable, "router_draining", "the router is shutting down")
		return
	}
	defer h.leave()
	if h.afterAdmission != nil {
		h.afterAdmission()
	}
	body, err := readAdmittedRequest(r.Body, r.ContentLength, limits, hold)
	if err != nil {
		status, code, message := requestReadRefusal(err)
		writeDataErrorFor(w, rc.Protocol, status, code, message)
		return
	}
	// Concurrency admission is after the body is read: the request first waits
	// for a global slot (bounded by the fixed wait), then dispatches. A queue
	// full, timeout, drain, or client cancellation exits without a request
	// record or an upstream attempt. Queue time is reported in the same request
	// log facts; it never touches the database or control surfaces.
	wait := h.queueWait
	if wait <= 0 {
		wait = gateway.QueueWaitTimeout
	}
	// A strict binding is a turn identity. These pre-dispatch queue terminals
	// run only after client authentication and a valid strict handle, so failing
	// the binding cannot be driven by an unauthenticated caller. An unknown
	// handle is a no-op inside Authority.Fail.
	failStrict := func(code string) {
		if strict && h.strict != nil {
			h.strict.Fail(handle, code)
		}
	}
	waited, acquireErr := h.limiter.Acquire(r.Context(), h.queueDrainSignal(), wait)
	if facts, ok := r.Context().Value(requestLogKey{}).(*requestFacts); ok {
		facts.queueWait = waited.Milliseconds()
	}
	if acquireErr != nil {
		switch {
		case errors.Is(acquireErr, gateway.ErrQueueFull), errors.Is(acquireErr, gateway.ErrQueueWaitTimeout):
			failStrict("router_busy")
			// Only the ordinary authenticated path is observed here. A strict
			// handle has its own binding, and a managed receipt is a separate
			// admission identity; neither is an ordinary request rejection.
			if !strict && managedFrozen == nil && h.dispatcher != nil {
				h.dispatcher.capturePrehistoryRejection("", http.StatusTooManyRequests)
			}
			writeDataErrorFor(w, rc.Protocol, http.StatusTooManyRequests, "router_busy", "too many concurrent requests")
		case errors.Is(acquireErr, gateway.ErrQueueDraining):
			failStrict("router_draining")
			writeDataErrorFor(w, rc.Protocol, http.StatusServiceUnavailable, "router_draining", "the router is shutting down")
		case errors.Is(acquireErr, context.Canceled), errors.Is(acquireErr, context.DeadlineExceeded):
			// The client is gone; there is no response to write and no request
			// row to create. The edge log still records the measured wait.
			failStrict("cancelled")
			if facts, ok := r.Context().Value(requestLogKey{}).(*requestFacts); ok {
				facts.status, facts.errorCode = "cancelled", "cancelled"
			}
		default:
			failStrict("internal_error")
			writeDataErrorFor(w, rc.Protocol, http.StatusInternalServerError, "internal_error", "an internal error occurred")
		}
		return
	}
	// A grant that raced the client's cancellation, the committed drain
	// decision, or this handler's own wake must be refunded without
	// dispatching. The admission Gate is the authority for the phase, so a
	// decision committed before handler.beginDrain is observed here even if the
	// wake channel is not yet closed. Dispatch would otherwise persist a request
	// row for a request that never legitimately reached an upstream.
	if r.Context().Err() != nil {
		failStrict("cancelled")
		h.limiter.Release()
		if facts, ok := r.Context().Value(requestLogKey{}).(*requestFacts); ok {
			facts.status, facts.errorCode = "cancelled", "cancelled"
		}
		return
	}
	if !h.ready() || h.queueDraining() {
		failStrict("router_draining")
		h.limiter.Release()
		writeDataErrorFor(w, rc.Protocol, http.StatusServiceUnavailable, "router_draining", "the router is shutting down")
		return
	}
	defer h.limiter.Release()

	// Derive the dispatch context directly from the process root so an
	// already-cancelled process parent is synchronously done before Dispatch.
	// The client request context is propagated into that child with AfterFunc.
	// The request's byte reservation rides every derived dispatch context, so
	// failover attempts, conversion and masking charge the same hold.
	root := requestbudget.WithLimits(r.Context(), limits)
	ctx := root
	if h.processCtx != nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithCancel(h.processCtx)
		ctx = requestbudget.WithLimits(ctx, requestbudget.LimitsFrom(root))
		if facts, ok := r.Context().Value(requestLogKey{}).(*requestFacts); ok {
			ctx = context.WithValue(ctx, requestLogKey{}, facts)
		}
		if ticket := clientTicket(r.Context()); ticket != nil {
			ctx = context.WithValue(ctx, clientTicketKey{}, ticket)
		}
		stop := context.AfterFunc(r.Context(), cancel)
		defer func() {
			stop()
			cancel()
		}()
	}
	ctx = f2bBindRequest(ctx, r)
	var dispatchErr error
	if managedFrozen != nil {
		dispatchErr = h.dispatcher.DispatchManaged(ctx, w, *rc, r.Header, json.RawMessage(body), *managedFrozen, h.managed)
	} else if strict {
		dispatchErr = h.dispatcher.DispatchStrict(ctx, w, *rc, r.Header, json.RawMessage(body), h.strict, handle)
	} else {
		dispatchErr = h.dispatcher.DispatchRequest(ctx, w, *rc, r.Header, json.RawMessage(body))
	}
	var appErr *Error
	if errors.As(dispatchErr, &appErr) && appErr.abortStream {
		// net/http closes HTTP/1 responses without a terminating chunk and
		// resets HTTP/2 streams. All dispatcher and handler cleanup still runs.
		panic(http.ErrAbortHandler)
	}
}

// authorizeData accepts exactly one valid data-token carrier for the identified
// entry. Bearer is universal; the protocol-native alternatives stay limited to
// their own generation paths. The control token is a different value and is
// rejected by the constant-time compare. A managed API receipt is a limited
// pairing identity: it is consumed exactly once here, on the real data edge,
// only on the known managed Responses entry (default) or the explicit Chat
// compatibility entry, and never becomes a control or scope capability. A
// subscription lease/permission value is never a receipt and therefore never
// authenticates this listener.
func (h *dataHandler) authorizeData(r *http.Request, rc configured.RequestContext) (*managedselection.Frozen, bool) {
	token, ok := dataCredential(r.Header, rc)
	if !ok || token == "" {
		return nil, false
	}
	if constantTimeEqual(token, h.token) {
		return nil, true
	}
	if h.managed == nil {
		return nil, false
	}
	if _, known := managedDataEdge(rc); !known {
		return nil, false
	}
	frozen, err := h.managed.ConsumeReceipt(token)
	if err != nil {
		return nil, false
	}
	return &frozen, true
}

// canonicalDataAddr accepts only the canonical IPv4 loopback host:port form.
func canonicalDataAddr(hostPort string) bool {
	host, portText, err := net.SplitHostPort(hostPort)
	if err != nil || host != "127.0.0.1" {
		return false
	}
	port, err := strconv.Atoi(portText)
	if err != nil || port < 1024 || port > 65535 {
		return false
	}
	return net.JoinHostPort(host, portText) == hostPort
}

// dataHostAllowed requires the exact configured Host.
func dataHostAllowed(r *http.Request, hostPort string) bool {
	return r.Host == hostPort
}

// dataOriginAllowed accepts no Origin, or exactly the same-origin value. A
// duplicated or cross-origin value is rejected; there is no CORS.
func dataOriginAllowed(r *http.Request, hostPort string) bool {
	values := r.Header.Values("Origin")
	if len(values) == 0 {
		return true
	}
	if len(values) != 1 {
		return false
	}
	return values[0] == "http://"+hostPort
}

// constantTimeEqual compares two secrets without leaking length through timing.
func constantTimeEqual(a, b string) bool {
	if len(a) == 0 || len(b) == 0 {
		return false
	}
	if len(a) != len(b) {
		_ = subtle.ConstantTimeCompare([]byte(a), []byte(a))
		return false
	}
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

// writeDataError writes the one bounded data-plane error shape. It never echoes
// a token, body or upstream value.
func writeDataError(w http.ResponseWriter, status int, code, message string) {
	if logged, ok := w.(*requestLogWriter); ok {
		logged.facts.errorCode = code
	}
	body, err := json.Marshal(map[string]any{
		"error": map[string]string{
			"message": message,
			"type":    "invalid_request_error",
			"code":    code,
		},
	})
	if err != nil {
		w.WriteHeader(status)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

// writeDataMethodNotAllowed answers a wrong method on a known route with the
// exact Allow header and no state change.
func writeDataMethodNotAllowed(w http.ResponseWriter, allow string) {
	w.Header().Set("Allow", allow)
	writeDataError(w, http.StatusMethodNotAllowed, "method_not_allowed", "the method is not allowed for this path")
}

func (r *serveRuntime) fail(code int, message string) int {
	fmt.Fprintf(r.stderr, "sluice: %s\n", message)
	return code
}

func (r *serveRuntime) failPlatform(err error) int {
	// Classify only the owned type, as cliEnv does. Never inspect foreign error
	// methods or forward Detail (which can include an untrusted path basename).
	if perr, ok := err.(*platform.Error); ok && perr != nil {
		reason := "the private state directory is unavailable"
		switch perr.Code {
		case platform.CodeUnsafePath:
			reason = "the state path must be a safe directory with safe regular files, not symlinks"
		case platform.CodeInsecurePermissions:
			reason = "state permissions or ownership are not private to the current user"
		case platform.CodeLocked:
			reason = "another router instance holds the state directory lock"
		case platform.CodeStateSecretMissing:
			reason = "an installation secret is missing or invalid; preserve the existing state and restore its original secrets"
		case platform.CodeFileExists:
			reason = "a state file already exists; preserve it rather than overwriting it"
		case platform.CodeFileTooLarge:
			reason = "a state file exceeds its supported size"
		}
		fmt.Fprintf(r.stderr, "sluice: %s: %s\n", boundedErrorDetail(perr.Code), reason)
		return ExitUnavailable
	}
	return r.fail(ExitUnavailable, "the private state directory is unavailable")
}

// mutationAcquirer binds one not-yet-published lifecycle Gate to the lease
// callback shared by model installation and every other mutation boundary.
// Privacy assembly runs before Gate publication, so a premature caller gets
// ErrNotReady rather than racing publication.
func mutationAcquirer(gate *atomic.Pointer[lifecycle.Gate]) func() (func(), error) {
	return func() (func(), error) {
		current := gate.Load()
		if current == nil {
			return nil, lifecycle.ErrNotReady
		}
		lease, err := current.Enter(lifecycle.Mutation)
		if err != nil {
			return nil, err
		}
		return lease.End, nil
	}
}

func (r *serveRuntime) failStore(err error) int {
	if serr, ok := err.(*store.Error); ok && serr != nil {
		reason := "the metadata store is unavailable"
		switch serr.Code {
		case store.CodeSchemaChecksumMismatch, store.CodeSchemaMalformed, store.CodeSchemaTooNew, store.CodeNotADatabase:
			reason = "the database schema or checksum is incompatible or corrupted (possibly from an older version); no supported in-place migration exists; preserve the existing state, or use a separate fresh state directory"
		}
		fmt.Fprintf(r.stderr, "sluice: %s: %s\n", boundedErrorDetail(serr.Code), reason)
		return ExitUnavailable
	}
	return r.fail(ExitUnavailable, "the metadata store is unavailable")
}
