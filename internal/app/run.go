package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"sluice/internal/catalog"
	"sluice/internal/config"
	"sluice/internal/control"
	"sluice/internal/coreruntime"
	"sluice/internal/credentials"
	"sluice/internal/decisions"
	"sluice/internal/platform"
	"sluice/internal/privacy"
)

// Stable CLI exit codes.
const (
	ExitSuccess     = 0
	ExitInput       = 2
	ExitUnavailable = 3
	ExitLiveFailed  = 4
)

// Build metadata. They are ordinary variables so a release build can override
// them with -ldflags -X; the defaults are deterministic and side-effect free.
var (
	Version   = "dev"
	Commit    = "none"
	BuildDate = "unknown"
)

const usageText = `Sluice

Usage:
  router [--config PATH] [--state-dir PATH] <command> [options]

Commands:
  init                          create the private config template and tokens
  serve                         run the foreground router core
  stop                          gracefully stop the running Core (up to 40s)
  migrate                       back up schema 3 and migrate to schema 4 (Core stopped)
  keys unprotect --confirm      decrypt provider keys in router.json (Core stopped)
  status [--json]               read the local control snapshot
  status --brief [--json]       compact Core, link and provider health summary
  use <ACCOUNT> [--endpoint ID] [--json]  select an account ID on the running Core
  requests [--failed] [--since TIME] [--until TIME] [--endpoint ID] [--provider ID]
           [--error CODE] [--status N] [--session ses_...] [--limit N] [--json]
                                query retained request history (read-only)
  request <REQUEST_ID> [--log] [--json]
                                inspect one request decision, attempts and errors
  routes [--endpoint ID] [--json]  print link target order, groups and provider limits
  provider list [--json]        list provider presets and their recommended models
  provider capabilities [--json]  list the offline source capability inventory
  config check                  validate a candidate configuration
  doctor [--json]               offline path, permission and account credential checks
  doctor --live [--provider ID] [--json]  one request per account; may incur cost
  integrate opencode --print [--opencode-version 1|2]  print a v1 (default) or v2 fragment
  supervise describe            print the current Core build and format set
  supervise bootstrap APP       stage the signed bundled Core privately
  supervise migration-preflight read-only directory migration preflight
  supervise register-custom --settings-file PATH  stage a captured custom router
  supervise run                 run the independent manager (verified copy only)
  version                       print build metadata
  help                          print this help

For doctor, --provider is a compatibility account filter; ID is an account ID.
Global options must appear before the command. Provider configuration saved in
the GUI (router.json) applies to the running Core without a restart. Edits to
config.toml require a restart. Use/status operate on the running Core.`

// maxConfigReadBytes bounds every configuration read. The limit is not
// configuration; an oversized file is rejected rather than truncated.
const maxConfigReadBytes = 1 << 20

// cliDeps are the explicit, immutable dependencies of one CLI invocation. They
// replace package-level mutable seams so tests inject behaviour instead of
// mutating globals.
type cliDeps struct {
	privacyRepositoryOptions privacy.RepositoryOptions
	privacyAncestor          func(string) (*os.Root, error)
	controlFetch             func(context.Context, string, string) ([]byte, error)
	controlCall              controlRequestFunc
	controlPost              func(context.Context, string, string, string, string) (control.SelectionResult, error)
	build                    func() control.CoreBuild
	defaultPaths             func() (platform.Paths, error)
	probeTransport           http.RoundTripper
	// loadCatalog supplies the key-free provider templates doctor projects into
	// its targets. Production uses the frozen catalog; tests inject a synthetic
	// key-free catalog so no real provider is ever contacted.
	loadCatalog           func() ([]catalog.Template, error)
	migrationRouterWrite  func(context.Context, string, credentials.RouterDocument) (credentials.AccountWriteResult, error)
	migrationConfigWrite  func(context.Context, string, []byte) (credentials.AccountWriteResult, error)
	migrationReportEnsure func(string, credentials.ConversionReport) error
	migrationBackupSync   func(string) error
	// routerKeyMigration, routerKeyStageCleanup and readRouterSnapshot are the
	// encrypted-key offline seams. Protection is automatic at startup; the
	// unprotect command uses these without constructing a real key codec in
	// tests.
	routerKeyMigration    func(context.Context, string, bool) error
	routerKeyStageCleanup func(string) error
	readRouterSnapshot    func(string) (credentials.RouterDocument, string, error)
	// resolveRuntimePaths and runtimeTrust are explicit staging dependencies.
	// Production uses the fixed private layout and the release verifier; tests
	// inject isolated paths and fixture verification without any global switch.
	resolveRuntimePaths func() (platform.RuntimePaths, error)
	runtimeTrust        *coreruntime.TrustPolicy
	managerExecutable   func() (string, error)
	// migrateLegacyPaths is set only by productionCLIDeps. A nil value means
	// "do not migrate", so an in-package test that constructs cliDeps{} can
	// never touch the developer's real HOME.
	migrateLegacyPaths func(context.Context) error
	// resolveMigrationPreflight is the read-only counterpart of
	// migrateLegacyPaths. It is set only by productionCLIDeps; a nil value keeps
	// the preflight unavailable instead of falling back to the default layout.
	resolveMigrationPreflight func(context.Context) (migrationPreflightReceipt, error)
	// verifyDecisionABI is the Core startup ABI check. A nil seam performs no
	// check, which keeps in-package tests independent of the linked library.
	verifyDecisionABI func() error
}

