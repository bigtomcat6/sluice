package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"sluice/internal/lifecycle"
	"sluice/internal/platform"
	"sluice/internal/privacy"
)

func migrationTestLayout(root string) platform.AppLayout {
	return platform.AppLayout{
		ConfigRoot: root,
		StateRoot:  root,
		StateDir:   filepath.Join(root, "state"),
		UserRoot:   root,
	}
}

func migrationTestLayoutWithLogs(root, logs string) platform.AppLayout {
	layout := migrationTestLayout(root)
	layout.LogRoot = logs
	return layout
}

func migrationTestRuntimeLayout(root string) platform.AppLayout {
	layout := migrationTestLayout(root)
	layout.RuntimeRoot = filepath.Join(root, platform.RuntimeDirName)
	return layout
}

func migrationTestRoots(t *testing.T) (base, legacyRoot, currentRoot string) {
	t.Helper()
	base = t.TempDir()
	return base, filepath.Join(base, "legacy-root"), filepath.Join(base, "current-root")
}

func ensureMigrationLayout(t *testing.T, layout platform.AppLayout) {
	t.Helper()
	for _, dir := range []string{layout.ConfigRoot, layout.StateRoot, layout.UserRoot, layout.StateDir, layout.RuntimeRoot, layout.LogRoot} {
		if dir == "" {
			continue
		}
		if err := platform.EnsurePrivateDir(dir); err != nil {
			t.Fatal(err)
		}
	}
}

func writeMigrationFile(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func readMigrationJSON(t *testing.T, path string) map[string]any {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value map[string]any
	if err := decoder.Decode(&value); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	return value
}

func migrationErrorCode(t *testing.T, err error) string {
	t.Helper()
	var perr *platform.Error
	if !errors.As(err, &perr) {
		t.Fatalf("error = %v, want a platform error", err)
	}
	return perr.Code
}

func pinMigrationTestState(t *testing.T, state string) *platform.PinnedDir {
	t.Helper()
	pin, ok, err := pinExistingDir(state)
	if err != nil || !ok {
		t.Fatalf("pin state: %v", err)
	}
	t.Cleanup(func() { _ = pin.Close() })
	return pin
}

func TestMigrationRenamesLegacyRootAndRewritesOnlyMatchingPaths(t *testing.T) {
	base, legacyRoot, currentRoot := migrationTestRoots(t)
	legacy := migrationTestLayout(legacyRoot)
	current := migrationTestLayout(currentRoot)
	ensureMigrationLayout(t, legacy)
	instancePath := filepath.Join(legacyRoot, platform.InstanceName)
	writeMigrationFile(t, instancePath, []byte(fmt.Sprintf(
		`{"pid":42,"started_at":99,"state_dir":%q,"control_addr":"127.0.0.1:8788","selection":"custom","custom_core":"/opt/router","nested":{"cache":%q}}`,
		legacy.StateDir, filepath.Join(legacy.StateDir, "cache"))))
	guiPath := filepath.Join(base, "gui-settings.json")
	unrelated := filepath.Join(base, "elsewhere", platform.LegacyAppDirNameDarwin, "state")
	writeMigrationFile(t, guiPath, []byte(fmt.Sprintf(
		`{"schema_version":1,"config_path":%q,"state_dir":%q,"revision":9007199254740993,"custom_core":"/opt/router","unrelated":%q}`,
		filepath.Join(legacy.ConfigRoot, "config.toml"), legacy.StateRoot, unrelated)))
	routerDB := []byte("synthetic sqlite usage history")
	dataToken := []byte("synthetic data token")
	writeMigrationFile(t, filepath.Join(legacy.StateDir, "router.db"), routerDB)
	writeMigrationFile(t, filepath.Join(legacy.StateDir, "data-token"), dataToken)

	if err := migrateLegacyLayouts(context.Background(), legacy, current, guiPath); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(legacyRoot); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("legacy root still exists: %v", err)
	}
	instance := readMigrationJSON(t, filepath.Join(currentRoot, platform.InstanceName))
	if instance["state_dir"] != current.StateDir {
		t.Fatalf("instance state_dir = %v, want %q", instance["state_dir"], current.StateDir)
	}
	if instance["selection"] != "custom" || instance["custom_core"] != "/opt/router" {
		t.Fatalf("instance user choices changed: %v", instance)
	}
	nested, ok := instance["nested"].(map[string]any)
	if !ok || nested["cache"] != filepath.Join(current.StateDir, "cache") {
		t.Fatalf("nested path = %v", instance["nested"])
	}
	gui := readMigrationJSON(t, guiPath)
	if gui["config_path"] != filepath.Join(current.ConfigRoot, "config.toml") {
		t.Fatalf("GUI config path = %v", gui["config_path"])
	}
	if gui["state_dir"] != current.StateRoot {
		t.Fatalf("GUI state dir = %v", gui["state_dir"])
	}
	if gui["revision"] != json.Number("9007199254740993") {
		t.Fatalf("GUI revision = %v (%T)", gui["revision"], gui["revision"])
	}
	if gui["custom_core"] != "/opt/router" || gui["unrelated"] != unrelated {
		t.Fatalf("GUI untouched values changed: %v", gui)
	}
	for _, path := range []string{filepath.Join(currentRoot, platform.InstanceName), guiPath} {
		info, err := os.Lstat(path)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("%s mode = %v", path, info.Mode())
		}
	}
	for name, want := range map[string][]byte{"router.db": routerDB, "data-token": dataToken} {
		got, err := os.ReadFile(filepath.Join(current.StateDir, name))
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("%s was not preserved byte for byte: %q, %v", name, got, err)
		}
	}

	beforeInstance, err := os.ReadFile(filepath.Join(currentRoot, platform.InstanceName))
	if err != nil {
		t.Fatal(err)
	}
	beforeGUI, err := os.ReadFile(guiPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := migrateLegacyLayouts(context.Background(), legacy, current, guiPath); err != nil {
		t.Fatalf("second migration: %v", err)
	}
	afterInstance, _ := os.ReadFile(filepath.Join(currentRoot, platform.InstanceName))
	afterGUI, _ := os.ReadFile(guiPath)
	if !bytes.Equal(beforeInstance, afterInstance) || !bytes.Equal(beforeGUI, afterGUI) {
		t.Fatal("an already-corrected migration rewrote state")
	}
}

