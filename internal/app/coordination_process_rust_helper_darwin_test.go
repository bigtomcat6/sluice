//go:build darwin

package app

// Test-only Go helper processes for the native (Rust) Task 8 process matrix.
//
// This file is compiled only into the package test binary (`go test -c`). It
// adds no production flag, environment trust switch or CLI grammar:
//
//  1. When the test binary is invoked with the real `supervise bootstrap ...`
//     argv it dispatches that exact argv through the production CLI entry
//     (`runWithDeps`) and prints only the real selection JSON on stdout. The
//     only injected dependencies are an explicit fixture TrustPolicy used while
//     staging test copies and the caller's explicit, validated private test
//     runtime root; the strict parser, path validation, the manager lock and
//     `supervisor.SelectManagerRecovery` are the production owners.
//  2. Two ordinary tests prepare and inspect a private fixture through the
//     actual staging/journal owners and report private JSON metadata. They are
//     no-ops unless the calling matrix sets their explicit environment.
//
// Every invocation runs with an explicit private HOME and an explicit test
// runtime root validated by `platform.ValidateTestRuntimeRoot` (absolute, not a
// symlink, outside the official Application Support config/state/runtime trees)
// under `ROUTER_TEST_INSTANCE=1`. No host state is reachable and no Core is
// started by this helper.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"sluice/internal/coreruntime"
	"sluice/internal/lifecycle"
	"sluice/internal/platform"
	"sluice/internal/supervisor"
)

const (
	coordRustPrepEnv         = "MR_COORD_GO_PREP"
	coordRustInspectEnv      = "MR_COORD_GO_INSPECT"
	coordRustSelectionLogEnv = "MR_COORD_GO_SELECTION_LOG"
	coordRustOutEnv          = "MR_COORD_GO_OUT"
	coordRustRouterAEnv      = "MR_COORD_GO_ROUTER_A"
	coordRustRouterBEnv      = "MR_COORD_GO_ROUTER_B"
	coordRustCaseDirEnv      = "MR_COORD_GO_CASE_DIR"
	coordRustTestRootEnv     = "MR_COORD_GO_TEST_ROOT"
	coordRustModeEnv         = "MR_COORD_GO_MODE"
	coordRustAcceptedIDEnv   = "MR_COORD_GO_ACCEPTED_ID"

	// Deterministic per-fixture manager identities. A and B are different real
	// builds of this checkout (distinct ldflags), staged by the real owner.
	coordRustCommitA    = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	coordRustCommitB    = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	coordRustVersionA   = "0.3.0"
	coordRustVersionB   = "0.4.0"
	coordRustModeAccept = "accepted"
	coordRustModeClaim  = "claimed"
	coordRustModePlain  = "ordinary"
	coordRustClaimID    = lifecycle.OperationID("77777777777777777777777777777777")
)

// TestMain dispatches the real CLI argv through the production CLI entry. The
// fixture trust and the explicit private test runtime root are test preparation
// and never replace path validation, lock or selection authority.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == "supervise" {
		deps := productionCLIDeps()
		trust := coordRustFixtureTrust()
		deps.runtimeTrust = &trust
		deps.resolveRuntimePaths = coordRustCLIRuntimePaths
		code := runWithDeps(context.Background(), os.Args[1:], os.Stdout, os.Stderr, deps)
		if logPath := os.Getenv(coordRustSelectionLogEnv); logPath != "" {
			entry := map[string]any{
				"argv":          os.Args[1:],
				"exit":          code,
				"test_instance": os.Getenv("ROUTER_TEST_INSTANCE"),
				"test_root":     os.Getenv(coordRustTestRootEnv),
				"home":          os.Getenv("HOME"),
			}
			if paths, err := coordRustCLIRuntimePaths(); err == nil {
				entry["resolved_root"] = paths.Root
			} else {
				entry["root_error"] = err.Error()
			}
			_ = appendCoordRustJSON(logPath, entry)
		}
		os.Exit(code)
	}
	// The two fixture helpers must see the caller's explicit private HOME:
	// their paths are validated against that HOME and the test runtime root.
	// Every other ordinary test keeps the throwaway environment below.
	if coordRustFixtureInvocation() {
		code := m.Run()
		cleanupFixtureStore()
		os.Exit(code)
	}
	cleanupEnvironment, err := isolateAppTestEnvironment()
	if err != nil {
		os.Exit(1)
	}
	code := m.Run()
	cleanupFixtureStore()
	cleanupEnvironment()
	os.Exit(code)
}

