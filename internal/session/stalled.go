package session

import (
	"context"
	"errors"
	"sync"
	"time"

	"sluice/internal/gateway"
	"sluice/internal/store"
)

// ErrStalledAfterSwitch is a memory-only cause, never a durable/wire error code.
var ErrStalledAfterSwitch = errors.New("stalled_after_switch")

const stalledAfterSwitch = 30 * time.Second

// StalledCommitGate is the first-header boundary of the watched attempt.
type StalledCommitGate interface {
	State() gateway.CommitState
	TryAbort() bool
}

type stalledWatch struct {
	router    *Router
	cell      *selectionCell
	ctx       context.Context
	account   string
	started   time.Time
	gate      StalledCommitGate
	cancel    context.CancelCauseFunc
	stopTimer func()
	closed    bool
}

// publishSelection joins registration and timer expiry in one short section.
// Callers persist first; precision/auth publications with a valid current
// selection never call this and cannot reset a non-current account's clock.
func (r *Router) publishSelection(cell *selectionCell, next *store.EndpointSelection) {
	cell.stallMu.Lock()
	defer cell.stallMu.Unlock()
	previous := cell.current.Load()
	before, after := "", ""
	if previous != nil {
		before = previous.ProviderID
	}
	if next != nil {
		after = next.ProviderID
	}
	cell.current.Store(next)
	if before == after {
		return
	}
	if cell.noncurrentSince == nil {
		cell.noncurrentSince = make(map[string]time.Time)
	}
	if before != "" {
		cell.noncurrentSince[before] = r.now()
	}
	delete(cell.noncurrentSince, after)
	for watch := range cell.watches {
		watch.armLocked()
	}
}

// WatchStalled observes only the frozen actual account. Its release function
// fences any already-running callback before the dispatcher classifies the
// result, so an abort winner's cause cannot arrive after completion.
func (r *Router) WatchStalled(ctx context.Context, sel *RequestSelection, gate StalledCommitGate, cancel context.CancelCauseFunc) func() {
	if sel.instanceRequest() {
		return func() {}
	}
	if sel == nil || gate == nil || cancel == nil {
		return func() {}
	}
	cell := sel.cell
	if cell == nil {
		return func() {}
	}
	watch := &stalledWatch{router: r, cell: cell, ctx: ctx, account: sel.Route.ProviderID, started: sel.StartedAt, gate: gate, cancel: cancel}
	cell.stallMu.Lock()
	if cell.watches == nil {
		cell.watches = make(map[*stalledWatch]struct{})
	}
	cell.watches[watch] = struct{}{}
	watch.armLocked()
	cell.stallMu.Unlock()
	contextReleased := make(chan struct{})
	stopContext := context.AfterFunc(ctx, func() {
		defer close(contextReleased)
		watch.release()
	})
	var once sync.Once
	return func() {
		once.Do(func() {
			stopped := stopContext()
			watch.release()
			if !stopped {
				<-contextReleased
			}
		})
	}
}

func (w *stalledWatch) release() {
	w.cell.stallMu.Lock()
	defer w.cell.stallMu.Unlock()
	w.closed = true
	if w.stopTimer != nil {
		w.stopTimer()
		w.stopTimer = nil
	}
	delete(w.cell.watches, w)
}

func (w *stalledWatch) deadlineLocked() (time.Time, bool) {
	if w.closed || w.ctx.Err() != nil || w.gate.State() != gateway.CommitNo {
		return time.Time{}, false
	}
	current := w.cell.current.Load()
	if current != nil && current.ProviderID == w.account {
		return time.Time{}, false
	}
	start := w.started
	if since := w.cell.noncurrentSince[w.account]; since.After(start) {
		start = since
	}
	return start.Add(stalledAfterSwitch), true
}

func (w *stalledWatch) armLocked() {
	if w.stopTimer != nil {
		w.stopTimer()
		w.stopTimer = nil
	}
	deadline, ok := w.deadlineLocked()
	if !ok {
		return
	}
	w.stopTimer = w.router.afterFunc(max(0, deadline.Sub(w.router.now())), w.expire)
}

func (w *stalledWatch) expire() {
	w.cell.stallMu.Lock()
	defer w.cell.stallMu.Unlock()
	deadline, ok := w.deadlineLocked()
	if !ok {
		return
	}
	// Recheck the authoritative clock and selection even for a stopped callback
	// that was already running when A became current again or left a second time.
	if w.router.now().Before(deadline) {
		w.armLocked()
		return
	}
	if w.ctx.Err() == nil && w.gate.TryAbort() {
		w.cancel(ErrStalledAfterSwitch)
	}
}
