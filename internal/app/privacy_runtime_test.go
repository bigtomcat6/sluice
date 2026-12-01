package app

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"sluice/internal/config"
	"sluice/internal/platform"
	"sluice/internal/privacy"
	"sluice/internal/session"
	"sluice/internal/store"
)

func TestPrivacyServeAlwaysAttachesOrFailsClosed(t *testing.T) {
	path, state := prepareTestRouterConfig(t, t.TempDir())
	writeConfig(t, path, testConfigTOML(freeLoopbackPair(t)))
	cfg, err := loadRoutingConfig(path)
	if err != nil {
		t.Fatal("configuration fixture")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	rt := &recordingTransport{}
	r := &serveRuntime{loaded: cfg, configPath: path, stateDir: state, stdout: io.Discard, stderr: io.Discard, grace: time.Second, newRoutingDispatcher: offlineDispatcherFactory(rt)}
	var dispatcher *Dispatcher
	r.newRoutingProducer = func(cfg config.Loaded, path string, st *store.Store, d *Dispatcher, q *store.CompletionQueue, rt *session.Runtime) (snapshotProducer, error) {
		dispatcher = d
		return newRoutingSnapshotProducer(cfg, path, st, d, q, rt)
	}
	r.listen = func(network, addr string) (net.Listener, error) {
		if dispatcher == nil || dispatcher.privacyService == nil || dispatcher.privacyJournal == nil {
			t.Error("listen before attach")
		}
		return net.Listen(network, addr)
	}
	done := make(chan int, 1)
	go func() { done <- r.run(ctx) }()
	joined := false
	t.Cleanup(func() {
		cancel()
		if !joined {
			<-done
		}
	})
	waitForHealth(t, cfg.Server.DataAddr)
	client := newOwnedHTTPClient(5 * time.Second)
	defer client.CloseIdleConnections()
	resp, err := postChatWithClient(client, cfg.Server.DataAddr, testDataTokenSentinel)
	if err != nil {
		t.Fatal("real data address")
	}
	body, readErr := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if readErr != nil || resp.StatusCode != 503 || !strings.Contains(string(body), privacy.CodeConfigurationUnavailable) {
		t.Fatal("unavailable policy bypassed")
	}
	if rt.callCount() != 0 {
		t.Fatal("unsafe dispatch")
	}
	if dispatcher.attachPrivacy(dispatcher.privacyService, dispatcher.privacyJournal) == nil {
		t.Fatal("duplicate attachment accepted")
	}
	cancel()
	if code := <-done; code != ExitSuccess {
		t.Fatal("serve join")
	}
	joined = true
	release, err := platform.AcquireLock(state)
	if err != nil {
		t.Fatal("state lease leaked")
	}
	_ = release()
}

func TestPrivacyInitDefaultsAndLegacyGuard(t *testing.T) {
	t.Setenv("ROUTER_TEST_INSTANCE", "1")
	// With no host provisioning premise, init must not claim successful privacy
	// provisioning. Legacy rejection must precede even attempting it.
	root := t.TempDir()
	if os.Chmod(root, 0700) != nil {
		t.Fatal("private synthetic home")
	}
	configPath := filepath.Join(root, "config.toml")
	state := filepath.Join(root, "state")
	if err := os.WriteFile(configPath, []byte(c1Legacy), 0600); err != nil {
		t.Fatal("fixture")
	}
	e := cliEnv{ctx: context.Background(), stdout: io.Discard, stderr: io.Discard, configFlag: configPath, stateFlag: state}
	if e.runInit(nil) != ExitInput {
		t.Fatal("legacy guard")
	}
	for _, name := range []string{"privacy.json", "privacy.key"} {
		if _, err := os.Lstat(filepath.Join(state, name)); !os.IsNotExist(err) {
			t.Fatal("legacy privacy mutation")
		}
	}
	if err := os.Remove(configPath); err != nil {
		t.Fatal("reset synthetic legacy")
	}
	e.deps.privacyAncestor = func(state string) (*os.Root, error) {
		container, err := os.OpenRoot(root)
		if err != nil {
			return nil, err
		}
		defer container.Close()
		return provisionPrivacyInContainer(container, state)
	}
	if e.runInit(nil) != ExitSuccess {
		t.Fatal("new init")
	}
	before := map[string][]byte{}
	for _, name := range []string{"privacy.json", "privacy.key"} {
		p := filepath.Join(state, name)
		raw, err := platform.ReadPrivateFile(p, 1<<20)
		if err != nil {
			t.Fatal("private default missing")
		}
		before[name] = raw
	}
	var defaults struct {
		Settings privacy.Settings `json:"settings"`
	}
	if json.Unmarshal(before["privacy.json"], &defaults) != nil || defaults.Settings.Enabled || !defaults.Settings.Secrets || defaults.Settings.Personal || defaults.Settings.ModelEnabled {
		t.Fatal("unsafe init defaults")
	}
	if e.runInit(nil) != ExitSuccess {
		t.Fatal("repeat v4 init")
	}
	for name, raw := range before {
		after, err := os.ReadFile(filepath.Join(state, name))
		if err != nil || string(raw) != string(after) {
			t.Fatal("repeat init overwrote privacy")
		}
	}
}
