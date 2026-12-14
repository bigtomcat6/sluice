package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"sluice/internal/capacity"
	"sluice/internal/configured"
	"sluice/internal/credentials"
	"sluice/internal/gateway"
	"sluice/internal/protocol"
	"sluice/internal/routepolicy"
	"sluice/internal/session"
	"sluice/internal/store"
	"sluice/internal/strictselection"
)

func strictTestBody() json.RawMessage {
	return json.RawMessage(`{"model":"deepseek","messages":[{"role":"user","content":"synthetic strict prompt"}]}`)
}

func strictRC() configured.RequestContext {
	return configured.RequestContext{EndpointID: "deepseek", Resource: "chat", Protocol: protocol.OpenAIChat}
}

func strictClaim(t *testing.T, a *strictselection.Authority, pair strictselection.ScopeRevision, root string, freezer strictselection.Freezer) strictselection.ClaimResult {
	t.Helper()
	claimed, err := a.Claim(context.Background(), pair.Capability, strictselection.ClaimInput{Session: "strict-session", HumanRoot: root, Endpoint: "deepseek", Model: "deepseek"}, freezer)
	if err != nil {
		t.Fatal(err)
	}
	return claimed
}

func TestStrictDispatchFreezesFirstContextAcrossSelectionChange(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	var mu sync.Mutex
	var auths []string
	d, _, _, _, runtime := hotHarnessRT(t, seams{
		resolveCredential: func(_ context.Context, ref credentials.Ref) (string, error) { return "KEY-" + ref.Env, nil },
		roundTrip: hotRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			mu.Lock()
			auths = append(auths, r.Header.Get("Authorization"))
			mu.Unlock()
			once.Do(func() {
				close(entered)
				<-release
			})
			return hotResponse(200, hotOK), nil
		}),
	})
	a := strictselection.NewAuthority()
	pair, err := a.Register("opencode-1", "/workspace")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.SetSelection(pair.Scope.ID, 0, "deepseek", "a", "deepseek", runtime.Load()); err != nil {
		t.Fatal(err)
	}
	first := strictClaim(t, a, pair, "prompt-1", d)
	recorder := httptest.NewRecorder()
	done := make(chan error, 1)
	go func() {
		done <- d.DispatchStrict(context.Background(), recorder, strictRC(), sessionHeader("strict-session"), strictTestBody(), a, first.Handle)
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("first strict request did not reach the upstream")
	}
	// The user's queued selection changes B while A's turn is actually running.
	if _, err := a.SetSelection(pair.Scope.ID, 1, "deepseek", "b", "deepseek", runtime.Load()); err != nil {
		t.Fatal(err)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if recorder.Code != 200 || !strings.Contains(recorder.Body.String(), "OK") {
		t.Fatalf("strict response = %d %s", recorder.Code, recorder.Body.String())
	}
	// A tool continuation reuses the same handle; it must still be A.
	recorder = httptest.NewRecorder()
	if err := d.DispatchStrict(context.Background(), recorder, strictRC(), sessionHeader("strict-session"), strictTestBody(), a, first.Handle); err != nil {
		t.Fatal(err)
	}
	// A new human root claims the current pending selection B.
	second := strictClaim(t, a, pair, "prompt-2", d)
	if second.Provider != "b" {
		t.Fatalf("new turn provider = %q", second.Provider)
	}
	recorder = httptest.NewRecorder()
	if err := d.DispatchStrict(context.Background(), recorder, strictRC(), sessionHeader("strict-session"), strictTestBody(), a, second.Handle); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(auths) != 3 || auths[0] != "Bearer KEY-HOT_TEST_A" || auths[1] != "Bearer KEY-HOT_TEST_A" || auths[2] != "Bearer KEY-HOT_TEST_B" {
		t.Fatalf("upstream auth order = %v", auths)
	}
}

func TestStrictDispatchFailureIsTerminalAndNeverRetries(t *testing.T) {
	var calls int
	var mu sync.Mutex
	d, _, _, _, runtime := hotHarnessRT(t, seams{
		resolveCredential: func(_ context.Context, ref credentials.Ref) (string, error) { return "KEY-" + ref.Env, nil },
		roundTrip: hotRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			mu.Lock()
			calls++
			mu.Unlock()
			return hotResponse(500, `{"error":{"message":"synthetic upstream secret KEY-HOT_TEST_A"}}`), nil
		}),
	})
	a := strictselection.NewAuthority()
	pair, err := a.Register("opencode-1", "/workspace")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.SetSelection(pair.Scope.ID, 0, "deepseek", "a", "deepseek", runtime.Load()); err != nil {
		t.Fatal(err)
	}
	claimed := strictClaim(t, a, pair, "prompt-1", d)
	recorder := httptest.NewRecorder()
	_ = d.DispatchStrict(context.Background(), recorder, strictRC(), sessionHeader("strict-session"), strictTestBody(), a, claimed.Handle)
	if recorder.Code != http.StatusBadGateway || strings.Contains(recorder.Body.String(), "KEY-HOT_TEST_A") {
		t.Fatalf("failure response = %d %s", recorder.Code, recorder.Body.String())
	}
	if _, err := a.ResolveHandle(claimed.Handle); err == nil {
		t.Fatal("failed binding still resolved")
	}
	// The next continuation with the same handle is refused before dispatch.
	recorder = httptest.NewRecorder()
	if err := d.DispatchStrict(context.Background(), recorder, strictRC(), sessionHeader("strict-session"), strictTestBody(), a, claimed.Handle); err == nil {
		t.Fatal("failed strict handle did not reject")
	}
	mu.Lock()
	defer mu.Unlock()
	if calls != 1 {
		t.Fatalf("failed strict turn retried: %d calls", calls)
	}
}

func TestStrictDispatchSelectedConfigChangeDoesNotRetarget(t *testing.T) {
	var auth string
	d, _, _, _, runtime := hotHarnessRT(t, seams{
		resolveCredential: func(_ context.Context, ref credentials.Ref) (string, error) { return "KEY-" + ref.Env, nil },
		roundTrip: hotRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			auth = r.Header.Get("Authorization")
			return hotResponse(200, hotOK), nil
		}),
	})
	a := strictselection.NewAuthority()
	pair, err := a.Register("opencode-1", "/workspace")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.SetSelection(pair.Scope.ID, 0, "deepseek", "a", "deepseek", runtime.Load()); err != nil {
		t.Fatal(err)
	}
	claimed := strictClaim(t, a, pair, "prompt-1", d)
	// A later configuration publication or selection edit leaves the frozen
	// credential value and route untouched.
	if _, err := a.SetSelection(pair.Scope.ID, 1, "deepseek", "b", "deepseek", runtime.Load()); err != nil {
		t.Fatal(err)
	}
	recorder := httptest.NewRecorder()
	if err := d.DispatchStrict(context.Background(), recorder, strictRC(), sessionHeader("strict-session"), strictTestBody(), a, claimed.Handle); err != nil {
		t.Fatal(err)
	}
	if auth != "Bearer KEY-HOT_TEST_A" {
		t.Fatalf("frozen binding re-resolved credential: %q", auth)
	}
}

