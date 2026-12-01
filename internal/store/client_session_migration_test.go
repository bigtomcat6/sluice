package store

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// clientSessionV12Store builds a genuine version-12 database through the
// authored migrations, so 013 runs against real pre-existing metadata.
func clientSessionV12Store(t *testing.T, path string) *Store {
	t.Helper()
	db, err := sql.Open("sqlite", migrationDSN(path))
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	s := &Store{db: db, now: wallClockMS}
	for _, m := range migrations[:12] {
		if err := s.applyMigration(context.Background(), m); err != nil {
			db.Close()
			t.Fatal(err)
		}
	}
	return s
}

// The upgrade is additive: legacy rows stay unknown, the new pair is enforced
// at the SQL boundary, a bypassed CHECK is still refused by the row validator,
// and reopening applies nothing.
func TestClientSessionMigration(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "router.db")
	v12 := clientSessionV12Store(t, path)
	in := hotInput(811)
	if _, err := v12.db.Exec(`INSERT INTO request_records(request_id,session_hash,endpoint_id,provider_id,upstream_model,config_revision,turn_kind,decision,selection_generation,started_at_ms,model_id,status,downstream_commit_state,attempt_count,failover_state,failover_skips) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,0,'none','[]')`, in.RequestID, in.Binding.SessionHash, in.Binding.EndpointID, in.Binding.ProviderID, in.UpstreamModel, in.ConfigRevision, in.TurnKind, in.Decision, in.SelectionGeneration, in.StartedAtMS, in.Binding.ModelID, "inflight", "no"); err != nil {
		t.Fatal(err)
	}
	if _, err := v12.db.Exec(`INSERT INTO usage_calendar_request_days(request_id,date) VALUES(?,?)`, in.RequestID, "2026-11-01"); err != nil {
		t.Fatal(err)
	}
	if err := validateSchemaSurface(ctx, v12.db, 12); err != nil {
		t.Fatalf("v12 fixture rejected: %v", err)
	}
	before := migrationStateBefore(t, v12, 12)
	if err := v12.Close(); err != nil {
		t.Fatal(err)
	}

	s := openTestStore(t, path)
	if got := latestVersionApplied(t, s); got != latestVersion() {
		t.Fatalf("upgraded version = %d, want %d", got, latestVersion())
	}
	if !reflect.DeepEqual(before, migrationStateBefore(t, s, 12)) {
		t.Fatal("migration 013 changed pre-existing rows or the ledger")
	}
	legacy, err := s.LoadTurnRequest(ctx, in.RequestID)
	if err != nil || legacy.ClientSession != nil {
		t.Fatalf("legacy record was backfilled: %+v %v", legacy.ClientSession, err)
	}
	if got := tableDDL(t, s.db, "request_records"); got != authoredDDLByVersion[latestVersion()]["request_records"] {
		t.Fatalf("request_records authored DDL differs after the latest migration: %s", got)
	}

	// A complete pair is accepted; every half, foreign or out-of-contract shape
	// is refused at the SQL boundary.
	if _, err := s.db.Exec(`UPDATE request_records SET client_session_client='opencode',client_session_id='ses_abc-123' WHERE request_id=?`, in.RequestID); err != nil {
		t.Fatalf("valid pair rejected: %v", err)
	}
	for _, pair := range []struct{ client, id any }{
		{"opencode", nil},
		{nil, "ses_abc"},
		{"cursor", "ses_abc"},
		{"opencode", ""},
		{"opencode", "has space"},
		{"opencode", "has,comma"},
		{"opencode", "tab\there"},
		{"opencode", "é"},
		{"opencode", strings.Repeat("x", 257)},
	} {
		if _, err := s.db.Exec(`UPDATE request_records SET client_session_client=?,client_session_id=? WHERE request_id=?`, pair.client, pair.id, in.RequestID); err == nil {
			t.Fatalf("SQL accepted client session %v/%v", pair.client, pair.id)
		}
	}
	if _, err := s.db.Exec(`UPDATE request_records SET client_session_client='opencode',client_session_id='ses_abc-123' WHERE request_id=?`, in.RequestID); err != nil {
		t.Fatal(err)
	}

	// A foreign writer that bypasses CHECK is still refused by the row
	// validator, including a half-present pair.
	conn, err := s.db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, `PRAGMA ignore_check_constraints=ON`); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(ctx, `UPDATE request_records SET client_session_id=NULL WHERE request_id=?`, in.RequestID); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(ctx, `PRAGMA ignore_check_constraints=OFF`); err != nil {
		t.Fatal(err)
	}
	if err := validateSchemaSurface(ctx, s.db, latestVersion()); err == nil {
		t.Fatal("row validator accepted a half-present client session")
	}
	if _, err := s.db.Exec(`UPDATE request_records SET client_session_id='ses_abc-123' WHERE request_id=?`, in.RequestID); err != nil {
		t.Fatal(err)
	}
	if err := validateSchemaSurface(ctx, s.db, latestVersion()); err != nil {
		t.Fatalf("valid pair rejected by the surface: %v", err)
	}

	state := migrationState(t, s, latestVersion())
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	reopened := openTestStore(t, path)
	if latestVersionApplied(t, reopened) != latestVersion() {
		t.Fatal("reopen changed the ledger")
	}
	if !reflect.DeepEqual(state, migrationState(t, reopened, latestVersion())) {
		t.Fatal("reopen was not idempotent")
	}
	if err := reopened.Close(); err != nil {
		t.Fatal(err)
	}
}

