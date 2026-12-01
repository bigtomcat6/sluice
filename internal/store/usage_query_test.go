package store

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

func usageSeriesAt(t *testing.T, scope UsageScope, ms int64) UsageSeries {
	t.Helper()
	for _, series := range scope.Buckets {
		if series.FromMS <= ms && ms < series.ToMS {
			return UsageSeries{Bucket: series}
		}
	}
	t.Fatalf("no bucket contains %d", ms)
	return UsageSeries{}
}

func usageSeriesRead(t *testing.T, got UsageAggregate, scope UsageScope, ms int64) UsageSeries {
	t.Helper()
	bucket := usageSeriesAt(t, scope, ms)
	for _, series := range got.Series {
		if series.Bucket == bucket.Bucket {
			return series
		}
	}
	t.Fatalf("series missing bucket %+v", bucket.Bucket)
	return UsageSeries{}
}

func usageRankItem(t *testing.T, ranking UsageRanking, mode string) (UsageRank, bool) {
	t.Helper()
	for _, item := range ranking.Items {
		if item.Selector.Mode == mode {
			return item, true
		}
	}
	return UsageRank{}, false
}

func usageRequestID(n int) string { return fmt.Sprintf("%032x", n) }

func TestUsageRetryAccounting(t *testing.T) {
	ctx := context.Background()
	s, scope := usageFixture(t)

	got, err := s.ReadUsageSummary(ctx, scope)
	if err != nil {
		t.Fatal(err)
	}
	metricInt(t, got.Metrics.LogicalRequests, 1)
	metricInt(t, got.Metrics.Completed, 1)
	metricInt(t, got.Metrics.DispatchConfirmed, 2)
	metricInt(t, got.Metrics.DispatchFalse, 0)
	metricInt(t, got.Metrics.DispatchUnknown, 0)
	metricInt(t, got.Metrics.KnownTokens, 300)
	metricInt(t, got.Metrics.Input, 180)
	metricInt(t, got.Metrics.Output, 120)
	metricInt(t, got.Metrics.Cached, 80)
	metricInt(t, got.Metrics.RetrySucceeded, 1)
	metricInt(t, got.Metrics.LogicalElapsed, 3000)
	if got.Metrics.KnownTokens.Value == nil || *got.Metrics.KnownTokens.Value == 500 {
		t.Fatal("parent final usage was folded into attempt accounting")
	}
	requireUsageSamples(t, got.Metrics.KnownTokens, 2, 2, 0)

	providers := got.Providers.Items
	if len(providers) != 2 {
		t.Fatalf("provider ranks = %d, want 2", len(providers))
	}
	byKey := map[string]UsageRank{}
	for _, item := range providers {
		byKey[item.Selector.Key] = item
	}
	if byKey["provider-a"].Metrics.LogicalRequests == nil || *byKey["provider-a"].Metrics.LogicalRequests != 1 ||
		byKey["provider-b"].Metrics.LogicalRequests == nil || *byKey["provider-b"].Metrics.LogicalRequests != 1 {
		t.Fatalf("provider logical counts = %+v", byKey)
	}
	if byKey["provider-a"].Metrics.KnownTokens.Value == nil || *byKey["provider-a"].Metrics.KnownTokens.Value != 100 ||
		byKey["provider-b"].Metrics.KnownTokens.Value == nil || *byKey["provider-b"].Metrics.KnownTokens.Value != 200 {
		t.Fatalf("provider tokens = %+v", byKey)
	}
	// Groups may share a logical parent, so their request counts are not additive.
	if float64(*byKey["provider-a"].Metrics.LogicalRequests+*byKey["provider-b"].Metrics.LogicalRequests) <= *got.Metrics.LogicalRequests.Value {
		t.Fatal("group request counts were incorrectly forced to add up to the logical total")
	}
	if len(got.Models.Items) != 1 || got.Models.Items[0].Metrics.LogicalRequests == nil || *got.Models.Items[0].Metrics.LogicalRequests != 1 {
		t.Fatalf("model rank = %+v", got.Models.Items)
	}
	metricInt(t, got.Models.Items[0].Metrics.KnownTokens, 300)
	metricInt(t, got.Endpoints.Items[0].Metrics.KnownTokens, 300)

	series := usageSeriesRead(t, got, scope, usageFixtureBaseMS+3*60*60*1000)
	if series.Metrics.LogicalRequests == nil || *series.Metrics.LogicalRequests != 1 {
		t.Fatalf("main bucket logical = %+v", series.Metrics.LogicalRequests)
	}
	if series.Metrics.KnownTokens.Value == nil || *series.Metrics.KnownTokens.Value != 300 {
		t.Fatalf("main bucket tokens = %+v", series.Metrics.KnownTokens)
	}

	page, err := s.QueryUsageRequests(ctx, UsagePageInput{Scope: scope, Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Items) != 1 || page.More {
		t.Fatalf("page = %+v", page)
	}
	row := page.Items[0]
	if len(row.MatchingUnits) != 2 {
		t.Fatalf("matching units = %d, want 2 (no parent compatibility duplicate)", len(row.MatchingUnits))
	}
	for _, unit := range row.MatchingUnits {
		if unit.Number == nil {
			t.Fatal("attempt unit lost its number")
		}
	}
	metricInt(t, row.Metrics.KnownTokens, 300)
	if row.LogicalElapsedMS == nil || *row.LogicalElapsedMS != 3000 || row.LogicalElapsedAvailability != "available" {
		t.Fatalf("logical elapsed = %v %q", row.LogicalElapsedMS, row.LogicalElapsedAvailability)
	}
	if row.Request.PromptTokens == nil || *row.Request.PromptTokens != 100 {
		t.Fatalf("parent final usage projection changed: %+v", row.Request)
	}

	t.Run("dispatch sort uses confirmed count and a stable key tie-break", func(t *testing.T) {
		dispatchScope := usageScopeFor(t, func(q *UsageQuery) {
			q.Endpoint = usageKeySelector(usageFixtureMain)
			q.Sort = "dispatch"
		})
		dispatchSummary, err := s.ReadUsageSummary(ctx, dispatchScope)
		if err != nil {
			t.Fatal(err)
		}
		if len(dispatchSummary.Providers.Items) != 2 || dispatchSummary.Providers.Items[0].Selector.Key != "provider-a" {
			t.Fatalf("dispatch provider order = %+v", dispatchSummary.Providers.Items)
		}
	})

	t.Run("parent status filters the logical set", func(t *testing.T) {
		completedScope := usageScopeFor(t, func(q *UsageQuery) {
			q.Endpoint = usageKeySelector(usageFixtureMain)
			q.Status = "completed"
		})
		completedSummary, err := s.ReadUsageSummary(ctx, completedScope)
		if err != nil {
			t.Fatal(err)
		}
		metricInt(t, completedSummary.Metrics.LogicalRequests, 1)
		failedScope := usageScopeFor(t, func(q *UsageQuery) {
			q.Endpoint = usageKeySelector(usageFixtureMain)
			q.Status = "failed"
		})
		failedSummary, err := s.ReadUsageSummary(ctx, failedScope)
		if err != nil {
			t.Fatal(err)
		}
		metricInt(t, failedSummary.Metrics.LogicalRequests, 0)
	})

	t.Run("same provider repeated attempt counts one logical parent", func(t *testing.T) {
		s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
		in := usageStartInput(2001, "usage-same-provider", "same-provider", "same-model", usageFixtureBaseMS+60*60*1000)
		if err := s.StartTurn(ctx, in); err != nil {
			t.Fatal(err)
		}
		usageAddAttempt(t, s, in, 1, "same-provider", in.StartedAtMS)
		usageFinishAttempt(t, s, in, 1, "same-provider", in.StartedAtMS+100, "completed",
			usageCompleteUsage(ptrI(10), ptrI(0), ptrI(5), "complete"), boolPtr(true), ptrI(200))
		usageAddAttempt(t, s, in, 2, "same-provider", in.StartedAtMS+200)
		last := usageFinishAttempt(t, s, in, 2, "same-provider", in.StartedAtMS+300, "completed",
			usageCompleteUsage(ptrI(20), ptrI(0), ptrI(10), "complete"), boolPtr(true), ptrI(200))
		provider, upstream := "same-provider", in.UpstreamModel
		if _, err := s.FinalizeFailover(ctx, FailoverFinalization{
			Completion:   Completion{RequestID: in.RequestID, FinishedAtMS: ptrI(in.StartedAtMS + 400), Status: "completed", CommitState: "yes", DispatchStarted: boolPtr(true)},
			FinalAttempt: &last, EffectiveProvider: &provider, EffectiveUpstream: &upstream, State: "used",
		}); err != nil {
			t.Fatal(err)
		}
		scope := usageScopeFor(t, func(q *UsageQuery) { q.Endpoint = usageKeySelector("usage-same-provider") })
		summary, err := s.ReadUsageSummary(ctx, scope)
		if err != nil {
			t.Fatal(err)
		}
		metricInt(t, summary.Metrics.LogicalRequests, 1)
		metricInt(t, summary.Metrics.DispatchConfirmed, 2)
		metricInt(t, summary.Metrics.KnownTokens, 45)
		metricInt(t, summary.Metrics.RetrySucceeded, 1)
		if len(summary.Providers.Items) != 1 {
			t.Fatalf("same-provider rank groups = %+v", summary.Providers.Items)
		}
		if got := summary.Providers.Items[0].Metrics.LogicalRequests; got == nil || *got != 1 {
			t.Fatalf("same-provider logical = %v", got)
		}
		if got := summary.Providers.Items[0].Metrics.DispatchConfirmed; got == nil || *got != 2 {
			t.Fatalf("same-provider dispatch = %v", got)
		}
	})
}

func TestUsageSameUnitAndOtherUnion(t *testing.T) {
	ctx := context.Background()
	s, _ := usageFixture(t)
	usageAddSingleAttemptParent(t, s, 2101, usageFixtureSameUnit, "unit-a", "model1", usageFixtureBaseMS+60*60*1000,
		usageCompleteUsage(ptrI(1), ptrI(0), ptrI(1), "complete"))
	usageAddSingleAttemptParent(t, s, 2102, usageFixtureSameUnit, "unit-b", "model2", usageFixtureBaseMS+61*60*1000,
		usageCompleteUsage(ptrI(1), ptrI(0), ptrI(1), "complete"))

	t.Run("provider and model must match the same unit", func(t *testing.T) {
		scope := usageScopeFor(t, func(q *UsageQuery) {
			q.Endpoint = usageKeySelector(usageFixtureSameUnit)
			q.Provider = usageKeySelector("unit-a")
			q.Model = usageKeySelector("model2")
		})
		summary, err := s.ReadUsageSummary(ctx, scope)
		if err != nil {
			t.Fatal(err)
		}
		metricInt(t, summary.Metrics.LogicalRequests, 0)
		page, err := s.QueryUsageRequests(ctx, UsagePageInput{Scope: scope, Limit: 10})
		if err != nil || len(page.Items) != 0 {
			t.Fatalf("cross-unit match: %+v %v", page, err)
		}

		scope = usageScopeFor(t, func(q *UsageQuery) {
			q.Endpoint = usageKeySelector(usageFixtureSameUnit)
			q.Provider = usageKeySelector("unit-a")
			q.Model = usageKeySelector("model1")
		})
		summary, err = s.ReadUsageSummary(ctx, scope)
		if err != nil {
			t.Fatal(err)
		}
		metricInt(t, summary.Metrics.LogicalRequests, 1)
		metricInt(t, summary.Metrics.DispatchConfirmed, 1)
	})

	t.Run("false unit associates without consumption", func(t *testing.T) {
		scope := usageScopeFor(t, func(q *UsageQuery) {
			q.Endpoint = usageKeySelector(usageFixtureOther)
			q.Provider = usageKeySelector("false-provider")
		})
		summary, err := s.ReadUsageSummary(ctx, scope)
		if err != nil {
			t.Fatal(err)
		}
		metricInt(t, summary.Metrics.LogicalRequests, 1)
		metricInt(t, summary.Metrics.DispatchFalse, 1)
		metricInt(t, summary.Metrics.DispatchConfirmed, 0)
		metricInt(t, summary.Metrics.KnownTokens, 0)
		requireUsageAvailability(t, summary.Metrics.KnownTokens, "empty")
		requireUsageSamples(t, summary.Metrics.KnownTokens, 0, 0, 0)
		page, err := s.QueryUsageRequests(ctx, UsagePageInput{Scope: scope, Limit: 10})
		if err != nil || len(page.Items) != 1 || len(page.Items[0].MatchingUnits) != 1 {
			t.Fatalf("false page = %+v %v", page, err)
		}
		unit := page.Items[0].MatchingUnits[0]
		if unit.DispatchStarted == nil || *unit.DispatchStarted || unit.EvidenceSource != "observed" {
			t.Fatalf("false unit = %+v", unit)
		}
	})

	t.Run("zero unit parent only matches without a unit filter", func(t *testing.T) {
		scope := usageScopeFor(t, func(q *UsageQuery) { q.Endpoint = usageKeySelector(usageFixtureZero) })
		summary, err := s.ReadUsageSummary(ctx, scope)
		if err != nil {
			t.Fatal(err)
		}
		metricInt(t, summary.Metrics.LogicalRequests, 1)
		metricInt(t, summary.Metrics.DispatchConfirmed, 0)
		requireUsageSamples(t, summary.Metrics.DispatchConfirmed, 0, 0, 0)
		page, err := s.QueryUsageRequests(ctx, UsagePageInput{Scope: scope, Limit: 10})
		if err != nil || len(page.Items) != 1 || len(page.Items[0].MatchingUnits) != 0 {
			t.Fatalf("zero-unit page = %+v %v", page, err)
		}
		scope = usageScopeFor(t, func(q *UsageQuery) {
			q.Endpoint = usageKeySelector(usageFixtureZero)
			q.Provider = usageKeySelector("zero-provider")
		})
		summary, err = s.ReadUsageSummary(ctx, scope)
		if err != nil {
			t.Fatal(err)
		}
		metricInt(t, summary.Metrics.LogicalRequests, 0)
	})

	t.Run("legacy parent without dispatch evidence stays unknown", func(t *testing.T) {
		scope := usageScopeFor(t, func(q *UsageQuery) {
			q.Endpoint = usageKeySelector(usageFixtureOther)
			q.Provider = usageKeySelector("legacy-provider")
		})
		summary, err := s.ReadUsageSummary(ctx, scope)
		if err != nil {
			t.Fatal(err)
		}
		metricInt(t, summary.Metrics.LogicalRequests, 1)
		metricInt(t, summary.Metrics.DispatchUnknown, 1)
		if summary.Metrics.KnownTokens.Value != nil || summary.Metrics.KnownTokens.Availability != "unknown" {
			t.Fatalf("legacy token evidence = %+v", summary.Metrics.KnownTokens)
		}
		page, err := s.QueryUsageRequests(ctx, UsagePageInput{Scope: scope, Limit: 10})
		if err != nil || len(page.Items) != 1 || len(page.Items[0].MatchingUnits) != 1 {
			t.Fatalf("legacy page = %+v %v", page, err)
		}
		unit := page.Items[0].MatchingUnits[0]
		if unit.Number != nil || unit.DispatchStarted != nil || unit.EvidenceSource != "unknown" {
			t.Fatalf("legacy unit = %+v", unit)
		}
	})

	t.Run("missing identity is Unknown and never Other", func(t *testing.T) {
		dimension := newUsageDimension("tokens")
		unit := usageUnitForTest(boolPtr(true), "completed", completeUsage(ptrI(1), ptrI(0), ptrI(1), "complete"))
		unit.View.Provider = nil
		unit.View.Model = usageStringPtr("known-model")
		parent := usageParentForTest("completed", usageFixtureBaseMS, usageFixtureBaseMS+100)
		if err := dimension.addParent(parent, []usageUnit{unit}, []usageUnit{unit}, usageProviderIdentity); err != nil {
			t.Fatal(err)
		}
		result := dimension.finalize()
		ranking := usageDimensionRanking(dimension, result, nil)
		if len(ranking.Items) != 1 || ranking.Items[0].Selector.Mode != "unknown" {
			t.Fatalf("missing identity rank = %+v", ranking.Items)
		}
		if outside := usageUnitsOutside([]usageUnit{unit}, map[string]bool{}, usageProviderIdentity); len(outside) != 0 {
			t.Fatalf("missing identity leaked into Other: %+v", outside)
		}
	})

	t.Run("other is a parent union and keeps historical identities", func(t *testing.T) {
		other := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
		usageAddProviderGroups(t, other, usageFixtureUnion, 20, 1000)

		shared := usageStartInput(3200, usageFixtureUnion, "retired-provider", "group-model", usageFixtureBaseMS+30*60*1000)
		if err := other.StartTurn(ctx, shared); err != nil {
			t.Fatal(err)
		}
		usageAddAttempt(t, other, shared, 1, "retired-provider", shared.StartedAtMS)
		usageFinishAttempt(t, other, shared, 1, "retired-provider", shared.StartedAtMS+100, "completed",
			usageCompleteUsage(ptrI(2), ptrI(0), ptrI(2), "complete"), boolPtr(true), ptrI(200))
		usageAddAttempt(t, other, shared, 2, "other-provider", shared.StartedAtMS+200)
		last := usageFinishAttempt(t, other, shared, 2, "other-provider", shared.StartedAtMS+300, "completed",
			usageCompleteUsage(ptrI(2), ptrI(0), ptrI(2), "complete"), boolPtr(true), ptrI(200))
		provider, upstream := "other-provider", shared.UpstreamModel
		if _, err := other.FinalizeFailover(ctx, FailoverFinalization{
			Completion:   Completion{RequestID: shared.RequestID, FinishedAtMS: ptrI(shared.StartedAtMS + 400), Status: "completed", CommitState: "yes", DispatchStarted: boolPtr(true)},
			FinalAttempt: &last, EffectiveProvider: &provider, EffectiveUpstream: &upstream, State: "used",
		}); err != nil {
			t.Fatal(err)
		}
		usageAddCompatParent(t, other, 3201, usageFixtureUnion, "retired-provider", "group-model",
			usageFixtureBaseMS+31*60*1000, boolPtr(true), usageCompleteUsage(ptrI(1), ptrI(0), ptrI(1), "complete"))
		usageAddCompatParent(t, other, 3202, usageFixtureUnion, "other-provider", "group-model",
			usageFixtureBaseMS+32*60*1000, boolPtr(true), usageCompleteUsage(ptrI(1), ptrI(0), ptrI(1), "complete"))

		scope := usageScopeFor(t, func(q *UsageQuery) { q.Endpoint = usageKeySelector(usageFixtureUnion) })
		summary, err := other.ReadUsageSummary(ctx, scope)
		if err != nil {
			t.Fatal(err)
		}
		metricInt(t, summary.Metrics.LogicalRequests, 23)
		otherRank, ok := usageRankItem(t, summary.Providers, "other")
		if !ok {
			t.Fatalf("provider ranking has no Other row: %+v", summary.Providers.Items)
		}
		if len(otherRank.Selector.Excluded) != 20 || !slices.IsSorted(otherRank.Selector.Excluded) {
			t.Fatalf("Other exclusions = %v", otherRank.Selector.Excluded)
		}
		if !slices.Contains(otherRank.Selector.Excluded, "unknown") || slices.Contains(otherRank.Selector.Excluded, "retired-provider") {
			t.Fatalf("Other exclusions = %v", otherRank.Selector.Excluded)
		}
		if otherRank.Metrics.LogicalRequests == nil || *otherRank.Metrics.LogicalRequests != 3 {
			t.Fatalf("Other logical union = %+v, want 3 (shared parent counted once)", otherRank.Metrics.LogicalRequests)
		}
		if otherRank.Metrics.DispatchConfirmed == nil || *otherRank.Metrics.DispatchConfirmed != 4 {
			t.Fatalf("Other dispatch = %+v, want 4", otherRank.Metrics.DispatchConfirmed)
		}
		if _, ok := usageRankItem(t, summary.Providers, "unknown"); ok {
			t.Fatal("literal provider key 'unknown' became the typed Unknown bucket")
		}

		otherScope := usageScopeFor(t, func(q *UsageQuery) {
			q.Endpoint = usageKeySelector(usageFixtureUnion)
			q.Provider = otherRank.Selector
		})
		otherSummary, err := other.ReadUsageSummary(ctx, otherScope)
		if err != nil {
			t.Fatal(err)
		}
		metricInt(t, otherSummary.Metrics.LogicalRequests, 3)
		page, err := other.QueryUsageRequests(ctx, UsagePageInput{Scope: otherScope, Limit: 10})
		if err != nil || len(page.Items) != 3 {
			t.Fatalf("Other page = %+v %v", page, err)
		}

		literalScope := usageScopeFor(t, func(q *UsageQuery) {
			q.Endpoint = usageKeySelector(usageFixtureUnion)
			q.Provider = usageKeySelector("unknown")
		})
		literal, err := other.ReadUsageSummary(ctx, literalScope)
		if err != nil {
			t.Fatal(err)
		}
		metricInt(t, literal.Metrics.LogicalRequests, 1)
		if len(literal.Providers.Items) != 1 || !reflect.DeepEqual(literal.Providers.Items[0].Selector, usageKeySelector("unknown")) {
			t.Fatalf("literal unknown rank = %+v", literal.Providers.Items)
		}

		missingScope := usageScopeFor(t, func(q *UsageQuery) {
			q.Endpoint = usageKeySelector(usageFixtureUnion)
			q.Provider = UsageSelector{Mode: "unknown"}
		})
		missing, err := other.ReadUsageSummary(ctx, missingScope)
		if err != nil {
			t.Fatal(err)
		}
		metricInt(t, missing.Metrics.LogicalRequests, 0)

		retiredScope := usageScopeFor(t, func(q *UsageQuery) {
			q.Endpoint = usageKeySelector(usageFixtureUnion)
			q.Provider = usageKeySelector("retired-provider")
		})
		retired, err := other.ReadUsageSummary(ctx, retiredScope)
		if err != nil {
			t.Fatal(err)
		}
		metricInt(t, retired.Metrics.LogicalRequests, 2)
	})
}

func TestUsagePartialAndOverflow(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))

	in := usageStartInput(2201, usageFixturePartial, "partial-provider", "partial-model", usageFixtureBaseMS+60*60*1000)
	if err := s.StartTurn(ctx, in); err != nil {
		t.Fatal(err)
	}
	usageAddAttempt(t, s, in, 1, "partial-provider", in.StartedAtMS)
	usageFinishAttempt(t, s, in, 1, "partial-provider", in.StartedAtMS+100, "completed",
		usageCompleteUsage(ptrI(10), nil, nil, "partial"), boolPtr(true), ptrI(200))
	usageAddAttempt(t, s, in, 2, "partial-provider", in.StartedAtMS+200)
	last := usageFinishAttempt(t, s, in, 2, "partial-provider", in.StartedAtMS+300, "completed",
		usageCompleteUsage(nil, nil, ptrI(5), "partial"), boolPtr(true), ptrI(200))
	provider, upstream := "partial-provider", in.UpstreamModel
	if _, err := s.FinalizeFailover(ctx, FailoverFinalization{
		Completion: Completion{RequestID: in.RequestID, FinishedAtMS: ptrI(in.StartedAtMS + 400), Status: "completed", CommitState: "yes", DispatchStarted: boolPtr(true),
			Usage: usageCompleteUsage(ptrI(999), ptrI(0), ptrI(999), "complete")},
		FinalAttempt: &last, EffectiveProvider: &provider, EffectiveUpstream: &upstream, State: "used",
	}); err != nil {
		t.Fatal(err)
	}

	scope := usageScopeFor(t, func(q *UsageQuery) { q.Endpoint = usageKeySelector(usageFixturePartial) })
	summary, err := s.ReadUsageSummary(ctx, scope)
	if err != nil {
		t.Fatal(err)
	}
	metricInt(t, summary.Metrics.KnownTokens, 15)
	requireUsageAvailability(t, summary.Metrics.KnownTokens, "partial")
	requireUsageSamples(t, summary.Metrics.KnownTokens, 0, 2, 2)
	metricInt(t, summary.Metrics.Input, 10)
	requireUsageAvailability(t, summary.Metrics.Input, "partial")
	metricInt(t, summary.Metrics.Output, 5)
	requireUsageAvailability(t, summary.Metrics.Output, "partial")
	if summary.Metrics.Cached.Value != nil {
		t.Fatalf("all-unknown cache value = %+v", summary.Metrics.Cached)
	}
	requireUsageAvailability(t, summary.Metrics.Cached, "unknown")
	requireUsageSamples(t, summary.Metrics.Cached, 0, 2, 2)

	overflow := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	huge := usageStartInput(2301, usageFixtureOverflow, "overflow-provider", "overflow-model", usageFixtureBaseMS+60*60*1000)
	if err := overflow.StartTurn(ctx, huge); err != nil {
		t.Fatal(err)
	}
	usageAddAttempt(t, overflow, huge, 1, "overflow-provider", huge.StartedAtMS)
	usageFinishAttempt(t, overflow, huge, 1, "overflow-provider", huge.StartedAtMS+100, "completed",
		usageCompleteUsage(ptrI(maxUsageSafeInteger), ptrI(0), ptrI(maxUsageSafeInteger), "complete"), boolPtr(true), ptrI(200))
	usageAddAttempt(t, overflow, huge, 2, "overflow-provider", huge.StartedAtMS+200)
	last = usageFinishAttempt(t, overflow, huge, 2, "overflow-provider", huge.StartedAtMS+300, "completed",
		usageCompleteUsage(ptrI(maxUsageSafeInteger), ptrI(0), ptrI(maxUsageSafeInteger), "complete"), boolPtr(true), ptrI(200))
	provider, upstream = "overflow-provider", huge.UpstreamModel
	if _, err := overflow.FinalizeFailover(ctx, FailoverFinalization{
		Completion:   Completion{RequestID: huge.RequestID, FinishedAtMS: ptrI(huge.StartedAtMS + 400), Status: "completed", CommitState: "yes", DispatchStarted: boolPtr(true)},
		FinalAttempt: &last, EffectiveProvider: &provider, EffectiveUpstream: &upstream, State: "used",
	}); err != nil {
		t.Fatal(err)
	}

	scope = usageScopeFor(t, func(q *UsageQuery) { q.Endpoint = usageKeySelector(usageFixtureOverflow) })
	summary, err = overflow.ReadUsageSummary(ctx, scope)
	if err != nil {
		t.Fatal(err)
	}
	metricInt(t, summary.Metrics.LogicalRequests, 1)
	metricInt(t, summary.Metrics.DispatchConfirmed, 2)
	for name, metric := range map[string]UsageMetric{
		"input": summary.Metrics.Input, "output": summary.Metrics.Output, "known_tokens": summary.Metrics.KnownTokens,
	} {
		if metric.Value != nil || metric.Availability != "numeric_unavailable" {
			t.Fatalf("%s overflow = %+v", name, metric)
		}
	}
	requireUsageSamples(t, summary.Metrics.KnownTokens, 2, 2, 0)
	if summary.Providers.Items == nil || len(summary.Providers.Items) != 0 || summary.Providers.Availability != "numeric_unavailable" {
		t.Fatalf("overflow ranking = %+v", summary.Providers)
	}
	series := usageSeriesRead(t, summary, scope, usageFixtureBaseMS+60*60*1000)
	if series.Metrics.KnownTokens.Value != nil || series.Metrics.KnownTokens.Availability != "numeric_unavailable" {
		t.Fatalf("overflow series tokens = %+v", series.Metrics.KnownTokens)
	}
	if series.Metrics.LogicalRequests == nil || *series.Metrics.LogicalRequests != 1 {
		t.Fatalf("overflow series logical = %+v", series.Metrics.LogicalRequests)
	}
}

