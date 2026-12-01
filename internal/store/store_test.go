package store

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
)

const (
	fixtureLocalModel  = "deepseek"
	fixtureTargetGo    = "opencode-go"
	fixtureTargetOR    = "openrouter"
	fixtureUpstreamGo  = "deepseek-v4.1-flash"
	fixtureCreatedAtMS = int64(1_700_000_000_000)
	sentinelPrompt     = "TEST_ONLY_PROMPT_SENTINEL_9f3a"
	sentinelKey        = "TEST_ONLY_KEY_SENTINEL_4c7b"
	sentinelRawSession = "TEST_ONLY_RAW_SESSION_SENTINEL_2d1e"
)

// Test labels are not store inputs: encode synthetic labels to legal IDs/HMACs.
func testHash(label string) string {
	sum := sha256.Sum256([]byte(label))
	return hex.EncodeToString(sum[:])
}
func testID(label string) string { return testHash(label)[:32] }
func fixtureStart(request, session, provider string) TurnStartInput {
	return TurnStartInput{RequestID: testID(request), Binding: TurnBinding{SessionHash: testHash(session), EndpointID: fixtureLocalModel, ProviderID: provider, ModelID: "deepseek-v4.1-flash", CreatedAtMS: fixtureCreatedAtMS, LastActivityAtMS: fixtureCreatedAtMS}, UpstreamModel: fixtureUpstreamGo, ConfigRevision: strings.Repeat("b", 64), TurnKind: "new_turn", Decision: "new_session", SelectionGeneration: 1, StartedAtMS: fixtureCreatedAtMS}
}
func requireCode(t *testing.T, err error, want string) {
	t.Helper()
	var se *Error
	if !errors.As(err, &se) || se.Code != want {
		t.Fatalf("want %s, got %v", want, err)
	}
}
func mustExec(t *testing.T, s *Store, stmt string) {
	t.Helper()
	if _, err := s.db.Exec(stmt); err != nil {
		t.Fatal(err)
	}
}
func countRows(t *testing.T, s *Store, query string, args ...any) int {
	t.Helper()
	var n int
	if err := s.db.QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}
func userTableNames(t *testing.T, s *Store) []string {
	t.Helper()
	names, err := userTables(context.Background(), s.db)
	if err != nil {
		t.Fatal(err)
	}
	return names
}
func tableColumns(t *testing.T, s *Store, table string) []string {
	t.Helper()
	specs, err := tableColumnSpecs(context.Background(), s.db, table)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, c := range specs {
		names = append(names, c.name)
	}
	return names
}
func indexNames(t *testing.T, s *Store) []string {
	t.Helper()
	names, err := schemaIndexNames(context.Background(), s.db)
	if err != nil {
		t.Fatal(err)
	}
	return names
}
func readFileBytes(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

type dbFileSnapshot struct {
	main    []byte
	sidecar map[string][]byte
}

func snapshotDB(t *testing.T, path string) dbFileSnapshot {
	t.Helper()
	snap := dbFileSnapshot{readFileBytes(t, path), map[string][]byte{}}
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		b, err := os.ReadFile(path + suffix)
		if err == nil {
			snap.sidecar[suffix] = b
		} else if !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
	}
	return snap
}
func snapshotKeys(s dbFileSnapshot) []string {
	var names []string
	for name := range s.sidecar {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}
func requireSameMain(t *testing.T, a, b dbFileSnapshot) {
	t.Helper()
	if !bytes.Equal(a.main, b.main) {
		t.Fatal("rejected open modified main database")
	}
}
func requireSameSnapshot(t *testing.T, a, b dbFileSnapshot) {
	t.Helper()
	requireSameMain(t, a, b)
	if !slices.Equal(snapshotKeys(a), snapshotKeys(b)) {
		t.Fatal("sidecar presence changed")
	}
	for name, data := range a.sidecar {
		if !bytes.Equal(data, b.sidecar[name]) {
			t.Fatal("sidecar bytes changed", name)
		}
	}
}
func tamperRollbackJournal(t *testing.T, path, stmt string) {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`PRAGMA journal_mode=DELETE;` + stmt); err != nil {
		t.Fatal(err)
	}
}
func loadTestRequest(s *Store, label string) (TurnRequestRecord, error) {
	return s.LoadTurnRequest(context.Background(), testID(label))
}
func loadTestBinding(s *Store, label string) (TurnBinding, error) {
	return s.LoadTurnBinding(context.Background(), testHash(label), fixtureLocalModel)
}
func mustStart(t *testing.T, s *Store, request, session, provider string) {
	t.Helper()
	if err := s.StartTurn(context.Background(), fixtureStart(request, session, provider)); err != nil {
		t.Fatal(err)
	}
}

func TestBindingSurvivesReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "router.db")
	s := openTestStore(t, path)
	mustStart(t, s, "request", "session", fixtureTargetGo)
	s.Close()
	s = openTestStore(t, path)
	b, err := loadTestBinding(s, "session")
	if err != nil || b.ProviderID != fixtureTargetGo {
		t.Fatal("binding changed", err)
	}
}

func TestRelativeOpenReopenPools(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := os.Mkdir("state 测试", 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join("state 测试", "router.db")
	abs, _ := filepath.Abs(path)
	s := openRawTestStore(t, path)
	mustStart(t, s, "relative", "relative", fixtureTargetGo)
	for i := 0; i < 2; i++ {
		for _, pool := range []*sql.DB{s.db, s.readDB, s.snapshotDB, s.measureDB} {
			got, err := databaseFilePath(pool)
			if err != nil {
				t.Fatal(err)
			}
			a, e1 := os.Stat(got)
			b, e2 := os.Stat(abs)
			if e1 != nil || e2 != nil || !os.SameFile(a, b) {
				t.Fatal("pools disagree")
			}
		}
		if _, err := loadTestRequest(s, "relative"); err != nil {
			t.Fatal(err)
		}
		s.Close()
		if i == 0 {
			s = openTestStore(t, path)
		}
	}
}

func TestConnectionPragmasAndBoundedPool(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	ctx := context.Background()
	var held []*sql.Conn
	defer func() {
		for _, c := range held {
			c.Close()
		}
	}()
	for range maxOpenConns {
		c, err := s.db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		held = append(held, c)
		var mode string
		var fk, busy int
		if err := c.QueryRowContext(ctx, `PRAGMA journal_mode`).Scan(&mode); err != nil || mode != "wal" {
			t.Fatal("not WAL", err)
		}
		if err := c.QueryRowContext(ctx, `PRAGMA foreign_keys`).Scan(&fk); err != nil || fk != 1 {
			t.Fatal("FK disabled", err)
		}
		if err := c.QueryRowContext(ctx, `PRAGMA busy_timeout`).Scan(&busy); err != nil || busy < 1 || busy > 60000 {
			t.Fatal("unbounded timeout", err)
		}
	}
	if s.db.Stats().MaxOpenConnections != 4 || s.readDB.Stats().MaxOpenConnections != 2 ||
		s.snapshotDB.Stats().MaxOpenConnections != 1 || s.measureDB.Stats().MaxOpenConnections != 1 {
		t.Fatal("unbounded pools")
	}
}

func TestLoadBindingMissing(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	_, err := loadTestBinding(s, "missing")
	requireCode(t, err, CodeBindingNotFound)
}
func TestOpenRejectsInMemoryDatabase(t *testing.T) {
	_, err := Open(":memory:")
	requireCode(t, err, CodeInvalidInput)
}

func TestIncompatibleDatabaseRefusedWithoutMutation(t *testing.T) {
	for _, live := range []bool{false, true} {
		for _, tc := range []struct{ name, sql, code string }{
			{"newer", `UPDATE schema_migrations SET version=999 WHERE version=(SELECT MAX(version) FROM schema_migrations)`, CodeSchemaTooNew},
			{"old_checksum", `UPDATE schema_migrations SET checksum=printf('%064d',0)`, CodeSchemaChecksumMismatch},
			{"empty_ledger", `DELETE FROM schema_migrations`, CodeSchemaMalformed},
			{"old_surface", `ALTER TABLE session_bindings RENAME COLUMN provider_id TO target_id`, CodeSchemaMalformed},
		} {
			t.Run(fmt.Sprintf("%s/live=%t", tc.name, live), func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "router.db")
				s := openRawTestStore(t, path)
				mustStart(t, s, "r", "s", fixtureTargetGo)
				if live {
					mustExec(t, s, tc.sql)
					requireLiveWAL(t, path)
				} else {
					s.Close()
					tamperRollbackJournal(t, path, tc.sql)
				}
				before := snapshotDB(t, path)
				opened, err := Open(path)
				if opened != nil {
					opened.Close()
				}
				requireCode(t, err, tc.code)
				requireSameSnapshot(t, before, snapshotDB(t, path))
			})
		}
	}
}

