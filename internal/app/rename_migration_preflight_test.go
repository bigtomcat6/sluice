package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"sluice/internal/lifecycle"
	"sluice/internal/platform"
)

// migrationPreflightTestHome keeps the derived manager socket path short while
// TMPDIR itself may be arbitrarily deep (and a symlink on macOS). The preflight
// must never need a temporary directory of its own.
func migrationPreflightTestHome(t *testing.T) string {
	t.Helper()
	base := os.TempDir()
	if runtime.GOOS == "darwin" {
		base = "/private/tmp"
	}
	home, err := os.MkdirTemp(base, "mrpf")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(home) })
	return home
}

func migrationPreflightTestLayouts(t *testing.T) (legacy, current platform.AppLayout, guiSettings string) {
	t.Helper()
	legacyPaths, err := platform.LegacyDefaultPaths()
	if err != nil {
		t.Fatal(err)
	}
	currentPaths, err := platform.DefaultPaths()
	if err != nil {
		t.Fatal(err)
	}
	legacy = platform.LayoutFor(legacyPaths)
	if legacy.LogRoot, err = platform.LegacyDefaultLogsRoot(); err != nil {
		t.Fatal(err)
	}
	current = platform.LayoutFor(currentPaths)
	if current.LogRoot, err = platform.DefaultLogsRoot(); err != nil {
		t.Fatal(err)
	}
	if guiSettings, err = platform.DefaultGUISettingsPath(); err != nil {
		t.Fatal(err)
	}
	return legacy, current, guiSettings
}

type migrationSnapshotEntry struct {
	mode    os.FileMode
	size    int64
	modTime time.Time
}

