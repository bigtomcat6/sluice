package app

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"sluice/internal/configured"
	"sluice/internal/credentials"
	"sluice/internal/protocol"
	"sluice/internal/ratelimit"
	"sluice/internal/session"
	"sluice/internal/strictselection"
)

func strictOfficialBody() json.RawMessage {
	return json.RawMessage(`{"model":"build","messages":[{"role":"user","content":"synthetic"}]}`)
}

func strictOfficialRC() configured.RequestContext {
	return configured.RequestContext{EndpointID: "build", Resource: "chat", Protocol: protocol.OpenAIChat}
}

func strictOfficialClaim(t *testing.T, a *strictselection.Authority, pair strictselection.ScopeRevision, root string, d *Dispatcher) strictselection.ClaimResult {
	t.Helper()
	claimed, err := a.Claim(context.Background(), pair.Capability, strictselection.ClaimInput{
		Session: "strict-session", HumanRoot: root, Endpoint: "build", Model: "build",
	}, d)
	if err != nil {
		t.Fatal(err)
	}
	return claimed
}

func strictOfficialSelection(t *testing.T, a *strictselection.Authority, pair strictselection.ScopeRevision, runtime *session.Runtime) {
	t.Helper()
	if _, err := a.SetSelection(pair.Scope.ID, 0, "build", "fake", "build", runtime.Load()); err != nil {
		t.Fatal(err)
	}
}