func TestMalformedSchemaRejected(t *testing.T) {
	for _, stmt := range []string{
		`DROP TABLE request_records`, `ALTER TABLE session_bindings ADD COLUMN extra TEXT`,
		`CREATE TABLE extra(x)`, `CREATE TABLE sqliteXextra(x)`,
		`DROP INDEX idx_request_records_started_at`,
		`DROP INDEX idx_session_bindings_last_activity; CREATE INDEX idx_session_bindings_last_activity ON session_bindings(created_at_ms)`,
		`CREATE INDEX sqliteXidx ON session_bindings(provider_id)`,
		`CREATE VIEW extra AS SELECT 1`, `CREATE TRIGGER extra AFTER INSERT ON session_bindings BEGIN SELECT 1; END`,
		`DROP INDEX idx_request_records_started_at; CREATE UNIQUE INDEX idx_request_records_started_at ON request_records(started_at_ms)`,
		`DROP INDEX idx_request_records_finished_at; CREATE INDEX idx_request_records_finished_at ON request_records(finished_at_ms) WHERE finished_at_ms IS NOT NULL`,
		`DROP INDEX idx_request_records_started_at; CREATE INDEX idx_request_records_started_at ON request_records(started_at_ms DESC)`,
		`ALTER TABLE session_bindings ADD COLUMN extra TEXT GENERATED ALWAYS AS('x') VIRTUAL`,
		`ALTER TABLE request_records ADD COLUMN extra TEXT GENERATED ALWAYS AS('x') VIRTUAL`,
		`ALTER TABLE schema_migrations ADD COLUMN extra TEXT GENERATED ALWAYS AS('x') VIRTUAL`,
	} {
		t.Run(stmt, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "router.db")
			s := openRawTestStore(t, path)
			s.Close()
			tamperRollbackJournal(t, path, stmt)
			before := snapshotDB(t, path)
			_, err := Open(path)
			requireCode(t, err, CodeSchemaMalformed)
			requireSameSnapshot(t, before, snapshotDB(t, path))
		})
	}
}

func TestCorruptDatabaseRejectedAndFilePreserved(t *testing.T) {
	path := filepath.Join(t.TempDir(), "router.db")
	garbage := bytes.Repeat([]byte("x"), 512)
	if err := os.WriteFile(path, garbage, 0600); err != nil {
		t.Fatal(err)
	}
	_, err := Open(path)
	var se *Error
	if !errors.As(err, &se) || (se.Code != CodeNotADatabase && se.Code != CodeSchemaMalformed) {
		t.Fatal(err)
	}
	if !bytes.Equal(garbage, readFileBytes(t, path)) {
		t.Fatal("corrupt bytes changed")
	}
}

