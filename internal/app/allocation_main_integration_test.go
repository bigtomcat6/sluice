package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"sluice/internal/capacity"
	"sluice/internal/configured"
	"sluice/internal/credentials"
	"sluice/internal/gateway"
	"sluice/internal/protocol"
	"sluice/internal/ratelimit"
	"sluice/internal/routepolicy"
)

func allocationMainProviderProtocol(doc *credentials.RouterDocument, provider string, id protocol.ID) {
	for i := range doc.Providers {
		if doc.Providers[i].ID == provider {
			doc.Providers[i].Protocol = id
			return
		}
	}
}

func allocationMainDispatchBody(f *allocationAppFixture, sessionID string, body json.RawMessage) (*httptest.ResponseRecorder, error) {
	f.t.Helper()
	w := httptest.NewRecorder()
	err := f.d.DispatchRequest(context.Background(), w, configured.RequestContext{Resource: "chat"},
		http.Header{"X-Session-Id": []string{sessionID}}, body)
	return w, err
}

func allocationMainErrorCode(t *testing.T, w *httptest.ResponseRecorder) string {
	t.Helper()
	var envelope struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("decode error body %s: %v", w.Body.String(), err)
	}
	return envelope.Error.Code
}

func allocationMainAttemptRows(t *testing.T, f *allocationAppFixture) int {
	t.Helper()
	var n int
	if err := f.db.QueryRow(`SELECT COUNT(*) FROM request_attempts`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// TestAllocationMainMixedFamilyInitialZeroSend integrates the main admission
// family contract with allocation: a nested allocation backup in the other
// protocol family rejects the request as a typed 400 before capacity, health,
// transport, request-row or attempt-row work.
func TestAllocationMainMixedFamilyInitialZeroSend(t *testing.T) {
	for _, tc := range []struct {
		name     string
		attempts int
		before   func(*testing.T, *allocationAppFixture)
	}{
		{name: "N2", attempts: 2},
		{name: "N1", attempts: 1},
		{name: "cooling", attempts: 2, before: func(_ *testing.T, f *allocationAppFixture) {
			f.cooling("a", "60")
		}},
		{name: "capacity full", attempts: 2, before: func(t *testing.T, f *allocationAppFixture) {
			f.limitConcurrency("a", 1)
			occupant := f.occupy("other-mixed", "a", 1)
			t.Cleanup(func() { occupant.Finish(capacity.Finish{}) })
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc := allocationAppDocument([]routepolicy.Card{{Group: "pool"}}, []routepolicy.Group{{
				ID: "pool", Name: "Pool", Kind: routepolicy.KindAllocation, Mode: "sequential",
				Members: []routepolicy.Card{{Provider: "a"}, {Group: "backup"}},
			}, {
				ID: "backup", Name: "Backup", Kind: routepolicy.KindAllocation, Mode: "sequential",
				Members: []routepolicy.Card{{Provider: "b"}, {Provider: "c"}},
			}}, tc.attempts)
			allocationMainProviderProtocol(&doc, "c", protocol.SystemOne)
			f := newAllocationAppFixture(t, doc, 100*time.Millisecond)
			f.transport.set(func(*http.Request) (*http.Response, error) { return hotResponse(200, hotOK), nil })
			if tc.before != nil {
				tc.before(t, f)
			}

			sessionID := "main-mixed-" + strings.ReplaceAll(tc.name, " ", "_")
			w, err := f.dispatch(sessionID)
			if err == nil || w.Code != http.StatusBadRequest {
				t.Fatalf("mixed allocation family status=%d err=%v", w.Code, err)
			}
			if code := allocationMainErrorCode(t, w); code != gateway.CodeUnsupportedFeature {
				t.Fatalf("mixed allocation family code=%q body=%s", code, w.Body.String())
			}
			if f.transport.count("a.invalid")+f.transport.count("b.invalid")+f.transport.count("c.invalid") != 0 {
				t.Fatalf("mixed allocation family sent: %v", f.transport.hosts)
			}
			if n := f.requestCount(sessionID); n != 0 {
				t.Fatalf("mixed allocation family request rows=%d", n)
			}
			if n := allocationMainAttemptRows(t, f); n != 0 {
				t.Fatalf("mixed allocation family attempt rows=%d", n)
			}
		})
	}
}

// TestAllocationMainSelectedValidationZeroAdmission covers the chosen target's
// output-limit validation: capacity is refunded, the response stays the typed
// 400 invalid_request, and no request or attempt row is manufactured.
func TestAllocationMainSelectedValidationZeroAdmission(t *testing.T) {
	f := newAllocationAppFixture(t, allocationAppDocument([]routepolicy.Card{{Group: "pool"}}, allocationSequentialAB(), 2), 100*time.Millisecond)
	f.transport.set(func(*http.Request) (*http.Response, error) { return hotResponse(200, hotOK), nil })
	body := json.RawMessage(`{"model":"build","max_tokens":200,"messages":[{"role":"user","content":"selected-limit"}],"stream":false}`)
	w, err := allocationMainDispatchBody(f, "main-selected", body)
	if err == nil || w.Code != http.StatusBadRequest {
		t.Fatalf("selected validation status=%d err=%v body=%s", w.Code, err, w.Body.String())
	}
	if code := allocationMainErrorCode(t, w); code != gateway.CodeInvalidRequest {
		t.Fatalf("selected validation code=%q body=%s", code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "output token limit") {
		t.Fatalf("selected validation lost its safe reason: %s", w.Body.String())
	}
	if f.transport.count("a.invalid")+f.transport.count("b.invalid") != 0 {
		t.Fatalf("selected validation sent: %v", f.transport.hosts)
	}
	if n := f.requestCount("main-selected"); n != 0 {
		t.Fatalf("selected validation request rows=%d", n)
	}
	if n := allocationMainAttemptRows(t, f); n != 0 {
		t.Fatalf("selected validation attempt rows=%d", n)
	}
}

// TestAllocationMainLateValidationKeepsRealAttempt drives a real 503 from the
// first legacy provider, then enters allocation at a target that cannot carry
// the request media. The terminal stays a typed 400, the first real attempt is
// preserved, and no extra HTTP fallback or fake attempt is written.
func TestAllocationMainLateValidationKeepsRealAttempt(t *testing.T) {
	doc := allocationAppDocument([]routepolicy.Card{{Provider: "a"}, {Group: "pool"}}, []routepolicy.Group{{
		ID: "pool", Name: "Pool", Kind: routepolicy.KindAllocation, Mode: "sequential",
		Members: []routepolicy.Card{{Provider: "b"}},
	}}, 2)
	allocationMainProviderProtocol(&doc, "b", protocol.AnthropicMessages)
	f := newAllocationAppFixture(t, doc, 100*time.Millisecond)
	f.transport.set(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "a.invalid" {
			return hotResponse(http.StatusServiceUnavailable, `{}`), nil
		}
		return hotResponse(200, hotOK), nil
	})
	audio := mediaAppWAV("allocation-late-media")
	body := json.RawMessage(`{"model":"build","messages":[{"role":"user","content":[{"type":"input_audio","input_audio":{"data":"` + audio + `","format":"wav"}}]}],"stream":false}`)
	w, err := allocationMainDispatchBody(f, "main-late", body)
	if err == nil || w.Code != http.StatusBadRequest {
		t.Fatalf("late selected validation status=%d err=%v body=%s", w.Code, err, w.Body.String())
	}
	if code := allocationMainErrorCode(t, w); code != gateway.CodeUnsupportedFeature {
		t.Fatalf("late selected validation code=%q body=%s", code, w.Body.String())
	}
	if f.transport.count("a.invalid") != 1 || f.transport.count("b.invalid") != 0 {
		t.Fatalf("late selected validation sends: %v", f.transport.hosts)
	}
	if n := f.requestCount("main-late"); n != 1 {
		t.Fatalf("late selected validation request rows=%d", n)
	}
	if n := allocationMainAttemptRows(t, f); n != 1 {
		t.Fatalf("late selected validation attempt rows=%d", n)
	}
}

// TestAllocationMainResponsesRateLimitObservation proves the allocation send
// path still reaches the main Responses rate-limit observer before any body
// read, using the actual request and frozen revision of the chosen member.
func TestAllocationMainResponsesRateLimitObservation(t *testing.T) {
	doc := allocationAppDocument([]routepolicy.Card{{Group: "pool"}}, []routepolicy.Group{{
		ID: "pool", Name: "Pool", Kind: routepolicy.KindAllocation, Mode: "sequential",
		Members: []routepolicy.Card{{Provider: "a"}},
	}}, 1)
	doc.Providers[0].BaseURL = "https://api.openai.com/v1"
	doc.Providers[0].Protocol = protocol.OpenAIResponses
	f := newAllocationAppFixture(t, doc, 100*time.Millisecond)
	var captured *http.Request
	f.transport.set(func(r *http.Request) (*http.Response, error) {
		captured = r
		resp := hotResponse(http.StatusInternalServerError, `{}`)
		addRateLimitHeaders(resp.Header)
		return resp, nil
	})
	w := httptest.NewRecorder()
	err := f.d.DispatchRequest(context.Background(), w,
		configured.RequestContext{EndpointID: "build", Resource: string(protocol.OpenAIResponses), Protocol: protocol.OpenAIResponses},
		http.Header{"X-Session-Id": []string{"main-responses-observation"}},
		json.RawMessage(`{"model":"build","input":"synthetic"}`))
	if err == nil || w.Code == http.StatusOK {
		t.Fatalf("responses observation status=%d err=%v", w.Code, err)
	}
	if captured == nil || f.transport.count("api.openai.com") != 1 {
		t.Fatalf("responses observation sends captured=%v hosts=%v", captured != nil, f.transport.hosts)
	}
	route, err := f.runtime.Load().Graph().Route("build", "a")
	if err != nil {
		t.Fatal(err)
	}
	target := ratelimit.Target{Revision: f.runtime.Load().Revision(), ProviderID: route.ProviderID, UpstreamModel: route.UpstreamModel}
	if _, ok := f.d.runtime.RateLimits().Snapshot(target, captured, f.d.now().UTC()); !ok {
		t.Fatal("allocation send did not observe the Responses rate-limit headers")
	}
}

// TestAllocationMainSystemOneAffinityAnd429 keeps decision requests on their
// main semantics: a homogeneous allocation sends normally without a cache hold,
// while a real 429 retries the same allocation member but falls back on the
// legacy plan. Decision errors keep decision status wording, not Chat text.
func TestAllocationMainSystemOneAffinityAnd429(t *testing.T) {
	allocationDoc := func() credentials.RouterDocument {
		doc := allocationAppDocument([]routepolicy.Card{{Group: "pool"}}, []routepolicy.Group{{
			ID: "pool", Name: "Pool", Kind: routepolicy.KindAllocation, Mode: "sequential",
			Members: []routepolicy.Card{{Provider: "a"}, {Provider: "b"}},
		}}, 2)
		allocationMainProviderProtocol(&doc, "a", protocol.SystemOne)
		allocationMainProviderProtocol(&doc, "b", protocol.SystemOne)
		return doc
	}
	t.Run("homogeneous allocation sends new turn without hold", func(t *testing.T) {
		f := newAllocationAppFixture(t, allocationDoc(), 100*time.Millisecond)
		f.transport.set(func(*http.Request) (*http.Response, error) {
			return hotResponse(200, `{"answers":{"pick":{"type":"choice","choice":"first"}}}`), nil
		})
		for i := 0; i < 2; i++ {
			w, err := systemOneDispatch(f.d, nil)
			if err != nil || w.Code != http.StatusOK {
				t.Fatalf("system-one allocation %d status=%d err=%v body=%s", i, w.Code, err, w.Body.String())
			}
		}
		if f.transport.count("a.invalid") != 2 || f.transport.count("b.invalid") != 0 {
			t.Fatalf("system-one allocation sends: %v", f.transport.hosts)
		}
		var bindings int
		if err := f.db.QueryRow(`SELECT COUNT(*) FROM session_bindings`).Scan(&bindings); err != nil {
			t.Fatal(err)
		}
		if bindings != 2 {
			t.Fatalf("headerless decision requests reused %d session bindings", bindings)
		}
		if holds := f.d.runtime.Capacity().Snapshot(8).HoldsTotal; holds != 0 {
			t.Fatalf("system-one allocation created %d cache holds", holds)
		}
		var turn, decision string
		if err := f.db.QueryRow(`SELECT turn_kind, decision FROM request_records ORDER BY started_at_ms DESC LIMIT 1`).Scan(&turn, &decision); err != nil {
			t.Fatal(err)
		}
		if turn != "new_turn" || decision != "new_session" {
			t.Fatalf("system-one allocation turn=%q decision=%q", turn, decision)
		}
	})

	t.Run("allocation 429 resends same member", func(t *testing.T) {
		f := newAllocationAppFixture(t, allocationDoc(), time.Second, allocationRealClock)
		f.transport.set(func(*http.Request) (*http.Response, error) { return allocation429Response("1", ""), nil })
		w, err := systemOneDispatch(f.d, nil)
		if err == nil || w.Code != http.StatusTooManyRequests {
			t.Fatalf("system-one allocation 429 status=%d err=%v", w.Code, err)
		}
		if f.transport.count("a.invalid") != 2 || f.transport.count("b.invalid") != 0 {
			t.Fatalf("system-one allocation 429 sends: %v", f.transport.hosts)
		}
		if strings.Contains(w.Body.String(), "上游") {
			t.Fatalf("system-one allocation 429 used Chat wording: %s", w.Body.String())
		}
	})

	t.Run("legacy 429 keeps flat fallback", func(t *testing.T) {
		doc := allocationAppDocument([]routepolicy.Card{{Provider: "a"}, {Provider: "b"}}, nil, 2)
		allocationMainProviderProtocol(&doc, "a", protocol.SystemOne)
		allocationMainProviderProtocol(&doc, "b", protocol.SystemOne)
		f := newAllocationAppFixture(t, doc, time.Second, allocationRealClock)
		f.transport.set(func(*http.Request) (*http.Response, error) { return allocation429Response("1", ""), nil })
		w, err := systemOneDispatch(f.d, nil)
		if err == nil || w.Code != http.StatusTooManyRequests {
			t.Fatalf("system-one legacy 429 status=%d err=%v", w.Code, err)
		}
		if f.transport.count("a.invalid") != 1 || f.transport.count("b.invalid") != 1 {
			t.Fatalf("system-one legacy 429 sends: %v", f.transport.hosts)
		}
	})
}
