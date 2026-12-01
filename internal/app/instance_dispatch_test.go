package app

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"sluice/internal/capacity"
	"sluice/internal/catalog"
	"sluice/internal/config"
	"sluice/internal/configured"
	"sluice/internal/credentials"
	"sluice/internal/gateway"
	"sluice/internal/routepolicy"
	"sluice/internal/session"
	"sluice/internal/store"
	"sluice/internal/upstream"
)

func instanceDispatchFixture(t testing.TB, rt http.RoundTripper, options ...func(*seams)) (*Dispatcher, *store.Store) {
	return instanceDispatchFixtureAttempts(t, 2, rt, options...)
}

func instanceDispatchFixtureAttempts(t testing.TB, attempts int, rt http.RoundTripper, options ...func(*seams)) (*Dispatcher, *store.Store) {
	t.Helper()
	return instanceDispatchFixtureDocument(t, attempts, nil, rt, options...)
}

// instanceDispatchFixtureDocument lets a test change the exact instance
// document before it is written. mutate runs after the shared fixture's route
// shape is in place, so a caller can change only the target facts it owns.
func instanceDispatchFixtureDocument(t testing.TB, attempts int, mutate func(*credentials.RouterDocument), rt http.RoundTripper, options ...func(*seams)) (*Dispatcher, *store.Store) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	path := filepath.Join(home, "router.json")
	doc, err := credentials.ParseRouter([]byte(c1Document))
	if err != nil {
		t.Fatal(err)
	}
	doc.Version = credentials.RouterVersionInstances
	large := credentials.RouterInstanceSpec{ContextLimit: 4000, OutputLimit: 500}
	small := credentials.RouterInstanceSpec{ContextLimit: 8000, OutputLimit: 1000, Tools: true}
	doc.Providers[0].Models = []credentials.RouterProviderModel{
		{Model: "large", Upstream: "vendor/large", Spec: &large},
		{Model: "small", Upstream: "vendor/small", Spec: &small},
	}
	doc.Links[0].Models = []string{"large", "small"}
	doc.Links[0].Model = "large"
	doc.Links[0].SpecMode = routepolicy.SpecModeMin
	doc.Links[0].Route = []routepolicy.Card{{Provider: "fake", Model: "large"}, {Provider: "fake", Model: "small"}}
	doc.Links[0].Attempts = attempts
	if mutate != nil {
		mutate(&doc)
	}
	if _, err := credentials.WriteRouter(path, doc); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.ParseLoaded([]byte(c1Server))
	if err != nil {
		t.Fatal(err)
	}
	cfg.OpenCodeAuthFile = filepath.Join(home, "fake-auth.json")
	view, err := routerView(cfg, home, catalog.Builtins())
	if err != nil {
		t.Fatal(err)
	}
	runtime := session.NewRuntime(view)
	st, err := openFixtureStore(t, filepath.Join(home, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	q := store.NewCompletionQueue(st)
	t.Cleanup(func() { _ = q.Shutdown(context.Background()); _ = st.Close() })
	var sequence atomic.Int64
	hooks := seams{
		roundTrip:    rt,
		newRequestID: func() (string, error) { return fmt.Sprintf("%032x", sequence.Add(1)), nil },
	}
	for _, option := range options {
		option(&hooks)
	}
	d, err := newRoutingDispatcher(cfg, st, q, bytes.Repeat([]byte("x"), 32), runtime, hooks)
	if err != nil {
		t.Fatal(err)
	}
	d.syncHealthConfig()
	return d, st
}

func dispatchedModel(t *testing.T, r *http.Request) string {
	t.Helper()
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		t.Fatal(err)
	}
	var body struct {
		Model string `json:"model"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("decode dispatched body: %v", err)
	}
	return body.Model
}

func instanceOK(model string) *http.Response {
	body := strings.Replace(hotOK, `"choices"`, `"model":"`+model+`","choices"`, 1)
	return hotResponse(200, body)
}

// TestInstanceSameProviderSwitchBindsRealModel covers A rejecting and B (same
// provider, different real model) succeeding: attempts, final response
// comparison, session binding and runtime result all use B.
func TestInstanceSameProviderSwitchBindsRealModel(t *testing.T) {
	var calls atomic.Int64
	d, st := instanceDispatchFixture(t, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls.Add(1)
		switch model := dispatchedModel(t, r); model {
		case "vendor/large":
			return hotResponse(http.StatusServiceUnavailable, `{}`), nil
		case "vendor/small":
			return instanceOK(model), nil
		default:
			t.Fatalf("unexpected dispatched model %q", model)
			return nil, nil
		}
	}))
	w, err := failoverDispatch(d, context.Background(), false)
	if err != nil || w.Code != http.StatusOK || calls.Load() != 2 {
		t.Fatalf("dispatch: status=%d calls=%d err=%v body=%s", w.Code, calls.Load(), err, w.Body.String())
	}
	waitCompletionIdle(t, d.queue)
	r, err := st.LoadTurnRequest(context.Background(), fmt.Sprintf("%032x", 1))
	if err != nil {
		t.Fatal(err)
	}
	if r.AttemptCount != 2 || r.EffectiveProvider == nil || *r.EffectiveProvider != "fake" || r.EffectiveUpstream == nil || *r.EffectiveUpstream != "vendor/small" {
		t.Fatalf("terminal target = %+v", r)
	}
	if r.ProviderID != "fake" || r.UpstreamModel != "vendor/large" {
		t.Fatalf("parent request fields were rewritten: %+v", r)
	}
	attempts, err := st.ReadAttempts(context.Background(), r.RequestID)
	if err != nil || len(attempts) != 2 || attempts[0].Model != "large" || attempts[1].Model != "small" || attempts[1].UpstreamModel != "vendor/small" {
		t.Fatalf("attempts = %+v err=%v", attempts, err)
	}
	binding, err := st.LoadTurnBinding(context.Background(), r.SessionHash, r.EndpointID)
	if err != nil || binding.ProviderID != "fake" || binding.ModelID != "small" {
		t.Fatalf("binding = %+v err=%v", binding, err)
	}
	var observation session.RuntimeObservation
	found := false
	for _, o := range d.router.Observations() {
		if o.EndpointID == r.EndpointID && o.SessionHMAC == r.SessionHash {
			observation, found = o, true
		}
	}
	if !found || observation.ResultModel != "small" || observation.ProviderID != "fake" {
		t.Fatalf("runtime result = %+v found=%v", observation, found)
	}
}

// TestInstanceCapabilitySkipsToSecondModelOnFirstSend covers a same-provider
// model switch where the first real send is already the second member.
func TestInstanceCapabilitySkipsToSecondModelOnFirstSend(t *testing.T) {
	var calls atomic.Int64
	d, st := instanceDispatchFixture(t, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls.Add(1)
		model := dispatchedModel(t, r)
		if model != "vendor/small" {
			t.Fatalf("capability filter dispatched %q", model)
		}
		return instanceOK(model), nil
	}))
	w := httptest.NewRecorder()
	err := d.DispatchRequest(context.Background(), w, configured.RequestContext{Resource: "chat"},
		http.Header{"X-Session-Id": {"instance-capability-session"}},
		json.RawMessage(`{"model":"build","messages":[{"role":"user","content":"USE_TOOLS"}],"tools":[{"type":"function","function":{"name":"look","parameters":{"type":"object"}}}]}`))
	if err != nil || w.Code != http.StatusOK || calls.Load() != 1 {
		t.Fatalf("dispatch: status=%d calls=%d err=%v body=%s", w.Code, calls.Load(), err, w.Body.String())
	}
	waitCompletionIdle(t, d.queue)
	r, err := st.LoadTurnRequest(context.Background(), fmt.Sprintf("%032x", 1))
	if err != nil {
		t.Fatal(err)
	}
	if r.AttemptCount != 1 || r.EffectiveUpstream == nil || *r.EffectiveUpstream != "vendor/small" || r.UpstreamModel != "vendor/small" {
		t.Fatalf("first-send terminal = %+v", r)
	}
	attempts, _ := st.ReadAttempts(context.Background(), r.RequestID)
	if len(attempts) != 1 || attempts[0].Model != "small" || attempts[0].UpstreamModel != "vendor/small" {
		t.Fatalf("attempts = %+v", attempts)
	}
	binding, err := st.LoadTurnBinding(context.Background(), r.SessionHash, r.EndpointID)
	if err != nil || binding.ModelID != "small" {
		t.Fatalf("binding = %+v err=%v", binding, err)
	}
}

// A final body whose decoded content outgrows the candidate's context
// estimate is still sent: the estimate is advisory, so only the upstream's
// real refusal may reject it.
func TestInstanceFinalContextGrowthStillSends(t *testing.T) {
	var calls atomic.Int64
	d, st := instanceDispatchFixture(t, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls.Add(1)
		model := dispatchedModel(t, r)
		if model != "vendor/large" {
			t.Fatalf("final context growth moved the candidate: %q", model)
		}
		return instanceOK(model), nil
	}), func(s *seams) {
		s.prepare = func(route configured.Route, assembled json.RawMessage, stream bool, credential, session string) (upstream.PreparedRequest, error) {
			prepared, err := upstream.PrepareNativeRequest(route, assembled, stream, credential, session)
			if err != nil {
				return prepared, err
			}
			// Privacy masking can grow decoded content after admission.
			prepared.Body = bytes.Replace(prepared.Body, []byte("FAILOVER_PRIVATE_PROMPT"), []byte("FAILOVER_PRIVATE_PROMPT"+strings.Repeat("中", 5000)), 1)
			return prepared, nil
		}
	})
	w, err := failoverDispatch(d, context.Background(), false)
	if err != nil || w.Code != http.StatusOK || calls.Load() != 1 {
		t.Fatalf("final context growth: status=%d calls=%d err=%v body=%s", w.Code, calls.Load(), err, w.Body.String())
	}
	waitCompletionIdle(t, d.queue)
	r, loadErr := st.LoadTurnRequest(context.Background(), fmt.Sprintf("%032x", 1))
	if loadErr != nil || r.Status != "completed" || r.AttemptCount != 1 {
		t.Fatalf("terminal = %+v err=%v", r, loadErr)
	}
	attempts, loadErr := st.ReadAttempts(context.Background(), r.RequestID)
	if loadErr != nil || len(attempts) != 1 || attempts[0].Model != "large" {
		t.Fatalf("attempts = %+v err=%v", attempts, loadErr)
	}
}

// Admission passes over a member whose decoded content is clearly too large
// for its declared window and keeps the plausible alternative as the first
// real send without writing an attempt row for the skipped member.
func TestInstanceEstimatedSmallMemberSkipsWithoutAttempt(t *testing.T) {
	for _, limit := range []int{1, 2} {
		t.Run(fmt.Sprint(limit), func(t *testing.T) {
			var calls atomic.Int64
			var prepared []string
			d, st := instanceDispatchFixtureAttempts(t, limit, roundTripFunc(func(r *http.Request) (*http.Response, error) {
				calls.Add(1)
				var body struct {
					Model  string `json:"model"`
					Budget int    `json:"max_tokens"`
				}
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Fatal(err)
				}
				if body.Model != "vendor/small" || body.Budget != 500 {
					t.Fatalf("sent %+v", body)
				}
				return instanceOK(body.Model), nil
			}), func(s *seams) {
				s.prepare = func(route configured.Route, body json.RawMessage, stream bool, key, hash string) (upstream.PreparedRequest, error) {
					prepared = append(prepared, route.ModelID)
					return upstream.PrepareNativeRequest(route, body, stream, key, hash)
				}
			})
			// Five thousand CJK characters need about 3750 tokens, over
			// large's 4000 window with the frozen 500-token output, but under
			// small's 8000 window.
			raw := json.RawMessage(`{"model":"build","messages":[{"role":"user","content":"` + strings.Repeat("中", 5000) + `"}]}`)
			w := httptest.NewRecorder()
			err := d.DispatchRequest(context.Background(), w, configured.RequestContext{Resource: "chat"}, http.Header{"X-Session-Id": {"instance-estimated-small"}}, raw)
			if err != nil || w.Code != http.StatusOK || calls.Load() != 1 {
				t.Fatalf("status=%d sends=%d err=%v body=%s", w.Code, calls.Load(), err, w.Body.String())
			}
			if len(prepared) != 1 || prepared[0] != "small" {
				t.Fatalf("final preparations = %v", prepared)
			}
			waitCompletionIdle(t, d.queue)
			rows, err := st.ReadAttempts(context.Background(), fmt.Sprintf("%032x", 1))
			if err != nil || len(rows) != 1 || rows[0].Number != 1 || rows[0].Model != "small" {
				t.Fatalf("rows=%+v err=%v", rows, err)
			}
			r, err := st.LoadTurnRequest(context.Background(), fmt.Sprintf("%032x", 1))
			if err != nil {
				t.Fatal(err)
			}
			binding, err := st.LoadTurnBinding(context.Background(), r.SessionHash, r.EndpointID)
			if err != nil || binding.ModelID != "small" {
				t.Fatalf("binding=%+v err=%v", binding, err)
			}
		})
	}
}

// An output budget the client froze above every member's declared output is
// a hard mismatch: it is refused as a client error before any send or attempt
// row. A budget only the wider member can carry selects that member directly.
func TestInstanceOutputBudgetSelectsOnlyFittingMember(t *testing.T) {
	t.Run("over every member is refused before send", func(t *testing.T) {
		var calls atomic.Int64
		d, st := instanceDispatchFixture(t, roundTripFunc(func(*http.Request) (*http.Response, error) {
			calls.Add(1)
			return instanceOK("vendor/large"), nil
		}))
		raw := json.RawMessage(`{"model":"build","messages":[{"role":"user","content":"x"}],"max_tokens":5000}`)
		w := httptest.NewRecorder()
		err := d.DispatchRequest(context.Background(), w, configured.RequestContext{Resource: "chat"}, http.Header{"X-Session-Id": {"instance-output-over"}}, raw)
		if err == nil || w.Code != http.StatusBadRequest {
			t.Fatalf("status=%d err=%v body=%s", w.Code, err, w.Body.String())
		}
		var envelope struct {
			Error struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if json.Unmarshal(w.Body.Bytes(), &envelope) != nil || envelope.Error.Code != gateway.CodeInvalidRequest || !strings.Contains(envelope.Error.Message, "output limit") {
			t.Fatalf("output-only refusal code=%q body=%s", envelope.Error.Code, w.Body.String())
		}
		if calls.Load() != 0 {
			t.Fatalf("output-only refusal sent %d times", calls.Load())
		}
		waitCompletionIdle(t, d.queue)
		rows, loadErr := st.ReadAttempts(context.Background(), fmt.Sprintf("%032x", 1))
		if loadErr != nil || len(rows) != 0 {
			t.Fatalf("attempts=%+v err=%v", rows, loadErr)
		}
	})
	t.Run("fits only the wider member", func(t *testing.T) {
		var calls atomic.Int64
		d, st := instanceDispatchFixture(t, roundTripFunc(func(r *http.Request) (*http.Response, error) {
			calls.Add(1)
			var body struct {
				Model  string `json:"model"`
				Budget int    `json:"max_tokens"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Fatal(err)
			}
			if body.Model != "vendor/small" || body.Budget != 600 {
				t.Fatalf("sent %+v", body)
			}
			return instanceOK(body.Model), nil
		}))
		raw := json.RawMessage(`{"model":"build","messages":[{"role":"user","content":"x"}],"max_tokens":600}`)
		w := httptest.NewRecorder()
		err := d.DispatchRequest(context.Background(), w, configured.RequestContext{Resource: "chat"}, http.Header{"X-Session-Id": {"instance-output-small"}}, raw)
		if err != nil || w.Code != http.StatusOK || calls.Load() != 1 {
			t.Fatalf("status=%d sends=%d err=%v body=%s", w.Code, calls.Load(), err, w.Body.String())
		}
		waitCompletionIdle(t, d.queue)
		rows, loadErr := st.ReadAttempts(context.Background(), fmt.Sprintf("%032x", 1))
		if loadErr != nil || len(rows) != 1 || rows[0].Model != "small" {
			t.Fatalf("attempts=%+v err=%v", rows, loadErr)
		}
	})
}