func TestMigrationBothRootsExistLeavesBothUntouched(t *testing.T) {
	base, legacyRoot, currentRoot := migrationTestRoots(t)
	legacy := migrationTestLayout(legacyRoot)
	current := migrationTestLayout(currentRoot)
	ensureMigrationLayout(t, legacy)
	ensureMigrationLayout(t, current)
	writeMigrationFile(t, filepath.Join(legacyRoot, "legacy-marker"), []byte("legacy"))
	writeMigrationFile(t, filepath.Join(currentRoot, "current-marker"), []byte("current"))
	guiPath := filepath.Join(base, "gui-settings.json")
	writeMigrationFile(t, guiPath, []byte(fmt.Sprintf(`{"state_dir":%q}`, legacy.StateRoot)))

	err := migrateLegacyLayouts(context.Background(), legacy, current, guiPath)
	if code := migrationErrorCode(t, err); code != platform.CodeMigrationConflict {
		t.Fatalf("conflict code = %q", code)
	}
	if raw, err := os.ReadFile(filepath.Join(legacyRoot, "legacy-marker")); err != nil || string(raw) != "legacy" {
		t.Fatalf("legacy changed: %q, %v", raw, err)
	}
	if raw, err := os.ReadFile(filepath.Join(currentRoot, "current-marker")); err != nil || string(raw) != "current" {
		t.Fatalf("current changed: %q, %v", raw, err)
	}
	if _, err := os.Lstat(filepath.Join(currentRoot, "legacy-marker")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("trees were merged: %v", err)
	}
	gui := readMigrationJSON(t, guiPath)
	if gui["state_dir"] != legacy.StateRoot {
		t.Fatalf("GUI settings were rewritten during conflict: %v", gui)
	}
}

func TestMigrationNeitherRootCreatesNothing(t *testing.T) {
	base, legacyRoot, currentRoot := migrationTestRoots(t)
	legacy := migrationTestLayout(legacyRoot)
	current := migrationTestLayout(currentRoot)
	guiPath := filepath.Join(base, "gui-settings.json")
	if err := migrateLegacyLayouts(context.Background(), legacy, current, guiPath); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{legacyRoot, currentRoot, guiPath} {
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("migration created %q: %v", path, err)
		}
	}
	entries, err := os.ReadDir(base)
	if err != nil || len(entries) != 0 {
		t.Fatalf("base entries = %v, %v", entries, err)
	}
}

func TestMigrationCurrentOnlyFinishesCorrections(t *testing.T) {
	base, legacyRoot, currentRoot := migrationTestRoots(t)
	legacy := migrationTestLayout(legacyRoot)
	current := migrationTestLayout(currentRoot)
	ensureMigrationLayout(t, current)
	writeMigrationFile(t, filepath.Join(currentRoot, "current-marker"), []byte("current"))
	staleInstance := []byte(fmt.Sprintf(`{"pid":1,"state_dir":%q,"selection":"keep"}`, legacy.StateDir))
	writeMigrationFile(t, filepath.Join(currentRoot, platform.InstanceName), staleInstance)
	guiPath := filepath.Join(base, "gui-settings.json")
	writeMigrationFile(t, guiPath, []byte(fmt.Sprintf(`{"state_dir":%q}`, legacy.StateRoot)))

	if err := migrateLegacyLayouts(context.Background(), legacy, current, guiPath); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(legacyRoot); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("current-only migration created the legacy root: %v", err)
	}
	if raw, err := os.ReadFile(filepath.Join(currentRoot, "current-marker")); err != nil || string(raw) != "current" {
		t.Fatalf("current marker changed: %q, %v", raw, err)
	}
	instance := readMigrationJSON(t, filepath.Join(currentRoot, platform.InstanceName))
	if instance["state_dir"] != current.StateDir || instance["selection"] != "keep" {
		t.Fatalf("instance not corrected: %v", instance)
	}
	gui := readMigrationJSON(t, guiPath)
	if gui["state_dir"] != current.StateRoot {
		t.Fatalf("GUI not corrected: %v", gui)
	}
}

func TestMigrationResumesAfterPartialRootRename(t *testing.T) {
	base := t.TempDir()
	legacy := platform.AppLayout{
		ConfigRoot: filepath.Join(base, "legacy-config"),
		StateRoot:  filepath.Join(base, "legacy-state"),
		StateDir:   filepath.Join(base, "legacy-state", "state"),
		UserRoot:   filepath.Join(base, "legacy-state"),
	}
	current := platform.AppLayout{
		ConfigRoot: filepath.Join(base, "current-config"),
		StateRoot:  filepath.Join(base, "current-state"),
		StateDir:   filepath.Join(base, "current-state", "state"),
		UserRoot:   filepath.Join(base, "current-state"),
	}
	// An earlier run renamed the config root and then stopped before the state
	// root. The next start must finish only the remaining pair.
	for _, dir := range []string{current.ConfigRoot, legacy.StateRoot, legacy.StateDir} {
		if err := platform.EnsurePrivateDir(dir); err != nil {
			t.Fatal(err)
		}
	}
	writeMigrationFile(t, filepath.Join(current.ConfigRoot, "config.toml"), []byte("kept"))
	writeMigrationFile(t, filepath.Join(legacy.UserRoot, platform.InstanceName), []byte(fmt.Sprintf(
		`{"pid":1,"state_dir":%q,"selection":"keep"}`, legacy.StateDir)))

	if err := migrateLegacyLayouts(context.Background(), legacy, current, ""); err != nil {
		t.Fatal(err)
	}
	if raw, err := os.ReadFile(filepath.Join(current.ConfigRoot, "config.toml")); err != nil || string(raw) != "kept" {
		t.Fatalf("already-renamed config root changed: %q, %v", raw, err)
	}
	if _, err := os.Lstat(legacy.StateRoot); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("legacy state root remained: %v", err)
	}
	instance := readMigrationJSON(t, filepath.Join(current.UserRoot, platform.InstanceName))
	if instance["state_dir"] != current.StateDir || instance["selection"] != "keep" {
		t.Fatalf("resumed migration did not correct instance: %v", instance)
	}
}

