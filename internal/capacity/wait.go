// Waiting queue state lives beside occupancy in engine.go. It turns a freed or
// refilled slot directly into a ticket for the request that has been waiting
// longest, or for one that treats the provider as its cache-hot target. Granting
// happens under the engine mutex at every state change that can free capacity,
// so a newcomer cannot observe a free slot an existing waiter should receive.
package capacity

import (
	"context"
	"errors"
	"time"
)

var (
	// ErrWaitExpired means the request's shared wait deadline ran out.
	ErrWaitExpired = errors.New("capacity wait expired")
	// ErrRepublished means a configuration publication could not grant this
	// request the capacity it was waiting for; the dispatcher must re-check the
	// frozen authorization against the new view.
	ErrRepublished = errors.New("capacity configuration republished")
)

// WaitSpec is one waiting request. Wants follows the frozen candidate order;
// Hot is the index of the session's cache-hot provider in Wants, or -1.
type WaitSpec struct {
	Holder Holder
	Wants  []Want
	Hot    int
	Shrink ShrinkWatch
}

// ShrinkWatch opts into a reprobe if this provider shrinks while the caller's
// frozen cache affinity is live. No caller code runs under the engine lock.
type ShrinkWatch struct {
	Provider string
	Until    time.Time
}

// ShrinkObserved carries the excess captured before issuing any wait grant.
type ShrinkObserved struct{ Excess int }

func (*ShrinkObserved) Error() string { return "provider concurrency shrink observed" }

