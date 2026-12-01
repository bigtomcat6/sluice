// Package store is the durable, content-free metadata boundary. It owns the
// file-backed SQLite schema, the pre-dispatch binding/request transaction and
// the non-mutating schema checks that protect a user's existing database.
//
// It never reads credentials, never contacts an upstream and never stores
// prompt, completion, tool arguments, secrets or raw identity headers. All
// persisted session keys are caller-supplied HMACs. The one narrow exception is
// the optional per-request client_session pair (migration 013): OpenCode's
// native logical session id, recorded only for that admitted request's history
// and never used as identity, routing input or an aggregate key.
package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"sluice/internal/platform"

	"modernc.org/sqlite"
)

const maxPreflightSnapshotAttempts = 16

var preflightSuffixes = [...]string{"", "-wal", "-shm", "-journal"}

// Stable store error codes. Callers switch on Code, never on Detail, and Detail
// never contains prompt text, credentials or raw session identifiers.
const (
	CodeInvalidInput           = "store_invalid_input"
	CodeOpenFailed             = "store_open_failed"
	CodeNotADatabase           = "store_not_a_database"
	CodeSchemaMalformed        = "store_schema_malformed"
	CodeSchemaTooNew           = "store_schema_too_new"
	CodeSchemaChecksumMismatch = "store_schema_checksum_mismatch"
	CodeMigrationFailed        = "store_migration_failed"
	CodeBindingNotFound        = "store_binding_not_found"
	CodeBindingCapacity        = "store_binding_capacity"
	CodeRequestExists          = "store_request_exists"
	CodeRequestNotFound        = "store_request_not_found"
	CodeCompletionConflict     = "store_completion_conflict"
	CodeCompletionInvalid      = "store_completion_invalid_metadata"
	CodeTelemetryUnavailable   = "store_telemetry_unavailable"
	CodeTelemetryDegraded      = "store_telemetry_degraded"
	CodeShutdownTimeout        = "store_shutdown_timeout"
	CodeSnapshotTimeout        = "store_snapshot_timeout"
	CodeSnapshotOverflow       = "store_snapshot_overflow"
	CodeQuotaSamplingKey       = "store_quota_sampling_key"
	CodeQuotaSequenceStale     = "store_quota_sequence_stale"
)

// SQLite primary result codes (extended codes share the low byte).
const (
	sqliteConstraint = 19
	sqliteCorrupt    = 11
	sqliteNotADB     = 26
)

// maxOpenConns bounds the database/sql pool. modernc SQLite gives each
// connection its own page cache, so the pool is deliberately finite rather
// than left unbounded.
const (
	maxOpenConns = 4
	busyTimeout  = 5000

	// maxReadConns bounds the general read-only pool shared by history, usage
	// and calendar readers. A small finite pool keeps a mode=ro connection warm
	// without allowing unbounded read concurrency.
	maxReadConns = 2

	// maxSnapshotConns bounds the routing snapshot's own read-only pool. The
	// 1 Hz snapshot job must not queue behind longer general readers, and the
	// producer serializes its own reads, so one connection is sufficient.
	maxSnapshotConns = 1

	// maxMeasureConns bounds the optional measurement pool. Cache progress and
	// storage attribution are best-effort aggregates; one connection serializes
	// them so neither can occupy the normal read pool.
	maxMeasureConns = 1

	// readBusyTimeout is the finite SQLite busy timeout for the read-only
	// pools. This 500ms busy wait is separate from, and below, the snapshot
	// read's 1s outer deadline; a SQLite busy error may occur before that deadline.
	readBusyTimeout = 500
)

// Error is a store failure carrying a stable category.
type Error struct {
	Code   string
	Detail string
}

func (e *Error) Error() string { return e.Code + ": " + e.Detail }

func storeErr(code, format string, args ...any) *Error {
	return &Error{Code: code, Detail: fmt.Sprintf(format, args...)}
}

