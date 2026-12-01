//go:build darwin

package supervisor

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"sluice/internal/coreruntime"
	"sluice/internal/lifecycle"
	"sluice/internal/platform"
)

// The selection tests stage real official fixtures through the existing staging
// owner, so eligibility is judged by the same code a release copy goes through.
// Two builds share one SemVer and differ only in bytes, which is exactly the
// case a cached/App comparison by version could get wrong.

func selectionRouterFixture(t *testing.T, name string) []byte {
	t.Helper()
	switch name {
	case "router-unsigned":
		return currentRouterUnsignedFixture(t)
	case "router-signed":
		return currentRouterSignedFixture(t)
	default:
		t.Fatalf("unknown selection router fixture %q", name)
		return nil
	}
}

// selectionAppFixture builds one signed App bundle around the given router
// bytes. It reuses the fixture trust policy and format set of the existing
// manager fixtures; no production trust switch is introduced.
func selectionAppFixture(t *testing.T, router []byte, version, commit string) string {
	t.Helper()
	return selectionAppFixtureWithCapabilities(t, router, version, commit, managerFixtureCapabilities())
}

func selectionAppFixtureWithCapabilities(t *testing.T, router []byte, version, commit string, capabilities []string) string {
	t.Helper()
	code, err := coreruntime.CodeSHA256(bytes.NewReader(router))
	if err != nil {
		t.Fatal(err)
	}
	app := filepath.Join(t.TempDir(), "Selection 中文.app")
	for _, dir := range []string{
		filepath.Join(app, "Contents", "MacOS"),
		filepath.Join(app, "Contents", "Resources"),
	} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(app, "Contents", "MacOS", "router"), router, 0o755); err != nil {
		t.Fatal(err)
	}
	contract := coreruntime.AppRuntimeContract{
		SchemaVersion: 1, Version: version, Commit: commit, CodeSHA256: code,
		OS: "darwin", Arch: "arm64", MinSystem: "26.0",
		ManagerIPC:   lifecycle.ManagerIPC{Major: 1, Minor: 0},
		Capabilities: capabilities,
		ControlContract: lifecycle.ControlContract{
			Snapshot: lifecycle.ControlSnapshotV1, Configuration: lifecycle.ControlConfigurationV1,
		},
		Formats: actualFormats(),
	}
	writeFixtureJSON(t, filepath.Join(app, "Contents", "Resources", "core-runtime-contract.json"), contract, 0o644)
	writeFixtureJSON(t, filepath.Join(app, "Contents", "Resources", "release-build.json"), map[string]any{
		"version": version, "commit": commit, "binary_digest_kind": "unsigned_macho_sha256",
		"verification": map[string]any{"status": "passed", "commit": commit, "source_clean": true},
		"binaries":     map[string]string{"router": code, "sluice-gui": strings.Repeat("e", 64)},
		"toolchains":   map[string]string{},
	}, 0o644)
	return app
}

