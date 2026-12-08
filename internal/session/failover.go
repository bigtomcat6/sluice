package session

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"sluice/internal/configured"
	"sluice/internal/credentials"
	"sluice/internal/gateway"
	"sluice/internal/protocol"
	"sluice/internal/routepolicy"
	"sluice/internal/store"
	"sluice/internal/upstream"
)

const CodeFinalizePending = "session_finalize_pending"

// errFinalizationReadbackPending is retryable: the terminal transaction is
// already durable, but the allocation record read or its local confirmation
// did not complete. The queue owns the bounded retry and never re-finalizes.
var errFinalizationReadbackPending = errors.New("allocation terminal readback is not confirmed")

type effectiveOutcome struct{ provider, model string }
type failoverRequest struct {
	mu         sync.Mutex
	original   gateway.ValidatedRequest
	candidates []string
	// Allocation remains provider-based. Strict candidates and tickets use local instance identity.
	instance        bool
	targets         []configured.Upstream
	startedTargets  map[configured.Upstream]bool
	initialSelected gateway.SelectedRequest
	// fastAdmission records whether initialSelected used the request-level
	// admission analysis; it never changes ordering, bodies or eligibility.
	fastAdmission bool
	budget        gateway.RequestBudget
	// Unlimited routes exhaust the frozen plan; their limit is only the
	// persistence bound. Numeric routes use their configured send budget.
	limit     int64
	unlimited bool
	// The initial target's credential was read during admission under the same
	// frozen view. Reuse it once for the first real send to avoid a second
	// read; any later or different target resolves at BeginAttempt.
	initialProvider string
	initialKey      string
	initialOrder    uint64
	// hot is the session's cache-hot provider when it survived candidate
	// deduplication and model filtering. It is immutable after freeze. The
	// expiry is the trusted last answer plus the provider cache TTL captured at
	// the same instant; later TTL reads never retarget this request.
	hot            string
	hotExpiresAtMS int64
	// shrink is the separate cache-affine target used only by the
	// capacity-shrink wait. It never reorders candidates.
	shrink  *shrinkAffinity
	started map[string]bool
	next    int64 // latest durable attempt ordinal, never refunded
	sends   int64 // reserved by leases; only a settled quota refusal can refund one
	outcome *atomic.Pointer[effectiveOutcome]
	// retryPermits records the one allocation resend permit issued for a
	// durable attempt number. It is bounded by the route's attempts value and
	// makes a consumed 429 outcome unusable twice.
	retryPermits map[int64]*AllocationRetryPermit
	// shortRetry is the one legacy same-provider resend permit issued after the
	// frozen candidates are exhausted by a durable short 429. It never exceeds
	// the route's attempts budget.
	shortRetry *Short429RetryPermit
	// eligibility is the admission-time learned-evidence snapshot set shared by
	// every phase of this request.
	eligibility *EligibilityFence
	// imagePreSkips are zero-send instance-target skips discovered while
	// freezing image capability. The dispatcher writes them once the request
	// has a durable row; they never consume an attempt.
	imagePreSkips []ImagePreSkip
	// imageCapabilities freezes each target's resolved image answer at
	// admission. A later startup refresh updates only later requests; the
	// frozen view's resolver must not change this accepted request's candidates.
	// Legacy links use the public model key; instance links use the local key.
	imageCapabilities frozenImages
	// instanceAllocation preserves the frozen instance allocation groups for
	// dispatcher capacity selection. A fixed target and an ordinary instance
	// route leave this nil.
	instanceAllocation []InstanceAllocationGroup
	// wires is the admission-frozen effective wire protocol per exact target.
	// It is written only while admission builds the plan and read afterwards,
	// so it never follows a live preference change.
	wires map[configured.Upstream]protocol.ID
}

type frozenImages map[configured.Upstream]bool

func (images frozenImages) remember(route configured.Route) {
	target := configured.Upstream{Provider: route.ProviderID, Model: route.ModelID}
	if _, found := images[target]; !found && route.Capabilities != nil {
		images[target] = route.Capabilities.Images
	}
}

func (images frozenImages) apply(route configured.Route) configured.Route {
	if supported, found := images[configured.Upstream{Provider: route.ProviderID, Model: route.ModelID}]; found && route.Capabilities != nil {
		capabilities := *route.Capabilities
		capabilities.Images = supported
		route.Capabilities = &capabilities
	}
	return route
}

// freezeAttempts freezes one request's candidates: the start provider (a live
// continuation's bound provider, else the current primary) followed by the
// deduplicated admission-time plan order, filtered to providers supporting the
// frozen model. A hot provider is remembered separately even when it is the
// start point; only a non-start hot provider is moved to second place.
// limit bounds the real sends independently of skip records.
func freezeAttempts(request gateway.ValidatedRequest, initial configured.Route, plan []string, attempts int, graph *configured.Graph, hot string, hotExpiresAtMS int64, images frozenImages) *failoverRequest {
	request.Body = append(json.RawMessage(nil), request.Body...)
	if images == nil {
		images = make(frozenImages, len(plan)+1)
	}
	images.remember(initial)
	ids := []string{initial.ProviderID}
	for _, id := range plan {
		if slices.Contains(ids, id) {
			continue
		}
		// Retained continuations can use an older public model. Filter before I/O.
		candidate, err := graph.RouteModel(initial.EndpointID, id, initial.ModelID)
		if err != nil {
			continue
		}
		ids = append(ids, id)
		images.remember(candidate)
	}
	hotProvider := ""
	if hot != "" && slices.Contains(ids, hot) {
		hotProvider = hot
		if hot != initial.ProviderID {
			ordered := make([]string, 0, len(ids))
			ordered = append(ordered, ids[0], hot)
			for _, id := range ids[1:] {
				if id != hot {
					ordered = append(ordered, id)
				}
			}
			ids = ordered
		}
	} else {
		hotExpiresAtMS = 0
	}
	return &failoverRequest{original: request, candidates: ids, limit: attemptBudget(attempts), unlimited: attempts == routepolicy.UnlimitedAttempts, initialProvider: initial.ProviderID, hot: hotProvider, hotExpiresAtMS: hotExpiresAtMS, started: map[string]bool{}, outcome: new(atomic.Pointer[effectiveOutcome]), imageCapabilities: images, wires: make(map[configured.Upstream]protocol.ID)}
}

func attemptBudget(attempts int) int64 {
	if attempts == routepolicy.UnlimitedAttempts {
		return store.MaxAttempts
	}
	return int64(max(1, min(routepolicy.MaxAttempts, attempts)))
}

// legacyToolCandidates preserves order while filtering tool-incapable targets.
// An image mismatch is terminal, never an implicit media fallback.
func legacyToolCandidates(request gateway.ValidatedRequest, graph *configured.Graph, endpointID, modelID, start string, startNeedsTools bool, order []string) ([]string, error) {
	out := make([]string, 0, len(order))
	seen := make(map[string]bool, len(order))
	for _, provider := range order {
		if seen[provider] {
			continue
		}
		seen[provider] = true
		spec, ok := graph.InstanceModelSpec(provider, modelID)
		if ok && spec.Tools && request.Protocol != protocol.OpenAIResponses {
			out = append(out, provider)
			continue
		}
		if provider == start {
			if !startNeedsTools || spec.Tools {
				out = append(out, provider)
			}
			continue
		}
		route, err := graph.RouteModel(endpointID, provider, modelID)
		if err != nil {
			// The frozen order already dropped references it cannot resolve; a
			// capability check never adds one.
			continue
		}
		// Judge a declared native wire directly; only a candidate that must
		// convert keeps the conversion capability audit on its preferred
		// spelling.
		capabilityRoute := route
		if source := request.Protocol; source != "" && source != protocol.SystemOne {
			if wire, ok := route.WithWireProtocol(source); ok {
				capabilityRoute = wire
			}
		}
		needsTools, _, err := gateway.CandidateSourceCapabilities(request, capabilityRoute)
		if err != nil {
			if gateway.IsCandidateIncompatible(err) {
				// This fallback cannot represent the source request at all; skip
				// only it instead of failing the whole frozen plan.
				continue
			}
			return nil, err
		}
		if !needsTools || spec.Tools {
			out = append(out, provider)
		}
	}
	return out, nil
}