// Store is an open Router metadata database. It is safe for concurrent use.
type Store struct {
	db *sql.DB
	// failures is the memory-only recent upstream failure message cache. It
	// never reaches SQLite, a snapshot, a list, a CSV export or a log.
	failures *failureCache
	// operations is the bounded, memory-only duration window for named store
	// operations. The owning app takes one summary per collection window; it
	// never reaches SQLite, a snapshot, a list or the control API.
	operations operationTimingSet
	// Four fixed completion statements share the bounded writer pool. Keeping
	// their SQLite programs avoids compiling the same guarded projections for
	// every queued completion; transaction ownership remains per request.
	completions completionStatements
	// readDB is the general, long-lived, genuinely read-only pool used by
	// history, usage and calendar readers. It is opened with mode=ro, has no
	// _txlock=immediate and a finite 500ms busy timeout, so it can never acquire
	// a RESERVED/write lock. It is opened only after the writable pool and
	// schema validation succeed and is closed by Close.
	readDB *sql.DB
	// snapshotDB is the routing snapshot's separate single read-only
	// connection. Keeping the 1 Hz snapshot off readDB prevents a longer
	// history/usage read from starving the snapshot (and vice versa). It uses
	// the same bounded mode=ro DSN and is closed by Close.
	snapshotDB *sql.DB
	// measureDB is the single bounded, genuinely read-only connection used only
	// by optional usage measurements (cache volume and storage attribution).
	// Keeping them off readDB means an opt-in detail read can never starve the
	// normal readers.
	measureDB *sql.DB
	// now is the store-owned wall-clock seam. It is non-nil for a Store returned
	// by Open; the recovery path reads it to stamp recovered_at_ms. It is not a
	// package global, so a test can pin it without affecting other stores.
	now func() int64
	// usageEnabled turns on the in-memory snapshot usage prefix. Only the
	// Core-owned writer Store enables it; independent reads keep the whole-day
	// aggregate.
	usageEnabled atomic.Bool
	// usagePrefix holds the published immutable [start,cut) day aggregate and
	// usageGen fences it against writes that can change an already-frozen row.
	// Both are memory-only: a restart starts cold.
	usagePrefix  atomic.Pointer[snapshotUsagePrefix]
	usageGen     atomic.Uint64
	usageMu      sync.Mutex
	usageWarmMu  sync.Mutex
	usageStarted bool
	usageCancel  context.CancelFunc
	usageStop    chan struct{}
	usageDone    chan struct{}
	// Field the warm/advance worker's reported last failure.
	usageLastErr error
	// usageDayErr records a same-day semantic failure; see
	// recordSnapshotUsageDayError. It is guarded by usageMu.
	usageDayErr *snapshotUsageDayError
	// usageWarmFence is guarded by usageMu and is present from before the first
	// warm SQL read until that warm exits.
	usageWarmFence *snapshotUsageWarmFence
	// usageLastWarmMS is guarded by usageMu and records the last successful
	// prefix publication so idle ticks do not re-read.
	usageLastWarmMS int64
	// usageMu also guards the write registry; never hold it for SQL.
	usageFenceNext uint64
	// usageFences maps a registered write id to the earliest start time of a
	// row it may change; -1 marks a bulk writer with no bounded range. A warm
	// that would freeze a registered range must not publish.
	usageFences map[uint64]int64
	// path is the absolute database path used only for file-length budget
	// accounting. It carries no credentials or request content.
	path string
}

// wallClockMS is the default store clock: UTC milliseconds since the epoch.
func wallClockMS() int64 { return time.Now().UTC().UnixMilli() }

// nowMS reads the store clock, falling back to the wall clock if a Store was
// not constructed through Open.
func (s *Store) nowMS() int64 {
	if s.now != nil {
		return s.now()
	}
	return wallClockMS()
}

