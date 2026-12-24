package app

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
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

func TestAllocationCloudflareDecisionEligibility(t *testing.T) {
	for _, tc := range []struct {
		name               string
		allCloudflare      bool
		full               []string
		client             protocol.ID
		wantStatus         int
		wantCode, wantHost string
	}{
		{"saturated_incompatible_pool", true, []string{"a", "b"}, protocol.OpenRouterDecisions, 400, "unsupported_feature", ""},
		{"mixed_compatible_free", false, nil, protocol.OpenRouterDecisions, 200, "", "b.invalid"},
		{"mixed_compatible_full", false, []string{"b"}, protocol.OpenRouterDecisions, 429, "provider_capacity_full", ""},
		{"native_wrap", false, nil, protocol.SystemOne, 200, "", "a.invalid"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc := allocationAppDocument([]routepolicy.Card{{Group: "pool"}}, allocationSequentialAB(), 2)
			for i := range doc.Providers {
				p := &doc.Providers[i]
				if p.ID == "a" || p.ID == "b" {
					p.Protocol = protocol.SystemOne
					if p.ID == "a" || tc.allCloudflare {
						p.SystemOneUpstreamFormat = protocol.SystemOneUpstreamCloudflare
					}
				}
			}
			var capture atomic.Bool
			var cloudflareReads atomic.Int64
			f := newAllocationAppFixture(t, doc, 25*time.Millisecond, allocationRealClock, func(s *seams) {
				s.resolveCredential = func(_ context.Context, ref credentials.Ref) (string, error) {
					if capture.Load() && (ref.ProviderID == "a" || tc.allCloudflare && ref.ProviderID == "b") {
						cloudflareReads.Add(1)
					}
					return "KEY_" + ref.ProviderID, nil
				}
			})
			for _, id := range tc.full {
				f.limitConcurrency(id, 1)
				held := f.occupy("occupied-"+id, id, 1)
				t.Cleanup(func() { held.Finish(capacity.Finish{}) })
			}
			f.transport.set(func(req *http.Request) (*http.Response, error) {
				if req.URL.Host == "a.invalid" {
					body, _ := io.ReadAll(req.Body)
					if !strings.HasSuffix(req.URL.Path, "/ai/run") || !strings.Contains(string(body), `"input":{"questions":`) {
						t.Errorf("native Workers AI request not wrapped: path=%s body=%s", req.URL.Path, body)
					}
					return hotResponse(200, `{"success":true,"errors":[],"result":{"model":"a-up","answers":{"kind":{"type":"noul","noul":1}}}}`), nil
				}
				return hotResponse(200, `{"model":"b-up","answers":{"q":{"type":"noul","noul":1}}}`), nil
			})
			body := decisionOpenRouterBody()
			if tc.client == protocol.SystemOne {
				body = systemOneDispatchBody()
			}
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			w := httptest.NewRecorder()
			capture.Store(true)
			err := f.d.DispatchRequest(ctx, w, configured.RequestContext{Resource: string(tc.client), Protocol: tc.client}, nil, body)
			if w.Code != tc.wantStatus || decisionClientErrorCode(w.Body.Bytes()) != tc.wantCode || (err == nil) != (tc.wantStatus == 200) {
				t.Errorf("status=%d body=%s err=%v; want %d %s", w.Code, w.Body.String(), err, tc.wantStatus, tc.wantCode)
			}
			if retry := w.Header().Get("Retry-After"); (retry != "") != (tc.wantStatus == 429) {
				t.Errorf("unexpected Retry-After %q for expected status %d", retry, tc.wantStatus)
			}
			if got := cloudflareReads.Load(); tc.client != protocol.SystemOne && got != 0 {
				t.Errorf("read an incompatible credential %d times", got)
			}
			wantAttempts := 0
			for _, id := range []string{"a", "b"} {
				host := id + ".invalid"
				want := 0
				if host == tc.wantHost {
					want, wantAttempts = 1, 1
				}
				if got := f.transport.count(host); got != want {
					t.Errorf("%s sends=%d want %d", host, got, want)
				}
				if tc.client != protocol.SystemOne && (id == "a" || tc.allCloudflare) {
					state := f.d.health.State(fakeHealthIdentity(t, f.d, id, "m1", "KEY_"+id))
					if state.State != "unknown" || state.Requests != 0 || state.RetryAt != nil {
						t.Errorf("incompatible leaf %s gained health evidence: %+v", id, state)
					}
				}
			}
			waitCompletionIdle(t, f.d.queue)
			if got := allocationMainAttemptRows(t, f); got != wantAttempts {
				t.Errorf("attempt rows=%d want %d", got, wantAttempts)
			}
			if got := countDispatchRows(t, f.db, `SELECT COUNT(*) FROM request_records WHERE json_array_length(failover_skips) != 0`); got != 0 {
				t.Errorf("requests with skip rows=%d want 0", got)
			}
			if tc.allCloudflare && countDispatchRows(t, f.db, `SELECT COUNT(*) FROM request_records`) != 0 {
				t.Error("saturated incompatible pool created an admission or capacity-wait record")
			}
		})
	}
}

