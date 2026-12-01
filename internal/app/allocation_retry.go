package app

import (
	"context"
	"errors"
	"math"
	"math/big"
	"net/http"
	"strconv"
	"strings"
	"time"

	"sluice/internal/capacity"
	"sluice/internal/configured"
	"sluice/internal/health"
	"sluice/internal/session"
)

const (
	// retry429BudgetCap is the fixed per-request total for real 429 waits.
	// Capacity waits are accounted separately and never consume this budget.
	retry429BudgetCap = 60 * time.Second
	// retry429HintBytes bounds one header value as received. Each hint class
	// accepts only a single value inside this bound.
	retry429HintBytes = 128
)

// retry429Hint returns the later of two independently reliable upstream 429
// wait hints. A duplicate, oversized, or malformed value only drops its own
// class. The response body and health cooldowns are never used to invent a
// hint; callers combine the result with their health and capacity gates.
func retry429Hint(headers http.Header, received time.Time) (time.Duration, bool) {
	delay, reliable := retryAfter429Hint(headers, received)
	if reset, ok := resetTokens429Hint(headers); ok && (!reliable || reset > delay) {
		delay, reliable = reset, true
	}
	return delay, reliable
}

func retry429SingleHint(headers http.Header, name string) (string, bool) {
	values := headers.Values(name)
	if len(values) != 1 {
		return "", false
	}
	raw := values[0]
	if raw == "" || len(raw) > retry429HintBytes {
		return "", false
	}
	return raw, true
}

// retryAfter429Hint accepts exactly one non-negative integer seconds value or
// one HTTP-date. Seconds beyond the duration range and dates whose difference
// from the received instant is not representable are unreliable rather than
// being clamped. A valid date that has already passed (or equals the receive
// instant) is reliable with no wait; it never borrows the health cooldown.
func retryAfter429Hint(headers http.Header, received time.Time) (time.Duration, bool) {
	raw, ok := retry429SingleHint(headers, "Retry-After")
	if !ok {
		return 0, false
	}
	if seconds, err := strconv.ParseUint(raw, 10, 64); err == nil {
		if seconds > uint64(math.MaxInt64/int64(time.Second)) {
			return 0, false
		}
		return time.Duration(seconds) * time.Second, true
	}
	stamp, err := http.ParseTime(raw)
	if err != nil {
		return 0, false
	}
	maxDelay := time.Duration(math.MaxInt64)
	if stamp.After(received.Add(maxDelay)) || stamp.Before(received.Add(-maxDelay)) {
		return 0, false
	}
	delay := stamp.Sub(received)
	if delay < 0 {
		return 0, true
	}
	return delay, true
}

// resetTokens429Hint accepts one segment of digits with at most one decimal
// point followed by ms, s, or m. Signs, exponents, bare numbers, epochs,
// composite segments and other units are not recognized.
func resetTokens429Hint(headers http.Header) (time.Duration, bool) {
	raw, ok := retry429SingleHint(headers, "x-ratelimit-reset-tokens")
	if !ok {
		return 0, false
	}
	var unit time.Duration
	var number string
	switch {
	case strings.HasSuffix(raw, "ms"):
		unit, number = time.Millisecond, raw[:len(raw)-2]
	case strings.HasSuffix(raw, "s"):
		unit, number = time.Second, raw[:len(raw)-1]
	case strings.HasSuffix(raw, "m"):
		unit, number = time.Minute, raw[:len(raw)-1]
	default:
		return 0, false
	}
	whole, fraction, ok := retry429Decimal(number)
	if !ok {
		return 0, false
	}
	mantissa, ok := new(big.Int).SetString(whole+fraction, 10)
	if !ok {
		return 0, false
	}
	nanos := new(big.Int).Mul(mantissa, big.NewInt(int64(unit)))
	if fraction != "" {
		scale := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(len(fraction))), nil)
		quotient, remainder := new(big.Int), new(big.Int)
		quotient.QuoRem(nanos, scale, remainder)
		if remainder.Sign() != 0 {
			// A fractional nanosecond is not representable. Round up so a
			// sub-precision hint never wakes before its deadline.
			quotient.Add(quotient, big.NewInt(1))
		}
		nanos = quotient
	}
	if !nanos.IsInt64() {
		return 0, false
	}
	return time.Duration(nanos.Int64()), true
}