func TestInstanceFinalOutputBudgetChangeIsInvalidRequest(t *testing.T) {
	var sends, preparedCount int
	d, st := instanceDispatchFixture(t, roundTripFunc(func(*http.Request) (*http.Response, error) {
		sends++
		return instanceOK("vendor/large"), nil
	}), func(s *seams) {
		s.prepare = func(route configured.Route, body json.RawMessage, stream bool, key, hash string) (upstream.PreparedRequest, error) {
			preparedCount++
			p, err := upstream.PrepareNativeRequest(route, body, stream, key, hash)
			p.Body = bytes.Replace(p.Body, []byte(`"max_tokens":500`), []byte(`"max_tokens":5000`), 1)
			return p, err
		}
	})
	w, err := failoverDispatch(d, context.Background(), false)
	if err == nil || w.Code != http.StatusBadRequest || sends != 0 || preparedCount != 1 {
		t.Fatalf("status=%d sends=%d prepared=%d err=%v body=%s", w.Code, sends, preparedCount, err, w.Body.String())
	}
	var envelope struct {
		Error struct{ Code, Message string }
	}
	if json.Unmarshal(w.Body.Bytes(), &envelope) != nil || envelope.Error.Code != gateway.CodeInvalidRequest || !strings.Contains(envelope.Error.Message, "output token limit") {
		t.Fatalf("final output refusal body=%s", w.Body.String())
	}
	waitCompletionIdle(t, d.queue)
	if rows, err := st.ReadAttempts(context.Background(), fmt.Sprintf("%032x", 1)); err != nil || len(rows) != 0 {
		t.Fatalf("attempts=%+v err=%v", rows, err)
	}
}

