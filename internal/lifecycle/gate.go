package lifecycle

import (
	"sync"
	"sync/atomic"
	"time"
)

// MinimumIdleSeconds is the fixed continuous natural-idle policy. It is not a
// configurable value: the control surface rejects any other requested bound.
const MinimumIdleSeconds int64 = 30

// Gate errors are stable typed admission outcomes. Task 4 maps them to the
// closed HTTP status/code surface; callers must use errors.Is and must not parse
// the message.
type GateError struct{ Code string }

func (e *GateError) Error() string { return e.Code }

var (
	ErrInvalidActivity       = &GateError{Code: "invalid_activity"}
	ErrInvalidStop           = &GateError{Code: CodeInvalidRequest}
	ErrNotReady              = &GateError{Code: "core_not_ready"}
	ErrNotIdle               = &GateError{Code: "core_not_idle"}
	ErrStopConflict          = &GateError{Code: CodeCoreStopNotCurrent}
	ErrActivationUnavailable = &GateError{Code: "core_activation_unavailable"}
	ErrActivationConflict    = &GateError{Code: "core_activation_conflict"}
)

// Lease is one admitted business activity. End is idempotent: exactly one
// decrement of the Gate counters and one idle-clock reset are performed for a
// lease even when request cleanup runs more than once.
type Lease struct {
	gate  *Gate
	kind  ActivityKind
	ended atomic.Bool
}

// End releases the activity. It never performs I/O and never calls the
// persistence callback.
func (l *Lease) End() {
	if l == nil || l.gate == nil || !l.ended.CompareAndSwap(false, true) {
		return
	}
	l.gate.end(l.kind)
}

// Gate is the single atomic boundary between business admission and the idle
// maintenance decision. It reads only memory and the injected persistence
// projection; it never takes DecisionRW, MutationMu, a producer lock or a disk
// lock. The one nested order introduced here is Gate.mu -> CompletionQueue
// activityMu, used only while reading PersistenceState.
type Gate struct {
	mu          sync.Mutex
	now         func() time.Time
	persistence func() PersistenceState
	start       Startup

	phaseCode  atomic.Int32
	activeData int64
	activeMut  int64
	idleSince  time.Time
	// dataIdleSince is the last instant at which activeData reached zero.
	// dataEpoch changes whenever a data request is admitted, so a maintenance
	// caller can act once per uninterrupted data-idle streak. Neither value is
	// projected by Snapshot's combined IdleMS: mutations and data have different
	// idle meanings.
	dataIdleSince time.Time
	dataEpoch     uint64
	stopID        OperationID
	activated     OperationID
}

const (
	phaseCodeRunning int32 = iota
	phaseCodeDraining
	phaseCodeAwaiting
)

// NewGate builds the process-local admission/idle gate. now must be a monotonic
// source in production (time.Now); a test clock may advance deterministically.
// persistence is an in-memory projection such as store.CompletionActivity
// adapted to PersistenceState. A nil projection means no completion work.
func NewGate(now func() time.Time, persistence func() PersistenceState, start Startup) *Gate {
	if now == nil {
		now = time.Now
	}
	g := &Gate{now: now, persistence: persistence, start: start}
	g.idleSince = now()
	g.dataIdleSince = g.idleSince
	if start.AwaitActivation != "" {
		g.phaseCode.Store(phaseCodeAwaiting)
	}
	return g
}

func phaseForCode(code int32) Phase {
	switch code {
	case phaseCodeDraining:
		return PhaseDraining
	case phaseCodeAwaiting:
		return PhaseAwaitingActivation
	default:
		return PhaseRunning
	}
}

// Enter atomically admits one data request or state mutation. It fails as soon
// as a stop has committed or while a candidate still awaits activation. The
// idle clock restarts at admission; the caller must hold the Lease across body
// read, dispatch, response writing and completion enqueue.
func (g *Gate) Enter(kind ActivityKind) (*Lease, error) {
	if kind != Data && kind != Mutation {
		return nil, ErrInvalidActivity
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.phaseCode.Load() != phaseCodeRunning {
		return nil, ErrNotReady
	}
	switch kind {
	case Data:
		g.activeData++
		// A new data streak begins at admission; an earlier maintenance action
		// for the previous streak may not suppress this one.
		g.dataEpoch++
		g.dataIdleSince = time.Time{}
	case Mutation:
		g.activeMut++
	}
	g.idleSince = g.now()
	return &Lease{gate: g, kind: kind}, nil
}

func (g *Gate) end(kind ActivityKind) {
	g.mu.Lock()
	defer g.mu.Unlock()
	switch kind {
	case Data:
		if g.activeData > 0 {
			g.activeData--
		}
		if g.activeData == 0 {
			g.dataIdleSince = g.now()
		}
	case Mutation:
		if g.activeMut > 0 {
			g.activeMut--
		}
	}
	g.idleSince = g.now()
}

// DataIdle reports the current uninterrupted data-idle state. active is the
// current data lease count; since is the instant the count most recently
// reached zero, and epoch identifies that streak. A non-zero active count
// yields a zero since and the current epoch, so a caller waits for a fresh zero
// crossing instead of acting while data work is in flight. The read takes only
// Gate.mu; expensive work must happen after it returns.
func (g *Gate) DataIdle() (since time.Time, epoch uint64, active int64) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.dataIdleSince, g.dataEpoch, g.activeData
}

