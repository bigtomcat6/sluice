package app

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"sluice/internal/coreruntime"
	"sluice/internal/lifecycle"
	"sluice/internal/platform"
	"sluice/internal/supervisor"
)

const (
	maxSuperviseOutputBytes          = 64 << 10
	superviseUsage                   = "usage: sluice supervise <describe|bootstrap --source-app PATH [--resolve-manager [--cached-candidate-id ID]]|ensure-guard --source-app PATH --version-dir PATH|migration-preflight|register-custom --settings-file PATH|run>"
	superviseBootstrapUsage          = "usage: sluice supervise bootstrap --source-app PATH [--resolve-manager [--cached-candidate-id ID]]"
	superviseRunUsage                = "usage: sluice supervise run [--test-runtime-root PATH] [--handoff-operation-id ID --handoff-request-digest SHA256 --handoff-accepted-revision U64]"
	superviseEnsureGuardUsage        = "usage: sluice supervise ensure-guard --source-app PATH --version-dir PATH"
	superviseMigrationPreflightUsage = "usage: sluice supervise migration-preflight"
)

// superviseBootstrapArgs is the strict bootstrap grammar. resolve is set only by
// the explicit --resolve-manager mode, whose output is the new selection DTO.
type superviseBootstrapArgs struct {
	sourceApp string
	cachedID  string
	resolve   bool
}

type superviseDescription struct {
	BuildMode       string                    `json:"build_mode"`
	Build           lifecycle.Build           `json:"build"`
	OS              string                    `json:"os"`
	Arch            string                    `json:"arch"`
	MinSystem       string                    `json:"min_system"`
	ManagerIPC      lifecycle.ManagerIPC      `json:"manager_ipc"`
	Capabilities    []string                  `json:"capabilities"`
	ControlContract lifecycle.ControlContract `json:"control_contract"`
	Formats         lifecycle.FormatSet       `json:"formats"`
}

func productionRuntimePaths() (platform.RuntimePaths, error) {
	if paths, selected, err := coreruntime.FixtureRuntimePaths(); selected || err != nil {
		return paths, err
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return platform.RuntimePaths{}, errors.New("home_directory_unavailable")
	}
	return platform.ResolveRuntimePaths(home, "")
}

func (e cliEnv) runSupervise(args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(e.stderr, superviseUsage)
		return ExitInput
	}
	if err := coreruntime.AdmitFixtureEntry(Version, Commit, args[0] == "describe"); err != nil {
		return e.failTyped(ExitUnavailable, "fixture entry is not admitted", err)
	}
	switch args[0] {
	case "describe":
		return e.runSuperviseDescribe(args[1:])
	case "bootstrap":
		return e.runSuperviseBootstrap(args[1:])
	case "ensure-guard":
		return e.runSuperviseEnsureGuard(args[1:])
	case "migration-preflight":
		return e.runSuperviseMigrationPreflight(args[1:])
	case "register-custom":
		return e.runSuperviseRegisterCustom(args[1:])
	case "run":
		return e.runSuperviseRun(args[1:])
	default:
		fmt.Fprintln(e.stderr, superviseUsage)
		return ExitInput
	}
}

func (e cliEnv) runtimePaths() (platform.RuntimePaths, error) {
	resolve := e.deps.resolveRuntimePaths
	if resolve == nil {
		if paths, selected, err := coreruntime.FixtureRuntimePaths(); selected || err != nil {
			return paths, err
		}
		resolve = productionRuntimePaths
	}
	return resolve()
}

func (e cliEnv) trustPolicy(paths platform.RuntimePaths) (coreruntime.TrustPolicy, error) {
	if e.deps.runtimeTrust != nil {
		return *e.deps.runtimeTrust, nil
	}
	return coreruntime.RuntimeTrustPolicy(paths)
}

