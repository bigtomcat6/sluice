package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"sluice/internal/catalog"
	"sluice/internal/credentials"
	"sluice/internal/session"
	"sluice/internal/store"
)

var continuationBody = json.RawMessage(`{"model":"deepseek","messages":[{"role":"assistant","content":"x"}]}`)
var continuationToolBody = json.RawMessage(`{"model":"deepseek","messages":[{"role":"assistant","tool_calls":[{"id":"call_a","type":"function","function":{"name":"f","arguments":"{}"}}]},{"role":"tool","tool_call_id":"call_a","content":"ok"}]}`)

type continuationTimeout struct{}

func (continuationTimeout) Error() string   { return "fake timeout" }
func (continuationTimeout) Timeout() bool   { return true }
func (continuationTimeout) Temporary() bool { return true }

func TestFailureClassificationAndSessionIsolation(t *testing.T) {
	for _, tc := range []struct {
		name              string
		status            int
		err               error
		failed, cancelled bool
		body              string
	}{
		{"408", 408, nil, true, false, ""}, {"429", 429, nil, true, false, ""},
		{"500", 500, nil, true, false, ""}, {"503", 503, nil, true, false, ""}, {"599", 599, nil, true, false, ""},
		{"connect", 0, errors.New("fake connect"), true, false, ""},
		{"timeout", 0, continuationTimeout{}, true, false, ""},
		{"400", 400, nil, false, false, ""}, {"401", 401, nil, false, false, ""}, {"409", 409, nil, false, false, ""},
		{"client_cancel", 0, context.Canceled, false, true, ""},
		{"protocol_not_rescue_failure", 200, nil, false, false, `{"choices":[]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			barrierCtx, barrierCancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer barrierCancel()
			entered, release, peerDone := make(chan struct{}), make(chan struct{}), make(chan error, 1)
			var once sync.Once
			unblock := func() { once.Do(func() { close(release) }) }
			defer unblock()
			templates := hotCatalog()
			for i := range templates {
				templates[i].BaseURL = fmt.Sprintf("http://127.0.0.1:%d/v1", i+1)
			}
			d, st, q, _, _ := hotHarnessCatalogRT(t, seams{roundTrip: hotRoundTripFunc(func(req *http.Request) (*http.Response, error) {
				if req.URL.Host != "127.0.0.1:1" && req.URL.Host != "127.0.0.1:2" {
					return nil, errors.New("public transport forbidden")
				}
				index := calls.Add(1)
				if index == 1 {
					close(entered)
					select {
					case <-release:
					case <-barrierCtx.Done():
						return nil, barrierCtx.Err()
					}
				}
				if index == 2 {
					if tc.cancelled {
						cancel()
					}
					if tc.err != nil {
						return nil, tc.err
					}
					return hotResponse(tc.status, tc.body), nil
				}
				return hotResponse(200, hotOK), nil
			})}, templates)
			// Peer and failed session both bind A. Only the failed session may move.
			peer := http.Header{"X-Session-Id": {"peer-session"}}
			own := http.Header{"X-Session-Id": {"own-session"}}
			go func() { peerDone <- d.DispatchRequest(barrierCtx, httptest.NewRecorder(), hotRC, peer, hotBody) }()
			var joinOnce sync.Once
			joinPeer := func() {
				joinOnce.Do(func() {
					unblock()
					select {
					case err := <-peerDone:
						if err != nil {
							t.Error(err)
						}
					case <-barrierCtx.Done():
						t.Error("peer did not join")
					}
				})
			}
			defer joinPeer()
			select {
			case <-entered:
			case <-barrierCtx.Done():
				t.Fatal("peer never reached upstream barrier")
			}
			_ = d.DispatchRequest(ctx, httptest.NewRecorder(), hotRC, own, hotBody)
			if calls.Load() != 2 {
				t.Fatal("inbound retried")
			}
			if current, _ := d.router.CurrentSelection("deepseek"); current.ProviderID != "a" || current.Generation != 1 {
				t.Fatal("failure auto-selected")
			}
			// Before a user switch even a failed current account stays sticky.
			if _, err := d.router.Pin(context.Background(), "deepseek", "b", ""); err != nil {
				t.Fatal(err)
			}
			if err := d.DispatchRequest(context.Background(), httptest.NewRecorder(), hotRC, own, continuationBody); err != nil {
				t.Fatal(err)
			}
			joinPeer()
			if err := d.DispatchRequest(context.Background(), httptest.NewRecorder(), hotRC, peer, continuationBody); err != nil {
				t.Fatal(err)
			}
			hotShutdown(t, q, false)
			want, decision := "a", "turn_continuation"
			if tc.failed {
				want, decision = "b", "follow_after_failure"
			}
			ownRow, peerRow := hotRecord(t, st, 3), hotRecord(t, st, 4)
			if calls.Load() != 4 || ownRow.ProviderID != want || ownRow.Decision != decision || peerRow.ProviderID != "a" || peerRow.Decision != "turn_continuation" {
				t.Fatalf("classification/isolation: own=%s/%s peer=%s attempts=%d", ownRow.ProviderID, ownRow.Decision, peerRow.ProviderID, calls.Load())
			}
			if tc.status != 0 {
				row := hotRecord(t, st, 2)
				if row.UpstreamStatus == nil || *row.UpstreamStatus != int64(tc.status) {
					t.Fatal("original status lost")
				}
			}
		})
	}
}

func TestContinuationActualBoundPrecisionAndNextToolUpdate(t *testing.T) {
	root := t.TempDir()
	cfg := hotConfig(t)
	templates := catalog.Builtins()
	var or catalog.Template
	for _, tpl := range templates {
		if tpl.ID == "openrouter" {
			or = tpl
		}
	}
	or.BaseURL = "http://127.0.0.1:1/v1" // Injected transport only, reject every other URL.
	doc := credentials.AccountFile{Version: 1, Accounts: []credentials.Account{
		{ID: "or-a", Provider: "openrouter", Auth: credentials.AccountAuth{Type: "api", Key: "fake-a"}, OpenRouterQuantizations: []string{"fp8"}},
		{ID: "or-b", Provider: "openrouter", Auth: credentials.AccountAuth{Type: "api", Key: "fake-b"}, OpenRouterQuantizations: []string{"bf16"}},
	}, Retired: []string{}}
	runtime, accountsPath := testRuntimeFor(t, root, cfg, []catalog.Template{or}, doc)
	st, err := openFixtureStore(t, filepath.Join(root, "router.db"))
	if err != nil {
		t.Fatal(err)
	}
	q := store.NewCompletionQueue(st)
	t.Cleanup(func() { hotShutdown(t, q, false); st.Close() })
	var wires []map[string]json.RawMessage
	status := 200
	var ids atomic.Int64
	d, err := newRoutingDispatcher(cfg, st, q, bytes.Repeat([]byte("s"), 32), runtime, seams{
		newRequestID:      func() (string, error) { return fmt.Sprintf("%032x", ids.Add(1)), nil },
		resolveCredential: func(context.Context, credentials.Ref) (string, error) { return "synthetic-key", nil },
		roundTrip: hotRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.Host != "127.0.0.1:1" {
				return nil, errors.New("public transport forbidden")
			}
			raw, err := io.ReadAll(req.Body)
			if err != nil {
				return nil, err
			}
			var body map[string]json.RawMessage
			if err := json.Unmarshal(raw, &body); err != nil {
				return nil, err
			}
			wires = append(wires, body)
			if status != 200 {
				return hotResponse(status, `{"error":{"message":"no matching precision"}}`), nil
			}
			return hotResponse(200, hotOK), nil
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	header := http.Header{"X-Session-Id": {"precision-session"}}
	hash, _ := session.IdentifyEndpoint(header, "deepseek", d.secret)
	request, err := d.validate(hotBody)
	if err != nil {
		t.Fatal(err)
	}
	frozen, _, err := d.router.Begin(context.Background(), "deepseek", hash, request, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.router.Pin(context.Background(), "deepseek", "or-b", ""); err != nil {
		t.Fatal(err)
	}
	before, _ := d.router.CurrentSelection("deepseek")
	saved, err := credentials.ReadRouter(accountsPath)
	if err != nil {
		t.Fatal(err)
	}
	saved.Providers[0].OpenRouterQuantizations = []string{"fp16"}
	if _, err := credentials.WriteRouter(accountsPath, saved); err != nil {
		t.Fatal(err)
	}
	// C1 edits are loaded only at restart: a live view and its frozen requests stay immutable.
	if runtime.Load().Graph().Providers()[0].OpenRouterQuantizations[0] != "fp8" {
		t.Fatal("disk edit changed live view")
	}
	if after, _ := d.router.CurrentSelection("deepseek"); after != before {
		t.Fatal("precision changed selection generation")
	}
	binding, err := st.LoadTurnBinding(context.Background(), hash, "deepseek")
	if err != nil || binding.ProviderID != "or-a" {
		t.Fatal("precision changed binding")
	}
	if err := d.runFailover(context.Background(), httptest.NewRecorder(), frozen); err != nil {
		t.Fatal(err)
	}
	if err := d.DispatchRequest(context.Background(), httptest.NewRecorder(), hotRC, header, continuationToolBody); err != nil {
		t.Fatal(err)
	}
	for _, failure := range []int{400, 503} {
		status = failure
		w := httptest.NewRecorder()
		if err := d.DispatchRequest(context.Background(), w, hotRC, header, continuationBody); err == nil {
			t.Fatal("fake failure not observed")
		}
		wantStatus := failure
		if failure == 503 {
			wantStatus = 502
		}
		if w.Code != wantStatus {
			t.Fatalf("safe status=%d want=%d", w.Code, wantStatus)
		}
		if current, _ := d.router.CurrentSelection("deepseek"); current != before {
			t.Fatal("no-matching error auto-selected")
		}
	}
	status = 200
	if err := d.DispatchRequest(context.Background(), httptest.NewRecorder(), hotRC, header, continuationBody); err != nil {
		t.Fatal(err)
	}
	// A no-matching 503 while B is still current must not rescue/downgrade.
	status = 503
	if err := d.DispatchRequest(context.Background(), httptest.NewRecorder(), hotRC, header, continuationBody); err == nil {
		t.Fatal("current-account failure missing")
	}
	status = 200
	if err := d.DispatchRequest(context.Background(), httptest.NewRecorder(), hotRC, header, continuationBody); err != nil {
		t.Fatal(err)
	}
	if len(wires) != 7 {
		t.Fatalf("precision caused retry: attempts=%d", len(wires))
	}
	for i, want := range []string{"fp8", "fp8", "fp8", "fp8", "bf16", "bf16", "bf16"} {
		var provider map[string]json.RawMessage
		if json.Unmarshal(wires[i]["provider"], &provider) != nil || string(provider["quantizations"]) != `["`+want+`"]` {
			t.Errorf("attempt %d actual precision=%s want=%s", i+1, wires[i]["provider"], want)
		}
		if _, forced := provider["allow_fallbacks"]; forced {
			t.Fatal("router forced fallback policy")
		}
	}
	// Flush real completions before checking original upstream 503 and decisions.
	hotShutdown(t, q, false)
	for i, want := range []string{"new_session", "turn_continuation", "turn_continuation", "turn_continuation", "follow_after_failure", "turn_continuation", "turn_continuation"} {
		row := hotRecord(t, st, i+1)
		if row.Decision != want {
			t.Errorf("real DB attempt %d decision=%s want=%s", i+1, row.Decision, want)
		}
		if i == 3 && (row.UpstreamStatus == nil || *row.UpstreamStatus != 503) {
			t.Fatal("safe 502 lost original upstream_status 503")
		}
	}
	obs := d.router.Observations()
	if len(obs) != 1 || obs[0].Inflight != 0 {
		t.Fatal("precision completion leaked inflight")
	}
	if reflect.DeepEqual(frozen.Route.OpenRouterQuantizations, []string{"fp16"}) {
		t.Fatal("publication mutated frozen request")
	}
}