// migrationSnapshot records only stable metadata. The preflight is allowed to
// open, read and stat objects; atime changes are not writes.
func migrationSnapshot(t *testing.T, root string) map[string]migrationSnapshotEntry {
	t.Helper()
	snapshot := make(map[string]migrationSnapshotEntry)
	err := filepath.WalkDir(root, func(path string, _ os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		snapshot[rel] = migrationSnapshotEntry{mode: info.Mode(), size: info.Size(), modTime: info.ModTime()}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return snapshot
}

func requireMigrationSnapshot(t *testing.T, before, after map[string]migrationSnapshotEntry) {
	t.Helper()
	if !reflect.DeepEqual(before, after) {
		for path := range after {
			if _, ok := before[path]; !ok {
				t.Errorf("preflight created %q", path)
			}
		}
		for path, entry := range before {
			if got, ok := after[path]; !ok {
				t.Errorf("preflight removed %q", path)
			} else if got != entry {
				t.Errorf("preflight changed %q: %+v -> %+v", path, entry, got)
			}
		}
	}
}

func TestMigrationPreflightCleanStateCreatesNothing(t *testing.T) {
	home := migrationPreflightTestHome(t)
	isolateTestHome(t, home)
	before := migrationSnapshot(t, home)

	receipt, err := migrationPreflight(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if receipt.SchemaVersion != migrationPreflightSchemaVersion || receipt.Kind != migrationPreflightKind {
		t.Fatalf("receipt envelope = %+v", receipt)
	}
	if receipt.Action != migrationPreflightNone || receipt.LegacyRuntime ||
		receipt.LegacyManagerLock != migrationLockAbsent ||
		receipt.LegacyManagerSocket || receipt.LegacyCoreRunning {
		t.Fatalf("clean receipt = %+v", receipt)
	}
	requireMigrationSnapshot(t, before, migrationSnapshot(t, home))
}

func TestMigrationPreflightCurrentOnlyStateCreatesNothing(t *testing.T) {
	home := migrationPreflightTestHome(t)
	isolateTestHome(t, home)
	_, current, guiSettings := migrationPreflightTestLayouts(t)
	ensureMigrationLayout(t, current)
	before := migrationSnapshot(t, home)

	receipt, err := migrationPreflight(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if receipt.Action != migrationPreflightNone || receipt.LegacyRuntime {
		t.Fatalf("current-only receipt = %+v", receipt)
	}
	requireMigrationSnapshot(t, before, migrationSnapshot(t, home))
	if _, err := os.Lstat(guiSettings); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("preflight created the GUI settings file: %v", err)
	}
}

func TestMigrationPreflightRejectsUnsafeLegacyShapesWithoutWrites(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("the independent runtime tree is macOS-only")
	}
	cases := []struct {
		name   string
		damage func(t *testing.T, legacy platform.AppLayout, outside string)
	}{
		{
			name: "application directory symlink",
			damage: func(t *testing.T, legacy platform.AppLayout, outside string) {
				container := filepath.Dir(legacy.StateRoot)
				moved := container + "-real"
				if err := os.Rename(container, moved); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(moved, container); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "deep ancestor symlink",
			damage: func(t *testing.T, legacy platform.AppLayout, outside string) {
				// Replace an ancestor above the application directory, so
				// neither derived root is itself a symlink but both resolve
				// through one. The preflight walks every component from the
				// volume root, exactly like the migration.
				container := filepath.Dir(filepath.Dir(legacy.StateRoot))
				moved := container + "-real"
				if err := os.Rename(container, moved); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(moved, container); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "state directory symlink",
			damage: func(t *testing.T, legacy platform.AppLayout, outside string) {
				if err := os.Remove(legacy.StateDir); err != nil {
					t.Fatal(err)
				}
				writeMigrationFile(t, filepath.Join(outside, "sentinel"), []byte("outside"))
				if err := os.Symlink(outside, legacy.StateDir); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "runtime versions symlink",
			damage: func(t *testing.T, legacy platform.AppLayout, outside string) {
				versions := filepath.Join(legacy.RuntimeRoot, platform.VersionsDirName)
				if err := os.Mkdir(versions, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.Remove(versions); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(outside, versions); err != nil {
					t.Fatal(err)
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			home := migrationPreflightTestHome(t)
			isolateTestHome(t, home)
			legacy, current, guiSettings := migrationPreflightTestLayouts(t)
			ensureMigrationLayout(t, legacy)
			outside := filepath.Join(home, "outside")
			if err := os.Mkdir(outside, 0o700); err != nil {
				t.Fatal(err)
			}
			tc.damage(t, legacy, outside)
			before := migrationSnapshot(t, home)

			_, err := migrationPreflightLayouts(context.Background(), runtime.GOOS, legacy, current, guiSettings)
			if code := migrationErrorCode(t, err); code != platform.CodeMigrationFailed {
				t.Fatalf("unsafe shape code = %q", code)
			}
			requireMigrationSnapshot(t, before, migrationSnapshot(t, home))
			if _, err := os.Lstat(current.StateRoot); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("unsafe shape created the current root: %v", err)
			}
		})
	}
}

func TestMigrationPreflightRejectsDualRootsWithoutWrites(t *testing.T) {
	home := migrationPreflightTestHome(t)
	isolateTestHome(t, home)
	legacy, current, guiSettings := migrationPreflightTestLayouts(t)
	ensureMigrationLayout(t, legacy)
	ensureMigrationLayout(t, current)
	before := migrationSnapshot(t, home)

	_, err := migrationPreflightLayouts(context.Background(), runtime.GOOS, legacy, current, guiSettings)
	if code := migrationErrorCode(t, err); code != platform.CodeMigrationConflict {
		t.Fatalf("dual roots code = %q", code)
	}
	requireMigrationSnapshot(t, before, migrationSnapshot(t, home))
}

func TestMigrationPreflightRejectsInflightLegacyCoreWithoutStopping(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("TCP probe is unavailable on Windows")
	}
	home := migrationPreflightTestHome(t)
	isolateTestHome(t, home)
	legacy, current, guiSettings := migrationPreflightTestLayouts(t)
	peer := newMigrationCorePeer(t, legacy, migrationCorePeerOptions{
		configure: func(view *lifecycle.CoreLifecycle) { view.GateView.ActiveRequests = 1 },
	})
	before := migrationSnapshot(t, home)

	_, err := migrationPreflightLayouts(context.Background(), runtime.GOOS, legacy, current, guiSettings)
	if code := migrationErrorCode(t, err); code != platform.CodeMigrationInflight {
		t.Fatalf("inflight code = %q", code)
	}
	select {
	case <-peer.ack:
		t.Fatal("preflight sent a stop request")
	default:
	}
	requireMigrationSnapshot(t, before, migrationSnapshot(t, home))
}

func TestMigrationPreflightRejectsUnverifiedLegacyCoreWithoutStopping(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("TCP probe is unavailable on Windows")
	}
	home := migrationPreflightTestHome(t)
	isolateTestHome(t, home)
	legacy, current, guiSettings := migrationPreflightTestLayouts(t)
	peer := newMigrationCorePeer(t, legacy, migrationCorePeerOptions{
		configure: func(view *lifecycle.CoreLifecycle) { view.Identity.PID++ },
	})
	before := migrationSnapshot(t, home)

	_, err := migrationPreflightLayouts(context.Background(), runtime.GOOS, legacy, current, guiSettings)
	if code := migrationErrorCode(t, err); code != platform.CodeMigrationIdentity {
		t.Fatalf("identity code = %q", code)
	}
	select {
	case <-peer.ack:
		t.Fatal("preflight sent a stop request")
	default:
	}
	requireMigrationSnapshot(t, before, migrationSnapshot(t, home))
}

func TestMigrationPreflightAcceptsIdleVerifiedLegacyCoreWithoutStopping(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("TCP probe is unavailable on Windows")
	}
	home := migrationPreflightTestHome(t)
	isolateTestHome(t, home)
	legacy, current, guiSettings := migrationPreflightTestLayouts(t)
	peer := newMigrationCorePeer(t, legacy, migrationCorePeerOptions{})
	before := migrationSnapshot(t, home)

	receipt, err := migrationPreflightLayouts(context.Background(), runtime.GOOS, legacy, current, guiSettings)
	if err != nil {
		t.Fatal(err)
	}
	if receipt.Action != migrationPreflightMigrate || !receipt.LegacyCoreRunning {
		t.Fatalf("idle core receipt = %+v", receipt)
	}
	select {
	case <-peer.ack:
		t.Fatal("preflight sent a stop request")
	default:
	}
	requireMigrationSnapshot(t, before, migrationSnapshot(t, home))
}

func TestMigrationPreflightRejectsUnsafePrivateLegacyDirectoriesWithoutWrites(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("the independent runtime tree is macOS-only")
	}
	cases := []struct {
		name   string
		target func(platform.AppLayout) string
	}{
		{name: "runtime directory is 0755", target: func(layout platform.AppLayout) string { return layout.RuntimeRoot }},
		{name: "user root is 0755", target: func(layout platform.AppLayout) string { return layout.UserRoot }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			home := migrationPreflightTestHome(t)
			isolateTestHome(t, home)
			legacy, current, guiSettings := migrationPreflightTestLayouts(t)
			ensureMigrationLayout(t, legacy)
			if err := os.Chmod(tc.target(legacy), 0o755); err != nil {
				t.Fatal(err)
			}
			before := migrationSnapshot(t, home)

			_, err := migrationPreflightLayouts(context.Background(), runtime.GOOS, legacy, current, guiSettings)
			if code := migrationErrorCode(t, err); code != platform.CodeMigrationFailed {
				t.Fatalf("unsafe private directory code = %q", code)
			}
			requireMigrationSnapshot(t, before, migrationSnapshot(t, home))
			if _, err := os.Lstat(current.StateRoot); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("unsafe private directory created the current root: %v", err)
			}
			if _, err := os.Lstat(filepath.Join(legacy.RuntimeRoot, platform.ManagerLockName)); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("unsafe private directory created a manager lock: %v", err)
			}
		})
	}
}

