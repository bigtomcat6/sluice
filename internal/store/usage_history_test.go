package store

import (
	"testing"
	"time"
)

// TestUsageHistoryDaySpanBounds pins the widened day contract: a day selection
// may span the full 1000-day UTC fact window, while the hour series keeps its
// original fourteen-day limit.
func TestUsageHistoryDaySpanBounds(t *testing.T) {
	now := time.Date(2027, 9, 28, 4, 15, 0, 0, time.UTC)

	exact := usageQueryForTest("custom", "UTC", "2025-01-01T00:00:00Z", "2027-09-28T00:00:00Z", "day")
	scope := mustResolveUsageTime(t, exact, now)
	if len(scope.Buckets) != 1000 {
		t.Fatalf("1000-day UTC buckets = %d, want 1000", len(scope.Buckets))
	}
	if scope.Buckets[0].FromMS != scope.FromMS || scope.Buckets[len(scope.Buckets)-1].ToMS != scope.ToMS {
		t.Fatalf("1000-day buckets do not span the resolved range")
	}
	for i := 1; i < len(scope.Buckets); i++ {
		if scope.Buckets[i].FromMS != scope.Buckets[i-1].ToMS {
			t.Fatalf("bucket %d does not continue bucket %d", i, i-1)
		}
	}

	// The span is a half-open millisecond interval, so one more millisecond is
	// outside the fact window.
	for _, tc := range []struct{ name, to string }{
		{name: "one millisecond over", to: "2027-09-28T00:00:00.001Z"},
		{name: "one day over", to: "2027-09-29T00:00:00Z"},
	} {
		q := usageQueryForTest("custom", "UTC", "2025-01-01T00:00:00Z", tc.to, "day")
		if _, err := ResolveUsageQuery(q, now); err == nil {
			t.Fatalf("%s was accepted", tc.name)
		}
	}

	hourOver := usageQueryForTest("custom", "UTC", "2026-01-01T00:30:00Z", "2026-01-15T00:30:00.001Z", "hour")
	if _, err := ResolveUsageQuery(hourOver, now); err == nil {
		t.Fatal("hour range over fourteen days was accepted")
	}
	// Day accepts just over fourteen days: the fourteen-day cap applies only to
	// the hour bucket. Fourteen complete days plus a one-millisecond partial
	// final day are fifteen buckets.
	dayOver := usageQueryForTest("custom", "America/New_York", "2026-10-25T00:00:00-04:00", "2026-11-08T00:00:00.001-05:00", "day")
	dayScope := mustResolveUsageTime(t, dayOver, now)
	if len(dayScope.Buckets) != 15 {
		t.Fatalf("day range just over fourteen days = %d buckets, want 15", len(dayScope.Buckets))
	}
	last := dayScope.Buckets[len(dayScope.Buckets)-1]
	if last.ToMS-last.FromMS != 1 {
		t.Fatalf("partial final day length = %d ms, want 1", last.ToMS-last.FromMS)
	}

	ny, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	// A 1000*24h span starting late in the cutoff's local day touches 1002 local
	// dates after DST transitions, which must still fit the independent cap.
	nyFrom := time.Date(2024, 12, 31, 23, 15, 0, 0, ny)
	nyTo := nyFrom.Add(1000 * 24 * time.Hour)
	if nyTo.After(now) {
		t.Fatalf("DST range ends in the future: %s > %s", nyTo, now)
	}
	nyScope := mustResolveUsageTime(t, usageQueryForTest("custom", "America/New_York", nyFrom.Format(time.RFC3339Nano), nyTo.Format(time.RFC3339Nano), "day"), now)
	if len(nyScope.Buckets) != usageMaxDayBuckets {
		t.Fatalf("DST day buckets = %d, want %d", len(nyScope.Buckets), usageMaxDayBuckets)
	}
	if first := nyScope.Buckets[0]; first.FromMS != nyScope.FromMS || first.ToMS-first.FromMS != int64(45*time.Minute/time.Millisecond) {
		t.Fatalf("first partial day = %d..%d, want the 45-minute clipped first bucket", first.FromMS, first.ToMS)
	}
	nyLast := nyScope.Buckets[len(nyScope.Buckets)-1]
	if nyLast.ToMS != nyScope.ToMS || nyLast.ToMS-nyLast.FromMS != int64(15*time.Minute/time.Millisecond) {
		t.Fatalf("last partial day = %d..%d, want the 15-minute clipped last bucket", nyLast.FromMS, nyLast.ToMS)
	}
	for i := 1; i < len(nyScope.Buckets); i++ {
		if nyScope.Buckets[i].FromMS != nyScope.Buckets[i-1].ToMS {
			t.Fatalf("DST bucket %d does not continue bucket %d", i, i-1)
		}
	}
	if _, err := newUsageReadScope(nyScope); err != nil {
		t.Fatalf("1002-bucket day scope was rejected: %v", err)
	}
	nyScope.Buckets = append(nyScope.Buckets, UsageBucket{FromMS: nyScope.ToMS, ToMS: nyScope.ToMS + 1, Label: "extra"})
	if _, err := newUsageReadScope(nyScope); err == nil {
		t.Fatal("1003-bucket day scope was accepted")
	}
}