// filterLegacyCapabilities drops tool-incapable providers from the frozen
// legacy order. A fixed target or a live continuation is never silently
// rebound: the request is rejected instead. An ordinary start point may move to
// the first eligible provider, which stays within the already frozen candidate
// set.
func filterLegacyCapabilities(request gateway.ValidatedRequest, graph *configured.Graph, endpointID string, route *configured.Route, frozen *failoverRequest, allowRebind bool) error {
	// Image rejection must precede any tool-based selection of another target.
	// A declared inbound wire is judged natively; converting the start point
	// first would refuse content the actual send can carry.
	preflightRoute := *route
	if source := request.Protocol; source != "" && source != protocol.SystemOne {
		if wire, ok := route.WithWireProtocol(source); ok {
			preflightRoute = wire
		}
	}
	needsTools, err := gateway.PreflightLegacySource(request, preflightRoute)
	if err != nil {
		return err
	}
	eligible, err := legacyToolCandidates(request, graph, endpointID, route.ModelID, route.ProviderID, needsTools, frozen.candidates)
	if err != nil {
		return err
	}
	if len(eligible) == 0 {
		return &gateway.Error{Code: gateway.CodeUnsupportedFeature, Detail: "no configured provider supports the complete request"}
	}
	if !slices.Contains(eligible, route.ProviderID) {
		if !allowRebind {
			return &gateway.Error{Code: gateway.CodeUnsupportedFeature, Detail: "the frozen target does not support the complete request"}
		}
		rebound, err := graph.RouteModel(endpointID, eligible[0], route.ModelID)
		if err != nil {
			return sessionErr("provider_not_in_endpoint", "selected provider is not an endpoint upstream")
		}
		*route = frozen.imageCapabilities.apply(rebound)
		frozen.initialProvider = rebound.ProviderID
	}
	if frozen.hot != "" && !slices.Contains(eligible, frozen.hot) {
		frozen.hot = ""
		frozen.hotExpiresAtMS = 0
	}
	frozen.candidates = eligible
	return nil
}
func (sel *RequestSelection) FailoverEnabled() bool { return sel != nil && sel.failover != nil }

func (sel *RequestSelection) FailoverCandidates() []string {
	if !sel.FailoverEnabled() {
		return nil
	}
	if sel.instanceRequest() {
		out := make([]string, 0, len(sel.failover.targets))
		for _, t := range sel.failover.targets {
			out = append(out, t.Provider)
		}
		return out
	}
	return slices.Clone(sel.failover.candidates)
}
func (r *Router) AttemptAllowed(sel *RequestSelection) bool {
	r.runtime.DecisionRW.RLock()
	defer r.runtime.DecisionRW.RUnlock()
	return r.attemptAllowedLocked(sel)
}
func (r *Router) attemptAllowedLocked(sel *RequestSelection) bool {
	// The frozen view remains the authority for this request's route and
	// candidates after a publication. Pins, schedule changes and unrelated
	// provider edits affect only later admissions. Cell replacement (link
	// deletion/recreation) and completion stop the attempts.
	return sel != nil && sel.FailoverEnabled() && sel.completed != nil && !sel.completed.Load() && r.selections[sel.Route.EndpointID] == sel.cell
}

// allocationEpochAllowedLocked revalidates a confirmed allocation path against
// the live publication. A request that has not entered allocation has no path
// and keeps the legacy behavior; a confirmed path whose rule epoch was revoked
// fails closed even when the leaf target itself is unchanged. Cosmetic
// publications keep the epoch and therefore stay valid.
func (r *Router) allocationEpochAllowedLocked(sel *RequestSelection) bool {
	if sel == nil || sel.allocation == nil {
		return true
	}
	path := sel.AllocationPath()
	if path == nil {
		return true
	}
	return r.checkAllocationPathEpochs(sel.Route.EndpointID, *path) == nil
}

// AttemptTargetAllowed revalidates one actual target against the frozen view.
// It does not depend on health tracking: a provider removal or a change to the
// destination, wire model, credential source or static headers revokes the
// frozen target at every credential-read and pre-send boundary.
func (r *Router) AttemptTargetAllowed(sel *RequestSelection, provider string, models ...string) bool {
	r.runtime.DecisionRW.RLock()
	defer r.runtime.DecisionRW.RUnlock()
	return r.attemptTargetAllowedLocked(sel, provider, models...)
}

// AttemptSendAllowed takes one read decision for the whole send fence so a
// publication cannot land between the cell and target checks. An instance
// target passes its exact model; legacy callers keep the frozen public model.
func (r *Router) AttemptSendAllowed(sel *RequestSelection, provider string, models ...string) bool {
	r.runtime.DecisionRW.RLock()
	defer r.runtime.DecisionRW.RUnlock()
	return r.attemptAllowedLocked(sel) && r.attemptTargetAllowedLocked(sel, provider, models...)
}

func (r *Router) attemptTargetAllowedLocked(sel *RequestSelection, provider string, models ...string) bool {
	if sel == nil || !sel.FailoverEnabled() || sel.frozenView == nil {
		return false
	}
	if !r.allocationEpochAllowedLocked(sel) {
		return false
	}
	current := r.runtime.Load()
	if current == nil || current.Graph() == nil {
		return false
	}
	model := sel.Route.ModelID
	if len(models) > 0 {
		model = models[0]
	}
	frozenRoute, err := sel.frozenView.Graph().RouteModel(sel.Route.EndpointID, provider, model)
	if sel.instanceRequest() {
		frozenRoute, err = sel.frozenView.Graph().RouteInstance(sel.Route.EndpointID, provider, model)
	}
	if err != nil {
		return false
	}
	currentRoute, err := current.Graph().RouteModel(sel.Route.EndpointID, provider, model)
	if sel.instanceRequest() {
		currentRoute, err = current.Graph().RouteInstance(sel.Route.EndpointID, provider, model)
	}
	if err != nil {
		return false
	}
	// A multi-protocol request is fenced by the wire it froze still being
	// declared, not by the provider's live preferred spelling. SameTarget
	// applies that declaration rule to the frozen route's wire spelling.
	if wire, ok := sel.failover.frozenWire(wireKey(provider, model)); ok {
		if wired, declared := frozenRoute.WithWireProtocol(wire); declared {
			frozenRoute = wired
		}
	}
	return configured.SameTarget(frozenRoute, currentRoute)
}

// AttemptLease owns actual-provider counters. The logical request is counted
// separately through Begin/End and the frozen selection is never rewritten.
type AttemptLease struct {
	ThinkingRequirement upstream.ThinkingSendRequirement
	Route               configured.Route
	Body                json.RawMessage
	// ConversionLossy holds fixed loss labels for this attempt body, for logging at send.
	ConversionLossy []string
	// ToolNames is this attempt's immutable namespace-tool map. The winning
	// attempt's map alone restores a Responses client's tool calls.
	ToolNames *protocol.ToolNameMap
	Number    int64
	Reason    string
	// Stream is the admission-frozen mode for this logical request. It comes
	// from the private original, never from the candidate body or target
	// defaults.
	Stream bool
	// CredentialOrder is the credential observation order of this actual
	// target. Passive health projections use it after a no-gate N=1 send.
	CredentialOrder uint64
	router          *Router
	state           *turnState
	counter         *atomic.Int64
	done            *atomic.Bool
	plan            *failoverRequest
	requestID       string
	refunded        *atomic.Bool
}