func TestInstanceInvalidFinalBodyDoesNotFallback(t *testing.T) {
	var calls, preparedCount atomic.Int64
	d, st := instanceDispatchFixture(t, roundTripFunc(func(*http.Request) (*http.Response, error) {
		calls.Add(1)
		return hotResponse(200, hotOK), nil
	}), func(s *seams) {
		s.prepare = func(route configured.Route, body json.RawMessage, stream bool, key, hash string) (upstream.PreparedRequest, error) {
			preparedCount.Add(1)
			p, err := upstream.PrepareNativeRequest(route, body, stream, key, hash)
			// Both oversized and malformed: format/safety takes priority over fit.
			p.Body = []byte(strings.Repeat("x", 9000))
			return p, err
		}
	})
	w, err := failoverDispatch(d, context.Background(), false)
	if err == nil || w.Code != 500 || calls.Load() != 0 || preparedCount.Load() != 1 {
		t.Fatalf("status=%d sends=%d prepared=%d err=%v", w.Code, calls.Load(), preparedCount.Load(), err)
	}
	waitCompletionIdle(t, d.queue)
	rows, err := st.ReadAttempts(context.Background(), fmt.Sprintf("%032x", 1))
	if err != nil || len(rows) != 0 {
		t.Fatalf("preflight persisted attempts=%+v err=%v", rows, err)
	}
}

