package capacity

import (
	"sort"
	"time"
)

// ScopeLoad is the engine's observation of one provider or provider/model
// scope relative to the inspecting holder. Concurrency is nil when the scope
// declares no concurrency limit; a rate-only scope therefore has no ratio
// denominator rather than a zero one. Counter fields always come from the T04
// ledger; a missing scope has no live occupancy and is reported as zero rather
// than padded from configuration.
type ScopeLoad struct {
	Concurrency     *int64
	Inflight        int64
	Pending         int64
	Held            int64
	OwnReusable     int64
	ReclaimableWeak int64
	Effective       int64
}

// EntryLoad is one candidate target observed at the inspection instant.
// Known reports that a valid target was observed on a live engine. For such a
// want, a missing provider/model state is an authoritative zero: T04 keeps any
// state with a configured key, a live ticket, a hold or a rate reservation and
// counts unlimited and rate-only traffic too. A want without an upstream
// target and an unavailable engine remain unknown. Known does not prove the
// target exists in the current configuration; the caller's frozen policy and
// config guard own that check. Full uses the same concurrency-before-rate
// reason as admission.
type EntryLoad struct {
	Want     Want
	Known    bool
	Provider ScopeLoad
	Model    ScopeLoad
	Full     *Full
}

// Inspection is one read-only observation. AsOf is a single clock instant
// shared by every entry.
type Inspection struct {
	AsOf    time.Time
	Entries []EntryLoad
}

// Inspect observes the candidate targets without changing occupancy, holds,
// rates or the waiting queue. It takes one clock reading and the engine mutex
// once, then computes what an admission at that instant would see. Expired
// holds and rate records are treated as unavailable but are not purged, and a
// weak hold is deducted only when a real admission would reclaim it.
func (e *Engine) Inspect(h Holder, wants []Want) Inspection {
	if e == nil {
		inspection := Inspection{Entries: make([]EntryLoad, len(wants))}
		for i, want := range wants {
			inspection.Entries[i] = EntryLoad{Want: want}
		}
		return inspection
	}

	e.mu.Lock()
	defer e.mu.Unlock()
	now := e.clock.Now()
	live := e.inspectHoldsLocked(h, now)
	gate := e.newSwitchGateLocked(now)
	inspection := Inspection{AsOf: now, Entries: make([]EntryLoad, 0, len(wants))}
	for _, want := range wants {
		inspection.Entries = append(inspection.Entries, e.inspectEntryLocked(h, want, now, &live, nil, gate))
	}
	return inspection
}

// inspectionHolds is the read-only view of live holds for one holder. Weak
// holds are already in reclaim order, matching the admission trial, but are
// only considered for a target that actually needs their capacity.
type inspectionHolds struct {
	held map[*scopeState]int64
	own  *holdRecord
	weak []*holdRecord
}

// inspectHoldsLocked builds the live hold view without purging expired ones.
// The caller holds the engine lock.
func (e *Engine) inspectHoldsLocked(h Holder, now time.Time) inspectionHolds {
	live := inspectionHolds{
		held: make(map[*scopeState]int64, len(e.holds)),
		own:  e.holds[h],
		weak: make([]*holdRecord, 0, len(e.holds)),
	}
	if live.own != nil && !now.Before(live.own.expiresAt) {
		live.own = nil
	}
	for holder, rec := range e.holds {
		if !now.Before(rec.expiresAt) {
			continue
		}
		for _, state := range rec.scopes {
			live.held[state]++
		}
		if holder != h && !now.Before(rec.strong) {
			live.weak = append(live.weak, rec)
		}
	}
	sort.Slice(live.weak, func(i, j int) bool {
		if !live.weak[i].idleSince.Equal(live.weak[j].idleSince) {
			return live.weak[i].idleSince.Before(live.weak[j].idleSince)
		}
		return live.weak[i].seq < live.weak[j].seq
	})
	return live
}