// runSuperviseEnsureGuard is the candidate-bound repair entry. The already
// staged candidate verifies the supplying App's signed snapshot and attaches
// its optional helper pair without selection or a manager lock.
func (e cliEnv) runSuperviseEnsureGuard(args []string) int {
	sourceApp, versionDir, err := parseSuperviseEnsureGuardArgs(args)
	if err != nil {
		fmt.Fprintln(e.stderr, superviseEnsureGuardUsage)
		return ExitInput
	}
	attached, err := coreruntime.EnsureGuardAttachment(e.ctx, sourceApp, versionDir)
	if err != nil {
		return e.failTyped(ExitUnavailable, "guard attachment unavailable", err)
	}
	status := "absent"
	if attached {
		status = "attached"
	}
	return e.writeSuperviseJSON(struct {
		SchemaVersion int    `json:"schema_version"`
		Status        string `json:"status"`
	}{SchemaVersion: 1, Status: status})
}

func parseSuperviseEnsureGuardArgs(args []string) (string, string, error) {
	var sourceApp, versionDir string
	var seenSource, seenVersion bool
	for index := 0; index < len(args); index++ {
		arg := args[index]
		if arg == "--" {
			if index != len(args)-1 {
				return "", "", errors.New("trailing argument")
			}
			break
		}
		if !strings.HasPrefix(arg, "-") || arg == "-" {
			return "", "", errors.New("trailing argument")
		}
		name, inlineValue, hasInline := strings.Cut(arg, "=")
		switch name {
		case "-source-app", "--source-app":
			if seenSource {
				return "", "", errors.New("duplicate source app")
			}
			seenSource = true
			if !hasInline {
				index++
				if index >= len(args) {
					return "", "", errors.New("missing flag value")
				}
				inlineValue = args[index]
			}
			if inlineValue == "" {
				return "", "", errors.New("empty source app")
			}
			sourceApp = inlineValue
		case "-version-dir", "--version-dir":
			if seenVersion {
				return "", "", errors.New("duplicate version dir")
			}
			seenVersion = true
			if !hasInline {
				index++
				if index >= len(args) {
					return "", "", errors.New("missing flag value")
				}
				inlineValue = args[index]
			}
			if inlineValue == "" {
				return "", "", errors.New("empty version dir")
			}
			versionDir = inlineValue
		default:
			return "", "", errors.New("unknown argument")
		}
	}
	if sourceApp == "" || versionDir == "" {
		return "", "", errors.New("missing ensure-guard argument")
	}
	return sourceApp, versionDir, nil
}

// runSuperviseMigrationPreflight is the shared read-only preflight. The native
// GUI calls the trusted bundled Go binary with this frozen argv before it
// retires a legacy manager, accepts only one exact positive receipt, and then
// lets the migration repeat every check. It accepts no flags, so no caller can
// point it at another directory, and it never stops, signals or writes.
func (e cliEnv) runSuperviseMigrationPreflight(args []string) int {
	if len(args) != 0 {
		fmt.Fprintln(e.stderr, superviseMigrationPreflightUsage)
		return ExitInput
	}
	// The preflight classifies the production default layout. A test-instance
	// or fixture-runtime invocation must not report on this developer's real
	// installation, so it fails closed instead of guessing a layout.
	if e.deps.resolveMigrationPreflight == nil || !e.legacyMigrationInspectionEnabled() {
		return e.fail(ExitUnavailable, "migration preflight is unavailable")
	}
	receipt, err := e.deps.resolveMigrationPreflight(e.ctx)
	if err != nil {
		return e.failPlatform(err)
	}
	return e.writeSuperviseJSON(receipt)
}

