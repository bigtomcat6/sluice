package app

import (
	"net/http"

	"sluice/internal/ratelimit"
)

// prepareRateLimitObservation binds the one runtime store to this attempt's
// final request. A disabled store or unprovable identity is a safe zero handle.
func (d *Dispatcher) prepareRateLimitObservation(target ratelimit.Target, req *http.Request) (*ratelimit.Store, ratelimit.Handle) {
	if d == nil || d.runtime == nil || req == nil {
		return nil, ratelimit.Handle{}
	}
	store := d.runtime.RateLimits()
	if store == nil {
		return nil, ratelimit.Handle{}
	}
	return store, store.Prepare(target, req)
}