func TestUsageBudgetNoPartial(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	s, scope := usageFixture(t)
	got, err := s.ReadUsageSummary(ctx, scope)
	if err == nil {
		t.Fatal("cancelled context returned a summary")
	}
	var se *Error
	if !errors.As(err, &se) || se.Code != CodeSnapshotTimeout {
		t.Fatalf("cancelled summary error = %v, want %s", err, CodeSnapshotTimeout)
	}
	if got.Metrics.LogicalRequests.Value != nil || got.Series != nil || got.Providers.Items != nil || got.Models.Items != nil || got.Endpoints.Items != nil {
		t.Fatalf("cancelled summary returned a partial aggregate: %+v", got)
	}
	page, err := s.QueryUsageRequests(ctx, UsagePageInput{Scope: scope, Limit: 10})
	if err == nil || page.Items != nil || page.More {
		t.Fatalf("cancelled page returned a partial result: %+v %v", page, err)
	}

	bulk := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	usageAddProviderGroups(t, bulk, usageFixtureBulk, usageMaxGroups+1, 1000)
	scope = usageScopeFor(t, func(q *UsageQuery) { q.Endpoint = usageKeySelector(usageFixtureBulk) })
	got, err = bulk.ReadUsageSummary(context.Background(), scope)
	if err == nil {
		t.Fatal("4097 distinct groups returned a truncated success")
	}
	if !errors.As(err, &se) || (se.Code != CodeSnapshotOverflow && se.Code != CodeSnapshotTimeout) {
		t.Fatalf("group budget error = %v", err)
	}
	if got.Metrics.LogicalRequests.Value != nil || got.Series != nil || got.Providers.Items != nil {
		t.Fatalf("group budget returned a partial aggregate: %+v", got)
	}
}