func (e cliEnv) runSuperviseBootstrap(args []string) int {
	flags, err := parseSuperviseBootstrapArgs(args)
	if err != nil {
		fmt.Fprintln(e.stderr, superviseBootstrapUsage)
		return ExitInput
	}
	if code := e.migrateBeforeRoot(); code != ExitSuccess {
		return code
	}
	paths, err := e.runtimePaths()
	if err != nil {
		return e.failPlatform(err)
	}
	trust, err := e.trustPolicy(paths)
	if err != nil {
		return e.failStage(err)
	}
	if flags.resolve {
		// The explicit mode returns the new strict selection DTO. Selection takes
		// the one manager lock itself and only reads or stages through the
		// existing official App owner; it never advances the journal.
		selection, selectErr := supervisor.SelectManagerRecovery(e.ctx, paths, flags.sourceApp, flags.cachedID, trust)
		if selectErr != nil {
			return e.failSelection(selectErr)
		}
		return e.writeSuperviseJSON(selection)
	}
	// Legacy candidate-only bootstrap keeps its exact output shape, but it may
	// not work around durable manager state that requires the explicit
	// selection, and it may not stage while a publication fence exists.
	release, err := platform.AcquireManagerLock(paths)
	if err != nil {
		return e.failPlatform(err)
	}
	if guardErr := supervisor.RequireLegacySelection(paths); guardErr != nil {
		if releaseErr := release(); releaseErr != nil {
			return e.fail(ExitUnavailable, "manager lock release failed")
		}
		return e.failSelection(guardErr)
	}
	candidate, stageErr := coreruntime.Stage(e.ctx, coreruntime.AppSource{Path: flags.sourceApp}, paths, trust)
	if releaseErr := release(); stageErr == nil && releaseErr != nil {
		return e.fail(ExitUnavailable, "manager lock release failed")
	}
	if stageErr != nil {
		return e.failStage(stageErr)
	}
	return e.writeSuperviseCandidate(candidate)
}

// parseSuperviseBootstrapArgs is strict: flag.FlagSet silently accepts duplicate
// flags, so the bootstrap entry parses its fixed grammar itself. The explicit
// selection mode and the legacy candidate mode share the same accepted flags;
// every rejection happens before paths, lock or filesystem effects.
func parseSuperviseBootstrapArgs(args []string) (superviseBootstrapArgs, error) {
	var out superviseBootstrapArgs
	var seenSource, seenResolve, seenCached bool
	for index := 0; index < len(args); index++ {
		arg := args[index]
		if arg == "--" {
			if index != len(args)-1 {
				return superviseBootstrapArgs{}, errors.New("trailing argument")
			}
			break
		}
		if !strings.HasPrefix(arg, "-") || arg == "-" {
			return superviseBootstrapArgs{}, errors.New("trailing argument")
		}
		name, inlineValue, hasInline := strings.Cut(arg, "=")
		switch name {
		case "-resolve-manager", "--resolve-manager":
			if seenResolve || hasInline {
				return superviseBootstrapArgs{}, errors.New("invalid resolve-manager flag")
			}
			seenResolve = true
			out.resolve = true
		case "-source-app", "--source-app":
			if seenSource {
				return superviseBootstrapArgs{}, errors.New("duplicate source app")
			}
			seenSource = true
			if !hasInline {
				index++
				if index >= len(args) {
					return superviseBootstrapArgs{}, errors.New("missing flag value")
				}
				inlineValue = args[index]
			}
			if inlineValue == "" {
				return superviseBootstrapArgs{}, errors.New("empty source app")
			}
			out.sourceApp = inlineValue
		case "-cached-candidate-id", "--cached-candidate-id":
			if seenCached {
				return superviseBootstrapArgs{}, errors.New("duplicate cached candidate id")
			}
			seenCached = true
			if !hasInline {
				index++
				if index >= len(args) {
					return superviseBootstrapArgs{}, errors.New("missing flag value")
				}
				inlineValue = args[index]
			}
			if !canonicalCandidateID(inlineValue) {
				return superviseBootstrapArgs{}, errors.New("invalid cached candidate id")
			}
			out.cachedID = inlineValue
		default:
			return superviseBootstrapArgs{}, errors.New("unknown argument")
		}
	}
	if out.sourceApp == "" {
		return superviseBootstrapArgs{}, errors.New("missing source app")
	}
	if seenCached && !out.resolve {
		// A cached hint belongs to the explicit selection only. A legacy call
		// must not look like it influenced the chosen candidate.
		return superviseBootstrapArgs{}, errors.New("cached candidate requires resolve-manager")
	}
	return out, nil
}

