package store

import (
	"context"
	"database/sql"
)

// beginJoinedTx starts a write transaction whose end its caller can join.
//
// When ctx is cancelled, database/sql rolls a transaction back on a goroutine
// of its own, and the caller's deferred Rollback returns ErrTxDone at once.
// The writable pool begins IMMEDIATE, so that background rollback can still
// hold SQLite's write lock after the method returned: a completion worker
// cancelled by a shutdown deadline would then report itself stopped while its
// write transaction was still open. The transaction therefore runs on its own
// pool connection, and end closes that connection after rolling back.
// Conn.Close waits until the transaction, whichever goroutine rolled it back,
// has released the connection. ctx still bounds the pool wait, BEGIN, every
// statement and Commit exactly as with DB.BeginTx.
//
// The caller defers end right after a successful begin.
func (s *Store) beginJoinedTx(ctx context.Context) (*sql.Tx, func(), error) {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return nil, nil, err
	}
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		_ = conn.Close()
		return nil, nil, err
	}
	return tx, func() {
		_ = tx.Rollback()
		_ = conn.Close()
	}, nil
}
