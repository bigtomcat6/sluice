// Package capacity's rate accounting is a fixed-size time wheel per scope. Each
// configured scope records all four request/token × second/minute combinations,
// whether or not a rule currently selects one, so a rule published later still
// sees usage that already happened (plan self-rule 1).
//
// A use joins the segment containing its send instant and is counted from that
// segment's end through one full window. The extra partial segment is the plan's
// conservative margin: it can overcount by at most one segment (1%) and never
// undercounts. The wheel has exactly BucketsPerWindow segments. Because a bucket
// stays live one segment past a full turn, a reused slot can still hold a live
// previous generation; that one generation is moved to carry under its original
// expiry. The next reuse comes a full turn later, after carry has expired.
package capacity

import (
	"math"
	"math/bits"
	"sort"
	"time"
)

const (
	rateComboCount      = 4
	rateFirstTokenCombo = 2
	rateMinuteCombo     = 1
)

// maxRateDuration bounds a proportional extension far below time.Duration
// overflow; actual token and limit values come from validated configuration.
const maxRateDuration = time.Duration(math.MaxInt64 / 4)

type rateBucket struct {
	end    time.Time
	amount int64
}

// rateComboState is one of a scope's four counter combinations. The wheel has
// exactly BucketsPerWindow fixed segments plus the one displaced generation in
// carry. Pending is the non-expiring reservation from plan §4.1.
type rateComboState struct {
	limit    int64
	buckets  [BucketsPerWindow]rateBucket
	carry    rateBucket
	pending  int64
	oversize rateOversize
}

// Active estimates stay individually reversible until Finish. Only finished
// contributions may merge conservatively under their latest expiry, keeping each
// combination within the in-flight count plus one bound without retaining a
// revoked estimate's expiry or borrowing another combination's expiry.
type rateOversize struct {
	active   map[*rateReservation]rateEvent
	finished rateEvent
}

func (o *rateOversize) prune(now time.Time) {
	for reservation, event := range o.active {
		if !now.Before(event.expiresAt) {
			delete(o.active, reservation)
		}
	}
	if len(o.active) == 0 {
		o.active = nil
	}
	if !now.Before(o.finished.expiresAt) {
		o.finished = rateEvent{}
	}
}

func (o *rateOversize) events(now time.Time) []rateEvent {
	o.prune(now)
	var events []rateEvent
	for _, event := range o.active {
		events = append(events, event)
	}
	if o.finished.amount > 0 {
		events = append(events, o.finished)
	}
	return events
}

type rateReservationKind uint8

const (
	rateReservationNone rateReservationKind = iota
	rateReservationBucket
	rateReservationOversize
)

// rateReservation is a ticket's copy of the estimate it placed. The state
// pointer survives a later Publish that removes the scope key.
type rateReservation struct {
	state        *scopeState
	combo        int
	amount       int64
	kind         rateReservationKind
	bucketEnd    time.Time
	dispatchedAt time.Time
	expiresAt    time.Time
}

type rateEvent struct {
	amount    int64
	expiresAt time.Time
}

func rateComboIndex(unit Unit, per Window) (int, bool) {
	switch unit {
	case UnitRequests:
		switch per {
		case PerSecond:
			return 0, true
		case PerMinute:
			return 1, true
		}
	case UnitTokens:
		switch per {
		case PerSecond:
			return 2, true
		case PerMinute:
			return 3, true
		}
	}
	return 0, false
}

func rateComboAmount(combo int, tokens int64) int64 {
	if combo >= rateFirstTokenCombo {
		if tokens < 0 {
			return 0
		}
		return tokens
	}
	return 1
}

func rateComboTiming(combo int) (window, width time.Duration) {
	window = PerSecond.Duration()
	if combo%2 == rateMinuteCombo {
		window = PerMinute.Duration()
	}
	return window, window / time.Duration(BucketsPerWindow)
}