// canonicalCandidateID accepts exactly the two existing build-id shapes: an
// official commit-binary id or a custom binary id. It is a shape check only.
func canonicalCandidateID(value string) bool {
	if rest, ok := strings.CutPrefix(value, "custom-"); ok {
		return hash64(rest)
	}
	if len(value) != 40+1+64 || value[40] != '-' {
		return false
	}
	return lowerHex40(value[:40]) && hash64(value[41:])
}

// failSelection maps a recovery-selection refusal. None of these mean "use
// something else": the caller must not fall back to a cached or other build.
func (e cliEnv) failSelection(err error) int {
	switch {
	case errors.Is(err, supervisor.ErrManagerSelectionRequired):
		return e.fail(ExitUnavailable, "unsupported: manager recovery requires an explicit selection")
	case errors.Is(err, supervisor.ErrManagerRecoveryUnsupported):
		return e.fail(ExitUnavailable, "unsupported: manager recovery cannot be resolved automatically")
	case errors.Is(err, supervisor.ErrManagerSelectionInvalid):
		return e.fail(ExitUnavailable, "manager recovery selection is invalid")
	case errors.Is(err, supervisor.ErrManagerRecoveryUnavailable):
		return e.fail(ExitUnavailable, "manager recovery is unavailable")
	case errors.Is(err, supervisor.ErrJournalUncertain), errors.Is(err, supervisor.ErrJournalInvalid),
		errors.Is(err, supervisor.ErrJournalUnsupported), errors.Is(err, supervisor.ErrJournalIO):
		return e.fail(ExitUnavailable, "manager state could not be read")
	}
	return e.failPlatform(err)
}

func (e cliEnv) runSuperviseRegisterCustom(args []string) int {
	fs := flag.NewFlagSet("supervise register-custom", flag.ContinueOnError)
	fs.SetOutput(e.stderr)
	settings := fs.String("settings-file", "", "native-captured private settings snapshot")
	if err := fs.Parse(args); err != nil {
		return ExitInput
	}
	if fs.NArg() != 0 || *settings == "" {
		fmt.Fprintln(e.stderr, "usage: sluice supervise register-custom --settings-file PATH")
		return ExitInput
	}
	// Custom registration is now owned by the running manager. The retired
	// direct staging path must not acquire the manager lock, stage files or
	// fall back when no manager exists.
	_ = settings
	return e.fail(ExitUnavailable, "unsupported: custom registration is owned by the running manager")
}

// runSuperviseRun starts the detached manager only from one fully re-verified
// private version copy. It accepts no executable, argv or signal parameter.
//
// The three handoff flags are all-or-none: a run either starts as the exact
// successor named by one canonical durable binding, or as an ordinary manager.
func (e cliEnv) runSuperviseRun(args []string) int {
	flags, err := parseSuperviseRunArgs(args)
	if err != nil {
		fmt.Fprintln(e.stderr, superviseRunUsage)
		return ExitInput
	}
	if flags.testRoot != "" && !supervisorTestMode() {
		return e.fail(ExitInput, "test-runtime-root requires ROUTER_TEST_INSTANCE=1")
	}
	if supervisorTestMode() && flags.testRoot == "" {
		return e.fail(ExitInput, "supervise run test mode requires an explicit --test-runtime-root")
	}
	if coreruntime.CompiledBuildMode() == coreruntime.BuildModeFixture {
		fixturePaths, _, fixtureErr := coreruntime.FixtureRuntimePaths()
		if fixtureErr != nil || flags.testRoot != fixturePaths.Root {
			return e.fail(ExitInput, "fixture manager runtime is not isolated")
		}
	}
	if flags.testRoot == "" {
		if code := e.migrateBeforeRoot(); code != ExitSuccess {
			return code
		}
	}
	var paths platform.RuntimePaths
	if flags.testRoot != "" {
		home, homeErr := os.UserHomeDir()
		if homeErr != nil || home == "" {
			return e.fail(ExitUnavailable, "home_directory_unavailable")
		}
		paths, err = platform.ResolveRuntimePaths(home, flags.testRoot)
	} else {
		paths, err = e.runtimePaths()
	}
	if err != nil {
		return e.failPlatform(err)
	}
	executable := os.Executable
	if e.deps.managerExecutable != nil {
		executable = e.deps.managerExecutable
	}
	managerPath, err := executable()
	if err != nil {
		return e.fail(ExitUnavailable, "manager executable identity is unavailable")
	}
	if flags.handoff != nil {
		// Build the exact Options a bound start runs with. The successor
		// identity comes only from this process's verified private copy; the
		// final locked guard in supervisor.Run re-verifies it and decides
		// claim/reject after taking the independent manager lock.
		opts, bindErr := boundSuperviseRunOptions(paths, managerPath, *flags.handoff, e.stderr, supervisorTestMode())
		if bindErr != nil {
			return e.fail(ExitInput, "supervise run handoff requires a verified private version copy of the successor")
		}
		if err := supervisor.Run(e.ctx, opts); err != nil {
			return e.superviseRunError(err)
		}
		return ExitSuccess
	}
	candidate, manifest, loadErr := coreruntime.LoadExecutableCandidate(managerPath)
	if loadErr != nil || filepath.Dir(filepath.Dir(candidate.Path)) != paths.VersionsDir {
		return e.fail(ExitInput, "supervise run requires a verified private version copy")
	}
	opts := superviseRunOptions(paths, candidate, manifest, "", nil, e.stderr, supervisorTestMode())
	if err := supervisor.Run(e.ctx, opts); err != nil {
		return e.superviseRunError(err)
	}
	return ExitSuccess
}