// FinishQuotaRefusal releases a send reservation only after the lease's
// proven-unsent quota outcome is durable. The ordinal, target deduplication
// and any consumed retry permit remain spent, even on equal settlement retries.
func (l *AttemptLease) FinishQuotaRefusal(ctx context.Context, out store.AttemptOutcome) error {
	if out.RequestID != l.requestID || out.Number != l.Number || out.Status != "failed" ||
		out.ErrorCode == nil || *out.ErrorCode != "quota_account_frozen" || out.DispatchStarted == nil || *out.DispatchStarted {
		return sessionErr(CodeInternal, "attempt is not a proven unsent quota refusal")
	}
	if err := l.router.FinishAttempt(ctx, out); err != nil {
		return err
	}
	l.plan.mu.Lock()
	defer l.plan.mu.Unlock()
	if l.refunded.CompareAndSwap(false, true) {
		l.plan.sends--
	}
	return nil
}

func (l *AttemptLease) End() {
	if l == nil || l.done == nil || !l.done.CompareAndSwap(false, true) {
		return
	}
	r := l.router
	r.runtime.DecisionRW.RLock()
	defer r.runtime.DecisionRW.RUnlock()
	if l.counter != nil {
		l.counter.Add(-1)
	}
	l.state.mu.Lock()
	defer l.state.mu.Unlock()
	if old := l.state.observation.Load(); old != nil {
		next := copyRuntimeObservation(*old)
		if next.inflightByAccount[l.Route.ProviderID] > 1 {
			next.inflightByAccount[l.Route.ProviderID]--
		} else {
			delete(next.inflightByAccount, l.Route.ProviderID)
		}
		l.state.observation.Store(&next)
	}
}
func (r *Router) BeginAttempt(ctx context.Context, sel *RequestSelection, provider string, guards ...func(configured.Route, string, uint64) error) (*AttemptLease, string, error) {
	return r.beginTargetAttempt(ctx, sel, sel.TargetForProvider(provider), nil, nil, guards...)
}

// BeginTargetAttempt writes one ordinary send to an exact frozen target.
func (r *Router) BeginTargetAttempt(ctx context.Context, sel *RequestSelection, target configured.Upstream, prepare func(configured.Route, json.RawMessage, bool, string) error, guards ...func(configured.Route, string, uint64) error) (*AttemptLease, string, error) {
	return r.beginTargetAttempt(ctx, sel, target, nil, prepare, guards...)
}