// TestAllocationDecisionRequestEligibility asks a question only an OpenAI target
// can carry: a choice between booleans. A target that cannot carry it is left
// out before its credential is read, its capacity is used or anything is sent.
func TestAllocationDecisionRequestEligibility(t *testing.T) {
	for _, tc := range []struct {
		name       string
		second     protocol.ID
		saturated  bool
		wantStatus int
		wantSends  int
	}{
		{"all_incompatible", protocol.OpenRouterDecisions, false, http.StatusBadRequest, 0},
		{"all_incompatible_at_capacity", protocol.GeminiDecisions, true, http.StatusBadRequest, 0},
		{"compatible_sibling", protocol.OpenAIDecisions, false, http.StatusOK, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc := allocationAppDocument([]routepolicy.Card{{Group: "pool"}}, allocationSequentialAB(), 1)
			allocationMainProviderProtocol(&doc, "a", protocol.SystemOne)
			allocationMainProviderProtocol(&doc, "b", tc.second)
			var capture atomic.Bool
			var incompatibleReads atomic.Int64
			f := newAllocationAppFixture(t, doc, 25*time.Millisecond, allocationRealClock, func(s *seams) {
				s.resolveCredential = func(_ context.Context, ref credentials.Ref) (string, error) {
					if capture.Load() && (ref.ProviderID == "a" || ref.ProviderID == "b" && tc.wantSends == 0) {
						incompatibleReads.Add(1)
						if !tc.saturated {
							return "", errors.New("missing synthetic credential")
						}
					}
					return "KEY_" + ref.ProviderID, nil
				}
			})
			if tc.saturated {
				for _, id := range []string{"a", "b"} {
					f.limitConcurrency(id, 1)
					held := f.occupy("occupied-"+id, id, 1)
					t.Cleanup(func() { held.Finish(capacity.Finish{}) })
				}
			}
			f.transport.set(func(*http.Request) (*http.Response, error) {
				return hotResponse(200, `{"model":"b-up","answers":[{"type":"choice","name":"q","choice":true,"confidence":1,"probabilities":[{"value":true,"probability":1},{"value":false,"probability":0}]}],"usage":{"input_tokens":2,"output_tokens":0,"total_tokens":2,"input_tokens_details":{"cached_tokens":0,"cache_write_tokens":0},"output_tokens_details":{"reasoning_tokens":0}}}`), nil
			})
			body := json.RawMessage(`{"model":"build","input":"decide","questions":[{"type":"choice","name":"q","instructions":"?","choices":[{"value":true},{"value":false}]}]}`)
			capture.Store(true)
			w, err := decisionClientDispatch(f.d, protocol.OpenAIDecisions, body)
			if w.Code != tc.wantStatus || (err == nil) != (tc.wantStatus == http.StatusOK) {
				t.Errorf("status=%d body=%s err=%v, want %d", w.Code, w.Body.String(), err, tc.wantStatus)
			}
			if tc.wantSends == 0 && (decisionClientErrorCode(w.Body.Bytes()) != "unsupported_feature" ||
				!strings.Contains(w.Body.String(), "question 1 ") || !strings.Contains(w.Body.String(), "boolean")) {
				t.Errorf("missing preflight reason: %s", w.Body.String())
			}
			if reads := incompatibleReads.Load(); reads != 0 {
				t.Errorf("resolved an incompatible credential %d times", reads)
			}
			if a, b := f.transport.count("a.invalid"), f.transport.count("b.invalid"); a != 0 || b != tc.wantSends {
				t.Errorf("incompatible/second sends=%d/%d, want 0/%d", a, b, tc.wantSends)
			}
			waitCompletionIdle(t, f.d.queue)
			if got := allocationMainAttemptRows(t, f); got != tc.wantSends {
				t.Errorf("attempt rows=%d want %d", got, tc.wantSends)
			}
			if got := countDispatchRows(t, f.db, `SELECT COUNT(*) FROM allocation_bindings`); got != tc.wantSends {
				t.Errorf("allocation bindings=%d want %d", got, tc.wantSends)
			}
			if got := countDispatchRows(t, f.db, `SELECT COUNT(*) FROM request_records`); got != tc.wantSends {
				t.Errorf("request records=%d want %d", got, tc.wantSends)
			}
		})
	}
}

