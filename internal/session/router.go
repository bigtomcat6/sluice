package session

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"math"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"sluice/internal/capacity"
	"sluice/internal/configured"
	"sluice/internal/credentials"
	"sluice/internal/gateway"
	"sluice/internal/protocol"
	"sluice/internal/routepolicy"
	"sluice/internal/store"
	"sluice/internal/upstream"
)

type RouterDeps struct {
	NextCredentialObservation func() uint64
	CredentialUnavailable     func(string, uint64)
	Runtime                   *Runtime
	Store                     *store.Store
	Now                       func() time.Time
	AfterFunc                 func(time.Duration, func()) func()
	ResolveCredential         func(context.Context, credentials.Ref) (string, error)
	NewRequestID              func() (string, error)
	SaveSelection             func(context.Context, store.EndpointSelection) error
	// AcquirePrimaryMutation admits actual coordination work, not
	// worker timers or same-target observation refreshes.
	AcquirePrimaryMutation func() (func(), error)
	RouterPath             string
	CompileCandidate       func(credentials.RouterDocument, string) (*configured.View, error)
	ValidateCandidate      func(*configured.View) error
	WriteRouter            func(context.Context, string, credentials.RouterDocument) (credentials.AccountWriteResult, error)
}

// admissionSelection is the immutable authority captured under one decision
// read lock. A concurrent selection commit may publish a newer cell current
// between capture and begin, but this request still uses the exact selection
// validated for its captured instant.
type admissionSelection struct {
	primaryRecord *primaryRecord
	cell          *selectionCell
	view          *configured.View
	current       *store.EndpointSelection
}

// fixedTarget is the managed data edge's frozen candidate. It replaces only
// candidate selection: the ordinary validation, health, capacity, attempt,
// rate-limit, usage and terminal-barrier path still runs.
type fixedTarget struct {
	ProviderID     string
	ModelID        string
	ConfigRevision string
}

type RequestSelection struct {
	// CredentialOrder is memory-only and orders the successful credential read
	// against both later successes and failures before health is observed.
	CredentialOrder uint64
	failover        *failoverRequest
	frozenView      *configured.View
	Route           configured.Route
	Current         store.EndpointSelection
	// ViewRevision is the revision of the immutable view the decision read
	// under the decision lock. The route, its actual account precision and the
	// assembled final body are frozen with it; dispatch never re-reads the
	// current selection or precision.
	ViewRevision string
	// ClientProtocol is the frozen inbound protocol. It selects client-side
	// conversion and error framing; it never selects the upstream target.
	ClientProtocol                             protocol.ID
	SessionHMAC, RequestID, TurnKind, Decision string
	StartedAt                                  time.Time
	Seq                                        uint64
	Body                                       json.RawMessage
	// ClientBody is the original admitted client bytes. A cross-wire decision
	// response uses it to correlate answers; it is never sent upstream.
	ClientBody          json.RawMessage
	ThinkingRequirement upstream.ThinkingSendRequirement
	// ConversionLossy carries the fixed conversion loss labels (for example
	// hint_field) of the frozen body for request-log diagnostics. It never
	// carries a client key or value and is not persisted with completion rows.
	ConversionLossy []string
	// ToolNames is the admission attempt's immutable namespace-tool map. A
	// later candidate replaces it with its own map; it is never merged.
	ToolNames       *protocol.ToolNameMap
	completed       *atomic.Bool // Shared by value copies; only a successful Begin owns completion.
	state           *turnState
	cell            *selectionCell
	allocationFacts *AllocationFacts
	// allocation is the request-local frozen fallback cursor. The confirmed
	// path stays durable in facts/store; advancing never mutates it.
	allocation *allocationRun
	// allocationRules freezes this admission's allocation rule identity
	// (group -> structural fingerprint) from the same immutable view. Late
	// entry may only reuse epochs whose current fingerprint still matches it.
	allocationRules map[string]string
	// allocationSources preserves the frozen legacy plan's per-provider source
	// positions. Late allocation entry seeds its cursor from this admission
	// evidence, never from the current graph or a provider's ID.
	allocationSources    map[string][]routepolicy.Step
	allocationOutsidePin bool
	// managed marks a fixed-target managed admission. It disables the ordinary
	// N=1 health bypass and installs the final pre-send authority check.
	managed bool
	preSend func(configured.Route, string) error
	// eligibility is this request's admission-time learned-evidence snapshot
	// set. Every later phase reuses it instead of rereading live evidence.
	eligibility *EligibilityFence
}

// Eligibility returns this request's frozen learned-evidence snapshots.
func (sel *RequestSelection) Eligibility() *EligibilityFence {
	if sel == nil {
		return nil
	}
	return sel.eligibility
}

// LearnedTarget returns the snapshot this request captured for the exact route,
// capturing it on first use. A later completion must use this snapshot rather
// than the live set.
func (sel *RequestSelection) LearnedTarget(route configured.Route) *LearnedTargetEvidence {
	if sel == nil || sel.eligibility == nil {
		return nil
	}
	return sel.eligibility.For(route)
}

// ManagedFixed reports whether this admission was created by the managed fixed
// target data edge.
func (sel *RequestSelection) ManagedFixed() bool { return sel != nil && sel.managed }

// SetManagedPreSend installs the final authority check that runs immediately
// before the real transport call. The callback receives the actual attempt
// route and the exact credential value used by that attempt.
func (sel *RequestSelection) SetManagedPreSend(fn func(configured.Route, string) error) {
	if sel != nil {
		sel.preSend = fn
	}
}

// ManagedPreSend runs the managed final authority check. It is a no-op for an
// ordinary admission.
func (sel *RequestSelection) ManagedPreSend(route configured.Route, credential string) error {
	if sel == nil || sel.preSend == nil {
		return nil
	}
	return sel.preSend(route, credential)
}

type SwitchResult struct {
	Endpoint, Previous, Current string
	Changed                     bool
	Generation                  int64
	SelectedAt                  time.Time
	FinishingSessions           map[string]int64
	// Pin reports the route's pin state after a manual pin or unpin, even when
	// the selected provider itself did not change. ConfigRevision is the
	// configuration that owns the receipt, not the prior revision used for the
	// preflight. Warnings retain the existing configuration warning vocabulary
	// for control projection.
	Pin            *Pin
	ConfigRevision string
	Warnings       []string
}

type RuntimeObservation struct {
	SessionHMAC, EndpointID, ProviderID string
	Inflight, LastActivityMS            int64
	FinishReason                        *string
	CompletedSeq                        uint64
	ResultAccount                       string
	ResultModel                         string
	AllocationRequestID                 string
	Allocation                          *store.AllocationRecord
	// AllocationModel, AllocationReceivedAt and AllocationGeneration are the
	// frozen admission metadata of the request that owns Allocation. They are
	// copied from the admission, never from the current selection, so a pin or
	// later generation cannot relabel an older request. AllocationPreAdmission
	// is true only before that request has an admitted turn: a cold capacity
	// wait may be visible without any durable session/request row.
	AllocationModel        string
	AllocationReceivedAt   time.Time
	AllocationGeneration   int64
	AllocationPreAdmission bool
	// allocationVersion orders this request's live snapshots. It is memory-only
	// and never part of a durable record or the control wire.
	allocationVersion uint64
	Failed            bool
	completedAtMS     int64
	inflightByAccount map[string]int64
}

type StartupSelection struct {
	Selection       store.EndpointSelection
	PreviousInvalid *string
}

type selectionCell struct {
	switchMu        sync.Mutex
	current         atomic.Pointer[store.EndpointSelection]
	stallMu         sync.Mutex
	noncurrentSince map[string]time.Time
	watches         map[*stalledWatch]struct{}
	// primaryMu is only ever taken after the decision/mutation authority
	// locks, or while a caller already holds the decision read lock. A holder
	// never acquires authority in the reverse direction.
	primaryMu sync.Mutex
	primary   *primaryRecord
	// pinMu guards the cell's cached durable pin, written by Pin/Unpin, the
	// publication cleanup and RestorePins. A holder never acquires authority
	// in the reverse direction.
	pinMu sync.Mutex
	pin   *Pin
	// nextChangeMu owns the bounded long look-ahead cache, never an authority
	// lock. The immutable revision, model and desired provider key every entry.
	nextChangeMu sync.Mutex
	planChange   primaryNextChangeCache
}

type turnKey struct{ SessionHMAC, EndpointID string }

// pendingSignal is the immutable, lock-free view of the pending-barrier set.
// publishPendingSignalLocked replaces it under mu on every mutation; a waiter
// reads it without taking the admission lock, so a slow legacy store write
// cannot delay the wake past its cancel or deadline.
type pendingSignal struct {
	pending bool
	wake    <-chan struct{}
}

