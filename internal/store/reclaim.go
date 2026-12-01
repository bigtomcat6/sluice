package store

import (
	"context"
	"database/sql"
	"errors"
)

// Reclaim releases SQLite page caches without pinning every pooled
// connection. One context-bounded PRAGMA shrink_memory is executed against
// each ordinary pool in turn; database/sql borrows at most one connection per
// call and returns it before the next pool starts. A busy pool therefore makes
// this wait for one free connection at most, instead of holding every idle
// connection while waiting for a busy one.
//
// The routing snapshot's dedicated pool is deliberately excluded: it is the
// 1 Hz hot read path, and its single connection must stay warm rather than be
// borrowed by maintenance. The optional measurement pool is ordinary and idle
// between opt-in reads, so it is included.
//
// The alternative (closing idle connections through a shortened idle timeout)
// also releases memory, but on the 1 Hz read pool it either does nothing (the
// connection is never idle) or forces a reconnect between snapshots. The
// bounded shrink keeps warm schema state, and a local synthetic run showed
// both candidates footprint-neutral while modernc's allocator retained its
// pooled regions; shrink is the smaller, non-disruptive choice.
func (s *Store) Reclaim(ctx context.Context) error {
	if s == nil {
		return nil
	}
	if ctx == nil {
		return storeErr(CodeInvalidInput, "nil reclaim context")
	}
	var errs []error
	if err := reclaimPool(ctx, s.db); err != nil {
		errs = append(errs, err)
	}
	if err := reclaimPool(ctx, s.readDB); err != nil {
		errs = append(errs, err)
	}
	if err := reclaimPool(ctx, s.measureDB); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// reclaimPool borrows one connection for the call, lets SQLite shrink that
// connection's cache, and returns it to the pool before the caller proceeds.
// PRAGMA shrink_memory is connection-scoped; this deliberately reaches one
// pooled connection rather than every open connection, because holding several
// idle connections while waiting for the rest is a starvation path for the
// 1 Hz snapshot and writes.
func reclaimPool(ctx context.Context, db *sql.DB) error {
	if db == nil {
		return nil
	}
	_, err := db.ExecContext(ctx, "PRAGMA shrink_memory")
	return err
}
