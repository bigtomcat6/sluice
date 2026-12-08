package session

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"sluice/internal/capacity"
	"sluice/internal/configured"
	"sluice/internal/gateway"
	"sluice/internal/protocol"
	"sluice/internal/routepolicy"
	"sluice/internal/store"
	"sluice/internal/upstream"
)

const (
	allocationScope           = "allocation"
	allocationScopeLegacy     = "legacy"
	allocationWaitCapacity    = "capacity"
	allocationWait429         = "upstream_429"
	allocationAdvanceHTTP     = "http_rejection"
	allocationAdvanceHealth   = "health_skip"
	allocationAdvanceCapacity = "capacity_skip"
	allocationOutsidePinKey   = "pin:outside_tree"
	// allocationAdvanceThinking is the local pre-send refusal of one exact
	// target. It consumes no attempt, health or capacity fact, but it must
	// advance the frozen cursor so a compatible later member can run.
	allocationAdvanceThinking = "thinking_skip"
)

// AllocationAdvance names the last real target that may no longer send. Only a
// complete classified HTTP rejection or a real health skip advances the frozen
// allocation cursor. capacity_skip is reserved for the no-send legacy prefix
// EntryAt bridge and thinking_skip is the typed local refusal; neither is a
// real upstream send.
type AllocationAdvance struct {
	Key   string
	Cause string
}

// allocationConflictError is the stable CAS-loss signal. The dispatcher must
// release its own capacity/health resources, re-read the winning durable state
// with RefreshAllocation and try again from the same frozen tree.
type allocationConflictError struct{ detail string }

func (e *allocationConflictError) Error() string { return "allocation_conflict: " + e.detail }
func (e *allocationConflictError) Unwrap() error { return store.ErrAllocationConflict }

func allocationConflict(format string, args ...any) error {
	return &allocationConflictError{detail: fmt.Sprintf(format, args...)}
}

// AllocationAdmission freezes the routing authorization of one request while
// the caller chooses a capacity leaf and resolves its credential. It is
// intentionally opaque: the tree, epochs and durable bindings stay behind the
// T14 methods, and no body or credential is retained beyond the frozen request.
type AllocationAdmission struct {
	// opMu serializes this admission's Commit/Refresh/End operations. It is
	// admission-local, so no session, decision, capacity or facts lock is held
	// across the store or credential boundary.
	opMu          sync.Mutex
	mu            sync.Mutex
	router        *Router
	endpointID    string
	sessionHash   string
	requestID     string
	request       gateway.ValidatedRequest
	receipt       time.Time
	view          *configured.View
	cell          *selectionCell
	current       store.EndpointSelection
	publicModel   string
	startRoute    configured.Route
	tree          routepolicy.ExecutionTree
	epochs        map[string]int64
	tokens        int64
	bindings      map[string]store.AllocationStep
	expectedHead  *string
	facts         *AllocationFacts
	preparedState *turnState
	reason        string
	committed     bool
	ended         bool
	// late is the existing-request Entry bridge. It never creates a request:
	// Commit calls EnterAllocationPath and returns the owning selection.
	late       bool
	selection  *RequestSelection
	actualPath *store.AllocationPath
	// entryReason is the durable reason of this entry transaction. A normal
	// HTTP fallback keeps http_failover; the no-send prefix skip records initial.
	entryReason string
	// continuation is the recorded live allocation path of this session. It
	// is only captured for a provider/public-model continuation whose head,
	// leaf and durable binding/epoch evidence still agree with this frozen
	// tree. It is never inferred from a provider ID or a group membership.
	continuation *allocationContinuation
	checkEntry   bool // Initial dispatcher admission must retain its source/head owner.
	// eligibility is this admission's single request-local learned-evidence
	// snapshot set, shared by admission, capacity wait, commit and dispatch.
	eligibility *EligibilityFence
	images      frozenImages
	// targetRefusals is immutable after construction and keeps refused targets
	// out of credential, capacity and attempt work.
	targetRefusals map[string]error
	thinkingFirst  *upstream.ThinkingUnsupportedError
	decisionOnly   error // typed terminal when every permitted leaf refuses the decision wire
}

type allocationContinuation struct {
	path     store.AllocationPath
	key      string
	provider string
	// head is the session head that owned this recorded path. A later head,
	// even with a coincidentally equal path, is not this admission's
	// continuation.
	head string
}

// AllocationFacts is the one request-local fact object shared by Prepare,
// Commit, Refresh and the later attempt/finalization producers. It carries no
// body, key or arbitrary provider text: only bounded durable facts and the one
// open local wait interval.
type AllocationFacts struct {
	mu           sync.Mutex
	endpointID   string
	sessionHash  string
	requestID    string
	sequence     int64
	state        string
	reason       string
	path         *store.AllocationPath
	attempts     []store.AllocationAttempt
	waits        []store.AllocationWait
	pendingWaits map[allocationWaitKey]store.AllocationWait
	waitKind     string
	waitAttempt  int64
	waitStart    time.Time
	waitState    string
	waitReason   string
	persisted    bool
	ended        bool
	finalizing   bool
	stateRef     *turnState
	// stateSeq/stateDone identify the existing RequestSelection that owns this
	// request's live observation. They are lifecycle metadata only; no body,
	// credential or selection value is retained here.
	stateSeq  uint64
	stateDone *atomic.Bool
	// entrySequence reserves the one sequence an EnterAllocationPath
	// transaction will persist. A concurrent Flush must not write that exact
	// version first with different content.
	entrySequence int64
	// model, receivedAt and generation are the frozen admission metadata this
	// request publishes with its live observation. They never come from the
	// current selection: a later pin/generation must not relabel this request.
	model        string
	receivedAt   time.Time
	generation   int64
	preAdmission bool
	// stateBase is the session nextSeq captured when this request became the
	// pre-admission owner. A clone taken before that baseline may not publish
	// after another head has been admitted.
	stateBase uint64
	// version orders every accepted local facts mutation. A snapshot captured
	// before a commit/adopt has a lower version and may never replace the
	// newer confirmed live observation at the same durable sequence.
	version uint64
	// unsent is the last durable attempt whose transaction committed but whose
	// post-store authorization check failed before any transport call. It is
	// reconciled into the terminal metadata so the request cannot wedge on an
	// attempt row the caller never received a lease for.
	unsent *store.AttemptOutcome
}

type allocationWaitKey struct {
	attempt int64
	kind    string
}

func (f *AllocationFacts) bumpLocked() {
	f.version++
}

// attachAdmissionMetadata records the frozen admission identity once. A request
// that enters allocation later still publishes its own public model, receipt
// and admission generation; these values never come from the current selection
// or a later pin. Existing metadata is never overwritten.
func (f *AllocationFacts) attachAdmissionMetadata(model string, received time.Time, generation int64) {
	if f == nil {
		return
	}
	f.mu.Lock()
	if f.model == "" {
		f.model = model
	}
	if f.receivedAt.IsZero() {
		f.receivedAt = received
	}
	if f.generation == 0 {
		f.generation = generation
	}
	f.mu.Unlock()
}

func (f *AllocationFacts) attachLive(state *turnState, seq uint64, done *atomic.Bool) {
	if f == nil {
		return
	}
	f.mu.Lock()
	if f.stateRef == nil {
		f.stateRef = state
	}
	if f.stateSeq == 0 {
		f.stateSeq = seq
		f.stateDone = done
	}
	f.mu.Unlock()
}

func newAllocationFacts(endpoint, hash, requestID string) *AllocationFacts {
	return &AllocationFacts{
		endpointID: endpoint, sessionHash: hash, requestID: requestID,
		sequence: 1, state: "unassigned", reason: "initial",
	}
}

// PrepareAllocation captures the request's immutable routing authorization:
// current view, public model, execution tree at receipt, selected start point
// and the frozen durable rule epochs. The durable binding/head read happens
// before the decision lock; the in-memory capture never performs I/O.
func (r *Router) PrepareAllocation(ctx context.Context, endpoint, hash string, request gateway.ValidatedRequest, receipt time.Time) (*AllocationAdmission, error) {
	return r.prepareAllocation(ctx, endpoint, hash, request, receipt, false)
}

// PrepareAllocationRequest verifies the actual initial entry before publishing
// pre-admission facts or handing a tree to the capacity selector.
func (r *Router) PrepareAllocationRequest(ctx context.Context, endpoint, hash string, request gateway.ValidatedRequest, receipt time.Time) (*AllocationAdmission, error) {
	return r.prepareAllocation(ctx, endpoint, hash, request, receipt, true)
}

func (r *Router) prepareAllocation(ctx context.Context, endpoint, hash string, request gateway.ValidatedRequest, receipt time.Time, checkEntry bool) (*AllocationAdmission, error) {
	for range 3 {
		admission, err := r.prepareAllocationOnce(ctx, endpoint, hash, request, receipt, checkEntry)
		if !errors.Is(err, errContinuationChanged) {
			return admission, err
		}
	}
	return nil, sessionErr(CodeRouteUnstable, "the continuation kept changing before admission")
}