// beginTargetAttempt is the one durable attempt path for every send. shortRetry
// is non-nil only for the one post-exhaustion short 429 resend: it proves the
// exact same target may be sent once more past the plan's per-target
// deduplication. Everything else, including the instance body preparation and
// durability, stays the ordinary send.
func (r *Router) beginTargetAttempt(ctx context.Context, sel *RequestSelection, target configured.Upstream, shortRetry *Short429RetryPermit, prepare func(configured.Route, json.RawMessage, bool, string) error, guards ...func(configured.Route, string, uint64) error) (*AttemptLease, string, error) {
	provider := target.Provider
	if !sel.FailoverEnabled() {
		return nil, "", sessionErr(CodeInternal, "no frozen attempt plan")
	}
	p := sel.failover
	p.mu.Lock()
	defer p.mu.Unlock()
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return nil, "", ctx.Err()
	}
	targetAllowed := slices.Contains(p.candidates, provider)
	started := p.started[provider]
	if p.instance {
		targetAllowed = slices.Contains(p.targets, target)
		started = p.startedTargets[target]
	}
	if shortRetry != nil {
		// The permit is bound to the plan and to one exact target. The plan
		// already started that target, so the ordinary per-target deduplication
		// is the only fence it bypasses.
		if sel.completed == nil || sel.completed.Load() {
			return nil, "", sessionErr(short429RetryIneligible, "the request is already complete")
		}
		if p.shortRetry != shortRetry || p.next < shortRetry.attempt ||
			p.next >= p.limit || p.next+1 > store.MaxAttempts ||
			!short429TargetInPlan(p, sel, target.Provider, target.Model) {
			return nil, "", sessionErr(short429RetryStale, "the permit is no longer usable")
		}
		started = false
	}
	if !targetAllowed {
		// Allocation scope selects its target from the frozen execution tree,
		// not from the legacy flat provider plan. The current cursor source and
		// leaf must both prove this exact provider; a nil/unconfirmed path stays
		// closed and can never become a legacy send.
		targetAllowed = sel.allocationTargetAllowed(provider)
	}
	if p.sends >= p.limit || p.next >= store.MaxAttempts || sel.allocationFacts != nil && p.next >= p.limit ||
		started || !targetAllowed || !r.AttemptAllowed(sel) {
		return nil, "", sessionErr(CodeConfigConflict, "the frozen attempt is no longer allowed")
	}
	route, e := sel.frozenView.Graph().RouteModel(sel.Route.EndpointID, provider, target.Model)
	if p.instance {
		route, e = sel.frozenView.Graph().RouteInstance(sel.Route.EndpointID, provider, target.Model)
	}
	if e != nil {
		return nil, "", sessionErr("provider_not_in_endpoint", "the frozen target is unavailable")
	}
	if !r.AttemptTargetAllowed(sel, provider, target.Model) {
		return nil, "", sessionErr(CodeConfigConflict, "the frozen target changed")
	}
	route = p.imageCapabilities.apply(route)
	// Reapply the admission-frozen wire. The declaration fence above already
	// proved the live provider still declares it. A target reached only through
	// a later allocation path has no entry yet; select it now, before any
	// credential read, from the same deterministic rule.
	if wire, recorded := p.frozenWire(wireKey(provider, target.Model)); recorded {
		wired, ok := route.WithWireProtocol(wire)
		if !ok {
			return nil, "", sessionErr(CodeConfigConflict, "the frozen target protocol changed")
		}
		route = wired
	} else {
		route, e = selectRouteWire(p.wires, p.original, route)
		if e != nil {
			return nil, "", e
		}
	}
	spec, ok := sel.frozenView.Graph().InstanceModelSpec(provider, target.Model)
	if !ok {
		return nil, "", sessionErr(CodeInternal, "the frozen target is unavailable")
	}
	var selected gateway.SelectedRequest
	if p.next == 0 && provider == p.initialProvider && target.Model == sel.Route.ModelID {
		// The admission body is the confirmed final body for this same target.
		selected = gateway.SelectedRequest{Body: append(json.RawMessage(nil), sel.Body...), Thinking: sel.ThinkingRequirement, Lossy: sel.ConversionLossy, ToolNames: sel.ToolNames}
	} else {
		var e error
		if p.instance {
			var evaluation gateway.CandidateEvaluation
			evaluation, e = gateway.EvaluateCandidate(p.original, route, p.budget)
			selected = gateway.SelectedRequest{Body: evaluation.Body, Thinking: evaluation.Thinking, Lossy: evaluation.Lossy, ToolNames: evaluation.ToolNames}
			if e == nil && evaluation.NeedsTools && !spec.Tools {
				return nil, "", &gateway.Error{Code: gateway.CodeUnsupportedFeature, Detail: "the frozen target does not support tools"}
			}
			if e == nil && evaluation.Fit.HardMismatch() != "" {
				return nil, "", gateway.OutputBudgetExceeded()
			}
		} else {
			selected, e = gateway.ValidateSelectedRequestResult(p.original, route)
		}
		if e != nil {
			return nil, "", e
		}
	}
	if err := gateway.CheckRouteBodyCapabilitiesWithin(route, selected.Body, p.original.Limits.HardCapLimit()); err != nil {
		return nil, "", err
	}
	selected, learnedRefusal := r.SelectEligibleSend(route, selected, p.eligibility)
	if learnedRefusal != nil {
		return nil, "", learnedRefusal
	}
	// Credential I/O and the health guard execute outside DecisionRW. Recheck
	// authority after both, before persistence, counters or any network send.
	// The first send to the admitted start point reuses the credential already
	// read under the same frozen view; every later target resolves anew.
	var key string
	var order uint64
	if p.next == 0 && provider == p.initialProvider && p.initialKey != "" {
		key, order = p.initialKey, p.initialOrder
		p.initialKey = "" // one use only; later targets resolve anew
		if !r.AttemptAllowed(sel) || !r.AttemptTargetAllowed(sel, provider, target.Model) {
			return nil, "", sessionErr(CodeConfigConflict, "the frozen attempt changed")
		}
	} else {
		var e error
		key, order, e = r.resolveOutsideAuthority(ctx, route)
		r.runtime.DecisionRW.RLock()
		allowed := r.attemptAllowedLocked(sel) && r.attemptTargetAllowedLocked(sel, provider, target.Model)
		if allowed {
			// A cooling skip prevents dispatch, not the successful local read.
			r.recordAttemptCredential(route, e, order)
		}
		r.runtime.DecisionRW.RUnlock()
		// Cancellation keeps its existing highest priority; authority
		// invalidation during the read (a credential-source change) beats an
		// ordinary credential error so the request stops with the frozen-target
		// fence instead of falling back or reporting credential_unavailable.
		if ctx.Err() != nil {
			return nil, "", ctx.Err()
		}
		if !allowed {
			return nil, "", sessionErr(CodeConfigConflict, "the frozen attempt changed")
		}
		if e != nil {
			return nil, "", e
		}
	}
	for _, guard := range guards {
		if guard != nil {
			if e := guard(route, key, order); e != nil {
				return nil, "", e
			}
		}
	}
	var preparationErr error
	if prepare != nil {
		preparationErr = prepare(route, selected.Body, p.original.Stream, key)
	}
	if ctx.Err() != nil {
		return nil, "", ctx.Err()
	}
	var quotaSequence int64
	if preparationErr == nil {
		quotaSequence = r.quotaSequenceFor(ctx, route, key, order)
	}
	if ctx.Err() != nil {
		return nil, "", ctx.Err()
	}
	r.runtime.DecisionRW.RLock()
	if !r.attemptAllowedLocked(sel) || !r.attemptTargetAllowedLocked(sel, provider, target.Model) {
		r.runtime.DecisionRW.RUnlock()
		return nil, "", sessionErr(CodeConfigConflict, "the frozen attempt changed")
	}
	if preparationErr != nil {
		r.runtime.DecisionRW.RUnlock()
		return nil, "", preparationErr
	}
	number := p.next + 1
	reason := "initial"
	if p.sends > 0 {
		reason = "retryable_http"
	} else if !p.instance && provider != sel.Route.ProviderID {
		reason = "cooling_skip"
	}
	start := store.AttemptStart{RequestID: sel.RequestID, Number: number, ProviderID: provider, ModelID: route.ModelID, UpstreamModel: route.UpstreamModel, ConfigRevision: sel.ViewRevision, StartedAtMS: r.now().UTC().UnixMilli(), Reason: reason}
	start.QuotaSequenceID = quotaSequence
	start.Instance = p.instance
	// A request that has not entered allocation keeps the legacy lock shape
	// exactly: the session admission lock covers the attempt transaction so a
	// simultaneous completion cannot slip between its checks and write.
	if sel.allocationFacts == nil {
		defer r.runtime.DecisionRW.RUnlock()
		sel.state.mu.Lock()
		defer sel.state.mu.Unlock()
		if len(sel.state.pending) > 0 {
			return nil, "", sessionErr(CodeFinalizePending, "session terminal metadata is pending")
		}
		if e := r.store.StartAttempt(ctx, start); e != nil {
			return nil, "", sessionErr("store_unavailable", "attempt persistence is unavailable")
		}
		return r.acceptAttemptLeaseLocked(sel, p, provider, route, selected, number, reason, order), key, nil
	}
	// Allocation attempts freeze their actual scope/path before the transaction
	// but accept the snapshot only after it commits. No decision, session or
	// facts lock survives the store I/O: a blocked SQLite writer must not block
	// a publication, another admission or End. The attempt plan lock still
	// serializes this request's attempt numbering.
	r.runtime.DecisionRW.RUnlock()
	if e := sel.allocationFacts.attemptOpen(); e != nil {
		return nil, "", e
	}
	scope := sel.ActualScope()
	var attemptPath *store.AllocationPath
	if scope == allocationScope {
		attemptPath = sel.AllocationPath()
		if attemptPath == nil {
			return nil, "", sessionErr("allocation_path_unavailable", "the allocation attempt has no confirmed path")
		}
	}
	sel.state.mu.Lock()
	pending := len(sel.state.pending) > 0
	sel.state.mu.Unlock()
	if pending {
		return nil, "", sessionErr(CodeFinalizePending, "session terminal metadata is pending")
	}
	// Narrow the unlocked window once more before writing. A target change
	// here fails without leaving an attempt row; a change during the store
	// transaction is caught by the post-store fence below.
	if !r.AttemptSendAllowed(sel, provider, target.Model) {
		return nil, "", sessionErr(CodeConfigConflict, "the frozen attempt changed")
	}
	candidate := sel.allocationFacts.ForAttempt(number, scope, attemptPath)
	start.Allocation = &candidate
	if e := r.store.StartAttempt(ctx, start); e != nil {
		return nil, "", sessionErr("store_unavailable", "attempt persistence is unavailable")
	}
	p.next = number
	// The attempt row is now durable. Recheck under short locks before
	// accepting the candidate or returning a send lease. A publication,
	// cancellation or terminal barrier that won during the transaction must
	// fail closed, never produce a send permit.
	abandon := func(err error) (*AttemptLease, string, error) {
		if e := r.abandonAllocationAttempt(sel, candidate, number, ctx); e != nil {
			return nil, "", sessionErr("store_unavailable", "attempt persistence is unavailable")
		}
		return nil, "", err
	}
	if !r.AttemptSendAllowed(sel, provider, target.Model) {
		return abandon(sessionErr(CodeConfigConflict, "the frozen attempt changed"))
	}
	sel.state.mu.Lock()
	pending = len(sel.state.pending) > 0
	sel.state.mu.Unlock()
	if pending {
		return abandon(sessionErr(CodeFinalizePending, "session terminal metadata is pending"))
	}
	if e := sel.allocationFacts.attemptOpen(); e != nil {
		return abandon(e)
	}
	accepted, version, ok := sel.allocationFacts.acceptAttempt(candidate)
	if !ok {
		return abandon(sessionErr("allocation_facts_closed", "allocation facts are closed"))
	}
	stateRef, stateSeq, stateDone, owner := sel.allocationFacts.ownerReference()
	publishAllocationLive(stateRef, sel.Route.EndpointID, sel.SessionHMAC, owner, accepted, false, version, stateSeq, stateDone)
	// The lease records the account counter and the send permit. Take the last
	// short fence with both authority and the session admission lock so a
	// publication or terminal barrier cannot slip between the check and the
	// permit; accountCounter requires the decision read lock.
	r.runtime.DecisionRW.RLock()
	sel.state.mu.Lock()
	if !r.attemptAllowedLocked(sel) || !r.attemptTargetAllowedLocked(sel, provider, target.Model) || len(sel.state.pending) > 0 {
		sel.state.mu.Unlock()
		r.runtime.DecisionRW.RUnlock()
		return abandon(sessionErr(CodeConfigConflict, "the frozen attempt changed"))
	}
	lease := r.acceptAttemptLeaseLocked(sel, p, provider, route, selected, number, reason, order)
	sel.state.mu.Unlock()
	r.runtime.DecisionRW.RUnlock()
	return lease, key, nil
}

