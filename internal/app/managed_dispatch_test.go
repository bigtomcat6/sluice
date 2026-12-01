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
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"sluice/internal/catalog"
	"sluice/internal/config"
	"sluice/internal/configured"
	"sluice/internal/credentials"
	"sluice/internal/gateway"
	"sluice/internal/managedselection"
	"sluice/internal/protocol"
	"sluice/internal/ratelimit"
	"sluice/internal/session"
	"sluice/internal/store"
)

type managedNoopFreezer struct{}

func (managedNoopFreezer) Freeze(context.Context, managedselection.Target) (managedselection.Frozen, error) {
	return managedselection.Frozen{}, errors.New("freeze is not used by a subscription claim")
}

func managedTestTarget(runtime *session.Runtime) managedselection.Target {
	return managedselection.Target{
		Kind: managedselection.TargetAPI, Endpoint: "deepseek", Provider: "a", Model: "deepseek-v4.1-flash",
		ConfigRevision: runtime.Load().Revision(),
	}
}

func managedTestValidator(runtime *session.Runtime) func(managedselection.Target) error {
	return func(target managedselection.Target) error {
		view := runtime.Load()
		if view == nil || view.Graph() == nil || view.Revision() != target.ConfigRevision {
			return &managedselection.Error{Code: managedselection.CodeTargetUnavailable}
		}
		if _, err := view.Graph().RouteTarget(target.Endpoint, target.Provider, target.Model); err != nil {
			return &managedselection.Error{Code: managedselection.CodeTargetUnsupported}
		}
		tree, err := view.Graph().ExecutionTree(target.Endpoint, time.Now())
		if err != nil || tree.HasAllocation {
			return &managedselection.Error{Code: managedselection.CodeManagedAllocationUnsupported}
		}
		return nil
	}
}

func managedTestSetup(t *testing.T, d *Dispatcher, runtime *session.Runtime) (*managedselection.Authority, managedselection.PairResult, managedselection.Target) {
	t.Helper()
	return managedTestSetupFor(t, d, runtime, managedTestTarget(runtime))
}

func managedTestSetupFor(t *testing.T, d *Dispatcher, runtime *session.Runtime, target managedselection.Target) (*managedselection.Authority, managedselection.PairResult, managedselection.Target) {
	t.Helper()
	authority := managedselection.NewAuthority()
	pair, err := authority.Pair("opencode-1", "/workspace/project", "1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := authority.SetSelection(pair.Scope.ScopeID, "0", target, managedTestValidator(runtime)); err != nil {
		t.Fatal(err)
	}
	return authority, pair, target
}

func managedClaimAndPermit(t *testing.T, d *Dispatcher, authority *managedselection.Authority, pair managedselection.PairResult, root string) (managedselection.ClaimResponse, managedselection.SendPermitResponse) {
	t.Helper()
	claim, err := authority.Claim(context.Background(), pair.Capability, managedselection.ClaimRequest{
		SelectionRevision: "1", Session: "managed-session", Affinity: "affinity", HumanRoot: root,
	}, managedFreezer{d})
	if err != nil {
		t.Fatal(err)
	}
	permit, err := authority.Permit(pair.Capability, managedselection.SendPermitRequest{
		BindingID: claim.BindingID, RequestID: "request-" + root,
	}, "http://127.0.0.1:8787")
	if err != nil {
		t.Fatal(err)
	}
	return claim, permit
}

func managedConsume(t *testing.T, authority *managedselection.Authority, receipt string) managedselection.Frozen {
	t.Helper()
	frozen, err := authority.ConsumeReceipt(receipt)
	if err != nil {
		t.Fatal(err)
	}
	return frozen
}

var managedBody = json.RawMessage(`{"model":"deepseek","messages":[{"role":"user","content":"synthetic managed prompt"}]}`)

// managedResponsesBody is the portable Responses shape a managed API consumer
// sends: text, function-call history and function tools. The legal JSON null
// inside the tool arguments must survive the ordinary codec unchanged.
var managedResponsesBody = json.RawMessage(`{"model":"deepseek","input":[
 {"type":"message","role":"user","content":[{"type":"input_text","text":"synthetic managed prompt"}]},
 {"type":"function_call","call_id":"call_1","name":"lookup","arguments":"{\"q\":null,\"n\":1}"},
 {"type":"function_call_output","call_id":"call_1","output":"result"},
 {"type":"message","role":"user","content":[{"type":"input_text","text":"continue"}]}
],"tools":[{"type":"function","name":"lookup","description":"Lookup a value","parameters":{"type":"object","properties":{"q":{"type":"string"}}}}],"stream":false}`)

var managedResponsesRC = configured.RequestContext{
	EndpointID: "managed", Resource: string(protocol.OpenAIResponses), Protocol: protocol.OpenAIResponses,
}

func managedDispatch(d *Dispatcher, authority *managedselection.Authority, frozen managedselection.Frozen, body json.RawMessage) *httptest.ResponseRecorder {
	return managedDispatchRC(d, authority, frozen, hotRC, body)
}

func managedDispatchRC(d *Dispatcher, authority *managedselection.Authority, frozen managedselection.Frozen, rc configured.RequestContext, body json.RawMessage) *httptest.ResponseRecorder {
	recorder := httptest.NewRecorder()
	_ = d.DispatchManaged(context.Background(), recorder, rc,
		http.Header{"X-Session-Id": {"managed-session"}}, body, frozen, authority)
	return recorder
}

