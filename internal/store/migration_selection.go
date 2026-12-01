package store

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
)

// ReadEndpointSelectionsForMigration reads the requested endpoint selections
// from a private consistent snapshot of an existing router database. It is
// intentionally not a Store: migration gets only this read-only projection,
// with no writable pool, schema application, checkpoint or journal recovery on
// the user's database. A genuinely missing database is an empty selection set;
// sidecars without their main file fail closed.
//
// The source files are copied and never repaired or opened read-only in place.
// Two source observations detect a changing file set within the existing
// preflight limits; without a filesystem snapshot an uncooperative writer after
// the last observation cannot be excluded. A real migration must already hold
// the existing instance/state locks that stop Core while this reader runs.
func ReadEndpointSelectionsForMigration(ctx context.Context, path string, endpointIDs []string) (map[string]EndpointSelection, error) {
	if err := validatePath(path); err != nil {
		return nil, err
	}
	absolute, err := filepath.Abs(path)
	if err != nil {
		return nil, storeErr(CodeOpenFailed, "%v", err)
	}
	return readEndpointSelectionsForMigration(ctx, absolute, endpointIDs,
		func(src, dst string) error { return copyFileContext(ctx, src, dst) },
		func(db *sql.DB) error { return db.Close() },
		func(cleanup func() error) error { return cleanup() })
}

// readEndpointSelectionsForMigration carries narrow test seams for the copy,
// close and cleanup failure boundaries. Production passes the real platform
// workspace and read-only SQLite handle.
func readEndpointSelectionsForMigration(ctx context.Context, path string, endpointIDs []string, copyFn func(src, dst string) error, closeDB func(*sql.DB) error, runCleanup func(func() error) error) (map[string]EndpointSelection, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	requested := make(map[string]struct{}, len(endpointIDs))
	for _, endpointID := range endpointIDs {
		if !configuredIDRE.MatchString(endpointID) {
			return nil, storeErr(CodeInvalidInput, "endpoint id invalid")
		}
		requested[endpointID] = struct{}{}
	}

	for range maxPreflightSnapshotAttempts {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		absent, err := migrationSourceAbsent(path)
		if err != nil {
			return nil, migrationSelectionSnapshotError(err)
		}
		if absent {
			// Confirm the whole set stayed absent rather than observing the
			// same transient gap twice in an otherwise live writer set.
			absent, err = migrationSourceAbsent(path)
			if err != nil {
				return nil, migrationSelectionSnapshotError(err)
			}
			if absent {
				return map[string]EndpointSelection{}, nil
			}
			continue
		}

		dir, cleanup, unstable, err := acquireConsistentPreflightSnapshot(path, copyFn)
		if err != nil {
			return nil, migrationSelectionSnapshotError(err)
		}
		if unstable {
			continue
		}
		selections, readErr := readMigrationSelectionSnapshot(ctx, filepath.Join(dir, "router.db"), requested, closeDB)
		cleanupErr := runCleanup(cleanup)
		if cleanupErr != nil {
			return nil, storeErr(CodeOpenFailed, "temporary workspace cleanup failed")
		}
		if readErr != nil {
			return nil, readErr
		}
		return selections, nil
	}
	return nil, storeErr(CodeOpenFailed, "migration selection snapshot could not stabilize")
}

// migrationSourceAbsent treats a missing main file as an empty database only
// when every sidecar is also absent. A stray -wal/-shm/-journal is not a fresh
// database and must not be mistaken for one.
func migrationSourceAbsent(path string) (bool, error) {
	if _, err := os.Stat(path); err == nil {
		return false, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	for _, suffix := range preflightSuffixes[1:] {
		if _, err := os.Stat(path + suffix); err == nil {
			return false, storeErr(CodeOpenFailed, "database sidecar exists without its main file")
		} else if !errors.Is(err, os.ErrNotExist) {
			return false, err
		}
	}
	return true, nil
}

func migrationSelectionSnapshotError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	var se *Error
	if errors.As(err, &se) {
		return err
	}
	return storeErr(CodeOpenFailed, "%v", err)
}

// readMigrationSelectionSnapshot validates the copied database and reads the
// requested rows through one mode=ro connection. The copy contains any
// committed WAL, so the latest committed selection is visible without
// immutable=1 or any checkpoint on the source.
func readMigrationSelectionSnapshot(ctx context.Context, path string, requested map[string]struct{}, closeDB func(*sql.DB) error) (map[string]EndpointSelection, error) {
	db, err := sql.Open("sqlite", readOnlyDSN(path))
	if err != nil {
		return nil, storeErr(CodeOpenFailed, "%v", err)
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	selections, readErr := readMigrationSelectionRows(ctx, db, requested)
	closeErr := closeDB(db)
	if readErr != nil {
		return nil, readErr
	}
	if closeErr != nil {
		return nil, storeErr(CodeOpenFailed, "temporary snapshot close failed: %v", closeErr)
	}
	return selections, nil
}

func readMigrationSelectionRows(ctx context.Context, db *sql.DB, requested map[string]struct{}) (map[string]EndpointSelection, error) {
	if err := db.PingContext(ctx); err != nil {
		return nil, migrationSelectionSQLReadError(ctx, err)
	}
	current, err := inspectSchema(ctx, db)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		return nil, err
	}
	if current == 0 {
		return map[string]EndpointSelection{}, nil
	}
	if err := validateSchemaSurface(ctx, db, current); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		return nil, err
	}
	columns, ok := expectedColumnsByVersion[current]["endpoint_selection"]
	if !ok {
		return nil, storeErr(CodeSchemaMalformed, "endpoint selection schema missing")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(ctx, "SELECT "+hotProjectionFor(columns)+" FROM endpoint_selection")
	if err != nil {
		return nil, migrationSelectionSQLReadError(ctx, err)
	}
	defer rows.Close()
	selections := make(map[string]EndpointSelection, len(requested))
	for rows.Next() {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		values, err := scanHotRowFor(current, rows, "endpoint_selection")
		if err != nil {
			return nil, err
		}
		endpointID := values[0].(string)
		if _, ok := requested[endpointID]; !ok {
			continue
		}
		selections[endpointID] = EndpointSelection{
			EndpointID:   endpointID,
			ProviderID:   values[1].(string),
			Generation:   values[2].(int64),
			SelectedAtMS: values[3].(int64),
		}
	}
	if err := rows.Err(); err != nil {
		return nil, migrationSelectionSQLReadError(ctx, err)
	}
	return selections, nil
}

func migrationSelectionSQLReadError(ctx context.Context, err error) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	return classify(err)
}
