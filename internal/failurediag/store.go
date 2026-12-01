// Package failurediag stores a small, content-free failure trace for requests
// that did not reach durable main history.
//
// It owns one private SQLite database (failure-diagnostics.db) beside, never
// inside, the main router database. Records are closed enums only: no upstream
// message, error body, prompt, credential or arbitrary identifier is accepted.
// Writes are best effort, non-blocking and batched by one writer; reads never
// mutate the database, and retention is bounded by age and request groups.
package failurediag

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"sluice/internal/platform"

	_ "modernc.org/sqlite"
)

const (
	// FileName is the private database inside the caller's state directory.
	FileName = "failure-diagnostics.db"

	// MaxAttemptNo is the highest dispatched attempt number; 0 is reserved for
	// a request that never reached dispatch.
	MaxAttemptNo = 4

	// MaxRecords is the hard retained-row cap, enforced after every batch by
	// deleting the oldest complete request groups. It is deliberately small and
	// independent of router.db.
	MaxRecords = 10_000

	// LinkedRetention bounds an attempt row that belongs to main history. It
	// matches the history detail's 72-hour window.
	LinkedRetention = 72 * time.Hour

	// StandaloneRetention bounds a standalone rejection that has no main
	// history parent. The control layer may shorten a linked record further
	// using the authoritative parent start; this store stays parent-agnostic.
	StandaloneRetention = 14 * 24 * time.Hour

	// MaxQueuedRecords bounds the non-blocking in-memory handoff queue.
	MaxQueuedRecords = 128

	// MaxListRejections bounds one rejection list read.
	MaxListRejections = 100

	maxBatchRecords = 32
	batchWait       = 250 * time.Millisecond
	pruneEvery      = time.Minute
	busyTimeoutMS   = 2000
)

// Stable error codes. Detail never contains record fields or upstream text.
const (
	CodeInvalidInput    = "failure_diagnostics_invalid_input"
	CodeUnsafeState     = "failure_diagnostics_unsafe_state"
	CodeOpenFailed      = "failure_diagnostics_open_failed"
	CodeUnavailable     = "failure_diagnostics_unavailable"
	CodeClosed          = "failure_diagnostics_closed"
	CodeShutdownTimeout = "failure_diagnostics_shutdown_timeout"
)

// Error is a diagnostics failure carrying a stable category.
type Error struct {
	Code   string
	Detail string
}

func (e *Error) Error() string { return e.Code + ": " + e.Detail }

func diagErr(code, format string, args ...any) *Error {
	return &Error{Code: code, Detail: fmt.Sprintf(format, args...)}
}

type config struct {
	now           func() time.Time
	queueSize     int
	batchSize     int
	batchWait     time.Duration
	maxRecords    int
	pruneInterval time.Duration
	beforeWrite   func()
}

func defaultConfig() config {
	return config{
		now:           func() time.Time { return time.Now().UTC() },
		queueSize:     MaxQueuedRecords,
		batchSize:     maxBatchRecords,
		batchWait:     batchWait,
		maxRecords:    MaxRecords,
		pruneInterval: pruneEvery,
	}
}

// Store is one open diagnostics database. It is safe for concurrent use.
type Store struct {
	cfg config
	db  *sql.DB

	queue        chan Record
	shutdown     chan struct{}
	done         chan struct{}
	shutdownDone chan struct{}

	// enqueueMu makes the final non-blocking send and channel close mutually
	// exclusive, so Enqueue can never send on a closed channel.
	enqueueMu sync.RWMutex
	closed    atomic.Bool
	// lifecycle keeps reads from overlapping the final db.Close. The single
	// shutdown worker takes it exclusively after the writer has drained, so an
	// operation that passed the closed check finishes before the pool closes.
	lifecycle sync.RWMutex

	count atomic.Int64
	// lastPrune is writer-owned and gates only age cleanup. The count cap is
	// checked on every batch. There is no periodic timer: physical cleanup
	// piggybacks on an existing batched write.
	lastPrune time.Time

	closeOnce  sync.Once
	dbCloseErr error
}

