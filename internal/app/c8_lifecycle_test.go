package app

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"sluice/internal/config"
	"sluice/internal/platform"
)

type c8Ready struct{ ready chan struct{} }

func (w c8Ready) Write(b []byte) (int, error) {
	select {
	case w.ready <- struct{}{}:
	default:
	}
	return len(b), nil
}

type cancelOnServeReady struct {
	output io.Writer
	cancel context.CancelFunc
}

func (w cancelOnServeReady) Write(b []byte) (int, error) {
	n, err := w.output.Write(b)
	if err == nil && n == len(b) && bytes.HasPrefix(b, []byte("sluice serving data=")) {
		w.cancel()
	}
	return n, err
}

func c8Serve(t *testing.T, relative ...bool) (string, string, context.CancelFunc, <-chan int) {
	t.Helper()
	testMode := os.Getenv("ROUTER_TEST_INSTANCE")
	path, state := c1Files(t, `{"version":1,"models":[],"providers":[],"links":[],"retired":{"providers":[]}}`)
	t.Setenv("ROUTER_TEST_INSTANCE", testMode) // User-lock cases opt out only inside this private home.
	data, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctl, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		data.Close()
		t.Fatal(err)
	}
	raw := fmt.Sprintf("schema_version=4\n[server]\ndata_addr=%q\ncontrol_addr=%q\n", data.Addr().String(), ctl.Addr().String())
	if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.ParseLoaded([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	ready := make(chan struct{}, 1)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan int, 1)
	r := &serveRuntime{loaded: cfg, configPath: path, stateDir: state, stdout: c8Ready{ready}, stderr: io.Discard, listen: func(_, addr string) (net.Listener, error) {
		if addr == cfg.Server.DataAddr {
			return data, nil
		}
		return ctl, nil
	}}
	if len(relative) > 0 && relative[0] {
		cwd, err := os.Getwd()
		if err != nil {
			t.Fatal(err)
		}
		r.configPath, err = filepath.Rel(cwd, path)
		if err != nil {
			t.Fatal(err)
		}
		r.stateDir, err = filepath.Rel(cwd, state)
		if err != nil {
			t.Fatal(err)
		}
	}
	go func() { done <- r.run(ctx) }()
	select {
	case <-ready:
	case code := <-done:
		cancel()
		t.Fatalf("startup failed: %d", code)
	case <-time.After(10 * time.Second):
		cancel()
		t.Fatal("startup timeout")
	}
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(40 * time.Second):
			t.Error("core cleanup timeout")
		}
		data.Close()
		ctl.Close()
	})
	return path, state, cancel, done
}

func TestC8UserLockCoversDifferentStateInitMigrateAndIdentity(t *testing.T) {
	t.Setenv("ROUTER_TEST_INSTANCE", "")
	path, state, _, _ := c8Serve(t)
	defaults, err := platform.DefaultPaths()
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Dir(defaults.StateDir)
	// macOS is the native GUI platform; Linux stores the lock in its state root.
	if filepath.Base(defaults.StateDir) == platform.AppDirNameLinux {
		dir = defaults.StateDir
	}
	raw, err := os.ReadFile(filepath.Join(dir, "instance.json"))
	if err != nil {
		t.Errorf("missing identity: %v", err)
	}
	var identity map[string]any
	_ = json.Unmarshal(raw, &identity)
	if identity["pid"] != float64(os.Getpid()) || identity["state_dir"] != state || identity["test"] != false {
		t.Errorf("wrong identity: %v", identity)
	}
	if st, err := os.Stat(filepath.Join(dir, "instance.json")); err == nil && st.Mode().Perm() != 0600 {
		t.Error("identity not private")
	}
	for _, cmd := range []string{"init", "migrate", "serve"} {
		var out, stderr bytes.Buffer
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		code := Run(ctx, []string{"--config", path, "--state-dir", filepath.Join(filepath.Dir(state), "other"), cmd}, &out, &stderr)
		cancel()
		if code != ExitUnavailable || !strings.Contains(stderr.String(), "已有一个 Core") || !strings.Contains(stderr.String(), fmt.Sprint(os.Getpid())) {
			t.Errorf("%s bypassed user lock: %d %s", cmd, code, stderr.String())
		}
	}
}