func TestManagedFreezeRejectsReachableAllocation(t *testing.T) {
	fixture := newAllocationControlFixture(t, nil)
	cfg, err := config.ParseLoaded([]byte(c1Server))
	if err != nil {
		t.Fatal(err)
	}
	queue := store.NewCompletionQueue(fixture.store)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = queue.Shutdown(ctx)
		_ = queue.Shutdown(context.Background())
	})
	d, err := newRoutingDispatcher(cfg, fixture.store, queue, bytes.Repeat([]byte("s"), 32), fixture.runtime, seams{
		resolveCredential: func(context.Context, credentials.Ref) (string, error) { return "synthetic-key", nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	target := managedselection.Target{
		Kind: managedselection.TargetAPI, Endpoint: "alpha", Provider: "a", Model: "m1",
		ConfigRevision: fixture.runtime.Load().Revision(),
	}
	if _, err := d.FreezeManaged(context.Background(), target); err == nil {
		t.Fatal("an allocation target was frozen")
	} else if code := codeOfManagedError(err); code != managedselection.CodeManagedAllocationUnsupported {
		t.Fatalf("allocation freeze code = %q (%v)", code, err)
	}
}

func codeOfManagedError(err error) string {
	var managed *managedselection.Error
	if errors.As(err, &managed) {
		return managed.Code
	}
	return ""
}

func TestManagedDispatchUsesOrdinaryDurablePipeline(t *testing.T) {
	var calls int
	var auths []string
	var mu sync.Mutex
	d, st, q, _, runtime := hotHarnessRT(t, seams{
		resolveCredential: func(_ context.Context, ref credentials.Ref) (string, error) { return "KEY-" + ref.Env, nil },
		roundTrip: hotRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			mu.Lock()
			calls++
			auths = append(auths, r.Header.Get("Authorization"))
			mu.Unlock()
			return hotResponse(200, hotOK), nil
		}),
	})
	authority, pair, _ := managedTestSetup(t, d, runtime)
	_, permit := managedClaimAndPermit(t, d, authority, pair, "root-1")
	frozen := managedConsume(t, authority, permit.Receipt)
	recorder := managedDispatch(d, authority, frozen, managedBody)
	if recorder.Code != 200 || !strings.Contains(recorder.Body.String(), "OK") {
		t.Fatalf("managed response = %d %s", recorder.Code, recorder.Body.String())
	}
	hotShutdown(t, q, false)
	mu.Lock()
	defer mu.Unlock()
	if calls != 1 || len(auths) != 1 || auths[0] != "Bearer KEY-HOT_TEST_A" {
		t.Fatalf("upstream calls=%d auth=%v", calls, auths)
	}
	record := hotRecord(t, st, 1)
	if record.ProviderID != "a" || record.Status != "completed" || record.ConfigRevision != runtime.Load().Revision() {
		t.Fatalf("durable request = %+v", record)
	}
	attempts, err := st.ReadAttempts(context.Background(), record.RequestID)
	if err != nil || len(attempts) != 1 {
		t.Fatalf("attempts = %v err=%v", attempts, err)
	}
	if attempts[0].Provider != "a" || attempts[0].Status != "completed" || attempts[0].DispatchStarted == nil || !*attempts[0].DispatchStarted {
		t.Fatalf("attempt = %+v", attempts[0])
	}
	if attempts[0].UsageState == nil || *attempts[0].UsageState != "complete" || attempts[0].PromptTokens == nil || *attempts[0].PromptTokens != 10 {
		t.Fatalf("usage = %+v", attempts[0])
	}
}

func TestManagedDispatchAcceptsPublicModelSelector(t *testing.T) {
	var calls int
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
	authority, pair, _ := managedTestSetup(t, d, runtime)
	_, permit := managedClaimAndPermit(t, d, authority, pair, "root-public-model")
	frozen := managedConsume(t, authority, permit.Receipt)
	body := json.RawMessage(`{"model":"deepseek-v4.1-flash","messages":[{"role":"user","content":"synthetic managed prompt"}]}`)
	recorder := managedDispatch(d, authority, frozen, body)
	if recorder.Code != 200 {
		t.Fatalf("public model selector = %d %s", recorder.Code, recorder.Body.String())
	}
	mu.Lock()
	defer mu.Unlock()
	if calls != 1 {
		t.Fatalf("public model selector sends = %d", calls)
	}
}

func TestManagedDispatchNeverFallsBackAfterRealFailure(t *testing.T) {
	var calls int
	var mu sync.Mutex
	d, _, _, _, runtime := hotHarnessRT(t, seams{
		resolveCredential: func(_ context.Context, ref credentials.Ref) (string, error) { return "KEY-" + ref.Env, nil },
		roundTrip: hotRoundTripFunc(func(*http.Request) (*http.Response, error) {
			mu.Lock()
			calls++
			mu.Unlock()
			return hotResponse(500, `{"error":{"message":"synthetic"}}`), nil
		}),
	})
	authority, pair, _ := managedTestSetup(t, d, runtime)
	_, permit := managedClaimAndPermit(t, d, authority, pair, "root-failure")
	frozen := managedConsume(t, authority, permit.Receipt)
	recorder := managedDispatch(d, authority, frozen, managedBody)
	if recorder.Code < 400 {
		t.Fatalf("failure response = %d %s", recorder.Code, recorder.Body.String())
	}
	mu.Lock()
	defer mu.Unlock()
	if calls != 1 {
		t.Fatalf("a managed failure must not try another candidate: calls=%d", calls)
	}
}

func TestManagedDispatchRejectsCoolingWithoutN1Bypass(t *testing.T) {
	var calls int
	var mu sync.Mutex
	d, _, _, _, runtime := hotHarnessRT(t, seams{
		resolveCredential: func(_ context.Context, ref credentials.Ref) (string, error) { return "KEY-" + ref.Env, nil },
		roundTrip: hotRoundTripFunc(func(*http.Request) (*http.Response, error) {
			mu.Lock()
			calls++
			mu.Unlock()
			return hotResponse(429, `{"error":{"message":"rate limited"}}`), nil
		}),
	})
	authority, pair, _ := managedTestSetup(t, d, runtime)
	_, first := managedClaimAndPermit(t, d, authority, pair, "root-cooling-1")
	recorder := managedDispatch(d, authority, managedConsume(t, authority, first.Receipt), managedBody)
	if recorder.Code != http.StatusTooManyRequests {
		t.Fatalf("first 429 response = %d %s", recorder.Code, recorder.Body.String())
	}
	// A new managed turn must not take the ordinary N=1 no-health bypass.
	_, second := managedClaimAndPermit(t, d, authority, pair, "root-cooling-2")
	recorder = managedDispatch(d, authority, managedConsume(t, authority, second.Receipt), managedBody)
	if recorder.Code != http.StatusServiceUnavailable {
		t.Fatalf("cooling response = %d %s", recorder.Code, recorder.Body.String())
	}
	mu.Lock()
	defer mu.Unlock()
	if calls != 1 {
		t.Fatalf("cooling must be a zero-send terminal: calls=%d", calls)
	}
}