// A claim has no inference body yet, so it freezes the configured credential
// REFERENCE and reads no value. The value is resolved separately, once, for an
// exact active binding.
func TestFreezeCapturesCredentialReferenceAndRoute(t *testing.T) {
	resolves := 0
	d, _, _, _, _ := hotHarnessRT(t, seams{
		resolveCredential: func(_ context.Context, ref credentials.Ref) (string, error) {
			resolves++
			return "KEY-" + ref.Env, nil
		},
	})
	frozen, err := d.Freeze(context.Background(), "deepseek", "a")
	if err != nil {
		t.Fatal(err)
	}
	if frozen.Credential != "" || frozen.Route.Credential.Env != "HOT_TEST_A" || frozen.Route.UpstreamModel != "model-a" || frozen.Route.ProviderID != "a" || frozen.ConfigRevision == "" {
		t.Fatalf("frozen = %+v", frozen)
	}
	if resolves != 0 {
		t.Fatalf("claim read %d credential value(s)", resolves)
	}
	resolved, err := d.ResolveCredential(context.Background(), frozen)
	if err != nil || resolved.Credential != "KEY-HOT_TEST_A" || resolves != 1 {
		t.Fatalf("resolve = %+v err=%v resolves=%d", resolved, err, resolves)
	}
	if _, err := d.Freeze(context.Background(), "deepseek", "missing"); err == nil {
		t.Fatal("missing selected target froze")
	}
}

// TestStrictVerifiedCompletionSuppliesOrdinaryClientEvidence proves requirement
// 4 through the real strict edge without health-gating strict and without
// clearing penalties: a verified strict completion on the same service and
// effective credential generation makes another client's ambiguous 403
// suppressible for ordinary dispatch, while strict keeps no health ticket and a
// genuine all-client 403 still cools.
func TestStrictVerifiedCompletionSuppliesOrdinaryClientEvidence(t *testing.T) {
	clock := &policyClock{at: time.Unix(250000, 0)}
	// The vendor wire carries a blank User-Agent, so drive client B's 403s by
	// test phase rather than by an inbound identity that must stay internal.
	var rejectAll, rejectClientB atomic.Bool
	d, _ := failoverDispatcher(t, true, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("Authorization") != "Bearer C1_FAKE_SECRET" {
			return hotResponse(http.StatusOK, hotOK), nil
		}
		if rejectAll.Load() || rejectClientB.Load() {
			return hotResponse(http.StatusForbidden, `{}`), nil
		}
		return hotResponse(http.StatusOK, hotOK), nil
	}), func(s *seams) { s.now = clock.now })

	if recorder, err := strictClient403Sender(t, d)(context.Background()); err != nil || recorder.Code != http.StatusOK {
		t.Fatalf("strict completion: status=%d err=%v body=%q", recorder.Code, err, recorder.Body.String())
	}
	// Strict still owns no health ticket: the shared target has no attempt or
	// cooldown from this send.
	if state := client403State(t, d); state == "cooling" {
		t.Fatalf("strict completion applied a cooldown: %s", state)
	}

	// Client B still gets a real 403 failure, and its 403s do not cool the
	// shared target while A's verified success is live.
	rejectClientB.Store(true)
	for i := 0; i < 2; i++ {
		w, err := client403Dispatch(d, client403AgentB)
		if err != nil || w.Code != http.StatusOK {
			t.Fatalf("client B rejection %d: status=%d err=%v body=%q", i+1, w.Code, err, w.Body.String())
		}
		waitCompletionIdle(t, d.queue)
	}
	if state := client403State(t, d); state == "cooling" {
		t.Fatalf("strict evidence did not protect ordinary dispatch: %s", state)
	}

	// Once the peer evidence is stale, two genuine all-client rejections still
	// cool, so the strict evidence never cleared or replaced the penalty path.
	rejectAll.Store(true)
	rejectClientB.Store(false)
	clock.advance(61 * time.Second)
	for i, agent := range []string{client403AgentB, client403AgentA} {
		w, err := client403Dispatch(d, agent)
		if err != nil || w.Code != http.StatusOK {
			t.Fatalf("all-client rejection %d: status=%d err=%v", i+1, w.Code, err)
		}
		waitCompletionIdle(t, d.queue)
	}
	if state := client403State(t, d); state != "cooling" {
		t.Fatalf("genuine all-client 403 did not cool after strict evidence: %s", state)
	}
}

func strictClient403Sender(t *testing.T, d *Dispatcher) func(context.Context) (*httptest.ResponseRecorder, error) {
	t.Helper()
	a := strictselection.NewAuthority()
	pair, err := a.Register("client-403-strict", "/workspace")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.SetSelection(pair.Scope.ID, 0, "build", "fake", "build", d.runtime.Load()); err != nil {
		t.Fatal(err)
	}
	claimed, err := a.Claim(context.Background(), pair.Capability, strictselection.ClaimInput{
		Session: "client-403-strict-session", HumanRoot: "/workspace", Endpoint: "build", Model: "build",
	}, d)
	if err != nil {
		t.Fatal(err)
	}
	return func(ctx context.Context) (*httptest.ResponseRecorder, error) {
		header := http.Header{"X-Opencode-Session": {"client-403-strict-session"}, "User-Agent": {client403AgentA}}
		recorder := httptest.NewRecorder()
		body := json.RawMessage(`{"model":"build","messages":[{"role":"user","content":"SYNTHETIC_STRICT_403"}]}`)
		err := d.DispatchStrict(ctx, recorder, configured.RequestContext{EndpointID: "build", Resource: "chat", Protocol: protocol.OpenAIChat}, header, body, a, claimed.Handle)
		return recorder, err
	}
}

