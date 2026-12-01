package store

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func TestUsageCalendarMigrationTables(t *testing.T) {
	useUTCForCalendarEpochFixture(t)
	s := openRawTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	for _, table := range []string{"usage_calendar_meta", "usage_calendar_request_days", "usage_calendar_days", "usage_calendar_groups", "usage_calendar_units"} {
		var n int
		if err := s.db.QueryRow("SELECT count(*) FROM sqlite_master WHERE type='table' AND name=?", table).Scan(&n); err != nil || n != 1 {
			t.Fatalf("missing calendar table %s: %d %v", table, n, err)
		}
	}
	in := hotInput(1)
	if err := s.StartTurn(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	var day string
	if err := s.db.QueryRow("SELECT date FROM usage_calendar_request_days WHERE request_id=?", in.RequestID).Scan(&day); err != nil {
		t.Fatal(err)
	}
	if day != "1970-01-01" {
		t.Fatalf("date = %s", day)
	}
}

func TestUsageCalendarMigrationRollback(t *testing.T) {
	for _, stage := range []string{"calendar_tables", "calendar_backfill", "ledger", "final_validation", "before_commit"} {
		t.Run(stage, func(t *testing.T) {
			s := dispatchObservationV5Store(t)
			defer s.Close()
			if err := s.applyMigration(context.Background(), migrations[5]); err != nil {
				t.Fatal(err)
			}
			if latestVersion() < 7 {
				t.Fatal("calendar migration missing")
			}
			reached := false
			err := s.applyMigrationWithHooks(context.Background(), migrations[6], func(at string) error {
				if at == stage {
					reached = true
					return errors.New("fault")
				}
				return nil
			}, nil)
			if err == nil || !reached {
				t.Fatalf("fault not reached: %v", err)
			}
			if err := validateSchemaSurface(context.Background(), s.db, 6); err != nil {
				t.Fatal("rollback damaged v6", err)
			}
		})
	}
}

func TestUsageCalendarRejectsMissingDate(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	if err := s.StartTurn(context.Background(), hotInput(1)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec("DELETE FROM usage_calendar_request_days"); err != nil {
		t.Fatal(err)
	}
	if err := validateSchemaSurface(context.Background(), s.db, latestVersion()); err == nil {
		t.Fatal("missing admission date accepted")
	}
}

func TestUsageCalendarRejectsMalformedNullable(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	ctx := context.Background()
	if _, err := s.db.Exec("PRAGMA ignore_check_constraints=ON"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec("INSERT INTO usage_calendar_groups VALUES('2026-11-01',zeroblob(32),'a','completed',zeroblob(1000000),?, '[]',1)", hotInput(1).Binding.SessionHash); err != nil {
		t.Fatal(err)
	}
	if err := validateSchemaSurface(ctx, s.db, latestVersion()); err == nil {
		t.Fatal("malformed nullable accepted")
	}
}

func TestUsageCalendarDateSurvivesMidnightCompletionAndReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "router.db")
	s := openTestStore(t, path)
	ctx := context.Background()
	in := hotInput(1)
	in.StartedAtMS = time.Date(2026, 11, 1, 23, 55, 0, 0, time.Local).UnixMilli()
	if err := s.StartTurn(ctx, in); err != nil {
		t.Fatal(err)
	}
	finished := time.Date(2026, 11, 2, 0, 5, 0, 0, time.Local).UnixMilli()
	if err := s.Complete(ctx, Completion{RequestID: in.RequestID, FinishedAtMS: &finished, Status: "completed", CommitState: "yes"}); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	reopened := openTestStore(t, path)
	var day string
	if err := reopened.db.QueryRow("SELECT date FROM usage_calendar_request_days WHERE request_id=?", in.RequestID).Scan(&day); err != nil {
		t.Fatal(err)
	}
	if day != "2026-11-01" {
		t.Fatalf("completion moved frozen date: %s", day)
	}
}
