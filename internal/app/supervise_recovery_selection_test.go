//go:build darwin

package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"sluice/internal/coreruntime"
	"sluice/internal/lifecycle"
	"sluice/internal/platform"
	"sluice/internal/supervisor"
)

// selectionDeps returns the isolated CLI dependencies used by the bootstrap
// selection tests. It reuses the existing fixture trust policy: no production
// trust switch is introduced.
func selectionDeps(t *testing.T) (cliDeps, platform.RuntimePaths) {
	t.Helper()
	return superviseDeps(t)
}

func successorCapabilities() []string {
	return []string{
		lifecycle.CapabilityIdleStop,
		lifecycle.CapabilityActivate,
		lifecycle.CapabilityManagerOwnedCustomV1,
		lifecycle.CapabilityManagerHandoffClaimV1,
		lifecycle.CapabilityManagerOperationResultV1,
	}
}

func stageSelectionApp(t *testing.T, deps cliDeps, paths platform.RuntimePaths) coreruntime.Candidate {
	t.Helper()
	source, _ := superviseAppFixtureWithCapabilities(t, successorCapabilities())
	candidate, err := coreruntime.Stage(context.Background(), coreruntime.AppSource{Path: source}, paths, *deps.runtimeTrust)
	if err != nil {
		t.Fatal(err)
	}
	return candidate
}

// selectionJournal reads durable state, tolerating a transient publication
// marker left by a concurrent writer.
func selectionJournal(t *testing.T, paths platform.RuntimePaths) supervisor.Journal {
	t.Helper()
	store, err := supervisor.NewJournalStore(paths.ManagerStatePath)
	if err != nil {
		t.Fatal(err)
	}
	journal, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	return journal
}