func TestUsageHistoryBucketLimits(t *testing.T) {
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	hourBuckets, err := buildUsageBuckets(at, at.Add(337*time.Hour), time.UTC, "hour")
	if err != nil || len(hourBuckets) != usageMaxBuckets {
		t.Fatalf("337 hour buckets = %d, %v", len(hourBuckets), err)
	}
	if _, err := buildUsageBuckets(at, at.Add(338*time.Hour), time.UTC, "hour"); err == nil {
		t.Fatal("338 hour buckets were accepted")
	}

	dayAt := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	dayBuckets, err := buildUsageBuckets(dayAt, dayAt.AddDate(0, 0, usageMaxDayBuckets), time.UTC, "day")
	if err != nil || len(dayBuckets) != usageMaxDayBuckets {
		t.Fatalf("1002 day buckets = %d, %v", len(dayBuckets), err)
	}
	if _, err := buildUsageBuckets(dayAt, dayAt.AddDate(0, 0, usageMaxDayBuckets+1), time.UTC, "day"); err == nil {
		t.Fatal("1003 day buckets were accepted")
	}

	hourScope := mustResolveUsageTime(t, usageQueryForTest("custom", "UTC", "2026-01-01T00:30:00Z", "2026-01-15T00:30:00Z", "hour"), time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC))
	if len(hourScope.Buckets) != usageMaxBuckets {
		t.Fatalf("boundary hour buckets = %d, want %d", len(hourScope.Buckets), usageMaxBuckets)
	}
	if _, err := newUsageReadScope(hourScope); err != nil {
		t.Fatalf("337-bucket hour scope was rejected: %v", err)
	}
	hourScope.Buckets = append(hourScope.Buckets, UsageBucket{FromMS: hourScope.ToMS, ToMS: hourScope.ToMS + 1, Label: "extra"})
	if _, err := newUsageReadScope(hourScope); err == nil {
		t.Fatal("338-bucket hour scope was accepted")
	}
}

