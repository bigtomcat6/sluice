package app

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"sluice/internal/configured"
	"sluice/internal/routepolicy"
	"sluice/internal/session"
	"sluice/internal/upstream"
)

// TestReviewFixAllocationEpochRevokedDuringPrepareStopsTransport covers the
// transport pre-send window: the durable attempt exists, then a material rule
// publication revokes its allocation epoch before the real upstream call. The
// request must settle once, unsent, with no target send and no leaked capacity.
func TestReviewFixAllocationEpochRevokedDuringPrepareStopsTransport(t *testing.T) {
	doc := allocationAppDocument([]routepolicy.Card{{Group: "pool"}}, allocationSequentialAB(), 2)
	f := newAllocationAppFixture(t, doc, time.Second)
	original := upstream.PrepareNativeRequest
	f.d.prepare = func(route configured.Route, body json.RawMessage, stream bool, key, hash string) (upstream.PreparedRequest, error) {
		doc.Groups[0].Mode = "balanced"
		_, err := f.d.router.PutConfig(context.Background(), session.ConfigUpdate{
			BaseRevision: f.runtime.Load().Revision(),
			Models:       doc.Models, Providers: doc.Providers, Links: doc.Links,
			Schedules: &doc.Schedules, Groups: &doc.Groups,
		})
		if err != nil {
			return upstream.PreparedRequest{}, err
		}
		return original(route, body, stream, key, hash)
	}

	w, err := f.dispatch("review-fix-epoch")
	if sends := f.transport.count("a.invalid") + f.transport.count("b.invalid"); sends != 0 {
		t.Fatalf("epoch revoked during prepare but made %d real sends; status=%d err=%v", sends, w.Code, err)
	}
	var appErr *Error
	if !errors.As(err, &appErr) || appErr.Code != "config_changed" || w.Code != http.StatusServiceUnavailable {
		t.Fatalf("revoked epoch terminal = status %d err %v", w.Code, err)
	}
	detail := f.history("review-fix-epoch")
	if detail.Request.Status != "failed" || detail.Request.CommitState != "no" {
		t.Fatalf("revoked epoch request row = %+v", detail.Request)
	}
	if len(detail.Attempts) != 1 {
		t.Fatalf("revoked epoch attempts = %+v", detail.Attempts)
	}
	attempt := detail.Attempts[0]
	if attempt.DispatchStarted == nil || *attempt.DispatchStarted || attempt.Status != "failed" ||
		attempt.CommitState != "no" || attempt.UpstreamStatus != nil {
		t.Fatalf("revoked epoch attempt was reported as a send/success: %+v", attempt)
	}
	if attempt.PromptTokens != nil || attempt.OutputTokens != nil {
		t.Fatalf("revoked epoch produced fake usage: %+v", attempt)
	}
	for _, scope := range f.d.runtime.Capacity().Snapshot(0).Scopes {
		if scope.InFlight != 0 || scope.Waiting != 0 {
			t.Fatalf("revoked epoch leaked capacity: %+v", scope)
		}
	}
}

func reviewContinuationResponse(t *testing.T, f *allocationAppFixture, sessionID string) (*httptest.ResponseRecorder, error) {
	t.Helper()
	w := httptest.NewRecorder()
	raw := json.RawMessage(`{"model":"build","messages":[{"role":"user","content":"allocation"},{"role":"assistant","content":"allocation"}],"stream":false}`)
	err := f.d.DispatchRequest(context.Background(), w, configured.RequestContext{Resource: "chat"},
		http.Header{"X-Session-Id": []string{sessionID}}, raw)
	return w, err
}