// Open opens (creating if absent) the SQLite database at path. Only a fresh
// initial schema is supported; an incompatible existing database is refused.
//
// An existing file is first inspected through a read-only, non-mutating
// connection that never sets journal_mode(WAL), so a database that will be
// rejected (newer schema, checksum mismatch, malformed/corrupt) keeps its
// bytes and sidecars exactly as they were. Only after that preflight do
// pending migrations run on a rollback-journal connection, and only after the
// whole surface validates is the WAL-configured pool opened. WAL, foreign-key
// enforcement and a finite busy timeout are set on every pooled connection.
func Open(path string) (*Store, error) {
	if err := validatePath(path); err != nil {
		return nil, err
	}
	// All pools must identify the same file, including the mode=ro URI pool.
	path, err := filepath.Abs(path)
	if err != nil {
		return nil, storeErr(CodeOpenFailed, "%v", err)
	}
	if err := preflight(path); err != nil {
		return nil, err
	}

	// Apply pending migrations without the persisted WAL pragma so a failed
	// migration leaves the journal mode unchanged.
	migrationDB, err := sql.Open("sqlite", migrationDSN(path))
	if err != nil {
		return nil, storeErr(CodeOpenFailed, "%v", err)
	}
	migrationDB.SetMaxOpenConns(1)
	migrationDB.SetMaxIdleConns(1)
	ms := &Store{db: migrationDB, path: path}
	ctx := context.Background()
	current, err := ms.inspectSchema(ctx)
	if err != nil {
		migrationDB.Close()
		return nil, err
	}
	if current > 0 {
		if err := validateSchemaSurface(ctx, migrationDB, current); err != nil {
			migrationDB.Close()
			return nil, err
		}
	}
	if err := ms.applyPending(ctx, current); err != nil {
		migrationDB.Close()
		return nil, err
	}
	if err := ms.validateSchemaSurface(ctx); err != nil {
		migrationDB.Close()
		return nil, err
	}
	migrationDB.Close()

	db, err := sql.Open("sqlite", dsn(path))
	if err != nil {
		return nil, storeErr(CodeOpenFailed, "%v", err)
	}
	db.SetMaxOpenConns(maxOpenConns)
	db.SetMaxIdleConns(maxOpenConns)
	if err := db.PingContext(ctx); err != nil {
		db.Close()
		return nil, classify(err)
	}
	s := &Store{db: db, now: wallClockMS, failures: newFailureCache(), path: path}
	_, err = s.inspectSchema(ctx)
	if err != nil {
		db.Close()
		return nil, err
	}
	if err := s.validateSchemaSurface(ctx); err != nil {
		db.Close()
		return nil, err
	}
	// The read-only pools are opened only after the writable pool and the full
	// schema surface validated, so a rejected or migrated database never gains
	// a read connection first.
	readDB, err := sql.Open("sqlite", snapshotReadDSN(path))
	if err != nil {
		db.Close()
		return nil, storeErr(CodeOpenFailed, "%v", err)
	}
	readDB.SetMaxOpenConns(maxReadConns)
	readDB.SetMaxIdleConns(maxReadConns)
	if err := readDB.PingContext(ctx); err != nil {
		readDB.Close()
		db.Close()
		return nil, classify(err)
	}
	// The 1 Hz routing snapshot gets its own single read-only connection so it
	// cannot queue behind a longer history, usage or calendar read.
	snapshotDB, err := sql.Open("sqlite", snapshotReadDSN(path))
	if err != nil {
		readDB.Close()
		db.Close()
		return nil, storeErr(CodeOpenFailed, "%v", err)
	}
	snapshotDB.SetMaxOpenConns(maxSnapshotConns)
	snapshotDB.SetMaxIdleConns(maxSnapshotConns)
	if err := snapshotDB.PingContext(ctx); err != nil {
		snapshotDB.Close()
		readDB.Close()
		db.Close()
		return nil, classify(err)
	}
	// Optional measurements use their own single read-only connection. They are
	// best-effort and must never consume a normal reader's slot.
	measureDB, err := sql.Open("sqlite", snapshotReadDSN(path))
	if err != nil {
		snapshotDB.Close()
		readDB.Close()
		db.Close()
		return nil, storeErr(CodeOpenFailed, "%v", err)
	}
	measureDB.SetMaxOpenConns(maxMeasureConns)
	measureDB.SetMaxIdleConns(maxMeasureConns)
	if err := measureDB.PingContext(ctx); err != nil {
		measureDB.Close()
		snapshotDB.Close()
		readDB.Close()
		db.Close()
		return nil, classify(err)
	}
	s.readDB = readDB
	s.snapshotDB = snapshotDB
	s.measureDB = measureDB
	if err := s.prepareCompletions(ctx); err != nil {
		s.Close()
		return nil, hotWriteError(err)
	}
	return s, nil
}

