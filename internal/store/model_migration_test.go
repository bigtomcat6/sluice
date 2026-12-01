package store

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func createVersion2Fixture(t *testing.T, path string) *Store {
	t.Helper()
	s := createVersion1Store(t, path)
	seedMigrationFixture(t, s)
	if err := s.applyMigration(context.Background(), migrations[1]); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`UPDATE request_records SET decision='follow_after_failure' WHERE request_id=?`, hotInput(6).RequestID); err != nil {
		t.Fatal(err)
	}
	mustExec(t, s, `INSERT INTO endpoint_settings(endpoint_id,hundred_k) VALUES('deepseek',5)`)
	return s
}

func legacyColumnList(table string) string {
	var cols []string
	for _, c := range expectedColumnsV2[table] {
		cols = append(cols, c.name)
	}
	return strings.Join(cols, ",")
}

func migrationState(t *testing.T, s *Store, version int64) map[string][]string {
	t.Helper()
	out := map[string][]string{}
	for table := range expectedColumnsByVersion[version] {
		out[table] = dumpRows(t, s.db, `SELECT * FROM `+table+` ORDER BY 1,2`)
	}
	out["schema"] = dumpRows(t, s.db, `SELECT type,name,tbl_name,sql FROM sqlite_master ORDER BY type,name`)
	return out
}

func TestModelMigrationPreservesRowsAndRepeats(t *testing.T) {
	path := filepath.Join(t.TempDir(), "router.db")
	v2 := createVersion2Fixture(t, path)
	before := map[string][]string{}
	for table := range expectedColumnsV2 {
		before[table] = dumpRows(t, v2.db, `SELECT * FROM `+table+` ORDER BY 1,2`)
	}
	indexes := indexDefinitions(t, v2.db)
	v2.Close()
	s := openTestStore(t, path)
	if got := countRows(t, s, `SELECT MAX(version) FROM schema_migrations`); got != int(latestVersion()) {
		t.Fatalf("migration chain stopped at %d, want %d", got, latestVersion())
	}
	for table, want := range before {
		where := ""
		if table == "schema_migrations" {
			where = " WHERE version<=2"
		}
		got := dumpRows(t, s.db, `SELECT `+legacyColumnList(table)+` FROM `+table+where+` ORDER BY 1,2`)
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("legacy %s data changed", table)
		}
	}
	for _, table := range []string{"request_records", "session_bindings"} {
		if countRows(t, s, `SELECT COUNT(*) FROM `+table+` WHERE model_id='deepseek-v4.1-flash'`) != 6 {
			t.Fatalf("%s model backfill missing", table)
		}
	}
	if !legacyIndexesPreserved(indexes, indexDefinitions(t, s.db)) {
		t.Fatal("indexes changed")
	}
	state := migrationState(t, s, 3)
	s.Close()
	s = openTestStore(t, path)
	if !reflect.DeepEqual(state, migrationState(t, s, 3)) {
		t.Fatal("repeat open changed data/schema/ledger")
	}
}

