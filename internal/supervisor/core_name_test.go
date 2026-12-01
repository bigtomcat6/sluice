//go:build darwin

package supervisor

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"sluice/internal/coreruntime"
	"sluice/internal/lifecycle"
	"sluice/internal/platform"
)

func recordPaths(t *testing.T, build lifecycle.Build, name string) (string, string) {
	t.Helper()
	dir := filepath.Join("/tmp/router/runtime/versions", build.BuildID)
	return filepath.Join(dir, name), filepath.Join(dir, platform.RuntimeManifestName)
}

// TestJournalRecordsAcceptBothCoreNames pins historical-journal compatibility:
// records written before the rename keep the legacy basename and new records use
// the current one, while an unrelated executable name stays invalid.
func TestJournalRecordsAcceptBothCoreNames(t *testing.T) {
	for _, name := range []string{platform.CoreExecutableName, platform.LegacyCoreExecutableName} {
		t.Run(name, func(t *testing.T) {
			target := testTarget('a')
			path, manifestPath := recordPaths(t, target.Build, name)
			target.Path = path
			target.ManifestPath = manifestPath
			if err := target.Validate(); err != nil {
				t.Fatalf("target record: %v", err)
			}
			source := testSource()
			source.Path = path
			source.ManifestPath = manifestPath
			if err := source.Validate(); err != nil {
				t.Fatalf("source record: %v", err)
			}
			candidate := CandidateRecord{
				CandidateID: target.CandidateID, Path: path, ManifestPath: manifestPath,
				Build: target.Build, Formats: target.Formats, SourceBuildID: target.SourceBuildID,
				Source: target.Source, AutoEligible: target.AutoEligible,
			}
			if err := candidate.Validate(); err != nil {
				t.Fatalf("candidate record: %v", err)
			}
		})
	}
	target := testTarget('a')
	target.Path, target.ManifestPath = recordPaths(t, target.Build, "router-old")
	if err := target.Validate(); err == nil {
		t.Fatal("accepted an unrelated executable name")
	}
}

// TestJournalStoreRoundTripsCurrentCoreName pins that this build writes new
// records with the current name and can read them back unchanged.
func TestJournalStoreRoundTripsCurrentCoreName(t *testing.T) {
	store, _ := newJournalTestStore(t)
	journal := testWaitingJournal()
	targetPath, targetManifestPath := recordPaths(t, journal.Job.Target.Build, platform.CoreExecutableName)
	journal.Job.Target.Path = targetPath
	journal.Job.Target.ManifestPath = targetManifestPath
	previousPath, previousManifestPath := recordPaths(t, journal.PreviousVersion.Build, platform.CoreExecutableName)
	journal.PreviousVersion.Path = previousPath
	journal.PreviousVersion.ManifestPath = previousManifestPath
	if err := store.Save(0, journal); err != nil {
		t.Fatal(err)
	}
	loaded, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Job == nil || loaded.Job.Target.Path != targetPath || loaded.Job.Target.ManifestPath != targetManifestPath {
		t.Fatalf("target round trip = %+v", loaded.Job)
	}
	if loaded.PreviousVersion == nil || loaded.PreviousVersion.Path != previousPath {
		t.Fatalf("previous round trip = %+v", loaded.PreviousVersion)
	}
}

// TestManagerRecoverySelectionValidateAcceptsCurrentName pins the pure layout
// contract for the new published name; the legacy name remains covered by the
// existing layout table.
func TestManagerRecoverySelectionValidateAcceptsCurrentName(t *testing.T) {
	build := testBuild('a')
	versions := "/Users/example/Library/Application Support/Sluice/runtime/versions"
	selection := ManagerRecoverySelection{
		SchemaVersion: ManagerRecoverySelectionSchemaVersion,
		Kind:          ManagerRecoverySelectionKind,
		Candidate: coreruntimeCandidateForTest(
			filepath.Join(versions, build.BuildID, platform.CoreExecutableName),
			filepath.Join(versions, build.BuildID, platform.RuntimeManifestName),
			build,
		),
	}
	if err := selection.Validate(); err != nil {
		t.Fatalf("current layout: %v", err)
	}
}

