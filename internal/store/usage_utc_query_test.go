package store

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

func TestUsageUTCArchivedSameUnitAndOtherUnion(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	ctx := context.Background()
	started := usageFixtureBaseMS
	in := usageStartInput(9000, "utc-sameunit", "utc-a", "utc-ma", started)
	if err := s.StartTurn(ctx, in); err != nil {
		t.Fatal(err)
	}
	var last AttemptOutcome
	for i, spec := range []struct {
		provider, model string
		prompt, output  int64
	}{{"utc-a", "utc-ma", 10, 5}, {"utc-b", "utc-mb", 20, 10}} {
		n := int64(i + 1)
		if err := s.StartAttempt(ctx, AttemptStart{
			RequestID: in.RequestID, Number: n, ProviderID: spec.provider, ModelID: spec.model,
			Instance:      true,
			UpstreamModel: spec.model + "-up", ConfigRevision: in.ConfigRevision, Reason: "initial", StartedAtMS: started + n,
		}); err != nil {
			t.Fatal(err)
		}
		upstream := int64(200)
		last = AttemptOutcome{
			RequestID: in.RequestID, Number: n, FinishedAtMS: started + n + 10, Status: "completed",
			CommitState: "yes", UpstreamStatus: &upstream, TTFTMS: ptrI(10), DispatchStarted: boolPtr(true),
			Usage: usageCompleteUsage(ptrI(spec.prompt), ptrI(0), ptrI(spec.output), "complete"),
		}
		if err := s.FinishAttempt(ctx, last); err != nil {
			t.Fatal(err)
		}
	}
	provider, upstream := "utc-b", "utc-mb-up"
	if _, err := s.FinalizeFailover(ctx, FailoverFinalization{
		Completion: Completion{
			RequestID: in.RequestID, FinishedAtMS: ptrI(started + 100), Status: "completed", CommitState: "yes",
			DispatchStarted: boolPtr(true), UpstreamStatus: ptrI(200),
			Usage: usageCompleteUsage(ptrI(10), ptrI(0), ptrI(5), "complete"),
		},
		FinalAttempt: &last, EffectiveProvider: &provider, EffectiveUpstream: &upstream, State: "used",
	}); err != nil {
		t.Fatal(err)
	}
	now := started + 5*24*60*60*1000
	for {
		n, err := s.RunRetention(ctx, now)
		if err != nil {
			t.Fatal(err)
		}
		if n == 0 {
			break
		}
	}
	// Keep the range a partial local day so it is read live from facts rather
	// than requiring a prepared full-day cache.
	scope := func(provider, model UsageSelector) UsageScope {
		q := UsageQuery{
			Time: UsageTimeSelection{Kind: "custom", Timezone: "UTC",
				From: time.UnixMilli(usageFactBucketStart(started)).UTC().Format(time.RFC3339Nano),
				To:   time.UnixMilli(usageFactBucketStart(started) + 3*60*60*1000).UTC().Format(time.RFC3339Nano)},
			Endpoint: usageKeySelector("utc-sameunit"), Provider: provider, Model: model,
			Bucket: "hour", Sort: "tokens",
		}
		resolved, err := ResolveUsageQuery(q, time.UnixMilli(now))
		if err != nil {
			t.Fatal(err)
		}
		return resolved
	}
	all := UsageSelector{Mode: "all"}
	got, err := s.ReadUsageSummary(ctx, scope(all, all))
	if err != nil {
		t.Fatal(err)
	}
	metricInt(t, got.Metrics.LogicalRequests, 1)
	metricInt(t, got.Metrics.DispatchConfirmed, 2)
	metricInt(t, got.Metrics.KnownTokens, 45)
	// provider=a + model=mb matches no single unit.
	got, err = s.ReadUsageSummary(ctx, scope(usageKeySelector("utc-a"), usageKeySelector("utc-mb")))
	if err != nil {
		t.Fatal(err)
	}
	metricInt(t, got.Metrics.LogicalRequests, 0)
	metricInt(t, got.Metrics.KnownTokens, 0)
	got, err = s.ReadUsageSummary(ctx, scope(usageKeySelector("utc-b"), usageKeySelector("utc-mb")))
	if err != nil {
		t.Fatal(err)
	}
	metricInt(t, got.Metrics.LogicalRequests, 1)
	metricInt(t, got.Metrics.KnownTokens, 30)
	other, err := s.ReadUsageSummary(ctx, scope(UsageSelector{Mode: "other", Excluded: []string{"utc-a"}}, all))
	if err != nil {
		t.Fatal(err)
	}
	metricInt(t, other.Metrics.LogicalRequests, 1)
	metricInt(t, other.Metrics.KnownTokens, 30)
	if len(got.Providers.Items) == 0 || got.Providers.Items[0].Selector.Key != "utc-b" {
		t.Fatalf("provider ranking = %+v", got.Providers.Items)
	}
}