// productionCLIDeps returns the real OS paths, the fixed provider endpoints and
// the default transport.
func productionCLIDeps() cliDeps {
	return cliDeps{
		controlFetch:              fetchSnapshot,
		controlPost:               postSelection,
		defaultPaths:              platform.DefaultPaths,
		probeTransport:            http.DefaultTransport,
		loadCatalog:               catalog.Load,
		resolveRuntimePaths:       productionRuntimePaths,
		migrateLegacyPaths:        migrateLegacyDefaultPaths,
		resolveMigrationPreflight: migrationPreflight,
		verifyDecisionABI:         decisions.Verify,
	}
}

// cliEnv carries the parsed process-level inputs for one CLI invocation.
type cliEnv struct {
	ctx        context.Context
	stdout     io.Writer
	stderr     io.Writer
	configFlag string
	stateFlag  string
	deps       cliDeps
}

// Run executes one CLI command with the production dependencies and returns a
// process exit code: 0 success, 2 input/configuration, 3 local
// service/storage/listener unavailable, 4 an explicit live probe failure.
// stdout carries only structured output when a --json flag is set; stderr
// carries stable human errors.
func Run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	return runWithDeps(ctx, args, stdout, stderr, productionCLIDeps())
}

// RunWithPrivacyContainer runs with a trusted caller's explicitly provisioned
// durable container instead of the host account container. The root is borrowed:
// the caller must keep it open until return and remains responsible for closing
// it. Nil or invalid capabilities never fall back to ambient provisioning.
// This is an in-process capability, not a CLI or environment override.
func RunWithPrivacyContainer(ctx context.Context, args []string, stdout, stderr io.Writer, container *os.Root) int {
	deps := productionCLIDeps()
	deps.privacyAncestor = func(state string) (*os.Root, error) {
		return provisionPrivacyInContainer(container, state)
	}
	return runWithDeps(ctx, args, stdout, stderr, deps)
}