func retry429Decimal(raw string) (string, string, bool) {
	dot := strings.IndexByte(raw, '.')
	if dot != strings.LastIndexByte(raw, '.') {
		return "", "", false
	}
	whole, fraction := raw, ""
	if dot >= 0 {
		whole, fraction = raw[:dot], raw[dot+1:]
		if fraction == "" {
			return "", "", false
		}
	}
	if whole == "" {
		return "", "", false
	}
	for _, part := range []string{whole, fraction} {
		for i := 0; i < len(part); i++ {
			if part[i] < '0' || part[i] > '9' {
				return "", "", false
			}
		}
	}
	return whole, fraction, true
}

// retry429Budget tracks the fixed 60-second cap shared by every real HTTP 429
// wait of one logical request. It is monotonic by construction: only positive
// caller-measured elapsed time can consume it, and neither a negative charge
// nor an overflowing one can restore or wrap the remaining allowance.
type retry429Budget struct {
	used time.Duration
}

func (b *retry429Budget) remaining() time.Duration {
	switch {
	case b.used <= 0:
		return retry429BudgetCap
	case b.used >= retry429BudgetCap:
		return 0
	default:
		return retry429BudgetCap - b.used
	}
}

func (b *retry429Budget) charge(elapsed time.Duration) {
	if elapsed <= 0 {
		return
	}
	if b.used < 0 {
		b.used = 0
	}
	remaining := retry429BudgetCap - b.used
	if remaining <= 0 || elapsed >= remaining {
		b.used = retry429BudgetCap
		return
	}
	b.used += elapsed
}

// errAllocation429Budget reports that a required real wait would exceed the
// shared 429 allowance. It is a local decision, never an upstream failure.
var errAllocation429Budget = errors.New("allocation 429 wait budget is exhausted")

// allocation429WaitInterval is the one monotonic blocking interval shared by
// the fact closure and the 429 budget. A zero started instant means no timer
// wait began (budget rejection or an already-cancelled context).
type allocation429WaitInterval struct {
	started time.Time
	elapsed time.Duration
}

// waitAllocation429 blocks for the real delay outside every decision/session
// lock. Client cancellation and Core drain wake it through the same bounded
// context used by capacity waits. Only measured elapsed time is charged so a
// wall-clock change cannot restore or extend the shared budget. The C4 call
// shape stays outcome-only; the fact owner uses waitAllocation429Measured to
// close the identical interval.
func (d *Dispatcher) waitAllocation429(ctx context.Context, sel *session.RequestSelection, delay time.Duration, budget *retry429Budget) error {
	_, err := d.waitAllocation429Measured(ctx, sel, delay, budget, nil)
	return err
}