// GLOB matching stops at an embedded NUL byte, so the SQL CHECK must refuse NUL
// itself: 'ses_a<NUL>tail' and even '<NUL>' otherwise pass and only the Go row
// validator rejects them later, which makes every read of the store fail. Both
// the INSERT and the UPDATE path are covered.
func TestClientSessionMigrationRefusesEmbeddedNUL(t *testing.T) {
	ctx := context.Background()
	s := clientSessionV12Store(t, filepath.Join(t.TempDir(), "router.db"))
	defer s.Close()
	clientSessionV12Seed(t, s)
	seeded := hotInput(812).RequestID
	if _, err := s.db.Exec(`INSERT INTO usage_calendar_request_days(request_id,date) VALUES(?,?)`, seeded, "2026-11-01"); err != nil {
		t.Fatal(err)
	}
	if err := s.applyMigration(ctx, mustMigrationVersion(t, 13)); err != nil {
		t.Fatal(err)
	}
	// Positive control: this exact INSERT shape is valid for a contract id, so a
	// NUL failure below belongs to the client-session CHECK itself.
	insertRecord := func(in TurnStartInput, client, id string) error {
		_, err := s.db.Exec(`INSERT INTO request_records(request_id,session_hash,endpoint_id,provider_id,upstream_model,config_revision,turn_kind,decision,selection_generation,started_at_ms,model_id,status,downstream_commit_state,attempt_count,failover_state,failover_skips,client_session_client,client_session_id) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,0,'none','[]',?,?)`, in.RequestID, in.Binding.SessionHash, in.Binding.EndpointID, in.Binding.ProviderID, in.UpstreamModel, in.ConfigRevision, in.TurnKind, in.Decision, in.SelectionGeneration, in.StartedAtMS, in.Binding.ModelID, "inflight", "no", client, id)
		return err
	}
	valid := hotInput(820)
	if err := insertRecord(valid, "opencode", "ses_abc-123"); err != nil {
		t.Fatalf("control client session pair rejected: %v", err)
	}
	if _, err := s.db.Exec(`DELETE FROM request_records WHERE request_id=?`, valid.RequestID); err != nil {
		t.Fatal(err)
	}
	for i, id := range []string{"\x00", "\x00ses_abc", "ses_\x00abc", "ses_abc\x00", "ses_abc\x00tail"} {
		in := hotInput(821 + i)
		if err := insertRecord(in, "opencode", id); err == nil {
			t.Fatalf("SQL accepted embedded NUL %q on INSERT", id)
		}
		if _, err := s.db.Exec(`UPDATE request_records SET client_session_client='opencode',client_session_id=? WHERE request_id=?`, id, seeded); err == nil {
			t.Fatalf("SQL accepted embedded NUL %q on UPDATE", id)
		}
	}
	if got := countRows(t, s, `SELECT COUNT(*) FROM request_records WHERE request_id<>?`, seeded); got != 0 {
		t.Fatalf("rejected NUL inserts left %d rows", got)
	}

	// A writer that bypasses CHECK shows why the SQL boundary must refuse NUL:
	// the row validator rejects such a row, so the whole store becomes unreadable.
	conn, err := s.db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(ctx, `PRAGMA ignore_check_constraints=ON`); err != nil {
		conn.Close()
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(ctx, `UPDATE request_records SET client_session_client='opencode',client_session_id=? WHERE request_id=?`, "ses_abc\x00tail", seeded); err != nil {
		conn.Close()
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(ctx, `PRAGMA ignore_check_constraints=OFF`); err != nil {
		conn.Close()
		t.Fatal(err)
	}
	// The pool holds one connection, so release it before the surface reads.
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	if err := validateSchemaSurface(ctx, s.db, 13); err == nil {
		t.Fatal("row validator accepted an embedded NUL")
	}
	if _, err := s.db.Exec(`UPDATE request_records SET client_session_id='ses_abc-123' WHERE request_id=?`, seeded); err != nil {
		t.Fatal(err)
	}
	if err := validateSchemaSurface(ctx, s.db, 13); err != nil {
		t.Fatalf("valid pair rejected by the surface: %v", err)
	}
}

// migrationStateBefore projects only the pre-013 surface and ledger rows, so an
// appended column cannot hide a rewritten legacy value.
func migrationStateBefore(t *testing.T, s *Store, version int64) map[string][]string {
	t.Helper()
	out := map[string][]string{}
	for table, cols := range expectedColumnsByVersion[version] {
		names := make([]string, 0, len(cols))
		for _, c := range cols {
			names = append(names, c.name)
		}
		out[table] = dumpRows(t, s.db, `SELECT `+strings.Join(names, ",")+` FROM `+table+` ORDER BY 1,2`)
	}
	out["schema_migrations"] = dumpRows(t, s.db, `SELECT version,applied_at_ms,checksum FROM schema_migrations WHERE version<=? ORDER BY version`, version)
	return out
}

func TestClientSessionMigrationStageFaultRollsBack(t *testing.T) {
	ctx := context.Background()
	s := clientSessionV12Store(t, filepath.Join(t.TempDir(), "router.db"))
	defer s.Close()
	clientSessionV12Seed(t, s)
	before := migrationState(t, s, 12)
	reached := false
	err := s.applyMigrationWithHook(ctx, mustMigrationVersion(t, 13), func(at string) error {
		if at == "records_client_session" {
			reached = true
			return fmt.Errorf("PRIVATE_SENTINEL")
		}
		return nil
	})
	if err == nil || !reached || strings.Contains(err.Error(), "PRIVATE_SENTINEL") {
		t.Fatalf("err=%v reached=%v", err, reached)
	}
	if !reflect.DeepEqual(before, migrationState(t, s, 12)) {
		t.Fatal("partial 013 changed the database")
	}
	if latestVersionApplied(t, s) != 12 {
		t.Fatal("failed 013 changed the ledger")
	}
}

func clientSessionV12Seed(t *testing.T, s *Store) {
	t.Helper()
	in := hotInput(812)
	if _, err := s.db.Exec(`INSERT INTO request_records(request_id,session_hash,endpoint_id,provider_id,upstream_model,config_revision,turn_kind,decision,selection_generation,started_at_ms,model_id,status,downstream_commit_state,attempt_count,failover_state,failover_skips) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,0,'none','[]')`, in.RequestID, in.Binding.SessionHash, in.Binding.EndpointID, in.Binding.ProviderID, in.UpstreamModel, in.ConfigRevision, in.TurnKind, in.Decision, in.SelectionGeneration, in.StartedAtMS, in.Binding.ModelID, "inflight", "no"); err != nil {
		t.Fatal(err)
	}
}