func TestModelMigrationRollback(t *testing.T) {
	for _, stage := range []string{"bindings_rebuild", "bindings_copy", "rebuild", "copy", "index", "ledger", "final_validation", "before_commit", "validator", "commit"} {
		t.Run(stage, func(t *testing.T) {
			s := createVersion2Fixture(t, filepath.Join(t.TempDir(), "router.db"))
			defer s.Close()
			before := migrationState(t, s, 2)
			m := mustMigrationVersion(t, 3)
			reached := false
			err := s.applyMigrationWithHooks(context.Background(), m, func(at string) error {
				if at == stage {
					reached = true
					return errors.New("PRIVATE_SENTINEL")
				}
				return nil
			}, func(ctx context.Context, tx *sql.Tx) error {
				switch stage {
				case "validator":
					reached = true
					_, err := tx.ExecContext(ctx, `ALTER TABLE session_bindings RENAME COLUMN model_id TO wrong_model`)
					return err
				case "commit":
					reached = true
					_, err := tx.ExecContext(ctx, `CREATE TEMP TABLE parent(id INTEGER PRIMARY KEY); CREATE TEMP TABLE child(ref INTEGER REFERENCES parent(id) DEFERRABLE INITIALLY DEFERRED); INSERT INTO child VALUES(99)`)
					return err
				}
				return nil
			})
			requireCode(t, err, CodeMigrationFailed)
			if !reached || strings.Contains(err.Error(), "PRIVATE_SENTINEL") {
				t.Fatalf("wrong failure: %v, reached=%v", err, reached)
			}
			if stage == "validator" && !strings.Contains(err.Error(), "surface rejected") {
				t.Fatal(err)
			}
			if stage == "commit" && !strings.Contains(err.Error(), "commit failed") {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(before, migrationState(t, s, 2)) {
				t.Fatal("rollback changed rows, indexes, DDL or ledger")
			}
			if err := validateSchemaSurface(context.Background(), s.db, 2); err != nil {
				t.Fatal(err)
			}
			if err := s.applyMigration(context.Background(), m); err != nil {
				t.Fatal("retry", err)
			}
		})
	}
}

// Simulate the frozen pre-003 validation boundary, not an executed old binary.
func legacyVersion2Validate(ctx context.Context, q schemaQueryer) error {
	rows, err := q.QueryContext(ctx, `SELECT version,checksum FROM schema_migrations ORDER BY version LIMIT 3`)
	if err != nil {
		return err
	}
	defer rows.Close()
	var current int64
	for rows.Next() {
		var version int64
		var checksum string
		if err := rows.Scan(&version, &checksum); err != nil {
			return err
		}
		if version > 2 {
			return storeErr(CodeSchemaTooNew, "legacy program refuses newer schema")
		}
		if version != current+1 {
			return storeErr(CodeSchemaMalformed, "legacy ledger is not contiguous")
		}
		if checksum != migrations[version-1].checksum {
			return storeErr(CodeSchemaChecksumMismatch, "legacy checksum differs")
		}
		current = version
	}
	return rows.Err()
}

func TestModelMigrationOldBinaryBoundary(t *testing.T) {
	path := filepath.Join(t.TempDir(), "router.db")
	v2 := createVersion2Fixture(t, path)
	if err := legacyVersion2Validate(context.Background(), v2.db); err != nil {
		t.Fatal("old validator must accept old fixture", err)
	}
	v2.Close()
	s := openTestStore(t, path)
	s.Close()
	before, perms := snapshotDB(t, path), dbPermissions(t, path)
	db, err := sql.Open("sqlite", readOnlyDSN(path))
	if err != nil {
		t.Fatal(err)
	}
	requireCode(t, legacyVersion2Validate(context.Background(), db), CodeSchemaTooNew)
	db.Close()
	requireSameSnapshot(t, before, snapshotDB(t, path))
	requireSamePermissions(t, perms, dbPermissions(t, path))
	s = openTestStore(t, path)
	if got := countRows(t, s, `SELECT MAX(version) FROM schema_migrations`); got != int(latestVersion()) || countRows(t, s, `SELECT COUNT(*) FROM request_records`) != 6 {
		t.Fatalf("old validation downgraded or deleted data (version=%d, want %d)", got, latestVersion())
	}
}

func TestModelMigrationVersionedDecisionDomain(t *testing.T) {
	for _, version := range []int64{1, 2} {
		t.Run(string(rune('0'+version)), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "router.db")
			s := createVersion1Store(t, path)
			if err := startLegacyTurn(s, hotInput(1)); err != nil {
				t.Fatal(err)
			}
			if version == 2 {
				if err := s.applyMigration(context.Background(), migrations[1]); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := s.db.Exec(`UPDATE request_records SET decision='cache_expired'`); err == nil {
				t.Fatal("old SQL accepted cache_expired")
			}
			corruptHotRow(t, path, struct{ table, set string }{"request_records", "decision='cache_expired'"})
			s.Close()
			before := snapshotDB(t, path)
			opened, err := Open(path)
			if opened != nil {
				opened.Close()
			}
			requireCode(t, err, CodeSchemaMalformed)
			requireSameSnapshot(t, before, snapshotDB(t, path))
		})
	}
}

func TestModelSQLConstraintsAndNoDefault(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	if err := s.StartTurn(context.Background(), hotInput(1)); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"session_bindings", "request_records"} {
		for _, bad := range []any{nil, "", "Bad", "-model", "a/b", "a\x00b", strings.Repeat("a", 65), []byte("model")} {
			if _, err := s.db.Exec(`UPDATE `+table+` SET model_id=?`, bad); err == nil {
				t.Fatalf("%s SQL accepted invalid model %v", table, bad)
			}
		}
		if _, err := s.db.Exec(`INSERT INTO ` + table + ` (` + legacyColumnList(table) + `) SELECT ` + legacyColumnList(table) + ` FROM ` + table); err == nil || !strings.Contains(err.Error(), "NOT NULL constraint failed") {
			t.Fatalf("%s missing model defaulted: %v", table, err)
		}
	}
}
