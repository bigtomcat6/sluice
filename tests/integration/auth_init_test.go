// Package integration: R-01 proof that the tokens produced by the real
// `sluice init` command authenticate both the data and control planes.
//
// This scenario calls the exported app.Run entry for init, serve and status
// against a temporary synthetic config/state root and free loopback ports. It
// never reads a real home/config/auth file and never contacts a provider: the
// package fake transport delegates only the exact loopback host:ports and fails
// closed on every other host.
package integration

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"sluice/internal/app"
	"sluice/internal/control"
	"sluice/internal/platform"
)

// TestInitGeneratedTokensAuthenticateDataAndControl is the R-01 end-to-end
// regression: actual init-generated bearer tokens must be printable base64url
// text that the live Core accepts as Authorization values, while the session
// HMAC key stays 32 raw bytes.
func TestInitGeneratedTokensAuthenticateDataAndControl(t *testing.T) {
	t.Setenv("ROUTER_TEST_INSTANCE", "1")
	root, rootErr := filepath.EvalSymlinks(t.TempDir())
	if rootErr != nil || os.Chmod(root, 0700) != nil {
		t.Fatal("synthetic container provisioning")
	}
	t.Setenv("HOME", root)
	t.Setenv("USERPROFILE", root)
	t.Setenv("APPDATA", filepath.Join(root, "appdata"))
	t.Setenv("LOCALAPPDATA", filepath.Join(root, "localappdata"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(root, "data-home"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "config-home"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(root, "state-home"))
	configDir := filepath.Join(root, "cfg")
	configPath := filepath.Join(configDir, "config.toml")
	stateDir := filepath.Join(root, "state")

	// 1. The real init command creates the config template and secrets.
	var initOut, initErr bytes.Buffer
	if code := runInPrivacyContainer(context.Background(),
		[]string{"--config", configPath, "--state-dir", stateDir, "init"}, &initOut, &initErr, root); code != app.ExitSuccess {
		t.Fatalf("init: code=%d stderr=%s", code, initErr.String())
	}

	// 4. Read the actual generated secrets back through the platform boundary.
	dataToken, err := platform.ReadSecret(stateDir, platform.SecretDataToken)
	if err != nil {
		t.Fatalf("read data token: %v", err)
	}
	controlToken, err := platform.ReadSecret(stateDir, platform.SecretControlToken)
	if err != nil {
		t.Fatalf("read control token: %v", err)
	}
	hmacKey, err := platform.ReadSecret(stateDir, platform.SecretSessionHMACKey)
	if err != nil {
		t.Fatalf("read hmac key: %v", err)
	}

	for name, token := range map[string][]byte{
		platform.SecretDataToken:    dataToken,
		platform.SecretControlToken: controlToken,
	} {
		if len(token) != platform.BearerTokenEncodedBytes {
			t.Fatalf("%s length = %d, want %d (printable base64url text)", name, len(token), platform.BearerTokenEncodedBytes)
		}
		decoded, err := base64.RawURLEncoding.DecodeString(string(token))
		if err != nil {
			t.Fatalf("%s is not base64url text: %v", name, err)
		}
		if len(decoded) != platform.BearerTokenEntropyBytes {
			t.Fatalf("%s entropy length = %d, want %d", name, len(decoded), platform.BearerTokenEntropyBytes)
		}
	}
	if len(hmacKey) != platform.SessionHMACKeyBytes {
		t.Fatalf("hmac key length = %d, want %d raw bytes", len(hmacKey), platform.SessionHMACKeyBytes)
	}
	if bytes.Equal(dataToken, controlToken) {
		t.Fatal("data and control tokens must differ")
	}

	// 2. Replace the intentionally incomplete template with a valid synthetic
	// configuration on free loopback ports.
	dataAddr, controlAddr := freeLoopbackPair(t)
	// Ordered private accounts: the two sentinel env accounts keep the control
	// snapshot fully populated (providers/upstreams/selections) so the frozen
	// API2 decoder stays compatible. No key is embedded.
	writeScenarioConfig(t, configPath, stateDir, []byte(t16ConfigTOML(dataAddr, controlAddr)), envAccountsDoc(
		envAccount{ID: "opencode-go", Template: "opencode-go", Env: "OPENCODE_GO_API_KEY"},
		envAccount{ID: "openrouter", Template: "openrouter", Env: "OPENROUTER_API_KEY"},
	))

	// 3. Start the real Core under the process-global transport guard with the
	// package fake transport installed. Loopback is delegated to the real
	// listener; any provider host would fail closed and be recorded.
	coreTransportMu.Lock()
	prevTransport := http.DefaultTransport
	stdout := &syncBuffer{}
	stderr := &syncBuffer{}
	t.Setenv("OPENCODE_GO_API_KEY", t16GoKey)
	t.Setenv("OPENROUTER_API_KEY", t16ORKey)

	fake := newFakeUpstream(noProxyTransport(prevTransport), nil, nil,
		map[string]bool{dataAddr: true, controlAddr: true})
	http.DefaultTransport = fake

	ctx, cancel := context.WithTimeout(context.Background(), waitBudget(35*time.Second))
	coreDone := make(chan struct{})
	var exitMu sync.Mutex
	exitCode := 0
	var joinOnce sync.Once
	join := func() int {
		joinOnce.Do(func() {
			cancel()
			<-coreDone
			http.DefaultTransport = prevTransport
			coreTransportMu.Unlock()
		})
		exitMu.Lock()
		defer exitMu.Unlock()
		return exitCode
	}
	// The cleanup is the single release path, so the transport guard can never
	// be released while the Core goroutine is still alive.
	defer join()

	go func() {
		code := runInPrivacyContainer(ctx, []string{"--config", configPath, "--state-dir", stateDir, "serve"}, stdout, stderr, root)
		exitMu.Lock()
		exitCode = code
		exitMu.Unlock()
		close(coreDone)
	}()

	deadline := time.Now().Add(waitBudget(5 * time.Second))
	for time.Now().Before(deadline) && !strings.Contains(stdout.String(), "sluice serving") {
		select {
		case <-coreDone:
			t.Fatalf("serve exited before readiness: exit=%d stderr=%s", join(), stderr.String())
		default:
		}
		time.Sleep(5 * time.Millisecond)
	}
	if !strings.Contains(stdout.String(), "sluice serving") {
		t.Fatalf("router never became ready: stdout=%q stderr=%q", stdout.String(), stderr.String())
	}

	client := &http.Client{Timeout: waitBudget(5 * time.Second)}

	// 5. Authenticated data request with the generated data token and exact Host.
	req, err := http.NewRequest(http.MethodGet, "http://"+dataAddr+"/v1/models", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+string(dataToken))
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("data request: %v", err)
	}
	dataBody, _ := drainBody(resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("data token status = %d, want 200 (%s)", resp.StatusCode, dataBody)
	}

	// 7. A syntactically valid but wrong token is rejected with 401.
	wrong, err := http.NewRequest(http.MethodGet, "http://"+dataAddr+"/v1/models", nil)
	if err != nil {
		t.Fatal(err)
	}
	wrong.Header.Set("Authorization", "Bearer "+string(controlToken))
	wrongResp, err := client.Do(wrong)
	if err != nil {
		t.Fatalf("wrong-token request: %v", err)
	}
	_, _ = drainBody(wrongResp)
	if wrongResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("wrong token status = %d, want 401", wrongResp.StatusCode)
	}

	// 6. status --json uses the generated control token to authenticate the
	// control plane.
	var statusOut, statusErr bytes.Buffer
	if code := app.Run(ctx,
		[]string{"--config", configPath, "--state-dir", stateDir, "status", "--json"}, &statusOut, &statusErr); code != app.ExitSuccess {
		t.Fatalf("status: code=%d stderr=%s", code, statusErr.String())
	}
	var snapshot control.Snapshot
	if err := json.Unmarshal(statusOut.Bytes(), &snapshot); err != nil {
		t.Fatalf("status --json is not valid JSON: %v (%s)", err, statusOut.String())
	}
	if snapshot.APIVersion != control.APIVersion || snapshot.DataState != control.DataStateReady {
		t.Fatalf("unexpected snapshot: api_version=%d data_state=%q", snapshot.APIVersion, snapshot.DataState)
	}

	// 8. Cancel the Core and assert a clean exit.
	if code := join(); code != app.ExitSuccess {
		t.Fatalf("core exit = %d, want clean shutdown; stderr=%s", code, stderr.String())
	}
	assertSafeCoreLogs(t, stderr.String())

	// 9. No provider request was made and no unknown host was reached.
	goCount, orCount, _ := fake.counts()
	if goCount != 0 || orCount != 0 {
		t.Fatalf("init auth scenario contacted a provider: go=%d or=%d", goCount, orCount)
	}
	if unknown := fake.unknownHosts(); len(unknown) != 0 {
		t.Fatalf("init auth scenario reached unknown hosts: %v", unknown)
	}
}

// drainBody reads and closes a response body so the test can inspect it and the
// connection is always released.
func drainBody(resp *http.Response) ([]byte, error) {
	defer resp.Body.Close()
	var buf bytes.Buffer
	if _, err := buf.ReadFrom(resp.Body); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