// inspectEntryLocked observes one want. The caller holds the engine lock.
func (e *Engine) inspectEntryLocked(h Holder, want Want, now time.Time, live *inspectionHolds, granting *waiter, gate *switchGate) EntryLoad {
	entry := EntryLoad{Want: want}
	keys := targetKeys(want)
	if len(keys) == 0 {
		return entry
	}

	providerKey := keys[0]
	providerState := e.ledger[providerKey]
	var modelState *scopeState
	if want.Model != "" {
		modelState = e.ledger[keys[1]]
	}
	// A live engine observes every accounted target. T04 keeps a ledger state
	// while its key is configured or a ticket, hold or rate reservation still
	// references it, so a missing state is zero occupancy rather than an unknown
	// observation. This does not assert the target exists in configuration; the
	// caller's frozen policy validates that separately.
	entry.Known = true

	scopes := make([]*scopeState, 0, len(keys))
	if providerState != nil {
		scopes = append(scopes, providerState)
	}
	if modelState != nil {
		scopes = append(scopes, modelState)
	}
	trial := e.inspectTrialLocked(scopes, want, now, live)

	switch {
	case !e.accountAdmissionAllowedLocked(want, now, granting, gate):
		entry.Full = &Full{}
		entry.Provider = inspectScopeLoadLocked(providerState, live, nil)
		entry.Model = inspectScopeLoadLocked(modelState, live, nil)
		return entry
	case !trial.concurrencyOK:
		entry.Full = &Full{ShrinkExcess: e.shrinkExcessLocked(want)}
		entry.Provider = inspectScopeLoadLocked(providerState, live, nil)
		entry.Model = inspectScopeLoadLocked(modelState, live, nil)
		return entry
	case !trial.rateOK:
		retry := trial.retryAt
		entry.Full = &Full{RetryAt: &retry}
		entry.Provider = inspectScopeLoadLocked(providerState, live, nil)
		entry.Model = inspectScopeLoadLocked(modelState, live, nil)
		return entry
	}

	// Only a grantable admission applies the trial's reclaims. Reporting them
	// on a full entry would claim a state change that cannot happen now.
	reclaimed := make(map[*scopeState]int64, len(trial.reclaimed))
	for _, rec := range trial.reclaimed {
		for _, state := range rec.scopes {
			reclaimed[state]++
		}
	}
	entry.Provider = inspectScopeLoadLocked(providerState, live, reclaimed)
	entry.Model = inspectScopeLoadLocked(modelState, live, reclaimed)
	return entry
}

// inspectScopeLoadLocked builds the holder-relative load of one existing
// scope. A missing scope is left zero; its target cannot have live occupancy
// without a ledger state.
func inspectScopeLoadLocked(state *scopeState, live *inspectionHolds, reclaimed map[*scopeState]int64) ScopeLoad {
	var load ScopeLoad
	if state == nil {
		return load
	}
	if state.concurrency > 0 {
		concurrency := int64(state.concurrency)
		load.Concurrency = &concurrency
	}
	load.Inflight = int64(state.inflight)
	load.Pending = int64(state.pending)
	load.Held = live.held[state]
	if live.own != nil && holdCovers(live.own, state) {
		load.OwnReusable = 1
	}
	load.ReclaimableWeak = reclaimed[state]
	load.Effective = load.Inflight + load.Pending + load.Held - load.OwnReusable - load.ReclaimableWeak
	return load
}

// inspectAdmission is the read-only result of the same two trials admission
// runs. retryAt is only meaningful when rateOK is false.
type inspectAdmission struct {
	reclaimed     []*holdRecord
	concurrencyOK bool
	rateOK        bool
	retryAt       time.Time
}

// inspectTrialLocked mirrors admitLocked's all-or-nothing trial without
// applying it: base includes the probe request and excludes the holder's own
// covered hold, and weak holds are selected in admission order.
func (e *Engine) inspectTrialLocked(scopes []*scopeState, want Want, now time.Time, live *inspectionHolds) inspectAdmission {
	base := make(map[*scopeState]int64, len(scopes))
	for _, state := range scopes {
		extra := int64(0)
		if live.own != nil && holdCovers(live.own, state) {
			extra = 1
		}
		base[state] = int64(state.inflight) + int64(state.pending) + live.held[state] - extra + 1
	}

	reclaimed, concurrencyOK := inspectReclaimsLocked(scopes, base, live.weak)
	rateOK, retryAt := inspectRateAdmissionLocked(scopes, want, now)
	return inspectAdmission{
		reclaimed:     reclaimed,
		concurrencyOK: concurrencyOK,
		rateOK:        rateOK,
		retryAt:       retryAt,
	}
}