// Open verifies that stateDir is the caller's private 0700 directory and opens
// the private failure-diagnostics database inside it. It never creates the
// state directory and never touches router.db.
func Open(stateDir string) (*Store, error) {
	return openWithConfig(stateDir, defaultConfig())
}

func openWithConfig(stateDir string, cfg config) (*Store, error) {
	if cfg.now == nil {
		cfg.now = defaultConfig().now
	}
	if cfg.queueSize < 1 {
		cfg.queueSize = MaxQueuedRecords
	}
	if cfg.batchSize < 1 {
		cfg.batchSize = maxBatchRecords
	}
	if cfg.batchWait <= 0 {
		cfg.batchWait = batchWait
	}
	if cfg.maxRecords < 1 {
		cfg.maxRecords = MaxRecords
	}
	if strings.TrimSpace(stateDir) == "" {
		return nil, diagErr(CodeUnsafeState, "empty state directory")
	}
	absoluteState, err := filepath.Abs(stateDir)
	if err != nil {
		return nil, diagErr(CodeUnsafeState, "state directory path is invalid")
	}
	stateDir = filepath.Clean(absoluteState)
	if err := platform.VerifyPrivateDir(stateDir); err != nil {
		return nil, diagErr(CodeUnsafeState, "state directory is not private")
	}

	path := filepath.Join(stateDir, FileName)
	// The WAL transition can use or remove an existing rollback journal.
	// Validate it before opening a connection, but let SQLite create it if needed.
	if err := verifyPrivateDiagnosticsFile(path+"-journal", false); err != nil {
		return nil, err
	}
	if err := ensurePrivateDatabase(path); err != nil {
		return nil, err
	}
	// Existing WAL/SHM objects are untrusted input too. Missing sidecars are
	// created with the private policy here, so SQLite never creates a fresh
	// object with an inherited mode/DACL of its own choosing.
	if err := ensurePrivateSidecars(path); err != nil {
		return nil, err
	}

	db, err := sql.Open("sqlite", dsn(path))
	if err != nil {
		return nil, diagErr(CodeOpenFailed, "open diagnostics database")
	}
	db.SetMaxOpenConns(2)
	db.SetMaxIdleConns(2)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := db.PingContext(ctx); err != nil {
		db.Close()
		return nil, diagErr(CodeOpenFailed, "diagnostics database unavailable")
	}
	if err := initSchema(ctx, db); err != nil {
		db.Close()
		return nil, err
	}
	// Recheck the private layout after schema initialization, including any
	// sidecars SQLite created. These path checks do not pin SQLite's opens.
	if err := platform.VerifyPrivateDir(stateDir); err != nil {
		db.Close()
		return nil, diagErr(CodeUnsafeState, "state directory changed")
	}
	if err := verifyDiagnosticsLayout(path); err != nil {
		db.Close()
		return nil, err
	}

	s := &Store{
		cfg:          cfg,
		db:           db,
		queue:        make(chan Record, cfg.queueSize),
		shutdown:     make(chan struct{}),
		done:         make(chan struct{}),
		shutdownDone: make(chan struct{}),
	}
	var initial int64
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM failure_diagnostics").Scan(&initial); err != nil {
		db.Close()
		return nil, diagErr(CodeOpenFailed, "diagnostics database schema unavailable")
	}
	s.count.Store(initial)
	go s.run()
	return s, nil
}

