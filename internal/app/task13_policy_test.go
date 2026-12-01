package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"sluice/internal/catalog"
	"sluice/internal/configured"
	"sluice/internal/credentials"
	"sluice/internal/session"
	"sluice/internal/store"
)

// Old OpenRouter assembly must not veto an unavailable-old follow to DeepSeek.
func TestContinuationUnavailableOldAccountPolicyAfterRestart(t *testing.T) {
	for _, scenario := range []string{"missing_old_follow", "available_old_invalid", "current_or_new_user_invalid", "client_policy_early"} {
		t.Run(scenario, func(t *testing.T) {
			root := task6PrivateHome(t)
			t.Setenv("TASK13_OLD_KEY", "")
			t.Setenv("TASK13_CURRENT_KEY", "POLICY_SENTINEL")
			if scenario == "available_old_invalid" || scenario == "current_or_new_user_invalid" {
				t.Setenv("TASK13_OLD_KEY", "POLICY_SENTINEL")
			}
			cfg, err := parseDeclarationFixture([]byte("schema_version=3\n[server]\ndata_addr='127.0.0.1:8787'\ncontrol_addr='127.0.0.1:8788'\n[endpoints.main]\nmodel='deepseek-v4.1-flash'\nbody={provider=[]}\n"))
			if err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(root, "router.json")
			doc := credentials.AccountFile{Version: 1, Accounts: []credentials.Account{
				{ID: "a", Provider: "openrouter", Auth: credentials.AccountAuth{Type: "env", Env: "TASK13_OLD_KEY"}},
				{ID: "b", Provider: "deepseek", Auth: credentials.AccountAuth{Type: "env", Env: "TASK13_CURRENT_KEY"}},
			}, Retired: []string{}}
			writeTestRouter(t, root, cfg, catalog.Builtins(), doc)
			templates := catalog.Builtins()
			for i := range templates {
				templates[i].BaseURL = "http://127.0.0.1:19001/v1"
			}
			dbPath := filepath.Join(root, "router.db")
			st, err := store.Open(dbPath)
			if err != nil {
				t.Fatal(err)
			}
			header := http.Header{"X-Session-Id": {"policy-session"}}
			hash, err := session.IdentifyEndpoint(header, "main", testSecret())
			if err != nil {
				t.Fatal(err)
			}
			if scenario != "current_or_new_user_invalid" {
				db, err := sql.Open("sqlite", dbPath)
				if err != nil {
					t.Fatal(err)
				}
				_, err = db.Exec("INSERT INTO session_bindings(session_hash,endpoint_id,provider_id,model_id,created_at_ms,last_activity_at_ms) VALUES(?,?,?,?,?,?)", hash, "main", "a", "deepseek-v4.1-flash", time.Now().UnixMilli(), time.Now().UnixMilli())
				_ = db.Close()
				if err != nil {
					t.Fatal(err)
				}
			}
			current := "b"
			if scenario == "current_or_new_user_invalid" {
				current = "a"
			}
			if err = st.PutEndpointSelection(context.Background(), store.EndpointSelection{EndpointID: "main", ProviderID: current, Generation: 7, SelectedAtMS: time.Now().UnixMilli()}); err != nil {
				t.Fatal(err)
			}
			if err = st.Close(); err != nil {
				t.Fatal(err)
			}
			st, err = store.Open(dbPath)
			if err != nil {
				t.Fatal(err)
			}
			q := store.NewCompletionQueue(st)
			t.Cleanup(func() { _ = q.Shutdown(context.Background()); _ = st.Close() })
			view, err := buildView(cfg, templates, doc, path)
			if err != nil {
				t.Fatal(err)
			}
			runtime := session.NewRuntime(view)
			calls, resolves := 0, 0
			d, err := newRoutingDispatcher(cfg, st, q, testSecret(), runtime, seams{
				resolveCredential: func(ctx context.Context, ref credentials.Ref) (string, error) {
					resolves++
					return credentials.Resolve(ctx, ref)
				},
				roundTrip: hotRoundTripFunc(func(req *http.Request) (*http.Response, error) {
					calls++
					if req.URL.Host != "127.0.0.1:19001" {
						t.Fatal("unexpected public dispatch")
					}
					raw, err := io.ReadAll(req.Body)
					if err != nil {
						t.Fatal(err)
					}
					var body map[string]json.RawMessage
					if json.Unmarshal(raw, &body) != nil || body["provider"] != nil || string(body["model"]) != `"deepseek-flash"` {
						t.Fatal("actual DeepSeek policy not applied")
					}
					return hotResponse(200, hotOK), nil
				}),
			})
			if err != nil {
				t.Fatal(err)
			}
			before, _ := d.router.CurrentSelection("main")
			body := continuationBody
			if scenario == "current_or_new_user_invalid" {
				body = hotBody
			}
			if scenario == "client_policy_early" {
				body = json.RawMessage(`{"model":"deepseek","provider":[],"messages":[{"role":"assistant","content":"x"}]}`)
			}
			w := httptest.NewRecorder()
			body = json.RawMessage(strings.Replace(string(body), `"model":"deepseek"`, `"model":"main"`, 1))
			err = d.DispatchRequest(context.Background(), w, configured.RequestContext{EndpointID: "main"}, header, body)
			if err = q.Shutdown(context.Background()); err != nil {
				t.Fatal(err)
			}
			data, err := st.ReadRoutingSnapshot(context.Background(), time.Now().UnixMilli())
			if err != nil {
				t.Fatal(err)
			}
			after, _ := d.router.CurrentSelection("main")
			if after != before {
				t.Fatal("request changed selection/generation")
			}
			if scenario == "missing_old_follow" {
				if w.Code != 200 || calls != 1 || len(data.RecentRequests) != 1 || data.RecentRequests[0].ProviderID != "b" || data.RecentRequests[0].Decision != "forced_switch" || data.RecentRequests[0].SelectionGeneration != 7 {
					t.Fatal("unavailable old policy prevented actual-account follow", w.Code, calls)
				}
				binding, err := st.LoadTurnBinding(context.Background(), hash, "main")
				if err != nil || binding.ProviderID != "b" {
					t.Fatal("actual binding not persisted")
				}
				p, err := newRoutingSnapshotProducer(cfg, "synthetic.toml", st, d, q, runtime)
				if err != nil {
					t.Fatal(err)
				}
				c1ReviewWireRecovery(t, p, d, "main", "b")
				if err = st.Close(); err != nil {
					t.Fatal(err)
				}
				reopened, err := store.Open(dbPath)
				if err != nil {
					t.Fatal(err)
				}
				defer reopened.Close()
				binding, err = reopened.LoadTurnBinding(context.Background(), hash, "main")
				if err != nil || binding.ProviderID != "b" {
					t.Fatal("follow lost on reopen")
				}
			} else if w.Code != 400 || calls != 0 || len(data.RecentRequests) != 0 {
				t.Fatal("invalid policy dispatched or persisted", w.Code, calls)
			}
			if scenario == "client_policy_early" && resolves != 0 {
				t.Fatal("route-independent guard read credentials")
			}
			if strings.Contains(w.Body.String(), "POLICY_SENTINEL") {
				t.Fatal("response leaked credential")
			}
		})
	}
}