// TestStrictDispatchObservesOfficialRateLimitsBeforeBodyRead proves the strict
// edge reuses the frozen-revision observation helper: headers are parsed after
// RoundTrip and before any body read, under the claim-time revision.
func TestStrictDispatchObservesOfficialRateLimitsBeforeBodyRead(t *testing.T) {
	var captured *http.Request
	var store *ratelimit.Store
	var target ratelimit.Target
	readChecked, readObserved := false, false
	var d *Dispatcher
	d, runtime, path := rateLimitOfficialDispatcher(t, nil, func(s *seams) {
		s.roundTrip = roundTripFunc(func(r *http.Request) (*http.Response, error) {
			captured = r
			resp := hotResponse(200, hotOK)
			addRateLimitHeaders(resp.Header)
			resp.Body = &rateLimitObserveBody{ReadCloser: resp.Body, check: func() {
				readChecked = true
				if captured != nil && store != nil {
					_, readObserved = store.Snapshot(target, captured, d.now().UTC())
				}
			}}
			return resp, nil
		})
	})
	store = d.runtime.RateLimits()
	a := strictselection.NewAuthority()
	pair, err := a.Register("opencode-1", "/workspace")
	if err != nil {
		t.Fatal(err)
	}
	strictOfficialSelection(t, a, pair, runtime)
	claimed := strictOfficialClaim(t, a, pair, "prompt-rate-limit", d)
	oldTarget := rateLimitTarget(t, runtime, "build", "fake")
	if claimed.ConfigRevision != oldTarget.Revision {
		t.Fatalf("claim revision = %q, target revision = %q", claimed.ConfigRevision, oldTarget.Revision)
	}
	target = oldTarget
	// A later publication must not move the in-flight observation to the new
	// revision; strict dispatch uses the frozen claim-time identity.
	doc, err := credentials.ReadRouter(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.router.PutConfig(context.Background(), session.ConfigUpdate{
		BaseRevision: runtime.Load().Revision(), Models: doc.Models, Providers: doc.Providers, Links: doc.Links,
	}); err != nil {
		t.Fatal(err)
	}
	d.syncHealthConfig()
	newTarget := rateLimitTarget(t, runtime, "build", "fake")
	if newTarget.Revision == oldTarget.Revision {
		t.Fatal("publication did not create a new revision")
	}
	recorder := httptest.NewRecorder()
	if err := d.DispatchStrict(context.Background(), recorder, strictOfficialRC(), sessionHeader("strict-session"), strictOfficialBody(), a, claimed.Handle); err != nil || recorder.Code != http.StatusOK {
		t.Fatalf("strict official dispatch = %v, status=%d body=%s", err, recorder.Code, recorder.Body.String())
	}
	if !readChecked || !readObserved {
		t.Fatal("the first body read could not observe the strict response headers")
	}
	if _, ok := store.Snapshot(oldTarget, captured, d.now().UTC()); !ok {
		t.Fatal("strict dispatch lost the frozen revision observation")
	}
	if _, ok := store.Snapshot(newTarget, captured, d.now().UTC()); ok {
		t.Fatal("strict dispatch recorded the observation under a later revision")
	}
}

// TestStrictDispatchKeepsObservedRateLimitsWhenTheBodyFails proves observation
// happens before the body read, so a later read failure cannot discard headers
// that already arrived.
func TestStrictDispatchKeepsObservedRateLimitsWhenTheBodyFails(t *testing.T) {
	var captured *http.Request
	d, runtime, _ := rateLimitOfficialDispatcher(t, nil, func(s *seams) {
		s.roundTrip = roundTripFunc(func(r *http.Request) (*http.Response, error) {
			captured = r
			resp := hotResponse(200, hotOK)
			addRateLimitHeaders(resp.Header)
			resp.Body = strictFailingBody{ReadCloser: resp.Body}
			return resp, nil
		})
	})
	store := d.runtime.RateLimits()
	target := rateLimitTarget(t, runtime, "build", "fake")
	a := strictselection.NewAuthority()
	pair, err := a.Register("opencode-1", "/workspace")
	if err != nil {
		t.Fatal(err)
	}
	strictOfficialSelection(t, a, pair, runtime)
	claimed := strictOfficialClaim(t, a, pair, "prompt-rate-limit-fail", d)
	recorder := httptest.NewRecorder()
	err = d.DispatchStrict(context.Background(), recorder, strictOfficialRC(), sessionHeader("strict-session"), strictOfficialBody(), a, claimed.Handle)
	if err == nil {
		t.Fatal("failing response body did not terminate the strict turn")
	}
	if _, ok := store.Snapshot(target, captured, d.now().UTC()); !ok {
		t.Fatal("body failure discarded the already-received rate-limit headers")
	}
}

// TestStrictDispatchDoesNotObserveNonOfficialTargets proves a frozen route that
// only looks Chat/Responses-shaped but is not the official OpenAI destination
// remains unobserved, matching the ordinary helper contract.
func TestStrictDispatchDoesNotObserveNonOfficialTargets(t *testing.T) {
	var captured *http.Request
	d, _, _, _, runtime := hotHarnessRT(t, seams{
		roundTrip: hotRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			captured = r
			resp := hotResponse(200, hotOK)
			addRateLimitHeaders(resp.Header)
			return resp, nil
		}),
	})
	store := d.runtime.RateLimits()
	target := rateLimitTarget(t, runtime, "deepseek", "a")
	a := strictselection.NewAuthority()
	pair, err := a.Register("opencode-1", "/workspace")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.SetSelection(pair.Scope.ID, 0, "deepseek", "a", "deepseek", runtime.Load()); err != nil {
		t.Fatal(err)
	}
	claimed := strictMediaClaim(t, a, pair, "prompt-rate-limit-local", "deepseek", d)
	recorder := httptest.NewRecorder()
	if err := d.DispatchStrict(context.Background(), recorder, strictRC(), sessionHeader("strict-session"), strictTestBody(), a, claimed.Handle); err != nil || recorder.Code != http.StatusOK {
		t.Fatalf("non-official strict dispatch = %v, status=%d body=%s", err, recorder.Code, recorder.Body.String())
	}
	if _, ok := store.Snapshot(target, captured, d.now().UTC()); ok {
		t.Fatal("non-official strict target was observed")
	}
}

type strictFailingBody struct{ io.ReadCloser }

func (b strictFailingBody) Read([]byte) (int, error) {
	return 0, io.ErrUnexpectedEOF
}