func TestMigrationPreflightRejectsRecentlyBusyLegacyCoreWithoutStopping(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("TCP probe is unavailable on Windows")
	}
	home := migrationPreflightTestHome(t)
	isolateTestHome(t, home)
	legacy, current, guiSettings := migrationPreflightTestLayouts(t)
	peer := newMigrationCorePeer(t, legacy, migrationCorePeerOptions{
		configure: func(view *lifecycle.CoreLifecycle) {
			view.IdleMS = int64(lifecycle.MinimumIdleSeconds)*1000 - 1
		},
	})
	before := migrationSnapshot(t, home)

	_, err := migrationPreflightLayouts(context.Background(), runtime.GOOS, legacy, current, guiSettings)
	if code := migrationErrorCode(t, err); code != platform.CodeMigrationInflight {
		t.Fatalf("recently busy code = %q", code)
	}
	select {
	case <-peer.ack:
		t.Fatal("preflight sent a stop request")
	default:
	}
	requireMigrationSnapshot(t, before, migrationSnapshot(t, home))
}

func TestMigrationPreflightRequiresPendingStopReceipt(t *testing.T) {
	home := migrationPreflightTestHome(t)
	isolateTestHome(t, home)
	legacy, current, guiSettings := migrationPreflightTestLayouts(t)
	ensureMigrationLayout(t, legacy)
	view := migrationTestLifecycle(legacy)
	operation, err := lifecycle.NewOperationID()
	if err != nil {
		t.Fatal(err)
	}
	if err := writeMigrationStopJournal(pinMigrationTestState(t, legacy.StateDir), migrationStopJournal{
		Version:           migrationStopJournalV,
		OperationID:       operation,
		Identity:          view.Identity,
		Build:             view.Build,
		LaunchFingerprint: view.LaunchFingerprint,
	}); err != nil {
		t.Fatal(err)
	}
	before := migrationSnapshot(t, home)

	_, err = migrationPreflightLayouts(context.Background(), runtime.GOOS, legacy, current, guiSettings)
	if code := migrationErrorCode(t, err); code != platform.CodeMigrationFailed {
		t.Fatalf("pending stop code = %q", code)
	}
	requireMigrationSnapshot(t, before, migrationSnapshot(t, home))
}