func TestManagedDispatchRevokeAfterConsumeIsZeroSend(t *testing.T) {
	var calls int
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
	authority, pair, _ := managedTestSetup(t, d, runtime)
	_, permit := managedClaimAndPermit(t, d, authority, pair, "root-revoke")
	frozen := managedConsume(t, authority, permit.Receipt)
	if err := authority.Revoke(pair.Scope.ScopeID); err != nil {
		t.Fatal(err)
	}
	recorder := managedDispatch(d, authority, frozen, managedBody)
	if recorder.Code != http.StatusGone && recorder.Code != http.StatusServiceUnavailable {
		t.Fatalf("revoked response = %d %s", recorder.Code, recorder.Body.String())
	}
	mu.Lock()
	defer mu.Unlock()
	if calls != 0 {
		t.Fatalf("a revoked binding sent %d times", calls)
	}
}

func TestManagedDispatchFrozenConfigRevisionIsEquality(t *testing.T) {
	var calls int
	d, _, _, _, runtime := hotHarnessRT(t, seams{
		resolveCredential: func(_ context.Context, ref credentials.Ref) (string, error) { return "KEY-" + ref.Env, nil },
		roundTrip: hotRoundTripFunc(func(*http.Request) (*http.Response, error) {
			calls++
			return hotResponse(200, hotOK), nil
		}),
	})
	authority, pair, _ := managedTestSetup(t, d, runtime)
	_, permit := managedClaimAndPermit(t, d, authority, pair, "root-config")
	frozen := managedConsume(t, authority, permit.Receipt)
	frozen.ConfigRevision = strings.Repeat("b", 64)
	recorder := managedDispatch(d, authority, frozen, managedBody)
	if recorder.Code != http.StatusServiceUnavailable {
		t.Fatalf("config mismatch response = %d %s", recorder.Code, recorder.Body.String())
	}
	if calls != 0 {
		t.Fatalf("config mismatch sent %d times", calls)
	}
}

func TestManagedDispatchUsesSharedCapacityWithoutBypass(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	var calls int
	var mu sync.Mutex
	var d *Dispatcher
	d, runtime, _ := rateLimitOfficialDispatcher(t, func(doc *credentials.RouterDocument, _ string) {
		one := 1
		for i := range doc.Providers {
			if doc.Providers[i].ID != "fake" {
				continue
			}
			for j := range doc.Providers[i].Models {
				doc.Providers[i].Models[j].Limits = &credentials.RouterLimits{Concurrency: &one}
				break
			}
		}
	}, func(s *seams) {
		s.capacityWaitBudget = 150 * time.Millisecond
		s.roundTrip = roundTripFunc(func(*http.Request) (*http.Response, error) {
			mu.Lock()
			calls++
			mu.Unlock()
			once.Do(func() {
				close(entered)
				<-release
			})
			return hotResponse(200, hotOK), nil
		})
	})
	route, err := runtime.Load().Graph().Route("build", "fake")
	if err != nil {
		t.Fatal(err)
	}
	authority := managedselection.NewAuthority()
	pair, err := authority.Pair("opencode-capacity", "/workspace/capacity", "1")
	if err != nil {
		t.Fatal(err)
	}
	target := managedselection.Target{
		Kind: managedselection.TargetAPI, Endpoint: "build", Provider: "fake", Model: route.ModelID,
		ConfigRevision: runtime.Load().Revision(),
	}
	if _, err := authority.SetSelection(pair.Scope.ScopeID, "0", target, func(managedselection.Target) error { return nil }); err != nil {
		t.Fatal(err)
	}
	claim := func(root string) managedselection.Frozen {
		claimed, err := authority.Claim(context.Background(), pair.Capability, managedselection.ClaimRequest{
			SelectionRevision: "1", Session: "managed-" + root, Affinity: "affinity", HumanRoot: root,
		}, managedFreezer{d})
		if err != nil {
			t.Fatal(err)
		}
		permit, err := authority.Permit(pair.Capability, managedselection.SendPermitRequest{BindingID: claimed.BindingID, RequestID: "request-" + root}, "http://127.0.0.1:8787")
		if err != nil {
			t.Fatal(err)
		}
		return managedConsume(t, authority, permit.Receipt)
	}
	body := json.RawMessage(`{"model":"build","messages":[{"role":"user","content":"synthetic capacity"}]}`)
	firstDone := make(chan error, 1)
	go func() {
		recorder := httptest.NewRecorder()
		firstDone <- d.DispatchManaged(context.Background(), recorder, configured.RequestContext{EndpointID: "build", Resource: "chat", Protocol: protocol.OpenAIChat},
			http.Header{"X-Session-Id": {"managed-capacity-1"}}, body, claim("root-capacity-1"), authority)
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the first managed request did not reach the upstream")
	}
	// The second logical request targets the same single-slot provider. It must
	// wait inside the shared budget and then return the ordinary capacity terminal
	// without a send or an N=1 health/capacity bypass.
	second := httptest.NewRecorder()
	err = d.DispatchManaged(context.Background(), second, configured.RequestContext{EndpointID: "build", Resource: "chat", Protocol: protocol.OpenAIChat},
		http.Header{"X-Session-Id": {"managed-capacity-2"}}, body, claim("root-capacity-2"), authority)
	if second.Code != http.StatusTooManyRequests {
		t.Fatalf("second capacity response = %d %s err=%v", second.Code, second.Body.String(), err)
	}
	mu.Lock()
	if calls != 1 {
		mu.Unlock()
		t.Fatalf("capacity-full request sent: calls=%d", calls)
	}
	mu.Unlock()
	close(release)
	if err := <-firstDone; err != nil {
		t.Fatal(err)
	}
}