// bucketEnd is the exclusive end of the segment containing t. A use counts from
// there through one full window; an instant exactly on a boundary still belongs
// to the segment starting there, so it keeps the full conservative margin.
func bucketEnd(t time.Time, width time.Duration) time.Time {
	ns := t.UnixNano()
	slots := ns / int64(width)
	if ns < 0 && ns%int64(width) != 0 {
		slots--
	}
	return time.Unix(0, (slots+1)*int64(width)).UTC()
}

func bucketSlot(end time.Time, width time.Duration) int {
	slot := (end.UnixNano() / int64(width)) % int64(BucketsPerWindow)
	if slot < 0 {
		slot += int64(BucketsPerWindow)
	}
	return int(slot)
}

func bucketExpiry(end time.Time, combo int) time.Time {
	window, _ := rateComboTiming(combo)
	return end.Add(window)
}

func addNonNegative(a, b int64) int64 {
	if b <= 0 {
		return a
	}
	if a > math.MaxInt64-b {
		return math.MaxInt64
	}
	return a + b
}

func subNonNegative(a, b int64) int64 {
	if b <= 0 {
		return a
	}
	if b >= a {
		return 0
	}
	return a - b
}

// proportionalDuration is §4.4's extension, window × amount ÷ limit, rounded up
// to the next millisecond. bits.Mul64 keeps the product exact without a big
// integer dependency; the result is clamped far below Duration overflow.
func proportionalDuration(window time.Duration, amount, limit int64) time.Duration {
	if amount <= 0 || limit <= 0 || window <= 0 {
		return 0
	}
	high, low := bits.Mul64(uint64(window), uint64(amount))
	denominator := uint64(limit)
	if high >= denominator {
		return maxRateDuration
	}
	quotient, remainder := bits.Div64(high, low, denominator)
	if quotient >= uint64(maxRateDuration) {
		return maxRateDuration
	}
	if remainder > 0 {
		quotient++
	}
	millisecond := uint64(time.Millisecond)
	return time.Duration((quotient+millisecond-1)/millisecond) * time.Millisecond
}

func proportionalExpiry(sentAt time.Time, window time.Duration, amount, limit int64) time.Time {
	return sentAt.Add(proportionalDuration(window, amount, limit))
}

// setRates updates the limits of all four combinations. Existing usage and
// pending reservations stay attached to the same scope pointer (plan §4.6).
func (s *scopeState) setRates(rates []Rate) {
	for combo := range s.rates {
		s.rates[combo].limit = 0
	}
	for _, rule := range rates {
		if combo, ok := rateComboIndex(rule.Unit, rule.Per); ok {
			s.rates[combo].limit = rule.Limit
		}
	}
}

func bucketLive(bucket rateBucket, combo int, now time.Time) bool {
	return bucket.amount > 0 && !bucket.end.IsZero() && now.Before(bucketExpiry(bucket.end, combo))
}

func (u *rateComboState) pruneCarry(combo int, now time.Time) {
	if u.carry.amount > 0 && !bucketLive(u.carry, combo, now) {
		u.carry = rateBucket{}
	}
}

func (s *scopeState) liveBucketsLocked(combo int, now time.Time) []rateEvent {
	usage := &s.rates[combo]
	usage.pruneCarry(combo, now)
	events := make([]rateEvent, 0, BucketsPerWindow+1)
	for i := range usage.buckets {
		bucket := usage.buckets[i]
		if bucketLive(bucket, combo, now) {
			events = append(events, rateEvent{amount: bucket.amount, expiresAt: bucketExpiry(bucket.end, combo)})
		}
	}
	if bucketLive(usage.carry, combo, now) {
		events = append(events, rateEvent{amount: usage.carry.amount, expiresAt: bucketExpiry(usage.carry.end, combo)})
	}
	return events
}

// usedLocked is usage visible at now: live wheel segments, the carried previous
// generation, a live oversize amount, and the pending estimate. Admission and
// tests both use this value.
func (s *scopeState) usedLocked(combo int, now time.Time) int64 {
	var used int64
	for _, event := range s.liveBucketsLocked(combo, now) {
		used = addNonNegative(used, event.amount)
	}
	for _, event := range s.rates[combo].oversize.events(now) {
		used = addNonNegative(used, event.amount)
	}
	used = addNonNegative(used, s.rates[combo].pending)
	return used
}

