package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

// Section 3.3 rewrites history, not upgrades it. Independent refusal and
// rollback proofs now exercise the only authored initial schema.
func TestInitialChecksumAndAuthoredDDL(t *testing.T) {
	s := openRawTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	var got string
	if err := s.db.QueryRow(`SELECT checksum FROM schema_migrations WHERE version=1`).Scan(&got); err != nil {
		t.Fatal(err)
	}
	raw, err := migrationFS.ReadFile("migrations/001_initial.sql")
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(raw)
	if got != hex.EncodeToString(sum[:]) {
		t.Fatal("checksum differs from exact embedded bytes")
	}
	if err := validateHotSchema(context.Background(), s.db, latestVersion()); err != nil {
		t.Fatal(err)
	}
}

func TestInitialMigrationRollback(t *testing.T) {
	for _, stage := range []string{"after_sql", "after_ledger", "before_commit", "surface", "mid_sql", "checksum", "check_surface", "cancel_commit"} {
		t.Run(stage, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "router.db")
			db, err := sql.Open("sqlite", migrationDSN(path))
			if err != nil {
				t.Fatal(err)
			}
			db.SetMaxOpenConns(1)
			defer db.Close()
			s := &Store{db: db}
			if _, err := db.Exec(`PRAGMA user_version=0`); err != nil {
				t.Fatal(err)
			}
			before := snapshotDB(t, path)
			m := migrations[0]
			switch stage {
			case "surface":
				m.sql += `CREATE VIEW extra AS SELECT 1;`
			case "mid_sql":
				m.sql = strings.Join(strings.Split(m.sql, ";")[:2], ";") + `; SELECT * FROM absent;`
			case "checksum":
				m.checksum = strings.Repeat("a", 64)
			case "check_surface":
				m.sql = strings.ReplaceAll(m.sql, "generation>=1", "generation>=0")
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			reached := false
			err = s.applyMigrationWithHook(ctx, m, func(at string) error {
				if stage == "cancel_commit" && at == "before_commit" {
					reached = true
					cancel()
					return nil
				}
				if at == stage {
					reached = true
					return errors.New("SENTINEL")
				}
				return nil
			})
			requireCode(t, err, CodeMigrationFailed)
			if strings.Contains(err.Error(), "SENTINEL") {
				t.Fatal("unsafe rollback error")
			}
			if strings.HasPrefix(stage, "after_") || stage == "before_commit" || stage == "cancel_commit" {
				if !reached {
					t.Fatal("hook not reached")
				}
			}
			if len(userTableNames(t, s)) != 0 {
				t.Fatal("DDL/ledger committed on failure")
			}
			db.Close()
			requireSameSnapshot(t, before, snapshotDB(t, path))
		})
	}
}

func TestTurnMalformedPreflightPreservesBytes(t *testing.T) {
	for _, tc := range hotCorruptions {
		t.Run(tc.table+"/"+tc.set, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "router.db")
			s := openRawTestStore(t, path)
			if err := s.StartTurn(context.Background(), hotInput(1)); err != nil {
				t.Fatal(err)
			}
			if err := s.PutEndpointSelection(context.Background(), EndpointSelection{"deepseek", "a", 1, 0}); err != nil {
				t.Fatal(err)
			}
			corruptHotRow(t, path, tc)
			requireLiveWAL(t, path)
			before := snapshotDB(t, path)
			_, err := Open(path)
			requireCode(t, err, CodeSchemaMalformed)
			requireSameSnapshot(t, before, snapshotDB(t, path))
			if strings.Contains(err.Error(), "SENTINEL") || strings.Contains(err.Error(), "SELECT") {
				t.Fatal("private row/SQL reflected")
			}
		})
	}
}