type turnState struct {
	pending      map[string]*PendingFinalization
	pendingCount atomic.Int64
	// pendingWake is closed and replaced under mu whenever one pending
	// finalization is removed, then left nil when none remain. Waiters read the
	// immutable pendingSignal published from this state, so they never take mu
	// and cannot block behind a legacy admission holding it across store IO;
	// adding another barrier keeps the same open channel.
	// guarded by mu.
	pendingWake chan struct{}
	// pendingSignal mirrors pending/pendingWake for lock-free waiter reads.
	// Every pending mutation publishes it while still holding mu.
	pendingSignal atomic.Pointer[pendingSignal]
	mu            sync.Mutex
	refs          int    // holders and waiters, guarded by mapMu
	nextSeq       uint64 // highest successful turn; guarded by mu; never wraps
	// reservedSeq is the highest handed-out sequence, including an allocation
	// commit still waiting in the store. It prevents two concurrent turns from
	// sharing an order while nextSeq stays the last successful turn.
	reservedSeq uint64 // guarded by mu
	// preOwner is the one request currently allowed to publish pre-admission
	// allocation facts for this session, and preOwnerBase is the nextSeq it
	// captured. A commit, end, cancel or newer turn invalidates that token, so
	// a delayed clone of an old owner cannot revive its wait after handoff.
	preOwner     string // guarded by mu
	preOwnerBase uint64 // guarded by mu
	observation  atomic.Pointer[RuntimeObservation]
	// tokenRatio stores math.Float64bits of the last successful prompt/body
	// ratio. Zero means the session has no ratio yet.
	tokenRatio atomic.Uint64
	// lastAnswered is the session's most recent successful answer. It is
	// memory-only and deliberately independent of the durable turn binding.
	lastAnswered atomic.Pointer[answeredRecord]
}

// nextTurnSequence reports the order the next turn would take without
// reserving it. The caller holds state.mu.
func (s *turnState) nextTurnSequence() (uint64, error) {
	highest := s.nextSeq
	if s.reservedSeq > highest {
		highest = s.reservedSeq
	}
	if highest == math.MaxUint64 {
		return 0, sessionErr(CodeSessionCapacity, "the session request sequence is exhausted")
	}
	return highest + 1, nil
}

// publishPendingSignalLocked exposes the current barrier state to waiters that
// must not take mu. The caller holds state.mu.
func (s *turnState) publishPendingSignalLocked() {
	s.pendingSignal.Store(&pendingSignal{pending: len(s.pending) > 0, wake: s.pendingWake})
}

// publishPendingWakeLocked makes the current open barrier signal available.
// The caller holds state.mu.
func (s *turnState) publishPendingWakeLocked() {
	if s.pendingWake == nil {
		s.pendingWake = make(chan struct{})
	}
	s.publishPendingSignalLocked()
}

// removePendingLocked drops one barrier and closes the current signal so every
// waiter reloads the immutable snapshot. If barriers remain, a fresh open
// channel is installed immediately; the next block otherwise starts one lazily.
// The caller holds state.mu. Every pending-removal path uses this helper so a
// waiter cannot miss the transition to empty.
func (s *turnState) removePendingLocked(id string) bool {
	if _, exists := s.pending[id]; !exists {
		return false
	}
	delete(s.pending, id)
	s.pendingCount.Add(-1)
	if s.pendingWake != nil {
		close(s.pendingWake)
	}
	if len(s.pending) > 0 {
		s.pendingWake = make(chan struct{})
	} else {
		s.pendingWake = nil
	}
	s.publishPendingSignalLocked()
	return true
}

// reserveTurnSequence hands out an order before store I/O. A failed allocation
// commit may leave a gap, so nextSeq only advances on a successful turn.
func (s *turnState) reserveTurnSequence() (uint64, error) {
	seq, err := s.nextTurnSequence()
	if err != nil {
		return 0, err
	}
	s.reservedSeq = seq
	return seq, nil
}

// admitTurnSequence records a successful turn. A later successful turn may
// already have passed this order, so the counter never moves backwards.
func (s *turnState) admitTurnSequence(seq uint64) {
	if seq > s.nextSeq {
		s.nextSeq = seq
	}
	if seq > s.reservedSeq {
		s.reservedSeq = seq
	}
}

// finalizeWaitDeadlineKey marks the one request-scoped production admission
// budget. Its value is a mutable budget: the first entrance that observes a
// pending barrier consumes it, so later entrance reads only run the original
// immediate checks while the same absolute deadline still bounds that one wait.
type finalizeWaitDeadlineKey struct{}

type finalizeWaitBudget struct {
	deadline time.Time
	used     atomic.Bool
}

// WithFinalizeWaitDeadline installs the production entrance's absolute wait
// deadline on ctx. The caller computes it once as min(now+5 s, request
// deadline). A zero deadline leaves the context unchanged.
func WithFinalizeWaitDeadline(ctx context.Context, deadline time.Time) context.Context {
	if ctx == nil || deadline.IsZero() {
		return ctx
	}
	return context.WithValue(ctx, finalizeWaitDeadlineKey{}, &finalizeWaitBudget{deadline: deadline})
}

// FinalizeWaitOutcome is the final result of one production entrance wait.
// NotRequested also covers a later entrance read after this request's one wait
// budget was already consumed. Timeout returns nil here: the unchanged original
// admission check owns the 503.
type FinalizeWaitOutcome uint8

const (
	FinalizeWaitNotRequested FinalizeWaitOutcome = iota
	FinalizeWaitReady
	FinalizeWaitTimeout
	FinalizeWaitCancelled
)

// Router owns selection publication and short, per-session decisions. No lock
// survives Begin/Switch, and no credential value is kept in process metadata.
type Router struct {
	nextCredentialObservation func() uint64
	credentialUnavailable     func(string, uint64)
	runtime                   *Runtime
	store                     *store.Store
	now                       func() time.Time
	afterFunc                 func(time.Duration, func()) func()
	resolve                   func(context.Context, credentials.Ref) (string, error)
	newID                     func() (string, error)
	saveSelection             func(context.Context, store.EndpointSelection) error
	selections                map[string]*selectionCell
	startup                   []StartupSelection
	mapMu                     sync.Mutex
	states                    map[turnKey]*turnState
	credMu                    sync.Mutex
	observedCredentials       map[string]credentialObservation
	routerPath                string
	compileCandidate          func(credentials.RouterDocument, string) (*configured.View, error)
	validateCandidate         func(*configured.View) error
	writeRouter               func(context.Context, string, credentials.RouterDocument) (credentials.AccountWriteResult, error)
	// T13 publication boundaries are injectable like writeRouter so tests can
	// hold one real I/O step open without replacing the store or codec.
	readRouterSnapshot      func(string) (credentials.RouterDocument, string, error)
	routerWriteDigest       func(credentials.RouterDocument) (string, error)
	stageAllocationRules    func(context.Context, store.AllocationPublication) error
	resolveAllocationRules  func(context.Context, string, []routepolicy.RuleIdentity) ([]store.AllocationEpoch, error)
	beforeAllocationPublish func()
	allocation              atomic.Pointer[allocationPublicationState]
	pendingCleanup          map[string]bool // DecisionRW write-owned; no admission until cleanup succeeds.
	// afterFinalizeStore is a test-only observation seam at the store-return
	// boundary. Production leaves it nil, so it never captures terminal work.
	afterFinalizeStore func()
	// beforeAllocationLivePublish is a test-only seam between an immutable
	// facts snapshot and its live publication. Production leaves it nil.
	beforeAllocationLivePublish func()

	acquirePrimaryMutation func() (func(), error)

	// BeforeTreeExpand is a test-only observation seam immediately before a
	// route observation expands its frozen execution tree. Production leaves it
	// nil. A snapshot projection of an over-bound shape must never reach it.
	BeforeTreeExpand func()

	// primaryWake is the capacity-one merged notification consumed by the
	// single background coordinator. Publishers never wait for coordination.
	primaryWake chan struct{}

	// allocationWakeMu guards allocationWake. allocationWake is closed and
	// replaced by each allocation publication state transition, giving queued
	// requests a no-lost-wake read-only bridge over the same atomic state.
	allocationWakeMu sync.Mutex
	allocationWake   chan struct{}

	// quotaSequence is a narrow, non-routing evidence hook: it returns the
	// current quota scope sequence for this provider when the supplied base,
	// credential reference and resolved credential digest still belong to it.
	// Zero means unclassified. Slow validation runs outside decision locks.
	quotaSequence func(context.Context, configured.Route, [32]byte, uint64) int64
}

// SetQuotaSequence installs the quota evidence hook. Composition
// calls it once before the data listener accepts requests.
func (r *Router) SetQuotaSequence(hook func(context.Context, configured.Route, [32]byte, uint64) int64) {
	if r != nil {
		r.quotaSequence = hook
	}
}

// QuotaEvidenceOrder orders quota evidence against the start of dispatch
// credential resolution, including credentials frozen before capacity waits.
func (r *Router) QuotaEvidenceOrder() uint64 { return r.nextCredentialObservation() }

func (r *Router) quotaSequenceFor(ctx context.Context, route configured.Route, key string, order uint64) int64 {
	if r == nil || r.quotaSequence == nil || key == "" {
		return 0
	}
	return r.quotaSequence(ctx, route, sha256.Sum256([]byte(key)), order)
}

