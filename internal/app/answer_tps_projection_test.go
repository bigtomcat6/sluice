package app

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	"sluice/internal/control"
	"sluice/internal/gateway"
	"sluice/internal/session"
)

func TestAnswerTPSPrivacyFailoverCoordinates(t *testing.T) {
	model := &privacyTimingModel{}
	calls := 0
	var relay gateway.RelayResult
	d, st := failoverDispatcher(t, true, roundTripFunc(func(*http.Request) (*http.Response, error) {
		calls++
		if calls == 1 {
			return hotResponse(429, `{}`), nil
		}
		return hotResponse(200, hotOK), nil
	}), func(h *seams) {
		h.relay = func(ctx context.Context, w http.ResponseWriter, resp *http.Response, opt gateway.RelayOptions) (gateway.RelayResult, error) {
			r, err := gateway.Relay(ctx, w, resp, opt)
			// A synthetic certified window isolates app projection from capture.
			// It must survive logical-clock rewrites and later finalization intact.
			r.FirstTextAt = &opt.StartedAt
			r.AnswerGenerationMS = ptrInt64(1234)
			r.Usage = nil
			r.RawUsage = []byte(`{"prompt_tokens":10,"prompt_tokens_details":{"cached_tokens":0},"completion_tokens":1000,"completion_tokens_details":{"reasoning_tokens":900}}`)
			relay = r
			return r, err
		}
	})
	privacyModelFixture(t, d, true, "", model)
	if _, err := failoverDispatch(d, context.Background(), false); err != nil {
		t.Fatal(err)
	}
	waitCompletionIdle(t, d.queue)
	id := fmt.Sprintf("%032x", 1)
	parent, err := st.LoadTurnRequest(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	attempts, err := st.ReadAttempts(context.Background(), id)
	if err != nil || len(attempts) != 2 || calls != 2 || model.calls != 2 {
		t.Fatalf("attempts=%d calls=%d preparation=%d err=%v", len(attempts), calls, model.calls, err)
	}
	if attempts[0].FirstTextAtMS != nil || attempts[0].AnswerGenerationMS != nil || attempts[0].ReasoningTokens != nil {
		t.Fatal("first attempt borrowed final answer facts")
	}
	request, attempt := routingRequest(parent), historyAttempt(attempts[1])
	snapshot, err := st.ReadRoutingSnapshot(context.Background(), time.Now().UnixMilli())
	if err != nil || len(snapshot.RecentRequests) != 1 {
		t.Fatalf("snapshot request read: %v", err)
	}
	snapshotRequest := routingRequest(snapshot.RecentRequests[0])
	for _, facts := range [][3]*int64{
		{parent.ReasoningTokens, parent.FirstTextAtMS, parent.AnswerGenerationMS},
		{attempt.ReasoningTokens, attempt.FirstTextAtMS, attempt.AnswerGenerationMS},
		{request.Usage.ReasoningTokens, request.FirstTextAtMS, request.AnswerGenerationMS},
		{snapshotRequest.Usage.ReasoningTokens, snapshotRequest.FirstTextAtMS, snapshotRequest.AnswerGenerationMS},
	} {
		if facts[0] == nil || *facts[0] != 900 || facts[1] == nil || *facts[1] != relay.FirstTextAt.UnixMilli() || facts[2] == nil || *facts[2] != 1234 {
			t.Fatalf("lost frozen answer facts: %+v", facts)
		}
	}
	if parent.DurationMS == nil || parent.FinishedAtMS == nil || *parent.FinishedAtMS-parent.StartedAtMS-*parent.DurationMS < model.elapsed.Milliseconds()-20 {
		t.Fatal("legacy parent duration no longer excludes privacy preparation")
	}
	if attempts[1].TTFTMS == nil || relay.FirstSemanticAt == nil || *attempts[1].TTFTMS != relay.FirstSemanticAt.Sub(relay.StartedAt).Milliseconds() {
		t.Fatal("legacy attempt TTFT coordinates changed")
	}
	// Local errors have no new time facts, even following a real dispatch.
	local := completionForRequest(&session.RequestSelection{}, gateway.RelayResult{RawUsage: relay.RawUsage}, nil, time.Now())
	if local.FirstTextAtMS != nil || local.AnswerGenerationMS != nil {
		t.Fatal("local error invented answer timing")
	}
	s := control.Snapshot{RecentRequests: []control.RoutingRequest{request}}
	copy := cloneSnapshot(s)
	*copy.RecentRequests[0].Usage.ReasoningTokens = 0
	*copy.RecentRequests[0].FirstTextAtMS = 0
	*copy.RecentRequests[0].AnswerGenerationMS = 0
	if *request.Usage.ReasoningTokens != 900 || *request.FirstTextAtMS == 0 || *request.AnswerGenerationMS != 1234 {
		t.Fatal("snapshot clone aliases answer facts")
	}
}

func TestAnswerTPSProjectionUnsafe(t *testing.T) {
	const unsafe = int64(1 << 53)
	for _, n := range []int64{0, unsafe - 1, unsafe} {
		if got := jsSafeIntPtr(&n); n == unsafe && got != nil || n != unsafe && (got == nil || *got != n) {
			t.Fatalf("safe projection of %d = %v", n, got)
		}
	}
}
