package store

import (
	"context"
	"database/sql"
	"errors"
)

type EndpointSelection struct {
	EndpointID, ProviderID   string
	Generation, SelectedAtMS int64
}

func (s *Store) LoadEndpointSelection(ctx context.Context, endpointID string) (EndpointSelection, error) {
	if !configuredIDRE.MatchString(endpointID) {
		return EndpointSelection{}, storeErr(CodeInvalidInput, "endpoint id invalid")
	}
	v, err := scanHotRow(s.db.QueryRowContext(ctx, "SELECT "+hotProjection("endpoint_selection")+" FROM endpoint_selection WHERE endpoint_id=?", endpointID), "endpoint_selection")
	if errors.Is(err, sql.ErrNoRows) {
		return EndpointSelection{}, storeErr(CodeBindingNotFound, "no saved endpoint selection")
	}
	if err != nil {
		return EndpointSelection{}, err
	}
	return EndpointSelection{v[0].(string), v[1].(string), v[2].(int64), v[3].(int64)}, nil
}

// The router owns same-endpoint serialization and computes the next int64
// generation. In particular, wrapped/nonpositive generations cannot persist.
func (s *Store) PutEndpointSelection(ctx context.Context, row EndpointSelection) error {
	if !configuredIDRE.MatchString(row.EndpointID) || !configuredIDRE.MatchString(row.ProviderID) || row.Generation < 1 || row.SelectedAtMS < 0 {
		return storeErr(CodeInvalidInput, "endpoint selection invalid")
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO endpoint_selection(endpoint_id,provider_id,generation,selected_at_ms) VALUES(?,?,?,?) ON CONFLICT(endpoint_id) DO UPDATE SET provider_id=excluded.provider_id,generation=excluded.generation,selected_at_ms=excluded.selected_at_ms`, row.EndpointID, row.ProviderID, row.Generation, row.SelectedAtMS)
	return hotWriteError(err)
}

// DeleteEndpointSelection expresses the real "no selection" state: it removes
// the selection row without writing an illegal empty provider_id, and preserves
// bindings, request records and usage history. A missing row is not an error.
func (s *Store) DeleteEndpointSelection(ctx context.Context, endpointID string) error {
	if !configuredIDRE.MatchString(endpointID) {
		return storeErr(CodeInvalidInput, "endpoint id invalid")
	}
	_, err := s.db.ExecContext(ctx, "DELETE FROM endpoint_selection WHERE endpoint_id=?", endpointID)
	return hotWriteError(err)
}

// DeleteEndpointRoutingState forgets a deleted link atomically, without deleting
// request history. Callers serialize deletion with admission/view publication.
func (s *Store) DeleteEndpointRoutingState(ctx context.Context, endpointID string) error {
	if !configuredIDRE.MatchString(endpointID) {
		return storeErr(CodeInvalidInput, "endpoint id invalid")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return hotWriteError(err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `DELETE FROM endpoint_selection WHERE endpoint_id=?`, endpointID); err != nil {
		return hotWriteError(err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM session_bindings WHERE endpoint_id=?`, endpointID); err != nil {
		return hotWriteError(err)
	}
	return hotWriteError(tx.Commit())
}

// New paths preserve cancellation and stable classification, never raw driver
// text (including user-created trigger diagnostics).
func hotWriteError(err error) error {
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
	if classified := classify(err); errors.As(classified, &se) {
		return classified
	}
	return storeErr(CodeTelemetryUnavailable, "metadata operation failed")
}