// runWithDeps is Run with explicit dependencies. It is the single implemented
// entry point so no test needs to mutate package state.
func runWithDeps(ctx context.Context, args []string, stdout, stderr io.Writer, deps cliDeps) int {
	if ctx == nil {
		ctx = context.Background()
	}
	if stdout == nil {
		stdout = io.Discard
	}
	if stderr == nil {
		stderr = io.Discard
	}
	if deps.defaultPaths == nil {
		deps.defaultPaths = platform.DefaultPaths
	}
	if deps.controlFetch == nil {
		deps.controlFetch = fetchSnapshot
	}
	if deps.controlCall == nil {
		deps.controlCall = requestControl
	}
	if deps.build == nil {
		deps.build = func() control.CoreBuild { return control.CoreBuild{Version: Version, Commit: Commit} }
	}
	if deps.controlPost == nil {
		deps.controlPost = postSelection
	}
	if deps.probeTransport == nil {
		deps.probeTransport = http.DefaultTransport
	}
	if deps.loadCatalog == nil {
		deps.loadCatalog = catalog.Load
	}
	if deps.resolveRuntimePaths == nil {
		deps.resolveRuntimePaths = productionRuntimePaths
	}
	if deps.verifyDecisionABI != nil {
		if err := deps.verifyDecisionABI(); err != nil {
			fmt.Fprintln(stderr, err)
			return ExitInput
		}
	}

	global := flag.NewFlagSet("router", flag.ContinueOnError)
	global.SetOutput(stderr)
	global.Usage = func() { fmt.Fprintln(stderr, usageText) }
	configFlag := global.String("config", "", "explicit configuration file path")
	stateFlag := global.String("state-dir", "", "explicit private state directory")
	if err := global.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return ExitSuccess
		}
		return ExitInput
	}
	rest := global.Args()
	if len(rest) == 0 {
		fmt.Fprintln(stderr, usageText)
		return ExitInput
	}

	env := cliEnv{ctx: ctx, stdout: stdout, stderr: stderr, configFlag: *configFlag, stateFlag: *stateFlag, deps: deps}
	if os.Getenv("ROUTER_TEST_INSTANCE") == "1" && (rest[0] == "serve" || rest[0] == "init" || rest[0] == "migrate" || rest[0] == "keys") {
		defaults, err := deps.defaultPaths()
		if err != nil {
			return env.fail(ExitInput, "ROUTER_TEST_INSTANCE default paths unavailable")
		}
		paths, err := platform.ResolveTestPaths(*configFlag, *stateFlag, defaults)
		if err != nil {
			return env.fail(ExitInput, "ROUTER_TEST_INSTANCE requires explicit config/state outside default directories")
		}
		env.configFlag, env.stateFlag = paths.ConfigPath, paths.StateDir
	}
	switch rest[0] {
	case "init":
		return env.runInit(rest[1:])
	case "serve":
		return env.runServe(rest[1:])
	case "stop":
		return env.runStop(rest[1:])
	case "migrate":
		return env.runMigrate(rest[1:])
	case "keys":
		return env.runKeys(rest[1:])
	case "status":
		return env.runStatus(rest[1:])
	case "requests":
		return env.runRequests(rest[1:])
	case "request":
		return env.runRequest(rest[1:])
	case "routes":
		return env.runRoutes(rest[1:])
	case "use":
		return env.runUse(rest[1:])
	case "provider":
		return env.runRoutingList(rest[0], rest[1:])
	case "config":
		return env.runConfigCheck(rest[1:])
	case "doctor":
		return env.runDoctor(rest[1:])
	case "integrate":
		return env.runIntegrate(rest[1:])
	case "supervise":
		return env.runSupervise(rest[1:])
	case "version":
		return env.runVersion(rest[1:])
	case "help":
		if len(rest) != 1 {
			fmt.Fprintln(stderr, "usage: sluice help")
			return ExitInput
		}
		fmt.Fprintln(stdout, usageText)
		return ExitSuccess
	default:
		fmt.Fprintf(stderr, "sluice: unknown command %q\n", rest[0])
		fmt.Fprintln(stderr, usageText)
		return ExitInput
	}
}

// legacyMigrationInspectionEnabled excludes isolated test and fixture runs. The
// path flags are deliberately not part of this check: the supervisor always
// resolves the OS default runtime root, so a pending legacy root would be
// bypassed if an explicit --config/--state-dir silently skipped migration.
// Explicit CLI paths are handled by the caller instead.
func (e cliEnv) legacyMigrationInspectionEnabled() bool {
	return e.deps.migrateLegacyPaths != nil &&
		os.Getenv("ROUTER_TEST_INSTANCE") != "1" && os.Getenv("ROUTER_TEST_RUNTIME_ROOT") == ""
}

// migrateBeforeRoot runs the one-time directory migration and maps its failure
// to the command exit. A root-creating caller invokes it only after its own
// argument validation and before its first default directory could be created.
// Read-only commands, help/version and custom registration never call it.
// Callers that accept a caller-owned --config/--state-dir pair decide
// themselves whether a default root is still in play.
func (e cliEnv) migrateBeforeRoot() int {
	if !e.legacyMigrationInspectionEnabled() {
		return ExitSuccess
	}
	if err := e.deps.migrateLegacyPaths(e.ctx); err != nil {
		return e.failPlatform(err)
	}
	return ExitSuccess
}

// prepareRootCreation is the gate before init, serve and migrate. A single
// explicit half would mix a custom path with a default root that may still be
// waiting to be migrated, so both halves are required or neither. A complete
// explicit pair does not migrate its caller-owned config and state paths, but
// these commands still take the user instance lock in the default root; an
// explicit run must therefore not pre-create that root while a legacy data
// root is still pending.
func (e cliEnv) prepareRootCreation() int {
	if e.configFlag != "" || e.stateFlag != "" {
		if e.configFlag != "" && e.stateFlag != "" {
			return e.refusePendingLegacyRoot()
		}
		return e.fail(ExitInput, "--config and --state-dir must be specified together")
	}
	return e.migrateBeforeRoot()
}