func TestManagedDispatchObservesRateLimitsUnderFrozenRevision(t *testing.T) {
	var captured *http.Request
	var d *Dispatcher
	d, runtime, _ := rateLimitOfficialDispatcher(t, nil, func(s *seams) {
		s.roundTrip = roundTripFunc(func(r *http.Request) (*http.Response, error) {
			captured = r
			resp := hotResponse(200, hotOK)
			addRateLimitHeaders(resp.Header)
			return resp, nil
		})
	})
	route, err := runtime.Load().Graph().Route("build", "fake")
	if err != nil {
		t.Fatal(err)
	}
	authority := managedselection.NewAuthority()
	pair, err := authority.Pair("opencode-1", "/workspace/project", "1")
	if err != nil {
		t.Fatal(err)
	}
	target := managedselection.Target{
		Kind: managedselection.TargetAPI, Endpoint: "build", Provider: "fake", Model: route.ModelID,
		ConfigRevision: runtime.Load().Revision(),
	}
	if _, err := authority.SetSelection(pair.Scope.ScopeID, "0", target, func(managedselection.Target) error { return nil }); err != nil {
		t.Fatal(err)
	}
	claim, err := authority.Claim(context.Background(), pair.Capability, managedselection.ClaimRequest{
		SelectionRevision: "1", Session: "managed-rate", Affinity: "affinity", HumanRoot: "root-rate",
	}, managedFreezer{d})
	if err != nil {
		t.Fatal(err)
	}
	permit, err := authority.Permit(pair.Capability, managedselection.SendPermitRequest{BindingID: claim.BindingID, RequestID: "request-rate"}, "http://127.0.0.1:8787")
	if err != nil {
		t.Fatal(err)
	}
	frozen := managedConsume(t, authority, permit.Receipt)
	recorder := httptest.NewRecorder()
	if err := d.DispatchManaged(context.Background(), recorder, configured.RequestContext{EndpointID: "build", Resource: "chat", Protocol: protocol.OpenAIChat},
		http.Header{"X-Session-Id": {"managed-rate"}}, strictOfficialBody(), frozen, authority); err != nil || recorder.Code != http.StatusOK {
		t.Fatalf("managed rate dispatch = %v status=%d body=%s", err, recorder.Code, recorder.Body.String())
	}
	if captured == nil {
		t.Fatal("no upstream request was captured")
	}
	observation := ratelimit.Target{Revision: frozen.ConfigRevision, ProviderID: route.ProviderID, UpstreamModel: route.UpstreamModel}
	if _, ok := d.runtime.RateLimits().Snapshot(observation, captured, d.now().UTC()); !ok {
		t.Fatal("managed dispatch did not record the frozen-revision rate observation")
	}
}

func TestManagedDispatchAppliesSharedMediaPolicy(t *testing.T) {
	for _, tc := range []struct {
		name       string
		media      bool
		allow      bool
		wantStatus int
		wantSend   bool
		wantCode   string
	}{
		{name: "text stays dispatchable", media: false, allow: false, wantStatus: http.StatusOK, wantSend: true},
		{name: "media is denied by default", media: true, allow: false, wantStatus: http.StatusBadRequest, wantCode: "privacy_blocked"},
		{name: "explicit media permission allows", media: true, allow: true, wantStatus: http.StatusOK, wantSend: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls int
			var sentBody string
			d, _, _, _, runtime := hotMediaHarnessRT(t, seams{
				roundTrip: hotRoundTripFunc(func(r *http.Request) (*http.Response, error) {
					calls++
					raw, _ := io.ReadAll(r.Body)
					sentBody = string(raw)
					return hotResponse(200, hotOK), nil
				}),
			})
			mediaAppPrivacy(t, d, false, tc.allow, nil)
			authority, pair, _ := managedTestSetup(t, d, runtime)
			_, permit := managedClaimAndPermit(t, d, authority, pair, "root-media")
			frozen := managedConsume(t, authority, permit.Receipt)
			recorder := httptest.NewRecorder()
			err := d.DispatchManaged(context.Background(), recorder, hotRC,
				http.Header{"X-Session-Id": {"managed-session"}}, strictMediaBody("deepseek", tc.media), frozen, authority)
			if tc.wantSend {
				if err != nil || recorder.Code != tc.wantStatus || calls != 1 {
					t.Fatalf("managed media dispatch = %v status=%d calls=%d body=%s", err, recorder.Code, calls, recorder.Body.String())
				}
				if tc.media && !strings.Contains(sentBody, "https://media.example.test/pixel.png") {
					t.Fatalf("permitted media did not reach the frozen target: %s", sentBody)
				}
				return
			}
			var appErr *Error
			if err == nil || !errors.As(err, &appErr) || appErr.Code != tc.wantCode || recorder.Code != tc.wantStatus {
				t.Fatalf("denied media = %v status=%d body=%s", err, recorder.Code, recorder.Body.String())
			}
			if calls != 0 {
				t.Fatalf("denied media reached the upstream %d times", calls)
			}
		})
	}
}