// verifyPrivateDiagnosticsFile rejects symlinked, non-regular, non-private or
// hard-linked objects. Only optional sidecars may be missing.
func verifyPrivateDiagnosticsFile(path string, required bool) error {
	info, err := os.Lstat(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		if required {
			return diagErr(CodeOpenFailed, "%s is missing", filepath.Base(path))
		}
		return nil
	case err != nil:
		return diagErr(CodeOpenFailed, "inspect %s", filepath.Base(path))
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return diagErr(CodeUnsafeState, "%s is not a regular file", filepath.Base(path))
	}
	if err := platform.VerifyPrivateFile(path); err != nil {
		return diagErr(CodeUnsafeState, "%s permissions are unsafe", filepath.Base(path))
	}
	linked, err := hasMultipleLinks(path, info)
	if err != nil {
		return diagErr(CodeOpenFailed, "inspect %s identity", filepath.Base(path))
	}
	if linked {
		return diagErr(CodeUnsafeState, "%s has multiple hard links", filepath.Base(path))
	}
	return nil
}

// ensurePrivateDatabase creates the fixed database file with private
// ownership/mode when absent and rejects every unsafe existing object.
func ensurePrivateDatabase(path string) error {
	_, err := os.Lstat(path)
	if err == nil {
		return verifyPrivateDiagnosticsFile(path, true)
	}
	if !errors.Is(err, os.ErrNotExist) {
		return diagErr(CodeOpenFailed, "inspect diagnostics database")
	}
	if err := platform.WritePrivateFile(path, nil); err != nil {
		return diagErr(CodeOpenFailed, "create diagnostics database")
	}
	return verifyPrivateDiagnosticsFile(path, true)
}

// ensurePrivateSidecars creates missing WAL/SHM files with the private policy
// before SQLite opens them, avoiding reliance on SQLite's own creation mode/DACL.
func ensurePrivateSidecars(path string) error {
	for _, suffix := range []string{"-wal", "-shm"} {
		file := path + suffix
		if _, err := os.Lstat(file); errors.Is(err, os.ErrNotExist) {
			if err := platform.WritePrivateFile(file, nil); err != nil {
				return diagErr(CodeOpenFailed, "create %s", filepath.Base(file))
			}
		} else if err != nil {
			return diagErr(CodeOpenFailed, "inspect %s", filepath.Base(file))
		}
		if err := verifyPrivateDiagnosticsFile(file, true); err != nil {
			return err
		}
	}
	return nil
}

// verifyDiagnosticsLayout validates the database and every existing SQLite
// sidecar after SQLite has opened them and before any feature write is
// admitted. A missing sidecar is allowed because SQLite removes it on close.
func verifyDiagnosticsLayout(path string) error {
	for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
		if err := verifyPrivateDiagnosticsFile(path+suffix, suffix == ""); err != nil {
			return err
		}
	}
	return nil
}

func initSchema(ctx context.Context, db *sql.DB) error {
	var version int
	if err := db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return diagErr(CodeOpenFailed, "read diagnostics schema version")
	}
	if version > 1 {
		return diagErr(CodeOpenFailed, "diagnostics schema is newer than this program")
	}
	statements := []string{
		`CREATE TABLE IF NOT EXISTS failure_diagnostics(
			request_id TEXT NOT NULL,
			attempt_no INTEGER NOT NULL,
			observed_at_ms INTEGER NOT NULL,
			source TEXT NOT NULL,
			stage TEXT NOT NULL,
			reason TEXT NOT NULL,
			dispatch TEXT NOT NULL,
			commit_state TEXT NOT NULL,
			upstream_status INTEGER NOT NULL,
			downstream_status INTEGER NOT NULL,
			rejected INTEGER NOT NULL CHECK(rejected IN (0,1)),
			PRIMARY KEY(request_id, attempt_no)
		)`,
		`CREATE INDEX IF NOT EXISTS failure_diagnostics_observed
			ON failure_diagnostics(observed_at_ms)`,
		`CREATE INDEX IF NOT EXISTS failure_diagnostics_rejections
			ON failure_diagnostics(source, stage, observed_at_ms DESC)`,
	}
	for _, statement := range statements {
		if _, err := db.ExecContext(ctx, statement); err != nil {
			return diagErr(CodeOpenFailed, "initialize diagnostics schema")
		}
	}
	if version == 0 {
		if _, err := db.ExecContext(ctx, "PRAGMA user_version=1"); err != nil {
			return diagErr(CodeOpenFailed, "record diagnostics schema version")
		}
	}
	return nil
}