// refusePendingLegacyRoot keeps an explicit-path invocation from creating the
// current default user root while a legacy data root still has to move. The
// user instance lock lives in that default root, so proceeding would turn the
// next default start into a both-roots conflict. The check only inspects
// paths; a log-only legacy root does not block, because logs move later once a
// current data root exists to lock.
func (e cliEnv) refusePendingLegacyRoot() int {
	if !e.legacyMigrationInspectionEnabled() {
		return ExitSuccess
	}
	state, err := e.classifyLegacyDefaults()
	if err != nil {
		return e.failPlatform(err)
	}
	if state == legacyMigrationRequired {
		return e.fail(ExitUnavailable,
			"a legacy Sluice directory is still present; start Sluice once without --config or --state-dir to finish the directory migration; nothing was changed")
	}
	return ExitSuccess
}

// legacyMigrationRootState is the read-only classification used to refuse an
// explicit-path root creation while a default data root still needs migration.
// It never creates a root and never takes a lock.
type legacyMigrationRootState int

const (
	legacyMigrationNone legacyMigrationRootState = iota
	legacyMigrationCurrentOnly
	legacyMigrationRequired
	legacyMigrationConflict
)

func (e cliEnv) classifyLegacyDefaults() (legacyMigrationRootState, error) {
	legacy, current, err := legacyMigrationLayouts()
	if err != nil {
		return legacyMigrationNone, err
	}
	return classifyLegacyDataRoots(legacy, current)
}

func legacyMigrationLayouts() (legacy, current platform.AppLayout, err error) {
	legacyPaths, err := platform.LegacyDefaultPaths()
	if err != nil {
		return platform.AppLayout{}, platform.AppLayout{}, err
	}
	currentPaths, err := platform.DefaultPaths()
	if err != nil {
		return platform.AppLayout{}, platform.AppLayout{}, err
	}
	return platform.LayoutFor(legacyPaths), platform.LayoutFor(currentPaths), nil
}

// classifyLegacyDataRoots reports whether any default data directory still
// needs the one-time migration. Both-roots and unsafe roots are reported
// separately so the caller can fail closed before a command creates anything.
func classifyLegacyDataRoots(legacy, current platform.AppLayout) (legacyMigrationRootState, error) {
	hasLegacy, hasCurrent := false, false
	for _, pair := range migrationRootPairs(legacy, current) {
		if pair.isLog {
			continue
		}
		oldExists, err := migrationRootExists(pair.old)
		if err != nil {
			return legacyMigrationNone, migrationFailure(platform.CodeMigrationFailed, "legacy %s directory is unsafe: %v", pair.name, err)
		}
		newExists, err := migrationRootExists(pair.new)
		if err != nil {
			return legacyMigrationNone, migrationFailure(platform.CodeMigrationFailed, "current %s directory is unsafe: %v", pair.name, err)
		}
		if oldExists && newExists {
			return legacyMigrationConflict, nil
		}
		hasLegacy = hasLegacy || oldExists
		hasCurrent = hasCurrent || newExists
	}
	switch {
	case hasLegacy:
		return legacyMigrationRequired, nil
	case hasCurrent:
		return legacyMigrationCurrentOnly, nil
	default:
		return legacyMigrationNone, nil
	}
}

// paths resolves the effective config path and state directory. Explicit CLI
// overrides win; otherwise the OS defaults are used.
func (e cliEnv) paths() (configPath, stateDir string, err error) {
	if e.configFlag != "" && e.stateFlag != "" {
		return e.configFlag, e.stateFlag, nil
	}
	defaultPaths := e.deps.defaultPaths
	if defaultPaths == nil {
		defaultPaths = platform.DefaultPaths
	}
	defaults, err := defaultPaths()
	if err != nil {
		return "", "", err
	}
	configPath, stateDir = defaults.ConfigPath, defaults.StateDir
	if e.configFlag != "" {
		configPath = e.configFlag
	}
	if e.stateFlag != "" {
		stateDir = e.stateFlag
	}
	return configPath, stateDir, nil
}