func (r *Router) prepareAllocationOnce(ctx context.Context, endpoint, hash string, request gateway.ValidatedRequest, receipt time.Time, checkEntry bool) (*AllocationAdmission, error) {
	if r == nil || r.runtime == nil || r.store == nil {
		return nil, sessionErr(CodeInternal, "the router is unavailable")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := r.AllocationFence(); err != nil {
		return nil, err
	}
	var source *continuationRead
	var state store.AllocationState
	var err error
	if request.TurnKind == "continuation" {
		source, err = r.readContinuation(ctx, endpoint, hash, request, receipt, nil)
		if err == nil {
			defer r.release(source.owner)
			state = source.durable
		}
	} else {
		state, err = r.store.LoadAllocationState(ctx, hash, endpoint)
	}
	if err != nil {
		return nil, err
	}
	sessionBinding := store.TurnBinding{}
	missing := true
	if request.Protocol == protocol.OpenAIResponses {
		if source != nil {
			sessionBinding, missing = source.binding, source.missing
		} else {
			sessionBinding, err = r.store.LoadTurnBinding(ctx, hash, endpoint)
			missing = storeMissing(err)
			if err != nil && !missing {
				return nil, sessionErr("store_unavailable", "the session binding is unavailable")
			}
		}
	}
	bindings := make(map[string]store.AllocationStep, len(state.Bindings))
	for _, binding := range state.Bindings {
		bindings[binding.GroupID] = binding
	}

	r.runtime.DecisionRW.RLock()
	cell := r.selections[endpoint]
	if cell == nil {
		r.runtime.DecisionRW.RUnlock()
		return nil, sessionErr("endpoint_not_found", "endpoint is not configured")
	}
	if r.pendingCleanup[endpoint] {
		r.runtime.DecisionRW.RUnlock()
		return nil, sessionErr("store_unavailable", "link cleanup is unavailable")
	}
	view := r.runtime.Load()
	if view == nil || view.Graph() == nil {
		r.runtime.DecisionRW.RUnlock()
		return nil, sessionErr("endpoint_not_found", "endpoint is not configured")
	}
	graph := view.Graph()
	if source != nil && view != source.admission.view {
		r.runtime.DecisionRW.RUnlock()
		return nil, errContinuationChanged
	}
	ep, ok := graph.Endpoint(endpoint)
	if !ok {
		r.runtime.DecisionRW.RUnlock()
		return nil, sessionErr("endpoint_not_found", "endpoint is not configured")
	}
	current := cell.current.Load()
	if current == nil {
		r.runtime.DecisionRW.RUnlock()
		if len(ep.Upstreams) == 0 {
			return nil, sessionErr(CodeNoAccount, "no provider account is connected")
		}
		return nil, sessionErr("store_unavailable", "selection persistence is unavailable")
	}
	currentCopy := *current
	startRoute, err := graph.Route(endpoint, current.ProviderID)
	if err != nil {
		r.runtime.DecisionRW.RUnlock()
		return nil, sessionErr("provider_not_in_endpoint", "selected provider is not an endpoint upstream")
	}
	tree, err := graph.ExecutionTree(endpoint, receipt.UTC())
	if err != nil {
		r.runtime.DecisionRW.RUnlock()
		return nil, sessionErr(CodeConfigInvalid, "the execution tree is unavailable")
	}
	if !executionHasAllocation(tree) {
		r.runtime.DecisionRW.RUnlock()
		if checkEntry {
			return nil, sessionErr(CodeAllocationEntryChanged, "the request now enters the legacy plan")
		}
		return nil, sessionErr("allocation_unavailable", "the route has no allocation group")
	}
	if checkEntry && source == nil && !r.allocationStartsAtExecutionForRequestLocked(graph, endpoint, tree, request, receipt) {
		r.runtime.DecisionRW.RUnlock()
		return nil, sessionErr(CodeAllocationEntryChanged, "the request now enters the legacy plan")
	}
	epochs, err := r.frozenAllocationEpochs(endpoint, tree)
	r.runtime.DecisionRW.RUnlock()
	if err != nil {
		return nil, err
	}
	// The initial capacity wait fences the request's wire, not the provider's
	// preference. Select it from the frozen request and view before queueing.
	startRoute, err = selectRouteWire(nil, request, startRoute)
	if err != nil {
		return nil, err
	}
	// Attach the previous-turn binding, or this frozen start, before any leaf is
	// evaluated for fit. Every allocation transition reuses the admission copy.
	r.applyResponsesHistory(&request, nil, graph, endpoint, sessionBinding, missing, startRoute)
	id, err := r.newID()
	if err != nil {
		return nil, sessionErr(CodeInternal, "a local request id could not be generated")
	}
	tokens := estimateAdmissionTokens(r.sessionState(hash, endpoint), request.Body)
	images := make(frozenImages)
	images.remember(startRoute)
	images.rememberAllocation(graph, startRoute, tree)
	admission := &AllocationAdmission{
		router: r, endpointID: endpoint, sessionHash: hash, requestID: id,
		request: request, receipt: receipt.UTC(), view: view, cell: cell,
		current: currentCopy, publicModel: startRoute.ModelID, startRoute: startRoute,
		tree: tree, epochs: epochs, tokens: tokens, bindings: bindings,
		expectedHead: cloneString(state.HeadRequestID),
		checkEntry:   checkEntry,
		eligibility:  r.NewEligibilityFence(request.Protocol),
		images:       images,
	}
	admission.freezeTargetRefusals()
	admission.reason = admission.bindingReason()
	var boundDecisionRefusal error
	if source == nil {
		if err := admission.validateFrozenFamilies(""); err != nil {
			return nil, err
		}
		if err := admission.decisionOnly; err != nil {
			return nil, err
		}
	} else if route, err := graph.RouteModel(endpoint, source.binding.ProviderID, admission.publicModel); err == nil {
		// The live binding can be outside the active tree. Probe it before the
		// ownership check below; no codec work belongs under the session lock.
		boundDecisionRefusal = allocationDecisionTargetRefusal(request, route)
	}
	facts := newAllocationFacts(endpoint, hash, id)
	facts.reason = admission.reason
	admission.facts = facts
	prepared, err := r.acquire(turnKey{SessionHMAC: hash, EndpointID: endpoint}, receipt)
	if err != nil {
		return nil, err
	}
	r.runtime.DecisionRW.RLock()
	prepared.mu.Lock()
	var prepareErr error
	switch {
	case len(prepared.pending) > 0:
		prepareErr = sessionErr(CodeFinalizePending, "session terminal metadata is pending")
	case source != nil && !source.currentLocked(r, view, prepared):
		prepareErr = errContinuationChanged
	case source != nil:
		// The dispatcher hint may have gone stale while we prepared. Use one
		// continuation decision for entry, family validation and the frozen pick.
		entry, continuation := source.allocationEntryLocked(r, receipt)
		if checkEntry && !entry {
			prepareErr = sessionErr(CodeAllocationEntryChanged, "the request now enters the legacy plan")
		} else {
			provider := ""
			if continuation != nil {
				provider = continuation.provider
			}
			admission.continuation = continuation
			prepareErr = admission.validateFrozenFamilies(provider)
			if prepareErr == nil {
				prepareErr = admission.decisionOnly
				if continuation != nil {
					prepareErr = boundDecisionRefusal
				}
			}
		}
	}
	if prepareErr != nil {
		prepared.mu.Unlock()
		r.runtime.DecisionRW.RUnlock()
		r.release(prepared)
		return nil, prepareErr
	}
	if previous := prepared.preOwner; previous != "" && previous != id {
		// A newer admission supersedes the previous pre-admission owner.
		// Retire its live wait in the same locked section; its facts keep
		// their bounded copy but no longer own visibility.
		if old := prepared.observation.Load(); old != nil && old.AllocationRequestID == previous && old.AllocationPreAdmission {
			next := copyRuntimeObservation(*old)
			next.AllocationRequestID = ""
			next.Allocation = nil
			next.AllocationModel = ""
			next.AllocationReceivedAt = time.Time{}
			next.AllocationGeneration = 0
			next.AllocationPreAdmission = false
			next.allocationVersion = 0
			prepared.observation.Store(&next)
		}
		prepared.preOwner = ""
	}
	if prepared.preOwner == "" {
		prepared.preOwner = id
		prepared.preOwnerBase = prepared.nextSeq
	}
	base := prepared.preOwnerBase
	prepared.mu.Unlock()
	r.runtime.DecisionRW.RUnlock()
	admission.preparedState = prepared
	facts.stateRef = prepared
	facts.attachAdmissionMetadata(admission.publicModel, admission.receipt, admission.current.Generation)
	facts.mu.Lock()
	facts.preAdmission = true
	facts.stateBase = base
	facts.mu.Unlock()
	return admission, nil
}

// PrepareAllocationEntry bridges an already admitted request into allocation
// semantics after a legal frozen-cursor advance. It reuses the selection's
// request identity, facts, frozen view, attempt budget and deduplication set;
// it never re-routes a new request or pre-binds a branch that has not run.
func (r *Router) PrepareAllocationEntry(ctx context.Context, sel *RequestSelection) (*AllocationAdmission, error) {
	if r == nil || r.runtime == nil || r.store == nil {
		return nil, sessionErr(CodeInternal, "the router is unavailable")
	}
	if sel == nil || sel.failover == nil || sel.frozenView == nil || sel.state == nil || sel.completed == nil {
		return nil, sessionErr(CodeInternal, "the request selection is unavailable")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if sel.completed.Load() {
		return nil, sessionErr("allocation_request_terminal", "the request is already complete")
	}
	sel.state.mu.Lock()
	pending := len(sel.state.pending) > 0
	sel.state.mu.Unlock()
	if pending {
		return nil, sessionErr(CodeFinalizePending, "session terminal metadata is pending")
	}
	if err := r.AllocationFence(); err != nil {
		return nil, err
	}
	endpoint, hash, requestID := sel.Route.EndpointID, sel.SessionHMAC, sel.RequestID
	r.runtime.DecisionRW.RLock()
	if r.selections[endpoint] != sel.cell {
		r.runtime.DecisionRW.RUnlock()
		return nil, sessionErr(CodeConfigConflict, "endpoint was removed or replaced")
	}
	if r.pendingCleanup[endpoint] {
		r.runtime.DecisionRW.RUnlock()
		return nil, sessionErr("store_unavailable", "link cleanup is unavailable")
	}
	view := sel.frozenView
	graph := view.Graph()
	if graph == nil {
		r.runtime.DecisionRW.RUnlock()
		return nil, sessionErr(CodeConfigConflict, "the frozen configuration is unavailable")
	}
	tree, err := graph.ExecutionTree(endpoint, sel.StartedAt.UTC())
	if err != nil {
		r.runtime.DecisionRW.RUnlock()
		return nil, sessionErr(CodeConfigInvalid, "the execution tree is unavailable")
	}
	if !executionHasAllocation(tree) {
		r.runtime.DecisionRW.RUnlock()
		return nil, sessionErr("allocation_unavailable", "the route has no allocation group")
	}
	r.runtime.DecisionRW.RUnlock()

	state, err := r.store.LoadAllocationState(ctx, hash, endpoint)
	if err != nil {
		return nil, sessionErr("store_unavailable", "allocation state is unavailable")
	}
	if state.HeadRequestID == nil || *state.HeadRequestID != requestID {
		return nil, allocationConflict("the request is no longer the session head")
	}
	bindings := make(map[string]store.AllocationStep, len(state.Bindings))
	for _, binding := range state.Bindings {
		bindings[binding.GroupID] = binding
	}
	sel.failover.mu.Lock()
	next, original := sel.failover.next, sel.failover.original
	sel.failover.mu.Unlock()

	facts := sel.allocationFacts
	reentry := facts != nil && sel.allocation != nil
	if facts == nil {
		facts = newAllocationFacts(endpoint, hash, requestID)
	} else if facts.endpointID != endpoint || facts.sessionHash != hash || facts.requestID != requestID {
		return nil, sessionErr(CodeInternal, "the request facts do not match the selection")
	}
	// A later re-entry already owns this request's durable prefix in the
	// in-memory facts object, and every accepted attempt updates it. Re-reading
	// the full record and attempt history here would make a wide route
	// quadratic; only a first entry merges durable evidence. The entry
	// transaction still validates the attempt rows it touches.
	var durable *store.AllocationRecord
	var rows []store.AttemptRecord
	if reentry {
		if _, err := r.checkOwnedAllocationEntry(ctx, facts, next); err != nil {
			return nil, err
		}
	} else {
		durable, err = r.store.LoadAllocationRecord(ctx, requestID)
		if err != nil {
			return nil, allocationEntryEvidenceError(err)
		}
		rows, err = r.store.ReadAttempts(ctx, requestID)
		if err != nil {
			return nil, sessionErr("store_unavailable", "attempt evidence is unavailable")
		}
		if int64(len(rows)) != next {
			return nil, allocationConflict("the durable attempt prefix changed")
		}
	}
	frozenRules := sel.allocationRules
	if frozenRules == nil {
		// The immutable view predates the explicit capture; deriving from that
		// same frozen view is still admission-time evidence, never the current
		// graph. A material change will not match its fingerprint.
		frozenRules = allocationRuleIdentities(view, endpoint)
	}
	epochs, err := r.entryAllocationEpochs(endpoint, tree, frozenRules)
	if err != nil {
		return nil, err
	}
	if !reentry {
		if err := facts.mergeEntryEvidence(durable, rows); err != nil {
			return nil, err
		}
	}
	// The frozen admission identity is attached after the evidence merge and
	// before any live publication, so it is never taken from the current
	// selection. The existing facts lock already covered this section.
	facts.attachAdmissionMetadata(sel.Route.ModelID, sel.StartedAt, sel.Current.Generation)
	admission := &AllocationAdmission{
		router: r, endpointID: endpoint, sessionHash: hash, requestID: requestID,
		request: original, receipt: sel.StartedAt.UTC(), view: view, cell: sel.cell,
		current: sel.Current, publicModel: sel.Route.ModelID, startRoute: sel.Route,
		tree: tree, epochs: epochs, tokens: estimateAdmissionTokens(sel.state, original.Body),
		bindings: bindings, expectedHead: cloneString(&requestID),
		late: true, selection: sel, facts: facts, reason: "http_failover",
		eligibility: sel.Eligibility(),
		images:      sel.failover.imageCapabilities,
	}
	admission.freezeTargetRefusals()
	facts.mu.Lock()
	if facts.stateRef == nil {
		facts.stateRef = sel.state
	}
	if facts.stateSeq == 0 {
		facts.stateSeq = sel.Seq
		facts.stateDone = sel.completed
	}
	facts.mu.Unlock()
	sel.allocationFacts = facts
	if sel.allocation == nil {
		sel.allocation = newAllocationRun(tree, bindings, epochs, admission.publicModel, admission.tokens, nil, nil)
	} else {
		sel.allocation.refresh(tree, bindings, epochs, admission.publicModel, admission.tokens)
	}
	sel.allocation.setTargetRefusals(admission.targetRefusals)
	if len(rows) != 0 {
		provider := rows[len(rows)-1].Provider
		sel.allocation.seedLegacyCursor(provider, sel.allocationSources, sel.failover.candidates, sel.AllocationOutsidePinKey(provider) != "")
	}
	if err := admission.validateFrozenFamilies(""); err != nil {
		return nil, err
	}
	return admission, nil
}

// AllocationSourceKey names the frozen source occurrence of the current
// unsent legacy provider leaf. It never identifies an occurrence by provider
// ID alone and never reports a leaf that is already inside an allocation
// boundary. Without a cursor, only the admission-frozen first candidate can
// still be the current legacy entry.
func (sel *RequestSelection) AllocationSourceKey() (string, error) {
	if sel == nil || sel.failover == nil || sel.frozenView == nil || sel.frozenView.Graph() == nil {
		return "", sessionErr(CodeInternal, "the request selection is unavailable")
	}
	if sel.allocation != nil {
		sel.allocation.mu.Lock()
		if len(sel.allocation.cursor) != 0 {
			key, provider, ok := legacyCursorLeafLocked(sel.allocation)
			sel.allocation.mu.Unlock()
			if !ok || provider == "" {
				return "", sessionErr("allocation_not_entered", "the current target is not a legacy provider leaf")
			}
			return key, nil
		}
		sel.allocation.mu.Unlock()
	}
	sel.failover.mu.Lock()
	candidates := append([]string(nil), sel.failover.candidates...)
	sel.failover.mu.Unlock()
	if len(candidates) == 0 {
		return "", sessionErr("allocation_provenance_unavailable", "the frozen candidate order is unavailable")
	}
	provider := candidates[0]
	source, ok := sel.allocationSources[provider]
	if !ok {
		return "", sessionErr("allocation_provenance_unavailable", "the frozen legacy entry has no recorded source occurrence")
	}
	tree, err := sel.frozenView.Graph().ExecutionTree(sel.Route.EndpointID, sel.StartedAt.UTC())
	if err != nil {
		return "", sessionErr(CodeConfigInvalid, "the execution tree is unavailable")
	}
	key := allocationSourceKey(source)
	index := allocationTreeIndex(tree)
	node, ok := index[key]
	if !ok || node.Kind != routepolicy.ExecutionKindProvider || node.Card.Provider != provider {
		return "", sessionErr("allocation_provenance_unavailable", "the frozen legacy entry does not match its source occurrence")
	}
	if found, inside := allocationOccurrenceInside(tree.Items, key); !found || inside {
		return "", sessionErr("allocation_not_entered", "the current target is inside allocation scope")
	}
	return key, nil
}

// legacyCursorLeafLocked returns the provider occurrence the cursor currently
// names. A cursor carrying any allocation ancestor is not a legacy leaf even
// when its last node is a provider.
func legacyCursorLeafLocked(run *allocationRun) (string, string, bool) {
	if run == nil || len(run.cursor) == 0 {
		return "", "", false
	}
	for _, key := range run.cursor {
		if key == "" {
			continue
		}
		node, ok := run.index[key]
		if !ok || node.Kind == routepolicy.KindAllocation {
			return "", "", false
		}
	}
	key := run.cursor[len(run.cursor)-1]
	node, ok := run.index[key]
	if !ok || node.Kind != routepolicy.ExecutionKindProvider || node.Card.Provider == "" {
		return "", "", false
	}
	return key, node.Card.Provider, true
}

// allocationOccurrenceInside reports whether the exact occurrence key has an
// allocation ancestor. The key itself is never treated as an ancestor.
func allocationOccurrenceInside(items []routepolicy.ExecutionNode, key string) (found, inside bool) {
	var walk func(node routepolicy.ExecutionNode, under bool) bool
	walk = func(node routepolicy.ExecutionNode, under bool) bool {
		if node.Key == key {
			found, inside = true, under
			return true
		}
		childUnder := under || node.Kind == routepolicy.KindAllocation
		for _, child := range node.Children {
			if walk(child, childUnder) {
				return true
			}
		}
		return false
	}
	for _, item := range items {
		if walk(item, false) {
			break
		}
	}
	return found, inside
}

// allocationNodePath returns one frozen node's cursor path. Multi-item trees
// keep the synthetic root key so the path matches the capacity wrapper.
func allocationNodePath(tree routepolicy.ExecutionTree, key string) ([]string, bool) {
	var walk func(node routepolicy.ExecutionNode, prefix []string) ([]string, bool)
	walk = func(node routepolicy.ExecutionNode, prefix []string) ([]string, bool) {
		path := append(append([]string(nil), prefix...), node.Key)
		if node.Key == key {
			return path, true
		}
		for _, child := range node.Children {
			if found, ok := walk(child, path); ok {
				return found, true
			}
		}
		return nil, false
	}
	prefix := []string(nil)
	if len(tree.Items) > 1 {
		prefix = []string{""}
	}
	for _, item := range tree.Items {
		if found, ok := walk(item, prefix); ok {
			return found, true
		}
	}
	return nil, false
}

// legacyPrefixPaths proves the frozen candidate order up to the skipped leaf
// and returns each legacy occurrence path for order seeding. It never marks a
// provider attempted and never treats a member inside allocation as legacy.
func (run *allocationRun) legacyPrefixPaths(candidates []string, sources map[string][]routepolicy.Step, wantKey string) ([][]string, []string, error) {
	paths := make([][]string, 0, len(candidates))
	var entry []string
	for _, provider := range candidates {
		source, ok := sources[provider]
		if !ok {
			return nil, nil, sessionErr("allocation_provenance_unavailable", "a frozen legacy candidate has no recorded source occurrence")
		}
		key := allocationSourceKey(source)
		node, ok := run.index[key]
		if !ok || node.Kind != routepolicy.ExecutionKindProvider || node.Card.Provider != provider {
			return nil, nil, sessionErr("allocation_provenance_unavailable", "a frozen legacy candidate does not match its source occurrence")
		}
		path, ok := run.paths[key]
		if !ok {
			return nil, nil, sessionErr("allocation_provenance_unavailable", "a frozen legacy candidate has no execution path")
		}
		if _, inside := allocationOccurrenceInside(run.tree.Items, key); inside {
			return nil, nil, sessionErr("allocation_provenance_unavailable", "a frozen legacy candidate is inside allocation scope")
		}
		paths = append(paths, append([]string(nil), path...))
		if key == wantKey {
			entry = append([]string(nil), path...)
			break
		}
	}
	if len(entry) == 0 {
		return nil, nil, sessionErr("allocation_advance_invalid", "the allocation prefix skip is not the current candidate")
	}
	return paths, entry, nil
}

// PrepareAllocationEntryAt consumes exactly one real no-send health or capacity
// skip of the current legacy provider leaf. It advances only the frozen cursor,
// returns the next entry and its ancestor wrapper, and attaches the same
// request facts without a store write, new head, binding or send budget.
func (r *Router) PrepareAllocationEntryAt(ctx context.Context, sel *RequestSelection, step AllocationAdvance) (*AllocationAdmission, capacity.SelectNode, error) {
	if r == nil || r.runtime == nil || r.store == nil {
		return nil, capacity.SelectNode{}, sessionErr(CodeInternal, "the router is unavailable")
	}
	if sel == nil || sel.failover == nil || sel.frozenView == nil || sel.state == nil || sel.completed == nil {
		return nil, capacity.SelectNode{}, sessionErr(CodeInternal, "the request selection is unavailable")
	}
	if step.Cause != allocationAdvanceHealth && step.Cause != allocationAdvanceCapacity {
		return nil, capacity.SelectNode{}, sessionErr("allocation_advance_invalid", "the allocation prefix skip cause is not legal")
	}
	if step.Key == "" {
		return nil, capacity.SelectNode{}, sessionErr("allocation_advance_invalid", "the allocation prefix skip key is unavailable")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, capacity.SelectNode{}, err
	}
	if sel.completed.Load() {
		return nil, capacity.SelectNode{}, sessionErr("allocation_request_terminal", "the request is already complete")
	}
	sel.state.mu.Lock()
	pending := len(sel.state.pending) > 0
	sel.state.mu.Unlock()
	if pending {
		return nil, capacity.SelectNode{}, sessionErr(CodeFinalizePending, "session terminal metadata is pending")
	}
	if err := r.AllocationFence(); err != nil {
		return nil, capacity.SelectNode{}, err
	}
	endpoint, hash, requestID := sel.Route.EndpointID, sel.SessionHMAC, sel.RequestID
	r.runtime.DecisionRW.RLock()
	if r.selections[endpoint] != sel.cell {
		r.runtime.DecisionRW.RUnlock()
		return nil, capacity.SelectNode{}, sessionErr(CodeConfigConflict, "endpoint was removed or replaced")
	}
	if r.pendingCleanup[endpoint] {
		r.runtime.DecisionRW.RUnlock()
		return nil, capacity.SelectNode{}, sessionErr("store_unavailable", "link cleanup is unavailable")
	}
	view := sel.frozenView
	graph := view.Graph()
	if graph == nil {
		r.runtime.DecisionRW.RUnlock()
		return nil, capacity.SelectNode{}, sessionErr(CodeConfigConflict, "the frozen configuration is unavailable")
	}
	tree, err := graph.ExecutionTree(endpoint, sel.StartedAt.UTC())
	if err != nil {
		r.runtime.DecisionRW.RUnlock()
		return nil, capacity.SelectNode{}, sessionErr(CodeConfigInvalid, "the execution tree is unavailable")
	}
	if !executionHasAllocation(tree) {
		r.runtime.DecisionRW.RUnlock()
		return nil, capacity.SelectNode{}, sessionErr("allocation_unavailable", "the route has no allocation group")
	}
	r.runtime.DecisionRW.RUnlock()

	outsidePin := step.Key == allocationOutsidePinKey
	var key, provider string
	var run *allocationRun
	var entryPath []string
	var noCursor bool
	if outsidePin {
		// The admission-frozen start point has no tree occurrence. Its verified
		// no-send skip enters the first frozen entry without inventing a path,
		// an attempt or a provider occurrence.
		if !sel.allocationOutsidePin || sel.Route.ProviderID == "" {
			return nil, capacity.SelectNode{}, sessionErr("allocation_advance_invalid", "the allocation prefix skip is not the current source occurrence")
		}
		key, provider = allocationOutsidePinKey, sel.Route.ProviderID
		run = sel.allocation
		noCursor = run == nil || len(run.cursor) == 0
	} else {
		key, provider, run, entryPath, noCursor, err = sel.legacyEntryOccurrence(tree)
		if err != nil {
			return nil, capacity.SelectNode{}, err
		}
		if key != step.Key {
			return nil, capacity.SelectNode{}, sessionErr("allocation_advance_invalid", "the allocation prefix skip is not the current source occurrence")
		}
	}
	sel.failover.mu.Lock()
	if sel.failover.started[provider] {
		sel.failover.mu.Unlock()
		return nil, capacity.SelectNode{}, sessionErr("allocation_advance_invalid", "the prefix provider already started an attempt")
	}
	next, limit := sel.failover.next, sel.failover.limit
	original := sel.failover.original
	candidates := append([]string(nil), sel.failover.candidates...)
	sel.failover.mu.Unlock()
	if outsidePin && next != 0 {
		return nil, capacity.SelectNode{}, sessionErr("allocation_advance_invalid", "the outside pin already has a durable attempt")
	}
	if next >= limit {
		return nil, capacity.SelectNode{}, sessionErr("allocation_advance_invalid", "the real send budget is exhausted")
	}

	state, err := r.store.LoadAllocationState(ctx, hash, endpoint)
	if err != nil {
		return nil, capacity.SelectNode{}, sessionErr("store_unavailable", "allocation state is unavailable")
	}
	if state.HeadRequestID == nil || *state.HeadRequestID != requestID {
		return nil, capacity.SelectNode{}, allocationConflict("the request is no longer the session head")
	}
	bindings := make(map[string]store.AllocationStep, len(state.Bindings))
	for _, binding := range state.Bindings {
		bindings[binding.GroupID] = binding
	}
	frozenRules := sel.allocationRules
	if frozenRules == nil {
		frozenRules = allocationRuleIdentities(view, endpoint)
	}
	epochs, err := r.entryAllocationEpochs(endpoint, tree, frozenRules)
	if err != nil {
		return nil, capacity.SelectNode{}, err
	}

	facts := sel.allocationFacts
	reentry := facts != nil && run != nil
	if facts == nil {
		facts = newAllocationFacts(endpoint, hash, requestID)
	} else if facts.endpointID != endpoint || facts.sessionHash != hash || facts.requestID != requestID {
		return nil, capacity.SelectNode{}, sessionErr(CodeInternal, "the request facts do not match the selection")
	}
	admission := &AllocationAdmission{
		router: r, endpointID: endpoint, sessionHash: hash, requestID: requestID,
		request: original, receipt: sel.StartedAt.UTC(), view: view, cell: sel.cell,
		current: sel.Current, publicModel: sel.Route.ModelID, startRoute: sel.Route,
		tree: tree, epochs: epochs, tokens: estimateAdmissionTokens(sel.state, original.Body),
		bindings: bindings, expectedHead: cloneString(&requestID),
		late: true, selection: sel, facts: facts, reason: "initial", entryReason: "initial",
		eligibility: sel.Eligibility(),
		images:      sel.failover.imageCapabilities,
	}
	admission.freezeTargetRefusals()
	previousRun := run
	preparedRun := newAllocationRun(tree, bindings, epochs, sel.Route.ModelID, estimateAdmissionTokens(sel.state, original.Body), nil, nil)
	preparedRun.setTargetRefusals(admission.targetRefusals)
	if run == nil {
		run = preparedRun
	} else {
		run.setTargetRefusals(admission.targetRefusals)
	}
	var legacyPaths [][]string
	if noCursor && !outsidePin {
		legacyPaths, entryPath, err = preparedRun.legacyPrefixPaths(candidates, sel.allocationSources, key)
		if err != nil {
			return nil, capacity.SelectNode{}, err
		}
	}
	var seed *AllocationFacts
	var version uint64
	if reentry {
		version, err = r.checkOwnedAllocationEntry(ctx, facts, next)
		if err != nil {
			return nil, capacity.SelectNode{}, err
		}
	} else {
		durable, err := r.store.LoadAllocationRecord(ctx, requestID)
		if err != nil {
			return nil, capacity.SelectNode{}, allocationEntryEvidenceError(err)
		}
		rows, err := r.store.ReadAttempts(ctx, requestID)
		if err != nil {
			return nil, capacity.SelectNode{}, sessionErr("store_unavailable", "attempt evidence is unavailable")
		}
		if int64(len(rows)) != next {
			return nil, capacity.SelectNode{}, allocationConflict("the durable attempt prefix changed")
		}
		for _, row := range rows {
			if row.Provider == provider {
				return nil, capacity.SelectNode{}, sessionErr("allocation_advance_invalid", "the prefix provider already has an attempt row")
			}
		}
		seed, version, err = facts.seedEntryEvidence(durable, rows)
		if err != nil {
			return nil, capacity.SelectNode{}, err
		}
	}
	// Attach the frozen admission identity only after the existing
	// seedEntryEvidence barrier, keeping the original post-read ownership test
	// ordering intact. No live publication precedes this point.
	facts.attachAdmissionMetadata(sel.Route.ModelID, sel.StartedAt, sel.Current.Generation)

	node, err := func() (capacity.SelectNode, error) {
		// Match BeginAttempt's plan-before-authority order. Waiting on facts
		// must not hold the decision/session locks needed by Begin, End or publish.
		sel.failover.mu.Lock()
		defer sel.failover.mu.Unlock()
		facts.mu.Lock()
		defer facts.mu.Unlock()
		r.runtime.DecisionRW.RLock()
		defer r.runtime.DecisionRW.RUnlock()
		sel.state.mu.Lock()
		defer sel.state.mu.Unlock()
		if err := ctx.Err(); err != nil {
			return capacity.SelectNode{}, err
		}
		if !r.attemptAllowedLocked(sel) || r.pendingCleanup[endpoint] || !r.attemptTargetAllowedLocked(sel, provider) {
			return capacity.SelectNode{}, sessionErr(CodeConfigConflict, "the frozen prefix ownership changed")
		}
		if len(sel.state.pending) > 0 {
			return capacity.SelectNode{}, sessionErr(CodeFinalizePending, "session terminal metadata is pending")
		}
		// A reserved allocation turn can already be publishing a durable head
		// before admitTurnSequence runs. Never use the old read through that gap.
		if sel.Seq != sel.state.nextSeq || sel.Seq != sel.state.reservedSeq {
			return capacity.SelectNode{}, allocationConflict("the request no longer owns the session head")
		}
		currentEpochs, err := r.entryAllocationEpochs(endpoint, tree, frozenRules)
		if err != nil {
			return capacity.SelectNode{}, err
		}
		if !maps.Equal(currentEpochs, epochs) {
			return capacity.SelectNode{}, allocationConflict("the allocation epochs changed during entry")
		}
		if facts.ended || facts.finalizing {
			return capacity.SelectNode{}, sessionErr("allocation_facts_closed", "allocation facts are closed")
		}
		if facts.version != version || sel.allocation != previousRun || sel.allocationFacts != nil && sel.allocationFacts != facts ||
			facts.stateRef != nil && facts.stateRef != sel.state || facts.stateSeq != 0 && facts.stateSeq != sel.Seq ||
			facts.stateDone != nil && facts.stateDone != sel.completed {
			return capacity.SelectNode{}, allocationConflict("the request entry evidence changed")
		}
		node, consumed, err := consumeLegacyPrefixSkip(sel, run, preparedRun, key, provider, step.Cause, noCursor, outsidePin, legacyPaths, entryPath, next, limit)
		if consumed {
			// The prepared seed is only data. Adoption and cursor consumption
			// share this short ownership fence, with no I/O or external callback.
			if seed != nil {
				facts.sequence, facts.state, facts.reason = seed.sequence, seed.state, seed.reason
				facts.path, facts.attempts, facts.waits = seed.path, seed.attempts, seed.waits
				facts.pendingWaits = seed.pendingWaits
				facts.persisted, facts.version = seed.persisted, seed.version
			} else {
				facts.bumpLocked()
			}
			facts.stateRef, facts.stateSeq, facts.stateDone = sel.state, sel.Seq, sel.completed
			sel.allocation, sel.allocationFacts = run, facts
		}
		return node, err
	}()
	if err != nil {
		return nil, capacity.SelectNode{}, err
	}
	if !allocationCursorInside(run) {
		return nil, node, nil
	}
	if err := admission.validateFrozenFamilies(""); err != nil {
		return nil, capacity.SelectNode{}, err
	}
	return admission, node, nil
}

// legacyEntryOccurrence resolves the exact legacy leaf this skip may consume.
// The zero-cursor form uses the admission-frozen first candidate and its plan
// source; it never scans current configuration or a provider ID.
func (sel *RequestSelection) legacyEntryOccurrence(tree routepolicy.ExecutionTree) (key, provider string, run *allocationRun, entryPath []string, noCursor bool, err error) {
	run = sel.allocation
	if run != nil {
		run.mu.Lock()
		if len(run.cursor) != 0 {
			key, provider, ok := legacyCursorLeafLocked(run)
			entryPath = append([]string(nil), run.cursor...)
			run.mu.Unlock()
			if !ok || provider == "" {
				return "", "", run, nil, false, sessionErr("allocation_not_entered", "the current target is not a legacy provider leaf")
			}
			return key, provider, run, entryPath, false, nil
		}
		run.mu.Unlock()
	}
	sel.failover.mu.Lock()
	candidates := append([]string(nil), sel.failover.candidates...)
	sel.failover.mu.Unlock()
	if len(candidates) == 0 {
		return "", "", run, nil, true, sessionErr("allocation_provenance_unavailable", "the frozen candidate order is unavailable")
	}
	provider = candidates[0]
	source, ok := sel.allocationSources[provider]
	if !ok {
		return "", "", run, nil, true, sessionErr("allocation_provenance_unavailable", "the frozen legacy entry has no recorded source occurrence")
	}
	key = allocationSourceKey(source)
	index := allocationTreeIndex(tree)
	node, ok := index[key]
	if !ok || node.Kind != routepolicy.ExecutionKindProvider || node.Card.Provider != provider {
		return "", "", run, nil, true, sessionErr("allocation_provenance_unavailable", "the frozen legacy entry does not match its source occurrence")
	}
	if _, inside := allocationOccurrenceInside(tree.Items, key); inside {
		return "", "", run, nil, true, sessionErr("allocation_not_entered", "the current target is inside allocation scope")
	}
	path, ok := allocationNodePath(tree, key)
	if !ok {
		return "", "", run, nil, true, sessionErr("allocation_provenance_unavailable", "the frozen legacy entry has no execution path")
	}
	return key, provider, run, path, true, nil
}

// consumeLegacyPrefixSkip advances the cursor once under short locks. The
// caller holds the request plan, facts, decision and session ownership fence;
// a nextLocked failure still seals the occurrence and leaves the cursor on it.
// An outside-pin skip has no source occurrence: it enters the first frozen
// entry without marking the pin attempted or inventing a durable path.
func consumeLegacyPrefixSkip(sel *RequestSelection, run, prepared *allocationRun, key, provider, cause string, noCursor, outsidePin bool, legacyPaths [][]string, entryPath []string, next, limit int64) (capacity.SelectNode, bool, error) {
	if sel.failover.started[provider] || sel.failover.next != next || sel.failover.next >= limit {
		return capacity.SelectNode{}, false, sessionErr("allocation_advance_invalid", "the allocation prefix skip is no longer current")
	}
	run.mu.Lock()
	defer run.mu.Unlock()
	if outsidePin {
		if run.actual != nil || len(run.cursor) != 0 {
			return capacity.SelectNode{}, false, allocationConflict("the outside pin already entered the frozen tree")
		}
	} else if noCursor {
		if len(run.cursor) != 0 {
			return capacity.SelectNode{}, false, allocationConflict("the frozen legacy cursor changed")
		}
	} else if len(run.cursor) == 0 || run.cursor[len(run.cursor)-1] != key {
		return capacity.SelectNode{}, false, sessionErr("allocation_advance_invalid", "the allocation prefix skip is not the current source occurrence")
	}
	if run.consumed[key] {
		return capacity.SelectNode{}, false, sessionErr("allocation_advance_invalid", "the allocation prefix skip was already consumed")
	}
	// The tree/index are admission-frozen; only the just-read binding evidence
	// and estimate need adoption. Invalid skips must not refresh even these.
	run.bindings, run.epochs, run.tokens = prepared.bindings, prepared.epochs, prepared.tokens
	if outsidePin {
		run.consumed[key] = true
		run.lastCause = cause
		node, cursor, ok := run.firstEntryLocked()
		if !ok {
			return capacity.SelectNode{}, false, sessionErr("allocation_candidates_exhausted", "the frozen allocation fallback is exhausted")
		}
		run.cursor = append([]string(nil), cursor...)
		return node, true, nil
	}
	if noCursor {
		run.cursor = append([]string(nil), entryPath...)
		run.seedLegacyOrdersLocked(legacyPaths)
		run.seedOrdersLocked()
	}
	run.consumed[key] = true
	run.lastCause = cause
	node, err := run.nextLocked()
	return node, true, err
}

func allocationCursorInside(run *allocationRun) bool {
	if run == nil {
		return false
	}
	run.mu.Lock()
	defer run.mu.Unlock()
	for _, key := range run.cursor {
		if key == "" {
			continue
		}
		if node, ok := run.index[key]; ok && node.Kind == routepolicy.KindAllocation {
			return true
		}
	}
	return false
}

func allocationEntryEvidenceError(err error) error {
	if errors.Is(err, store.ErrAllocationConflict) {
		return err
	}
	return sessionErr("store_unavailable", "allocation evidence is unavailable")
}

func (r *Router) checkOwnedAllocationEntry(ctx context.Context, facts *AllocationFacts, count int64) (uint64, error) {
	facts.mu.Lock()
	ownedCount, persisted, version := int64(len(facts.attempts)), facts.persisted, facts.version
	var last store.AllocationAttempt
	if ownedCount > 0 {
		last = facts.attempts[ownedCount-1]
	}
	facts.mu.Unlock()
	if ownedCount != count {
		return 0, allocationConflict("the durable attempt prefix changed")
	}
	if err := r.store.CheckAllocationEntryPrefix(ctx, facts.requestID, count, last, persisted); err != nil {
		return 0, allocationEntryEvidenceError(err)
	}
	return version, nil
}

// seedEntryEvidence prepares a detached merge. Its version is data, not an
// ownership grant; EntryAt must recheck it and the head before adopting it.
func (f *AllocationFacts) seedEntryEvidence(record *store.AllocationRecord, rows []store.AttemptRecord) (*AllocationFacts, uint64, error) {
	f.mu.Lock()
	if f.ended || f.finalizing {
		f.mu.Unlock()
		return nil, 0, sessionErr("allocation_facts_closed", "allocation facts are closed")
	}
	copy := f.snapshotLocked()
	version, persisted := f.version, f.persisted
	pendingWaits := maps.Clone(f.pendingWaits)
	f.mu.Unlock()
	seed := &AllocationFacts{
		sequence: copy.Sequence, state: copy.State, reason: copy.Reason,
		path: copy.Path, attempts: copy.Attempts, waits: copy.Waits, pendingWaits: pendingWaits,
		persisted: persisted, version: version,
	}
	if err := seed.mergeEntryEvidence(record, rows); err != nil {
		return nil, 0, err
	}
	return seed, version, nil
}

// mergeEntryEvidence merges only durable request facts into this request's one
// fact object. A legacy attempt stays legacy unless the request already has a
// durable allocation record carrying the exact per-attempt snapshot.
func (f *AllocationFacts) mergeEntryEvidence(record *store.AllocationRecord, rows []store.AttemptRecord) error {
	if f == nil {
		return sessionErr(CodeInternal, "allocation facts are unavailable")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.ended || f.finalizing {
		return sessionErr("allocation_facts_closed", "allocation facts are closed")
	}
	if record != nil {
		f.acknowledgeWaitsLocked(record.Waits)
		f.mergeEntryWaitsLocked(record.Waits)
		if f.path == nil && record.Path != nil {
			path := cloneAllocationPath(*record.Path)
			f.path = &path
		}
		if f.sequence < record.Sequence {
			f.sequence = record.Sequence
			f.state = record.State
			f.reason = record.Reason
		}
		f.persisted = true
	}
	known := make(map[int64]store.AllocationAttempt, len(f.attempts))
	for _, attempt := range f.attempts {
		known[attempt.Number] = attempt
	}
	if len(rows) > store.MaxAttempts {
		return allocationConflict("the durable attempt prefix is too large")
	}
	for i := range rows {
		number := int64(i + 1)
		if _, ok := known[number]; ok {
			continue
		}
		attempt := store.AllocationAttempt{Number: number, Scope: "legacy"}
		found := false
		if record != nil {
			for _, durableAttempt := range record.Attempts {
				if durableAttempt.Number == number {
					attempt, found = durableAttempt, true
					break
				}
			}
			// A real send is allocation-scoped only when the prior durable
			// observation already carries that exact attempt scope/path. This
			// entry must never invent allocation provenance for a legacy send,
			// so an allocation-scoped record without the per-attempt snapshot
			// is incomplete evidence.
			if !found && record.Scope == allocationScope {
				return allocationConflict("the allocation attempt evidence is incomplete")
			}
		}
		f.attempts = append(f.attempts, attempt)
	}
	sort.Slice(f.attempts, func(i, j int) bool { return f.attempts[i].Number < f.attempts[j].Number })
	for i, attempt := range f.attempts {
		if attempt.Number != int64(i+1) {
			return allocationConflict("the durable attempt prefix is not contiguous")
		}
	}
	f.bumpLocked()
	return nil
}

func (f *AllocationFacts) advanceForEntry(reason string) (*store.AllocationRecord, int64, error) {
	if f == nil {
		return nil, 0, sessionErr(CodeInternal, "allocation facts are unavailable")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.ended || f.finalizing {
		return nil, 0, sessionErr("allocation_facts_closed", "allocation facts are closed")
	}
	if f.waitKind != "" {
		return nil, 0, sessionErr("allocation_wait_active", "an allocation wait is still open")
	}
	if f.sequence == math.MaxInt64 {
		return nil, 0, sessionErr(CodeInternal, "allocation fact sequence is exhausted")
	}
	f.sequence++
	if reason != "" {
		f.reason = reason
	}
	f.bumpLocked()
	record := f.writeSnapshotLocked()
	// EnterAllocationPath derives the confirmed path from its CAS result. This
	// write never publishes ActualPath or repeats the durable attempt prefix.
	record.Path = nil
	f.entrySequence = f.sequence
	return &record, f.sequence, nil
}

func (f *AllocationFacts) cancelEntrySequence(sequence int64) {
	if f == nil {
		return
	}
	f.mu.Lock()
	if f.entrySequence == sequence {
		f.entrySequence = 0
	}
	f.mu.Unlock()
}

// adoptEntryObservation accepts the durable post-state only after the entry
// transaction succeeded. A newer local wait/send fact is never replaced by the
// older transaction snapshot.
func (f *AllocationFacts) adoptEntryObservation(record store.AllocationRecord, submitted ...store.AllocationWait) {
	if f == nil {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.acknowledgeWaitsLocked(submitted)
	f.acknowledgeWaitsLocked(record.Waits)
	f.mergeEntryWaitsLocked(record.Waits)
	if f.sequence > record.Sequence {
		if f.path == nil && record.Path != nil {
			path := cloneAllocationPath(*record.Path)
			f.path = &path
		}
		f.persisted = true
		f.entrySequence = 0
		f.bumpLocked()
		return
	}
	copied := cloneAllocationRecord(&record)
	f.sequence = record.Sequence
	f.state = record.State
	f.reason = record.Reason
	f.path = copied.Path
	if copied.Attempts != nil {
		f.attempts = copied.Attempts
	}
	f.persisted = true
	f.preAdmission = false
	f.entrySequence = 0
	f.bumpLocked()
}

func (f *AllocationFacts) mergeEntryWaitsLocked(waits []store.AllocationWait) {
	for _, wait := range waits {
		i := slices.IndexFunc(f.waits, func(prior store.AllocationWait) bool {
			return prior.Attempt == wait.Attempt && prior.Kind == wait.Kind
		})
		if i < 0 {
			f.waits = append(f.waits, wait)
		} else if wait.ElapsedMS > f.waits[i].ElapsedMS {
			f.waits[i].ElapsedMS = wait.ElapsedMS
		}
	}
}

func cloneString(in *string) *string {
	if in == nil {
		return nil
	}
	out := *in
	return &out
}

func (r *Router) sessionState(hash, endpoint string) *turnState {
	if r == nil {
		return nil
	}
	r.mapMu.Lock()
	state := r.states[turnKey{SessionHMAC: hash, EndpointID: endpoint}]
	r.mapMu.Unlock()
	return state
}

func estimateAdmissionTokens(state *turnState, body []byte) int64 {
	ratio := 0.25
	if state != nil {
		if bits := state.tokenRatio.Load(); bits != 0 {
			ratio = math.Float64frombits(bits)
		}
	}
	product := float64(len(body)) * ratio
	if product >= float64(math.MaxInt64) {
		return math.MaxInt64
	}
	tokens := int64(math.Ceil(product))
	if tokens < 1 {
		return 1
	}
	return tokens
}

func executionHasAllocation(tree routepolicy.ExecutionTree) bool {
	var walk func(routepolicy.ExecutionNode) bool
	walk = func(node routepolicy.ExecutionNode) bool {
		if node.Kind == routepolicy.KindAllocation {
			return true
		}
		for _, child := range node.Children {
			if walk(child) {
				return true
			}
		}
		return false
	}
	for _, item := range tree.Items {
		if walk(item) {
			return true
		}
	}
	return false
}

// allocationRuleIdentities captures the immutable view's allocation rule
// fingerprints for one endpoint. The fingerprint is the same structural
// identity the durable epoch journal uses, so a cosmetic publication keeps it
// while a material rule change cannot borrow an older tree's authorization.
func allocationRuleIdentities(view *configured.View, endpoint string) map[string]string {
	if view == nil || view.Graph() == nil {
		return nil
	}
	var identities map[string]string
	for _, rule := range view.Graph().AllocationRules() {
		if rule.EndpointID != endpoint {
			continue
		}
		if identities == nil {
			identities = make(map[string]string)
		}
		identities[rule.GroupID] = rule.Fingerprint
	}
	return identities
}

// entryAllocationEpochs resolves each frozen tree node to the current epoch only
// when that epoch still carries the rule identity captured at admission. It
// never pairs an old execution tree with a newer rule epoch.
func (r *Router) entryAllocationEpochs(endpoint string, tree routepolicy.ExecutionTree, frozen map[string]string) (map[string]int64, error) {
	state := r.allocationPublicationState()
	if state == nil || state.phase != AllocationPublicationReady {
		return nil, sessionErr(CodeAllocationPublicationUnavailable, "allocation publication is unavailable")
	}
	epochs := make(map[string]int64)
	var walk func(routepolicy.ExecutionNode) error
	walk = func(node routepolicy.ExecutionNode) error {
		if node.Kind == routepolicy.KindAllocation {
			fingerprint, ok := frozen[node.GroupID]
			if !ok {
				return sessionErr(CodeConfigConflict, "the allocation rule identity is unavailable")
			}
			epoch, ok := state.epochs[allocationEpochKey{endpointID: endpoint, groupID: node.GroupID}]
			if !ok || epoch.Fingerprint != fingerprint {
				return sessionErr(CodeConfigConflict, "the allocation rule identity changed")
			}
			epochs[node.GroupID] = epoch.Epoch
		}
		for _, child := range node.Children {
			if err := walk(child); err != nil {
				return err
			}
		}
		return nil
	}
	for _, item := range tree.Items {
		if err := walk(item); err != nil {
			return nil, err
		}
	}
	return epochs, nil
}

func (r *Router) frozenAllocationEpochs(endpoint string, tree routepolicy.ExecutionTree) (map[string]int64, error) {
	return allocationEpochs(r.allocationPublicationState(), endpoint, tree)
}

func allocationEpochs(state *allocationPublicationState, endpoint string, tree routepolicy.ExecutionTree) (map[string]int64, error) {
	if state == nil || state.phase != AllocationPublicationReady {
		return nil, sessionErr(CodeAllocationPublicationUnavailable, "allocation publication is unavailable")
	}
	epochs := make(map[string]int64)
	var walk func(routepolicy.ExecutionNode) error
	walk = func(node routepolicy.ExecutionNode) error {
		if node.Kind == routepolicy.KindAllocation {
			epoch, ok := state.epochs[allocationEpochKey{endpointID: endpoint, groupID: node.GroupID}]
			if !ok {
				return sessionErr(CodeAllocationPublicationUnavailable, "allocation epoch is unavailable")
			}
			epochs[node.GroupID] = epoch.Epoch
		}
		for _, child := range node.Children {
			if err := walk(child); err != nil {
				return err
			}
		}
		return nil
	}
	for _, item := range tree.Items {
		if err := walk(item); err != nil {
			return nil, err
		}
	}
	return epochs, nil
}

// liveTurnContinuation resolves the existing provider/public-model
// continuation rules without creating or rewriting a binding: continuation turn
// kind, the current binding, its bound route, the old cache TTL and the failed
// cached result. A missing route is a forced switch, not a live continuation.
func (r *Router) liveTurnContinuation(graph *configured.Graph, endpoint string, request gateway.ValidatedRequest, binding store.TurnBinding, state *turnState) bool {
	if graph == nil || request.TurnKind != "continuation" {
		return false
	}
	route, err := graph.RouteModel(endpoint, binding.ProviderID, binding.ModelID)
	if err != nil {
		return false
	}
	spec, ok := graph.Provider(route.ProviderID)
	if !ok {
		return false
	}
	// The old cache rule is the only TTL authority. A zero TTL or a wall-clock
	// instant beyond the boundary is not a live continuation; a negative delta
	// from a clock rollback stays inside the same comparison and is live.
	elapsed := r.now().UTC().UnixMilli() - binding.LastActivityAtMS
	if spec.CacheTTLSeconds == 0 || elapsed > int64(spec.CacheTTLSeconds)*1000 {
		return false
	}
	if state != nil {
		if observation := state.observation.Load(); observation != nil && observation.Failed &&
			observation.ResultAccount == binding.ProviderID && observation.ResultModel == binding.ModelID {
			return false
		}
	}
	return true
}

const CodeAllocationEntryChanged = "allocation_entry_changed"

// AllocationStartsAtExecutionForRequest reports the scope of the first eligible
// frozen source occurrence. A valid pin keeps the established entry rule.
func (r *Router) AllocationStartsAtExecutionForRequest(graph *configured.Graph, endpoint string, request gateway.ValidatedRequest, at time.Time) bool {
	if graph == nil {
		return false
	}
	tree, err := graph.ExecutionTree(endpoint, at)
	if err != nil {
		return false
	}
	r.runtime.DecisionRW.RLock()
	defer r.runtime.DecisionRW.RUnlock()
	return r.allocationStartsAtExecutionForRequestLocked(graph, endpoint, tree, request, at)
}

func (r *Router) allocationStartsAtExecutionForRequestLocked(graph *configured.Graph, endpoint string, tree routepolicy.ExecutionTree, request gateway.ValidatedRequest, at time.Time) bool {
	if !tree.HasAllocation {
		return false
	}
	// An instance allocation group belongs to the min/max instance plane and is
	// selected by freezeInstanceAttempts. Only a legacy allocation tree enters
	// the durable allocation admission path.
	if ep, ok := graph.Endpoint(endpoint); !ok || ep.SpecMode.Instance() {
		return false
	}
	cell := r.selections[endpoint]
	if cell == nil {
		return false
	}
	pinned, exists := loadCellPin(cell)
	hasPin := exists && pinned.Provider != "" && (pinned.ExpiresAt == nil || at.UTC().Before(*pinned.ExpiresAt))
	var blocked func(string) bool
	if !hasPin {
		blocked = func(provider string) bool {
			route, err := graph.Route(endpoint, provider)
			return err == nil && (allocationDecisionUsageBlocked(request, route) || r.allocationRouteThinkingRefusal(request, route) != nil)
		}
	}
	inside, ok := allocationFirstEntryOccurrence(tree.Items, false, blocked)
	if !ok && !hasPin {
		// With no survivor, keep the original owner of the terminal refusal.
		inside, ok = allocationFirstEntryOccurrence(tree.Items, false, nil)
	}
	if !ok || !inside || !hasPin {
		return ok && inside
	}
	pinnedInside, pinnedOutside, found := allocationProviderOccurrence(tree.Items, pinned.Provider, false)
	return found && !pinnedOutside && pinnedInside
}

func allocationFirstEntryOccurrence(nodes []routepolicy.ExecutionNode, underAllocation bool, blocked func(string) bool) (inside, found bool) {
	for _, node := range nodes {
		switch node.Kind {
		case routepolicy.ExecutionKindProvider:
			if blocked == nil || !blocked(node.Card.Provider) {
				return underAllocation, true
			}
		case routepolicy.KindAllocation, routepolicy.KindRules, routepolicy.KindFailover:
			if inside, found := allocationFirstEntryOccurrence(node.Children, underAllocation || node.Kind == routepolicy.KindAllocation, blocked); found {
				return inside, true
			}
		}
	}
	return false, false
}

func allocationProviderOccurrence(nodes []routepolicy.ExecutionNode, provider string, underAllocation bool) (inside, outside, found bool) {
	var walk func(routepolicy.ExecutionNode, bool)
	walk = func(node routepolicy.ExecutionNode, under bool) {
		switch node.Kind {
		case routepolicy.ExecutionKindProvider:
			if node.Card.Provider == provider {
				found = true
				if under {
					inside = true
				} else {
					outside = true
				}
			}
		case routepolicy.KindAllocation:
			under = true
		}
		for _, child := range node.Children {
			walk(child, under)
		}
	}
	for _, item := range nodes {
		walk(item, underAllocation)
	}
	return inside, outside, found
}

var errContinuationChanged = errors.New("continuation changed during read")

type continuationOrigin uint8

const (
	providerContinuation continuationOrigin = iota
	allocationPathContinuation
	invalidAllocationContinuation
)

// continuationRead is an optimistic, read-only source snapshot. The session
// reference survives I/O, but no decision/session lock does. Consumers must
// recheck its memory owners before using the durable head/path/revision proof.
type continuationRead struct {
	admission   *AllocationAdmission
	publication *allocationPublicationState
	owner       *turnState
	seq         uint64
	reserved    uint64
	observation *RuntimeObservation
	binding     store.TurnBinding
	missing     bool
	durable     store.AllocationState
}

func (r *Router) readContinuation(ctx context.Context, endpoint, hash string, request gateway.ValidatedRequest, at time.Time, view *configured.View) (*continuationRead, error) {
	owner, err := r.acquire(turnKey{SessionHMAC: hash, EndpointID: endpoint}, at)
	if err != nil {
		return nil, err
	}
	read := &continuationRead{owner: owner}
	ok := false
	defer func() {
		if !ok {
			r.release(owner)
		}
	}()
	owner.mu.Lock()
	if len(owner.pending) > 0 {
		owner.mu.Unlock()
		return nil, sessionErr(CodeFinalizePending, "session terminal metadata is pending")
	}
	read.seq, read.reserved, read.observation = owner.nextSeq, owner.reservedSeq, owner.observation.Load()
	owner.mu.Unlock()
	r.runtime.DecisionRW.RLock()
	if view == nil {
		view = r.runtime.Load()
	}
	read.publication = r.allocationPublicationState()
	r.runtime.DecisionRW.RUnlock()
	if view == nil || view.Graph() == nil {
		return nil, sessionErr("endpoint_not_found", "endpoint is not configured")
	}
	ep, exists := view.Graph().Endpoint(endpoint)
	if !exists {
		return nil, sessionErr("endpoint_not_found", "endpoint is not configured")
	}
	tree, err := view.Graph().ExecutionTree(endpoint, at.UTC())
	if err != nil {
		return nil, sessionErr(CodeConfigInvalid, "the execution tree is unavailable")
	}
	read.binding, err = r.store.LoadTurnBinding(ctx, hash, endpoint)
	read.missing = storeMissing(err)
	if err != nil && !read.missing {
		return nil, sessionErr("store_unavailable", "the session binding is unavailable")
	}
	read.durable, err = r.store.LoadAllocationState(ctx, hash, endpoint)
	if err != nil {
		return nil, sessionErr("store_unavailable", "allocation state is unavailable")
	}
	var epochs map[string]int64
	if read.durable.Continuation != nil {
		epochs, err = allocationEpochs(read.publication, endpoint, tree)
		if err != nil {
			return nil, err
		}
	}
	bindings := make(map[string]store.AllocationStep, len(read.durable.Bindings))
	for _, binding := range read.durable.Bindings {
		bindings[binding.GroupID] = binding
	}
	read.admission = &AllocationAdmission{view: view, endpointID: endpoint, sessionHash: hash, request: request,
		publicModel: ep.Model, tree: tree, epochs: epochs, bindings: bindings, preparedState: owner}
	// The admission-context probe is classification only. The real admission
	// validates the selected body later with its own charged reservation.
	read.admission.request.Limits.Hold = nil
	ok = true
	return read, nil
}

// The caller holds DecisionRW and owner.mu, in that order.
func (read *continuationRead) currentLocked(r *Router, view *configured.View, owner *turnState) bool {
	return read != nil && read.admission.view == view && r.runtime.Load() == view &&
		read.publication == r.allocationPublicationState() && read.owner == owner &&
		read.seq == owner.nextSeq && read.reserved == owner.reservedSeq && read.observation == owner.observation.Load() && len(owner.pending) == 0
}

func (r *Router) continuationSource(a *AllocationAdmission, state store.AllocationState, binding store.TurnBinding) (continuationOrigin, *allocationContinuation, bool) {
	live := r.liveTurnContinuation(a.view.Graph(), a.endpointID, a.request, binding, a.preparedState)
	if state.Continuation == nil {
		return providerContinuation, nil, live
	}
	provider, valid := a.validFrozenContinuation(*state.Continuation, a.bindings)
	if !valid || state.HeadRequestID == nil || provider != binding.ProviderID || binding.ModelID != a.publicModel {
		return invalidAllocationContinuation, nil, false
	}
	if !live {
		return allocationPathContinuation, nil, false
	}
	path := cloneAllocationPath(*state.Continuation)
	return allocationPathContinuation, &allocationContinuation{path: path, key: allocationSourceKey(path.Source), provider: provider, head: *state.HeadRequestID}, true
}

func (read *continuationRead) allocationEntryLocked(r *Router, at time.Time) (bool, *allocationContinuation) {
	a := read.admission
	_, continuation, live := r.continuationSource(a, read.durable, read.binding)
	if live {
		return continuation != nil, continuation
	}
	return r.allocationStartsAtExecutionForRequestLocked(a.view.Graph(), a.endpointID, a.tree, a.request, at), nil
}

// AllocationContinuationEntry reports the entry implied by a live
// provider/public-model continuation before allocation admission starts. A
// recorded allocation path keeps the continuation on that allocation path;
// a provider-only continuation returns a nil path with live=true and must stay
// on the legacy plan. Provider membership is never scanned to invent
// provenance, and this read creates no binding, ticket or request row.
func (r *Router) AllocationContinuationEntry(ctx context.Context, endpoint, hash string, request gateway.ValidatedRequest, at time.Time) (*store.AllocationPath, bool, error) {
	if r == nil || r.runtime == nil || r.store == nil {
		return nil, false, sessionErr(CodeInternal, "the router is unavailable")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	for range 3 {
		read, err := r.readContinuation(ctx, endpoint, hash, request, at, nil)
		if err != nil {
			return nil, false, err
		}
		r.runtime.DecisionRW.RLock()
		read.owner.mu.Lock()
		stable := read.currentLocked(r, read.admission.view, read.owner)
		_, continuation, live := r.continuationSource(read.admission, read.durable, read.binding)
		read.owner.mu.Unlock()
		r.runtime.DecisionRW.RUnlock()
		r.release(read.owner)
		if !stable {
			continue
		}
		if continuation != nil {
			return &continuation.path, live, nil
		}
		return nil, live, nil
	}
	return nil, false, sessionErr(CodeRouteUnstable, "the continuation kept changing before admission")
}

func equalAllocationPath(a, b *store.AllocationPath) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return slices.Equal(a.Source, b.Source) && slices.Equal(a.Nodes, b.Nodes)
}

// validFrozenContinuation rechecks a recorded path against this admission's
// frozen tree, epochs and the just-read durable bindings. It never scans a
// provider ID for a member: every node must name its exact occurrence.
func (a *AllocationAdmission) validFrozenContinuation(path store.AllocationPath, bindings map[string]store.AllocationStep) (string, bool) {
	if a == nil || a.view == nil || a.view.Graph() == nil || len(path.Nodes) == 0 || !allocationPathSourceMatchesNodes(path) {
		return "", false
	}
	provider, ok := allocationPathProvider(a.view.Graph(), a.endpointID, path)
	if !ok || provider == "" {
		return "", false
	}
	index := allocationTreeIndex(a.tree)
	for _, node := range path.Nodes {
		epoch, ok := a.epochs[node.GroupID]
		if !ok || epoch != node.RuleEpoch {
			return "", false
		}
		durable, ok := bindings[node.GroupID]
		if !ok || durable.Member != node.Member || durable.RuleEpoch != node.RuleEpoch ||
			durable.BindingRevision != node.BindingRevision {
			return "", false
		}
		occurrence, ok := index[node.NodeKey]
		if !ok || occurrence.Kind != routepolicy.KindAllocation || occurrence.GroupID != node.GroupID {
			return "", false
		}
	}
	if allocationSourceKey(path.Source) == "" {
		return "", false
	}
	return provider, true
}

func allocationTreeIndex(tree routepolicy.ExecutionTree) map[string]routepolicy.ExecutionNode {
	index := make(map[string]routepolicy.ExecutionNode)
	var walk func(routepolicy.ExecutionNode)
	walk = func(node routepolicy.ExecutionNode) {
		index[node.Key] = node
		for _, child := range node.Children {
			walk(child)
		}
	}
	for _, item := range tree.Items {
		walk(item)
	}
	return index
}

// allocationPathProvider resolves a recorded source through the declared
// groups while ignoring schedules and time. The result is the leaf provider
// that source actually reaches, or false when the source is not a complete
// structurally valid path. It never interprets a provider ID as a member.
func allocationPathProvider(graph *configured.Graph, endpoint string, path store.AllocationPath) (string, bool) {
	if graph == nil || len(path.Source) == 0 || len(path.Nodes) == 0 || path.Source[0].Kind != routepolicy.StepRoute {
		return "", false
	}
	ep, ok := graph.Endpoint(endpoint)
	if !ok {
		return "", false
	}
	routeIndex := path.Source[0].Index
	if routeIndex < 0 || routeIndex >= len(ep.Route) {
		return "", false
	}
	groups := make(map[string]*routepolicy.Group)
	for _, group := range graph.RoutePolicy().Policy().Groups {
		groups[group.ID] = &group
	}
	card := ep.Route[routeIndex]
	i := 1
	for {
		if card.Provider != "" {
			return card.Provider, i == len(path.Source)
		}
		if card.Group == "" || i >= len(path.Source) ||
			path.Source[i].Kind != routepolicy.StepGroup || path.Source[i].ID != card.Group {
			return "", false
		}
		group := groups[card.Group]
		if group == nil {
			return "", false
		}
		i++
		if i >= len(path.Source) {
			return "", false
		}
		switch group.Kind {
		case routepolicy.KindFailover, routepolicy.KindAllocation:
			if path.Source[i].Kind != routepolicy.StepMember || path.Source[i].Index < 0 ||
				path.Source[i].Index >= len(group.Members) {
				return "", false
			}
			card = group.Members[path.Source[i].Index]
			i++
		case routepolicy.KindRules:
			switch path.Source[i].Kind {
			case routepolicy.StepRule:
				idx := path.Source[i].Index
				if idx < 0 || idx >= len(group.Rules) {
					return "", false
				}
				card = group.Rules[idx].Then
			case routepolicy.StepElse:
				if group.Else == nil {
					return "", false
				}
				card = *group.Else
			default:
				return "", false
			}
			i++
		default:
			return "", false
		}
	}
}

// allocationPathSourceMatchesNodes proves every confirmed allocation node
// names the same occurrence as the source prefix and direct member. This is
// the store's persisted-path invariant without rebuilding a graph.
func allocationPathSourceMatchesNodes(path store.AllocationPath) bool {
	if len(path.Source) == 0 || path.Source[0].Kind != routepolicy.StepRoute {
		return false
	}
	for _, node := range path.Nodes {
		found := false
		for i, step := range path.Source {
			if step.Kind != routepolicy.StepGroup || step.ID != node.GroupID ||
				allocationSourceKey(path.Source[:i+1]) != node.NodeKey {
				continue
			}
			if found {
				return false
			}
			found = true
			if i+1 >= len(path.Source) || path.Source[i+1].Kind != routepolicy.StepMember {
				return false
			}
			switch node.Member.Kind {
			case "provider":
				if i+2 != len(path.Source) {
					return false
				}
			case "group":
				if i+2 >= len(path.Source) || path.Source[i+2].Kind != routepolicy.StepGroup ||
					path.Source[i+2].ID != node.Member.ID {
					return false
				}
			default:
				return false
			}
		}
		if !found {
			return false
		}
	}
	return true
}

func allocationCursorFromSource(source []routepolicy.Step) []string {
	var out []string
	for i, step := range source {
		if step.Kind == routepolicy.StepGroup || i == len(source)-1 {
			out = append(out, allocationSourceKey(source[:i+1]))
		}
	}
	return out
}

func allocationSourceKey(source []routepolicy.Step) string {
	var b strings.Builder
	for i, step := range source {
		if i > 0 {
			b.WriteByte('/')
		}
		switch step.Kind {
		case routepolicy.StepRoute:
			b.WriteString("route[")
			b.WriteString(strconv.Itoa(step.Index))
			b.WriteByte(']')
		case routepolicy.StepGroup:
			b.WriteString("group:")
			b.WriteString(step.ID)
		case routepolicy.StepMember:
			b.WriteString("member[")
			b.WriteString(strconv.Itoa(step.Index))
			b.WriteByte(']')
		case routepolicy.StepRule:
			b.WriteString("rule[")
			b.WriteString(strconv.Itoa(step.Index))
			b.WriteByte(']')
		case routepolicy.StepElse:
			b.WriteString("else")
		}
	}
	return b.String()
}

func (a *AllocationAdmission) bindingReason() string {
	if a == nil {
		return "initial"
	}
	var reason string
	var walk func(routepolicy.ExecutionNode)
	walk = func(node routepolicy.ExecutionNode) {
		if node.Kind == routepolicy.KindAllocation {
			binding, ok := a.bindings[node.GroupID]
			if ok {
				if epoch, ok := a.epochs[node.GroupID]; !ok || binding.RuleEpoch != epoch {
					reason = firstReason(reason, "rules_changed")
				} else if child, found := allocationChild(node, binding.Member); !found {
					if binding.Member.Kind == "provider" {
						reason = firstReason(reason, "target_removed")
					} else {
						reason = firstReason(reason, "member_removed")
					}
				} else if !a.nodeSupportsModel(child) {
					reason = firstReason(reason, "model_incompatible")
				}
			}
		}
		for _, child := range node.Children {
			walk(child)
		}
	}
	for _, item := range a.tree.Items {
		walk(item)
	}
	if reason == "" {
		return "initial"
	}
	return reason
}

func firstReason(current, next string) string {
	if current == "" {
		return next
	}
	return current
}

func allocationChild(node routepolicy.ExecutionNode, member store.AllocationMember) (routepolicy.ExecutionNode, bool) {
	for _, child := range node.Children {
		if member.Kind == "provider" && child.Card.Provider == member.ID {
			return child, true
		}
		if member.Kind == "group" && child.Card.Group == member.ID {
			return child, true
		}
	}
	return routepolicy.ExecutionNode{}, false
}

func (a *AllocationAdmission) nodeSupportsModel(node routepolicy.ExecutionNode) bool {
	if a == nil || a.view == nil || a.view.Graph() == nil {
		return false
	}
	if node.Kind == routepolicy.ExecutionKindProvider {
		if node.Card.Provider == "" {
			return false
		}
		route, err := a.view.Graph().Route(a.endpointID, node.Card.Provider)
		return err == nil && route.ModelID == a.publicModel
	}
	for _, child := range node.Children {
		if a.nodeSupportsModel(child) {
			return true
		}
	}
	return false
}

// validateFrozenFamilies rejects a frozen allocation tree before capacity,
// health or any admission/attempt write when a model-qualified candidate
// belongs to the other protocol family. The read-only walk uses only the
// already frozen tree (whose rules node keeps just its selected branch), skips
// model-filtered providers and never treats the selected primary as the actual
// start. The continuation provider is included by identity when it is live.
func (a *AllocationAdmission) validateFrozenFamilies(continuationProvider string) error {
	if a == nil || a.view == nil {
		return sessionErr(CodeInternal, "allocation admission is unavailable")
	}
	providers := make([]string, 0)
	seen := make(map[string]struct{})
	add := func(provider string) {
		if provider == "" {
			return
		}
		if _, duplicate := seen[provider]; duplicate {
			return
		}
		seen[provider] = struct{}{}
		providers = append(providers, provider)
	}
	add(continuationProvider)
	var walk func(routepolicy.ExecutionNode)
	walk = func(node routepolicy.ExecutionNode) {
		if node.Kind == routepolicy.ExecutionKindProvider {
			if a.nodeSupportsModel(node) {
				add(node.Card.Provider)
			}
			return
		}
		for _, child := range node.Children {
			walk(child)
		}
	}
	for _, item := range a.tree.Items {
		walk(item)
	}
	return validateAdmissionFamilyProviders(a.request.Protocol, a.view.Graph(), a.endpointID, a.publicModel, providers)
}

// Allocation leaves need not appear in the flat plan. Keep their image answers
// before any wait or durable admission, including when entry is deferred.
func (images frozenImages) rememberAllocation(graph *configured.Graph, initial configured.Route, tree routepolicy.ExecutionTree) {
	var walk func([]routepolicy.ExecutionNode)
	walk = func(nodes []routepolicy.ExecutionNode) {
		for _, node := range nodes {
			if node.Kind != routepolicy.ExecutionKindProvider {
				walk(node.Children)
				continue
			}
			target := configured.Upstream{Provider: node.Card.Provider, Model: initial.ModelID}
			if _, found := images[target]; found {
				continue
			}
			if route, err := graph.RouteModel(initial.EndpointID, target.Provider, target.Model); err == nil {
				images.remember(route)
			}
		}
	}
	walk(tree.Items)
}

// freezeTargetRefusals removes incompatible frozen leaves before credential
// resolution, capacity selection, or bookkeeping for a candidate.
func (a *AllocationAdmission) freezeTargetRefusals() {
	if a == nil || a.view == nil || a.view.Graph() == nil {
		return
	}
	a.targetRefusals = make(map[string]error)
	var decisionRefusal error
	permitted, decisionBlocked := 0, 0
	seen := make(map[string]struct{})
	var walk func(routepolicy.ExecutionNode)
	walk = func(node routepolicy.ExecutionNode) {
		if node.Kind == routepolicy.ExecutionKindProvider {
			provider := node.Card.Provider
			if provider == "" {
				return
			}
			if _, duplicate := seen[provider]; duplicate {
				return
			}
			seen[provider] = struct{}{}
			route, err := a.view.Graph().Route(a.endpointID, provider)
			if err != nil || route.ModelID != a.publicModel {
				return
			}
			permitted++
			if refusal := allocationDecisionTargetRefusal(a.request, route); refusal != nil {
				a.targetRefusals[provider] = refusal
				if decisionRefusal == nil {
					decisionRefusal = refusal
				}
				decisionBlocked++
				return
			}
			route = a.images.apply(route)
			if refusal := a.router.allocationRouteThinkingRefusal(a.request, route, a.eligibility); refusal != nil {
				a.targetRefusals[provider] = refusal
				if a.thinkingFirst == nil {
					a.thinkingFirst = refusal
				}
			}
			return
		}
		for _, child := range node.Children {
			walk(child)
		}
	}
	for _, item := range a.tree.Items {
		walk(item)
	}
	if permitted == decisionBlocked {
		a.decisionOnly = decisionRefusal
	}
}

func allocationDecisionUsageBlocked(request gateway.ValidatedRequest, route configured.Route) bool {
	if request.Protocol != protocol.OpenAIDecisions {
		return false
	}
	target := route.EffectiveProtocol(request.Protocol, false)
	return protocol.IsDecision(target) && target != protocol.OpenAIDecisions
}

func allocationDecisionTargetRefusal(request gateway.ValidatedRequest, route configured.Route) error {
	if err := gateway.ValidateDecisionTarget(request.Protocol, route); err != nil {
		return err
	}
	if !allocationDecisionUsageBlocked(request, route) {
		return nil
	}
	// All foreign Decision schemas lack a required OpenAI usage counter.
	// Reuse the normal codec preflight for the precise safe error (and source
	// validation precedence), without holding a send representation for this leaf.
	request.Limits.Hold = nil
	_, err := gateway.ValidateSelectedRequest(request, route)
	return err
}

func (r *Router) allocationRouteThinkingRefusal(request gateway.ValidatedRequest, route configured.Route, fences ...*EligibilityFence) *upstream.ThinkingUnsupportedError {
	// Classification only: don't charge the representation hold for a target
	// the request may never send. The result covers both the established thinking
	// refusal and this exact target's memory-only learned unknown-field refusal;
	// both are the same typed pre-send skip at every allocation entry.
	request.Limits.Hold = nil
	// The pre-check must judge the same wire the allocation leaf would send.
	// A candidate that only declares the inbound protocol through its
	// additional list is not wrongly blocked by its preferred spelling.
	route, err := selectRouteWire(nil, request, route)
	if err != nil {
		return thinkingRefusal(err)
	}
	selected, err := gateway.ValidateSelectedRequestResult(request, route)
	if err != nil {
		return thinkingRefusal(err)
	}
	_, refusal := r.SelectEligibleSend(route, selected, fences...)
	return refusal
}

// ThinkingRefusal returns the first admission-frozen typed thinking refusal.
// It is safe metadata only: target identity and field name, never a request
// value or credential.
func (a *AllocationAdmission) ThinkingRefusal() *upstream.ThinkingUnsupportedError {
	if a == nil {
		return nil
	}
	return a.thinkingFirst
}

// ContinuationThinkingRefusal returns the typed refusal of the exact provider
// a live recorded allocation path is bound to. A continuation is fixed to that
// entry, so this refusal is terminal before any health, capacity or credential
// work; the durable binding is never bypassed for it.
func (a *AllocationAdmission) ContinuationThinkingRefusal() *upstream.ThinkingUnsupportedError {
	if a == nil || a.continuation == nil {
		return nil
	}
	// The recorded leaf may be absent from the current scheduled branch.
	route, err := a.view.Graph().RouteModel(a.endpointID, a.continuation.provider, a.publicModel)
	if err != nil {
		return nil // The continuation gate has already proved this route exists.
	}
	return a.router.allocationRouteThinkingRefusal(a.request, route, a.eligibility)
}

// AllTargetsThinkingBlocked reports that this route has at least one frozen
// target and none of them can express the request's thinking intent.
func (a *AllocationAdmission) AllTargetsThinkingBlocked() bool {
	if a == nil || a.thinkingFirst == nil {
		return false
	}
	total, blocked := 0, 0
	var walk func(routepolicy.ExecutionNode)
	walk = func(node routepolicy.ExecutionNode) {
		if node.Kind == routepolicy.ExecutionKindProvider {
			if node.Card.Provider == "" || !a.nodeSupportsModel(node) {
				return
			}
			total++
			if _, ok := a.targetRefusals[node.Card.Provider].(*upstream.ThinkingUnsupportedError); ok {
				blocked++
			}
			return
		}
		for _, child := range node.Children {
			walk(child)
		}
	}
	for _, item := range a.tree.Items {
		walk(item)
	}
	return total > 0 && blocked == total
}

// memberPreSendBlocked reports whether every leaf below node was refused.
// A new turn may propose another member without rewriting the binding early.
func (a *AllocationAdmission) memberPreSendBlocked(node routepolicy.ExecutionNode) bool {
	if a == nil || len(a.targetRefusals) == 0 {
		return false
	}
	if node.Kind == routepolicy.ExecutionKindProvider {
		if node.Card.Provider == "" || !a.nodeSupportsModel(node) {
			return false
		}
		return a.targetRefusals[node.Card.Provider] != nil
	}
	found := false
	for _, child := range node.Children {
		if !a.memberPreSendBlocked(child) {
			return false
		}
		found = true
	}
	return found
}

// allocationRun is the request-local frozen fallback cursor. It is memory
// only: the confirmed durable path remains owned by AllocationFacts/store, and
// advancing the cursor never rewrites it. Orders are fixed the first time an
// allocation node is entered, so a balanced initial choice is never re-ranked
// by later load.
type allocationRun struct {
	mu          sync.Mutex
	actual      *store.AllocationPath
	cursor      []string
	tree        routepolicy.ExecutionTree
	bindings    map[string]store.AllocationStep
	epochs      map[string]int64
	publicModel string
	tokens      int64
	index       map[string]routepolicy.ExecutionNode
	paths       map[string][]string
	children    map[string][]string
	orders      map[string][]string
	attempted   map[string]bool
	// targetRefusals is the immutable admission-frozen set, not attempted sends.
	targetRefusals map[string]error
	// consumed records each source occurrence a no-send prefix skip already
	// advanced past. A repeated EntryAt for the same occurrence is rejected
	// even when nextLocked exhausted the frozen tree.
	consumed  map[string]bool
	lastCause string
	// provenanceMissing records that an admission-frozen legacy entry could not
	// name its actual source occurrence. NextAllocation then fails explicitly
	// instead of pretending the legal candidates simply disappeared.
	provenanceMissing bool
}

func newAllocationRun(tree routepolicy.ExecutionTree, bindings map[string]store.AllocationStep, epochs map[string]int64, publicModel string, tokens int64, actual *store.AllocationPath, cursor []string) *allocationRun {
	run := &allocationRun{
		tree: tree, bindings: cloneAllocationBindings(bindings), epochs: cloneAllocationEpochs(epochs),
		publicModel: publicModel, tokens: tokens, orders: make(map[string][]string),
		attempted: make(map[string]bool), consumed: make(map[string]bool),
	}
	if actual != nil {
		path := cloneAllocationPath(*actual)
		run.actual = &path
	}
	run.cursor = append([]string(nil), cursor...)
	run.reindexLocked()
	run.seedOrdersLocked()
	return run
}

func cloneAllocationBindings(in map[string]store.AllocationStep) map[string]store.AllocationStep {
	if in == nil {
		return nil
	}
	out := make(map[string]store.AllocationStep, len(in))
	for key, value := range in {
		out[key] = value
	}
	return out
}

func cloneAllocationEpochs(in map[string]int64) map[string]int64 {
	if in == nil {
		return nil
	}
	out := make(map[string]int64, len(in))
	for key, value := range in {
		out[key] = value
	}
	return out
}

func (run *allocationRun) reindexLocked() {
	run.index = allocationTreeIndex(run.tree)
	run.paths = make(map[string][]string, len(run.index)+1)
	run.children = make(map[string][]string)
	if len(run.tree.Items) > 1 {
		run.children[""] = executionChildKeys(run.tree.Items)
		run.paths[""] = []string{""}
	}
	var walk func(routepolicy.ExecutionNode, []string)
	walk = func(node routepolicy.ExecutionNode, prefix []string) {
		path := append(append([]string(nil), prefix...), node.Key)
		run.paths[node.Key] = path
		if len(node.Children) != 0 {
			run.children[node.Key] = executionChildKeys(node.Children)
		}
		for _, child := range node.Children {
			walk(child, path)
		}
	}
	prefix := []string(nil)
	if len(run.tree.Items) > 1 {
		prefix = []string{""}
	}
	for _, item := range run.tree.Items {
		walk(item, prefix)
	}
}

func executionChildKeys(nodes []routepolicy.ExecutionNode) []string {
	out := make([]string, len(nodes))
	for i := range nodes {
		out[i] = nodes[i].Key
	}
	return out
}

// allocationPlanSources preserves the admission-frozen legacy plan source for
// each provider. The plan is the exact evidence of the entry/fallback order;
// a provider ID alone never proves which occurrence actually ran.
func allocationPlanSources(plan routepolicy.Plan) map[string][]routepolicy.Step {
	if len(plan.Items) == 0 {
		return nil
	}
	sources := make(map[string][]routepolicy.Step, len(plan.Items))
	for _, item := range plan.Items {
		sources[item.Provider] = append([]routepolicy.Step(nil), item.Source...)
	}
	return sources
}

// seedLegacyCursor records the last real legacy send and the admission-frozen
// provider order as this request's cursor. Every candidate must have an exact
// plan source; a missing or ambiguous occurrence leaves the cursor unset and
// marks the explicit provenance gap instead of guessing from a provider ID.
func (run *allocationRun) seedLegacyCursor(provider string, sources map[string][]routepolicy.Step, candidates []string, outsidePin bool) {
	run.mu.Lock()
	defer run.mu.Unlock()
	if len(run.cursor) != 0 || run.actual != nil || provider == "" {
		return
	}
	if outsidePin {
		// The pin has no source occurrence. Start before the frozen tree
		// rather than reordering any of its declared entries around the pin.
		run.cursor = []string{allocationOutsidePinKey}
		run.attempted[provider] = true
		return
	}
	paths := make([][]string, 0, len(candidates))
	var entry []string
	for _, candidate := range candidates {
		source, ok := sources[candidate]
		if !ok {
			run.provenanceMissing = true
			return
		}
		key := allocationSourceKey(source)
		node, ok := run.index[key]
		if !ok || node.Kind != routepolicy.ExecutionKindProvider || node.Card.Provider != candidate {
			run.provenanceMissing = true
			return
		}
		path, ok := run.paths[key]
		if !ok {
			run.provenanceMissing = true
			return
		}
		for _, ancestor := range path {
			if occurrence, ok := run.index[ancestor]; ok && occurrence.Kind == routepolicy.KindAllocation {
				// A legacy send does not enter allocation scope merely because
				// its provider is also reachable under an allocation node.
				run.provenanceMissing = true
				return
			}
		}
		paths = append(paths, path)
		if candidate == provider {
			entry = path
		}
	}
	if len(entry) == 0 {
		run.provenanceMissing = true
		return
	}
	run.cursor = append([]string(nil), entry...)
	run.attempted[provider] = true
	run.seedLegacyOrdersLocked(paths)
	run.seedOrdersLocked()
}

// AllocationOutsidePinKey identifies the frozen start outside the execution
// tree. It never becomes a durable allocation path or authorizes a send.
func (sel *RequestSelection) AllocationOutsidePinKey(provider string) string {
	if sel != nil && sel.allocationOutsidePin && provider == sel.Route.ProviderID {
		return allocationOutsidePinKey
	}
	return ""
}

// seedLegacyOrdersLocked fixes the sibling order each frozen candidate path
// actually used, in candidate slice order. Remaining tree siblings follow in
// declaration order, so a mixed route can lazily enter a later allocation subtree.
func (run *allocationRun) seedLegacyOrdersLocked(paths [][]string) {
	seeded := make(map[string]bool)
	for _, path := range paths {
		for i := 0; i+1 < len(path); i++ {
			parent, child := path[i], path[i+1]
			order, ok := run.orders[parent]
			if !ok {
				order = make([]string, 0, len(run.childKeysLocked(parent)))
			}
			if indexOfString(order, child) < 0 {
				order = append(order, child)
			}
			run.orders[parent] = order
			seeded[parent] = true
		}
	}
	for parent := range seeded {
		order := run.orders[parent]
		for _, child := range run.childKeysLocked(parent) {
			if indexOfString(order, child) < 0 {
				order = append(order, child)
			}
		}
		run.orders[parent] = order
	}
}

func (run *allocationRun) refresh(tree routepolicy.ExecutionTree, bindings map[string]store.AllocationStep, epochs map[string]int64, publicModel string, tokens int64) {
	run.mu.Lock()
	defer run.mu.Unlock()
	run.tree = tree
	run.bindings = cloneAllocationBindings(bindings)
	run.epochs = cloneAllocationEpochs(epochs)
	run.publicModel = publicModel
	run.tokens = tokens
	run.reindexLocked()
	run.seedOrdersLocked()
}

func (run *allocationRun) setTargetRefusals(refusals map[string]error) {
	if run == nil {
		return
	}
	run.mu.Lock()
	defer run.mu.Unlock()
	run.targetRefusals = refusals
}

func (run *allocationRun) setEntry(actual store.AllocationPath, cursor []string) {
	run.mu.Lock()
	defer run.mu.Unlock()
	path := cloneAllocationPath(actual)
	run.actual = &path
	run.cursor = append([]string(nil), cursor...)
	run.seedOrdersLocked()
}

func (run *allocationRun) seedOrdersLocked() {
	for i := 0; i+1 < len(run.cursor); i++ {
		run.ensureOrderLocked(run.cursor[i], run.cursor[i+1])
	}
}

func (run *allocationRun) childKeysLocked(parent string) []string {
	return run.children[parent]
}

func (run *allocationRun) ensureOrderLocked(parent, current string) []string {
	if order, ok := run.orders[parent]; ok {
		return order
	}
	children := run.childKeysLocked(parent)
	if len(children) <= 1 || indexOfString(children, current) < 0 {
		return nil
	}
	node, isNode := run.index[parent]
	if !isNode || node.Kind != routepolicy.KindAllocation {
		run.orders[parent] = append([]string(nil), children...)
		return run.orders[parent]
	}
	// The actual entered member is the frozen first fallback; the durable
	// binding may lag a legal late proposal until a success commits it, so it
	// must not reorder this request's cursor.
	preferred := current
	order := make([]string, 0, len(children))
	order = append(order, preferred)
	for _, child := range children {
		if child != preferred {
			order = append(order, child)
		}
	}
	run.orders[parent] = order
	return order
}

func indexOfString(values []string, want string) int {
	for i, value := range values {
		if value == want {
			return i
		}
	}
	return -1
}

func (run *allocationRun) providerLocked(key string) string {
	node, ok := run.index[key]
	if !ok || node.Kind != routepolicy.ExecutionKindProvider {
		return ""
	}
	return node.Card.Provider
}

// boundChildLocked returns the direct child selected by a still-valid durable
// binding. The bound member is the only entry this node may send while the
// binding is in force.
func (run *allocationRun) boundChildLocked(node routepolicy.ExecutionNode) string {
	binding, ok := run.bindings[node.GroupID]
	if !ok {
		return ""
	}
	epoch, ok := run.epochs[node.GroupID]
	if !ok || binding.RuleEpoch != epoch || binding.Member.Kind == "" {
		return ""
	}
	for _, child := range node.Children {
		if allocationMemberOf(child) == binding.Member {
			return child.Key
		}
	}
	return ""
}

// memberPreSendBlockedLocked mirrors the admission-time bound-member test.
func (run *allocationRun) memberPreSendBlockedLocked(node routepolicy.ExecutionNode) bool {
	if node.Kind == routepolicy.ExecutionKindProvider {
		if node.Card.Provider == "" {
			return false
		}
		return run.targetRefusals[node.Card.Provider] != nil
	}
	found := false
	for _, child := range node.Children {
		if !run.memberPreSendBlockedLocked(child) {
			return false
		}
		found = true
	}
	return found
}

// entryCoreLocked builds the frozen entry at one node. An allocation node that
// has not been entered yet exposes its direct members to the existing capacity
// selector; its first member is never chosen here. Failover nodes keep their
// frozen first unsent entry after a legal HTTP advance; rules keep their one
// frozen branch. A bound allocation node exposes only its bound member.
func (run *allocationRun) entryCoreLocked(path []string) (capacity.SelectNode, []string, bool) {
	if len(path) == 0 {
		return capacity.SelectNode{}, nil, false
	}
	key := path[len(path)-1]
	node, ok := run.index[key]
	if !ok {
		return capacity.SelectNode{}, nil, false
	}
	switch node.Kind {
	case routepolicy.ExecutionKindProvider:
		provider := node.Card.Provider
		if provider == "" || run.attempted[provider] || run.targetRefusals[provider] != nil {
			return capacity.SelectNode{}, nil, false
		}
		return capacity.SelectNode{
			Key: key, Kind: "leaf",
			Want: &capacity.Want{Provider: provider, Model: run.publicModel, Tokens: run.tokens},
		}, path, true
	case routepolicy.KindAllocation:
		if bound := run.boundChildLocked(node); bound != "" {
			child, cursor, ok := run.entryCoreLocked(append(path, bound))
			if ok {
				return capacity.SelectNode{Key: key, Kind: "bound", Children: []capacity.SelectNode{child}}, cursor, true
			}
			if boundNode, exists := run.index[bound]; !exists || !run.memberPreSendBlockedLocked(boundNode) {
				return capacity.SelectNode{}, nil, false
			}
			// The whole bound member refuses this request.
			// Keep the durable binding but expose the other frozen members to
			// the capacity selector; only a real commit changes the binding.
		}
		children := make([]capacity.SelectNode, 0, len(node.Children))
		for _, child := range node.Children {
			if selected, _, ok := run.entryCoreLocked(append(path, child.Key)); ok {
				children = append(children, selected)
			}
		}
		if len(children) == 0 {
			return capacity.SelectNode{}, nil, false
		}
		kind := "sequential"
		if node.Mode == "balanced" {
			kind = "balanced"
		}
		return capacity.SelectNode{Key: key, Kind: kind, Children: children}, path, true
	case routepolicy.KindFailover:
		order := run.orders[key]
		if len(order) == 0 {
			order = run.childKeysLocked(key)
		}
		for _, child := range order {
			first, cursor, ok := run.entryCoreLocked(append(path, child))
			if ok {
				return capacity.SelectNode{Key: key, Kind: "first", Children: []capacity.SelectNode{first}}, cursor, true
			}
			// Only the legal HTTP advance authorizes walking past a duplicate
			// entry. Capacity still sees one target, never this backup pool.
			if run.lastCause != allocationAdvanceHTTP {
				break
			}
		}
		return capacity.SelectNode{}, nil, false
	case routepolicy.KindRules:
		if len(node.Children) != 1 {
			return capacity.SelectNode{}, nil, false
		}
		child, cursor, ok := run.entryCoreLocked(append(path, node.Children[0].Key))
		if !ok {
			return capacity.SelectNode{}, nil, false
		}
		return capacity.SelectNode{Key: key, Kind: "first", Children: []capacity.SelectNode{child}}, cursor, true
	default:
		return capacity.SelectNode{}, nil, false
	}
}

// entryNodeLocked wraps the frozen entry in its exact ancestor chain. Entered
// allocation ancestors stay bound to the actual member path; the synthetic
// multi-item root is sequential, so the next root sibling is never promoted.
func (run *allocationRun) entryNodeLocked(path []string) (capacity.SelectNode, []string, bool) {
	node, cursor, ok := run.entryCoreLocked(path)
	if !ok {
		return capacity.SelectNode{}, nil, false
	}
	for i := len(path) - 2; i >= 0; i-- {
		key := path[i]
		kind := "first"
		if key == "" {
			kind = "sequential"
		} else if ancestor, ok := run.index[key]; ok && ancestor.Kind == routepolicy.KindAllocation {
			kind = "bound"
		}
		node = capacity.SelectNode{Key: key, Kind: kind, Children: []capacity.SelectNode{node}}
	}
	return node, cursor, true
}

// firstEntryLocked returns the first frozen tree item that still has an unsent
// entry and its exact cursor path. It is the no-path entry used when the
// admission-frozen start point has no occurrence in the tree.
func (run *allocationRun) firstEntryLocked() (capacity.SelectNode, []string, bool) {
	for _, item := range run.tree.Items {
		if node, cursor, ok := run.entryNodeLocked(run.paths[item.Key]); ok {
			return node, cursor, true
		}
	}
	return capacity.SelectNode{}, nil, false
}

func (run *allocationRun) nextLocked() (capacity.SelectNode, error) {
	path := append([]string(nil), run.cursor...)
	if len(path) == 0 {
		if run.provenanceMissing {
			return capacity.SelectNode{}, sessionErr("allocation_provenance_unavailable", "the frozen legacy entry has no recorded source occurrence")
		}
		return capacity.SelectNode{}, sessionErr("allocation_not_entered", "the request has no frozen allocation cursor")
	}
	for len(path) > 1 {
		current := path[len(path)-1]
		parent := path[len(path)-2]
		order := run.ensureOrderLocked(parent, current)
		if idx := indexOfString(order, current); idx >= 0 && idx+1 < len(order) {
			candidate := append([]string(nil), path[:len(path)-1]...)
			candidate = append(candidate, order[idx+1])
			if node, cursor, ok := run.entryNodeLocked(candidate); ok {
				run.cursor = append([]string(nil), cursor...)
				return node, nil
			}
			// This frozen candidate (or its first entry) was already sent.
			// Continue with the next sibling without re-ranking anything.
			path = candidate
			continue
		}
		path = path[:len(path)-1]
	}
	return capacity.SelectNode{}, sessionErr("allocation_candidates_exhausted", "the frozen allocation fallback is exhausted")
}

// AllocationPath returns the actual path of the current frozen target. Leaving
// the allocation subtree and entering another one moves this path with the
// cursor; it never reuses the last confirmed path for a different occurrence.
// An uncommitted cursor has no path until Start/Entry returns its durable versions.
func (sel *RequestSelection) AllocationPath() *store.AllocationPath {
	if sel == nil || sel.allocation == nil {
		return nil
	}
	sel.allocation.mu.Lock()
	defer sel.allocation.mu.Unlock()
	return sel.allocation.currentPathLocked()
}

func (run *allocationRun) currentPathLocked() *store.AllocationPath {
	if run.actual == nil || len(run.cursor) == 0 {
		return nil
	}
	cursor := run.cursor
	if cursor[0] == "" {
		cursor = cursor[1:]
	}
	// The transaction's source is authoritative even when a live continuation's
	// leaf is absent from this turn's condition tree. Provider equality is not
	// enough: every source occurrence in the current cursor must still match.
	if !slices.Equal(cursor, allocationCursorFromSource(run.actual.Source)) {
		return nil
	}
	path := cloneAllocationPath(*run.actual)
	return &path
}

// ActualScope reports the execution scope of the current frozen target. It is
// derived from the explicit tree occurrence in the cursor, never from the set
// of provider IDs or the last confirmed path.
// allocationTargetAllowed proves one actual send target against the frozen
// execution cursor. Only the current leaf occurrence may authorize a target
// outside the legacy flat plan; an unentered allocation subtree stays closed,
// and provider membership alone is never evidence.
func (sel *RequestSelection) allocationTargetAllowed(provider string) bool {
	if sel == nil || sel.allocationFacts == nil || sel.allocation == nil || provider == "" {
		return false
	}
	run := sel.allocation
	run.mu.Lock()
	defer run.mu.Unlock()
	if len(run.cursor) == 0 {
		return false
	}
	return run.providerLocked(run.cursor[len(run.cursor)-1]) == provider
}

func (sel *RequestSelection) ActualScope() string {
	if sel == nil || sel.allocation == nil {
		return allocationScopeLegacy
	}
	sel.allocation.mu.Lock()
	defer sel.allocation.mu.Unlock()
	for _, key := range sel.allocation.cursor {
		if node, ok := sel.allocation.index[key]; ok && node.Kind == routepolicy.KindAllocation {
			return allocationScope
		}
	}
	return allocationScopeLegacy
}

// HasNextAllocation reports whether the frozen allocation cursor has at least
// one real unsent candidate after the current target. It never advances the
// cursor, mutates attempted state, or changes lastCause: callers use it only to
// decide whether a provisional response may still switch. A request that has not
// entered allocation scope, has no cursor, or whose cursor is already exhausted
// returns false.
func (sel *RequestSelection) HasNextAllocation() bool {
	if sel == nil || sel.allocation == nil {
		return false
	}
	started := sel.allocationStartedProviders()
	run := sel.allocation
	run.mu.Lock()
	defer run.mu.Unlock()
	if len(run.cursor) == 0 {
		return false
	}
	// Reuse the real HTTP advancement on a private cursor and maps. The
	// frozen tree and existing order slices are read-only during advancement.
	preview := allocationRun{
		cursor: slices.Clone(run.cursor), orders: maps.Clone(run.orders), attempted: maps.Clone(run.attempted),
		tree: run.tree, index: run.index, paths: run.paths, children: run.children,
		bindings: run.bindings, epochs: run.epochs, publicModel: run.publicModel, tokens: run.tokens,
		targetRefusals: run.targetRefusals,
	}
	step := AllocationAdvance{Key: run.cursor[len(run.cursor)-1], Cause: allocationAdvanceHTTP}
	_, err := preview.advanceLocked(step, sel.allocationOutsidePin, started)
	return err == nil
}

func (sel *RequestSelection) allocationStartedProviders() []string {
	if sel.failover == nil {
		return nil
	}
	sel.failover.mu.Lock()
	defer sel.failover.mu.Unlock()
	return slices.Collect(maps.Keys(sel.failover.started))
}

// NextAllocation advances the frozen cursor after one complete classified HTTP
// rejection or one real health skip. Capacity full and every local/expiry
// reason are rejected here: they must wait or end, never silently change the
// direct member. The returned SelectNode is an exact single candidate; it is
// not a re-ranked subtree.
func (sel *RequestSelection) NextAllocation(step AllocationAdvance) (capacity.SelectNode, error) {
	if sel == nil || sel.allocation == nil {
		return capacity.SelectNode{}, sessionErr("allocation_not_entered", "the request did not enter allocation scope")
	}
	if step.Cause != allocationAdvanceHTTP && step.Cause != allocationAdvanceHealth && step.Cause != allocationAdvanceThinking {
		return capacity.SelectNode{}, sessionErr("allocation_advance_invalid", "the allocation advance cause is not legal")
	}
	started := sel.allocationStartedProviders()
	run := sel.allocation
	run.mu.Lock()
	defer run.mu.Unlock()
	return run.advanceLocked(step, sel.allocationOutsidePin, started)
}

func (run *allocationRun) advanceLocked(step AllocationAdvance, outsidePin bool, started []string) (capacity.SelectNode, error) {
	if step.Key == allocationOutsidePinKey && step.Cause == allocationAdvanceHTTP &&
		outsidePin && slices.Equal(run.cursor, []string{allocationOutsidePinKey}) {
		for _, provider := range started {
			run.attempted[provider] = true
		}
		run.cursor = nil
		run.lastCause = step.Cause
		node, cursor, ok := run.firstEntryLocked()
		if !ok {
			return capacity.SelectNode{}, sessionErr("allocation_candidates_exhausted", "the frozen allocation fallback is exhausted")
		}
		run.cursor = append([]string(nil), cursor...)
		return node, nil
	}
	if len(run.cursor) == 0 || step.Key == "" {
		return capacity.SelectNode{}, sessionErr("allocation_advance_invalid", "the allocation advance key is not the current cursor")
	}
	if step.Key == run.cursor[len(run.cursor)-1] {
		if leaf, ok := run.index[step.Key]; !ok || leaf.Kind != routepolicy.ExecutionKindProvider {
			return capacity.SelectNode{}, sessionErr("allocation_advance_invalid", "the allocation advance key is not an actual provider target")
		}
	} else {
		// The previous advance returned an unentered allocation subtree. The
		// caller now reports the leaf the capacity selector actually chose;
		// adopting that exact frozen path is what makes the next fallback walk
		// the member that really ran, not the subtree's declaration order.
		path, ok := run.paths[step.Key]
		leaf, leafOK := run.index[step.Key]
		if !ok || !leafOK || leaf.Kind != routepolicy.ExecutionKindProvider ||
			len(path) <= len(run.cursor) || !slices.Equal(path[:len(run.cursor)], run.cursor) {
			return capacity.SelectNode{}, sessionErr("allocation_advance_invalid", "the allocation advance key is not the current cursor")
		}
		run.cursor = append([]string(nil), path...)
	}
	for _, provider := range started {
		run.attempted[provider] = true
	}
	if provider := run.providerLocked(step.Key); provider != "" {
		run.attempted[provider] = true
	}
	run.lastCause = step.Cause
	return run.nextLocked()
}

// CapacityTree builds the pure capacity-selection tree from the frozen
// execution tree. Excluded keys are this instant's health/credential source
// keys. A target with a frozen pre-send refusal is already absent: that skip
// is an admission fact and consumes no health state.
// A valid durable member binding becomes a bound single-target node, unless the
// whole bound member is blocked for this request; then the other
// frozen members may be selected and the old binding stays until a new member
// actually commits. A live continuation is one exact recorded entry, not a
// re-evaluated rules branch.
func (a *AllocationAdmission) CapacityTree(excluded []string) capacity.SelectNode {
	if a == nil {
		return capacity.SelectNode{}
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	excludedSet := make(map[string]bool, len(excluded))
	for _, key := range excluded {
		excludedSet[key] = true
	}
	if continuation := a.continuation; continuation != nil && !excludedSet[continuation.key] {
		// A live continuation is fixed. Its own typed refusal is returned by
		// CommitAllocation; selection never rebinds it to another member.
		return capacity.SelectNode{
			Key: continuation.key, Kind: "leaf",
			Want: &capacity.Want{Provider: continuation.provider, Model: a.publicModel, Tokens: a.tokens},
		}
	}
	children := make([]capacity.SelectNode, 0, len(a.tree.Items))
	for _, item := range a.tree.Items {
		if node, ok := a.selectNode(item, excludedSet); ok {
			children = append(children, node)
		}
	}
	switch len(children) {
	case 0:
		return capacity.SelectNode{}
	case 1:
		return children[0]
	default:
		return capacity.SelectNode{Kind: "sequential", Children: children}
	}
}

func (a *AllocationAdmission) selectNode(node routepolicy.ExecutionNode, excluded map[string]bool) (capacity.SelectNode, bool) {
	if excluded[node.Key] {
		return capacity.SelectNode{}, false
	}
	switch node.Kind {
	case routepolicy.ExecutionKindProvider:
		if a.targetRefusals[node.Card.Provider] != nil {
			return capacity.SelectNode{}, false
		}
		return capacity.SelectNode{
			Key: node.Key, Kind: "leaf",
			Want: &capacity.Want{Provider: node.Card.Provider, Model: a.publicModel, Tokens: a.tokens},
		}, true
	case routepolicy.KindFailover:
		children := a.availableChildren(node, excluded)
		if len(children) == 0 {
			return capacity.SelectNode{}, false
		}
		return capacity.SelectNode{Key: node.Key, Kind: "first", Children: children}, true
	case routepolicy.KindRules:
		if len(node.Children) != 1 {
			return capacity.SelectNode{}, false
		}
		child, ok := a.selectNode(node.Children[0], excluded)
		if !ok {
			return capacity.SelectNode{}, false
		}
		return capacity.SelectNode{Key: node.Key, Kind: "first", Children: []capacity.SelectNode{child}}, true
	case routepolicy.KindAllocation:
		if binding, bound := a.validBinding(node); bound {
			child, found := allocationChild(node, binding.Member)
			if !found {
				return capacity.SelectNode{}, false
			}
			if !a.memberPreSendBlocked(child) {
				selected, ok := a.selectNode(child, excluded)
				if !ok {
					// The bound target itself is locally unavailable. Return a
					// structurally invalid bound node so the engine refuses the whole
					// tree instead of falling through to another direct member.
					return capacity.SelectNode{Key: node.Key, Kind: "bound"}, true
				}
				return capacity.SelectNode{Key: node.Key, Kind: "bound", Children: []capacity.SelectNode{selected}}, true
			}
			// Every leaf of the bound member refuses this request.
			// Selection may propose another frozen member; the durable
			// binding changes only if that member really commits.
		}
		children := a.availableChildren(node, excluded)
		if len(children) == 0 {
			return capacity.SelectNode{}, false
		}
		kind := "sequential"
		if node.Mode == "balanced" {
			kind = "balanced"
		}
		return capacity.SelectNode{Key: node.Key, Kind: kind, Children: children}, true
	default:
		return capacity.SelectNode{}, false
	}
}

func (a *AllocationAdmission) availableChildren(node routepolicy.ExecutionNode, excluded map[string]bool) []capacity.SelectNode {
	children := make([]capacity.SelectNode, 0, len(node.Children))
	for _, child := range node.Children {
		if selected, ok := a.selectNode(child, excluded); ok {
			children = append(children, selected)
		}
	}
	return children
}

func (a *AllocationAdmission) validBinding(node routepolicy.ExecutionNode) (store.AllocationStep, bool) {
	binding, ok := a.bindings[node.GroupID]
	if !ok {
		return store.AllocationStep{}, false
	}
	epoch, ok := a.epochs[node.GroupID]
	if !ok || binding.RuleEpoch != epoch {
		return store.AllocationStep{}, false
	}
	child, found := allocationChild(node, binding.Member)
	if !found || !a.nodeSupportsModel(child) {
		return store.AllocationStep{}, false
	}
	return binding, true
}

func (a *AllocationAdmission) Facts() *AllocationFacts {
	if a == nil {
		return nil
	}
	return a.facts
}

func (sel *RequestSelection) AllocationFacts() *AllocationFacts {
	if sel == nil {
		return nil
	}
	return sel.allocationFacts
}

// Snapshot returns a deep copy of the current bounded allocation record.
func (f *AllocationFacts) Snapshot() store.AllocationRecord {
	record, _ := f.liveSnapshot()
	return record
}

// allocationOwner is the frozen identity a live publication may attach. It is
// copied from this request's admission metadata, never from the current
// selection, so a later pin or generation cannot relabel an older request.
type allocationOwner struct {
	requestID    string
	model        string
	receivedAt   time.Time
	generation   int64
	preAdmission bool
	base         uint64
}

// liveSnapshot keeps the deep copy paired with its actual publication version.
func (f *AllocationFacts) liveSnapshot() (store.AllocationRecord, uint64) {
	record, version, _ := f.ownerSnapshot()
	return record, version
}

// ownerSnapshot clones the record and its frozen owner metadata in one short
// facts-lock section. Callers release that lock before any state lock or I/O.
func (f *AllocationFacts) ownerSnapshot() (store.AllocationRecord, uint64, allocationOwner) {
	if f == nil {
		return store.AllocationRecord{}, 0, allocationOwner{}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.snapshotLocked(), f.version, allocationOwner{
		requestID: f.requestID, model: f.model, receivedAt: f.receivedAt,
		generation: f.generation, preAdmission: f.preAdmission, base: f.stateBase,
	}
}

func (f *AllocationFacts) snapshotLocked() store.AllocationRecord {
	record := f.metadataLocked()
	if len(f.attempts) != 0 {
		record.Attempts = make([]store.AllocationAttempt, len(f.attempts))
		for i, attempt := range f.attempts {
			record.Attempts[i] = attempt
			if attempt.Path != nil {
				path := cloneAllocationPath(*attempt.Path)
				record.Attempts[i].Path = &path
			}
		}
	}
	record.Waits = slices.Clone(f.waits)
	return record
}

func (f *AllocationFacts) metadataLocked() store.AllocationRecord {
	record := store.AllocationRecord{
		Version: 1, Sequence: f.sequence, Scope: allocationScope,
		State: f.state, Reason: f.reason,
	}
	if f.path != nil {
		path := cloneAllocationPath(*f.path)
		record.Path = &path
	}
	return record
}

// writeSnapshotLocked sends only the pending cumulative wait buckets. A failed
// write keeps them available to the next producer; stale successes cannot
// acknowledge a larger amount than they carried.
func (f *AllocationFacts) writeSnapshotLocked() store.AllocationRecord {
	record := f.metadataLocked()
	if len(f.pendingWaits) != 0 {
		record.Waits = slices.Collect(maps.Values(f.pendingWaits))
		sort.Slice(record.Waits, func(i, j int) bool {
			a, b := record.Waits[i], record.Waits[j]
			return a.Attempt < b.Attempt || a.Attempt == b.Attempt && a.Kind < b.Kind
		})
	}
	return record
}

func (f *AllocationFacts) acknowledgeWaitsLocked(committed []store.AllocationWait) {
	for _, wait := range committed {
		key := allocationWaitKey{attempt: wait.Attempt, kind: wait.Kind}
		if pending, ok := f.pendingWaits[key]; ok && pending.ElapsedMS <= wait.ElapsedMS {
			delete(f.pendingWaits, key)
		}
	}
}

// ForAttempt builds the write containing this ordinal's detached scope/path.
// Only a successful StartAttempt can acknowledge it and grant a send lease.
func (f *AllocationFacts) ForAttempt(number int64, scope string, path *store.AllocationPath) store.AllocationRecord {
	if f == nil {
		return store.AllocationRecord{}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	record := f.writeSnapshotLocked()
	if record.Sequence < math.MaxInt64 {
		record.Sequence++
	}
	attempt := store.AllocationAttempt{Number: number, Scope: scope}
	if scope == allocationScope && path != nil {
		copied := cloneAllocationPath(*path)
		attempt.Path = &copied
	}
	record.Attempts = []store.AllocationAttempt{attempt}
	return record
}

// recordUnsentAttempt remembers the one durable attempt whose transaction
// committed but whose post-store check failed before a lease reached the
// caller. It is deliberately accepted even after the facts object closes:
// terminal reconciliation still has to account for the durable row.
func (f *AllocationFacts) recordUnsentAttempt(out store.AttemptOutcome) {
	if f == nil {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.unsent != nil && f.unsent.Number >= out.Number {
		return
	}
	copied := cloneAttemptOutcome(out)
	f.unsent = &copied
}

func (f *AllocationFacts) unsentFinalAttempt() *store.AttemptOutcome {
	if f == nil {
		return nil
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.unsent == nil {
		return nil
	}
	copied := cloneAttemptOutcome(*f.unsent)
	return &copied
}

// attemptOpen is the pre-transaction fence for a real send. A terminal or
// finalization-frozen request must never create another send permit.
func (f *AllocationFacts) attemptOpen() error {
	if f == nil {
		return sessionErr(CodeInternal, "allocation facts are unavailable")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.ended || f.finalizing {
		return sessionErr("allocation_facts_closed", "allocation facts are closed")
	}
	return nil
}

// acceptAttempt merges only the committed attempt evidence. A concurrent wait
// or reason update keeps its newer state; the number is replaced, never
// duplicated or merged with another provider.
func (f *AllocationFacts) acceptAttempt(candidate store.AllocationRecord) (store.AllocationRecord, uint64, bool) {
	if f == nil {
		return store.AllocationRecord{}, 0, false
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.ended || f.finalizing {
		return store.AllocationRecord{}, 0, false
	}
	if len(candidate.Attempts) == 0 {
		return store.AllocationRecord{}, 0, false
	}
	attempt := candidate.Attempts[len(candidate.Attempts)-1]
	if attempt.Number == int64(len(f.attempts))+1 {
		f.attempts = append(f.attempts, attempt)
	} else if attempt.Number == int64(len(f.attempts)) && attempt.Number > 0 {
		// A post-store fence can abandon an attempt already accepted above.
		f.attempts[len(f.attempts)-1] = attempt
	} else {
		return store.AllocationRecord{}, 0, false
	}
	f.acknowledgeWaitsLocked(candidate.Waits)
	if candidate.Sequence > f.sequence {
		f.sequence = candidate.Sequence
	}
	f.persisted = true
	f.preAdmission = false
	f.bumpLocked()
	return f.snapshotLocked(), f.version, true
}

func (f *AllocationFacts) liveReference() (*turnState, uint64, *atomic.Bool) {
	if f == nil {
		return nil, 0, nil
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.stateRef, f.stateSeq, f.stateDone
}

// ownerReference is liveReference plus the frozen owner metadata, read under
// one short facts lock. Callers use it for attempt and terminal publications so
// the wire identity always belongs to the request that produced the facts.
func (f *AllocationFacts) ownerReference() (*turnState, uint64, *atomic.Bool, allocationOwner) {
	if f == nil {
		return nil, 0, nil, allocationOwner{}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.stateRef, f.stateSeq, f.stateDone, allocationOwner{
		requestID: f.requestID, model: f.model, receivedAt: f.receivedAt,
		generation: f.generation, preAdmission: f.preAdmission, base: f.stateBase,
	}
}

// beginFinalizePending closes local mutations and publishes the metadata-only
// pending state. It keeps the last confirmed path; only a successful terminal
// transaction may replace it.
func (f *AllocationFacts) beginFinalizePending() (store.AllocationRecord, uint64, bool) {
	if f == nil {
		return store.AllocationRecord{}, 0, false
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.ended {
		return store.AllocationRecord{}, 0, false
	}
	if !f.finalizing {
		f.finalizing = true
		f.preAdmission = false
		f.state = "finalize_pending"
		f.bumpLocked()
	}
	return f.snapshotLocked(), f.version, true
}

// finalizationSnapshot freezes the terminal record and the actual winning
// allocation path. Only a complete relay success proposes a member change; a
// failed/cancelled terminal keeps the previous confirmed path.
func (f *AllocationFacts) finalizationSnapshot(number int64, success bool) (*store.AllocationRecord, *store.AllocationFinalization) {
	if f == nil {
		return nil, nil
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	record := f.writeSnapshotLocked()
	// The terminal record is a newer durable version than the last attempt or
	// wait snapshot even when its content only changes state. Reusing the
	// current sequence would collide with a different live row.
	if record.Sequence < math.MaxInt64 {
		record.Sequence++
	}
	if success {
		record.State = "bound"
	}
	var final *store.AllocationFinalization
	if !success {
		return &record, nil
	}
	for _, attempt := range f.attempts {
		if attempt.Number != number || attempt.Scope != allocationScope || attempt.Path == nil {
			continue
		}
		path := cloneAllocationPath(*attempt.Path)
		final = &store.AllocationFinalization{Path: path}
		for _, node := range path.Nodes {
			final.Decisions = append(final.Decisions, store.AllocationDecision{
				GroupID: node.GroupID, Member: node.Member,
				RuleEpoch: node.RuleEpoch, ExpectedRevision: node.BindingRevision,
			})
		}
		break
	}
	return &record, final
}

// acceptFinalized adopts the durable terminal record only after the store
// transaction returned success, then seals this request's facts against later
// flushes or attempts.
func (f *AllocationFacts) acceptFinalized(record store.AllocationRecord) (store.AllocationRecord, uint64, bool) {
	if f == nil {
		return store.AllocationRecord{}, 0, false
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	copied := cloneAllocationRecord(&record)
	if copied == nil {
		return store.AllocationRecord{}, 0, false
	}
	if record.Sequence > f.sequence {
		f.sequence = record.Sequence
	}
	f.state = copied.State
	f.reason = copied.Reason
	f.path = copied.Path
	f.attempts = copied.Attempts
	f.waits = copied.Waits
	f.pendingWaits = nil
	f.persisted = true
	f.ended = true
	f.finalizing = false
	f.preAdmission = false
	f.bumpLocked()
	return f.snapshotLocked(), f.version, true
}

func (f *AllocationFacts) abandonFinalize() {
	if f == nil {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.ended {
		return
	}
	f.finalizing = false
	f.ended = true
	f.preAdmission = false
	f.bumpLocked()
}

func (f *AllocationFacts) BeginWait(kind string, attempt int64, at time.Time) error {
	if f == nil {
		return sessionErr(CodeInternal, "allocation facts are unavailable")
	}
	if kind != allocationWaitCapacity && kind != allocationWait429 {
		return sessionErr(CodeInternal, "allocation wait kind is invalid")
	}
	if attempt < 1 || attempt > store.MaxAttempts || at.IsZero() {
		return sessionErr(CodeInternal, "allocation wait attempt is invalid")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.ended || f.finalizing {
		return sessionErr("allocation_facts_closed", "allocation facts are closed")
	}
	if f.waitKind != "" {
		return sessionErr("allocation_wait_active", "an allocation wait is already open")
	}
	if f.sequence == math.MaxInt64 {
		return sessionErr(CodeInternal, "allocation fact sequence is exhausted")
	}
	f.waitState, f.waitReason = f.state, f.reason
	f.waitKind, f.waitAttempt, f.waitStart = kind, attempt, at
	if kind == allocationWaitCapacity {
		f.state = "waiting_capacity"
	} else {
		f.state = "waiting_429"
	}
	f.sequence++
	f.bumpLocked()
	return nil
}

func (f *AllocationFacts) EndWait(kind string, attempt int64, at time.Time) error {
	return f.endWait(kind, attempt, time.Time{}, at)
}

// EndWaitInterval closes the open wait with the exact measured blocking
// boundaries rather than the interval opened before the observable flush. The
// caller flushes the waiting state first, then starts its timer; that flush
// must not be charged as upstream or capacity waiting. A start earlier than the
// opened interval or a backwards end is an error, never a fabricated zero.
func (f *AllocationFacts) EndWaitInterval(kind string, attempt int64, start, end time.Time) error {
	if start.IsZero() {
		return sessionErr("allocation_wait_clock", "the allocation wait start is unavailable")
	}
	return f.endWait(kind, attempt, start, end)
}

func (f *AllocationFacts) endWait(kind string, attempt int64, start, end time.Time) error {
	if f == nil {
		return sessionErr(CodeInternal, "allocation facts are unavailable")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.ended || f.finalizing {
		return sessionErr("allocation_facts_closed", "allocation facts are closed")
	}
	if f.waitKind == "" || f.waitKind != kind || f.waitAttempt != attempt || end.IsZero() {
		return sessionErr("allocation_wait_mismatch", "the allocation wait does not match")
	}
	if start.IsZero() {
		start = f.waitStart
	} else if start.Before(f.waitStart) {
		return sessionErr("allocation_wait_clock", "the allocation wait moved backwards")
	}
	elapsed := end.Sub(start)
	if elapsed < 0 {
		return sessionErr("allocation_wait_clock", "the allocation wait moved backwards")
	}
	millis := elapsed.Milliseconds()
	if millis > math.MaxInt64 {
		return sessionErr(CodeInternal, "allocation wait overflow")
	}
	if f.sequence == math.MaxInt64 {
		return sessionErr(CodeInternal, "allocation fact sequence is exhausted")
	}
	updated := store.AllocationWait{Attempt: attempt, Kind: kind, ElapsedMS: millis}
	found := false
	for i := range f.waits {
		if f.waits[i].Attempt == attempt && f.waits[i].Kind == kind {
			if f.waits[i].ElapsedMS > math.MaxInt64-millis {
				return sessionErr(CodeInternal, "allocation wait overflow")
			}
			f.waits[i].ElapsedMS += millis
			updated = f.waits[i]
			found = true
			break
		}
	}
	if !found {
		f.waits = append(f.waits, updated)
	}
	if f.pendingWaits == nil {
		f.pendingWaits = make(map[allocationWaitKey]store.AllocationWait)
	}
	f.pendingWaits[allocationWaitKey{attempt: attempt, kind: kind}] = updated
	f.state, f.reason = f.waitState, f.waitReason
	f.waitKind, f.waitAttempt, f.waitStart = "", 0, time.Time{}
	f.waitState, f.waitReason = "", ""
	f.sequence++
	f.bumpLocked()
	return nil
}

func (f *AllocationFacts) commit(path store.AllocationPath, submitted ...store.AllocationWait) {
	if f == nil {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	confirmed := cloneAllocationPath(path)
	f.path = &confirmed
	f.state = "bound"
	f.acknowledgeWaitsLocked(submitted)
	f.persisted = true
	f.preAdmission = false
	f.bumpLocked()
}

func (f *AllocationFacts) closeInvalidated() (store.AllocationRecord, error) {
	if f == nil {
		return store.AllocationRecord{}, sessionErr(CodeInternal, "allocation facts are unavailable")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.ended || f.finalizing {
		return store.AllocationRecord{}, sessionErr("allocation_facts_closed", "allocation facts are closed")
	}
	if f.waitKind != "" {
		return store.AllocationRecord{}, sessionErr("allocation_wait_active", "an allocation wait is still open")
	}
	if f.sequence == math.MaxInt64 {
		return store.AllocationRecord{}, sessionErr(CodeInternal, "allocation fact sequence is exhausted")
	}
	f.state = "invalidated"
	f.path = nil
	f.sequence++
	f.bumpLocked()
	record := f.writeSnapshotLocked()
	f.ended = true
	f.preAdmission = false
	return record, nil
}

func (f *AllocationFacts) record(record store.AllocationRecord) {
	if f == nil {
		return
	}
	f.mu.Lock()
	f.persisted = true
	f.ended = true
	f.preAdmission = false
	f.state = record.State
	f.reason = record.Reason
	f.acknowledgeWaitsLocked(record.Waits)
	f.bumpLocked()
	f.mu.Unlock()
}

// resolvePick maps one capacity selection back onto the frozen execution tree.
// Only nodes present in the selected path can become durable decisions; an
// unselected branch is never pre-bound.
type allocationPick struct {
	provider     string
	decisions    []store.AllocationDecision
	path         store.AllocationPath
	groupOrder   []string
	continuation bool
}

func (a *AllocationAdmission) resolvePick(pick capacity.Selection) (allocationPick, error) {
	if a == nil {
		return allocationPick{}, sessionErr(CodeInternal, "allocation admission is unavailable")
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if continuation := a.continuation; continuation != nil {
		if pick.Want.Provider == continuation.provider && pick.Want.Model == a.publicModel &&
			(len(pick.Path) == 0 || pick.Path[len(pick.Path)-1] == continuation.key) {
			return a.continuationPickLocked(*continuation)
		}
	}
	index := make(map[string]routepolicy.ExecutionNode)
	var walk func(routepolicy.ExecutionNode)
	walk = func(node routepolicy.ExecutionNode) {
		index[node.Key] = node
		for _, child := range node.Children {
			walk(child)
		}
	}
	for _, item := range a.tree.Items {
		walk(item)
	}
	if len(pick.Path) == 0 {
		return allocationPick{}, sessionErr("allocation_not_entered", "the selection has no frozen path")
	}
	if !executionPathConnected(a.tree.Items, index, pick.Path) {
		return allocationPick{}, sessionErr("allocation_not_entered", "the selection path is not from the frozen tree")
	}
	leaf, ok := index[pick.Path[len(pick.Path)-1]]
	if !ok || leaf.Kind != routepolicy.ExecutionKindProvider || leaf.Card.Provider == "" {
		return allocationPick{}, sessionErr("allocation_not_entered", "the selection does not end at a provider")
	}
	if pick.Want.Provider != "" && pick.Want.Provider != leaf.Card.Provider {
		return allocationPick{}, sessionErr("allocation_not_entered", "the selection leaf does not match its want")
	}
	if pick.Want.Model != "" && pick.Want.Model != a.publicModel {
		return allocationPick{}, sessionErr("allocation_not_entered", "the selection model does not match the frozen model")
	}
	if a.publicModel == "" {
		return allocationPick{}, sessionErr("allocation_not_entered", "the frozen public model is unavailable")
	}
	result := allocationPick{provider: leaf.Card.Provider, path: store.AllocationPath{Source: append([]routepolicy.Step(nil), leaf.Source...)}}
	decisions := make(map[string]capacity.SelectDecision, len(pick.Decisions))
	for _, decision := range pick.Decisions {
		decisions[decision.NodeKey] = decision
	}
	seen := make(map[string]store.AllocationMember)
	for _, key := range pick.Path {
		node, ok := index[key]
		if !ok || node.Kind != routepolicy.KindAllocation {
			continue
		}
		decision, ok := decisions[node.Key]
		if !ok {
			return allocationPick{}, sessionErr("allocation_not_entered", "the selection lost an allocation decision")
		}
		child, ok := index[decision.MemberKey]
		if !ok || !executionDirectChild(node, decision.MemberKey) {
			return allocationPick{}, sessionErr("allocation_not_entered", "the allocation member is not in the frozen tree")
		}
		member := allocationMemberOf(child)
		if member.Kind == "" {
			return allocationPick{}, sessionErr("allocation_not_entered", "the allocation member is invalid")
		}
		if previous, ok := seen[node.GroupID]; ok {
			if previous != member {
				return allocationPick{}, sessionErr("allocation_not_entered", "the shared allocation group selected two members")
			}
			continue
		}
		seen[node.GroupID] = member
		epoch, ok := a.epochs[node.GroupID]
		if !ok {
			return allocationPick{}, sessionErr("allocation_not_entered", "the allocation epoch is unavailable")
		}
		if _, has := a.bindings[node.GroupID]; has {
			if valid, bound := a.validBinding(node); bound && valid.Member != member {
				// Only a member whose every leaf refuses this request's thinking
				// intent may be left while the old binding remains in force. The
				// typed refusal is not a re-ranking: CapacityTree exposed the other
				// frozen member for exactly this case. A legal HTTP fallback may
				// also propose a new outer member; EnterAllocationPath keeps the
				// existing row and only writes nodes that are actually missing.
				rebind := a.late
				if !rebind {
					if boundChild, found := allocationChild(node, valid.Member); found && a.memberPreSendBlocked(boundChild) {
						rebind = true
					}
				}
				if !rebind {
					return allocationPick{}, allocationConflict("the selection changed a bound allocation member")
				}
			}
		}
		revision := int64(0)
		if binding, has := a.bindings[node.GroupID]; has {
			revision = binding.BindingRevision
		}
		result.decisions = append(result.decisions, store.AllocationDecision{
			GroupID: node.GroupID, Member: member, RuleEpoch: epoch, ExpectedRevision: revision,
		})
		result.path.Nodes = append(result.path.Nodes, store.AllocationStep{
			NodeKey: node.Key, GroupID: node.GroupID, Member: member,
		})
		result.groupOrder = append(result.groupOrder, node.GroupID)
	}
	if len(result.decisions) == 0 {
		return allocationPick{}, sessionErr("allocation_not_entered", "the frozen selection does not enter an allocation node")
	}
	return result, nil
}

func (a *AllocationAdmission) continuationPickLocked(continuation allocationContinuation) (allocationPick, error) {
	if len(continuation.path.Nodes) == 0 {
		return allocationPick{}, sessionErr("allocation_not_entered", "the recorded continuation is empty")
	}
	result := allocationPick{
		provider:     continuation.provider,
		path:         store.AllocationPath{Source: append([]routepolicy.Step(nil), continuation.path.Source...)},
		continuation: true,
	}
	for _, node := range continuation.path.Nodes {
		epoch, ok := a.epochs[node.GroupID]
		if !ok {
			return allocationPick{}, sessionErr("allocation_not_entered", "the recorded continuation epoch is unavailable")
		}
		binding, ok := a.bindings[node.GroupID]
		if !ok || binding.Member != node.Member || binding.BindingRevision != node.BindingRevision {
			return allocationPick{}, allocationConflict("the recorded continuation binding changed")
		}
		result.decisions = append(result.decisions, store.AllocationDecision{
			GroupID: node.GroupID, Member: node.Member, RuleEpoch: epoch, ExpectedRevision: binding.BindingRevision,
		})
		result.path.Nodes = append(result.path.Nodes, store.AllocationStep{
			NodeKey: node.NodeKey, GroupID: node.GroupID, Member: node.Member,
		})
		result.groupOrder = append(result.groupOrder, node.GroupID)
	}
	return result, nil
}

func executionPathConnected(items []routepolicy.ExecutionNode, index map[string]routepolicy.ExecutionNode, path []string) bool {
	start := 0
	if path[0] == "" {
		// CapacityTree wraps multiple route items in a synthetic sequential
		// root; the first real key must be one of the frozen route items.
		if len(path) < 2 {
			return false
		}
		start = 1
	}
	first, ok := index[path[start]]
	if !ok {
		return false
	}
	foundRoot := false
	for _, item := range items {
		if item.Key == first.Key {
			foundRoot = true
			break
		}
	}
	if !foundRoot {
		return false
	}
	for i := start + 1; i < len(path); i++ {
		parent, ok := index[path[i-1]]
		if !ok || !executionDirectChild(parent, path[i]) {
			return false
		}
	}
	return true
}

func executionDirectChild(node routepolicy.ExecutionNode, key string) bool {
	for _, child := range node.Children {
		if child.Key == key {
			return true
		}
	}
	return false
}

func allocationMemberOf(node routepolicy.ExecutionNode) store.AllocationMember {
	if node.Card.Provider != "" {
		return store.AllocationMember{Kind: "provider", ID: node.Card.Provider}
	}
	if node.Card.Group != "" {
		return store.AllocationMember{Kind: "group", ID: node.Card.Group}
	}
	return store.AllocationMember{}
}

func (r *Router) CommitAllocation(ctx context.Context, a *AllocationAdmission, pick capacity.Selection, guards ...func(configured.Route, string, uint64) error) (*RequestSelection, string, error) {
	if a == nil || a.router != r {
		return nil, "", sessionErr(CodeInternal, "allocation admission is unavailable")
	}
	a.opMu.Lock()
	defer a.opMu.Unlock()
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, "", err
	}
	a.mu.Lock()
	if a.ended {
		a.mu.Unlock()
		return nil, "", sessionErr("allocation_admission_ended", "allocation admission is already ended")
	}
	if a.committed {
		a.mu.Unlock()
		return nil, "", sessionErr("allocation_admission_committed", "allocation admission is already committed")
	}
	if a.facts == nil {
		a.mu.Unlock()
		return nil, "", sessionErr(CodeInternal, "allocation facts are unavailable")
	}
	view := a.view
	cell := a.cell
	endpoint, hash, requestID := a.endpointID, a.sessionHash, a.requestID
	request, receipt := a.request, a.receipt
	current := a.current
	expectedHead := cloneString(a.expectedHead)
	reason := a.reason
	publicModel := a.publicModel
	late := a.late
	selection := a.selection
	continuation := a.continuation
	a.mu.Unlock()

	if err := a.facts.assertIdle(); err != nil {
		return nil, "", err
	}
	chosen, err := a.resolvePick(pick)
	if err != nil {
		return nil, "", err
	}
	graph := view.Graph()
	useStart := !late && chosen.provider == a.startRoute.ProviderID
	route := a.startRoute
	if !useStart {
		route, err = graph.Route(endpoint, chosen.provider)
	}
	if err != nil || route.ModelID != publicModel {
		return nil, "", sessionErr(CodeConfigConflict, "the frozen allocation target is unavailable")
	}
	route = a.images.apply(route)
	if refusal := a.targetRefusals[chosen.provider]; refusal != nil {
		// The admission pre-check already removed this target from selection.
		// Returning the same typed refusal here keeps a manually supplied or
		// stale pick from reading a credential or writing a binding.
		return nil, "", refusal
	}
	// Carry the start wire through the capacity wait. A different leaf uses
	// the frozen declaration, not the current provider preference.
	wires := make(map[configured.Upstream]protocol.ID)
	if !useStart {
		route, err = selectRouteWire(wires, request, route)
		if err != nil {
			return nil, "", err
		}
	} else if request.Protocol != protocol.SystemOne {
		if wire, ok := route.WireProtocol(); ok {
			wires[wireKey(route.ProviderID, route.ModelID)] = wire
		}
	}
	selected, err := gateway.ValidateSelectedRequestResult(request, route)
	if err != nil {
		return nil, "", err
	}
	selected, learnedRefusal := r.SelectEligibleSend(route, selected, a.eligibility)
	if learnedRefusal != nil {
		return nil, "", learnedRefusal
	}
	key, order, err := r.resolveOutsideAuthority(ctx, route)
	if err != nil {
		return nil, "", err
	}
	for _, guard := range guards {
		if guard == nil {
			continue
		}
		if err := guard(route, key, order); err != nil {
			return nil, "", err
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, "", err
	}
	r.runtime.DecisionRW.RLock()
	if r.selections[endpoint] != cell {
		r.runtime.DecisionRW.RUnlock()
		return nil, "", sessionErr(CodeConfigConflict, "endpoint was removed or replaced")
	}
	if r.pendingCleanup[endpoint] {
		r.runtime.DecisionRW.RUnlock()
		return nil, "", sessionErr("store_unavailable", "link cleanup is unavailable")
	}
	if err := r.AllocationFence(); err != nil {
		r.runtime.DecisionRW.RUnlock()
		return nil, "", err
	}
	if err := r.checkFrozenEpochs(endpoint, chosen.decisions); err != nil {
		r.runtime.DecisionRW.RUnlock()
		a.facts.setReason("rules_changed")
		return nil, "", err
	}
	currentView := r.runtime.Load()
	if currentView == nil || currentView.Graph() == nil {
		r.runtime.DecisionRW.RUnlock()
		return nil, "", sessionErr(CodeConfigConflict, "configuration is unavailable")
	}
	currentRoute, routeErr := currentView.Graph().Route(endpoint, chosen.provider)
	if routeErr != nil || !configured.SameTarget(route, currentRoute) || currentRoute.ModelID != route.ModelID {
		r.runtime.DecisionRW.RUnlock()
		a.facts.setReason("target_removed")
		return nil, "", sessionErr(CodeConfigConflict, "the frozen allocation target changed")
	}
	if chosen.continuation && currentView != view {
		currentTree, treeErr := currentView.Graph().ExecutionTree(endpoint, receipt)
		proof := &AllocationAdmission{view: currentView, endpointID: endpoint, tree: currentTree, epochs: a.epochs}
		provider, valid := proof.validFrozenContinuation(continuation.path, a.bindings)
		if treeErr != nil || !valid || provider != chosen.provider {
			r.runtime.DecisionRW.RUnlock()
			return nil, "", sessionErr(CodeConfigConflict, "the frozen continuation source changed")
		}
	}
	if late {
		r.runtime.DecisionRW.RUnlock()
		return r.commitAllocationEntry(ctx, a, selection, chosen, key, pick.Path)
	}
	state, err := r.acquire(turnKey{SessionHMAC: hash, EndpointID: endpoint}, receipt)
	if err != nil {
		r.runtime.DecisionRW.RUnlock()
		return nil, "", err
	}
	r.runtime.DecisionRW.RUnlock()
	defer r.release(state)

	// Reserve the local turn order under a short session lock, then leave it
	// before any store I/O. nextSeq only advances after the CAS; reservedSeq
	// keeps a failed reservation from letting a later turn reuse its order.
	state.mu.Lock()
	if len(state.pending) > 0 {
		state.mu.Unlock()
		return nil, "", sessionErr(CodeFinalizePending, "session terminal metadata is pending")
	}
	seq, err := state.reserveTurnSequence()
	state.mu.Unlock()
	if err != nil {
		return nil, "", err
	}

	observation := a.facts.commitSnapshot(reason)
	turn := store.AllocationTurnStart{
		Turn: store.TurnStartInput{
			RequestID: requestID,
			Binding: store.TurnBinding{
				SessionHash: hash, EndpointID: endpoint, ProviderID: route.ProviderID,
				ModelID: route.ModelID, CreatedAtMS: receipt.UnixMilli(), LastActivityAtMS: receipt.UnixMilli(),
			},
			UpstreamModel: route.UpstreamModel, ConfigRevision: view.Revision(),
			TurnKind: request.TurnKind, Decision: "new_session",
			SelectionGeneration: current.Generation, StartedAtMS: receipt.UnixMilli(),
		},
		ExpectedHead: expectedHead,
		Decisions:    chosen.decisions,
		Path:         chosen.path,
		Observation:  observation,
	}
	commit, err := r.store.StartAllocationTurn(ctx, turn)
	if err != nil {
		if errors.Is(err, store.ErrAllocationConflict) {
			return nil, "", allocationConflict("the initial allocation binding changed")
		}
		return nil, "", sessionErr("store_unavailable", "allocation turn persistence is unavailable")
	}
	prepared := a.detachPreparedState()
	if prepared != nil {
		defer r.release(prepared)
	}
	a.facts.commit(commit.Path, observation.Waits...)
	confirmed, factsVersion, owner := a.facts.ownerSnapshot()
	if r.beforeAllocationLivePublish != nil {
		r.beforeAllocationLivePublish()
	}
	cursor := append([]string(nil), pick.Path...)
	if chosen.continuation {
		cursor = allocationCursorFromSource(chosen.path.Source)
		if len(a.tree.Items) > 1 {
			cursor = append([]string{""}, cursor...)
		}
	}
	run := newAllocationRun(a.tree, a.bindings, a.epochs, a.publicModel, a.tokens, &commit.Path, cursor)
	run.setTargetRefusals(a.targetRefusals)

	next := RuntimeObservation{SessionHMAC: hash, EndpointID: endpoint}
	state.mu.Lock()
	if old := state.observation.Load(); old != nil {
		next = copyRuntimeObservation(*old)
	}
	latest := seq > state.nextSeq
	state.admitTurnSequence(seq)
	if latest {
		next.ProviderID = route.ProviderID
		if next.AllocationRequestID != requestID {
			next.AllocationRequestID = requestID
			next.Allocation = nil
			next.allocationVersion = 0
		}
	}
	next.LastActivityMS = max(next.LastActivityMS, receipt.UnixMilli())
	next.Inflight++
	state.observation.Store(&next)
	state.mu.Unlock()
	r.runtime.logicalInflight.Add(1)
	done := new(atomic.Bool)
	a.facts.attachLive(state, seq, done)
	publishAllocationLive(state, endpoint, hash, owner, confirmed, false, factsVersion, seq, done)

	planResult, planErr := graph.Plan(endpoint, receipt)
	if planErr != nil {
		planResult = routepolicy.Plan{}
	}
	plan := planResult.Providers()
	ep, _ := graph.Endpoint(endpoint)
	hot := ""
	hotExpiresAtMS := int64(0)
	if !protocol.IsDecision(request.Protocol) {
		hot, hotExpiresAtMS = r.hotProviderInfo(state, graph, route.ModelID)
	}
	frozen := freezeAttempts(request, route, plan, ep.Attempts, graph, hot, hotExpiresAtMS, a.images)
	frozen.wires = wires
	frozen.initialKey, frozen.initialOrder = key, order
	frozen.eligibility = a.eligibility
	a.mu.Lock()
	a.committed = true
	facts := a.facts
	a.mu.Unlock()
	return &RequestSelection{
		CredentialOrder: order, failover: frozen, frozenView: view, Route: route,
		ViewRevision: view.Revision(), ClientProtocol: request.Protocol, Current: current,
		SessionHMAC: hash, RequestID: requestID, TurnKind: request.TurnKind,
		Decision: "new_session", StartedAt: receipt, Seq: seq,
		Body: selected.Body, ClientBody: request.Body, ThinkingRequirement: selected.Thinking, ConversionLossy: selected.Lossy, ToolNames: selected.ToolNames, completed: done, state: state, cell: cell,
		allocationFacts: facts, allocationRules: allocationRuleIdentities(view, endpoint),
		allocation: run, eligibility: a.eligibility,
	}, key, nil
}

func (r *Router) commitAllocationEntry(ctx context.Context, a *AllocationAdmission, sel *RequestSelection, chosen allocationPick, key string, cursor []string) (*RequestSelection, string, error) {
	if sel == nil || a == nil || a.facts == nil {
		return nil, "", sessionErr(CodeInternal, "the allocation entry selection is unavailable")
	}
	reason := a.entryReason
	if reason == "" {
		reason = "http_failover"
	}
	endpoint, hash, requestID := a.endpointID, a.sessionHash, a.requestID
	if sel.state != nil {
		sel.state.mu.Lock()
		pending := len(sel.state.pending) > 0
		sel.state.mu.Unlock()
		if pending {
			return nil, "", sessionErr(CodeFinalizePending, "session terminal metadata is pending")
		}
	}
	if sel.completed != nil && sel.completed.Load() {
		return nil, "", sessionErr("allocation_request_terminal", "the request is already complete")
	}
	record, sequence, err := a.facts.advanceForEntry(reason)
	if err != nil {
		return nil, "", err
	}
	committed := false
	defer func() {
		if !committed {
			a.facts.cancelEntrySequence(sequence)
		}
	}()
	expectedHead := requestID
	start := store.AllocationEntryStart{
		RequestID: requestID, SessionHash: hash, EndpointID: endpoint, ModelID: sel.Route.ModelID,
		ExpectedHead: &expectedHead,
		Decisions:    chosen.decisions,
		Path:         chosen.path,
		Observation:  record,
	}
	entered, err := r.store.EnterAllocationPath(ctx, start)
	if err != nil {
		if ctx.Err() != nil {
			return nil, "", ctx.Err()
		}
		if errors.Is(err, store.ErrAllocationConflict) {
			return nil, "", allocationConflict("the allocation entry path changed: %v", err)
		}
		return nil, "", sessionErr("store_unavailable", "allocation entry persistence is unavailable")
	}
	a.facts.adoptEntryObservation(entered.Observation, record.Waits...)
	actual := cloneAllocationPath(entered.ActualPath)
	a.mu.Lock()
	a.actualPath = &actual
	a.committed = true
	a.mu.Unlock()
	if sel.allocation == nil {
		sel.allocation = newAllocationRun(a.tree, a.bindings, a.epochs, a.publicModel, a.tokens, nil, nil)
	}
	sel.allocation.setTargetRefusals(a.targetRefusals)
	sel.allocation.setEntry(actual, cursor)
	committed = true
	confirmed, factsVersion, owner := a.facts.ownerSnapshot()
	if r.beforeAllocationLivePublish != nil {
		r.beforeAllocationLivePublish()
	}
	publishAllocationLive(sel.state, endpoint, hash, owner, confirmed, false, factsVersion, sel.Seq, sel.completed)
	return sel, key, nil
}

func (f *AllocationFacts) setReason(reason string) {
	if f == nil {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.ended || f.reason == reason {
		return
	}
	f.reason = reason
	if f.sequence < math.MaxInt64 {
		f.sequence++
	}
	f.bumpLocked()
}

func (f *AllocationFacts) assertIdle() error {
	if f == nil {
		return sessionErr(CodeInternal, "allocation facts are unavailable")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.ended || f.finalizing {
		return sessionErr("allocation_facts_closed", "allocation facts are closed")
	}
	if f.waitKind != "" {
		return sessionErr("allocation_wait_active", "an allocation wait is still open")
	}
	return nil
}

func (f *AllocationFacts) commitSnapshot(reason string) *store.AllocationRecord {
	f.mu.Lock()
	defer f.mu.Unlock()
	record := f.writeSnapshotLocked()
	record.State = "bound"
	record.Reason = reason
	record.Path = nil
	f.preAdmission = false
	return &record
}

func (r *Router) checkFrozenEpochs(endpoint string, decisions []store.AllocationDecision) error {
	state := r.allocationPublicationState()
	if state == nil || state.phase != AllocationPublicationReady {
		return sessionErr(CodeAllocationPublicationUnavailable, "allocation publication is unavailable")
	}
	for _, decision := range decisions {
		epoch, ok := state.epochs[allocationEpochKey{endpointID: endpoint, groupID: decision.GroupID}]
		if !ok || epoch.Epoch != decision.RuleEpoch {
			return sessionErr(CodeConfigConflict, "the allocation rule epoch changed")
		}
	}
	return nil
}

// allocationPathDecisions projects a confirmed allocation path into the
// durable epoch keys checked by the publication fence. The path already
// carries the exact rule epoch and binding revision captured by its transaction.
func allocationPathDecisions(path store.AllocationPath) []store.AllocationDecision {
	decisions := make([]store.AllocationDecision, 0, len(path.Nodes))
	for _, node := range path.Nodes {
		decisions = append(decisions, store.AllocationDecision{
			GroupID: node.GroupID, Member: node.Member,
			RuleEpoch: node.RuleEpoch, ExpectedRevision: node.BindingRevision,
		})
	}
	return decisions
}

func (r *Router) checkAllocationPathEpochs(endpoint string, path store.AllocationPath) error {
	return r.checkFrozenEpochs(endpoint, allocationPathDecisions(path))
}

func (r *Router) RefreshAllocation(ctx context.Context, a *AllocationAdmission) error {
	return r.refreshAllocation(ctx, a, nil)
}

// RefreshAllocationEntry retries a late CAS only when a binding changed. An
// unchanged binding cannot resolve a conflict in the head or durable evidence.
func (r *Router) RefreshAllocationEntry(ctx context.Context, a *AllocationAdmission, conflict error) error {
	return r.refreshAllocation(ctx, a, conflict)
}

func (r *Router) refreshAllocation(ctx context.Context, a *AllocationAdmission, unchangedConflict error) error {
	if a == nil || a.router != r {
		return sessionErr(CodeInternal, "allocation admission is unavailable")
	}
	a.opMu.Lock()
	defer a.opMu.Unlock()
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	a.mu.Lock()
	if a.committed {
		a.mu.Unlock()
		return sessionErr("allocation_admission_committed", "allocation admission is already committed")
	}
	if a.ended {
		a.mu.Unlock()
		return sessionErr("allocation_admission_ended", "allocation admission is already ended")
	}
	endpoint, hash, requestID := a.endpointID, a.sessionHash, a.requestID
	late := a.late
	a.mu.Unlock()
	state, err := r.store.LoadAllocationState(ctx, hash, endpoint)
	if err != nil {
		return sessionErr("store_unavailable", "allocation state is unavailable")
	}
	if late && (state.HeadRequestID == nil || *state.HeadRequestID != requestID) {
		return allocationConflict("the allocation entry request lost the session head")
	}
	sameHead := a.expectedHead == nil && state.HeadRequestID == nil ||
		a.expectedHead != nil && state.HeadRequestID != nil && *a.expectedHead == *state.HeadRequestID
	if a.checkEntry && a.request.TurnKind == "continuation" && !sameHead {
		return sessionErr(CodeConfigConflict, "the frozen continuation head changed")
	}
	bindings := make(map[string]store.AllocationStep, len(state.Bindings))
	for _, binding := range state.Bindings {
		bindings[binding.GroupID] = binding
	}
	if a.checkEntry && a.continuation != nil {
		provider, valid := a.validFrozenContinuation(a.continuation.path, bindings)
		if !equalAllocationPath(state.Continuation, &a.continuation.path) || !valid || provider != a.continuation.provider {
			return sessionErr(CodeConfigConflict, "the frozen continuation source changed")
		}
	}
	a.mu.Lock()
	if unchangedConflict != nil && maps.Equal(a.bindings, bindings) {
		a.mu.Unlock()
		return unchangedConflict
	}
	if !late {
		a.expectedHead = cloneString(state.HeadRequestID)
	}
	a.bindings = bindings
	// A conflict refresh adopts the winning head and bindings, but a captured
	// continuation is only this admission's when the winning durable state still
	// carries the exact head, path, source occurrence, epoch and revision. A
	// legacy Begin may have replaced the head in the same transaction that
	// removed the continuation; in that case the old path must not be revived.
	if continuation := a.continuation; continuation != nil {
		if state.HeadRequestID == nil || *state.HeadRequestID != continuation.head ||
			state.Continuation == nil || !equalAllocationPath(state.Continuation, &continuation.path) {
			a.continuation = nil
		} else if provider, ok := a.validFrozenContinuation(*state.Continuation, bindings); !ok || provider != continuation.provider {
			a.continuation = nil
		} else if !r.frozenContinuationEpochsCurrent(endpoint, *state.Continuation) {
			a.continuation = nil
		}
	}
	a.mu.Unlock()
	return nil
}

func (r *Router) frozenContinuationEpochsCurrent(endpoint string, path store.AllocationPath) bool {
	decisions := make([]store.AllocationDecision, 0, len(path.Nodes))
	for _, node := range path.Nodes {
		decisions = append(decisions, store.AllocationDecision{GroupID: node.GroupID, RuleEpoch: node.RuleEpoch})
	}
	return r.checkFrozenEpochs(endpoint, decisions) == nil
}

// AbandonAllocationAdmission releases an uncommitted admission that local
// request validation rejected before any allocation transaction. It writes no
// invalidated request/observation row, so an initial validation failure keeps
// zero durable admission and attempt metadata. A late admission only detaches
// its temporary reference from the original request.
func (r *Router) AbandonAllocationAdmission(a *AllocationAdmission) {
	if a == nil || a.router != r {
		return
	}
	a.opMu.Lock()
	defer a.opMu.Unlock()
	a.mu.Lock()
	if a.ended || a.committed {
		a.mu.Unlock()
		return
	}
	a.ended = true
	prepared := a.preparedState
	a.preparedState = nil
	late, facts, requestID := a.late, a.facts, a.requestID
	a.mu.Unlock()
	if !late && facts != nil {
		facts.clearLive()
	}
	if prepared != nil {
		prepared.closePreOwner(requestID)
		r.release(prepared)
	}
}

func (r *Router) EndAllocationAdmission(ctx context.Context, a *AllocationAdmission, code string) error {
	if a == nil || a.router != r {
		return sessionErr(CodeInternal, "allocation admission is unavailable")
	}
	a.opMu.Lock()
	defer a.opMu.Unlock()
	if ctx == nil {
		ctx = context.Background()
	}
	a.mu.Lock()
	if a.ended {
		a.mu.Unlock()
		return sessionErr("allocation_admission_ended", "allocation admission is already ended")
	}
	if a.committed {
		a.mu.Unlock()
		return sessionErr("allocation_admission_committed", "allocation admission is already committed")
	}
	view := a.view
	endpoint, hash, requestID := a.endpointID, a.sessionHash, a.requestID
	request, receipt := a.request, a.receipt
	current := a.current
	startRoute := a.startRoute
	facts := a.facts
	late := a.late
	a.mu.Unlock()
	if view == nil || view.Graph() == nil || facts == nil {
		return sessionErr(CodeInternal, "allocation admission is unavailable")
	}
	if late {
		// The original request still owns its facts and terminal chain. Late
		// preparation only releases this admission; a zero-send local end would
		// erase its real legacy/allocation attempt prefix.
		a.mu.Lock()
		if a.ended || a.committed {
			a.mu.Unlock()
			return sessionErr("allocation_admission_ended", "allocation admission is already ended")
		}
		a.ended = true
		prepared := a.preparedState
		a.preparedState = nil
		a.mu.Unlock()
		if prepared != nil {
			r.release(prepared)
		}
		return nil
	}
	record, err := facts.closeInvalidated()
	if err != nil {
		return err
	}
	a.mu.Lock()
	if a.ended || a.committed {
		a.mu.Unlock()
		return sessionErr("allocation_admission_ended", "allocation admission is already ended")
	}
	a.ended = true
	prepared := a.preparedState
	a.preparedState = nil
	a.mu.Unlock()
	if prepared != nil {
		defer r.release(prepared)
	}
	route := startRoute
	if resolved, err := view.Graph().Route(endpoint, current.ProviderID); err == nil {
		route = resolved
	}
	status := "failed"
	if code == "cancelled" || code == "router_draining" || errors.Is(ctx.Err(), context.Canceled) {
		status = "cancelled"
	}
	if code == "" || !validAllocationCode(code) {
		code = "allocation_unavailable"
	}
	finished := r.now().UTC().UnixMilli()
	dispatchStarted := false
	completion := store.Completion{
		RequestID: requestID, Status: status, CommitState: "no",
		FinishedAtMS: &finished, ErrorCode: &code, DispatchStarted: &dispatchStarted,
	}
	turn := store.TurnStartInput{
		RequestID: requestID,
		Binding: store.TurnBinding{
			SessionHash: hash, EndpointID: endpoint, ProviderID: route.ProviderID,
			ModelID: route.ModelID, CreatedAtMS: receipt.UnixMilli(), LastActivityAtMS: receipt.UnixMilli(),
		},
		UpstreamModel: route.UpstreamModel, ConfigRevision: view.Revision(),
		TurnKind: request.TurnKind, Decision: "new_session",
		SelectionGeneration: current.Generation, StartedAtMS: receipt.UnixMilli(),
	}
	if err := r.store.RecordAllocationLocalEnd(ctx, turn, completion, &record); err != nil {
		facts.clearLive()
		return sessionErr("store_unavailable", "allocation local end is unavailable")
	}
	facts.record(record)
	facts.clearLive()
	return nil
}

func validAllocationCode(code string) bool {
	if len(code) < 1 || len(code) > 64 {
		return false
	}
	for i := 0; i < len(code); i++ {
		if (code[i] >= 'a' && code[i] <= 'z') || (code[i] >= '0' && code[i] <= '9') || code[i] == '_' {
			continue
		}
		return false
	}
	return true
}

func (r *Router) FlushAllocationFacts(ctx context.Context, f *AllocationFacts) error {
	if f == nil {
		return sessionErr(CodeInternal, "allocation facts are unavailable")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	f.mu.Lock()
	if f.ended || f.finalizing {
		f.mu.Unlock()
		return sessionErr("allocation_facts_closed", "allocation facts are closed")
	}
	record, update := f.snapshotLocked(), f.writeSnapshotLocked()
	persisted, stateRef := f.persisted, f.stateRef
	entrySequence, endpoint, hash := f.entrySequence, f.endpointID, f.sessionHash
	stateSeq, stateDone, version := f.stateSeq, f.stateDone, f.version
	owner := allocationOwner{
		requestID: f.requestID, model: f.model, receivedAt: f.receivedAt,
		generation: f.generation, preAdmission: f.preAdmission, base: f.stateBase,
	}
	f.mu.Unlock()
	if r.beforeAllocationLivePublish != nil {
		r.beforeAllocationLivePublish()
	}
	if !persisted {
		publishAllocationLive(stateRef, endpoint, hash, owner, record, true, version, stateSeq, stateDone)
		return nil
	}
	if entrySequence != 0 && record.Sequence == entrySequence {
		// EnterAllocationPath owns this exact version. Persisting the same
		// sequence here with a provisional path would make an otherwise valid
		// entry conflict on identical-version-different-content. The entry
		// result publishes the live facts; a provisional copy must not win.
		return nil
	}
	if err := r.store.RecordAllocation(ctx, owner.requestID, update); err != nil {
		return sessionErr("store_unavailable", "allocation facts could not be persisted")
	}
	f.mu.Lock()
	f.acknowledgeWaitsLocked(update.Waits)
	f.mu.Unlock()
	publishAllocationLive(stateRef, endpoint, hash, owner, record, false, version, stateSeq, stateDone)
	return nil
}

// closePreOwner retires this request's pre-admission publication token under
// the single state lock. It never publishes or mutates facts.
func (s *turnState) closePreOwner(requestID string) {
	if s == nil || requestID == "" {
		return
	}
	s.mu.Lock()
	if s.preOwner == requestID {
		s.preOwner = ""
	}
	s.mu.Unlock()
}

func (a *AllocationAdmission) detachPreparedState() *turnState {
	if a == nil {
		return nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	state := a.preparedState
	a.preparedState = nil
	return state
}

// publishAllocationLive attaches one request's bounded facts to the existing
// per-session observation. It never creates a second store or a fake parent
// row. Before the first commit it may create a session observation only when
// none exists; it never overwrites an active or older request's live facts.
// A pre-admission owner also has to prove that it is still the session's
// designated pre-owner at the baseline it captured: commit, end, cancel or a
// newer head clears that token, so a delayed clone cannot revive a wait.
func publishAllocationLive(state *turnState, endpoint, hash string, owner allocationOwner, record store.AllocationRecord, allowCreate bool, version uint64, currentSeq uint64, currentDone *atomic.Bool) {
	if state == nil || owner.requestID == "" {
		return
	}
	requestID := owner.requestID
	state.mu.Lock()
	defer state.mu.Unlock()
	old := state.observation.Load()
	if old == nil {
		if !allowCreate {
			return
		}
		old = &RuntimeObservation{SessionHMAC: hash, EndpointID: endpoint}
	}
	if owner.preAdmission {
		// Only the current pre-owner, still at its captured baseline and with
		// no terminal barrier, may publish. Its observation must not already
		// belong to a different request.
		if state.preOwner != requestID || state.nextSeq != owner.base || len(state.pending) != 0 {
			return
		}
		if old.AllocationRequestID != "" && old.AllocationRequestID != requestID {
			return
		}
		if old.ProviderID != "" || old.CompletedSeq != 0 || old.Inflight != 0 {
			return
		}
	} else {
		if old.AllocationRequestID != "" && old.AllocationRequestID != requestID {
			return
		}
		if state.preOwner == requestID {
			// The admitted request itself owns the live facts now.
			state.preOwner = ""
		}
		if currentSeq != 0 {
			// Every publication, even one that already sees its own request id
			// in the observation, must prove that the request still owns the
			// latest applied turn and has not sealed its terminal facts.
			if currentDone == nil || currentSeq != state.nextSeq || currentDone.Load() {
				return
			}
		} else if old.AllocationRequestID != requestID && (old.ProviderID != "" || old.CompletedSeq != 0 || old.Inflight != 0) {
			// A request without an applied turn may only attach facts when no
			// active live metadata exists. An older request's provider state
			// must not be rewritten as this request.
			return
		}
	}
	if old.AllocationRequestID == requestID && old.allocationVersion >= version {
		// A strictly newer local version already published; an equal or older
		// snapshot may still describe a different state at the same durable
		// sequence and must not cross it.
		return
	}
	next := copyRuntimeObservation(*old)
	copied := cloneAllocationRecord(&record)
	next.AllocationRequestID = requestID
	next.Allocation = copied
	next.AllocationModel = owner.model
	next.AllocationReceivedAt = owner.receivedAt
	next.AllocationGeneration = owner.generation
	next.AllocationPreAdmission = owner.preAdmission
	next.allocationVersion = version
	state.observation.Store(&next)
}

// publishAllocationFinal publishes a terminal or metadata-barrier record even
// after End has sealed the request's normal live facts. It still requires the
// request's own applied turn sequence and request id: a newer head or a stale
// view can never receive an old terminal path.
func publishAllocationFinal(state *turnState, record store.AllocationRecord, requestID string, version uint64, currentSeq uint64) {
	if state == nil {
		return
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	publishAllocationFinalLocked(state, record, requestID, version, currentSeq)
}

// publishAllocationFinalLocked requires state.mu so the terminal caller can
// share its publication fence with the effective outcome.
func publishAllocationFinalLocked(state *turnState, record store.AllocationRecord, requestID string, version uint64, currentSeq uint64) {
	old := state.observation.Load()
	if old == nil || (old.AllocationRequestID != "" && old.AllocationRequestID != requestID) {
		return
	}
	if currentSeq != 0 && currentSeq != state.nextSeq {
		return
	}
	if old.AllocationRequestID == requestID && old.allocationVersion >= version {
		return
	}
	next := copyRuntimeObservation(*old)
	copied := cloneAllocationRecord(&record)
	next.AllocationRequestID = requestID
	next.Allocation = copied
	next.allocationVersion = version
	state.observation.Store(&next)
}

func (f *AllocationFacts) clearLive() {
	if f == nil {
		return
	}
	f.mu.Lock()
	state := f.stateRef
	requestID := f.requestID
	f.mu.Unlock()
	if state == nil {
		return
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.preOwner == requestID {
		state.preOwner = ""
	}
	old := state.observation.Load()
	if old != nil && old.AllocationRequestID == requestID && old.Inflight == 0 {
		state.observation.Store(nil)
	}
}

func cloneAllocationPath(path store.AllocationPath) store.AllocationPath {
	out := store.AllocationPath{Source: append([]routepolicy.Step(nil), path.Source...)}
	if path.Nodes != nil {
		out.Nodes = append([]store.AllocationStep(nil), path.Nodes...)
	}
	return out
}

func cloneAllocationRecord(in *store.AllocationRecord) *store.AllocationRecord {
	if in == nil {
		return nil
	}
	out := *in
	if in.Path != nil {
		path := cloneAllocationPath(*in.Path)
		out.Path = &path
	}
	if in.Attempts != nil {
		out.Attempts = make([]store.AllocationAttempt, len(in.Attempts))
		for i, attempt := range in.Attempts {
			out.Attempts[i] = attempt
			if attempt.Path != nil {
				path := cloneAllocationPath(*attempt.Path)
				out.Attempts[i].Path = &path
			}
		}
	}
	if in.Waits != nil {
		out.Waits = append([]store.AllocationWait(nil), in.Waits...)
	}
	return &out
}