func NewRouter(deps RouterDeps) (*Router, error) {
	if deps.Runtime == nil || deps.Runtime.Load() == nil || deps.Store == nil {
		return nil, sessionErr(CodeInternal, "the router requires a runtime and store")
	}
	r := &Router{runtime: deps.Runtime, store: deps.Store, now: deps.Now, resolve: deps.ResolveCredential, newID: deps.NewRequestID, saveSelection: deps.SaveSelection, selections: make(map[string]*selectionCell), states: make(map[turnKey]*turnState), observedCredentials: make(map[string]credentialObservation), primaryWake: make(chan struct{}, 1), allocationWake: make(chan struct{})}
	r.acquirePrimaryMutation = deps.AcquirePrimaryMutation
	r.credentialUnavailable = deps.CredentialUnavailable
	r.nextCredentialObservation = deps.NextCredentialObservation
	if r.nextCredentialObservation == nil {
		var sequence atomic.Uint64
		r.nextCredentialObservation = func() uint64 { return sequence.Add(1) }
	}
	r.routerPath, r.compileCandidate, r.validateCandidate, r.writeRouter = deps.RouterPath, deps.CompileCandidate, deps.ValidateCandidate, deps.WriteRouter
	r.readRouterSnapshot = credentials.ReadRouterSnapshot
	r.routerWriteDigest = credentials.RouterWriteDigest
	r.stageAllocationRules = r.store.StageAllocationRules
	r.resolveAllocationRules = r.store.ResolveAllocationRules
	r.allocation.Store(&allocationPublicationState{phase: AllocationPublicationUnavailable})
	r.pendingCleanup = make(map[string]bool)
	if r.writeRouter == nil {
		r.writeRouter = credentials.WriteRouterContext
	}
	if r.now == nil {
		r.now = time.Now
	}
	r.afterFunc = deps.AfterFunc
	if r.afterFunc == nil {
		r.afterFunc = func(d time.Duration, fn func()) func() {
			timer := time.AfterFunc(d, fn)
			return func() { timer.Stop() }
		}
	}
	if r.resolve == nil {
		r.resolve = credentials.Resolve
	}
	if r.newID == nil {
		r.newID = randomRequestID
	}
	if r.saveSelection == nil {
		r.saveSelection = r.store.PutEndpointSelection
	}
	// Every route shares one engine. Installing publishes the current graph's
	// limits before the first admission; a replacement Router over the same
	// Runtime keeps the first engine and its clock.
	r.runtime.installCapacity(capacity.New(capacity.Clock{Now: r.now, AfterFunc: r.afterFunc}))
	ctx := context.Background()
	view := r.runtime.Load()
	for _, ep := range view.Graph().Endpoints() {
		cell := &selectionCell{}
		if ep.SpecMode.Instance() {
			r.selections[ep.ID] = cell
			continue
		}
		if len(ep.Upstreams) == 0 {
			// No accounts: there is no valid upstream. Clear any saved selection
			// without inventing an empty-ID durable row; the cell stays absent.
			if err := r.store.DeleteEndpointSelection(ctx, ep.ID); err != nil {
				return nil, sessionErr("store_unavailable", "selection persistence is unavailable")
			}
			r.selections[ep.ID] = cell
			continue
		}
		row, err := r.store.LoadEndpointSelection(ctx, ep.ID)
		startup := StartupSelection{}
		missing := storeMissing(err)
		if err != nil && !missing {
			return nil, sessionErr("store_unavailable", "selection persistence is unavailable")
		}
		if missing {
			row = store.EndpointSelection{EndpointID: ep.ID, ProviderID: ep.Default, Generation: 1, SelectedAtMS: r.now().UTC().UnixMilli()}
		} else if _, err := view.Graph().Route(ep.ID, row.ProviderID); err != nil {
			if !routeMissing(err) {
				return nil, sessionErr("store_unavailable", "saved selection could not be checked")
			}
			if row.Generation == math.MaxInt64 {
				return nil, sessionErr("store_unavailable", "selection generation is exhausted")
			}
			previous := row.ProviderID
			startup.PreviousInvalid = &previous
			row.ProviderID, row.Generation, row.SelectedAtMS = ep.Default, row.Generation+1, r.now().UTC().UnixMilli()
		}
		if missing || startup.PreviousInvalid != nil {
			if err := r.saveSelection(ctx, row); err != nil {
				r.selections[ep.ID] = cell
				continue
			}
		}
		cell.current.Store(&row)
		r.selections[ep.ID] = cell
		startup.Selection = row
		r.startup = append(r.startup, startup)
	}
	r.restoreAllocationPublication(ctx, view)
	return r, nil
}

// AllocationPublicationChanged returns a channel that is closed on the next
// allocation publication state transition and replaced for later waiters. It
// is a read-only bridge over the same atomic publication state: callers still
// re-read AllocationPublication/AllocationEpoch after the wake, and a pending
// phase means the transition is not settled yet. The bridge is lock-free for
// publication and starts one channel per Router; request waiters share it.
func (r *Router) AllocationPublicationChanged() <-chan struct{} {
	if r == nil {
		return nil
	}
	r.allocationWakeMu.Lock()
	defer r.allocationWakeMu.Unlock()
	if r.allocationWake == nil {
		r.allocationWake = make(chan struct{})
	}
	return r.allocationWake
}

// notifyAllocationPublicationChanged wakes every waiter without blocking the
// publisher. Closing under the small bridge mutex makes the state read and the
// channel generation one atomic hand-off, so a wake cannot be lost between a
// waiter reading the phase and selecting on the channel.
func (r *Router) notifyAllocationPublicationChanged() {
	if r == nil {
		return
	}
	r.allocationWakeMu.Lock()
	if r.allocationWake != nil {
		close(r.allocationWake)
	}
	r.allocationWake = make(chan struct{})
	r.allocationWakeMu.Unlock()
}

// AllocationWaitAuthorityCurrent revalidates one frozen admission or committed
// selection after a publication wake. It is memory-only: it reads the atomic
// publication, a short admission/facts copy and the runtime view/cell under
// DecisionRW, never the store, a credential, a timer or the transition lock.
// Durable head/attempt/epoch CAS still runs at commit and BeginAllocationRetry;
// this guard's job is to end a queued wait immediately when the frozen
// authority is already known to be invalid.
func (r *Router) AllocationWaitAuthorityCurrent(a *AllocationAdmission, sel *RequestSelection) error {
	if r == nil || a == nil && sel == nil {
		return sessionErr(CodeInternal, "allocation authority is unavailable")
	}
	if a != nil {
		if a.router != r {
			return sessionErr(CodeInternal, "allocation admission is unavailable")
		}
		a.mu.Lock()
		if a.committed || a.ended || a.facts == nil {
			a.mu.Unlock()
			return sessionErr(CodeConfigConflict, "the allocation admission changed")
		}
		endpoint, cell, facts := a.endpointID, a.cell, a.facts
		startRoute := a.startRoute
		prepared, late := a.preparedState, a.selection
		epochs := cloneAllocationEpochs(a.epochs)
		a.mu.Unlock()
		if late != nil {
			// A late admission reuses an existing request selection. Its live
			// owner and head sequence must still be the same, but the frozen
			// target is the admission's start route: the next allocation leaf
			// is not committed yet while this capacity wait is choosing it.
			if late.Route.EndpointID != endpoint || late.cell != cell || late.AllocationFacts() != facts ||
				late.state == nil || late.completed == nil {
				return sessionErr(CodeConfigConflict, "the allocation admission changed")
			}
			stateRef, stateSeq, stateDone := facts.liveReference()
			if stateRef != late.state || stateSeq != late.Seq || stateDone != late.completed {
				return sessionErr(CodeConfigConflict, "the allocation admission changed")
			}
			stateRef.mu.Lock()
			head := late.Seq != 0 && late.Seq == stateRef.nextSeq && late.Seq == stateRef.reservedSeq && len(stateRef.pending) == 0
			stateRef.mu.Unlock()
			if !head {
				return sessionErr(CodeConfigConflict, "the allocation admission changed")
			}
		}
		if err := facts.attemptOpen(); err != nil {
			return sessionErr(CodeConfigConflict, "the allocation admission is closed")
		}
		if late == nil {
			// A new admission has no committed success sequence yet. Its live
			// reservation must still be the exact prepared state and that
			// session must not have entered terminal finalization.
			state, seq, done := facts.liveReference()
			if prepared == nil || state != prepared || seq != 0 || done != nil {
				return sessionErr(CodeConfigConflict, "the allocation admission changed")
			}
			state.mu.Lock()
			pending := len(state.pending) > 0
			state.mu.Unlock()
			if pending {
				return sessionErr(CodeConfigConflict, "the allocation admission is pending")
			}
		}
		decisions := make([]store.AllocationDecision, 0, len(epochs))
		for groupID, epoch := range epochs {
			decisions = append(decisions, store.AllocationDecision{GroupID: groupID, RuleEpoch: epoch})
		}
		if err := r.checkFrozenEpochs(endpoint, decisions); err != nil {
			return err
		}
		r.runtime.DecisionRW.RLock()
		current := r.selections[endpoint] == cell && !r.pendingCleanup[endpoint]
		if current {
			view := r.runtime.Load()
			route, err := view.Graph().RouteModel(endpoint, startRoute.ProviderID, startRoute.ModelID)
			// SameTarget compares the frozen wire to the live declarations,
			// and still checks the destination and credential identity.
			current = err == nil && configured.SameTarget(startRoute, route)
		}
		r.runtime.DecisionRW.RUnlock()
		if !current {
			return sessionErr(CodeConfigConflict, "the allocation endpoint changed")
		}
		return nil
	}
	if sel == nil {
		return sessionErr(CodeInternal, "allocation selection is unavailable")
	}
	return r.allocationSelectionWaitAuthority(sel)
}

