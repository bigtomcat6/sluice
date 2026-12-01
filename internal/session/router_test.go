package session

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"sluice/internal/configured"
	"sluice/internal/credentials"
	"sluice/internal/gateway"
	"sluice/internal/store"
)

var hotTime = time.Date(2026, 10, 7, 12, 0, 0, 0, time.UTC)

func hotInput() configured.GraphInput {
	in := configured.GraphInput{DataAddr: "127.0.0.1:8787", ControlAddr: "127.0.0.1:8788"}
	for _, id := range []string{"a", "b"} {
		in.Providers = append(in.Providers, configured.ProviderSpec{ID: id, Name: id, CacheTTLSeconds: 300, API: "openai-compatible", BaseURL: "https://" + id + ".example.invalid/v1", ReasoningField: "reasoning_content", Credential: credentials.Ref{Kind: "env", Env: "HOT_" + strings.ToUpper(id)}, Models: map[string]configured.ModelSpec{"deepseek": {Limit: configured.Limit{Context: 8192, Output: 4096}}}})
	}
	in.Endpoints = []configured.EndpointSpec{{ID: "deepseek", Default: "a", Upstreams: []configured.Upstream{{Provider: "a", Model: "deepseek"}, {Provider: "b", Model: "deepseek"}}}}
	return in
}

func hotGraph(t testing.TB, in configured.GraphInput) *configured.Graph {
	t.Helper()
	g, err := configured.CompileGraph(in)
	if err != nil {
		t.Fatal(err)
	}
	return g
}

// hotView builds the single runtime view for a test graph input by treating each
// declared provider as one account whose template is the provider itself. The
// endpoint model is taken from the endpoint's first declared upstream.
func hotView(t testing.TB, in configured.GraphInput) *configured.View {
	t.Helper()
	return hotViewRevision(t, in, strings.Repeat("f", 64))
}

// hotViewRevision is hotView with an explicit view revision, so a test can
// distinguish two immutable views and prove publication revalidation.
func hotViewRevision(t testing.TB, in configured.GraphInput, revision string) *configured.View {
	t.Helper()
	templates := make([]configured.ProviderSpec, 0, len(in.Providers))
	accounts := make([]configured.AccountMetadata, 0, len(in.Providers))
	for _, p := range in.Providers {
		templates = append(templates, configured.ProviderSpec{ID: p.ID, TemplateID: p.ID, Name: p.Name, CacheTTLSeconds: p.CacheTTLSeconds, API: p.API, BaseURL: p.BaseURL, ReasoningField: p.ReasoningField, Headers: p.Headers, Body: p.Body, Models: p.Models})
		accounts = append(accounts, configured.AccountMetadata{ID: p.ID, Provider: p.ID, AuthType: p.Credential.Kind, Credential: p.Credential})
	}
	declarations := make([]configured.EndpointSpec, 0, len(in.Endpoints))
	for _, ep := range in.Endpoints {
		model := ""
		if len(ep.Upstreams) > 0 {
			model = ep.Upstreams[0].Model
		}
		declarations = append(declarations, configured.EndpointSpec{ID: ep.ID, Model: model})
	}
	limit := configured.Limit{Context: 1000000, Output: 384000}
	view, err := configured.CompileView(configured.GraphInput{DataAddr: in.DataAddr, ControlAddr: in.ControlAddr, DefaultLimit: limit, Providers: templates, Endpoints: declarations}, accounts, revision)
	if err != nil {
		t.Fatal(err)
	}
	return view
}

func hotRuntime(t testing.TB, in configured.GraphInput) *Runtime {
	t.Helper()
	return NewRuntime(hotView(t, in))
}

// All routing and persistence assertions use a real four-table Store. The
// second connection is test-only inspection, not a replacement persistence seam.
func hotStore(t testing.TB) (*store.Store, *sql.DB) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "router.db")
	st, err := openSeededStore(path)
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close(); st.Close() })
	return st, db
}

func hotNew(t testing.TB, runtime *Runtime, st *store.Store) *Router {
	t.Helper()
	r, err := NewRouter(RouterDeps{Runtime: runtime, Store: st, Now: func() time.Time { return hotTime }, ResolveCredential: func(context.Context, credentials.Ref) (string, error) { return "synthetic-key", nil }})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func hotRouter(t *testing.T) (*Router, *store.Store) {
	t.Helper()
	st, _ := hotStore(t)
	return hotNew(t, hotRuntime(t, hotInput()), st), st
}

func hotRequest(t *testing.T, role string) gateway.ValidatedRequest {
	t.Helper()
	return hotRaw(t, `{"model":"router","messages":[{"role":"`+role+`","content":"x"}]}`)
}

func hotRaw(t *testing.T, raw string) gateway.ValidatedRequest {
	t.Helper()
	q, err := gateway.ValidateRequest([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	return q
}

func hotCode(t *testing.T, err error, code string) {
	t.Helper()
	var e *Error
	if !errors.As(err, &e) || e.Code != code {
		t.Fatalf("want %s, got %v", code, err)
	}
}

func hotSeed(t *testing.T, r *Router, hash, endpoint, provider string, at time.Time) {
	t.Helper()
	err := r.store.StartTurn(context.Background(), store.TurnStartInput{RequestID: strings.Repeat("f", 32), Binding: store.TurnBinding{SessionHash: hash, EndpointID: endpoint, ProviderID: provider, ModelID: "deepseek", CreatedAtMS: at.UnixMilli(), LastActivityAtMS: at.UnixMilli()}, UpstreamModel: "deepseek", ConfigRevision: r.runtime.Load().Revision(), TurnKind: "new_turn", Decision: "new_session", SelectionGeneration: 1, StartedAtMS: at.UnixMilli()})
	if err != nil {
		t.Fatal(err)
	}
}

// Catches using current selection for every continuation, using binding for a
// new turn, and confusing a genuinely missing row with a valid old binding.
func TestHotBindingMatrix(t *testing.T) {
	for _, tc := range []struct{ name, binding, role, provider, decision string }{
		{"new", "", "user", "b", "new_session"},
		{"follow", "a", "user", "b", "follow_selection"},
		{"same", "b", "user", "b", "same_provider"},
		{"continuation", "a", "assistant", "a", "turn_continuation"},
		{"missing", "", "assistant", "b", "forced_switch"},
		{"removed", "removed", "assistant", "b", "forced_switch"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, st := hotRouter(t)
			hash := strings.Repeat("a", 64)
			if tc.binding != "" {
				hotSeed(t, r, hash, "deepseek", tc.binding, hotTime.Add(-time.Minute))
			}
			if _, err := r.Pin(context.Background(), "deepseek", "b", ""); err != nil {
				t.Fatal(err)
			}
			sel, key, err := r.Begin(context.Background(), "deepseek", hash, hotRequest(t, tc.role), hotTime)
			if err != nil {
				t.Fatal(err)
			}
			if sel.Route.ProviderID != tc.provider || sel.Decision != tc.decision || sel.Current.Generation != 2 || key != "synthetic-key" {
				t.Fatalf("wrong frozen selection: %+v", sel)
			}
			row, err := st.LoadTurnRequest(context.Background(), sel.RequestID)
			if err != nil || row.ProviderID != tc.provider || row.SelectionGeneration != 2 || row.DispatchAtMS != nil {
				t.Fatalf("wrong durable request: %+v, %v", row, err)
			}
			binding, err := st.LoadTurnBinding(context.Background(), hash, "deepseek")
			if err != nil || binding.ProviderID != tc.provider {
				t.Fatalf("wrong binding: %+v, %v", binding, err)
			}
			r.End(sel, hotTime, nil, false)
		})
	}
}

func TestHotStartupSelections(t *testing.T) {
	for _, tc := range []struct {
		name, saved, want string
		generation        int64
		invalid           bool
	}{
		{"missing", "", "a", 1, false},
		{"valid", "b", "b", 7, false},
		{"removed", "removed", "a", 8, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, _ := hotStore(t)
			if tc.saved != "" {
				if err := st.PutEndpointSelection(context.Background(), store.EndpointSelection{EndpointID: "deepseek", ProviderID: tc.saved, Generation: 7, SelectedAtMS: 123}); err != nil {
					t.Fatal(err)
				}
			}
			reads := 0
			r, err := NewRouter(RouterDeps{Runtime: hotRuntime(t, hotInput()), Store: st, Now: func() time.Time { return hotTime }, ResolveCredential: func(context.Context, credentials.Ref) (string, error) {
				reads++
				return "", errors.New("must not resolve at startup")
			}})
			if err != nil {
				t.Fatal(err)
			}
			got, ok := r.CurrentSelection("deepseek")
			if !ok || got.ProviderID != tc.want || got.Generation != tc.generation || reads != 0 {
				t.Fatalf("startup: %+v reads=%d", got, reads)
			}
			if tc.saved == "b" && got.SelectedAtMS != 123 {
				t.Fatal("valid saved timestamp replaced")
			}
			startup := r.StartupSelections()
			if len(startup) != 1 || (startup[0].PreviousInvalid != nil) != tc.invalid {
				t.Fatalf("startup facts: %+v", startup)
			}
			if tc.invalid {
				*startup[0].PreviousInvalid = "mutated"
			}
			startup[0].Selection.ProviderID = "mutated"
			copy := r.StartupSelections()
			if copy[0].Selection.ProviderID != tc.want || tc.invalid && *copy[0].PreviousInvalid != "removed" {
				t.Fatal("startup alias")
			}
		})
	}
}

func TestHotStartupFailureAndOverflow(t *testing.T) {
	st, _ := hotStore(t)
	rt := hotRuntime(t, hotInput())
	if err := st.PutEndpointSelection(context.Background(), store.EndpointSelection{EndpointID: "deepseek", ProviderID: "removed", Generation: math.MaxInt64, SelectedAtMS: 123}); err != nil {
		t.Fatal(err)
	}
	if r, err := NewRouter(RouterDeps{Runtime: rt, Store: st}); r != nil || err == nil {
		t.Fatal("overflow produced router")
	}
	st.Close()
	if r, err := NewRouter(RouterDeps{Runtime: rt, Store: st}); r != nil || err == nil {
		t.Fatal("read failure became default")
	}
	st, _ = hotStore(t)
	if r, err := NewRouter(RouterDeps{Runtime: rt, Store: st, SaveSelection: func(context.Context, store.EndpointSelection) error { return errors.New("write failure") }}); r == nil || err != nil {
		t.Fatal("alignment failure must preserve a recoverable router", err)
	} else if _, ok := r.CurrentSelection("deepseek"); ok {
		t.Fatal("write failure published an uncommitted selection")
	}
}

func hotWait[T any](t *testing.T, ctx context.Context, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-ctx.Done():
		t.Fatal("barrier/join timeout")
		var zero T
		return zero
	}
}