// TestUsageSummarySourcesLongHistory checks the cached/live partition at the
// 1000-day boundary: a day that starts before the rolling history cutoff stays
// live because only its retained suffix exists, complete days after it use the
// day cache, and the recent detail boundary stays live.
func TestUsageSummarySourcesLongHistory(t *testing.T) {
	from := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	to := from.Add(usageMaxHistorySpan)
	now := to.Add(12 * time.Hour)
	cached, live, err := usageSummarySources(usageReadScope{fromMS: from.UnixMilli(), toMS: to.UnixMilli(), loc: time.UTC}, now.UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	if len(cached) != 996 || len(live) != 2 {
		t.Fatalf("aligned sources = %d cached / %d live, want 996 / 2", len(cached), len(live))
	}
	if cached[0].Day != "2025-01-02" || cached[len(cached)-1].Day != "2027-09-24" {
		t.Fatalf("cached day bounds = %q..%q", cached[0].Day, cached[len(cached)-1].Day)
	}
	if cached[0].From != from.AddDate(0, 0, 1).UnixMilli() || cached[len(cached)-1].To != time.Date(2027, 9, 25, 0, 0, 0, 0, time.UTC).UnixMilli() {
		t.Fatalf("cached span = %d..%d", cached[0].From, cached[len(cached)-1].To)
	}
	for i := 1; i < len(cached); i++ {
		if cached[i].From != cached[i-1].To {
			t.Fatalf("cached day %d does not continue day %d", i, i-1)
		}
	}
	// The cutoff day is live even though it is older than the detail boundary;
	// it can never be a complete durable day. The final detail-boundary days
	// are live too and merge into one contiguous interval.
	wantLive := [][2]int64{
		{from.UnixMilli(), from.AddDate(0, 0, 1).UnixMilli()},
		{time.Date(2027, 9, 25, 0, 0, 0, 0, time.UTC).UnixMilli(), to.UnixMilli()},
	}
	for i, interval := range wantLive {
		if live[i] != interval {
			t.Fatalf("live interval %d = %v, want %v", i, live[i], interval)
		}
	}
	// The day that only starts at `to` is not a bucket and must not be counted.
	for _, day := range cached {
		if day.Day == "2027-09-28" {
			t.Fatalf("day touched only by `to` was counted: %+v", day)
		}
	}

	// Offsetting the start by half an hour keeps the same partition: the first
	// local day still starts before the rolling cutoff and stays live.
	from2 := from.Add(30 * time.Minute)
	to2 := from2.Add(usageMaxHistorySpan)
	cached2, live2, err := usageSummarySources(usageReadScope{fromMS: from2.UnixMilli(), toMS: to2.UnixMilli(), loc: time.UTC}, to2.Add(12*time.Hour).UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	if len(cached2) != 996 || len(live2) != 2 {
		t.Fatalf("offset sources = %d cached / %d live, want 996 / 2", len(cached2), len(live2))
	}
	if live2[0] != [2]int64{from2.UnixMilli(), from.AddDate(0, 0, 1).UnixMilli()} {
		t.Fatalf("offset first live interval = %v", live2[0])
	}
	for i := 1; i < len(cached2); i++ {
		if cached2[i].From != cached2[i-1].To {
			t.Fatalf("offset cached day %d does not continue day %d", i, i-1)
		}
	}
	for _, day := range cached2 {
		for _, interval := range live2 {
			if usageOverlap(day.From, day.To, interval[0], interval[1]) != 0 {
				t.Fatalf("cached day %s overlaps live interval %v", day.Day, interval)
			}
		}
	}
	if cached2[len(cached2)-1].Day != "2027-09-24" {
		t.Fatalf("offset last cached day = %q, want 2027-09-24", cached2[len(cached2)-1].Day)
	}
	if want := [2]int64{time.Date(2027, 9, 25, 0, 0, 0, 0, time.UTC).UnixMilli(), to2.UnixMilli()}; live2[1] != want {
		t.Fatalf("offset last live interval = %v, want %v", live2[1], want)
	}
	// A fall-back day stays one 25-hour cached day; the partial final day stays
	// live instead of being silently dropped.
	ny, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	dstFrom := time.Date(2026, 10, 25, 0, 0, 0, 0, ny)
	dstTo := time.Date(2026, 11, 8, 12, 0, 0, 0, ny)
	dstCached, dstLive, err := usageSummarySources(usageReadScope{fromMS: dstFrom.UnixMilli(), toMS: dstTo.UnixMilli(), loc: ny}, dstTo.Add(30*24*time.Hour).UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	if len(dstCached) != 14 || len(dstLive) != 1 {
		t.Fatalf("DST sources = %d cached / %d live, want 14 / 1", len(dstCached), len(dstLive))
	}
	if dstCached[7].Day != "2026-11-01" {
		t.Fatalf("fall-back day = %q, want 2026-11-01", dstCached[7].Day)
	}
	if got := dstCached[7].To - dstCached[7].From; got != int64(25*time.Hour/time.Millisecond) {
		t.Fatalf("fall-back cached day = %d ms, want 25h", got)
	}
	if dstLive[0] != [2]int64{time.Date(2026, 11, 8, 0, 0, 0, 0, ny).UnixMilli(), dstTo.UnixMilli()} {
		t.Fatalf("partial final live day = %v", dstLive[0])
	}
}