// TryStopIfIdle atomically verifies every idle condition and, on success,
// commits the maintenance window. A request that entered before this call keeps
// serving and makes the attempt fail; once this succeeds every later Enter
// fails. An identical repeated request is idempotent and does not re-run the
// decision or produce a second stop.
func (g *Gate) TryStopIfIdle(req StopIfIdleRequest) (StopResult, error) {
	invalid := StopResult{State: StopStateNotIdle, OperationID: req.OperationID}
	if _, err := ParseOperationID(req.OperationID.String()); err != nil {
		return invalid, ErrInvalidStop
	}
	if req.MinIdleSeconds != MinimumIdleSeconds {
		return invalid, ErrInvalidStop
	}
	if req.LaunchFingerprint != g.start.LaunchFingerprint {
		return invalid, ErrStopConflict
	}

	g.mu.Lock()
	defer g.mu.Unlock()
	code := g.phaseCode.Load()
	if code == phaseCodeDraining {
		if g.stopID == req.OperationID {
			return StopResult{State: StopStateSubmitted, OperationID: req.OperationID}, nil
		}
		return invalid, ErrStopConflict
	}
	if code != phaseCodeRunning {
		return invalid, ErrNotReady
	}
	if g.activeData != 0 || g.activeMut != 0 {
		return invalid, ErrNotIdle
	}
	now := g.now()
	idle := now.Sub(g.idleSince)
	if idle < time.Duration(MinimumIdleSeconds)*time.Second {
		return invalid, ErrNotIdle
	}
	if g.persistence != nil {
		persistence := g.persistence()
		if persistence.Pending != 0 || persistence.Degraded {
			return invalid, ErrNotIdle
		}
	}
	g.stopID = req.OperationID
	g.phaseCode.Store(phaseCodeDraining)
	return StopResult{State: StopStateSubmitted, OperationID: req.OperationID}, nil
}

// BeginDrain atomically attempts the legacy manual drain transition. It is not
// an idle decision and accepts no operation ID; the automatic path must use
// TryStopIfIdle. It returns true only when this call won the transition and
// false when admission was already draining (for example an idle stop).
func (g *Gate) BeginDrain() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.phaseCode.Load() == phaseCodeDraining {
		return false
	}
	g.phaseCode.Store(phaseCodeDraining)
	return true
}

// Snapshot projects the current gate without changing admission, readiness or
// the idle timer. It is the only method that reads the persistence projection
// besides the stop decision itself.
func (g *Gate) Snapshot() GateView {
	g.mu.Lock()
	defer g.mu.Unlock()
	code := g.phaseCode.Load()
	phase := phaseForCode(code)
	var pending int64
	if g.persistence != nil {
		pending = g.persistence().Pending
	}
	view := GateView{
		Phase:              phase,
		Ready:              code == phaseCodeRunning,
		ActiveRequests:     g.activeData,
		ActiveMutations:    g.activeMut,
		PendingCompletions: pending,
	}
	if code == phaseCodeRunning && g.activeData == 0 && g.activeMut == 0 {
		if idle := g.now().Sub(g.idleSince); idle > 0 {
			view.IdleMS = idle.Milliseconds()
		}
	}
	if code == phaseCodeAwaiting && g.start.AwaitActivation != "" {
		operation := g.start.AwaitActivation
		view.OperationID = &operation
	}
	if code == phaseCodeDraining && g.stopID != "" {
		operation := g.stopID
		view.OperationID = &operation
	}
	if g.activated != "" {
		operation := g.activated
		view.ActivatedOperationID = &operation
	}
	return view
}

// Ready is a lock-free admission projection. Snapshot producers may call it
// while holding DecisionRW without creating a DecisionRW -> Gate.mu order.
func (g *Gate) Ready() bool { return g.phaseCode.Load() == phaseCodeRunning }

// Phase is a lock-free lifecycle projection with the same ordering guarantee as
// Ready. Awaiting activation is distinct from running even though the old
// snapshot shape projects it as core.state=running.
func (g *Gate) Phase() Phase { return phaseForCode(g.phaseCode.Load()) }

// Activate opens a candidate that was launched with an awaiting-activation
// binding. The same operation ID is idempotent; any other ID conflicts.
func (g *Gate) Activate(id OperationID) error {
	if _, err := ParseOperationID(id.String()); err != nil {
		return ErrActivationConflict
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.start.AwaitActivation == "" {
		return ErrActivationUnavailable
	}
	if g.activated != "" {
		if g.activated == id {
			return nil
		}
		return ErrActivationConflict
	}
	if id != g.start.AwaitActivation || g.phaseCode.Load() != phaseCodeAwaiting {
		return ErrActivationConflict
	}
	g.activated = id
	g.phaseCode.Store(phaseCodeRunning)
	g.idleSince = g.now()
	g.dataIdleSince = g.idleSince
	return nil
}
