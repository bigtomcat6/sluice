package app

// T5 synthetic fixtures only. They exercise decision admission, headerless
// identity and the existing attempt boundaries through a local fake transport.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"sluice/internal/config"
	"sluice/internal/configured"
	"sluice/internal/credentials"
	"sluice/internal/gateway"
	"sluice/internal/protocol"
	"sluice/internal/routepolicy"
	"sluice/internal/session"
	"sluice/internal/store"
)

const systemOneDispatchSecret = "t5-synthetic-dispatch-secret-32b"

func systemOneDispatchProvider(id, api string, models ...string) configured.ProviderSpec {
	spec := configured.ProviderSpec{
		ID:         id,
		Name:       id,
		API:        api,
		BaseURL:    "https://" + id + ".example.invalid/v1",
		Credential: credentials.Ref{Kind: credentials.KindEnv, Env: "SYS_" + strings.ToUpper(strings.ReplaceAll(id, "-", "_"))},
		Models:     map[string]configured.ModelSpec{},
	}
	for _, model := range models {
		spec.Models[model] = configured.ModelSpec{WireModel: "wire-" + id + "-" + model, Limit: configured.Limit{Context: 1000, Output: 100}}
	}
	return spec
}

func systemOneDispatchEndpoint(id string, upstreamProviders []string, route []routepolicy.Card, attempts int) configured.EndpointSpec {
	ep := configured.EndpointSpec{
		ID:       id,
		Model:    "m1",
		Models:   []string{"m1"},
		Limit:    configured.Limit{Context: 1000, Output: 100},
		Route:    route,
		Attempts: attempts,
	}
	for _, provider := range upstreamProviders {
		ep.Upstreams = append(ep.Upstreams, configured.Upstream{Provider: provider, Model: "m1"})
		ep.Providers = append(ep.Providers, provider)
	}
	if len(upstreamProviders) > 0 {
		ep.Default = upstreamProviders[0]
	}
	return ep
}

func newSystemOneDispatchHarness(t *testing.T, rt http.RoundTripper, providers []configured.ProviderSpec, endpoints []configured.EndpointSpec, policy routepolicy.Policy, options ...func(*seams)) (*Dispatcher, *store.Store, *sql.DB) {
	t.Helper()
	g, err := configured.CompileGraph(configured.GraphInput{
		DataAddr:     "127.0.0.1:8787",
		ControlAddr:  "127.0.0.1:8788",
		DefaultLimit: configured.Limit{Context: 1000, Output: 100},
		Providers:    providers,
		Endpoints:    endpoints,
		Policy:       policy,
	})
	if err != nil {
		t.Fatal(err)
	}
	view, err := configured.NewView(g, nil, strings.Repeat("2", 64))
	if err != nil {
		t.Fatal(err)
	}
	runtime := session.NewRuntime(view)
	path := filepath.Join(t.TempDir(), "router.db")
	st, err := openFixtureStore(t, path)
	if err != nil {
		t.Fatal(err)
	}
	q := store.NewCompletionQueue(st)
	t.Cleanup(func() { _ = q.Shutdown(context.Background()); _ = st.Close() })
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	cfg := config.Loaded{SchemaVersion: 4, Server: config.Server{DataAddr: "127.0.0.1:8787", ControlAddr: "127.0.0.1:8788"}, Graph: g}
	now := time.Date(2026, 11, 13, 12, 0, 0, 0, time.UTC)
	hooks := seams{
		roundTrip: rt,
		now:       func() time.Time { return now },
		resolveCredential: func(_ context.Context, ref credentials.Ref) (string, error) {
			return "key-" + ref.Env, nil
		},
	}
	for _, option := range options {
		option(&hooks)
	}
	d, err := newRoutingDispatcher(cfg, st, q, []byte(systemOneDispatchSecret), runtime, hooks)
	if err != nil {
		t.Fatal(err)
	}
	return d, st, db
}