// superviseRunError maps the one run entry's refusals. A startup the locked guard
// refused is not a storage failure: it means this process must not become the
// manager until a fresh Go selection names it.
func (e cliEnv) superviseRunError(err error) int {
	if errors.Is(err, supervisor.ErrTestModeRequired) {
		return e.fail(ExitInput, "supervise run test mode requires an explicit isolated runtime root")
	}
	if errors.Is(err, supervisor.ErrSocketActive) {
		return e.fail(ExitUnavailable, "another manager already owns the private socket")
	}
	if errors.Is(err, supervisor.ErrHandoffStartupRefused) {
		return e.fail(ExitUnavailable, "unsupported: manager startup refused; the durable journal requires the supported recovery path")
	}
	if errors.Is(err, supervisor.ErrHandoffSpawnFailed) {
		return e.fail(ExitUnavailable, "manager handoff successor could not be started")
	}
	return e.failPlatform(err)
}

// boundSuperviseRunOptions derives the complete successor identity from this
// process's own verified private copy. The caller contributes only the durable
// operation fields; the build and the actual manifest digest are read here.
func boundSuperviseRunOptions(paths platform.RuntimePaths, managerPath string, handoff superviseRunHandoff, log io.Writer, test bool) (supervisor.Options, error) {
	candidate, manifest, manifestSHA, err := supervisor.VerifyManagerCandidate(paths, managerPath)
	if err != nil {
		return supervisor.Options{}, err
	}
	binding := &supervisor.HandoffBinding{
		OperationID:      handoff.OperationID,
		RequestDigest:    handoff.RequestDigest,
		AcceptedRevision: handoff.AcceptedRevision,
		SuccessorBuild:   candidate.Build,
		ManifestSHA256:   manifestSHA,
	}
	opts := superviseRunOptions(paths, candidate, manifest, manifestSHA, binding, log, test)
	return opts, nil
}

// superviseRunOptions is the single construction point for the run entry. The
// bound binding is copied so a caller cannot mutate the frozen successor.
func superviseRunOptions(paths platform.RuntimePaths, candidate coreruntime.Candidate, manifest coreruntime.Manifest, manifestSHA string, binding *supervisor.HandoffBinding, log io.Writer, test bool) supervisor.Options {
	opts := supervisor.Options{
		Paths:          paths,
		Build:          candidate.Build,
		ManagerIPC:     manifest.ManagerIPC,
		Capabilities:   append([]string(nil), manifest.Capabilities...),
		ManagerPath:    candidate.Path,
		ManifestSHA256: manifestSHA,
		Now:            time.Now,
		Log:            log,
		Test:           test,
	}
	if binding != nil {
		frozen := *binding
		opts.HandoffBinding = &frozen
	}
	return opts
}