func seedSelectionHandoff(t *testing.T, paths platform.RuntimePaths, candidate coreruntime.Candidate) supervisor.HandoffBinding {
	t.Helper()
	store, err := supervisor.NewJournalStore(paths.ManagerStatePath)
	if err != nil {
		t.Fatal(err)
	}
	base, err := store.MigrateV2(0)
	if err != nil {
		t.Fatal(err)
	}
	manifestSHA := superviseManifestDigest(t, candidate.ManifestPath)
	digest := strings.Repeat("ab", 32)
	id := lifecycle.OperationID(testHandoffID)
	accepted, _, err := supervisor.Reduce(base, supervisor.AcceptCoordinationEvent{
		ExpectedRevision: base.Revision,
		Receipt:          lifecycle.CommandReceipt{ID: id, RequestDigest: digest, State: lifecycle.CommandStateAccepted},
		Method:           lifecycle.MethodHandoffManagerV2,
		Binding: &lifecycle.HandoffOperationBinding{
			Kind: "handoff", CandidateID: candidate.Build.BuildID,
			SuccessorBuild: candidate.Build, ManifestSHA256: manifestSHA,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Save(base.Revision, accepted); err != nil {
		t.Fatal(err)
	}
	return supervisor.HandoffBinding{
		OperationID: id, RequestDigest: digest, AcceptedRevision: accepted.Revision,
		SuccessorBuild: candidate.Build, ManifestSHA256: manifestSHA,
	}
}

// TestSuperviseRecoverySelectionBootstrapFlags pins the strict bootstrap grammar
// of the explicit selection mode and that the legacy candidate mode is
// unchanged.
func TestSuperviseRecoverySelectionBootstrapFlags(t *testing.T) {
	deps, paths := selectionDeps(t)
	source, _ := superviseAppFixtureWithCapabilities(t, successorCapabilities())
	cases := map[string][]string{
		"unknown flag":                {"supervise", "bootstrap", "--source-app", source, "--argv", "/bin/sh"},
		"trailing argument":           {"supervise", "bootstrap", "--source-app", source, "extra"},
		"duplicate source app":        {"supervise", "bootstrap", "--source-app", source, "--source-app", source},
		"duplicate resolve manager":   {"supervise", "bootstrap", "--source-app", source, "--resolve-manager", "--resolve-manager"},
		"empty source app":            {"supervise", "bootstrap", "--source-app=", "--resolve-manager"},
		"separate empty source app":   {"supervise", "bootstrap", "--source-app", "", "--resolve-manager"},
		"missing source app":          {"supervise", "bootstrap", "--resolve-manager"},
		"cached id without resolve":   {"supervise", "bootstrap", "--source-app", source, "--cached-candidate-id", strings.Repeat("a", 40) + "-" + strings.Repeat("b", 64)},
		"duplicate cached id":         {"supervise", "bootstrap", "--source-app", source, "--resolve-manager", "--cached-candidate-id", strings.Repeat("a", 40) + "-" + strings.Repeat("b", 64), "--cached-candidate-id", strings.Repeat("c", 40) + "-" + strings.Repeat("d", 64)},
		"short cached id":             {"supervise", "bootstrap", "--source-app", source, "--resolve-manager", "--cached-candidate-id", "abc"},
		"uppercase cached id":         {"supervise", "bootstrap", "--source-app", source, "--resolve-manager", "--cached-candidate-id", strings.Repeat("A", 40) + "-" + strings.Repeat("b", 64)},
		"non hex cached id":           {"supervise", "bootstrap", "--source-app", source, "--resolve-manager", "--cached-candidate-id", strings.Repeat("z", 40) + "-" + strings.Repeat("b", 64)},
		"path cached id":              {"supervise", "bootstrap", "--source-app", source, "--resolve-manager", "--cached-candidate-id", "/tmp/manager"},
		"empty cached id":             {"supervise", "bootstrap", "--source-app", source, "--resolve-manager", "--cached-candidate-id="},
		"double dash residue":         {"supervise", "bootstrap", "--source-app", source, "--", "--resolve-manager"},
		"resolve manager with value":  {"supervise", "bootstrap", "--source-app", source, "--resolve-manager=true"},
		"duplicate with mixed dashes": {"supervise", "bootstrap", "--source-app", source, "-source-app=" + source},
	}
	for name, args := range cases {
		t.Run(name, func(t *testing.T) {
			probe := &handoffFlagProbe{}
			isolated := deps
			isolated.resolveRuntimePaths = func() (platform.RuntimePaths, error) {
				probe.paths++
				return paths, nil
			}
			var stdout, stderr strings.Builder
			code := runWithDeps(context.Background(), args, &stdout, &stderr, isolated)
			if code != ExitInput {
				t.Fatalf("%s = exit %d stderr %q, want input rejection", name, code, stderr.String())
			}
			if stdout.Len() != 0 {
				t.Fatalf("%s wrote stdout: %q", name, stdout.String())
			}
			if probe.paths != 0 {
				t.Fatalf("%s reached runtime path resolution", name)
			}
			if strings.Contains(stderr.String(), source) || strings.Contains(stderr.String(), paths.Root) {
				t.Fatalf("%s leaked a path: %q", name, stderr.String())
			}
		})
	}

	t.Run("legacy candidate output shape is unchanged", func(t *testing.T) {
		var stdout, stderr strings.Builder
		code := runWithDeps(context.Background(), []string{"supervise", "bootstrap", "--source-app", source}, &stdout, &stderr, deps)
		if code != ExitSuccess {
			t.Fatalf("legacy bootstrap = exit %d stderr %q", code, stderr.String())
		}
		var document map[string]json.RawMessage
		var candidate coreruntime.Candidate
		if err := json.Unmarshal([]byte(stdout.String()), &candidate); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal([]byte(stdout.String()), &document); err != nil {
			t.Fatal(err)
		}
		for _, absent := range []string{"schema_version", "kind", "handoff"} {
			if _, ok := document[absent]; ok {
				t.Fatalf("legacy bootstrap emitted the selection envelope key %q: %s", absent, stdout.String())
			}
		}
		if candidate.Build.BinarySHA256 == "" || candidate.CandidateID != candidate.Build.BuildID {
			t.Fatalf("legacy candidate lost shape: %+v", candidate)
		}
	})
}

// TestSuperviseRecoverySelectionShape pins the exact explicit-mode JSON shape,
// including a handoff binding.
func TestSuperviseRecoverySelectionShape(t *testing.T) {
	deps, paths := selectionDeps(t)
	source, _ := superviseAppFixtureWithCapabilities(t, successorCapabilities())
	candidate := stageSelectionApp(t, deps, paths)
	binding := seedSelectionHandoff(t, paths, candidate)

	var stdout, stderr strings.Builder
	code := runWithDeps(context.Background(), []string{
		"supervise", "bootstrap", "--resolve-manager", "--source-app", source,
	}, &stdout, &stderr, deps)
	if code != ExitSuccess {
		t.Fatalf("resolve manager = exit %d stderr %q", code, stderr.String())
	}
	raw := bytes.TrimSpace([]byte(stdout.String()))
	if len(raw) == 0 || len(raw) > maxSuperviseOutputBytes {
		t.Fatalf("selection output size = %d", len(raw))
	}
	var document map[string]json.RawMessage
	if err := json.Unmarshal(raw, &document); err != nil {
		t.Fatal(err)
	}
	want := []string{"schema_version", "kind", "candidate", "handoff"}
	if len(document) != len(want) {
		t.Fatalf("selection keys = %s", raw)
	}
	for _, key := range want {
		if _, ok := document[key]; !ok {
			t.Fatalf("selection missing %q: %s", key, raw)
		}
	}
	var handoff map[string]json.RawMessage
	if err := json.Unmarshal(document["handoff"], &handoff); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"operation_id", "request_digest", "accepted_revision", "successor_build", "manifest_sha256"} {
		if _, ok := handoff[key]; !ok {
			t.Fatalf("binding missing %q: %s", key, document["handoff"])
		}
	}
	// The Go owner must be able to read its own document strictly, and the
	// native mirror fixture uses the same decoder.
	decoded, err := supervisor.DecodeManagerRecoverySelection(raw)
	if err != nil {
		t.Fatalf("own selection document rejected: %v", err)
	}
	if decoded.SchemaVersion != 1 || decoded.Kind != "manager_recovery_selection" ||
		decoded.Candidate.Build != candidate.Build || decoded.Handoff == nil || *decoded.Handoff != binding {
		t.Fatalf("decoded selection = %+v", decoded)
	}
}

// TestSuperviseRecoverySelectionFinalGuard pins the selection→run boundary: a
// stale selection can never bypass the final locked guard, and an exact
// selection still claims and completes through the existing run entry.
func TestSuperviseRecoverySelectionFinalGuard(t *testing.T) {
	router := buildBoundChildRouter(t)
	t.Run("normal exact selection claims and completes", func(t *testing.T) {
		t.Setenv("ROUTER_TEST_INSTANCE", "1")
		home := t.TempDir()
		t.Setenv("HOME", home)
		root, err := os.MkdirTemp("", "mr-selection-ok-")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(root) })
		paths, err := platform.ResolveRuntimePaths(home, root)
		if err != nil {
			t.Fatal(err)
		}
		candidate := stageBoundChildCopy(t, router, paths)
		deps := productionCLIDeps()
		deps.resolveRuntimePaths = func() (platform.RuntimePaths, error) { return paths, nil }
		deps.runtimeTrust = &coreruntime.TrustPolicy{
			BundleID: "local.modelrouter.gui",
			TeamID:   "TESTTEAM01",
			Verify: func(context.Context, string) (coreruntime.SignatureIdentity, error) {
				return coreruntime.SignatureIdentity{Identifier: "local.modelrouter.gui", TeamID: "TESTTEAM01"}, nil
			},
		}
		binding := seedSelectionHandoff(t, paths, candidate)
		source, _ := superviseAppFixtureWithCapabilities(t, successorCapabilities())
		var stdout, stderr strings.Builder
		code := runWithDeps(context.Background(), []string{
			"supervise", "bootstrap", "--resolve-manager",
			"--cached-candidate-id", candidate.Build.BuildID, "--source-app", source,
		}, &stdout, &stderr, deps)
		if code != ExitSuccess {
			t.Fatalf("selection = exit %d stderr %q", code, stderr.String())
		}
		var selection supervisor.ManagerRecoverySelection
		if err := json.Unmarshal([]byte(stdout.String()), &selection); err != nil {
			t.Fatal(err)
		}
		if selection.Handoff == nil || *selection.Handoff != binding {
			t.Fatalf("selection did not return the frozen binding: %+v", selection.Handoff)
		}
		if selection.Candidate.Build != candidate.Build {
			t.Fatalf("selection = %+v, want %+v", selection.Candidate.Build, candidate.Build)
		}
		journalBefore := selectionJournal(t, paths)
		if journalBefore.Revision != binding.AcceptedRevision || journalBefore.Execution == nil ||
			journalBefore.Execution.Coordination == nil ||
			journalBefore.Execution.Coordination.Phase != lifecycle.CoordinationStateAccepted {
			t.Fatalf("selection changed durable state: %+v", journalBefore)
		}

		argv := childArgv(t, paths, *selection.Handoff)
		cmd, wait := startBoundChild(t, argv)
		journal := waitBoundChildReady(t, paths, binding.OperationID, binding.AcceptedRevision)
		if journal.Revision != binding.AcceptedRevision+2 {
			t.Fatalf("final run revision = %d, want %d", journal.Revision, binding.AcceptedRevision+2)
		}
		result := journal.CoordinationResults[binding.OperationID]
		if result.State != lifecycle.CoordinationStateCompleted ||
			result.ResultCode != lifecycle.CoordinationResultHandoffCompleted ||
			result.CompletedRevision == nil || *result.CompletedRevision != binding.AcceptedRevision+2 {
			t.Fatalf("final run result = %+v", result)
		}
		stored, ok := result.Binding.(*lifecycle.HandoffOperationBinding)
		if !ok || stored.SuccessorBuild != binding.SuccessorBuild || stored.ManifestSHA256 != binding.ManifestSHA256 {
			t.Fatalf("final run rewrote the frozen binding: %+v", result.Binding)
		}
		if err := cmd.Process.Signal(os.Interrupt); err != nil {
			t.Fatal(err)
		}
		if err := wait(); err != nil {
			t.Fatalf("final run exit = %v", err)
		}
	})

	t.Run("stale selection is refused by the final guard", func(t *testing.T) {
		t.Setenv("ROUTER_TEST_INSTANCE", "1")
		home := t.TempDir()
		t.Setenv("HOME", home)
		root, err := os.MkdirTemp("", "mr-selection-stale-")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(root) })
		paths, err := platform.ResolveRuntimePaths(home, root)
		if err != nil {
			t.Fatal(err)
		}
		candidate := stageBoundChildCopy(t, router, paths)
		deps := productionCLIDeps()
		deps.resolveRuntimePaths = func() (platform.RuntimePaths, error) { return paths, nil }
		deps.runtimeTrust = &coreruntime.TrustPolicy{
			BundleID: "local.modelrouter.gui",
			TeamID:   "TESTTEAM01",
			Verify: func(context.Context, string) (coreruntime.SignatureIdentity, error) {
				return coreruntime.SignatureIdentity{Identifier: "local.modelrouter.gui", TeamID: "TESTTEAM01"}, nil
			},
		}
		seedSelectionHandoff(t, paths, candidate)
		source, _ := superviseAppFixtureWithCapabilities(t, successorCapabilities())
		var stdout, stderr strings.Builder
		if code := runWithDeps(context.Background(), []string{
			"supervise", "bootstrap", "--resolve-manager", "--source-app", source,
		}, &stdout, &stderr, deps); code != ExitSuccess {
			t.Fatalf("selection = exit %d stderr %q", code, stderr.String())
		}
		var selection supervisor.ManagerRecoverySelection
		if err := json.Unmarshal([]byte(stdout.String()), &selection); err != nil {
			t.Fatal(err)
		}
		// The record finishes after the selection: a later start with that
		// selection must have no effect instead of re-claiming or degrading into
		// an ordinary run.
		store, err := supervisor.NewJournalStore(paths.ManagerStatePath)
		if err != nil {
			t.Fatal(err)
		}
		current, err := store.Load()
		if err != nil {
			t.Fatal(err)
		}
		claimID := lifecycle.OperationID("99999999999999999999999999999999")
		claimed, _, err := supervisor.Reduce(current, supervisor.ClaimHandoffEvent{
			ExpectedRevision: current.Revision,
			OperationID:      selection.Handoff.OperationID,
			RequestDigest:    selection.Handoff.RequestDigest,
			Binding: &lifecycle.HandoffOperationBinding{
				Kind: "handoff", CandidateID: selection.Handoff.SuccessorBuild.BuildID,
				SuccessorBuild: selection.Handoff.SuccessorBuild,
				ManifestSHA256: selection.Handoff.ManifestSHA256,
			},
			ClaimID: claimID,
		})
		if err != nil {
			t.Fatal(err)
		}
		finished, _, err := supervisor.Reduce(claimed, supervisor.FinishCoordinationEvent{
			ExpectedRevision: claimed.Revision,
			OperationID:      selection.Handoff.OperationID,
			RequestDigest:    selection.Handoff.RequestDigest,
			Binding: &lifecycle.HandoffOperationBinding{
				Kind: "handoff", CandidateID: selection.Handoff.SuccessorBuild.BuildID,
				SuccessorBuild: selection.Handoff.SuccessorBuild,
				ManifestSHA256: selection.Handoff.ManifestSHA256,
			},
			ClaimID:    &claimID,
			State:      lifecycle.CoordinationStateCompleted,
			ResultCode: lifecycle.CoordinationResultHandoffCompleted,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := store.Save(current.Revision, claimed); err != nil {
			t.Fatal(err)
		}
		if err := store.Save(claimed.Revision, finished); err != nil {
			t.Fatal(err)
		}
		before, err := os.ReadFile(paths.ManagerStatePath)
		if err != nil {
			t.Fatal(err)
		}
		argv := childArgv(t, paths, *selection.Handoff)
		cmd := exec.Command(argv[0], argv[1:]...)
		cmd.Env = append(os.Environ(), "ROUTER_TEST_INSTANCE=1")
		var childStderr bytes.Buffer
		cmd.Stderr = &childStderr
		runErr := cmd.Run()
		if runErr == nil || !strings.Contains(childStderr.String(), "supported recovery path") {
			t.Fatalf("stale selection child = %v stderr %q", runErr, childStderr.String())
		}
		after, err := os.ReadFile(paths.ManagerStatePath)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(before, after) {
			t.Fatal("a stale selection advanced the finished journal")
		}
		if _, err := os.Stat(paths.ManagerSocketPath); !os.IsNotExist(err) {
			t.Fatalf("a stale selection opened an endpoint: %v", err)
		}
	})
}