// TestSuccessorArgvResolvesPublishedCoreName pins that the exit path builds the
// argv from the payload actually published in the frozen version directory.
func TestSuccessorArgvResolvesPublishedCoreName(t *testing.T) {
	paths := testRuntime(t)
	build := testBuild(4)
	versionDir := filepath.Join(paths.VersionsDir, build.BuildID)
	if err := platform.EnsurePrivateDir(versionDir); err != nil {
		t.Fatal(err)
	}
	binding := HandoffBinding{
		OperationID: opA, RequestDigest: digestFor("argv-name"), AcceptedRevision: 42,
		SuccessorBuild: build, ManifestSHA256: digestFor("manifest-name"),
	}
	write := func(name string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(versionDir, name), []byte("#!/bin/sh\n"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	wantArg := func(name string) {
		t.Helper()
		args, err := SuccessorArgv(paths, binding, true)
		if err != nil {
			t.Fatal(err)
		}
		if args[0] != filepath.Join(versionDir, name) {
			t.Fatalf("argv[0] = %q, want %q", args[0], filepath.Join(versionDir, name))
		}
	}

	write(platform.CoreExecutableName)
	wantArg(platform.CoreExecutableName)
	if err := os.Remove(filepath.Join(versionDir, platform.CoreExecutableName)); err != nil {
		t.Fatal(err)
	}
	write(platform.LegacyCoreExecutableName)
	wantArg(platform.LegacyCoreExecutableName)
	write(platform.CoreExecutableName)
	if _, err := SuccessorArgv(paths, binding, true); err == nil {
		t.Fatal("ambiguous version produced a successor argv")
	}
}

// TestVerifyManagerCandidateAcceptsHistoricalCoreName pins manager eligibility
// for a copy published before the rename and rejects a directory holding both.
func TestVerifyManagerCandidateAcceptsHistoricalCoreName(t *testing.T) {
	paths := testRuntime(t)
	candidate := stageManagerFixture(t, paths, managerFixtureCapabilities())
	if filepath.Base(candidate.Path) != platform.CoreExecutableName {
		t.Fatalf("staged core name = %q", filepath.Base(candidate.Path))
	}
	if _, _, _, err := VerifyManagerCandidate(paths, candidate.Path); err != nil {
		t.Fatalf("current copy: %v", err)
	}
	legacy := filepath.Join(filepath.Dir(candidate.Path), platform.LegacyCoreExecutableName)
	if err := os.Rename(candidate.Path, legacy); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := VerifyManagerCandidate(paths, legacy); err != nil {
		t.Fatalf("historical copy: %v", err)
	}
	if _, _, _, err := VerifyManagerCandidate(paths, candidate.Path); err == nil {
		t.Fatal("accepted the missing current name")
	}
	raw, err := os.ReadFile(legacy)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(candidate.Path, raw, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := VerifyManagerCandidate(paths, legacy); err == nil {
		t.Fatal("accepted a version holding both core names")
	}
	if _, _, _, err := VerifyManagerCandidate(paths, candidate.Path); err == nil {
		t.Fatal("accepted a version holding both core names by its current name")
	}
}

// TestSelectManagerRecoveryV1JournalUsesPublishedCopy pins the 0.1.19 cold-start
// shape: a v1 journal is read unchanged and the cached manager copy is located
// under whichever Core name that version directory actually publishes.
func TestSelectManagerRecoveryV1JournalUsesPublishedCopy(t *testing.T) {
	paths := testRuntime(t)
	candidate := stageSelectionFixture(t, paths, selectionRouterFixture(t, "router-unsigned"), "0.1.0", actualCommit)
	if filepath.Base(candidate.Path) != platform.CoreExecutableName {
		t.Fatalf("staged core name = %q", filepath.Base(candidate.Path))
	}
	store, err := NewJournalStore(paths.ManagerStatePath)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Save(0, testWaitingJournal()); err != nil {
		t.Fatal(err)
	}
	choice, err := SelectManagerRecovery(context.Background(), paths, "", candidate.Build.BuildID, managerFixtureTrust())
	if err != nil {
		t.Fatalf("v1 cold start with a current copy: %v", err)
	}
	if choice.Candidate.Path != candidate.Path || choice.Handoff != nil {
		t.Fatalf("selection = %+v, want the published current copy", choice)
	}

	legacy := filepath.Join(filepath.Dir(candidate.Path), platform.LegacyCoreExecutableName)
	if err := os.Rename(candidate.Path, legacy); err != nil {
		t.Fatal(err)
	}
	choice, err = SelectManagerRecovery(context.Background(), paths, "", candidate.Build.BuildID, managerFixtureTrust())
	if err != nil {
		t.Fatalf("v1 cold start with a historical copy: %v", err)
	}
	if choice.Candidate.Path != legacy || choice.Handoff != nil {
		t.Fatalf("selection = %+v, want the historical copy", choice)
	}
}

// TestSelectManagerRecoveryV1JournalRefusesHistoricalLayout pins the same
// execution decision on the ordinary v1 journal path. That path deliberately
// skips the v2 capability bar, but a retained pre-rename build still may not
// become the manager even though its copy stays cold-readable.
func TestSelectManagerRecoveryV1JournalRefusesHistoricalLayout(t *testing.T) {
	paths := testRuntime(t)
	raw, err := os.ReadFile(buildLegacyRouterFile(t))
	if err != nil {
		t.Fatal(err)
	}
	historical := stageSelectionFixture(t, paths, raw, "0.1.0", actualCommit)
	store, err := NewJournalStore(paths.ManagerStatePath)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Save(0, testWaitingJournal()); err != nil {
		t.Fatal(err)
	}
	if _, _, err := coreruntime.LoadCandidate(historical.Path); err != nil {
		t.Fatalf("historical manager copy is no longer readable: %v", err)
	}
	_, err = SelectManagerRecovery(context.Background(), paths, "", historical.Build.BuildID, managerFixtureTrust())
	requireSelectionUnavailable(t, err)
}

// TestRecoverySelectionRejectsAmbiguousPublishedCopy pins that two payload names
// in one version directory never select a manager.
func TestRecoverySelectionRejectsAmbiguousPublishedCopy(t *testing.T) {
	paths := testRuntime(t)
	candidate := stageSelectionFixture(t, paths, selectionRouterFixture(t, "router-unsigned"), "0.1.0", actualCommit)
	raw, err := os.ReadFile(candidate.Path)
	if err != nil {
		t.Fatal(err)
	}
	legacy := filepath.Join(filepath.Dir(candidate.Path), platform.LegacyCoreExecutableName)
	if err := os.WriteFile(legacy, raw, 0o700); err != nil {
		t.Fatal(err)
	}
	_, err = SelectManagerRecovery(context.Background(), paths, "", candidate.Build.BuildID, managerFixtureTrust())
	if !errors.Is(err, ErrManagerRecoveryUnavailable) {
		t.Fatalf("ambiguous cold start = %v", err)
	}
}

// coreruntimeCandidateForTest keeps this file's layout tests focused on the
// basename contract without duplicating Candidate construction at each call.
func coreruntimeCandidateForTest(path, manifestPath string, build lifecycle.Build) coreruntime.Candidate {
	return coreruntime.Candidate{
		CandidateID: build.BuildID, Path: path, ManifestPath: manifestPath,
		Build: build, Formats: actualFormats(), AutoEligible: true,
	}
}