// currentBuild is the expected release identity for every control read. Tests
// inject it so a release-mode mismatch is covered without mutating globals.
func (e cliEnv) currentBuild() control.CoreBuild {
	if e.deps.build != nil {
		return e.deps.build()
	}
	return control.CoreBuild{Version: Version, Commit: Commit}
}

func loadRoutingConfig(path string) (config.Loaded, error) {
	raw, err := readBoundedFile(path, maxConfigReadBytes)
	if err != nil {
		return config.Loaded{}, err
	}
	return config.ParseLoaded(raw)
}

// readBoundedFile reads at most max bytes and rejects an oversized object
// instead of silently truncating it.
func readBoundedFile(path string, max int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > max {
		return nil, fmt.Errorf("file exceeds %d bytes", max)
	}
	return data, nil
}

// runVersion prints deterministic build metadata and touches no state. Any
// trailing argument is rejected before any path resolution or side effect.
func (e cliEnv) runVersion(args []string) int {
	if len(args) != 0 {
		fmt.Fprintln(e.stderr, "usage: sluice version")
		return ExitInput
	}
	fmt.Fprintf(e.stdout, "sluice %s commit=%s built=%s test_build=%t\n", Version, Commit, BuildDate, testBuild)
	return ExitSuccess
}

// runInit creates the private config parent, the private state directory and
// the three independent installation secrets. An existing config template is
// never overwritten. Any trailing argument is rejected before path resolution
// or any filesystem side effect.
func (e cliEnv) runInit(args []string) int {
	if len(args) != 0 {
		fmt.Fprintln(e.stderr, "usage: sluice init")
		return ExitInput
	}
	if code := e.prepareRootCreation(); code != ExitSuccess {
		return code
	}
	userRelease, err := acquireUserInstance(e.stderr)
	if err != nil {
		return ExitUnavailable
	}
	defer userRelease()
	configPath, stateDir, err := e.paths()
	if err != nil {
		return e.fail(ExitInput, "could not resolve the default paths")
	}
	// Establish the OS-container premise before any generic state mkdir chain.
	provision := e.deps.privacyAncestor
	if provision == nil {
		provision = provisionPrivacyAncestor
	}
	anchor, _ := provision(stateDir)
	defer func() {
		if anchor != nil {
			_ = anchor.Close()
		}
	}()
	if err := platform.EnsurePrivateDir(stateDir); err != nil {
		return e.failPlatform(err)
	}
	release, err := platform.AcquireLock(stateDir)
	if err != nil {
		return e.fail(ExitUnavailable, "stop Core before running sluice init")
	}
	defer release()
	// Leave legacy installations untouched so init cannot block explicit migration.
	if raw, err := readBoundedFile(configPath, maxConfigReadBytes); err == nil {
		if _, err := config.ParseSchema3(raw); err == nil {
			return e.fail(ExitInput, "schema 3 requires migration; run sluice migrate")
		}
	}
	if err := platform.EnsurePrivateDir(filepath.Dir(configPath)); err != nil {
		return e.failPlatform(err)
	}
	if err := platform.EnsureState(stateDir); err != nil {
		return e.failPlatform(err)
	}
	privacyOptions := e.deps.privacyRepositoryOptions
	privacyOptions.DurableAncestor = anchor
	repo, privacyErr := privacy.OpenRepository(stateDir, privacyOptions)
	if anchor != nil {
		_ = anchor.Close()
		anchor = nil
	}
	if privacyErr != nil || repo == nil {
		return e.fail(ExitUnavailable, "privacy configuration could not be initialized")
	}
	available := repo.Inspect().Available
	_ = repo.Close()
	if !available {
		return e.fail(ExitUnavailable, "privacy configuration could not be initialized")
	}
	if _, statErr := os.Lstat(configPath); statErr == nil {
		fmt.Fprintf(e.stdout, "config already exists, left unchanged: %s\n", configPath)
	} else if errors.Is(statErr, os.ErrNotExist) {
		if err := platform.WritePrivateFile(configPath, []byte(initConfigTemplate)); err != nil {
			return e.failPlatform(err)
		}
		fmt.Fprintf(e.stdout, "wrote config template: %s\n", configPath)
	} else {
		return e.fail(ExitUnavailable, "the config path could not be inspected")
	}
	routerPath := filepath.Join(stateDir, "router.json")
	if info, err := os.Lstat(routerPath); err == nil {
		if !info.Mode().IsRegular() {
			return e.fail(ExitUnavailable, "router configuration is not a regular file")
		}
	} else if errors.Is(err, os.ErrNotExist) {
		if _, err := credentials.WriteRouter(routerPath, credentials.EmptyRouter()); err != nil {
			return e.fail(ExitUnavailable, "router configuration could not be initialized")
		}
	} else {
		return e.fail(ExitUnavailable, "router configuration path could not be inspected")
	}
	fmt.Fprintf(e.stdout, "state directory initialized: %s\n", stateDir)
	fmt.Fprintln(e.stdout, "next: run `sluice config check` and `sluice serve`; connect provider accounts before sending model requests")
	return ExitSuccess
}

