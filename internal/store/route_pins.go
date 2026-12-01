package store

import (
	"context"
)

// MaxAttempts is the highest attempt number a request may record: one
// outside-plan start plus 16 root candidates plus 64 groups of 16 child
// attempts. It matches routepolicy.MaxRecordedAttempts without importing that
// package; migration 015 widens the database constraints to this value.
const MaxAttempts = 1041

// MaxFailoverSkips is the highest number of locally skipped providers one
// request may record, cooling and capacity reasons combined. Migration 009
// widened the database constraints to this value.
const MaxFailoverSkips = 16

// maxFailoverSkipsBytes is the storage bound for one request's skip list.
const maxFailoverSkipsBytes = 4096

// RoutePin is one pinned provider per route. PinnedAtMS is required,
// ExpiresAtMS is optional and must be later than the pin time.
type RoutePin struct {
	EndpointID  string
	ProviderID  string
	PinnedAtMS  int64
	ExpiresAtMS *int64
}

func validateRoutePin(p RoutePin) error {
	if !configuredIDRE.MatchString(p.EndpointID) || !configuredIDRE.MatchString(p.ProviderID) || p.PinnedAtMS < 0 {
		return storeErr(CodeInvalidInput, "route pin invalid")
	}
	if p.ExpiresAtMS != nil && *p.ExpiresAtMS <= p.PinnedAtMS {
		return storeErr(CodeInvalidInput, "route pin expiry invalid")
	}
	return nil
}

// PutRoutePin upserts the pin of one route by endpoint_id.
func (s *Store) PutRoutePin(ctx context.Context, p RoutePin) error {
	if err := validateRoutePin(p); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO route_pins(endpoint_id,provider_id,pinned_at_ms,expires_at_ms) VALUES(?,?,?,?) ON CONFLICT(endpoint_id) DO UPDATE SET provider_id=excluded.provider_id,pinned_at_ms=excluded.pinned_at_ms,expires_at_ms=excluded.expires_at_ms`, p.EndpointID, p.ProviderID, p.PinnedAtMS, p.ExpiresAtMS)
	return hotWriteError(err)
}

// DeleteRoutePin removes the pin of one route. A missing row is not an error.
func (s *Store) DeleteRoutePin(ctx context.Context, endpointID string) error {
	if !configuredIDRE.MatchString(endpointID) {
		return storeErr(CodeInvalidInput, "endpoint id invalid")
	}
	_, err := s.db.ExecContext(ctx, "DELETE FROM route_pins WHERE endpoint_id=?", endpointID)
	return hotWriteError(err)
}

// LoadRoutePins lists every current pin, ordered by route.
func (s *Store) LoadRoutePins(ctx context.Context) ([]RoutePin, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT endpoint_id,provider_id,pinned_at_ms,expires_at_ms FROM route_pins ORDER BY endpoint_id")
	if err != nil {
		return nil, classify(err)
	}
	defer rows.Close()
	pins := []RoutePin{}
	for rows.Next() {
		var pin RoutePin
		if err := rows.Scan(&pin.EndpointID, &pin.ProviderID, &pin.PinnedAtMS, &pin.ExpiresAtMS); err != nil {
			return nil, classify(err)
		}
		pins = append(pins, pin)
	}
	return pins, rows.Err()
}

// DeleteExpiredRoutePins removes pins whose expiry has passed and returns how
// many rows were removed.
func (s *Store) DeleteExpiredRoutePins(ctx context.Context, nowMS int64) (int, error) {
	if nowMS < 0 {
		return 0, storeErr(CodeInvalidInput, "now invalid")
	}
	result, err := s.db.ExecContext(ctx, "DELETE FROM route_pins WHERE expires_at_ms IS NOT NULL AND expires_at_ms<=?", nowMS)
	if err != nil {
		return 0, hotWriteError(err)
	}
	removed, err := result.RowsAffected()
	if err != nil {
		return 0, classify(err)
	}
	return int(removed), nil
}
