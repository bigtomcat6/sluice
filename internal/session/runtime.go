package session

import (
	"sync"
	"sync/atomic"

	"sluice/internal/capacity"
	"sluice/internal/configured"
	"sluice/internal/ratelimit"
)

// Runtime owns the single immutable routing view. Task 6 published its initial
// view once. Task 9 activates the two settled locks: decisions take DecisionRW
// read locks so a publication can never change the view mid-decision, and the
// session mutation flow holds MutationMu → DecisionRW (write) across its
// candidate compile and publication. There is deliberately no exported publish
// or hot-load method: only the session mutation flow may replace the view.
//
// The per-account in-flight map tracks the frozen actual account of every
// in-flight request, retaining removed accounts' counters until those requests
// finish, even after the session's current binding has moved elsewhere. Map
// membership is rebuilt only while DecisionRW is held for writing (publication),
// so Begin/End may register and release the atomic.Int64 values while holding
// the read lock without racing a map write.
type Runtime struct {
	logicalInflight atomic.Int64
	MutationMu      sync.Mutex
	DecisionRW      sync.RWMutex
	view            atomic.Pointer[configured.View]
	thinking        thinkingEvidence
	learned         learnedEvidence
	// image is the memory-only runtime image-refusal set. It follows the same
	// target-generation retirement as learned evidence, so a changed or removed
	// provider/model never keeps refusing images under its old identity.
	image    imageEvidence
	inflight map[string]*atomic.Int64
	// capacityEngine is the single engine shared by every route. It is loaded
	// without DecisionRW so callers that already hold the decision read lock
	// never take a nested read lock while a publication writer is queued.
	capacityEngine atomic.Pointer[capacity.Engine]
	// globalLimit applies the effective global request concurrency on every
	// publication. It is installed once before serving; its lock is innermost.
	globalLimit func(int)
	// configPublished runs under MutationMu after the decision write section.
	configPublished func(*configured.View)
	quotaPublished  func(previous, next *configured.View)
	// rateLimitOnce lazily creates the single process-local observation store.
	// A failed initialization leaves it disabled for this runtime's lifetime.
	rateLimitOnce sync.Once
	rateLimits    *ratelimit.Store
}

func NewRuntime(view *configured.View) *Runtime {
	r := &Runtime{}
	r.view.Store(view)
	r.rebuildInflightLocked(view)
	return r
}

func (r *Runtime) Load() *configured.View {
	return r.view.Load()
}

// SetConfigPublicationObserver installs a local sidecar observer before serving.
// It must not take MutationMu or do network I/O.
func (r *Runtime) SetConfigPublicationObserver(apply func(*configured.View)) {
	r.MutationMu.Lock()
	defer r.MutationMu.Unlock()
	r.configPublished = apply
}

// SetQuotaPublicationObserver installs the quota evidence fence. It runs only
// for committed publications, under DecisionRW, before decisions or quota
// scope writers can consume the new view.
func (r *Runtime) SetQuotaPublicationObserver(apply func(previous, next *configured.View)) {
	r.DecisionRW.Lock()
	defer r.DecisionRW.Unlock()
	r.quotaPublished = apply
}

// SetGlobalLimitObserver installs the one callback that applies a published
// global request concurrency to the gateway limiter. It must be called before
// serving; later publications invoke it under DecisionRW for writing so the
// limiter never observes a half-published view. A raising change grants queued
// requests immediately; a lowering change never aborts active requests.
func (r *Runtime) SetGlobalLimitObserver(apply func(int)) {
	if r == nil {
		return
	}
	r.DecisionRW.Lock()
	defer r.DecisionRW.Unlock()
	r.globalLimit = apply
}

// Capacity returns the one engine shared by every published route, or nil
// before NewRouter installs it. The accessor is intentionally lock-free: a
// guard path may call it while it already holds DecisionRW for reading, and a
// nested RLock would deadlock once a publication writer is queued.
func (r *Runtime) Capacity() *capacity.Engine {
	if r == nil {
		return nil
	}
	return r.capacityEngine.Load()
}