// coordRustFixtureInvocation recognizes only the native matrix's two explicit
// helper tests. It requires the test-instance marker and a test runtime root
// that the production validator accepts under the private HOME; a malformed
// claim stays isolated rather than opening the developer's real environment.
func coordRustFixtureInvocation() bool {
	if os.Getenv("ROUTER_TEST_INSTANCE") != "1" ||
		(os.Getenv(coordRustPrepEnv) != "1" && os.Getenv(coordRustInspectEnv) != "1") {
		return false
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return false
	}
	canonical, err := filepath.EvalSymlinks(home)
	if err != nil {
		return false
	}
	_, err = platform.ValidateTestRuntimeRoot(canonical, os.Getenv(coordRustTestRootEnv))
	return err == nil
}

// coordRustCLIRuntimePaths is the explicit private path dependency for the
// test-only CLI dispatch. It is the production validator, not a bypass: the
// caller must already be under ROUTER_TEST_INSTANCE=1 and name an absolute
// non-symlink root outside the official Application Support trees.
func coordRustCLIRuntimePaths() (platform.RuntimePaths, error) {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return platform.RuntimePaths{}, errors.New("private HOME unavailable")
	}
	canonical, err := filepath.EvalSymlinks(home)
	if err != nil {
		return platform.RuntimePaths{}, err
	}
	root, err := platform.ValidateTestRuntimeRoot(canonical, os.Getenv(coordRustTestRootEnv))
	if err != nil {
		return platform.RuntimePaths{}, err
	}
	return platform.ResolveRuntimePaths(canonical, root)
}

func coordRustFixtureTrust() coreruntime.TrustPolicy {
	return coreruntime.TrustPolicy{
		BundleID: "local.modelrouter.gui",
		TeamID:   "TESTTEAM01",
		Verify: func(context.Context, string) (coreruntime.SignatureIdentity, error) {
			return coreruntime.SignatureIdentity{
				Identifier: "local.modelrouter.gui",
				TeamID:     "TESTTEAM01",
			}, nil
		},
	}
}

// coordRustPrivatePaths resolves the caller's explicit private test runtime
// root (validated by the production boundary) and refuses any root that escapes
// the private HOME.
func coordRustPrivatePaths(t *testing.T) (string, platform.RuntimePaths) {
	t.Helper()
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		t.Fatalf("private HOME unavailable: %v", err)
	}
	canonical, err := filepath.EvalSymlinks(home)
	if err != nil {
		t.Fatalf("private HOME is not canonical: %v", err)
	}
	testRoot := os.Getenv(coordRustTestRootEnv)
	if testRoot == "" {
		t.Fatalf("%s must name the explicit private test runtime root", coordRustTestRootEnv)
	}
	validated, err := platform.ValidateTestRuntimeRoot(canonical, testRoot)
	if err != nil {
		t.Fatalf("validate private test runtime root %q: %v", testRoot, err)
	}
	paths, err := platform.ResolveRuntimePaths(canonical, validated)
	if err != nil {
		t.Fatalf("resolve private runtime paths: %v", err)
	}
	rel, err := filepath.Rel(canonical, paths.Root)
	if err != nil || rel == ".." || strings.HasPrefix(rel, "../") {
		t.Fatalf("runtime root %q escapes private HOME %q", paths.Root, canonical)
	}
	return canonical, paths
}

func appendCoordRustJSON(path string, value any) error {
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer file.Close()
	if _, err := file.Write(append(raw, '\n')); err != nil {
		return err
	}
	return file.Sync()
}