// superviseRunHandoff carries only the three durable operation fields a caller
// may name. Successor build and manifest digest are never caller-supplied.
type superviseRunHandoff struct {
	OperationID      lifecycle.OperationID
	RequestDigest    string
	AcceptedRevision lifecycle.Revision
}

type superviseRunArgs struct {
	testRoot string
	handoff  *superviseRunHandoff
}

// parseSuperviseRunArgs is strict on purpose: flag.FlagSet silently accepts
// duplicate flags and numeric-looking values, so the run entry parses the
// fixed grammar itself. Every rejection happens before paths, executable lookup
// or any runtime effect.
func parseSuperviseRunArgs(args []string) (superviseRunArgs, error) {
	var out superviseRunArgs
	var operationID, digest, revision string
	var seenID, seenDigest, seenRevision, seenRoot bool
	handoffFlag := func(name string) (bool, *bool, *string) {
		switch name {
		case "-handoff-operation-id", "--handoff-operation-id":
			return true, &seenID, &operationID
		case "-handoff-request-digest", "--handoff-request-digest":
			return true, &seenDigest, &digest
		case "-handoff-accepted-revision", "--handoff-accepted-revision":
			return true, &seenRevision, &revision
		}
		return false, nil, nil
	}
	for index := 0; index < len(args); index++ {
		arg := args[index]
		if arg == "--" {
			if index != len(args)-1 {
				return superviseRunArgs{}, errors.New("trailing argument")
			}
			break
		}
		if !strings.HasPrefix(arg, "-") || arg == "-" {
			return superviseRunArgs{}, errors.New("trailing argument")
		}
		name, inlineValue, hasInline := strings.Cut(arg, "=")
		if name == "-test-runtime-root" || name == "--test-runtime-root" {
			if seenRoot {
				return superviseRunArgs{}, errors.New("duplicate test runtime root")
			}
			seenRoot = true
			if !hasInline {
				index++
				if index >= len(args) {
					return superviseRunArgs{}, errors.New("missing flag value")
				}
				inlineValue = args[index]
			}
			out.testRoot = inlineValue
			continue
		}
		matched, seen, value := handoffFlag(name)
		if matched {
			if *seen {
				return superviseRunArgs{}, errors.New("duplicate handoff flag")
			}
			*seen = true
			if !hasInline {
				index++
				if index >= len(args) {
					return superviseRunArgs{}, errors.New("missing flag value")
				}
				inlineValue = args[index]
			}
			*value = inlineValue
			continue
		}
		return superviseRunArgs{}, errors.New("unknown argument")
	}
	if !seenID && !seenDigest && !seenRevision {
		return out, nil
	}
	if !seenID || !seenDigest || !seenRevision {
		return superviseRunArgs{}, errors.New("partial handoff binding")
	}
	parsedID, err := lifecycle.ParseOperationID(operationID)
	if err != nil {
		return superviseRunArgs{}, err
	}
	if !hash64(digest) {
		return superviseRunArgs{}, errors.New("invalid request digest")
	}
	parsedRevision, err := lifecycle.ParseRevision(revision)
	if err != nil {
		return superviseRunArgs{}, err
	}
	out.handoff = &superviseRunHandoff{
		OperationID:      parsedID,
		RequestDigest:    digest,
		AcceptedRevision: parsedRevision,
	}
	return out, nil
}

