package app

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"sluice/internal/platform"
	"sluice/internal/privacy"
	"sluice/internal/privacy/pii"
)

// Build only the existing synthetic Go protocol peer, never the native product
// or a real model. The installer still verifies its exact archive and contents.
func privacyActiveHelperInstaller(t *testing.T, state string) (*pii.Installer, string) {
	t.Helper()
	control, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal("helper control fixture")
	}
	binaryPath := filepath.Join(control, "synthetic-helper")
	cmd := exec.Command(filepath.Join(runtime.GOROOT(), "bin", "go"), "build", "-ldflags", "-X=main.mode=gate -X=main.controlDir="+control, "-o", binaryPath, "../privacy/pii/testdata/fake_helper.go")
	if out, err := cmd.CombinedOutput(); err != nil {
		_ = out
		t.Fatal("synthetic helper compilation")
	}
	binary, err := os.ReadFile(binaryPath)
	if err != nil {
		t.Fatal("synthetic helper bytes")
	}
	if os.WriteFile(filepath.Join(control, "gate-tag"), []byte("app-lifecycle"), 0600) != nil {
		t.Fatal("gate fixture")
	}
	files := map[string][]byte{"pf-serve": binary, "LICENSE-privacy-filter.cpp": []byte("synthetic license"), "LICENSE-ggml": []byte("synthetic license")}
	target := runtime.GOOS + "-" + runtime.GOARCH
	if runtime.GOOS == "windows" {
		delete(files, "pf-serve")
		files["pf-serve.exe"] = binary
		files["pf-serve-vulkan.exe"] = binary
	} else if runtime.GOOS == "linux" && runtime.GOARCH == "amd64" {
		// Only linux-amd64 carries the Vulkan helper.
		files["pf-serve-vulkan"] = binary
	}
	var archive bytes.Buffer
	zw := zip.NewWriter(&archive)
	for name, data := range files {
		h := &zip.FileHeader{Name: name, Method: zip.Deflate}
		h.SetMode(0600)
		if len(name) >= 8 && name[:8] == "pf-serve" {
			h.SetMode(0700)
		}
		w, err := zw.CreateHeader(h)
		if err != nil {
			t.Fatal("helper archive")
		}
		if _, err = w.Write(data); err != nil {
			t.Fatal("helper archive bytes")
		}
	}
	if zw.Close() != nil {
		t.Fatal("helper archive close")
	}
	model := []byte("synthetic-model-no-inference")
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/model":
			_, _ = w.Write(model)
		case "/helper":
			_, _ = w.Write(archive.Bytes())
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	digest := func(raw []byte) string { sum := sha256.Sum256(raw); return hex.EncodeToString(sum[:]) }
	manifest := pii.Manifest{Model: pii.Artifact{ID: "privacy-filter-q8", URL: srv.URL + "/model", SHA256: digest(model), Size: int64(len(model))}, Helpers: map[string]pii.Artifact{target: {ID: "pf-serve", URL: srv.URL + "/helper", SHA256: digest(archive.Bytes()), Target: target}}}
	installer, err := pii.NewInstaller(context.Background(), state, manifest, pii.InstallDeps{Client: srv.Client()})
	if err != nil {
		t.Fatal("helper installer")
	}
	if _, err := installer.Start(); err != nil {
		t.Fatal("synthetic install start")
	}
	deadline := time.Now().Add(10 * time.Second)
	for installer.Status().Downloading && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if !installer.Status().Installed {
		t.Fatal("synthetic install verification")
	}
	return installer, control
}