// abandonAllocationAttempt settles one durable attempt whose post-store fence
// failed before any transport call. The outcome is provably not dispatched and
// is stored in the request facts for terminal reconciliation; the caller still
// receives the original fence error and never a lease.
func (r *Router) abandonAllocationAttempt(sel *RequestSelection, candidate store.AllocationRecord, number int64, ctx context.Context) error {
	if sel == nil || sel.allocationFacts == nil {
		return nil
	}
	// Keep the live facts consistent with the durable request_allocations row
	// the transaction already wrote. acceptAttempt refuses after the facts
	// object closed; terminal reconciliation still reads the durable record.
	sel.allocationFacts.acceptAttempt(candidate)
	code := "config_changed"
	dispatchStarted := false
	out := store.AttemptOutcome{
		RequestID: sel.RequestID, Number: number, FinishedAtMS: r.now().UTC().UnixMilli(),
		Status: "failed", CommitState: "no", ErrorCode: &code, DispatchStarted: &dispatchStarted,
	}
	sel.allocationFacts.recordUnsentAttempt(out)
	// The terminal transaction repeats this same outcome from the frozen final
	// attempt if this bounded write fails; the request can still settle later
	// without ever turning the durable attempt into a send permit.
	return r.store.FinishAttempt(context.WithoutCancel(ctx), out)
}

// acceptAttemptLeaseLocked records the durable send permit. The caller holds
// the session admission lock so the attempt counter and live account count
// cannot observe a half-applied attempt.
func (r *Router) acceptAttemptLeaseLocked(sel *RequestSelection, p *failoverRequest, provider string, route configured.Route, selected gateway.SelectedRequest, number int64, reason string, order uint64) *AttemptLease {
	p.next = number
	p.sends++
	p.started[provider] = true
	if p.instance {
		p.startedTargets[configured.Upstream{Provider: provider, Model: route.ModelID}] = true
	}
	counter := r.runtime.accountCounter(provider)
	if counter != nil {
		counter.Add(1)
	}
	if old := sel.state.observation.Load(); old != nil {
		next := copyRuntimeObservation(*old)
		if next.inflightByAccount == nil {
			next.inflightByAccount = map[string]int64{}
		}
		next.inflightByAccount[provider]++
		sel.state.observation.Store(&next)
	}
	return &AttemptLease{Route: route, Body: selected.Body, ThinkingRequirement: selected.Thinking, ConversionLossy: selected.Lossy, ToolNames: selected.ToolNames, Number: number, Reason: reason, Stream: p.original.Stream, CredentialOrder: order, router: r, state: sel.state, counter: counter, done: new(atomic.Bool), plan: p, requestID: sel.RequestID, refunded: new(atomic.Bool)}
}
func (r *Router) RecordCoolingSkip(ctx context.Context, sel *RequestSelection, provider string, retryAt *time.Time) error {
	return r.recordSkip(ctx, sel, provider, store.SkipReasonCooling, retryAt)
}

// RecordCapacitySkip records a provider skipped because its configured
// concurrency or rate limit was full. Only the reason differs from a cooling
// skip; both reasons share the store's deduplication and 16-row bound.
func (r *Router) RecordCapacitySkip(ctx context.Context, sel *RequestSelection, provider string, retryAt *time.Time) error {
	return r.recordSkip(ctx, sel, provider, store.SkipReasonCapacity, retryAt)
}

// RecordImageSkip records one zero-send image-capability skip for an exact
// provider+model target. Provider-only skip rows cannot distinguish sibling
// models, so the target model travels with the durable diagnostic.
func (r *Router) RecordImageSkip(ctx context.Context, sel *RequestSelection, provider, model, reason string, retryAt *time.Time) error {
	var stamp *int64
	if retryAt != nil && !retryAt.IsZero() {
		value := retryAt.UTC().UnixMilli()
		stamp = &value
	}
	if e := r.store.RecordTargetFailoverSkip(ctx, sel.RequestID, provider, model, reason, stamp); e != nil {
		if errors.Is(e, store.ErrSkipLimit) {
			return e
		}
		return sessionErr("store_unavailable", "skip persistence is unavailable")
	}
	return nil
}

func (r *Router) recordSkip(ctx context.Context, sel *RequestSelection, provider, reason string, retryAt *time.Time) error {
	var stamp *int64
	if retryAt != nil && !retryAt.IsZero() {
		value := retryAt.UTC().UnixMilli()
		stamp = &value
	}
	if e := r.store.RecordFailoverSkip(ctx, sel.RequestID, provider, reason, stamp); e != nil {
		// The dispatcher decides whether a full trace stops candidate scanning.
		if errors.Is(e, store.ErrSkipLimit) {
			return e
		}
		return sessionErr("store_unavailable", "skip persistence is unavailable")
	}
	return nil
}

// AttemptLimit returns the send budget or, in unlimited mode, the storage ceiling.
func (sel *RequestSelection) AttemptLimit() int64 {
	if sel == nil || sel.failover == nil {
		return 1
	}
	return sel.failover.limit
}

// UnlimitedAttempts reports whether this request may exhaust distinct frozen targets.
func (sel *RequestSelection) UnlimitedAttempts() bool {
	return sel != nil && sel.failover != nil && sel.failover.unlimited
}

// allocationTargetProof is the secret-free actual target identity frozen with
// the terminal job. The credential reference and digest are the same values
// SameTarget already compares; no resolved key is retained.
type allocationTargetProof struct {
	route configured.Route
	valid bool
}

// PendingFinalization contains terminal metadata only. A retry callback may
// retain this object, never a RequestSelection, original body or credential.
type PendingFinalization struct {
	final                 store.FailoverFinalization
	endpoint, hash, model string
	seq                   uint64
	cell                  *selectionCell
	state                 *turnState
	ended                 *atomic.Bool
	outcome               *atomic.Pointer[effectiveOutcome]
	finished              int64
	finishReason          *string
	// facts is the one request-local allocation fact object. It is nil for a
	// legacy-only request. The finalization payload above is frozen; retries
	// never rebuild it from the current selection or store state.
	facts *AllocationFacts
	// target freezes the successful actual target from the request's immutable
	// view. The store checks every SameTarget field inside its writer transaction;
	// a changed target keeps history but moves no binding. Pure legacy jobs leave
	// it nil and keep their old fence.
	target *allocationTargetProof
	// finalizeMu guards the metadata-retry ledger. A store transaction reports
	// success before allocation readback or live publication; that original
	// BindingResult must survive a failed readback so the retry never writes
	// the terminal transaction again. done stops a settled job from writing.
	finalizeMu      sync.Mutex
	committed       bool
	committedResult store.BindingResult
	done            bool
}

// sameTargetCommittedSuccess is the delivered, same-target success whose
// finalization must never close a session barrier. A fallback that moved the
// binding ("used") keeps its barrier even though it also completed.
func (p *PendingFinalization) sameTargetCommittedSuccess() bool {
	return p != nil && p.final.State != "used" &&
		p.final.Completion.Status == "completed" && p.final.Completion.CommitState == "yes"
}

// finalizeProgress reports whether the terminal transaction already committed
// and whether the job reached a terminal success. committedResult is the
// originally returned ownership evidence, never recomputed from a retry.
func (p *PendingFinalization) finalizeProgress() (committed, done bool, result store.BindingResult) {
	p.finalizeMu.Lock()
	defer p.finalizeMu.Unlock()
	return p.committed, p.done, p.committedResult
}

func (p *PendingFinalization) markFinalizeCommitted(result store.BindingResult) {
	p.finalizeMu.Lock()
	if !p.committed {
		p.committed = true
		p.committedResult = result
	}
	p.finalizeMu.Unlock()
}

func (p *PendingFinalization) markFinalizeDone() {
	p.finalizeMu.Lock()
	p.done = true
	p.finalizeMu.Unlock()
}

func (p *PendingFinalization) RequestID() string { return p.final.Completion.RequestID }
func (r *Router) FinalizeFailover(ctx context.Context, sel *RequestSelection, f store.FailoverFinalization, finishReason *string) (*PendingFinalization, error) {
	p, err := r.PrepareFinalizeFailover(sel, f, finishReason)
	if err != nil {
		return nil, err
	}
	if e := r.RetryFinalizeFailover(ctx, p); e != nil {
		return p, e
	}
	return nil, nil
}

