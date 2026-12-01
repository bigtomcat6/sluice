package app

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"sluice/internal/platform"
)

func TestSuperviseRejectsUnknownArguments(t *testing.T) {
	for _, args := range [][]string{
		{"supervise"},
		{"supervise", "bootstrap"},
		{"supervise", "bootstrap", "--source-app", "/tmp/app", "extra"},
		{"supervise", "register-custom", "--settings-file", "/tmp/settings", "--argv", "/bin/sh"},
		{"supervise", "describe", "extra"},
		{"supervise", "run", "--argv", "/bin/sh"},
		{"supervise", "run", "extra"},
	} {
		var stdout, stderr strings.Builder
		if code := runWithDeps(context.Background(), args, &stdout, &stderr, cliDeps{}); code == ExitSuccess {
			t.Fatalf("accepted %v", args)
		}
	}
}

const (
	testHandoffID     = "0123456789abcdef0123456789abcdef"
	testHandoffDigest = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
)

// handoffFlagProbe counts the effects that must never happen before the three
// handoff flags are accepted as one canonical binding.
type handoffFlagProbe struct {
	paths      int
	executable int
}

func handoffProbeDeps(probe *handoffFlagProbe, root string) cliDeps {
	paths := platform.RuntimePaths{
		Root:              root,
		VersionsDir:       filepath.Join(root, platform.VersionsDirName),
		LogsDir:           filepath.Join(root, platform.LogsDirName),
		ManagerLockPath:   filepath.Join(root, platform.ManagerLockName),
		ManagerSocketPath: filepath.Join(root, platform.ManagerSocketName),
		ManagerStatePath:  filepath.Join(root, platform.ManagerStateName),
		ManagerLogPath:    filepath.Join(root, platform.LogsDirName, platform.ManagerLogName),
	}
	return cliDeps{
		resolveRuntimePaths: func() (platform.RuntimePaths, error) {
			probe.paths++
			return paths, nil
		},
		managerExecutable: func() (string, error) {
			probe.executable++
			return os.Executable()
		},
	}
}

func TestSuperviseRunHandoffFlags(t *testing.T) {
	valid := []string{
		"--handoff-operation-id", testHandoffID,
		"--handoff-request-digest", testHandoffDigest,
		"--handoff-accepted-revision", "7",
	}
	cases := []struct {
		name string
		args []string
	}{
		{"partial operation id", []string{"--handoff-operation-id", testHandoffID}},
		{"partial digest", []string{"--handoff-request-digest", testHandoffDigest}},
		{"partial revision", []string{"--handoff-accepted-revision", "7"}},
		{"partial two", []string{"--handoff-operation-id", testHandoffID, "--handoff-request-digest", testHandoffDigest}},
		{"explicit empty values", []string{"--handoff-operation-id=", "--handoff-request-digest=", "--handoff-accepted-revision="}},
		{"separate empty value", []string{"--handoff-operation-id", "", "--handoff-request-digest", testHandoffDigest, "--handoff-accepted-revision", "7"}},
		{"empty digest", []string{"--handoff-operation-id", testHandoffID, "--handoff-request-digest=", "--handoff-accepted-revision", "7"}},
		{"duplicate operation id", append(append([]string{}, valid...), "--handoff-operation-id", testHandoffID)},
		{"duplicate mixed single dash", append(append([]string{}, valid...), "-handoff-accepted-revision", "7")},
		{"duplicate digest", append(append([]string{}, valid...), "--handoff-request-digest", testHandoffDigest)},
		{"duplicate revision", append(append([]string{}, valid...), "--handoff-accepted-revision", "8")},
		{"unknown handoff flag", append(append([]string{}, valid...), "--handoff-build", strings.Repeat("a", 64))},
		{"trailing argument", append(append([]string{}, valid...), "extra")},
		{"duplicate test runtime root", []string{"--test-runtime-root", t.TempDir(), "--test-runtime-root", t.TempDir(), "--handoff-operation-id", testHandoffID, "--handoff-request-digest", testHandoffDigest, "--handoff-accepted-revision", "7"}},
		{"missing value at end", []string{"--handoff-operation-id", testHandoffID, "--handoff-request-digest", testHandoffDigest, "--handoff-accepted-revision"}},
		{"double dash trailing", append(append([]string{}, valid...), "--", "extra")},
		{"bare dash", append(append([]string{}, valid...), "-")},
		{"uppercase operation id", []string{"--handoff-operation-id", strings.ToUpper(testHandoffID), "--handoff-request-digest", testHandoffDigest, "--handoff-accepted-revision", "7"}},
		{"short operation id", []string{"--handoff-operation-id", testHandoffID[:31], "--handoff-request-digest", testHandoffDigest, "--handoff-accepted-revision", "7"}},
		{"non-hex operation id", []string{"--handoff-operation-id", strings.Repeat("g", 32), "--handoff-request-digest", testHandoffDigest, "--handoff-accepted-revision", "7"}},
		{"uppercase digest", []string{"--handoff-operation-id", testHandoffID, "--handoff-request-digest", strings.ToUpper(testHandoffDigest), "--handoff-accepted-revision", "7"}},
		{"short digest", []string{"--handoff-operation-id", testHandoffID, "--handoff-request-digest", testHandoffDigest[:63], "--handoff-accepted-revision", "7"}},
		{"non-hex digest", []string{"--handoff-operation-id", testHandoffID, "--handoff-request-digest", strings.Repeat("z", 64), "--handoff-accepted-revision", "7"}},
		{"revision leading zero", []string{"--handoff-operation-id", testHandoffID, "--handoff-request-digest", testHandoffDigest, "--handoff-accepted-revision", "07"}},
		{"revision negative", []string{"--handoff-operation-id", testHandoffID, "--handoff-request-digest", testHandoffDigest, "--handoff-accepted-revision", "-1"}},
		{"revision plus sign", []string{"--handoff-operation-id", testHandoffID, "--handoff-request-digest", testHandoffDigest, "--handoff-accepted-revision", "+1"}},
		{"revision overflow", []string{"--handoff-operation-id", testHandoffID, "--handoff-request-digest", testHandoffDigest, "--handoff-accepted-revision", "18446744073709551616"}},
		{"revision non-numeric", []string{"--handoff-operation-id", testHandoffID, "--handoff-request-digest", testHandoffDigest, "--handoff-accepted-revision", "1a"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			var probe handoffFlagProbe
			deps := handoffProbeDeps(&probe, root)
			var stdout, stderr strings.Builder
			args := append([]string{"supervise", "run"}, tc.args...)
			if code := runWithDeps(context.Background(), args, &stdout, &stderr, deps); code != ExitInput {
				t.Fatalf("exit %d stderr %q, want input rejection", code, stderr.String())
			}
			if probe.paths != 0 || probe.executable != 0 {
				t.Fatalf("invalid flags reached runtime effects: %+v", probe)
			}
			if stdout.Len() != 0 {
				t.Fatalf("invalid flags wrote stdout: %q", stdout.String())
			}
			entries, err := os.ReadDir(root)
			if err != nil {
				t.Fatal(err)
			}
			if len(entries) != 0 {
				t.Fatalf("invalid flags created runtime entries: %v", entries)
			}
		})
	}
}