// inspectReclaimsLocked is the read-only form of reclaimsForLocked. It
// returns no reclaims when the probe already fits or cannot fit even after
// every eligible weak hold, so Inspect never promises a reclaim that a real
// admission would refuse.
func inspectReclaimsLocked(scopes []*scopeState, base map[*scopeState]int64, weak []*holdRecord) ([]*holdRecord, bool) {
	fits := func(with []*holdRecord) bool {
		projected := make(map[*scopeState]int64, len(scopes))
		for state, count := range base {
			projected[state] = count
		}
		for _, rec := range with {
			for _, state := range rec.scopes {
				projected[state]--
			}
		}
		for _, state := range scopes {
			if state.concurrency > 0 && projected[state] > int64(state.concurrency) {
				return false
			}
		}
		return true
	}
	if fits(nil) {
		return nil, true
	}

	var reclaimed []*holdRecord
	projected := make(map[*scopeState]int64, len(scopes))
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
		return state.concurrency > 0 && projected[state] > int64(state.concurrency)
	}
	for _, rec := range weak {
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
		// Only a hold covering an unsatisfied target can free what is needed.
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

// inspectRateAdmissionLocked mirrors rateAdmissionLocked without pruning rate
// carry, oversize records or buckets. Expired records are excluded logically
// by the snapshot helpers.
func inspectRateAdmissionLocked(scopes []*scopeState, want Want, now time.Time) (bool, time.Time) {
	tokens := want.Tokens
	if tokens < 0 {
		tokens = 0
	}
	ok := true
	var latest time.Time
	for _, state := range scopes {
		for combo := range state.rates {
			limit := state.rates[combo].limit
			if limit <= 0 {
				continue
			}
			fits, retry := state.inspectRateCheckLocked(combo, rateComboAmount(combo, tokens), limit, now)
			if fits {
				continue
			}
			ok = false
			if retry.After(latest) {
				latest = retry
			}
		}
	}
	return ok, latest
}

// inspectRateCheckLocked is checkLocked without state changes.
func (s *scopeState) inspectRateCheckLocked(combo int, amount, limit int64, now time.Time) (bool, time.Time) {
	used := s.snapshotUsedLocked(combo, now)
	if amount > limit {
		if used == 0 {
			return true, time.Time{}
		}
		return false, s.inspectRateEmptyAtLocked(combo, now)
	}
	if used <= limit-amount {
		return true, time.Time{}
	}
	return false, s.inspectRateFitAtLocked(combo, limit-amount, now)
}

// inspectRateFitAtLocked is fitAtLocked without pruning the wheel or oversize
// records. A pending reservation is non-expiring, so it remains an event at
// every instant just as pendingEventLocked reports it.
func (s *scopeState) inspectRateFitAtLocked(combo int, target int64, now time.Time) time.Time {
	return fitEventsAt(s.inspectRateEventsLocked(combo, now), target, now)
}

// inspectRateEmptyAtLocked is emptyAtLocked without state changes.
func (s *scopeState) inspectRateEmptyAtLocked(combo int, now time.Time) time.Time {
	events := s.inspectRateEventsLocked(combo, now)
	var latest time.Time
	for _, event := range events {
		if event.expiresAt.After(latest) {
			latest = event.expiresAt
		}
	}
	if latest.Before(now) {
		return now
	}
	return latest
}

// inspectRateEventsLocked returns live wheel, carry and oversize records plus
// the pending reservation, all without pruning their storage.
func (s *scopeState) inspectRateEventsLocked(combo int, now time.Time) []rateEvent {
	events := s.snapshotEventsLocked(combo, now)
	if pending, ok := s.pendingEventLocked(combo, now); ok {
		events = append(events, pending)
	}
	return events
}