// preflight validates an existing database through a read-only connection to a
// private disposable copy. SQLite can create -wal/-shm sidecars just by opening
// a WAL-mode database, so the user-owned files are never opened here: the main
// DB and any existing -wal/-shm/-journal are copied byte-for-byte into a
// private temp directory and the copy is validated. Committed WAL content is
// therefore honored (no immutable=1), and the temp copy is deleted while
// its ancestor lease is held (unless cleanup itself fails closed). A
// missing file is left for the migration step to create. Two matching source
// observations detect changes during acquisition; without a filesystem snapshot
// they cannot exclude an uncooperative writer after the last observation.
func preflight(path string) error {
	return preflightWithCopy(path, copyFile)
}

// preflightWithCopy lets tests place a real SQLite checkpoint at a precise
// point in snapshot acquisition without mutating shared package state.
func preflightWithCopy(path string, copy func(src, dst string) error) error {
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return storeErr(CodeOpenFailed, "%v", err)
	}
	if !info.Mode().IsRegular() {
		return storeErr(CodeOpenFailed, "database path is not a regular file")
	}

	for range maxPreflightSnapshotAttempts {
		dir, cleanup, unstable, err := acquireConsistentPreflightSnapshot(path, copy)
		if err != nil {
			var se *Error
			if errors.As(err, &se) {
				return err
			}
			return storeErr(CodeOpenFailed, "%v", err)
		}
		if unstable {
			continue
		}
		// Validate and close the read-only pool before removing the snapshot;
		// Windows does not permit unlinking a database with open SQLite handles.
		validationErr := validatePreflightSnapshot(filepath.Join(dir, "router.db"))
		if err := cleanup(); err != nil {
			return storeErr(CodeOpenFailed, "temporary workspace cleanup failed")
		}
		return validationErr
	}
	return storeErr(CodeOpenFailed, "preflight snapshot could not stabilize")
}

type preflightSource struct {
	info   os.FileInfo
	digest [sha256.Size]byte
}

// Observe the entire source set before and after copying. Hashes are streamed:
// SQLite checkpoints may replace the main DB bytes without changing its size.
func observePreflightSources(path string) (sources [len(preflightSuffixes)]preflightSource, unstable bool, err error) {
	for i, suffix := range preflightSuffixes {
		src := path + suffix
		info, statErr := os.Stat(src)
		if errors.Is(statErr, os.ErrNotExist) {
			if i == 0 {
				return sources, true, nil
			}
			continue
		}
		if statErr != nil {
			return sources, false, statErr
		}
		if !info.Mode().IsRegular() {
			return sources, false, fmt.Errorf("preflight source is not a regular file")
		}
		sum, hashErr := fileDigest(src)
		if errors.Is(hashErr, os.ErrNotExist) {
			return sources, true, nil
		}
		if hashErr != nil {
			return sources, false, hashErr
		}
		end, statErr := os.Stat(src)
		if errors.Is(statErr, os.ErrNotExist) {
			return sources, true, nil
		}
		if statErr != nil {
			return sources, false, statErr
		}
		if !samePreflightFile(info, end) {
			return sources, true, nil
		}
		sources[i] = preflightSource{info: end, digest: sum}
	}
	return sources, false, nil
}

func samePreflightFile(a, b os.FileInfo) bool {
	return os.SameFile(a, b) && a.Size() == b.Size() && a.ModTime().Equal(b.ModTime()) && a.Mode() == b.Mode()
}

func fileDigest(path string) ([sha256.Size]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return [sha256.Size]byte{}, err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return [sha256.Size]byte{}, err
	}
	var sum [sha256.Size]byte
	copy(sum[:], h.Sum(nil))
	return sum, nil
}