// TestInstanceSameProviderModelSwitchKeepsCommittedBarrier covers a same
// provider switch where the first member is rejected upstream and the second
// member is the successful attempt. That successful model is a changed target:
// a timed-out writer must keep the session barrier and retry the real binding
// instead of treating the reply as a same-target completion.
func TestInstanceSameProviderModelSwitchKeepsCommittedBarrier(t *testing.T) {
	var db *sql.DB
	calls := 0
	d, st := instanceDispatchFixture(t, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		model := dispatchedModel(t, r)
		if model == "vendor/large" {
			return hotResponse(http.StatusServiceUnavailable, `{}`), nil
		}
		if model != "vendor/small" {
			t.Fatalf("dispatched unexpected model %q", model)
		}
		if _, err := db.Exec(`BEGIN IMMEDIATE`); err != nil {
			return nil, err
		}
		return instanceOK(model), nil
	}))
	var err error
	db, err = sql.Open("sqlite", filepath.Join(os.Getenv("HOME"), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	defer db.Close()
	defer db.Exec(`ROLLBACK`)
	w, err := failoverDispatch(d, context.Background(), false)
	if err != nil || w.Code != http.StatusOK || calls != 2 || !json.Valid(w.Body.Bytes()) {
		t.Fatalf("complete reply: status=%d sends=%d err=%v", w.Code, calls, err)
	}
	// Degradation proves the real bounded SQLite write has failed.
	waitCommittedWork(t, d, d.queue.TelemetryDegraded)
	hash, continuation := committedContinuation(t, d)
	if _, _, err := d.router.Begin(context.Background(), "build", hash, continuation, d.now()); err == nil || !strings.Contains(err.Error(), session.CodeFinalizePending) {
		t.Fatalf("first-send model switch lost its continuation barrier: %v", err)
	}
	if _, err := db.Exec(`ROLLBACK`); err != nil {
		t.Fatal(err)
	}
	waitCommittedWork(t, d, func() bool { return d.queue.Activity().Pending == 0 })
	binding, err := st.LoadTurnBinding(context.Background(), hash, "build")
	if err != nil || binding.ProviderID != "fake" || binding.ModelID != "small" {
		t.Fatalf("successful second model binding was not retried: %+v err=%v", binding, err)
	}
	next, _, err := d.router.Begin(context.Background(), "build", hash, continuation, d.now())
	if err != nil || next.Route.ProviderID != "fake" {
		t.Fatalf("settled continuation stayed blocked: %+v err=%v", next, err)
	}
	d.router.End(next, d.now(), nil, false)
	if calls != 2 {
		t.Fatal("metadata retry replayed the network")
	}
}

// TestCapacityGuardKeysTicketsByInstance proves a ticket granted for one model
// of a provider cannot be consumed by a different model of the same provider.
func TestCapacityGuardKeysTicketsByInstance(t *testing.T) {
	d := &Dispatcher{}
	small := configured.Upstream{Provider: "fake", Model: "small"}
	granted := map[configured.Upstream]*capacity.Ticket{small: nil}
	var out *capacity.Ticket
	guard := d.capacityGuard(&session.RequestSelection{}, granted, &out, nil, capacity.ShrinkWatch{})
	if err := guard(configured.Route{ProviderID: "fake", ModelID: "large"}, "", 0); err != nil {
		t.Fatal(err)
	}
	if _, ok := granted[small]; !ok {
		t.Fatal("large consumed the small model's granted ticket")
	}
	if err := guard(configured.Route{ProviderID: "fake", ModelID: "small"}, "", 0); err != nil {
		t.Fatal(err)
	}
	if _, ok := granted[small]; ok {
		t.Fatal("small ticket was not consumed")
	}
}

// instanceAllocationDocument turns the shared instance fixture into one
// instance allocation group whose declaration order is large then small.
func instanceAllocationDocument(mode string, mutate func(*credentials.RouterDocument)) func(*credentials.RouterDocument) {
	return func(doc *credentials.RouterDocument) {
		doc.Groups = []routepolicy.Group{{
			ID: "alloc", Name: "Instances", Kind: routepolicy.KindAllocation, Mode: mode, SpecMode: routepolicy.SpecModeMin,
			Members: []routepolicy.Card{{Provider: "fake", Model: "large"}, {Provider: "fake", Model: "small"}},
		}}
		doc.Links[0].Route = []routepolicy.Card{{Group: "alloc"}}
		if mutate != nil {
			mutate(doc)
		}
	}
}

// TestInstanceAllocationIncapableMemberNeverAttempted proves the allocation
// order is built only after the actual tools audit. The incapable first member
// must not acquire capacity, a durable attempt or a send.
func TestInstanceAllocationIncapableMemberNeverAttempted(t *testing.T) {
	var calls atomic.Int64
	d, st := instanceDispatchFixtureDocument(t, 2, instanceAllocationDocument(routepolicy.ModeSequential, func(doc *credentials.RouterDocument) {
		doc.Providers[0].Models[0].Spec.Tools = false
	}), roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls.Add(1)
		model := dispatchedModel(t, r)
		if model != "vendor/small" {
			t.Fatalf("incapable allocation member sent %q", model)
		}
		return instanceOK(model), nil
	}))
	w := httptest.NewRecorder()
	err := d.DispatchRequest(context.Background(), w, configured.RequestContext{Resource: "chat"},
		http.Header{"X-Session-Id": {"instance-allocation-tools"}},
		json.RawMessage(`{"model":"build","messages":[{"role":"user","content":"USE_TOOLS"}],"tools":[{"type":"function","function":{"name":"look","parameters":{"type":"object"}}}]}`))
	if err != nil || w.Code != http.StatusOK || calls.Load() != 1 {
		t.Fatalf("dispatch: status=%d calls=%d err=%v body=%s", w.Code, calls.Load(), err, w.Body.String())
	}
	waitCompletionIdle(t, d.queue)
	row, err := st.LoadTurnRequest(context.Background(), fmt.Sprintf("%032x", 1))
	if err != nil || row.AttemptCount != 1 || row.EffectiveUpstream == nil || *row.EffectiveUpstream != "vendor/small" {
		t.Fatalf("terminal = %+v err=%v", row, err)
	}
	attempts, err := st.ReadAttempts(context.Background(), row.RequestID)
	if err != nil || len(attempts) != 1 || attempts[0].Model != "small" || attempts[0].UpstreamModel != "vendor/small" {
		t.Fatalf("attempts = %+v err=%v", attempts, err)
	}
}