func TestStrictAmbiguous403InvalidatesOwnSuccessWithoutPenalizing(t *testing.T) {
	clock := &policyClock{at: time.Unix(251000, 0)}
	var reject atomic.Bool
	d, _ := failoverDispatcher(t, false, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if reject.Load() {
			return hotResponse(http.StatusForbidden, `{}`), nil
		}
		return hotResponse(http.StatusOK, hotOK), nil
	}), func(s *seams) { s.now = clock.now })
	strict := strictClient403Sender(t, d)
	if w, err := strict(context.Background()); err != nil || w.Code != http.StatusOK {
		t.Fatalf("strict success: status=%d err=%v", w.Code, err)
	}
	reject.Store(true)
	if w, _ := strict(context.Background()); w.Code != http.StatusBadGateway || !strings.Contains(w.Body.String(), gateway.CodeUpstreamAuthFailed) {
		t.Fatalf("strict rejection: status=%d body=%q", w.Code, w.Body.String())
	}
	for i := range 2 {
		if w, _ := client403Dispatch(d, client403AgentB); w.Code != http.StatusForbidden {
			t.Fatalf("ordinary rejection: status=%d body=%q", w.Code, w.Body.String())
		}
		waitCompletionIdle(t, d.queue)
		if got := client403State(t, d) == "cooling"; got != (i == 1) {
			t.Fatalf("cooling after %d ordinary rejections = %t", i+1, got)
		}
	}
	if w, _ := strictClient403Sender(t, d)(context.Background()); w.Code != http.StatusBadGateway || !strings.Contains(w.Body.String(), gateway.CodeUpstreamAuthFailed) {
		t.Fatalf("strict did not send during ordinary cooldown: status=%d body=%q", w.Code, w.Body.String())
	}
}

func TestStrictHeldSuccessCannotScoreReusedCredential(t *testing.T) {
	const original, rotated = "C1_FAKE_SECRET", "SYNTHETIC_ROTATED_KEY"
	clock := &policyClock{at: time.Unix(252000, 0)}
	entered, release := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	var key atomic.Value
	key.Store(original)
	var rejectOrdinary atomic.Bool
	d, _ := failoverDispatcher(t, false, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("Authorization") != "Bearer "+key.Load().(string) {
			return nil, errors.New("unexpected synthetic credential on wire")
		}
		// The vendor wire carries one blank User-Agent now, so use the frozen
		// prepared body to identify the held strict send.
		var body []byte
		if r.Body != nil {
			var err error
			body, err = io.ReadAll(r.Body)
			if err != nil {
				return nil, err
			}
			_ = r.Body.Close()
		}
		if strings.Contains(string(body), "SYNTHETIC_STRICT_403") {
			close(entered)
			<-release
			return hotResponse(http.StatusOK, hotOK), nil
		}
		if rejectOrdinary.Load() {
			return hotResponse(http.StatusForbidden, `{}`), nil
		}
		return hotResponse(http.StatusBadRequest, `{}`), nil
	}), func(s *seams) {
		s.now = clock.now
		s.resolveCredential = func(context.Context, credentials.Ref) (string, error) { return key.Load().(string), nil }
	})
	defer unblock()
	observe := func(next string) {
		t.Helper()
		key.Store(next)
		if w, _ := client403Dispatch(d, "neutral-rotation-client"); w.Code != http.StatusBadRequest {
			t.Fatalf("neutral rotation observation: status=%d body=%q", w.Code, w.Body.String())
		}
		waitCompletionIdle(t, d.queue)
	}
	observe(original)
	strict := strictClient403Sender(t, d)
	done := make(chan bool, 1)
	go func() {
		w, err := strict(context.Background())
		done <- err == nil && w.Code == http.StatusOK
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("strict request did not reach fake upstream")
	}
	observe(rotated)
	observe(original)
	unblock()
	if !<-done {
		t.Fatal("held strict request did not complete")
	}
	rejectOrdinary.Store(true)
	for i := range 2 {
		if w, _ := client403Dispatch(d, client403AgentB); w.Code != http.StatusForbidden {
			t.Fatalf("ordinary rejection: status=%d body=%q", w.Code, w.Body.String())
		}
		waitCompletionIdle(t, d.queue)
		if got := client403State(t, d) == "cooling"; got != (i == 1) {
			t.Fatalf("cooling after %d ordinary rejections = %t", i+1, got)
		}
	}
}

func TestStrictHandleHeaderRejectsDuplicateAndNeverFallsBack(t *testing.T) {
	header := http.Header{}
	if _, present, valid := strictExecutionHandle(header); present || valid {
		t.Fatal("absent handle was treated as strict")
	}
	header.Set("X-ModelRouter-Strict-Handle", strings.Repeat("a", 43))
	if handle, present, valid := strictExecutionHandle(header); !present || !valid || handle == "" {
		t.Fatal("valid handle rejected")
	}
	header.Add("X-ModelRouter-Strict-Handle", strings.Repeat("b", 43))
	if _, present, valid := strictExecutionHandle(header); !present || valid {
		t.Fatal("duplicate handle accepted")
	}
	header = http.Header{"X-ModelRouter-Strict-Handle": {"tampered handle with spaces"}}
	if _, present, valid := strictExecutionHandle(header); !present || valid {
		t.Fatal("malformed handle accepted")
	}
}

func TestStrictDataEdgeKeepsClientAuthAndRejectsUnknownHandle(t *testing.T) {
	var calls int
	var mu sync.Mutex
	d, _, _, _, runtime := hotHarnessRT(t, seams{
		resolveCredential: func(_ context.Context, ref credentials.Ref) (string, error) { return "KEY-" + ref.Env, nil },
		roundTrip: hotRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			mu.Lock()
			calls++
			mu.Unlock()
			return hotResponse(200, hotOK), nil
		}),
	})
	a := strictselection.NewAuthority()
	pair, err := a.Register("opencode-1", "/workspace")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.SetSelection(pair.Scope.ID, 0, "deepseek", "a", "deepseek", runtime.Load()); err != nil {
		t.Fatal(err)
	}
	claimed := strictClaim(t, a, pair, "prompt-1", d)
	h := &dataHandler{runtime: runtime, hostPort: "127.0.0.1:8787", token: "data-token", dispatcher: d, limiter: gateway.NewLimiter(2), strict: a}
	request := func(handle string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(string(strictTestBody())))
		req.Host = "127.0.0.1:8787"
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer data-token")
		req.Header.Set("X-Session-Affinity", "strict-session")
		req.Header.Set("X-ModelRouter-Strict-Handle", handle)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w
	}
	if w := request(claimed.Handle); w.Code != 200 {
		t.Fatalf("strict data edge status=%d body=%s", w.Code, w.Body.String())
	}
	// Client auth is still mandatory; a strict handle never bypasses it.
	req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(string(strictTestBody())))
	req.Host = "127.0.0.1:8787"
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Session-Affinity", "strict-session")
	req.Header.Set("X-ModelRouter-Strict-Handle", claimed.Handle)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != 401 {
		t.Fatalf("unauthenticated strict status=%d", w.Code)
	}
	if w := request(strings.Repeat("z", 43)); w.Code != 409 {
		t.Fatalf("unknown handle status=%d body=%s", w.Code, w.Body.String())
	}
	mu.Lock()
	defer mu.Unlock()
	if calls != 1 {
		t.Fatalf("unknown handle reached upstream: %d", calls)
	}
}

