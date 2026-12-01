package app

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"sluice/internal/platform"
)

// migrationRecorder counts the production migration hook and records whether
// any default root existed when it ran. A valid root-creating command must call
// it before its first mkdir; every other command must not call it at all.
type migrationRecorder struct {
	calls       int
	rootExisted bool
}

func newMigrationRecorder(t *testing.T, defaults platform.Paths) (*migrationRecorder, cliDeps) {
	t.Helper()
	recorder := &migrationRecorder{}
	deps := productionCLIDeps()
	deps.migrateLegacyPaths = func(context.Context) error {
		recorder.calls++
		recorder.rootExisted = false
		legacy, err := platform.LegacyDefaultPaths()
		if err != nil {
			t.Errorf("legacy defaults unavailable in recorder: %v", err)
			return nil
		}
		legacyLayout := platform.LayoutFor(legacy)
		currentLayout := platform.LayoutFor(defaults)
		for _, dir := range []string{legacyLayout.UserRoot, legacyLayout.StateRoot, currentLayout.UserRoot, currentLayout.StateRoot} {
			if _, err := os.Lstat(dir); err == nil {
				recorder.rootExisted = true
			}
		}
		return nil
	}
	return recorder, deps
}

func runTriggerCommand(t *testing.T, deps cliDeps, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	var out, errOut bytes.Buffer
	code = runWithDeps(context.Background(), args, &out, &errOut, deps)
	return code, out.String(), errOut.String()
}

func defaultTestPaths(t *testing.T) platform.Paths {
	t.Helper()
	paths, err := platform.DefaultPaths()
	if err != nil {
		t.Fatal(err)
	}
	return paths
}

func TestMigrationRunsAfterSyntaxValidationBeforeRootCreation(t *testing.T) {
	valid := []struct {
		name string
		args []string
	}{
		{name: "init", args: []string{"init"}},
		{name: "migrate", args: []string{"migrate"}},
		{name: "serve", args: []string{"serve"}},
		{name: "supervise bootstrap", args: []string{"supervise", "bootstrap", "--source-app", "/nonexistent/ModelRouter.app"}},
		{name: "supervise run", args: []string{"supervise", "run"}},
	}
	for _, tc := range valid {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			isolateTestHome(t, root)
			t.Setenv("ROUTER_TEST_INSTANCE", "")
			t.Setenv("ROUTER_TEST_RUNTIME_ROOT", "")
			defaults := defaultTestPaths(t)
			recorder, deps := newMigrationRecorder(t, defaults)
			deps.resolveRuntimePaths = func() (platform.RuntimePaths, error) {
				return platform.RuntimePaths{Root: filepath.Join(root, "runtime")}, nil
			}
			code, _, stderr := runTriggerCommand(t, deps, tc.args...)
			t.Logf("%s exit %d: %s", tc.name, code, stderr)
			if recorder.calls != 1 {
				t.Fatalf("%s migration calls = %d, want 1 (exit %d, stderr %q)", tc.name, recorder.calls, code, stderr)
			}
			if recorder.rootExisted {
				t.Fatalf("%s created a default root before the migration hook", tc.name)
			}
		})
	}

	invalid := []struct {
		name string
		args []string
	}{
		{name: "init trailing argument", args: []string{"init", "--state-dir", "/tmp/not-a-flag"}},
		{name: "serve unknown flag", args: []string{"serve", "--unknown"}},
		{name: "serve trailing argument", args: []string{"serve", "extra"}},
		{name: "migrate trailing argument", args: []string{"migrate", "extra"}},
		{name: "bootstrap unknown flag", args: []string{"supervise", "bootstrap", "--unknown"}},
		{name: "bootstrap trailing argument", args: []string{"supervise", "bootstrap", "extra"}},
		{name: "run unknown flag", args: []string{"supervise", "run", "--unknown"}},
		{name: "run trailing argument", args: []string{"supervise", "run", "extra"}},
		{name: "migration preflight argument", args: []string{"supervise", "migration-preflight", "extra"}},
	}
	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			isolateTestHome(t, root)
			t.Setenv("ROUTER_TEST_INSTANCE", "")
			t.Setenv("ROUTER_TEST_RUNTIME_ROOT", "")
			defaults := defaultTestPaths(t)
			recorder, deps := newMigrationRecorder(t, defaults)
			code, _, stderr := runTriggerCommand(t, deps, tc.args...)
			if code != ExitInput {
				t.Fatalf("%s exit = %d, want %d (stderr %q)", tc.name, code, ExitInput, stderr)
			}
			if recorder.calls != 0 {
				t.Fatalf("%s ran the migration before rejecting its arguments", tc.name)
			}
			assertNoDefaultRoots(t, defaults)
		})
	}
}

