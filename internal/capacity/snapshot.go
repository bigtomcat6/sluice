package capacity

import (
	"sort"
	"time"
)

// MaxSnapshotHolds bounds the hold rows in one observation. The full count is
// still reported separately, so a display can say how many rows were omitted.
const MaxSnapshotHolds = 256

// Snapshot is one read-only observation of the engine. Slices are always
// non-nil so an empty observation has the same shape as a populated one.
type Snapshot struct {
	Scopes     []ScopeSnapshot
	Holds      []HoldSnapshot
	HoldsTotal int
}

// ScopeSnapshot is one configured provider or model scope. Concurrency is the
// configured limit, zero when the scope declares only rate rules. Holds whose
// natural expiry has passed are not counted.
type ScopeSnapshot struct {
	Key         ScopeKey
	Concurrency int
	InFlight    int
	StrongHolds int
	WeakHolds   int
	Rates       []RateSnapshot
	Waiting     int
	RetryAt     *time.Time
}

// RateSnapshot is one declared speed rule and its current window usage.
// UsedUnknown is set while an unresolved token reservation makes the window
// total an estimate; a request reservation is exactly one request, so it stays
// known. Admission counts either reservation.
type RateSnapshot struct {
	Unit        Unit
	Per         Window
	Limit       int64
	Used        int64
	UsedUnknown bool
}

// HoldSnapshot is one live cache hold. Provider and Model are the target of the
// ticket that proposed the hold, even when only one of its scopes limits
// concurrency.
type HoldSnapshot struct {
	Holder    Holder
	Provider  string
	Model     string
	Strong    bool
	ExpiresAt time.Time
}

// Snapshot observes configured scopes and live holds without changing state.
// It never purges expired holds or rate segments, grants waiters, or arms a
// timer; expired records are merely excluded from the returned values. One
// clock reading is used for every row.
func (e *Engine) Snapshot(maxHolds int) Snapshot {
	snapshot := Snapshot{Scopes: []ScopeSnapshot{}, Holds: []HoldSnapshot{}}
	if e == nil {
		return snapshot
	}
	if maxHolds < 0 {
		maxHolds = 0
	}

	e.mu.Lock()
	defer e.mu.Unlock()
	now := e.clock.Now()

	strong := make(map[*scopeState]int)
	weak := make(map[*scopeState]int)
	for holder, rec := range e.holds {
		if !now.Before(rec.expiresAt) {
			continue
		}
		isStrong := now.Before(rec.strong)
		for _, state := range rec.scopes {
			if isStrong {
				strong[state]++
			} else {
				weak[state]++
			}
		}
		snapshot.Holds = append(snapshot.Holds, HoldSnapshot{
			Holder:    holder,
			Provider:  rec.provider,
			Model:     rec.model,
			Strong:    isStrong,
			ExpiresAt: rec.expiresAt,
		})
	}
	sort.Slice(snapshot.Holds, func(i, j int) bool {
		a, b := snapshot.Holds[i], snapshot.Holds[j]
		if a.Holder.Session != b.Holder.Session {
			return a.Holder.Session < b.Holder.Session
		}
		if a.Holder.Route != b.Holder.Route {
			return a.Holder.Route < b.Holder.Route
		}
		return a.Provider < b.Provider || a.Provider == b.Provider && a.Model < b.Model
	})
	snapshot.HoldsTotal = len(snapshot.Holds)
	if len(snapshot.Holds) > maxHolds {
		snapshot.Holds = snapshot.Holds[:maxHolds]
	}

	keys := make([]ScopeKey, 0, len(e.scopes))
	for key := range e.scopes {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].Provider != keys[j].Provider {
			return keys[i].Provider < keys[j].Provider
		}
		return keys[i].Model < keys[j].Model
	})
	for _, key := range keys {
		state := e.scopes[key]
		scope := ScopeSnapshot{
			Key:         key,
			Concurrency: state.concurrency,
			// Snapshot keeps its admitted-occupancy meaning: a request holds a
			// slot from admission, before it is actually dispatched.
			InFlight:    state.inflight + state.pending,
			StrongHolds: strong[state],
			WeakHolds:   weak[state],
			Rates:       snapshotRatesLocked(state, now),
			Waiting:     e.waitingForScopeLocked(key),
		}
		scope.RetryAt = snapshotRetryAtLocked(state, scope.StrongHolds, now)
		snapshot.Scopes = append(snapshot.Scopes, scope)
	}
	return snapshot
}