func TestStrictDispatchStreamsSSEFunctionToolsThroughOneFrozenTarget(t *testing.T) {
	var upstreamBody string
	var auth string
	d, _, _, _, runtime := hotHarnessRT(t, seams{
		resolveCredential: func(_ context.Context, ref credentials.Ref) (string, error) { return "KEY-" + ref.Env, nil },
		roundTrip: hotRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			auth = r.Header.Get("Authorization")
			raw, _ := io.ReadAll(r.Body)
			upstreamBody = string(raw)
			resp := hotResponse(200, `data: {"id":"strict","choices":[{"index":0,"delta":{"role":"assistant","content":"","tool_calls":[{"index":0,"id":"call_strict","type":"function","function":{"name":"strict_tool","arguments":"{}"}}]}}]}`+"\n\n"+`data: {"id":"strict","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`+"\n\n"+`data: [DONE]`+"\n\n")
			resp.Header.Set("Content-Type", "text/event-stream")
			return resp, nil
		}),
	})
	a := strictselection.NewAuthority()
	pair, err := a.Register("opencode-1", "/workspace")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.SetSelection(pair.Scope.ID, 0, "deepseek", "a", "deepseek", runtime.Load()); err != nil {
		t.Fatal(err)
	}
	claimed := strictClaim(t, a, pair, "prompt-1", d)
	recorder := httptest.NewRecorder()
	body := json.RawMessage(`{"model":"deepseek","stream":true,"messages":[{"role":"user","content":"use the tool"}],"tools":[{"type":"function","function":{"name":"strict_tool","parameters":{"type":"object","properties":{}}}}]}`)
	if err := d.DispatchStrict(context.Background(), recorder, strictRC(), sessionHeader("strict-session"), body, a, claimed.Handle); err != nil {
		t.Fatal(err)
	}
	if recorder.Code != 200 || !strings.Contains(recorder.Body.String(), `"tool_calls"`) || !strings.Contains(recorder.Body.String(), "[DONE]") {
		t.Fatalf("strict SSE response = %d %s", recorder.Code, recorder.Body.String())
	}
	if recorder.Header().Get("Content-Type") != "text/event-stream" {
		t.Fatalf("strict SSE content type = %q", recorder.Header().Get("Content-Type"))
	}
	if auth != "Bearer KEY-HOT_TEST_A" {
		t.Fatalf("strict SSE auth = %q", auth)
	}
	if !strings.Contains(upstreamBody, `"stream":true`) || !strings.Contains(upstreamBody, `"strict_tool"`) || strings.Contains(upstreamBody, "KEY-HOT_TEST_A") {
		t.Fatalf("strict SSE upstream body = %s", upstreamBody)
	}
	if _, err := a.ResolveHandle(claimed.Handle); err != nil {
		t.Fatalf("successful SSE turn was not reusable for the next step: %v", err)
	}
}

func TestStrictDispatchNeverReResolvesTheFrozenCredential(t *testing.T) {
	var mu sync.Mutex
	resolves := 0
	d, _, _, _, runtime := hotHarnessRT(t, seams{
		resolveCredential: func(_ context.Context, ref credentials.Ref) (string, error) {
			mu.Lock()
			resolves++
			call := resolves
			mu.Unlock()
			if call == 1 {
				return "KEY-FIRST", nil
			}
			return "KEY-CHANGED", nil
		},
		roundTrip: hotRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			if got := r.Header.Get("Authorization"); got != "Bearer KEY-FIRST" {
				t.Errorf("strict continuation re-resolved credential: %q", got)
			}
			return hotResponse(200, hotOK), nil
		}),
	})
	a := strictselection.NewAuthority()
	pair, err := a.Register("opencode-1", "/workspace")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.SetSelection(pair.Scope.ID, 0, "deepseek", "a", "deepseek", runtime.Load()); err != nil {
		t.Fatal(err)
	}
	claimed := strictClaim(t, a, pair, "prompt-1", d)
	recorder := httptest.NewRecorder()
	if err := d.DispatchStrict(context.Background(), recorder, strictRC(), sessionHeader("strict-session"), strictTestBody(), a, claimed.Handle); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if resolves != 1 {
		t.Fatalf("credential resolves = %d, want exactly one post-body resolution", resolves)
	}
}

func TestStrictDispatchRejectsARequestModelMismatchBeforeAnySend(t *testing.T) {
	calls := 0
	d, _, _, _, runtime := hotHarnessRT(t, seams{
		resolveCredential: func(_ context.Context, ref credentials.Ref) (string, error) { return "KEY-" + ref.Env, nil },
		roundTrip: hotRoundTripFunc(func(*http.Request) (*http.Response, error) {
			calls++
			return hotResponse(200, hotOK), nil
		}),
	})
	a := strictselection.NewAuthority()
	pair, err := a.Register("opencode-1", "/workspace")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.SetSelection(pair.Scope.ID, 0, "deepseek", "a", "deepseek", runtime.Load()); err != nil {
		t.Fatal(err)
	}
	claimed := strictClaim(t, a, pair, "prompt-1", d)
	recorder := httptest.NewRecorder()
	body := json.RawMessage(`{"model":"another-route","messages":[{"role":"user","content":"synthetic"}]}`)
	err = d.DispatchStrict(context.Background(), recorder, strictRC(), sessionHeader("strict-session"), body, a, claimed.Handle)
	if err == nil || recorder.Code != http.StatusBadRequest {
		t.Fatalf("model mismatch = %v, status=%d body=%s", err, recorder.Code, recorder.Body.String())
	}
	if calls != 0 {
		t.Fatalf("model mismatch reached upstream %d times", calls)
	}
	if _, err := a.ResolveHandle(claimed.Handle); err == nil {
		t.Fatal("model mismatch left the binding active")
	}
}