// requireMigrationPreflightRuntime ties the runtime receipt fields to the
// platform layout that was actually classified. Only the macOS layout owns the
// independent Core runtime tree; a CI Linux layout has none, so requiring the
// macOS fields there would assert behavior the Linux contract never promises.
func requireMigrationPreflightRuntime(t *testing.T, legacy platform.AppLayout, receipt migrationPreflightReceipt) {
	t.Helper()
	if runtime.GOOS == "darwin" && legacy.RuntimeRoot == "" {
		t.Fatalf("the macOS legacy layout has no runtime root: %+v", legacy)
	}
	if want := legacy.RuntimeRoot != ""; receipt.LegacyRuntime != want {
		t.Fatalf("legacy runtime = %v, want %v for runtime root %q", receipt.LegacyRuntime, want, legacy.RuntimeRoot)
	}
}

// migrationPreflightPostSuccessChange names the legacy object that a successful
// preflight must still refuse after it changes. The macOS layout re-checks the
// runtime versions tree; layouts without a runtime root, such as Linux, re-check
// their legacy state root itself.
func migrationPreflightPostSuccessChange(legacy platform.AppLayout) string {
	if legacy.RuntimeRoot != "" {
		return filepath.Join(legacy.RuntimeRoot, platform.VersionsDirName)
	}
	return legacy.StateRoot
}

func TestMigrationPreflightLegacyStateWithoutLocksCreatesNoLockFiles(t *testing.T) {
	home := migrationPreflightTestHome(t)
	isolateTestHome(t, home)
	legacy, current, guiSettings := migrationPreflightTestLayouts(t)
	ensureMigrationLayout(t, legacy)
	before := migrationSnapshot(t, home)

	receipt, err := migrationPreflightLayouts(context.Background(), runtime.GOOS, legacy, current, guiSettings)
	if err != nil {
		t.Fatal(err)
	}
	requireMigrationPreflightRuntime(t, legacy, receipt)
	if receipt.Action != migrationPreflightMigrate ||
		receipt.LegacyManagerLock != migrationLockAbsent ||
		receipt.LegacyManagerSocket || receipt.LegacyCoreRunning {
		t.Fatalf("legacy receipt = %+v", receipt)
	}
	lockPaths := []string{
		filepath.Join(legacy.UserRoot, platform.UserLockName),
		filepath.Join(legacy.StateDir, platform.LockName),
		filepath.Join(legacy.StateDir, migrationStopJournalName),
	}
	if legacy.RuntimeRoot != "" {
		lockPaths = append(lockPaths, filepath.Join(legacy.RuntimeRoot, platform.ManagerLockName))
	}
	for _, path := range lockPaths {
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("preflight created %s: %v", filepath.Base(path), err)
		}
	}
	requireMigrationSnapshot(t, before, migrationSnapshot(t, home))
}

func TestMigrationPreflightLegacyCoreLockWithoutRegistrationRefuses(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("TCP probe is unavailable on Windows")
	}
	home := migrationPreflightTestHome(t)
	isolateTestHome(t, home)
	legacy, current, guiSettings := migrationPreflightTestLayouts(t)
	ensureMigrationLayout(t, legacy)
	release, err := platform.AcquireLock(legacy.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	before := migrationSnapshot(t, home)

	_, err = migrationPreflightLayouts(context.Background(), runtime.GOOS, legacy, current, guiSettings)
	if code := migrationErrorCode(t, err); code != platform.CodeMigrationIdentity {
		t.Fatalf("unregistered Core lock code = %q", code)
	}
	requireMigrationSnapshot(t, before, migrationSnapshot(t, home))
}