func TestPrivacyRealServeActiveHelperShutdown(t *testing.T) {
	t.Setenv("ROUTER_TEST_INSTANCE", "1")
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	path, state := prepareTestRouterConfig(t, root)
	if os.Chmod(filepath.Dir(state), 0700) != nil {
		t.Fatal("private synthetic container")
	}
	writeConfig(t, path, testConfigTOML(freeLoopbackPair(t)))
	cfg, err := loadRoutingConfig(path)
	if err != nil {
		t.Fatal("configuration fixture")
	}
	container, err := os.OpenRoot(filepath.Dir(state))
	if err != nil {
		t.Fatal("container pin")
	}
	defer container.Close()
	if RunWithPrivacyContainer(context.Background(), []string{"--config", path, "--state-dir", state, "init"}, io.Discard, io.Discard, container) != ExitSuccess {
		t.Fatal("privacy before synthetic model installation")
	}
	installer, control := privacyActiveHelperInstaller(t, state)
	anchor, err := provisionPrivacyInContainer(container, state)
	if err != nil {
		t.Fatal("ancestor fixture")
	}
	defer anchor.Close()
	started := make(chan *exec.Cmd, 1)
	var owned *privacyRuntime
	rt := &recordingTransport{}
	rt.set(func(*http.Request, int) (*http.Response, error) { return hotResponse(200, hotOK), nil })
	r := &serveRuntime{loaded: cfg, configPath: path, stateDir: state, stdout: io.Discard, stderr: io.Discard, grace: 5 * time.Second, newRoutingDispatcher: offlineDispatcherFactory(rt)}
	r.newPrivacyRuntime = func(ctx context.Context, state string) (*privacyRuntime, error) {
		var err error
		owned, err = assemblePrivacyRuntimeWithDeps(ctx, state, anchor, privacyAssemblyDeps{backend: pii.BackendDeps{Installer: installer, Start: func(cmd *exec.Cmd) error {
			err := cmd.Start()
			if err == nil {
				started <- cmd
			}
			return err
		}}})
		if err != nil {
			return owned, err
		}
		snap := owned.service.Inspect()
		settings := snap.Settings
		settings.Enabled = true
		settings.Personal = true
		settings.ModelEnabled = true
		settings.ModelID = privacy.ModelPrivacyFilter
		_, err = owned.service.Update(ctx, privacy.UpdateRequest{BaseRevision: snap.Revision, Settings: settings})
		return owned, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan int, 1)
	go func() { done <- r.run(ctx) }()
	joined := false
	t.Cleanup(func() {
		cancel()
		_ = os.WriteFile(filepath.Join(control, "release-app-lifecycle"), nil, 0600)
		if !joined {
			<-done
		}
	})
	waitForHealth(t, cfg.Server.DataAddr)
	client := newOwnedHTTPClient(10 * time.Second)
	defer client.CloseIdleConnections()
	// Draining is unconditional once the stop decision wins, even while this
	// request's privacy batch is active. Releasing the helper batch must then
	// end at the post-privacy pre-dispatch safety exit, never a 200 or a send.
	requestDone := make(chan error, 1)
	go func() {
		resp, err := postChatWithClient(client, cfg.Server.DataAddr, testDataTokenSentinel)
		if err == nil {
			body, readErr := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			switch {
			case readErr != nil:
				err = readErr
			case resp.StatusCode != http.StatusServiceUnavailable:
				err = fmt.Errorf("unexpected status %d", resp.StatusCode)
			default:
				var failure struct {
					Error struct {
						Code string `json:"code"`
					} `json:"error"`
				}
				if decodeErr := json.Unmarshal(body, &failure); decodeErr != nil {
					err = fmt.Errorf("decode post-privacy failure: %w", decodeErr)
				} else if failure.Error.Code != "config_changed" {
					err = fmt.Errorf("unexpected post-privacy failure code %q", failure.Error.Code)
				}
			}
		}
		requestDone <- err
	}()
	var process *exec.Cmd
	select {
	case process = <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("helper did not start")
	}
	deadline := time.Now().Add(5 * time.Second)
	active := false
	for time.Now().Before(deadline) {
		if info, err := os.Stat(filepath.Join(control, "batches.log-app-lifecycle")); err == nil && info.Size() > 0 {
			active = true
			break
		}
		time.Sleep(time.Millisecond)
	}
	if !active {
		t.Fatal("helper did not claim actual inference batch")
	}
	// A separate GUI/client cancellation cannot end the Core-owned helper.
	gui, guiCancel := context.WithCancel(context.Background())
	guiCancel()
	<-gui.Done()
	if !owned.backend.Status().Running {
		t.Fatal("helper not active independently of GUI")
	}
	cancel()
	select {
	case <-done:
		joined = true
		t.Fatal("Core did not drain active helper request")
	case <-time.After(30 * time.Millisecond):
	}
	if os.WriteFile(filepath.Join(control, "release-app-lifecycle"), nil, 0600) != nil {
		t.Fatal("helper release")
	}
	if err := <-requestDone; err != nil {
		t.Fatalf("active helper request did not end at the drain safety exit: %v", err)
	}
	if calls := rt.callCount(); calls != 0 {
		t.Fatalf("draining helper request made %d upstream round trips; want 0", calls)
	}
	if <-done != ExitSuccess {
		t.Fatal("Core helper join")
	}
	joined = true
	if process.ProcessState == nil || !process.ProcessState.Exited() {
		t.Fatal("helper not joined before return")
	}
	if owned.backend.Status().Running || owned.service.Freeze().Revision() != "" {
		t.Fatal("detector admission survived Core")
	}
	if _, err := container.Stat("."); err != nil {
		t.Fatal("borrowed pin closed")
	}
	release, err := platform.AcquireLock(state)
	if err != nil {
		t.Fatal("state lease survived helper join")
	}
	_ = release()
}