// TestInstanceAllocationBalancedUsesOccupiedProviderModelKey proves balanced
// selection observes the existing provider/model capacity key. A full large
// model scope moves small to the front instead of waiting on the occupied one.
func TestInstanceAllocationBalancedUsesOccupiedProviderModelKey(t *testing.T) {
	var calls atomic.Int64
	d, _ := instanceDispatchFixtureDocument(t, 2, instanceAllocationDocument(routepolicy.ModeBalanced, func(doc *credentials.RouterDocument) {
		doc.Providers[0].Models[0].Limits = &credentials.RouterLimits{Concurrency: routerLimitIntPtr(1)}
	}), roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls.Add(1)
		model := dispatchedModel(t, r)
		if model != "vendor/small" {
			t.Fatalf("balanced allocation dispatched occupied model %q", model)
		}
		return instanceOK(model), nil
	}))
	occupied, err := d.runtime.Capacity().TryAcquire(capacity.Holder{Session: "already-occupied", Route: "other"},
		capacity.Want{Provider: "fake", Model: "large"})
	if err != nil {
		t.Fatalf("occupy large: %v", err)
	}
	defer occupied.Finish(capacity.Finish{})
	w, err := failoverDispatchSession(d, context.Background(), false, "instance-allocation-balanced")
	if err != nil || w.Code != http.StatusOK || calls.Load() != 1 {
		t.Fatalf("dispatch: status=%d calls=%d err=%v body=%s", w.Code, calls.Load(), err, w.Body.String())
	}
}