// allocationSelectionWaitAuthority is the selection half of the T21 guard. It
// runs the same memory fences a real retry needs: confirmed source/path and
// rule epochs, open facts, the exact live owner/head sequence, the endpoint
// cell and the complete actual target. It takes one DecisionRW read section and
// never calls another method that would take it again.
func (r *Router) allocationSelectionWaitAuthority(sel *RequestSelection) error {
	if sel == nil || sel.state == nil || sel.completed == nil || sel.allocationFacts == nil {
		return sessionErr(CodeInternal, "allocation selection is unavailable")
	}
	provider, path, err := sel.allocationRetryTarget()
	if err != nil {
		return sessionErr(CodeConfigConflict, "the frozen allocation target changed")
	}
	if err := r.checkAllocationRetryEpochs(sel, path); err != nil {
		return err
	}
	if err := sel.allocationFacts.attemptOpen(); err != nil {
		return sessionErr(CodeConfigConflict, "the allocation facts are closed")
	}
	stateRef, stateSeq, stateDone := sel.allocationFacts.liveReference()
	if stateRef != sel.state || stateSeq != sel.Seq || stateDone != sel.completed {
		return sessionErr(CodeConfigConflict, "the allocation request ownership changed")
	}
	r.runtime.DecisionRW.RLock()
	allowed := r.attemptAllowedLocked(sel) && r.attemptTargetAllowedLocked(sel, provider) && !r.pendingCleanup[sel.Route.EndpointID]
	sel.state.mu.Lock()
	head := sel.Seq != 0 && sel.Seq == sel.state.nextSeq && sel.Seq == sel.state.reservedSeq && len(sel.state.pending) == 0
	sel.state.mu.Unlock()
	r.runtime.DecisionRW.RUnlock()
	if !allowed || !head {
		return sessionErr(CodeConfigConflict, "the frozen allocation target changed")
	}
	return nil
}

func (r *Router) graph() *configured.Graph {
	return r.runtime.Load().Graph()
}

func storeMissing(err error) bool {
	var e *store.Error
	return errors.As(err, &e) && e.Code == store.CodeBindingNotFound
}

func routeMissing(err error) bool {
	var e *configured.Error
	return errors.As(err, &e) && e.Code == "route_unavailable"
}

func (r *Router) CurrentSelection(endpointID string) (store.EndpointSelection, bool) {
	// mapMu only protects the cell lookup, so this is safe both standalone and
	// inside a snapshot's existing DecisionRW read section (no recursive RLock).
	r.mapMu.Lock()
	cell, ok := r.selections[endpointID]
	r.mapMu.Unlock()
	if !ok {
		return store.EndpointSelection{}, false
	}
	current := cell.current.Load()
	if current == nil {
		return store.EndpointSelection{}, false
	}
	return *current, true
}

// CredentialReference returns only validated, loaded source metadata, never a
// resolved key. The app uses it to explain Switch failures without inspecting
// raw credential errors or resolving a source a second time.
func (r *Router) CredentialReference(providerID string) (credentials.Ref, bool) {
	p, ok := r.graph().Provider(providerID)
	return p.Credential, ok
}

func (r *Router) StartupSelections() []StartupSelection {
	out := append([]StartupSelection(nil), r.startup...)
	for i := range out {
		if out[i].PreviousInvalid != nil {
			previous := *out[i].PreviousInvalid
			out[i].PreviousInvalid = &previous
		}
	}
	return out
}

// commitSelection is the single authoritative selection commit. Switch and, in
// Task 10, the shared account-mutation flow must route through it. The caller
// holds its per-endpoint cell gate (same-endpoint ordering) and has already run
// the credential preflight outside the global lock; this helper takes only
// MutationMu → DecisionRW and then PERSISTs and publishes. It re-reads the
// current view, revalidates the target membership, and re-resolves the
// credential when a publication replaced the preflight view, so a stale
// preflight can never persist a removed/replaced account. It takes a decision
// read lock (not a write lock), so it composes with Begin/End and with the
// snapshot capture; it must never be called while already holding DecisionRW,
// and it never publishes a view (Task 10 publishes separately).
func (r *Router) commitSelection(ctx context.Context, cell *selectionCell, endpointID, providerID, preflightRevision string) (SwitchResult, error) {
	return r.commitSelectionGuarded(ctx, cell, endpointID, providerID, preflightRevision, nil)
}

// commitSelectionGuarded is the same authoritative commit with one optional
// guard evaluated inside MutationMu → DecisionRW and after the cell check. The
// guard sees the current immutable view and one captured commit instant; it
// must not acquire another authority lock or perform I/O.
func (r *Router) commitSelectionGuarded(ctx context.Context, cell *selectionCell, endpointID, providerID, preflightRevision string, guard func(*configured.View, time.Time) error) (SwitchResult, error) {
	r.runtime.MutationMu.Lock()
	defer r.runtime.MutationMu.Unlock()
	r.runtime.DecisionRW.RLock()
	defer r.runtime.DecisionRW.RUnlock()
	view := r.runtime.Load()
	if r.selections[endpointID] != cell {
		return SwitchResult{}, sessionErr("endpoint_not_found", "endpoint was removed or replaced")
	}
	if r.pendingCleanup[endpointID] {
		return SwitchResult{}, sessionErr("store_unavailable", "link cleanup is unavailable")
	}
	if guard != nil {
		if err := guard(view, r.now().UTC()); err != nil {
			return SwitchResult{}, err
		}
	}
	route, err := view.Graph().Route(endpointID, providerID)
	if err != nil {
		return SwitchResult{}, sessionErr("provider_not_in_endpoint", "provider is not an endpoint upstream")
	}
	if view.Revision() != preflightRevision {
		// A publication changed the view after the preflight. Re-resolve the
		// credential for the actual current route; this is bounded local
		// resolution, never an upstream request.
		if _, err := r.ResolveSelected(ctx, route); err != nil {
			return SwitchResult{}, err
		}
	}
	previous := store.EndpointSelection{}
	if current := cell.current.Load(); current != nil {
		previous = *current
	}
	if previous.ProviderID == providerID {
		result := r.switchResult(previous, previous, false)
		result.ConfigRevision = view.Revision()
		return result, nil
	}
	authority, err := r.selectionAuthority(ctx, cell, endpointID)
	if err != nil {
		return SwitchResult{}, sessionErr("store_unavailable", "selection persistence is unavailable")
	}
	generation := int64(1)
	if authority != nil {
		if authority.ProviderID == providerID {
			r.publishSelection(cell, authority)
			result := r.switchResult(previous, *authority, true)
			result.ConfigRevision = view.Revision()
			return result, nil
		}
		if authority.Generation == math.MaxInt64 {
			return SwitchResult{}, sessionErr("store_unavailable", "selection generation is exhausted")
		}
		generation = authority.Generation + 1
	}
	next := store.EndpointSelection{EndpointID: endpointID, ProviderID: providerID, Generation: generation, SelectedAtMS: r.now().UTC().UnixMilli()}
	if err := r.saveSelection(ctx, next); err != nil {
		return SwitchResult{}, sessionErr("store_unavailable", "selection persistence is unavailable")
	}
	r.publishSelection(cell, &next)
	result := r.switchResult(previous, next, true)
	result.ConfigRevision = view.Revision()
	return result, nil
}

