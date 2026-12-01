package platform_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"sluice/internal/control"
	"sluice/scripts/pkgbuild"
)

// Both snapshots come from actual executables. The counting proxy forwards
// bytes unchanged; it never substitutes or mutates a synthetic build envelope.
func TestConfiguredActualPackageBuildPairing(t *testing.T) {
	archive, other := os.Getenv("ROUTER_TEST_ARCHIVE"), os.Getenv("ROUTER_TEST_DIFFERENT_CORE")
	if archive == "" || other == "" {
		t.Skip("NOT_RUN: supply absolute native archive and separately compiled different Core")
	}
	if !filepath.IsAbs(archive) || !filepath.IsAbs(other) {
		t.Fatal("pairing inputs must be absolute")
	}
	dest := t.TempDir()
	if err := pkgbuild.ExtractArchive(archive, dest); err != nil {
		t.Fatal(err)
	}
	roots, err := os.ReadDir(dest)
	if err != nil || len(roots) != 1 {
		t.Fatal("archive root")
	}
	root := filepath.Join(dest, roots[0].Name())
	m, err := pkgbuild.ReadManifest(filepath.Join(root, pkgbuild.ManifestFile))
	if err != nil {
		t.Fatal(err)
	}
	if m.OS != runtime.GOOS || m.Arch != runtime.GOARCH || runtime.GOOS == "windows" {
		t.Skip("NOT_RUN: requires matching Unix host; Windows Job driver unchanged")
	}
	if err := pkgbuild.ValidateExtracted(root, nil); err != nil {
		t.Fatal(err)
	}
	corePath := ""
	for _, executable := range m.Executables {
		if executable.Name != "router-tui" {
			corePath = filepath.Join(root, executable.Path)
		}
	}
	if corePath == "" {
		t.Fatal("package manifest has no Core executable")
	}
	for _, tc := range []struct {
		name, core string
		match      bool
	}{
		{"same-build", corePath, true}, {"different-actual-build", other, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			work := t.TempDir()
			if err := os.Chmod(work, 0700); err != nil {
				t.Fatal(err)
			}
			home, path := filepath.Join(work, "home"), filepath.Join(work, "empty-path")
			for _, dir := range []string{home, path} {
				if err := os.Mkdir(dir, 0700); err != nil {
					t.Fatal(err)
				}
			}
			env := []string{"HOME=" + home, "PATH=" + path}
			cfg, state := filepath.Join(work, "config.toml"), filepath.Join(work, "state")
			flags := []string{"--config", cfg, "--state-dir", state}
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			init := exec.CommandContext(ctx, tc.core, append(append([]string{}, flags...), "init")...)
			init.Dir, init.Env, init.WaitDelay = work, env, 2*time.Second
			_, err := init.CombinedOutput()
			cancel()
			if err != nil {
				t.Fatal("private init failed (output withheld)")
			}
			addr := func() string {
				ln, err := net.Listen("tcp4", "127.0.0.1:0")
				if err != nil {
					t.Fatal(err)
				}
				a := ln.Addr().String()
				ln.Close()
				return a
			}
			dataAddr, controlAddr := addr(), addr()
			// Schema-3 zero-account declaration: the product archive is paired
			// with no injected fake provider and no seeded accounts, so no data
			// request can dispatch.
			config := []byte(`schema_version = 3
[server]
data_addr = "` + dataAddr + `"
control_addr = "` + controlAddr + `"
[endpoints.main]
model = "deepseek-v4.1-flash"
`)
			if err := os.WriteFile(cfg, config, 0600); err != nil {
				t.Fatal(err)
			}
			core := exec.Command(tc.core, append(append([]string{}, flags...), "serve")...)
			core.Dir, core.Env, core.Stdout, core.Stderr = work, env, io.Discard, io.Discard
			if err := core.Start(); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() { done <- core.Wait() }()
			t.Cleanup(func() {
				core.Process.Signal(os.Interrupt)
				select {
				case err := <-done:
					if err != nil {
						t.Error("owned Core nonzero exit")
					}
				case <-time.After(35 * time.Second):
					core.Process.Kill()
					select {
					case <-done:
					case <-time.After(5 * time.Second):
						t.Error("owned Core reap unconfirmed")
					}
					t.Error("owned Core stop timeout")
				}
			})
			client := &http.Client{Transport: &http.Transport{Proxy: nil}, Timeout: 2 * time.Second}
			defer client.CloseIdleConnections()
			ready := false
			deadline := time.Now().Add(10 * time.Second)
			for time.Now().Before(deadline) {
				resp, err := client.Get("http://" + dataAddr + "/healthz")
				if err == nil {
					resp.Body.Close()
					if resp.StatusCode == 200 {
						ready = true
						break
					}
				}
				time.Sleep(25 * time.Millisecond)
			}
			if !ready {
				t.Fatal("private Core not ready")
			}
			token, err := os.ReadFile(filepath.Join(state, "control-token"))
			if err != nil {
				t.Fatal(err)
			}
			controlToken := strings.TrimSpace(string(token))
			r, _ := http.NewRequest("GET", "http://"+controlAddr+"/api/v2/snapshot", nil)
			r.Header.Set("Authorization", "Bearer "+controlToken)
			resp, err := client.Do(r)
			if err != nil {
				t.Fatal("actual snapshot failed")
			}
			raw, err := io.ReadAll(io.LimitReader(resp.Body, 524289))
			resp.Body.Close()
			if err != nil || resp.StatusCode != 200 {
				t.Fatal("actual snapshot failed")
			}
			var envelope struct {
				CoreBuild      control.CoreBuild `json:"core_build"`
				Providers      []json.RawMessage `json:"providers"`
				RecentRequests []json.RawMessage `json:"recent_requests"`
			}
			if json.Unmarshal(raw, &envelope) != nil {
				t.Fatal("actual build envelope invalid")
			}
			expected := control.CoreBuild{Version: m.Version, Commit: m.Commit}
			if (envelope.CoreBuild == expected) != tc.match || envelope.CoreBuild.Version == "dev" || envelope.CoreBuild.Commit == "none" || envelope.CoreBuild.Version == "" || envelope.CoreBuild.Commit == "" {
				t.Fatal("actual Core identity does not prove requested pairing")
			}
			if !tc.match && (envelope.CoreBuild.Version == expected.Version || envelope.CoreBuild.Commit == expected.Commit) {
				t.Fatal("second Core must differ in both Version and Commit")
			}
			var snapshots, events atomic.Int32
			target, _ := url.Parse("http://" + controlAddr)
			proxy := httputil.NewSingleHostReverseProxy(target)
			proxy.Transport = client.Transport
			observer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/v2/snapshot":
					snapshots.Add(1)
				case "/api/v2/events":
					events.Add(1)
				default:
					t.Error("unexpected control path")
				}
				r.Host = controlAddr
				proxy.ServeHTTP(w, r)
			}))
			defer observer.Close()
			ctx, cancel = context.WithTimeout(context.Background(), 15*time.Second)
			tui := exec.CommandContext(ctx, filepath.Join(root, "router-tui"))
			tui.Dir, tui.WaitDelay = root, 2*time.Second
			tui.Env = append(append([]string{}, env...), "ROUTER_TUI_CONTROL_SELFTEST=1", "ROUTER_TUI_CONTROL_SELFTEST_TIMEOUT_MS=3000", "ROUTER_CONTROL_URL="+observer.URL, "ROUTER_CONTROL_TOKEN="+controlToken)
			var stdout, stderr bytes.Buffer
			tui.Stdout, tui.Stderr = &stdout, &stderr
			err = tui.Run()
			cancel()
			if stdout.Len() != 0 || bytes.Contains(stderr.Bytes(), token) || strings.Contains(stderr.String(), controlToken) {
				t.Fatal("TUI pairing leaked output")
			}
			if tc.match {
				if err != nil || stderr.String() != "ROUTER_TUI_CONTROL_SELFTEST {\"connected\":true,\"phase\":\"connected\",\"api_version\":2,\"data_state\":\"ready\"}\n" {
					t.Fatal("same-build TUI pairing failed (output withheld)")
				}
			} else {
				var exit *exec.ExitError
				if !errors.As(err, &exit) || exit.ExitCode() != 1 || stderr.Len() != 0 || snapshots.Load() != 1 || events.Load() != 0 {
					t.Fatal("different-build TUI did not fail silently once before events")
				}
			}
			if len(envelope.Providers) != 0 || len(envelope.RecentRequests) != 0 {
				t.Fatal("zero-account pairing declared a provider or dispatched data")
			}
			t.Logf("actual pairing match=%v snapshots=%d events=%d upstream=0", tc.match, snapshots.Load(), events.Load())
		})
	}
}
