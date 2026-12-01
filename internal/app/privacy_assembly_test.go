package app

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"sluice/internal/privacy"
)

func TestPrivacyFirstCreationCommitBoundaries(t *testing.T) {
	t.Setenv("ROUTER_TEST_INSTANCE", "1")
	for _, mode := range []string{"pre_c", "post_c"} {
		t.Run(mode, func(t *testing.T) {
			path, state := prepareTestRouterConfig(t, t.TempDir())
			// prepareTestRouterConfig creates only non-privacy installation state.
			writeConfig(t, path, testConfigTOML(freeLoopbackPair(t)))
			cfg, err := loadRoutingConfig(path)
			if err != nil {
				t.Fatal("configuration fixture")
			}
			container, err := os.OpenRoot(filepath.Dir(state))
			if err != nil {
				t.Fatal("container fixture")
			}
			defer container.Close()
			anchor, err := provisionPrivacyInContainer(container, state)
			if err != nil {
				t.Fatal("ancestor fixture")
			}
			defer anchor.Close()
			barriers, ancestorBarriers := 0, 0
			opts := privacy.RepositoryOptions{BeforeBarrier: func(root *os.Root, ancestor bool) error {
				rel, err := filepath.Rel(container.Name(), root.Name())
				if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
					t.Error("system ancestor barrier")
				}
				if ancestor {
					ancestorBarriers++
					return nil
				}
				barriers++
				if mode == "pre_c" && barriers == 3 || mode == "post_c" && barriers == 4 {
					return errors.New("synthetic_barrier")
				}
				return nil
			}}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var owned *privacyRuntime
			rt := &recordingTransport{}
			rt.set(func(*http.Request, int) (*http.Response, error) { return hotResponse(200, hotOK), nil })
			r := &serveRuntime{loaded: cfg, configPath: path, stateDir: state, stdout: io.Discard, stderr: io.Discard, grace: time.Second, newRoutingDispatcher: offlineDispatcherFactory(rt)}
			r.newPrivacyRuntime = func(ctx context.Context, state string) (*privacyRuntime, error) {
				var err error
				owned, err = assemblePrivacyRuntimeWithDeps(ctx, state, anchor, privacyAssemblyDeps{repository: opts})
				return owned, err
			}
			r.listen = func(network, addr string) (net.Listener, error) {
				if owned == nil {
					t.Error("listen before assembly")
				} else {
					snap := owned.service.Inspect()
					if mode == "pre_c" && snap.Available {
						t.Error("pre-C admission")
					}
					if mode == "post_c" && (!snap.Available || snap.Revision == "" || snap.Revision == "unavailable" || snap.WarningCode != privacy.WarningCleanupPending) {
						t.Error("committed warning lost")
					}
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
				t.Fatal("data request")
			}
			_, readErr := io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			wantStatus, wantCalls := 503, 0
			if mode == "post_c" {
				wantStatus, wantCalls = 200, 1
			}
			if readErr != nil || resp.StatusCode != wantStatus || rt.callCount() != wantCalls {
				t.Fatal("commit admission/dispatch")
			}
			if ancestorBarriers == 0 || barriers < 3 {
				t.Fatal("barrier seam not exercised")
			}
			cancel()
			if <-done != ExitSuccess {
				t.Fatal("serve shutdown")
			}
			joined = true
			if mode == "pre_c" {
				restarted, err := assemblePrivacyRuntime(context.Background(), state, anchor)
				if err != nil || restarted.service.Inspect().Available {
					t.Fatal("restart marker admitted")
				}
				_ = restarted.Close(context.Background())
			}
		})
	}
}

func TestPrivacyInitFirstCreationCommitBoundaries(t *testing.T) {
	t.Setenv("ROUTER_TEST_INSTANCE", "1")
	for _, failAt := range []int{3, 4} {
		t.Run(map[int]string{3: "pre_c", 4: "post_c"}[failAt], func(t *testing.T) {
			base, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil || os.Chmod(base, 0700) != nil {
				t.Fatal("container fixture")
			}
			container, err := os.OpenRoot(base)
			if err != nil {
				t.Fatal("container pin")
			}
			defer container.Close()
			state := filepath.Join(base, "application", "state")
			calls := 0
			e := cliEnv{ctx: context.Background(), stdout: io.Discard, stderr: io.Discard, configFlag: filepath.Join(base, "config.toml"), stateFlag: state, deps: cliDeps{
				privacyAncestor: func(state string) (*os.Root, error) { return provisionPrivacyInContainer(container, state) },
				privacyRepositoryOptions: privacy.RepositoryOptions{BeforeBarrier: func(_ *os.Root, ancestor bool) error {
					if !ancestor {
						calls++
						if calls == failAt {
							return errors.New("synthetic_barrier")
						}
					}
					return nil
				}},
			}}
			want := ExitUnavailable
			if failAt == 4 {
				want = ExitSuccess
			}
			if e.runInit(nil) != want || calls < failAt {
				t.Fatal("init commit boundary")
			}
			if _, err := container.Stat("."); err != nil {
				t.Fatal("borrowed pin closed")
			}
		})
	}
}