func TestUsageFactEntryMatchesSelectors(t *testing.T) {
	provider, model := "provider-a", "model-a"
	otherProvider, otherModel := "provider-b", "model-b"
	entry := usageFactEntry{
		EndpointID: "endpoint-a",
		Units: []usageFactUnit{
			{Provider: &provider, Model: &model},
			{Provider: &otherProvider, Model: &otherModel},
		},
	}
	all := UsageSelector{Mode: "all"}
	scoped := usageReadScope{
		endpoint: all, provider: usageKeySelector(provider), model: usageKeySelector(model),
	}
	if !scoped.factEntryMatches(entry) {
		t.Fatal("same-unit provider/model match was rejected")
	}
	// A parent matches only when one unit satisfies both selectors; retaining
	// the complete unit set is what keeps retry and token projections exact.
	split := usageReadScope{
		endpoint: all, provider: usageKeySelector(provider), model: usageKeySelector(otherModel),
	}
	if split.factEntryMatches(entry) {
		t.Fatal("split provider/model match crossed two units")
	}
	parent := usageReadScope{
		endpoint: usageKeySelector("endpoint-b"), provider: all, model: all,
	}
	if parent.factEntryMatches(entry) {
		t.Fatal("parent selector mismatch was accepted")
	}
	if !(&usageReadScope{endpoint: all, provider: all, model: all}).factEntryMatches(entry) {
		t.Fatal("unfiltered entry was rejected")
	}
}

func TestUsageUTCLateCompletionStaysInAdmissionBucket(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	ctx := context.Background()
	started := usageFixtureBaseMS
	in := usageStartInput(9100, "utc-late", "utc-a", "utc-m", started)
	if err := s.StartTurn(ctx, in); err != nil {
		t.Fatal(err)
	}
	// The parent finishes long after admission; retention may only archive it
	// once both the reliable terminal time and the admission bucket are old.
	finished := started + 4*24*60*60*1000
	if err := s.Complete(ctx, Completion{
		RequestID: in.RequestID, FinishedAtMS: &finished, Status: "completed", CommitState: "yes",
		DispatchStarted: boolPtr(true), Usage: usageCompleteUsage(ptrI(10), ptrI(0), ptrI(5), "complete"),
	}); err != nil {
		t.Fatal(err)
	}
	if n, err := s.RunRetention(ctx, finished+1000); err != nil || n != 0 {
		t.Fatalf("terminal time before cutoff deleted detail: %d %v", n, err)
	}
	now := usageFactBucketStart(started) + 5*24*60*60*1000 + usageDetailRetentionMS
	if _, err := s.RunRetention(ctx, now); err != nil {
		t.Fatal(err)
	}
	bucket := usageFactBucketStart(started)
	if got := countRows(t, s, "SELECT COUNT(*) FROM usage_utc_groups WHERE bucket_start_ms=?", bucket); got != 1 {
		t.Fatalf("late completion archived into %d groups, want admission bucket", got)
	}
	scope, err := ResolveUsageQuery(UsageQuery{
		Time: UsageTimeSelection{Kind: "custom", Timezone: "UTC",
			From: time.UnixMilli(usageFactBucketStart(started)).UTC().Format(time.RFC3339Nano),
			To:   time.UnixMilli(usageFactBucketStart(started) + 3*60*60*1000).UTC().Format(time.RFC3339Nano)},
		Endpoint: allSelector(), Provider: allSelector(), Model: allSelector(), Bucket: "hour", Sort: "tokens",
	}, time.UnixMilli(now))
	if err != nil {
		t.Fatal(err)
	}
	got, err := s.ReadUsageSummary(ctx, scope)
	if err != nil {
		t.Fatal(err)
	}
	metricInt(t, got.Metrics.LogicalRequests, 1)
	metricInt(t, got.Metrics.KnownTokens, 15)
}