func TestUnversionedDatabaseRefusedWithoutMutation(t *testing.T) {
	for _, stmt := range []string{`CREATE TABLE request_records(bogus TEXT)`, `CREATE TABLE schema_migrations(version INTEGER PRIMARY KEY,applied_at_ms INTEGER NOT NULL,checksum TEXT NOT NULL); CREATE TABLE request_records(bogus TEXT)`, `CREATE VIEW extra AS SELECT 1`} {
		path := filepath.Join(t.TempDir(), "router.db")
		tamperRollbackJournal(t, path, stmt)
		before := snapshotDB(t, path)
		_, err := Open(path)
		requireCode(t, err, CodeSchemaMalformed)
		requireSameSnapshot(t, before, snapshotDB(t, path))
	}
}

func TestPermissionDeniedDoesNotModifyFile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix permission oracle")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "router.db")
	s := openRawTestStore(t, path)
	s.Close()
	before := snapshotDB(t, path)
	if err := os.Chmod(dir, 0500); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(dir, 0700)
	opened, err := Open(path)
	if err == nil {
		opened.Close()
		t.Skip("identity bypasses read-only directory")
	}
	requireSameSnapshot(t, before, snapshotDB(t, path))
}

func TestStartSameSessionConcurrentStartsConverge(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for i := range 8 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			errs <- s.StartTurn(context.Background(), fixtureStart(fmt.Sprint(i), "shared", fixtureTargetGo))
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if countRows(t, s, `SELECT COUNT(*) FROM session_bindings`) != 1 || countRows(t, s, `SELECT COUNT(*) FROM request_records`) != 8 {
		t.Fatal("partial concurrent starts")
	}
}

func TestStartActivityUsesMonotonicMax(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
	mustStart(t, s, "r1", "s", fixtureTargetGo)
	in := fixtureStart("r2", "s", fixtureTargetOR)
	in.Binding.CreatedAtMS += 1
	in.Binding.LastActivityAtMS -= 5000
	if err := s.StartTurn(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	b, err := loadTestBinding(s, "s")
	if err != nil || b.CreatedAtMS != fixtureCreatedAtMS || b.LastActivityAtMS != fixtureCreatedAtMS || b.ProviderID != fixtureTargetOR {
		t.Fatal("MAX/created/provider invalid", err)
	}
}

func TestNoSensitiveSentinelsStored(t *testing.T) {
	path := filepath.Join(t.TempDir(), "router.db")
	s := openRawTestStore(t, path)
	mac := hmac.New(sha256.New, []byte("synthetic-installation-key"))
	mac.Write([]byte(sentinelRawSession))
	hash := hex.EncodeToString(mac.Sum(nil))
	in := fixtureStart("r", "s", fixtureTargetGo)
	in.Binding.SessionHash = hash
	if err := s.StartTurn(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	// Reject raw identity and unsafe error text, rather than merely omitting it
	// from an otherwise safe fixture. Check both returned errors and live bytes.
	bad := in
	bad.Binding.SessionHash = sentinelRawSession
	err := s.StartTurn(context.Background(), bad)
	requireCode(t, err, CodeInvalidInput)
	c := fixtureCompletion("r", 1)
	c.ErrorCode = new(string)
	*c.ErrorCode = sentinelKey
	e2 := s.Complete(context.Background(), c)
	requireCode(t, e2, CodeCompletionInvalid)
	combined := readFileBytes(t, path)
	if wal, err := os.ReadFile(path + "-wal"); err == nil {
		combined = append(combined, wal...)
	}
	if !bytes.Contains(combined, []byte(hash)) {
		t.Fatal("HMAC missing from durable bytes")
	}
	for _, sentinel := range []string{sentinelPrompt, sentinelKey, sentinelRawSession} {
		if bytes.Contains(combined, []byte(sentinel)) || strings.Contains(err.Error()+e2.Error(), sentinel) {
			t.Fatal("sensitive content escaped")
		}
	}
}
