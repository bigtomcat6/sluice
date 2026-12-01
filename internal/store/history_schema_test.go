package store

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func historyV3(t *testing.T, path string) *Store {
	t.Helper()
	s := createVersion2Fixture(t, path)
	if err := s.applyMigration(context.Background(), migrations[2]); err != nil {
		t.Fatal(err)
	}
	return s
}
func TestHistoryMigration003PreservesRows(t *testing.T) {
	path := filepath.Join(t.TempDir(), "router.db")
	old := historyV3(t, path)
	before := dumpRows(t, old.db, "SELECT "+legacyRequestColumns(3)+" FROM request_records ORDER BY request_id")
	old.Close()
	s := openTestStore(t, path)
	if got := countRows(t, s, "SELECT MAX(version) FROM schema_migrations"); got != int(latestVersion()) {
		t.Fatalf("version=%d want %d", got, latestVersion())
	}
	if got := dumpRows(t, s.db, "SELECT "+legacyRequestColumns(3)+" FROM request_records ORDER BY request_id"); !reflect.DeepEqual(got, before) {
		t.Fatal("history changed")
	}
	if got := countRows(t, s, "SELECT COUNT(*) FROM request_decisions"); got != 0 {
		t.Fatal("invented traces")
	}
}
func TestHistoryMigrationRollback(t *testing.T) {
	for _, stage := range []string{"decision_table", "history_indexes", "ledger", "final_validation", "before_commit"} {
		t.Run(stage, func(t *testing.T) {
			s := historyV3(t, filepath.Join(t.TempDir(), "router.db"))
			defer s.Close()
			before := migrationState(t, s, 3)
			reached := false
			err := s.applyMigrationWithHooks(context.Background(), mustMigrationVersion(t, 4), func(at string) error {
				if at == stage {
					reached = true
					return errors.New("PRIVATE_SENTINEL")
				}
				return nil
			}, nil)
			if err == nil || !reached || strings.Contains(err.Error(), "PRIVATE_SENTINEL") {
				t.Fatalf("stage=%s err=%v reached=%v", stage, err, reached)
			}
			if !reflect.DeepEqual(before, migrationState(t, s, 3)) {
				t.Fatal("partial migration")
			}
		})
	}
}
func TestDecisionTraceBoundsAndSecrets(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	ctx := context.Background()
	in := hotInput(91)
	in.DecisionTrace = &DecisionTrace{Version: 1, State: "complete", Source: "manual", AdmittedProvider: "a", SelectedProvider: "b", ConfigRevision: in.ConfigRevision, SelectedGeneration: 1}
	if err := s.StartTurn(ctx, in); err != nil {
		t.Fatal(err)
	}
	got, err := s.ReadDecision(ctx, in.RequestID)
	if err != nil || got.SelectedProvider != "b" {
		t.Fatalf("trace=%+v err=%v", got, err)
	}
	for _, bad := range []*DecisionTrace{
		{Version: 1, State: "complete", Source: "manual", AdmittedProvider: "a", SelectedProvider: "b", ConfigRevision: in.ConfigRevision, SelectedGeneration: 1, Conditions: []DecisionCondition{{Path: "secret=PRIVATE_SENTINEL", Kind: "time", Matched: true}}},
		{Version: 1, State: "complete", Source: "PRIVATE_SENTINEL", AdmittedProvider: "a", SelectedProvider: "b", ConfigRevision: in.ConfigRevision, SelectedGeneration: 1},
	} {
		in.RequestID = strings.Repeat("c", 32)
		in.DecisionTrace = bad
		if err := s.StartTurn(ctx, in); err == nil || strings.Contains(err.Error(), "PRIVATE_SENTINEL") {
			t.Fatalf("unsafe trace accepted: %v", err)
		}
	}
}
func TestHistoryRetentionCleansDecisions(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	ctx := context.Background()
	in := hotInput(92)
	in.DecisionTrace = &DecisionTrace{Version: 1, State: "complete", Source: "manual", AdmittedProvider: "a", SelectedProvider: "a", ConfigRevision: in.ConfigRevision, SelectedGeneration: 1}
	if err := s.StartTurn(ctx, in); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec("UPDATE request_records SET status='completed',finished_at_ms=2000 WHERE request_id=?", in.RequestID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RunRetention(ctx, retentionWindowMS+usageFactBucketMS+3000); err != nil {
		t.Fatal(err)
	}
	if countRows(t, s, "SELECT COUNT(*) FROM request_decisions") != 0 {
		t.Fatal("orphan trace")
	}
}

// Every pre-existing index must be byte-for-byte unchanged; only the four
// explicitly authored history indexes are added.
func legacyIndexesPreserved(before, after []string) bool {
	if len(after) != len(expectedIndexes) {
		return false
	}
	for _, want := range before {
		found := false
		for _, got := range after {
			if got == want {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}