func systemOneDispatchBody() json.RawMessage {
	return json.RawMessage(`{"model":"build","state":{"client":"private-state","big":123456789012345678901234567890},"questions":{"kind":{"type":"noul"}}}`)
}

func systemOneDispatch(d *Dispatcher, header http.Header) (*httptest.ResponseRecorder, error) {
	w := httptest.NewRecorder()
	err := d.DispatchRequest(context.Background(), w, configured.RequestContext{Resource: "system-one", Protocol: protocol.SystemOne}, header, systemOneDispatchBody())
	return w, err
}

func countDispatchRows(t *testing.T, db *sql.DB, query string) int {
	t.Helper()
	var count int
	if err := db.QueryRow(query).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

func statusRoundTrip(t *testing.T, status int, calls *atomic.Int64, seen *[]string, mu *sync.Mutex) http.RoundTripper {
	return roundTripFunc(func(req *http.Request) (*http.Response, error) {
		calls.Add(1)
		mu.Lock()
		*seen = append(*seen, req.URL.Host+"|"+req.Header.Get("Authorization"))
		mu.Unlock()
		return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{}`)), Request: req}, nil
	})
}

func TestSystemOneAttemptPolicy(t *testing.T) {
	providers := []configured.ProviderSpec{
		systemOneDispatchProvider("a", "system-one", "m1"),
		systemOneDispatchProvider("b", "system-one", "m1"),
		systemOneDispatchProvider("c", "system-one", "m1"),
		systemOneDispatchProvider("d", "system-one", "m1"),
	}
	for attempts := 1; attempts <= 4; attempts++ {
		t.Run(fmt.Sprintf("status_only_%d", attempts), func(t *testing.T) {
			var calls atomic.Int64
			var seen []string
			var mu sync.Mutex
			route := []routepolicy.Card{{Provider: "a"}, {Provider: "b"}, {Provider: "c"}, {Provider: "d"}}
			d, _, db := newSystemOneDispatchHarness(t, statusRoundTrip(t, http.StatusServiceUnavailable, &calls, &seen, &mu), providers,
				[]configured.EndpointSpec{systemOneDispatchEndpoint("build", []string{"a", "b", "c", "d"}, route, attempts)}, routepolicy.Policy{})
			w, err := systemOneDispatch(d, nil)
			if err == nil || w.Code != http.StatusBadGateway {
				t.Fatalf("terminal status=%d err=%v", w.Code, err)
			}
			if got := int(calls.Load()); got != attempts {
				t.Fatalf("real sends=%d want=%d", got, attempts)
			}
			if len(seen) != attempts {
				t.Fatalf("distinct target sends=%d want=%d", len(seen), attempts)
			}
			if got := countDispatchRows(t, db, `SELECT COUNT(*) FROM request_records`); got != 1 {
				t.Fatalf("request rows=%d", got)
			}
			if got := countDispatchRows(t, db, `SELECT COUNT(*) FROM request_attempts`); got != attempts {
				t.Fatalf("attempt rows=%d want=%d", got, attempts)
			}
			if got := countDispatchRows(t, db, `SELECT COUNT(*) FROM session_bindings`); got != 1 {
				t.Fatalf("headerless attempts used %d session identities", got)
			}
		})
	}

	for _, tc := range []struct {
		status     int
		wantStatus int
		wantSends  int
		nameSuffix string
	}{
		// A complete ordinary 400/422 advances through the existing attempt
		// budget; 422 keeps the ordinary request-rejection client mapping.
		{http.StatusBadRequest, http.StatusBadRequest, 2, "ordinary_400_advances"},
		{http.StatusUnprocessableEntity, http.StatusBadRequest, 2, "ordinary_422_advances_and_maps_400"},
	} {
		t.Run(tc.nameSuffix, func(t *testing.T) {
			var calls atomic.Int64
			var seen []string
			var mu sync.Mutex
			d, _, db := newSystemOneDispatchHarness(t, statusRoundTrip(t, tc.status, &calls, &seen, &mu), providers,
				[]configured.EndpointSpec{systemOneDispatchEndpoint("build", []string{"a", "b"}, []routepolicy.Card{{Provider: "a"}, {Provider: "b"}}, 2)}, routepolicy.Policy{})
			w, err := systemOneDispatch(d, nil)
			if err == nil || w.Code != tc.wantStatus {
				t.Fatalf("status=%d want=%d err=%v", w.Code, tc.wantStatus, err)
			}
			if got := int(calls.Load()); got != tc.wantSends {
				t.Fatalf("status %d used %d sends, want %d", tc.status, got, tc.wantSends)
			}
			if got := countDispatchRows(t, db, `SELECT COUNT(*) FROM request_attempts`); got != tc.wantSends {
				t.Fatalf("status %d attempt rows=%d, want %d", tc.status, got, tc.wantSends)
			}
		})
	}

	t.Run("cooling_skips_preserve_original_policy", func(t *testing.T) {
		t.Run("n1_all_cooling_sends_start_point_once", func(t *testing.T) {
			var calls atomic.Int64
			var seen []string
			var mu sync.Mutex
			d, _, db := newSystemOneDispatchHarness(t, statusRoundTrip(t, http.StatusServiceUnavailable, &calls, &seen, &mu), providers,
				[]configured.EndpointSpec{systemOneDispatchEndpoint("build", []string{"a", "b"}, []routepolicy.Card{{Provider: "a"}, {Provider: "b"}}, 1)}, routepolicy.Policy{})
			for _, provider := range []string{"a", "b"} {
				key := "key-SYS_" + strings.ToUpper(provider)
				id := fakeHealthIdentity(t, d, provider, "m1", key)
				d.health.Begin(id).Finish(testRateLimitResult("60"))
			}
			w, err := systemOneDispatch(d, nil)
			if err == nil || w.Code != http.StatusBadGateway {
				t.Fatalf("N=1 all cooling status=%d err=%v", w.Code, err)
			}
			if calls.Load() != 1 || len(seen) != 1 || !strings.Contains(seen[0], "Bearer key-SYS_A") {
				t.Fatalf("N=1 all cooling sends=%v", seen)
			}
			if got := countDispatchRows(t, db, `SELECT COUNT(*) FROM request_attempts`); got != 1 {
				t.Fatalf("N=1 all cooling attempt rows=%d", got)
			}
		})

		t.Run("n2_all_cooling_is_zero_send_503", func(t *testing.T) {
			var calls atomic.Int64
			var seen []string
			var mu sync.Mutex
			d, _, db := newSystemOneDispatchHarness(t, statusRoundTrip(t, http.StatusServiceUnavailable, &calls, &seen, &mu), providers,
				[]configured.EndpointSpec{systemOneDispatchEndpoint("build", []string{"a", "b"}, []routepolicy.Card{{Provider: "a"}, {Provider: "b"}}, 2)}, routepolicy.Policy{})
			for _, provider := range []string{"a", "b"} {
				key := "key-SYS_" + strings.ToUpper(provider)
				id := fakeHealthIdentity(t, d, provider, "m1", key)
				d.health.Begin(id).Finish(testRateLimitResult("60"))
			}
			w, err := systemOneDispatch(d, nil)
			if err == nil || w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") != "60" {
				t.Fatalf("N=2 all cooling status=%d retry=%q err=%v", w.Code, w.Header().Get("Retry-After"), err)
			}
			if calls.Load() != 0 {
				t.Fatalf("N=2 all cooling sends=%d", calls.Load())
			}
			var state string
			if err := db.QueryRow(`SELECT failover_state FROM request_records`).Scan(&state); err != nil || state != "all_cooling" {
				t.Fatalf("all cooling state=%q err=%v", state, err)
			}
			if got := countDispatchRows(t, db, `SELECT COUNT(*) FROM request_attempts`); got != 0 {
				t.Fatalf("all cooling attempt rows=%d", got)
			}
		})
	})

	t.Run("transport_error_no_retry", func(t *testing.T) {
		var calls atomic.Int64
		rt := roundTripFunc(func(*http.Request) (*http.Response, error) {
			calls.Add(1)
			return nil, errors.New("synthetic transport failure")
		})
		d, _, db := newSystemOneDispatchHarness(t, rt, providers,
			[]configured.EndpointSpec{systemOneDispatchEndpoint("build", []string{"a", "b"}, []routepolicy.Card{{Provider: "a"}, {Provider: "b"}}, 2)}, routepolicy.Policy{})
		w, err := systemOneDispatch(d, nil)
		if err == nil || w.Code != http.StatusBadGateway {
			t.Fatalf("transport failure status=%d err=%v", w.Code, err)
		}
		if got := int(calls.Load()); got != 1 {
			t.Fatalf("transport failure used %d sends", got)
		}
		if got := countDispatchRows(t, db, `SELECT COUNT(*) FROM request_attempts`); got != 1 {
			t.Fatalf("transport failure attempt rows=%d", got)
		}
	})
}

func TestSystemOneDispatchIdentity(t *testing.T) {
	providers := []configured.ProviderSpec{
		systemOneDispatchProvider("a", "system-one", "m1"),
		systemOneDispatchProvider("b", "system-one", "m1"),
	}
	endpoint := systemOneDispatchEndpoint("build", []string{"a", "b"}, []routepolicy.Card{{Provider: "a"}, {Provider: "b"}}, 2)

	t.Run("valid header association and frozen identity", func(t *testing.T) {
		var calls atomic.Int64
		var seen []string
		var mu sync.Mutex
		d, st, db := newSystemOneDispatchHarness(t, statusRoundTrip(t, http.StatusServiceUnavailable, &calls, &seen, &mu), providers, []configured.EndpointSpec{endpoint}, routepolicy.Policy{})
		header := http.Header{"X-Opencode-Session": {"synthetic-decision-header"}}
		header["X-Opencode-Client"] = []string{"marker-only-observation"}
		want, err := session.IdentifyDecisionEndpoint(header, "build", d.secret)
		if err != nil {
			t.Fatal(err)
		}
		w, dispatchErr := systemOneDispatch(d, header)
		if dispatchErr == nil || w.Code != http.StatusBadGateway {
			t.Fatalf("status=%d err=%v", w.Code, dispatchErr)
		}
		if calls.Load() != 2 {
			t.Fatalf("attempts=%d", calls.Load())
		}
		if _, err := st.LoadTurnBinding(context.Background(), want, "build"); err != nil {
			t.Fatalf("decision header did not own the stable binding: %v", err)
		}
		if got := countDispatchRows(t, db, `SELECT COUNT(*) FROM session_bindings`); got != 1 {
			t.Fatalf("decision header identities=%d", got)
		}
	})

	t.Run("invalid header does not fall back", func(t *testing.T) {
		var calls atomic.Int64
		var seen []string
		var mu sync.Mutex
		d, _, db := newSystemOneDispatchHarness(t, statusRoundTrip(t, http.StatusServiceUnavailable, &calls, &seen, &mu), providers, []configured.EndpointSpec{endpoint}, routepolicy.Policy{})
		w, err := systemOneDispatch(d, http.Header{"X-Session-Id": {"same", "same"}})
		if err == nil || w.Code != http.StatusBadRequest {
			t.Fatalf("duplicate decision header status=%d err=%v", w.Code, err)
		}
		if calls.Load() != 0 || countDispatchRows(t, db, `SELECT COUNT(*) FROM session_bindings`) != 0 {
			t.Fatal("invalid decision header created a headerless request")
		}
	})

	t.Run("headerless state is not identity or continuation", func(t *testing.T) {
		var calls atomic.Int64
		var seen []string
		var mu sync.Mutex
		d, st, db := newSystemOneDispatchHarness(t, statusRoundTrip(t, http.StatusServiceUnavailable, &calls, &seen, &mu), providers, []configured.EndpointSpec{endpoint}, routepolicy.Policy{})
		if _, err := systemOneDispatch(d, nil); err == nil {
			t.Fatal("expected terminal upstream failure")
		}
		firstRows := countDispatchRows(t, db, `SELECT COUNT(*) FROM session_bindings`)
		if firstRows != 1 {
			t.Fatalf("first headerless request bindings=%d", firstRows)
		}
		if _, err := systemOneDispatch(d, nil); err == nil {
			t.Fatal("expected second terminal upstream failure")
		}
		if got := countDispatchRows(t, db, `SELECT COUNT(*) FROM session_bindings`); got != 2 {
			t.Fatalf("same state reused a headerless identity: bindings=%d", got)
		}
		if _, err := st.LoadTurnBinding(context.Background(), strings.Repeat("0", 64), "build"); err == nil {
			t.Fatal("invented a continuation binding")
		}
	})
}

func TestSystemOneMixedFamilyAdmissionZeroSend(t *testing.T) {
	decision := systemOneDispatchProvider("dec-a", "system-one", "m1")
	conversation := systemOneDispatchProvider("chat-c", "openai-compatible", "m1")
	conversationOtherModel := systemOneDispatchProvider("chat-m2", "openai-compatible", "m2")

	t.Run("tail after attempts", func(t *testing.T) {
		var calls atomic.Int64
		var seen []string
		var mu sync.Mutex
		d, _, db := newSystemOneDispatchHarness(t, statusRoundTrip(t, http.StatusServiceUnavailable, &calls, &seen, &mu),
			[]configured.ProviderSpec{decision, conversation},
			[]configured.EndpointSpec{systemOneDispatchEndpoint("build", []string{"dec-a", "chat-c"}, []routepolicy.Card{{Provider: "dec-a"}, {Provider: "chat-c"}}, 1)}, routepolicy.Policy{})
		w, err := systemOneDispatch(d, nil)
		if err == nil || w.Code != http.StatusBadRequest {
			t.Fatalf("mixed family status=%d err=%v", w.Code, err)
		}
		var envelope struct {
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		if json.Unmarshal(w.Body.Bytes(), &envelope) != nil || envelope.Error.Code != gateway.CodeUnsupportedFeature {
			t.Fatalf("mixed family body=%s", w.Body.String())
		}
		if calls.Load() != 0 || countDispatchRows(t, db, `SELECT COUNT(*) FROM request_records`) != 0 || countDispatchRows(t, db, `SELECT COUNT(*) FROM request_attempts`) != 0 {
			t.Fatalf("mixed family dispatch: calls=%d", calls.Load())
		}
	})

	t.Run("frozen model filters conversation tail", func(t *testing.T) {
		var calls atomic.Int64
		var seen []string
		var mu sync.Mutex
		d, _, _ := newSystemOneDispatchHarness(t, statusRoundTrip(t, http.StatusServiceUnavailable, &calls, &seen, &mu),
			[]configured.ProviderSpec{decision, conversationOtherModel},
			[]configured.EndpointSpec{systemOneDispatchEndpoint("build", []string{"dec-a"}, []routepolicy.Card{{Provider: "dec-a"}, {Provider: "chat-m2"}}, 1)}, routepolicy.Policy{})
		w, err := systemOneDispatch(d, nil)
		if err == nil || w.Code != http.StatusBadGateway {
			t.Fatalf("filtered tail status=%d err=%v", w.Code, err)
		}
		if calls.Load() != 1 {
			t.Fatalf("filtered tail sends=%d", calls.Load())
		}
	})
}