// TestAllocationOpenAIDecisionClientUsesEveryWire serves an ordinary OpenAI
// question from the first target although its reply reports fewer counters than
// OpenAI requires.
func TestAllocationOpenAIDecisionClientUsesEveryWire(t *testing.T) {
	for _, tc := range []struct {
		wire        protocol.ID
		reply, want string
	}{
		{
			protocol.SystemOne,
			`{"model":"served","answers":{"q":{"type":"noul","noul":0.75}},"usage":{"input_tokens":3,"output_tokens":4}}`,
			`"total_tokens":7`,
		},
		{
			protocol.OpenRouterDecisions,
			`{"id":"gen-1","provider":"p","model":"served","answers":{"q":{"type":"noul","noul":0.75}},"usage":{"input_tokens":3,"output_tokens":4,"cost":0.1}}`,
			`"total_tokens":7`,
		},
		{
			protocol.GeminiDecisions,
			`{"answers":{"q":{"type":"noul","noul":0.75,"confidence":0.75}},"usage":{"total_input_tokens":3,"total_output_tokens":0,"total_tokens":3}}`,
			`"total_tokens":3`,
		},
	} {
		t.Run(string(tc.wire), func(t *testing.T) {
			doc := allocationAppDocument([]routepolicy.Card{{Group: "pool"}}, allocationSequentialAB(), 1)
			allocationMainProviderProtocol(&doc, "a", tc.wire)
			allocationMainProviderProtocol(&doc, "b", protocol.OpenAIDecisions)
			f := newAllocationAppFixture(t, doc, 25*time.Millisecond, allocationRealClock)
			f.transport.set(func(*http.Request) (*http.Response, error) { return hotResponse(200, tc.reply), nil })
			body := json.RawMessage(`{"model":"build","input":"decide","questions":[{"type":"predicate","name":"q","instructions":"?"}]}`)
			w, err := decisionClientDispatch(f.d, protocol.OpenAIDecisions, body)
			if err != nil || w.Code != http.StatusOK {
				t.Fatalf("status=%d body=%s err=%v", w.Code, w.Body.String(), err)
			}
			for _, want := range []string{`"probability":0.75`, `"cache_write_tokens":0`, tc.want} {
				if !strings.Contains(w.Body.String(), want) {
					t.Errorf("reply lacks %s: %s", want, w.Body.String())
				}
			}
			if a, b := f.transport.count("a.invalid"), f.transport.count("b.invalid"); a != 1 || b != 0 {
				t.Errorf("sends a=%d b=%d, want 1 and 0", a, b)
			}
			waitCompletionIdle(t, f.d.queue)
		})
	}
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