// A nil usable cell after failed finalization does not erase durable authority.
// Callers hold MutationMu then DecisionRW; no admission uses this fallback.
func (r *Router) selectionAuthority(ctx context.Context, cell *selectionCell, endpointID string) (*store.EndpointSelection, error) {
	if current := cell.current.Load(); current != nil {
		return current, nil
	}
	row, err := r.store.LoadEndpointSelection(ctx, endpointID)
	if storeMissing(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &row, nil
}

func (r *Router) switchResult(previous, next store.EndpointSelection, changed bool) SwitchResult {
	return SwitchResult{Endpoint: next.EndpointID, Previous: previous.ProviderID, Current: next.ProviderID, Changed: changed, Generation: next.Generation, SelectedAt: time.UnixMilli(next.SelectedAtMS).UTC(), FinishingSessions: r.FinishingSessions(next.EndpointID, next.ProviderID)}
}

// The registry uses short map locks for acquire/release and one lock per key:
// counts holders/waiters before taking state.mu. Capacity reclamation only
// removes entries with no references or inflight work. Durable bindings are
// always reloaded; memory reclamation is not a routing TTL.
func (r *Router) acquire(key turnKey, now time.Time) (*turnState, error) {
	r.mapMu.Lock()
	defer r.mapMu.Unlock()
	if state, ok := r.states[key]; ok {
		state.refs++
		return state, nil
	}
	if len(r.states) >= maxSessionStates {
		for key, state := range r.states {
			observation := state.observation.Load()
			if state.refs == 0 && state.pendingCount.Load() == 0 && (observation == nil || observation.Inflight == 0 && !observation.finishing(now)) {
				delete(r.states, key)
			}
		}
		if len(r.states) >= maxSessionStates {
			return nil, sessionErr(CodeSessionCapacity, "the session registry is at capacity")
		}
	}
	state := &turnState{refs: 1}
	r.states[key] = state
	return state, nil
}

func (r *Router) release(state *turnState) {
	r.mapMu.Lock()
	if state.refs > 0 {
		state.refs--
	}
	r.mapMu.Unlock()
}

// retain pins an existing turnState without creating one. A read-only entrance
// wait must not synthesize or evict a session entry; if no state exists there
// is no pending barrier to observe here, and the unchanged admission check
// remains the final authority.
func (r *Router) retain(key turnKey) *turnState {
	r.mapMu.Lock()
	state := r.states[key]
	if state != nil {
		state.refs++
	}
	r.mapMu.Unlock()
	return state
}

// WaitFinalizePending waits, only for a request carrying the production
// admission budget, until this session's pending terminal metadata clears.
// The budget is one absolute deadline shared by every entrance read; a
// cancelled context (including the dispatcher's drain cause) returns
// immediately. The caller's original admission checks still run afterwards and
// remain the sole authority for a 503. No decision, prepared or session mutex
// is held across the wait.
func (r *Router) WaitFinalizePending(ctx context.Context, endpointID, hash string) (FinalizeWaitOutcome, error) {
	if r == nil || ctx == nil {
		return FinalizeWaitNotRequested, nil
	}
	budget, ok := ctx.Value(finalizeWaitDeadlineKey{}).(*finalizeWaitBudget)
	if !ok || budget == nil || budget.deadline.IsZero() {
		return FinalizeWaitNotRequested, nil
	}
	state := r.retain(turnKey{SessionHMAC: hash, EndpointID: endpointID})
	if state == nil {
		return FinalizeWaitNotRequested, nil
	}
	defer r.release(state)
	started := false
	for {
		signal := state.pendingSignal.Load()
		if signal == nil || !signal.pending {
			if !started {
				return FinalizeWaitNotRequested, nil
			}
			// The barrier cleared without taking state.mu. A legacy SQLite
			// admission may still hold that lock across IO, so the final
			// authority check for cancellation/drain and the absolute deadline
			// must happen here, not after a lock acquisition.
			if err := ctx.Err(); err != nil {
				return FinalizeWaitCancelled, context.Cause(ctx)
			}
			if remaining := budget.deadline.Sub(r.now()); remaining <= 0 {
				return FinalizeWaitTimeout, nil
			}
			return FinalizeWaitReady, nil
		}
		if !started {
			// Exactly one entrance read on this request owns the budget. A later
			// entrance re-check returns to its unchanged original 503 instead of
			// opening another wait; the shared deadline never extends.
			if !budget.used.CompareAndSwap(false, true) {
				return FinalizeWaitNotRequested, nil
			}
			started = true
		}
		if err := ctx.Err(); err != nil {
			return FinalizeWaitCancelled, context.Cause(ctx)
		}
		remaining := budget.deadline.Sub(r.now())
		if remaining <= 0 {
			return FinalizeWaitTimeout, nil
		}
		expired := make(chan struct{})
		stop := r.afterFunc(remaining, func() { close(expired) })
		select {
		case <-ctx.Done():
			stop()
			return FinalizeWaitCancelled, context.Cause(ctx)
		case <-signal.wake:
			stop()
		case <-expired:
			stop()
			return FinalizeWaitTimeout, nil
		}
	}
}

// Begin reconciles the route's primary before taking the original decision
// read lock, then verifies the reconciliation record against the same instant
// under that lock. Configuration or boundary changes release the lock
// and retry a bounded three times; a request that keeps racing never reaches an
// upstream.
func (r *Router) Begin(ctx context.Context, endpointID, hash string, request gateway.ValidatedRequest, receipt time.Time) (*RequestSelection, string, error) {
	return r.begin(ctx, endpointID, hash, request, receipt, false, nil)
}

// BeginClientSession is the dispatcher's verified legacy entry
// (BeginLegacyEntry) plus the observed, observation-only logical client
// session. It is persisted in the same admission transaction as the request
// record and never changes routing, the session HMAC or forwarding.
func (r *Router) BeginClientSession(ctx context.Context, endpointID, hash string, request gateway.ValidatedRequest, receipt time.Time, clientSession *store.ClientSession) (*RequestSelection, string, error) {
	return r.begin(ctx, endpointID, hash, request, receipt, true, clientSession)
}

// BeginLegacyEntry verifies the dispatcher's entry hint again before admission.
// Begin remains the explicit legacy admission used by existing internal callers.
func (r *Router) BeginLegacyEntry(ctx context.Context, endpointID, hash string, request gateway.ValidatedRequest, receipt time.Time) (*RequestSelection, string, error) {
	return r.begin(ctx, endpointID, hash, request, receipt, true, nil)
}

func (r *Router) begin(ctx context.Context, endpointID, hash string, request gateway.ValidatedRequest, receipt time.Time, checkEntry bool, clientSession *store.ClientSession) (*RequestSelection, string, error) {
	var checks []*admissionCredentialCheck
	var override *admissionCredentialNeeded
	preflights := 0
	for attempt := 0; attempt < 3; attempt++ {
		if !r.instanceEndpoint(endpointID) {
			r.admitPrimary(ctx, endpointID)
		}
		r.runtime.DecisionRW.RLock()
		admission, stable := r.capturePrimarySelectionLocked(endpointID)
		r.runtime.DecisionRW.RUnlock()
		if !stable {
			continue
		}
		var source *continuationRead
		if request.TurnKind == "continuation" && !r.instanceEndpoint(endpointID) {
			var err error
			source, err = r.readContinuation(ctx, endpointID, hash, request, receipt, admission.view)
			if err != nil {
				return nil, "", err
			}
		}
		r.runtime.DecisionRW.RLock()
		if r.runtime.Load() != admission.view {
			r.runtime.DecisionRW.RUnlock()
			if source != nil {
				r.release(source.owner)
			}
			continue
		}
		selection, key, err := r.beginLocked(ctx, endpointID, hash, request, receipt, admission, clientSession, override, source, checkEntry, nil, checks...)
		r.runtime.DecisionRW.RUnlock()
		if source != nil {
			r.release(source.owner)
		}
		if errors.Is(err, errContinuationChanged) {
			continue
		}
		if needed, ok := err.(*admissionCredentialNeeded); ok {
			if preflights >= 3 {
				return nil, "", sessionErr(CodeRouteUnstable, "the admission kept changing during credential checks")
			}
			preflights++
			key, order, credErr := r.resolveOutsideAuthority(ctx, needed.route)
			checks = append(checks, &admissionCredentialCheck{view: needed.view, state: needed.state, seq: needed.seq, provider: needed.route.ProviderID, model: needed.route.ModelID, key: key, order: order, err: credErr})
			override = needed
			attempt--
			continue
		}
		return selection, key, err
	}
	return nil, "", sessionErr(CodeRouteUnstable, "the route kept changing before admission")
}

// BeginFixedEntry admits one managed data-edge request on a target frozen by the
// managed binding. It reuses the ordinary admission body (durable turn facts,
// credential preflight, family validation and candidate freezing) but does not
// run primary reconciliation, continuation rebinding, pin/schedule selection or
// allocation entry. The ordinary send path still owns health, capacity,
// attempts, rate-limit observation, usage and terminal finalization.
func (r *Router) BeginFixedEntry(ctx context.Context, endpointID, hash string, request gateway.ValidatedRequest, receipt time.Time, providerID, modelID, configRevision string) (*RequestSelection, string, error) {
	fixed := &fixedTarget{ProviderID: providerID, ModelID: modelID, ConfigRevision: configRevision}
	var checks []*admissionCredentialCheck
	var override *admissionCredentialNeeded
	preflights := 0
	for attempt := 0; attempt < 3; attempt++ {
		r.runtime.DecisionRW.RLock()
		view := r.runtime.Load()
		cell := r.selections[endpointID]
		if view == nil || view.Graph() == nil || cell == nil {
			r.runtime.DecisionRW.RUnlock()
			return nil, "", sessionErr("endpoint_not_found", "endpoint is not configured")
		}
		if view.Revision() != configRevision {
			r.runtime.DecisionRW.RUnlock()
			return nil, "", sessionErr(CodeConfigConflict, "the admitted configuration changed")
		}
		if _, err := view.Graph().RouteTarget(endpointID, providerID, modelID); err != nil {
			r.runtime.DecisionRW.RUnlock()
			return nil, "", sessionErr("target_unsupported", "the frozen target is unavailable")
		}
		current := store.EndpointSelection{EndpointID: endpointID, ProviderID: providerID, Generation: 1, SelectedAtMS: receipt.UTC().UnixMilli()}
		admission := admissionSelection{cell: cell, view: view, current: &current}
		selection, key, err := r.beginLocked(ctx, endpointID, hash, request, receipt, admission, nil, override, nil, false, fixed, checks...)
		r.runtime.DecisionRW.RUnlock()
		if needed, ok := err.(*admissionCredentialNeeded); ok {
			if preflights >= 3 {
				return nil, "", sessionErr(CodeRouteUnstable, "the admission kept changing during credential checks")
			}
			preflights++
			key, order, credErr := r.resolveOutsideAuthority(ctx, needed.route)
			checks = append(checks, &admissionCredentialCheck{view: needed.view, state: needed.state, seq: needed.seq, provider: needed.route.ProviderID, model: needed.route.ModelID, key: key, order: order, err: credErr})
			override = needed
			attempt--
			continue
		}
		return selection, key, err
	}
	return nil, "", sessionErr(CodeRouteUnstable, "the route kept changing before admission")
}

// beginLocked is the original whole-decision section. The caller holds
// DecisionRW for reading, so the view, current selection, binding decision and
// frozen route cannot be replaced mid-request.
func findAdmissionCheck(checks []*admissionCredentialCheck, view *configured.View, route configured.Route, state *turnState, seq uint64, exactSeq bool) *admissionCredentialCheck {
	for _, check := range checks {
		if check == nil || check.view != view || check.state != state || check.provider != route.ProviderID || check.model != route.ModelID {
			continue
		}
		// Concurrent new turns advance the session sequence while an earlier
		// request resolves its credential. Its route is still the same, so only
		// a continuation's turn identity must remain exact.
		if exactSeq && check.seq != seq {
			continue
		}
		return check
	}
	return nil
}

func (r *Router) beginLocked(ctx context.Context, endpointID, hash string, request gateway.ValidatedRequest, receipt time.Time, admission admissionSelection, clientSession *store.ClientSession, override *admissionCredentialNeeded, source *continuationRead, checkEntry bool, fixed *fixedTarget, checks ...*admissionCredentialCheck) (*RequestSelection, string, error) {
	// The whole decision — checking the binding, registering inflight work and
	// freezing the actual route, precision and final body — happens under the
	// decision read lock. The captured view and current selection are the ones
	// validated before this call; a concurrent selection commit cannot replace
	// them between validation and use.
	cell := admission.cell
	if cell == nil || r.selections[endpointID] != cell || admission.view == nil {
		return nil, "", sessionErr("endpoint_not_found", "endpoint is not configured")
	}
	view := admission.view
	graph := view.Graph()
	ep, ok := graph.Endpoint(endpointID)
	if !ok {
		return nil, "", sessionErr("endpoint_not_found", "endpoint is not configured")
	}
	if fixed != nil && view.Revision() != fixed.ConfigRevision {
		return nil, "", sessionErr(CodeConfigConflict, "the admitted configuration changed")
	}
	state, err := r.acquire(turnKey{SessionHMAC: hash, EndpointID: endpointID}, receipt)
	if err != nil {
		return nil, "", err
	}
	defer r.release(state)
	state.mu.Lock()
	defer state.mu.Unlock()
	currentPtr := admission.current // The only selection used in this decision.
	if override != nil && override.preserveCurrent && override.view == view && override.state == state && override.current != nil {
		// The credential read started for this admission-instant selection.
		// Reuse it if a pin/schedule publication changed the later primary while
		// the request was waiting. A concurrent new turn does not change this
		// request's captured selection.
		saved := *override.current
		currentPtr = &saved
	}
	instance := ep.SpecMode.Instance()
	if currentPtr == nil && !instance {
		if len(ep.Upstreams) == 0 {
			return nil, "", sessionErr(CodeNoAccount, "no provider account is connected")
		}
		// Accounts exist but no selection could be aligned and persisted.
		return nil, "", sessionErr("store_unavailable", "selection persistence is unavailable")
	}
	var admissionCurrent *store.EndpointSelection
	if currentPtr != nil {
		copied := *currentPtr
		admissionCurrent = &copied
	}
	current := store.EndpointSelection{EndpointID: endpointID, Generation: 1}
	if currentPtr != nil {
		current = *currentPtr
	}
	if len(state.pending) > 0 {
		return nil, "", sessionErr(CodeFinalizePending, "session terminal metadata is pending")
	}
	if source != nil && !source.currentLocked(r, view, state) {
		return nil, "", errContinuationChanged
	}
	if checkEntry {
		allocationEntry := false
		if source != nil {
			allocationEntry, _ = source.allocationEntryLocked(r, receipt)
		} else if tree, err := graph.ExecutionTree(endpointID, receipt); err == nil {
			allocationEntry = r.allocationStartsAtExecutionForRequestLocked(graph, endpointID, tree, request, receipt)
		}
		if allocationEntry {
			return nil, "", sessionErr(CodeAllocationEntryChanged, "the request now enters allocation")
		}
	}
	seq, err := state.nextTurnSequence()
	if err != nil {
		return nil, "", err
	}
	binding, err := r.store.LoadTurnBinding(ctx, hash, endpointID)
	missing := storeMissing(err)
	if err != nil && !missing {
		return nil, "", sessionErr("store_unavailable", "binding persistence is unavailable")
	}
	if source != nil && (source.missing != missing || !missing && source.binding != binding) {
		return nil, "", errContinuationChanged
	}
	var route configured.Route
	var instanceFrozen *failoverRequest
	// Freeze the admission-time plan. The start point is added by
	// freezeAttempts; pin and schedule changes after this instant only affect
	// later admissions.
	planResult, planErr := graph.Plan(endpointID, receipt)
	if planErr != nil {
		planResult = routepolicy.Plan{}
	}
	plan := planResult.Providers()
	decision := "new_session"
	if fixed != nil {
		// A managed binding freezes the exact provider/model pair. On an
		// instance endpoint that pair must be an explicit reachable instance;
		// aggregation never replaces it with a different active instance.
		route, err = graph.RouteTarget(endpointID, fixed.ProviderID, fixed.ModelID)
		if err != nil || route.EndpointID != endpointID || route.ProviderID != fixed.ProviderID || route.ModelID != fixed.ModelID {
			return nil, "", sessionErr("target_unsupported", "the frozen target is unavailable")
		}
	} else if instance {
		budget, e := gateway.FreezeRequestBudget(request, ep.Limit.Output)
		if e != nil {
			return nil, "", e
		}
		// A binding fixes the issuer before any candidate evaluation. With no
		// binding, the instance freeze itself determines the eligible start.
		if !missing {
			r.applyResponsesHistory(&request, nil, graph, endpointID, binding, false, configured.Route{})
		}
		instanceFrozen, route, err = freezeInstanceAttempts(request, endpointID, planResult, graph, budget, ep.Attempts, r)
		if err != nil {
			if refusal, ok := err.(*ImageAdmissionRefusal); ok {
				id, idErr := r.newID()
				if idErr != nil {
					return nil, "", sessionErr(CodeInternal, "a local request id could not be generated")
				}
				start := receipt.UnixMilli()
				in := store.TurnStartInput{ClientSession: clientSession, RequestID: id, Binding: store.TurnBinding{SessionHash: hash, EndpointID: endpointID, ProviderID: route.ProviderID, ModelID: route.ModelID}, UpstreamModel: route.UpstreamModel, ConfigRevision: view.Revision(), TurnKind: request.TurnKind, Decision: decision, SelectionGeneration: current.Generation, StartedAtMS: start}
				if writeErr := r.store.RecordImageAdmissionRefusal(ctx, in, refusal.skips, max(start, r.now().UnixMilli())); writeErr != nil {
					return nil, "", sessionErr("store_unavailable", "image refusal persistence is unavailable")
				}
				refusal.RequestID = id
			}
			return nil, "", err
		}
	} else {
		route, err = graph.Route(endpointID, current.ProviderID)
		if err != nil {
			return nil, "", sessionErr("provider_not_in_endpoint", "selected provider is not an endpoint upstream")
		}
	}
	if fixed == nil && !instance {
		invalidSource := false
		if source != nil {
			origin, _, _ := r.continuationSource(source.admission, source.durable, binding)
			invalidSource = origin == invalidAllocationContinuation
		}
		if !missing {
			if request.TurnKind == "continuation" && invalidSource {
				decision = "forced_switch"
			} else if request.TurnKind == "continuation" {
				if bound, err := graph.RouteModel(endpointID, binding.ProviderID, binding.ModelID); err == nil {
					p, _ := graph.Provider(binding.ProviderID)
					different := binding.ProviderID != route.ProviderID || binding.ModelID != route.ModelID
					if old := state.observation.Load(); different && old != nil && old.ResultAccount == binding.ProviderID && old.ResultModel == binding.ModelID && old.Failed {
						decision = "follow_after_failure"
					} else if different && (p.CacheTTLSeconds == 0 || r.now().UTC().UnixMilli()-binding.LastActivityAtMS > int64(p.CacheTTLSeconds)*1000) {
						decision = "cache_expired"
					} else {
						route, decision = bound, "turn_continuation"
					}
				} else if routeMissing(err) {
					decision = "forced_switch"
				} else {
					return nil, "", sessionErr("provider_not_in_endpoint", "bound route could not be checked")
				}
			} else if binding.ProviderID == current.ProviderID && binding.ModelID == route.ModelID {
				decision = "same_provider"
			} else {
				decision = "follow_selection"
			}
		} else if request.TurnKind == "continuation" {
			decision = "forced_switch"
		}
	}
	key := ""
	var credentialOrder uint64
	// One request-local snapshot set covers this admission and every later
	// phase. It is captured here, before any credential, capacity or send, so
	// evidence learned by another in-flight request cannot change this one
	// after its grant.
	eligibility := r.NewEligibilityFence(request.Protocol)
	if instanceFrozen != nil {
		eligibility = instanceFrozen.eligibility
	}
	var images frozenImages
	if !instance {
		// The credential boundary can repeat admission under the same view.
		// Keep the image decisions already used to validate this turn, without
		// carrying them across a changed view or continuation owner.
		if override != nil && override.view == view && override.state == state && (decision != "turn_continuation" || override.seq == seq) {
			images = override.images
		}
		if images == nil {
			images = make(frozenImages, len(plan)+1)
		}
		images.remember(route)
		route = images.apply(route)
	}
	if decision == "turn_continuation" {
		// Check the exact bound target's wire model and effective thinking
		// intent before either credential preflight. A missing key must not be
		// mistaken for a reason to switch away from a target that cannot
		// express this request at all. The same exact target's learned field
		// evidence is applied here, before any credential, capacity or attempt.
		wireRoute, wireErr := selectRouteWire(nil, request, route)
		if wireErr != nil {
			return nil, "", wireErr
		}
		if selected, validateErr := gateway.ValidateSelectedRequestResult(request, wireRoute); validateErr != nil {
			if refusal := thinkingRefusal(validateErr); refusal != nil {
				return nil, "", refusal
			}
		} else if _, refusal := r.SelectEligibleSend(wireRoute, selected, eligibility); refusal != nil {
			return nil, "", refusal
		}
		if err := gateway.ValidateSelectedRequestPolicy(request, wireRoute); err != nil {
			return nil, "", err
		}
		checked := findAdmissionCheck(checks, view, route, state, seq, true)
		if checked == nil {
			return nil, "", &admissionCredentialNeeded{view: view, state: state, seq: seq, route: route, current: admissionCurrent, images: images}
		}
		err = checked.err
		key = checked.key
		credentialOrder = checked.order
		r.recordAttemptCredential(route, err, credentialOrder)
		if err != nil {
			// Determine the actual route before applying its output bound. This
			// local check never dispatches or changes the user's selection.
			decision = "forced_switch"
			route, err = graph.Route(endpointID, current.ProviderID)
			if err != nil {
				return nil, "", sessionErr("provider_not_in_endpoint", "selected provider is not an endpoint upstream")
			}
			images.remember(route)
			route = images.apply(route)
			fallback := findAdmissionCheck(checks, view, route, state, seq, true)
			if fallback == nil {
				return nil, "", &admissionCredentialNeeded{view: view, state: state, seq: seq, route: route, current: admissionCurrent, images: images}
			}
			key, credentialOrder, err = fallback.key, fallback.order, fallback.err
			r.recordAttemptCredential(route, err, credentialOrder)
			if err != nil {
				return nil, "", err
			}
		}
	}
	// Freeze the exact candidate order before any persistence or I/O and reject
	// a route whose actual start point or any later deduplicated candidate
	// belongs to another protocol family. This is an admission-wide local
	// rejection, not a skip or a reason to choose another primary.
	hot := ""
	hotExpiresAtMS := int64(0)
	if fixed == nil && !instance && !protocol.IsDecision(request.Protocol) {
		hot, hotExpiresAtMS = r.hotProviderInfo(state, graph, route.ModelID)
	}
	frozen := instanceFrozen
	var selected gateway.SelectedRequest
	if fixed != nil {
		// A managed logical request has exactly one real send to the frozen
		// target. The configured attempts value is not a same-provider retry
		// quota, and the ordinary failover plan never contributes candidates.
		if instance {
			budget, e := gateway.FreezeRequestBudget(request, ep.Limit.Output)
			if e != nil {
				return nil, "", e
			}
			r.applyResponsesHistory(&request, nil, graph, endpointID, binding, missing, configured.Route{EndpointID: endpointID, ProviderID: fixed.ProviderID, ModelID: fixed.ModelID})
			frozen, route, err = freezeInstanceTarget(request, endpointID, configured.Upstream{Provider: fixed.ProviderID, Model: fixed.ModelID}, graph, budget, 1, r)
			if err != nil {
				return nil, "", err
			}
			selected, frozen.initialSelected = frozen.initialSelected, gateway.SelectedRequest{}
		} else {
			frozen = freezeAttempts(request, route, nil, 1, graph, "", 0, images)
			if err := validateAdmissionFamilies(request.Protocol, graph, route, frozen); err != nil {
				return nil, "", err
			}
			// A fixed target is never replaced by a different provider.
			if err := filterLegacyCapabilities(request, graph, endpointID, &route, frozen, false); err != nil {
				return nil, "", err
			}
			route, err = selectRouteWire(frozen.wires, request, route)
			if err != nil {
				return nil, "", err
			}
			r.applyResponsesHistory(&request, frozen, graph, endpointID, binding, missing, route)
			selected, err = gateway.ValidateSelectedRequestResult(request, route)
			if err != nil {
				return nil, "", err
			}
		}
	} else if instance {
		selected, frozen.initialSelected = frozen.initialSelected, gateway.SelectedRequest{}
	} else {
		frozen = freezeAttempts(request, route, plan, ep.Attempts, graph, hot, hotExpiresAtMS, images)
		if err := validateAdmissionFamilies(request.Protocol, graph, route, frozen); err != nil {
			return nil, "", err
		}
		start := route.ProviderID
		if err := filterLegacyCapabilities(request, graph, endpointID, &route, frozen, decision != "turn_continuation"); err != nil {
			return nil, "", err
		}
		// Choose each surviving candidate's one effective wire before the
		// thinking filter, credential preflight and any capacity wait. The
		// answer is frozen for this request and reapplied on every later send.
		wired, err := freezeCandidateWires(request, graph, endpointID, route.ModelID, frozen, route)
		if err != nil {
			return nil, "", err
		}
		route = wired
		if err := r.filterThinkingCapabilities(request, graph, endpointID, &route, frozen, decision != "turn_continuation", eligibility); err != nil {
			return nil, "", err
		}
		if route.ProviderID != start {
			// The admission credential belonged to the incapable start point.
			key, credentialOrder = "", 0
		}
		r.applyResponsesHistory(&request, frozen, graph, endpointID, binding, missing, route)
		selected, err = gateway.ValidateSelectedRequestResult(request, route)
		if err != nil {
			return nil, "", err
		}
	}
	// The same exact target's learned field evidence runs after its effective
	// body exists and before any credential, capacity or attempt row.
	selected, learnedRefusal := r.SelectEligibleSend(route, selected, eligibility)
	if learnedRefusal != nil {
		return nil, "", learnedRefusal
	}
	if frozen != nil {
		// Every later phase of this request, including a switch, retry or
		// resend, reuses this admission-time snapshot instead of rereading
		// evidence learned after the request was admitted.
		frozen.eligibility = eligibility
	}
	if !protocol.IsDecision(request.Protocol) {
		// Shrink affinity is frozen separately from hot. It is read only when
		// the existing scan reaches this exact target and blocks on a real
		// provider-concurrency reduction, so it never promotes or reorders.
		frozen.shrink = r.shrinkAffinityInfo(state, graph)
	}
	if key == "" {
		// Non-continuations and forced switches use the same bounded preflight
		// as continuations: decide the frozen route here, resolve its actual
		// credential outside DecisionRW and state.mu, then re-enter to confirm
		// the same view and route. The frozen view prevents a later publication
		// from changing this credential before the first real send.
		checked := findAdmissionCheck(checks, view, route, state, seq, false)
		if checked == nil {
			return nil, "", &admissionCredentialNeeded{view: view, state: state, seq: seq, route: route, current: admissionCurrent, preserveCurrent: true, images: images}
		}
		key, credentialOrder, err = checked.key, checked.order, checked.err
		r.recordAttemptCredential(route, err, credentialOrder)
		if err != nil {
			return nil, "", err
		}
	}
	var allocationRules map[string]string
	var allocationSources map[string][]routepolicy.Step
	var allocationOutsidePin bool
	if fixed == nil {
		allocationRules = allocationRuleIdentities(view, endpointID)
		if len(allocationRules) != 0 {
			// The flat plan omits allocation groups. Freeze their reachable
			// members now, before a lazy entry can observe another refresh.
			allocationSources = allocationPlanSources(planResult)
			if tree, err := graph.ExecutionTree(endpointID, receipt); err == nil && tree.HasAllocation {
				frozen.imageCapabilities.rememberAllocation(graph, route, tree)
				if pin, ok := loadCellPin(cell); frozen.unlimited && ok && !pinExpired(pin, receipt) && pin.Provider == route.ProviderID {
					_, _, found := allocationProviderOccurrence(tree.Items, route.ProviderID, false)
					allocationOutsidePin = !found
				}
			}
		}
	}
	id, err := r.newID()
	if err != nil {
		return nil, "", sessionErr(CodeInternal, "a local request id could not be generated")
	}
	receipt = receipt.UTC()
	created := receipt.UnixMilli()
	var decisionTrace *store.DecisionTrace
	if fixed == nil {
		if !missing {
			created = binding.CreatedAtMS
		}
		decisionTrace = r.captureDecision(admission, ep, route, current, binding, missing, planResult, receipt)
	}
	err = r.store.StartTurn(ctx, store.TurnStartInput{DecisionTrace: decisionTrace, ClientSession: clientSession, RequestID: id, Binding: store.TurnBinding{SessionHash: hash, EndpointID: endpointID, ProviderID: route.ProviderID, ModelID: route.ModelID, CreatedAtMS: created, LastActivityAtMS: receipt.UnixMilli()}, UpstreamModel: route.UpstreamModel, ConfigRevision: view.Revision(), TurnKind: request.TurnKind, Decision: decision, SelectionGeneration: current.Generation, StartedAtMS: receipt.UnixMilli()})
	if err != nil {
		return nil, "", sessionErr("store_unavailable", "turn persistence is unavailable")
	}
	observation := RuntimeObservation{SessionHMAC: hash, EndpointID: endpointID}
	if old := state.observation.Load(); old != nil {
		observation = copyRuntimeObservation(*old)
	}
	state.admitTurnSequence(seq)
	// A new head supersedes every pre-admission owner. The token is cleared
	// under the same state lock that publishes the new observation, so a clone
	// captured before this turn cannot attach its old wait afterwards.
	state.preOwner = ""
	observation.ProviderID = route.ProviderID
	observation.LastActivityMS = max(observation.LastActivityMS, receipt.UnixMilli())
	observation.Inflight++
	// A new turn owns the live observation. Any older request's allocation
	// facts remain durable history and must not keep live ownership.
	observation.AllocationRequestID = ""
	observation.Allocation = nil
	observation.AllocationModel = ""
	observation.AllocationReceivedAt = time.Time{}
	observation.AllocationGeneration = 0
	observation.AllocationPreAdmission = false
	observation.allocationVersion = 0
	state.observation.Store(&observation)
	// The actual target account counts are owned by AttemptLease: the frozen
	// start point may be skipped before any real send.
	r.runtime.logicalInflight.Add(1)
	frozen.initialKey, frozen.initialOrder = key, credentialOrder
	return &RequestSelection{CredentialOrder: credentialOrder, failover: frozen, frozenView: view, Route: route, ViewRevision: view.Revision(), ClientProtocol: request.Protocol, Current: current, SessionHMAC: hash, RequestID: id, TurnKind: request.TurnKind, Decision: decision, StartedAt: receipt, Seq: seq, Body: selected.Body, ClientBody: append(json.RawMessage(nil), request.Body...), ThinkingRequirement: selected.Thinking, ConversionLossy: selected.Lossy, ToolNames: selected.ToolNames, completed: new(atomic.Bool), state: state, cell: cell, allocationRules: allocationRules, allocationSources: allocationSources, allocationOutsidePin: allocationOutsidePin, managed: fixed != nil, eligibility: eligibility}, key, nil
}

// validateAdmissionFamilies checks the actual frozen start point and every
// deduplicated candidate that can support the admission's public model. No
// full provider scan, attempt truncation or skip authority is involved.
func validateAdmissionFamilies(sourceID protocol.ID, graph *configured.Graph, route configured.Route, frozen *failoverRequest) error {
	return validateAdmissionFamilyProviders(sourceID, graph, route.EndpointID, route.ModelID, frozen.candidates)
}

// validateAdmissionFamilyProviders is the shared read-only family comparison.
// Callers pass only the frozen candidates of the current round; deduplication
// is by provider and never widens the set to the full configuration.
func validateAdmissionFamilyProviders(sourceID protocol.ID, graph *configured.Graph, endpointID, modelID string, providers []string) error {
	source := sourceID
	if source == "" {
		source = protocol.OpenAIChat
	}
	sourceDescriptor, ok := protocol.Lookup(source)
	if !ok {
		return &gateway.Error{Code: gateway.CodeInvalidRequest, Detail: "the request protocol is not supported"}
	}
	seen := make(map[string]struct{}, len(providers))
	for _, provider := range providers {
		if _, duplicate := seen[provider]; duplicate {
			continue
		}
		seen[provider] = struct{}{}
		targetRoute, err := graph.RouteModel(endpointID, provider, modelID)
		if err != nil {
			return sessionErr("provider_not_in_endpoint", "the frozen target is unavailable")
		}
		targetID, ok := configured.ProtocolForAPI(targetRoute.API)
		if !ok {
			return sessionErr(CodeInternal, "the frozen target protocol is unavailable")
		}
		targetDescriptor, ok := protocol.Lookup(targetID)
		if !ok || targetDescriptor.Family != sourceDescriptor.Family {
			return &gateway.Error{Code: gateway.CodeUnsupportedFeature, Detail: "the frozen plan mixes conversation and decision protocols"}
		}
	}
	return nil
}

func (r *Router) End(sel *RequestSelection, activity time.Time, finishReason *string, failed bool) {
	if sel == nil || sel.completed == nil || !sel.completed.CompareAndSwap(false, true) {
		return
	}
	// End is a decision/registration operation: it joins the same read lock as
	// Begin and releases it before returning (no network, store or relay).
	r.runtime.DecisionRW.RLock()
	defer r.runtime.DecisionRW.RUnlock()
	// Claim ownership before changing either the frozen account count or the
	// observation. Even a duplicate End on a value copy cannot release a peer.
	r.runtime.logicalInflight.Add(-1)
	// A deleted/recreated link has a new state registry entry. Completion owns
	// the original state, never a lookup by a potentially reused link name.
	state := sel.state
	if state == nil {
		return
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	old := state.observation.Load()
	if old == nil {
		return
	}
	next := copyRuntimeObservation(*old)
	if next.Inflight > 0 {
		next.Inflight--
	}
	next.LastActivityMS = max(next.LastActivityMS, activity.UTC().UnixMilli())
	if sel.Seq > next.CompletedSeq && sel.Seq == state.nextSeq {
		provider, model := sel.Route.ProviderID, sel.Route.ModelID
		if actual := sel.failover.outcome.Load(); actual != nil {
			provider, model = actual.provider, actual.model
			next.ProviderID = provider
		}
		next.CompletedSeq, next.ResultAccount, next.Failed = sel.Seq, provider, failed
		next.ResultModel = model
		next.completedAtMS = activity.UTC().UnixMilli()
		next.FinishReason = nil
		if finishReason != nil {
			reason := *finishReason
			next.FinishReason = &reason
		}
	}
	state.observation.Store(&next)
}

func copyRuntimeObservation(v RuntimeObservation) RuntimeObservation {
	if v.inflightByAccount != nil {
		accounts := make(map[string]int64, len(v.inflightByAccount))
		for id, count := range v.inflightByAccount {
			accounts[id] = count
		}
		v.inflightByAccount = accounts
	}
	if v.FinishReason != nil {
		reason := *v.FinishReason
		v.FinishReason = &reason
	}
	if v.Allocation != nil {
		v.Allocation = cloneAllocationRecord(v.Allocation)
	}
	return v
}

func (r *Router) Observations() []RuntimeObservation {
	r.mapMu.Lock()
	out := make([]RuntimeObservation, 0, len(r.states))
	for _, state := range r.states {
		if v := state.observation.Load(); v != nil {
			out = append(out, copyRuntimeObservation(*v))
		}
	}
	r.mapMu.Unlock()
	sort.Slice(out, func(i, j int) bool {
		if out[i].SessionHMAC != out[j].SessionHMAC {
			return out[i].SessionHMAC < out[j].SessionHMAC
		}
		return out[i].EndpointID < out[j].EndpointID
	})
	return out
}

func (r *Router) FinishingSessions(endpointID, currentProvider string) map[string]int64 {
	out := make(map[string]int64)
	now := r.now()
	for _, observation := range r.Observations() {
		if observation.EndpointID != endpointID {
			continue
		}
		for account, count := range observation.inflightByAccount {
			if account != currentProvider && count > 0 {
				out[account]++
			}
		}
		if observation.ProviderID != currentProvider && observation.inflightByAccount[observation.ProviderID] == 0 && observation.finishing(now) {
			out[observation.ProviderID]++
		}
	}
	return out
}

func (r *Router) ResolveSelected(ctx context.Context, route configured.Route) (string, error) {
	key, _, err := r.resolveSelected(ctx, route)
	return key, err
}

func (r *Router) resolveSelected(ctx context.Context, route configured.Route) (string, uint64, error) {
	key, order, err := r.resolveOutsideAuthority(ctx, route)
	r.recordAttemptCredential(route, err, order)
	return key, order, err
}

func (r *Router) CredentialObservations() []ConfiguredCredentialObservation {
	providers := r.graph().Providers()
	out := make([]ConfiguredCredentialObservation, 0, len(providers))
	r.credMu.Lock()
	defer r.credMu.Unlock()
	for _, provider := range providers {
		record, ok := r.observedCredentials[provider.ID]
		if !ok {
			record.state = CredentialNotChecked
		}
		out = append(out, ConfiguredCredentialObservation{ProviderID: provider.ID, State: record.state, CheckedAt: record.checkedAt})
	}
	return out
}

// FrozenProvider returns the key-free specification captured by this admission.
// It remains valid when the runtime publishes a replacement view.
func (sel *RequestSelection) FrozenProvider(id string) (configured.ProviderSpec, bool) {
	if sel == nil || sel.frozenView == nil {
		return configured.ProviderSpec{}, false
	}
	return sel.frozenView.Graph().Provider(id)
}