func TestStrictDispatchWritesAPreCommitRelayFailure(t *testing.T) {
	d, _, _, _, runtime := hotHarnessRT(t, seams{
		resolveCredential: func(_ context.Context, ref credentials.Ref) (string, error) { return "KEY-" + ref.Env, nil },
		relay: func(context.Context, http.ResponseWriter, *http.Response, gateway.RelayOptions) (gateway.RelayResult, error) {
			return gateway.RelayResult{
				CommitState: gateway.CommitNo, TerminalState: gateway.TerminalFailed,
				DownstreamStatus: http.StatusBadGateway, ErrorCode: gateway.CodeUpstreamRejected,
			}, errors.New("synthetic pre-commit relay failure")
		},
	})
	a := strictselection.NewAuthority()
	pair, err := a.Register("opencode-1", "/workspace")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.SetSelection(pair.Scope.ID, 0, "deepseek", "a", "deepseek", runtime.Load()); err != nil {
		t.Fatal(err)
	}
	claimed := strictClaim(t, a, pair, "prompt-1", d)
	recorder := httptest.NewRecorder()
	err = d.DispatchStrict(context.Background(), recorder, strictRC(), sessionHeader("strict-session"), strictTestBody(), a, claimed.Handle)
	if err == nil || recorder.Code != http.StatusBadGateway {
		t.Fatalf("pre-commit failure = %v, status=%d body=%s", err, recorder.Code, recorder.Body.String())
	}
	if !strings.Contains(recorder.Body.String(), gateway.CodeUpstreamRejected) || strings.Contains(recorder.Body.String(), "synthetic pre-commit relay failure") {
		t.Fatalf("pre-commit failure body = %s", recorder.Body.String())
	}
	if _, err := a.ResolveHandle(claimed.Handle); err == nil {
		t.Fatal("pre-commit failure left the binding active")
	}
}

func TestStrictDispatchObeysRequestAndProviderCapacityWithoutReselect(t *testing.T) {
	var mu sync.Mutex
	var calls []string
	// Build the shared runtime with account A limited to one concurrent
	// provider slot through the product router-document compiler.
	root := t.TempDir()
	cfg := hotConfig(t)
	routerPath := filepath.Join(root, "router.json")
	writeTestRouter(t, root, cfg, hotCatalog(), hotAccounts())
	doc, err := credentials.ReadRouter(routerPath)
	if err != nil {
		t.Fatal(err)
	}
	one := 1
	for i := range doc.Providers {
		if doc.Providers[i].ID == "a" {
			doc.Providers[i].Limits = &credentials.RouterLimits{Concurrency: &one}
		}
	}
	// Limits require a version-5 document; convert the legacy link provider
	// lists to the explicit route.
	doc.Version = 5
	for i := range doc.Links {
		link := &doc.Links[i]
		route := make([]routepolicy.Card, 0, len(link.Providers))
		for _, provider := range link.Providers {
			route = append(route, routepolicy.Card{Provider: provider})
		}
		link.Route, link.Providers, link.Attempts = route, nil, 1
	}
	if _, err := credentials.WriteRouter(routerPath, doc); err != nil {
		t.Fatal(err)
	}
	doc, err = credentials.ReadRouter(routerPath)
	if err != nil {
		t.Fatal(err)
	}
	for i := range doc.Providers {
		doc.Providers[i].Protocol = protocol.OpenAIChat
	}
	view, err := compileRouterDocument(cfg, routerPath, hotCatalog(), doc, strings.Repeat("a", 64))
	if err != nil {
		t.Fatal(err)
	}
	runtime := session.NewRuntime(view)
	st, err := openFixtureStore(t, filepath.Join(root, "router.db"))
	if err != nil {
		t.Fatal(err)
	}
	q := store.NewCompletionQueue(st)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = q.Shutdown(ctx)
		_ = q.Shutdown(context.Background())
		_ = st.Close()
	})
	d, err := newRoutingDispatcher(cfg, st, q, bytes.Repeat([]byte("s"), 32), runtime, seams{
		resolveCredential: func(_ context.Context, ref credentials.Ref) (string, error) { return "KEY-" + ref.Env, nil },
		roundTrip: hotRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			mu.Lock()
			calls = append(calls, r.Header.Get("Authorization"))
			mu.Unlock()
			return hotResponse(200, hotOK), nil
		}),
	})
	if err != nil {
		t.Fatal(err)
	}

	a := strictselection.NewAuthority()
	pair, err := a.Register("opencode-1", "/workspace")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.SetSelection(pair.Scope.ID, 0, "deepseek", "a", "deepseek", runtime.Load()); err != nil {
		t.Fatal(err)
	}
	claimed := strictClaim(t, a, pair, "prompt-1", d)

	// The global request limiter stays ahead of strict dispatch: a saturated
	// handler rejects the strict request before any upstream send.
	h := &dataHandler{runtime: runtime, hostPort: "127.0.0.1:8787", token: "data-token", dispatcher: d, limiter: gateway.NewLimiter(1), strict: a, queueWait: 20 * time.Millisecond}
	if !h.limiter.TryAcquire() {
		t.Fatal("could not occupy the global slot")
	}
	req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(string(strictTestBody())))
	req.Host = "127.0.0.1:8787"
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer data-token")
	req.Header.Set("X-Session-Affinity", "strict-session")
	req.Header.Set("X-ModelRouter-Strict-Handle", claimed.Handle)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusTooManyRequests || !strings.Contains(w.Body.String(), "router_busy") {
		t.Fatalf("strict bypassed the global request limit: status=%d body=%s", w.Code, w.Body.String())
	}
	if _, err := a.ResolveHandle(claimed.Handle); err == nil {
		t.Fatal("queue rejection left the strict binding active")
	}
	if _, err := a.Claim(context.Background(), pair.Capability, strictselection.ClaimInput{Session: "strict-session", HumanRoot: "prompt-1", Endpoint: "deepseek", Model: "deepseek"}, d); strictErrorCode(err) != strictselection.CodeBindingTerminal {
		t.Fatalf("queue-rejected root re-claim err = %v", err)
	}
	h.limiter.Release()
	claimed = strictClaim(t, a, pair, "prompt-2", d)

	// The frozen provider's configured concurrency is full. The strict edge
	// waits for exactly A; a selection change during the wait must not move it.
	blocker, err := runtime.Capacity().TryAcquire(capacity.Holder{Session: "other-session", Route: "deepseek"}, capacity.Want{Provider: "a", Model: "deepseek", Tokens: 1})
	if err != nil || blocker == nil {
		t.Fatalf("occupy provider a: %v %v", blocker, err)
	}
	d.capacityWaitBudget = 2 * time.Second
	recorder := httptest.NewRecorder()
	done := make(chan error, 1)
	go func() {
		done <- d.DispatchStrict(context.Background(), recorder, strictRC(), sessionHeader("strict-session"), strictTestBody(), a, claimed.Handle)
	}()
	if _, err := a.SetSelection(pair.Scope.ID, 1, "deepseek", "b", "deepseek", runtime.Load()); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		t.Fatalf("strict dispatch finished before the frozen provider had capacity: %v", err)
	case <-time.After(30 * time.Millisecond):
	}
	blocker.Finish(capacity.Finish{})
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if recorder.Code != 200 {
		t.Fatalf("strict capacity wait response = %d %s", recorder.Code, recorder.Body.String())
	}
	mu.Lock()
	if len(calls) != 1 || calls[0] != "Bearer KEY-HOT_TEST_A" {
		t.Fatalf("strict capacity wait reselected or retried: %v", calls)
	}
	mu.Unlock()

	// A wait that expires is a capacity terminal for the same frozen provider,
	// never an automatic switch to B.
	blocker, err = runtime.Capacity().TryAcquire(capacity.Holder{Session: "other-session", Route: "deepseek"}, capacity.Want{Provider: "a", Model: "deepseek", Tokens: 1})
	if err != nil || blocker == nil {
		t.Fatalf("re-occupy provider a: %v %v", blocker, err)
	}
	defer blocker.Finish(capacity.Finish{})
	d.capacityWaitBudget = 50 * time.Millisecond
	recorder = httptest.NewRecorder()
	err = d.DispatchStrict(context.Background(), recorder, strictRC(), sessionHeader("strict-session"), strictTestBody(), a, claimed.Handle)
	if err == nil || recorder.Code != http.StatusTooManyRequests || !strings.Contains(recorder.Body.String(), "provider_capacity_full") {
		t.Fatalf("expired strict capacity wait = %v, status=%d body=%s", err, recorder.Code, recorder.Body.String())
	}
	if recorder.Header().Get("Retry-After") == "" {
		t.Fatal("capacity terminal omitted Retry-After")
	}
	if _, err := a.ResolveHandle(claimed.Handle); err == nil {
		t.Fatal("capacity terminal left the binding active")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(calls) != 1 {
		t.Fatalf("capacity terminal sent again: %v", calls)
	}
}