func dsn(path string) string {
	query := url.Values{}
	query.Add("_pragma", fmt.Sprintf("busy_timeout(%d)", busyTimeoutMS))
	query.Add("_pragma", "journal_mode(WAL)")
	query.Set("_txlock", "immediate")
	slash := filepath.ToSlash(path)
	if len(slash) > 2 && slash[1] == ':' && slash[2] == '\\' {
		slash = strings.ReplaceAll(slash, `\`, "/")
	}
	if !strings.HasPrefix(slash, "/") {
		slash = "/" + slash
	}
	return (&url.URL{Scheme: "file", Path: slash, RawQuery: query.Encode()}).String()
}

// Enqueue validates one already-content-free record and hands it to the single
// writer without blocking. It returns false for an invalid record, a full
// queue or a closed store. Acceptance is best effort: a later database failure
// is not reported back to the request path.
func (s *Store) Enqueue(record Record) bool {
	if s == nil || !record.valid() {
		return false
	}
	s.enqueueMu.RLock()
	defer s.enqueueMu.RUnlock()
	if s.closed.Load() {
		return false
	}
	select {
	case s.queue <- record:
		return true
	default:
		return false
	}
}

func (s *Store) run() {
	defer close(s.done)
	for {
		record, ok := <-s.queue
		if !ok {
			return
		}
		batch := []Record{record}
		s.collect(&batch)
		s.flush(batch)
	}
}

// collect fills at most one batch. Shutdown short-circuits the wait but still
// drains whatever the closed queue already holds, so Close is a bounded flush.
func (s *Store) collect(batch *[]Record) {
	timer := time.NewTimer(s.cfg.batchWait)
	defer timer.Stop()
	for len(*batch) < s.cfg.batchSize {
		select {
		case record, ok := <-s.queue:
			if !ok {
				return
			}
			*batch = append(*batch, record)
		case <-s.shutdown:
			for len(*batch) < s.cfg.batchSize {
				select {
				case record, ok := <-s.queue:
					if !ok {
						return
					}
					*batch = append(*batch, record)
				default:
					return
				}
			}
			return
		case <-timer.C:
			return
		}
	}
}

func (s *Store) flush(batch []Record) {
	if len(batch) == 0 {
		return
	}
	if s.cfg.beforeWrite != nil {
		s.cfg.beforeWrite()
	}

	ctx := context.Background()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return
	}
	defer tx.Rollback()
	for _, record := range batch {
		_, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO failure_diagnostics(
			request_id, attempt_no, observed_at_ms, source, stage, reason,
			dispatch, commit_state, upstream_status, downstream_status, rejected
		) VALUES(?,?,?,?,?,?,?,?,?,?,?)`,
			record.RequestID, record.AttemptNo, record.ObservedAt.UnixMilli(),
			string(record.Source), string(record.Stage), string(record.Reason),
			string(record.Dispatch), string(record.Commit),
			record.UpstreamStatus, record.DownstreamStatus, boolInt(record.Rejected))
		if err != nil {
			return
		}
	}
	if err := s.pruneAge(ctx, tx, s.cfg.now()); err != nil {
		return
	}
	count, err := s.enforceCount(ctx, tx)
	if err != nil || count > int64(s.cfg.maxRecords) {
		return
	}
	if err := tx.Commit(); err != nil {
		return
	}
	s.count.Store(count)
}

