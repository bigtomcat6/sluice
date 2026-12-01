package store

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

// usageV13Store builds a genuine version-13 database so migration 014 runs
// against the previous real surface, not a hand-assembled subset.
func usageV13Store(t *testing.T, path string) *Store {
	t.Helper()
	db, err := sql.Open("sqlite", migrationDSN(path))
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	s := &Store{db: db, now: wallClockMS, path: path}
	for _, m := range migrations[:13] {
		if err := s.applyMigration(context.Background(), m); err != nil {
			db.Close()
			t.Fatal(err)
		}
	}
	return s
}

func TestUsageUTCMigrationV13UpgradeAndStageRollback(t *testing.T) {
	ctx := context.Background()
	m := mustMigrationVersion(t, 14)
	for _, stage := range []string{"utc_groups", "utc_units", "utc_versions", "utc_day_cache", "utc_meta", "utc_indexes", "utc_triggers", "ledger", "final_validation", "before_commit"} {
		t.Run(stage, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "router.db")
			s := usageV13Store(t, path)
			defer s.Close()
			reached := false
			err := s.applyMigrationWithHook(ctx, m, func(at string) error {
				if at == stage {
					reached = true
					return fmt.Errorf("PRIVATE_SENTINEL")
				}
				return nil
			})
			if err == nil || !reached || strings.Contains(err.Error(), "PRIVATE_SENTINEL") {
				t.Fatalf("stage=%s err=%v reached=%v", stage, err, reached)
			}
			if got := latestVersionApplied(t, s); got != 13 {
				t.Fatalf("failed 014 advanced ledger to %d", got)
			}
			if strings.Contains(err.Error(), "PRIVATE_SENTINEL") {
				t.Fatal("private sentinel escaped")
			}
			if stage != "before_commit" {
				if after := migrationState(t, s, 13); len(after) > 0 {
					for name := range utcColumns {
						if _, ok := after[name]; ok {
							t.Fatalf("table %s survived rollback", name)
						}
					}
				}
			}
		})
	}
}

func TestUsageUTCMigrationFreshAndLegacyPreserved(t *testing.T) {
	path := filepath.Join(t.TempDir(), "router.db")
	s := usageV13Store(t, path)
	// Keep an explicit version-14 fixture so 015 runs against the previous real
	// surface, with legacy data already present.
	if err := s.applyMigration(context.Background(), mustMigrationVersion(t, 14)); err != nil {
		s.Close()
		t.Fatal(err)
	}
	if got := latestVersionApplied(t, s); got != 14 {
		t.Fatalf("legacy fixture version = %d", got)
	}
	if err := validateSchemaSurface(context.Background(), s.db, 14); err != nil {
		s.Close()
		t.Fatalf("legacy fixture is not a complete version-14 schema: %v", err)
	}
	if _, err := s.db.Exec(`INSERT INTO usage_calendar_days(date,logical_requests,filtered_pruned,input_sum,input_known,input_candidate,input_unknown,input_overflow,output_sum,output_known,output_candidate,output_unknown,output_overflow,both_known,tokens_unknown) VALUES('2026-11-01',7,1,10,1,1,0,0,5,1,1,0,0,1,0)`); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	opened := openTestStore(t, path)
	defer opened.Close()
	if got := latestVersionApplied(t, opened); got != 17 {
		t.Fatalf("upgrade version = %d", got)
	}
	if err := validateSchemaSurface(context.Background(), opened.db, 17); err != nil {
		t.Fatalf("upgraded schema surface: %v", err)
	}
	if got := countRows(t, opened, "SELECT logical_requests FROM usage_calendar_days WHERE date='2026-11-01'"); got != 7 {
		t.Fatal("legacy day changed")
	}
	if got := countRows(t, opened, "SELECT COUNT(*) FROM usage_calendar_days WHERE filtered_pruned=1"); got != 1 {
		t.Fatal("legacy prune marker changed")
	}
	if got := countRows(t, opened, "SELECT COUNT(*) FROM usage_utc_meta"); got != 1 {
		t.Fatal("UTC meta not initialized")
	}
	if got := countRows(t, opened, "SELECT COUNT(*) FROM usage_utc_groups"); got != 0 {
		t.Fatal("migration backfilled facts")
	}
}

func TestUsageUTCTriggerSurfaceIsExact(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	ctx := context.Background()
	if err := validateSchemaSurface(ctx, s.db, 17); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec("DROP TRIGGER usage_revision_request_update"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`CREATE TRIGGER usage_revision_request_update AFTER UPDATE ON request_records BEGIN SELECT 1; END`); err != nil {
		t.Fatal(err)
	}
	if err := validateSchemaSurface(ctx, s.db, 17); err == nil {
		t.Fatal("weakened trigger accepted")
	}
}