// selectionDistinctRouter returns a different program identity with the same
// SemVer: the same module and command package with different compiled code, so
// both the raw file digest and the code digest differ from the base fixture.
func selectionDistinctRouter(t *testing.T) []byte {
	t.Helper()
	raw, err := os.ReadFile(buildRouterSourceFile(t, coreruntime.CoreModulePath, "cmd/sluice",
		"package main\n\nfunc main() { println(1) }\n"))
	if err != nil {
		t.Fatal(err)
	}
	code, err := coreruntime.CodeSHA256(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	original, err := coreruntime.CodeSHA256(bytes.NewReader(selectionRouterFixture(t, "router-unsigned")))
	if err != nil {
		t.Fatal(err)
	}
	if code == original {
		t.Fatal("variant fixture did not change the code identity")
	}
	return raw
}

func stageSelectionFixture(t *testing.T, paths platform.RuntimePaths, router []byte, version, commit string) coreruntime.Candidate {
	t.Helper()
	app := selectionAppFixture(t, router, version, commit)
	candidate, err := coreruntime.Stage(context.Background(), coreruntime.AppSource{Path: app}, paths, managerFixtureTrust())
	if err != nil {
		t.Fatalf("stage selection fixture: %v", err)
	}
	return candidate
}

func selectionJournalBytes(t *testing.T, paths platform.RuntimePaths) ([]byte, bool) {
	t.Helper()
	return journalBytes(t, paths)
}

func versionEntries(t *testing.T, paths platform.RuntimePaths) int {
	t.Helper()
	entries, err := os.ReadDir(paths.VersionsDir)
	if err != nil {
		t.Fatal(err)
	}
	return len(entries)
}

func requireSelectionUnavailable(t *testing.T, err error) {
	t.Helper()
	if !errors.Is(err, ErrManagerRecoveryUnavailable) {
		t.Fatalf("selection error = %v, want an unavailable selection", err)
	}
}

// TestManagerRecoverySelectionCachedWrongBuild pins that a cached candidate ID
// is only a hint: an unusable copy is replaced by staging the current verified
// App, and two builds with the same SemVer are never interchangeable.
func TestManagerRecoverySelectionCachedWrongBuild(t *testing.T) {
	unsigned := selectionRouterFixture(t, "router-unsigned")
	signed := selectionRouterFixture(t, "router-signed")
	distinct := selectionDistinctRouter(t)

	t.Run("unusable cached build is replaced by the current verified app", func(t *testing.T) {
		paths := testRuntime(t)
		current := stageSelectionFixture(t, paths, unsigned, "0.1.0", actualCommit)
		stale := stageSelectionFixture(t, paths, distinct, "0.1.0", actualCommit)
		// A/B share one SemVer while both the raw file digest and the
		// signature-normalized code digest differ, so neither version equality
		// nor a matching code digest can decide an interchangeable manager.
		if current.Build.Version != stale.Build.Version ||
			current.Build.BinarySHA256 == stale.Build.BinarySHA256 ||
			current.Build.CodeSHA256 == stale.Build.CodeSHA256 ||
			current.Build == stale.Build {
			t.Fatalf("fixtures do not share a SemVer with distinct raw/code bytes: %+v %+v", current.Build, stale.Build)
		}
		// The signed fixture differs only in raw bytes (the code digest is
		// signature-normalized), which is the harder equality trap.
		signedCopy := stageSelectionFixture(t, paths, signed, "0.1.0", actualCommit)
		if signedCopy.Build.CodeSHA256 != current.Build.CodeSHA256 ||
			signedCopy.Build.BinarySHA256 == current.Build.BinarySHA256 {
			t.Fatalf("signed fixture is not the same-code/different-raw pair: %+v", signedCopy.Build)
		}
		// The cached copy is no longer a verified private manager: its manifest
		// bytes were replaced.
		if err := os.Remove(stale.ManifestPath); err != nil {
			t.Fatal(err)
		}
		if err := platform.WritePrivateFile(stale.ManifestPath, []byte("{}")); err != nil {
			t.Fatal(err)
		}
		app := selectionAppFixture(t, unsigned, "0.1.0", actualCommit)
		choice, err := SelectManagerRecovery(context.Background(), paths, app, stale.Build.BuildID, managerFixtureTrust())
		if err != nil {
			t.Fatalf("selection refused: %v", err)
		}
		if choice.Candidate.Build != current.Build || choice.Candidate.Path != current.Path {
			t.Fatalf("selection = %+v, want the staged current build %+v", choice.Candidate, current)
		}
		if choice.Handoff != nil {
			t.Fatalf("ordinary selection carried a handoff binding: %+v", choice.Handoff)
		}
		if _, err := os.Stat(paths.ManagerStatePath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("selection created durable journal state: %v", err)
		}
	})

	t.Run("verified cached build is selected before staging", func(t *testing.T) {
		paths := testRuntime(t)
		current := stageSelectionFixture(t, paths, unsigned, "0.1.0", actualCommit)
		cached := stageSelectionFixture(t, paths, signed, "0.1.0", actualCommit)
		app := selectionAppFixture(t, unsigned, "0.1.0", actualCommit)
		before := versionEntries(t, paths)
		choice, err := SelectManagerRecovery(context.Background(), paths, app, cached.Build.BuildID, managerFixtureTrust())
		if err != nil {
			t.Fatalf("selection refused a verified cache: %v", err)
		}
		if choice.Candidate.Build != cached.Build || choice.Candidate.Build == current.Build {
			t.Fatalf("selection = %+v, want the verified cached build %+v", choice.Candidate.Build, cached.Build)
		}
		if after := versionEntries(t, paths); after != before {
			t.Fatalf("selection staged an extra copy for a verified cache: %d -> %d", before, after)
		}
	})

	t.Run("custom cached copy is never a manager", func(t *testing.T) {
		paths := testRuntime(t)
		current := stageSelectionFixture(t, paths, unsigned, "0.1.0", actualCommit)
		router := filepath.Join(t.TempDir(), "custom router")
		if err := os.WriteFile(router, signed, 0o700); err != nil {
			t.Fatal(err)
		}
		settings := filepath.Join(t.TempDir(), "snapshot.json")
		writeFixtureJSON(t, settings, map[string]any{"schema_version": 1, "revision": "1", "router_path": router}, 0o600)
		custom, err := coreruntime.StageCustom(context.Background(), settings, paths)
		if err != nil {
			t.Fatal(err)
		}
		app := selectionAppFixture(t, unsigned, "0.1.0", actualCommit)
		choice, err := SelectManagerRecovery(context.Background(), paths, app, custom.Build.BuildID, managerFixtureTrust())
		if err != nil {
			t.Fatalf("selection refused the current App because of a custom cache: %v", err)
		}
		if choice.Candidate.Build != current.Build || strings.HasPrefix(choice.Candidate.Build.BuildID, "custom-") {
			t.Fatalf("selection = %+v, want the official current build", choice.Candidate.Build)
		}
	})
}

// TestManagerRecoverySelectionColdPending pins that an accepted handoff wins
// over every other build hint and that selection never rebases its intent.
func TestManagerRecoverySelectionColdPending(t *testing.T) {
	paths := testRuntime(t)
	successor := stageSelectionFixture(t, paths, selectionRouterFixture(t, "router-unsigned"), "0.1.0", actualCommit)
	other := stageSelectionFixture(t, paths, selectionRouterFixture(t, "router-signed"), "0.1.0", actualCommit)
	otherApp := selectionAppFixture(t, selectionRouterFixture(t, "router-signed"), "0.1.0", actualCommit)

	store, err := NewJournalStore(paths.ManagerStatePath)
	if err != nil {
		t.Fatal(err)
	}
	seed := seedAcceptedHandoff(t, store, successor.Build, digestOf(readManifestBytes(t, successor.ManifestPath)))
	before, ok := selectionJournalBytes(t, paths)
	if !ok {
		t.Fatal("fixture journal missing")
	}

	choice, err := SelectManagerRecovery(context.Background(), paths, otherApp, other.Build.BuildID, managerFixtureTrust())
	if err != nil {
		t.Fatalf("selection refused the frozen successor: %v", err)
	}
	if choice.Candidate.Build != successor.Build || choice.Candidate.Path != successor.Path {
		t.Fatalf("selection = %+v, want the frozen successor %+v", choice.Candidate, successor)
	}
	if choice.Handoff == nil || *choice.Handoff != seed.binding {
		t.Fatalf("selection binding = %+v, want %+v", choice.Handoff, seed.binding)
	}
	after, _ := selectionJournalBytes(t, paths)
	if !bytes.Equal(before, after) {
		t.Fatal("selection rewrote the durable journal")
	}
	loaded, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if journalAfter := loaded; journalAfter.Revision != seed.journal.Revision {
		t.Fatalf("selection advanced revision %d -> %d", seed.journal.Revision, journalAfter.Revision)
	}

	t.Run("missing frozen successor is unavailable without a fallback", func(t *testing.T) {
		if err := os.Remove(successor.ManifestPath); err != nil {
			t.Fatal(err)
		}
		before, _ := selectionJournalBytes(t, paths)
		entries := versionEntries(t, paths)
		_, err := SelectManagerRecovery(context.Background(), paths, otherApp, other.Build.BuildID, managerFixtureTrust())
		requireSelectionUnavailable(t, err)
		after, _ := selectionJournalBytes(t, paths)
		if !bytes.Equal(before, after) {
			t.Fatal("a failed successor verification rewrote the journal")
		}
		if got := versionEntries(t, paths); got != entries {
			t.Fatalf("a failed successor verification staged a fallback copy: %d -> %d", entries, got)
		}
	})

	t.Run("different manifest digest is unavailable", func(t *testing.T) {
		paths := testRuntime(t)
		successor := stageSelectionFixture(t, paths, selectionRouterFixture(t, "router-unsigned"), "0.1.0", actualCommit)
		store, err := NewJournalStore(paths.ManagerStatePath)
		if err != nil {
			t.Fatal(err)
		}
		seedAcceptedHandoff(t, store, successor.Build, strings.Repeat("ab", 32))
		_, err = SelectManagerRecovery(context.Background(), paths, otherApp, other.Build.BuildID, managerFixtureTrust())
		requireSelectionUnavailable(t, err)
	})
}

// TestManagerRecoverySelectionClaimed pins that a durable claimed handoff is
// still the same successor and that the selection adds no claim authority: it
// does not write, rebase or clear the claim.
func TestManagerRecoverySelectionClaimed(t *testing.T) {
	paths := testRuntime(t)
	successor := stageSelectionFixture(t, paths, selectionRouterFixture(t, "router-unsigned"), "0.1.0", actualCommit)
	manifestSHA := digestOf(readManifestBytes(t, successor.ManifestPath))
	store, err := NewJournalStore(paths.ManagerStatePath)
	if err != nil {
		t.Fatal(err)
	}
	seed := seedAcceptedHandoff(t, store, successor.Build, manifestSHA)
	claimed, _, err := Reduce(seed.journal, ClaimHandoffEvent{
		ExpectedRevision: seed.journal.Revision,
		OperationID:      seed.binding.OperationID,
		RequestDigest:    seed.binding.RequestDigest,
		Binding:          seedBinding(successor.Build, manifestSHA),
		ClaimID:          opB,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Save(seed.journal.Revision, claimed); err != nil {
		t.Fatal(err)
	}
	before, _ := selectionJournalBytes(t, paths)

	choice, err := SelectManagerRecovery(context.Background(), paths, "", "", managerFixtureTrust())
	if err != nil {
		t.Fatalf("selection refused a claimed handoff: %v", err)
	}
	if choice.Candidate.Build != seed.binding.SuccessorBuild || choice.Candidate.Build != successor.Build {
		t.Fatalf("selection = %+v, want the frozen successor %+v", choice.Candidate.Build, seed.binding.SuccessorBuild)
	}
	if choice.Handoff == nil || *choice.Handoff != seed.binding {
		t.Fatalf("claimed selection binding = %+v, want %+v", choice.Handoff, seed.binding)
	}
	// The binding keeps the original accepted revision; the claim advanced the
	// journal past it and selection must not rebase that intent.
	if claimed.Revision != seed.journal.Revision+1 {
		t.Fatalf("fixture claim did not advance the journal: %d", claimed.Revision)
	}
	if choice.Handoff.AcceptedRevision != seed.journal.Revision {
		t.Fatalf("selection rebased accepted revision to %d, want %d",
			choice.Handoff.AcceptedRevision, seed.journal.Revision)
	}
	after, _ := selectionJournalBytes(t, paths)
	if !bytes.Equal(before, after) {
		t.Fatal("selection wrote or cleared the claimed record")
	}
	loaded, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Execution == nil || loaded.Execution.Coordination == nil ||
		loaded.Execution.Coordination.Phase != lifecycle.CoordinationStateClaimed ||
		loaded.Execution.Coordination.ClaimID == nil || *loaded.Execution.Coordination.ClaimID != opB {
		t.Fatalf("claimed record changed: %+v", loaded.Execution)
	}
}

// TestManagerRecoverySelectionInvalidJournal pins fail-closed behavior: corrupt
// state, duplicate keys and publication fences are never repaired or replaced by
// an automatic choice.
func TestManagerRecoverySelectionInvalidJournal(t *testing.T) {
	t.Run("corrupt bytes are preserved", func(t *testing.T) {
		paths := testRuntime(t)
		if err := os.WriteFile(paths.ManagerStatePath, []byte(`{"version":1`), 0o600); err != nil {
			t.Fatal(err)
		}
		before, _ := selectionJournalBytes(t, paths)
		entries := versionEntries(t, paths)
		app := selectionAppFixture(t, selectionRouterFixture(t, "router-unsigned"), "0.1.0", actualCommit)
		_, err := SelectManagerRecovery(context.Background(), paths, app, "", managerFixtureTrust())
		if !errors.Is(err, ErrJournalInvalid) {
			t.Fatalf("selection error = %v, want journal invalid", err)
		}
		after, _ := selectionJournalBytes(t, paths)
		if !bytes.Equal(before, after) {
			t.Fatal("selection rewrote corrupt journal bytes")
		}
		if got := versionEntries(t, paths); got != entries {
			t.Fatalf("selection staged around corrupt state: %d -> %d", entries, got)
		}
	})

	t.Run("duplicate keys are rejected", func(t *testing.T) {
		paths := testRuntime(t)
		raw := `{"version":1,"version":1,"revision":"0","job":null,"launch_target":null,"previous_version":null,` +
			`"auto_policy":{"enabled":false},"skipped_candidates":[],"recent_commands":[],"manual_stop":null,"execution":null}`
		if err := os.WriteFile(paths.ManagerStatePath, []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := SelectManagerRecovery(context.Background(), paths, "", "", managerFixtureTrust())
		if !errors.Is(err, ErrJournalInvalid) {
			t.Fatalf("selection error = %v, want journal invalid", err)
		}
	})

	t.Run("publication fence is preserved", func(t *testing.T) {
		paths := testRuntime(t)
		fence := paths.ManagerStatePath + ".pending"
		if err := os.WriteFile(fence, []byte(`{"version":1}`), 0o600); err != nil {
			t.Fatal(err)
		}
		entries := versionEntries(t, paths)
		app := selectionAppFixture(t, selectionRouterFixture(t, "router-unsigned"), "0.1.0", actualCommit)
		_, err := SelectManagerRecovery(context.Background(), paths, app, "", managerFixtureTrust())
		if !errors.Is(err, ErrJournalUncertain) {
			t.Fatalf("selection error = %v, want journal uncertain", err)
		}
		if _, statErr := os.Stat(fence); statErr != nil {
			t.Fatalf("selection removed the publication fence: %v", statErr)
		}
		if got := versionEntries(t, paths); got != entries {
			t.Fatalf("selection staged around a fence: %d -> %d", entries, got)
		}
	})
}

// TestManagerRecoverySelectionLegacyPending pins that a v1 unfinished handoff is
// never converted, cleared or worked around by staging another manager.
func TestManagerRecoverySelectionLegacyPending(t *testing.T) {
	paths := testRuntime(t)
	store, err := NewJournalStore(paths.ManagerStatePath)
	if err != nil {
		t.Fatal(err)
	}
	base := testEmptyJournal()
	receipt := lifecycle.CommandReceipt{ID: opA, RequestDigest: digestFor("v1-handoff"), State: lifecycle.CommandStateAccepted}
	pending, _, err := Reduce(base, CommandAcceptanceEvent{
		ExpectedRevision: 0, Receipt: receipt,
		Intent: ReservationEvent{ExpectedRevision: 0, OperationID: opA, Kind: lifecycle.MethodHandoffManager, CandidateID: testBuild(1).BuildID},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Save(0, pending); err != nil {
		t.Fatal(err)
	}
	before, _ := selectionJournalBytes(t, paths)
	entries := versionEntries(t, paths)
	app := selectionAppFixture(t, selectionRouterFixture(t, "router-unsigned"), "0.1.0", actualCommit)
	_, err = SelectManagerRecovery(context.Background(), paths, app, "", managerFixtureTrust())
	if !errors.Is(err, ErrManagerRecoveryUnsupported) {
		t.Fatalf("selection error = %v, want an unsupported v1 recovery", err)
	}
	after, _ := selectionJournalBytes(t, paths)
	if !bytes.Equal(before, after) {
		t.Fatal("selection rewrote the v1 pending handoff")
	}
	if got := versionEntries(t, paths); got != entries {
		t.Fatalf("selection staged around the v1 pending handoff: %d -> %d", entries, got)
	}
}

// TestManagerRecoverySelectionReadOnly pins that selection is a read-only hint:
// it takes the one manager lock, never migrates, never creates journal state and
// never writes.
func TestManagerRecoverySelectionReadOnly(t *testing.T) {
	t.Run("quiescent v1 journal is not migrated", func(t *testing.T) {
		paths := testRuntime(t)
		store, err := NewJournalStore(paths.ManagerStatePath)
		if err != nil {
			t.Fatal(err)
		}
		v1 := testEmptyJournal()
		v1.Revision = 1
		if err := store.Save(0, v1); err != nil {
			t.Fatal(err)
		}
		before, _ := selectionJournalBytes(t, paths)
		app := selectionAppFixture(t, selectionRouterFixture(t, "router-unsigned"), "0.1.0", actualCommit)
		choice, err := SelectManagerRecovery(context.Background(), paths, app, "", managerFixtureTrust())
		if err != nil {
			t.Fatalf("selection refused a quiescent v1 journal: %v", err)
		}
		if choice.Candidate.Build.Version != "0.1.0" || choice.Handoff != nil {
			t.Fatalf("selection = %+v", choice)
		}
		after, _ := selectionJournalBytes(t, paths)
		if !bytes.Equal(before, after) {
			t.Fatal("selection migrated or rewrote the v1 journal")
		}
		if bytes.Contains(after, []byte("coordination_results")) {
			t.Fatal("selection wrote v2 fields into a v1 journal")
		}
	})

	t.Run("cold selection does not create a journal", func(t *testing.T) {
		paths := testRuntime(t)
		app := selectionAppFixture(t, selectionRouterFixture(t, "router-unsigned"), "0.1.0", actualCommit)
		if _, err := SelectManagerRecovery(context.Background(), paths, app, "", managerFixtureTrust()); err != nil {
			t.Fatalf("cold selection refused: %v", err)
		}
		if _, err := os.Stat(paths.ManagerStatePath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("cold selection created a journal: %v", err)
		}
	})

	t.Run("a live manager lock is busy, not a selection", func(t *testing.T) {
		paths := testRuntime(t)
		release, err := platform.AcquireManagerLock(paths)
		if err != nil {
			t.Fatal(err)
		}
		entries := versionEntries(t, paths)
		app := selectionAppFixture(t, selectionRouterFixture(t, "router-unsigned"), "0.1.0", actualCommit)
		_, err = SelectManagerRecovery(context.Background(), paths, app, "", managerFixtureTrust())
		if err == nil {
			_ = release()
			t.Fatal("selection ran while another manager owned the lock")
		}
		var perr *platform.Error
		if !errors.As(err, &perr) || perr.Code != platform.CodeLocked {
			_ = release()
			t.Fatalf("selection error = %v, want a busy platform lock", err)
		}
		if got := versionEntries(t, paths); got != entries {
			_ = release()
			t.Fatalf("busy selection staged a copy: %d -> %d", entries, got)
		}
		if err := release(); err != nil {
			t.Fatal(err)
		}
	})
}

// selectionFixtureCase is one accepted or invalid shared recovery-selection
// frame. raw_text carries a frame that cannot be reproduced by re-marshalling a
// Go value (duplicate keys, quoted numbers). raw_hex carries the exact bytes of
// a frame that is not valid UTF-8 JSON text at all (a malformed UTF-8 string
// literal), which the enclosing fixture file itself cannot contain.
type selectionFixtureCase struct {
	Name    string          `json:"name"`
	Reason  string          `json:"reason"`
	Raw     json.RawMessage `json:"raw"`
	RawText string          `json:"raw_text"`
	RawHex  string          `json:"raw_hex"`
}

type selectionFixture struct {
	SchemaVersion int                    `json:"schema_version"`
	Kind          string                 `json:"kind"`
	Accepted      []selectionFixtureCase `json:"accepted"`
	Invalid       []selectionFixtureCase `json:"invalid"`
}

func loadSelectionFixture(t *testing.T) selectionFixture {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime caller unavailable")
	}
	raw, err := os.ReadFile(filepath.Join(filepath.Dir(file), "..", "..",
		"testdata", "core-lifecycle", "wire", "coordination", "recovery-selection.json"))
	if err != nil {
		t.Fatal(err)
	}
	var fixture selectionFixture
	if err := json.Unmarshal(raw, &fixture); err != nil {
		t.Fatal(err)
	}
	if fixture.SchemaVersion != ManagerRecoverySelectionSchemaVersion ||
		fixture.Kind != ManagerRecoverySelectionKind {
		t.Fatalf("fixture envelope = %d/%q", fixture.SchemaVersion, fixture.Kind)
	}
	if len(fixture.Accepted) == 0 || len(fixture.Invalid) == 0 {
		t.Fatalf("fixture is empty: %d accepted, %d invalid", len(fixture.Accepted), len(fixture.Invalid))
	}
	return fixture
}

func (c selectionFixtureCase) bytes(t *testing.T) []byte {
	t.Helper()
	if c.RawText != "" {
		return []byte(c.RawText)
	}
	if c.RawHex != "" {
		raw, err := hex.DecodeString(c.RawHex)
		if err != nil {
			t.Fatalf("%s has invalid raw_hex: %v", c.Name, err)
		}
		return raw
	}
	if len(c.Raw) == 0 {
		t.Fatalf("%s has no raw frame", c.Name)
	}
	return c.Raw
}

// TestManagerRecoverySelectionFixtureStrict is the Go owner of the shared
// recovery-selection fixture. A native mirror reads the same frames, so any
// widening here would silently loosen the Rust Task 7 decoder.
func TestManagerRecoverySelectionFixtureStrict(t *testing.T) {
	fixture := loadSelectionFixture(t)
	var ordinary, handoff int
	for _, tc := range fixture.Accepted {
		t.Run("accepted/"+tc.Name, func(t *testing.T) {
			raw := tc.bytes(t)
			if len(raw) > maxManagerRecoverySelectionBytes {
				t.Fatalf("%s exceeds the selection bound", tc.Name)
			}
			selection, err := DecodeManagerRecoverySelection(raw)
			if err != nil {
				t.Fatalf("%s (%s): %v", tc.Name, tc.Reason, err)
			}
			if selection.Handoff == nil {
				ordinary++
				if selection.Candidate.SettingsRevision != "" && tc.Name != "ordinary_with_settings_revision" {
					t.Fatalf("%s invented a settings revision", tc.Name)
				}
			} else {
				handoff++
				if selection.Handoff.SuccessorBuild != selection.Candidate.Build {
					t.Fatalf("%s bound a different successor", tc.Name)
				}
			}
			// The owner's own encoder must produce a frame the owner accepts, and
			// the decoded value must survive that round trip unchanged.
			encoded, err := json.Marshal(selection)
			if err != nil {
				t.Fatal(err)
			}
			roundTrip, err := DecodeManagerRecoverySelection(encoded)
			if err != nil || !reflect.DeepEqual(selection, roundTrip) {
				t.Fatalf("%s round trip changed shape: %v", tc.Name, err)
			}
		})
	}
	if ordinary == 0 || handoff == 0 {
		t.Fatalf("fixture does not cover both selection kinds: %d ordinary, %d handoff", ordinary, handoff)
	}

	for _, tc := range fixture.Invalid {
		t.Run("invalid/"+tc.Name, func(t *testing.T) {
			raw := tc.bytes(t)
			if _, err := DecodeManagerRecoverySelection(raw); err == nil {
				t.Fatalf("%s accepted (%s)", tc.Name, tc.Reason)
			} else if !errors.Is(err, ErrManagerSelectionInvalid) {
				t.Fatalf("%s error = %v, want the selection-invalid sentinel", tc.Name, err)
			}
		})
	}

	t.Run("oversized document is rejected", func(t *testing.T) {
		raw := bytes.Repeat([]byte(" "), maxManagerRecoverySelectionBytes+1)
		if _, err := DecodeManagerRecoverySelection(raw); !errors.Is(err, ErrManagerSelectionInvalid) {
			t.Fatalf("oversized selection error = %v", err)
		}
	})
}

// TestManagerRecoverySelectionOrdinaryKinds pins the two durable states that an
// ordinary selection must cover without new capability: an interrupted
// manager-owned registration and an active v1 journal that is not a handoff.
func TestManagerRecoverySelectionOrdinaryKinds(t *testing.T) {
	t.Run("pending registration selects an ordinary manager", func(t *testing.T) {
		paths := testRuntime(t)
		current := stageSelectionFixture(t, paths, selectionRouterFixture(t, "router-unsigned"), "0.1.0", actualCommit)
		store, err := NewJournalStore(paths.ManagerStatePath)
		if err != nil {
			t.Fatal(err)
		}
		base, err := store.MigrateV2(0)
		if err != nil {
			t.Fatal(err)
		}
		accepted, _, err := Reduce(base, AcceptCoordinationEvent{
			ExpectedRevision: base.Revision,
			Receipt:          lifecycle.CommandReceipt{ID: opA, RequestDigest: digestFor("register"), State: lifecycle.CommandStateAccepted},
			Method:           lifecycle.MethodRegisterCustom,
			Binding:          &lifecycle.CustomOperationBinding{Kind: "custom", SnapshotRef: opA, SnapshotSHA256: digestFor("snapshot"), SettingsRevision: 1},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := store.Save(base.Revision, accepted); err != nil {
			t.Fatal(err)
		}
		before, _ := selectionJournalBytes(t, paths)
		choice, err := SelectManagerRecovery(context.Background(), paths, "", current.Build.BuildID, managerFixtureTrust())
		if err != nil {
			t.Fatalf("selection refused a pending registration: %v", err)
		}
		if choice.Candidate.Build != current.Build || choice.Handoff != nil {
			t.Fatalf("selection = %+v, want the ordinary verified manager", choice.Candidate)
		}
		after, _ := selectionJournalBytes(t, paths)
		if !bytes.Equal(before, after) {
			t.Fatal("selection finished or rewrote the pending registration")
		}
	})

	t.Run("active v1 non-handoff journal keeps its original choice", func(t *testing.T) {
		paths := testRuntime(t)
		current := stageSelectionFixture(t, paths, selectionRouterFixture(t, "router-unsigned"), "0.1.0", actualCommit)
		store, err := NewJournalStore(paths.ManagerStatePath)
		if err != nil {
			t.Fatal(err)
		}
		// An active v1 non-handoff journal: one non-terminal idle-restart job and
		// its launch target, exactly what the original recovery rules handle.
		journal := testWaitingJournal()
		if err := store.Save(0, journal); err != nil {
			t.Fatal(err)
		}
		before, _ := selectionJournalBytes(t, paths)
		choice, err := SelectManagerRecovery(context.Background(), paths, "", current.Build.BuildID, managerFixtureTrust())
		if err != nil {
			t.Fatalf("selection refused an active v1 journal: %v", err)
		}
		if choice.Candidate.Build != current.Build || choice.Handoff != nil {
			t.Fatalf("selection = %+v, want the ordinary verified manager", choice.Candidate)
		}
		after, _ := selectionJournalBytes(t, paths)
		if !bytes.Equal(before, after) {
			t.Fatal("selection touched the active v1 journal")
		}
	})
}

// TestManagerRecoverySelectionColdAbsent pins the distinction between a genuinely
// absent journal and an existing v1 journal. Load reports both as v1 bytes, but a
// missing file is not a legacy recovery: it is an ordinary cold start, so the
// same v2 manager eligibility verification applies and an uneligible App never
// becomes a manager.
func TestManagerRecoverySelectionColdAbsent(t *testing.T) {
	maintenanceOnly := []string{lifecycle.CapabilityIdleStop, lifecycle.CapabilityActivate}

	t.Run("absence with a maintenance-only cache selects the compatible app", func(t *testing.T) {
		paths := testRuntime(t)
		if _, err := os.Stat(paths.ManagerStatePath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("fixture journal exists before the call: %v", err)
		}
		// The cached copy is a real private version copy, but it lacks the B₀
		// successor capability set. It must not become the manager chosen for an
		// absent journal.
		legacyApp := selectionAppFixtureWithCapabilities(t, selectionRouterFixture(t, "router-unsigned"),
			"0.1.0", actualCommit, maintenanceOnly)
		cached, err := coreruntime.Stage(context.Background(), coreruntime.AppSource{Path: legacyApp}, paths, managerFixtureTrust())
		if err != nil {
			t.Fatal(err)
		}
		if _, _, _, err := VerifyManagerCandidate(paths, cached.Path); err == nil {
			t.Fatal("fixture cache unexpectedly passes manager eligibility")
		}
		entries := versionEntries(t, paths)
		current := selectionAppFixture(t, selectionRouterFixture(t, "router-signed"), "0.1.0", actualCommit)
		choice, err := SelectManagerRecovery(context.Background(), paths, current, cached.Build.BuildID, managerFixtureTrust())
		if err != nil {
			t.Fatalf("cold selection refused the compatible App: %v", err)
		}
		if choice.Handoff != nil {
			t.Fatalf("cold selection carried a handoff: %+v", choice.Handoff)
		}
		if choice.Candidate.Build == cached.Build {
			t.Fatalf("cold selection reused the maintenance-only cached copy: %+v", choice.Candidate.Build)
		}
		verified, _, _, err := VerifyManagerCandidate(paths, choice.Candidate.Path)
		if err != nil {
			t.Fatalf("cold selection returned an ineligible manager: %v", err)
		}
		if verified.Build != choice.Candidate.Build || verified.Build.Version != "0.1.0" {
			t.Fatalf("cold selection = %+v, want the staged compatible App %+v", choice.Candidate.Build, verified.Build)
		}
		if got := versionEntries(t, paths); got != entries+1 {
			t.Fatalf("cold selection staged %d copies, want exactly the one current App", got-entries)
		}
		if _, err := os.Stat(paths.ManagerStatePath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("cold selection created durable journal state: %v", err)
		}
	})

	t.Run("absence with only an ineligible app is unavailable and creates no journal", func(t *testing.T) {
		paths := testRuntime(t)
		legacyApp := selectionAppFixtureWithCapabilities(t, selectionRouterFixture(t, "router-unsigned"),
			"0.1.0", actualCommit, maintenanceOnly)
		entries := versionEntries(t, paths)
		_, err := SelectManagerRecovery(context.Background(), paths, legacyApp, "", managerFixtureTrust())
		requireSelectionUnavailable(t, err)
		if _, statErr := os.Stat(paths.ManagerStatePath); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("an unavailable cold selection created a journal: %v", statErr)
		}
		// The official App staging already happened, but no manager was chosen and
		// nothing was written beyond that one staged copy.
		if got := versionEntries(t, paths); got != entries+1 {
			t.Fatalf("unavailable cold selection staged %d copies, want only the App copy", got-entries)
		}
	})

	t.Run("absence with an ineligible cache and no app is unavailable", func(t *testing.T) {
		paths := testRuntime(t)
		legacyApp := selectionAppFixtureWithCapabilities(t, selectionRouterFixture(t, "router-unsigned"),
			"0.1.0", actualCommit, maintenanceOnly)
		cached, err := coreruntime.Stage(context.Background(), coreruntime.AppSource{Path: legacyApp}, paths, managerFixtureTrust())
		if err != nil {
			t.Fatal(err)
		}
		entries := versionEntries(t, paths)
		_, err = SelectManagerRecovery(context.Background(), paths, "", cached.Build.BuildID, managerFixtureTrust())
		requireSelectionUnavailable(t, err)
		if got := versionEntries(t, paths); got != entries {
			t.Fatalf("an ineligible cache was still staged: %d -> %d", entries, got)
		}
		if _, statErr := os.Stat(paths.ManagerStatePath); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("an unavailable cold selection created a journal: %v", statErr)
		}
	})
}

// TestManagerRecoverySelectionValidateLayout pins the pure DTO layout contract:
// Validate itself enforces the existing fixed <versions>/<build-id>/router and
// sibling-manifest lexical layout, so a decoder-agnostic caller cannot accept a
// selection whose paths merely happen to end in the right components. It stays
// lexical: no filesystem identity is checked here.
func TestManagerRecoverySelectionValidateLayout(t *testing.T) {
	versions := "/Users/example/Library/Application Support/Sluice/runtime/versions"
	buildID := strings.Repeat("a", 40) + "-" + strings.Repeat("b", 64)
	build := lifecycle.Build{
		Version: "2.0.0", Commit: strings.Repeat("a", 40),
		CodeSHA256: strings.Repeat("c", 64), BinarySHA256: strings.Repeat("b", 64),
		BuildID: buildID,
	}
	base := func(root string) ManagerRecoverySelection {
		return ManagerRecoverySelection{
			SchemaVersion: ManagerRecoverySelectionSchemaVersion,
			Kind:          ManagerRecoverySelectionKind,
			Candidate: coreruntime.Candidate{
				CandidateID:  buildID,
				Path:         filepath.Join(root, buildID, "router"),
				ManifestPath: filepath.Join(root, buildID, platform.RuntimeManifestName),
				Build:        build,
				Formats:      actualFormats(),
				AutoEligible: true,
			},
		}
	}

	t.Run("the fixed versions layout is accepted", func(t *testing.T) {
		if err := base(versions).Validate(); err != nil {
			t.Fatalf("fixed layout = %v", err)
		}
	})

	t.Run("sibling manifest in the same version directory is accepted", func(t *testing.T) {
		selection := base(versions)
		if filepath.Dir(selection.Candidate.ManifestPath) != filepath.Dir(selection.Candidate.Path) {
			t.Fatal("fixture manifest is not the candidate sibling")
		}
		if err := selection.Validate(); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("valid non-ASCII and U+FFFD bytes stay valid", func(t *testing.T) {
		if err := base("/Users/example/应用-\ufffd-\U0001F600/runtime/versions").Validate(); err != nil {
			t.Fatalf("valid unicode path = %v", err)
		}
	})

	for _, tc := range []struct {
		name   string
		mutate func(*ManagerRecoverySelection)
	}{
		{"outside versions", func(s *ManagerRecoverySelection) {
			*s = base("/Users/example/arbitrary")
		}},
		{"versions parent renamed", func(s *ManagerRecoverySelection) {
			*s = base("/Users/example/Library/Application Support/Sluice/runtime/candidates")
		}},
		{"non-canonical dot segment", func(s *ManagerRecoverySelection) {
			selection := base(versions)
			selection.Candidate.Path = versions + "/./" + buildID + "/router"
			selection.Candidate.ManifestPath = versions + "/./" + buildID + "/" + platform.RuntimeManifestName
			s.Candidate = selection.Candidate
		}},
		{"non-canonical router file", func(s *ManagerRecoverySelection) {
			selection := base(versions)
			selection.Candidate.Path = versions + "/" + buildID + "/./router"
			s.Candidate = selection.Candidate
		}},
		{"directory not the build id", func(s *ManagerRecoverySelection) {
			selection := base(versions)
			selection.Candidate.Path = filepath.Join(versions, strings.Repeat("d", 40)+"-"+strings.Repeat("e", 64), "router")
			s.Candidate = selection.Candidate
		}},
		{"manifest outside the version directory", func(s *ManagerRecoverySelection) {
			s.Candidate.ManifestPath = filepath.Join(versions, platform.RuntimeManifestName)
		}},
		{"manifest non-canonical", func(s *ManagerRecoverySelection) {
			s.Candidate.ManifestPath = versions + "/" + buildID + "/./" + platform.RuntimeManifestName
		}},
		{"relative path", func(s *ManagerRecoverySelection) {
			s.Candidate.Path = filepath.Join(buildID, "router")
			s.Candidate.ManifestPath = filepath.Join(buildID, platform.RuntimeManifestName)
		}},
	} {
		t.Run("rejects "+tc.name, func(t *testing.T) {
			selection := base(versions)
			tc.mutate(&selection)
			if err := selection.Validate(); !errors.Is(err, ErrManagerSelectionInvalid) {
				t.Fatalf("%s = %v, want the selection-invalid sentinel", tc.name, err)
			}
		})
	}
}

// TestManagerRecoverySelectionDecodeUnicodeExact pins that the strict decoder
// returns the exact decoded path, so a valid non-ASCII path, U+FFFD and an
// escaped surrogate pair are never confused with the lossy replacements a plain
// encoding/json decode would produce.
func TestManagerRecoverySelectionDecodeUnicodeExact(t *testing.T) {
	fixture := loadSelectionFixture(t)
	var frame []byte
	for _, tc := range fixture.Accepted {
		if tc.Name == "ordinary_unicode_path" {
			frame = tc.bytes(t)
		}
	}
	if len(frame) == 0 {
		t.Fatal("fixture has no valid-unicode accepted frame")
	}
	selection, err := DecodeManagerRecoverySelection(frame)
	if err != nil {
		t.Fatalf("unicode frame = %v", err)
	}
	wantParent := "/Users/example/应用-\ufffd-\U0001F600/runtime/versions"
	if filepath.Dir(filepath.Dir(selection.Candidate.Path)) != wantParent {
		t.Fatalf("decoded parent = %q, want %q", filepath.Dir(filepath.Dir(selection.Candidate.Path)), wantParent)
	}
	if strings.Contains(selection.Candidate.Path, "\\ud83d") || strings.Count(selection.Candidate.Path, "\ufffd") != 1 {
		t.Fatalf("decoded path is not the exact scalar text: %q", selection.Candidate.Path)
	}
}

// TestManagerRecoverySelectionNoSource pins that a hint-free cold call with no
// verified cache and no App is unavailable rather than an arbitrary choice.
func TestManagerRecoverySelectionNoSource(t *testing.T) {
	paths := testRuntime(t)
	_, err := SelectManagerRecovery(context.Background(), paths, "", "", managerFixtureTrust())
	requireSelectionUnavailable(t, err)
	if _, statErr := os.Stat(paths.ManagerStatePath); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("a failed cold selection created a journal: %v", statErr)
	}
	if entries, readErr := os.ReadDir(paths.VersionsDir); readErr != nil || len(entries) != 0 {
		t.Fatalf("a failed cold selection staged a copy: %v %v", entries, readErr)
	}
}

// TestManagerRecoverySelectionLegacyModeVsV2 pins the mode split: any v1
// journal that is not an unfinished handoff keeps the original manager rule and
// needs no new capability, while a v2 journal refuses that build. Selection never
// migrates, so "no new capability" cannot become a v2 eligibility bypass.
func TestManagerRecoverySelectionLegacyModeVsV2(t *testing.T) {
	paths := testRuntime(t)
	legacyApp := selectionAppFixtureWithCapabilities(t, selectionRouterFixture(t, "router-unsigned"), "0.1.0", actualCommit,
		[]string{lifecycle.CapabilityIdleStop, lifecycle.CapabilityActivate})
	legacy, err := coreruntime.Stage(context.Background(), coreruntime.AppSource{Path: legacyApp}, paths, managerFixtureTrust())
	if err != nil {
		t.Fatal(err)
	}
	store, err := NewJournalStore(paths.ManagerStatePath)
	if err != nil {
		t.Fatal(err)
	}
	active := testWaitingJournal()
	if err := store.Save(0, active); err != nil {
		t.Fatal(err)
	}
	before, _ := selectionJournalBytes(t, paths)
	choice, err := SelectManagerRecovery(context.Background(), paths, "", legacy.Build.BuildID, managerFixtureTrust())
	if err != nil {
		t.Fatalf("v1 journal refused its original manager rule: %v", err)
	}
	if choice.Candidate.Build != legacy.Build || choice.Handoff != nil {
		t.Fatalf("v1 selection = %+v, want the legacy build %+v", choice.Candidate.Build, legacy.Build)
	}
	after, _ := selectionJournalBytes(t, paths)
	if !bytes.Equal(before, after) {
		t.Fatal("v1 selection rewrote or migrated the journal")
	}

	// The same build is not a v2 successor. A v2 journal must refuse it instead
	// of reusing the v1-mode choice.
	other := testRuntime(t)
	otherLegacy, err := coreruntime.Stage(context.Background(), coreruntime.AppSource{Path: legacyApp}, other, managerFixtureTrust())
	if err != nil {
		t.Fatal(err)
	}
	otherStore, err := NewJournalStore(other.ManagerStatePath)
	if err != nil {
		t.Fatal(err)
	}
	v2, err := otherStore.MigrateV2(0)
	if err != nil {
		t.Fatal(err)
	}
	// The v2 record names the real maintenance-only copy as its successor with
	// its actual manifest digest, so the only thing that can reject it is the
	// manager eligibility rule itself.
	realManifestSHA := digestOf(readManifestBytes(t, otherLegacy.ManifestPath))
	accepted, _, err := Reduce(v2, AcceptCoordinationEvent{
		ExpectedRevision: v2.Revision,
		Receipt:          lifecycle.CommandReceipt{ID: opA, RequestDigest: strings.Repeat("ab", 32), State: lifecycle.CommandStateAccepted},
		Method:           lifecycle.MethodHandoffManagerV2,
		Binding: &lifecycle.HandoffOperationBinding{
			Kind: "handoff", CandidateID: otherLegacy.Build.BuildID,
			SuccessorBuild: otherLegacy.Build, ManifestSHA256: realManifestSHA,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := otherStore.Save(v2.Revision, accepted); err != nil {
		t.Fatal(err)
	}
	if _, err := SelectManagerRecovery(context.Background(), other, legacyApp, otherLegacy.Build.BuildID, managerFixtureTrust()); !errors.Is(err, ErrManagerRecoveryUnavailable) {
		t.Fatalf("v2-mode selection accepted the maintenance-only build: %v", err)
	}
	if _, statErr := os.Stat(other.ManagerSocketPath); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("a refused v2 selection opened an endpoint: %v", statErr)
	}
}