func TestReadOnlyCommandsRunNoMigrationOrRootCreation(t *testing.T) {
	cases := []struct {
		name string
		args []string
	}{
		{name: "version", args: []string{"version"}},
		{name: "help", args: []string{"help"}},
		{name: "status", args: []string{"status"}},
		{name: "status json", args: []string{"status", "--json"}},
		{name: "doctor", args: []string{"doctor"}},
		{name: "config check", args: []string{"config", "check"}},
		{name: "integrate print", args: []string{"integrate", "opencode", "--print"}},
		{name: "use", args: []string{"use", "account"}},
		{name: "stop", args: []string{"stop"}},
		{name: "provider list", args: []string{"provider", "list"}},
		{name: "supervise describe", args: []string{"supervise", "describe"}},
		{name: "supervise migration-preflight", args: []string{"supervise", "migration-preflight"}},
		{name: "register custom", args: []string{"supervise", "register-custom", "--settings-file", "/nonexistent/settings.json"}},
		{name: "unknown command", args: []string{"not-a-command"}},
		{name: "status unknown flag", args: []string{"status", "--unknown"}},
		{name: "doctor unknown flag", args: []string{"doctor", "--unknown"}},
		{name: "config unknown subcommand", args: []string{"config", "unknown"}},
		{name: "integrate unknown flag", args: []string{"integrate", "opencode", "--unknown"}},
		{name: "use invalid account", args: []string{"use", "not an account"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			isolateTestHome(t, root)
			t.Setenv("ROUTER_TEST_INSTANCE", "")
			t.Setenv("ROUTER_TEST_RUNTIME_ROOT", "")
			defaults := defaultTestPaths(t)
			recorder, deps := newMigrationRecorder(t, defaults)
			code, stdout, stderr := runTriggerCommand(t, deps, tc.args...)
			if recorder.calls != 0 {
				t.Fatalf("%s triggered the directory migration", tc.name)
			}
			if tc.name == "stop" && (code != ExitSuccess || !strings.Contains(stdout, "没有在运行的 Core")) {
				t.Fatalf("stop = %d, out %q, err %q", code, stdout, stderr)
			}
			assertNoDefaultRoots(t, defaults)
			logs, err := platform.DefaultLogsRoot()
			if err != nil {
				t.Fatal(err)
			}
			if logs != "" {
				if _, err := os.Lstat(logs); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("%s created the default log root: %v", tc.name, err)
				}
			}
		})
	}
}

func assertNoDefaultRoots(t *testing.T, defaults platform.Paths) {
	t.Helper()
	layout := platform.LayoutFor(defaults)
	for _, dir := range []string{layout.ConfigRoot, layout.StateRoot, layout.UserRoot, layout.StateDir} {
		if dir == "" {
			continue
		}
		if _, err := os.Lstat(dir); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("default root %q was created: %v", dir, err)
		}
	}
}

func TestMigrationFailureStopsRootCreationBeforeCommand(t *testing.T) {
	for _, args := range [][]string{{"init"}, {"migrate"}, {"serve"}} {
		name := args[0]
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			isolateTestHome(t, root)
			t.Setenv("ROUTER_TEST_INSTANCE", "")
			t.Setenv("ROUTER_TEST_RUNTIME_ROOT", "")
			defaults := defaultTestPaths(t)
			calls := 0
			deps := productionCLIDeps()
			deps.migrateLegacyPaths = func(context.Context) error {
				calls++
				return &platform.Error{Code: platform.CodeMigrationConflict, Detail: "test conflict"}
			}
			code, _, stderr := runTriggerCommand(t, deps, args...)
			if code != ExitUnavailable || calls != 1 {
				t.Fatalf("%s exit = %d, calls = %d, stderr = %q", name, code, calls, stderr)
			}
			if !strings.Contains(stderr, platform.CodeMigrationConflict) {
				t.Fatalf("%s stderr = %q", name, stderr)
			}
			assertNoDefaultRoots(t, defaults)
		})
	}
}

