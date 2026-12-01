package supervisor

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"sluice/internal/coreruntime"
	"sluice/internal/fixturecoord"
	"sluice/internal/lifecycle"
	"sluice/internal/platform"
)

const (
	// CommandAckBudget is the maximum time a mutating request may take before
	// its durable acceptance is acknowledged.
	CommandAckBudget = 3 * time.Second
	// ManagerManualWait is the manager's independent client-visible wait after a
	// manual stop signal. Core keeps its separate 30-second drain.
	ManagerManualWait = 40 * time.Second

	ResultCoreStopRequested       = "core_stop_requested"
	ResultCoreStopTimeout         = "core_stop_timeout"
	ResultCoreRestartTimeout      = "core_restart_timeout"
	ResultManagerRestartUnknown   = "manager_restart_unknown"
	ResultManagerHandoffCompleted = "manager_handoff_completed"
)

var (
	// ErrSocketActive reports an existing endpoint with a live owner.
	ErrSocketActive = errors.New("supervisor socket active")
	// ErrSocketUnsafe reports a socket path that is not a private socket owned
	// by this user and directory.
	ErrSocketUnsafe = errors.New("supervisor socket unsafe")
	// ErrTestModeRequired reports a test runtime without the explicit mode.
	ErrTestModeRequired = errors.New("supervisor test mode required")
	// ErrManagerClosed reports use after shutdown.
	ErrManagerClosed = errors.New("supervisor manager closed")
)

// managerAfterRequest is a deterministic drain-order seam. Production leaves it
// nil; tests observe the exact moment an admitted handler leaves the set.
var managerAfterRequest func(lifecycle.Request)

// managerHandleGate is a deterministic seam that can hold one admitted handler
// inside Handle. Production leaves it nil.
var managerHandleGate func(lifecycle.Request)

// managerAfterHandoffAccept is a deterministic seam that runs inside the accept
// arbitration boundary after the durable acceptance is committed. Production
// leaves it nil.
var managerAfterHandoffAccept func(*Server)

// ToolSpec is a fixed built-in tool execution. It never carries arbitrary argv
// or an executable path from IPC.
type ToolSpec struct {
	Kind        string
	Path        string
	ConfigPath  string
	StateDir    string
	CandidateID string
	Test        bool
}

// Options are explicit construction dependencies for Run and NewServer.
// Production callers set Paths, Build, ManagerIPC and inspect the verified
// manifest; tests may supply a Host, clock and ToolRunner.
type Options struct {
	Paths        platform.RuntimePaths
	Build        lifecycle.Build
	ManagerIPC   lifecycle.ManagerIPC
	Capabilities []string
	// ManagerPath is the absolute path of the private version copy this process
	// runs from. ManifestSHA256 is the SHA-256 of that copy's actual manifest
	// bytes and is set only when VerifyManagerCandidate ran, i.e. for a bound
	// handoff start; it is empty for an ordinary run that only used the existing
	// LoadCandidate check. Neither value is ever reported by a caller.
	// HandoffBinding is present only for a run started with a complete,
	// canonical handoff binding; nil means an ordinary run.
	ManagerPath         string
	ManifestSHA256      string
	HandoffBinding      *HandoffBinding
	Host                *ProcessHost
	Store               *JournalStore
	Now                 func() time.Time
	Log                 io.Writer
	Test                bool
	ToolRunner          func(context.Context, ToolSpec) error
	WaitExit            func(context.Context, lifecycle.Identity, time.Duration) (int, error)
	VerifyHandoffTarget func(string) error
	Ready               func()
	PeerUID             func(*net.UnixConn) (uint32, error)
	HandleDelay         time.Duration
}

// Server owns one manager arbitration view. It is deliberately separate from
// Run so tests and future hosts can invoke exactly one typed Handle.
type Server struct {
	opts     Options
	store    *JournalStore
	host     *ProcessHost
	now      func() time.Time
	log      *managerLog
	waitExit func(context.Context, lifecycle.Identity, time.Duration) (int, error)

	writeMu    sync.Mutex
	inflightMu sync.Mutex
	inflight   sync.WaitGroup
	closing    bool
	workers    sync.WaitGroup
	mu         sync.RWMutex
	journal    Journal
	engine     *engine

	reservedKind     string
	reservedID       lifecycle.OperationID
	capturedRegistry *platform.Instance
	capturedFormal   *platform.Instance

	// startupMu guards the single final startup decision. startupDone records
	// that this process already decided; a second pass is refused rather than
	// re-claiming or re-migrating. liveClaim is memory-only authority to finish
	// one handoff and exists only after this process persisted its own claim
	// while holding the real manager lock.
	startupMu   sync.Mutex
	startupDone bool
	liveClaim   *lifecycle.OperationID
	// managerLockHeld records that this exact process took the real manager
	// lock. Only Run sets it, immediately after AcquireManagerLockUntil
	// succeeds; it is never an Options field and never taken from the
	// environment or a caller. It gates the two same-ID abandoned commits that
	// the spec allows only for a proven lock holder.
	managerLockHeld bool

	ctx        context.Context
	cancel     context.CancelFunc
	done       chan struct{}
	doneOnce   sync.Once
	closeOnce  sync.Once
	stop       chan struct{}
	handoff    bool
	listener   net.Listener
	socketInfo os.FileInfo

	testHookHandoffLocked   func()
	testVerifyHandoffTarget func(string) error
	testStartCandidate      func(context.Context, string) error
	testReadCoreFacts       func(context.Context, string, string) (CoreFacts, error)
	testAfterRestartExit    func()
	testAutoPreflight       func()
	testProbeListener       func(string) (bool, error)
	testRestartBoundary     func(string)
	testRestartPlanVerify   func(context.Context, *manualRestartPlan, bool) error
	testRestartSourceEffect func(context.Context, manualRestartPlan) error
	testRuntimeObservation  *testRuntimeObserver
	fixtureSuccessorMu      sync.Mutex
	fixtureSuccessors       []*os.Process
	fixtureSuccessorStdio   []*retainedHostStdio
}

// probeListener reports whether one configured loopback listener accepts
// connections (or times out, which is conservatively busy). The package-test
// seam exists only to inject probe failures; production always uses the
// platform probe, and no environment variable can replace it.
func (s *Server) probeListener(addr string) (bool, error) {
	if s.testProbeListener != nil {
		return s.testProbeListener(addr)
	}
	return platform.TCPAddrListening(addr)
}

// NewServer loads the durable journal and constructs the arbitration view. It
// is deliberately passive: it neither repairs an uncertain publication nor
// performs manager recovery, handoff completion, journal writes or background
// work. Only the owner of the actual manager lock may decide what to do with
// the loaded state, through prepareStartup/completeHandoff/startBackground.
//
// A loaded coordination reservation is retained in memory so an unauthorized
// caller still sees the operation as busy; that reservation is evidence, not
// authority.
func NewServer(opts Options) (*Server, error) {
	if err := coreruntime.ValidateManagerRuntime(opts.Paths, opts.Test); err != nil {
		return nil, err
	}
	if opts.Paths.Root == "" || !filepath.IsAbs(opts.Paths.Root) ||
		filepath.Dir(opts.Paths.ManagerSocketPath) != opts.Paths.Root ||
		filepath.Base(opts.Paths.ManagerSocketPath) != platform.ManagerSocketName ||
		filepath.Dir(opts.Paths.ManagerStatePath) != opts.Paths.Root ||
		filepath.Base(opts.Paths.ManagerStatePath) != platform.ManagerStateName {
		return nil, platformError("platform_runtime_invalid")
	}
	if err := platform.VerifyRuntimeDir(opts.Paths.Root); err != nil {
		return nil, err
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Build.Validate() != nil {
		build, err := defaultManagerBuild()
		if err != nil {
			return nil, err
		}
		opts.Build = build
	}
	if opts.ManagerIPC.Validate() != nil {
		opts.ManagerIPC = lifecycle.ManagerIPC{Major: 1, Minor: 0}
	}
	if len(opts.Capabilities) == 0 {
		opts.Capabilities = append(lifecycle.CoreMaintenanceCapabilities(), lifecycle.CapabilityForceStop)
	}
	store := opts.Store
	if store == nil {
		var err error
		store, err = NewJournalStore(opts.Paths.ManagerStatePath)
		if err != nil {
			return nil, err
		}
	}
	journal, err := store.Load()
	if err != nil {
		return nil, err
	}
	host := opts.Host
	if host == nil {
		host, err = NewProcessHost(ProcessHostOptions{Now: opts.Now})
		if err != nil {
			return nil, err
		}
	}
	waitExit := opts.WaitExit
	if waitExit == nil {
		waitExit = host.WaitExit
	}
	serverCtx, cancel := context.WithCancel(context.Background())
	s := &Server{
		opts:                    opts,
		store:                   store,
		host:                    host,
		now:                     opts.Now,
		log:                     newManagerLog(opts.Paths.ManagerLogPath),
		waitExit:                waitExit,
		testVerifyHandoffTarget: opts.VerifyHandoffTarget,
		ctx:                     serverCtx,
		cancel:                  cancel,
		journal:                 journal,
		done:                    make(chan struct{}),
		stop:                    make(chan struct{}),
	}
	s.testRuntimeObservation = newTestRuntimeObserver(opts.Test, opts.Paths.Root)
	host.setTestRuntimeObserver(s.testRuntimeObservation)
	eng, err := newEngine(engineOptions{
		Paths: opts.Paths, Store: store, Host: host, Now: opts.Now, Test: opts.Test,
		Commit: s.engineCommit, Current: s.currentJournal, LogCode: s.logCode,
		Auto: s.tryAutoSchedule,
	})
	if err != nil {
		return nil, err
	}
	s.engine = eng
	// Passive construction: no recovery commit, no handoff completion, no
	// background writer. The loaded reservation, if any, is only kept as
	// admission evidence until a real lock owner decides.
	if s.journal.Execution != nil && s.journal.Execution.Coordination != nil {
		execution := *s.journal.Execution
		s.reserve(execution.Kind, execution.OperationID)
	}
	return s, nil
}

func defaultManagerBuild() (lifecycle.Build, error) {
	executable, err := os.Executable()
	if err != nil {
		return lifecycle.Build{}, err
	}
	f, err := os.Open(executable)
	if err != nil {
		return lifecycle.Build{}, err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return lifecycle.Build{}, err
	}
	raw := hex.EncodeToString(h.Sum(nil))
	build := lifecycle.Build{
		Version:      "dev",
		CodeSHA256:   raw,
		BinarySHA256: raw,
		BuildID:      "custom-" + raw,
	}
	if err := build.Validate(); err != nil {
		return lifecycle.Build{}, err
	}
	return build, nil
}

func platformError(code string) error {
	return &platform.Error{Code: code}
}

// Done closes exactly once when handoff has durably stopped the manager.
func (s *Server) Done() <-chan struct{} { return s.done }

// HandoffRequested reports a v1 handoff intent this live manager accepted. A
// loaded v1 pending handoff is not reported here: it is preserved and refused by
// the locked startup guard instead of being adopted as this process's intent.
func (s *Server) HandoffRequested() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.handoff
}

// Reserved reports the current single long-operation reservation (tests and
// status diagnostics only; it never contains request content).
func (s *Server) Reserved() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.reservedKind
}

func (s *Server) beginRequest() bool {
	s.inflightMu.Lock()
	defer s.inflightMu.Unlock()
	if s.closing {
		return false
	}
	s.inflight.Add(1)
	return true
}

func (s *Server) endRequest() { s.inflight.Done() }

func (s *Server) isClosing() bool {
	s.inflightMu.Lock()
	defer s.inflightMu.Unlock()
	return s.closing
}

func (s *Server) startWorker(fn func()) {
	s.workers.Add(1)
	go func() {
		defer s.workers.Done()
		fn()
	}()
}

