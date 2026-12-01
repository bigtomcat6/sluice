package session

import (
	"context"
	"time"
)

const (
	// primaryRetryDelay is the minimum interval between attempts after a
	// completed local coordination failure for the same route expectation.
	primaryRetryDelay = 5 * time.Second
	// primaryWallClockInterval bounds how long the coordinator can go without
	// observing the wall clock again, covering sleep/resume and jumps.
	primaryWallClockInterval = 30 * time.Second
)

// WakePrimaries merges one wake request without blocking the publisher. The
// channel has capacity one, so concurrent configuration publication and
// boundary scheduling cannot build a backlog or perform coordination inline.
func (r *Router) WakePrimaries() {
	if r == nil || r.primaryWake == nil {
		return
	}
	select {
	case r.primaryWake <- struct{}{}:
	default:
	}
}

// RunPrimaries is the single blocking coordinator loop owned by the Core
// lifecycle. It reconciles every route at startup, then arms one timer for the
// nearest plan change, pin expiry, failure retry or the wall-clock cap. Timer
// callbacks only notify this loop; they never carry a stale view or write a
// selection themselves, so a late callback cannot recreate a removed route.
func (r *Router) RunPrimaries(ctx context.Context) {
	if r == nil || r.primaryWake == nil {
		return
	}
	immediate := 0
	for {
		if ctx.Err() != nil {
			return
		}
		r.coordinatePrimaries(ctx)
		if ctx.Err() != nil {
			return
		}
		delay, scheduled, stale := r.nextPrimaryWorkerDelay(r.now().UTC())
		if stale {
			if immediate >= 3 {
				// Bound a pathological stream of boundary/revision changes: after
				// three immediate revalidations, fall back to the wall-clock cap
				// instead of spinning. Actual coordination failures still use
				// their own five-second observation backoff.
				delay = primaryWallClockInterval
			} else {
				delay = 0
			}
			immediate++
		} else {
			immediate = 0
		}
		if !scheduled {
			// Nothing is schedulable: wait only for a publication wake.
			select {
			case <-ctx.Done():
				return
			case <-r.primaryWake:
			}
			continue
		}
		if delay <= 0 {
			// A stale record or a just-due retry is revalidated without arming a
			// zero timer. The bounded immediate count above prevents a spin.
			continue
		}
		fired := make(chan struct{}, 1)
		stop := r.afterFunc(delay, func() {
			select {
			case fired <- struct{}{}:
			default:
			}
		})
		select {
		case <-ctx.Done():
			stop()
			return
		case <-r.primaryWake:
			// A newer schedule supersedes this timer. Its callback, if it already
			// fired, writes only to the private abandoned channel.
			stop()
		case <-fired:
			stop()
		}
	}
}

// coordinatePrimaries reconciles every route's primary. It never holds an
// authority lock while calling EnsurePrimary; that function performs its own
// preflight outside the mutation lock and guarded commit.
func (r *Router) coordinatePrimaries(ctx context.Context) {
	view := r.runtime.Load()
	for _, ep := range view.Graph().Endpoints() {
		if ctx.Err() != nil {
			return
		}
		for attempt := 0; attempt < 3; attempt++ {
			err := r.EnsurePrimary(ctx, ep.ID)
			if err == nil || ctx.Err() != nil || primaryErrorCode(err) != CodeRouteDecisionChanged {
				break
			}
		}
	}
}

// nextPrimaryWorkerDelay chooses the nearest candidate instant: a changed
// revision/model/pin state, a fresh failure's five-second retry, a pin expiry,
// the next plan change or the thirty-second wall-clock cap.
func (r *Router) nextPrimaryWorkerDelay(now time.Time) (time.Duration, bool, bool) {
	type routeState struct {
		cell     *selectionCell
		model    string
		revision string
		record   primaryRecord
		observed bool
		pin      Pin
		pinned   bool
	}
	view := r.runtime.Load()
	endpoints := view.Graph().Endpoints()
	revision := view.Revision()
	states := make([]routeState, 0, len(endpoints))
	// Snapshot only the immutable route key and observation under authority.
	r.runtime.DecisionRW.RLock()
	for _, ep := range endpoints {
		if ep.SpecMode.Instance() {
			continue
		}
		cell := r.selections[ep.ID]
		record, observed := loadPrimaryRecord(cell)
		pin, pinned := loadCellPin(cell)
		states = append(states, routeState{cell: cell, model: ep.Model, revision: revision, record: record, observed: observed, pin: pin, pinned: pinned})
	}
	r.runtime.DecisionRW.RUnlock()
	if len(states) == 0 {
		return 0, false, false
	}
	delay := primaryWallClockInterval
	for _, state := range states {
		if !state.observed || state.record.configRevision != state.revision || state.record.model != state.model {
			return 0, true, true
		}
		if state.record.state == "error" {
			retryAt := state.record.recordedAt
			if retryAt.IsZero() {
				retryAt = state.record.evaluatedAt
			}
			remaining := retryAt.Add(primaryRetryDelay).Sub(now)
			if remaining < 0 {
				remaining = 0
			}
			if remaining < delay {
				delay = remaining
			}
		}
		if state.pinned && state.pin.ExpiresAt != nil {
			remaining := state.pin.ExpiresAt.Sub(now)
			if remaining < 0 {
				remaining = 0
			}
			if remaining < delay {
				delay = remaining
			}
		}
		if change := cellCachedPlanChange(state.cell); change != nil && change.Change.State == "known" && change.Change.At != nil {
			remaining := change.Change.At.Sub(now)
			if remaining < 0 {
				remaining = 0
			}
			if remaining < delay {
				delay = remaining
			}
		}
	}
	return delay, true, false
}
