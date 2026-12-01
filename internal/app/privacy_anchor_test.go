package app

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"sluice/internal/privacy"
)

func TestPrivacyAncestorBarriersFailClosed(t *testing.T) {
	t.Setenv("ROUTER_TEST_INSTANCE", "1")
	for _, mode := range []string{"missing", "unsupported", "existing_unconfirmed", "barrier_failure"} {
		t.Run(mode, func(t *testing.T) {
			base, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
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
			barriers := 0
			rt := &recordingTransport{}
			r := &serveRuntime{loaded: cfg, configPath: path, stateDir: state, stdout: io.Discard, stderr: io.Discard, grace: time.Second, newRoutingDispatcher: offlineDispatcherFactory(rt)}
			r.privacyAncestor = func(state string) (*os.Root, error) {
				if mode == "missing" {
					return provisionPrivacyInContainer(nil, state)
				}
				return provisionPrivacyInContainerWithOptions(container, state, privacy.RepositoryOptions{BeforeBarrier: func(root *os.Root, ancestor bool) error {
					barriers++
					if !ancestor || root.Name() != state && root.Name() != base {
						t.Error("system ancestor barrier")
					}
					if mode == "barrier_failure" && barriers == 1 {
						return nil
					}
					if mode == "unsupported" {
						return os.ErrInvalid
					}
					return errors.New("synthetic_unsupported_barrier")
				}})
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
			waitForHealth(t, cfg.Server.DataAddr)
			client := newOwnedHTTPClient(5 * time.Second)
			defer client.CloseIdleConnections()
			resp, err := postChatWithClient(client, cfg.Server.DataAddr, testDataTokenSentinel)
			if err != nil {
				t.Fatal("data request")
			}
			_, readErr := io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			if readErr != nil || resp.StatusCode != http.StatusServiceUnavailable || rt.callCount() != 0 {
				t.Fatal("unconfirmed anchor dispatched")
			}
			wantBarriers := 1
			if mode == "missing" {
				wantBarriers = 0
			}
			if mode == "barrier_failure" {
				wantBarriers = 2
			}
			if barriers != wantBarriers {
				t.Fatal("anchor confirmation not exercised")
			}
			cancel()
			if <-done != ExitSuccess {
				t.Fatal("Core join")
			}
			joined = true
		})
	}
}