// TestReviewFixLegacyProviderContinuationStaysLegacy covers F2: a live
// provider-only continuation must keep the legacy target and never acquire
// allocation provenance. The same fixture then proves that a new user turn
// uses the normal allocation tree and that an expired continuation does too.
func TestReviewFixLegacyProviderContinuationStaysLegacy(t *testing.T) {
	t.Run("unpin keeps provider-only continuation", func(t *testing.T) {
		doc := allocationAppDocument([]routepolicy.Card{{Group: "pool"}, {Provider: "c"}}, allocationSequentialAB(), 2)
		ttl := 300
		for i := range doc.Providers {
			doc.Providers[i].CacheTTLSeconds = &ttl
		}
		f := newAllocationAppFixture(t, doc, time.Second)
		if _, err := f.d.router.Pin(context.Background(), "build", "c", ""); err != nil {
			t.Fatal(err)
		}
		w, err := f.dispatch("review-legacy-cont")
		if err != nil || w.Code != http.StatusOK || f.transport.count("c.invalid") != 1 {
			t.Fatalf("pinned first turn: status=%d err=%v hosts=%v", w.Code, err, f.transport.hosts)
		}
		if _, err := f.d.router.Unpin(context.Background(), "build"); err != nil {
			t.Fatal(err)
		}
		cont, err := reviewContinuationResponse(t, f, "review-legacy-cont")
		if err != nil || cont.Code != http.StatusOK {
			t.Fatalf("legacy continuation: status=%d err=%v", cont.Code, err)
		}
		state, err := f.st.LoadAllocationState(context.Background(), f.sessionHash("review-legacy-cont"), "build")
		if err != nil {
			t.Fatal(err)
		}
		if f.transport.count("c.invalid") != 2 || f.transport.count("a.invalid") != 0 || f.transport.count("b.invalid") != 0 {
			t.Fatalf("legacy continuation changed target: hosts=%v", f.transport.hosts)
		}
		if state.Continuation != nil || len(state.Bindings) != 0 {
			t.Fatalf("legacy continuation fabricated provenance: continuation=%+v bindings=%+v", state.Continuation, state.Bindings)
		}
		if state.HeadRequestID == nil {
			t.Fatal("legacy continuation has no session head")
		}
		detail, err := f.st.ReadHistoryDetail(context.Background(), *state.HeadRequestID)
		if err != nil {
			t.Fatal(err)
		}
		if detail.Allocation != nil || len(detail.Attempts) != 1 || detail.Attempts[0].Provider != "c" {
			t.Fatalf("legacy continuation allocation evidence: allocation=%+v attempts=%+v", detail.Allocation, detail.Attempts)
		}

		w, err = f.dispatch("review-legacy-cont")
		if err != nil || w.Code != http.StatusOK || f.transport.count("a.invalid") != 1 {
			t.Fatalf("new user turn did not enter allocation: status=%d err=%v hosts=%v", w.Code, err, f.transport.hosts)
		}
		state, err = f.st.LoadAllocationState(context.Background(), f.sessionHash("review-legacy-cont"), "build")
		if err != nil || len(state.Bindings) != 1 {
			t.Fatalf("new allocation binding = %+v err=%v", state.Bindings, err)
		}
	})

	t.Run("expired continuation re-enters the tree", func(t *testing.T) {
		doc := allocationAppDocument([]routepolicy.Card{{Group: "pool"}, {Provider: "c"}}, allocationSequentialAB(), 2)
		ttl := 1
		for i := range doc.Providers {
			doc.Providers[i].CacheTTLSeconds = &ttl
		}
		f := newAllocationAppFixture(t, doc, time.Second)
		if _, err := f.d.router.Pin(context.Background(), "build", "c", ""); err != nil {
			t.Fatal(err)
		}
		if w, err := f.dispatch("review-expired-cont"); err != nil || w.Code != http.StatusOK {
			t.Fatalf("pinned first turn: status=%d err=%v", w.Code, err)
		}
		if _, err := f.d.router.Unpin(context.Background(), "build"); err != nil {
			t.Fatal(err)
		}
		f.clock.advance(2 * time.Second)
		if w, err := reviewContinuationResponse(t, f, "review-expired-cont"); err != nil || w.Code != http.StatusOK {
			t.Fatalf("expired continuation: status=%d err=%v", w.Code, err)
		}
		if f.transport.count("a.invalid") != 1 || f.transport.count("c.invalid") != 1 {
			t.Fatalf("expired continuation did not re-enter allocation: hosts=%v", f.transport.hosts)
		}
	})

	t.Run("zero TTL does not continue", func(t *testing.T) {
		doc := allocationAppDocument([]routepolicy.Card{{Group: "pool"}, {Provider: "c"}}, allocationSequentialAB(), 2)
		ttl := 0
		for i := range doc.Providers {
			doc.Providers[i].CacheTTLSeconds = &ttl
		}
		f := newAllocationAppFixture(t, doc, time.Second)
		if _, err := f.d.router.Pin(context.Background(), "build", "c", ""); err != nil {
			t.Fatal(err)
		}
		if w, err := f.dispatch("review-zero-ttl"); err != nil || w.Code != http.StatusOK {
			t.Fatalf("pinned first turn: status=%d err=%v", w.Code, err)
		}
		if _, err := f.d.router.Unpin(context.Background(), "build"); err != nil {
			t.Fatal(err)
		}
		if w, err := reviewContinuationResponse(t, f, "review-zero-ttl"); err != nil || w.Code != http.StatusOK {
			t.Fatalf("zero TTL continuation: status=%d err=%v", w.Code, err)
		}
		if f.transport.count("a.invalid") != 1 || f.transport.count("c.invalid") != 1 {
			t.Fatalf("zero TTL continuation stayed on the bound provider: hosts=%v", f.transport.hosts)
		}
	})

	t.Run("recorded allocation continuation keeps its path", func(t *testing.T) {
		doc := allocationAppDocument([]routepolicy.Card{{Group: "outer"}}, []routepolicy.Group{
			{ID: "inner", Name: "Inner", Kind: routepolicy.KindAllocation, Mode: "sequential",
				Members: []routepolicy.Card{{Provider: "a"}, {Provider: "b"}}},
			{ID: "outer", Name: "Outer", Kind: routepolicy.KindAllocation, Mode: "sequential",
				Members: []routepolicy.Card{{Group: "inner"}, {Provider: "c"}}},
		}, 2)
		f := newAllocationAppFixture(t, doc, time.Second)
		if w, err := f.dispatch("review-inside-cont"); err != nil || w.Code != http.StatusOK {
			t.Fatalf("initial allocation turn: status=%d err=%v", w.Code, err)
		}
		if w, err := reviewContinuationResponse(t, f, "review-inside-cont"); err != nil || w.Code != http.StatusOK {
			t.Fatalf("inside continuation: status=%d err=%v", w.Code, err)
		}
		state, err := f.st.LoadAllocationState(context.Background(), f.sessionHash("review-inside-cont"), "build")
		if err != nil {
			t.Fatal(err)
		}
		if f.transport.count("a.invalid") != 2 || f.transport.count("b.invalid") != 0 || f.transport.count("c.invalid") != 0 {
			t.Fatalf("inside continuation changed target: hosts=%v", f.transport.hosts)
		}
		if state.Continuation == nil || len(state.Bindings) != 2 {
			t.Fatalf("inside continuation lost its confirmed path: continuation=%+v bindings=%+v", state.Continuation, state.Bindings)
		}
	})

	t.Run("provider outside occurrence is not inferred", func(t *testing.T) {
		doc := allocationAppDocument([]routepolicy.Card{{Group: "pool"}, {Provider: "c"}},
			[]routepolicy.Group{{ID: "pool", Name: "Pool", Kind: routepolicy.KindAllocation, Mode: "sequential",
				Members: []routepolicy.Card{{Provider: "a"}, {Provider: "c"}}}}, 2)
		ttl := 300
		for i := range doc.Providers {
			doc.Providers[i].CacheTTLSeconds = &ttl
		}
		f := newAllocationAppFixture(t, doc, time.Second)
		if _, err := f.d.router.Pin(context.Background(), "build", "c", ""); err != nil {
			t.Fatal(err)
		}
		if w, err := f.dispatch("review-outside-cont"); err != nil || w.Code != http.StatusOK {
			t.Fatalf("pinned outside turn: status=%d err=%v", w.Code, err)
		}
		if _, err := f.d.router.Unpin(context.Background(), "build"); err != nil {
			t.Fatal(err)
		}
		if w, err := reviewContinuationResponse(t, f, "review-outside-cont"); err != nil || w.Code != http.StatusOK {
			t.Fatalf("outside continuation: status=%d err=%v", w.Code, err)
		}
		state, err := f.st.LoadAllocationState(context.Background(), f.sessionHash("review-outside-cont"), "build")
		if err != nil {
			t.Fatal(err)
		}
		if f.transport.count("c.invalid") != 2 || f.transport.count("a.invalid") != 0 ||
			state.Continuation != nil || len(state.Bindings) != 0 {
			t.Fatalf("provider membership inferred allocation provenance: hosts=%v continuation=%+v bindings=%+v", f.transport.hosts, state.Continuation, state.Bindings)
		}
	})
}