func TestMigrationPreflightDoesNotReplaceTheRealMigrationChecks(t *testing.T) {
	home := migrationPreflightTestHome(t)
	isolateTestHome(t, home)
	legacy, current, guiSettings := migrationPreflightTestLayouts(t)
	ensureMigrationLayout(t, legacy)
	if _, err := migrationPreflightLayouts(context.Background(), runtime.GOOS, legacy, current, guiSettings); err != nil {
		t.Fatal(err)
	}
	// A change after a successful preflight is still refused by the migration
	// itself; the preflight is not a bypass.
	change := migrationPreflightPostSuccessChange(legacy)
	if err := os.MkdirAll(change, 0o700); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(home, "outside")
	if err := os.Mkdir(outside, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(change); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, change); err != nil {
		t.Fatal(err)
	}
	before := migrationSnapshot(t, home)
	err := migrateLegacyLayouts(context.Background(), legacy, current, guiSettings)
	if code := migrationErrorCode(t, err); code != platform.CodeMigrationFailed {
		t.Fatalf("post-preflight migration code = %q", code)
	}
	requireMigrationSnapshot(t, before, migrationSnapshot(t, home))
}

func TestSuperviseMigrationPreflightReportsTheExactRefusalLine(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("the independent runtime tree is macOS-only")
	}
	home := migrationPreflightTestHome(t)
	isolateTestHome(t, home)
	t.Setenv("ROUTER_TEST_INSTANCE", "")
	t.Setenv("ROUTER_TEST_RUNTIME_ROOT", "")
	legacy, _, _ := migrationPreflightTestLayouts(t)
	if err := platform.EnsurePrivateDir(filepath.Dir(legacy.StateRoot)); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(home, "outside-state")
	if err := os.Mkdir(outside, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, legacy.StateRoot); err != nil {
		t.Fatal(err)
	}
	before := migrationSnapshot(t, home)

	var stdout, stderr bytes.Buffer
	code := runWithDeps(context.Background(), []string{"supervise", "migration-preflight"}, &stdout, &stderr, productionCLIDeps())
	if code != ExitUnavailable || stdout.Len() != 0 {
		t.Fatalf("exit = %d stdout = %q stderr = %q", code, stdout.String(), stderr.String())
	}
	line, _, _ := strings.Cut(stderr.String(), "\n")
	if !strings.HasPrefix(line, "model-router: "+platform.CodeMigrationFailed+": ") {
		t.Fatalf("refusal line = %q", line)
	}
	requireMigrationSnapshot(t, before, migrationSnapshot(t, home))
}

func TestSuperviseMigrationPreflightPrintsOnlyTheBoundedReceipt(t *testing.T) {
	home := migrationPreflightTestHome(t)
	isolateTestHome(t, home)
	before := migrationSnapshot(t, home)

	var stdout, stderr bytes.Buffer
	t.Setenv("ROUTER_TEST_INSTANCE", "")
	t.Setenv("ROUTER_TEST_RUNTIME_ROOT", "")
	code := runWithDeps(context.Background(), []string{"supervise", "migration-preflight"}, &stdout, &stderr, productionCLIDeps())
	if code != ExitSuccess {
		t.Fatalf("exit = %d stderr = %q", code, stderr.String())
	}
	var receipt map[string]any
	decoder := json.NewDecoder(bytes.NewReader(stdout.Bytes()))
	decoder.UseNumber()
	if err := decoder.Decode(&receipt); err != nil {
		t.Fatalf("receipt is not one JSON object: %v: %q", err, stdout.String())
	}
	var extra any
	if err := decoder.Decode(&extra); err == nil {
		t.Fatalf("stdout has trailing JSON: %q", stdout.String())
	}
	if receipt["schema_version"] != json.Number(fmt.Sprint(migrationPreflightSchemaVersion)) ||
		receipt["kind"] != migrationPreflightKind ||
		receipt["action"] != migrationPreflightNone {
		t.Fatalf("receipt = %v", receipt)
	}
	requireMigrationSnapshot(t, before, migrationSnapshot(t, home))
}
