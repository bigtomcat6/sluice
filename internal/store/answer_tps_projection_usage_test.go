package store

import (
	"context"
	"math"
	"path/filepath"
	"testing"
)

func answerProjectionParent(t *testing.T, s *Store, n int, endpoint, provider, model string, started, output, reasoning, answer int64) TurnRequestRecord {
	t.Helper()
	in := usageStartInput(n, endpoint, provider, model, started)
	if err := s.StartTurn(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	c := Completion{
		RequestID: in.RequestID, FinishedAtMS: ptrI(started + answer + 100), Status: "completed", CommitState: "yes",
		DispatchStarted: boolPtr(true), UpstreamStatus: ptrI(200),
		DurationMS: ptrI(answer + 100), TTFTMS: ptrI(100),
		Usage:              usageCompleteUsage(ptrI(10), ptrI(0), &output, "complete"),
		FirstTextAtMS:      ptrI(started + 100),
		AnswerGenerationMS: &answer,
	}
	c.Usage.ReasoningTokens = &reasoning
	if err := s.Complete(context.Background(), c); err != nil {
		t.Fatal(err)
	}
	r, err := s.LoadTurnRequest(context.Background(), in.RequestID)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestAnswerTPSProjection(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	ctx := context.Background()
	const endpoint = "answer-projection"
	parentA := answerProjectionParent(t, s, 5001, endpoint, "pa", "ma", usageFixtureBaseMS+60_000, 1000, 900, 1000)
	// A second eligible record proves the summary sums tokens and windows rather
	// than averaging per-row ratios: 200/4000 = 50, not (100+100/3.0)/2.
	answerProjectionParent(t, s, 5002, endpoint, "pa", "ma", usageFixtureBaseMS+120_000, 100, 0, 3000)

	summary, err := s.ReadUsageSummary(ctx, usageScopeFor(t, func(q *UsageQuery) {
		q.Endpoint = usageKeySelector(endpoint)
	}))
	if err != nil {
		t.Fatal(err)
	}
	m := summary.Metrics.AnswerThroughput
	if m.Value == nil || math.Abs(*m.Value-50) > 1e-9 {
		t.Fatalf("summary answer throughput = %+v, want 50", m.Value)
	}
	requireUsageSamples(t, m, 2, 2, 0)
	requireUsageAvailability(t, m, "available")
	// The legacy metric keeps its own reasoning-inclusive numerator and samples.
	if summary.Metrics.Throughput.Value == nil || math.Abs(*summary.Metrics.Throughput.Value-275) > 1e-9 {
		t.Fatalf("legacy throughput = %+v", summary.Metrics.Throughput.Value)
	}
	requireUsageSamples(t, summary.Metrics.Throughput, 2, 2, 0)

	page, err := s.QueryUsageRequests(ctx, UsagePageInput{
		Scope: usageScopeFor(t, func(q *UsageQuery) { q.Endpoint = usageKeySelector(endpoint) }),
		Limit: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Items) != 2 {
		t.Fatalf("usage rows = %d", len(page.Items))
	}
	row := page.Items[len(page.Items)-1]
	if row.Request.RequestID != parentA.RequestID || row.Request.ReasoningTokens == nil || *row.Request.ReasoningTokens != 900 ||
		row.Request.FirstTextAtMS == nil || row.Request.AnswerGenerationMS == nil || *row.Request.AnswerGenerationMS != 1000 {
		t.Fatalf("projected answer facts = %+v", row.Request)
	}
	if row.Metrics.AnswerThroughput.Value == nil || math.Abs(*row.Metrics.AnswerThroughput.Value-100) > 1e-9 {
		t.Fatalf("row answer throughput = %+v, want 100", row.Metrics.AnswerThroughput.Value)
	}
	requireUsageSamples(t, row.Metrics.AnswerThroughput, 1, 1, 0)
}

func TestAnswerTPSProjectionUnsafeAndUnknown(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	ctx := context.Background()
	const endpoint = "answer-unsafe"
	// Two safe-but-huge numerators overflow the additive sum; the value must
	// become unavailable rather than rounded or silently wrapped.
	for i := 1; i <= 2; i++ {
		answerProjectionParent(t, s, 6000+i, endpoint, "pa", "ma", usageFixtureBaseMS+int64(i*60_000),
			maxUsageSafeInteger, 1, 200)
	}
	// One older-style record has no window and no reasoning: unknown, never 0.
	in := usageStartInput(7001, endpoint, "pb", "mb", usageFixtureBaseMS+180_000)
	if err := s.StartTurn(ctx, in); err != nil {
		t.Fatal(err)
	}
	if err := s.Complete(ctx, Completion{
		RequestID: in.RequestID, FinishedAtMS: ptrI(in.StartedAtMS + 100), Status: "completed", CommitState: "yes",
		DispatchStarted: boolPtr(true), UpstreamStatus: ptrI(200),
		Usage: usageCompleteUsage(ptrI(10), ptrI(0), ptrI(100), "complete"),
	}); err != nil {
		t.Fatal(err)
	}
	summary, err := s.ReadUsageSummary(ctx, usageScopeFor(t, func(q *UsageQuery) {
		q.Endpoint = usageKeySelector(endpoint)
	}))
	if err != nil {
		t.Fatal(err)
	}
	if summary.Metrics.AnswerThroughput.Value != nil || summary.Metrics.AnswerThroughput.Availability != "numeric_unavailable" {
		t.Fatalf("overflow answer metric = %+v", summary.Metrics.AnswerThroughput)
	}
	requireUsageSamples(t, summary.Metrics.AnswerThroughput, 2, 3, 1)
	if summary.Metrics.Throughput.Value != nil || summary.Metrics.Throughput.Availability != "numeric_unavailable" {
		t.Fatalf("legacy overflow metric changed = %+v", summary.Metrics.Throughput)
	}
	requireUsageSamples(t, summary.Metrics.Throughput, 2, 3, 1)
}
