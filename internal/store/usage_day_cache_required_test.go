package store

import (
	"testing"
	"time"
)

// TestUsageDayCacheRequiredBoundaries pins the single completeness rule shared
// by summaries and the cache scheduler: only a complete local day that is older
// than the 72h detail boundary, inside the 1000-day fact window and wholly
// inside the requested range needs a durable cache row.
func TestUsageDayCacheRequiredBoundaries(t *testing.T) {
	now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	nowMS := now.UnixMilli()
	for _, tc := range []struct {
		name         string
		day          string
		fromMS, toMS int64
		want         bool
	}{
		{name: "today is live", day: "2026-11-20", want: false},
		{name: "yesterday intersects the detail boundary", day: "2026-11-19", want: false},
		{name: "boundary day itself is live", day: "2026-11-17", want: false},
		{name: "first complete day", day: "2026-11-16", want: true},
		{name: "older complete day", day: "2025-09-01", want: true},
		{name: "outside the retained fact window", day: "2024-02-24", want: false},
		{name: "partial day at the selection start", day: "2026-11-16", fromMS: time.Date(2026, 11, 16, 6, 0, 0, 0, time.UTC).UnixMilli(), toMS: time.Date(2026, 11, 18, 0, 0, 0, 0, time.UTC).UnixMilli(), want: false},
		{name: "partial day at the selection end", day: "2026-11-16", fromMS: time.Date(2026, 11, 15, 0, 0, 0, 0, time.UTC).UnixMilli(), toMS: time.Date(2026, 11, 16, 23, 0, 0, 0, time.UTC).UnixMilli(), want: false},
		{name: "complete day inside the selection", day: "2026-11-16", fromMS: time.Date(2026, 11, 15, 0, 0, 0, 0, time.UTC).UnixMilli(), toMS: time.Date(2026, 11, 18, 0, 0, 0, 0, time.UTC).UnixMilli(), want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := UsageDayCacheRequired(tc.day, "UTC", tc.fromMS, tc.toMS, nowMS); got != tc.want {
				t.Fatalf("UsageDayCacheRequired(%s, %d..%d) = %v, want %v", tc.day, tc.fromMS, tc.toMS, got, tc.want)
			}
		})
	}
}

// TestUsageDayCacheKeyIgnoresFilters pins the shared day identity: filters,
// status and session never change the day evidence, so they must not fork a
// second cache key or a second build. Only the timezone (and the internal stats
// version) defines the key.
func TestUsageDayCacheKeyIgnoresFilters(t *testing.T) {
	all := UsageSelector{Mode: "all"}
	base := UsageCalendarQuery{Timezone: "UTC", Source: "utc", Endpoint: all, Provider: all, Model: all}
	key, err := UsageDayCacheKey(base)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		mutate func(*UsageCalendarQuery)
	}{
		{name: "endpoint", mutate: func(q *UsageCalendarQuery) { q.Endpoint = usageKeySelector("endpoint-a") }},
		{name: "provider", mutate: func(q *UsageCalendarQuery) { q.Provider = usageKeySelector("provider-a") }},
		{name: "model unknown", mutate: func(q *UsageCalendarQuery) { q.Model = UsageSelector{Mode: "unknown"} }},
		{name: "status", mutate: func(q *UsageCalendarQuery) { q.Status = "completed" }},
		{name: "error code", mutate: func(q *UsageCalendarQuery) { q.ErrorCode = "rate_limited" }},
		{name: "session", mutate: func(q *UsageCalendarQuery) { q.SessionHash = testHash("usage-session-key") }},
		{name: "other selector", mutate: func(q *UsageCalendarQuery) {
			q.Provider = UsageSelector{Mode: "other", Excluded: []string{"provider-a"}}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q := base
			tc.mutate(&q)
			got, err := UsageDayCacheKey(q)
			if err != nil {
				t.Fatal(err)
			}
			if got != key {
				t.Fatalf("filtered key = %s, want the shared %s", got, key)
			}
		})
	}
	other := base
	other.Timezone = "Asia/Tokyo"
	got, err := UsageDayCacheKey(other)
	if err != nil {
		t.Fatal(err)
	}
	if got == key {
		t.Fatal("different timezones shared one cache key")
	}
}

// TestUsageSummarySourcesOnlyRequiresCompleteDays pins the readiness partition
// of the relative windows: today is always live, 7d depends on exactly the three
// days ending before the 72h boundary, 14d on the ten days before it. The
// boundary days themselves stay live so a late completion is never hidden.
func TestUsageSummarySourcesOnlyRequiresCompleteDays(t *testing.T) {
	now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	nowMS := now.UnixMilli()
	for _, tc := range []struct {
		kind         string
		wantCached   int
		oldestCached string
	}{
		{kind: "today", wantCached: 0},
		// The 72h boundary excludes Nov 17..20, so only Nov 14..16 are cached.
		{kind: "7d", wantCached: 3, oldestCached: "2026-11-14"},
		{kind: "14d", wantCached: 10, oldestCached: "2026-11-07"},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			scope := mustResolveUsageTime(t, usageQueryForTest(tc.kind, "UTC", "", "", "hour"), now)
			cached, live, err := usageSummarySources(usageReadScope{fromMS: scope.FromMS, toMS: scope.ToMS, loc: time.UTC}, nowMS)
			if err != nil {
				t.Fatal(err)
			}
			if len(cached) != tc.wantCached {
				t.Fatalf("cached days = %d %v, want %d", len(cached), cached, tc.wantCached)
			}
			if tc.wantCached > 0 && (cached[0].Day != tc.oldestCached || cached[len(cached)-1].Day != "2026-11-16") {
				t.Fatalf("cached day bounds = %q..%q", cached[0].Day, cached[len(cached)-1].Day)
			}
			// Every non-cached part of the window is one contiguous live
			// interval ending at the request end, so the read never depends on a
			// durable row that cannot represent the boundary.
			if len(live) != 1 || live[0][1] != scope.ToMS {
				t.Fatalf("live intervals = %v, want one interval ending at %d", live, scope.ToMS)
			}
			for _, day := range cached {
				for _, version := range []struct{ from, to int64 }{{live[0][0], live[0][1]}} {
					if day.From < version.to && version.from < day.To {
						t.Fatalf("cached day %s overlaps the live interval %v", day.Day, live)
					}
				}
			}
		})
	}
}
