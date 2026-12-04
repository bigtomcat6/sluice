package app

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"sluice/internal/config"
	"sluice/internal/platform"
	"sluice/internal/session"
	"sluice/internal/store"
)

// Exercise the actual runtime server: calling ServeHTTP directly cannot expose
// net/http's general OPTIONS * handler, which runs before our data handler.
func TestServeOptionsStarModeIsolation(t *testing.T) {
	for _, mode := range []string{"configured"} {
		t.Run(mode, func(t *testing.T) {
			path, state := prepareTestRouterConfig(t, t.TempDir())
			writeSecret(t, state, platform.SecretControlToken, testControlTokenSentinel)
			doc, err := loadRoutingConfig(path)
			if err != nil {
				t.Fatal(err)
			}
			doc.Server.DataAddr, doc.Server.ControlAddr = freeLoopbackPair(t)
			var attempts atomic.Int32
			fake := roundTripFunc(func(*http.Request) (*http.Response, error) {
				attempts.Add(1)
				return nil, errors.New("unexpected synthetic upstream attempt")
			})
			var stderr bytes.Buffer
			bound := make(chan struct{})
			listens := 0
			r := &serveRuntime{loaded: doc, configPath: path, stateDir: state, stdout: io.Discard, stderr: &stderr,
				listen: func(network, addr string) (net.Listener, error) {
					ln, err := net.Listen(network, addr)
					if err == nil {
						listens++
						if listens == 2 {
							close(bound)
						}
					}
					return ln, err
				},
				newRoutingProducer: func(doc config.Loaded, path string, st *store.Store, d *Dispatcher, q *store.CompletionQueue, runtime *session.Runtime) (snapshotProducer, error) {
					return newRoutingSnapshotProducer(doc, path, st, d, q, runtime)
				},
				newRoutingDispatcher: offlineDispatcherFactory(fake),
			}
			ctx, cancel := context.WithCancel(context.Background())
			result := make(chan int, 1)
			go func() { result <- r.run(ctx) }()
			finished := false
			t.Cleanup(func() {
				cancel()
				if !finished {
					select {
					case <-result:
					case <-time.After(coreWaitBudget(5 * time.Second)):
						t.Error("runtime cleanup timeout")
					}
				}
			})
			select {
			case <-bound:
			case code := <-result:
				finished = true
				t.Fatalf("startup failed: %d %s", code, stderr.String())
			case <-time.After(coreWaitBudget(5 * time.Second)):
				t.Fatal("startup timeout")
			}
			for _, tc := range []struct {
				name, host, origin, code, message string
				status                            int
				authorization                     []string // nil sends no Authorization header
			}{
				{"wrong_host_before_auth", "evil.invalid", "", "forbidden", "the request host or origin is not allowed", 403, nil},
				{"wrong_origin_before_auth", doc.Server.DataAddr, "http://evil.invalid", "forbidden", "the request host or origin is not allowed", 403, nil},
				// The 401 message distinguishes "no token sent" from "wrong or
				// malformed"; status, code and WWW-Authenticate stay identical.
				{"missing_data_token", doc.Server.DataAddr, "", "unauthorized", "no data token was sent; check the client's API key or token file reference", 401, nil},
				{"wrong_data_token", doc.Server.DataAddr, "", "unauthorized", "a valid data token is required", 401, []string{"Bearer SYNTHETIC_WRONG_TOKEN"}},
				{"control_token_not_data", doc.Server.DataAddr, "", "unauthorized", "a valid data token is required", 401, []string{"Bearer " + testControlTokenSentinel}},
				{"empty_bearer_token", doc.Server.DataAddr, "", "unauthorized", "no data token was sent; check the client's API key or token file reference", 401, []string{"Bearer "}},
				{"bare_bearer_token", doc.Server.DataAddr, "", "unauthorized", "no data token was sent; check the client's API key or token file reference", 401, []string{"Bearer"}},
				{"non_bearer_scheme", doc.Server.DataAddr, "", "unauthorized", "a valid data token is required", 401, []string{"Token SYNTHETIC_WRONG_TOKEN"}},
				{"empty_authorization_value", doc.Server.DataAddr, "", "unauthorized", "a valid data token is required", 401, []string{""}},
				{"duplicate_authorization_headers", doc.Server.DataAddr, "", "unauthorized", "a valid data token is required", 401, []string{"Bearer SYNTHETIC_WRONG_TOKEN", "Bearer SYNTHETIC_WRONG_TOKEN"}},
				{"authorized_non_origin_form", doc.Server.DataAddr, "http://" + doc.Server.DataAddr, "invalid_path", "", 400, []string{"Bearer " + testDataTokenSentinel}},
			} {
				t.Run(tc.name, func(t *testing.T) {
					status, header, body := rawOptionsStar(t, doc.Server.DataAddr, tc.host, tc.origin, tc.authorization)
					if status != tc.status || !strings.Contains(body, `"code":"`+tc.code+`"`) {
						t.Fatalf("OPTIONS * status=%d want=%d code=%s body=%q", status, tc.status, tc.code, body)
					}
					if tc.status == http.StatusUnauthorized {
						if got := header.Get("WWW-Authenticate"); got != `Bearer realm="model-router"` {
							t.Fatalf("WWW-Authenticate changed: got=%q", got)
						}
					}
					if tc.message != "" {
						var decoded struct {
							Error struct {
								Message string `json:"message"`
							} `json:"error"`
						}
						if err := json.Unmarshal([]byte(body), &decoded); err != nil {
							t.Fatalf("decode body: %v body=%q", err, body)
						}
						if decoded.Error.Message != tc.message {
							t.Fatalf("message=%q want=%q", decoded.Error.Message, tc.message)
						}
					}
				})
			}
			// The control server retains net/http's original general OPTIONS behavior.
			if status, _, body := rawOptionsStar(t, doc.Server.ControlAddr, "evil.invalid", "http://evil.invalid", nil); status != 200 || body != "" {
				t.Fatalf("control general OPTIONS changed: status=%d body=%q", status, body)
			}
			cancel()
			select {
			case code := <-result:
				finished = true
				if code != ExitSuccess {
					t.Fatalf("shutdown: %d %s", code, stderr.String())
				}
			case <-time.After(coreWaitBudget(5 * time.Second)):
				t.Fatal("shutdown timeout")
			}
			st, err := store.Open(filepath.Join(state, platform.DatabaseName))
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			data, err := st.ReadRoutingSnapshot(context.Background(), time.Now().UnixMilli())
			if err != nil || len(data.Bindings) != 0 || len(data.RecentRequests) != 0 || attempts.Load() != 0 {
				t.Fatalf("OPTIONS reached dispatch/state: attempts=%d err=%v", attempts.Load(), err)
			}
		})
	}
}

func rawOptionsStar(t *testing.T, addr, host, origin string, authorization []string) (int, http.Header, string) {
	t.Helper()
	conn, err := net.DialTimeout("tcp4", addr, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	headers := ""
	if origin != "" {
		headers += "Origin: " + origin + "\r\n"
	}
	// Each entry becomes its own header line so a duplicate is exercised exactly
	// as net/http parses it; nil sends no Authorization header at all.
	for _, value := range authorization {
		headers += "Authorization: " + value + "\r\n"
	}
	if _, err := fmt.Fprintf(conn, "OPTIONS * HTTP/1.1\r\nHost: %s\r\n%sConnection: close\r\n\r\n", host, headers); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, resp.Header, string(body)
}