func TestManagedDataEdgeReceiptDispatchUsesResponsesDefault(t *testing.T) {
	var calls int
	var upstreamBody string
	d, _, q, _, runtime := hotHarnessRT(t, seams{
		resolveCredential: func(_ context.Context, ref credentials.Ref) (string, error) { return "KEY-" + ref.Env, nil },
		roundTrip: hotRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			calls++
			raw, _ := io.ReadAll(r.Body)
			upstreamBody = string(raw)
			return hotResponse(200, hotOK), nil
		}),
	})
	authority, pair, _ := managedTestSetup(t, d, runtime)
	_, permit := managedClaimAndPermit(t, d, authority, pair, "root-edge")
	if permit.DataEndpoint != "http://127.0.0.1:8787/v1/responses" {
		t.Fatalf("managed permit endpoint = %q", permit.DataEndpoint)
	}
	handler := &dataHandler{
		runtime: runtime, dispatcher: d, token: "data-token", hostPort: "127.0.0.1:8787",
		limiter: gateway.NewLimiter(8), processCtx: context.Background(), managed: authority,
	}
	request := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(string(managedResponsesBody)))
	request.Host = "127.0.0.1:8787"
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer "+permit.Receipt)
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	if recorder.Code != 200 || !strings.Contains(recorder.Body.String(), `"object":"response"`) || !strings.Contains(recorder.Body.String(), "OK") {
		t.Fatalf("managed data edge = %d %s", recorder.Code, recorder.Body.String())
	}
	if calls != 1 {
		t.Fatalf("managed data edge sends = %d", calls)
	}
	// The frozen provider declares Chat, so the ordinary Responses codec
	// converts once to the provider wire shape; it never enters a Chat client
	// path or a Responses-Chat-Responses round trip.
	if !strings.Contains(upstreamBody, `"messages"`) || strings.Contains(upstreamBody, `"input"`) {
		t.Fatalf("managed Responses did not use the frozen provider protocol: %s", upstreamBody)
	}
	hotShutdown(t, q, false)
	// The same receipt cannot authorize a second logical request.
	request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(string(managedResponsesBody)))
	request.Host = "127.0.0.1:8787"
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer "+permit.Receipt)
	recorder = httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusUnauthorized {
		t.Fatalf("reused receipt = %d %s", recorder.Code, recorder.Body.String())
	}
	if calls != 1 {
		t.Fatalf("a reused receipt sent again: calls=%d", calls)
	}
}

func TestManagedDataAuthConsumesReceiptExactlyOnce(t *testing.T) {
	d, _, _, _, runtime := hotHarnessRT(t, seams{})
	authority, pair, _ := managedTestSetup(t, d, runtime)
	_, permit := managedClaimAndPermit(t, d, authority, pair, "root-auth")
	handler := &dataHandler{token: "data-token", managed: authority}
	rc := managedResponsesRC

	request := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader("{}"))
	request.Header.Set("Authorization", "Bearer "+permit.Receipt)
	frozen, ok := handler.authorizeData(request, rc)
	if !ok || frozen == nil || frozen.BindingID == "" {
		t.Fatalf("receipt auth = %+v %v", frozen, ok)
	}
	request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader("{}"))
	request.Header.Set("Authorization", "Bearer "+permit.Receipt)
	if _, ok := handler.authorizeData(request, rc); ok {
		t.Fatal("a consumed receipt authenticated a second data request")
	}
	// The ordinary data token still works and is not a managed receipt.
	request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader("{}"))
	request.Header.Set("Authorization", "Bearer data-token")
	if frozen, ok := handler.authorizeData(request, rc); !ok || frozen != nil {
		t.Fatalf("ordinary data token = %+v %v", frozen, ok)
	}
	// The control Bearer is a different secret and never authenticates data.
	for _, value := range []string{"control-token", "control-capability"} {
		request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader("{}"))
		request.Header.Set("Authorization", "Bearer "+value)
		if _, ok := handler.authorizeData(request, rc); ok {
			t.Fatalf("control-style Bearer authenticated the data edge: %q", value)
		}
	}
	// A subscription lease/permission never authenticates the data edge.
	authority2 := managedselection.NewAuthority()
	pair2, err := authority2.Pair("opencode-2", "/workspace/sub", "1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := authority2.PublishCatalog(pair2.Capability, "1", "0", []managedselection.Catalog{{
		ConnectionRef: "conn", Label: "ChatGPT", Method: managedselection.MethodBrowser,
		Status: managedselection.CatalogStatusAvailable,
		Models: []managedselection.Model{{ID: "gpt-5.6-luna", Capabilities: []string{}}},
	}}); err != nil {
		t.Fatal(err)
	}
	if _, err := authority2.SetSelection(pair2.Scope.ScopeID, "0", managedselection.Target{Kind: managedselection.TargetSubscription, ConnectionRef: "conn", Model: "gpt-5.6-luna"}, nil); err != nil {
		t.Fatal(err)
	}
	claim2, err := authority2.Claim(context.Background(), pair2.Capability, managedselection.ClaimRequest{SelectionRevision: "1", Session: "s2", Affinity: "a2", HumanRoot: "r2"}, managedNoopFreezer{})
	if err != nil {
		t.Fatal(err)
	}
	subPermit, err := authority2.Permit(pair2.Capability, managedselection.SendPermitRequest{BindingID: claim2.BindingID, RequestID: "request-2"}, "http://127.0.0.1:8787")
	if err != nil {
		t.Fatal(err)
	}
	for _, value := range []string{subPermit.PermissionValidUntil, pair2.Capability} {
		request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader("{}"))
		request.Header.Set("Authorization", "Bearer "+value)
		if _, ok := (&dataHandler{token: "data-token", managed: authority2}).authorizeData(request, rc); ok {
			t.Fatalf("data edge accepted %q", value)
		}
	}
}

func TestManagedDataAuthRejectsUnexpectedPathWithoutConsuming(t *testing.T) {
	d, _, _, _, runtime := hotHarnessRT(t, seams{})
	authority, pair, _ := managedTestSetup(t, d, runtime)
	_, permit := managedClaimAndPermit(t, d, authority, pair, "root-path")
	handler := &dataHandler{token: "data-token", managed: authority}
	messagesRC := configured.RequestContext{Resource: string(protocol.AnthropicMessages), Protocol: protocol.AnthropicMessages}
	request := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader("{}"))
	request.Header.Set("Authorization", "Bearer "+permit.Receipt)
	if _, ok := handler.authorizeData(request, messagesRC); ok {
		t.Fatal("a managed receipt authenticated an unexpected data path")
	}
	// The rejected receipt is not consumed by the unexpected path and still
	// authenticates exactly the managed Responses entry.
	request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader("{}"))
	request.Header.Set("Authorization", "Bearer "+permit.Receipt)
	if _, ok := handler.authorizeData(request, managedResponsesRC); !ok {
		t.Fatal("the receipt should still be available on the managed Responses path")
	}
}