// installCapacity publishes the current graph's limits into the first engine
// installed on this Runtime. A later Router constructed over the same Runtime
// keeps that engine and its clock, so all decisions and publications observe
// one consistent occupancy. The caller must not already hold DecisionRW.
func (r *Runtime) installCapacity(e *capacity.Engine) {
	if r == nil || e == nil || r.capacityEngine.Load() != nil {
		return
	}
	r.DecisionRW.Lock()
	defer r.DecisionRW.Unlock()
	if r.capacityEngine.Load() != nil {
		return
	}
	r.capacityEngine.Store(e)
	if view := r.view.Load(); view != nil && view.Graph() != nil {
		e.Publish(view.Graph().CapacityConfig(), view.Graph().UpstreamConfig())
	}
}

// rebuildInflightLocked rebuilds the per-account counter map from the published
// view under the write lock. Existing counters are preserved by identity so an
// in-flight request's registration survives an add-only publication; a removed
// account's counter is retained while any frozen request still owns it.
func (r *Runtime) rebuildInflightLocked(view *configured.View) {
	next := make(map[string]*atomic.Int64)
	if view != nil {
		for _, p := range view.Graph().Providers() {
			if counter, ok := r.inflight[p.ID]; ok {
				next[p.ID] = counter
				continue
			}
			next[p.ID] = new(atomic.Int64)
		}
	}
	for id, counter := range r.inflight {
		if counter.Load() > 0 && next[id] == nil {
			next[id] = counter
		}
	}
	r.inflight = next
}

// publishCandidateLocked stores a replacement view and rebuilds the counter map.
// It assumes the caller already holds DecisionRW for writing; it exists so
// every account mutation can publish and align inside one write section
// without nesting the lock.
func (r *Runtime) publishCandidateLocked(view *configured.View) {
	previous := r.Load()
	r.thinking.mu.Lock()
	r.learned.mu.Lock()
	r.thinking.retire(view)
	r.view.Store(view)
	r.thinking.mu.Unlock()
	// Learned evidence is scoped to one target incarnation: a publication that
	// changes or removes a target retires it, while an unchanged target keeps
	// its generation so a completion admitted before this publication still
	// teaches it.
	r.learned.seedLocked(view)
	r.image.seedLocked(view)
	r.learned.mu.Unlock()
	r.rebuildInflightLocked(view)
	if engine := r.capacityEngine.Load(); engine != nil && view != nil && view.Graph() != nil {
		// DecisionRW (outer) → engine mutex (inner). Configured limits change
		// in place; live occupancy, holds and waiter state stay in the engine.
		engine.Publish(view.Graph().CapacityConfig(), view.Graph().UpstreamConfig())
	}
	if r.globalLimit != nil && view != nil && view.Graph() != nil {
		// DecisionRW (outer) → limiter mutex (inner). The limiter only hands
		// slots to its own waiters, so it never calls back into session state.
		r.globalLimit(view.Graph().MaxConcurrentRequests())
	}
	if r.quotaPublished != nil {
		r.quotaPublished(previous, view)
	}
}

// publishCandidate atomically installs a replacement view. The mutation flow
// holds MutationMu across the candidate compile and this call, and the
// DecisionRW write lock excludes in-flight decisions so no request observes a
// half-published view. It is unexported on purpose.
//
// Lock order is MutationMu → DecisionRW → per-session state lock → store. The
// caller must already hold MutationMu and must NOT already hold DecisionRW:
// publishCandidate takes the decision write lock itself, so calling it while a
// read section is held would self-deadlock.
func (r *Runtime) publishCandidate(view *configured.View) {
	r.DecisionRW.Lock()
	r.publishCandidateLocked(view)
	r.DecisionRW.Unlock()
}

// accountCounter returns the per-account in-flight counter, if the account is in
// the currently published view. It must be read while DecisionRW is held so the
// map membership cannot be rebuilt underneath the caller.
func (r *Runtime) accountCounter(providerID string) *atomic.Int64 {
	return r.inflight[providerID]
}

// InflightRequestsLocked projects the retained counters, including requests on
// deleted links/providers. The caller must already hold DecisionRW (read/write).
func (r *Runtime) InflightRequestsLocked() int64 { return r.logicalInflight.Load() }