// waitAllocation429Measured is waitAllocation429 with the one measured interval
// shared by the budget charge and this request's fact closure. A non-nil guard
// turns the same timer into a publication-aware wait: a pending publication is
// not treated as ready, a ready publication rechecks the frozen authority, and
// a valid cosmetic publication keeps the original single timer and budget.
func (d *Dispatcher) waitAllocation429Measured(ctx context.Context, sel *session.RequestSelection, delay time.Duration, budget *retry429Budget, guard func() error) (allocation429WaitInterval, error) {
	if delay < 0 {
		delay = 0
	}
	if budget == nil || delay > budget.remaining() {
		return allocation429WaitInterval{}, errAllocation429Budget
	}
	waitCtx, cancel := withDrain(ctx, d.drainWake)
	defer cancel()
	if waitCtx.Err() != nil {
		return allocation429WaitInterval{}, context.Cause(waitCtx)
	}
	var publication <-chan struct{}
	if guard != nil && d.router != nil {
		// Subscribe before the first phase read. A publication that completed
		// before this wait began is visible immediately; one that lands after
		// the read closes this channel and wakes the select. Without this
		// check a ready invalid target would sleep for the full hint/timer.
		publication = d.router.AllocationPublicationChanged()
		if _, guardErr := d.allocationPublicationDisposition(waitCtx, d.now().Add(delay), guard); guardErr != nil {
			return allocation429WaitInterval{}, guardErr
		}
	}
	started := time.Now()
	deadline := d.now().Add(delay)
	timer := time.NewTimer(delay)
	defer timer.Stop()
	var err error
	for {
		select {
		case <-waitCtx.Done():
			err = context.Cause(waitCtx)
		case <-timer.C:
			// The timer and a publication may land together. A ready invalid
			// publication still wins over preparing a resend from this wait.
			if guard != nil && waitCtx.Err() == nil {
				if pending, guardErr := d.allocationPublicationDisposition(waitCtx, deadline, guard); guardErr != nil {
					err = guardErr
				} else if pending {
					err = allocationConfigChangedError()
				}
			}
		case <-publication:
			// A publication wake does not consume the 429 interval or budget.
			// Pending keeps the same timer; ready rechecks the frozen owner.
			publication = d.router.AllocationPublicationChanged()
			if waitCtx.Err() != nil {
				err = context.Cause(waitCtx)
				break
			}
			if _, guardErr := d.allocationPublicationDisposition(waitCtx, deadline, guard); guardErr != nil {
				err = guardErr
				break
			}
			continue
		}
		break
	}
	if waitCtx.Err() != nil {
		// Cancellation or drain that lands together with the timer still wins:
		// no resend may be prepared from a wait that is ending locally.
		err = context.Cause(waitCtx)
	}
	elapsed := time.Since(started)
	budget.charge(elapsed)
	return allocation429WaitInterval{started: started, elapsed: elapsed}, err
}

// runAllocation429Wait owns the C4a wait interval around waitAllocation429.
// The open state is flushed before sleeping so history can observe waiting_429;
// the final flush publishes the same measured interval charged to the budget,
// excluding the pre-wait flush itself. If the timer never starts, the interval
// closes with a real zero at its opening instant instead of counting flush I/O
// as waiting. EndWaitInterval restores the prior bound state on every exit.
// Capacity admission is accounted separately by its own wait kind.
func (d *Dispatcher) runAllocation429Wait(ctx context.Context, sel *session.RequestSelection, attempt int64, delay time.Duration, budget *retry429Budget) (err error) {
	if sel == nil || sel.AllocationFacts() == nil {
		return errors.New("allocation facts are unavailable")
	}
	facts := sel.AllocationFacts()
	opened := time.Now()
	if err := facts.BeginWait("upstream_429", attempt, opened); err != nil {
		return err
	}
	if e := d.router.FlushAllocationFacts(context.WithoutCancel(ctx), facts); e != nil {
		d.queue.MarkTelemetryDegraded()
	}
	waitStart, waitEnd := opened, opened
	defer func() {
		if e := facts.EndWaitInterval("upstream_429", attempt, waitStart, waitEnd); e != nil {
			d.queue.MarkTelemetryDegraded()
			if err == nil {
				err = e
			}
		}
		if e := d.router.FlushAllocationFacts(context.WithoutCancel(ctx), facts); e != nil {
			d.queue.MarkTelemetryDegraded()
		}
	}()
	interval, waitErr := d.waitAllocation429Measured(ctx, sel, delay, budget, d.allocationWaitGuard(nil, sel))
	if !interval.started.IsZero() {
		waitStart = interval.started
		waitEnd = interval.started.Add(interval.elapsed)
	}
	return waitErr
}

// allocation429HealthDelay returns the wait that reaches both the reliable
// upstream hint and the current health gate's next allowed attempt. A busy or
// stale recovery owner is not busy-waited: the caller keeps the ordinary skip
// path and its remaining send budget.
func (d *Dispatcher) allocation429HealthDelay(route configured.Route, key string, order uint64, hint time.Duration) (time.Duration, bool) {
	if d.health == nil {
		return hint, true
	}
	id, ok := d.allocationHealthIdentity(route, key)
	if !ok {
		return 0, false
	}
	switch gate := d.health.GateReadOnly(id, order); gate.State {
	case health.GateAllowed:
		return hint, true
	case health.GateCooling:
		if gate.RetryAt == nil {
			return 0, false
		}
		until := gate.RetryAt.Sub(d.now())
		if until < 0 {
			until = 0
		}
		if until > hint {
			return until, true
		}
		return hint, true
	default:
		return 0, false
	}
}

