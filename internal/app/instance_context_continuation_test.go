package app

import (
	"context"
	"encoding/json"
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
	"sluice/internal/upstream"
)

// A continuation that waits for capacity and then grows past every instance's
// declared context in its final prepared body must still reach one frozen
// candidate. The decoded-content estimate is advisory; only a real upstream
// rejection may produce the client's context_length_exceeded.
//
// Regression guard for the pre-#149 shape, which treated that estimate as a
// hard veto in prepareInstanceCandidate and then ended the request locally from
// runFailover's all-candidates-mismatched branch. That produced a 400
// context_length_exceeded with zero real sends, no attempt row and
// dispatch_started=false: the client could not tell it apart from a real
// upstream rejection, so it kept retrying the same oversized turn.
//
// The client mapping matters: OpenCode classifies 4xx provider errors by
// scanning error.code, so 400/413 plus "context_length_exceeded" is
// context-overflow and triggers compaction (packages/ai/src/provider-error.ts
// and utils/provider-codes.ts).
func TestInstanceContinuationPostWaitContextGrowthStillSends(t *testing.T) {
	const sessionID = "instance-context-continuation"
	const marker = "CONTEXT_GROWTH_MARKER"
	clock := newCapacityClock(time.Unix(500000, 0))
	concurrency := 1
	var calls atomic.Int64
	d, st := instanceDispatchFixtureDocument(t, 2, func(doc *credentials.RouterDocument) {
		for i := range doc.Providers[0].Models {
			spec := credentials.RouterInstanceSpec{ContextLimit: 4000, OutputLimit: 500}
			doc.Providers[0].Models[i].Spec = &spec
		}
		doc.Providers[0].Limits = &credentials.RouterLimits{Concurrency: &concurrency}
	}, roundTripFunc(func(*http.Request) (*http.Response, error) {
		// The first turn establishes the same-session continuation. The
		// continuation's first real send is rejected upstream; later turns
		// succeed, so a real rejection is not remembered as a session veto.
		switch calls.Add(1) {
		case 1:
			return hotResponse(http.StatusOK, hotOK), nil
		case 2:
			return hotResponse(http.StatusBadRequest, `{"error":{"code":"context_length_exceeded","message":"UPSTREAM_CONTEXT_PRIVATE"}}`), nil
		default:
			return hotResponse(http.StatusOK, hotOK), nil
		}
	}), func(s *seams) {
		s.now = clock.now
		s.afterFunc = clock.after
		s.capacityWaitBudget = 5 * time.Second
		s.prepare = func(route configured.Route, body json.RawMessage, stream bool, key, hash string) (upstream.PreparedRequest, error) {
			prepared, err := upstream.PrepareNativeRequest(route, body, stream, key, hash)
			if err == nil && strings.Contains(string(prepared.Body), marker) {
				// Privacy masking can grow decoded content after admission;
				// 5000 CJK characters need about 3750 tokens, over both 4000
				// windows with the frozen 500-token output.
				prepared.Body = json.RawMessage(strings.Replace(string(prepared.Body), marker, marker+strings.Repeat("中", 5000), 1))
			}
			return prepared, err
		}
	})
	header := http.Header{"X-Session-Id": {sessionID}}
	first := httptest.NewRecorder()
	if err := d.DispatchRequest(context.Background(), first, configured.RequestContext{Resource: "chat"}, header, json.RawMessage(`{"model":"build","messages":[{"role":"user","content":"first turn"}]}`)); err != nil || first.Code != http.StatusOK {
		t.Fatalf("first turn: status=%d err=%v body=%s", first.Code, err, first.Body.String())
	}
	waitCompletionIdle(t, d.queue)

	occupant, err := d.runtime.Capacity().TryAcquire(
		capacity.Holder{Session: "capacity-occupant", Route: "build"},
		capacity.Want{Provider: "fake", Model: "large", Tokens: 1},
	)
	if err != nil || occupant == nil {
		t.Fatalf("occupy provider: ticket=%v err=%v", occupant, err)
	}
	facts := &requestFacts{}
	ctx := context.WithValue(context.Background(), requestLogKey{}, facts)
	raw := json.RawMessage(`{"model":"build","messages":[{"role":"user","content":"` + marker + `"},{"role":"assistant","content":"working"}]}`)
	done := make(chan error, 1)
	w := httptest.NewRecorder()
	go func() {
		done <- d.DispatchRequest(ctx, w, configured.RequestContext{Resource: "chat"}, header, raw)
	}()
	clock.drainArmed()
	clock.waitArmed(t)
	occupant.Finish(capacity.Finish{})
	select {
	case err = <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("continuation dispatch did not resolve")
	}
	if err == nil || w.Code != http.StatusBadRequest {
		t.Fatalf("continuation: status=%d sends=%d err=%v body=%s", w.Code, calls.Load(), err, w.Body.String())
	}
	var envelope struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(w.Body.Bytes(), &envelope) != nil || envelope.Error.Code != gateway.CodeContextLengthExceeded {
		t.Fatalf("context refusal code=%q body=%s", envelope.Error.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), "UPSTREAM_CONTEXT_PRIVATE") {
		t.Fatal("upstream rejection text escaped to the client")
	}
	if facts.capacityWait <= 0 {
		t.Fatalf("capacity wait was not logged: %d", facts.capacityWait)
	}
	waitCompletionIdle(t, d.queue)
	detail, err := st.ReadHistoryDetail(context.Background(), facts.requestID)
	if err != nil {
		t.Fatal(err)
	}
	if detail.Request.AttemptCount != 1 || len(detail.Attempts) != 1 {
		t.Fatalf("attempt metadata: count=%d rows=%d (status=%d body=%s)", detail.Request.AttemptCount, len(detail.Attempts), w.Code, w.Body.String())
	}
	if detail.Request.TurnKind != "continuation" {
		t.Fatalf("turn kind = %q, want continuation", detail.Request.TurnKind)
	}
	attempt := detail.Attempts[0]
	if attempt.UpstreamStatus == nil || *attempt.UpstreamStatus != http.StatusBadRequest ||
		attempt.ErrorCode == nil || *attempt.ErrorCode != gateway.CodeContextLengthExceeded ||
		attempt.DispatchStarted == nil || !*attempt.DispatchStarted {
		t.Fatalf("attempt evidence: %+v", attempt)
	}
	if detail.Request.UpstreamStatus == nil || *detail.Request.UpstreamStatus != http.StatusBadRequest {
		t.Fatalf("terminal upstream status: %v", detail.Request.UpstreamStatus)
	}
	if calls.Load() != 2 {
		t.Fatalf("sends=%d, want one per turn: the continuation must not be refused before its send", calls.Load())
	}

	// A real upstream context rejection is not remembered as this session's
	// future refusal: the next turn on the same session still reaches a frozen
	// candidate, so the client can compact and resend.
	next := httptest.NewRecorder()
	nextFacts := &requestFacts{}
	nextCtx := context.WithValue(context.Background(), requestLogKey{}, nextFacts)
	if err := d.DispatchRequest(nextCtx, next, configured.RequestContext{Resource: "chat"}, header, json.RawMessage(`{"model":"build","messages":[{"role":"user","content":"after rejection"},{"role":"assistant","content":"working"}]}`)); err != nil || next.Code != http.StatusOK {
		t.Fatalf("later turn: status=%d err=%v body=%s", next.Code, err, next.Body.String())
	}
	if calls.Load() != 3 {
		t.Fatalf("sends=%d after later turn, want one real send per turn", calls.Load())
	}
	waitCompletionIdle(t, d.queue)
	nextDetail, err := st.ReadHistoryDetail(context.Background(), nextFacts.requestID)
	if err != nil {
		t.Fatal(err)
	}
	if nextDetail.Request.AttemptCount != 1 || len(nextDetail.Attempts) != 1 {
		t.Fatalf("later turn attempt metadata: count=%d rows=%d", nextDetail.Request.AttemptCount, len(nextDetail.Attempts))
	}
}