func (e cliEnv) runSuperviseDescribe(args []string) int {
	fs := flag.NewFlagSet("supervise describe", flag.ContinueOnError)
	fs.SetOutput(e.stderr)
	if err := fs.Parse(args); err != nil {
		return ExitInput
	}
	if fs.NArg() != 0 {
		fmt.Fprintln(e.stderr, "usage: sluice supervise describe")
		return ExitInput
	}
	build, err := currentDescribeBuild()
	if err != nil {
		return e.failTyped(ExitUnavailable, "current Core build identity is unavailable", err)
	}
	formats, err := lifecycleFormatSet()
	if err != nil {
		return e.fail(ExitUnavailable, "current Core format identity is unavailable")
	}
	out := superviseDescription{
		BuildMode:       coreruntime.CompiledBuildMode(),
		Build:           build,
		OS:              "darwin",
		Arch:            "arm64",
		MinSystem:       "26.0",
		ManagerIPC:      lifecycle.ManagerIPC{Major: 1, Minor: 0},
		Capabilities:    lifecycle.RuntimeCapabilities(),
		ControlContract: lifecycle.ControlContract{Snapshot: lifecycle.ControlSnapshotV1, Configuration: lifecycle.ControlConfigurationV1},
		Formats:         formats,
	}
	return e.writeSuperviseJSON(out)
}

func currentDescribeBuild() (lifecycle.Build, error) {
	executable, err := os.Executable()
	if err != nil {
		return lifecycle.Build{}, &coreruntime.StageError{Code: coreruntime.CodeRuntimeIO}
	}
	return describeBuildFor(executable, Version, Commit)
}

// describeBuildFor never substitutes raw bytes for a formal code identity. On
// macOS CodeSHA256 must succeed even for a custom build; unsupported platform
// behavior is a typed error rather than an ad-hoc JSON shape.
func describeBuildFor(executablePath, version, commit string) (lifecycle.Build, error) {
	if runtime.GOOS != "darwin" {
		return lifecycle.Build{}, &coreruntime.StageError{Code: coreruntime.CodeRuntimeUnsupported}
	}
	if version == "" {
		version = "dev"
	}
	executable, err := platform.OpenRegularNoFollow(executablePath)
	if err != nil {
		return lifecycle.Build{}, &coreruntime.StageError{Code: coreruntime.CodeRuntimeIO}
	}
	defer executable.Close()
	code, err := coreruntime.CodeSHA256(executable)
	if err != nil {
		var stage *coreruntime.StageError
		if errors.As(err, &stage) && stage.Code == coreruntime.CodeRuntimeUnsupported {
			return lifecycle.Build{}, err
		}
		return lifecycle.Build{}, &coreruntime.StageError{Code: coreruntime.CodeCodeDigestMismatch}
	}
	digest := sha256.New()
	if _, err := io.Copy(digest, executable); err != nil {
		return lifecycle.Build{}, &coreruntime.StageError{Code: coreruntime.CodeRuntimeIO}
	}
	raw := hex.EncodeToString(digest.Sum(nil))
	build := lifecycle.Build{
		Version:      version,
		CodeSHA256:   code,
		BinarySHA256: raw,
	}
	if lowerHex40(commit) {
		build.Commit = commit
		build.BuildID = commit + "-" + raw
	} else {
		build.BuildID = "custom-" + raw
	}
	if err := build.Validate(); err != nil {
		return lifecycle.Build{}, &coreruntime.StageError{Code: coreruntime.CodeContractInvalid}
	}
	return build, nil
}

func (e cliEnv) writeSuperviseCandidate(candidate coreruntime.Candidate) int {
	return e.writeSuperviseJSON(candidate)
}

func (e cliEnv) writeSuperviseJSON(value any) int {
	raw, err := json.Marshal(value)
	if err != nil || len(raw) == 0 || len(raw) > maxSuperviseOutputBytes {
		return e.fail(ExitUnavailable, "supervise output exceeds its bound")
	}
	if _, err := io.WriteString(e.stdout, string(raw)+"\n"); err != nil {
		return e.fail(ExitUnavailable, "supervise output could not be written")
	}
	return ExitSuccess
}

func (e cliEnv) failStage(err error) int {
	return e.failTyped(ExitUnavailable, "runtime staging failed", err)
}

func (e cliEnv) failTyped(code int, message string, err error) int {
	var stage *coreruntime.StageError
	if errors.As(err, &stage) && stage != nil {
		return e.fail(code, message+": "+boundedErrorDetail(stage.Code))
	}
	return e.fail(code, message)
}
