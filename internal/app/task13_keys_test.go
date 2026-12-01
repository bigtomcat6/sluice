package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"sluice/internal/configured"
	"sluice/internal/credentials"
	"sluice/internal/session"
)

// All account entry points must use the 1024 boundary, not legacy ValidKey's 8K.
func TestAccountKeyBoundaryAllSourcesAndEntryPoints(t *testing.T) {
	for _, source := range []string{"env", "opencode"} {
		for _, size := range []int{1024, 1025} {
			t.Run(fmt.Sprintf("%s/%d", source, size), func(t *testing.T) {
				key := strings.Repeat("K", size)
				auth := credentials.AccountAuth{Type: source}
				if source == "env" {
					auth.Env = "TASK13_KEY_BOUNDARY"
					t.Setenv(auth.Env, key)
				} else {
					auth.Ref = "selected-api"
				}
				_, runtime, st, d, q, p, transport := task6Harness(t, credentials.AccountFile{Version: 1, Accounts: []credentials.Account{{ID: "a", Provider: "deepseek", Auth: auth}}, Retired: []string{}})
				// Offline env 1025 is structurally legal: startup must not resolve it.
				// The OpenCode fake file is absent until after startup below.
				if got := d.router.CredentialObservations(); len(got) != 1 || got[0].State != session.CredentialNotChecked {
					t.Fatal("startup resolved account key")
				}
				if source == "env" {
					t.Setenv(auth.Env, key)
				} else {
					path := runtime.Load().Accounts()[0].Credential.Path
					if path != opencodeAuthPath() {
						t.Fatal("wrong exact source path")
					}
					if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
						t.Fatal(err)
					}
					raw, _ := json.Marshal(map[string]any{"selected-api": map[string]string{"type": "api", "key": key}, "oauth-other": map[string]string{"type": "oauth", "access": "OAUTH_SENTINEL"}})
					if err := os.WriteFile(path, raw, 0600); err != nil {
						t.Fatal(err)
					}
				}
				path := filepath.Join(filepath.Dir(p.configPath), "router.json")
				var logs bytes.Buffer
				d.logger = newRequestLogger(&logs)
				// C1 has no credential mutation API; all runtime consumers retain the boundary.
				for _, operation := range []string{"resolve", "switch", "begin"} {
					before, _ := os.ReadFile(path)
					oldView := runtime.Load()
					selection, _ := d.router.CurrentSelection("main")
					var err error
					switch operation {
					case "resolve":
						route, routeErr := runtime.Load().Graph().Route("main", "a")
						if routeErr != nil {
							t.Fatal(routeErr)
						}
						_, err = d.router.ResolveSelected(context.Background(), route)
					case "switch":
						_, err = d.router.Pin(context.Background(), "main", "a", "")
					case "begin":
						request, validateErr := d.validate(hotBody)
						if validateErr != nil {
							t.Fatal(validateErr)
						}
						var sel *session.RequestSelection
						sel, _, err = d.router.Begin(context.Background(), "main", strings.Repeat("c", 64), request, time.Now())
						if sel != nil {
							d.router.End(sel, time.Now(), nil, false)
						}
					}
					if size == 1024 {
						if err != nil {
							t.Fatal("valid account key refused", operation)
						}
						continue
					}
					var se *session.Error
					want := session.CodeCredentialUnavailable
					if !errors.As(err, &se) || se.Code != want {
						t.Fatal("oversize account key accepted or wrong category", operation)
					}
					after, _ := os.ReadFile(path)
					current, _ := d.router.CurrentSelection("main")
					if !bytes.Equal(before, after) || runtime.Load() != oldView || current != selection {
						t.Fatal("refusal changed committed authority")
					}
					if strings.Contains(err.Error(), key) {
						t.Fatal("error leaked key")
					}
				}
				transport.onRequest = func(req *http.Request) (*http.Response, error) {
					if req.URL.Hostname() != "127.0.0.1" || req.Header.Get("Authorization") != "Bearer "+key {
						t.Fatal("wrong dispatch/credential scope")
					}
					return hotResponse(200, hotOK), nil
				}
				w := httptest.NewRecorder()
				err := d.DispatchRequest(context.Background(), w, configured.RequestContext{EndpointID: "main"}, http.Header{"X-Session-Id": {"key-boundary"}}, json.RawMessage(`{"model":"main","messages":[{"role":"user","content":"synthetic"}]}`))
				if size == 1024 {
					if err != nil || w.Code != 200 || transport.calls.Load() != 1 {
						t.Fatal("1024 key did not dispatch once")
					}
				} else if err == nil || w.Code != 503 || transport.calls.Load() != 0 {
					t.Fatal("1025 key dispatched")
				}
				if err = q.Shutdown(context.Background()); err != nil {
					t.Fatal(err)
				}
				if err = p.generateRoutingSnapshot(context.Background(), time.Now().UTC()); err != nil {
					t.Fatal(err)
				}
				s, err := p.Latest(context.Background())
				if err != nil {
					t.Fatal(err)
				}
				raw, _ := json.Marshal(s)
				data, err := st.ReadRoutingSnapshot(context.Background(), time.Now().UnixMilli())
				if err != nil {
					t.Fatal(err)
				}
				metadata, _ := json.Marshal(data)
				if size == 1025 && len(data.RecentRequests) != 0 {
					t.Fatal("unavailable key persisted request")
				}
				for _, output := range [][]byte{raw, metadata, logs.Bytes(), w.Body.Bytes()} {
					if bytes.Contains(output, []byte(key)) {
						t.Fatal("public output/metadata leaked key")
					}
				}
				if err = st.Close(); err != nil {
					t.Fatal(err)
				}
				dbBytes, _ := os.ReadFile(filepath.Join(filepath.Dir(p.configPath), "router.db"))
				if bytes.Contains(dbBytes, []byte(key)) {
					t.Fatal("SQL bytes leaked key")
				}
			})
		}
	}
}