func TestC8ShutdownControlAuthIdempotenceAndLogs(t *testing.T) {
	t.Setenv("ROUTER_TEST_INSTANCE", "1")
	path, state, _, _ := c8Serve(t)
	cfg, err := loadRoutingConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	token, err := platform.ReadSecret(state, platform.SecretControlToken)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Timeout: 3 * time.Second}
	for _, tc := range []struct {
		method, path, token string
		status              int
	}{{"POST", "/api/v3/core/shutdown", "", 401}, {"GET", "/api/v3/core/logs", "", 401}, {"GET", "/api/v3/core/logs?tail=-1", string(token), 400}, {"GET", "/api/v3/core/logs?tail=501", string(token), 400}, {"GET", "/api/v3/core/logs?tail=0", string(token), 200}, {"GET", "/api/v3/core/logs?tail=500", string(token), 200}, {"GET", "/api/v3/core/logs", string(token), 200}, {"POST", "/api/v3/core/shutdown", string(token), 202}} {
		req, _ := http.NewRequest(tc.method, "http://"+cfg.Server.ControlAddr+tc.path, nil)
		if tc.token != "" {
			req.Header.Set("Authorization", "Bearer "+tc.token)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != tc.status {
			t.Errorf("%s: status %d want %d", tc.path, resp.StatusCode, tc.status)
		}
		if tc.status == 202 && !strings.Contains(string(raw), `"state":"draining"`) {
			t.Error("shutdown did not acknowledge draining")
		}
	}
}

func TestC8ShutdownSendsOneDrainingEventBeforeClosingSSE(t *testing.T) {
	t.Setenv("ROUTER_TEST_INSTANCE", "1")
	path, state, _, _ := c8Serve(t)
	cfg, _ := loadRoutingConfig(path)
	token, err := platform.ReadSecret(state, platform.SecretControlToken)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Timeout: 5 * time.Second}
	req, _ := http.NewRequest("GET", "http://"+cfg.Server.ControlAddr+"/api/v3/events", nil)
	req.Header.Set("Authorization", "Bearer "+string(token))
	response, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	reader := bufio.NewReader(response.Body)
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			t.Fatal(err)
		}
		if line == "\n" {
			break
		}
	}
	req, _ = http.NewRequest("POST", "http://"+cfg.Server.ControlAddr+"/api/v3/core/shutdown", nil)
	req.Header.Set("Authorization", "Bearer "+string(token))
	ack, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	ack.Body.Close()
	if ack.StatusCode != 202 {
		t.Fatal(ack.StatusCode)
	}
	remaining, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(remaining), "event: core_draining\n") != 1 {
		t.Fatalf("missing or repeated terminal event: %q", remaining)
	}
}

func TestC8ShutdownIdentityPreconditionDoesNotDrainReplacement(t *testing.T) {
	t.Setenv("ROUTER_TEST_INSTANCE", "1")
	path, state, _, _ := c8Serve(t)
	cfg, _ := loadRoutingConfig(path)
	token, err := platform.ReadSecret(state, platform.SecretControlToken)
	if err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequest("POST", "http://"+cfg.Server.ControlAddr+"/api/v3/core/shutdown", nil)
	req.Header.Set("Authorization", "Bearer "+string(token))
	req.Header.Set("X-ModelRouter-Core-Identity", "999999:1")
	resp, err := (&http.Client{Timeout: 3 * time.Second}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 409 {
		t.Fatalf("replacement was not protected: %d", resp.StatusCode)
	}
}
func TestC8StopAcknowledgesExitAndTestSnapshot(t *testing.T) {
	t.Setenv("ROUTER_TEST_INSTANCE", "1")
	path, state, _, _ := c8Serve(t)
	cfg, _ := loadRoutingConfig(path)
	token, err := platform.ReadSecret(state, platform.SecretControlToken)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := fetchSnapshot(context.Background(), cfg.Server.ControlAddr, string(token))
	if err != nil {
		t.Fatal(err)
	}
	var s struct {
		Core struct {
			PID  int  `json:"pid"`
			Test bool `json:"test"`
		}
	}
	if json.Unmarshal(raw, &s) != nil || !s.Core.Test || s.Core.PID != os.Getpid() {
		t.Fatal("missing test identity")
	}
	var out, stderr bytes.Buffer
	code := Run(context.Background(), []string{"--config", path, "--state-dir", state, "stop"}, &out, &stderr)
	if code != 0 || strings.TrimSpace(out.String()) != "已停止" {
		t.Fatalf("stop=%d %s %s", code, out.String(), stderr.String())
	}
}

func TestC8RelativeLaunchPublishesAbsolutePathsForOtherClients(t *testing.T) {
	t.Setenv("ROUTER_TEST_INSTANCE", "")
	path, state, _, _ := c8Serve(t, true)
	identity, err := platform.ReadInstance()
	if err != nil {
		t.Fatal(err)
	}
	if identity.StateDir != state {
		t.Errorf("instance path depends on terminal cwd: %q", identity.StateDir)
	}
	token, err := platform.ReadSecret(state, platform.SecretControlToken)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := fetchSnapshot(context.Background(), identity.ControlAddr, string(token))
	if err != nil {
		t.Fatal(err)
	}
	var s struct {
		Settings struct {
			ConfigPath string `json:"config_path"`
		}
	}
	if err := json.Unmarshal(raw, &s); err != nil {
		t.Fatal(err)
	}
	if s.Settings.ConfigPath != path {
		t.Errorf("snapshot config depends on terminal cwd: %q", s.Settings.ConfigPath)
	}
}