func (s *scopeState) liveEventsLocked(combo int, now time.Time) []rateEvent {
	events := s.liveBucketsLocked(combo, now)
	events = append(events, s.rates[combo].oversize.events(now)...)
	if pending, ok := s.pendingEventLocked(combo, now); ok {
		events = append(events, pending)
	}
	return events
}

func (s *scopeState) pendingEventLocked(combo int, now time.Time) (rateEvent, bool) {
	usage := &s.rates[combo]
	if usage.pending <= 0 {
		return rateEvent{}, false
	}
	window, width := rateComboTiming(combo)
	// A pending reservation does not expire. For RetryAt it counts as a send at
	// this instant; an oversize pending amount then occupies proportionally.
	if usage.limit > 0 && usage.pending > usage.limit {
		return rateEvent{amount: usage.pending, expiresAt: proportionalExpiry(now, window, usage.pending, usage.limit)}, true
	}
	return rateEvent{amount: usage.pending, expiresAt: bucketExpiry(bucketEnd(now, width), combo)}, true
}

func (s *scopeState) emptyAtLocked(combo int, now time.Time) time.Time {
	events := s.liveEventsLocked(combo, now)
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

// fitAtLocked returns the first instant at which used is at most target,
// assuming nothing else is recorded. It walks events by expiry, subtracting a
// whole group at a time.
func (s *scopeState) fitAtLocked(combo int, target int64, now time.Time) time.Time {
	return fitEventsAt(s.liveEventsLocked(combo, now), target, now)
}

// rateWakeLocked returns the earliest instant after now at which expiring
// rate usage can fall enough for amount. A pending reservation never expires,
// but it stays counted at every instant, so it lowers the target the expiring
// records must reach instead of supplying an expiry. Pending only changes when
// its ticket dispatches or finishes, and both paths schedule a new wake.
func (s *scopeState) rateWakeLocked(combo int, amount, limit int64, now time.Time) (time.Time, bool) {
	events := s.liveBucketsLocked(combo, now)
	events = append(events, s.rates[combo].oversize.events(now)...)
	pending := s.rates[combo].pending
	var used int64
	for _, event := range events {
		used = addNonNegative(used, event.amount)
	}
	used = addNonNegative(used, pending)
	if amount > limit {
		// An oversize request needs an empty window, and a pending reservation
		// can only empty it by dispatching or finishing, not by expiring.
		if pending > 0 || used == 0 {
			return time.Time{}, false
		}
		latest := events[0].expiresAt
		for _, event := range events[1:] {
			if event.expiresAt.After(latest) {
				latest = event.expiresAt
			}
		}
		return latest, true
	}
	available := limit - amount
	if pending > available {
		return time.Time{}, false
	}
	target := available - pending
	if used <= available {
		return time.Time{}, false
	}
	return fitEventsAt(events, target, now), true
}

// fitEventsAt is fitAtLocked's event walk without a non-expiring pending
// reservation. Wait's wake timer needs the first instant at which the recorded
// segments and oversize events can release enough capacity on their own.
func fitEventsAt(events []rateEvent, target int64, now time.Time) time.Time {
	sort.Slice(events, func(i, j int) bool {
		if !events[i].expiresAt.Equal(events[j].expiresAt) {
			return events[i].expiresAt.Before(events[j].expiresAt)
		}
		return events[i].amount < events[j].amount
	})
	var used int64
	for _, event := range events {
		used = addNonNegative(used, event.amount)
	}
	if used <= target {
		return now
	}
	for i := 0; i < len(events) && used > target; {
		expiresAt := events[i].expiresAt
		for i < len(events) && events[i].expiresAt.Equal(expiresAt) {
			used = subNonNegative(used, events[i].amount)
			i++
		}
		if used <= target {
			return expiresAt
		}
	}
	if len(events) > 0 {
		return events[len(events)-1].expiresAt
	}
	return now
}

// checkLocked applies one rule: used + amount ≤ limit fits, except an oversize
// request, which only runs into an empty window.
func (s *scopeState) checkLocked(combo int, amount, limit int64, now time.Time) (bool, time.Time) {
	used := s.usedLocked(combo, now)
	if amount > limit {
		if used == 0 {
			return true, time.Time{}
		}
		return false, s.emptyAtLocked(combo, now)
	}
	if used <= limit-amount {
		return true, time.Time{}
	}
	return false, s.fitAtLocked(combo, limit-amount, now)
}

// rateAdmissionLocked trials every configured rule without changing state. It
// returns the latest retry instant among failing rules; the caller turns it into
// Full only after the concurrency trial also passed.
func (e *Engine) rateAdmissionLocked(scopes []*scopeState, w Want, now time.Time) (bool, time.Time) {
	tokens := w.Tokens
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
			fits, retry := state.checkLocked(combo, rateComboAmount(combo, tokens), limit, now)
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

// reserveRatesLocked places the estimate as pending for every combination. A
// zero token estimate still gets a reservation so settlement can add the actual
// value later against the original send instant.
func (t *Ticket) reserveRatesLocked(w Want) {
	tokens := w.Tokens
	if tokens < 0 {
		tokens = 0
	}
	t.rates = make([]rateReservation, 0, 2*rateComboCount)
	for _, state := range t.scopes {
		for combo := range state.rates {
			amount := rateComboAmount(combo, tokens)
			state.rates[combo].pending = addNonNegative(state.rates[combo].pending, amount)
			t.rates = append(t.rates, rateReservation{state: state, combo: combo, amount: amount})
		}
	}
}

func (t *Ticket) refundRatesLocked() {
	for _, reservation := range t.rates {
		usage := &reservation.state.rates[reservation.combo]
		usage.pending = subNonNegative(usage.pending, reservation.amount)
	}
}

// dispatchRatesLocked fixes the send instant. A token reservation that itself
// exceeds the rule becomes an active oversize record; everything else joins
// the bucket for the send instant. Request counts are never oversize.
func (t *Ticket) dispatchRatesLocked(now time.Time) {
	for i := range t.rates {
		reservation := &t.rates[i]
		usage := &reservation.state.rates[reservation.combo]
		usage.pending = subNonNegative(usage.pending, reservation.amount)
		reservation.dispatchedAt = now
		if reservation.amount <= 0 {
			reservation.kind = rateReservationNone
			continue
		}
		window, width := rateComboTiming(reservation.combo)
		if reservation.combo >= rateFirstTokenCombo && usage.limit > 0 && reservation.amount > usage.limit {
			expiresAt := proportionalExpiry(now, window, reservation.amount, usage.limit)
			usage.oversize.prune(now)
			if usage.oversize.active == nil {
				usage.oversize.active = make(map[*rateReservation]rateEvent)
			}
			usage.oversize.active[reservation] = rateEvent{amount: reservation.amount, expiresAt: expiresAt}
			reservation.kind = rateReservationOversize
			reservation.expiresAt = expiresAt
			continue
		}
		end := bucketEnd(now, width)
		usage.addBucket(reservation.combo, now, end, reservation.amount)
		reservation.kind = rateReservationBucket
		reservation.bucketEnd = end
		reservation.expiresAt = bucketExpiry(end, reservation.combo)
	}
}

// addBucket adds amount to end's segment. If the slot still serves a live
// previous generation, that generation moves to carry under its own expiry
// before the slot is reused. A settlement aimed at an older instant than the
// current generation is also carried; that can only overcount it.
func (u *rateComboState) addBucket(combo int, now, end time.Time, amount int64) {
	if amount <= 0 || !now.Before(bucketExpiry(end, combo)) {
		return
	}
	u.pruneCarry(combo, now)
	_, width := rateComboTiming(combo)
	slot := &u.buckets[bucketSlot(end, width)]
	switch {
	case slot.end.Equal(end):
		slot.amount = addNonNegative(slot.amount, amount)
	case !bucketLive(*slot, combo, now):
		slot.end = end
		slot.amount = amount
	case end.After(slot.end):
		u.carryBucket(combo, now, *slot)
		slot.end = end
		slot.amount = amount
	default:
		u.carryBucket(combo, now, rateBucket{end: end, amount: amount})
	}
}

func (u *rateComboState) carryBucket(combo int, now time.Time, bucket rateBucket) {
	if bucket.amount <= 0 || !now.Before(bucketExpiry(bucket.end, combo)) {
		return
	}
	u.pruneCarry(combo, now)
	if u.carry.end.Equal(bucket.end) {
		u.carry.amount = addNonNegative(u.carry.amount, bucket.amount)
		return
	}
	if u.carry.amount <= 0 {
		u.carry = bucket
		return
	}
	// Normally impossible because carry expires before the next slot reuse; if it
	// happens, merging under the later end can only overcount.
	u.carry.amount = addNonNegative(u.carry.amount, bucket.amount)
	if bucket.end.After(u.carry.end) {
		u.carry.end = bucket.end
	}
}

// removeBucket deducts the estimate only while its segment is still counted.
// Once it has slid out, the estimate is no longer part of used and there is
// nothing left to remove (plan §4.5 settlement step 1).
func (u *rateComboState) removeBucket(combo int, now, end time.Time, amount int64) {
	if amount <= 0 || !now.Before(bucketExpiry(end, combo)) {
		return
	}
	u.pruneCarry(combo, now)
	if u.carry.end.Equal(end) {
		u.carry.amount = subNonNegative(u.carry.amount, amount)
		if u.carry.amount == 0 {
			u.carry = rateBucket{}
		}
		return
	}
	_, width := rateComboTiming(combo)
	slot := &u.buckets[bucketSlot(end, width)]
	if slot.end.Equal(end) {
		slot.amount = subNonNegative(slot.amount, amount)
	}
}

// addFinished merges only final usage for this combination. No estimate that can
// still be revoked contributes to this aggregate's amount or expiry.
func (o *rateOversize) addFinished(now time.Time, amount int64, expiresAt time.Time) {
	o.prune(now)
	if amount <= 0 || !expiresAt.After(now) {
		return
	}
	o.finished.amount = addNonNegative(o.finished.amount, amount)
	if expiresAt.After(o.finished.expiresAt) {
		o.finished.expiresAt = expiresAt
	}
}

// settleRatesLocked replaces an estimate with the actual token count at the
// original send instant. It removes the estimate first, then decides whether the
// actual value becomes an oversize record (even if its segment already slid
// out) before it may add the value back to the send-time bucket.
func (t *Ticket) settleRatesLocked(tokens *int64, now time.Time) {
	var actual int64
	if tokens != nil && *tokens > 0 {
		actual = *tokens
	}
	for i := range t.rates {
		reservation := &t.rates[i]
		if reservation.combo < rateFirstTokenCombo {
			continue
		}
		usage := &reservation.state.rates[reservation.combo]
		if reservation.kind == rateReservationOversize {
			delete(usage.oversize.active, reservation)
			if len(usage.oversize.active) == 0 {
				usage.oversize.active = nil
			}
			if tokens == nil {
				usage.oversize.addFinished(now, reservation.amount, reservation.expiresAt)
			}
		}
		if tokens == nil {
			continue
		}
		if reservation.kind == rateReservationBucket {
			usage.removeBucket(reservation.combo, now, reservation.bucketEnd, reservation.amount)
		}
		if actual <= 0 {
			continue
		}
		window, width := rateComboTiming(reservation.combo)
		if usage.limit > 0 && actual > usage.limit {
			expiresAt := proportionalExpiry(reservation.dispatchedAt, window, actual, usage.limit)
			usage.oversize.addFinished(now, actual, expiresAt)
			continue
		}
		end := bucketEnd(reservation.dispatchedAt, width)
		usage.addBucket(reservation.combo, now, end, actual)
	}
}