// allocationRetryHealthGate is the pure post-wait health recheck that must run
// before a retry capacity wait. It never reserves an owner, mutates health or
// holds a ticket: a busy or cooling scope belongs to the existing health-skip
// cursor advance, while Reserve still gates the actual send after capacity. A
// frozen account joins the same cooling state so the cursor advances instead of
// invalidating the bound selector.
func (d *Dispatcher) allocationRetryHealthGate(route configured.Route, key string, order uint64) (health.GateResult, bool) {
	if d.quotaFreeze != nil {
		if gate := d.quotaFreeze.check(route, key, d.now()); gate.Blocked {
			until := gate.Until
			return health.GateResult{State: health.GateCooling, RetryAt: &until}, true
		}
	}
	if d.health == nil {
		return health.GateResult{State: health.GateAllowed}, true
	}
	if key == "" {
		return health.GateResult{}, false
	}
	id, ok := d.allocationHealthIdentity(route, key)
	if !ok {
		return health.GateResult{}, false
	}
	return d.health.GateReadOnly(id, order), true
}

// allocationRetryAuthorityLost reports a session failure that invalidated the
// frozen authorization rather than a retry-shape/budget rejection. Such a
// failure must stop the request before any later member send; only a legal
// exhausted/consumed permit may continue through the ordinary fallback path.
func allocationRetryAuthorityLost(err error) bool {
	var se *session.Error
	if !errors.As(err, &se) {
		return false
	}
	switch se.Code {
	case session.CodeConfigConflict, session.CodeAllocationPublicationPending, session.CodeAllocationPublicationUnavailable:
		return true
	default:
		return false
	}
}

// allocationPathEpochsCurrent rechecks the request's confirmed allocation path
// against the lock-free publication view. A pending/unavailable publication or
// any changed group epoch fails the wait/advance closed; a cosmetic rename,
// limits or TTL change keeps the same epoch and remains valid. The provider
// target itself is still checked by the ordinary commit/send guard.
func (d *Dispatcher) allocationPathEpochsCurrent(sel *session.RequestSelection) bool {
	if sel == nil {
		return false
	}
	path := sel.AllocationPath()
	if path == nil {
		return true
	}
	for _, node := range path.Nodes {
		epoch, ok := d.router.AllocationEpoch(sel.Route.EndpointID, node.GroupID)
		if !ok || epoch.Epoch != node.RuleEpoch {
			return false
		}
	}
	return true
}

func allocationConfigChangedError() error {
	return &Error{Code: "config_changed", Status: http.StatusServiceUnavailable}
}

func (d *Dispatcher) allocationWaitTargetCurrent(sel *session.RequestSelection) error {
	if !d.allocationPathEpochsCurrent(sel) {
		return allocationConfigChangedError()
	}
	return nil
}

// acquireAllocationRetryCapacity waits for the one target this permit names.
// The synthetic leaf carries only that frozen WANT; it never re-opens the
// allocation selector or permits a sibling member. The request-level capacity
// deadline is the same one used by the initial allocation admission.
func (d *Dispatcher) acquireAllocationRetryCapacity(ctx context.Context, sel *session.RequestSelection, provider string, attempt int64) (*capacity.Ticket, error) {
	if sel == nil {
		return nil, errAllocationNoCandidate
	}
	leaf := capacity.SelectNode{
		Key: provider, Kind: "leaf",
		Want: &capacity.Want{Provider: provider, Model: sel.Route.ModelID, Tokens: sel.EstimatedTokens()},
	}
	_, ticket, full, err := d.selectAllocationCapacity(ctx, leaf, sel.Route.EndpointID, sel.SessionHMAC, sel.StartedAt.Add(d.waitBudget()), attempt, sel.AllocationFacts(), d.allocationWaitGuard(nil, sel))
	if err != nil {
		return nil, err
	}
	if full != nil {
		return nil, full
	}
	return ticket, nil
}