// TestInstanceAllocation429FallsBackUnderSharedAttempts proves an allocation
// member uses the ordinary instance fallback and route attempts budget.
func TestInstanceAllocation429FallsBackUnderSharedAttempts(t *testing.T) {
	var calls atomic.Int64
	d, st := instanceDispatchFixtureDocument(t, 2, instanceAllocationDocument(routepolicy.ModeSequential, nil), roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls.Add(1)
		model := dispatchedModel(t, r)
		if model == "vendor/large" {
			return hotResponse(http.StatusTooManyRequests, `{}`), nil
		}
		if model != "vendor/small" {
			t.Fatalf("unexpected allocation target %q", model)
		}
		return instanceOK(model), nil
	}))
	w, err := failoverDispatchSession(d, context.Background(), false, "instance-allocation-429")
	if err != nil || w.Code != http.StatusOK || calls.Load() != 2 {
		t.Fatalf("dispatch: status=%d calls=%d err=%v body=%s", w.Code, calls.Load(), err, w.Body.String())
	}
	waitCompletionIdle(t, d.queue)
	row, err := st.LoadTurnRequest(context.Background(), fmt.Sprintf("%032x", 1))
	if err != nil || row.AttemptCount != 2 || row.EffectiveUpstream == nil || *row.EffectiveUpstream != "vendor/small" {
		t.Fatalf("terminal = %+v err=%v", row, err)
	}
	attempts, err := st.ReadAttempts(context.Background(), row.RequestID)
	if err != nil || len(attempts) != 2 || attempts[0].Model != "large" || attempts[1].Model != "small" {
		t.Fatalf("attempts = %+v err=%v", attempts, err)
	}
}

// TestInstanceAllocationBalancedWinnerAvoidsHerd proves integrated dispatch
// selection uses real capacity occupancy even when A still has a free slot:
// after the first request wins A, balanced selection sends the next eligible
// request to B instead of herding both onto A. Admission itself keeps the
// declared A-then-B order until this explicit selection.
func TestInstanceAllocationBalancedWinnerAvoidsHerd(t *testing.T) {
	var host string
	d, _ := instanceDispatchFixtureDocument(t, 2, func(doc *credentials.RouterDocument) {
		large := doc.Providers[0].Models[0].Spec
		doc.Providers[0].Limits = &credentials.RouterLimits{Concurrency: routerLimitIntPtr(2)}
		second := doc.Providers[0]
		second.ID, second.Name = "b", "B"
		second.BaseURL = "https://b.example.invalid/v1"
		second.Auth = credentials.RouterAuth{Type: "api", Key: "KEY_b"}
		second.Models = []credentials.RouterProviderModel{{Model: "large", Upstream: "vendor/large", Spec: large}}
		second.Limits = &credentials.RouterLimits{Concurrency: routerLimitIntPtr(2)}
		doc.Providers = append(doc.Providers, second)
		doc.Groups = []routepolicy.Group{{
			ID: "alloc", Kind: routepolicy.KindAllocation, Mode: routepolicy.ModeBalanced, SpecMode: routepolicy.SpecModeMin,
			Members: []routepolicy.Card{{Provider: "fake", Model: "large"}, {Provider: "b", Model: "large"}},
		}}
		doc.Links[0].Models = []string{"large"}
		doc.Links[0].Model = "large"
		doc.Links[0].Route = []routepolicy.Card{{Group: "alloc"}}
	}, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		host = r.URL.Hostname()
		return instanceOK("vendor/large"), nil
	}))
	// Simulate the first request winning A while A still has a second free slot.
	winner, err := d.runtime.Capacity().TryAcquire(capacity.Holder{Session: "winner", Route: "build"}, capacity.Want{Provider: "fake", Model: "large"})
	if err != nil {
		t.Fatalf("win A: %v", err)
	}
	defer winner.Finish(capacity.Finish{})
	w, err := failoverDispatch(d, context.Background(), false)
	if err != nil || w.Code != http.StatusOK || host != "b.example.invalid" {
		t.Fatalf("status=%d host=%q err=%v", w.Code, host, err)
	}
}

// TestInstanceAllocationFixedTargetIsNotReselected proves a managed exact
// instance target remains its single policy-eligible send even when its route
// contains an instance allocation group; no capacity selection group is handed
// to the dispatcher for a fixed target.
func TestInstanceAllocationFixedTargetIsNotReselected(t *testing.T) {
	d, _ := instanceDispatchFixtureDocument(t, 2, instanceAllocationDocument(routepolicy.ModeBalanced, nil), roundTripFunc(func(*http.Request) (*http.Response, error) {
		return instanceOK("vendor/large"), nil
	}))
	sel, _, err := d.router.BeginFixedEntry(context.Background(), "build", strings.Repeat("a", 64),
		mustFailoverValidated(t), d.now(), "fake", "large", d.runtime.Load().Revision())
	if err != nil {
		t.Fatalf("fixed instance target rejected: %v", err)
	}
	if sel.Route.ProviderID != "fake" || sel.Route.ModelID != "large" || len(sel.InstanceAllocationGroups()) != 0 {
		t.Fatalf("fixed instance selection = %+v groups=%+v", sel.Route, sel.InstanceAllocationGroups())
	}
}