func TestSuperviseRunHandoffFlagsReachVerificationOnlyWhenCanonical(t *testing.T) {
	root := t.TempDir()
	var probe handoffFlagProbe
	deps := handoffProbeDeps(&probe, root)
	var stdout, stderr strings.Builder
	code := runWithDeps(context.Background(), []string{
		"supervise", "run",
		"--handoff-operation-id", testHandoffID,
		"--handoff-request-digest", testHandoffDigest,
		"--handoff-accepted-revision", "7",
	}, &stdout, &stderr, deps)
	if code != ExitInput || !strings.Contains(stderr.String(), "verified private version copy") {
		t.Fatalf("canonical flags = exit %d stderr %q", code, stderr.String())
	}
	if probe.paths != 1 || probe.executable != 1 {
		t.Fatalf("canonical flags did not reach exactly one verification: %+v", probe)
	}
	if stdout.Len() != 0 {
		t.Fatalf("rejected manager wrote stdout: %q", stdout.String())
	}
}

func TestSuperviseRunRejectsUnverifiedExecutable(t *testing.T) {
	root := t.TempDir()
	paths := platform.RuntimePaths{
		Root:              root,
		VersionsDir:       filepath.Join(root, platform.VersionsDirName),
		LogsDir:           filepath.Join(root, platform.LogsDirName),
		ManagerLockPath:   filepath.Join(root, platform.ManagerLockName),
		ManagerSocketPath: filepath.Join(root, platform.ManagerSocketName),
		ManagerStatePath:  filepath.Join(root, platform.ManagerStateName),
		ManagerLogPath:    filepath.Join(root, platform.LogsDirName, platform.ManagerLogName),
	}
	deps := cliDeps{
		resolveRuntimePaths: func() (platform.RuntimePaths, error) { return paths, nil },
		managerExecutable:   os.Executable,
	}
	var stdout, stderr strings.Builder
	code := runWithDeps(context.Background(), []string{"supervise", "run"}, &stdout, &stderr, deps)
	if code == ExitSuccess || !strings.Contains(stderr.String(), "verified private version copy") {
		t.Fatalf("unverified manager executable = exit %d stderr %q", code, stderr.String())
	}
	if stdout.Len() != 0 {
		t.Fatalf("unverified manager wrote output: %q", stdout.String())
	}
}
