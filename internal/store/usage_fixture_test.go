package store

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"
)

const (
	usageFixtureBaseMS   = int64(1_700_000_000_000)
	usageFixtureFromMS   = usageFixtureBaseMS
	usageFixtureToMS     = usageFixtureBaseMS + int64(4*time.Hour/time.Millisecond)
	usageFixtureNowMS    = usageFixtureToMS + int64(time.Hour/time.Millisecond)
	usageFixtureMain     = "usage-main"
	usageFixtureOther    = "usage-other"
	usageFixtureZero     = "usage-zero"
	usageFixtureSameUnit = "usage-sameunit"
	usageFixtureOverflow = "usage-overflow"
	usageFixturePartial  = "usage-partial"
	usageFixtureLive     = "usage-live"
	usageFixtureSingle   = "usage-single"
	usageFixtureUnion    = "usage-union"
	usageFixtureBulk     = "usage-bulk"
)

func usageScopeFor(t *testing.T, mutate func(*UsageQuery)) UsageScope {
	t.Helper()
	q := UsageQuery{
		Time: UsageTimeSelection{
			Kind:     "custom",
			Timezone: "UTC",
			From:     time.UnixMilli(usageFixtureFromMS).UTC().Format(time.RFC3339Nano),
			To:       time.UnixMilli(usageFixtureToMS).UTC().Format(time.RFC3339Nano),
		},
		Endpoint: UsageSelector{Mode: "all"},
		Provider: UsageSelector{Mode: "all"},
		Model:    UsageSelector{Mode: "all"},
		Bucket:   "hour",
		Sort:     "tokens",
	}
	if mutate != nil {
		mutate(&q)
	}
	scope, err := ResolveUsageQuery(q, time.UnixMilli(usageFixtureNowMS))
	if err != nil {
		t.Fatal(err)
	}
	return scope
}

func usageKeySelector(key string) UsageSelector { return UsageSelector{Mode: "key", Key: key} }

func usageStartInput(n int, endpoint, provider, model string, started int64) TurnStartInput {
	in := hotInput(n)
	in.Binding.SessionHash = testHash(fmt.Sprintf("usage-session-%d", n))
	in.Binding.EndpointID = endpoint
	in.Binding.ProviderID = provider
	in.Binding.ModelID = model
	in.Binding.CreatedAtMS = started
	in.Binding.LastActivityAtMS = started
	in.UpstreamModel = model + "-upstream"
	in.StartedAtMS = started
	return in
}

func usageCompleteUsage(prompt, cached, output *int64, state string) CompletionUsage {
	return CompletionUsage{PromptTokens: prompt, CachedTokens: cached, OutputTokens: output, State: ptrStoreString(state)}
}

