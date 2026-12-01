package store

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

func usageCalendarAllQuery(source, timezone string) UsageCalendarQuery {
	return UsageCalendarQuery{
		Timezone: timezone, Source: source,
		Endpoint: UsageSelector{Mode: "all"}, Provider: UsageSelector{Mode: "all"}, Model: UsageSelector{Mode: "all"},
	}
}

func usageCalendarDay(t *testing.T, data UsageCalendarData, day string) UsageCalendarDay {
	t.Helper()
	for _, item := range data.Days {
		if item.Date == day {
			return item
		}
	}
	t.Fatalf("calendar day %s missing", day)
	return UsageCalendarDay{}
}

// A day before evidence_from_ms cannot be complete even when some retained
// detail or archived facts still survive. Only a day with no surviving data is
// missing; any surviving evidence is partial.
func TestUsageCalendarPreEvidenceDaysAreNeverComplete(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	t.Run("retained detail", func(t *testing.T) {
		s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
		started := now.Add(-24 * time.Hour).UnixMilli()
		in := usageStartInput(1, "pre-evidence", "provider-a", "model-a", started)
		if err := s.StartTurn(ctx, in); err != nil {
			t.Fatal(err)
		}
		finish := started + 1000
		if err := s.Complete(ctx, Completion{
			RequestID: in.RequestID, FinishedAtMS: &finish, Status: "completed", CommitState: "yes",
			DispatchStarted: boolPtr(true), Usage: usageCompleteUsage(ptrI(20), ptrI(0), ptrI(5), "complete"),
		}); err != nil {
			t.Fatal(err)
		}
		evidenceFrom := now.Add(-2 * time.Hour).UnixMilli()
		if _, err := s.db.Exec("UPDATE usage_utc_meta SET evidence_from_ms=?", evidenceFrom); err != nil {
			t.Fatal(err)
		}
		data, err := s.ReadUsageCalendar(ctx, usageCalendarAllQuery("utc", "UTC"), now)
		if err != nil {
			t.Fatal(err)
		}
		day := time.UnixMilli(started).UTC().Format(time.DateOnly)
		item := usageCalendarDay(t, data, day)
		if item.Coverage != "partial" || item.LogicalRequests == nil || *item.LogicalRequests != 1 || item.DetailState != "unknown" {
			t.Fatalf("pre-evidence retained day = %+v", item)
		}
		missing := now.Add(-48 * time.Hour).UTC().Format(time.DateOnly)
		if day != missing {
			if item := usageCalendarDay(t, data, missing); item.Coverage != "missing" {
				t.Fatalf("pre-evidence empty day = %+v", item)
			}
		}
	})

	t.Run("archived facts", func(t *testing.T) {
		s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
		started := time.Date(2026, 11, 1, 6, 0, 0, 0, time.UTC).UnixMilli()
		archiveNow := usageArchiveEligible(t, s, 2, started, 10, 0, 3)
		// The fact day is still older than the evidence start.
		if _, err := s.db.Exec("UPDATE usage_utc_meta SET evidence_from_ms=?", started+2*24*60*60*1000); err != nil {
			t.Fatal(err)
		}
		data, err := s.ReadUsageCalendar(ctx, usageCalendarAllQuery("utc", "UTC"), time.UnixMilli(archiveNow))
		if err != nil {
			t.Fatal(err)
		}
		day := time.UnixMilli(started).UTC().Format(time.DateOnly)
		item := usageCalendarDay(t, data, day)
		if item.Coverage != "partial" || item.LogicalRequests == nil || *item.LogicalRequests != 1 || item.DetailState != "summary_only" {
			t.Fatalf("pre-evidence archived day = %+v", item)
		}
	})
}

// The legacy local-date archive keeps the same rule: old evidence before the
// enabled date is partial, and absent evidence is missing, never complete.
func TestUsageLegacyCalendarPreEvidenceDaysAreNeverComplete(t *testing.T) {
	useUTCForCalendarEpochFixture(t)
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	ctx := context.Background()
	day := calendarDate(usageFixtureBaseMS)
	enabled := time.UnixMilli(usageFixtureBaseMS).Add(2 * time.Duration(testDayMS) * time.Millisecond).UTC().Format(time.DateOnly)
	if _, err := s.db.Exec("UPDATE usage_calendar_meta SET enabled_date=?,high_water_date=?", enabled, enabled); err != nil {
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
	data, err := s.ReadUsageCalendar(ctx, usageCalendarAllQuery("legacy", "UTC"), time.UnixMilli(usageFixtureBaseMS+5*testDayMS))
	if err != nil {
		t.Fatal(err)
	}
	if data.RetentionDays != 400 || len(data.Days) > 371 {
		t.Fatalf("legacy retention = %d days, returned %d dates", data.RetentionDays, len(data.Days))
	}
	if item := usageCalendarDay(t, data, day); item.Coverage != "partial" || item.LogicalRequests == nil || *item.LogicalRequests != 5 {
		t.Fatalf("legacy pre-evidence day = %+v", item)
	}
	missing := time.UnixMilli(usageFixtureBaseMS).Add(-time.Duration(testDayMS) * time.Millisecond).UTC().Format(time.DateOnly)
	if item := usageCalendarDay(t, data, missing); item.Coverage != "missing" {
		t.Fatalf("legacy pre-evidence empty day = %+v", item)
	}
}
