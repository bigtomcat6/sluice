package app

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"

	"sluice/internal/platform"
)

func TestMigrationRenamesLegacyLogRootAfterDataRoots(t *testing.T) {
	base := t.TempDir()
	legacy := migrationTestLayoutWithLogs(filepath.Join(base, "legacy"), filepath.Join(base, "legacy-logs"))
	current := migrationTestLayoutWithLogs(filepath.Join(base, "current"), filepath.Join(base, "current-logs"))
	ensureMigrationLayout(t, legacy)
	writeMigrationFile(t, filepath.Join(legacy.LogRoot, "core.log"), []byte("legacy log"))

	// The bundle identifier is unchanged, so its separate log directory is not
	// part of the rename and must not move or change.
	guiLogs := filepath.Join(base, "Library", "Logs", platform.GUISettingsDirName)
	writeMigrationFile(t, filepath.Join(guiLogs, "gui.log"), []byte("gui log"))

	if err := migrateLegacyLayouts(context.Background(), legacy, current, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(legacy.LogRoot); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("legacy log root remained: %v", err)
	}
	if raw, err := os.ReadFile(filepath.Join(current.LogRoot, "core.log")); err != nil || string(raw) != "legacy log" {
		t.Fatalf("migrated log = %q, %v", raw, err)
	}
	if raw, err := os.ReadFile(filepath.Join(guiLogs, "gui.log")); err != nil || string(raw) != "gui log" {
		t.Fatalf("bundle-identifier log changed: %q, %v", raw, err)
	}
	if _, err := os.Lstat(filepath.Join(current.LogRoot, "gui.log")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("bundle-identifier log was moved into the product log root: %v", err)
	}
}

func TestMigrationLogConflictLeavesEveryRootUntouched(t *testing.T) {
	base := t.TempDir()
	legacy := migrationTestLayoutWithLogs(filepath.Join(base, "legacy"), filepath.Join(base, "legacy-logs"))
	current := migrationTestLayoutWithLogs(filepath.Join(base, "current"), filepath.Join(base, "current-logs"))
	ensureMigrationLayout(t, legacy)
	if err := platform.EnsurePrivateDir(current.LogRoot); err != nil {
		t.Fatal(err)
	}
	writeMigrationFile(t, filepath.Join(legacy.LogRoot, "legacy.log"), []byte("legacy"))
	writeMigrationFile(t, filepath.Join(current.LogRoot, "current.log"), []byte("current"))
	guiPath := filepath.Join(base, "gui-settings.json")
	writeMigrationFile(t, guiPath, []byte(`{"state_dir":"`+legacy.StateRoot+`"}`))

	err := migrateLegacyLayouts(context.Background(), legacy, current, guiPath)
	if code := migrationErrorCode(t, err); code != platform.CodeMigrationConflict {
		t.Fatalf("conflict code = %q", code)
	}
	if raw, err := os.ReadFile(filepath.Join(legacy.LogRoot, "legacy.log")); err != nil || string(raw) != "legacy" {
		t.Fatalf("legacy log changed: %q, %v", raw, err)
	}
	if raw, err := os.ReadFile(filepath.Join(current.LogRoot, "current.log")); err != nil || string(raw) != "current" {
		t.Fatalf("current log changed: %q, %v", raw, err)
	}
	if _, err := os.Lstat(current.ConfigRoot); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("conflict created the current data root: %v", err)
	}
	if _, err := os.Lstat(legacy.ConfigRoot); err != nil {
		t.Fatalf("conflict moved the legacy data root: %v", err)
	}
	if gui := readMigrationJSON(t, guiPath); gui["state_dir"] != legacy.StateRoot {
		t.Fatalf("conflict rewrote GUI settings: %v", gui)
	}
}

func TestMigrationWaitsForCurrentDataLocksBeforeMovingOnlyOldLogs(t *testing.T) {
	base := t.TempDir()
	legacy := migrationTestLayoutWithLogs(filepath.Join(base, "legacy"), filepath.Join(base, "legacy-logs"))
	current := migrationTestLayoutWithLogs(filepath.Join(base, "current"), filepath.Join(base, "current-logs"))
	ensureMigrationLayout(t, current)
	// Only the data roots exist: this is the interrupted state where the old
	// log root was left behind after the data rename committed.
	if err := os.Remove(current.LogRoot); err != nil {
		t.Fatal(err)
	}
	writeMigrationFile(t, filepath.Join(legacy.LogRoot, "core.log"), []byte("old log"))

	rawRelease, err := platform.AcquireUserLockAt(current.UserRoot)
	if err != nil {
		t.Fatal(err)
	}
	var once sync.Once
	release := func() error { var err error; once.Do(func() { err = rawRelease() }); return err }
	defer release()

	if err := migrateLegacyLayouts(context.Background(), legacy, current, ""); err != nil {
		t.Fatal(err)
	}
	if raw, err := os.ReadFile(filepath.Join(legacy.LogRoot, "core.log")); err != nil || string(raw) != "old log" {
		t.Fatalf("log moved while the current data root was locked: %q, %v", raw, err)
	}
	if _, err := os.Lstat(current.LogRoot); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("locked continuation created the current log root: %v", err)
	}

	if err := release(); err != nil {
		t.Fatal(err)
	}
	if err := migrateLegacyLayouts(context.Background(), legacy, current, ""); err != nil {
		t.Fatal(err)
	}
	if raw, err := os.ReadFile(filepath.Join(current.LogRoot, "core.log")); err != nil || string(raw) != "old log" {
		t.Fatalf("log did not resume after release: %q, %v", raw, err)
	}
	if _, err := os.Lstat(legacy.LogRoot); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("legacy log root remained after resume: %v", err)
	}
}