// initConfigTemplate is a declaration-only config, ready without any accounts.
const initConfigTemplate = `# Sluice config template created by ` + "`sluice init`" + `.
# Provider accounts are separate; never put credentials in TOML.
# Restart after configuration edits.

schema_version = 4

[server]
data_addr = "127.0.0.1:8787"
control_addr = "127.0.0.1:8788"

`

// runConfigCheck validates a candidate configuration offline. It reads no
// credential and opens no socket.
func (e cliEnv) runConfigCheck(args []string) int {
	if len(args) != 1 || args[0] != "check" {
		fmt.Fprintln(e.stderr, "usage: sluice config check")
		return ExitInput
	}
	configPath, stateDir, err := e.paths()
	if err != nil {
		return e.fail(ExitInput, "could not resolve the config path")
	}
	cfg, err := loadRoutingConfig(configPath)
	if err != nil {
		return e.failConfig(err)
	}
	view, err := e.doctorView(cfg, stateDir)
	if err != nil {
		return e.fail(ExitInput, "router configuration invalid: "+err.Error())
	}
	fmt.Fprintf(e.stdout, "configuration OK (%s, candidate not activated, revision %s)\n", configPath, view.Graph().PublicRevision())
	return ExitSuccess
}

// runStatus reads the control snapshot using only the configured control
// address and the Router-owned control token.
func (e cliEnv) runStatus(args []string) int {
	fs := flag.NewFlagSet("status", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	asJSON := fs.Bool("json", false, "print the snapshot as JSON")
	brief := fs.Bool("brief", false, "print a compact diagnostic summary")
	if err := fs.Parse(args); err != nil {
		return e.fail(ExitInput, "invalid status inspection arguments")
	}
	if fs.NArg() != 0 {
		fmt.Fprintln(e.stderr, "usage: sluice status [--brief] [--json]")
		return ExitInput
	}
	if *brief {
		return e.runStatusBrief(*asJSON)
	}
	snapshot, err := e.readControlSnapshot()
	if err != nil {
		return e.failControlRead(err)
	}
	if *asJSON {
		blob, err := json.MarshalIndent(snapshot, "", "  ")
		if err != nil {
			return e.fail(ExitUnavailable, "the snapshot could not be encoded")
		}
		fmt.Fprintln(e.stdout, string(blob))
		return ExitSuccess
	}
	printStatus(e.stdout, snapshot)
	return ExitSuccess
}

func printStatus(out io.Writer, snapshot control.Snapshot) {
	if c := snapshot.Core; c != nil {
		marker := ""
		if c.Test {
			marker = " (test)"
		}
		fmt.Fprintf(out, "core: pid=%d version=%s started=%d%s\n", c.PID, sanitizeDisplay(c.Version), c.StartedAt, marker)
	}
	fmt.Fprintf(out, "data_state: %s\n", snapshot.DataState)
	fmt.Fprintf(out, "ready: %t\n", snapshot.Status.Ready)
	fmt.Fprintf(out, "telemetry_degraded: %t\ninflight_requests: %d\n", snapshot.Status.TelemetryDegraded, snapshot.Status.InflightRequests)
	for _, v := range snapshot.Selections {
		fmt.Fprintf(out, "endpoint: %s current: %s default: %s generation: %s selected_at: %s\n", sanitizeDisplay(v.Endpoint), sanitizeDisplay(v.Current), sanitizeDisplay(v.Default), sanitizeDisplay(v.Generation), sanitizeDisplay(v.SelectedAt))
		if v.ResetFrom != nil {
			fmt.Fprintf(out, "保存的选择 %s 已不在配置中，已回到 default %s\n", sanitizeDisplay(*v.ResetFrom), sanitizeDisplay(v.Default))
		}
		ids := make([]string, 0, len(v.FinishingSessions))
		for id := range v.FinishingSessions {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		for _, id := range ids {
			fmt.Fprintf(out, "%s: %d 个会话正在跑完当前这一轮\n", sanitizeDisplay(id), v.FinishingSessions[id])
		}
	}
	if snapshot.UsageTodayUTC == nil {
		fmt.Fprintln(out, "usage_today_utc: N/A (unknown, not zero)")
	} else {
		fmt.Fprintf(out, "usage_today_utc: %s (coverage=retained_records)\n", sanitizeDisplay(snapshot.UsageTodayUTC.Day))
		for _, v := range snapshot.UsageTodayUTC.Providers {
			rate := "N/A"
			if v.CacheHitRate != nil {
				rate = fmt.Sprintf("%.1f%%", *v.CacheHitRate*100)
			}
			fmt.Fprintf(out, "provider: %s requests: %d errors: %d complete: %d unknown: %d cache: %s\n", sanitizeDisplay(v.Provider), v.Requests, v.Errors, v.CompleteUsageRequests, v.UnknownUsageRequests, rate)
		}
	}
	for _, r := range snapshot.RecentRequests {
		fmt.Fprintf(out, "request: %s endpoint: %s provider: %s turn: %s decision: %s generation: %s status: %s\n", sanitizeDisplay(r.RequestID), sanitizeDisplay(r.Endpoint), sanitizeDisplay(r.Provider), sanitizeDisplay(r.Turn), sanitizeDisplay(r.Decision), sanitizeDisplay(r.SelectionGeneration), sanitizeDisplay(r.Status))
		fmt.Fprintf(out, "  tokens cached: %s prompt: %s output: %s\n", displayTokenCount(r.Usage.CachedTokens), displayTokenCount(r.Usage.PromptTokens), displayTokenCount(r.Usage.OutputTokens))
	}
	fmt.Fprintf(out, "config_revision: %s\n", sanitizeDisplay(snapshot.ConfigRevision))
}

func displayTokenCount(value *int64) string {
	if value == nil {
		return "?"
	}
	return fmt.Sprint(*value)
}

// controlRequest is one bounded loopback control read or query. Body is only
// sent for writes; every caller supplies a fixed path and a response bound.
type controlRequest struct {
	Method string
	Path   string
	Body   []byte
	Limit  int64
	// Details opts into additive privacy detail fields with the same fixed
	// native header the GUI uses. An older Core ignores it.
	Details bool
}

type controlRequestFunc func(context.Context, string, string, controlRequest) ([]byte, error)

// fetchSnapshot performs the bounded, no-redirect loopback snapshot read.
func fetchSnapshot(ctx context.Context, addr, token string) ([]byte, error) {
	return requestControl(ctx, addr, token, controlRequest{Method: http.MethodGet, Path: "/api/v3/snapshot", Limit: control.MaxSnapshotBytes})
}

// requestControl is the single local control HTTP client. It follows no
// redirects, pins the Host header, and never reads more than the caller's
// response bound. Only the fixed control paths below are accepted.
func requestControl(ctx context.Context, addr, token string, in controlRequest) ([]byte, error) {
	if !canonicalDataAddr(addr) || token == "" || !allowedControlRequest(in) {
		return nil, &controlReadError{ExitCode: ExitUnavailable, Code: "control_response_invalid"}
	}
	client := &http.Client{
		Timeout: 5 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	var body io.Reader
	if in.Body != nil {
		body = bytes.NewReader(in.Body)
	}
	req, err := http.NewRequestWithContext(ctx, in.Method, "http://"+addr+in.Path, body)
	if err != nil {
		return nil, &controlReadError{ExitCode: ExitUnavailable, Code: "control_response_invalid"}
	}
	req.Host = addr
	req.Header.Set("Authorization", "Bearer "+token)
	if in.Body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if in.Details {
		req.Header.Set(control.PrivacyDetailsHeader, control.PrivacyDetailsValue)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, &controlReadError{ExitCode: ExitUnavailable, Code: "control_unavailable"}
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, in.Limit+1))
	if err != nil {
		return nil, &controlReadError{ExitCode: ExitUnavailable, Code: "control_unavailable"}
	}
	if int64(len(data)) > in.Limit {
		return nil, &controlReadError{ExitCode: ExitUnavailable, Code: "control_response_too_large"}
	}
	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusMethodNotAllowed {
		if in.Path == "/api/v3/snapshot" {
			return nil, &control.DecodeError{Code: "control_api_incompatible"}
		}
	}
	if resp.StatusCode != http.StatusOK {
		return nil, &controlHTTPError{Status: resp.StatusCode, Code: controlErrorCode(data, resp.StatusCode)}
	}
	return data, nil
}

// allowedControlRequest keeps the CLI's read surface on the reviewed endpoints
// and response bounds. Test-injected callers may implement their own transport.
func allowedControlRequest(in controlRequest) bool {
	switch {
	case in.Method == http.MethodGet && in.Path == "/api/v3/snapshot":
		return in.Limit == control.MaxSnapshotBytes && in.Body == nil
	case in.Method == http.MethodPost && in.Path == control.HistoryQueryPath:
		return in.Limit == control.MaxHistoryPageBytes && len(in.Body) > 0 && len(in.Body) <= 8<<10
	case in.Method == http.MethodPost && in.Path == control.ModelPreviewPath:
		return in.Limit == control.MaxModelPreviewBytes && len(in.Body) > 0 && len(in.Body) <= control.MaxModelPreviewBodyBytes
	case in.Method == http.MethodGet && strings.HasPrefix(in.Path, "/api/v3/history/requests/"):
		return in.Limit == control.MaxHistoryDetailBytes && in.Body == nil && len(in.Path) == len("/api/v3/history/requests/")+32
	case in.Method == http.MethodGet && in.Path == "/api/v3/config":
		return in.Limit == 1<<20 && in.Body == nil
	case in.Method == http.MethodGet && in.Path == "/api/v3/core/logs?tail=500":
		return in.Limit == 2<<20 && in.Body == nil
	case in.Method == http.MethodGet && strings.HasPrefix(in.Path, "/api/v3/privacy/masking/records/"):
		return in.Limit == 256<<10 && in.Body == nil && readRequestID.MatchString(strings.TrimPrefix(in.Path, "/api/v3/privacy/masking/records/"))
	case in.Method == http.MethodGet && strings.HasPrefix(in.Path, "/api/v3/providers/") && strings.HasSuffix(in.Path, "/health"):
		return in.Limit == 32<<10 && in.Body == nil && len(in.Path) <= len("/api/v3/providers/")+64+len("/health")
	default:
		return false
	}
}

// fail prints a stable human error and returns the exit code.
func (e cliEnv) fail(code int, message string) int {
	fmt.Fprintf(e.stderr, "sluice: %s\n", message)
	return code
}

// Only direct owned typed errors carry trusted detail. Never inspect arbitrary
// error methods, parser source text or foreign wrappers.
func (e cliEnv) failConfig(err error) int {
	if cfgErr, ok := err.(*config.Error); ok && cfgErr != nil {
		fmt.Fprintf(e.stderr, "sluice: configuration invalid: %s%s\n", boundedErrorDetail(cfgErr.Code), errorDetailSuffix(cfgErr.Detail))
		return ExitInput
	}
	pathErr, _ := err.(*os.PathError)
	if err == os.ErrNotExist || (pathErr != nil && os.IsNotExist(pathErr)) {
		return e.fail(ExitInput, "the configuration file does not exist")
	}
	return e.fail(ExitInput, "the configuration file could not be read")
}

// failPlatform maps a platform state/storage failure to exit 3 without echoing
// any file content or secret bytes.
func (e cliEnv) failPlatform(err error) int {
	if perr, ok := err.(*platform.Error); ok && perr != nil {
		fmt.Fprintf(e.stderr, "sluice: %s%s\n", boundedErrorDetail(perr.Code), errorDetailSuffix(perr.Detail))
		return ExitUnavailable
	}
	return e.fail(ExitUnavailable, "the private state directory is unavailable")
}

func boundedErrorDetail(s string) string {
	if len(s) > 8192 {
		s = s[:8192]
	}
	return sanitizeDisplay(s)
}

func errorDetailSuffix(s string) string {
	if s == "" {
		return ""
	}
	return ": " + boundedErrorDetail(s)
}

// ensureAbsPath makes a path suitable for an OpenCode {file:...} reference.
func ensureAbsPath(path string) (string, error) {
	if strings.TrimSpace(path) == "" {
		return "", errors.New("empty path")
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	return filepath.Clean(abs), nil
}