// TestSuperviseRecoverySelectionLegacyColdAndPending pins that a selection whose
// record has been evicted cannot start a manager through either bootstrap mode.
func TestSuperviseRecoverySelectionLegacyColdAndPending(t *testing.T) {
	deps, paths := selectionDeps(t)
	source, _ := superviseAppFixtureWithCapabilities(t, successorCapabilities())
	var stdout, stderr strings.Builder
	// No durable journal: the ordinary path still stages the current App, and
	// the legacy path stays byte-identical to its original shape.
	code := runWithDeps(context.Background(), []string{"supervise", "bootstrap", "--source-app", source}, &stdout, &stderr, deps)
	if code != ExitSuccess {
		t.Fatalf("cold legacy bootstrap = exit %d stderr %q", code, stderr.String())
	}
	if _, statErr := os.Stat(paths.ManagerStatePath); !os.IsNotExist(statErr) {
		t.Fatalf("cold legacy bootstrap created journal state: %v", statErr)
	}
	var candidate coreruntime.Candidate
	if err := json.Unmarshal([]byte(stdout.String()), &candidate); err != nil {
		t.Fatal(err)
	}
	// A pending handoff makes the legacy mode refuse: a cached or fresh App
	// candidate must not be prepared around the record.
	seedSelectionHandoff(t, paths, candidate)
	var legacyOut, legacyErr strings.Builder
	code = runWithDeps(context.Background(), []string{"supervise", "bootstrap", "--source-app", source}, &legacyOut, &legacyErr, deps)
	if code != ExitUnavailable || !strings.Contains(legacyErr.String(), "explicit selection") {
		t.Fatalf("legacy bootstrap around a pending handoff = exit %d stderr %q", code, legacyErr.String())
	}
	if legacyOut.Len() != 0 {
		t.Fatalf("legacy bootstrap emitted a candidate around a pending handoff: %q", legacyOut.String())
	}
	before := selectionJournal(t, paths)
	if before.Revision == 0 || before.Execution == nil {
		t.Fatalf("legacy bootstrap changed durable state: %+v", before)
	}
}

