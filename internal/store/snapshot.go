package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

type ProviderDayStats struct {
	ProviderID                                                    string
	Requests, Errors, CompleteUsageRequests, UnknownUsageRequests int64
	PromptTokens, CachedTokens, OutputTokens                      int64
}

type RoutingSnapshotData struct {
	Bindings                             []TurnBinding
	RecentRequests                       []TurnRequestRecord
	Allocations                          map[string]*AllocationRecord
	SessionsTotal, RequestsRetainedTotal int64
	UsageDay                             string
	Providers                            []ProviderDayStats
	// UsageTodayOmitted reports that today's aggregate is intentionally absent
	// because the prefix is cold, invalid or belongs to a previous UTC day.
	UsageTodayOmitted       bool
	RouteStats              []RouteStats
	RouteStatsTruncated     bool
	RouteStatsWindowSeconds int64
}

// ReadRoutingSnapshot is content-free and uses only the four routing tables.
// All reads share one bounded, read-only WAL transaction; no registry access.
// The read uses the snapshot's own single-connection pool so general history,
// usage and calendar readers cannot starve the periodic snapshot.
func (s *Store) ReadRoutingSnapshot(ctx context.Context, nowMS int64) (RoutingSnapshotData, error) {
	defer s.observeOperationSince(OperationRoutingSnapshotRead, time.Now())
	if s.snapshotDB == nil {
		return RoutingSnapshotData{}, storeErr(CodeOpenFailed, "store has no dedicated snapshot read pool")
	}
	readCtx, cancel := context.WithTimeout(ctx, snapshotReadTimeout)
	defer cancel()
	tx, err := s.snapshotDB.BeginTx(readCtx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return RoutingSnapshotData{}, snapshotReadError(ctx, readCtx, err)
	}
	defer tx.Rollback()
	data, err := s.readRoutingProjection(readCtx, tx, nowMS)
	if err == nil {
		err = tx.Commit()
	}
	if err != nil {
		return RoutingSnapshotData{}, snapshotReadError(ctx, readCtx, err)
	}
	return data, nil
}

func snapshotBindingProjection() string {
	var fields []string
	// The public snapshot does not use head ownership. Admission, finalization
	// and startup still validate that private column through the full projection.
	for _, c := range expectedColumnsV4["session_bindings"] {
		if c.declType == "TEXT" && c.notNull {
			// Bound driver allocations without coercing the returned value.
			// scanHotRow still rejects non-string values and validates every
			// ID/hash. Repeating typeof here costs four checks per binding.
			fields = append(fields, fmt.Sprintf("CASE WHEN length(CAST(%s AS BLOB))<=64 THEN %s ELSE x'00' END", c.name, c.name))
		} else {
			fields = append(fields, hotProjectionFor([]columnSpec{c}))
		}
	}
	return strings.Join(fields, ",")
}