func TestRootCreatingCommandsRequireBothExplicitPathsOrNone(t *testing.T) {
	for _, command := range []string{"init", "serve", "migrate"} {
		t.Run(command+" single sided", func(t *testing.T) {
			for _, args := range [][]string{
				{"--config", filepath.Join(t.TempDir(), "custom.toml"), command},
				{"--state-dir", filepath.Join(t.TempDir(), "custom-state"), command},
			} {
				root := t.TempDir()
				isolateTestHome(t, root)
				t.Setenv("ROUTER_TEST_INSTANCE", "")
				t.Setenv("ROUTER_TEST_RUNTIME_ROOT", "")
				defaults := defaultTestPaths(t)
				recorder, deps := newMigrationRecorder(t, defaults)
				code, _, stderr := runTriggerCommand(t, deps, args...)
				if code != ExitInput || recorder.calls != 0 {
					t.Fatalf("%s single-sided flags: exit = %d, calls = %d, stderr = %q", command, code, recorder.calls, stderr)
				}
				if !strings.Contains(stderr, "together") {
					t.Fatalf("%s single-sided flags stderr = %q", command, stderr)
				}
				assertNoDefaultRoots(t, defaults)
			}
		})

		t.Run(command+" explicit paths do not migrate", func(t *testing.T) {
			root := t.TempDir()
			isolateTestHome(t, root)
			t.Setenv("ROUTER_TEST_INSTANCE", "")
			t.Setenv("ROUTER_TEST_RUNTIME_ROOT", "")
			defaults := defaultTestPaths(t)
			recorder, deps := newMigrationRecorder(t, defaults)
			customConfig := filepath.Join(root, "custom", "config.toml")
			customState := filepath.Join(root, "custom", "state")
			_, _, stderr := runTriggerCommand(t, deps, "--config", customConfig, "--state-dir", customState, command)
			if recorder.calls != 0 {
				t.Fatalf("%s with explicit paths ran the directory migration", command)
			}
			if strings.Contains(stderr, "legacy ModelRouter directory") {
				t.Fatalf("%s refused without a pending legacy root: %s", command, stderr)
			}
			legacy, err := platform.LegacyDefaultPaths()
			if err != nil {
				t.Fatal(err)
			}
			if _, err := os.Lstat(platform.LayoutFor(legacy).UserRoot); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("%s created the legacy default root: %v", command, err)
			}
		})

		t.Run(command+" explicit paths refuse a pending legacy data root", func(t *testing.T) {
			root := t.TempDir()
			isolateTestHome(t, root)
			t.Setenv("ROUTER_TEST_INSTANCE", "")
			t.Setenv("ROUTER_TEST_RUNTIME_ROOT", "")
			defaults := defaultTestPaths(t)
			legacy, err := platform.LegacyDefaultPaths()
			if err != nil {
				t.Fatal(err)
			}
			legacyLayout := platform.LayoutFor(legacy)
			currentLayout := platform.LayoutFor(defaults)
			if err := platform.EnsurePrivateDir(legacyLayout.UserRoot); err != nil {
				t.Fatal(err)
			}
			writeMigrationFile(t, filepath.Join(legacyLayout.UserRoot, "legacy-marker"), []byte("legacy"))
			recorder, deps := newMigrationRecorder(t, defaults)
			customConfig := filepath.Join(root, "custom", "config.toml")
			customState := filepath.Join(root, "custom", "state")
			code, _, stderr := runTriggerCommand(t, deps, "--config", customConfig, "--state-dir", customState, command)
			if code != ExitUnavailable || recorder.calls != 0 {
				t.Fatalf("%s pending legacy root: exit = %d, calls = %d, stderr = %q", command, code, recorder.calls, stderr)
			}
			if !strings.Contains(stderr, "legacy ModelRouter directory") {
				t.Fatalf("%s pending legacy root stderr = %q", command, stderr)
			}
			// Refusing must leave both the pending legacy root and the absent
			// current default root untouched, and must not create the custom
			// config the command would otherwise write.
			if _, err := os.Lstat(currentLayout.UserRoot); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("%s created the current default root while refusing: %v", command, err)
			}
			if raw, err := os.ReadFile(filepath.Join(legacyLayout.UserRoot, "legacy-marker")); err != nil || string(raw) != "legacy" {
				t.Fatalf("%s changed the pending legacy root: %q, %v", command, raw, err)
			}
			if _, err := os.Lstat(customConfig); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("%s created the custom config while refusing: %v", command, err)
			}
		})

		t.Run(command+" explicit paths ignore a legacy log root only", func(t *testing.T) {
			logs, err := platform.LegacyDefaultLogsRoot()
			if err != nil {
				t.Fatal(err)
			}
			if logs == "" {
				t.Skip("this platform keeps logs inside the data roots")
			}
			root := t.TempDir()
			isolateTestHome(t, root)
			t.Setenv("ROUTER_TEST_INSTANCE", "")
			t.Setenv("ROUTER_TEST_RUNTIME_ROOT", "")
			defaults := defaultTestPaths(t)
			if err := platform.EnsurePrivateDir(logs); err != nil {
				t.Fatal(err)
			}
			writeMigrationFile(t, filepath.Join(logs, "core.log"), []byte("legacy log"))
			recorder, deps := newMigrationRecorder(t, defaults)
			customConfig := filepath.Join(root, "custom", "config.toml")
			customState := filepath.Join(root, "custom", "state")
			_, _, stderr := runTriggerCommand(t, deps, "--config", customConfig, "--state-dir", customState, command)
			if recorder.calls != 0 {
				t.Fatalf("%s with explicit paths ran the directory migration", command)
			}
			if strings.Contains(stderr, "legacy ModelRouter directory") {
				t.Fatalf("%s refused on a log-only legacy root: %s", command, stderr)
			}
			if raw, err := os.ReadFile(filepath.Join(logs, "core.log")); err != nil || string(raw) != "legacy log" {
				t.Fatalf("%s moved the legacy log root: %q, %v", command, raw, err)
			}
		})
	}
}

