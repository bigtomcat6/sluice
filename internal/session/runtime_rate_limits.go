package session

import "sluice/internal/ratelimit"

// RateLimits returns the one lazy observation store for this runtime, or nil
// when initialization failed. It never takes DecisionRW, so guard paths that
// already hold it may call this accessor safely.
func (r *Runtime) RateLimits() *ratelimit.Store {
	if r == nil {
		return nil
	}
	return r.rateLimitsWith(ratelimit.NewStore)
}

func (r *Runtime) rateLimitsWith(create func() (*ratelimit.Store, error)) *ratelimit.Store {
	if r == nil {
		return nil
	}
	r.rateLimitOnce.Do(func() {
		if create == nil {
			return
		}
		store, err := create()
		if err == nil {
			r.rateLimits = store
		}
	})
	return r.rateLimits
}