func (s *Store) readRoutingProjection(ctx context.Context, tx *sql.Tx, nowMS int64) (RoutingSnapshotData, error) {
	d := RoutingSnapshotData{Bindings: []TurnBinding{}, RecentRequests: []TurnRequestRecord{}, Allocations: map[string]*AllocationRecord{}, Providers: []ProviderDayStats{}, RouteStats: []RouteStats{}, RouteStatsWindowSeconds: 900}
	// Pin the published prefix before the transaction's first SQLite read. A
	// prefix published after this point was built from a different read
	// snapshot and may omit rows this snapshot can see; merging it would
	// undercount silently, so readSnapshotProviders rejects it.
	usagePrefix := s.pinSnapshotUsage(ctx)
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM session_bindings`).Scan(&d.SessionsTotal); err != nil {
		return d, err
	}
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM request_records`).Scan(&d.RequestsRetainedTotal); err != nil {
		return d, err
	}
	// Every legal binding fits the existing Store cap: sort these in Go after
	// reading ALL of them. Only an over-cap table needs a SQL top-N selection.
	bindingsQuery := `SELECT ` + snapshotBindingProjection() + ` FROM session_bindings LIMIT ?`
	if d.SessionsTotal > maxSnapshotBindings {
		bindingsQuery = `WITH bounded AS MATERIALIZED (
			SELECT rowid FROM session_bindings ORDER BY last_activity_at_ms DESC,session_hash,endpoint_id LIMIT ?
		) SELECT ` + snapshotBindingProjection() + ` FROM bounded JOIN session_bindings ON session_bindings.rowid=bounded.rowid`
	}
	rows, err := tx.QueryContext(ctx, bindingsQuery, maxSnapshotBindings)
	if err != nil {
		return d, err
	}
	for rows.Next() {
		v, e := scanHotRowFor(4, rows, "session_bindings")
		if e != nil {
			rows.Close()
			return d, e
		}
		d.Bindings = append(d.Bindings, turnBindingFromValues(v))
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return d, err
	}
	sort.Slice(d.Bindings, func(i, j int) bool {
		a, b := d.Bindings[i], d.Bindings[j]
		if a.LastActivityAtMS != b.LastActivityAtMS {
			return a.LastActivityAtMS > b.LastActivityAtMS
		}
		if a.SessionHash != b.SessionHash {
			return a.SessionHash < b.SessionHash
		}
		return a.EndpointID < b.EndpointID
	})
	rows, err = tx.QueryContext(ctx, recentRequestsSQL(), maxSnapshotRequests, maxSnapshotRequests)
	if err != nil {
		return d, err
	}
	for rows.Next() {
		r, e := scanTurnRequest(rows)
		if e != nil {
			rows.Close()
			return d, e
		}
		d.RecentRequests = append(d.RecentRequests, r)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return d, err
	}
	ids := make([]string, len(d.RecentRequests))
	for i := range d.RecentRequests {
		ids[i] = d.RecentRequests[i].RequestID
	}
	d.Allocations, err = loadAllocationRecords(ctx, tx, ids)
	if err != nil {
		return d, err
	}
	sort.Slice(d.RecentRequests, func(i, j int) bool {
		a, b := d.RecentRequests[i], d.RecentRequests[j]
		if a.StartedAtMS != b.StartedAtMS {
			return a.StartedAtMS > b.StartedAtMS
		}
		return a.RequestID < b.RequestID
	})
	// Aggregate the UTC-day provider projection. With the Core-owned prefix
	// enabled this reads only the indexed [cut, midnight) tail and merges the
	// published immutable prefix; otherwise it is the original whole-day scan.
	if err := s.readSnapshotProviders(ctx, tx, nowMS, usagePrefix, &d); err != nil {
		return d, err
	}
	err = readRouteStats(ctx, tx, nowMS, &d)
	return d, err
}

func routingAggregateError(err error) error {
	if err != nil && strings.Contains(err.Error(), "integer overflow") {
		return storeErr(CodeSnapshotOverflow, "token aggregate exceeds int64")
	}
	return err
}

// recentRequestsSQL selects the newest inflight requests first, up to the
// projection cap, then fills the remaining slots with the newest terminal rows.
// Inflight rows are found through finished_at_ms IS NULL and the rest keeps the
// existing started_at_ms, request_id history order. Final ordering is applied
// in Go; more than cap inflight rows therefore leave no terminal rows visible.
func recentRequestsSQL() string {
	return `WITH inflight AS MATERIALIZED (
		SELECT rowid FROM request_records
		WHERE finished_at_ms IS NULL AND status='inflight'
		ORDER BY started_at_ms DESC,request_id ASC LIMIT ?
	), recent AS MATERIALIZED (
		SELECT rowid FROM request_records
		WHERE NOT (finished_at_ms IS NULL AND status='inflight')
		ORDER BY started_at_ms DESC,request_id ASC
		LIMIT max(0,?-(SELECT COUNT(*) FROM inflight))
	), bounded AS MATERIALIZED (
		SELECT rowid FROM inflight UNION ALL SELECT rowid FROM recent
	) SELECT ` + hotProjection("request_records") + ` FROM bounded JOIN request_records ON request_records.rowid=bounded.rowid`
}

// Snapshot read bounds (A17.3). The read transaction is capped at 1s even
// when the caller supplies no earlier deadline; it is committed before any
// serialization or network work begins.
const (
	snapshotReadTimeout = time.Second
	maxSnapshotBindings = 10_000
	maxSnapshotRequests = 50
)

// snapshotReadError classifies a read failure. A caller cancellation/deadline
// is preserved distinctly (wrapped so errors.Is still matches); only the
// internally-created read deadline maps to CodeSnapshotTimeout.
func snapshotReadError(parent, readCtx context.Context, err error) error {
	switch {
	case err == nil:
		return nil
	case parent.Err() != nil:
		return fmt.Errorf("store snapshot read: %w", parent.Err())
	// database/sql may roll back the expired transaction before Commit,
	// returning ErrTxDone instead of its context error. Require the actual
	// read deadline and a cancellation-related error; never hide corruption.
	case readCtx.Err() == context.DeadlineExceeded &&
		(errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) || errors.Is(err, sql.ErrTxDone)):
		return storeErr(CodeSnapshotTimeout, "snapshot read exceeded its %s bound", snapshotReadTimeout)
	case errors.Is(err, context.Canceled):
		return fmt.Errorf("store snapshot read: %w", context.Canceled)
	default:
		return classify(err)
	}
}