// PrepareFinalizeFailover builds the metadata-only finalization job without
// writing. The dispatcher may enqueue it off the committed response path.
func (r *Router) PrepareFinalizeFailover(sel *RequestSelection, f store.FailoverFinalization, finishReason *string) (*PendingFinalization, error) {
	if !sel.FailoverEnabled() {
		return nil, sessionErr(CodeInternal, "no failover completion")
	}
	p := &PendingFinalization{endpoint: sel.Route.EndpointID, hash: sel.SessionHMAC, model: sel.Route.ModelID, seq: sel.Seq, cell: sel.cell, state: sel.state, ended: sel.completed, outcome: sel.failover.outcome}
	if sel.instanceRequest() && f.EffectiveProvider != nil && f.EffectiveUpstream != nil {
		for _, target := range sel.failover.targets {
			if target.Provider != *f.EffectiveProvider {
				continue
			}
			route, err := sel.frozenView.Graph().RouteInstance(sel.Route.EndpointID, target.Provider, target.Model)
			if err == nil && route.UpstreamModel == *f.EffectiveUpstream {
				p.model = target.Model
				p.target = &allocationTargetProof{route: route, valid: true}
				break
			}
		}
	}
	if facts := sel.AllocationFacts(); facts != nil {
		// A post-store authorization failure leaves one durable attempt without
		// a caller-owned lease. Include its honest not-dispatched outcome when
		// the caller could not name it, so the terminal transaction can settle
		// the request instead of failing forever on an attempt it never saw.
		if unsent := facts.unsentFinalAttempt(); unsent != nil && (f.FinalAttempt == nil || unsent.Number > f.FinalAttempt.Number) {
			f.FinalAttempt = unsent
		}
		number := int64(0)
		if f.FinalAttempt != nil {
			number = f.FinalAttempt.Number
		}
		record, allocation := facts.finalizationSnapshot(number, finalizationRelaySuccess(f))
		if record != nil {
			f.AllocationRecord = record
			f.Allocation = allocation
			p.facts = facts
		}
		if f.EffectiveProvider != nil {
			p.target = r.freezeAllocationTarget(sel, *f.EffectiveProvider)
		}
	}
	p.final = freezeFinalization(f)
	if f.Completion.FinishedAtMS != nil {
		p.finished = *f.Completion.FinishedAtMS
	}
	if finishReason != nil {
		s := *finishReason
		p.finishReason = &s
	}
	return p, nil
}

// finalizationRelaySuccess is the session-side success predicate. The store
// repeats the same closed condition in its terminal transaction.
func finalizationRelaySuccess(f store.FailoverFinalization) bool {
	c := f.Completion
	if c.Status != "completed" || c.ErrorCode != nil || f.FinalAttempt == nil {
		return false
	}
	return f.FinalAttempt.Status == "completed" && f.FinalAttempt.ErrorCode == nil
}

// freezeFinalization detaches the retry job from caller-owned pointers. A
// cursor or terminal result reused by the dispatcher must not change the
// frozen payload, and therefore the finalization digest, of an existing job.
func freezeFinalization(f store.FailoverFinalization) store.FailoverFinalization {
	// A retry always builds a new guard from its current Router, never retains
	// a caller's closure or the Router that originally prepared the job.
	f.AllocationTargetGuard = nil
	c := f.Completion
	c.FinishedAtMS = cloneInt64(c.FinishedAtMS)
	c.DispatchAtMS = cloneInt64(c.DispatchAtMS)
	c.FirstByteAtMS = cloneInt64(c.FirstByteAtMS)
	c.RecoveredAtMS = cloneInt64(c.RecoveredAtMS)
	c.DurationMS = cloneInt64(c.DurationMS)
	c.TTFTMS = cloneInt64(c.TTFTMS)
	c.UpstreamStatus = cloneInt64(c.UpstreamStatus)
	c.ErrorCode = cloneString(c.ErrorCode)
	c.DispatchStarted = cloneBool(c.DispatchStarted)
	c.Usage.PromptTokens = cloneInt64(c.Usage.PromptTokens)
	c.Usage.CachedTokens = cloneInt64(c.Usage.CachedTokens)
	c.Usage.OutputTokens = cloneInt64(c.Usage.OutputTokens)
	c.Usage.State = cloneString(c.Usage.State)
	if c.ResponseModel != nil {
		observation := *c.ResponseModel
		c.ResponseModel = &observation
	}
	f.Completion = c
	f.EffectiveProvider = cloneString(f.EffectiveProvider)
	f.EffectiveUpstream = cloneString(f.EffectiveUpstream)
	if f.FinalAttempt != nil {
		attempt := *f.FinalAttempt
		attempt.UpstreamStatus = cloneInt64(attempt.UpstreamStatus)
		attempt.TTFTMS = cloneInt64(attempt.TTFTMS)
		attempt.ErrorCode = cloneString(attempt.ErrorCode)
		attempt.DispatchStarted = cloneBool(attempt.DispatchStarted)
		attempt.Usage.PromptTokens = cloneInt64(attempt.Usage.PromptTokens)
		attempt.Usage.CachedTokens = cloneInt64(attempt.Usage.CachedTokens)
		attempt.Usage.OutputTokens = cloneInt64(attempt.Usage.OutputTokens)
		attempt.Usage.State = cloneString(attempt.Usage.State)
		if attempt.ResponseModel != nil {
			observation := *attempt.ResponseModel
			attempt.ResponseModel = &observation
		}
		f.FinalAttempt = &attempt
	}
	if f.AllocationRecord != nil {
		f.AllocationRecord = cloneAllocationRecord(f.AllocationRecord)
	}
	if f.Allocation != nil {
		allocation := *f.Allocation
		allocation.Path = cloneAllocationPath(f.Allocation.Path)
		allocation.Decisions = append([]store.AllocationDecision(nil), f.Allocation.Decisions...)
		f.Allocation = &allocation
	}
	return f
}

func cloneInt64(in *int64) *int64 {
	if in == nil {
		return nil
	}
	value := *in
	return &value
}

func cloneBool(in *bool) *bool {
	if in == nil {
		return nil
	}
	value := *in
	return &value
}

func cloneAttemptOutcome(in store.AttemptOutcome) store.AttemptOutcome {
	out := in
	out.UpstreamStatus = cloneInt64(in.UpstreamStatus)
	out.TTFTMS = cloneInt64(in.TTFTMS)
	out.ErrorCode = cloneString(in.ErrorCode)
	out.DispatchStarted = cloneBool(in.DispatchStarted)
	out.Usage.PromptTokens = cloneInt64(in.Usage.PromptTokens)
	out.Usage.CachedTokens = cloneInt64(in.Usage.CachedTokens)
	out.Usage.OutputTokens = cloneInt64(in.Usage.OutputTokens)
	out.Usage.State = cloneString(in.Usage.State)
	if in.ResponseModel != nil {
		observation := *in.ResponseModel
		out.ResponseModel = &observation
	}
	return out
}

func (r *Router) RetryFinalizeFailover(ctx context.Context, p *PendingFinalization) error {
	_, err := r.finalizeFailover(ctx, p)
	return err
}

// RetainFinalizePending blocks later turns of this session while an accepted,
// already-delivered committed response has a metadata-only retry outstanding.
func (r *Router) RetainFinalizePending(p *PendingFinalization) {
	if p == nil || p.state == nil {
		return
	}
	r.markPending(p)
}

// DiscardFinalizePending removes a barrier whose metadata will never be
// retried (a rejected handoff or a worker cancellation). The reply was already
// delivered, so the session must not stay blocked forever.
func (r *Router) DiscardFinalizePending(p *PendingFinalization) {
	if p == nil || p.state == nil {
		return
	}
	if p.facts != nil {
		p.facts.abandonFinalize()
	}
	r.clearPending(p)
}

// FinalizeCommittedOnce writes a delivered success. A successful alternate
// target needs durable rebinding and keeps its barrier through temporary write
// failures. An ordinary same-target success never opens a barrier: its write
// failure is returned to the non-gating worker retry, and a post-commit
// readback failure retries only the readback, never the terminal transaction.
func (r *Router) FinalizeCommittedOnce(ctx context.Context, p *PendingFinalization) (bool, error) {
	return r.finalizeFailover(ctx, p)
}

