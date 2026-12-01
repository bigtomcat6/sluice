package store

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
)

// allocationJournalSchemaVersion is the first schema version that owns the
// allocation publication journal. Older schemas have no prepared-publication
// state and therefore cannot block a router rewrite.
const allocationJournalSchemaVersion = 11

// AllocationPublicationPending reports whether the durable allocation
// publication journal holds an unsettled base/candidate publication. It reads
// a private, disposable snapshot of the database and its WAL sidecars through a
// genuine mode=ro connection; the user's database is never opened in place,
// migrated, checkpointed or repaired. A genuinely missing database, or a
// verified schema older than the allocation journal (before migration 011),
// has no pending publication. An unreadable, malformed, unknown or newer schema
// fails closed.
//
// The caller must hold the state-directory lock that excludes a live Core for
// the whole check and any router rewrite that follows it. This helper never
// resolves the journal: resolution would mutate the store and belongs to a
// normal Core startup.
func AllocationPublicationPending(ctx context.Context, path string) (bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := validatePath(path); err != nil {
		return false, err
	}
	// A symlinked database or sidecar must be refused before any snapshot is
	// acquired. The snapshot copies sidecars by their path, so a link would make
	// the copy describe the link's directory instead of the target's real WAL,
	// and a database with an unsettled journal could look fresh. Dangling links
	// are not a fresh database either.
	if err := rejectSymlinkedDatabase(path); err != nil {
		return false, err
	}
	absolute, err := filepath.Abs(path)
	if err != nil {
		return false, storeErr(CodeOpenFailed, "database path could not be resolved")
	}
	return allocationPublicationPending(ctx, absolute,
		func(src, dst string) error { return copyFileContext(ctx, src, dst) },
		func(db *sql.DB) error { return db.Close() },
		func(cleanup func() error) error { return cleanup() })
}

// rejectSymlinkedDatabase refuses a symlinked main database, WAL, shared
// memory or rollback journal. Only the link entry itself is inspected, so a
// symlinked ancestor directory (such as the system temporary directory on
// macOS) remains supported.
func rejectSymlinkedDatabase(path string) error {
	for _, suffix := range preflightSuffixes {
		info, err := os.Lstat(path + suffix)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return storeErr(CodeOpenFailed, "database path could not be inspected")
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return storeErr(CodeOpenFailed, "database path and sidecars must not be symlinks")
		}
	}
	return nil
}

// allocationPublicationPending carries narrow test seams for the copy, close
// and cleanup boundaries. Production passes the private workspace and a real
// read-only SQLite handle.
func allocationPublicationPending(ctx context.Context, path string, copyFn func(src, dst string) error, closeDB func(*sql.DB) error, runCleanup func(func() error) error) (bool, error) {
	for range maxPreflightSnapshotAttempts {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		absent, err := migrationSourceAbsent(path)
		if err != nil {
			return false, migrationSelectionSnapshotError(err)
		}
		if absent {
			return false, nil
		}
		dir, cleanup, unstable, err := acquireConsistentPreflightSnapshot(path, copyFn)
		if err != nil {
			return false, migrationSelectionSnapshotError(err)
		}
		if unstable {
			continue
		}
		pending, readErr := readAllocationPublicationPendingSnapshot(ctx, filepath.Join(dir, "router.db"), closeDB)
		cleanupErr := runCleanup(cleanup)
		if cleanupErr != nil {
			return false, storeErr(CodeOpenFailed, "temporary workspace cleanup failed")
		}
		if readErr != nil {
			return false, readErr
		}
		return pending, nil
	}
	return false, storeErr(CodeOpenFailed, "allocation publication snapshot could not stabilize")
}

func readAllocationPublicationPendingSnapshot(ctx context.Context, path string, closeDB func(*sql.DB) error) (bool, error) {
	db, err := sql.Open("sqlite", readOnlyDSN(path))
	if err != nil {
		return false, storeErr(CodeOpenFailed, "temporary snapshot could not be opened")
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	pending, readErr := readAllocationPublicationPendingRows(ctx, db)
	closeErr := closeDB(db)
	if readErr != nil {
		return false, readErr
	}
	if closeErr != nil {
		return false, storeErr(CodeOpenFailed, "temporary snapshot close failed")
	}
	return pending, nil
}

func readAllocationPublicationPendingRows(ctx context.Context, db *sql.DB) (bool, error) {
	if err := db.PingContext(ctx); err != nil {
		return false, migrationSelectionSQLReadError(ctx, err)
	}
	current, err := inspectSchema(ctx, db)
	if err != nil {
		return false, migrationSelectionSQLReadError(ctx, err)
	}
	if current == 0 {
		return false, nil
	}
	// Verify the complete surface before trusting an older version. A ledger
	// that merely claims to predate the journal is not proof that the bytes
	// were never corrupted.
	if err := validateSchemaSurface(ctx, db, current); err != nil {
		return false, migrationSelectionSQLReadError(ctx, err)
	}
	if current < allocationJournalSchemaVersion {
		return false, nil
	}
	publication, err := loadAllocationPublication(ctx, db)
	if err != nil {
		return false, migrationSelectionSQLReadError(ctx, err)
	}
	return publication.hasPending(), nil
}