func TestMigrationPathRemainderKeepsChildSpelling(t *testing.T) {
	prefix := `C:\Users\Synthetic\AppData\Local\LocalLLMRouter\state\`
	value := `c:\users\synthetic\appdata\local\localllmrouter\state\Database\router.db`
	remainder, ok := migrationPathRemainder(value, prefix, true)
	if !ok || remainder != `Database\router.db` {
		t.Fatalf("case-insensitive remainder = %q, %v", remainder, ok)
	}
	if _, ok := migrationPathRemainder(value, prefix, false); ok {
		t.Fatal("case-sensitive comparison accepted a mismatched prefix")
	}
	if _, ok := migrationPathRemainder(prefix, prefix, true); ok {
		t.Fatal("an empty remainder was accepted")
	}
}

func TestMigrationPreservesUnparseableState(t *testing.T) {
	_, legacyRoot, currentRoot := migrationTestRoots(t)
	legacy := migrationTestLayout(legacyRoot)
	current := migrationTestLayout(currentRoot)
	ensureMigrationLayout(t, legacy)
	writeMigrationFile(t, filepath.Join(legacyRoot, platform.InstanceName), []byte("not json"))
	writeMigrationFile(t, filepath.Join(legacyRoot, platform.InstanceName+".legacy"), []byte("older"))

	if err := migrateLegacyLayouts(context.Background(), legacy, current, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(currentRoot, platform.InstanceName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unparseable instance remained live: %v", err)
	}
	if raw, err := os.ReadFile(filepath.Join(currentRoot, platform.InstanceName+".legacy")); err != nil || string(raw) != "older" {
		t.Fatalf("older preservation changed: %q, %v", raw, err)
	}
	if raw, err := os.ReadFile(filepath.Join(currentRoot, platform.InstanceName+".legacy.1")); err != nil || string(raw) != "not json" {
		t.Fatalf("unparseable state not preserved: %q, %v", raw, err)
	}
}

func TestMigrationManagerLockBlocksAndReleaseAllows(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("the independent manager lifecycle is macOS-only")
	}
	_, legacyRoot, currentRoot := migrationTestRoots(t)
	legacy := migrationTestRuntimeLayout(legacyRoot)
	current := migrationTestRuntimeLayout(currentRoot)
	ensureMigrationLayout(t, legacy)
	runtimePaths, err := platform.RuntimePathsAt(legacy.RuntimeRoot)
	if err != nil {
		t.Fatal(err)
	}
	release, err := platform.AcquireManagerLock(runtimePaths)
	if err != nil {
		t.Fatal(err)
	}
	err = migrateLegacyLayouts(context.Background(), legacy, current, "")
	if code := migrationErrorCode(t, err); code != platform.CodeMigrationLocked {
		t.Fatalf("held manager code = %q", code)
	}
	if _, err := os.Lstat(legacyRoot); err != nil {
		t.Fatalf("locked migration moved the legacy root: %v", err)
	}
	if _, err := os.Lstat(currentRoot); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("locked migration created the current root: %v", err)
	}
	if err := release(); err != nil {
		t.Fatal(err)
	}
	if err := migrateLegacyLayouts(context.Background(), legacy, current, ""); err != nil {
		t.Fatalf("migration after release: %v", err)
	}
	if _, err := os.Lstat(legacyRoot); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("legacy root remained after release: %v", err)
	}
	if info, err := os.Lstat(currentRoot); err != nil || !info.IsDir() {
		t.Fatalf("current root = %v, %v", info, err)
	}
}

func TestMigrationRuntimeStateAndManifestsAreRewritten(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("the independent runtime tree is macOS-only")
	}
	base, legacyRoot, currentRoot := migrationTestRoots(t)
	legacy := migrationTestRuntimeLayout(legacyRoot)
	current := migrationTestRuntimeLayout(currentRoot)
	ensureMigrationLayout(t, legacy)
	managerPath := filepath.Join(legacy.RuntimeRoot, platform.ManagerStateName)
	writeMigrationFile(t, managerPath, []byte(fmt.Sprintf(
		`{"schema_version":1,"sequence":9007199254740993,"state_dir":%q,"runtime":%q,"selection":"keep"}`,
		legacy.StateDir, filepath.Join(legacy.RuntimeRoot, platform.VersionsDirName, "v1"))))
	versionDir := filepath.Join(legacy.RuntimeRoot, platform.VersionsDirName, "v1")
	writeMigrationFile(t, filepath.Join(versionDir, platform.RuntimeManifestName), []byte(fmt.Sprintf(
		`{"binary":%q,"version":9007199254740993}`, filepath.Join(versionDir, platform.LegacyCoreExecutableName))))
	guiPath := filepath.Join(base, "gui-settings.json")

	if err := migrateLegacyLayouts(context.Background(), legacy, current, guiPath); err != nil {
		t.Fatal(err)
	}
	manager := readMigrationJSON(t, filepath.Join(current.RuntimeRoot, platform.ManagerStateName))
	if manager["state_dir"] != current.StateDir ||
		manager["runtime"] != filepath.Join(current.RuntimeRoot, platform.VersionsDirName, "v1") ||
		manager["selection"] != "keep" {
		t.Fatalf("manager state not corrected: %v", manager)
	}
	if manager["sequence"] != json.Number("9007199254740993") {
		t.Fatalf("manager sequence lost precision: %v", manager["sequence"])
	}
	manifest := readMigrationJSON(t, filepath.Join(current.RuntimeRoot, platform.VersionsDirName, "v1", platform.RuntimeManifestName))
	if manifest["binary"] != filepath.Join(current.RuntimeRoot, platform.VersionsDirName, "v1", platform.LegacyCoreExecutableName) {
		t.Fatalf("runtime manifest not corrected: %v", manifest)
	}
	if manifest["version"] != json.Number("9007199254740993") {
		t.Fatalf("manifest version lost precision: %v", manifest["version"])
	}
}

// migrationTestLifecycle builds the closed lifecycle projection of the
// registered legacy Core. Its build/fingerprint are internally consistent so a
// simulated maintenance receipt can prove the same identity.
func migrationTestLifecycle(layout platform.AppLayout) lifecycle.CoreLifecycle {
	raw := strings.Repeat("a", 64)
	build := localCoreBuild(Version, Commit, raw)
	formats := lifecycle.FormatSet{
		ConfigTOML:            "config-v4",
		RouterJSON:            "router-json-v4",
		Credentials:           "credentials-v1",
		SessionBinding:        "session-binding-v1",
		MigrationLedgerSHA256: strings.Repeat("b", 64),
	}
	return lifecycle.CoreLifecycle{
		Protocol:          lifecycle.CoreProtocolVersion,
		Identity:          lifecycle.Identity{PID: 12345, StartedAt: 123456},
		Build:             build,
		Formats:           formats,
		ControlContract:   lifecycle.ControlContract{Snapshot: lifecycle.ControlSnapshotV1, Configuration: lifecycle.ControlConfigurationV1},
		LaunchFingerprint: lifecycle.LaunchFingerprint(raw, build, formats, filepath.Join(layout.ConfigRoot, "config.toml"), layout.StateDir),
		GateView: lifecycle.GateView{
			Phase:  lifecycle.PhaseRunning,
			Ready:  true,
			IdleMS: lifecycle.MinimumIdleSeconds * 1000,
		},
		Capabilities: []string{lifecycle.CapabilityIdleStop},
	}
}

type migrationCorePeerOptions struct {
	configure        func(*lifecycle.CoreLifecycle)
	beforeLifecycle  func()
	finishOnShutdown bool
	omitReceipt      bool
	stopError        string
}

// migrationCorePeer simulates the registered legacy Core's control plane and
// both Core locks without starting a router.
type migrationCorePeer struct {
	server   *httptest.Server
	ack      chan struct{}
	finished chan struct{}
	done     chan struct{}
	release  func()
	identity platform.Instance
}

func newMigrationCorePeer(t *testing.T, layout platform.AppLayout, options migrationCorePeerOptions) *migrationCorePeer {
	t.Helper()
	ensureMigrationLayout(t, layout)
	writeSecret(t, layout.StateDir, platform.SecretControlToken, testControlTokenSentinel)
	view := migrationTestLifecycle(layout)
	if options.configure != nil {
		options.configure(&view)
	}
	viewRaw, err := json.Marshal(view)
	if err != nil {
		t.Fatal(err)
	}
	identityHeader := fmt.Sprintf("%d:%d", view.Identity.PID, view.Identity.StartedAt)
	peer := &migrationCorePeer{
		ack:      make(chan struct{}, 1),
		finished: make(chan struct{}, 1),
		done:     make(chan struct{}),
	}

	var once sync.Once
	userRelease, err := platform.AcquireUserLockAt(layout.UserRoot)
	if err != nil {
		t.Fatal(err)
	}
	stateRelease, err := platform.AcquireLock(layout.StateDir)
	if err != nil {
		_ = userRelease()
		t.Fatal(err)
	}
	peer.release = func() {
		once.Do(func() {
			_ = stateRelease()
			_ = userRelease()
		})
	}
	t.Cleanup(peer.release)

	peer.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+testControlTokenSentinel {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/api/v3/core/lifecycle":
			if r.Method != http.MethodGet {
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			if options.beforeLifecycle != nil {
				options.beforeLifecycle()
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(viewRaw)
		case "/api/v3/core/stop-if-idle":
			var request lifecycle.StopIfIdleRequest
			if r.Method != http.MethodPost ||
				r.Header.Get("X-ModelRouter-Core-Identity") != identityHeader ||
				json.NewDecoder(r.Body).Decode(&request) != nil ||
				request.MinIdleSeconds != lifecycle.MinimumIdleSeconds ||
				request.LaunchFingerprint != view.LaunchFingerprint {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			select {
			case peer.ack <- struct{}{}:
			default:
			}
			if options.stopError != "" {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusConflict)
				_, _ = io.WriteString(w, fmt.Sprintf(`{"error":{"code":%q}}`, options.stopError))
				return
			}
			if options.finishOnShutdown {
				if !options.omitReceipt {
					_ = writeMaintenanceReceipt(layout.StateDir, lifecycle.ExitReceipt{
						Version:           maintenanceReceiptV,
						OperationID:       request.OperationID,
						Identity:          view.Identity,
						Build:             view.Build,
						LaunchFingerprint: view.LaunchFingerprint,
						Mode:              lifecycle.ExitModeMaintenance,
						Clean:             true,
					})
				}
				peer.release()
				peer.finished <- struct{}{}
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusAccepted)
			_, _ = io.WriteString(w, fmt.Sprintf(`{"state":"submitted","operation_id":%q}`, request.OperationID))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(func() {
		close(peer.done)
		peer.server.Close()
	})
	go func() {
		select {
		case <-peer.finished:
			peer.server.Close()
		case <-peer.done:
		}
	}()

	peer.identity = platform.Instance{
		PID:         12345,
		StartedAt:   123456,
		Version:     Version,
		Commit:      Commit,
		ControlAddr: strings.TrimPrefix(peer.server.URL, "http://"),
		DataAddr:    strings.TrimPrefix(peer.server.URL, "http://"),
		StateDir:    layout.StateDir,
	}
	identityRaw, err := json.Marshal(peer.identity)
	if err != nil {
		t.Fatal(err)
	}
	writeMigrationFile(t, filepath.Join(layout.UserRoot, platform.InstanceName), identityRaw)
	return peer
}

func TestMigrationInflightCoreIsNeverStopped(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("TCP probe is unavailable on Windows")
	}
	_, legacyRoot, currentRoot := migrationTestRoots(t)
	legacy := migrationTestLayout(legacyRoot)
	current := migrationTestLayout(currentRoot)
	newMigrationCorePeer(t, legacy, migrationCorePeerOptions{
		configure: func(view *lifecycle.CoreLifecycle) { view.GateView.ActiveRequests = 1 },
	})

	err := migrateLegacyLayouts(context.Background(), legacy, current, "")
	if code := migrationErrorCode(t, err); code != platform.CodeMigrationInflight {
		t.Fatalf("inflight code = %q", code)
	}
	if _, err := os.Lstat(legacyRoot); err != nil {
		t.Fatalf("inflight migration moved the legacy root: %v", err)
	}
	if _, err := os.Lstat(currentRoot); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("inflight migration created the current root: %v", err)
	}
}

func TestMigrationRecentlyBusyCoreIsNotStopped(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("TCP probe is unavailable on Windows")
	}
	_, legacyRoot, currentRoot := migrationTestRoots(t)
	legacy := migrationTestLayout(legacyRoot)
	current := migrationTestLayout(currentRoot)
	peer := newMigrationCorePeer(t, legacy, migrationCorePeerOptions{
		finishOnShutdown: true,
		configure: func(view *lifecycle.CoreLifecycle) {
			view.IdleMS = int64(lifecycle.MinimumIdleSeconds)*1000 - 1
		},
	})

	err := migrateLegacyLayouts(context.Background(), legacy, current, "")
	if code := migrationErrorCode(t, err); code != platform.CodeMigrationInflight {
		t.Fatalf("recently busy code = %q", code)
	}
	select {
	case <-peer.ack:
		t.Fatal("migration sent a stop request")
	default:
	}
	if _, err := os.Lstat(legacyRoot); err != nil {
		t.Fatalf("recently busy migration moved the legacy root: %v", err)
	}
	if _, err := os.Lstat(currentRoot); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("recently busy migration created the current root: %v", err)
	}
}

func TestMigrationRejectsUnsafeLegacyRuntimeBeforeStoppingCore(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("TCP probe is unavailable on Windows")
	}
	_, legacyRoot, currentRoot := migrationTestRoots(t)
	legacy := migrationTestRuntimeLayout(legacyRoot)
	current := migrationTestLayout(currentRoot)
	peer := newMigrationCorePeer(t, legacy, migrationCorePeerOptions{})
	if err := os.Chmod(legacy.RuntimeRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	before := migrationSnapshot(t, legacyRoot)

	err := migrateLegacyLayouts(context.Background(), legacy, current, "")
	if code := migrationErrorCode(t, err); code != platform.CodeMigrationFailed {
		t.Fatalf("unsafe runtime code = %q", code)
	}
	select {
	case <-peer.ack:
		t.Fatal("migration sent a stop request")
	default:
	}
	requireMigrationSnapshot(t, before, migrationSnapshot(t, legacyRoot))
	if _, err := os.Lstat(filepath.Join(legacy.RuntimeRoot, platform.ManagerLockName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unsafe runtime migration created a manager lock: %v", err)
	}
	if _, err := os.Lstat(currentRoot); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unsafe runtime migration created the current root: %v", err)
	}
}

func TestMigrationRejectsUnsafeLegacyUserRootBeforeStoppingCore(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("TCP probe is unavailable on Windows")
	}
	_, legacyRoot, currentRoot := migrationTestRoots(t)
	legacy := migrationTestLayout(legacyRoot)
	current := migrationTestLayout(currentRoot)
	peer := newMigrationCorePeer(t, legacy, migrationCorePeerOptions{})
	if err := os.Chmod(legacy.UserRoot, 0o755); err != nil {
		t.Fatal(err)
	}

	err := migrateLegacyLayouts(context.Background(), legacy, current, "")
	if code := migrationErrorCode(t, err); code != platform.CodeMigrationFailed {
		t.Fatalf("unsafe user root code = %q", code)
	}
	select {
	case <-peer.ack:
		t.Fatal("migration sent a stop request")
	default:
	}
	if _, err := os.Lstat(legacyRoot); err != nil {
		t.Fatalf("unsafe user root migration moved the legacy root: %v", err)
	}
	if _, err := os.Lstat(currentRoot); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unsafe user root migration created the current root: %v", err)
	}
}

func TestMigrationIdentityMismatchIsNotStopped(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("TCP probe is unavailable on Windows")
	}
	_, legacyRoot, currentRoot := migrationTestRoots(t)
	legacy := migrationTestLayout(legacyRoot)
	current := migrationTestLayout(currentRoot)
	newMigrationCorePeer(t, legacy, migrationCorePeerOptions{
		configure: func(view *lifecycle.CoreLifecycle) { view.Identity.PID++ },
	})

	err := migrateLegacyLayouts(context.Background(), legacy, current, "")
	if code := migrationErrorCode(t, err); code != platform.CodeMigrationIdentity {
		t.Fatalf("identity code = %q", code)
	}
	if _, err := os.Lstat(legacyRoot); err != nil {
		t.Fatalf("identity failure moved the legacy root: %v", err)
	}
}

func TestMigrationNormallyStopsLegacyCoreThenRenames(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("TCP probe is unavailable on Windows")
	}
	_, legacyRoot, currentRoot := migrationTestRoots(t)
	legacy := migrationTestLayout(legacyRoot)
	current := migrationTestLayout(currentRoot)
	peer := newMigrationCorePeer(t, legacy, migrationCorePeerOptions{finishOnShutdown: true})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := migrateLegacyLayouts(ctx, legacy, current, ""); err != nil {
		t.Fatal(err)
	}
	select {
	case <-peer.ack:
	default:
		t.Fatal("migration did not send a normal shutdown request")
	}
	if _, err := os.Lstat(legacyRoot); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("legacy root remained after a normal stop: %v", err)
	}
	if info, err := os.Lstat(currentRoot); err != nil || !info.IsDir() {
		t.Fatalf("current root = %v, %v", info, err)
	}
}

func TestMigrationStopTimeoutNeverForcesOrMoves(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("TCP probe is unavailable on Windows")
	}
	_, legacyRoot, currentRoot := migrationTestRoots(t)
	legacy := migrationTestLayout(legacyRoot)
	current := migrationTestLayout(currentRoot)
	newMigrationCorePeer(t, legacy, migrationCorePeerOptions{})

	ctx := context.WithValue(context.Background(), stopWaitTimeoutKey{}, 150*time.Millisecond)
	err := migrateLegacyLayouts(ctx, legacy, current, "")
	if code := migrationErrorCode(t, err); code != platform.CodeMigrationStopTimeout {
		t.Fatalf("stop timeout code = %q", code)
	}
	if _, err := os.Lstat(legacyRoot); err != nil {
		t.Fatalf("timed-out migration moved the legacy root: %v", err)
	}
}

func TestMigrationStopWithoutCleanReceiptDoesNotMove(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("TCP probe is unavailable on Windows")
	}
	_, legacyRoot, currentRoot := migrationTestRoots(t)
	legacy := migrationTestLayout(legacyRoot)
	current := migrationTestLayout(currentRoot)
	newMigrationCorePeer(t, legacy, migrationCorePeerOptions{
		finishOnShutdown: true,
		omitReceipt:      true,
	})

	err := migrateLegacyLayouts(context.Background(), legacy, current, "")
	if code := migrationErrorCode(t, err); code != platform.CodeMigrationFailed {
		t.Fatalf("missing receipt code = %q", code)
	}
	if _, err := os.Lstat(legacyRoot); err != nil {
		t.Fatalf("unproven migration moved the legacy root: %v", err)
	}
	if _, err := os.Lstat(currentRoot); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unproven migration created the current root: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(legacy.StateDir, migrationStopJournalName)); err != nil {
		t.Fatalf("unproven stop did not retain its recovery record: %v", err)
	}
}

func TestMigrationStopRefusalRemovesPendingRecord(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("TCP probe is unavailable on Windows")
	}
	_, legacyRoot, currentRoot := migrationTestRoots(t)
	legacy := migrationTestLayout(legacyRoot)
	current := migrationTestLayout(currentRoot)
	newMigrationCorePeer(t, legacy, migrationCorePeerOptions{stopError: "core_not_idle"})

	err := migrateLegacyLayouts(context.Background(), legacy, current, "")
	if code := migrationErrorCode(t, err); code != platform.CodeMigrationInflight {
		t.Fatalf("refusal code = %q", code)
	}
	if _, err := os.Lstat(legacyRoot); err != nil {
		t.Fatalf("refused migration moved the legacy root: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(legacy.StateDir, migrationStopJournalName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("refused stop left a pending record: %v", err)
	}
}

func TestMigrationStopRefusalKeepsReusedRecord(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("automatic migration is disabled on Windows")
	}
	_, legacyRoot, currentRoot := migrationTestRoots(t)
	legacy := migrationTestLayout(legacyRoot)
	current := migrationTestLayout(currentRoot)
	newMigrationCorePeer(t, legacy, migrationCorePeerOptions{stopError: "operation_conflict"})
	view := migrationTestLifecycle(legacy)
	id, err := lifecycle.NewOperationID()
	if err != nil {
		t.Fatal(err)
	}
	want := migrationStopJournal{migrationStopJournalV, id, view.Identity, view.Build, view.LaunchFingerprint}
	state := pinMigrationTestState(t, legacy.StateDir)
	if err := writeMigrationStopJournal(state, want); err != nil {
		t.Fatal(err)
	}
	if err := migrateLegacyLayouts(context.Background(), legacy, current, ""); err == nil {
		t.Fatal("migration proceeded despite conflict")
	}
	got, ok, err := readMigrationStopJournal(state)
	if err != nil || !ok || got != want {
		t.Fatalf("conflict discarded an earlier stop record: present=%v err=%v", ok, err)
	}
}

func TestMigrationSerializesLinuxIdleStopThroughExitProof(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("automatic migration is disabled on Windows")
	}
	_, legacyRoot, currentRoot := migrationTestRoots(t)
	legacy := platform.AppLayout{ConfigRoot: legacyRoot, StateRoot: legacyRoot, StateDir: legacyRoot, UserRoot: legacyRoot}
	current := platform.AppLayout{ConfigRoot: currentRoot, StateRoot: currentRoot, StateDir: currentRoot, UserRoot: currentRoot}
	peer := newMigrationCorePeer(t, legacy, migrationCorePeerOptions{})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	first := make(chan error, 1)
	go func() { first <- migrateLegacyLayoutsOn(ctx, "linux", legacy, current, "") }()
	defer func() { cancel(); <-first }()
	select {
	case <-peer.ack:
	case <-time.After(5 * time.Second):
		t.Fatal("no first stop intent received")
	}
	secondCtx, secondCancel := context.WithTimeout(context.Background(), time.Second)
	defer secondCancel()
	err := migrateLegacyLayoutsOn(secondCtx, "linux", legacy, current, "")
	if code := migrationErrorCode(t, err); code != platform.CodeMigrationLocked {
		t.Fatalf("concurrent migration: got %s, want locked", code)
	}
	select {
	case <-peer.ack:
		t.Fatal("concurrent migration submitted a second stop")
	default:
	}
}

func TestMigrationPendingStopWithoutReceiptBlocksEvenWithoutLocks(t *testing.T) {
	_, legacyRoot, currentRoot := migrationTestRoots(t)
	legacy := migrationTestLayout(legacyRoot)
	current := migrationTestLayout(currentRoot)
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

	err = migrateLegacyLayouts(context.Background(), legacy, current, "")
	if code := migrationErrorCode(t, err); code != platform.CodeMigrationFailed {
		t.Fatalf("pending stop code = %q", code)
	}
	if _, err := os.Lstat(legacyRoot); err != nil {
		t.Fatalf("pending stop moved the legacy root: %v", err)
	}
	if _, err := os.Lstat(currentRoot); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("pending stop created the current root: %v", err)
	}
}

func TestMigrationResumesAfterProvenInterruptedStop(t *testing.T) {
	_, legacyRoot, currentRoot := migrationTestRoots(t)
	legacy := migrationTestLayout(legacyRoot)
	current := migrationTestLayout(currentRoot)
	ensureMigrationLayout(t, legacy)
	writeMigrationFile(t, filepath.Join(legacy.UserRoot, platform.InstanceName), []byte(fmt.Sprintf(
		`{"pid":1,"state_dir":%q,"selection":"keep"}`, legacy.StateDir)))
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
	if err := writeMaintenanceReceipt(legacy.StateDir, lifecycle.ExitReceipt{
		Version:           maintenanceReceiptV,
		OperationID:       operation,
		Identity:          view.Identity,
		Build:             view.Build,
		LaunchFingerprint: view.LaunchFingerprint,
		Mode:              lifecycle.ExitModeMaintenance,
		Clean:             true,
	}); err != nil {
		t.Fatal(err)
	}

	if err := migrateLegacyLayouts(context.Background(), legacy, current, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(legacyRoot); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("proven stop did not finish the rename: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(current.StateDir, migrationStopJournalName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("proven stop record was not removed: %v", err)
	}
	instance := readMigrationJSON(t, filepath.Join(current.UserRoot, platform.InstanceName))
	if instance["state_dir"] != current.StateDir || instance["selection"] != "keep" {
		t.Fatalf("resumed migration did not correct instance: %v", instance)
	}
}

func TestMigrationRejectsSymlinkedRuntimeVersionChain(t *testing.T) {
	for _, name := range []string{"runtime", "versions", "version-dir", "manifest"} {
		t.Run(name, func(t *testing.T) {
			base, legacyRoot, currentRoot := migrationTestRoots(t)
			legacy := migrationTestRuntimeLayout(legacyRoot)
			current := migrationTestRuntimeLayout(currentRoot)
			peer := newMigrationCorePeer(t, legacy, migrationCorePeerOptions{finishOnShutdown: true})
			outside := filepath.Join(base, "outside")
			sentinel := filepath.Join(outside, "sentinel")
			writeMigrationFile(t, sentinel, []byte("outside"))
			outsideManifest := filepath.Join(outside, platform.RuntimeManifestName)
			wantManifest := fmt.Appendf(nil, `{"path":%q}`, legacy.StateDir)
			writeMigrationFile(t, outsideManifest, wantManifest)
			versions := filepath.Join(legacy.RuntimeRoot, platform.VersionsDirName)
			link, target := versions, outside
			switch name {
			case "runtime":
				link = legacy.RuntimeRoot
				if err := os.Remove(link); err != nil {
					t.Fatal(err)
				}
			case "version-dir":
				link = filepath.Join(versions, "v1")
			case "manifest":
				link = filepath.Join(versions, "v1", platform.RuntimeManifestName)
				target = outsideManifest
			}
			if err := os.MkdirAll(filepath.Dir(link), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, link); err != nil {
				t.Skipf("symlink unavailable: %v", err)
			}

			err := migrateLegacyLayouts(context.Background(), legacy, current, "")
			if code := migrationErrorCode(t, err); code != platform.CodeMigrationFailed {
				t.Fatalf("symlink chain code = %q", code)
			}
			if raw, err := os.ReadFile(sentinel); err != nil || string(raw) != "outside" {
				t.Fatalf("outside sentinel changed: %q, %v", raw, err)
			}
			select {
			case <-peer.ack:
				t.Fatal("unsafe runtime path was not rejected before stop")
			default:
			}
			if _, err := os.Lstat(currentRoot); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("unsafe chain moved the data root: %v", err)
			}
			if raw, err := os.ReadFile(outsideManifest); err != nil || !bytes.Equal(raw, wantManifest) {
				t.Fatalf("outside manifest changed: %q, %v", raw, err)
			}
			instance, err := os.ReadFile(filepath.Join(legacy.UserRoot, platform.InstanceName))
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Contains(instance, []byte(legacy.StateDir)) {
				t.Fatalf("unsafe chain was rewritten before rejection: %s", instance)
			}
			if _, err := os.Lstat(filepath.Join(outside, platform.InstanceName)); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("migration wrote into the symlink target: %v", err)
			}
		})
	}
}

func TestMigrationRejectsRuntimeDirectoryChangedAfterPreflight(t *testing.T) {
	_, legacyRoot, currentRoot := migrationTestRoots(t)
	legacy, current := migrationTestRuntimeLayout(legacyRoot), migrationTestRuntimeLayout(currentRoot)
	versions := filepath.Join(legacy.RuntimeRoot, platform.VersionsDirName)
	if err := os.MkdirAll(versions, 0o700); err != nil {
		t.Fatal(err)
	}
	peer := newMigrationCorePeer(t, legacy, migrationCorePeerOptions{beforeLifecycle: func() {
		if err := os.Rename(versions, versions+"-saved"); err != nil {
			t.Error(err)
			return
		}
		if err := os.Mkdir(versions, 0o700); err != nil {
			t.Error(err)
		}
	}})
	err := migrateLegacyLayouts(context.Background(), legacy, current, "")
	if code := migrationErrorCode(t, err); code != platform.CodeMigrationFailed {
		t.Fatalf("directory change code = %q", code)
	}
	select {
	case <-peer.ack:
		t.Fatal("directory changed but stop was still submitted")
	default:
	}
	if _, err := os.Lstat(legacyRoot); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(currentRoot); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("directory change moved the source root: %v", err)
	}
}

func TestMigrationWindowsGuardFailsBeforeStoppingOrCreating(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("TCP probe is unavailable on Windows")
	}
	_, legacyRoot, currentRoot := migrationTestRoots(t)
	legacy := migrationTestLayout(legacyRoot)
	current := migrationTestLayout(currentRoot)
	peer := newMigrationCorePeer(t, legacy, migrationCorePeerOptions{finishOnShutdown: true})

	err := migrateLegacyLayoutsOn(context.Background(), "windows", legacy, current, "")
	if code := migrationErrorCode(t, err); code != platform.CodeMigrationFailed {
		t.Fatalf("windows guard code = %q", code)
	}
	select {
	case <-peer.ack:
		t.Fatal("windows guard stopped the legacy Core")
	default:
	}
	if _, err := os.Lstat(filepath.Join(legacy.StateDir, migrationStopJournalName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("windows guard created a stop record: %v", err)
	}
	if _, err := os.Lstat(currentRoot); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("windows guard created the current root: %v", err)
	}

	if err := platform.EnsurePrivateDir(currentRoot); err != nil {
		t.Fatal(err)
	}
	err = migrateLegacyLayoutsOn(context.Background(), "windows", legacy, current, "")
	if code := migrationErrorCode(t, err); code != platform.CodeMigrationConflict {
		t.Fatalf("windows dual-side code = %q", code)
	}
}

func TestMigrationWindowsCurrentOnlyStillFinishesCorrections(t *testing.T) {
	base, legacyRoot, currentRoot := migrationTestRoots(t)
	legacy := migrationTestLayout(legacyRoot)
	current := migrationTestLayout(currentRoot)
	ensureMigrationLayout(t, current)
	writeMigrationFile(t, filepath.Join(current.UserRoot, platform.InstanceName), []byte(fmt.Sprintf(
		`{"pid":1,"state_dir":%q,"selection":"keep"}`, legacy.StateDir)))
	guiPath := filepath.Join(base, "gui-settings.json")
	writeMigrationFile(t, guiPath, []byte(fmt.Sprintf(`{"state_dir":%q}`, legacy.StateRoot)))

	if err := migrateLegacyLayoutsOn(context.Background(), "windows", legacy, current, guiPath); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(legacyRoot); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("current-only correction created the legacy root: %v", err)
	}
	instance := readMigrationJSON(t, filepath.Join(current.UserRoot, platform.InstanceName))
	if instance["state_dir"] != current.StateDir || instance["selection"] != "keep" {
		t.Fatalf("current-only correction did not finish: %v", instance)
	}
	gui := readMigrationJSON(t, guiPath)
	if gui["state_dir"] != current.StateRoot {
		t.Fatalf("current-only GUI correction did not finish: %v", gui)
	}
}

func TestMigrationLegacyLockWithoutIdentityDoesNotMove(t *testing.T) {
	for _, mode := range []string{"user", "state"} {
		t.Run(mode, func(t *testing.T) {
			_, legacyRoot, currentRoot := migrationTestRoots(t)
			legacy := migrationTestLayout(legacyRoot)
			current := migrationTestLayout(currentRoot)
			ensureMigrationLayout(t, legacy)
			var release func() error
			var err error
			if mode == "user" {
				release, err = platform.AcquireUserLockAt(legacy.UserRoot)
			} else {
				release, err = platform.AcquireLock(legacy.StateDir)
			}
			if err != nil {
				t.Fatal(err)
			}
			defer release()
			err = migrateLegacyLayouts(context.Background(), legacy, current, "")
			if code := migrationErrorCode(t, err); code != platform.CodeMigrationIdentity {
				t.Fatalf("lock %s code = %q", mode, code)
			}
			if _, err := os.Lstat(legacyRoot); err != nil {
				t.Fatalf("lock %s moved the legacy root: %v", mode, err)
			}
			if _, err := os.Lstat(currentRoot); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("lock %s created the current root: %v", mode, err)
			}
		})
	}
}

func TestMigrateLegacyDefaultPathsUsesResolvedDefaults(t *testing.T) {
	root := t.TempDir()
	isolateTestHome(t, root)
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
	for _, dir := range []string{legacyLayout.ConfigRoot, legacyLayout.StateRoot} {
		if err := platform.EnsurePrivateDir(dir); err != nil {
			t.Fatal(err)
		}
	}
	if err := migrateLegacyDefaultPaths(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{currentLayout.ConfigRoot, currentLayout.StateRoot} {
		if info, err := os.Lstat(dir); err != nil || !info.IsDir() {
			t.Fatalf("current root %q = %v, %v", dir, info, err)
		}
	}
	for _, dir := range []string{legacyLayout.ConfigRoot, legacyLayout.StateRoot} {
		if _, err := os.Lstat(dir); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("legacy root %q remained: %v", dir, err)
		}
	}
}

func TestClassifyLegacyDataRootsIgnoresLogOnlyRoots(t *testing.T) {
	base := t.TempDir()
	legacy := migrationTestLayoutWithLogs(filepath.Join(base, "legacy"), filepath.Join(base, "legacy-logs"))
	current := migrationTestLayoutWithLogs(filepath.Join(base, "current"), filepath.Join(base, "current-logs"))
	if err := platform.EnsurePrivateDir(legacy.LogRoot); err != nil {
		t.Fatal(err)
	}
	if state, err := classifyLegacyDataRoots(legacy, current); err != nil || state != legacyMigrationNone {
		t.Fatalf("log-only classification = %v, %v; want none", state, err)
	}
	if err := platform.EnsurePrivateDir(legacy.ConfigRoot); err != nil {
		t.Fatal(err)
	}
	if state, err := classifyLegacyDataRoots(legacy, current); err != nil || state != legacyMigrationRequired {
		t.Fatalf("legacy data classification = %v, %v; want required", state, err)
	}
	if err := platform.EnsurePrivateDir(current.ConfigRoot); err != nil {
		t.Fatal(err)
	}
	if state, err := classifyLegacyDataRoots(legacy, current); err != nil || state != legacyMigrationConflict {
		t.Fatalf("conflict classification = %v, %v; want conflict", state, err)
	}
}

func TestPrivacyAncestorUsesRenamedApplicationDirectory(t *testing.T) {
	home := t.TempDir()
	container, legacyName := privacyTestContainerAndLegacyName()
	appName := platform.ApplicationDirName()
	if appName == "" || legacyName == "" {
		t.Fatalf("application names = %q/%q", appName, legacyName)
	}
	state := filepath.Join(home, container, appName, "state")
	if err := platform.EnsurePrivateDir(state); err != nil {
		t.Fatal(err)
	}
	root, err := provisionPrivacyAncestorAt(home, state)
	if err != nil {
		t.Fatalf("new application directory rejected: %v", err)
	}
	if root == nil {
		t.Fatal("no application root")
	}
	_ = root.Close()

	legacyState := filepath.Join(home, container, legacyName, "state")
	if err := platform.EnsurePrivateDir(legacyState); err != nil {
		t.Fatal(err)
	}
	if _, err := provisionPrivacyAncestorAt(home, legacyState); err == nil {
		t.Fatal("legacy application directory was accepted")
	} else {
		var privacyErr *privacy.Error
		if !errors.As(err, &privacyErr) || privacyErr.Code != privacy.CodeConfigurationUnavailable {
			t.Fatalf("legacy directory error = %v", err)
		}
	}
	outsideState := filepath.Join(home, "outside", "state")
	if err := platform.EnsurePrivateDir(outsideState); err != nil {
		t.Fatal(err)
	}
	if _, err := provisionPrivacyAncestorAt(home, outsideState); err == nil {
		t.Fatal("state outside the application directory was accepted")
	}
}

func TestPrivacyAncestorRejectsSymlinkedApplicationDirectory(t *testing.T) {
	home := t.TempDir()
	container, _ := privacyTestContainerAndLegacyName()
	appName := platform.ApplicationDirName()
	if appName == "" {
		t.Fatal("no application directory")
	}
	appDir := filepath.Join(home, container, appName)
	if err := platform.EnsurePrivateDir(filepath.Join(home, container)); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "outside")
	if err := platform.EnsurePrivateDir(outside); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, appDir); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	if _, err := provisionPrivacyAncestorAt(home, filepath.Join(appDir, "state")); err == nil {
		t.Fatal("symlinked application directory was accepted")
	}
}

func privacyTestContainerAndLegacyName() (string, string) {
	switch runtime.GOOS {
	case "darwin":
		return filepath.Join("Library", "Application Support"), platform.LegacyAppDirNameDarwin
	case "linux":
		return filepath.Join(".local", "state"), platform.LegacyAppDirNameLinux
	case "windows":
		return filepath.Join("AppData", "Local"), platform.LegacyAppDirNameWindows
	default:
		return "", ""
	}
}
