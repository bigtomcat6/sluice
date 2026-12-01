// Package capacity's engine state is deliberately one mutex: admission,
// finishing, holds and publication all need a consistent view of the same
// occupancy.
package capacity

import (
	"maps"
	"sort"
	"sync"
	"time"
)

// Clock gives the engine its time source. Waiting uses AfterFunc for its single
// shared wake timer; admission and expiry read Now.
type Clock struct {
	Now       func() time.Time
	AfterFunc func(time.Duration, func()) func()
}

// Holder is one "session + route" identity. A holder owns at most one cache
// hold, even while several requests from that session are running.
type Holder struct {
	Session, Route string
}

// Want is one candidate target. Model is the public model ID.
type Want struct {
	Provider, Model string
	Tokens          int64
	// Private attempt identity; never part of control projections or persistence.
	CredentialDigest string `json:"-"`
	Origin           string `json:"-"`
}

// Finish is the terminal report for a ticket. Tokens settles sent estimates when
// non-nil; Hold is the cache hold proposed by the caller.
type Finish struct {
	Tokens *int64
	Hold   *Hold
}

// Hold is a cache hold. A zero StrongUntil means the hold starts weak.
type Hold struct {
	StrongUntil, ExpiresAt time.Time
}

// Full reports a concurrency- or rate-full candidate. RetryAt is nil whenever
// concurrency is full; otherwise it is the latest failing rate's admission time.
// ShrinkExcess is the one captured provider-concurrency reduction excess that
// still applies to this request: actual dispatched work exceeds the published
// finite limit by this amount. It is consumed only by cache-affine dispatch and
// never changes admission or rate semantics.
type Full struct {
	RetryAt      *time.Time
	ShrinkExcess int
}

func (f *Full) Error() string { return "provider_capacity_full" }

// scopeState is the live state of one provider or provider/model target. A
// ticket keeps the state pointers it acquired, so a later Publish that removes
// those keys still lets the ticket release exactly the occupancy it took, and
// never a state recreated under the same key while that occupancy is live.
type scopeState struct {
	concurrency int
	// pending counts admitted requests that have not reached Dispatched, and
	// inflight counts dispatched ones. Admission uses their sum, so the split
	// never changes old concurrency semantics; only the observation separates
	// unsent reservations from real sends.
	pending   int
	inflight  int
	holdCount int
	rates     [rateComboCount]rateComboState
	// retired is set on a state that the last Publish stopped exposing. Its
	// limits are zeroed while it is unconfigured, but tickets may still
	// reference it; holds covering it are cancelled.
	retired bool
}

type holdRecord struct {
	holder    Holder
	provider  string
	model     string
	seq       uint64
	idleSince time.Time
	strong    time.Time
	expiresAt time.Time
	scopes    []*scopeState
}

// Engine is the shared in-memory concurrency, hold and rate state.
type Engine struct {
	mu     sync.Mutex
	clock  Clock
	scopes map[ScopeKey]*scopeState
	// ledger holds every live accounting state, including targets that are not
	// configured and so never appear in scopes. Configured keys always point at
	// the same state from both maps. A non-configured state survives only while
	// a ticket, hold or rate reservation references it.
	ledger   map[ScopeKey]*scopeState
	holds    map[Holder]*holdRecord
	seq      uint64
	upstream UpstreamConfig
	groups   map[string]*upstreamGroup
	// Waiting state is under the same mutex as occupancy so a grant, queue
	// change, and publication see one consistent view.
	waiters       []*waiter
	waitSeq       uint64
	waitTimerStop func()
	waitTimerGen  uint64
	// shrink captures a provider-concurrency reduction for cache-affine
	// requests. It is keyed by the live provider scope state and is captured
	// only from actual inflight work, never from pending grants, holds or model
	// scopes. A later publication never renews an existing entry; the entry is
	// dropped once actual work no longer exceeds the finite limit.
	shrink map[*scopeState]int
}

func New(clock Clock) *Engine {
	if clock.Now == nil {
		clock.Now = time.Now
	}
	if clock.AfterFunc == nil {
		clock.AfterFunc = func(d time.Duration, fn func()) func() {
			timer := time.AfterFunc(d, fn)
			return func() { timer.Stop() }
		}
	}
	return &Engine{
		clock:  clock,
		scopes: make(map[ScopeKey]*scopeState),
		ledger: make(map[ScopeKey]*scopeState),
		holds:  make(map[Holder]*holdRecord),
		groups: make(map[string]*upstreamGroup),
		shrink: make(map[*scopeState]int),
	}
}

