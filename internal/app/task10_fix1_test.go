package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"sluice/internal/credentials"
	"sluice/internal/gateway"
	"sluice/internal/store"
)

func TestC1StartupDataAbsenceAndSelectionRetry(t *testing.T) {
	for _, kind := range []string{"no_account", "store_unavailable"} {
		t.Run(kind, func(t *testing.T) {
			doc := credentials.AccountFile{Version: 1, Accounts: []credentials.Account{}, Retired: []string{}}
			if kind == "store_unavailable" {
				doc.Accounts = []credentials.Account{{ID: "a", Provider: "commandcode", Auth: credentials.AccountAuth{Type: "api", Key: "FIX1_SENTINEL_A"}}}
			}
			cfg, runtime, st, original, q, _, transport := task6Harness(t, doc)
			// task6Harness owns this private HOME; the candidate compiler remains
			// the real app compiler and every network attempt is trapped below.
			path := filepath.Join(os.Getenv("HOME"), "router.json")
			var fail atomic.Bool
			if kind == "store_unavailable" {
				if err := st.DeleteEndpointSelection(context.Background(), "main"); err != nil {
					t.Fatal(err)
				}
				fail.Store(true)
			}
			var resolutions atomic.Int64
			d, err := newRoutingDispatcher(cfg, st, q, original.secret, runtime, seams{
				roundTrip: transport,
				resolveCredential: func(context.Context, credentials.Ref) (string, error) {
					resolutions.Add(1)
					return "FIX1_SENTINEL_A", nil
				},
				saveSelection: func(ctx context.Context, row store.EndpointSelection) error {
					if fail.Load() {
						return errors.New("selection persist cut")
					}
					return st.PutEndpointSelection(ctx, row)
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			h := &dataHandler{runtime: runtime, hostPort: cfg.Server.DataAddr, token: "FIX1_DATA_TOKEN", dispatcher: d, limiter: gateway.NewLimiter(8), processCtx: context.Background(), telemetryDegraded: q.TelemetryDegraded}
			r := httptest.NewRequest("POST", "http://"+cfg.Server.DataAddr+"/v1/chat/completions", strings.NewReader(`{"model":"main","messages":[{"role":"user","content":"synthetic"}]}`))
			r.RequestURI = "/v1/chat/completions"
			r.Host = cfg.Server.DataAddr
			r.Header.Set("Authorization", "Bearer FIX1_DATA_TOKEN")
			r.Header.Set("Content-Type", "application/json")
			r.Header.Set("X-Session-Id", "FIX1_SESSION")
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != 503 || !strings.Contains(w.Body.String(), `"`+kind+`"`) || transport.calls.Load() != 0 || resolutions.Load() != 0 || len(d.router.Observations()) != 0 {
				t.Fatal("data absence resolved/registered/dispatched or returned wrong error", w.Code, w.Body.String())
			}
			if _, err := st.LoadEndpointSelection(context.Background(), "main"); err == nil {
				t.Fatal("absence invented durable selection")
			}
			back, err := credentials.ReadRouter(path)
			if err != nil || len(back.Providers) != map[string]int{"no_account": 0, "store_unavailable": 1}[kind] {
				t.Fatal("data failure changed committed document", err)
			}
			if kind == "store_unavailable" {
				fail.Store(false)
				p, err := newRoutingSnapshotProducer(cfg, "synthetic.toml", st, d, q, runtime)
				if err != nil {
					t.Fatal(err)
				}
				c1ReviewWireRecovery(t, p, d, "main", "a")
				row, err := st.LoadEndpointSelection(context.Background(), "main")
				if sel, ok := d.router.CurrentSelection("main"); err != nil || !ok || sel != row || row.ProviderID != "a" {
					t.Fatal("Switch did not persist recovery", err)
				}
			}
		})
	}
}

func TestAccountPreparedFailureCleansOnlyItsRegistration(t *testing.T) {
	doc := credentials.AccountFile{Version: 1, Accounts: []credentials.Account{
		{ID: "a", Provider: "commandcode", Auth: credentials.AccountAuth{Type: "api", Key: "FIX1_SENTINEL_A"}},
		{ID: "b", Provider: "deepseek", Auth: credentials.AccountAuth{Type: "api", Key: "FIX1_SENTINEL_B"}},
	}, Retired: []string{}}
	_, _, st, d, q, _, transport := task6Harness(t, doc)
	request, err := gateway.ValidateRequest(json.RawMessage(`{"model":"router","messages":[{"role":"user","content":"synthetic"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	hash := strings.Repeat("a", 64)
	first, _, err := d.router.Begin(context.Background(), "main", hash, request, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	failed, _, err := d.router.Begin(context.Background(), "main", hash, request, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.router.Pin(context.Background(), "main", "b", ""); err != nil {
		t.Fatal(err)
	}
	failed.Body = json.RawMessage(`{"stream":null}`) // Real post-Start PrepareRequest failure.
	w := httptest.NewRecorder()
	assertAppCode(t, d.runFailover(context.Background(), w, failed), "internal_error")
	copy := *failed
	d.router.End(&copy, time.Now(), nil, false)
	if transport.calls.Load() != 0 || w.Code != 500 {
		t.Fatal("prepare failure dispatched or wrong response")
	}
	obs := d.router.Observations()
	if len(obs) != 1 || obs[0].Inflight != 1 {
		t.Fatal("prepared failure stole other request registration", obs)
	}
	d.router.End(first, time.Now(), nil, false)
	if obs := d.router.Observations(); len(obs) != 1 || obs[0].Inflight != 0 {
		t.Fatal("prepared failure leaked registration", obs)
	}
	if err := q.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	data, err := st.ReadRoutingSnapshot(context.Background(), time.Now().UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, row := range data.RecentRequests {
		if row.RequestID == failed.RequestID {
			found = true
			if row.DispatchAtMS != nil || row.Status != "failed" || row.CommitState != "no" || row.ErrorCode == nil || *row.ErrorCode != "internal_error" {
				t.Fatal("prepared cleanup did not record truthful predispatch failure")
			}
		}
	}
	if !found {
		t.Fatal("prepared failure completion missing")
	}
	// Keys must not escape via safe errors, even on this internal failure exit.
	if bytes.Contains(w.Body.Bytes(), []byte("FIX1_SENTINEL")) {
		t.Fatal("credential escaped response")
	}
}