func TestUsageSummarySingleRead(t *testing.T) {
	ctx := context.Background()

	t.Run("write before first select is visible", func(t *testing.T) {
		s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
		usageAddProviderGroups(t, s, usageFixtureSingle, 21, 1000)
		scope := usageScopeFor(t, func(q *UsageQuery) { q.Endpoint = usageKeySelector(usageFixtureSingle) })
		baseline, err := s.ReadUsageSummary(ctx, scope)
		if err != nil {
			t.Fatal(err)
		}
		before := true
		hookCtx := context.WithValue(ctx, usageReadHookKey{}, func(stage string) {
			if stage != "before-first-select" || !before {
				return
			}
			before = false
			usageAddCompatParent(t, s, 3500, usageFixtureSingle, "late-provider", "group-model",
				usageFixtureBaseMS+30*time.Minute.Milliseconds(), boolPtr(true),
				usageCompleteUsage(ptrI(5000), ptrI(0), ptrI(1), "complete"))
		})
		got, err := s.ReadUsageSummary(hookCtx, scope)
		if err != nil {
			t.Fatal(err)
		}
		if got.Metrics.LogicalRequests.Value == nil || baseline.Metrics.LogicalRequests.Value == nil {
			t.Fatal("logical count missing")
		}
		if *got.Metrics.LogicalRequests.Value != *baseline.Metrics.LogicalRequests.Value+1 {
			t.Fatalf("pre-select write logical = %v, baseline %v", *got.Metrics.LogicalRequests.Value, *baseline.Metrics.LogicalRequests.Value)
		}
		found := false
		for _, item := range got.Providers.Items {
			if item.Selector.Mode == "key" && item.Selector.Key == "late-provider" {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("pre-select write missing from provider ranking: %+v", got.Providers.Items)
		}
		series := usageSeriesRead(t, got, scope, usageFixtureBaseMS+30*time.Minute.Milliseconds())
		if series.Metrics.LogicalRequests == nil || *series.Metrics.LogicalRequests == 0 {
			t.Fatalf("pre-select write missing from series: %+v", series.Metrics.LogicalRequests)
		}
	})

	t.Run("write after first read stays out of every component", func(t *testing.T) {
		s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
		usageAddProviderGroups(t, s, usageFixtureSingle, 20, 1000)
		bottom := usageStartInput(3501, usageFixtureSingle, "provider-20", "group-model", usageFixtureFromMS+int64(30*time.Second/time.Millisecond))
		if err := s.StartTurn(ctx, bottom); err != nil {
			t.Fatal(err)
		}
		scope := usageScopeFor(t, func(q *UsageQuery) {
			q.Endpoint = usageKeySelector(usageFixtureSingle)
			q.Sort = "dispatch"
		})
		baseline, err := s.ReadUsageSummary(ctx, scope)
		if err != nil {
			t.Fatal(err)
		}
		written := false
		hookCtx := context.WithValue(ctx, usageReadHookKey{}, func(stage string) {
			if stage != "after-first-parent" || written {
				return
			}
			written = true
			usageAddAttempt(t, s, bottom, 1, "provider-20", bottom.StartedAtMS)
			usageFinishAttempt(t, s, bottom, 1, "provider-20", bottom.StartedAtMS+100, "completed",
				usageCompleteUsage(ptrI(1), ptrI(0), ptrI(1), "complete"), boolPtr(true), ptrI(200))
		})
		got, err := s.ReadUsageSummary(hookCtx, scope)
		if err != nil {
			t.Fatal(err)
		}
		if !written {
			t.Fatal("single-read hook did not write the new attempt")
		}
		if !reflect.DeepEqual(got, baseline) {
			t.Fatalf("post-first-read write changed the aggregate\n got %+v\nwant %+v", got, baseline)
		}
	})
}

func TestUsagePageLiveRetention(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	r1 := usageAddCompatParent(t, s, 4001, usageFixtureLive, "live-a", "live-model",
		usageFixtureBaseMS+3*60*60*1000, boolPtr(true), usageCompleteUsage(ptrI(10), ptrI(0), ptrI(1), "complete"))
	r2 := usageAddCompatParent(t, s, 4002, usageFixtureLive, "live-b", "live-model",
		usageFixtureBaseMS+2*60*60*1000, boolPtr(true), usageCompleteUsage(ptrI(20), ptrI(0), ptrI(1), "complete"))
	r3 := usageStartInput(4003, usageFixtureLive, "live-c", "live-model", usageFixtureBaseMS+60*60*1000)
	if err := s.StartTurn(ctx, r3); err != nil {
		t.Fatal(err)
	}

	scope := usageScopeFor(t, func(q *UsageQuery) { q.Endpoint = usageKeySelector(usageFixtureLive) })
	first, err := s.QueryUsageRequests(ctx, UsagePageInput{Scope: scope, Limit: 2})
	if err != nil {
		t.Fatal(err)
	}
	if len(first.Items) != 2 || !first.More || first.Items[0].Request.RequestID != r1.RequestID || first.Items[1].Request.RequestID != r2.RequestID {
		t.Fatalf("first page = %+v", first)
	}

	if err := s.Complete(ctx, Completion{
		RequestID: r3.RequestID, FinishedAtMS: ptrI(r3.StartedAtMS + 100), Status: "completed",
		CommitState: "yes", DispatchStarted: boolPtr(true),
		Usage: usageCompleteUsage(ptrI(10), ptrI(0), ptrI(5), "complete"),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec("DELETE FROM request_records WHERE request_id=?", r2.RequestID); err != nil {
		t.Fatal(err)
	}

	afterTime, afterID := first.Items[1].Request.StartedAtMS, first.Items[1].Request.RequestID
	second, err := s.QueryUsageRequests(ctx, UsagePageInput{Scope: scope, Limit: 2, AfterTimeMS: &afterTime, AfterID: afterID})
	if err != nil {
		t.Fatal(err)
	}
	if len(second.Items) != 1 || second.More {
		t.Fatalf("second page = %+v", second)
	}
	row := second.Items[0]
	if row.Request.RequestID != r3.RequestID || row.Request.Status != "completed" {
		t.Fatalf("second page row = %+v", row.Request)
	}
	metricInt(t, row.Metrics.KnownTokens, 15)
	metricInt(t, row.Metrics.DispatchConfirmed, 1)
}

func TestUsageRecoveredAttempt(t *testing.T) {
	ctx := context.Background()
	const recoveredEndpoint = "usage-recovered"
	recoveredAt := usageFixtureBaseMS + 2*60*60*1000

	// Startup recovery marks the parent and every unfinished attempt
	// interrupted in one transaction but intentionally leaves
	// failover_state='attempting'. That recovered state must not read as
	// corrupt metadata, and recovery must not become a finish time.
	t.Run("unfinished attempt", func(t *testing.T) {
		s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
		s.now = func() int64 { return recoveredAt }
		in := usageStartInput(2401, recoveredEndpoint, "recovered-provider", "recovered-model", usageFixtureBaseMS+60*60*1000)
		if err := s.StartTurn(ctx, in); err != nil {
			t.Fatal(err)
		}
		usageAddAttempt(t, s, in, 1, "recovered-provider", in.StartedAtMS)
		if err := s.RecoverInterrupted(ctx); err != nil {
			t.Fatal(err)
		}

		scope := usageScopeFor(t, func(q *UsageQuery) { q.Endpoint = usageKeySelector(recoveredEndpoint) })
		summary, err := s.ReadUsageSummary(ctx, scope)
		if err != nil {
			t.Fatalf("recovered summary: %v", err)
		}
		metricInt(t, summary.Metrics.LogicalRequests, 1)
		metricInt(t, summary.Metrics.Interrupted, 1)
		metricInt(t, summary.Metrics.Inflight, 0)
		metricInt(t, summary.Metrics.DispatchUnknown, 1)
		metricInt(t, summary.Metrics.DispatchConfirmed, 0)
		requireUsageAvailability(t, summary.Metrics.KnownTokens, "unknown")
		requireUsageSamples(t, summary.Metrics.KnownTokens, 0, 1, 1)
		requireUsageAvailability(t, summary.Metrics.LogicalElapsed, "unknown")
		requireUsageSamples(t, summary.Metrics.LogicalElapsed, 0, 1, 1)

		page, err := s.QueryUsageRequests(ctx, UsagePageInput{Scope: scope, Limit: 10})
		if err != nil {
			t.Fatalf("recovered page: %v", err)
		}
		if len(page.Items) != 1 || page.More {
			t.Fatalf("recovered page = %+v", page)
		}
		row := page.Items[0]
		if row.Request.Status != "interrupted" || row.Request.FinishedAtMS != nil ||
			row.Request.RecoveredAtMS == nil || *row.Request.RecoveredAtMS != recoveredAt ||
			row.Request.AttemptCount != 1 || row.Request.FailoverState != "attempting" {
			t.Fatalf("recovered request metadata changed: %+v", row.Request)
		}
		if len(row.MatchingUnits) != 1 {
			t.Fatalf("recovered matching units = %+v", row.MatchingUnits)
		}
		unit := row.MatchingUnits[0]
		if unit.Number == nil || *unit.Number != 1 || unit.DispatchStarted != nil || unit.EvidenceSource != "unknown" {
			t.Fatalf("recovered unit evidence changed: %+v", unit)
		}
		if unit.Provider == nil || *unit.Provider != "recovered-provider" || unit.Model == nil || *unit.Model != "recovered-model" {
			t.Fatalf("recovered attempt identity lost: %+v", unit)
		}
		if row.LogicalElapsedMS != nil || row.LogicalElapsedAvailability != "unknown" {
			t.Fatalf("recovery fabricated a finish: %v %q", row.LogicalElapsedMS, row.LogicalElapsedAvailability)
		}
		requireUsageAvailability(t, row.Metrics.KnownTokens, "unknown")
		requireUsageAvailability(t, row.Metrics.LogicalElapsed, "unknown")
	})

	t.Run("attempt after a finished attempt", func(t *testing.T) {
		s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
		s.now = func() int64 { return recoveredAt }
		in := usageStartInput(2402, recoveredEndpoint, "recovered-provider", "recovered-model", usageFixtureBaseMS+60*60*1000)
		if err := s.StartTurn(ctx, in); err != nil {
			t.Fatal(err)
		}
		usageAddAttempt(t, s, in, 1, "recovered-provider", in.StartedAtMS)
		if err := s.FinishAttempt(ctx, AttemptOutcome{
			RequestID: in.RequestID, Number: 1, FinishedAtMS: in.StartedAtMS + 100,
			Status: "failed", CommitState: "no", UpstreamStatus: ptrI(503), DispatchStarted: boolPtr(true),
		}); err != nil {
			t.Fatal(err)
		}
		usageAddAttempt(t, s, in, 2, "recovered-provider", in.StartedAtMS+200)
		if err := s.RecoverInterrupted(ctx); err != nil {
			t.Fatal(err)
		}

		scope := usageScopeFor(t, func(q *UsageQuery) { q.Endpoint = usageKeySelector(recoveredEndpoint) })
		summary, err := s.ReadUsageSummary(ctx, scope)
		if err != nil {
			t.Fatalf("recovered retry summary: %v", err)
		}
		metricInt(t, summary.Metrics.LogicalRequests, 1)
		metricInt(t, summary.Metrics.Interrupted, 1)
		metricInt(t, summary.Metrics.DispatchConfirmed, 1)
		metricInt(t, summary.Metrics.DispatchUnknown, 1)
		metricInt(t, summary.Metrics.AttemptFailed, 1)
		requireUsageAvailability(t, summary.Metrics.LogicalElapsed, "unknown")

		page, err := s.QueryUsageRequests(ctx, UsagePageInput{Scope: scope, Limit: 10})
		if err != nil {
			t.Fatalf("recovered retry page: %v", err)
		}
		if len(page.Items) != 1 || page.More {
			t.Fatalf("recovered retry page = %+v", page)
		}
		row := page.Items[0]
		if row.Request.AttemptCount != 2 || row.Request.FailoverState != "attempting" || row.Request.FinishedAtMS != nil {
			t.Fatalf("recovered retry metadata changed: %+v", row.Request)
		}
		if len(row.MatchingUnits) != 2 {
			t.Fatalf("recovered retry units = %+v", row.MatchingUnits)
		}
		first, second := row.MatchingUnits[0], row.MatchingUnits[1]
		if first.Number == nil || *first.Number != 1 || first.DispatchStarted == nil || !*first.DispatchStarted || first.EvidenceSource != "observed" {
			t.Fatalf("finished attempt evidence lost: %+v", first)
		}
		if second.Number == nil || *second.Number != 2 || second.DispatchStarted != nil || second.EvidenceSource != "unknown" {
			t.Fatalf("recovered attempt evidence changed: %+v", second)
		}
		if row.LogicalElapsedMS != nil || row.LogicalElapsedAvailability != "unknown" {
			t.Fatalf("recovery fabricated a finish: %v %q", row.LogicalElapsedMS, row.LogicalElapsedAvailability)
		}
	})
}

// A route may dispatch up to four attempts. Every terminal shape must remain
// readable through the page, summary and calendar projections, and the matching
// units must stay in their real 1..n order. These parents are written through
// the production admission/attempt/finalization paths rather than by direct SQL.
func TestUsageFourAttemptParentsReadable(t *testing.T) {
	ctx := context.Background()
	const endpoint = "usage-four"
	for _, tc := range []struct {
		name     string
		attempts int
		outcome  string
	}{
		{"three used", 3, "used"},
		{"four used", 4, "used"},
		{"three failed", 3, "failed"},
		{"four failed", 4, "failed"},
		{"three interrupted", 3, "interrupted"},
		{"four interrupted", 4, "interrupted"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
			usageAddAttemptChain(t, s, tc.attempts, endpoint, "four-model", usageFixtureBaseMS+60*60*1000, tc.outcome)
			day := time.UnixMilli(usageFixtureBaseMS).UTC().Format(time.DateOnly)
			scope := usageScopeFor(t, func(q *UsageQuery) { q.Endpoint = usageKeySelector(endpoint) })
			summary, err := s.ReadUsageSummary(ctx, scope)
			if err != nil {
				t.Fatalf("summary: %v", err)
			}
			metricInt(t, summary.Metrics.LogicalRequests, 1)
			page, err := s.QueryUsageRequests(ctx, UsagePageInput{Scope: scope, Limit: 10})
			if err != nil {
				t.Fatalf("page: %v", err)
			}
			if len(page.Items) != 1 {
				t.Fatalf("page items = %d, want 1", len(page.Items))
			}
			row := page.Items[0]
			if row.Request.AttemptCount != int64(tc.attempts) {
				t.Fatalf("attempt_count = %d, want %d", row.Request.AttemptCount, tc.attempts)
			}
			if len(row.MatchingUnits) != tc.attempts {
				t.Fatalf("matching_units = %d, want %d", len(row.MatchingUnits), tc.attempts)
			}
			for i, unit := range row.MatchingUnits {
				if unit.Number == nil || *unit.Number != int64(i+1) {
					t.Fatalf("unit %d number = %v, want %d", i, unit.Number, i+1)
				}
				if unit.Provider == nil || *unit.Provider != fmt.Sprintf("chain-%d", i+1) {
					t.Fatalf("unit %d provider = %v", i, unit.Provider)
				}
			}

			switch tc.outcome {
			case "used":
				metricInt(t, summary.Metrics.Completed, 1)
				metricInt(t, summary.Metrics.DispatchConfirmed, int64(tc.attempts))
				metricInt(t, summary.Metrics.AttemptFailed, int64(tc.attempts-1))
				metricInt(t, summary.Metrics.RetrySucceeded, 1)
				metricInt(t, row.Metrics.KnownTokens, 15)
				if row.Request.Status != "completed" || row.Request.FailoverState != "used" {
					t.Fatalf("used parent = %+v", row.Request)
				}
			case "failed":
				metricInt(t, summary.Metrics.Failed, 1)
				metricInt(t, summary.Metrics.DispatchConfirmed, int64(tc.attempts))
				metricInt(t, summary.Metrics.AttemptFailed, int64(tc.attempts))
				if row.Request.Status != "failed" || row.Request.FailoverState != "failed" {
					t.Fatalf("failed parent = %+v", row.Request)
				}
			case "interrupted":
				metricInt(t, summary.Metrics.Interrupted, 1)
				metricInt(t, summary.Metrics.Inflight, 0)
				metricInt(t, summary.Metrics.DispatchConfirmed, int64(tc.attempts-1))
				metricInt(t, summary.Metrics.DispatchUnknown, 1)
				metricInt(t, summary.Metrics.AttemptFailed, int64(tc.attempts-1))
				// The unfinished attempt has no dispatch evidence, so it cannot
				// become a counted attempt outcome; the failure count is exact.
				metricInt(t, summary.Metrics.AttemptInterrupted, 0)
				if row.Request.Status != "interrupted" || row.Request.FailoverState != "attempting" || row.Request.FinishedAtMS != nil {
					t.Fatalf("interrupted parent = %+v", row.Request)
				}
			}

			calendar, err := s.ReadUsageCalendar(ctx, UsageCalendarQuery{
				Timezone: "UTC", Endpoint: usageKeySelector(endpoint), Provider: UsageSelector{Mode: "all"}, Model: UsageSelector{Mode: "all"},
			}, time.UnixMilli(usageFixtureNowMS))
			if err != nil {
				t.Fatalf("calendar: %v", err)
			}
			for _, item := range calendar.Days {
				if item.Date != day {
					continue
				}
				if item.LogicalRequests == nil || *item.LogicalRequests != 1 {
					t.Fatalf("calendar logical = %.6f", *item.LogicalRequests)
				}
				if tc.outcome == "used" {
					metricInt(t, item.KnownTokens, 15)
				} else if item.KnownTokens.Value != nil {
					t.Fatalf("calendar fabricated tokens = %+v", item.KnownTokens)
				}
				return
			}
			t.Fatal("calendar day missing")
		})
	}
}

// The store keeps every matching unit so row metrics stay exact even when the
// control list preview bounds what one row may expose.
func TestUsageFiveAttemptMetricsRemainExact(t *testing.T) {
	ctx := context.Background()
	const endpoint = "usage-five"
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	usageAddAttemptChain(t, s, 5, endpoint, "five-model", usageFixtureBaseMS+60*60*1000, "used")
	scope := usageScopeFor(t, func(q *UsageQuery) { q.Endpoint = usageKeySelector(endpoint) })

	summary, err := s.ReadUsageSummary(ctx, scope)
	if err != nil {
		t.Fatalf("summary: %v", err)
	}
	metricInt(t, summary.Metrics.LogicalRequests, 1)
	metricInt(t, summary.Metrics.Completed, 1)
	metricInt(t, summary.Metrics.DispatchConfirmed, 5)
	metricInt(t, summary.Metrics.AttemptFailed, 4)
	metricInt(t, summary.Metrics.RetrySucceeded, 1)
	metricInt(t, summary.Metrics.KnownTokens, 15)

	page, err := s.QueryUsageRequests(ctx, UsagePageInput{Scope: scope, Limit: 10})
	if err != nil {
		t.Fatalf("page: %v", err)
	}
	if len(page.Items) != 1 {
		t.Fatalf("page items = %d, want 1", len(page.Items))
	}
	row := page.Items[0]
	if row.Request.AttemptCount != 5 {
		t.Fatalf("attempt_count = %d, want 5", row.Request.AttemptCount)
	}
	if len(row.MatchingUnits) != 5 {
		t.Fatalf("matching units = %d, want all 5 for exact row metrics", len(row.MatchingUnits))
	}
	for i, unit := range row.MatchingUnits {
		if unit.Number == nil || *unit.Number != int64(i+1) {
			t.Fatalf("unit %d number = %v, want %d", i, unit.Number, i+1)
		}
	}
	metricInt(t, row.Metrics.LogicalRequests, 1)
	metricInt(t, row.Metrics.Completed, 1)
	metricInt(t, row.Metrics.DispatchConfirmed, 5)
	metricInt(t, row.Metrics.AttemptFailed, 4)
	metricInt(t, row.Metrics.RetrySucceeded, 1)
	metricInt(t, row.Metrics.KnownTokens, 15)
}

// The rejected shapes are guards: attempt_count above the supported bound, and
// not_needed once a retry has actually happened, must never read as metadata.
func TestUsageAttemptMetadataRejectsUnsupportedShapes(t *testing.T) {
	ctx := context.Background()
	const endpoint = "usage-four"

	t.Run("not_needed after third attempt", func(t *testing.T) {
		s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
		usageAddAttemptChain(t, s, 3, endpoint, "four-model", usageFixtureBaseMS+60*60*1000, "used")
		if _, err := s.db.Exec("UPDATE request_records SET failover_state='not_needed'"); err != nil {
			t.Fatal(err)
		}
		scope := usageScopeFor(t, func(q *UsageQuery) { q.Endpoint = usageKeySelector(endpoint) })
		var se *Error
		if _, err := s.ReadUsageSummary(ctx, scope); !errors.As(err, &se) || se.Code != CodeSchemaMalformed {
			t.Fatalf("summary error = %v, want %s", err, CodeSchemaMalformed)
		}
		if _, err := s.QueryUsageRequests(ctx, UsagePageInput{Scope: scope, Limit: 10}); !errors.As(err, &se) || se.Code != CodeSchemaMalformed {
			t.Fatalf("page error = %v, want %s", err, CodeSchemaMalformed)
		}
	})

	t.Run("four attempts accepted", func(t *testing.T) {
		parent := TurnRequestRecord{AttemptCount: 4, FailoverState: "used", Status: "completed"}
		if mode, err := usageParentMode(parent, 4); err != nil || mode != "attempts" {
			t.Fatalf("four attempts mode = %q err=%v", mode, err)
		}
	})

	t.Run("not_needed after three or four attempts", func(t *testing.T) {
		parent := TurnRequestRecord{FailoverState: "not_needed", Status: "completed"}
		for _, attempts := range []int{3, 4} {
			parent.AttemptCount = int64(attempts)
			var se *Error
			if _, err := usageParentMode(parent, attempts); !errors.As(err, &se) || se.Code != CodeSchemaMalformed {
				t.Fatalf("%d not_needed error = %v, want %s", attempts, err, CodeSchemaMalformed)
			}
		}
	})

	t.Run("five attempts accepted", func(t *testing.T) {
		parent := TurnRequestRecord{AttemptCount: 5, FailoverState: "used", Status: "completed"}
		if mode, err := usageParentMode(parent, 5); err != nil || mode != "attempts" {
			t.Fatalf("five attempts mode = %q err=%v", mode, err)
		}
	})

	t.Run("attempt count above the recorded bound rejected", func(t *testing.T) {
		parent := TurnRequestRecord{AttemptCount: MaxAttempts + 1, FailoverState: "used", Status: "completed"}
		var se *Error
		if _, err := usageParentMode(parent, MaxAttempts+1); !errors.As(err, &se) || se.Code != CodeSchemaMalformed {
			t.Fatalf("over-bound attempts error = %v, want %s", err, CodeSchemaMalformed)
		}
	})
}

func TestUsageLegacyAndInvalidMetadata(t *testing.T) {
	ctx := context.Background()
	s, scope := usageFixture(t)
	page, err := s.QueryUsageRequests(ctx, UsagePageInput{Scope: scope, Limit: 10})
	if err != nil || len(page.Items) != 1 || len(page.Items[0].MatchingUnits) != 2 {
		t.Fatalf("parent/child duplication: %+v %v", page, err)
	}
	metricInt(t, page.Items[0].Metrics.KnownTokens, 300)

	legacyScope := usageScopeFor(t, func(q *UsageQuery) {
		q.Endpoint = usageKeySelector(usageFixtureOther)
		q.Provider = usageKeySelector("legacy-provider")
	})
	legacy, err := s.QueryUsageRequests(ctx, UsagePageInput{Scope: legacyScope, Limit: 10})
	if err != nil || len(legacy.Items) != 1 || len(legacy.Items[0].MatchingUnits) != 1 {
		t.Fatalf("legacy compatibility page = %+v %v", legacy, err)
	}
	if legacy.Items[0].MatchingUnits[0].Number != nil || legacy.Items[0].MatchingUnits[0].EvidenceSource != "unknown" {
		t.Fatalf("legacy unit = %+v", legacy.Items[0].MatchingUnits[0])
	}

	cases := []struct {
		name string
		sql  string
	}{
		{"zero attempts with used state", `UPDATE request_records SET attempt_count=0, failover_state='used' WHERE request_id=?`},
		{"attempt count with none state", `UPDATE request_records SET attempt_count=1, failover_state='none' WHERE request_id=?`},
		{"second attempt cannot be not_needed", `UPDATE request_records SET failover_state='not_needed' WHERE request_id=?`},
		{"missing attempt row", `DELETE FROM request_attempts WHERE request_id=? AND attempt_no=2`},
		{"zero attempts cannot be attempting", `UPDATE request_records SET attempt_count=0, failover_state='attempting' WHERE request_id=?`},
		{"interrupted attempting without recovery evidence", `UPDATE request_records SET status='interrupted', failover_state='attempting', finished_at_ms=NULL, recovered_at_ms=NULL WHERE request_id=?`},
		{"interrupted attempting with a finish time", `UPDATE request_records SET status='interrupted', failover_state='attempting', recovered_at_ms=1000 WHERE request_id=?`},
		{"false observation with response evidence", `UPDATE request_attempts SET dispatch_started=0 WHERE request_id=? AND attempt_no=1`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, scope := usageFixture(t)
			if _, err := s.db.Exec(tc.sql, usageRequestID(1001)); err != nil {
				t.Fatal(err)
			}
			got, err := s.ReadUsageSummary(ctx, scope)
			var se *Error
			if !errors.As(err, &se) || se.Code != CodeSchemaMalformed {
				t.Fatalf("summary error = %v, want %s", err, CodeSchemaMalformed)
			}
			if got.Metrics.LogicalRequests.Value != nil {
				t.Fatalf("invalid metadata returned a partial summary: %+v", got)
			}
			if _, err := s.QueryUsageRequests(ctx, UsagePageInput{Scope: scope, Limit: 10}); !errors.As(err, &se) || se.Code != CodeSchemaMalformed {
				t.Fatalf("page error = %v, want %s", err, CodeSchemaMalformed)
			}
		})
	}
}

func TestUsageQueryPlan(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	scopes := map[string]UsageScope{
		"all":          usageScopeFor(t, nil),
		"endpoint key": usageScopeFor(t, func(q *UsageQuery) { q.Endpoint = usageKeySelector(usageFixtureMain) }),
		"provider key": usageScopeFor(t, func(q *UsageQuery) {
			q.Provider = usageKeySelector("provider-a")
			q.Model = usageKeySelector("model-a")
		}),
	}
	for name, scope := range scopes {
		t.Run(name, func(t *testing.T) {
			query, args, err := usageParentSQL(scope, nil)
			if err != nil {
				t.Fatal(err)
			}
			t.Logf("usage parent SQL:\n%s", query)
			rows, err := s.db.Query("EXPLAIN QUERY PLAN "+query, args...)
			if err != nil {
				t.Fatal(err)
			}
			defer rows.Close()
			var details []string
			for rows.Next() {
				var id, parent, notUsed int
				var detail string
				if err := rows.Scan(&id, &parent, &notUsed, &detail); err != nil {
					t.Fatal(err)
				}
				details = append(details, detail)
			}
			if err := rows.Err(); err != nil {
				t.Fatal(err)
			}
			plan := strings.Join(details, "\n")
			t.Logf("usage parent plan:\n%s", plan)
			if strings.Contains(plan, "SCAN request_records") || strings.Contains(plan, "SCAN p") {
				t.Fatalf("usage parent read scans history without an index:\n%s", plan)
			}
			indexed := false
			for _, index := range []string{"idx_request_history_order", "idx_request_records_started_at", "idx_request_history_endpoint", "idx_request_history_provider", "idx_request_history_model", "idx_request_attempts_provider_started"} {
				if strings.Contains(plan, index) {
					indexed = true
					break
				}
			}
			if !indexed {
				t.Fatalf("usage parent read did not use an existing started-time index:\n%s", plan)
			}
			if strings.Contains(plan, "TEMP B-TREE") {
				t.Fatalf("usage parent read sorted in memory:\n%s", plan)
			}
		})
	}
}