// Publish replaces the configured scopes while reusing the state of every key
// that survives, so live occupancy stays attached to the same scope. Removed
// keys are retired: their limits stop applying but their live pending and
// inflight counts, holds and rate reservations remain attached to the same
// state, and holds that cover them are cancelled. A key published again while
// that state is still live starts from its existing occupancy; one with no live
// ticket or hold is collected and a later publication starts from zero.
func (e *Engine) Publish(cfg Config, upstream ...UpstreamConfig) {
	if e == nil {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	now := e.clock.Now()
	e.purgeExpiredHoldsLocked(now)
	e.upstream = UpstreamConfig{}
	if len(upstream) > 0 {
		e.upstream = UpstreamConfig{AccountExclusive: upstream[0].AccountExclusive, ProviderUpstreams: maps.Clone(upstream[0].ProviderUpstreams)}
	}
	if e.upstream.AccountExclusive {
		for _, group := range e.groups {
			if len(group.accounts) > 1 {
				group.draining = true
			}
		}
	}

	next := make(map[ScopeKey]*scopeState, len(cfg))
	for key, limits := range cfg {
		state := e.ledger[key]
		if state == nil {
			state = &scopeState{}
			e.ledger[key] = state
		}
		previous := state.concurrency
		state.concurrency = limits.Concurrency
		state.setRates(limits.Rates)
		state.retired = false
		if key.Model == "" {
			// The shrink snapshot is provider-only and is captured from real
			// dispatched work. A model, global or rate projection never enters
			// this map.
			e.captureShrinkLocked(state, previous, limits.Concurrency)
		}
		next[key] = state
	}
	for key, state := range e.scopes {
		if next[key] != state {
			state.retired = true
			// A removed key no longer limits admission even though live tickets
			// keep the state and its occupancy until they finish.
			state.concurrency = 0
			state.setRates(nil)
			delete(e.shrink, state)
		}
	}
	e.scopes = next
	// Apply the publication hold rules before granting with the new limits, so a
	// cancelled hold's slot can serve a waiter in the same publication.
	e.cancelUnsupportedHoldsLocked()
	e.grantLocked(now)
	e.republishWaitersLocked()
	// Republishing removes every remaining waiter, so this second complete
	// pass drops the wake timer the first one armed while they were queued.
	e.grantLocked(now)
	e.collectUnusedScopesLocked()
}

// captureShrinkLocked records the first provider-concurrency reduction that
// leaves more actual work than the new finite limit allows. An existing entry
// is never renewed or recomputed by an overlapping publication; it is dropped
// only once the live limit no longer needs it. Starting from unlimited (zero)
// counts as a reduction, while a model/global/rate scope never reaches here.
func (e *Engine) captureShrinkLocked(state *scopeState, previous, next int) {
	if _, exists := e.shrink[state]; exists {
		if next <= 0 || state.inflight <= next {
			delete(e.shrink, state)
		}
		return
	}
	if next <= 0 || state.inflight <= next {
		return
	}
	if previous > 0 && previous <= next {
		return
	}
	e.shrink[state] = state.inflight - next
}

// settleShrinkLocked drops snapshots whose episode is over. It runs on every
// grant pass so a request that already carries a captured excess keeps it while
// actual work still exceeds the limit, and no later request inherits a stale
// one after releases fall back to the limit.
func (e *Engine) settleShrinkLocked() {
	for state := range e.shrink {
		if state.retired || state.concurrency <= 0 || state.inflight <= state.concurrency {
			delete(e.shrink, state)
		}
	}
}

// shrinkExcessLocked returns the captured excess only for the provider scope.
// It never counts pending grants, holds or a model scope, and it never exposes
// an entry once actual work has fallen back to the published limit.
func (e *Engine) shrinkExcessLocked(w Want) int {
	if w.Provider == "" {
		return 0
	}
	state := e.ledger[ScopeKey{Provider: w.Provider}]
	if state == nil || state.retired || state.concurrency <= 0 || state.inflight <= state.concurrency {
		return 0
	}
	return e.shrink[state]
}

// cancelUnsupportedHoldsLocked applies the two publication rules: a hold
// covering a scope that was removed is cancelled, and so is a hold whose
// covered scopes no longer declare any concurrency limit. A surviving scope
// that merely changes its limit keeps the hold and the slot it took (4.6:
// in-flight counts, holds and usage records are preserved).
func (e *Engine) cancelUnsupportedHoldsLocked() {
	for holder, rec := range e.holds {
		removed, limited := false, false
		for _, state := range rec.scopes {
			if state.retired {
				removed = true
				break
			}
			if state.concurrency > 0 {
				limited = true
			}
		}
		if removed || !limited {
			e.removeHoldLocked(holder, rec)
		}
	}
}

func (e *Engine) purgeExpiredHoldsLocked(now time.Time) {
	for holder, rec := range e.holds {
		if !now.Before(rec.expiresAt) {
			e.removeHoldLocked(holder, rec)
		}
	}
}

func (e *Engine) removeHoldLocked(holder Holder, rec *holdRecord) {
	for _, state := range rec.scopes {
		state.holdCount--
	}
	delete(e.holds, holder)
}

// collectUnusedScopesLocked drops unconfigured accounting states that no live
// ticket or hold references. Configured scopes remain for Snapshot even when
// idle. Rate history does not keep a state alive: an unconfigured target has no
// limits, so a later publication starts its windows empty just as a removed
// configured scope did before this ledger existed.
func (e *Engine) collectUnusedScopesLocked() {
	for key, state := range e.ledger {
		if e.scopes[key] == state {
			continue
		}
		if state.pending > 0 || state.inflight > 0 || state.holdCount > 0 {
			continue
		}
		delete(e.shrink, state)
		delete(e.ledger, key)
	}
}

// targetKeys returns the accounting keys of one want, provider first. An empty
// provider has no real upstream target and therefore no capacity state.
func targetKeys(w Want) []ScopeKey {
	if w.Provider == "" {
		return nil
	}
	keys := make([]ScopeKey, 1, 2)
	keys[0] = ScopeKey{Provider: w.Provider}
	if w.Model != "" {
		keys = append(keys, ScopeKey{Provider: w.Provider, Model: w.Model})
	}
	return keys
}

// targetScopesLocked returns the existing accounting states of one want. A
// missing state has no limits yet; admission creates it only if the trial
// succeeds, so a rejected candidate leaves no empty state behind.
func (e *Engine) targetScopesLocked(w Want) []*scopeState {
	keys := targetKeys(w)
	scopes := make([]*scopeState, 0, len(keys))
	for _, key := range keys {
		if state := e.ledger[key]; state != nil {
			scopes = append(scopes, state)
		}
	}
	return scopes
}

// ticketScopesLocked resolves the accounting state of every real target,
// creating an unconfigured state on first use. The caller must already have
// passed the trial so a failed admission never grows the ledger.
func (e *Engine) ticketScopesLocked(w Want) []*scopeState {
	keys := targetKeys(w)
	scopes := make([]*scopeState, 0, len(keys))
	for _, key := range keys {
		state := e.ledger[key]
		if state == nil {
			state = &scopeState{}
			e.ledger[key] = state
		}
		scopes = append(scopes, state)
	}
	return scopes
}

// TryAcquire is a non-blocking admission. It first grants capacity that queued
// waiters can already use, so a new request can never take the slot that
// arrived while somebody was waiting for it. An optional shrink watch is
// checked under the same lock before taking an alternate's slot.
func (e *Engine) TryAcquire(h Holder, w Want, watch ...ShrinkWatch) (*Ticket, error) {
	if e == nil {
		return nil, nil
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	now := e.clock.Now()
	// Give queued requests any capacity they can already use before a new
	// request trials its own wants, so an arrival never takes a waiter's slot.
	gate := e.grantLocked(now)
	if len(watch) > 0 {
		if observed := e.observeShrinkLocked(watch[0], now); observed != nil {
			return nil, observed
		}
	}

	ticket, full := e.admitLocked(h, w, now, nil, gate)
	if full != nil {
		// The trial purged expired holds. Offer any capacity that freed before
		// failing the newcomer, so an expired hold cannot leave a waiter queued
		// while its slot is free.
		e.grantLocked(now)
		e.collectUnusedScopesLocked()
		return nil, full
	}
	// Admission may have consumed this holder's hold elsewhere or dropped it for
	// an unlimited target, which can free capacity for a queued request.
	e.grantLocked(now)
	e.collectUnusedScopesLocked()
	return ticket, nil
}

// admitLocked is the all-or-nothing admission used by both TryAcquire and wait
// grants. granting is the queued waiter when this admission is its grant, so
// the pending-handoff gate can let that waiter take the origin it was switched
// to; it is nil for a new request. gate reuses one pending-handoff snapshot
// within a stable grant pass; nil computes the current state on demand. It
// returns a nil Full on success; a nil ticket then means the want has no
// upstream target (or the engine is nil). Every real target, including an
// unlimited one, gets a ticket that accounts its pending and inflight
// occupancy. The caller holds the engine lock.
func (e *Engine) admitLocked(h Holder, w Want, now time.Time, granting *waiter, gate *switchGate) (*Ticket, *Full) {
	e.purgeExpiredHoldsLocked(now)
	if !e.accountAdmissionAllowedLocked(w, now, granting, gate) {
		return nil, &Full{}
	}

	keys := targetKeys(w)
	if len(keys) == 0 {
		if own := e.holds[h]; own != nil {
			e.removeHoldLocked(h, own)
		}
		return nil, nil
	}
	scopes := e.targetScopesLocked(w)

	own := e.holds[h]
	base := make(map[*scopeState]int, len(scopes))
	for _, state := range scopes {
		extra := 0
		if holdCovers(own, state) {
			extra = 1
		}
		base[state] = state.inflight + state.pending + state.holdCount - extra + 1
	}

	// Both trials are read-only; neither reclaims a hold nor takes a slot until
	// both the concurrency and rate checks pass. A rate-full admission therefore
	// leaves weak holds untouched. Any concurrency full wins the nil RetryAt.
	reclaimed, concurrencyOK := e.reclaimsForLocked(scopes, base, h, now)
	rateOK, retryAt := e.rateAdmissionLocked(scopes, w, now)
	if !concurrencyOK {
		return nil, &Full{ShrinkExcess: e.shrinkExcessLocked(w)}
	}
	if !rateOK {
		return nil, &Full{RetryAt: &retryAt}
	}

	// Only now does the trial take effect, in the same lock section.
	for _, rec := range reclaimed {
		e.removeHoldLocked(rec.holder, rec)
	}
	// A send to any other target, and reusing this holder's own hold for the
	// same one, both consume the old hold wholly.
	if own != nil {
		e.removeHoldLocked(h, own)
	}

	ticket := &Ticket{engine: e, holder: h, provider: w.Provider, model: w.Model}
	ticket.origin, ticket.digest = e.upstream.ProviderUpstreams[w.Provider], w.CredentialDigest
	ticket.group = e.registerAccountLocked(ticket.origin, accountIdentity{w.Provider, w.CredentialDigest})
	for _, state := range e.ticketScopesLocked(w) {
		ticket.scopes = append(ticket.scopes, state)
		state.pending++
	}
	ticket.reserveRatesLocked(w)
	return ticket, nil
}

// holdCovers reports whether rec occupies state.
func holdCovers(rec *holdRecord, state *scopeState) bool {
	if rec == nil {
		return false
	}
	for _, covered := range rec.scopes {
		if covered == state {
			return true
		}
	}
	return false
}

// reclaimsForLocked is the all-or-nothing trial. ok is false when even
// reclaiming every eligible weak hold cannot make all target scopes fit. The
// caller applies the returned holds only on ok; base already includes the
// request itself and excludes this holder's own hold for covered scopes.
func (e *Engine) reclaimsForLocked(scopes []*scopeState, base map[*scopeState]int, h Holder, now time.Time) ([]*holdRecord, bool) {
	fits := func(with []*holdRecord) bool {
		projected := make(map[*scopeState]int, len(scopes))
		for state, count := range base {
			projected[state] = count
		}
		for _, rec := range with {
			for _, state := range rec.scopes {
				projected[state]--
			}
		}
		for _, state := range scopes {
			if state.concurrency > 0 && projected[state] > state.concurrency {
				return false
			}
		}
		return true
	}
	if fits(nil) {
		return nil, true
	}

	candidates := make([]*holdRecord, 0, len(e.holds))
	for holder, rec := range e.holds {
		if holder == h || now.Before(rec.strong) {
			continue
		}
		candidates = append(candidates, rec)
	}
	sort.Slice(candidates, func(i, j int) bool {
		if !candidates[i].idleSince.Equal(candidates[j].idleSince) {
			return candidates[i].idleSince.Before(candidates[j].idleSince)
		}
		return candidates[i].seq < candidates[j].seq
	})

	var reclaimed []*holdRecord
	projected := make(map[*scopeState]int, len(scopes))
	reset := func() {
		for state, count := range base {
			projected[state] = count
		}
		for _, rec := range reclaimed {
			for _, state := range rec.scopes {
				projected[state]--
			}
		}
	}
	over := func(state *scopeState) bool {
		return state.concurrency > 0 && projected[state] > state.concurrency
	}
	for _, rec := range candidates {
		reset()
		fitsNow := true
		for _, state := range scopes {
			if over(state) {
				fitsNow = false
				break
			}
		}
		if fitsNow {
			break
		}
		// Only a hold of an unsatisfied target can free the needed capacity.
		helps := false
		for _, state := range rec.scopes {
			if over(state) {
				helps = true
				break
			}
		}
		if helps {
			reclaimed = append(reclaimed, rec)
		}
	}
	if !fits(reclaimed) {
		return nil, false
	}
	return reclaimed, true
}

func (e *Engine) DropHold(h Holder) {
	if e == nil {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	now := e.clock.Now()
	e.purgeExpiredHoldsLocked(now)
	if rec := e.holds[h]; rec != nil {
		e.removeHoldLocked(h, rec)
	}
	e.grantLocked(now)
	e.collectUnusedScopesLocked()
}

// Ticket records the scopes acquired for one dispatch. It keeps the state
// pointers so a ticket can release exactly the occupancy it acquired, even
// when Publish has since removed or replaced those scope keys. Every scope is
// counted as pending from admission until Dispatched moves it once to
// inflight; Finish releases whichever side is live.
type Ticket struct {
	engine         *Engine
	holder         Holder
	provider       string
	model          string
	origin, digest string
	group          *upstreamGroup
	scopes         []*scopeState
	rates          []rateReservation
	dispatched     bool
	finished       bool
}

func (t *Ticket) Dispatched() {
	if t == nil || t.engine == nil {
		return
	}
	e := t.engine
	e.mu.Lock()
	defer e.mu.Unlock()
	if t.finished {
		return
	}
	now := e.clock.Now()
	t.dispatchLocked(now)
}

func (t *Ticket) dispatchLocked(now time.Time) {
	e := t.engine
	if !t.dispatched {
		for _, state := range t.scopes {
			if state.pending > 0 {
				state.pending--
				state.inflight++
			}
		}
		t.dispatchRatesLocked(now)
	}
	t.dispatched = true
	// Dispatch turns this ticket's pending rate reservation into timed segments,
	// giving queued requests a newly computable refill instant. It never frees a
	// slot, but the wake timer may need to move to that instant. Complete the
	// pass before re-arming: a callback that already came due but has not
	// acquired the mutex must not be invalidated without granting.
	e.grantLocked(now)
	e.collectUnusedScopesLocked()
}

// Finish releases the ticket's occupancy exactly once. Only a dispatched ticket
// may leave a hold, and only when the caller proposed one that has not expired,
// at least one target scope still limits concurrency, and every such target
// scope has room after this release. A new hold replaces this holder's previous
// one, so a session never owns two. Any capacity this frees is offered to queued
// waiters in the same lock section.
func (t *Ticket) Finish(f Finish) {
	if t == nil || t.engine == nil {
		return
	}
	e := t.engine
	e.mu.Lock()
	defer e.mu.Unlock()
	now := e.clock.Now()
	t.finishLocked(f, now)
	e.grantLocked(now)
	e.collectUnusedScopesLocked()
}

// finishLocked performs Finish's state change. The caller holds the engine lock
// and remains responsible for granting freed capacity.
func (t *Ticket) finishLocked(f Finish, now time.Time) {
	e := t.engine
	if t.finished {
		return
	}
	t.finished = true
	e.releaseAccountLocked(t)
	defer e.collectUnusedScopesLocked()
	e.purgeExpiredHoldsLocked(now)
	if t.dispatched {
		for _, state := range t.scopes {
			if state.inflight > 0 {
				state.inflight--
			}
		}
		t.settleRatesLocked(f.Tokens, now)
	} else {
		for _, state := range t.scopes {
			if state.pending > 0 {
				state.pending--
			}
		}
		t.refundRatesLocked()
	}
	if !t.dispatched || f.Hold == nil {
		return
	}
	if !f.Hold.ExpiresAt.After(now) {
		return
	}

	limited := make([]*scopeState, 0, len(t.scopes))
	for _, state := range t.scopes {
		if !state.retired && state.concurrency > 0 {
			limited = append(limited, state)
		}
	}
	if len(limited) == 0 {
		return
	}

	own := e.holds[t.holder]
	for _, state := range limited {
		extra := 0
		if holdCovers(own, state) {
			extra = 1
		}
		if state.inflight+state.pending+state.holdCount-extra >= state.concurrency {
			return
		}
	}

	if own != nil {
		e.removeHoldLocked(t.holder, own)
	}
	rec := &holdRecord{
		holder:    t.holder,
		provider:  t.provider,
		model:     t.model,
		seq:       e.seq,
		idleSince: now,
		strong:    f.Hold.StrongUntil,
		expiresAt: f.Hold.ExpiresAt,
		scopes:    limited,
	}
	e.seq++
	for _, state := range limited {
		state.holdCount++
	}
	e.holds[t.holder] = rec
}