// The legacy Chat entry remains an explicit compatibility edge. It is never a
// fallback from Responses; the permit still advertises the Responses default.
func TestManagedDataEdgeKeepsExplicitChatCompatibility(t *testing.T) {
	var calls int
	d, _, _, _, runtime := hotHarnessRT(t, seams{
		resolveCredential: func(_ context.Context, ref credentials.Ref) (string, error) { return "KEY-" + ref.Env, nil },
		roundTrip: hotRoundTripFunc(func(*http.Request) (*http.Response, error) {
			calls++
			return hotResponse(200, hotOK), nil
		}),
	})
	authority, pair, _ := managedTestSetup(t, d, runtime)
	_, permit := managedClaimAndPermit(t, d, authority, pair, "root-chat-compat")
	handler := &dataHandler{
		runtime: runtime, dispatcher: d, token: "data-token", hostPort: "127.0.0.1:8787",
		limiter: gateway.NewLimiter(8), processCtx: context.Background(), managed: authority,
	}
	request := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(string(managedBody)))
	request.Host = "127.0.0.1:8787"
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer "+permit.Receipt)
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	if recorder.Code != 200 || !strings.Contains(recorder.Body.String(), "OK") {
		t.Fatalf("managed Chat compatibility edge = %d %s", recorder.Code, recorder.Body.String())
	}
	if calls != 1 {
		t.Fatalf("managed Chat compatibility sends = %d", calls)
	}
}

const managedResponsesOK = `{"id":"resp_1","object":"response","created_at":1,"status":"completed","model":"model-a","output":[{"type":"message","id":"msg_1","status":"completed","role":"assistant","content":[{"type":"output_text","text":"OK","annotations":[]}]}],"usage":{"input_tokens":10,"input_tokens_details":{"cached_tokens":3},"output_tokens":2}}`

// managedResponsesHarness builds the same single-runtime shape as hotHarness,
// but the frozen provider declares the Responses protocol. It is the synthetic
// loopback target for exact-protocol managed Responses coverage.
func managedResponsesHarness(t *testing.T, hooks seams) (*Dispatcher, *store.Store, *store.CompletionQueue, *session.Runtime) {
	t.Helper()
	cfg := schema3Config(t, "127.0.0.1:8787", "127.0.0.1:8788", oneEndpoint("deepseek"))
	runtime := testViewFromProviders(t, cfg, []configured.ProviderSpec{{
		ID: "a", Name: "Responses Alpha", API: "openai-responses", BaseURL: "https://a.example.invalid/v1",
		Credential: credentials.Ref{Kind: credentials.KindEnv, Env: "HOT_TEST_A"},
		Models:     map[string]configured.ModelSpec{catalog.PublicModel: {WireModel: "model-a", Limit: config.DeclarationLimit}},
	}}, []configured.AccountMetadata{{
		ID: "a", Provider: "a", AuthType: credentials.AuthTypeEnv,
		Credential: credentials.Ref{Kind: credentials.KindEnv, Env: "HOT_TEST_A"},
	}})
	root := t.TempDir()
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
	if hooks.resolveCredential == nil {
		hooks.resolveCredential = func(context.Context, credentials.Ref) (string, error) { return "synthetic-key", nil }
	}
	if hooks.newRequestID == nil {
		var n atomic.Int64
		hooks.newRequestID = func() (string, error) { return fmt.Sprintf("%032x", n.Add(1)), nil }
	}
	d, err := newRoutingDispatcher(cfg, st, q, bytes.Repeat([]byte("s"), 32), runtime, hooks)
	if err != nil {
		t.Fatal(err)
	}
	return d, st, q, runtime
}

func managedResponsesMediaBody(media bool) json.RawMessage {
	content := `[{"type":"input_text","text":"inspect this"}]`
	if media {
		content = `[{"type":"input_text","text":"inspect this"},{"type":"input_image","image_url":"https://media.example.test/pixel.png"}]`
	}
	return json.RawMessage(`{"model":"deepseek","input":[{"type":"message","role":"user","content":` + content + `}]}`)
}

func TestManagedResponsesDispatchUsesOrdinaryProtocolAndDurablePipeline(t *testing.T) {
	var calls int
	var path, upstreamBody string
	d, st, q, runtime := managedResponsesHarness(t, seams{
		resolveCredential: func(_ context.Context, ref credentials.Ref) (string, error) { return "KEY-" + ref.Env, nil },
		roundTrip: hotRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			calls++
			path = r.URL.Path
			raw, _ := io.ReadAll(r.Body)
			upstreamBody = string(raw)
			return hotResponse(200, managedResponsesOK), nil
		}),
	})
	authority, pair, _ := managedTestSetup(t, d, runtime)
	_, permit := managedClaimAndPermit(t, d, authority, pair, "root-responses")
	if permit.DataEndpoint != "http://127.0.0.1:8787/v1/responses" {
		t.Fatalf("managed Responses permit endpoint = %q", permit.DataEndpoint)
	}
	handler := &dataHandler{
		runtime: runtime, dispatcher: d, token: "data-token", hostPort: "127.0.0.1:8787",
		limiter: gateway.NewLimiter(8), processCtx: context.Background(), managed: authority,
	}
	request := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(string(managedResponsesBody)))
	request.Host = "127.0.0.1:8787"
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer "+permit.Receipt)
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	if recorder.Code != 200 || !strings.Contains(recorder.Body.String(), `"object":"response"`) || !strings.Contains(recorder.Body.String(), "OK") {
		t.Fatalf("managed Responses edge = %d %s", recorder.Code, recorder.Body.String())
	}
	if calls != 1 || path != "/v1/responses" {
		t.Fatalf("managed Responses upstream = calls=%d path=%q", calls, path)
	}
	for _, want := range []string{`"model":"model-a"`, `"input"`, `"function_call"`, `"call_1"`, `q\":null`, `"function_call_output"`, `"tools"`, `"store":false`} {
		if !strings.Contains(upstreamBody, want) {
			t.Fatalf("managed Responses upstream body lost %s: %s", want, upstreamBody)
		}
	}
	if strings.Contains(upstreamBody, `"messages"`) {
		t.Fatalf("managed Responses request was converted through Chat: %s", upstreamBody)
	}
	hotShutdown(t, q, false)
	record := hotRecord(t, st, 1)
	if record.ProviderID != "a" || record.Status != "completed" || record.ConfigRevision != runtime.Load().Revision() {
		t.Fatalf("durable managed Responses request = %+v", record)
	}
	attempts, err := st.ReadAttempts(context.Background(), record.RequestID)
	if err != nil || len(attempts) != 1 {
		t.Fatalf("managed Responses attempts = %v err=%v", attempts, err)
	}
	if attempts[0].Provider != "a" || attempts[0].Status != "completed" || attempts[0].DispatchStarted == nil || !*attempts[0].DispatchStarted {
		t.Fatalf("managed Responses attempt = %+v", attempts[0])
	}
	if attempts[0].UsageState == nil || *attempts[0].UsageState != "complete" || attempts[0].PromptTokens == nil || *attempts[0].PromptTokens != 10 {
		t.Fatalf("managed Responses usage = %+v", attempts[0])
	}
}