func acquireConsistentPreflightSnapshot(path string, copyFileFn func(src, dst string) error) (dir string, cleanup func() error, unstable bool, err error) {
	before, unstable, err := observePreflightSources(path)
	if err != nil || unstable {
		return "", nil, unstable, err
	}
	dir, cleanup, err = platform.NewPreflightWorkspace()
	if err != nil {
		return "", nil, false, storeErr(CodeOpenFailed, "temporary workspace security policy is unsafe")
	}
	defer func() {
		if unstable || err != nil {
			if cleanupErr := cleanup(); cleanupErr != nil {
				err, unstable = storeErr(CodeOpenFailed, "temporary workspace cleanup failed"), false
				dir, cleanup = "", nil
				return
			}
			dir = ""
			cleanup = nil
		}
	}()
	for i, suffix := range preflightSuffixes {
		if before[i].info == nil {
			continue
		}
		src := path + suffix
		dst := filepath.Join(dir, "router.db"+suffix)
		if copyErr := copyFileFn(src, dst); copyErr != nil {
			var pathErr *os.PathError
			if errors.As(copyErr, &pathErr) && pathErr.Path == src && errors.Is(copyErr, os.ErrNotExist) {
				return dir, cleanup, true, nil
			}
			return dir, cleanup, false, copyErr
		}
		sum, hashErr := fileDigest(dst)
		if hashErr != nil {
			return dir, cleanup, false, hashErr
		}
		if sum != before[i].digest {
			return dir, cleanup, true, nil
		}
	}
	after, unstable, err := observePreflightSources(path)
	if err != nil || unstable {
		return dir, cleanup, unstable, err
	}
	for i := range before {
		if (before[i].info == nil) != (after[i].info == nil) || before[i].digest != after[i].digest {
			return dir, cleanup, true, nil
		}
		if before[i].info != nil && !samePreflightFile(before[i].info, after[i].info) {
			return dir, cleanup, true, nil
		}
	}
	return dir, cleanup, false, nil
}

func validatePreflightSnapshot(copyPath string) error {
	db, err := sql.Open("sqlite", readOnlyDSN(copyPath))
	if err != nil {
		return storeErr(CodeOpenFailed, "%v", err)
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	defer db.Close()

	ctx := context.Background()
	if err := db.PingContext(ctx); err != nil {
		return classify(err)
	}
	s := &Store{db: db}
	current, err := s.inspectSchema(ctx)
	if err != nil {
		return err
	}
	if current > 0 {
		return validateSchemaSurface(ctx, db, current)
	}
	return nil
}

// copyFile copies src to a new private file at dst without cancellation.
// It is used only for the disposable preflight copy.
func copyFile(src, dst string) error {
	return copyFileContext(context.Background(), src, dst)
}

// copyFileContext is copyFile with cancellation checks between bounded reads.
// The workspace cleanup still owns any partial destination on error.
func copyFileContext(ctx context.Context, src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	closed := false
	defer func() {
		if !closed {
			_ = out.Close()
		}
	}()
	buf := make([]byte, 256*1024)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, readErr := in.Read(buf)
		if n > 0 {
			if _, err := out.Write(buf[:n]); err != nil {
				return err
			}
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return readErr
		}
	}
	if err := out.Close(); err != nil {
		return err
	}
	closed = true
	return nil
}

// Close releases the database pools. It is safe to call more than once.
func (s *Store) Close() error {
	if s == nil {
		return nil
	}
	// Stop the background prefix worker before either read pool closes.
	s.stopSnapshotUsageWarm()
	// Released before the pools so no in-memory failure message outlives the
	// store that owns it.
	s.failures.clear()
	if s.db == nil {
		return nil
	}
	var err error
	for _, stmt := range []*sql.Stmt{s.completions.request, s.completions.finish, s.completions.binding, s.completions.advance} {
		if stmt != nil {
			if closeErr := stmt.Close(); closeErr != nil && err == nil {
				err = closeErr
			}
		}
	}
	if closeErr := s.db.Close(); closeErr != nil && err == nil {
		err = closeErr
	}
	if s.readDB != nil {
		if readErr := s.readDB.Close(); readErr != nil && err == nil {
			err = readErr
		}
	}
	if s.snapshotDB != nil {
		if snapshotErr := s.snapshotDB.Close(); snapshotErr != nil && err == nil {
			err = snapshotErr
		}
	}
	if s.measureDB != nil {
		if measureErr := s.measureDB.Close(); measureErr != nil && err == nil {
			err = measureErr
		}
	}
	return err
}