func instanceAllocationDirect(doc *credentials.RouterDocument, id string) routepolicy.Card {
	p := doc.Providers[0]
	p.ID, p.Name, p.BaseURL = id, id, "https://"+id+".example.invalid/v1"
	p.Auth = credentials.RouterAuth{Type: "api", Key: "KEY_" + id}
	p.Models = []credentials.RouterProviderModel{{Model: "large", Upstream: "vendor/" + id, Spec: p.Models[0].Spec}}
	p.Limits = nil
	doc.Providers = append(doc.Providers, p)
	return routepolicy.Card{Provider: id, Model: "large"}
}

func TestInstanceAllocationBalancesAfterDirectRejection(t *testing.T) {
	var sends []string
	d, st := instanceDispatchFixtureDocument(t, 2, instanceAllocationDocument(routepolicy.ModeBalanced, func(doc *credentials.RouterDocument) {
		doc.Providers[0].Models[0].Limits = &credentials.RouterLimits{Concurrency: routerLimitIntPtr(2)}
		doc.Providers[0].Models[1].Limits = &credentials.RouterLimits{Concurrency: routerLimitIntPtr(2)}
		p := instanceAllocationDirect(doc, "p")
		doc.Links[0].Route = append([]routepolicy.Card{p}, doc.Links[0].Route...)
	}), roundTripFunc(func(r *http.Request) (*http.Response, error) {
		model := dispatchedModel(t, r)
		sends = append(sends, model)
		if model == "vendor/p" {
			return hotResponse(http.StatusServiceUnavailable, `{}`), nil
		}
		return instanceOK(model), nil
	}))
	occupyInstanceAllocationLarge(t, d)
	w, err := failoverDispatch(d, context.Background(), false)
	if err != nil || w.Code != http.StatusOK || !slices.Equal(sends, []string{"vendor/p", "vendor/small"}) {
		t.Fatalf("status=%d sends=%v err=%v body=%s", w.Code, sends, err, w.Body.String())
	}
	waitCompletionIdle(t, d.queue)
	attempts, err := st.ReadAttempts(context.Background(), fmt.Sprintf("%032x", 1))
	if err != nil || len(attempts) != 2 || attempts[0].UpstreamModel != "vendor/p" || attempts[1].UpstreamModel != "vendor/small" {
		t.Fatalf("attempts=%+v err=%v", attempts, err)
	}
}

func occupyInstanceAllocationLarge(t *testing.T, d *Dispatcher) *capacity.Ticket {
	t.Helper()
	ticket, err := d.runtime.Capacity().TryAcquire(capacity.Holder{Session: "occupied", Route: "other"}, capacity.Want{Provider: "fake", Model: "large"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ticket.Finish(capacity.Finish{}) })
	return ticket
}

func TestInstanceAllocationFullGroupDoesNotPreemptDirect(t *testing.T) {
	for _, laterGroup := range []bool{false, true} {
		t.Run(fmt.Sprintf("later_group=%v", laterGroup), func(t *testing.T) {
			clock := newCapacityClock(time.Unix(700000, 0))
			var sent string
			d, _ := instanceDispatchFixtureDocument(t, 2, instanceAllocationDocument(routepolicy.ModeBalanced, func(doc *credentials.RouterDocument) {
				doc.Providers[0].Models[0].Limits = &credentials.RouterLimits{Concurrency: routerLimitIntPtr(1)}
				doc.Groups[0].Members = doc.Groups[0].Members[:1]
				doc.Links[0].Route = append(doc.Links[0].Route, instanceAllocationDirect(doc, "p"))
				if laterGroup {
					doc.Groups = append(doc.Groups, routepolicy.Group{ID: "later", Kind: routepolicy.KindAllocation, Mode: routepolicy.ModeBalanced,
						SpecMode: routepolicy.SpecModeMin, Members: []routepolicy.Card{{Provider: "fake", Model: "small"}}})
					doc.Links[0].Route = append(doc.Links[0].Route, routepolicy.Card{Group: "later"})
				}
			}), roundTripFunc(func(r *http.Request) (*http.Response, error) {
				sent = dispatchedModel(t, r)
				return instanceOK(sent), nil
			}), func(s *seams) { s.now, s.afterFunc = clock.now, clock.after })
			occupyInstanceAllocationLarge(t, d)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			f := &capacityFixture{t: t, d: d}
			done := f.dispatchAsync(ctx, "instance-allocation-direct")
			select {
			case res := <-done:
				if res.err != nil || res.w.Code != http.StatusOK || sent != "vendor/p" {
					t.Fatalf("status=%d sent=%q err=%v", res.w.Code, sent, res.err)
				}
			case <-clock.armed:
				cancel()
				awaitCapacityResult(t, done)
				t.Fatal("queued while a direct fallback was free")
			case <-time.After(5 * time.Second):
				t.Fatal("dispatch did not resolve")
			}
		})
	}
}

