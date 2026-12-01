package store

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"
)

func TestUsageCalendarQuerySurvivesUTCArchive(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	ctx := context.Background()
	started := usageFixtureBaseMS
	now := usageArchiveEligible(t, s, 1, started, 10, 4, 3)
	day := time.UnixMilli(started).UTC().Format(time.DateOnly)
	q := UsageCalendarQuery{Timezone: "UTC", Endpoint: UsageSelector{Mode: "all"}, Provider: UsageSelector{Mode: "all"}, Model: UsageSelector{Mode: "all"}}
	data, err := s.ReadUsageCalendar(ctx, q, time.UnixMilli(now))
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, item := range data.Days {
		if item.Date != day {
			continue
		}
		found = true
		if item.LogicalRequests == nil || *item.LogicalRequests != 1 || item.KnownTokens.Value == nil || *item.KnownTokens.Value != 13 {
			t.Fatalf("day=%+v", item)
		}
		if item.DetailState != "summary_only" || item.Drill != nil {
			t.Fatalf("archived day exposes detail=%+v", item)
		}
	}
	if !found {
		t.Fatal("date missing")
	}
	if data.Source != "utc" || data.Timezone == nil || *data.Timezone != "UTC" || data.MaxFilterGroups != nil {
		t.Fatalf("calendar metadata = %+v", data)
	}
	if _, err := s.RunRetention(ctx, now); err != nil {
		t.Fatal(err)
	}
	data, err = s.ReadUsageCalendar(ctx, q, time.UnixMilli(now))
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range data.Days {
		if item.Date == day && (item.LogicalRequests == nil || *item.LogicalRequests != 1) {
			t.Fatalf("rerun changed day=%+v", item)
		}
	}
}

func TestUsageCalendarRetryFilterTotalsSurviveArchive(t *testing.T) {
	useUTCForCalendarEpochFixture(t)
	s, _ := usageFixture(t)
	ctx := context.Background()
	now := time.UnixMilli(usageFixtureNowMS + 15*testDayMS)
	for {
		n, err := s.RunRetention(ctx, now.UnixMilli())
		if err != nil {
			t.Fatal(err)
		}
		if n == 0 {
			break
		}
	}
	day := time.UnixMilli(usageFixtureBaseMS + 3*60*60*1000).UTC().Format(time.DateOnly)
	all := UsageSelector{Mode: "all"}
	cases := []struct {
		name            string
		provider, model UsageSelector
		requests        float64
		tokens          float64
	}{{"all", all, all, 1, 300}, {"a", usageKeySelector("provider-a"), all, 1, 100}, {"b", usageKeySelector("provider-b"), all, 1, 200}, {"other", UsageSelector{Mode: "other", Excluded: []string{"provider-a"}}, all, 1, 200}, {"different-model", usageKeySelector("provider-a"), usageKeySelector("model-b"), 0, 0}}
	for pass := 0; pass < 2; pass++ {
		for _, tc := range cases {
			t.Run(fmt.Sprintf("%s/%d", tc.name, pass), func(t *testing.T) {
				q := UsageCalendarQuery{Timezone: "UTC", Endpoint: usageKeySelector(usageFixtureMain), Provider: tc.provider, Model: tc.model}
				data, err := s.ReadUsageCalendar(ctx, q, now)
				if err != nil {
					t.Fatal(err)
				}
				for _, d := range data.Days {
					if d.Date == day {
						if d.LogicalRequests == nil || *d.LogicalRequests != tc.requests || d.KnownTokens.Value == nil || *d.KnownTokens.Value != tc.tokens {
							t.Fatalf("day=%+v", d)
						}
						return
					}
				}
				t.Fatal("day absent")
			})
		}
	}
}