func TestManagedResponsesRevokeBeforeSendIsZeroSend(t *testing.T) {
	var calls int
	var mu sync.Mutex
	d, _, _, runtime := managedResponsesHarness(t, seams{
		resolveCredential: func(_ context.Context, ref credentials.Ref) (string, error) { return "KEY-" + ref.Env, nil },
		roundTrip: hotRoundTripFunc(func(*http.Request) (*http.Response, error) {
			mu.Lock()
			calls++
			mu.Unlock()
			return hotResponse(200, managedResponsesOK), nil
		}),
	})
	authority, pair, _ := managedTestSetup(t, d, runtime)
	_, permit := managedClaimAndPermit(t, d, authority, pair, "root-responses-revoke")
	frozen := managedConsume(t, authority, permit.Receipt)
	if err := authority.Revoke(pair.Scope.ScopeID); err != nil {
		t.Fatal(err)
	}
	recorder := managedDispatchRC(d, authority, frozen, managedResponsesRC, managedResponsesBody)
	if recorder.Code != http.StatusGone && recorder.Code != http.StatusServiceUnavailable {
		t.Fatalf("revoked managed Responses = %d %s", recorder.Code, recorder.Body.String())
	}
	mu.Lock()
	defer mu.Unlock()
	if calls != 0 {
		t.Fatalf("a revoked managed Responses binding sent %d times", calls)
	}
}

func TestManagedResponsesRejectsUnsupportedBoundState(t *testing.T) {
	var calls int
	var mu sync.Mutex
	d, _, q, _, runtime := hotHarnessRT(t, seams{
		roundTrip: hotRoundTripFunc(func(*http.Request) (*http.Response, error) {
			mu.Lock()
			calls++
			mu.Unlock()
			return hotResponse(200, hotOK), nil
		}),
	})
	authority, pair, _ := managedTestSetup(t, d, runtime)
	_, permit := managedClaimAndPermit(t, d, authority, pair, "root-responses-state")
	handler := &dataHandler{
		runtime: runtime, dispatcher: d, token: "data-token", hostPort: "127.0.0.1:8787",
		limiter: gateway.NewLimiter(8), processCtx: context.Background(), managed: authority,
	}
	body := json.RawMessage(`{"model":"deepseek","input":[{"type":"item_reference","id":"msg_upstream"}]}`)
	request := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(string(body)))
	request.Host = "127.0.0.1:8787"
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer "+permit.Receipt)
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("unsupported Responses bound state = %d %s", recorder.Code, recorder.Body.String())
	}
	mu.Lock()
	if calls != 0 {
		mu.Unlock()
		t.Fatalf("unsupported Responses bound state sent %d times", calls)
	}
	mu.Unlock()
	hotShutdown(t, q, false)
	// The body/protocol guard consumed the receipt; it is never revived.
	request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(string(body)))
	request.Host = "127.0.0.1:8787"
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer "+permit.Receipt)
	recorder = httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusUnauthorized {
		t.Fatalf("rejected receipt was revived = %d %s", recorder.Code, recorder.Body.String())
	}
	mu.Lock()
	defer mu.Unlock()
	if calls != 0 {
		t.Fatalf("a rejected receipt sent %d times", calls)
	}
}

func TestManagedResponsesAppliesSharedMediaPolicy(t *testing.T) {
	for _, tc := range []struct {
		name       string
		media      bool
		allow      bool
		wantStatus int
		wantSend   bool
		wantCode   string
	}{
		{name: "text stays dispatchable", media: false, allow: false, wantStatus: http.StatusOK, wantSend: true},
		{name: "media is denied by default", media: true, allow: false, wantStatus: http.StatusBadRequest, wantCode: "privacy_blocked"},
		{name: "explicit media permission allows", media: true, allow: true, wantStatus: http.StatusOK, wantSend: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls int
			var sentBody string
			d, _, _, _, runtime := hotMediaHarnessRT(t, seams{
				roundTrip: hotRoundTripFunc(func(r *http.Request) (*http.Response, error) {
					calls++
					raw, _ := io.ReadAll(r.Body)
					sentBody = string(raw)
					return hotResponse(200, hotOK), nil
				}),
			})
			mediaAppPrivacy(t, d, false, tc.allow, nil)
			authority, pair, _ := managedTestSetup(t, d, runtime)
			_, permit := managedClaimAndPermit(t, d, authority, pair, "root-responses-media")
			frozen := managedConsume(t, authority, permit.Receipt)
			recorder := managedDispatchRC(d, authority, frozen, managedResponsesRC, managedResponsesMediaBody(tc.media))
			if tc.wantSend {
				if recorder.Code != tc.wantStatus || calls != 1 {
					t.Fatalf("managed Responses media dispatch = %d calls=%d body=%s", recorder.Code, calls, recorder.Body.String())
				}
				if tc.media && !strings.Contains(sentBody, "https://media.example.test/pixel.png") {
					t.Fatalf("permitted Responses media did not reach the frozen target: %s", sentBody)
				}
				return
			}
			if recorder.Code != tc.wantStatus || !strings.Contains(recorder.Body.String(), tc.wantCode) {
				t.Fatalf("denied Responses media = %d %s", recorder.Code, recorder.Body.String())
			}
			if calls != 0 {
				t.Fatalf("denied Responses media reached the upstream %d times", calls)
			}
		})
	}
}