// WaitWorkers waits for accepted background work and the reconciler to finish
// before a manager releases its lock. It does not cancel or replay work.
func (s *Server) WaitWorkers(ctx context.Context) error {
	done := make(chan struct{})
	go func() {
		s.workers.Wait()
		close(done)
	}()
	if ctx == nil {
		ctx = context.Background()
	}
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Close stops the reconciler and listener but never signals an owned Core.
func (s *Server) Close() error {
	s.closeOnce.Do(func() {
		s.inflightMu.Lock()
		s.closing = true
		s.inflightMu.Unlock()
		// Admitted handlers complete or observe closing at the same arbitration
		// boundary before the listener, manager lock or journal authority moves.
		s.inflight.Wait()
		if s.cancel != nil {
			s.cancel()
		}
		close(s.stop)
		s.mu.Lock()
		listener := s.listener
		s.listener = nil
		s.mu.Unlock()
		if listener != nil {
			_ = listener.Close()
		}
	})
	return nil
}

func (s *Server) closed() bool {
	s.mu.RLock()
	handoff := s.handoff
	s.mu.RUnlock()
	if handoff {
		return true
	}
	select {
	case <-s.stop:
		return true
	default:
		return false
	}
}

// Handle is the single typed arbitration entry point. It executes no request
// while holding a blocking journal read, and status/hello never wait for a
// serial external effect.
func (s *Server) Handle(ctx context.Context, req lifecycle.Request) lifecycle.Reply {
	if !s.beginRequest() {
		return errorReply(req, lifecycle.CodeIO, nil)
	}
	defer func() {
		s.endRequest()
		if managerAfterRequest != nil {
			// Deterministic seam for drain/join-order tests. It runs only after
			// this handler left the admitted set; production leaves it nil.
			managerAfterRequest(req)
		}
	}()
	if ctx == nil {
		ctx = context.Background()
	}
	if s.closed() {
		if replay, ok := s.closedReplay(req); ok {
			return replay
		}
		return errorReply(req, lifecycle.CodeIO, nil)
	}
	if managerHandleGate != nil {
		// Deterministic seam for drain-order tests. Production leaves it nil.
		managerHandleGate(req)
	}
	if s.opts.HandleDelay > 0 {
		select {
		case <-time.After(s.opts.HandleDelay):
		case <-ctx.Done():
			return errorReply(req, lifecycle.CodeIO, nil)
		}
	}
	switch req.Method {
	case lifecycle.MethodHello:
		return reply(req, &lifecycle.HelloResult{
			Kind:         lifecycle.ResultKindHello,
			ManagerBuild: s.opts.Build,
			ManagerIPC:   s.opts.ManagerIPC,
			Capabilities: s.advertisedCapabilities(),
		})
	case lifecycle.MethodStatus:
		return reply(req, &lifecycle.StatusResult{Kind: lifecycle.ResultKindStatus, Status: s.status()})
	case lifecycle.MethodPrepareCandidate:
		return s.handlePrepare(ctx, req)
	case lifecycle.MethodScheduleIdleRestart:
		return s.handleSchedule(ctx, req)
	case lifecycle.MethodConfigureTarget:
		return s.handleConfigure(ctx, req)
	case lifecycle.MethodRunTool:
		return s.handleRunTool(ctx, req)
	case lifecycle.MethodStart:
		return s.handleStart(ctx, req)
	case lifecycle.MethodStop:
		return s.handleStop(ctx, req)
	case lifecycle.MethodRestartNow:
		return s.handleRestart(ctx, req)
	case lifecycle.MethodForceStop:
		return s.handleForce(ctx, req)
	case lifecycle.MethodCancelIdleRestart:
		return s.handleCancel(ctx, req)
	case lifecycle.MethodSetAutoPolicy:
		return s.handleAutoPolicy(ctx, req)
	case lifecycle.MethodHandoffManager:
		return s.handleHandoff(ctx, req)
	case lifecycle.MethodRegisterCustom:
		return s.handleRegisterCustom(req)
	case lifecycle.MethodOperationResult:
		return s.handleOperationResult(req)
	case lifecycle.MethodHandoffManagerV2:
		return s.handleHandoffV2Context(ctx, req)
	default:
		return errorReply(req, lifecycle.CodeUnsupported, nil)
	}
}

// handleHandoffV2 accepts one v2 handoff for the exact successor the caller
// verified, freezes the complete durable binding, closes mutation admission and
// stops background writers in the same arbitration boundary, and then lets the
// existing exit path stop the serve loop. It never spawns, never releases the
// lock, and never signals Core from here: the ordered predecessor exit owns
// those steps.
func (s *Server) handleHandoffV2(req lifecycle.Request) lifecycle.Reply {
	return s.handleHandoffV2Context(context.Background(), req)
}
func (s *Server) handleHandoffV2Context(ctx context.Context, req lifecycle.Request) lifecycle.Reply {
	payload, ok := req.Payload.(*lifecycle.HandoffManagerV2Payload)
	if !ok || req.ExpectedRevision == nil || payload.Validate() != nil {
		return errorReply(req, lifecycle.CodeInvalidRequest, nil)
	}
	if !s.supportsHandoffClaim() {
		return errorReply(req, lifecycle.CodeUnsupported, nil)
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	// Retained-ID arbitration runs before the closed-mutation rejection. A
	// duplicate that passed Handle's earlier closed check can reach this point
	// after an earlier acceptance already closed admission; it must still get
	// its original ACK (or request_id_conflict for another round) instead of
	// transaction_busy. precheck is a pure journal lookup, so no eligibility or
	// input I/O is read before the retained decision.
	if dedup := s.precheck(req); dedup != nil {
		return *dedup
	}
	if admission := s.mutationAdmission(req); admission != nil {
		return *admission
	}
	if status := s.revisionConflict(req); status != nil {
		return errorReply(req, lifecycle.CodeRevisionConflict, status)
	}
	if !s.lockHeld() {
		// Only the actual manager-lock holder may accept a handoff: the exit
		// path that spawns the successor must still own the lock.
		return errorReply(req, lifecycle.CodeTransactionBusy, nil)
	}
	journal := s.currentJournal()
	if journal.Version != JournalVersionV2 || journal.Execution != nil ||
		journal.ManualStop != nil || (journal.Job != nil && !isTerminalJob(journal.Job.State)) ||
		(s.reservation() != "" && s.reservation() != lifecycle.MethodHandoffManagerV2) {
		return errorReply(req, lifecycle.CodeTransactionBusy, nil)
	}
	// The caller names a candidate; this manager reads the actual private copy
	// and derives the frozen build plus manifest digest itself. A custom,
	// ineligible or incomplete copy is refused before any journal write.
	path, err := coreruntime.CoreExecutablePath(filepath.Join(s.opts.Paths.VersionsDir, payload.CandidateID))
	if err != nil {
		return errorReply(req, lifecycle.CodeInvalidRequest, nil)
	}
	verified, _, manifestSHA, err := VerifyManagerCandidate(s.opts.Paths, path)
	if err != nil || verified.Build != payload.SuccessorBuild {
		return errorReply(req, lifecycle.CodeInvalidRequest, nil)
	}
	binding := &lifecycle.HandoffOperationBinding{
		Kind:           "handoff",
		CandidateID:    verified.CandidateID,
		SuccessorBuild: verified.Build,
		ManifestSHA256: manifestSHA,
	}
	digest := requestDigest(req)
	receipt := lifecycle.CommandReceipt{ID: req.ID, RequestDigest: digest, State: lifecycle.CommandStateAccepted}
	next, _, err := s.commitContext(ctx, AcceptCoordinationEvent{
		ExpectedRevision: *req.ExpectedRevision,
		Receipt:          receipt,
		Method:           lifecycle.MethodHandoffManagerV2,
		Binding:          binding,
	})
	if err != nil {
		return s.errorFromCommit(req, err)
	}
	// The durable acceptance and the admission closure share this writeMu
	// boundary: after the commit no other mutation can begin, and no background
	// writer may publish another journal revision before the successor spawns.
	s.reserve(lifecycle.MethodHandoffManagerV2, req.ID)
	s.mu.Lock()
	s.handoff = true
	s.mu.Unlock()
	s.doneOnce.Do(func() { close(s.done) })
	s.logCode("manager_handoff_v2_accepted")
	// The acceptance commit, the closed mutation admission and the stopped
	// background writers are one arbitration boundary. The seam observes that
	// state from inside the boundary before any competing request can run.
	if managerAfterHandoffAccept != nil {
		managerAfterHandoffAccept(s)
	}
	return reply(req, &lifecycle.CommandAccepted{Kind: lifecycle.ResultKindAccepted, OperationID: req.ID, AcceptedRevision: next.Revision})
}

func reply(req lifecycle.Request, result lifecycle.Result) lifecycle.Reply {
	return lifecycle.Reply{V: lifecycle.ProtocolVersion, ID: req.ID, Result: result, Error: nil}
}

func errorReply(req lifecycle.Request, code string, status *lifecycle.ManagerStatus) lifecycle.Reply {
	return lifecycle.Reply{V: lifecycle.ProtocolVersion, ID: req.ID, Result: nil, Error: &lifecycle.ReplyError{Code: code, CurrentStatus: status}}
}

func (s *Server) closedReplay(req lifecycle.Request) (lifecycle.Reply, bool) {
	s.mu.RLock()
	journal := cloneJournal(s.journal)
	s.mu.RUnlock()
	receipt, found, err := lookupRetained(journal, req.ID)
	if err != nil {
		return errorReply(req, lifecycle.CodeRequestIDConflict, nil), true
	}
	if !found {
		return lifecycle.Reply{}, false
	}
	if receipt.RequestDigest != requestDigest(req) {
		return errorReply(req, lifecycle.CodeRequestIDConflict, nil), true
	}
	return reply(req, &lifecycle.CommandAccepted{Kind: lifecycle.ResultKindAccepted, OperationID: req.ID, AcceptedRevision: receipt.AcceptedRevision}), true
}

func launchTargetEqual(left, right lifecycle.LaunchTarget) bool {
	return left.ConfigPath == right.ConfigPath && left.StateDir == right.StateDir &&
		left.Source == right.Source && left.CandidateID == right.CandidateID
}

// authorizeTargetTransfer arbitrates a configure target against authoritative
// ownership at the writeMu commit boundary. External process appearance is not
// journal-revisioned, so neither a prior status observation nor target equality
// alone is trusted: the current target, the external/unknown ownership
// evidence, and the proposed target paths are all re-observed here. The only
// external target transfer admitted is the first exact adoption of an already
// verified instance at the same identity and paths. Once any target exists,
// config/state changes are not authorized while an external or unknown Core may
// be live; a restart candidate transition belongs to the manual restart stopped
// boundary instead.
func (s *Server) authorizeTargetTransfer(req lifecycle.Request, next lifecycle.LaunchTarget) bool {
	current := s.journal.LaunchTarget
	if current != nil && launchTargetEqual(*current, next) {
		return true
	}
	if s.host.LiveObservation().State == ObservationRunning {
		return false
	}
	external, uncertain := s.externalInstance()
	if uncertain {
		if current != nil || external.Validate() != nil || req.ExpectedCore == nil || *req.ExpectedCore != external {
			return false
		}
	}
	// Reprobes under the same boundary close the external appearance window:
	// an instance may run at the proposed config/state without a registry file
	// and without any journal revision change.
	probeCtx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	facts, factsErr := ReadCoreFacts(probeCtx, next.ConfigPath, next.StateDir)
	cancel()
	if factsErr == nil {
		// A successful read of a live/transitional instance is ownership, not
		// absence. Only an exact running identity may be adopted initially.
		if facts.Phase != lifecycle.PhaseRunning || current != nil ||
			req.ExpectedCore == nil || facts.Identity != *req.ExpectedCore ||
			uncertain && facts.Identity != external {
			return false
		}
		return true
	}
	// A failed lifecycle probe is not evidence that the proposed target is
	// free. The only exception is the initial exact adoption of a registered
	// legacy C8 Core, authenticated through its snapshot identity and captured
	// paths without granting lifecycle/idle/force capability.
	if current == nil && uncertain && req.ExpectedCore != nil && *req.ExpectedCore == external {
		adoptCtx, adoptCancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		adopted := s.authorizeLegacyAdoption(adoptCtx, next, external)
		adoptCancel()
		if adopted {
			return true
		}
	}
	if uncertain {
		return false
	}
	return s.targetProvenFree(next)
}

// authorizeLegacyAdoption authenticates an initial legacy C8 target through the
// same registry, private config/token and bounded snapshot read used by manual
// control. It grants no automatic, idle-stop or force capability.
func (s *Server) authorizeLegacyAdoption(ctx context.Context, next lifecycle.LaunchTarget, external lifecycle.Identity) bool {
	instance, err := s.registryInstance()
	if err != nil || instance.Test != s.opts.Test {
		return false
	}
	identity := lifecycle.Identity{PID: uint32(instance.PID), StartedAt: instance.StartedAt}
	if identity.Validate() != nil || identity != external ||
		filepath.Clean(instance.StateDir) != filepath.Clean(next.StateDir) {
		return false
	}
	snapshot, err := ReadCoreSnapshotFacts(ctx, next.ConfigPath, next.StateDir, external)
	if err != nil || snapshot.Identity != external || snapshot.State != "running" ||
		filepath.Clean(snapshot.ConfigPath) != filepath.Clean(next.ConfigPath) ||
		snapshot.ControlAddr != instance.ControlAddr || snapshot.DataAddr != instance.DataAddr {
		return false
	}
	return true
}

// registryInstance reads the same formal/test registry authority that external
// manual control uses.
func (s *Server) registryInstance() (platform.Instance, error) {
	if s.opts.Test {
		return platform.ReadTestInstance(s.opts.Paths.Root)
	}
	return platform.ReadInstance()
}

// targetProvenFree closes the failed-probe fail-open: a proposed target is free
// only when no configured listener accepts/times out and its state lock is
// acquirable (or the state directory does not exist yet). A missing or
// parse-invalid config cannot itself be a running Core; ownership still
// requires the state lock, so live or unknown ownership is never inferred as
// absence.
func (s *Server) targetProvenFree(next lifecycle.LaunchTarget) bool {
	// Listener evidence is only usable when the proposed config parses. An
	// absent or not-yet-valid target config cannot itself be a running Core;
	// the state lock below is still the ownership proof.
	controlAddr, dataAddr, addrErr := ReadCoreConfigAddrs(next.ConfigPath)
	if addrErr == nil {
		for _, addr := range []string{controlAddr, dataAddr} {
			// Only a nil probe error and an unconnected loopback address prove
			// the port free. Any error (EPERM/EACCES/timeout/unknown) is not
			// evidence of absence, so the target stays unproven and the state
			// lock below is never reached.
			listening, probeErr := s.probeListener(addr)
			if probeErr != nil || listening {
				return false
			}
		}
	}
	if _, statErr := os.Stat(next.StateDir); errors.Is(statErr, os.ErrNotExist) {
		return true
	} else if statErr != nil {
		return false
	}
	release, err := platform.AcquireLock(next.StateDir)
	if err != nil {
		return false
	}
	if release() != nil {
		return false
	}
	return true
}

func (s *Server) status() lifecycle.ManagerStatus {
	s.mu.RLock()
	journal := cloneJournal(s.journal)
	reserved := s.reservedKind
	s.mu.RUnlock()
	status := lifecycle.ManagerStatus{
		Revision:          journal.Revision,
		ManagerBuild:      s.opts.Build,
		Core:              lifecycle.CoreStatus{State: lifecycle.CoreAbsent},
		LaunchTarget:      cloneLaunchTarget(journal.LaunchTarget),
		RecentCommands:    append([]lifecycle.CommandReceipt{}, journal.RecentCommands...),
		AutoPolicy:        journal.AutoPolicy,
		SkippedCandidates: append([]string{}, journal.SkippedCandidates...),
	}
	observation := s.host.LiveObservation()
	if observation.State == ObservationRunning && observation.Identity != nil {
		identity := *observation.Identity
		status.Core = lifecycle.CoreStatus{State: lifecycle.CoreVerified, Identity: &identity, Build: cloneBuild(observation.Build)}
		if observation.Build.Validate() != nil {
			status.Core = lifecycle.CoreStatus{State: lifecycle.CoreUnverified, Identity: &identity}
		}
	} else if observation.State == ObservationRunning {
		status.Core = lifecycle.CoreStatus{State: lifecycle.CoreUnverified}
	} else if identity, uncertain := s.externalInstance(); uncertain {
		status.Core = lifecycle.CoreStatus{State: lifecycle.CoreUnverified}
		if identity.Validate() == nil {
			status.Core.Identity = &identity
		}
	} else if journal.ManualStop != nil || journal.LaunchTarget != nil || journal.Job != nil {
		status.Core = lifecycle.CoreStatus{State: lifecycle.CoreUnverified}
	}
	if journal.Candidate != nil {
		status.Candidate = &lifecycle.CandidateStatus{
			CandidateID:   journal.Candidate.CandidateID,
			Build:         journal.Candidate.Build,
			SourceBuildID: journal.Candidate.SourceBuildID,
			State:         "prepared",
		}
	}
	if journal.Job != nil {
		code := journal.Job.ResultCode
		var codePtr *string
		if code != "" {
			codePtr = &code
		}
		status.Job = &lifecycle.JobStatus{OperationID: journal.Job.OperationID, Kind: journal.Job.Kind, State: string(journal.Job.State), ResultCode: codePtr}
	}
	if journal.ManualStop != nil {
		status.ManualStop = s.manualStopStatus(journal.ManualStop, reserved)
	}
	return status
}

func (s *Server) manualStopStatus(manual *ManualStop, reserved string) *lifecycle.ManualStopStatus {
	out := &lifecycle.ManualStopStatus{
		OperationID: manual.OperationID,
		Core:        manual.Core,
		Force:       lifecycle.ForceAvailability{Kind: lifecycle.ForceBlocked, Code: lifecycle.CodeCoreNotOwned},
	}
	if manual.Recovered {
		return out
	}
	elapsed, ok := s.host.StopElapsed(manual.OperationID, manual.Core)
	if ok {
		ms := uint64(elapsed / time.Millisecond)
		out.StopElapsedMS = &ms
	}
	out.Force = s.forceAvailability(manual, reserved)
	return out
}

func (s *Server) forceAvailability(manual *ManualStop, reserved string) lifecycle.ForceAvailability {
	blocked := func(code string) lifecycle.ForceAvailability {
		return lifecycle.ForceAvailability{Kind: lifecycle.ForceBlocked, Code: code}
	}
	if manual.Recovered {
		return blocked(lifecycle.CodeCoreNotOwned)
	}
	live, liveOK := s.host.LiveIdentity()
	if !liveOK || live != manual.Core {
		return blocked(lifecycle.CodeCoreNotOwned)
	}
	if attempt := manual.ForceAttempt; attempt != nil {
		if attempt.Receipt.State == lifecycle.CommandStateAccepted || !attempt.NotSent ||
			attempt.Receipt.State != lifecycle.CommandFailed {
			return blocked(lifecycle.CodeCoreForceAlreadyRequested)
		}
	}
	elapsed, owned, err := s.host.ForceEligibility(manual.OperationID, manual.Core)
	if err != nil {
		if errors.Is(err, ErrChildExited) {
			return blocked(lifecycle.CodeCoreNotOwned)
		}
		if errors.Is(err, ErrStopNotCurrent) {
			return blocked(lifecycle.CodeCoreStopUnverified)
		}
		return blocked(lifecycle.CodeIO)
	}
	if !owned {
		return blocked(lifecycle.CodeCoreStopUnverified)
	}
	if elapsed < ForceMinElapsed {
		return blocked(lifecycle.CodeCoreForceEarly)
	}
	if reserved != "" && reserved != lifecycle.MethodStop && reserved != lifecycle.MethodRestartNow {
		return blocked(lifecycle.CodeTransactionBusy)
	}
	return lifecycle.ForceAvailability{Kind: lifecycle.ForceEligible}
}

func (s *Server) admissionClosed() bool {
	select {
	case <-s.stop:
		return true
	default:
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.handoff
}

func (s *Server) mutationAdmission(req lifecycle.Request) *lifecycle.Reply {
	if s.isClosing() || s.admissionClosed() {
		reply := errorReply(req, lifecycle.CodeTransactionBusy, nil)
		return &reply
	}
	return nil
}

func (s *Server) handleConfigure(ctx context.Context, req lifecycle.Request) lifecycle.Reply {
	payload, ok := req.Payload.(*lifecycle.ConfigureTargetPayload)
	if !ok || req.ExpectedRevision == nil || payload.Source == "" || payload.CandidateID == "" ||
		!filepath.IsAbs(payload.ConfigPath) || !filepath.IsAbs(payload.StateDir) || !codeToken(payload.CandidateID) {
		return errorReply(req, lifecycle.CodeInvalidRequest, nil)
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if admission := s.mutationAdmission(req); admission != nil {
		return *admission
	}
	if dedup := s.precheck(req); dedup != nil {
		return *dedup
	}
	if status := s.revisionConflict(req); status != nil {
		return errorReply(req, lifecycle.CodeRevisionConflict, status)
	}
	if s.reservation() != "" || s.journal.ManualStop != nil || s.journal.Execution != nil ||
		s.journal.Job != nil && !isTerminalJob(s.journal.Job.State) {
		return errorReply(req, lifecycle.CodeTransactionBusy, nil)
	}
	nextTarget := lifecycle.LaunchTarget{
		ConfigPath: payload.ConfigPath, StateDir: payload.StateDir,
		Source: payload.Source, CandidateID: payload.CandidateID,
	}
	// Cross-GUI target protection is arbitrated under writeMu. The observation
	// and the journal commit share one critical section; no earlier native
	// status check can authorize a path change on its own.
	if !s.authorizeTargetTransfer(req, nextTarget) {
		return errorReply(req, lifecycle.CodeTransactionBusy, nil)
	}
	receipt := lifecycle.CommandReceipt{ID: req.ID, RequestDigest: requestDigest(req), State: lifecycle.CommandCompleted}
	event := CommandAcceptanceEvent{
		ExpectedRevision: *req.ExpectedRevision,
		Receipt:          receipt,
		Intent: ConfigureTargetEvent{
			ExpectedRevision: *req.ExpectedRevision,
			LaunchTarget:     nextTarget,
		},
	}
	next, _, err := s.commitContext(ctx, event)
	if err != nil {
		return s.errorFromCommit(req, err)
	}
	s.logCode("configure_target_accepted")
	return reply(req, &lifecycle.CommandAccepted{Kind: lifecycle.ResultKindAccepted, OperationID: req.ID, AcceptedRevision: next.Revision})
}

func (s *Server) handleRunTool(ctx context.Context, req lifecycle.Request) lifecycle.Reply {
	payload, ok := req.Payload.(*lifecycle.RunToolPayload)
	if !ok || req.ExpectedRevision == nil || payload.CandidateID == "" {
		return errorReply(req, lifecycle.CodeInvalidRequest, nil)
	}
	if payload.Kind != "init" && payload.Kind != "migrate" {
		return errorReply(req, lifecycle.CodeInvalidRequest, nil)
	}
	if s.opts.ToolRunner == nil && !verifiedExecSupported {
		return errorReply(req, lifecycle.CodeUnsupported, nil)
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if admission := s.mutationAdmission(req); admission != nil {
		return *admission
	}
	if dedup := s.precheck(req); dedup != nil {
		return *dedup
	}
	if status := s.revisionConflict(req); status != nil {
		return errorReply(req, lifecycle.CodeRevisionConflict, status)
	}
	if s.reservation() != "" {
		return errorReply(req, lifecycle.CodeTransactionBusy, nil)
	}
	receipt := lifecycle.CommandReceipt{ID: req.ID, RequestDigest: requestDigest(req), State: lifecycle.CommandStateAccepted}
	event := CommandAcceptanceEvent{
		ExpectedRevision: *req.ExpectedRevision,
		Receipt:          receipt,
		Intent: ReservationEvent{
			ExpectedRevision: *req.ExpectedRevision, OperationID: req.ID,
			Kind: lifecycle.MethodRunTool, ToolKind: payload.Kind, CandidateID: payload.CandidateID,
			ConfigPath: s.launchConfigPath(), StateDir: s.launchStateDir(),
		},
	}
	next, _, err := s.commitContext(ctx, event)
	if err != nil {
		return s.errorFromCommit(req, err)
	}
	s.reserve(lifecycle.MethodRunTool, req.ID)
	journal := s.currentJournal()
	spec := ToolSpec{Kind: payload.Kind, CandidateID: payload.CandidateID, Test: s.opts.Test}
	if journal.LaunchTarget != nil {
		spec.ConfigPath = journal.LaunchTarget.ConfigPath
		spec.StateDir = journal.LaunchTarget.StateDir
	}
	s.startWorker(func() { s.runTool(req.ID, receipt.RequestDigest, spec) })
	return reply(req, &lifecycle.CommandAccepted{Kind: lifecycle.ResultKindAccepted, OperationID: req.ID, AcceptedRevision: next.Revision})
}

func (s *Server) handleStart(ctx context.Context, req lifecycle.Request) lifecycle.Reply {
	payload, ok := req.Payload.(*lifecycle.StartPayload)
	if !ok || req.ExpectedRevision == nil || payload.CandidateID == "" {
		return errorReply(req, lifecycle.CodeInvalidRequest, nil)
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if admission := s.mutationAdmission(req); admission != nil {
		return *admission
	}
	if dedup := s.precheck(req); dedup != nil {
		return *dedup
	}
	if status := s.revisionConflict(req); status != nil {
		return errorReply(req, lifecycle.CodeRevisionConflict, status)
	}
	if s.reservation() != "" || s.journal.ManualStop != nil || s.journal.Job != nil && !isTerminalJob(s.journal.Job.State) {
		return errorReply(req, lifecycle.CodeTransactionBusy, nil)
	}
	if observation := s.host.LiveObservation(); observation.State == ObservationRunning {
		return errorReply(req, lifecycle.CodeCoreNotOwned, nil)
	}
	if _, uncertain := s.externalInstance(); uncertain {
		return errorReply(req, lifecycle.CodeCoreNotOwned, nil)
	}
	if s.journal.LaunchTarget == nil || s.journal.LaunchTarget.CandidateID != payload.CandidateID {
		return errorReply(req, lifecycle.CodeInvalidRequest, nil)
	}
	receipt := lifecycle.CommandReceipt{ID: req.ID, RequestDigest: requestDigest(req), State: lifecycle.CommandStateAccepted}
	event := CommandAcceptanceEvent{
		ExpectedRevision: *req.ExpectedRevision,
		Receipt:          receipt,
		Intent: ReservationEvent{
			ExpectedRevision: *req.ExpectedRevision, OperationID: req.ID,
			Kind: lifecycle.MethodStart, CandidateID: payload.CandidateID,
			ConfigPath: s.launchConfigPath(), StateDir: s.launchStateDir(),
		},
	}
	next, _, err := s.commitContext(ctx, event)
	if err != nil {
		return s.errorFromCommit(req, err)
	}
	s.reserve(lifecycle.MethodStart, req.ID)
	s.startWorker(func() { s.runStart(context.Background(), req.ID, receipt.RequestDigest, payload.CandidateID, false) })
	return reply(req, &lifecycle.CommandAccepted{Kind: lifecycle.ResultKindAccepted, OperationID: req.ID, AcceptedRevision: next.Revision})
}

// manualRestartPlan is authority for one live handler/worker only. A loaded
// journal cannot reconstruct it after manager loss. All expensive verification
// happens outside writeMu, against these exact files and launch paths.
type manualRestartVersion struct {
	candidate      coreruntime.Candidate
	manifest       coreruntime.Manifest
	manifestSHA256 string
}

type manualRestartPlan struct {
	id             lifecycle.OperationID
	digest         string
	core           lifecycle.Identity
	owned          bool
	launch         lifecycle.LaunchTarget
	source, target manualRestartVersion
	facts          CoreFacts
	configSHA256   string
	stateDirectory os.FileInfo
}

// A private custom manifest describes staging metadata (Version="custom").
// Runtime facts keep the executable's full embedded version/commit. Only the
// established exact custom byte mapping may bridge those honest identities;
// facts themselves remain frozen and are never replaced with metadata.
func (p *manualRestartPlan) sameRuntimeBytes() bool {
	return p.source.candidate.Build == p.target.candidate.Build &&
		candidateFactsMatch(p.source.candidate.Build, p.facts.Build)
}

func loadManualRestartVersion(path string) (manualRestartVersion, error) {
	manifestPath := filepath.Join(filepath.Dir(path), platform.RuntimeManifestName)
	before, err := platform.ReadPrivateFile(manifestPath, 64<<10)
	if err != nil {
		return manualRestartVersion{}, ErrProcessNotVerified
	}
	candidate, _, err := coreruntime.LoadCandidate(path)
	if err != nil {
		return manualRestartVersion{}, err
	}
	after, err := platform.ReadPrivateFile(manifestPath, 64<<10)
	if err != nil || string(before) != string(after) {
		return manualRestartVersion{}, ErrProcessNotVerified
	}
	// The manifest used as policy authority must come from the exact bytes
	// being frozen, even if an external writer briefly changed metadata during
	// LoadCandidate's independent byte verification.
	manifest, err := coreruntime.DecodeRuntimeManifest(after, path)
	if err != nil || manifest.Build != candidate.Build || manifest.Formats != candidate.Formats || manifest.AutoEligible != candidate.AutoEligible {
		return manualRestartVersion{}, ErrProcessNotVerified
	}
	// Pairing/capabilities are not part of Build. Freeze the complete manifest
	// bytes as well, so a same-Build metadata substitution cannot grant authority.
	sum := sha256.Sum256(after)
	return manualRestartVersion{candidate: candidate, manifest: manifest, manifestSHA256: hex.EncodeToString(sum[:])}, nil
}

// restartArbitrationLocked preserves the ordinary command ordering without
// loading files, taking the host process mutex or probing an external Core.
// Revision-conflict status is rendered by the caller after releasing writeMu.
func (s *Server) restartArbitrationLocked(req lifecycle.Request) (*lifecycle.Reply, Journal, bool) {
	if admission := s.mutationAdmission(req); admission != nil {
		return admission, Journal{}, false
	}
	if dedup := s.precheck(req); dedup != nil {
		return dedup, Journal{}, false
	}
	j := s.currentJournal()
	fail := func(code string) (*lifecycle.Reply, Journal, bool) {
		r := errorReply(req, code, nil)
		return &r, Journal{}, false
	}
	if *req.ExpectedRevision != j.Revision {
		return fail(lifecycle.CodeRevisionConflict)
	}
	if s.reservation() != "" || j.ManualStop != nil {
		return fail(lifecycle.CodeTransactionBusy)
	}
	if j.Job != nil && !isTerminalJob(j.Job.State) && !(j.Job.State == StateWaitingIdle && j.Job.Source.Identity == *req.ExpectedCore) {
		return fail(lifecycle.CodeTransactionBusy)
	}
	observation := s.host.LiveObservation()
	if observation.State == ObservationRunning {
		if !observation.Verified || observation.Identity == nil {
			return fail(lifecycle.CodeCoreIdentityUnverified)
		}
		if *observation.Identity != *req.ExpectedCore {
			return fail(lifecycle.CodeCoreIdentityMismatch)
		}
		return nil, j, true
	}
	return nil, j, false
}

func (s *Server) restartArbitrationReply(req lifecycle.Request, r *lifecycle.Reply) lifecycle.Reply {
	if r.Error != nil && r.Error.Code == lifecycle.CodeRevisionConflict {
		status := s.status()
		return errorReply(req, lifecycle.CodeRevisionConflict, &status)
	}
	return *r
}

func (s *Server) buildManualRestartPlan(ctx context.Context, req lifecycle.Request, j Journal, owned bool, candidateID string) (manualRestartPlan, error) {
	p := manualRestartPlan{id: req.ID, digest: requestDigest(req), core: *req.ExpectedCore, owned: owned}
	if j.LaunchTarget == nil || j.LaunchTarget.ConfigPath == "" || j.LaunchTarget.StateDir == "" || !codeToken(candidateID) {
		return p, ErrCoreFactsUnavailable
	}
	p.launch = *j.LaunchTarget
	if !owned {
		identity, uncertain := s.externalInstance()
		if !uncertain || identity.Validate() != nil {
			return p, ErrCoreFactsUnavailable
		}
		if identity != p.core {
			return p, ErrCoreIdentityMismatch
		}
	}
	targetPath, err := coreruntime.CoreExecutablePath(filepath.Join(s.opts.Paths.VersionsDir, candidateID))
	if err != nil {
		return p, ErrProcessNotVerified
	}
	p.target, err = loadManualRestartVersion(targetPath)
	if err != nil || p.target.candidate.CandidateID != candidateID {
		return p, ErrProcessNotVerified
	}
	if owned {
		p.facts, _ = s.host.retainedCoreFacts(p.core)
	}
	if p.facts.Build.Validate() != nil {
		p.facts, err = ReadCoreFacts(ctx, p.launch.ConfigPath, p.launch.StateDir)
		if err != nil {
			return p, ErrCoreFactsUnavailable
		}
	}
	if p.facts.Identity != p.core || p.facts.Build.Validate() != nil {
		return p, ErrCoreIdentityMismatch
	}
	// Actual full Build, never the mutable launch-target candidate, selects A.
	sourcePath, err := coreruntime.CoreExecutablePath(filepath.Join(s.opts.Paths.VersionsDir, p.facts.Build.BuildID))
	if err != nil {
		return p, ErrProcessNotVerified
	}
	p.source, err = loadManualRestartVersion(sourcePath)
	if err != nil {
		return p, ErrProcessNotVerified
	}
	if !candidateFactsMatch(p.source.candidate.Build, p.facts.Build) {
		return p, ErrCoreIdentityMismatch
	}
	if owned && !p.sameRuntimeBytes() {
		p.facts, err = ReadCoreFacts(ctx, p.launch.ConfigPath, p.launch.StateDir)
		if err != nil {
			return p, ErrCoreFactsUnavailable
		}
	}
	p.configSHA256, err = readConfigDigest(p.launch.ConfigPath)
	if err != nil {
		return p, ErrProcessNotVerified
	}
	if err := platform.VerifyRuntimeDir(p.launch.StateDir); err != nil {
		return p, ErrProcessNotVerified
	}
	p.stateDirectory, err = os.Lstat(p.launch.StateDir)
	if err != nil {
		return p, ErrProcessNotVerified
	}
	if err := s.verifyManualRestartPlan(ctx, &p, false); err != nil {
		return p, err
	}
	return p, ctx.Err()
}

func (s *Server) verifyManualRestartPlan(ctx context.Context, p *manualRestartPlan, live bool) error {
	if s.testRestartPlanVerify != nil {
		return s.testRestartPlanVerify(ctx, p, live)
	}
	if err := ctx.Err(); err != nil {
		return ErrCoreFactsUnavailable
	}
	for _, frozen := range []manualRestartVersion{p.source, p.target} {
		current, err := loadManualRestartVersion(frozen.candidate.Path)
		if err != nil || current.candidate != frozen.candidate || current.manifestSHA256 != frozen.manifestSHA256 {
			return ErrProcessNotVerified
		}
	}
	digest, err := readConfigDigest(p.launch.ConfigPath)
	if err != nil || digest != p.configSHA256 {
		return ErrProcessNotVerified
	}
	if err := platform.VerifyRuntimeDir(p.launch.StateDir); err != nil {
		return ErrProcessNotVerified
	}
	state, err := os.Lstat(p.launch.StateDir)
	if err != nil || p.stateDirectory == nil || !os.SameFile(p.stateDirectory, state) {
		return ErrProcessNotVerified
	}
	facts := p.facts
	different := !p.sameRuntimeBytes()
	if live {
		if p.owned && !different {
			var ok bool
			facts, ok = s.host.retainedCoreFacts(p.core)
			if !ok {
				return ErrCoreFactsUnavailable
			}
		} else {
			facts, err = ReadCoreFacts(ctx, p.launch.ConfigPath, p.launch.StateDir)
			if err != nil {
				return ErrCoreFactsUnavailable
			}
		}
	}
	if facts.Identity != p.core || facts.Build != p.facts.Build || !candidateFactsMatch(p.source.candidate.Build, facts.Build) || facts.Formats != p.source.manifest.Formats ||
		facts.ControlContract != p.source.manifest.ControlContract || facts.Phase != lifecycle.PhaseRunning ||
		facts.LaunchFingerprint != lifecycle.LaunchFingerprint(facts.Build.BinarySHA256, facts.Build, facts.Formats, p.launch.ConfigPath, p.launch.StateDir) {
		return ErrCoreIdentityMismatch
	}
	if different {
		if !facts.Gate.Ready {
			return ErrCoreFactsUnavailable
		}
		if err := coreruntime.Compatible(p.source.manifest, p.target.manifest, facts.Formats); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return ErrCoreFactsUnavailable
	}
	return nil
}

func (s *Server) handleRestart(ctx context.Context, req lifecycle.Request) lifecycle.Reply {
	payload, ok := req.Payload.(*lifecycle.RestartNowPayload)
	if !ok || !payload.ConfirmedInflight || payload.CandidateID == "" || req.ExpectedRevision == nil || req.ExpectedCore == nil {
		return errorReply(req, lifecycle.CodeInvalidRequest, nil)
	}
	// Reserve time for the durable ACK within the unchanged ordinary 3s budget.
	ctx, cancel := context.WithTimeout(ctx, CommandAckBudget-250*time.Millisecond)
	defer cancel()
	s.writeMu.Lock()
	r, snapshot, owned := s.restartArbitrationLocked(req)
	s.writeMu.Unlock()
	if r != nil {
		return s.restartArbitrationReply(req, r)
	}
	p, proofErr := s.buildManualRestartPlan(ctx, req, snapshot, owned, payload.CandidateID)
	if s.testRestartBoundary != nil {
		s.testRestartBoundary("preaccept")
	}
	if proofErr == nil {
		proofErr = s.verifyManualRestartPlan(ctx, &p, true)
	}
	s.writeMu.Lock()
	r, current, currentOwned := s.restartArbitrationLocked(req)
	if r != nil {
		s.writeMu.Unlock()
		return s.restartArbitrationReply(req, r)
	}
	if currentOwned != owned || current.LaunchTarget == nil || snapshot.LaunchTarget == nil || *current.LaunchTarget != *snapshot.LaunchTarget {
		s.writeMu.Unlock()
		return errorReply(req, lifecycle.CodeCoreIdentityMismatch, nil)
	}
	if owned && proofErr == nil && s.host.LiveObservation().Build != p.facts.Build {
		s.writeMu.Unlock()
		return errorReply(req, lifecycle.CodeCoreIdentityMismatch, nil)
	}
	if proofErr != nil || ctx.Err() != nil {
		s.writeMu.Unlock()
		if proofErr == nil {
			proofErr = ErrCoreFactsUnavailable
		}
		return errorReply(req, scheduleErrorCode(proofErr), nil)
	}
	receipt := lifecycle.CommandReceipt{ID: req.ID, RequestDigest: p.digest, State: lifecycle.CommandStateAccepted}
	next, _, err := s.commitContext(ctx, CommandAcceptanceEvent{ExpectedRevision: *req.ExpectedRevision, Receipt: receipt,
		Intent: ManualStopEvent{OperationID: req.ID, ExpectedRevision: *req.ExpectedRevision, Kind: lifecycle.MethodRestartNow,
			Identity: p.core, ConfigPath: p.launch.ConfigPath, StateDir: p.launch.StateDir, Command: receipt, CandidateID: p.target.candidate.CandidateID}})
	if err != nil {
		s.writeMu.Unlock()
		return s.errorFromCommit(req, err)
	}
	s.reserve(lifecycle.MethodRestartNow, req.ID)
	s.startWorker(func() { s.runManualRestart(context.Background(), p) })
	s.writeMu.Unlock()
	return reply(req, &lifecycle.CommandAccepted{Kind: lifecycle.ResultKindAccepted, OperationID: req.ID, AcceptedRevision: next.Revision})
}

// restartPlanCurrentLocked is cheap: no host process lock or file/HTTP read.
func (s *Server) restartPlanCurrentLocked(p *manualRestartPlan, claimed bool) bool {
	j := s.currentJournal()
	if j.Execution == nil || j.Execution.Kind != lifecycle.MethodRestartNow || j.Execution.OperationID != p.id ||
		j.Execution.RequestDigest != p.digest || j.Execution.CandidateID != p.target.candidate.CandidateID ||
		j.Execution.ConfigPath != p.launch.ConfigPath || j.Execution.StateDir != p.launch.StateDir || j.LaunchTarget == nil {
		return false
	}
	want := p.launch
	if claimed {
		want.CandidateID = p.target.candidate.CandidateID
	}
	if *j.LaunchTarget != want {
		return false
	}
	if claimed {
		return j.ManualStop == nil
	}
	m := j.ManualStop
	return m != nil && m.OperationID == p.id && m.Core == p.core && !m.RestartAborted && m.Kind == lifecycle.MethodRestartNow &&
		m.ConfigPath == p.launch.ConfigPath && m.StateDir == p.launch.StateDir && m.Command.RequestDigest == p.digest
}

func (s *Server) stopRestartSource(ctx context.Context, p manualRestartPlan) (bool, error) {
	if s.testRestartSourceEffect != nil {
		return false, s.testRestartSourceEffect(ctx, p)
	}
	var err error
	if p.owned {
		err = s.host.gracefulStop(p.id, p.core)
	} else {
		err = s.externalShutdown(ctx, p.id, p.core)
	}
	if err != nil {
		return false, err
	}
	if p.owned {
		_, err = s.waitExit(s.ctx, p.core, ManagerManualWait)
	} else {
		err = s.waitExternalExit(ctx, p.core, ManagerManualWait)
	}
	return true, err
}

func (s *Server) runManualRestart(ctx context.Context, p manualRestartPlan) {
	if s.store.fixtureFence() != nil {
		return
	}
	defer s.releaseReservation(p.id)
	if s.testRestartBoundary != nil {
		s.testRestartBoundary("prestop")
	}
	if err := s.verifyManualRestartPlan(ctx, &p, true); err != nil {
		s.abortRestart(p.id, scheduleErrorCode(err))
		return
	}
	s.writeMu.Lock()
	allowed := s.restartPlanCurrentLocked(&p, false)
	observation := s.host.LiveObservation()
	if p.owned {
		allowed = allowed && observation.Verified && observation.Identity != nil && *observation.Identity == p.core && observation.Build == p.facts.Build
	}
	s.writeMu.Unlock()
	if !allowed {
		s.abortRestart(p.id, lifecycle.CodeCoreIdentityMismatch)
		return
	}
	if s.store.fixtureFence() != nil {
		return
	}
	waited, err := s.stopRestartSource(ctx, p)
	if err != nil {
		if waited {
			s.abortRestartWith(p.id, ResultCoreRestartTimeout)
		} else {
			s.abortRestart(p.id, lifecycle.CodeIO)
		}
		return
	}
	if s.testAfterRestartExit != nil {
		s.testAfterRestartExit()
	}
	if s.testRestartBoundary != nil {
		s.testRestartBoundary("postexit")
	}
	if err := s.verifyManualRestartPlan(ctx, &p, false); err != nil {
		s.abortRestart(p.id, scheduleErrorCode(err))
		return
	}
	allowed, err = s.claimRestartContinuation(&p)
	if err != nil {
		s.recordTerminal(p.id, p.digest, lifecycle.CommandFailed, lifecycle.CodeIO)
		return
	}
	if !allowed {
		s.abortRestart(p.id, lifecycle.CodeCoreIdentityMismatch)
		return
	}
	if s.testRestartBoundary != nil {
		s.testRestartBoundary("prelaunch")
	}
	if err := s.verifyManualRestartPlan(ctx, &p, false); err != nil {
		s.recordTerminal(p.id, p.digest, lifecycle.CommandFailed, scheduleErrorCode(err))
		return
	}
	s.writeMu.Lock()
	allowed = s.restartPlanCurrentLocked(&p, true)
	s.writeMu.Unlock()
	if !allowed {
		s.recordTerminal(p.id, p.digest, lifecycle.CommandFailed, lifecycle.CodeCoreIdentityMismatch)
		return
	}
	if s.store.fixtureFence() != nil {
		return
	}
	if s.testStartCandidate != nil {
		err = s.testStartCandidate(ctx, p.target.candidate.CandidateID)
	} else {
		launch := p.launch
		launch.CandidateID = p.target.candidate.CandidateID
		err = s.startVerifiedCandidate(ctx, p.target.candidate, launch)
	}
	if err != nil {
		if errors.Is(err, fixturecoord.ErrStartedUntracked) || errors.Is(err, fixturecoord.ErrAbort) {
			return
		}
		s.recordTerminal(p.id, p.digest, lifecycle.CommandFailed, lifecycle.CodeIO)
		return
	}
	s.recordTerminal(p.id, p.digest, lifecycle.CommandCompleted, "")
}

func (s *Server) handleStop(ctx context.Context, req lifecycle.Request) lifecycle.Reply {
	payload, ok := req.Payload.(*lifecycle.StopPayload)
	if !ok || !payload.ConfirmedInflight {
		return errorReply(req, lifecycle.CodeInvalidRequest, nil)
	}
	var core lifecycle.Identity
	var expected *lifecycle.Revision
	if req.ExpectedCore == nil || req.ExpectedRevision == nil {
		return errorReply(req, lifecycle.CodeInvalidRequest, nil)
	}
	core = *req.ExpectedCore
	expected = req.ExpectedRevision
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if admission := s.mutationAdmission(req); admission != nil {
		return *admission
	}
	if dedup := s.precheck(req); dedup != nil {
		return *dedup
	}
	if status := s.revisionConflict(req); status != nil {
		return errorReply(req, lifecycle.CodeRevisionConflict, status)
	}
	if s.reservation() != "" || s.journal.ManualStop != nil {
		return errorReply(req, lifecycle.CodeTransactionBusy, nil)
	}
	if s.journal.Job != nil && !isTerminalJob(s.journal.Job.State) &&
		!(s.journal.Job.State == StateWaitingIdle && s.journal.Job.Source.Identity == core) {
		return errorReply(req, lifecycle.CodeTransactionBusy, nil)
	}
	owned := false
	if live, ok := s.host.LiveIdentity(); ok {
		if live != core {
			return errorReply(req, lifecycle.CodeCoreIdentityMismatch, nil)
		}
		owned = true
	} else if _, ownsChild := s.host.OwnershipIdentity(); ownsChild {
		return errorReply(req, lifecycle.CodeCoreIdentityUnverified, nil)
	} else {
		external, uncertain := s.externalInstance()
		if !uncertain || external.Validate() != nil {
			return errorReply(req, lifecycle.CodeCoreNotOwned, nil)
		}
		if external != core {
			return errorReply(req, lifecycle.CodeCoreIdentityMismatch, nil)
		}
	}
	kind := lifecycle.MethodStop
	receipt := lifecycle.CommandReceipt{ID: req.ID, RequestDigest: requestDigest(req), State: lifecycle.CommandStateAccepted}
	event := CommandAcceptanceEvent{
		ExpectedRevision: *expected,
		Receipt:          receipt,
		Intent: ManualStopEvent{
			OperationID:      req.ID,
			ExpectedRevision: *expected,
			Kind:             kind,
			Identity:         core,
			ConfigPath:       s.launchConfigPath(),
			StateDir:         s.launchStateDir(),
			Command:          receipt,
		},
	}
	next, _, err := s.commitContext(ctx, event)
	if err != nil {
		return s.errorFromCommit(req, err)
	}
	s.reserve(kind, req.ID)
	s.startWorker(func() {
		s.runManualStop(context.Background(), req.ID, receipt.RequestDigest, core, owned)
	})
	return reply(req, &lifecycle.CommandAccepted{Kind: lifecycle.ResultKindAccepted, OperationID: req.ID, AcceptedRevision: next.Revision})
}

func (s *Server) handleForce(ctx context.Context, req lifecycle.Request) lifecycle.Reply {
	payload, ok := req.Payload.(*lifecycle.ForceStopPayload)
	if !ok || req.ExpectedRevision == nil || req.ExpectedCore == nil {
		return errorReply(req, lifecycle.CodeInvalidRequest, nil)
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if admission := s.mutationAdmission(req); admission != nil {
		return *admission
	}
	if dedup := s.precheck(req); dedup != nil {
		return *dedup
	}
	if status := s.revisionConflict(req); status != nil {
		return errorReply(req, lifecycle.CodeRevisionConflict, status)
	}
	manual := s.journal.ManualStop
	if manual == nil || manual.OperationID != payload.StopOperationID {
		return errorReply(req, lifecycle.CodeCoreStopNotCurrent, nil)
	}
	if manual.Core != *req.ExpectedCore {
		return errorReply(req, lifecycle.CodeCoreIdentityMismatch, nil)
	}
	if manual.Recovered {
		return errorReply(req, lifecycle.CodeCoreNotOwned, nil)
	}
	live, ok := s.host.LiveIdentity()
	if !ok || live != manual.Core {
		return errorReply(req, lifecycle.CodeCoreNotOwned, nil)
	}
	elapsed, owned := s.host.StopElapsed(manual.OperationID, manual.Core)
	if !owned {
		return errorReply(req, lifecycle.CodeCoreStopUnverified, nil)
	}
	if elapsed < ForceMinElapsed {
		return errorReply(req, lifecycle.CodeCoreForceEarly, nil)
	}
	if manual.ForceAttempt != nil {
		attempt := manual.ForceAttempt
		if attempt.Receipt.State != lifecycle.CommandFailed || !attempt.NotSent {
			return errorReply(req, lifecycle.CodeCoreForceAlreadyRequested, nil)
		}
		// A proven-unsent failure reopens only after a fresh validation of the
		// same live Child and stop origin. No automatic retry exists.
		retryElapsed, retryOwned, retryErr := s.host.ForceEligibility(manual.OperationID, manual.Core)
		if retryErr != nil || !retryOwned {
			code := lifecycle.CodeIO
			if errors.Is(retryErr, ErrChildExited) {
				code = lifecycle.CodeCoreNotOwned
			} else if !retryOwned && retryErr == nil {
				code = lifecycle.CodeCoreStopUnverified
			}
			return errorReply(req, code, nil)
		}
		if retryElapsed < ForceMinElapsed {
			return errorReply(req, lifecycle.CodeCoreForceEarly, nil)
		}
	}
	if s.journal.Job != nil && !isTerminalJob(s.journal.Job.State) || s.otherReservation(lifecycle.MethodForceStop) {
		return errorReply(req, lifecycle.CodeTransactionBusy, nil)
	}
	next, _, err := s.commitContext(ctx, ForceAcceptEvent{
		OperationID:      req.ID,
		StopOperationID:  payload.StopOperationID,
		ExpectedRevision: *req.ExpectedRevision,
		ExpectedCore:     *req.ExpectedCore,
		RequestDigest:    requestDigest(req),
	})
	if err != nil {
		return s.errorFromCommit(req, err)
	}
	s.startWorker(func() { s.runForce(ctx, req.ID, requestDigest(req), manual.OperationID, manual.Core, next.Revision) })
	s.logCode("core_force_accepted")
	return reply(req, &lifecycle.CommandAccepted{Kind: lifecycle.ResultKindAccepted, OperationID: req.ID, AcceptedRevision: next.Revision})
}

func (s *Server) otherReservation(kind string) bool {
	reservedKind := s.reservation()
	return reservedKind != "" && reservedKind != kind && reservedKind != lifecycle.MethodStop && reservedKind != lifecycle.MethodRestartNow
}

func (s *Server) reservation() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.reservedKind
}

func (s *Server) handleCancel(ctx context.Context, req lifecycle.Request) lifecycle.Reply {
	payload, ok := req.Payload.(*lifecycle.CancelIdleRestartPayload)
	if !ok || req.ExpectedRevision == nil {
		return errorReply(req, lifecycle.CodeInvalidRequest, nil)
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if admission := s.mutationAdmission(req); admission != nil {
		return *admission
	}
	if dedup := s.precheck(req); dedup != nil {
		return *dedup
	}
	if status := s.revisionConflict(req); status != nil {
		return errorReply(req, lifecycle.CodeRevisionConflict, status)
	}
	receipt := lifecycle.CommandReceipt{ID: req.ID, RequestDigest: requestDigest(req), State: lifecycle.CommandCompleted}
	next, _, err := s.commitContext(ctx, CommandAcceptanceEvent{
		ExpectedRevision: *req.ExpectedRevision,
		Receipt:          receipt,
		Intent:           CancelIdleEvent{OperationID: payload.OperationID, ExpectedRevision: *req.ExpectedRevision},
	})
	if err != nil {
		return s.errorFromCommit(req, err)
	}
	return reply(req, &lifecycle.CommandAccepted{Kind: lifecycle.ResultKindAccepted, OperationID: req.ID, AcceptedRevision: next.Revision})
}

func (s *Server) handleAutoPolicy(ctx context.Context, req lifecycle.Request) lifecycle.Reply {
	payload, ok := req.Payload.(*lifecycle.SetAutoPolicyPayload)
	if !ok || req.ExpectedRevision == nil {
		return errorReply(req, lifecycle.CodeInvalidRequest, nil)
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if admission := s.mutationAdmission(req); admission != nil {
		return *admission
	}
	if dedup := s.precheck(req); dedup != nil {
		return *dedup
	}
	if status := s.revisionConflict(req); status != nil {
		return errorReply(req, lifecycle.CodeRevisionConflict, status)
	}
	receipt := lifecycle.CommandReceipt{ID: req.ID, RequestDigest: requestDigest(req), State: lifecycle.CommandCompleted}
	next, _, err := s.commitContext(ctx, CommandAcceptanceEvent{
		ExpectedRevision: *req.ExpectedRevision,
		Receipt:          receipt,
		Intent:           SetAutoPolicyEvent{ExpectedRevision: *req.ExpectedRevision, Enabled: payload.Enabled},
	})
	if err != nil {
		return s.errorFromCommit(req, err)
	}
	return reply(req, &lifecycle.CommandAccepted{Kind: lifecycle.ResultKindAccepted, OperationID: req.ID, AcceptedRevision: next.Revision})
}

func (s *Server) verifyHandoffTarget(candidateID string) error {
	if s.testVerifyHandoffTarget != nil {
		return s.testVerifyHandoffTarget(candidateID)
	}
	if !codeToken(candidateID) {
		return ErrProcessNotVerified
	}
	path, err := coreruntime.CoreExecutablePath(filepath.Join(s.opts.Paths.VersionsDir, candidateID))
	if err != nil {
		return ErrProcessNotVerified
	}
	candidate, manifest, err := coreruntime.LoadCandidate(path)
	if err != nil || candidate.CandidateID != candidateID || manifest.Build != candidate.Build {
		return ErrProcessNotVerified
	}
	if manifest.ManagerIPC.Validate() != nil ||
		manifest.ManagerIPC.Major != s.opts.ManagerIPC.Major ||
		manifest.ManagerIPC.Minor < s.opts.ManagerIPC.Minor ||
		!hasCapability(manifest.Capabilities, lifecycle.CapabilityActivate) {
		return ErrProcessNotVerified
	}
	return nil
}

func (s *Server) handleHandoff(ctx context.Context, req lifecycle.Request) lifecycle.Reply {
	payload, ok := req.Payload.(*lifecycle.HandoffManagerPayload)
	if !ok || req.ExpectedRevision == nil || payload.CandidateID == "" {
		return errorReply(req, lifecycle.CodeInvalidRequest, nil)
	}
	// A v2 manager recognizes the old handoff request shape but never accepts
	// it: only the explicit handoff_manager_v2 flow may move manager authority.
	if s.currentJournal().Version == JournalVersionV2 {
		return errorReply(req, lifecycle.CodeUnsupported, nil)
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if admission := s.mutationAdmission(req); admission != nil {
		return *admission
	}
	if s.testHookHandoffLocked != nil {
		s.testHookHandoffLocked()
	}
	if dedup := s.precheck(req); dedup != nil {
		return *dedup
	}
	if status := s.revisionConflict(req); status != nil {
		return errorReply(req, lifecycle.CodeRevisionConflict, status)
	}
	if s.reservation() != "" || s.journal.ManualStop != nil || s.journal.Execution != nil ||
		s.journal.Job != nil && !isTerminalJob(s.journal.Job.State) {
		return errorReply(req, lifecycle.CodeTransactionBusy, nil)
	}
	if err := s.verifyHandoffTarget(payload.CandidateID); err != nil {
		return errorReply(req, lifecycle.CodeInvalidRequest, nil)
	}
	receipt := lifecycle.CommandReceipt{ID: req.ID, RequestDigest: requestDigest(req), State: lifecycle.CommandStateAccepted}
	next, _, err := s.commitContext(ctx, CommandAcceptanceEvent{
		ExpectedRevision: *req.ExpectedRevision,
		Receipt:          receipt,
		Intent: ReservationEvent{
			ExpectedRevision: *req.ExpectedRevision, OperationID: req.ID,
			Kind: lifecycle.MethodHandoffManager, CandidateID: payload.CandidateID,
		},
	})
	if err != nil {
		return s.errorFromCommit(req, err)
	}
	s.mu.Lock()
	s.handoff = true
	s.mu.Unlock()
	s.doneOnce.Do(func() { close(s.done) })
	s.logCode("manager_handoff_accepted")
	return reply(req, &lifecycle.CommandAccepted{Kind: lifecycle.ResultKindAccepted, OperationID: req.ID, AcceptedRevision: next.Revision})
}

func (s *Server) precheck(req lifecycle.Request) *lifecycle.Reply {
	s.mu.RLock()
	journal := s.journal
	s.mu.RUnlock()
	digest := requestDigest(req)
	receipt, found, err := lookupRetained(journal, req.ID)
	if err != nil {
		reply := errorReply(req, lifecycle.CodeRequestIDConflict, nil)
		return &reply
	}
	if found {
		if receipt.RequestDigest != digest {
			reply := errorReply(req, lifecycle.CodeRequestIDConflict, nil)
			return &reply
		}
		reply := reply(req, &lifecycle.CommandAccepted{Kind: lifecycle.ResultKindAccepted, OperationID: req.ID, AcceptedRevision: receipt.AcceptedRevision})
		return &reply
	}
	return nil
}

func (s *Server) revisionConflict(req lifecycle.Request) *lifecycle.ManagerStatus {
	s.mu.RLock()
	current := s.journal.Revision
	s.mu.RUnlock()
	if req.ExpectedRevision == nil || *req.ExpectedRevision != current {
		status := s.status()
		return &status
	}
	return nil
}

func requestDigest(req lifecycle.Request) string {
	raw, err := json.Marshal(req)
	if err != nil {
		raw = []byte(req.ID.String())
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func (s *Server) commitLocked(event Event) (Journal, []Effect, error) {
	return s.commitContext(context.Background(), event)
}
func (s *Server) commitContext(ctx context.Context, event Event) (Journal, []Effect, error) {
	s.mu.RLock()
	current := s.journal
	s.mu.RUnlock()
	next, effects, err := Reduce(current, event)
	if err != nil {
		return current, nil, err
	}
	if next.Revision != current.Revision {
		if err := s.store.saveContext(ctx, current.Revision, next); err != nil {
			return current, nil, err
		}
		s.mu.Lock()
		s.journal = next
		s.mu.Unlock()
	}
	return next, effects, nil
}

// engineCommit serializes engine intent with typed command admission. The
// revision is persisted before any effect is executed. Once a handoff closed
// admission, no background writer may publish another revision: the accepted
// record is frozen for the successor, and the predecessor must not append to it
// after it spawned.
func (s *Server) engineCommit(event Event) (Journal, []Effect, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if s.backgroundWritesStopped() {
		return Journal{}, nil, fmt.Errorf("%w", ErrTransactionBusy)
	}
	return s.commitLocked(event)
}

// backgroundWritesStopped reports the closed admission boundary a handoff owns.
// It is separate from the per-request admission check because it must also stop
// the engine and reconciliation loops, which never enter Handle.
func (s *Server) backgroundWritesStopped() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.handoff
}

func (s *Server) currentJournal() Journal {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return cloneJournal(s.journal)
}

func (s *Server) reserve(kind string, id lifecycle.OperationID) {
	s.mu.Lock()
	s.reservedKind = kind
	s.reservedID = id
	s.mu.Unlock()
}

func (s *Server) releaseReservation(id lifecycle.OperationID) {
	s.mu.Lock()
	if s.reservedID == id {
		s.reservedKind = ""
		s.reservedID = ""
	}
	s.mu.Unlock()
}

func (s *Server) logCode(code string) {
	if s.log != nil {
		s.log.code(code)
	}
}

func (s *Server) runTool(id lifecycle.OperationID, digest string, spec ToolSpec) {
	if s.store.fixtureFence() != nil {
		return
	}
	defer s.releaseReservation(id)
	err := s.runToolEffect(spec)
	if err == nil {
		s.recordTerminal(id, digest, lifecycle.CommandCompleted, "")
	} else {
		s.recordTerminal(id, digest, lifecycle.CommandFailed, lifecycle.CodeIO)
	}
}

func (s *Server) runToolEffect(spec ToolSpec) error {
	if err := s.store.fixtureFence(); err != nil {
		return err
	}
	if s.opts.ToolRunner != nil {
		return s.opts.ToolRunner(context.Background(), spec)
	}
	// Darwin proves the exact executable a suspended child mapped before it is
	// resumed; every other platform keeps the visible refusal.
	return s.runVerifiedTool(spec)
}

func (s *Server) handlePrepare(ctx context.Context, req lifecycle.Request) lifecycle.Reply {
	payload, ok := req.Payload.(*lifecycle.PrepareCandidatePayload)
	if !ok || req.ExpectedRevision == nil || payload.SourceApp == "" ||
		!filepath.IsAbs(payload.SourceApp) {
		return errorReply(req, lifecycle.CodeInvalidRequest, nil)
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if admission := s.mutationAdmission(req); admission != nil {
		return *admission
	}
	if dedup := s.precheck(req); dedup != nil {
		return *dedup
	}
	if status := s.revisionConflict(req); status != nil {
		return errorReply(req, lifecycle.CodeRevisionConflict, status)
	}
	if s.reservation() != "" || s.journal.ManualStop != nil ||
		s.journal.Execution != nil || s.journal.Job != nil && !isTerminalJob(s.journal.Job.State) {
		return errorReply(req, lifecycle.CodeTransactionBusy, nil)
	}
	receipt := lifecycle.CommandReceipt{ID: req.ID, RequestDigest: requestDigest(req), State: lifecycle.CommandStateAccepted}
	next, _, err := s.commitContext(ctx, CommandAcceptanceEvent{
		ExpectedRevision: *req.ExpectedRevision,
		Receipt:          receipt,
		Intent: ReservationEvent{
			ExpectedRevision: *req.ExpectedRevision,
			OperationID:      req.ID,
			Kind:             lifecycle.MethodPrepareCandidate,
			SourceApp:        payload.SourceApp,
		},
	})
	if err != nil {
		return s.errorFromCommit(req, err)
	}
	s.reserve(lifecycle.MethodPrepareCandidate, req.ID)
	s.startWorker(func() { s.runPrepare(req.ID, receipt.RequestDigest, payload.SourceApp) })
	return reply(req, &lifecycle.CommandAccepted{Kind: lifecycle.ResultKindAccepted, OperationID: req.ID, AcceptedRevision: next.Revision})
}

func (s *Server) runPrepare(id lifecycle.OperationID, digest, sourceApp string) {
	if s.store.fixtureFence() != nil {
		return
	}
	defer s.releaseReservation(id)
	// The receipt keeps the stable failure code; manager.log keeps the same code
	// so a failed preparation stays diagnosable after recent_commands rotates.
	fail := func(code string) {
		s.logCode("prepare_candidate_failed-" + code)
		s.recordTerminal(id, digest, lifecycle.CommandFailed, code)
	}
	if s.engine == nil || s.engine.stage == nil {
		fail(lifecycle.CodeIO)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	candidate, err := s.engine.stage(ctx, sourceApp)
	if err != nil {
		fail(stageResultCode(err))
		return
	}
	manifestRaw, err := platform.ReadPrivateFile(candidate.ManifestPath, 64<<10)
	if err != nil {
		fail(lifecycle.CodeIO)
		return
	}
	manifest, err := coreruntime.DecodeRuntimeManifest(manifestRaw, candidate.Path)
	if err != nil {
		fail(stageResultCode(err))
		return
	}
	sourceBuildID := manifest.Pairing.SourceBuildID
	if sourceBuildID == "" {
		sourceBuildID = "unpaired"
	}
	record := CandidateRecord{
		CandidateID:   candidate.CandidateID,
		Path:          candidate.Path,
		ManifestPath:  candidate.ManifestPath,
		Build:         candidate.Build,
		Formats:       candidate.Formats,
		SourceBuildID: sourceBuildID,
		Source:        "verified-app",
		AutoEligible:  candidate.AutoEligible,
	}
	if !s.persistCandidate(record) {
		fail(lifecycle.CodeIO)
		return
	}
	s.recordTerminal(id, digest, lifecycle.CommandCompleted, "candidate_prepared")
}

func (s *Server) persistCandidate(candidate CandidateRecord) bool {
	for attempts := 0; attempts < 8; attempts++ {
		s.writeMu.Lock()
		current := s.currentJournal()
		next, _, err := s.commitLocked(CandidatePreparedEvent{ExpectedRevision: current.Revision, Candidate: candidate})
		s.writeMu.Unlock()
		if err == nil {
			_ = next
			return true
		}
		if !errors.Is(err, ErrStaleEvent) && !errors.Is(err, ErrRevisionConflict) && !errors.Is(err, ErrTransactionBusy) {
			return false
		}
	}
	return false
}

func stageResultCode(err error) string {
	var stage *coreruntime.StageError
	if errors.As(err, &stage) && stage != nil && stage.Code != "" {
		return stage.Code
	}
	return lifecycle.CodeIO
}

func (s *Server) handleSchedule(ctx context.Context, req lifecycle.Request) lifecycle.Reply {
	payload, ok := req.Payload.(*lifecycle.ScheduleIdleRestartPayload)
	if !ok || req.ExpectedRevision == nil || req.ExpectedCore == nil || payload.CandidateID == "" {
		return errorReply(req, lifecycle.CodeInvalidRequest, nil)
	}
	if payload.ReplaceOperationID != nil {
		if _, err := lifecycle.ParseOperationID(payload.ReplaceOperationID.String()); err != nil {
			return errorReply(req, lifecycle.CodeInvalidRequest, nil)
		}
	}
	// Canonical retained-ID deduplication and revision arbitration happen before
	// transaction-busy or expensive source/target validation.
	s.writeMu.Lock()
	if admission := s.mutationAdmission(req); admission != nil {
		s.writeMu.Unlock()
		return *admission
	}
	if dedup := s.precheck(req); dedup != nil {
		s.writeMu.Unlock()
		return *dedup
	}
	if status := s.revisionConflict(req); status != nil {
		s.writeMu.Unlock()
		return errorReply(req, lifecycle.CodeRevisionConflict, status)
	}
	s.writeMu.Unlock()

	// Cheap durable checks next; expensive source/target validation happens
	// before taking the journal write lock.
	s.mu.RLock()
	snapshot := cloneJournal(s.journal)
	reserved := s.reservedKind
	s.mu.RUnlock()
	if reserved != "" || snapshot.ManualStop != nil {
		return errorReply(req, lifecycle.CodeTransactionBusy, nil)
	}
	if snapshot.Job != nil && !isTerminalJob(snapshot.Job.State) {
		if payload.ReplaceOperationID == nil || *payload.ReplaceOperationID != snapshot.Job.OperationID ||
			snapshot.Job.State != StateWaitingIdle {
			return errorReply(req, lifecycle.CodeTransactionBusy, nil)
		}
	}
	if containsString(snapshot.SkippedCandidates, payload.CandidateID) {
		return s.recordSkippedSchedule(req, payload.CandidateID)
	}
	source, target, previous, launchTarget, err := s.buildSchedule(context.Background(), snapshot, payload.CandidateID, req.ExpectedCore)
	if err != nil {
		return errorReply(req, scheduleErrorCode(err), nil)
	}

	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if admission := s.mutationAdmission(req); admission != nil {
		return *admission
	}
	if dedup := s.precheck(req); dedup != nil {
		return *dedup
	}
	if status := s.revisionConflict(req); status != nil {
		return errorReply(req, lifecycle.CodeRevisionConflict, status)
	}
	if s.reservation() != "" || s.journal.ManualStop != nil || s.journal.Execution != nil {
		return errorReply(req, lifecycle.CodeTransactionBusy, nil)
	}
	if s.journal.Job != nil && !isTerminalJob(s.journal.Job.State) {
		if payload.ReplaceOperationID == nil || *payload.ReplaceOperationID != s.journal.Job.OperationID ||
			s.journal.Job.State != StateWaitingIdle {
			return errorReply(req, lifecycle.CodeTransactionBusy, nil)
		}
	}
	if containsString(s.journal.SkippedCandidates, payload.CandidateID) {
		return s.recordSkippedScheduleLocked(req, payload.CandidateID)
	}
	operationID := lifecycle.OperationID("")
	if payload.ReplaceOperationID != nil {
		operationID = *payload.ReplaceOperationID
	} else {
		operationID, err = lifecycle.NewOperationID()
		if err != nil {
			return errorReply(req, lifecycle.CodeIO, nil)
		}
	}
	receipt := lifecycle.CommandReceipt{ID: req.ID, RequestDigest: requestDigest(req), State: lifecycle.CommandCompleted}
	next, _, err := s.commitContext(ctx, CommandAcceptanceEvent{
		ExpectedRevision: *req.ExpectedRevision,
		Receipt:          receipt,
		Intent: ScheduleIdleEvent{
			OperationID:        operationID,
			ExpectedRevision:   *req.ExpectedRevision,
			Source:             source,
			Target:             target,
			LaunchTarget:       launchTarget,
			PreviousVersion:    previous,
			ReplaceOperationID: payload.ReplaceOperationID,
		},
	})
	if err != nil {
		return s.errorFromCommit(req, err)
	}
	s.logCode("idle_scheduled")
	return reply(req, &lifecycle.CommandAccepted{Kind: lifecycle.ResultKindAccepted, OperationID: req.ID, AcceptedRevision: next.Revision})
}

// tryAutoSchedule is the production scheduling owner for the automatic policy.
// It reuses buildSchedule and the durable schedule event, but never reuses a
// terminal candidate attempt or a user-skipped candidate.
func (s *Server) tryAutoSchedule(ctx context.Context) error {
	s.mu.RLock()
	snapshot := cloneJournal(s.journal)
	reserved := s.reservedKind
	s.mu.RUnlock()
	if reserved != "" || snapshot.ManualStop != nil || snapshot.Execution != nil ||
		!snapshot.AutoPolicy.Enabled || snapshot.Candidate == nil || snapshot.LaunchTarget == nil ||
		snapshot.LaunchTarget.CandidateID == "" {
		return nil
	}
	candidateID := snapshot.Candidate.CandidateID
	if snapshot.LaunchTarget.CandidateID == candidateID ||
		containsString(snapshot.SkippedCandidates, candidateID) {
		return nil
	}
	if snapshot.Job != nil {
		if !isTerminalJob(snapshot.Job.State) {
			return nil
		}
		if snapshot.Job.Target.CandidateID == candidateID {
			// A failed/cancelled attempt for this exact candidate is not retried
			// until a different verified candidate is prepared.
			return nil
		}
	}
	if s.testAutoPreflight != nil {
		s.testAutoPreflight()
	}
	source, target, previous, launchTarget, err := s.buildSchedule(ctx, snapshot, candidateID, nil)
	if err != nil {
		s.logCode("idle_auto_schedule_unavailable")
		return nil
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if s.admissionClosed() {
		return nil
	}
	current := s.currentJournal()
	// Automatic admission is tied to the exact revision and launch target that
	// were preflighted. Any concurrent change discards these captured facts and
	// leaves a fresh attempt for a later tick.
	if current.Revision != snapshot.Revision ||
		current.LaunchTarget == nil || snapshot.LaunchTarget == nil ||
		*current.LaunchTarget != *snapshot.LaunchTarget {
		return nil
	}
	if s.reservation() != "" || current.ManualStop != nil || current.Execution != nil ||
		!current.AutoPolicy.Enabled || current.Candidate == nil ||
		current.Candidate.CandidateID != candidateID || current.LaunchTarget.CandidateID == candidateID ||
		containsString(current.SkippedCandidates, candidateID) {
		return nil
	}
	if current.Job != nil && (!isTerminalJob(current.Job.State) || current.Job.Target.CandidateID == candidateID) {
		return nil
	}
	operationID, err := lifecycle.NewOperationID()
	if err != nil {
		return err
	}
	_, _, err = s.commitContext(ctx, ScheduleIdleEvent{
		ExpectedRevision: current.Revision,
		OperationID:      operationID,
		Source:           source,
		Target:           target,
		LaunchTarget:     launchTarget,
		PreviousVersion:  previous,
	})
	if err == nil {
		s.logCode("idle_auto_scheduled")
	}
	return err
}

func (s *Server) recordSkippedSchedule(req lifecycle.Request, candidate string) lifecycle.Reply {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	return s.recordSkippedScheduleLocked(req, candidate)
}

func (s *Server) recordSkippedScheduleLocked(req lifecycle.Request, candidate string) lifecycle.Reply {
	if dedup := s.precheck(req); dedup != nil {
		return *dedup
	}
	if status := s.revisionConflict(req); status != nil {
		return errorReply(req, lifecycle.CodeRevisionConflict, status)
	}
	receipt := lifecycle.CommandReceipt{
		ID: req.ID, RequestDigest: requestDigest(req),
		State: lifecycle.CommandCompleted, ResultCode: "candidate_skipped",
	}
	next, _, err := s.commitLocked(RecordCommandEvent{ExpectedRevision: s.journal.Revision, Receipt: receipt})
	if err != nil {
		return s.errorFromCommit(req, err)
	}
	s.logCode("idle_candidate_skipped")
	return reply(req, &lifecycle.CommandAccepted{Kind: lifecycle.ResultKindAccepted, OperationID: req.ID, AcceptedRevision: next.Revision})
}

func containsString(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

func scheduleErrorCode(err error) string {
	switch {
	case errors.Is(err, ErrCoreIdentityMismatch):
		return lifecycle.CodeCoreIdentityMismatch
	case errors.Is(err, ErrCoreFactsUnavailable):
		return lifecycle.CodeCoreIdentityUnverified
	case errors.Is(err, ErrTransactionBusy):
		return lifecycle.CodeTransactionBusy
	case errors.Is(err, ErrRevisionConflict):
		return lifecycle.CodeRevisionConflict
	default:
		return lifecycle.CodeUnsupported
	}
}

// buildSchedule captures the exact verified source instance, target candidate
// and one safe previous version. It executes no source code and accepts no
// caller argv.
func (s *Server) buildSchedule(ctx context.Context, journal Journal, candidateID string, expected *lifecycle.Identity) (SourceRecord, TargetRecord, *TargetRecord, *lifecycle.LaunchTarget, error) {
	if journal.LaunchTarget == nil || journal.LaunchTarget.ConfigPath == "" || journal.LaunchTarget.StateDir == "" ||
		journal.LaunchTarget.CandidateID == "" {
		return SourceRecord{}, TargetRecord{}, nil, nil, ErrCoreFactsUnavailable
	}
	sourceCandidateID := journal.LaunchTarget.CandidateID
	sourcePath, err := coreruntime.CoreExecutablePath(filepath.Join(s.opts.Paths.VersionsDir, sourceCandidateID))
	if err != nil {
		return SourceRecord{}, TargetRecord{}, nil, nil, ErrProcessNotVerified
	}
	sourceCandidate, sourceManifest, err := coreruntime.LoadCandidate(sourcePath)
	if err != nil {
		return SourceRecord{}, TargetRecord{}, nil, nil, ErrProcessNotVerified
	}
	facts, err := ReadCoreFacts(ctx, journal.LaunchTarget.ConfigPath, journal.LaunchTarget.StateDir)
	if err != nil {
		return SourceRecord{}, TargetRecord{}, nil, nil, err
	}
	if expected != nil && facts.Identity != *expected {
		return SourceRecord{}, TargetRecord{}, nil, nil, ErrCoreIdentityMismatch
	}
	if facts.Phase != lifecycle.PhaseRunning || !facts.Gate.Ready ||
		!hasCapability(facts.Capabilities, lifecycle.CapabilityIdleStop) {
		return SourceRecord{}, TargetRecord{}, nil, nil, ErrCoreFactsUnavailable
	}
	if facts.Build != sourceCandidate.Build || facts.Formats != sourceCandidate.Formats ||
		sourceManifest.Formats != sourceCandidate.Formats ||
		facts.LaunchFingerprint != lifecycle.LaunchFingerprint(sourceCandidate.Build.BinarySHA256,
			sourceCandidate.Build, sourceCandidate.Formats,
			journal.LaunchTarget.ConfigPath, journal.LaunchTarget.StateDir) {
		return SourceRecord{}, TargetRecord{}, nil, nil, ErrCoreIdentityMismatch
	}
	if live, ok := s.host.LiveIdentity(); ok {
		if live != facts.Identity {
			return SourceRecord{}, TargetRecord{}, nil, nil, ErrCoreIdentityMismatch
		}
	} else if identity, uncertain := s.externalInstance(); !uncertain || identity != facts.Identity {
		return SourceRecord{}, TargetRecord{}, nil, nil, ErrCoreCandidatesNotOwned
	}
	configDigest, err := readConfigDigest(journal.LaunchTarget.ConfigPath)
	if err != nil {
		return SourceRecord{}, TargetRecord{}, nil, nil, err
	}
	source := SourceRecord{
		Identity:          facts.Identity,
		Build:             facts.Build,
		LaunchFingerprint: facts.LaunchFingerprint,
		Path:              sourceCandidate.Path,
		ManifestPath:      sourceCandidate.ManifestPath,
		ConfigPath:        journal.LaunchTarget.ConfigPath,
		StateDir:          journal.LaunchTarget.StateDir,
		ConfigSHA256:      configDigest,
	}
	targetPath, err := coreruntime.CoreExecutablePath(filepath.Join(s.opts.Paths.VersionsDir, candidateID))
	if err != nil {
		return SourceRecord{}, TargetRecord{}, nil, nil, ErrProcessNotVerified
	}
	targetCandidate, targetManifest, err := coreruntime.LoadCandidate(targetPath)
	if err != nil || targetCandidate.CandidateID != candidateID {
		return SourceRecord{}, TargetRecord{}, nil, nil, ErrProcessNotVerified
	}
	if !targetManifest.AutoEligible || !targetManifest.Build.Official() {
		return SourceRecord{}, TargetRecord{}, nil, nil, ErrProcessNotVerified
	}
	if err := coreruntime.Compatible(sourceManifest, targetManifest, facts.Formats); err != nil {
		return SourceRecord{}, TargetRecord{}, nil, nil, err
	}
	target := TargetRecord{
		CandidateID:   targetCandidate.CandidateID,
		Path:          targetCandidate.Path,
		ManifestPath:  targetCandidate.ManifestPath,
		Build:         targetCandidate.Build,
		Formats:       targetCandidate.Formats,
		SourceBuildID: sourceCandidate.Build.BuildID,
		Source:        "verified-app",
		AutoEligible:  targetCandidate.AutoEligible,
		LaunchFingerprint: lifecycle.LaunchFingerprint(targetCandidate.Build.BinarySHA256,
			targetCandidate.Build, targetCandidate.Formats,
			journal.LaunchTarget.ConfigPath, journal.LaunchTarget.StateDir),
	}
	previous := TargetRecord{
		CandidateID:       sourceCandidate.CandidateID,
		Path:              sourceCandidate.Path,
		ManifestPath:      sourceCandidate.ManifestPath,
		Build:             sourceCandidate.Build,
		Formats:           sourceCandidate.Formats,
		SourceBuildID:     sourceCandidate.Build.BuildID,
		Source:            "verified-app",
		AutoEligible:      sourceManifest.AutoEligible,
		LaunchFingerprint: facts.LaunchFingerprint,
	}
	if previous.Validate() != nil {
		return SourceRecord{}, TargetRecord{}, nil, nil, ErrTransactionBusy
	}
	launch := cloneLaunchTarget(journal.LaunchTarget)
	return source, target, &previous, launch, nil
}

var ErrCoreCandidatesNotOwned = errors.New("supervisor core candidates not owned")

func (s *Server) runStart(ctx context.Context, id lifecycle.OperationID, digest, candidateID string, restart bool) {
	if s.store.fixtureFence() != nil {
		return
	}
	defer s.releaseReservation(id)
	err := s.startCandidate(ctx, candidateID)
	if err == nil {
		s.recordTerminal(id, digest, lifecycle.CommandCompleted, "")
		return
	}
	if errors.Is(err, fixturecoord.ErrStartedUntracked) || errors.Is(err, fixturecoord.ErrAbort) {
		return
	} // preserve accepted intent; never replay
	s.recordTerminal(id, digest, lifecycle.CommandFailed, lifecycle.CodeIO)
}

func (s *Server) startCandidate(ctx context.Context, candidateID string) error {
	if err := s.store.fixtureFence(); err != nil {
		return err
	}
	if s.testStartCandidate != nil {
		return s.testStartCandidate(ctx, candidateID)
	}
	return s.startCandidateEffect(ctx, candidateID)
}

func (s *Server) startCandidateEffect(ctx context.Context, candidateID string) error {
	if !codeToken(candidateID) {
		return ErrProcessNotVerified
	}
	path, err := coreruntime.CoreExecutablePath(filepath.Join(s.opts.Paths.VersionsDir, candidateID))
	if err != nil {
		return ErrProcessNotVerified
	}
	candidate, _, err := coreruntime.LoadCandidate(path)
	if err != nil || candidate.CandidateID != candidateID {
		return ErrProcessNotVerified
	}
	if err := s.verifyExecutableLayout(candidate); err != nil {
		return ErrProcessNotVerified
	}
	journal := s.currentJournal()
	if journal.LaunchTarget == nil || journal.LaunchTarget.CandidateID != candidateID ||
		journal.LaunchTarget.ConfigPath == "" || journal.LaunchTarget.StateDir == "" {
		return ErrProcessNotVerified
	}
	return s.startVerifiedCandidate(ctx, candidate, *journal.LaunchTarget)
}

// verifyExecutableLayout is the final default-layout gate for effects that
// already hold a loaded candidate. Cold reads stay readable; manager selection
// and published-candidate loads apply the same compiled-layout rule through
// VerifyManagerCandidate and LoadExecutableCandidate.
func (s *Server) verifyExecutableLayout(candidate coreruntime.Candidate) error {
	if err := coreruntime.VerifyExecutableLayout(candidate); err != nil {
		s.logCode("core_executable_layout_unsupported")
		return err
	}
	return nil
}

// Correlation reads the already accepted immutable execution; a fixture never
// mints a replacement operation/ordinal when that authority is missing.
func fixtureStartCorrelation(j Journal, required bool) (string, uint64, uint64, error) {
	if !required {
		if j.Execution != nil {
			return j.Execution.OperationID.String(), uint64(j.Revision), 1, nil
		}
		return "", uint64(j.Revision), 1, nil
	}
	execution := j.Execution
	if execution == nil || execution.Unknown || !fixturecoord.Hex(execution.OperationID.String(), 32) || (execution.Kind != lifecycle.MethodStart && execution.Kind != lifecycle.MethodRestartNow) {
		return "", 0, 0, fixturecoord.ErrUnsupported
	}
	for _, receipt := range j.RecentCommands {
		if receipt.ID == execution.OperationID && receipt.RequestDigest == execution.RequestDigest && receipt.State == lifecycle.CommandStateAccepted && receipt.AcceptedRevision > 0 && receipt.AcceptedRevision <= j.Revision {
			return execution.OperationID.String(), uint64(j.Revision), 1, nil
		}
	}
	return "", 0, 0, fixturecoord.ErrUnsupported
}

func (s *Server) startVerifiedCandidate(ctx context.Context, candidate coreruntime.Candidate, launch lifecycle.LaunchTarget) error {
	if err := s.store.fixtureFence(); err != nil {
		return err
	}
	if err := s.verifyExecutableLayout(candidate); err != nil {
		return ErrProcessNotVerified
	}
	checkpointCtx, cancelCheckpoint := s.store.fixtureContext(ctx)
	defer cancelCheckpoint()
	args := []string{"--config", launch.ConfigPath, "--state-dir", launch.StateDir, "serve"}
	journal := s.currentJournal()
	operation, revision, ordinal, correlationErr := fixtureStartCorrelation(journal, fixturecoord.IsFixture())
	if correlationErr != nil {
		return correlationErr
	}
	if err := s.store.fixtureEffect(checkpointCtx, journal, operation, "manual_launch", true, candidate.Build); err != nil {
		return err
	}
	ownership, err := s.host.Start(ctx, LaunchSpec{
		Path: candidate.Path, FixtureOperation: operation, FixtureRevision: revision, FixtureOrdinal: ordinal, Args: args, Env: coreProcessEnv(s.opts.Test, s.opts.Paths.Root),
		ConfigPath: launch.ConfigPath,
		StateDir:   launch.StateDir,
		LogPath:    filepath.Join(s.opts.Paths.LogsDir, "core-stdio.log"),
	})
	if boundaryErr := s.store.fixtureEffect(checkpointCtx, journal, operation, "manual_launch", false, struct {
		Ownership ChildIdentity
		Started   bool
	}{ownership, err == nil || errors.Is(err, fixturecoord.ErrStartedUntracked)}); boundaryErr != nil {
		return boundaryErr
	}
	if err != nil {
		return err
	}
	readFacts := ReadCoreFacts
	if s.testReadCoreFacts != nil {
		readFacts = s.testReadCoreFacts
	}
	started := time.Now()
	deadline := started.Add(coreProbeTotalLimit)
	migrationDeadline := started.Add(coreStartMigrationLimit)
	slowLogged := false
	var last error
	for {
		facts, probeErr := readFacts(ctx, launch.ConfigPath, launch.StateDir)
		if probeErr == nil {
			if facts.Identity.PID != ownership.PID || !candidateFactsMatch(candidate.Build, facts.Build) {
				last = ErrCoreIdentityMismatch
				return fmt.Errorf("%w: %v", ErrCoreFactsUnavailable, last)
			} else if bindErr := s.host.BindCoreFacts(ownership, facts); bindErr == nil {
				if s.opts.Test {
					s.captureTestRegistry(facts.Identity)
				} else if control, data, addrErr := ReadCoreConfigAddrs(launch.ConfigPath); addrErr == nil {
					s.captureFormalRegistry(facts, control, data, launch.StateDir)
				}
				return nil
			} else {
				last = bindErr
			}
		} else {
			last = probeErr
		}
		observation, observeErr := s.host.Observe(ctx)
		if observeErr == nil && observation.State == ObservationExited {
			return fmt.Errorf("%w: child exited before verified lifecycle", ErrCoreFactsUnavailable)
		}
		if now := time.Now(); now.After(deadline) {
			// A live child whose control listener is still closed has not begun
			// serving (for example a first-start migration). Renew the ordinary
			// budget so it starts counting once the listener opens; never past
			// the migration bound and never for a child that already exited.
			if !now.Before(migrationDeadline) || !controlListenerClosed(launch.ConfigPath) {
				return fmt.Errorf("%w: %v", ErrCoreFactsUnavailable, last)
			}
			if !slowLogged {
				s.logCode("core_start_waiting_for_listener")
				slowLogged = true
			}
			deadline = now.Add(coreProbeTotalLimit)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// controlListenerClosed reports only a definite refusal on the configured
// loopback control address. An unreadable config or any other dial outcome is
// not evidence that the Core is still preparing.
func controlListenerClosed(configPath string) bool {
	control, _, err := ReadCoreConfigAddrs(configPath)
	if err != nil {
		return false
	}
	listening, err := platform.TCPAddrListening(control)
	return err == nil && !listening
}

func (s *Server) runManualStop(ctx context.Context, id lifecycle.OperationID, digest string, core lifecycle.Identity, owned bool) {
	if s.store.fixtureFence() != nil {
		return
	}
	defer s.releaseReservation(id)
	var err error
	if owned {
		err = s.host.gracefulStop(id, core)
	} else {
		err = s.externalShutdown(ctx, id, core)
	}
	if err != nil {
		s.logCode("core_stop_failed")
		s.recordTerminal(id, digest, lifecycle.CommandFailed, lifecycle.CodeIO)
		return
	}
	s.logCode("core_stop_requested")
	if owned {
		_, err = s.waitExit(s.ctx, core, ManagerManualWait)
	} else {
		err = s.waitExternalExit(ctx, core, ManagerManualWait)
	}
	if err != nil {
		s.logCode("core_stop_timeout")
		s.recordTerminal(id, digest, lifecycle.CommandFailed, ResultCoreStopTimeout)
		return
	}
	if owned {
		s.recordTerminal(id, digest, lifecycle.CommandCompleted, ResultCoreStopRequested)
	} else {
		s.completeManualStop(id, digest, core, lifecycle.CommandCompleted, ResultCoreStopRequested)
	}
}

func (s *Server) clearManualStop(id lifecycle.OperationID, core lifecycle.Identity) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	journal := s.currentJournal()
	if journal.ManualStop == nil || journal.ManualStop.OperationID != id {
		return
	}
	_, _, _ = s.commitLocked(ManualStopEndedEvent{OperationID: id, ExpectedRevision: journal.Revision, Identity: core})
}

// claimRestartContinuation serializes the exact captured plan with force and
// abort acceptance. No source/target verification I/O runs under writeMu.
func (s *Server) claimRestartContinuation(p *manualRestartPlan) (bool, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if !s.restartPlanCurrentLocked(p, false) {
		return false, nil
	}
	next := p.launch
	next.CandidateID = p.target.candidate.CandidateID
	_, _, err := s.commitLocked(ManualStopEndedEvent{OperationID: p.id, ExpectedRevision: s.currentJournal().Revision, Identity: p.core, NextTarget: &next})
	return err == nil, err
}

func (s *Server) abortRestart(id lifecycle.OperationID, code string) {
	s.abortRestartWith(id, code)
}

func (s *Server) abortRestartWith(id lifecycle.OperationID, code string) {
	if code == "" {
		code = lifecycle.CodeIO
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	journal := s.currentJournal()
	if journal.ManualStop == nil || journal.ManualStop.OperationID != id || journal.ManualStop.Kind != lifecycle.MethodRestartNow {
		return
	}
	_, _, _ = s.commitLocked(AbortRestartEvent{OperationID: id, ExpectedRevision: journal.Revision, ResultCode: code})
}

func (s *Server) runForce(ctx context.Context, forceID lifecycle.OperationID, digest string, stopID lifecycle.OperationID, core lifecycle.Identity, acceptedRevision lifecycle.Revision) {
	if s.store.fixtureFence() != nil {
		return
	}
	_ = ctx
	_ = acceptedRevision
	notSent, err := s.host.ForceStop(core, stopID)
	code := lifecycle.ResultCoreForceSent
	state := lifecycle.CommandCompleted
	resultCode := code
	if err != nil {
		state = lifecycle.CommandFailed
		resultCode = lifecycle.CodeIO
		if errors.Is(err, ErrStopNotCurrent) || errors.Is(err, ErrChildExited) {
			resultCode = lifecycle.CodeCoreNotOwned
		} else if errors.Is(err, ErrForceEarly) {
			resultCode = lifecycle.CodeCoreForceEarly
		}
	}
	receipt := lifecycle.CommandReceipt{ID: forceID, RequestDigest: digest, State: state, ResultCode: resultCode}
	for attempts := 0; attempts < 8; attempts++ {
		s.writeMu.Lock()
		journal := s.currentJournal()
		if journal.ManualStop == nil || journal.ManualStop.OperationID != stopID {
			s.writeMu.Unlock()
			return
		}
		if journal.ManualStop.ForceAttempt != nil {
			receipt.AcceptedRevision = journal.ManualStop.ForceAttempt.Receipt.AcceptedRevision
		}
		next, _, err := s.commitContext(ctx, ForceTerminalEvent{
			ExpectedRevision: journal.Revision,
			StopOperationID:  stopID,
			Receipt:          receipt,
			NotSent:          err != nil && notSent,
		})
		s.writeMu.Unlock()
		if err == nil {
			_ = next
			if state == lifecycle.CommandCompleted {
				s.logCode("core_force_sent")
			} else {
				s.logCode("core_force_failed")
			}
			return
		}
		if !errors.Is(err, ErrStaleEvent) {
			s.logCode("core_force_persist_failed")
			return
		}
	}
}

// completeManualStop durably ends the exact matching manual reservation and
// records the command outcome under the same arbitration boundary.
func (s *Server) completeManualStop(id lifecycle.OperationID, digest string, core lifecycle.Identity, state, resultCode string) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	journal := s.currentJournal()
	if journal.ManualStop != nil && journal.ManualStop.OperationID == id {
		next, _, err := s.commitLocked(ManualStopEndedEvent{
			OperationID: id, ExpectedRevision: journal.Revision, Identity: core,
		})
		if err != nil {
			return
		}
		journal = next
	}
	for _, receipt := range journal.RecentCommands {
		if receipt.ID != id || receipt.RequestDigest != digest {
			continue
		}
		receipt.State = state
		receipt.ResultCode = resultCode
		_, _, _ = s.commitLocked(RecordCommandEvent{ExpectedRevision: journal.Revision, Receipt: receipt})
		return
	}
}

func (s *Server) recordTerminal(id lifecycle.OperationID, digest, state, resultCode string) {
	for attempts := 0; attempts < 8; attempts++ {
		s.writeMu.Lock()
		journal := s.currentJournal()
		var current lifecycle.CommandReceipt
		found := false
		for _, receipt := range journal.RecentCommands {
			if receipt.ID == id {
				current, found = receipt, true
				break
			}
		}
		if !found {
			s.writeMu.Unlock()
			return
		}
		receipt := current
		receipt.State = state
		receipt.ResultCode = resultCode
		_, _, err := s.commitLocked(RecordCommandEvent{ExpectedRevision: journal.Revision, Receipt: receipt})
		s.writeMu.Unlock()
		if err == nil || errors.Is(err, ErrReceiptConflict) {
			return
		}
		if !errors.Is(err, ErrStaleEvent) {
			return
		}
	}
}

// externalShutdown uses the verified C8 online manual-control path for a Core
// this manager does not own. The expected identity still binds the request.
func (s *Server) externalShutdown(ctx context.Context, id lifecycle.OperationID, core lifecycle.Identity) error {
	journal := s.currentJournal()
	if journal.ManualStop == nil {
		return ErrStopNotCurrent
	}
	client, err := NewCoreClient(journal.ManualStop.ConfigPath, journal.ManualStop.StateDir, core)
	if err != nil {
		return err
	}
	_, err = client.Shutdown(ctx, &id)
	return err
}

// waitExternalExit confirms a bounded external exit without reconstructing a
// Child or signalling a PID. Locks and both configured listeners must be free.
func (s *Server) waitExternalExit(ctx context.Context, core lifecycle.Identity, timeout time.Duration) error {
	journal := s.currentJournal()
	if journal.ManualStop == nil {
		return ErrStopNotCurrent
	}
	configPath, stateDir := journal.ManualStop.ConfigPath, journal.ManualStop.StateDir
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		exited, replaced, err := s.externalExitState(ctx, core, configPath, stateDir)
		if err != nil {
			return err
		}
		if replaced {
			return ErrCoreIdentityMismatch
		}
		if exited {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-deadline.C:
			return context.DeadlineExceeded
		case <-ticker.C:
		}
	}
}

func (s *Server) externalExitState(ctx context.Context, core lifecycle.Identity, configPath, stateDir string) (bool, bool, error) {
	var instance platform.Instance
	var err error
	if s.opts.Test {
		instance, err = platform.ReadTestInstance(s.opts.Paths.Root)
	} else {
		instance, err = platform.ReadInstance()
	}
	if err == nil {
		identity := lifecycle.Identity{PID: uint32(instance.PID), StartedAt: instance.StartedAt}
		if identity != core {
			return false, true, nil
		}
		return false, false, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return false, false, err
	}
	probeCtx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	facts, factsErr := ReadCoreFacts(probeCtx, configPath, stateDir)
	cancel()
	if factsErr == nil {
		if facts.Identity != core {
			return false, true, nil
		}
		return false, false, nil
	}
	control, data, addrErr := ReadCoreConfigAddrs(configPath)
	if addrErr != nil {
		return false, false, addrErr
	}
	if !portsFree(control) || !portsFree(data) {
		return false, false, nil
	}
	release, lockErr := platform.AcquireLock(stateDir)
	if lockErr != nil {
		return false, false, nil
	}
	if release() != nil {
		return false, false, nil
	}
	if s.opts.Test {
		held, heldErr := platform.TestCoreLockHeld(s.opts.Paths.Root)
		if heldErr != nil || held {
			return false, false, heldErr
		}
	} else {
		held, heldErr := platform.UserInstanceLockHeld()
		if heldErr != nil || held {
			return false, false, heldErr
		}
	}
	return true, false, nil
}

func (s *Server) externalInstance() (lifecycle.Identity, bool) {
	uncertain := false
	if s.opts.Test {
		instance, err := platform.ReadTestInstance(s.opts.Paths.Root)
		if err == nil {
			identity := lifecycle.Identity{PID: uint32(instance.PID), StartedAt: instance.StartedAt}
			if identity.Validate() != nil {
				return lifecycle.Identity{}, true
			}
			return identity, true
		}
		if !errors.Is(err, os.ErrNotExist) {
			return lifecycle.Identity{}, true
		}
		held, probeErr := platform.TestCoreLockHeld(s.opts.Paths.Root)
		if probeErr != nil || held {
			uncertain = true
		}
	} else {
		instance, err := platform.ReadInstance()
		if err == nil {
			identity := lifecycle.Identity{PID: uint32(instance.PID), StartedAt: instance.StartedAt}
			if identity.Validate() != nil {
				return lifecycle.Identity{}, true
			}
			return identity, true
		}
		if !errors.Is(err, os.ErrNotExist) {
			return lifecycle.Identity{}, true
		}
		held, probeErr := platform.UserInstanceLockHeld()
		if probeErr != nil || held {
			uncertain = true
		}
	}
	// A configured control port that still serves verified lifecycle facts is
	// evidence of a running Core even without a registry file.
	journal := s.currentJournal()
	if journal.LaunchTarget != nil && journal.LaunchTarget.ConfigPath != "" && journal.LaunchTarget.StateDir != "" {
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		facts, probeErr := ReadCoreFacts(ctx, journal.LaunchTarget.ConfigPath, journal.LaunchTarget.StateDir)
		cancel()
		if probeErr == nil {
			return facts.Identity, true
		}
		if control, data, addrErr := ReadCoreConfigAddrs(journal.LaunchTarget.ConfigPath); addrErr == nil {
			for _, addr := range []string{control, data} {
				if listening, listenErr := s.probeListener(addr); listenErr != nil || listening {
					uncertain = true
				}
			}
		}
	}
	return lifecycle.Identity{}, uncertain
}

func (s *Server) captureTestRegistry(identity lifecycle.Identity) {
	deadline := time.Now().Add(time.Second)
	for {
		instance, err := platform.ReadTestInstance(s.opts.Paths.Root)
		if err == nil {
			if instance.Test && int(identity.PID) == instance.PID && identity.StartedAt == instance.StartedAt {
				copy := instance
				s.mu.Lock()
				s.capturedRegistry = &copy
				s.mu.Unlock()
			}
			return
		}
		if !errors.Is(err, os.ErrNotExist) || time.Now().After(deadline) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// captureFormalRegistry records the exact formal instance published by the
// verified Core this manager launched. Reconciliation later accepts only this
// complete identity under the user-instance lock.
func (s *Server) captureFormalRegistry(facts CoreFacts, controlAddr, dataAddr, stateDir string) {
	// Core publishes its state directory after filepath.Abs, which cleans a
	// configured trailing separator. Match that same normalization before
	// comparing the complete captured instance.
	normalizedStateDir, err := filepath.Abs(stateDir)
	if err != nil {
		return
	}
	deadline := time.Now().Add(time.Second)
	for {
		instance, err := platform.ReadInstance()
		if err == nil {
			matches := !instance.Test && instance.PID == int(facts.Identity.PID) &&
				instance.StartedAt == facts.Identity.StartedAt &&
				instance.ControlAddr == controlAddr && instance.DataAddr == dataAddr &&
				instance.StateDir == normalizedStateDir
			if matches && facts.Build.Official() {
				matches = instance.Version == facts.Build.Version && instance.Commit == facts.Build.Commit
			}
			if matches {
				copy := instance
				s.mu.Lock()
				s.capturedFormal = &copy
				s.mu.Unlock()
			}
			return
		}
		if !errors.Is(err, os.ErrNotExist) || time.Now().After(deadline) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func (s *Server) reconcileFormalRegistry(identity lifecycle.Identity) {
	s.mu.RLock()
	captured := s.capturedFormal
	s.mu.RUnlock()
	if captured == nil || int(identity.PID) != captured.PID || identity.StartedAt != captured.StartedAt {
		return
	}
	removed, err := platform.RemoveFormalInstanceExact(*captured)
	if err != nil || !removed {
		return
	}
	s.mu.Lock()
	if s.capturedFormal == captured {
		s.capturedFormal = nil
	}
	s.mu.Unlock()
	s.logCode("core_instance_reconciled")
}

func (s *Server) reconcileTestRegistry(identity lifecycle.Identity) {
	s.mu.RLock()
	captured := s.capturedRegistry
	s.mu.RUnlock()
	if captured == nil || int(identity.PID) != captured.PID || identity.StartedAt != captured.StartedAt {
		return
	}
	removed, err := platform.RemoveTestInstanceExact(s.opts.Paths.Root, *captured)
	if err != nil || !removed {
		return
	}
	s.mu.Lock()
	if s.capturedRegistry == captured {
		s.capturedRegistry = nil
	}
	s.mu.Unlock()
	s.logCode("core_test_instance_reconciled")
}

func candidateFactsMatch(captured, actual lifecycle.Build) bool {
	if captured.Validate() != nil || actual.Validate() != nil {
		return false
	}
	if captured.Official() {
		return actual == captured
	}
	return actual.BuildID == captured.BuildID &&
		actual.CodeSHA256 == captured.CodeSHA256 &&
		actual.BinarySHA256 == captured.BinarySHA256
}

func coreProcessEnv(test bool, runtimeRoot string) []string {
	out := make([]string, 0, len(os.Environ())+1)
	for _, entry := range os.Environ() {
		// Replaced below: a duplicate key would not reach the child unchanged,
		// and the fixture coordinator hashes the exact intended environment.
		if strings.HasPrefix(entry, "ROUTER_TEST_INSTANCE=") || strings.HasPrefix(entry, "ROUTER_TEST_RUNTIME_ROOT=") {
			continue
		}
		out = append(out, entry)
	}
	value := "0"
	if test {
		value = "1"
		out = append(out, "ROUTER_TEST_RUNTIME_ROOT="+runtimeRoot)
	}
	return append(out, "ROUTER_TEST_INSTANCE="+value)
}

func (s *Server) launchConfigPath() string {
	journal := s.currentJournal()
	if journal.LaunchTarget != nil {
		return journal.LaunchTarget.ConfigPath
	}
	if journal.Job != nil {
		return journal.Job.Source.ConfigPath
	}
	return filepath.Join(s.opts.Paths.Root, "config.toml")
}

func (s *Server) launchStateDir() string {
	journal := s.currentJournal()
	if journal.LaunchTarget != nil {
		return journal.LaunchTarget.StateDir
	}
	if journal.Job != nil {
		return journal.Job.Source.StateDir
	}
	return filepath.Join(s.opts.Paths.Root, "state")
}

// startEngine runs the natural-idle executor. The first reconciliation happens
// before any step; Step itself enforces the one-attempt-per-second bound.
func (s *Server) startEngine() {
	if s.engine == nil {
		return
	}
	s.startWorker(func() {
		s.engine.Reconcile(s.ctx)
		ticker := time.NewTicker(250 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-s.stop:
				return
			case <-s.ctx.Done():
				return
			case <-ticker.C:
				if err := s.engine.Step(s.ctx, s.now()); err != nil {
					s.logCode("engine_step_failed")
				}
			}
		}
	})
}

func (s *Server) reconcileLoop() {
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-s.stop:
			return
		case <-ticker.C:
			s.reconcileOnce()
		}
	}
}

func (s *Server) reconcileOnce() {
	// Reaping is independent of manual-stop ownership. A manager-owned Core that
	// exits must never remain reported as verified merely because no manual stop
	// or receipt happened to exist.
	ctx := context.Background()
	observation, err := s.host.Observe(ctx)
	if err != nil {
		return
	}
	if observation.State == ObservationRunning {
		return
	}
	if observation.State == ObservationExited && observation.Verified && observation.Identity != nil {
		if s.opts.Test {
			s.reconcileTestRegistry(*observation.Identity)
		} else {
			s.reconcileFormalRegistry(*observation.Identity)
		}
	}
	journal := s.currentJournal()
	manual := journal.ManualStop
	if manual == nil {
		return
	}
	if journal.Execution != nil && journal.Execution.Kind == lifecycle.MethodRestartNow &&
		journal.Execution.OperationID == manual.OperationID {
		return
	}
	// An accepted force attempt must terminalize in its worker before the stop
	// binding is cleared. A manager crash is reconciled separately as unknown.
	if manual.ForceAttempt != nil && manual.ForceAttempt.Receipt.State == lifecycle.CommandStateAccepted {
		return
	}
	confirmed := observation.State == ObservationExited && observation.Identity != nil &&
		*observation.Identity == manual.Core
	if !confirmed {
		// A force path owns its own terminal receipt and never transfers stop
		// ownership to the external observation loop.
		if manual.ForceAttempt != nil {
			return
		}
		// A Core outside this manager's Child handle has no retained exit edge.
		// Require the exact bounded external proof before ending its reservation.
		exited, replaced, proofErr := s.externalExitState(ctx, manual.Core, manual.ConfigPath, manual.StateDir)
		if proofErr != nil || replaced || !exited {
			return
		}
	}

	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	current := s.currentJournal()
	if current.ManualStop == nil || current.ManualStop.OperationID != manual.OperationID {
		return
	}
	_, _, _ = s.commitLocked(ManualStopEndedEvent{OperationID: manual.OperationID, ExpectedRevision: current.Revision, Identity: manual.Core})
	s.logCode("core_stop_confirmed")
}

func (s *Server) errorFromCommit(req lifecycle.Request, err error) lifecycle.Reply {
	if errors.Is(err, fixturecoord.ErrAbort) {
		return errorReply(req, lifecycle.CodeUnsupported, nil)
	}
	code := mapError(err)
	if code == lifecycle.CodeRevisionConflict {
		status := s.status()
		return errorReply(req, code, &status)
	}
	return errorReply(req, code, nil)
}

func mapError(err error) string {
	switch {
	case errors.Is(err, ErrRevisionConflict):
		return lifecycle.CodeRevisionConflict
	case errors.Is(err, ErrStaleEvent):
		return lifecycle.CodeInvalidRequest
	case errors.Is(err, ErrTransactionBusy):
		return lifecycle.CodeTransactionBusy
	case errors.Is(err, ErrReceiptConflict):
		return lifecycle.CodeRequestIDConflict
	case errors.Is(err, ErrForceUnavailable):
		return lifecycle.CodeCoreForceAlreadyRequested
	default:
		return lifecycle.CodeIO
	}
}

func cloneBuild(build lifecycle.Build) *lifecycle.Build {
	copy := build
	return &copy
}

func writePrivateAtomic(path string, raw []byte) error {
	dir := filepath.Dir(path)
	if err := platform.EnsurePrivateDir(dir); err != nil {
		return err
	}
	f, err := platform.CreatePrivateTemp(dir, ".handoff-*")
	if err != nil {
		return err
	}
	name := f.Name()
	defer os.Remove(name)
	if _, err := f.Write(raw); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(name, path); err != nil {
		return err
	}
	return syncDir(dir)
}

func syncDir(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}