func strictErrorCode(err error) string {
	var selectionErr *strictselection.Error
	if errors.As(err, &selectionErr) {
		return selectionErr.Code
	}
	return ""
}

func TestStrictCapacityUsesRealBodyAndSettlesCompleteUsage(t *testing.T) {
	var calls int
	var mu sync.Mutex
	cfg := hotConfig(t)
	root := t.TempDir()
	preset := "prof-a"
	doc := credentials.EmptyRouter()
	doc.Version = 5
	doc.Models = []credentials.RouterModel{{ID: "strict", ContextLimit: 100_000, OutputLimit: 10_000}}
	doc.Providers = []credentials.RouterProvider{{
		ID: "a", Name: "A", Preset: &preset, Protocol: protocol.OpenAIChat,
		Auth:   credentials.RouterAuth{Type: credentials.AuthTypeEnv, Env: "STRICT_RATE_A"},
		Models: []credentials.RouterProviderModel{{Model: "strict", Upstream: "strict-wire"}},
		Limits: &credentials.RouterLimits{Rates: []credentials.RouterRate{{Unit: "tokens", Per: "minute", Limit: 850}}},
	}}
	doc.Links = []credentials.RouterLink{{ID: "strict", Models: []string{"strict"}, Model: "strict", Route: []routepolicy.Card{{Provider: "a"}}, Attempts: 1}}
	if _, err := credentials.WriteRouter(filepath.Join(root, "router.json"), doc); err != nil {
		t.Fatal(err)
	}
	view, err := routerView(cfg, root, hotCatalog())
	if err != nil {
		t.Fatal(err)
	}
	runtime := session.NewRuntime(view)
	st, err := openFixtureStore(t, filepath.Join(root, "router.db"))
	if err != nil {
		t.Fatal(err)
	}
	q := store.NewCompletionQueue(st)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = q.Shutdown(ctx)
		_ = q.Shutdown(context.Background())
		_ = st.Close()
	})
	d, err := newRoutingDispatcher(cfg, st, q, bytes.Repeat([]byte("s"), 32), runtime, seams{
		resolveCredential: func(_ context.Context, ref credentials.Ref) (string, error) { return "KEY-" + ref.Env, nil },
		roundTrip: hotRoundTripFunc(func(*http.Request) (*http.Response, error) {
			mu.Lock()
			calls++
			mu.Unlock()
			return hotResponse(200, `{"choices":[{"index":0,"message":{"role":"assistant","content":"OK"},"finish_reason":"stop"}],"usage":{"prompt_tokens":800,"completion_tokens":100,"prompt_cache_hit_tokens":0}}`), nil
		}),
		newRequestID: func() (string, error) { return "00000000000000000000000000000001", nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	d.capacityWaitBudget = 50 * time.Millisecond
	a := strictselection.NewAuthority()
	pair, err := a.Register("opencode-1", "/workspace")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.SetSelection(pair.Scope.ID, 0, "strict", "a", "strict", runtime.Load()); err != nil {
		t.Fatal(err)
	}

	rc := configured.RequestContext{EndpointID: "strict", Resource: "chat", Protocol: protocol.OpenAIChat}
	// A zero-usage rate window admits one oversized first request by design, so
	// seed a real prior token use before proving the estimate is enforced.
	probe, err := runtime.Capacity().TryAcquire(capacity.Holder{Session: "fixture", Route: "strict"}, capacity.Want{Provider: "a", Model: "strict", Tokens: 1})
	if err != nil || probe == nil {
		t.Fatalf("strict rate fixture did not install the 850-token provider limit: %+v %v", view.Graph().CapacityConfig(), err)
	}
	probe.Dispatched()
	probe.Finish(capacity.Finish{})
	// A large real body must not enter as the old one-token placeholder.
	largeBody := json.RawMessage(`{"model":"strict","messages":[{"role":"user","content":"` + strings.Repeat("x", 4000) + `"}]}`)
	validated, err := gateway.ValidateRequest(largeBody)
	if err != nil {
		t.Fatal(err)
	}
	fixtureHash, err := session.IdentifyEndpoint(http.Header{"X-Opencode-Session": {"strict-session"}}, "strict", d.secret)
	if err != nil {
		t.Fatal(err)
	}
	fixtureRoute, err := view.Graph().Route("strict", "a")
	if err != nil {
		t.Fatal(err)
	}
	fixtureBody, err := gateway.ValidateSelectedRequest(validated, fixtureRoute)
	if err != nil {
		t.Fatal(err)
	}
	fixtureSel, fixtureRelease, err := d.router.StrictSelection(fixtureHash, fixtureRoute, validated, gateway.SelectedRequest{Body: fixtureBody}, nil)
	if err != nil {
		t.Fatal(err)
	}
	fixtureRelease()
	if fixtureSel.EstimatedTokens() <= 850 {
		t.Fatalf("strict estimate did not use the real body: %d for %d bytes", fixtureSel.EstimatedTokens(), len(validated.Body))
	}
	large, err := a.Claim(context.Background(), pair.Capability, strictselection.ClaimInput{Session: "strict-session", HumanRoot: "prompt-large", Endpoint: "strict", Model: "strict"}, d)
	if err != nil {
		t.Fatal(err)
	}
	recorder := httptest.NewRecorder()
	err = d.DispatchStrict(context.Background(), recorder, rc, sessionHeader("strict-session"), largeBody, a, large.Handle)
	if err == nil || recorder.Code != http.StatusTooManyRequests || !strings.Contains(recorder.Body.String(), "provider_capacity_full") {
		t.Fatalf("large strict body admission = %v, status=%d body=%s", err, recorder.Code, recorder.Body.String())
	}
	if _, err := a.ResolveHandle(large.Handle); err == nil {
		t.Fatal("rate-rejected binding stayed active")
	}
	if _, err := a.Claim(context.Background(), pair.Capability, strictselection.ClaimInput{Session: "strict-session", HumanRoot: "prompt-large", Endpoint: "strict", Model: "strict"}, d); strictErrorCode(err) != strictselection.CodeBindingTerminal {
		t.Fatalf("rate-rejected root re-claim err = %v", err)
	}
	mu.Lock()
	if calls != 0 {
		t.Fatalf("rate-rejected strict body was sent %d times", calls)
	}
	mu.Unlock()

	// A complete relay observation settles the estimate as the real prompt +
	// output count and records the session's prompt/body ratio.
	smallBody := json.RawMessage(`{"model":"strict","messages":[{"role":"user","content":"settle this synthetic strict body"}]}`)
	settled, err := a.Claim(context.Background(), pair.Capability, strictselection.ClaimInput{Session: "strict-session", HumanRoot: "prompt-settled", Endpoint: "strict", Model: "strict"}, d)
	if err != nil {
		t.Fatal(err)
	}
	recorder = httptest.NewRecorder()
	if err := d.DispatchStrict(context.Background(), recorder, rc, sessionHeader("strict-session"), smallBody, a, settled.Handle); err != nil || recorder.Code != http.StatusOK {
		t.Fatalf("usage-settling strict dispatch = %v, status=%d body=%s", err, recorder.Code, recorder.Body.String())
	}
	hash, err := session.IdentifyEndpoint(http.Header{"X-Opencode-Session": {"strict-session"}}, "strict", d.secret)
	if err != nil {
		t.Fatal(err)
	}
	ticket, fullErr := runtime.Capacity().TryAcquire(capacity.Holder{Session: hash, Route: "strict"}, capacity.Want{Provider: "a", Model: "strict", Tokens: 1})
	if ticket != nil || fullErr == nil {
		if ticket != nil {
			ticket.Finish(capacity.Finish{})
		}
		t.Fatalf("settled usage did not keep the token window occupied: ticket=%v err=%v", ticket != nil, fullErr)
	}
	// The recorded prompt/body ratio makes the same real body estimate far
	// above the remaining budget; the continuation is refused before a send.
	recorder = httptest.NewRecorder()
	err = d.DispatchStrict(context.Background(), recorder, rc, sessionHeader("strict-session"), smallBody, a, settled.Handle)
	if err == nil || recorder.Code != http.StatusTooManyRequests || !strings.Contains(recorder.Body.String(), "provider_capacity_full") {
		t.Fatalf("post-settlement strict budget = %v, status=%d body=%s", err, recorder.Code, recorder.Body.String())
	}
	mu.Lock()
	defer mu.Unlock()
	if calls != 1 {
		t.Fatalf("strict budget rejection sent again: %d calls", calls)
	}
}

func TestStrictQueueTerminalsFailTheAuthenticatedBinding(t *testing.T) {
	const dataToken = "data-token"
	newFixture := func(t *testing.T) (*Dispatcher, *strictselection.Authority, strictselection.ScopeRevision, strictselection.ClaimResult, *dataHandler, *session.Runtime, *int, *sync.Mutex) {
		t.Helper()
		calls := 0
		var mu sync.Mutex
		d, _, _, _, runtime := hotHarnessRT(t, seams{
			resolveCredential: func(_ context.Context, ref credentials.Ref) (string, error) { return "KEY-" + ref.Env, nil },
			roundTrip: hotRoundTripFunc(func(*http.Request) (*http.Response, error) {
				mu.Lock()
				calls++
				mu.Unlock()
				return hotResponse(200, hotOK), nil
			}),
		})
		a := strictselection.NewAuthority()
		pair, err := a.Register("opencode-1", "/workspace")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := a.SetSelection(pair.Scope.ID, 0, "deepseek", "a", "deepseek", runtime.Load()); err != nil {
			t.Fatal(err)
		}
		claimed := strictClaim(t, a, pair, "prompt-queue", d)
		h := &dataHandler{runtime: runtime, hostPort: "127.0.0.1:8787", token: dataToken, dispatcher: d, limiter: gateway.NewLimiter(1), strict: a}
		return d, a, pair, claimed, h, runtime, &calls, &mu
	}
	request := func(h *dataHandler, handle string, ctx context.Context) (*httptest.ResponseRecorder, *chan struct{}) {
		req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8787/v1/chat/completions", strings.NewReader(string(strictTestBody())))
		req.RequestURI = "/v1/chat/completions"
		if ctx != nil {
			req = req.WithContext(ctx)
		}
		req.Header.Set("Authorization", "Bearer "+dataToken)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Opencode-Session", "strict-session")
		req.Header.Set("X-ModelRouter-Strict-Handle", handle)
		rec := httptest.NewRecorder()
		done := make(chan struct{})
		go func() {
			defer close(done)
			h.ServeHTTP(rec, req)
		}()
		return rec, &done
	}
	assertTerminal := func(t *testing.T, a *strictselection.Authority, pair strictselection.ScopeRevision, claimed strictselection.ClaimResult, d *Dispatcher) {
		t.Helper()
		if _, err := a.ResolveHandle(claimed.Handle); err == nil {
			t.Fatal("queue terminal left the strict binding active")
		}
		if _, err := a.Claim(context.Background(), pair.Capability, strictselection.ClaimInput{Session: "strict-session", HumanRoot: "prompt-queue", Endpoint: "deepseek", Model: "deepseek"}, d); strictErrorCode(err) != strictselection.CodeBindingTerminal {
			t.Fatalf("queue terminal root re-claim err = %v", err)
		}
	}

	t.Run("unauthenticated-cannot-fail", func(t *testing.T) {
		_, a, _, claimed, h, _, _, _ := newFixture(t)
		req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8787/v1/chat/completions", strings.NewReader(string(strictTestBody())))
		req.RequestURI = "/v1/chat/completions"
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-ModelRouter-Strict-Handle", claimed.Handle)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("unauthenticated strict status = %d", rec.Code)
		}
		if _, err := a.ResolveHandle(claimed.Handle); err != nil {
			t.Fatalf("unauthenticated request failed the binding: %v", err)
		}
	})

	t.Run("wait-timeout", func(t *testing.T) {
		d, a, pair, claimed, h, _, calls, mu := newFixture(t)
		h.queueWait = 25 * time.Millisecond
		if !h.limiter.TryAcquire() {
			t.Fatal("could not occupy the global slot")
		}
		rec, done := request(h, claimed.Handle, nil)
		<-*done
		if rec.Code != http.StatusTooManyRequests || !strings.Contains(rec.Body.String(), "router_busy") {
			t.Fatalf("queue timeout = %d %s", rec.Code, rec.Body.String())
		}
		assertTerminal(t, a, pair, claimed, d)
		h.limiter.Release()
		rec, done = request(h, claimed.Handle, nil)
		<-*done
		if rec.Code != http.StatusConflict {
			t.Fatalf("terminal handle after timeout = %d %s", rec.Code, rec.Body.String())
		}
		mu.Lock()
		defer mu.Unlock()
		if *calls != 0 {
			t.Fatalf("queue timeout sent %d upstream requests", *calls)
		}
	})

	t.Run("client-cancel", func(t *testing.T) {
		d, a, pair, claimed, h, _, calls, mu := newFixture(t)
		h.queueWait = 5 * time.Second
		if !h.limiter.TryAcquire() {
			t.Fatal("could not occupy the global slot")
		}
		ctx, cancel := context.WithCancel(context.Background())
		rec, done := request(h, claimed.Handle, ctx)
		waitLimiterQueued(t, h, 1)
		cancel()
		<-*done
		_ = rec
		assertTerminal(t, a, pair, claimed, d)
		h.limiter.Release()
		rec, done = request(h, claimed.Handle, nil)
		<-*done
		if rec.Code != http.StatusConflict {
			t.Fatalf("terminal handle after cancel = %d %s", rec.Code, rec.Body.String())
		}
		mu.Lock()
		defer mu.Unlock()
		if *calls != 0 {
			t.Fatalf("queue cancellation sent %d upstream requests", *calls)
		}
	})

	t.Run("queue-full", func(t *testing.T) {
		d, a, pair, claimed, h, _, calls, mu := newFixture(t)
		if !h.limiter.TryAcquire() {
			t.Fatal("could not occupy the global slot")
		}
		queued := make([]*queuedChatRequest, 0, gateway.MaxQueuedRequests)
		for i := 0; i < gateway.MaxQueuedRequests; i++ {
			queued = append(queued, startQueuedChat(h, dataToken))
		}
		t.Cleanup(func() { joinQueued(t, h, queued...) })
		waitLimiterQueued(t, h, gateway.MaxQueuedRequests)
		rec, done := request(h, claimed.Handle, nil)
		<-*done
		if rec.Code != http.StatusTooManyRequests || !strings.Contains(rec.Body.String(), "router_busy") {
			t.Fatalf("queue full = %d %s", rec.Code, rec.Body.String())
		}
		assertTerminal(t, a, pair, claimed, d)
		joinQueued(t, h, queued...)
		rec, done = request(h, claimed.Handle, nil)
		<-*done
		if rec.Code != http.StatusConflict {
			t.Fatalf("terminal handle after queue full = %d %s", rec.Code, rec.Body.String())
		}
		mu.Lock()
		defer mu.Unlock()
		if *calls != 0 {
			t.Fatalf("queue full sent %d upstream requests", *calls)
		}
	})
}

func TestStrictDispatchSupportsResponsesPrimaryHTTP(t *testing.T) {
	var upstreamBody string
	d, _, _, _, runtime := hotHarnessRT(t, seams{
		resolveCredential: func(_ context.Context, ref credentials.Ref) (string, error) { return "KEY-" + ref.Env, nil },
		roundTrip: hotRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			raw, _ := io.ReadAll(r.Body)
			upstreamBody = string(raw)
			return hotResponse(200, hotOK), nil
		}),
	})
	a := strictselection.NewAuthority()
	pair, err := a.Register("opencode-1", "/workspace")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.SetSelection(pair.Scope.ID, 0, "deepseek", "a", "deepseek", runtime.Load()); err != nil {
		t.Fatal(err)
	}
	claimed := strictClaim(t, a, pair, "prompt-1", d)
	recorder := httptest.NewRecorder()
	body := json.RawMessage(`{"model":"deepseek","input":"synthetic responses prompt","include":[]}`)
	rc := configured.RequestContext{EndpointID: "deepseek", Resource: "openai-responses", Protocol: protocol.OpenAIResponses}
	if err := d.DispatchStrict(context.Background(), recorder, rc, http.Header{}, body, a, claimed.Handle); err != nil {
		t.Fatal(err)
	}
	if recorder.Code != 200 || !strings.Contains(recorder.Body.String(), "\"response\"") {
		t.Fatalf("responses strict response = %d %s", recorder.Code, recorder.Body.String())
	}
	if !strings.Contains(upstreamBody, `"model":"model-a"`) {
		t.Fatalf("upstream body did not freeze account A: %s", upstreamBody)
	}
	if strings.Contains(upstreamBody, "synthetic-key") || strings.Contains(upstreamBody, "Bearer") {
		t.Fatalf("upstream body leaked credential: %s", upstreamBody)
	}
}
