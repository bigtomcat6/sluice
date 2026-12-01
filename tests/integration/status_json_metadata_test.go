package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"sluice/internal/app"
	"sluice/internal/control"
	"sluice/internal/credentials"
	"sluice/internal/platform"
	"sluice/internal/protocol"
	"sluice/internal/routepolicy"
)

// TestStatusJSONProviderMetadataDoesNotLeakSecrets exercises the production
// CLI entrypoint for `status --json` against a real private fixture Core and
// the production control snapshot producer. The decoded snapshot must carry the
// exact provider ID and base URL while neither the raw JSON nor stderr may
// expose the synthetic managed provider key, its trailing 16 characters, or
// either generated installation token. The fixture provider points at a local
// fake upstream so any accidental dispatch is observable and no real provider
// is reachable.
func TestStatusJSONProviderMetadataDoesNotLeakSecrets(t *testing.T) {
	const providerID = "status-fixture"
	providerKey := "synthetic-provider-key-" + "Zq4T7xWm2Rb9LpKd"
	const providerKeyTail = "Zq4T7xWm2Rb9LpKd"

	t.Setenv("ROUTER_TEST_INSTANCE", "1")
	// An inherited runtime root belongs to another test instance (or a real
	// installation on macOS). This fixture needs none, so clear it before
	// serve can take that root's lock or write and remove its instance record.
	t.Setenv("ROUTER_TEST_RUNTIME_ROOT", "")
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil || os.Chmod(root, 0700) != nil {
		t.Fatal("synthetic container provisioning")
	}
	t.Setenv("HOME", root)
	t.Setenv("USERPROFILE", root)
	t.Setenv("APPDATA", filepath.Join(root, "appdata"))
	t.Setenv("LOCALAPPDATA", filepath.Join(root, "localappdata"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(root, "data-home"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "config-home"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(root, "state-home"))
	configPath := filepath.Join(root, "config.toml")
	stateDir := filepath.Join(root, "state")

	// The real init command creates the three independent synthetic installation
	// secrets and the private state container. Tokens are read back only to
	// prove that status output never reproduces them.
	var initOut, initErr bytes.Buffer
	if code := runInPrivacyContainer(context.Background(),
		[]string{"--config", configPath, "--state-dir", stateDir, "init"}, &initOut, &initErr, root); code != app.ExitSuccess {
		t.Fatalf("init exit=%d stderr=%q", code, initErr.String())
	}
	dataToken, err := platform.ReadSecret(stateDir, platform.SecretDataToken)
	if err != nil {
		t.Fatalf("read data token: %v", err)
	}
	controlToken, err := platform.ReadSecret(stateDir, platform.SecretControlToken)
	if err != nil {
		t.Fatalf("read control token: %v", err)
	}

	// A loopback fake upstream is the configured provider base_url. Status is a
	// control read only; any hit here means the Core contacted a provider.
	var upstreamHits atomic.Int64
	upstream := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		upstreamHits.Add(1)
	}))
	t.Cleanup(upstream.Close)
	baseURL := upstream.URL + "/v1"

	dataAddr, controlAddr := freeLoopbackPair(t)
	toml := fmt.Sprintf("schema_version = 4\n[server]\ndata_addr = %q\ncontrol_addr = %q\n", dataAddr, controlAddr)
	if err := os.WriteFile(configPath, []byte(toml), 0600); err != nil {
		t.Fatal(err)
	}
	doc := credentials.RouterDocument{
		Version: credentials.RouterVersionCurrent,
		Models:  []credentials.RouterModel{{ID: "status-model", ContextLimit: 4096, OutputLimit: 1024}},
		Providers: []credentials.RouterProvider{{
			ID: providerID, Name: "Status Fixture Provider", BaseURL: baseURL,
			Protocol: protocol.OpenAIChat,
			Auth:     credentials.RouterAuth{Type: credentials.AuthTypeAPI, Key: providerKey},
			Models:   []credentials.RouterProviderModel{{Model: "status-model", Upstream: "status-upstream"}},
		}},
		Links:   []credentials.RouterLink{{ID: "build", Models: []string{"status-model"}, Model: "status-model", Route: []routepolicy.Card{{Provider: providerID}}, Attempts: 1}},
		Retired: credentials.RouterRetired{Providers: []string{}},
	}
	if _, err := credentials.WriteRouter(filepath.Join(stateDir, "router.json"), doc); err != nil {
		t.Fatalf("write fixture router: %v", err)
	}
	// Non-vacuity: the key must really be on disk, or the absence checks below
	// would pass without proving anything.
	storedRouter, err := os.ReadFile(filepath.Join(stateDir, "router.json"))
	if err != nil {
		t.Fatalf("read fixture router: %v", err)
	}
	for _, value := range []string{providerKey, providerKeyTail} {
		if !strings.Contains(string(storedRouter), value) {
			t.Fatal("fixture router does not store the synthetic provider key")
		}
	}

	stdout, stderr := &syncBuffer{}, &syncBuffer{}
	ctx, cancel := context.WithTimeout(context.Background(), waitBudget(35*time.Second))
	done := make(chan int, 1)
	go func() {
		done <- runInPrivacyContainer(ctx, []string{"--config", configPath, "--state-dir", stateDir, "serve"}, stdout, stderr, root)
	}()
	var stopOnce sync.Once
	stop := func() {
		stopOnce.Do(func() {
			cancel()
			select {
			case code := <-done:
				if code != app.ExitSuccess {
					t.Errorf("fixture Core exit=%d stderr=%s", code, stderr.String())
				}
			case <-time.After(waitBudget(10 * time.Second)):
				t.Error("fixture Core join timeout")
			}
		})
	}
	t.Cleanup(stop)

	deadline := time.Now().Add(waitBudget(8 * time.Second))
	for time.Now().Before(deadline) && !strings.Contains(stdout.String(), "sluice serving") {
		select {
		case code := <-done:
			done <- code
			t.Fatalf("fixture Core exited before readiness: exit=%d stderr=%s", code, stderr.String())
		default:
		}
		time.Sleep(5 * time.Millisecond)
	}
	if !strings.Contains(stdout.String(), "sluice serving") {
		t.Fatalf("fixture Core start timeout: stdout=%q", stdout.String())
	}

	var statusOut, statusErr bytes.Buffer
	if code := app.Run(ctx,
		[]string{"--config", configPath, "--state-dir", stateDir, "status", "--json"}, &statusOut, &statusErr); code != app.ExitSuccess {
		t.Fatalf("status --json exit=%d stderr=%q", code, statusErr.String())
	}
	var snapshot control.Snapshot
	if err := json.Unmarshal(statusOut.Bytes(), &snapshot); err != nil {
		t.Fatalf("status --json is not valid JSON: %v", err)
	}
	if len(snapshot.Providers) != 1 ||
		snapshot.Providers[0].ID != providerID ||
		snapshot.Providers[0].Name != "Status Fixture Provider" ||
		snapshot.Providers[0].BaseURL != baseURL ||
		snapshot.Providers[0].API != "openai-compatible" ||
		snapshot.Providers[0].CredentialSource != credentials.KindManagedLocal {
		t.Fatalf("decoded provider metadata = %+v", snapshot.Providers)
	}
	provider := snapshot.Providers[0]
	t.Logf("decoded provider metadata: id=%q name=%q api=%q base_url=%q credential_source=%q",
		provider.ID, provider.Name, provider.API, provider.BaseURL, provider.CredentialSource)

	if hits := upstreamHits.Load(); hits != 0 {
		t.Fatalf("status contacted the provider upstream %d times", hits)
	}

	// Join the Core before scanning its stderr so shutdown output is covered too.
	stop()

	// The installation secret files are documented, but status --json has no
	// contract reason to name them: doing so would expose the private state
	// layout. Forbid both token values and the literal file names, and the
	// provider key in full and by its trailing 16 characters.
	forbidden := []struct {
		name  string
		value string
	}{
		{"provider key", providerKey},
		{"provider key tail", providerKeyTail},
		{"data token value", string(dataToken)},
		{"control token value", string(controlToken)},
		{"data token file name", platform.SecretDataToken},
		{"control token file name", platform.SecretControlToken},
	}
	for _, secret := range forbidden {
		if strings.Contains(statusOut.String(), secret.value) {
			t.Fatalf("status --json leaked the synthetic %s", secret.name)
		}
		if strings.Contains(statusErr.String(), secret.value) {
			t.Fatalf("status --json stderr leaked the synthetic %s", secret.name)
		}
		if strings.Contains(stderr.String(), secret.value) {
			t.Fatalf("fixture Core stderr leaked the synthetic %s", secret.name)
		}
	}
	if !strings.Contains(statusOut.String(), providerID) || !strings.Contains(statusOut.String(), baseURL) {
		t.Fatal("status --json omitted decoded provider metadata")
	}
}