// pruneAge performs the bounded TTL cleanup on an existing batched write. The
// interval limits how often expired rows are physically removed; reads still
// hide them, and physical deletion waits for the next write rather than an
// idle timer. lastPrune is writer-owned.
func (s *Store) pruneAge(ctx context.Context, tx *sql.Tx, now time.Time) error {
	if s.cfg.pruneInterval > 0 && !s.lastPrune.IsZero() &&
		now.Sub(s.lastPrune) < s.cfg.pruneInterval {
		return nil
	}
	linkedCutoff := now.Add(-LinkedRetention).UnixMilli()
	standaloneCutoff := now.Add(-StandaloneRetention).UnixMilli()
	if _, err := tx.ExecContext(ctx, `DELETE FROM failure_diagnostics
		WHERE (rejected=0 OR NOT (source=? AND stage=?)) AND observed_at_ms < ?
		   OR (rejected=1 AND source=? AND stage=?) AND observed_at_ms < ?`,
		string(SourcePrehistory), string(StagePrehistory), linkedCutoff,
		string(SourcePrehistory), string(StagePrehistory), standaloneCutoff); err != nil {
		return err
	}
	if s.cfg.pruneInterval > 0 {
		s.lastPrune = now
	}
	return nil
}

// enforceCount evicts the oldest whole request groups when a batch exceeds
// the cap and returns the actual retained count for the commit check.
func (s *Store) enforceCount(ctx context.Context, tx *sql.Tx) (int64, error) {
	const countSQL = "SELECT COUNT(*) FROM failure_diagnostics"
	var total int64
	if err := tx.QueryRowContext(ctx, countSQL).Scan(&total); err != nil {
		return 0, err
	}
	maxRecords := int64(s.cfg.maxRecords)
	if total <= maxRecords {
		return total, nil
	}
	rows, err := tx.QueryContext(ctx, `SELECT request_id, COUNT(*)
		FROM failure_diagnostics
		GROUP BY request_id
		ORDER BY MIN(observed_at_ms) ASC, request_id ASC`)
	if err != nil {
		return 0, err
	}
	type group struct {
		id    string
		count int64
	}
	var groups []group
	for rows.Next() {
		var g group
		if err := rows.Scan(&g.id, &g.count); err != nil {
			rows.Close()
			return 0, err
		}
		groups = append(groups, g)
	}
	if err := rows.Close(); err != nil {
		return 0, err
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	for _, g := range groups {
		if total <= maxRecords {
			break
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM failure_diagnostics WHERE request_id=?", g.id); err != nil {
			return 0, err
		}
		total -= g.count
	}
	// The grouped counts are estimates of what DELETE removed, not proof.
	err = tx.QueryRowContext(ctx, countSQL).Scan(&total)
	return total, err
}

// Lookup returns every retained attempt for one request, ordered by attempt.
// Reads do not refresh retention or trigger pruning.
func (s *Store) Lookup(ctx context.Context, requestID string) ([]Record, error) {
	if !validRequestID(requestID) {
		return nil, diagErr(CodeInvalidInput, "request id invalid")
	}
	if s == nil {
		return nil, diagErr(CodeClosed, "diagnostics store is closed")
	}
	s.lifecycle.RLock()
	defer s.lifecycle.RUnlock()
	if s.closed.Load() {
		return nil, diagErr(CodeClosed, "diagnostics store is closed")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	now := s.cfg.now()
	linkedCutoff := now.Add(-LinkedRetention).UnixMilli()
	standaloneCutoff := now.Add(-StandaloneRetention).UnixMilli()
	rows, err := s.db.QueryContext(ctx, `SELECT `+recordColumns+`
		FROM failure_diagnostics WHERE request_id=?
		AND (observed_at_ms >= ?
		     OR (rejected=1 AND source=? AND stage=? AND observed_at_ms >= ?))
		ORDER BY attempt_no ASC`, requestID, linkedCutoff,
		string(SourcePrehistory), string(StagePrehistory), standaloneCutoff)
	if err != nil {
		return nil, diagErr(CodeUnavailable, "diagnostics read unavailable")
	}
	defer rows.Close()
	return scanRecords(rows)
}

// ListRejections returns only the ordinary prehistory rejection class: a
// standalone record rejected before any main history exists. Privacy-prepare
// rejections and every dispatched attempt are excluded.
func (s *Store) ListRejections(ctx context.Context, limit int) ([]Record, error) {
	if limit < 1 || limit > MaxListRejections {
		return nil, diagErr(CodeInvalidInput, "rejection limit invalid")
	}
	if s == nil {
		return nil, diagErr(CodeClosed, "diagnostics store is closed")
	}
	s.lifecycle.RLock()
	defer s.lifecycle.RUnlock()
	if s.closed.Load() {
		return nil, diagErr(CodeClosed, "diagnostics store is closed")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	standaloneCutoff := s.cfg.now().Add(-StandaloneRetention).UnixMilli()
	rows, err := s.db.QueryContext(ctx, `SELECT `+recordColumns+`
		FROM failure_diagnostics
		WHERE source=? AND stage=? AND rejected=1 AND dispatch=? AND commit_state=?
		AND observed_at_ms >= ?
		ORDER BY observed_at_ms DESC, request_id DESC, attempt_no DESC LIMIT ?`,
		string(SourcePrehistory), string(StagePrehistory), string(DispatchNo), string(CommitNo),
		standaloneCutoff, limit)
	if err != nil {
		return nil, diagErr(CodeUnavailable, "rejection read unavailable")
	}
	defer rows.Close()
	return scanRecords(rows)
}

const recordColumns = `request_id, attempt_no, observed_at_ms, source, stage, reason,
	dispatch, commit_state, upstream_status, downstream_status, rejected`

func scanRecords(rows *sql.Rows) ([]Record, error) {
	var records []Record
	for rows.Next() {
		var (
			record        Record
			observedMS    int64
			source, stage string
			reason        string
			dispatch      string
			commit        string
			rejected      int
		)
		if err := rows.Scan(&record.RequestID, &record.AttemptNo, &observedMS,
			&source, &stage, &reason, &dispatch, &commit,
			&record.UpstreamStatus, &record.DownstreamStatus, &rejected); err != nil {
			return nil, diagErr(CodeUnavailable, "diagnostics row unreadable")
		}
		record.ObservedAt = time.UnixMilli(observedMS).UTC()
		record.Source = Source(source)
		record.Stage = Stage(stage)
		record.Reason = Reason(reason)
		record.Dispatch = Dispatch(dispatch)
		record.Commit = Commit(commit)
		record.Rejected = rejected == 1
		if !record.valid() {
			return nil, diagErr(CodeUnavailable, "diagnostics row invalid")
		}
		records = append(records, record)
	}
	if err := rows.Err(); err != nil {
		return nil, diagErr(CodeUnavailable, "diagnostics read unavailable")
	}
	return records, nil
}

// Close stops admission and waits for exactly one shutdown worker. The worker
// drains the bounded queue, waits for reads that passed the closed check, and
// closes the database even if the first Close caller's context expires. Every
// caller, including a retry, waits on that same completion.
func (s *Store) Close(ctx context.Context) error {
	if s == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	s.closeOnce.Do(func() {
		s.enqueueMu.Lock()
		s.closed.Store(true)
		close(s.shutdown)
		close(s.queue)
		s.enqueueMu.Unlock()
		go s.shutdownWorker()
	})
	select {
	case <-s.shutdownDone:
		return s.dbCloseErr
	case <-ctx.Done():
		return diagErr(CodeShutdownTimeout, "diagnostics shutdown incomplete")
	}
}

// shutdownWorker is started exactly once by the first Close. It completes the
// database close independently of the caller's deadline; dbCloseErr is written
// before shutdownDone is closed.
func (s *Store) shutdownWorker() {
	<-s.done
	// Wait for reads that passed the closed check, so the pool is never closed
	// underneath them.
	s.lifecycle.Lock()
	s.dbCloseErr = s.db.Close()
	s.lifecycle.Unlock()
	close(s.shutdownDone)
}

func boolInt(value bool) int {
	if value {
		return 1
	}
	return 0
}