func TestInstanceAllocationExpiresOneCapacityWait(t *testing.T) {
	clock := newCapacityClock(time.Unix(700000, 0))
	const budget = 200 * time.Millisecond
	var sends atomic.Int64
	d, _ := instanceDispatchFixtureDocument(t, 2, instanceAllocationDocument(routepolicy.ModeBalanced, func(doc *credentials.RouterDocument) {
		doc.Providers[0].Models[0].Limits = &credentials.RouterLimits{Concurrency: routerLimitIntPtr(1)}
		doc.Groups[0].Members = doc.Groups[0].Members[:1]
	}), roundTripFunc(func(*http.Request) (*http.Response, error) {
		sends.Add(1)
		return instanceOK("vendor/large"), nil
	}), func(s *seams) { s.now, s.afterFunc, s.capacityWaitBudget = clock.now, clock.after, budget })
	occupyInstanceAllocationLarge(t, d)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f := &capacityFixture{t: t, d: d}
	done := f.dispatchAsync(ctx, "instance-allocation-deadline")
	clock.waitArmed(t)
	clock.advance(budget)
	select {
	case res := <-done:
		if res.w.Code != http.StatusTooManyRequests || !strings.Contains(res.w.Body.String(), "provider_capacity_full") || sends.Load() != 0 {
			t.Fatalf("status=%d sends=%d err=%v body=%s", res.w.Code, sends.Load(), res.err, res.w.Body.String())
		}
	case <-clock.armed:
		cancel()
		awaitCapacityResult(t, done)
		t.Fatal("opened another capacity wait after expiry")
	case <-time.After(5 * time.Second):
		t.Fatal("dispatch did not resolve")
	}
}

func TestInstanceAllocationHealthExceptionRunsBeforeWait(t *testing.T) {
	clock := newCapacityClock(time.Unix(700000, 0))
	var sent string
	d, st := instanceDispatchFixtureDocument(t, 1, instanceAllocationDocument(routepolicy.ModeBalanced, func(doc *credentials.RouterDocument) {
		doc.Providers[0].Models[0].Limits = &credentials.RouterLimits{Concurrency: routerLimitIntPtr(1)}
		slices.Reverse(doc.Groups[0].Members)
	}), roundTripFunc(func(r *http.Request) (*http.Response, error) {
		sent = dispatchedModel(t, r)
		return instanceOK(sent), nil
	}), func(s *seams) { s.now, s.afterFunc = clock.now, clock.after })
	occupyInstanceAllocationLarge(t, d)
	coolingProvider(t, d, "fake", "small", providerKey("fake"), "60")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f := &capacityFixture{t: t, d: d}
	done := f.dispatchAsync(ctx, "instance-allocation-health-exception")
	select {
	case res := <-done:
		if res.err != nil || res.w.Code != http.StatusOK || sent != "vendor/small" {
			t.Fatalf("status=%d sent=%q err=%v", res.w.Code, sent, res.err)
		}
	case <-clock.armed:
		cancel()
		awaitCapacityResult(t, done)
		t.Fatal("waited before trying the N=1 health exception")
	case <-time.After(5 * time.Second):
		t.Fatal("dispatch did not resolve")
	}
	waitCompletionIdle(t, d.queue)
	attempts, err := st.ReadAttempts(context.Background(), fmt.Sprintf("%032x", 1))
	if err != nil || len(attempts) != 1 || attempts[0].Model != "small" {
		t.Fatalf("attempts=%+v err=%v", attempts, err)
	}
}

func TestInstanceAllocationRefundsWaitWinnerRejectedByHealth(t *testing.T) {
	clock := newCapacityClock(time.Unix(700000, 0))
	var sent string
	d, st := instanceDispatchFixtureDocument(t, 2, instanceAllocationDocument(routepolicy.ModeBalanced, func(doc *credentials.RouterDocument) {
		for i := range doc.Providers[0].Models {
			doc.Providers[0].Models[i].Limits = &credentials.RouterLimits{Concurrency: routerLimitIntPtr(1)}
		}
	}), roundTripFunc(func(r *http.Request) (*http.Response, error) {
		sent = dispatchedModel(t, r)
		return instanceOK(sent), nil
	}), func(s *seams) { s.now, s.afterFunc = clock.now, clock.after })
	large := occupyInstanceAllocationLarge(t, d)
	small, err := d.runtime.Capacity().TryAcquire(capacity.Holder{Session: "occupied-small", Route: "other"}, capacity.Want{Provider: "fake", Model: "small"})
	if err != nil {
		t.Fatal(err)
	}
	defer small.Finish(capacity.Finish{})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f := &capacityFixture{t: t, d: d}
	done := f.dispatchAsync(ctx, "instance-allocation-health-race")
	clock.waitArmed(t)
	coolingProvider(t, d, "fake", "large", providerKey("fake"), "60")
	// Finish offers the slot to the queued request under the engine lock;
	// only its final health guard can reject that exact grant.
	large.Finish(capacity.Finish{})
	clock.waitArmed(t)
	occupyInstanceAllocationLarge(t, d) // the rejected grant was refunded
	small.Finish(capacity.Finish{})
	res := awaitCapacityResult(t, done)
	if res.err != nil || res.w.Code != http.StatusOK || sent != "vendor/small" {
		t.Fatalf("status=%d sent=%q err=%v", res.w.Code, sent, res.err)
	}
	waitCompletionIdle(t, d.queue)
	attempts, err := st.ReadAttempts(context.Background(), fmt.Sprintf("%032x", 1))
	if err != nil || len(attempts) != 1 || attempts[0].Model != "small" {
		t.Fatalf("attempts=%+v err=%v", attempts, err)
	}
}