// TestSuperviseRecoverySelectionActualEviction is the required actual-run
// eviction proof: a real selection is made, the original operation is then
// completed and evicted through the reviewed durable reducers and bounded
// retention, and the exact bound built/staged CLI is launched through the real
// parser → Options → Run → independent manager lock → final guard. The late
// binding must exit unavailable with zero effects.
func TestSuperviseRecoverySelectionActualEviction(t *testing.T) {
	router := buildBoundChildRouter(t)
	t.Setenv("ROUTER_TEST_INSTANCE", "1")
	home := t.TempDir()
	t.Setenv("HOME", home)
	root, err := os.MkdirTemp("", "mr-selection-evicted-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	paths, err := platform.ResolveRuntimePaths(home, root)
	if err != nil {
		t.Fatal(err)
	}
	candidate := stageBoundChildCopy(t, router, paths)
	deps := productionCLIDeps()
	deps.resolveRuntimePaths = func() (platform.RuntimePaths, error) { return paths, nil }
	deps.runtimeTrust = &coreruntime.TrustPolicy{
		BundleID: "local.modelrouter.gui",
		TeamID:   "TESTTEAM01",
		Verify: func(context.Context, string) (coreruntime.SignatureIdentity, error) {
			return coreruntime.SignatureIdentity{Identifier: "local.modelrouter.gui", TeamID: "TESTTEAM01"}, nil
		},
	}
	binding := seedSelectionHandoff(t, paths, candidate)
	source, _ := superviseAppFixtureWithCapabilities(t, successorCapabilities())

	// 1. A real selection of the exact frozen successor.
	var stdout, stderr strings.Builder
	if code := runWithDeps(context.Background(), []string{
		"supervise", "bootstrap", "--resolve-manager", "--source-app", source,
	}, &stdout, &stderr, deps); code != ExitSuccess {
		t.Fatalf("selection = exit %d stderr %q", code, stderr.String())
	}
	var selection supervisor.ManagerRecoverySelection
	if err := json.Unmarshal([]byte(stdout.String()), &selection); err != nil {
		t.Fatal(err)
	}
	if selection.Handoff == nil || *selection.Handoff != binding ||
		selection.Candidate.Build != candidate.Build {
		t.Fatalf("selection = %+v, want the frozen successor %+v", selection, binding)
	}

	store, err := supervisor.NewJournalStore(paths.ManagerStatePath)
	if err != nil {
		t.Fatal(err)
	}
	current, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	stored := &lifecycle.HandoffOperationBinding{
		Kind: "handoff", CandidateID: binding.SuccessorBuild.BuildID,
		SuccessorBuild: binding.SuccessorBuild, ManifestSHA256: binding.ManifestSHA256,
	}

	// 2. The original operation runs to a durable terminal result, then ages out
	// through the same bounded retention the manager uses. No test code deletes
	// the record directly.
	claimID := lifecycle.OperationID("99999999999999999999999999999999")
	claimed, _, err := supervisor.Reduce(current, supervisor.ClaimHandoffEvent{
		ExpectedRevision: current.Revision,
		OperationID:      selection.Handoff.OperationID,
		RequestDigest:    selection.Handoff.RequestDigest,
		Binding:          stored,
		ClaimID:          claimID,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Save(current.Revision, claimed); err != nil {
		t.Fatal(err)
	}
	finished, _, err := supervisor.Reduce(claimed, supervisor.FinishCoordinationEvent{
		ExpectedRevision: claimed.Revision,
		OperationID:      selection.Handoff.OperationID,
		RequestDigest:    selection.Handoff.RequestDigest,
		Binding:          stored,
		ClaimID:          &claimID,
		State:            lifecycle.CoordinationStateCompleted,
		ResultCode:       lifecycle.CoordinationResultHandoffCompleted,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Save(claimed.Revision, finished); err != nil {
		t.Fatal(err)
	}
	// A retained terminal result and receipt are visible before eviction.
	if result, ok := finished.CoordinationResults[selection.Handoff.OperationID]; !ok ||
		result.State != lifecycle.CoordinationStateCompleted ||
		result.ResultCode != lifecycle.CoordinationResultHandoffCompleted ||
		result.CompletedRevision == nil || *result.CompletedRevision != finished.Revision {
		t.Fatalf("finished result = %+v", result)
	}

	// Each filler commit is a real CAS publication, so bounded retention runs
	// exactly as it does in the manager instead of being simulated by writing
	// hand-built bytes.
	aged := finished
	for i := 0; i < 33; i++ {
		id := lifecycle.OperationID(fmt.Sprintf("e%031x", i))
		next, _, reduceErr := supervisor.Reduce(aged, supervisor.RecordCommandEvent{
			ExpectedRevision: aged.Revision,
			Receipt: lifecycle.CommandReceipt{
				ID: id, RequestDigest: strings.Repeat("7", 64),
				AcceptedRevision: aged.Revision + 1, State: lifecycle.CommandCompleted,
				ResultCode: "not_idle",
			},
		})
		if reduceErr != nil {
			t.Fatalf("retention filler %d: %v", i, reduceErr)
		}
		if err := store.Save(aged.Revision, next); err != nil {
			t.Fatalf("retention filler %d save: %v", i, err)
		}
		aged = next
	}
	evicted, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := evicted.CoordinationResults[selection.Handoff.OperationID]; ok {
		t.Fatal("the completed original result was not evicted by bounded retention")
	}
	for _, receipt := range evicted.RecentCommands {
		if receipt.ID == selection.Handoff.OperationID {
			t.Fatal("the completed original receipt was not evicted by bounded retention")
		}
	}
	if len(evicted.RecentCommands) > 32 || len(evicted.CoordinationResults) > 32 {
		t.Fatalf("retention exceeded its bound: %d receipts, %d results",
			len(evicted.RecentCommands), len(evicted.CoordinationResults))
	}
	before, err := os.ReadFile(paths.ManagerStatePath)
	if err != nil {
		t.Fatal(err)
	}
	if len(before) == 0 || evicted.Revision <= finished.Revision {
		t.Fatalf("eviction fixture did not publish: revision %d", evicted.Revision)
	}

	// 3. The exact bound child argv for the now-late binding, through the actual
	// process path. The original binary was staged as the successor before this
	// run, so the argv names this build's private copy as spawnSuccessor would.
	argv := childArgv(t, paths, *selection.Handoff)
	if argv[0] != candidate.Path || argv[1] != "supervise" || argv[2] != "run" {
		t.Fatalf("bound argv = %q", argv)
	}
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Env = append(os.Environ(), "ROUTER_TEST_INSTANCE=1")
	var childStderr bytes.Buffer
	cmd.Stderr = &childStderr
	runErr := cmd.Run()
	var exitErr *exec.ExitError
	if !errors.As(runErr, &exitErr) || exitErr.ExitCode() != ExitUnavailable {
		t.Fatalf("evicted binding child = %v stderr %q", runErr, childStderr.String())
	}
	if !strings.Contains(childStderr.String(), "supported recovery path") {
		t.Fatalf("evicted binding child stderr = %q", childStderr.String())
	}
	after, err := os.ReadFile(paths.ManagerStatePath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatal("a late binding for an evicted operation rewrote the journal")
	}
	reloaded, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.Revision != evicted.Revision {
		t.Fatalf("a late evicted binding advanced revision %d -> %d", evicted.Revision, reloaded.Revision)
	}
	if _, err := os.Stat(paths.ManagerSocketPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a late evicted binding opened an endpoint: %v", err)
	}
	for _, name := range []string{platform.TestInstanceName, "instance.json"} {
		if _, err := os.Stat(filepath.Join(paths.Root, name)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("a late evicted binding produced a Core registry %s: %v", name, err)
		}
	}
}

// TestSuperviseRecoverySelectionLegacyBarrier pins that the retired candidate
// mode never stages around durable state that only the explicit selection may
// interpret: a publication fence, corrupt bytes or an unfinished v1 handoff.
func TestSuperviseRecoverySelectionLegacyBarrier(t *testing.T) {
	source, _ := superviseAppFixtureWithCapabilities(t, successorCapabilities())
	cases := map[string]func(t *testing.T, paths platform.RuntimePaths){
		"corrupt journal": func(t *testing.T, paths platform.RuntimePaths) {
			if err := os.WriteFile(paths.ManagerStatePath, []byte(`{"version":1`), 0o600); err != nil {
				t.Fatal(err)
			}
		},
		"publication fence": func(t *testing.T, paths platform.RuntimePaths) {
			if err := os.WriteFile(paths.ManagerStatePath+".pending", []byte(`{"version":1}`), 0o600); err != nil {
				t.Fatal(err)
			}
		},
		"unfinished v1 handoff": func(t *testing.T, paths platform.RuntimePaths) {
			store, err := supervisor.NewJournalStore(paths.ManagerStatePath)
			if err != nil {
				t.Fatal(err)
			}
			base := supervisor.Journal{
				Version: supervisor.JournalVersion, Revision: 0,
				AutoPolicy:        lifecycle.AutoPolicy{},
				SkippedCandidates: []string{},
				RecentCommands:    []lifecycle.CommandReceipt{},
			}
			receipt := lifecycle.CommandReceipt{
				ID: lifecycle.OperationID(testHandoffID), RequestDigest: testHandoffDigest,
				State: lifecycle.CommandStateAccepted,
			}
			pending, _, err := supervisor.Reduce(base, supervisor.CommandAcceptanceEvent{
				ExpectedRevision: 0, Receipt: receipt,
				Intent: supervisor.ReservationEvent{
					ExpectedRevision: 0, OperationID: receipt.ID,
					Kind: lifecycle.MethodHandoffManager, CandidateID: "legacy",
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := store.Save(0, pending); err != nil {
				t.Fatal(err)
			}
		},
	}
	for name, prepare := range cases {
		t.Run(name, func(t *testing.T) {
			deps, paths := selectionDeps(t)
			prepare(t, paths)
			entries, err := os.ReadDir(paths.VersionsDir)
			if err != nil {
				t.Fatal(err)
			}
			var stdout, stderr strings.Builder
			code := runWithDeps(context.Background(), []string{"supervise", "bootstrap", "--source-app", source}, &stdout, &stderr, deps)
			if code != ExitUnavailable {
				t.Fatalf("%s legacy bootstrap = exit %d stderr %q", name, code, stderr.String())
			}
			if stdout.Len() != 0 {
				t.Fatalf("%s legacy bootstrap emitted a candidate: %q", name, stdout.String())
			}
			staged, err := os.ReadDir(paths.VersionsDir)
			if err != nil {
				t.Fatal(err)
			}
			if len(staged) != len(entries) {
				t.Fatalf("%s legacy bootstrap staged %d -> %d copies", name, len(entries), len(staged))
			}
			if strings.Contains(stderr.String(), paths.Root) || strings.Contains(stderr.String(), source) {
				t.Fatalf("%s leaked a path: %q", name, stderr.String())
			}
		})
	}
}

// TestSuperviseRecoverySelectionRacedHandoff pins that a selection made before
// the durable record changed is only a hint: the final locked guard re-verifies
// the *current* record and refuses a start built from the earlier one.
func TestSuperviseRecoverySelectionRacedHandoff(t *testing.T) {
	router := buildBoundChildRouter(t)
	t.Setenv("ROUTER_TEST_INSTANCE", "1")
	home := t.TempDir()
	t.Setenv("HOME", home)
	root, err := os.MkdirTemp("", "mr-selection-raced-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	paths, err := platform.ResolveRuntimePaths(home, root)
	if err != nil {
		t.Fatal(err)
	}
	candidate := stageBoundChildCopy(t, router, paths)
	deps := productionCLIDeps()
	deps.resolveRuntimePaths = func() (platform.RuntimePaths, error) { return paths, nil }
	deps.runtimeTrust = &coreruntime.TrustPolicy{
		BundleID: "local.modelrouter.gui",
		TeamID:   "TESTTEAM01",
		Verify: func(context.Context, string) (coreruntime.SignatureIdentity, error) {
			return coreruntime.SignatureIdentity{Identifier: "local.modelrouter.gui", TeamID: "TESTTEAM01"}, nil
		},
	}
	first := seedSelectionHandoff(t, paths, candidate)
	source, _ := superviseAppFixtureWithCapabilities(t, successorCapabilities())
	var stdout, stderr strings.Builder
	if code := runWithDeps(context.Background(), []string{
		"supervise", "bootstrap", "--resolve-manager", "--source-app", source,
	}, &stdout, &stderr, deps); code != ExitSuccess {
		t.Fatalf("selection = exit %d stderr %q", code, stderr.String())
	}
	var selection supervisor.ManagerRecoverySelection
	if err := json.Unmarshal([]byte(stdout.String()), &selection); err != nil {
		t.Fatal(err)
	}
	if selection.Handoff == nil || *selection.Handoff != first {
		t.Fatalf("selection = %+v, want %+v", selection.Handoff, first)
	}

	// A different arbitration round wins between the selection and the start.
	if err := os.Remove(paths.ManagerStatePath); err != nil {
		t.Fatal(err)
	}
	store, err := supervisor.NewJournalStore(paths.ManagerStatePath)
	if err != nil {
		t.Fatal(err)
	}
	base, err := store.MigrateV2(0)
	if err != nil {
		t.Fatal(err)
	}
	manifestSHA := superviseManifestDigest(t, candidate.ManifestPath)
	otherID := lifecycle.OperationID("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	otherDigest := strings.Repeat("12", 32)
	accepted, _, err := supervisor.Reduce(base, supervisor.AcceptCoordinationEvent{
		ExpectedRevision: base.Revision,
		Receipt:          lifecycle.CommandReceipt{ID: otherID, RequestDigest: otherDigest, State: lifecycle.CommandStateAccepted},
		Method:           lifecycle.MethodHandoffManagerV2,
		Binding: &lifecycle.HandoffOperationBinding{
			Kind: "handoff", CandidateID: candidate.Build.BuildID,
			SuccessorBuild: candidate.Build, ManifestSHA256: manifestSHA,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Save(base.Revision, accepted); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(paths.ManagerStatePath)
	if err != nil {
		t.Fatal(err)
	}

	argv := childArgv(t, paths, *selection.Handoff)
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Env = append(os.Environ(), "ROUTER_TEST_INSTANCE=1")
	var childStderr bytes.Buffer
	cmd.Stderr = &childStderr
	runErr := cmd.Run()
	if runErr == nil || !strings.Contains(childStderr.String(), "supported recovery path") {
		t.Fatalf("raced selection child = %v stderr %q", runErr, childStderr.String())
	}
	after, err := os.ReadFile(paths.ManagerStatePath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatal("a raced selection advanced the newer journal record")
	}
	if _, err := os.Stat(paths.ManagerSocketPath); !os.IsNotExist(err) {
		t.Fatalf("a raced selection opened an endpoint: %v", err)
	}
	journal := selectionJournal(t, paths)
	if journal.Execution == nil || journal.Execution.OperationID != otherID ||
		journal.Execution.Coordination == nil ||
		journal.Execution.Coordination.Phase != lifecycle.CoordinationStateAccepted {
		t.Fatalf("raced selection changed the new record: %+v", journal.Execution)
	}
}

// TestSuperviseRecoverySelectionDescribeUnchanged pins the legacy describe shape
// so the new explicit bootstrap mode cannot have widened another command.
func TestSuperviseRecoverySelectionDescribeUnchanged(t *testing.T) {
	deps, _ := selectionDeps(t)
	var stdout, stderr strings.Builder
	if code := runWithDeps(context.Background(), []string{"supervise", "describe"}, &stdout, &stderr, deps); code != ExitSuccess {
		t.Fatalf("describe = exit %d stderr %q", code, stderr.String())
	}
	var document map[string]json.RawMessage
	if err := json.Unmarshal([]byte(stdout.String()), &document); err != nil {
		t.Fatal(err)
	}
	// The sole approved describe extension is immutable compiled mode; the
	// recovery selection envelope must not leak into describe.
	want := []string{"build_mode", "build", "os", "arch", "min_system", "manager_ipc", "capabilities", "control_contract", "formats"}
	if len(document) != len(want) {
		t.Fatalf("describe keys = %s", stdout.String())
	}
	for _, key := range want {
		if _, ok := document[key]; !ok {
			t.Fatalf("describe missing %q: %s", key, stdout.String())
		}
	}
	for _, absent := range []string{"schema_version", "kind", "candidate", "handoff"} {
		if _, ok := document[absent]; ok {
			t.Fatalf("describe gained the selection key %q: %s", absent, stdout.String())
		}
	}
}