func (r *Router) finalizeFailover(ctx context.Context, p *PendingFinalization) (bool, error) {
	if p.facts != nil {
		return r.finalizeAllocation(ctx, p)
	}
	return r.finalizeLegacy(ctx, p)
}

func (r *Router) finalizeLegacy(ctx context.Context, p *PendingFinalization) (bool, error) {
	nonGating := p.sameTargetCommittedSuccess()
	committed, done, result := p.finalizeProgress()
	if done {
		return false, nil
	}
	if committed {
		// Legacy has no post-commit readback: the store result is the terminal
		// history already. A duplicate retry must not write it again.
		p.markFinalizeDone()
		p.state.mu.Lock()
		p.state.removePendingLocked(p.RequestID())
		p.state.mu.Unlock()
		return false, nil
	}
	r.runtime.DecisionRW.RLock()
	defer r.runtime.DecisionRW.RUnlock()
	// The store write must not hold the per-session admission lock: a blocked
	// metadata write would otherwise delay End and the response's final chunk.
	// The immutable decision read lock still fences publication, and the store
	// head CAS keeps a newer turn's binding safe.
	p.state.mu.Lock()
	valid := r.selections[p.endpoint] == p.cell && p.seq == p.state.nextSeq
	if valid && p.final.EffectiveProvider != nil {
		v := r.runtime.Load()
		if v == nil {
			valid = false
		} else if !pendingLegacyTargetAllowed(v, p) {
			valid = false
		}
	}
	p.state.mu.Unlock()
	f := p.final
	f.MoveBinding = valid && f.EffectiveProvider != nil && f.Completion.Status == "completed"
	result, e := r.store.FinalizeFailover(ctx, f)
	if r.afterFinalizeStore != nil {
		r.afterFinalizeStore()
	}
	if e != nil {
		if nonGating {
			// A delivered same-target success never closes the gate. The queue
			// classifies the actual store error, including a real terminal
			// conflict, and owns the bounded background retry.
			return false, e
		}
		// A required rebind keeps its barrier and the gated retry owns it.
		r.markPending(p)
		return true, sessionErr(CodeFinalizePending, "session terminal metadata is pending")
	}
	p.markFinalizeCommitted(result)
	// A slow store write released state.mu, so a newer turn may have advanced
	// nextSeq and stored its own live observation. Recheck every publication
	// input under state.mu instead of trusting the pre-write snapshot: the old
	// finalization must not overwrite a newer admitted route or inflight state.
	p.state.mu.Lock()
	defer p.state.mu.Unlock()
	valid = r.selections[p.endpoint] == p.cell && p.seq == p.state.nextSeq
	if valid && p.final.EffectiveProvider != nil {
		v := r.runtime.Load()
		if v == nil {
			valid = false
		} else if !pendingLegacyTargetAllowed(v, p) {
			valid = false
		}
	}
	if valid && result.Owner && f.EffectiveProvider != nil && f.Completion.Status == "completed" {
		actual := &effectiveOutcome{provider: *f.EffectiveProvider, model: p.model}
		p.outcome.Store(actual)
		if old := p.state.observation.Load(); old != nil {
			next := copyRuntimeObservation(*old)
			next.ProviderID = actual.provider
			if p.ended.Load() && p.seq >= next.CompletedSeq {
				next.CompletedSeq = p.seq
				next.ResultAccount = actual.provider
				next.ResultModel = actual.model
				next.Failed = false
				next.completedAtMS = p.finished
				next.FinishReason = p.finishReason
			}
			p.state.observation.Store(&next)
		}
	}
	// The result is durable and the observation (if still authoritative) is
	// published; the session may now admit its next turn.
	p.markFinalizeDone()
	p.state.removePendingLocked(p.RequestID())
	return false, nil
}

// finalizeAllocation owns the allocation terminal barrier. It captures the
// publication/head validity under short locks, releases them for the store and
// observation I/O, and only accepts the durable confirmed record after the
// transaction returns success. A committed transaction keeps its original
// BindingResult; only a failed readback is retried, never the write. The frozen
// payload is never rebuilt on retry.
func (r *Router) finalizeAllocation(ctx context.Context, p *PendingFinalization) (bool, error) {
	nonGating := p.sameTargetCommittedSuccess()
	committed, done, result := p.finalizeProgress()
	if done {
		return false, nil
	}
	f := p.final
	if !committed {
		f, _ = r.prepareAllocationFinalization(p)
		storeResult, e := r.store.FinalizeFailover(ctx, f)
		if r.afterFinalizeStore != nil {
			r.afterFinalizeStore()
		}
		if e != nil {
			if nonGating {
				// Never mark a delivered same-target success pending; the
				// queue classifies the actual store error and retries.
				return false, e
			}
			r.markPending(p)
			return true, sessionErr(CodeFinalizePending, "session terminal metadata is pending")
		}
		p.markFinalizeCommitted(storeResult)
		result = storeResult
	}
	// The terminal transaction is durable from here on. Only readback and
	// confirmation may be repeated; a second write is never performed.
	readbackPending := func(err error) (bool, error) {
		if nonGating {
			return false, err
		}
		r.markPending(p)
		return true, sessionErr(CodeFinalizePending, "session terminal metadata is pending")
	}
	record, loadErr := r.store.LoadAllocationRecord(ctx, p.RequestID())
	if loadErr != nil {
		return readbackPending(loadErr)
	}
	if record == nil {
		return readbackPending(errFinalizationReadbackPending)
	}
	// A same-target success can still own the durable head even if its
	// transaction returned Owner=false (no member move).
	owned := false
	if record.State != "invalidated" {
		owned, loadErr = r.allocationFinalizationOwnsHead(ctx, p)
		if loadErr != nil {
			return readbackPending(loadErr)
		}
	}
	accepted, version, ok := p.facts.acceptFinalized(*record)
	if !ok {
		return readbackPending(errFinalizationReadbackPending)
	}
	stateRef, stateSeq, _ := p.facts.liveReference()

	r.runtime.DecisionRW.RLock()
	defer r.runtime.DecisionRW.RUnlock()
	p.state.mu.Lock()
	// A newer allocation can commit after the head read but before advancing
	// nextSeq. Its reservation precedes the store write and shares this lock
	// with both live publications. Keep history settlement independent of it.
	postValid := owned && p.seq == p.state.reservedSeq && r.allocationFinalizationValidLocked(p)
	if postValid && accepted.State != "invalidated" && result.Owner && f.EffectiveProvider != nil && f.Completion.Status == "completed" {
		actual := &effectiveOutcome{provider: *f.EffectiveProvider, model: p.model}
		p.outcome.Store(actual)
		if old := p.state.observation.Load(); old != nil {
			next := copyRuntimeObservation(*old)
			next.ProviderID = actual.provider
			if p.ended.Load() && p.seq >= next.CompletedSeq {
				next.CompletedSeq = p.seq
				next.ResultAccount = actual.provider
				next.ResultModel = actual.model
				next.Failed = false
				next.completedAtMS = p.finished
				next.FinishReason = p.finishReason
			}
			p.state.observation.Store(&next)
		}
	}
	if postValid && stateRef == p.state {
		publishAllocationFinalLocked(stateRef, accepted, p.RequestID(), version, stateSeq)
	}
	p.markFinalizeDone()
	p.state.removePendingLocked(p.RequestID())
	p.state.mu.Unlock()
	return false, nil
}

// allocationFinalizationOwnsHead reports whether this job's request is still
// the session's durable head. A read failure keeps the terminal job retryable
// instead of letting a stale request publish or settling its live facts
// permanently.
func (r *Router) allocationFinalizationOwnsHead(ctx context.Context, p *PendingFinalization) (bool, error) {
	if r == nil || r.store == nil || p == nil || p.RequestID() == "" {
		return false, nil
	}
	state, err := r.store.LoadAllocationState(ctx, p.hash, p.endpoint)
	if err != nil {
		return false, err
	}
	return state.HeadRequestID != nil && *state.HeadRequestID == p.RequestID(), nil
}