func TestMigrationUnsafeLogRootStopsBeforeAnyDataChange(t *testing.T) {
	base := t.TempDir()
	legacy := migrationTestLayoutWithLogs(filepath.Join(base, "legacy"), filepath.Join(base, "legacy-logs"))
	current := migrationTestLayoutWithLogs(filepath.Join(base, "current"), filepath.Join(base, "current-logs"))
	ensureMigrationLayout(t, legacy)
	writeMigrationFile(t, filepath.Join(legacy.ConfigRoot, "legacy-marker"), []byte("legacy"))
	if err := os.Remove(legacy.LogRoot); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(legacy.LogRoot, []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}

	err := migrateLegacyLayouts(context.Background(), legacy, current, "")
	if code := migrationErrorCode(t, err); code != platform.CodeMigrationFailed {
		t.Fatalf("unsafe log root code = %q", code)
	}
	if raw, err := os.ReadFile(filepath.Join(legacy.ConfigRoot, "legacy-marker")); err != nil || string(raw) != "legacy" {
		t.Fatalf("unsafe log root changed the data root: %q, %v", raw, err)
	}
	if _, err := os.Lstat(current.ConfigRoot); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unsafe log root created the current root: %v", err)
	}
}

func TestMigrationNeitherRootCreatesNoLogRoot(t *testing.T) {
	base := t.TempDir()
	legacy := migrationTestLayoutWithLogs(filepath.Join(base, "legacy"), filepath.Join(base, "legacy-logs"))
	current := migrationTestLayoutWithLogs(filepath.Join(base, "current"), filepath.Join(base, "current-logs"))
	if err := migrateLegacyLayouts(context.Background(), legacy, current, ""); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{legacy.LogRoot, current.LogRoot} {
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("migration created %q: %v", path, err)
		}
	}
}

func TestMigrateLegacyDefaultPathsMovesMacOSLogsAndKeepsBundleLogs(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("macOS has a separate application log directory")
	}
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
	legacyLogs, err := platform.LegacyDefaultLogsRoot()
	if err != nil {
		t.Fatal(err)
	}
	currentLogs, err := platform.DefaultLogsRoot()
	if err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{legacyLayout.ConfigRoot, legacyLayout.StateRoot, legacyLogs} {
		if err := platform.EnsurePrivateDir(dir); err != nil {
			t.Fatal(err)
		}
	}
	writeMigrationFile(t, filepath.Join(legacyLogs, "core.log"), []byte("old"))
	guiLogs := filepath.Join(root, "Library", "Logs", platform.GUISettingsDirName)
	writeMigrationFile(t, filepath.Join(guiLogs, "gui.log"), []byte("gui"))

	if err := migrateLegacyDefaultPaths(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{currentLayout.ConfigRoot, currentLayout.StateRoot} {
		info, err := os.Lstat(dir)
		if err != nil || !info.IsDir() {
			t.Fatalf("current data root %q = %v, %v", dir, info, err)
		}
	}
	if raw, err := os.ReadFile(filepath.Join(currentLogs, "core.log")); err != nil || string(raw) != "old" {
		t.Fatalf("current macOS log = %q, %v", raw, err)
	}
	if _, err := os.Lstat(legacyLogs); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("legacy macOS log root remained: %v", err)
	}
	if raw, err := os.ReadFile(filepath.Join(guiLogs, "gui.log")); err != nil || string(raw) != "gui" {
		t.Fatalf("bundle log changed: %q, %v", raw, err)
	}
}

func TestMigrationLeavesLegacyLogsWhenNoDataRootExists(t *testing.T) {
	base := t.TempDir()
	legacy := migrationTestLayoutWithLogs(filepath.Join(base, "legacy"), filepath.Join(base, "legacy-logs"))
	current := migrationTestLayoutWithLogs(filepath.Join(base, "current"), filepath.Join(base, "current-logs"))
	writeMigrationFile(t, filepath.Join(legacy.LogRoot, "core.log"), []byte("old log"))

	// A log root alone has no current data root to lock. Moving it would require
	// creating that data root, so the logs stay for a later start.
	if err := migrateLegacyLayouts(context.Background(), legacy, current, ""); err != nil {
		t.Fatal(err)
	}
	if raw, err := os.ReadFile(filepath.Join(legacy.LogRoot, "core.log")); err != nil || string(raw) != "old log" {
		t.Fatalf("legacy log changed without a data root: %q, %v", raw, err)
	}
	for _, dir := range []string{current.LogRoot, current.ConfigRoot, current.UserRoot, current.StateDir} {
		if _, err := os.Lstat(dir); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("migration created %q without a data root: %v", dir, err)
		}
	}
}