func usageAddAttempt(t *testing.T, s *Store, in TurnStartInput, number int64, provider string, started int64) AttemptStart {
	t.Helper()
	a := AttemptStart{
		RequestID: in.RequestID, Number: number, ProviderID: provider, ModelID: in.Binding.ModelID,
		UpstreamModel: in.UpstreamModel, ConfigRevision: in.ConfigRevision, StartedAtMS: started, Reason: "initial",
	}
	if err := s.StartAttempt(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	return a
}

func usageFinishAttempt(t *testing.T, s *Store, in TurnStartInput, number int64, provider string, finished int64, status string, usage CompletionUsage, dispatch *bool, upstream *int64) AttemptOutcome {
	t.Helper()
	out := AttemptOutcome{
		RequestID: in.RequestID, Number: number, FinishedAtMS: finished, Status: status,
		CommitState: "yes", UpstreamStatus: upstream, TTFTMS: ptrI(100), Usage: usage, DispatchStarted: dispatch,
	}
	if err := s.FinishAttempt(context.Background(), out); err != nil {
		t.Fatal(err)
	}
	return out
}

// usageAddCompatParent writes one legacy single-dispatch parent through the
// normal admission and completion paths. It intentionally has no attempt row.
func usageAddCompatParent(t *testing.T, s *Store, n int, endpoint, provider, model string, started int64, dispatch *bool, usage CompletionUsage) TurnRequestRecord {
	t.Helper()
	in := usageStartInput(n, endpoint, provider, model, started)
	if err := s.StartTurn(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	c := Completion{
		RequestID: in.RequestID, FinishedAtMS: ptrI(started + 100), Status: "completed",
		CommitState: "yes", DispatchStarted: dispatch, Usage: usage,
	}
	if dispatch != nil && *dispatch {
		c.UpstreamStatus = ptrI(200)
	}
	if err := s.Complete(context.Background(), c); err != nil {
		t.Fatal(err)
	}
	r, err := s.LoadTurnRequest(context.Background(), in.RequestID)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// usageAddAttemptChain writes one n-attempt parent through the production
// admission, attempt and finalization paths. Failed attempts carry a real 503
// observation and no usage; the final attempt completes for "used", fails for
// "failed", or stays inflight until recovery marks it interrupted.
func usageAddAttemptChain(t *testing.T, s *Store, n int, endpoint, model string, started int64, outcome string) TurnRequestRecord {
	t.Helper()
	ctx := context.Background()
	in := usageStartInput(3100+n, endpoint, "chain-1", model, started)
	if err := s.StartTurn(ctx, in); err != nil {
		t.Fatal(err)
	}
	var last AttemptOutcome
	for i := 1; i <= n; i++ {
		provider := fmt.Sprintf("chain-%d", i)
		usageAddAttempt(t, s, in, int64(i), provider, started+int64(i*100))
		if outcome == "interrupted" && i == n {
			break
		}
		status, commit, upstream, usage := "failed", "no", int64(503), CompletionUsage{}
		if outcome == "used" && i == n {
			status, commit, upstream, usage = "completed", "yes", 200, usageCompleteUsage(ptrI(10), ptrI(2), ptrI(5), "complete")
		}
		last = AttemptOutcome{
			RequestID: in.RequestID, Number: int64(i), FinishedAtMS: started + int64(i*100+50),
			Status: status, CommitState: commit, UpstreamStatus: ptrI(upstream), TTFTMS: ptrI(20),
			Usage: usage, DispatchStarted: boolPtr(true),
		}
		if err := s.FinishAttempt(ctx, last); err != nil {
			t.Fatal(err)
		}
	}
	switch outcome {
	case "used":
		provider, upstream := fmt.Sprintf("chain-%d", n), in.UpstreamModel
		if _, err := s.FinalizeFailover(ctx, FailoverFinalization{
			Completion: Completion{
				RequestID: in.RequestID, FinishedAtMS: ptrI(started + int64(n*100+100)), Status: "completed",
				CommitState: "yes", DispatchStarted: boolPtr(true), UpstreamStatus: ptrI(200),
				Usage: usageCompleteUsage(ptrI(10), ptrI(2), ptrI(5), "complete"),
			},
			FinalAttempt: &last, EffectiveProvider: &provider, EffectiveUpstream: &upstream, State: "used",
		}); err != nil {
			t.Fatal(err)
		}
	case "failed":
		if _, err := s.FinalizeFailover(ctx, FailoverFinalization{
			Completion: Completion{
				RequestID: in.RequestID, FinishedAtMS: ptrI(started + int64(n*100+100)), Status: "failed",
				CommitState: "no", DispatchStarted: boolPtr(true), UpstreamStatus: ptrI(503),
			},
			FinalAttempt: &last, State: "failed",
		}); err != nil {
			t.Fatal(err)
		}
	case "interrupted":
		s.now = func() int64 { return started + 2*60*60*1000 }
		if err := s.RecoverInterrupted(ctx); err != nil {
			t.Fatal(err)
		}
	default:
		t.Fatalf("unknown chain outcome %q", outcome)
	}
	r, err := s.LoadTurnRequest(ctx, in.RequestID)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// usageAddSingleAttemptParent finalizes one attempt through the production
// retry path so attempt accounting, not the parent usage, is what the fixture
// exercises.
func usageAddSingleAttemptParent(t *testing.T, s *Store, n int, endpoint, provider, model string, started int64, usage CompletionUsage) TurnRequestRecord {
	t.Helper()
	in := usageStartInput(n, endpoint, provider, model, started)
	if err := s.StartTurn(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	usageAddAttempt(t, s, in, 1, provider, started)
	out := usageFinishAttempt(t, s, in, 1, provider, started+500, "completed", usage, boolPtr(true), ptrI(200))
	f := FailoverFinalization{
		Completion: Completion{
			RequestID: in.RequestID, FinishedAtMS: ptrI(started + 700), Status: "completed",
			CommitState: "yes", DispatchStarted: boolPtr(true), Usage: usage,
		},
		FinalAttempt: &out, State: "not_needed",
	}
	if _, err := s.FinalizeFailover(context.Background(), f); err != nil {
		t.Fatal(err)
	}
	r, err := s.LoadTurnRequest(context.Background(), in.RequestID)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func usageFixture(t *testing.T) (*Store, UsageScope) {
	t.Helper()
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	ctx := context.Background()

	main := usageStartInput(1001, usageFixtureMain, "provider-a", "model-a", usageFixtureBaseMS+3*60*60*1000)
	if err := s.StartTurn(ctx, main); err != nil {
		t.Fatal(err)
	}
	usageAddAttempt(t, s, main, 1, "provider-a", main.StartedAtMS)
	usageFinishAttempt(t, s, main, 1, "provider-a", main.StartedAtMS+1000, "completed",
		usageCompleteUsage(ptrI(60), ptrI(30), ptrI(40), "complete"), boolPtr(true), ptrI(200))
	usageAddAttempt(t, s, main, 2, "provider-b", main.StartedAtMS+1100)
	last := usageFinishAttempt(t, s, main, 2, "provider-b", main.StartedAtMS+2100, "completed",
		usageCompleteUsage(ptrI(120), ptrI(50), ptrI(80), "complete"), boolPtr(true), ptrI(200))
	provider, upstream := "provider-b", main.UpstreamModel
	if _, err := s.FinalizeFailover(ctx, FailoverFinalization{
		Completion: Completion{
			RequestID: main.RequestID, FinishedAtMS: ptrI(main.StartedAtMS + 3000), Status: "completed",
			CommitState: "yes", DispatchStarted: boolPtr(true),
			Usage: usageCompleteUsage(ptrI(100), ptrI(0), ptrI(100), "complete"),
		},
		FinalAttempt: &last, EffectiveProvider: &provider, EffectiveUpstream: &upstream, State: "used",
	}); err != nil {
		t.Fatal(err)
	}

	falseIn := usageStartInput(1002, usageFixtureOther, "false-provider", "false-model", usageFixtureBaseMS+60*60*1000)
	if err := s.StartTurn(ctx, falseIn); err != nil {
		t.Fatal(err)
	}
	if err := s.Complete(ctx, Completion{
		RequestID: falseIn.RequestID, FinishedAtMS: ptrI(falseIn.StartedAtMS + 100), Status: "failed",
		CommitState: "no", DispatchStarted: boolPtr(false),
	}); err != nil {
		t.Fatal(err)
	}

	legacy := usageStartInput(1003, usageFixtureOther, "legacy-provider", "legacy-model", usageFixtureBaseMS+2*60*60*1000)
	if err := s.StartTurn(ctx, legacy); err != nil {
		t.Fatal(err)
	}
	if err := s.Complete(ctx, Completion{
		RequestID: legacy.RequestID, FinishedAtMS: ptrI(legacy.StartedAtMS + 100), Status: "completed",
		CommitState: "yes",
	}); err != nil {
		t.Fatal(err)
	}

	zero := usageStartInput(1004, usageFixtureZero, "zero-provider", "zero-model", usageFixtureBaseMS+30*60*1000)
	if err := s.StartTurn(ctx, zero); err != nil {
		t.Fatal(err)
	}
	if _, err := s.FinalizeFailover(ctx, FailoverFinalization{
		Completion: Completion{
			RequestID: zero.RequestID, FinishedAtMS: ptrI(zero.StartedAtMS + 100), Status: "failed",
			CommitState: "no", DispatchStarted: boolPtr(false),
		},
		State: "failed",
	}); err != nil {
		t.Fatal(err)
	}

	return s, usageScopeFor(t, func(q *UsageQuery) {
		q.Endpoint = usageKeySelector(usageFixtureMain)
	})
}

func usageAddProviderGroups(t *testing.T, s *Store, endpoint string, groups int, baseTokens int64) {
	t.Helper()
	for i := 0; i < groups; i++ {
		provider := fmt.Sprintf("provider-%02d", i)
		if i == 0 {
			provider = "unknown"
		}
		started := usageFixtureFromMS + int64(i%239+1)*int64(time.Minute/time.Millisecond)
		usageAddCompatParent(t, s, 3000+i, endpoint, provider, "group-model", started, boolPtr(true),
			usageCompleteUsage(ptrI(baseTokens), ptrI(0), ptrI(1), "complete"))
	}
}