// Catches publication before commit, mixed current facts, waiting on the switch
// lock in Begin, and restart recovery incorrectly reading process memory.
func TestHotCommitBeforePublish(t *testing.T) {
	r, st := hotRouter(t)
	committed, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	defer unblock()
	r.saveSelection = func(ctx context.Context, row store.EndpointSelection) error {
		if err := st.PutEndpointSelection(ctx, row); err != nil {
			return err
		}
		close(committed)
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	joinSwitch := hotAsync(t, ctx, func() error { _, err := r.Pin(ctx, "deepseek", "b", ""); return err })
	hotWait(t, ctx, committed)
	saved, err := st.LoadEndpointSelection(ctx, "deepseek")
	if err != nil || saved.ProviderID != "b" {
		t.Fatalf("commit missing: %+v %v", saved, err)
	}
	current, _ := r.CurrentSelection("deepseek")
	if current.ProviderID != "a" || current.Generation != 1 {
		t.Fatal("premature publication")
	}
	restarted := hotNew(t, r.runtime, st)
	if got, _ := restarted.CurrentSelection("deepseek"); got != saved {
		t.Fatal("restart did not recover commit")
	}
	q := hotRequest(t, "user")
	joinBegin := hotAsync(t, ctx, func() hotBeginResult {
		sel, key, err := r.Begin(ctx, "deepseek", strings.Repeat("c", 64), q, hotTime)
		return hotBeginResult{sel, key, err}
	})
	result := joinBegin()
	if result.err != nil {
		t.Fatal(result.err)
	}
	sel := result.selection
	if sel.Route.ProviderID != "a" || sel.Current.Generation != 1 {
		t.Fatal("mixed selection")
	}
	r.End(sel, hotTime, nil, false)
	unblock()
	if err := joinSwitch(); err != nil {
		t.Fatal(err)
	}
	current, _ = r.CurrentSelection("deepseek")
	if current.ProviderID != "b" || current.Generation != 2 {
		t.Fatal("publication missing")
	}
}

func TestHotSwitchFailureKeepsMemory(t *testing.T) {
	r, st := hotRouter(t)
	before, _ := r.CurrentSelection("deepseek")
	r.now = func() time.Time { return hotTime.Add(time.Hour) }
	st.Close()
	_, err := r.Pin(context.Background(), "deepseek", "b", "")
	hotCode(t, err, "store_unavailable")
	after, _ := r.CurrentSelection("deepseek")
	if !reflect.DeepEqual(before, after) {
		t.Fatal("failed write changed memory")
	}
}

// Catches trusting an injected resolver's nil error despite an unsafe key, and
// any StartTurn/NewID or observation mutation before credential success.
func TestHotCredentialFailureIsReadOnly(t *testing.T) {
	for _, role := range []string{"user", "assistant"} {
		for _, bad := range []struct {
			name, key string
			err       error
		}{
			{"empty", "", nil}, {"newline", "bad\nkey", nil}, {"space", "bad key", nil},
			{"missing", "", &credentials.Error{Code: credentials.CodeMissing, Detail: "private-source-sentinel"}},
		} {
			t.Run(role+"/"+bad.name, func(t *testing.T) {
				st, db := hotStore(t)
				r := hotNew(t, hotRuntime(t, hotInput()), st)
				hash := strings.Repeat("a", 64)
				first, _, err := r.Begin(context.Background(), "deepseek", hash, hotRequest(t, "user"), hotTime)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := r.Pin(context.Background(), "deepseek", "b", ""); err != nil {
					t.Fatal(err)
				}
				before := r.Observations()
				r.newID = func() (string, error) {
					t.Error("credential failure reached NewID")
					return strings.Repeat("e", 32), nil
				}
				// Old A and current B both fail. Verify the authorized follow
				// preflight too, retaining all original no-write assertions.
				var refs []string
				r.resolve = func(_ context.Context, ref credentials.Ref) (string, error) {
					refs = append(refs, ref.Env)
					return bad.key, bad.err
				}
				sel, key, err := r.Begin(context.Background(), "deepseek", hash, hotRequest(t, role), hotTime.Add(time.Minute))
				hotCode(t, err, "credential_unavailable")
				wantRefs := []string{"HOT_B"}
				if role == "assistant" {
					wantRefs = []string{"HOT_A", "HOT_B"}
				}
				if !reflect.DeepEqual(refs, wantRefs) {
					t.Errorf("resolved %v, want %v", refs, wantRefs)
				}
				if sel != nil || key != "" {
					t.Fatal("failure returned dispatch material")
				}
				var requests int
				if err := db.QueryRow(`SELECT COUNT(*) FROM request_records`).Scan(&requests); err != nil {
					t.Fatal(err)
				}
				binding, err := st.LoadTurnBinding(context.Background(), hash, "deepseek")
				if err != nil || binding.ProviderID != "a" || binding.LastActivityAtMS != hotTime.UnixMilli() || requests != 1 || !reflect.DeepEqual(before, r.Observations()) {
					t.Fatal("credential failure changed durable/runtime metadata")
				}
				r.End(first, hotTime, nil, false)
			})
		}
	}
}

func TestHotNewSessionCredentialFailureCreatesNoRows(t *testing.T) {
	st, db := hotStore(t)
	r := hotNew(t, hotRuntime(t, hotInput()), st)
	r.resolve = func(context.Context, credentials.Ref) (string, error) {
		return "", &credentials.Error{Code: credentials.CodeMissing}
	}
	r.newID = func() (string, error) { t.Error("missing credential reached NewID"); return "", nil }
	sel, key, err := r.Begin(context.Background(), "deepseek", strings.Repeat("a", 64), hotRequest(t, "user"), hotTime)
	hotCode(t, err, "credential_unavailable")
	if sel != nil || key != "" || len(r.Observations()) != 0 {
		t.Fatal("failed new session changed runtime")
	}
	var bindings, requests int
	if err := db.QueryRow(`SELECT (SELECT COUNT(*) FROM session_bindings),(SELECT COUNT(*) FROM request_records)`).Scan(&bindings, &requests); err != nil {
		t.Fatal(err)
	}
	if bindings != 0 || requests != 0 {
		t.Fatal("failed new credential wrote metadata")
	}
}

type hotExternalError struct{}

func (hotExternalError) Error() string { panic("external error must not be formatted") }

func TestHotCredentialSafeCategoriesAndIdempotence(t *testing.T) {
	r, _ := hotRouter(t)
	route, _ := r.graph().Route("deepseek", "a")
	for _, err := range []error{&credentials.Error{Code: credentials.CodePermissionDenied, Detail: "secret-content-sentinel"}, hotExternalError{}} {
		r.resolve = func(context.Context, credentials.Ref) (string, error) { return "secret-key-sentinel", err }
		before, _ := r.CurrentSelection("deepseek")
		_, got := r.Pin(context.Background(), "deepseek", "a", "")
		hotCode(t, got, "credential_unavailable")
		if strings.Contains(got.Error(), "sentinel") {
			t.Fatal("raw credential detail leaked")
		}
		if err, ok := err.(*credentials.Error); ok && !strings.Contains(got.Error(), err.Code) {
			t.Fatal("safe category lost")
		}
		after, _ := r.CurrentSelection("deepseek")
		if after != before {
			t.Fatal("idempotent failure changed selection")
		}
		if key, err := r.ResolveSelected(context.Background(), route); key != "" || err == nil {
			t.Fatal("resolve returned failed key")
		}
	}
	observations := r.CredentialObservations()
	if len(observations) != 2 || observations[0].State != CredentialUnavailable || observations[1].State != CredentialNotChecked {
		t.Fatalf("credential states: %+v", observations)
	}
	data, _ := json.Marshal(observations)
	if strings.Contains(string(data), "HOT_") || strings.Contains(string(data), "sentinel") {
		t.Fatal("private credential observation")
	}
	reads := 0
	r.resolve = func(context.Context, credentials.Ref) (string, error) { reads++; return "synthetic-key", nil }
	for i := 0; i < 2; i++ {
		result, err := r.Pin(context.Background(), "deepseek", "a", "")
		if err != nil || result.Changed || result.Generation != 1 {
			t.Fatalf("idempotent switch: %+v %v", result, err)
		}
	}
	if reads != 2 {
		t.Fatal("credential cached for idempotent switch")
	}
}

func TestHotSelectedValidationBeforeCredentialsAndWrites(t *testing.T) {
	for _, tc := range []struct {
		name, raw string
		reasoning bool
	}{
		{"reasoning", `{"model":"router","messages":[{"role":"assistant","content":"x","reasoning_content":"one","reasoning":"two"},{"role":"user","content":"x"}]}`, true},
		{"limit", `{"model":"router","max_tokens":4097,"messages":[{"role":"user","content":"x"}]}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := hotInput()
			if tc.reasoning {
				in.Providers[1].ReasoningField = "reasoning"
			}
			st, db := hotStore(t)
			r := hotNew(t, hotRuntime(t, in), st)
			hash := strings.Repeat("a", 64)
			hotSeed(t, r, hash, "deepseek", "a", hotTime)
			if _, err := r.Pin(context.Background(), "deepseek", "b", ""); err != nil {
				t.Fatal(err)
			}
			r.resolve = func(context.Context, credentials.Ref) (string, error) {
				t.Error("invalid target request reached credential resolution")
				return "synthetic-key", nil
			}
			r.newID = func() (string, error) {
				t.Error("invalid target request reached NewID")
				return strings.Repeat("e", 32), nil
			}
			if sel, key, err := r.Begin(context.Background(), "deepseek", hash, hotRaw(t, tc.raw), hotTime); err == nil || sel != nil || key != "" {
				t.Fatal("invalid request became dispatchable")
			}
			var n int
			if err := db.QueryRow(`SELECT COUNT(*) FROM request_records`).Scan(&n); err != nil {
				t.Fatal(err)
			}
			binding, err := st.LoadTurnBinding(context.Background(), hash, "deepseek")
			if err != nil || binding.ProviderID != "a" || n != 1 || len(r.Observations()) != 0 {
				t.Fatal("invalid target request changed metadata")
			}
		})
	}
}

func TestHotFrozenBodyAndSelectedModelLimit(t *testing.T) {
	in := hotInput()
	model := in.Providers[1].Models["deepseek"]
	model.Limit.Output = 1 // endpoint advertisement is min, selected A is still 4096
	in.Providers[1].Models["deepseek"] = model
	in.Providers[0].Body = map[string]json.RawMessage{"temperature": json.RawMessage(`0.5`)}
	st, _ := hotStore(t)
	r := hotNew(t, hotRuntime(t, in), st)
	r.resolve = func(_ context.Context, ref credentials.Ref) (string, error) {
		if ref.Env != "HOT_A" {
			t.Error("unselected bad credential read")
			return "", hotExternalError{}
		}
		return "synthetic-key", nil
	}
	q := hotRaw(t, `{"model":"router","max_tokens":100,"temperature":1,"messages":[{"role":"user","content":"x"}]}`)
	sel, key, err := r.Begin(context.Background(), "deepseek", strings.Repeat("a", 64), q, hotTime)
	if err != nil || key != "synthetic-key" {
		t.Fatal(err)
	}
	for i := range q.Body {
		q.Body[i] = ' '
	}
	var body map[string]json.RawMessage
	if err := json.Unmarshal(sel.Body, &body); err != nil {
		t.Fatal("body aliases inbound request")
	}
	if string(body["temperature"]) != "0.5" || string(body["model"]) != `"deepseek"` || string(body["max_tokens"]) != "100" {
		t.Fatalf("not effective frozen body: %s", sel.Body)
	}
	for _, observation := range r.CredentialObservations() {
		if observation.ProviderID == "b" && observation.State != CredentialNotChecked {
			t.Fatal("unselected credential observed")
		}
	}
	r.End(sel, hotTime, nil, false)
}

func TestHotSQLFailuresDoNotDispatchOrChangeBinding(t *testing.T) {
	for _, closeStore := range []bool{false, true} {
		t.Run(fmt.Sprint(closeStore), func(t *testing.T) {
			st, db := hotStore(t)
			r := hotNew(t, hotRuntime(t, hotInput()), st)
			hash := strings.Repeat("a", 64)
			first, _, err := r.Begin(context.Background(), "deepseek", hash, hotRequest(t, "user"), hotTime)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := r.Pin(context.Background(), "deepseek", "b", ""); err != nil {
				t.Fatal(err)
			}
			before := r.Observations()
			r.newID = func() (string, error) { return first.RequestID, nil } // real transaction's duplicate insert must roll back rebind
			if closeStore {
				st.Close()
			}
			sel, key, err := r.Begin(context.Background(), "deepseek", hash, hotRequest(t, "user"), hotTime.Add(time.Hour))
			hotCode(t, err, "store_unavailable")
			if sel != nil || key != "" || !reflect.DeepEqual(before, r.Observations()) {
				t.Fatal("failed SQL changed inflight/returned dispatch")
			}
			var provider string
			var n, dispatches, activity int64
			if err := db.QueryRow(`SELECT provider_id,last_activity_at_ms FROM session_bindings`).Scan(&provider, &activity); err != nil {
				t.Fatal(err)
			}
			if err := db.QueryRow(`SELECT COUNT(*),COUNT(dispatch_at_ms) FROM request_records`).Scan(&n, &dispatches); err != nil {
				t.Fatal(err)
			}
			if provider != "a" || activity != hotTime.UnixMilli() || n != 1 || dispatches != 0 {
				t.Fatal("SQL failure persisted request/rebind/dispatch")
			}
			r.End(first, hotTime, nil, false)
		})
	}
}

func TestHotRetentionMissingOnlyAndRestart(t *testing.T) {
	r, st := hotRouter(t)
	hash := strings.Repeat("a", 64)
	hotSeed(t, r, hash, "deepseek", "a", hotTime.Add(-48*time.Hour))
	if _, err := r.Pin(context.Background(), "deepseek", "b", ""); err != nil {
		t.Fatal(err)
	}
	restarted := hotNew(t, r.runtime, st)
	if len(restarted.FinishingSessions("deepseek", "b")) != 0 || len(restarted.Observations()) != 0 {
		t.Fatal("runtime state survived restart")
	}
	old, _, err := restarted.Begin(context.Background(), "deepseek", hash, hotRequest(t, "assistant"), hotTime)
	if err != nil || old.Route.ProviderID != "b" || old.Decision != "cache_expired" {
		t.Fatal("durable binding was not reloaded and expired by provider TTL")
	}
	restarted.End(old, hotTime, nil, false)
	later := hotTime.Add(15 * 24 * time.Hour)
	if _, err := st.RunRetention(context.Background(), later.UnixMilli()); err != nil {
		t.Fatal(err)
	}
	var missing *store.Error
	if _, err := st.LoadTurnBinding(context.Background(), hash, "deepseek"); !errors.As(err, &missing) || missing.Code != store.CodeBindingNotFound {
		t.Fatal("14d cleanup did not remove binding")
	}
	next, _, err := restarted.Begin(context.Background(), "deepseek", hash, hotRequest(t, "assistant"), later)
	if err != nil || next.Route.ProviderID != "b" || next.Decision != "forced_switch" {
		t.Fatal("deleted binding was reused from memory")
	}
	restarted.End(next, later, nil, false)
}

func TestHotTitleAndNewUserFollowActualValidatedRequests(t *testing.T) {
	for _, raw := range []string{
		`{"model":"router","messages":[{"role":"user","content":"give this conversation a title"}]}`,
		`{"model":"router","messages":[{"role":"assistant","tool_calls":[{"id":"call-1","type":"function","function":{"name":"f","arguments":"{}"}}]},{"role":"tool","tool_call_id":"call-1","content":"ok"},{"role":"user","content":"interrupt"}]}`,
	} {
		r, st := hotRouter(t)
		hash := strings.Repeat("a", 64)
		old, _, err := r.Begin(context.Background(), "deepseek", hash, hotRequest(t, "user"), hotTime)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := r.Pin(context.Background(), "deepseek", "b", ""); err != nil {
			t.Fatal(err)
		}
		q := hotRaw(t, raw)
		if q.TurnKind != "new_turn" {
			t.Fatal("fixture is not validated new turn")
		}
		title, _, err := r.Begin(context.Background(), "deepseek", hash, q, hotTime.Add(time.Minute))
		if err != nil || title.Route.ProviderID != "b" {
			t.Fatal("new request did not follow B")
		}
		finish := "stop"
		r.End(title, hotTime.Add(2*time.Minute), &finish, false)
		finish = "mutated"
		if reason := r.Observations()[0].FinishReason; reason == nil || *reason != "stop" {
			t.Fatal("End retained caller-owned finish pointer")
		}
		r.End(old, hotTime.Add(time.Minute), nil, false) // late old reply must not reset provider/binding/activity
		obs := r.Observations()
		binding, err := st.LoadTurnBinding(context.Background(), hash, "deepseek")
		if err != nil || binding.ProviderID != "b" || len(obs) != 1 || obs[0].ProviderID != "b" || obs[0].Inflight != 0 || obs[0].LastActivityMS != hotTime.Add(2*time.Minute).UnixMilli() {
			t.Fatal("old reply reverted current facts")
		}
		cont, _, err := r.Begin(context.Background(), "deepseek", hash, hotRequest(t, "assistant"), hotTime.Add(3*time.Minute))
		if err != nil || cont.Route.ProviderID != "b" {
			t.Fatal("title continuation reverted to A")
		}
		r.End(cont, hotTime.Add(4*time.Minute), &finish, false)
		copy := r.Observations()
		*copy[0].FinishReason = "aliased"
		if *r.Observations()[0].FinishReason != "mutated" {
			t.Fatal("finish snapshot aliases caller")
		}
	}
	// A new user does not legalize unresolved tool history: use the real validator.
	if _, err := gateway.ValidateRequest([]byte(`{"model":"router","messages":[{"role":"assistant","tool_calls":[{"id":"call-1","type":"function","function":{"name":"f","arguments":"{}"}}]},{"role":"user","content":"interrupt"}]}`)); err == nil {
		t.Fatal("pending history policy relaxed")
	}
}

func TestHotMembershipOverflowAndEndpointStartupIsolation(t *testing.T) {
	in := hotInput()
	in.Endpoints = append(in.Endpoints, configured.EndpointSpec{ID: "other", Default: "a", Upstreams: in.Endpoints[0].Upstreams})
	st, db := hotStore(t)
	for _, row := range []store.EndpointSelection{{EndpointID: "deepseek", ProviderID: "b", Generation: math.MaxInt64, SelectedAtMS: 123}, {EndpointID: "other", ProviderID: "b", Generation: 1, SelectedAtMS: 789}, {EndpointID: "historic", ProviderID: "a", Generation: 3, SelectedAtMS: 456}} {
		if err := st.PutEndpointSelection(context.Background(), row); err != nil {
			t.Fatal(err)
		}
	}
	r := hotNew(t, hotRuntime(t, in), st)
	if len(r.StartupSelections()) != 2 {
		t.Fatal("historical endpoint exposed")
	}
	if _, ok := r.CurrentSelection("historic"); ok {
		t.Fatal("historical selection exposed")
	}
	current, _ := r.CurrentSelection("deepseek")
	other, _ := r.CurrentSelection("other")
	if current.ProviderID != "b" || current.SelectedAtMS != 123 || other.Generation != 1 || other.ProviderID != "b" || other.SelectedAtMS != 789 {
		t.Fatal("one endpoint overwrote another")
	}
	var rows int
	if err := db.QueryRow(`SELECT COUNT(*) FROM endpoint_selection`).Scan(&rows); err != nil || rows != 3 {
		t.Fatal("startup deleted history")
	}
	r.resolve = func(context.Context, credentials.Ref) (string, error) {
		t.Error("membership failure resolved credential")
		return "synthetic-key", nil
	}
	_, err := r.Pin(context.Background(), "missing", "a", "")
	hotCode(t, err, "endpoint_not_found")
	_, err = r.Pin(context.Background(), "deepseek", "removed", "")
	hotCode(t, err, "provider_not_in_endpoint")
	r.resolve = func(context.Context, credentials.Ref) (string, error) { return "synthetic-key", nil }
	_, err = r.Pin(context.Background(), "deepseek", "a", "")
	hotCode(t, err, "store_unavailable")
	if got, _ := r.CurrentSelection("deepseek"); got != current {
		t.Fatal("generation overflow changed memory")
	}
}

// Buffered results plus a cached join ensure every worker is joined even when
// an assertion fails. All barriers use one bounded context; no sleeps/polling.
func hotAsync[T any](t *testing.T, ctx context.Context, fn func() T) func() T {
	t.Helper()
	done := make(chan T, 1)
	go func() { done <- fn() }()
	var once sync.Once
	var result T
	join := func() T { once.Do(func() { result = hotWait(t, ctx, done) }); return result }
	t.Cleanup(func() { join() })
	return join
}

type hotBeginResult struct {
	selection *RequestSelection
	key       string
	err       error
}

func TestHotBeginSnapshotAndObservationLockGraph(t *testing.T) {
	r, st := hotRouter(t)
	hash := strings.Repeat("a", 64)
	q := hotRequest(t, "user")
	first, _, err := r.Begin(context.Background(), "deepseek", hash, q, hotTime)
	if err != nil {
		t.Fatal(err)
	}
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	defer unblock()
	r.resolve = func(ctx context.Context, ref credentials.Ref) (string, error) {
		if ref.Env == "HOT_A" {
			close(entered)
			select {
			case <-release:
			case <-ctx.Done():
				return "", ctx.Err()
			}
		}
		return "synthetic-key", nil
	}
	continuation := hotRequest(t, "assistant")
	joinBegin := hotAsync(t, ctx, func() hotBeginResult {
		sel, key, err := r.Begin(ctx, "deepseek", hash, continuation, hotTime.Add(time.Minute))
		return hotBeginResult{sel, key, err}
	})
	hotWait(t, ctx, entered) // Credential preflight runs outside the state lock.
	joinSwitch := hotAsync(t, ctx, func() error {
		result, err := r.Pin(ctx, "deepseek", "b", "")
		if err == nil && (result.FinishingSessions["a"] != 0 || result.Generation != 2) {
			return errors.New("admission without a real send fabricated finishing work")
		}
		return err
	})
	if err := joinSwitch(); err != nil {
		t.Fatal(err)
	} // must not wait for state.mu
	joinReads := hotAsync(t, ctx, func() []RuntimeObservation { _ = r.FinishingSessions("deepseek", "b"); return r.Observations() })
	if obs := joinReads(); len(obs) != 1 || obs[0].ProviderID != "a" || obs[0].Inflight != 1 {
		t.Fatal("locked Begin changed observation before Start")
	}
	unblock()
	result := joinBegin()
	if result.err != nil {
		t.Fatal(result.err)
	}
	// The preflight runs outside the decision lock, so the pin that completed
	// before the final admission is the current selection; the continuation
	// route itself still follows the older binding.
	if result.selection.Route.ProviderID != "a" || result.selection.Current.ProviderID != "b" || result.selection.Current.Generation != 2 {
		t.Fatalf("post-preflight admission mixed authority: route=%s current=%+v", result.selection.Route.ProviderID, result.selection.Current)
	}
	row, err := st.LoadTurnRequest(ctx, result.selection.RequestID)
	if err != nil || row.SelectionGeneration != 2 || row.ProviderID != "a" {
		t.Fatal("durable snapshot is mixed")
	}
	lease, _, err := r.BeginAttempt(ctx, result.selection, "a")
	if err != nil {
		t.Fatal(err)
	}
	if got := r.FinishingSessions("deepseek", "b"); got["a"] != 1 {
		t.Fatal("counted requests instead of sessions")
	}
	// Finishing maps and runtime snapshots cannot mutate live facts.
	copy := r.FinishingSessions("deepseek", "b")
	copy["a"] = 999
	if r.FinishingSessions("deepseek", "b")["a"] != 1 {
		t.Fatal("finishing map alias")
	}
	lease.End()
	finish := "stop"
	joinEnd1 := hotAsync(t, ctx, func() struct{} { r.End(first, hotTime.Add(2*time.Minute), &finish, false); return struct{}{} })
	joinEnd2 := hotAsync(t, ctx, func() struct{} {
		r.End(result.selection, hotTime.Add(3*time.Minute), &finish, false)
		return struct{}{}
	})
	joinEnd1()
	joinEnd2()
	if obs := r.Observations(); obs[0].Inflight != 0 || obs[0].LastActivityMS != hotTime.Add(3*time.Minute).UnixMilli() || *obs[0].FinishReason != "stop" {
		t.Fatal("concurrent End lost activity/inflight/finish")
	}
	if len(r.FinishingSessions("deepseek", "b")) != 0 {
		t.Fatal("finished session counted")
	}
}

// Catches omitting idle tool loops, double-counting both finishing conditions,
// retaining a superseded finish reason, or restoring display state from SQL.
func TestHotFinishingIdleToolCalls(t *testing.T) {
	stop, unknown := "stop", "unknown"
	for _, tc := range []struct {
		name   string
		finish *string
	}{{"stop", &stop}, {"nil", nil}, {"unknown", &unknown}} {
		t.Run(tc.name, func(t *testing.T) {
			r, st := hotRouter(t)
			ctx := context.Background()
			hash := strings.Repeat("a", 64)
			first, _, err := r.Begin(ctx, "deepseek", hash, hotRequest(t, "user"), hotTime)
			if err != nil {
				t.Fatal(err)
			}
			tools := "tool_calls"
			r.End(first, hotTime.Add(time.Minute), &tools, false)
			if obs := r.Observations(); len(obs) != 1 || obs[0].Inflight != 0 || obs[0].FinishReason == nil || *obs[0].FinishReason != "tool_calls" {
				t.Fatalf("fixture is not an idle tool loop: %+v", obs)
			}
			if got := r.FinishingSessions("deepseek", "a"); len(got) != 0 {
				t.Errorf("current provider counted as finishing: %v", got)
			}
			result, err := r.Pin(ctx, "deepseek", "b", "")
			if err != nil {
				t.Fatal(err)
			}
			if got := result.FinishingSessions; !reflect.DeepEqual(got, map[string]int64{"a": 1}) {
				t.Errorf("switch omitted idle tool loop: got %v, want map[a:1]", got)
			}
			if got := r.FinishingSessions("deepseek", "b"); !reflect.DeepEqual(got, map[string]int64{"a": 1}) {
				t.Errorf("idle tool loop count: got %v, want map[a:1]", got)
			}
			if got := r.FinishingSessions("other", "b"); len(got) != 0 {
				t.Errorf("another endpoint counted: %v", got)
			}

			restarted := hotNew(t, r.runtime, st)
			if len(restarted.Observations()) != 0 || len(restarted.FinishingSessions("deepseek", "b")) != 0 {
				t.Fatal("restart restored finishing display state")
			}
			binding, err := st.LoadTurnBinding(ctx, hash, "deepseek")
			if err != nil || binding.ProviderID != "a" {
				t.Fatalf("restart lost durable A binding: %+v %v", binding, err)
			}
			cont, _, err := restarted.Begin(ctx, "deepseek", hash, hotRequest(t, "assistant"), hotTime.Add(2*time.Minute))
			if err != nil {
				t.Fatal(err)
			}
			if cont.Route.ProviderID != "a" || cont.Decision != "turn_continuation" || cont.Current.ProviderID != "b" || cont.Current.Generation != 2 {
				t.Fatalf("restart continuation lost binding/current facts: %+v", cont)
			}
			restarted.End(cont, hotTime.Add(3*time.Minute), nil, false)
			if len(restarted.FinishingSessions("deepseek", "b")) != 0 {
				t.Fatal("restart continuation retained finishing state after nil End")
			}

			cont, _, err = r.Begin(ctx, "deepseek", hash, hotRequest(t, "assistant"), hotTime.Add(4*time.Minute))
			if err != nil {
				t.Fatal(err)
			}
			if cont.Route.ProviderID != "a" || cont.Decision != "turn_continuation" || cont.Current.ProviderID != "b" || cont.Current.Generation != 2 {
				t.Fatalf("tool continuation lost binding/current facts: %+v", cont)
			}
			if obs := r.Observations(); obs[0].Inflight != 1 || obs[0].FinishReason == nil || *obs[0].FinishReason != "tool_calls" {
				t.Fatalf("fixture does not satisfy both finishing conditions: %+v", obs)
			}
			if got := r.FinishingSessions("deepseek", "b"); !reflect.DeepEqual(got, map[string]int64{"a": 1}) {
				t.Errorf("both conditions must count one session: %v", got)
			}
			r.End(cont, hotTime.Add(5*time.Minute), tc.finish, false)
			if got := r.FinishingSessions("deepseek", "b"); len(got) != 0 {
				t.Errorf("latest %s finish did not clear idle tool loop: %v", tc.name, got)
			}
		})
	}
}

func TestHotSwitchSerialPerEndpointIndependentAcrossEndpoints(t *testing.T) {
	in := hotInput()
	in.Endpoints = append(in.Endpoints, configured.EndpointSpec{ID: "other", Default: "a", Upstreams: in.Endpoints[0].Upstreams})
	st, _ := hotStore(t)
	if err := st.PutEndpointSelection(context.Background(), store.EndpointSelection{EndpointID: "other", ProviderID: "b", Generation: 1, SelectedAtMS: hotTime.UnixMilli()}); err != nil {
		t.Fatal(err)
	}
	r := hotNew(t, hotRuntime(t, in), st)
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	defer unblock()
	r.resolve = func(ctx context.Context, ref credentials.Ref) (string, error) {
		if ref.Env == "HOT_B" {
			close(entered)
			select {
			case <-release:
			case <-ctx.Done():
				return "", ctx.Err()
			}
		}
		return "synthetic-key", nil
	}
	type switchReply struct {
		result SwitchResult
		err    error
	}
	first := hotAsync(t, ctx, func() switchReply { result, err := r.Pin(ctx, "deepseek", "b", ""); return switchReply{result, err} })
	hotWait(t, ctx, entered)
	second := hotAsync(t, ctx, func() switchReply { result, err := r.Pin(ctx, "deepseek", "a", ""); return switchReply{result, err} })
	other := hotAsync(t, ctx, func() switchReply { result, err := r.Pin(ctx, "other", "a", ""); return switchReply{result, err} })
	got := other() // independent endpoint must finish before blocked credential releases
	if got.err != nil || got.result.Generation != 2 || got.result.Previous != "b" || got.result.Current != "a" {
		t.Fatalf("cross-endpoint serialization: %+v", got)
	}
	unblock()
	a, b := first(), second()
	if a.err != nil || b.err != nil || a.result.Generation != 2 || b.result.Generation != 3 || b.result.Previous != "b" || b.result.Current != "a" {
		t.Fatalf("same-endpoint ordering: %+v %+v", a, b)
	}
	if saved, err := st.LoadEndpointSelection(ctx, "deepseek"); err != nil || saved.Generation != 3 || saved.ProviderID != "a" {
		t.Fatal("durable switch order lost")
	}
}

func TestHotSameHashDifferentEndpointsAndConcurrentNewTurns(t *testing.T) {
	in := hotInput()
	in.Endpoints = append(in.Endpoints, configured.EndpointSpec{ID: "other", Default: "a", Upstreams: in.Endpoints[0].Upstreams})
	st, _ := hotStore(t)
	r := hotNew(t, hotRuntime(t, in), st)
	hash := strings.Repeat("a", 64)
	q := hotRequest(t, "user")
	first, _, err := r.Begin(context.Background(), "deepseek", hash, q, hotTime)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Pin(context.Background(), "deepseek", "b", ""); err != nil {
		t.Fatal(err)
	}
	entered, release := make(chan struct{}), make(chan struct{})
	var blockOnce, releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	defer unblock()
	r.resolve = func(ctx context.Context, ref credentials.Ref) (string, error) {
		if ref.Env == "HOT_B" {
			blockOnce.Do(func() {
				close(entered)
				select {
				case <-release:
				case <-ctx.Done():
				}
			})
		}
		return "synthetic-key", ctx.Err()
	}
	begin := func(endpoint string) hotBeginResult {
		sel, key, err := r.Begin(ctx, endpoint, hash, q, hotTime.Add(time.Minute))
		return hotBeginResult{sel, key, err}
	}
	a := hotAsync(t, ctx, func() hotBeginResult { return begin("deepseek") })
	hotWait(t, ctx, entered)
	b := hotAsync(t, ctx, func() hotBeginResult { return begin("deepseek") })
	joinOther := hotAsync(t, ctx, func() hotBeginResult { return begin("other") })
	other := joinOther() // same hash on a different endpoint cannot wait on the blocked state
	if other.err != nil || other.selection.Decision != "new_session" || other.selection.Route.ProviderID != "a" {
		t.Fatal("hash keys/locks collided across endpoints")
	}
	unblock()
	ra, rb := a(), b()
	// Credential I/O may not hold the session lock, so either goroutine may
	// commit first. Both must still land on the pinned provider with exactly one
	// follow_selection and one same_provider decision.
	if ra.err != nil || rb.err != nil ||
		ra.selection.Route.ProviderID != "b" || rb.selection.Route.ProviderID != "b" ||
		!((ra.selection.Decision == "follow_selection" && rb.selection.Decision == "same_provider") ||
			(ra.selection.Decision == "same_provider" && rb.selection.Decision == "follow_selection")) {
		t.Fatalf("new turn race: a={decision:%s provider:%s err:%v} b={decision:%s provider:%s err:%v}", ra.selection.Decision, ra.selection.Route.ProviderID, ra.err, rb.selection.Decision, rb.selection.Route.ProviderID, rb.err)
	}
	for _, want := range []struct{ endpoint, provider string }{{"deepseek", "b"}, {"other", "a"}} {
		binding, err := st.LoadTurnBinding(ctx, hash, want.endpoint)
		if err != nil || binding.ProviderID != want.provider {
			t.Fatalf("endpoint binding missing: %+v %v", binding, err)
		}
	}
	r.End(first, hotTime, nil, false)
	r.End(ra.selection, hotTime, nil, false)
	r.End(rb.selection, hotTime, nil, false)
	r.End(other.selection, hotTime, nil, false)
	if obs := r.Observations(); len(obs) != 2 || obs[0].Inflight != 0 || obs[1].Inflight != 0 {
		t.Fatal("endpoint runtime keys collided")
	}
}

func TestHotRegistryCapacityAndDurableReload(t *testing.T) {
	r, _ := hotRouter(t)
	hash := strings.Repeat("a", 64)
	q := hotRequest(t, "user")
	first, _, err := r.Begin(context.Background(), "deepseek", hash, q, hotTime)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Pin(context.Background(), "deepseek", "b", ""); err != nil {
		t.Fatal(err)
	}
	// Fill the registry with genuine held references. No SQL needed to test the
	// lock registry itself; durable reload below still uses the real Store.
	held := make([]*turnState, 0, maxSessionStates-1)
	for i := 0; i < maxSessionStates-1; i++ {
		state, err := r.acquire(turnKey{SessionHMAC: fmt.Sprintf("%064x", i), EndpointID: "deepseek"}, hotTime)
		if err != nil {
			t.Fatal(err)
		}
		held = append(held, state)
	}
	_, _, err = r.Begin(context.Background(), "deepseek", strings.Repeat("c", 64), q, hotTime)
	hotCode(t, err, "session_capacity")
	// A waiter/reference prevents pruning even with zero inflight. A second
	// reference is the same acquire-before-state-lock protocol Begin uses.
	key := turnKey{SessionHMAC: fmt.Sprintf("%064x", 0), EndpointID: "deepseek"}
	waiter, err := r.acquire(key, hotTime)
	if err != nil || waiter != held[0] {
		t.Fatal("duplicate state for held key")
	}
	for _, state := range held {
		r.release(state)
	}
	newState, err := r.acquire(turnKey{SessionHMAC: strings.Repeat("c", 64), EndpointID: "deepseek"}, hotTime)
	if err != nil {
		t.Fatal(err)
	}
	r.release(newState)
	r.mapMu.Lock()
	if r.states[key] != waiter || r.states[turnKey{SessionHMAC: hash, EndpointID: "deepseek"}] == nil {
		t.Error("pruned waiter/inflight entry")
	}
	r.mapMu.Unlock()
	r.release(waiter)
	r.End(first, hotTime, nil, false)
	// Refill with idle entries to cause a safe capacity prune, including the
	// original session. The continued durable binding must still remain A.
	for i := 0; i < maxSessionStates; i++ {
		state, err := r.acquire(turnKey{SessionHMAC: fmt.Sprintf("%064x", i+20_000), EndpointID: "deepseek"}, hotTime)
		if err != nil {
			t.Fatal(err)
		}
		r.release(state)
	}
	r.mapMu.Lock()
	_, stillPresent := r.states[turnKey{SessionHMAC: hash, EndpointID: "deepseek"}]
	r.mapMu.Unlock()
	if stillPresent {
		t.Fatal("fixture did not reclaim original memory")
	}
	cont, _, err := r.Begin(context.Background(), "deepseek", hash, hotRequest(t, "assistant"), hotTime.Add(48*time.Hour))
	if err != nil || cont.Route.ProviderID != "a" || cont.Decision != "turn_continuation" {
		t.Fatal("memory eviction expired durable binding")
	}
	r.End(cont, hotTime, nil, false)
}

// openRouterPrecisionView compiles one immutable OpenRouter view with an ordered
// "or-a"/"or-b" account pair over two endpoints, so a test can prove per-account
// precision, same-account sharing across endpoints, and independent copies.
func openRouterPrecisionView(t *testing.T, revision string, quantizations []string) *configured.View {
	t.Helper()
	limit := configured.Limit{Context: 1_048_576, Output: 943_718}
	in := configured.GraphInput{DataAddr: "127.0.0.1:8787", ControlAddr: "127.0.0.1:8788", DefaultLimit: limit,
		Providers: []configured.ProviderSpec{{ID: "openrouter", TemplateID: "openrouter", Name: "OpenRouter", API: "openai-compatible", BaseURL: "https://openrouter.ai/api/v1", ReasoningField: "reasoning_content", Credential: credentials.Ref{Kind: credentials.KindEnv, Env: "OR_TEMPLATE"}, Models: map[string]configured.ModelSpec{"deepseek-v4.1-flash": {Limit: limit}}}},
		Endpoints: []configured.EndpointSpec{{ID: "e1", Model: "deepseek-v4.1-flash"}, {ID: "e2", Model: "deepseek-v4.1-flash"}}}
	accounts := []configured.AccountMetadata{
		{ID: "or-a", Provider: "openrouter", AuthType: credentials.AuthTypeEnv, Credential: credentials.Ref{Kind: credentials.KindEnv, Env: "OR_A"}, OpenRouterQuantizations: quantizations},
		{ID: "or-b", Provider: "openrouter", AuthType: credentials.AuthTypeEnv, Credential: credentials.Ref{Kind: credentials.KindEnv, Env: "OR_B"}},
	}
	view, err := configured.CompileView(in, accounts, revision)
	if err != nil {
		t.Fatal(err)
	}
	return view
}

// TestViewPrecisionDeepCopyAndActualRoute proves the account precision is shared
// by every endpoint of the same account, stays independent across accounts and
// copies, and is frozen with the actual route, the View revision and the final
// body at Begin; a later publication never rewrites an in-flight decision.
func TestViewPrecisionDeepCopyAndActualRoute(t *testing.T) {
	const model = "deepseek-v4.1-flash"
	revision := strings.Repeat("a", 64)
	view := openRouterPrecisionView(t, revision, []string{"fp8"})

	accounts := view.Accounts()
	if accounts[0].OpenRouterQuantizations[0] != "fp8" || accounts[1].OpenRouterQuantizations != nil {
		t.Fatalf("account metadata %+v", accounts)
	}
	accounts[0].OpenRouterQuantizations[0] = "int4"
	accounts[1].OpenRouterQuantizations = []string{"fp8"}
	if view.Accounts()[0].OpenRouterQuantizations[0] != "fp8" || view.Accounts()[1].OpenRouterQuantizations != nil {
		t.Fatal("caller slice rewrote the view metadata")
	}
	first, err := view.Graph().Route("e1", "or-a")
	if err != nil {
		t.Fatal(err)
	}
	second, err := view.Graph().Route("e2", "or-a")
	if err != nil {
		t.Fatal(err)
	}
	if first.ProviderID != "or-a" || first.TemplateID != "openrouter" || first.UpstreamModel != model ||
		!reflect.DeepEqual(first.OpenRouterQuantizations, []string{"fp8"}) || !reflect.DeepEqual(second.OpenRouterQuantizations, []string{"fp8"}) {
		t.Fatalf("actual route %+v %+v", first, second)
	}
	first.OpenRouterQuantizations[0] = "int8"
	if view.Graph().Providers()[0].OpenRouterQuantizations[0] != "fp8" {
		t.Fatal("route slice rewrote the view")
	}
	if other, _ := view.Graph().Route("e1", "or-b"); other.OpenRouterQuantizations != nil {
		t.Fatalf("default account precision is not nil: %v", other.OpenRouterQuantizations)
	}

	st, _ := hotStore(t)
	r := hotNew(t, NewRuntime(view), st)
	hash := strings.Repeat("a", 64)
	sel, key, err := r.Begin(context.Background(), "e1", hash, hotRaw(t, `{"model":"router","messages":[{"role":"user","content":"x"}]}`), hotTime)
	if err != nil || key != "synthetic-key" {
		t.Fatal(err)
	}
	if sel.ViewRevision != revision || sel.Route.TemplateID != "openrouter" || !reflect.DeepEqual(sel.Route.OpenRouterQuantizations, []string{"fp8"}) {
		t.Fatalf("frozen decision %+v", sel)
	}
	var frozen map[string]json.RawMessage
	if err := json.Unmarshal(sel.Body, &frozen); err != nil {
		t.Fatal(err)
	}
	if string(frozen["provider"]) != `{"quantizations":["fp8"]}` {
		t.Fatalf("frozen final body=%s", sel.Body)
	}

	// A publication with a new revision and a different precision must not touch
	// the in-flight decision, and the next request uses the new actual account.
	newRevision := strings.Repeat("b", 64)
	newView := openRouterPrecisionView(t, newRevision, []string{"fp16"})
	r.runtime.MutationMu.Lock()
	r.runtime.publishCandidate(newView)
	r.runtime.MutationMu.Unlock()
	if sel.ViewRevision != revision {
		t.Fatal("publication rewrote an in-flight revision")
	}
	if err := json.Unmarshal(sel.Body, &frozen); err != nil || string(frozen["provider"]) != `{"quantizations":["fp8"]}` {
		t.Fatalf("publication rewrote the in-flight body: %s", sel.Body)
	}
	next, _, err := r.Begin(context.Background(), "e2", strings.Repeat("c", 64), hotRaw(t, `{"model":"router","messages":[{"role":"user","content":"x"}]}`), hotTime)
	if err != nil {
		t.Fatal(err)
	}
	if next.ViewRevision != newRevision || !reflect.DeepEqual(next.Route.OpenRouterQuantizations, []string{"fp16"}) {
		t.Fatalf("new decision %+v", next)
	}
	var nextBody map[string]json.RawMessage
	if err := json.Unmarshal(next.Body, &nextBody); err != nil || string(nextBody["provider"]) != `{"quantizations":["fp16"]}` {
		t.Fatalf("next final body=%s", next.Body)
	}
	r.End(sel, hotTime, nil, false)
	r.End(next, hotTime, nil, false)

	if route, err := hotView(t, hotInput()).Graph().Route("deepseek", "a"); err != nil || route.OpenRouterQuantizations != nil || route.TemplateID != "a" {
		t.Fatalf("non-openrouter precision %+v %v", route, err)
	}
}

// switchProviderInput builds a hot graph input whose credential for "b" is
// overridden, or from which "b" is removed, so a test can publish a view that
// replaced or deleted the provider a concurrent Switch is targeting.
func switchProviderInput(credentialB credentials.Ref, includeB bool) configured.GraphInput {
	in := hotInput()
	if !includeB {
		in.Providers = in.Providers[:1]
		return in
	}
	in.Providers[1].Credential = credentialB
	return in
}

type hotSwitchResult struct {
	result SwitchResult
	err    error
}

// TestSwitchRevalidatesAgainstPublication is the deterministic barrier for the
// Switch/publication counterexample: a Switch preflight validates against the
// observed view and pauses in credential resolution (outside the global
// mutation lock). A publication then removes or replaces the target. The
// authoritative commit must revalidate against the current view, so a removed
// provider is never persisted and a replaced credential is re-resolved.
func TestSwitchRevalidatesAgainstPublication(t *testing.T) {
	const revisionOld = "1111111111111111111111111111111111111111111111111111111111111111"
	const revisionNew = "2222222222222222222222222222222222222222222222222222222222222222"
	hash := strings.Repeat("e", 64)

	t.Run("removed provider is not persisted", func(t *testing.T) {
		st, _ := hotStore(t)
		r := hotNew(t, NewRuntime(hotViewRevision(t, hotInput(), revisionOld)), st)
		entered, release := make(chan struct{}), make(chan struct{})
		var once sync.Once
		unblock := func() { once.Do(func() { close(release) }) }
		defer unblock()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		t.Cleanup(cancel)
		r.resolve = func(ctx context.Context, ref credentials.Ref) (string, error) {
			if ref.Env == "HOT_B" {
				close(entered)
				select {
				case <-release:
				case <-ctx.Done():
					return "", ctx.Err()
				}
			}
			return "synthetic-key", nil
		}
		joined := hotAsync(t, ctx, func() hotSwitchResult {
			result, err := r.Pin(ctx, "deepseek", "b", "")
			return hotSwitchResult{result: result, err: err}
		})
		hotWait(t, ctx, entered)
		// Publication removes "b" but keeps "a".
		r.runtime.MutationMu.Lock()
		r.runtime.publishCandidate(hotViewRevision(t, switchProviderInput(credentials.Ref{}, false), revisionNew))
		r.runtime.MutationMu.Unlock()
		unblock()
		got := joined()
		if got.err == nil {
			t.Fatalf("stale preflight persisted a removed provider: %+v", got.result)
		}
		hotCode(t, got.err, "provider_not_in_endpoint")
		current, ok := r.CurrentSelection("deepseek")
		if !ok || current.ProviderID != "a" || current.Generation != 1 {
			t.Fatalf("selection changed after a rejected stale switch: %+v", current)
		}
		saved, err := st.LoadEndpointSelection(ctx, "deepseek")
		if err != nil || saved.ProviderID != "a" {
			t.Fatalf("durable selection changed: %+v %v", saved, err)
		}
		sel, key, err := r.Begin(ctx, "deepseek", hash, hotRequest(t, "user"), hotTime)
		if err != nil || key != "synthetic-key" || sel.Route.ProviderID != "a" || sel.ViewRevision != revisionNew {
			t.Fatalf("next decision is inconsistent with the current view: %+v %v", sel, err)
		}
		r.End(sel, hotTime, nil, false)
	})

	t.Run("replaced credential is re-resolved", func(t *testing.T) {
		st, _ := hotStore(t)
		r := hotNew(t, NewRuntime(hotViewRevision(t, hotInput(), revisionOld)), st)
		entered, release := make(chan struct{}), make(chan struct{})
		var once sync.Once
		unblock := func() { once.Do(func() { close(release) }) }
		defer unblock()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		t.Cleanup(cancel)
		var mu sync.Mutex
		var refs []string
		r.resolve = func(ctx context.Context, ref credentials.Ref) (string, error) {
			mu.Lock()
			refs = append(refs, ref.Env)
			mu.Unlock()
			if ref.Env == "HOT_B" {
				close(entered)
				select {
				case <-release:
				case <-ctx.Done():
					return "", ctx.Err()
				}
			}
			return "synthetic-key", nil
		}
		joined := hotAsync(t, ctx, func() hotSwitchResult {
			result, err := r.Pin(ctx, "deepseek", "b", "")
			return hotSwitchResult{result: result, err: err}
		})
		hotWait(t, ctx, entered)
		// Publication keeps "b" but with a different credential reference.
		r.runtime.MutationMu.Lock()
		r.runtime.publishCandidate(hotViewRevision(t, switchProviderInput(credentials.Ref{Kind: credentials.KindEnv, Env: "HOT_B2"}, true), revisionNew))
		r.runtime.MutationMu.Unlock()
		unblock()
		got := joined()
		if got.err != nil || got.result.Current != "b" || got.result.Generation != 2 {
			t.Fatalf("revalidated switch failed: %+v %v", got.result, got.err)
		}
		mu.Lock()
		resolved := append([]string(nil), refs...)
		mu.Unlock()
		if !reflect.DeepEqual(resolved, []string{"HOT_B", "HOT_B2"}) {
			t.Fatalf("credential ref was not re-resolved against the current view: %v", resolved)
		}
		if current, ok := r.CurrentSelection("deepseek"); !ok || current.ProviderID != "b" || current.Generation != 2 {
			t.Fatalf("selection not published: %+v", current)
		}
	})
}