func writeCoordRustJSON(t *testing.T, path string, value any) {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, append(raw, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
}

func coordRustDigest(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

type coordRustFixture struct {
	Home              string                `json:"home"`
	Root              string                `json:"root"`
	TestInstance      bool                  `json:"test_instance"`
	Versions          string                `json:"versions"`
	Socket            string                `json:"socket"`
	Lock              string                `json:"lock"`
	State             string                `json:"state"`
	ManagerLog        string                `json:"manager_log"`
	SourceAppB        string                `json:"source_app_b"`
	Mode              string                `json:"mode"`
	AcceptedID        string                `json:"accepted_id"`
	AcceptedRevision  lifecycle.Revision    `json:"accepted_revision"`
	RequestDigest     string                `json:"request_digest"`
	ClaimID           string                `json:"claim_id"`
	CandidateA        coreruntime.Candidate `json:"candidate_a"`
	CandidateB        coreruntime.Candidate `json:"candidate_b"`
	ManifestSHA256    string                `json:"manifest_sha256"`
	ManifestRawSHA256 string                `json:"manifest_raw_sha256"`
	JournalRawSHA256  string                `json:"journal_raw_sha256"`
	JournalRevision   lifecycle.Revision    `json:"journal_revision"`
	JournalBytes      int64                 `json:"journal_bytes"`
	BuiltRouterHashes map[string]string     `json:"built_router_hashes"`
}

// TestCoordRustFixturePrep owns one private fixture and reports only private
// metadata. It is inert unless MR_COORD_GO_PREP=1.
func TestCoordRustFixturePrep(t *testing.T) {
	if os.Getenv(coordRustPrepEnv) != "1" {
		return
	}
	if os.Getenv("ROUTER_TEST_INSTANCE") != "1" {
		t.Fatal("fixture prep requires the explicit test instance marker")
	}
	home, paths := coordRustPrivatePaths(t)
	caseDir := os.Getenv(coordRustCaseDirEnv)
	if caseDir == "" || !filepath.IsAbs(caseDir) {
		t.Fatalf("case dir must be absolute: %q", caseDir)
	}
	routerA := os.Getenv(coordRustRouterAEnv)
	routerB := os.Getenv(coordRustRouterBEnv)
	if routerA == "" || routerB == "" {
		t.Fatal("built router paths are required")
	}
	appA := filepath.Join(caseDir, "source-a.app")
	appB := filepath.Join(caseDir, "source-b.app")
	candidateA := stageBoundChildApp(t, routerA, paths, coordRustVersionA, coordRustCommitA, appA)
	candidateB := stageBoundChildApp(t, routerB, paths, coordRustVersionB, coordRustCommitB, appB)
	verifiedB, manifestB, manifestSHA, err := supervisor.VerifyManagerCandidate(paths, candidateB.Path)
	if err != nil {
		t.Fatalf("verify staged B: %v", err)
	}
	if verifiedB.Build != candidateB.Build || manifestB.Build != candidateB.Build {
		t.Fatalf("staged B identity mismatch: %+v %+v", verifiedB.Build, candidateB.Build)
	}
	if sha := superviseManifestDigest(t, candidateB.ManifestPath); sha != manifestSHA {
		t.Fatalf("manifest digest = %s, want %s", sha, manifestSHA)
	}

	fixture := coordRustFixture{
		Home:              home,
		Root:              paths.Root,
		TestInstance:      os.Getenv("ROUTER_TEST_INSTANCE") == "1",
		Versions:          paths.VersionsDir,
		Socket:            paths.ManagerSocketPath,
		Lock:              paths.ManagerLockPath,
		State:             paths.ManagerStatePath,
		ManagerLog:        paths.ManagerLogPath,
		SourceAppB:        appB,
		CandidateA:        candidateA,
		CandidateB:        candidateB,
		ManifestSHA256:    manifestSHA,
		ManifestRawSHA256: manifestSHA,
		BuiltRouterHashes: map[string]string{},
	}
	mode := os.Getenv(coordRustModeEnv)
	fixture.Mode = mode
	switch mode {
	case coordRustModeAccept, coordRustModeClaim:
		idText := os.Getenv(coordRustAcceptedIDEnv)
		binding, acceptedRevision := seedAcceptedChildHandoff(
			t, paths, candidateB.Build, manifestSHA, lifecycle.OperationID(idText), "")
		fixture.AcceptedID = binding.OperationID.String()
		fixture.AcceptedRevision = acceptedRevision
		fixture.RequestDigest = binding.RequestDigest
		if mode == coordRustModeClaim {
			store, err := supervisor.NewJournalStore(paths.ManagerStatePath)
			if err != nil {
				t.Fatal(err)
			}
			current, err := store.Load()
			if err != nil {
				t.Fatal(err)
			}
			claimed, _, err := supervisor.Reduce(current, supervisor.ClaimHandoffEvent{
				ExpectedRevision: current.Revision,
				OperationID:      binding.OperationID,
				RequestDigest:    binding.RequestDigest,
				Binding: &lifecycle.HandoffOperationBinding{
					Kind: "handoff", CandidateID: binding.SuccessorBuild.BuildID,
					SuccessorBuild: binding.SuccessorBuild,
					ManifestSHA256: binding.ManifestSHA256,
				},
				ClaimID: coordRustClaimID,
			})
			if err != nil {
				t.Fatalf("seed claim: %v", err)
			}
			if err := store.Save(current.Revision, claimed); err != nil {
				t.Fatal(err)
			}
			fixture.ClaimID = coordRustClaimID.String()
		}
	case coordRustModePlain:
		// No journal: an ordinary start selects a verified manager copy. The
		// cached row below uses A, the cold row stages the private App B.
	case "ordinary_action":
		// The action needs a frozen v2 baseline; prepare it below with Go's owner.
	default:
		t.Fatalf("unknown fixture mode %q", mode)
	}

	for label, router := range map[string]string{"a": routerA, "b": routerB} {
		raw, err := os.ReadFile(router)
		if err != nil {
			t.Fatal(err)
		}
		fixture.BuiltRouterHashes[label] = coordRustDigest(raw)
	}
	// Capture the owner's baseline before any native entry can recover/start it.
	store, err := supervisor.NewJournalStore(paths.ManagerStatePath)
	if err != nil {
		t.Fatal(err)
	}
	journal, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if mode == "ordinary_action" {
		// Pre-establish the v2 baseline with the real Go owner, not a guessed
		// startup revision. No manager or endpoint is started during preparation.
		release, err := platform.AcquireManagerLock(paths)
		if err != nil {
			t.Fatal(err)
		}
		journal, err = store.MigrateV2(journal.Revision)
		_ = release()
		if err != nil {
			t.Fatal(err)
		}
	}
	fixture.JournalRevision = journal.Revision
	if raw, err := os.ReadFile(paths.ManagerStatePath); err == nil {
		fixture.JournalRawSHA256 = coordRustDigest(raw)
		fixture.JournalBytes = int64(len(raw))
	}

	out := os.Getenv(coordRustOutEnv)
	if out == "" {
		t.Fatal("metadata output path is required")
	}
	writeCoordRustJSON(t, out, fixture)
}

type coordRustInspectResult struct {
	Method            string              `json:"method"`
	RequestDigest     string              `json:"request_digest"`
	AcceptedRevision  lifecycle.Revision  `json:"accepted_revision"`
	State             string              `json:"state"`
	CompletedRevision *lifecycle.Revision `json:"completed_revision"`
	ResultCode        string              `json:"result_code"`
	CandidateID       string              `json:"candidate_id"`
	SuccessorBuild    *lifecycle.Build    `json:"successor_build"`
	ManifestSHA256    string              `json:"manifest_sha256"`
}

type coordRustInspectDoc struct {
	Root                 string                  `json:"root"`
	Revision             lifecycle.Revision      `json:"revision"`
	JournalRawSHA256     string                  `json:"journal_raw_sha256"`
	JournalBytes         int64                   `json:"journal_bytes"`
	ExecutionPresent     bool                    `json:"execution_present"`
	ExecutionKind        string                  `json:"execution_kind"`
	ExecutionPhase       string                  `json:"execution_phase"`
	ExecutionOperationID string                  `json:"execution_operation_id"`
	CoordinationCount    int                     `json:"coordination_count"`
	Result               *coordRustInspectResult `json:"result"`
	JobPresent           bool                    `json:"job_present"`
	LaunchTargetPresent  bool                    `json:"launch_target_present"`
	ManualStopPresent    bool                    `json:"manual_stop_present"`
	RecentCommands       int                     `json:"recent_commands"`
	SocketPresent        bool                    `json:"socket_present"`
	TestInstancePresent  bool                    `json:"test_instance_present"`
	InstancePresent      bool                    `json:"instance_present"`
	CoreLogBytes         int64                   `json:"core_log_bytes"`
	ManagerLogBytes      int64                   `json:"manager_log_bytes"`
}

// TestCoordRustFixtureInspect reports durable facts only after the manager has
// exited, while holding the actual manager lock. It never reinterprets the
// journal for the native caller; it reports the owner's decoded projection.
func TestCoordRustFixtureInspect(t *testing.T) {
	if os.Getenv(coordRustInspectEnv) != "1" {
		return
	}
	if os.Getenv("ROUTER_TEST_INSTANCE") != "1" {
		t.Fatal("fixture inspect requires the explicit test instance marker")
	}
	_, paths := coordRustPrivatePaths(t)
	release, err := platform.AcquireManagerLock(paths)
	if err != nil {
		t.Fatalf("inspect manager lock: %v", err)
	}
	defer func() { _ = release() }()
	store, err := supervisor.NewJournalStore(paths.ManagerStatePath)
	if err != nil {
		t.Fatal(err)
	}
	journal, err := store.Load()
	if err != nil {
		t.Fatalf("inspect journal: %v", err)
	}
	doc := coordRustInspectDoc{
		Root:                paths.Root,
		Revision:            journal.Revision,
		CoordinationCount:   len(journal.CoordinationResults),
		JobPresent:          journal.Job != nil,
		LaunchTargetPresent: journal.LaunchTarget != nil,
		ManualStopPresent:   journal.ManualStop != nil,
		RecentCommands:      len(journal.RecentCommands),
	}
	if journal.Execution != nil {
		doc.ExecutionPresent = true
		doc.ExecutionKind = journal.Execution.Kind
		doc.ExecutionOperationID = journal.Execution.OperationID.String()
		if journal.Execution.Coordination != nil {
			doc.ExecutionPhase = journal.Execution.Coordination.Phase
		}
	}
	if raw, err := os.ReadFile(paths.ManagerStatePath); err == nil {
		doc.JournalRawSHA256 = coordRustDigest(raw)
		doc.JournalBytes = int64(len(raw))
	}
	id := lifecycle.OperationID(os.Getenv(coordRustAcceptedIDEnv))
	if result, ok := journal.CoordinationResults[id]; ok {
		stored, _ := result.Binding.(*lifecycle.HandoffOperationBinding)
		doc.Result = &coordRustInspectResult{
			Method:            result.Method,
			RequestDigest:     result.RequestDigest,
			AcceptedRevision:  result.AcceptedRevision,
			State:             result.State,
			CompletedRevision: result.CompletedRevision,
			ResultCode:        result.ResultCode,
		}
		if stored != nil {
			build := stored.SuccessorBuild
			doc.Result.CandidateID = stored.CandidateID
			doc.Result.SuccessorBuild = &build
			doc.Result.ManifestSHA256 = stored.ManifestSHA256
		}
	}
	if info, err := os.Lstat(paths.ManagerSocketPath); err == nil && info.Mode()&os.ModeSocket != 0 {
		doc.SocketPresent = true
	}
	if _, err := os.Stat(filepath.Join(paths.Root, platform.TestInstanceName)); err == nil {
		doc.TestInstancePresent = true
	}
	if dir, err := platform.UserInstanceDir(); err == nil {
		if _, err := os.Stat(filepath.Join(dir, platform.InstanceName)); err == nil {
			doc.InstancePresent = true
		}
	}
	if info, err := os.Stat(filepath.Join(paths.LogsDir, "core-stdio.log")); err == nil {
		doc.CoreLogBytes = info.Size()
	}
	if info, err := os.Stat(paths.ManagerLogPath); err == nil {
		doc.ManagerLogBytes = info.Size()
	}
	out := os.Getenv(coordRustOutEnv)
	if out == "" {
		t.Fatal("inspect output path is required")
	}
	writeCoordRustJSON(t, out, doc)
}