func TestUsageCalendarHalfBucketApproximationAtOffset(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	ctx := context.Background()
	// 18:05 UTC is inside the 18:00-18:30 bucket; Asia/Kathmandu midnight is
	// 18:15 UTC, so the bucket contributes half to each local day.
	started := time.Date(2026, 11, 1, 18, 5, 0, 0, time.UTC).UnixMilli()
	now := usageArchiveEligible(t, s, 1, started, 10, 0, 3)
	q := UsageCalendarQuery{Timezone: "Asia/Kathmandu", Endpoint: UsageSelector{Mode: "all"}, Provider: UsageSelector{Mode: "all"}, Model: UsageSelector{Mode: "all"}}
	data, err := s.ReadUsageCalendar(ctx, q, time.UnixMilli(now))
	if err != nil {
		t.Fatal(err)
	}
	found := 0
	for _, d := range data.Days {
		if d.Date != "2026-11-01" && d.Date != "2026-11-02" {
			continue
		}
		found++
		if d.LogicalRequests == nil || *d.LogicalRequests != 0.5 || !d.Approx {
			t.Fatalf("split day=%+v", d)
		}
	}
	if found != 2 {
		t.Fatalf("split days found=%d", found)
	}
	// A UTC query sees the same whole bucket exactly.
	q.Timezone = "UTC"
	data, err = s.ReadUsageCalendar(ctx, q, time.UnixMilli(now))
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range data.Days {
		if d.Date == "2026-11-01" {
			if d.LogicalRequests == nil || *d.LogicalRequests != 1 || d.Approx {
				t.Fatalf("whole bucket day=%+v", d)
			}
			return
		}
	}
	t.Fatal("UTC day absent")
}

func TestUsageCalendarDSTDayIsExactAndLong(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	ctx := context.Background()
	// US fall-back day is 25 hours; its local midnight boundaries are aligned
	// to UTC half hours, so the archived bucket is not split.
	started := time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC).UnixMilli()
	now := usageArchiveEligible(t, s, 1, started, 10, 0, 3)
	if _, err := s.db.Exec("UPDATE usage_utc_meta SET evidence_from_ms=?", started-24*60*60*1000); err != nil {
		t.Fatal(err)
	}
	q := UsageCalendarQuery{Timezone: "America/New_York", Endpoint: UsageSelector{Mode: "all"}, Provider: UsageSelector{Mode: "all"}, Model: UsageSelector{Mode: "all"}}
	data, err := s.ReadUsageCalendar(ctx, q, time.UnixMilli(now))
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range data.Days {
		if d.Date == "2026-11-01" {
			if d.LogicalRequests == nil || *d.LogicalRequests != 1 || d.Approx || d.Coverage != "complete" {
				t.Fatalf("DST day=%+v", d)
			}
			return
		}
	}
	t.Fatal("DST day absent")
}

func TestUsageLegacyCalendarReadsOnlyArchive(t *testing.T) {
	useUTCForCalendarEpochFixture(t)
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	ctx := context.Background()
	day := calendarDate(usageFixtureBaseMS)
	if _, err := s.db.Exec("UPDATE usage_calendar_meta SET enabled_date=?,high_water_date=?", day, day); err != nil {
		t.Fatal(err)
	}
	tx, err := s.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if err := calendarAddDay(ctx, tx, day, calendarTokenTotals{}); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec("UPDATE usage_calendar_days SET logical_requests=5 WHERE date=?", day); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	// A retained request in the same host-local day must not be added to the
	// legacy source, and the legacy source must not expose a drill interval.
	usageAddCompatParent(t, s, 1, "route", "a", "model", usageFixtureBaseMS, boolPtr(true),
		usageCompleteUsage(ptrI(100), ptrI(0), ptrI(100), "complete"))
	now := time.UnixMilli(usageFixtureNowMS)
	q := UsageCalendarQuery{Timezone: "UTC", Source: "legacy", Endpoint: UsageSelector{Mode: "all"}, Provider: UsageSelector{Mode: "all"}, Model: UsageSelector{Mode: "all"}}
	data, err := s.ReadUsageCalendar(ctx, q, now)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range data.Days {
		if d.Date == day {
			if d.LogicalRequests == nil || *d.LogicalRequests != 5 || d.Drill != nil || d.Approx {
				t.Fatalf("legacy day=%+v", d)
			}
			if data.Source != "legacy" || data.Timezone != nil || data.MaxFilterGroups != nil {
				t.Fatalf("legacy metadata=%+v", data)
			}
			return
		}
	}
	t.Fatal("legacy day absent")
}