// freezeAllocationTarget captures the actual target from the request's
// immutable view. It never resolves a credential or stores a secret; SameTarget
// later compares the same destination, protocol, wire model, credential source,
// digest and static headers that authorize a send.
func (r *Router) freezeAllocationTarget(sel *RequestSelection, provider string) *allocationTargetProof {
	if sel == nil || sel.frozenView == nil || sel.frozenView.Graph() == nil {
		return &allocationTargetProof{}
	}
	route, err := sel.frozenView.Graph().RouteModel(sel.Route.EndpointID, provider, sel.Route.ModelID)
	if err != nil {
		return &allocationTargetProof{}
	}
	return &allocationTargetProof{route: route, valid: true}
}

// allocationTargetGuard may run while SQLite owns the writer. It only reads
// immutable atomic snapshots: no selection map, authority lock or credential I/O.
func (r *Router) allocationTargetGuard(p *PendingFinalization) func(string) bool {
	proof := p.target
	f := p.final
	return func(activeDiskRevision string) bool {
		s1 := r.allocation.Load()
		v := r.runtime.Load()
		s2 := r.allocation.Load()
		if s1 == nil || s1 != s2 || s1.phase != AllocationPublicationReady ||
			s1.diskRevision != activeDiskRevision || v == nil || v.Graph() == nil || len(v.Graph().AllocationRules()) == 0 {
			return false
		}
		if proof == nil || !proof.valid || f.EffectiveProvider == nil || f.EffectiveUpstream == nil ||
			proof.route.EndpointID != p.endpoint || proof.route.ProviderID != *f.EffectiveProvider ||
			proof.route.ModelID != p.model || proof.route.UpstreamModel != *f.EffectiveUpstream {
			return false
		}
		current, err := v.Graph().RouteModel(p.endpoint, proof.route.ProviderID, p.model)
		return err == nil && configured.SameTarget(proof.route, current)
	}
}

// allocationFinalizationValidLocked revalidates the terminal authority and the
// frozen actual target. The caller holds DecisionRW for reading and the session
// state lock. A target proof is present for allocation requests; pure legacy
// jobs keep their existing provider/upstream reachability check.
func (r *Router) allocationFinalizationValidLocked(p *PendingFinalization) bool {
	if r.selections[p.endpoint] != p.cell || p.seq != p.state.nextSeq {
		return false
	}
	f := p.final
	if f.EffectiveProvider == nil {
		return true
	}
	v := r.runtime.Load()
	if v == nil || v.Graph() == nil {
		return false
	}
	if p.target != nil {
		if !p.target.valid || p.target.route.EndpointID != p.endpoint ||
			p.target.route.ProviderID != *f.EffectiveProvider || p.target.route.ModelID != p.model ||
			f.EffectiveUpstream == nil || p.target.route.UpstreamModel != *f.EffectiveUpstream {
			return false
		}
		current, err := v.Graph().RouteModel(p.target.route.EndpointID, *f.EffectiveProvider, p.target.route.ModelID)
		if err != nil {
			return false
		}
		return configured.SameTarget(p.target.route, current)
	}
	route, err := v.Graph().RouteModel(p.endpoint, *f.EffectiveProvider, p.model)
	return err == nil && f.EffectiveUpstream != nil && route.UpstreamModel == *f.EffectiveUpstream
}

// prepareAllocationFinalization captures the existing finalization authority
// under short locks. The target check is a send-authorization fence: a removed
// or changed provider/upstream keeps the real terminal history but moves no
// binding. The large store transaction runs after every lock here is released.
func (r *Router) prepareAllocationFinalization(p *PendingFinalization) (store.FailoverFinalization, bool) {
	f := p.final
	r.runtime.DecisionRW.RLock()
	p.state.mu.Lock()
	valid := r.allocationFinalizationValidLocked(p)
	p.state.mu.Unlock()
	r.runtime.DecisionRW.RUnlock()
	f.MoveBinding = valid && f.EffectiveProvider != nil && finalizationRelaySuccess(f)
	f.AllocationTargetGuard = r.allocationTargetGuard(p)
	return f, valid
}

// markPending records an accepted terminal write that still needs a bounded
// metadata-only retry. The entry blocks later turns of this session until its
// outcome is durable or explicitly discarded.
func (r *Router) markPending(p *PendingFinalization) {
	p.state.mu.Lock()
	if p.state.pending == nil {
		p.state.pending = map[string]*PendingFinalization{}
	}
	if _, exists := p.state.pending[p.RequestID()]; !exists {
		p.state.pending[p.RequestID()] = p
		p.state.pendingCount.Add(1)
		p.state.publishPendingWakeLocked()
	}
	p.state.mu.Unlock()
	r.publishFinalizePending(p)
}

// publishFinalizePending publishes only the metadata barrier state. The
// confirmed path and attempt evidence stay frozen; no durable write, network
// send or optimistic member change is produced here.
func (r *Router) publishFinalizePending(p *PendingFinalization) {
	if p == nil || p.facts == nil {
		return
	}
	record, version, ok := p.facts.beginFinalizePending()
	if !ok {
		return
	}
	stateRef, stateSeq, _ := p.facts.liveReference()
	publishAllocationFinal(stateRef, record, p.RequestID(), version, stateSeq)
}

// clearPending removes exactly one settled or discarded barrier.
func (r *Router) clearPending(p *PendingFinalization) {
	p.state.mu.Lock()
	defer p.state.mu.Unlock()
	p.state.removePendingLocked(p.RequestID())
}

type admissionCredentialCheck struct {
	view            *configured.View
	state           *turnState
	seq             uint64
	provider, model string
	key             string
	order           uint64
	err             error
}
type admissionCredentialNeeded struct {
	view  *configured.View
	state *turnState
	seq   uint64
	route configured.Route
	// current is the admission-instant selection the route decision used.
	// Reusing it keeps a pin/schedule publication that lands during credential
	// I/O from moving this already-admitted new turn to the later primary. A
	// continuation keeps its bound route regardless and records the newest
	// current selection, so it does not preserve this snapshot.
	current         *store.EndpointSelection
	preserveCurrent bool
	images          frozenImages
}

func (*admissionCredentialNeeded) Error() string { return "admission credential check required" }

func (r *Router) resolveOutsideAuthority(ctx context.Context, route configured.Route) (string, uint64, error) {
	order := r.nextCredentialObservation()
	key, e := r.resolve(ctx, route.Credential)
	if e == nil && !credentials.ValidAccountKey(key) {
		e = &credentials.Error{Code: credentials.CodeFileInvalid}
	}
	if e != nil {
		return "", order, sessionErr(CodeCredentialUnavailable, "%s", credentials.SafeReason(e))
	}
	return key, order, nil
}

// Observation order follows the start of credential I/O, not its completion.
// Attempt callers separately revalidate routing authority before recording it.
func (r *Router) recordAttemptCredential(route configured.Route, e error, order uint64) {
	// A control preflight may retain an old route while a config PUT changes
	// its credential source. Even a later read of that old source says nothing
	// about the current provider's local availability or health identity.
	p, ok := r.runtime.Load().Graph().Provider(route.ProviderID)
	if !ok || p.Credential != route.Credential {
		return
	}
	state := CredentialLocallyAvailable
	if e != nil {
		state = CredentialUnavailable
	}
	r.credMu.Lock()
	if previous, ok := r.observedCredentials[route.ProviderID]; ok && previous.order > order {
		r.credMu.Unlock()
		return
	}
	r.observedCredentials[route.ProviderID] = credentialObservation{state: state, checkedAt: r.now().UTC(), order: order}
	r.credMu.Unlock()
	if e != nil && r.credentialUnavailable != nil {
		r.credentialUnavailable(route.ProviderID, order)
	}
}

func (r *Router) FinishAttempt(ctx context.Context, out store.AttemptOutcome) error {
	return r.store.FinishAttempt(ctx, out)
}