// ObserveShrink serializes a non-blocking probe with publication. The caller
// uses it before reusing an alternate's previously acquired ticket.
func (e *Engine) ObserveShrink(watch ShrinkWatch) *ShrinkObserved {
	if e == nil || watch.Provider == "" {
		return nil
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.observeShrinkLocked(watch, e.clock.Now())
}

func (e *Engine) observeShrinkLocked(watch ShrinkWatch, now time.Time) *ShrinkObserved {
	if watch.Provider != "" && now.Before(watch.Until) {
		if excess := e.shrinkExcessLocked(Want{Provider: watch.Provider}); excess > 0 {
			return &ShrinkObserved{Excess: excess}
		}
	}
	return nil
}

// SelectWaitSpec is one queued tree request. Root is the caller's frozen
// capacity-selection tree; WaitSelect copies it before registering the waiter.
type SelectWaitSpec struct {
	Holder Holder
	Root   SelectNode
	Shrink ShrinkWatch
}

type waitState uint8

const (
	waitQueued waitState = iota
	waitGranted
)

type waitResult struct {
	index     int
	selection Selection
	ticket    *Ticket
	err       error
}

// waiter is a queued Wait or WaitSelect call. Its channel has one buffer slot;
// grant, timeout and publication all send while holding the engine mutex
// without blocking. root is the frozen tree for WaitSelect; legacy Wait keeps
// wants and hot and leaves root nil. For a tree waiter, wants is the exposed
// leaf set used only by snapshots; grant and wake use root so a hidden HTTP
// backup never becomes selectable.
type waiter struct {
	holder   Holder
	wants    []Want
	hot      int
	root     *SelectNode
	deadline time.Time
	ch       chan waitResult
	state    waitState
	shrink   ShrinkWatch
	// done is the request context's Done channel, captured before the engine
	// lock. A closed channel makes the waiter ineligible for a grant or a
	// handoff even while its own goroutine is waiting to take the lock and
	// remove it.
	done <-chan struct{}
	// order is the registration order. It preserves the rights of requests
	// that were already queued before a switch waiter.
	order uint64
	// switchFrom records exclusive origins this queued request is waiting to
	// take over, keyed by origin with the account identity it must replace. It
	// survives the group disappearing at total zero so a new arrival of the old
	// account cannot take the handoff gap.
	switchFrom map[string]accountIdentity
}

// canceled reports whether the context is already done. It is a non-blocking
// channel check, safe under the engine lock; it never runs cancellation code.
func (w *waiter) canceled() bool {
	if w == nil || w.done == nil {
		return false
	}
	select {
	case <-w.done:
		return true
	default:
		return false
	}
}

// Wait blocks until one of spec's wants can be admitted, its shared wait
// deadline passes, the context ends, a watched shrink is observed, or a
// publication cannot grant it. A successful admission is complete before the
// ticket is returned, including reclaiming weak holds.
func (e *Engine) Wait(ctx context.Context, spec WaitSpec, deadline time.Time) (int, *Ticket, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if len(spec.Wants) == 0 {
		return 0, nil, ErrWaitExpired
	}
	if e == nil {
		if err := ctx.Err(); err != nil {
			return 0, nil, err
		}
		if !deadline.After(time.Now()) {
			return 0, nil, ErrWaitExpired
		}
		return 0, nil, nil
	}

	wants := append([]Want(nil), spec.Wants...)
	hot := spec.Hot
	if hot < 0 || hot >= len(wants) {
		hot = -1
	}

	// Check the context before taking the engine lock: cancellation is
	// external code and must never run under the engine mutex. The Done channel
	// is captured here so eligibility checks only need a non-blocking receive.
	done := ctx.Done()
	if err := ctx.Err(); err != nil {
		return 0, nil, err
	}

	e.mu.Lock()
	now := e.clock.Now()
	e.purgeExpiredHoldsLocked(now)
	if !deadline.After(now) {
		e.mu.Unlock()
		return 0, nil, ErrWaitExpired
	}
	if observed := e.observeShrinkLocked(spec.Shrink, now); observed != nil {
		e.mu.Unlock()
		if err := ctx.Err(); err != nil {
			return 0, nil, err
		}
		return 0, nil, observed
	}

	// Registration is itself a grant point. Appending before granting keeps
	// arrival order for the ordinary pass; an immediately admissible request
	// gets its buffered result without blocking.
	e.waitSeq++
	w := &waiter{
		holder:   spec.Holder,
		wants:    wants,
		hot:      hot,
		deadline: deadline,
		ch:       make(chan waitResult, 1),
		shrink:   spec.Shrink,
		done:     done,
		order:    e.waitSeq,
	}
	e.waiters = append(e.waiters, w)
	e.grantLocked(now)
	e.mu.Unlock()

	result := e.awaitWaiter(ctx, w, deadline)
	return result.index, result.ticket, result.err
}

// WaitSelect blocks until the frozen tree can admit one leaf, the shared wait
// deadline passes, the context ends, or a publication cannot grant it. The
// tree is copied before registration, so later caller changes cannot alter
// what this request was frozen to. Every grant re-runs the same pure selector
// against the then-current ledger and admits only its final leaf; no capacity
// is taken per candidate. Legacy Wait and WaitSelect share one queue, priority
// pass and wake timer.
func (e *Engine) WaitSelect(ctx context.Context, spec SelectWaitSpec, deadline time.Time) (Selection, *Ticket, error) {
	if err := validateSelectTree(spec.Root); err != nil {
		return Selection{}, nil, err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if e == nil {
		if err := ctx.Err(); err != nil {
			return Selection{}, nil, err
		}
		if !deadline.After(time.Now()) {
			return Selection{}, nil, ErrWaitExpired
		}
		return Selection{}, nil, errSelectUnavailable
	}

	// Check the context before taking the engine lock: cancellation is
	// external code and must never run under the engine mutex. The Done channel
	// is captured here so eligibility checks only need a non-blocking receive.
	done := ctx.Done()
	if err := ctx.Err(); err != nil {
		return Selection{}, nil, err
	}
	root := cloneSelectTree(spec.Root)

	e.mu.Lock()
	now := e.clock.Now()
	e.purgeExpiredHoldsLocked(now)
	if !deadline.After(now) {
		e.mu.Unlock()
		return Selection{}, nil, ErrWaitExpired
	}

	e.waitSeq++
	w := &waiter{
		holder:   spec.Holder,
		wants:    selectWaitExposedWants(&root),
		hot:      -1,
		root:     &root,
		deadline: deadline,
		ch:       make(chan waitResult, 1),
		shrink:   spec.Shrink,
		done:     done,
		order:    e.waitSeq,
	}
	e.waiters = append(e.waiters, w)
	e.grantLocked(now)
	e.mu.Unlock()

	result := e.awaitWaiter(ctx, w, deadline)
	return result.selection, result.ticket, result.err
}

// awaitWaiter resolves one registered waiter. Cancellation or a deadline that
// lands after the grant still wins: nothing was dispatched, so the ticket is
// refunded and handed to the next waiter. The caller must have released the
// engine lock.
func (e *Engine) awaitWaiter(ctx context.Context, w *waiter, deadline time.Time) waitResult {
	for {
		select {
		case result := <-w.ch:
			// Cancellation or the deadline that lands after the grant still
			// wins: nothing was dispatched, so refund the ticket and hand it to
			// the next waiter.
			if err := ctx.Err(); err != nil {
				e.refundUnusedAdmission(result.ticket)
				return waitResult{err: err}
			}
			if result.err == nil {
				e.mu.Lock()
				if !e.clock.Now().Before(deadline) {
					e.mu.Unlock()
					e.refundUnusedAdmission(result.ticket)
					return waitResult{err: ErrWaitExpired}
				}
				e.mu.Unlock()
				// Check cancellation once more outside the lock: the grant may
				// have arrived while the context was ending, and cancellation
				// must win before the caller could dispatch.
				if err := ctx.Err(); err != nil {
					e.refundUnusedAdmission(result.ticket)
					return waitResult{err: err}
				}
			}
			return result
		case <-ctx.Done():
			err := ctx.Err()
			e.mu.Lock()
			now := e.clock.Now()
			// A Queued waiter leaves without changing capacity; a Granted one
			// refunds its ticket, which grants the next waiter inside the lock.
			e.abandonWaiterLocked(w, now)
			// Removing a waiter can leave capacity another queued request can
			// already use; grant it before re-arming the single timer.
			e.grantLocked(now)
			e.mu.Unlock()
			return waitResult{err: err}
		}
	}
}

// grantLocked is the single grant point. It clears expired state and keeps
// granting the head of the priority order: first a queued hot waiter's hot want,
// then the earliest queued waiter's first admissible entry, which is either a
// legacy want or the same pure selector's current tree leaf. Every admission is
// a complete in-lock ticket, so a new TryAcquire cannot take a slot after a
// waiter was passed over. Each grant starts the selection over because an
// admission can drop the admitted holder's hold on another scope, and that
// newly freed capacity must be offered to an earlier waiter before a later one
// takes it. Admission, expiry and wake selection share the caller's time
// snapshot so a refill cannot disappear between the last failed admission and
// timer selection. A following direct admission must use the final pass's gate:
// cancellation can open an origin while rearming the wake timer, after its
// queued requests have already been tried.
func (e *Engine) grantLocked(now time.Time) *switchGate {
	e.expireWaitersLocked(now)
	// Wake affected waiters before granting any ticket under the old rules.
	// In particular, a multi-target waiter cannot receive an alternate from
	// the publication that just made its cache target sticky.
	e.wakeShrinkLocked(now)
	e.settleShrinkLocked()
	e.purgeExpiredHoldsLocked(now)
	for {
		// A grant can change which account is active, so refresh the pending
		// handoff markers before the next priority pass.
		e.noteSwitchWaitersLocked()
		gate := e.newSwitchGateLocked(now)
		if !e.grantOneLocked(now, gate) {
			e.armWakeTimerLocked(now)
			return gate
		}
	}
}

func (e *Engine) wakeShrinkLocked(now time.Time) {
	if len(e.shrink) == 0 || len(e.waiters) == 0 {
		return
	}
	for _, w := range e.waitersSnapshotLocked() {
		if w.state != waitQueued {
			continue
		}
		if observed := e.observeShrinkLocked(w.shrink, now); observed != nil {
			e.dropWaiterLocked(w)
			w.ch <- waitResult{err: observed}
		}
	}
}

// grantOneLocked walks snapshots because granting and expiring remove entries
// from e.waiters; ranging over the live slice could visit a stale duplicate. It
// grants at most one waiter and reports whether it did. Legacy hot priority is
// unchanged; a tree waiter takes its ordinary FIFO turn and is evaluated with
// the same pure selector and one admission trial for its final leaf.
func (e *Engine) grantOneLocked(now time.Time, gate *switchGate) bool {
	for _, w := range e.waitersSnapshotLocked() {
		if w.state != waitQueued || w.root != nil || w.canceled() {
			continue
		}
		if w.hot < 0 || w.hot >= len(w.wants) {
			continue
		}
		if ticket, full := e.admitLocked(w.holder, w.wants[w.hot], now, w, gate); full == nil {
			e.completeGrantLocked(w, w.hot, ticket)
			return true
		}
	}
	for _, w := range e.waitersSnapshotLocked() {
		if w.state != waitQueued || w.canceled() {
			continue
		}
		if w.root != nil {
			outcome := e.selectLocked(w.holder, *w.root, now, w, gate)
			if outcome.full != nil {
				continue
			}
			w.state = waitGranted
			e.dropWaiterLocked(w)
			w.ch <- waitResult{selection: outcome.selection, ticket: outcome.ticket}
			return true
		}
		for index, want := range w.wants {
			if ticket, full := e.admitLocked(w.holder, want, now, w, gate); full == nil {
				e.completeGrantLocked(w, index, ticket)
				return true
			}
		}
	}
	return false
}

func (e *Engine) completeGrantLocked(w *waiter, index int, ticket *Ticket) {
	w.state = waitGranted
	e.dropWaiterLocked(w)
	w.ch <- waitResult{index: index, ticket: ticket}
}

// refundUnusedAdmission refunds a ticket that Wait obtained but cannot return
// to its caller. It takes the engine lock itself; nil (unlimited) admissions
// need nothing.
func (e *Engine) refundUnusedAdmission(ticket *Ticket) {
	if ticket == nil {
		return
	}
	e.mu.Lock()
	now := e.clock.Now()
	ticket.finishLocked(Finish{}, now)
	e.grantLocked(now)
	e.mu.Unlock()
}

// abandonWaiterLocked resolves a waiter's own cancellation. A queued waiter
// just leaves. A granted waiter takes back the buffered ticket and refunds it;
// the caller's grant pass then offers the slot to the next waiter.
func (e *Engine) abandonWaiterLocked(w *waiter, now time.Time) {
	switch w.state {
	case waitQueued:
		e.dropWaiterLocked(w)
	case waitGranted:
		// The grant removed the waiter from the queue before sending its buffered
		// result. A granted ticket is always present in the channel here.
		result := <-w.ch
		if result.ticket != nil {
			result.ticket.finishLocked(Finish{}, now)
		}
	}
}

// expireWaitersLocked wakes queued requests whose wait budget is over. Their
// deadline is engine state, so publication and every grant pass see it first.
func (e *Engine) expireWaitersLocked(now time.Time) {
	for _, w := range e.waitersSnapshotLocked() {
		if w.state == waitQueued && !now.Before(w.deadline) {
			e.dropWaiterLocked(w)
			w.ch <- waitResult{err: ErrWaitExpired}
		}
	}
}

// republishWaitersLocked is Publish's fallback after granting with the new
// limits: every request still queued must re-check its frozen authorization.
func (e *Engine) republishWaitersLocked() {
	for _, w := range e.waitersSnapshotLocked() {
		if w.state != waitQueued {
			continue
		}
		e.dropWaiterLocked(w)
		w.ch <- waitResult{err: ErrRepublished}
	}
}

func (e *Engine) waitersSnapshotLocked() []*waiter {
	return append([]*waiter(nil), e.waiters...)
}

func (e *Engine) dropWaiterLocked(w *waiter) {
	for i, candidate := range e.waiters {
		if candidate == w {
			e.waiters = append(e.waiters[:i], e.waiters[i+1:]...)
			return
		}
	}
}

// armWakeTimerLocked keeps at most one engine-wide timer while at least one
// request is queued. The wake time is the earliest observable event that can
// change a queued admission: the wait deadline, a strong hold turning weak, a
// hold expiring, or a rate window refilling. A tree waiter exposes every
// selectable leaf but only first/bound's current child; a hidden HTTP backup
// never schedules a wake that could promote it.
func (e *Engine) armWakeTimerLocked(now time.Time) {
	next := e.nextWakeLocked(now)
	if next.IsZero() {
		e.cancelWakeLocked()
		return
	}
	if e.waitTimerStop != nil {
		e.waitTimerStop()
		e.waitTimerStop = nil
	}
	e.waitTimerGen++
	gen := e.waitTimerGen
	// Time may have advanced during this pass. Keep the event selected at its
	// admission snapshot; if now due, deliver it immediately rather than skip it.
	delay := next.Sub(e.clock.Now())
	if delay < 0 {
		delay = 0
	}
	e.waitTimerStop = e.clock.AfterFunc(delay, func() {
		e.mu.Lock()
		defer e.mu.Unlock()
		if gen != e.waitTimerGen {
			return
		}
		e.waitTimerStop = nil
		e.grantLocked(e.clock.Now())
	})
}

func (e *Engine) cancelWakeLocked() {
	if e.waitTimerStop != nil {
		e.waitTimerStop()
		e.waitTimerStop = nil
	}
	e.waitTimerGen++
}

func (e *Engine) nextWakeLocked(now time.Time) time.Time {
	var earliest time.Time
	consider := func(at time.Time) {
		if at.IsZero() || !at.After(now) {
			return
		}
		if earliest.IsZero() || at.Before(earliest) {
			earliest = at
		}
	}
	for _, w := range e.waiters {
		if w.state != waitQueued || w.canceled() {
			continue
		}
		consider(w.deadline)
		wants := w.wants
		if w.root != nil {
			wants = selectWaitExposedWants(w.root)
		}
		for _, want := range wants {
			scopes := e.targetScopesLocked(want)
			if len(scopes) == 0 {
				continue
			}
			tokens := want.Tokens
			if tokens < 0 {
				tokens = 0
			}
			for _, state := range scopes {
				for combo := range state.rates {
					limit := state.rates[combo].limit
					if limit <= 0 {
						continue
					}
					amount := rateComboAmount(combo, tokens)
					if fits, _ := state.checkLocked(combo, amount, limit, now); fits {
						continue
					}
					// Only an expiring segment or oversize record can refill a
					// rate window. A pending reservation never expires; its own
					// dispatch or Finish grants waiters directly, so it must not
					// schedule a timer that would fire without progress.
					if at, ok := state.rateWakeLocked(combo, amount, limit, now); ok {
						consider(at)
					}
				}
			}
			for _, rec := range e.holds {
				if rec.holder == w.holder {
					continue
				}
				for _, covered := range rec.scopes {
					if covered.concurrency <= 0 {
						continue
					}
					blocking := false
					for _, state := range scopes {
						if state == covered {
							blocking = true
							break
						}
					}
					if !blocking {
						continue
					}
					if now.Before(rec.strong) {
						consider(rec.strong)
					}
					consider(rec.expiresAt)
				}
			}
		}
	}
	return earliest
}

// cloneSelectTree freezes a caller's tree for queue ownership. SelectNode
// carries a pointer and a slice, so copying only the root would let a later
// caller mutation change the queued selection.
func cloneSelectTree(node SelectNode) SelectNode {
	cloned := SelectNode{Key: node.Key, Kind: node.Kind}
	if node.Want != nil {
		want := *node.Want
		cloned.Want = &want
	}
	if node.Children != nil {
		cloned.Children = make([]SelectNode, len(node.Children))
		for i := range node.Children {
			cloned.Children[i] = cloneSelectTree(node.Children[i])
		}
	}
	return cloned
}

// selectWaitExposedWants returns the leaves whose capacity change can make the
// frozen tree grant. first and bound expose only their current entry: a hidden
// HTTP backup must not schedule a wake of its own merely because a rate window
// or hold would change. The same exposed set feeds the existing snapshot
// waiting count, so a bound or first waiter names only what it can select.
func selectWaitExposedWants(node *SelectNode) []Want {
	if node == nil {
		return nil
	}
	switch node.Kind {
	case selectKindLeaf:
		if node.Want == nil {
			return nil
		}
		return []Want{*node.Want}
	case selectKindFirst, selectKindBound:
		if len(node.Children) == 0 {
			return nil
		}
		return selectWaitExposedWants(&node.Children[0])
	case selectKindSequential, selectKindBalanced:
		var wants []Want
		for i := range node.Children {
			wants = append(wants, selectWaitExposedWants(&node.Children[i])...)
		}
		return wants
	}
	return nil
}