func allSelector() UsageSelector { return UsageSelector{Mode: "all"} }

func TestUsageUTCKathmanduMidnightIntersectsExpiredBucket(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	ctx := context.Background()
	midnight := time.Date(2024, 2, 24, 18, 15, 0, 0, time.UTC)
	now := midnight.Add(1000 * 24 * time.Hour)
	// Both requests were admitted on Feb 25 in Kathmandu, but 18:20Z
	// belongs to the expired 18:00Z bucket even though it follows the cutoff.
	for i, minute := range []int{20, 35} {
		started := time.Date(2024, 2, 24, 18, minute, 0, 0, time.UTC).UnixMilli()
		in := usageStartInput(9200+i, "utc-cutoff", "utc-a", "utc-m", started)
		if err := s.StartTurn(ctx, in); err != nil {
			t.Fatal(err)
		}
		if err := s.Complete(ctx, Completion{
			RequestID: in.RequestID, FinishedAtMS: ptrI(started + 100), Status: "completed", CommitState: "yes",
			DispatchStarted: boolPtr(true), Usage: usageCompleteUsage(ptrI(10), ptrI(0), ptrI(5), "complete"),
		}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.RunRetention(ctx, now.Add(-24*time.Hour).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if n, err := s.RunUsageUTCRetention(ctx, now.UnixMilli()); err != nil || n != 1 {
		t.Fatalf("expire = %d, %v; want just the 18:00Z group", n, err)
	}
	q := usageQueryForTest("custom", "Asia/Kathmandu", "2024-02-25T00:00:00+05:45", "2024-02-26T00:00:00+05:45", "day")
	got, err := s.ReadUsageSummary(ctx, mustResolveUsageTime(t, q, now))
	if err != nil {
		t.Fatalf("cutoff-straddling day must read retained evidence without a day cache: %v", err)
	}
	metricInt(t, got.Metrics.LogicalRequests, 1)
	metricInt(t, got.Metrics.KnownTokens, 15)
}

func TestUsagePageNeverDrillsBeyond72h(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	ctx := context.Background()
	started := usageFixtureBaseMS
	now := usageArchiveEligible(t, s, 1, started, 10, 0, 3)
	scope, err := ResolveUsageQuery(UsageQuery{
		Time: UsageTimeSelection{Kind: "custom", Timezone: "UTC",
			From: time.UnixMilli(usageFactBucketStart(started)).UTC().Format(time.RFC3339Nano),
			To:   time.UnixMilli(usageFactBucketStart(started) + 3*60*60*1000).UTC().Format(time.RFC3339Nano)},
		Endpoint: allSelector(), Provider: allSelector(), Model: allSelector(), Bucket: "hour", Sort: "tokens",
	}, time.UnixMilli(now))
	if err != nil {
		t.Fatal(err)
	}
	page, err := s.QueryUsageRequests(ctx, UsagePageInput{Scope: scope, Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Items) != 0 || page.More {
		t.Fatalf("old detail page = %+v", page)
	}
	// An old retained detail is also outside the drill interval even though it
	// still participates in history.
	old := usageStartInput(2, "utc-old", "utc-a", "utc-m", started)
	old.Binding.SessionHash = testHash("old-retained")
	if err := s.StartTurn(ctx, old); err != nil {
		t.Fatal(err)
	}
	page, err = s.QueryUsageRequests(ctx, UsagePageInput{Scope: scope, Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Items) != 0 {
		t.Fatalf("retained old detail leaked into page: %+v", page)
	}
}