func TestHotSQLConstraints(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	if err := s.StartTurn(context.Background(), hotInput(1)); err != nil {
		t.Fatal(err)
	}
	if err := s.PutEndpointSelection(context.Background(), EndpointSelection{"deepseek", "a", 1, 0}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range hotCorruptions {
		if _, err := s.db.Exec(`UPDATE ` + tc.table + ` SET ` + tc.set); err == nil {
			t.Fatal("CHECK accepted corruption", tc)
		}
	}
	for _, stmt := range []string{`UPDATE request_records SET request_id='bad'`, `UPDATE session_bindings SET session_hash='bad'`, `UPDATE request_records SET endpoint_id=NULL`, `UPDATE request_records SET config_revision=x'61'`, `UPDATE request_records SET turn_kind='retry'`, `UPDATE request_records SET decision='retry'`, `UPDATE endpoint_selection SET generation=0`, `UPDATE request_records SET upstream_model='a'||char(0)||'b'`, `UPDATE session_bindings SET provider_id='a'||char(0)||'b'`} {
		if _, err := s.db.Exec(stmt); err == nil {
			t.Fatal("constraint accepted", stmt)
		}
	}
}

func TestHotConstraintSurfaceTamperingRejected(t *testing.T) {
	for _, tc := range []struct{ table, old, new string }{
		{"endpoint_selection", "generation>=1", "generation>=0"},
		{"session_bindings", "PRIMARY KEY (session_hash, endpoint_id)", "PRIMARY KEY (endpoint_id, session_hash)"},
		{"request_records", "CHECK(cached_tokens IS NULL OR prompt_tokens IS NULL OR cached_tokens<=prompt_tokens)", "CHECK(1)"},
		{"request_records", "provider_id TEXT NOT NULL", "provider_id TEXT NOT NULL UNIQUE"},
	} {
		t.Run(tc.table+tc.old, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "router.db")
			s := openRawTestStore(t, path)
			s.Close()
			db, err := sql.Open("sqlite", migrationDSN(path))
			if err != nil {
				t.Fatal(err)
			}
			var ddl string
			if err := db.QueryRow(`SELECT sql FROM sqlite_master WHERE name=?`, tc.table).Scan(&ddl); err != nil {
				t.Fatal(err)
			}
			changed := strings.ReplaceAll(ddl, tc.old, tc.new)
			if changed == ddl {
				t.Fatal("tamper did not change DDL")
			}
			if _, err := db.Exec(`DROP TABLE ` + tc.table + `;` + changed); err != nil {
				t.Fatal(err)
			}
			db.Close()
			before := snapshotDB(t, path)
			_, err = Open(path)
			requireCode(t, err, CodeSchemaMalformed)
			requireSameSnapshot(t, before, snapshotDB(t, path))
		})
	}
}

func TestMalformedLedgerDoesNotLeak(t *testing.T) {
	path := filepath.Join(t.TempDir(), "router.db")
	s := openRawTestStore(t, path)
	s.Close()
	tamperRollbackJournal(t, path, `ALTER TABLE schema_migrations RENAME TO old_ledger; CREATE TABLE schema_migrations(version TEXT PRIMARY KEY,applied_at_ms INTEGER,checksum TEXT); INSERT INTO schema_migrations(version,applied_at_ms,checksum) SELECT 'SENTINEL',applied_at_ms,checksum FROM old_ledger LIMIT 1; DROP TABLE old_ledger`)
	before := snapshotDB(t, path)
	_, err := Open(path)
	requireCode(t, err, CodeSchemaMalformed)
	requireSameSnapshot(t, before, snapshotDB(t, path))
	if strings.Contains(err.Error(), "SENTINEL") {
		t.Fatal("ledger leaked")
	}
}

func TestOversizedLedgerRejectedWithoutMutation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "router.db")
	s := openRawTestStore(t, path)
	s.Close()
	tamperRollbackJournal(t, path, `PRAGMA ignore_check_constraints=ON; UPDATE schema_migrations SET checksum=printf('%1000000s','SENTINEL')`)
	before := snapshotDB(t, path)
	_, err := Open(path)
	requireCode(t, err, CodeSchemaMalformed)
	requireSameSnapshot(t, before, snapshotDB(t, path))
	if strings.Contains(err.Error(), "SENTINEL") {
		t.Fatal("oversized private row escaped")
	}
}