func TestStopInspectsOnlyExistingDefaultRoots(t *testing.T) {
	t.Run("legacy root with stale identity", func(t *testing.T) {
		root := t.TempDir()
		isolateTestHome(t, root)
		t.Setenv("ROUTER_TEST_INSTANCE", "")
		legacy, err := platform.LegacyDefaultPaths()
		if err != nil {
			t.Fatal(err)
		}
		current, err := platform.DefaultPaths()
		if err != nil {
			t.Fatal(err)
		}
		legacyLayout := platform.LayoutFor(legacy)
		currentLayout := platform.LayoutFor(current)
		if err := platform.EnsurePrivateDir(legacyLayout.UserRoot); err != nil {
			t.Fatal(err)
		}
		rawRelease, err := platform.AcquireUserLockAt(legacyLayout.UserRoot)
		if err != nil {
			t.Fatal(err)
		}
		defer rawRelease()
		var stdout, stderr bytes.Buffer
		code := Run(context.Background(), []string{"stop"}, &stdout, &stderr)
		if code != ExitUnavailable || !strings.Contains(stderr.String(), "identity unavailable") {
			t.Fatalf("legacy stop = %d, out=%q, err=%q", code, stdout.String(), stderr.String())
		}
		if _, err := os.Lstat(currentLayout.UserRoot); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("stop created the current root: %v", err)
		}
		if _, err := os.Lstat(legacyLayout.UserRoot); err != nil {
			t.Fatalf("stop removed the legacy root: %v", err)
		}
	})

	t.Run("both roots conflict", func(t *testing.T) {
		root := t.TempDir()
		isolateTestHome(t, root)
		t.Setenv("ROUTER_TEST_INSTANCE", "")
		legacy, err := platform.LegacyDefaultPaths()
		if err != nil {
			t.Fatal(err)
		}
		current, err := platform.DefaultPaths()
		if err != nil {
			t.Fatal(err)
		}
		legacyLayout := platform.LayoutFor(legacy)
		currentLayout := platform.LayoutFor(current)
		for _, dir := range []string{legacyLayout.UserRoot, currentLayout.UserRoot} {
			if err := platform.EnsurePrivateDir(dir); err != nil {
				t.Fatal(err)
			}
		}
		var stdout, stderr bytes.Buffer
		code := Run(context.Background(), []string{"stop"}, &stdout, &stderr)
		if code != ExitUnavailable || !strings.Contains(stderr.String(), "conflict") {
			t.Fatalf("both-root stop = %d, out=%q, err=%q", code, stdout.String(), stderr.String())
		}
		for _, dir := range []string{legacyLayout.UserRoot, currentLayout.UserRoot} {
			if info, err := os.Lstat(dir); err != nil || !info.IsDir() {
				t.Fatalf("stop changed existing root %q: %v, %v", dir, info, err)
			}
		}
	})

	t.Run("no root", func(t *testing.T) {
		root := t.TempDir()
		isolateTestHome(t, root)
		t.Setenv("ROUTER_TEST_INSTANCE", "")
		var stdout, stderr bytes.Buffer
		code := Run(context.Background(), []string{"stop"}, &stdout, &stderr)
		if code != ExitSuccess || strings.TrimSpace(stdout.String()) != "没有在运行的 Core" {
			t.Fatalf("empty stop = %d, out=%q, err=%q", code, stdout.String(), stderr.String())
		}
		current, err := platform.DefaultPaths()
		if err != nil {
			t.Fatal(err)
		}
		layout := platform.LayoutFor(current)
		if _, err := os.Lstat(layout.UserRoot); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("empty stop created the current root: %v", err)
		}
	})
}