func validatePath(path string) error {
	if strings.TrimSpace(path) == "" {
		return storeErr(CodeInvalidInput, "empty database path")
	}
	if path == ":memory:" || strings.Contains(path, "mode=memory") {
		return storeErr(CodeInvalidInput, "in-memory databases are not supported; a file-backed database is required")
	}
	return nil
}

// dsn builds the writable pool DSN. The pragmas are connection parameters, so
// every pooled connection gets the same durability and integrity settings.
// The path and query must be encoded separately so filename punctuation cannot
// become a SQLite URI delimiter.
func dsn(path string) string {
	query := url.Values{}
	query.Add("_pragma", fmt.Sprintf("busy_timeout(%d)", busyTimeout))
	query.Add("_pragma", "journal_mode(WAL)")
	query.Add("_pragma", "foreign_keys(ON)")
	query.Set("_txlock", "immediate")
	return sqliteFileDSN(path, query)
}

// migrationDSN is the non-WAL connection used only to inspect and apply
// migrations, so a rejected migration cannot convert journal mode or leave
// sidecars behind.
func migrationDSN(path string) string {
	query := url.Values{}
	query.Add("_pragma", fmt.Sprintf("busy_timeout(%d)", busyTimeout))
	query.Add("_pragma", "foreign_keys(ON)")
	query.Set("_txlock", "immediate")
	return sqliteFileDSN(path, query)
}

// readOnlyDSN builds a true read-only file: URI connection (SQLITE_OPEN_URI +
// mode=ro). It is used only for validation and cannot write, so it never
// converts journal mode. The leading slash makes the URI absolute on POSIX and
// Windows (file:///C:/...).
func readOnlyDSN(path string) string {
	return readOnlyFileDSN(path, busyTimeout)
}

// snapshotReadDSN builds the shared read-only pool DSN: a mode=ro file URI with
// a finite 500ms busy timeout and deliberately no _txlock so every transaction
// the driver opens stays deferred. The read-only pools therefore hold at most a
// shared/WAL read mark and can never take RESERVED.
func snapshotReadDSN(path string) string {
	return readOnlyFileDSN(path, readBusyTimeout)
}

func readOnlyFileDSN(path string, busyMS int) string {
	query := url.Values{}
	query.Set("mode", "ro")
	query.Add("_pragma", fmt.Sprintf("busy_timeout(%d)", busyMS))
	return sqliteFileDSN(path, query)
}

func sqliteFileDSN(path string, query url.Values) string {
	slash := filepath.ToSlash(path)
	// filepath.ToSlash is host-dependent; keep a Windows drive path intact in
	// cross-platform builder tests without changing Unix filenames with '\\'.
	if len(slash) > 2 && slash[1] == ':' && slash[2] == '\\' {
		slash = strings.ReplaceAll(slash, `\`, "/")
	}
	if !strings.HasPrefix(slash, "/") {
		slash = "/" + slash
	}
	u := url.URL{Scheme: "file", Path: slash, RawQuery: query.Encode()}
	return u.String()
}

// classify maps a raw driver error to a stable store code where the failure is
// unambiguous, and otherwise returns the original error.
func classify(err error) error {
	if err == nil {
		return nil
	}
	var se *sqlite.Error
	if errors.As(err, &se) {
		switch se.Code() & 0xff {
		case sqliteNotADB:
			return storeErr(CodeNotADatabase, "file is not a SQLite database")
		case sqliteCorrupt:
			return storeErr(CodeSchemaMalformed, "database image is malformed")
		}
	}
	return err
}

// isUniqueViolation reports whether an insert failed because a primary key or
// unique index already held the value.
func isUniqueViolation(err error) bool {
	if err == nil {
		return false
	}
	var se *sqlite.Error
	if errors.As(err, &se) && se.Code()&0xff == sqliteConstraint {
		return true
	}
	return strings.Contains(strings.ToUpper(err.Error()), "UNIQUE CONSTRAINT FAILED")
}

func isRequestDuplicate(err error) bool {
	var se *sqlite.Error
	return errors.As(err, &se) && (se.Code() == 1555 || se.Code() == 2067)
}
