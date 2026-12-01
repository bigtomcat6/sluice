package app

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func runCLIWithPrivacyContainer(t *testing.T, ownedContainer string, args ...string) (int, string, string) {
	t.Helper()
	if os.Chmod(ownedContainer, 0700) != nil {
		t.Fatal("private fixture container")
	}
	container, err := os.OpenRoot(ownedContainer)
	if err != nil {
		t.Fatal("fixture container pin")
	}
	defer container.Close()
	var out, stderr bytes.Buffer
	code := RunWithPrivacyContainer(context.Background(), args, &out, &stderr, container)
	return code, out.String(), stderr.String()
}

func TestPrivacyContainerInvocationAuthority(t *testing.T) {
	t.Setenv("ROUTER_TEST_INSTANCE", "1")
	for _, mode := range []string{"valid", "nil", "closed", "outside", "symlink", "replaced", "nonprivate", "ordinary"} {
		t.Run(mode, func(t *testing.T) {
			base, canonicalErr := filepath.EvalSymlinks(t.TempDir())
			if canonicalErr != nil {
				t.Fatal("fixture canonical path")
			}
			if os.Chmod(base, 0700) != nil {
				t.Fatal("fixture mode")
			}
			containerPath := filepath.Join(base, "container")
			if os.Mkdir(containerPath, 0700) != nil {
				t.Fatal("fixture container")
			}
			container, err := os.OpenRoot(containerPath)
			if err != nil {
				t.Fatal("fixture pin")
			}
			defer container.Close()
			state := filepath.Join(containerPath, "application", "state")
			supplied := container
			switch mode {
			case "nil":
				supplied = nil
			case "closed":
				_ = container.Close()
			case "outside":
				state = filepath.Join(base, "outside", "state")
			case "symlink":
				if os.Mkdir(filepath.Join(base, "target"), 0700) != nil || os.Symlink(filepath.Join(base, "target"), filepath.Join(containerPath, "application")) != nil {
					t.Fatal("fixture link")
				}
			case "replaced":
				if os.Rename(containerPath, filepath.Join(base, "old")) != nil || os.Mkdir(containerPath, 0700) != nil {
					t.Fatal("fixture replacement")
				}
			case "nonprivate":
				if os.Mkdir(filepath.Join(containerPath, "application"), 0755) != nil || os.Chmod(filepath.Join(containerPath, "application"), 0755) != nil {
					t.Fatal("fixture nonprivate")
				}
			}
			args := []string{"--config", filepath.Join(base, "config.toml"), "--state-dir", state, "init"}
			var code int
			if mode == "ordinary" {
				code = Run(context.Background(), args, io.Discard, io.Discard)
			} else {
				code = RunWithPrivacyContainer(context.Background(), args, io.Discard, io.Discard, supplied)
			}
			if (code == ExitSuccess) != (mode == "valid") {
				t.Fatalf("authority mode %s: code %d", mode, code)
			}
			if mode == "valid" {
				if _, err := container.Stat("."); err != nil {
					t.Fatal("borrowed root closed")
				}
				if RunWithPrivacyContainer(context.Background(), args, io.Discard, io.Discard, container) != ExitSuccess {
					t.Fatal("repeat init")
				}
			}
		})
	}
}

func TestPrivacyContainerParallelInvocations(t *testing.T) {
	t.Setenv("ROUTER_TEST_INSTANCE", "1")
	const count = 8
	var wg sync.WaitGroup
	for i := 0; i < count; i++ {
		base, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil || os.Chmod(base, 0700) != nil {
			t.Fatal("container fixture")
		}
		container, err := os.OpenRoot(base)
		if err != nil {
			t.Fatal("container pin")
		}
		args := []string{"--config", filepath.Join(base, "config.toml"), "--state-dir", filepath.Join(base, "application", "state"), "init"}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer container.Close()
			if RunWithPrivacyContainer(context.Background(), args, io.Discard, io.Discard, container) != ExitSuccess {
				t.Error("isolated invocation")
			}
			if _, err := container.Stat("application/state/privacy.json"); err != nil {
				t.Error("isolated authority or borrowed ownership")
			}
		}()
	}
	wg.Wait()
}

func TestPrivacyContainerExportedServeBorrowedRoot(t *testing.T) {
	t.Setenv("ROUTER_TEST_INSTANCE", "1")
	for _, mode := range []string{"startup_canceled", "listener_failure", "shutdown"} {
		t.Run(mode, func(t *testing.T) {
			base, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil || os.Chmod(base, 0700) != nil {
				t.Fatal("private synthetic container")
			}
			path, state := prepareTestRouterConfig(t, base)
			data, control := freeLoopbackPair(t)
			if mode == "listener_failure" {
				ln, err := net.Listen("tcp4", "127.0.0.1:0")
				if err != nil {
					t.Fatal("listener fixture")
				}
				defer ln.Close()
				data = ln.Addr().String()
			}
			writeConfig(t, path, "schema_version=4\n[server]\ndata_addr=\""+data+"\"\ncontrol_addr=\""+control+"\"\n")
			container, err := os.OpenRoot(base)
			if err != nil {
				t.Fatal("container pin")
			}
			defer container.Close()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if mode == "startup_canceled" {
				cancel()
			}
			done := make(chan int, 1)
			go func() {
				done <- RunWithPrivacyContainer(ctx, []string{"--config", path, "--state-dir", state, "serve"}, io.Discard, io.Discard, container)
			}()
			joined := false
			t.Cleanup(func() {
				cancel()
				if !joined {
					<-done
				}
			})
			want := ExitUnavailable
			if mode == "shutdown" {
				waitForHealth(t, data)
				cancel()
				want = ExitSuccess
			}
			if <-done != want {
				t.Fatal("serve exit")
			}
			joined = true
			if _, err := container.Stat("."); err != nil {
				t.Fatal("exported invocation closed borrowed root")
			}
		})
	}
}

