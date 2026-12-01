package quota

import (
	"context"
	"testing"
	"time"

	"sluice/internal/credentials"
)

func waitCompletion(t *testing.T, ch <-chan Completion) Completion {
	t.Helper()
	select {
	case completion := <-ch:
		return completion
	case <-time.After(2 * time.Second):
		t.Fatal("completion observer did not run")
		return Completion{}
	}
}

// A coalesced/cached return is not a second completion, and a canceled GUI
// waiter must not suppress the one actual shared worker completion.
func TestCompletionObserverRunsOnceForActualWorker(t *testing.T) {
	s := testService()
	completions := make(chan Completion, 4)
	s.SetCompletionObserver(func(completion Completion) { completions <- completion })

	entered := make(chan struct{})
	release := make(chan struct{})
	var calls int
	request := preparedRequest("sampled-provider", "opendesign", 4, func(context.Context) Report {
		calls++
		close(entered)
		<-release
		return readyReport("rolling")
	})
	request.Credential = credentials.Ref{Kind: credentials.KindEnv, Env: "SYNTHETIC_KEY"}
	request.CredentialDigest = "published-digest"
	request.ResolvedIdentity = [32]byte{9}
	request.SamplingGeneration = 7

	ctx, cancel := context.WithCancel(context.Background())
	first := make(chan Report, 1)
	go func() { first <- s.GetPrepared(ctx, request, false) }()
	<-entered
	cancel()
	if report := <-first; report.Status != "unavailable" || report.ErrorCode != "canceled" {
		t.Fatalf("canceled caller = %+v", report)
	}
	second := make(chan Report, 1)
	go func() { second <- s.GetPrepared(context.Background(), request, false) }()
	close(release)
	if report := <-second; report.Status != "ready" || len(report.Windows) != 1 {
		t.Fatalf("joining caller = %+v", report)
	}
	completion := waitCompletion(t, completions)
	if calls != 1 {
		t.Fatalf("shared worker calls = %d", calls)
	}
	if completion.Provider != request.Provider || completion.Vendor != request.Vendor ||
		completion.BindingRevision != request.BindingRevision ||
		completion.Credential != request.Credential ||
		completion.CredentialDigest != request.CredentialDigest ||
		completion.ResolvedIdentity != request.ResolvedIdentity ||
		completion.SamplingGeneration != request.SamplingGeneration ||
		completion.Report.Status != "ready" || len(completion.Report.Windows) != 1 {
		t.Fatalf("completion = %+v", completion)
	}
	// A cached report is a coalesced return, never another actual completion.
	if report := s.GetPrepared(context.Background(), request, false); report.Status != "ready" {
		t.Fatalf("cached report = %+v", report)
	}
	select {
	case extra := <-completions:
		t.Fatalf("cached return produced a completion: %+v", extra)
	case <-time.After(50 * time.Millisecond):
	}
}

// The cache's stale fallback reuses an older ready snapshot. The observer must
// receive the raw failure, never that reused snapshot, so sampling can apply
// failure backoff without persisting stale data.
func TestCompletionObserverReportsRawFailureNotStaleFallback(t *testing.T) {
	now := time.Date(2026, 11, 25, 0, 0, 0, 0, time.UTC)
	s := testService()
	s.now = func() time.Time { return now }
	completions := make(chan Completion, 4)
	s.SetCompletionObserver(func(completion Completion) { completions <- completion })
	request := preparedRequest("stale-provider", "opendesign", 5, func(context.Context) Report {
		return readyReport("rolling")
	})
	if report := s.GetPrepared(context.Background(), request, false); report.Status != "ready" {
		t.Fatalf("first read = %+v", report)
	}
	waitCompletion(t, completions)

	request.Read = func(context.Context) Report {
		return Report{Status: "unavailable", ErrorCode: "rate_limited", Windows: []Window{}, Balances: []Balance{}}
	}
	now = now.Add(61 * time.Second)
	if report := s.GetPrepared(context.Background(), request, false); report.Status != "stale" {
		t.Fatalf("stale fallback = %+v", report)
	}
	failure := waitCompletion(t, completions)
	if failure.Report.Status != "unavailable" || failure.Report.ErrorCode != "rate_limited" {
		t.Fatalf("raw failure completion = %+v", failure.Report)
	}
}

func TestServiceWaitJoinsSharedWorkers(t *testing.T) {
	s := testService()
	entered := make(chan struct{})
	release := make(chan struct{})
	request := preparedRequest("wait-provider", "opendesign", 6, func(context.Context) Report {
		close(entered)
		<-release
		return readyReport("rolling")
	})
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = s.GetPrepared(context.Background(), request, false)
	}()
	<-entered
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := s.Wait(ctx); err == nil {
		t.Fatal("Wait returned while a shared worker was still running")
	}
	close(release)
	<-done
	if err := s.Wait(context.Background()); err != nil {
		t.Fatalf("Wait after completion = %v", err)
	}
}

func TestSamplingGenerationDoesNotSuppressMistral(t *testing.T) {
	f := &mistralFixture{replies: map[string]mistralResponse{
		mistralWhoamiPath:       {status: 200, body: `{"plan_type":"CHAT","plan_name":"EDU"}`},
		mistralBudgetPath:       {status: 200, body: `{"vibe_budget":{"usage_percentage":42.5,"initial_budget":300.0,"currency":"EUR","reset_at":"2026-12-01T00:00:00Z","payg_enabled":false},"api_budget":{"usage_percentage":3,"initial_budget":50,"currency":"USD"}}`},
		mistralSubscriptionPath: {status: 200, body: `{"plan_name":"EDU","payg_enabled":true,"vibe_payg_enabled":true,"enterprise":false}`},
	}}
	s := serviceWith(f.roundTrip)
	provider := mistralProvider(t)
	// The background sampler uses this marker instead of the freeze's
	// WithAwaitResult, so Mistral is a normal passive read.
	report := s.Get(WithBackgroundSample(WithSamplingGeneration(context.Background(), 1)), provider, "r1", false)
	if report.Status != "ready" || report.Vendor != "mistral" || f.calls.Load() == 0 {
		t.Fatalf("sampling read = %+v, calls=%d", report, f.calls.Load())
	}
	// The freeze marker keeps its deliberate pre-Mistral unsupported path.
	report = s.Get(WithAwaitResult(context.Background()), provider, "r2", false)
	if report.Status != "unsupported" || report.Vendor != "" {
		t.Fatalf("freeze read = %+v", report)
	}
}

func TestBackgroundSampleLeavesPendingSharedReadToItsOwner(t *testing.T) {
	s := testService()
	entered, release := make(chan struct{}), make(chan struct{})
	defer close(release)
	request := preparedRequest("sampled-provider", "opendesign", 5, func(context.Context) Report {
		close(entered)
		<-release
		return readyReport("rolling")
	})
	go s.GetPrepared(WithAwaitResult(context.Background()), request, true)
	<-entered
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if got := s.GetPrepared(WithBackgroundSample(ctx), request, false); got.ErrorCode != "queued" || ctx.Err() != nil {
		t.Fatalf("background waited on pending shared work: %+v, ctx=%v", got, ctx.Err())
	}
}

func TestSamplingGenerationContext(t *testing.T) {
	ctx := WithSamplingGeneration(context.Background(), 12)
	if got := SamplingGeneration(ctx); got != 12 {
		t.Fatalf("generation = %d", got)
	}
	if got := SamplingGeneration(context.Background()); got != 0 {
		t.Fatalf("default generation = %d", got)
	}
}