// snapshotRatesLocked lists only declared rules in the fixed request/token and
// second/minute order used by the engine's accounting.
func snapshotRatesLocked(state *scopeState, now time.Time) []RateSnapshot {
	rates := make([]RateSnapshot, 0, MaxRates)
	for combo := range state.rates {
		limit := state.rates[combo].limit
		if limit <= 0 {
			continue
		}
		unit, per := UnitRequests, PerSecond
		if combo >= rateFirstTokenCombo {
			unit = UnitTokens
		}
		if combo%2 == rateMinuteCombo {
			per = PerMinute
		}
		rates = append(rates, RateSnapshot{
			Unit:        unit,
			Per:         per,
			Limit:       limit,
			Used:        state.snapshotUsedLocked(combo, now),
			UsedUnknown: unit == UnitTokens && state.rates[combo].pending > 0,
		})
	}
	return rates
}

// waitingForScopeLocked counts queued waiters that name the given scope. A
// waiter's repeated wants count once per scope, and a provider scope counts
// every want for that provider regardless of its model.
func (e *Engine) waitingForScopeLocked(key ScopeKey) int {
	waiting := 0
	for _, waiter := range e.waiters {
		if waiter.state != waitQueued {
			continue
		}
		for _, want := range waiter.wants {
			if want.Provider != key.Provider {
				continue
			}
			if key.Model != "" && want.Model != key.Model {
				continue
			}
			waiting++
			break
		}
	}
	return waiting
}

// snapshotRetryAtLocked reports when natural expiry alone first restores at
// least one unit to every full rate rule. It returns nil when some capacity is
// already available, when in-flight work plus strong holds fill the scope, or
// when any declared rule has a pending reservation: that reservation has no
// expiry, so a display cannot state a natural-refill instant for it
// (api/README.md).
func snapshotRetryAtLocked(state *scopeState, strongHolds int, now time.Time) *time.Time {
	if state.concurrency > 0 && state.inflight+state.pending+strongHolds >= state.concurrency {
		return nil
	}
	var latest time.Time
	for combo := range state.rates {
		limit := state.rates[combo].limit
		if limit <= 0 {
			continue
		}
		if state.rates[combo].pending > 0 {
			return nil
		}
		used := state.snapshotUsedLocked(combo, now)
		if used < limit {
			continue
		}
		at := state.snapshotRefillAtLocked(combo, limit, now)
		if at.After(latest) {
			latest = at
		}
	}
	if latest.IsZero() {
		return nil
	}
	return &latest
}

// snapshotRefillAtLocked is the read-only expiry walk for one full rule whose
// declared scope has no pending reservation.
func (s *scopeState) snapshotRefillAtLocked(combo int, limit int64, now time.Time) time.Time {
	return fitEventsAt(s.snapshotEventsLocked(combo, now), limit-1, now)
}

// snapshotUsedLocked is usedLocked without the pruning side effects: carry and
// oversize generations that have already expired are ignored but left intact.
func (s *scopeState) snapshotUsedLocked(combo int, now time.Time) int64 {
	var used int64
	for _, event := range s.snapshotEventsLocked(combo, now) {
		used = addNonNegative(used, event.amount)
	}
	return addNonNegative(used, s.rates[combo].pending)
}

// snapshotEventsLocked returns live wheel, carry and oversize records without
// pruning their maps or buckets.
func (s *scopeState) snapshotEventsLocked(combo int, now time.Time) []rateEvent {
	usage := &s.rates[combo]
	events := make([]rateEvent, 0, BucketsPerWindow+1)
	add := func(bucket rateBucket) {
		if bucket.amount > 0 && !bucket.end.IsZero() && now.Before(bucketExpiry(bucket.end, combo)) {
			events = append(events, rateEvent{amount: bucket.amount, expiresAt: bucketExpiry(bucket.end, combo)})
		}
	}
	for i := range usage.buckets {
		add(usage.buckets[i])
	}
	add(usage.carry)
	for _, event := range usage.oversize.active {
		if event.amount > 0 && now.Before(event.expiresAt) {
			events = append(events, event)
		}
	}
	if usage.oversize.finished.amount > 0 && now.Before(usage.oversize.finished.expiresAt) {
		events = append(events, usage.oversize.finished)
	}
	return events
}