// Synthetic upstream body. Only the finite transformation reasons may reach the
// request log; ids and unknown upstream text must not.
func TestManagedResponsesLogsOnlyInputTransformationReasons(t *testing.T) {
	const idSentinel = "SYNTHETIC_TRANSFORMATION_ID_SENTINEL"
	const textSentinel = "SYNTHETIC_TRANSFORMATION_TEXT_SENTINEL"
	body := `{"id":"resp_1","object":"response","created_at":1,"status":"completed","model":"model-a",` +
		`"input_transformations":[` +
		`{"id":"` + idSentinel + `","action":"removed","reason":"organization_mismatch","type":"reasoning"},` +
		`{"id":"` + idSentinel + `","action":"removed","reason":"` + textSentinel + `","type":"reasoning","detail":"` + textSentinel + `"}],` +
		`"output":[{"type":"message","id":"msg_1","status":"completed","role":"assistant","content":[{"type":"output_text","text":"OK","annotations":[]}]}],` +
		`"usage":{"input_tokens":1,"output_tokens":1}}`
	d, _, q, runtime := managedResponsesHarness(t, seams{
		roundTrip: hotRoundTripFunc(func(*http.Request) (*http.Response, error) {
			return hotResponse(200, body), nil
		}),
	})
	var logs bytes.Buffer
	d.logger = newRequestLogger(&logs)
	authority, pair, _ := managedTestSetup(t, d, runtime)
	_, permit := managedClaimAndPermit(t, d, authority, pair, "root-responses-transformations")
	handler := &dataHandler{
		runtime: runtime, dispatcher: d, token: "data-token", hostPort: "127.0.0.1:8787",
		limiter: gateway.NewLimiter(8), processCtx: context.Background(), managed: authority,
	}
	request := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"deepseek","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"synthetic prompt"}]}]}`))
	request.Host = "127.0.0.1:8787"
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer "+permit.Receipt)
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusOK || !strings.Contains(recorder.Body.String(), "OK") {
		t.Fatalf("managed Responses transformations = %d %s", recorder.Code, recorder.Body.String())
	}
	hotShutdown(t, q, false)

	var event map[string]any
	if err := json.Unmarshal(logs.Bytes(), &event); err != nil {
		t.Fatalf("log is not one JSON event: %v %s", err, logs.String())
	}
	transformations, ok := event["input_transformations"].([]any)
	if !ok || len(transformations) != 2 || transformations[0] != "organization_mismatch" || transformations[1] != "unknown" {
		t.Fatalf("input transformations log = %#v", event["input_transformations"])
	}
	for _, sentinel := range []string{idSentinel, textSentinel, "synthetic prompt"} {
		if strings.Contains(logs.String(), sentinel) || strings.Contains(recorder.Body.String(), sentinel) {
			t.Fatalf("private transformation material leaked: %q\n%s\n%s", sentinel, logs.String(), recorder.Body.String())
		}
	}
}

func TestManagedResponsesEncryptedReasoningJournalIsSummaryOnly(t *testing.T) {
	const sealed = "SYNTHETIC_SEALED_REASONING_CIPHERTEXT"
	const prompt = "synthetic-prompt"
	for _, tc := range []struct {
		name, history string
		summaryOnly   bool
	}{
		{"sealed reasoning", `{"type":"reasoning","id":"rs_1","summary":[],"encrypted_content":"` + sealed + `"},`, true},
		{"unrelated capture", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var sent []byte
			d, _, _, runtime := managedResponsesHarness(t, seams{
				roundTrip: hotRoundTripFunc(func(r *http.Request) (*http.Response, error) {
					var err error
					sent, err = io.ReadAll(r.Body)
					return hotResponse(200, managedResponsesOK), err
				}),
			})
			_, j := privacyFixture(t, d, true, "")
			authority, pair, _ := managedTestSetup(t, d, runtime)
			_, permit := managedClaimAndPermit(t, d, authority, pair, "root-responses-capture")
			frozen := managedConsume(t, authority, permit.Receipt)
			body := json.RawMessage(`{"model":"deepseek","input":[` + tc.history + `{"type":"message","role":"user","content":[{"type":"input_text","text":"` + prompt + `"}]}]}`)
			res := managedDispatchRC(d, authority, frozen, managedResponsesRC, body)
			if res.Code != http.StatusOK || len(sent) == 0 || bytes.Contains(sent, []byte(prompt)) {
				t.Fatalf("masked dispatch = %d: %s\nwire: %s", res.Code, res.Body, sent)
			}
			if tc.summaryOnly && !bytes.Contains(sent, []byte(`"encrypted_content":"`+sealed+`"`)) {
				t.Fatal("ciphertext changed on the upstream wire")
			}
			ctx := context.Background()
			const id = "00000000000000000000000000000001"
			record, err := j.Get(ctx, id)
			if err != nil || !record.DispatchAttempted || record.Counts.Masked != 1 || len(record.Values) != 1 {
				t.Fatalf("missing mask summary: %+v, %v", record, err)
			}
			payload, payloadErr := j.Payload(ctx, id)
			original, revealErr := j.Reveal(ctx, id, record.Values[0].ID)
			if tc.summaryOnly {
				if record.PayloadAvailable || payloadErr == nil || revealErr == nil {
					t.Fatal("sealed request exposed private diagnostic detail")
				}
			} else if !record.PayloadAvailable || payloadErr != nil || payload.Body != string(sent) || revealErr != nil || original != prompt {
				t.Fatal("unrelated request lost ordinary capture")
			}
		})
	}
}
