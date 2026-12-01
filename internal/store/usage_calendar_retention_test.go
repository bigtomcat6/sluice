package store

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"path/filepath"
	"testing"
	"time"
)

func TestUsageLegacyCalendarRetentionWindowAndClockRollback(t *testing.T) {
	useUTCForCalendarEpochFixture(t)
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	ctx := context.Background()
	high := "2026-11-02"
	cutoff := calendarCutoff(high)
	boundary, _ := time.Parse(time.DateOnly, cutoff)
	expired := boundary.AddDate(0, 0, -1).Format(time.DateOnly)
	if _, err := s.db.Exec("UPDATE usage_calendar_meta SET enabled_date='2025-01-01',high_water_date=?", high); err != nil {
		t.Fatal(err)
	}
	tx, err := s.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	for _, day := range []string{cutoff, expired} {
		if err := calendarAddDay(ctx, tx, day, calendarTokenTotals{}); err != nil {
			t.Fatal(err)
		}
		key := sha256.Sum256([]byte(day))
		if _, err := tx.Exec("INSERT INTO usage_calendar_groups VALUES(?,?,'route','completed',NULL,?,'[]',1)", day, key[:], hotInput(1).Binding.SessionHash); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	now, _ := time.ParseInLocation(time.DateOnly, high, time.Local)
	if _, err := s.RunUsageCalendarRetention(ctx, now.UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if countRows(t, s, "SELECT COUNT(*) FROM usage_calendar_days") != 1 || countRows(t, s, "SELECT COUNT(*) FROM usage_calendar_groups") != 1 {
		t.Fatal("400-day boundary wrong")
	}
	if _, err := s.RunUsageCalendarRetention(ctx, now.AddDate(0, 0, -50).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	var stored string
	if err := s.db.QueryRow("SELECT high_water_date FROM usage_calendar_meta").Scan(&stored); err != nil || stored != high {
		t.Fatalf("high water rolled back: %s %v", stored, err)
	}
}

func TestUsageUTCRetentionNeverPrunesFilterGroups(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	ctx := context.Background()
	tx, err := s.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	stmt, err := tx.Prepare(`INSERT INTO usage_utc_groups(bucket_start_ms,fingerprint,endpoint_id,status,error_code,session_hash,unit_signature,parent_stats) VALUES(?,?,'route','completed',NULL,?,'[]',?)`)
	if err != nil {
		t.Fatal(err)
	}
	parent, _ := json.Marshal(usageParentFact{Logical: 1, Completed: 1})
	for i := 0; i < 50001; i++ {
		key := sha256.Sum256([]byte(fmt.Sprint(i)))
		if _, err := stmt.Exec(usageFactBucketStart(usageFixtureBaseMS), key[:], hotInput(1).Binding.SessionHash, string(parent)); err != nil {
			t.Fatal(err)
		}
	}
	stmt.Close()
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RunUsageUTCRetention(ctx, usageFixtureNowMS); err != nil {
		t.Fatal(err)
	}
	if countRows(t, s, "SELECT COUNT(*) FROM usage_utc_groups") != 50001 {
		t.Fatal("retention pruned filter identities")
	}
}