func TestPrivacyContainerServeAuthorityAndBorrowedLifetime(t *testing.T) {
	t.Setenv("ROUTER_TEST_INSTANCE", "1")
	for _, mode := range []string{"valid", "nil", "closed", "outside", "symlink", "replaced", "nonprivate", "marker", "ordinary"} {
		t.Run(mode, func(t *testing.T) {
			base, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil || os.Chmod(base, 0700) != nil {
				t.Fatal("container fixture")
			}
			path, state := prepareTestRouterConfig(t, base)
			writeConfig(t, path, testConfigTOML(freeLoopbackPair(t)))
			cfg, err := loadRoutingConfig(path)
			if err != nil {
				t.Fatal("configuration fixture")
			}
			container, err := os.OpenRoot(base)
			if err != nil {
				t.Fatal("container pin")
			}
			defer container.Close()
			supplied := container
			switch mode {
			case "nil":
				supplied = nil
			case "closed":
				_ = container.Close()
			case "outside":
				other, err := os.OpenRoot(t.TempDir())
				if err != nil {
					t.Fatal("outside fixture")
				}
				defer other.Close()
				supplied = other
			case "symlink":
				if os.Rename(state, filepath.Join(base, "target")) != nil || os.Symlink("target", state) != nil {
					t.Fatal("link fixture")
				}
			case "replaced":
				old := base + "-old"
				if os.Rename(base, old) != nil || os.Mkdir(base, 0700) != nil {
					t.Fatal("replacement fixture")
				}
				t.Cleanup(func() { _ = os.RemoveAll(old) })
				prepareTestRouterConfig(t, base)
				writeConfig(t, path, testConfigTOML(cfg.Server.DataAddr, cfg.Server.ControlAddr))
			case "nonprivate":
				if os.Chmod(state, 0755) != nil {
					t.Fatal("mode fixture")
				}
			case "marker":
				args := []string{"--config", path, "--state-dir", state, "init"}
				if RunWithPrivacyContainer(context.Background(), args, io.Discard, io.Discard, container) != ExitSuccess {
					t.Fatal("marker init")
				}
				if os.WriteFile(filepath.Join(state, "privacy.repair"), []byte(`{"version":1,"kind":"key","created_at":"2026-10-29T00:00:00Z"}`), 0600) != nil {
					t.Fatal("marker fixture")
				}
			}
			rt := &recordingTransport{}
			rt.set(func(*http.Request, int) (*http.Response, error) { return hotResponse(200, hotOK), nil })
			r := &serveRuntime{loaded: cfg, configPath: path, stateDir: state, stdout: io.Discard, stderr: io.Discard, grace: time.Second, newRoutingDispatcher: offlineDispatcherFactory(rt)}
			if mode != "ordinary" {
				r.privacyAncestor = func(state string) (*os.Root, error) { return provisionPrivacyInContainer(supplied, state) }
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan int, 1)
			go func() { done <- r.run(ctx) }()
			joined := false
			t.Cleanup(func() {
				cancel()
				if !joined {
					<-done
				}
			})
			// Invalid state permissions/links may reject startup before a listener.
			if mode == "nonprivate" || mode == "symlink" {
				if <-done != ExitUnavailable {
					t.Fatal("unsafe startup")
				}
				joined = true
			} else {
				waitForHealth(t, cfg.Server.DataAddr)
				client := newOwnedHTTPClient(5 * time.Second)
				defer client.CloseIdleConnections()
				resp, err := postChatWithClient(client, cfg.Server.DataAddr, testDataTokenSentinel)
				if err != nil {
					t.Fatal("data request")
				}
				_, readErr := io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()
				wantStatus, wantCalls := 503, 0
				if mode == "valid" {
					wantStatus, wantCalls = 200, 1
				}
				if readErr != nil || resp.StatusCode != wantStatus || rt.callCount() != wantCalls {
					t.Fatal("authority admission")
				}
				cancel()
				if <-done != ExitSuccess {
					t.Fatal("serve join")
				}
				joined = true
			}
			if mode != "closed" {
				if _, err := container.Stat("."); err != nil {
					t.Fatal("borrowed root closed")
				}
			}
			if mode != "valid" && rt.callCount() != 0 {
				t.Fatal("unsafe dispatch")
			}
		})
	}
}
