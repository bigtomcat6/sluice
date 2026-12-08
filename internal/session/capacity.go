package session

import (
	"context"
	"encoding/json"
	"math"
	"sync/atomic"
	"time"

	"sluice/internal/capacity"
	"sluice/internal/configured"
	"sluice/internal/credentials"
	"sluice/internal/gateway"
	"sluice/internal/protocol"
)

// answeredRecord is the in-memory memory of the last successful answer. The
// durable turn binding is admission state and cannot stand in for it: a turn
// binds its start point before any send, including a purely local ending.
type answeredRecord struct {
	provider, model string
	// account is the actual credential digest of the successful send. It is
	// part of the shrink-only cache affinity when both sides know it.
	account string
	atMS    int64
}

// shrinkAffinity is the admission-frozen cache-affine target for the
// capacity-shrink wait. It is deliberately separate from hot: it never
// reorders candidates or changes the ordinary frozen defaults, and dispatch
// consults it only when the scan reaches this exact target and capacity is
// full for reasons of a real provider-concurrency reduction.
type shrinkAffinity struct {
	provider, model, account string
	expiresAtMS              int64
}

// HotProvider returns the frozen cache-hot provider, or "" when none survived
// candidate filtering. It never consults the durable admission binding.
func (sel *RequestSelection) HotProvider() string {
	if sel == nil || sel.failover == nil {
		return ""
	}
	return sel.failover.hot
}

// CapacityHolder identifies this request's session + route for holds and
// waiting priority.
func (sel *RequestSelection) CapacityHolder() capacity.Holder {
	if sel == nil {
		return capacity.Holder{}
	}
	return capacity.Holder{Session: sel.SessionHMAC, Route: sel.Route.EndpointID}
}

// AttemptStarted reports whether a real send to provider already started. A
// candidate recheck must skip such a provider without consuming the capable
// attempt count a second time.
func (sel *RequestSelection) AttemptStarted(provider string) bool {
	if sel == nil || sel.failover == nil {
		return false
	}
	sel.failover.mu.Lock()
	defer sel.failover.mu.Unlock()
	return sel.failover.started[provider]
}

// EstimatedTokens projects the original request body with the session's last
// successful prompt/body ratio, or one quarter when there is none. The
// estimate is at least one token and saturates at MaxInt64.
func (sel *RequestSelection) EstimatedTokens() int64 {
	if sel == nil || sel.failover == nil {
		return 1
	}
	ratio := 0.25
	if sel.state != nil {
		if bits := sel.state.tokenRatio.Load(); bits != 0 {
			ratio = math.Float64frombits(bits)
		}
	}
	product := float64(len(sel.failover.original.Body)) * ratio
	// A finite product can round onto 2^63, outside int64. Conversion there is
	// implementation-defined (amd64 wraps to MinInt64) and the one-token floor
	// would mask it, so saturate instead.
	if product >= float64(math.MaxInt64) {
		return math.MaxInt64
	}
	tokens := int64(math.Ceil(product))
	if tokens < 1 {
		return 1
	}
	return tokens
}

// hotProviderInfo returns lastAnswered only while it still describes this
// public model, remains in the admission graph, has a positive cache TTL and
// has not outlived it. The record is memory-only and does not read a turn
// binding. The returned expiry is trusted last-answer time plus that provider
// TTL in Unix milliseconds, frozen for this admission.
func (r *Router) hotProviderInfo(state *turnState, graph *configured.Graph, model string) (string, int64) {
	if r == nil || state == nil || graph == nil {
		return "", 0
	}
	answered := state.lastAnswered.Load()
	if answered == nil || answered.model != model {
		return "", 0
	}
	provider, ok := graph.Provider(answered.provider)
	if !ok || provider.CacheTTLSeconds <= 0 {
		return "", 0
	}
	expiresAtMS := answered.atMS + int64(provider.CacheTTLSeconds)*1000
	if r.now().UTC().UnixMilli() > expiresAtMS {
		return "", 0
	}
	return answered.provider, expiresAtMS
}

// HotCacheExpiresAt returns the admission-frozen cache expiry of the hot
// provider, or the zero time when this request has no trusted hot candidate.
// Dispatch uses it only to stop a shrink-sticky wait at cache expiry; it never
// invents a timer or reads newer TTL configuration.
func (sel *RequestSelection) HotCacheExpiresAt() time.Time {
	if sel == nil || sel.failover == nil || sel.failover.hot == "" || sel.failover.hotExpiresAtMS == 0 {
		return time.Time{}
	}
	return time.UnixMilli(sel.failover.hotExpiresAtMS)
}

// shrinkAffinityInfo freezes the last successful actual target for the
// shrink-only wait. The provider's current cache TTL and the trusted success
// timestamp are used exactly like the hot freeze; an expired or unconfigured
// target yields no affinity. It never promotes that target.
func (r *Router) shrinkAffinityInfo(state *turnState, graph *configured.Graph) *shrinkAffinity {
	if r == nil || state == nil || graph == nil {
		return nil
	}
	answered := state.lastAnswered.Load()
	if answered == nil || answered.provider == "" || answered.model == "" {
		return nil
	}
	provider, ok := graph.Provider(answered.provider)
	if !ok || provider.CacheTTLSeconds <= 0 {
		return nil
	}
	expiresAtMS := answered.atMS + int64(provider.CacheTTLSeconds)*1000
	if r.now().UTC().UnixMilli() > expiresAtMS {
		return nil
	}
	return &shrinkAffinity{provider: answered.provider, model: answered.model, account: answered.account, expiresAtMS: expiresAtMS}
}

// shrinkCacheAffinity returns the frozen shrink-only target. The dedicated
// record comes from the last successful actual target; an older admission
// without it falls back to the hot fields so existing behavior is unchanged.
// It never promotes the target and never mutates the frozen candidate order.
func (sel *RequestSelection) shrinkCacheAffinity() *shrinkAffinity {
	if sel == nil || sel.failover == nil {
		return nil
	}
	if affinity := sel.failover.shrink; affinity != nil {
		return affinity
	}
	if sel.failover.hot == "" || sel.failover.hotExpiresAtMS == 0 {
		return nil
	}
	return &shrinkAffinity{provider: sel.failover.hot, model: sel.Route.ModelID, expiresAtMS: sel.failover.hotExpiresAtMS}
}

// ShrinkCacheTarget returns the admission-frozen provider, actual model and
// cache expiry used only by the capacity-shrink wait.
func (sel *RequestSelection) ShrinkCacheTarget() (string, string, time.Time, bool) {
	affinity := sel.shrinkCacheAffinity()
	if affinity == nil {
		return "", "", time.Time{}, false
	}
	return affinity.provider, affinity.model, time.UnixMilli(affinity.expiresAtMS), true
}

// ShrinkAffinityMatch reports whether provider/model/account is the frozen
// successful target and returns its cache expiry. Account identity is part of
// the comparison only when both the frozen record and the caller know it; a
// sibling model never matches. The caller still checks the expiry against its
// own clock so an exact boundary is not treated as live.
func (sel *RequestSelection) ShrinkAffinityMatch(provider, model, account string) (time.Time, bool) {
	affinity := sel.shrinkCacheAffinity()
	if affinity == nil || affinity.provider != provider || affinity.model != model {
		return time.Time{}, false
	}
	if affinity.account != "" && account != "" && affinity.account != account {
		return time.Time{}, false
	}
	return time.UnixMilli(affinity.expiresAtMS), true
}

// RecordTokenRatio stores the last successful prompt-token/body-byte ratio for
// later estimates in this session. Dispatch calls it only for a real success.
func (r *Router) RecordTokenRatio(sel *RequestSelection, promptTokens int64) {
	if r == nil || sel == nil || sel.failover == nil || sel.state == nil || promptTokens <= 0 {
		return
	}
	size := len(sel.failover.original.Body)
	if size <= 0 {
		return
	}
	sel.state.tokenRatio.Store(math.Float64bits(float64(promptTokens) / float64(size)))
}

// StrictSelection builds the capacity/usage view for one already-frozen strict
// turn. It reuses the session token-ratio memory exactly like ordinary
// admission, but freezes no candidates and reads no selection: the caller owns
// the route and must release the returned function after the turn settles.
func (r *Router) StrictSelection(hash string, route configured.Route, request gateway.ValidatedRequest, selected gateway.SelectedRequest, eligibility *EligibilityFence) (*RequestSelection, func(), error) {
	if r == nil {
		return nil, nil, sessionErr(CodeInternal, "the session router is unavailable")
	}
	now := r.now()
	state, err := r.acquire(turnKey{SessionHMAC: hash, EndpointID: route.EndpointID}, now)
	if err != nil {
		return nil, nil, err
	}
	request.Body = append(json.RawMessage(nil), request.Body...)
	// The strict claim bound only the account; this turn already selected one
	// effective wire. Record it so every later capacity, credential and send
	// fence judges the declaration the turn will actually use.
	wires := make(map[configured.Upstream]protocol.ID, 1)
	if wire, ok := route.WireProtocol(); ok {
		wires[wireKey(route.ProviderID, route.ModelID)] = wire
	}
	frozen := &failoverRequest{
		original: request, limit: 1, initialProvider: route.ProviderID,
		started: map[string]bool{}, outcome: new(atomic.Pointer[effectiveOutcome]),
		wires: wires,
	}
	sel := &RequestSelection{
		failover: frozen, Route: route, ClientProtocol: request.Protocol,
		SessionHMAC: hash, StartedAt: now, Body: selected.Body, ClientBody: append(json.RawMessage(nil), request.Body...), ThinkingRequirement: selected.Thinking,
		ConversionLossy: selected.Lossy, ToolNames: selected.ToolNames, state: state, eligibility: eligibility,
	}
	return sel, func() { r.release(state) }, nil
}

// AcquireCapacity is the non-blocking provider/model admission for one frozen
// route. A nil engine means this Router has no capacity state.
func (r *Router) AcquireCapacity(sel *RequestSelection, route configured.Route, key ...string) (*capacity.Ticket, error) {
	if r == nil || r.runtime == nil || sel == nil {
		return nil, nil
	}
	engine := r.runtime.Capacity()
	if engine == nil {
		return nil, nil
	}
	want := capacity.Want{
		Provider: route.ProviderID,
		Model:    route.ModelID,
		Tokens:   sel.EstimatedTokens(),
	}
	if len(key) > 0 {
		want.CredentialDigest = credentials.CredentialDigest(key[0])
		want.Origin = configured.UpstreamOrigin(route.BaseURL)
	}
	return engine.TryAcquire(sel.CapacityHolder(), want)
}

// WaitCapacity queues this request for its frozen candidate order and returns
// the provider whose want was granted. Hot is the hot provider's index in
// providers, or -1 when it is absent.
func (r *Router) WaitCapacity(ctx context.Context, sel *RequestSelection, providers []string, deadline time.Time) (string, *capacity.Ticket, error) {
	targets := make([]configured.Upstream, 0, len(providers))
	for _, p := range providers {
		targets = append(targets, sel.TargetForProvider(p))
	}
	target, ticket, err := r.WaitTargetCapacity(ctx, sel, targets, deadline)
	return target.Provider, ticket, err
}

func (r *Router) WaitTargetCapacity(ctx context.Context, sel *RequestSelection, targets []configured.Upstream, deadline time.Time, resolved ...map[configured.Upstream]capacity.Want) (configured.Upstream, *capacity.Ticket, error) {
	return r.WaitTargetCapacityWatching(ctx, sel, targets, deadline, capacity.ShrinkWatch{}, resolved...)
}

// WaitTargetCapacityWatching may return a ShrinkObserved event instead of a
// grant so dispatch can apply the frozen cache policy before re-registering.
func (r *Router) WaitTargetCapacityWatching(ctx context.Context, sel *RequestSelection, targets []configured.Upstream, deadline time.Time, watch capacity.ShrinkWatch, resolved ...map[configured.Upstream]capacity.Want) (configured.Upstream, *capacity.Ticket, error) {
	if r == nil || r.runtime == nil || sel == nil {
		return configured.Upstream{}, nil, nil
	}
	engine := r.runtime.Capacity()
	if engine == nil {
		return configured.Upstream{}, nil, nil
	}
	hot := sel.HotProvider()
	hotIndex := -1
	wants := make([]capacity.Want, 0, len(targets))
	tokens := sel.EstimatedTokens()
	for index, target := range targets {
		if target.Provider == hot && hot != "" && !sel.instanceRequest() {
			hotIndex = index
		}
		want := capacity.Want{Provider: target.Provider, Model: target.Model, Tokens: tokens}
		if len(resolved) > 0 {
			if snapshot, ok := resolved[0][target]; ok {
				want.CredentialDigest, want.Origin = snapshot.CredentialDigest, snapshot.Origin
			}
		}
		wants = append(wants, want)
	}
	index, ticket, err := engine.Wait(ctx, capacity.WaitSpec{Holder: sel.CapacityHolder(), Wants: wants, Hot: hotIndex, Shrink: watch}, deadline)
	if err != nil || index < 0 || index >= len(targets) {
		return configured.Upstream{}, nil, err
	}
	return targets[index], ticket, nil
}

// PreparedCapacityTarget is one frozen leaf with the exact credential identity
// the shared capacity engine must account. It is memory-only and never carries
// the credential value.
type PreparedCapacityTarget struct {
	Want  capacity.Want
	Route configured.Route
	Key   string
	Order uint64
}

// PrepareCapacityTarget performs credential I/O outside capacity and decision
// locks. RouteTarget keeps legacy and explicit instance targets on their own
// resolution path; the credential digest and origin are the exact capacity
// identity a later send revalidates.
func (r *Router) PrepareCapacityTarget(ctx context.Context, endpoint string, want capacity.Want) (PreparedCapacityTarget, error) {
	view := r.runtime.Load()
	if view == nil || view.Graph() == nil {
		return PreparedCapacityTarget{}, sessionErr(CodeConfigConflict, "configuration is unavailable")
	}
	route, err := view.Graph().RouteTarget(endpoint, want.Provider, want.Model)
	if err != nil {
		return PreparedCapacityTarget{}, sessionErr(CodeConfigConflict, "the frozen capacity target is unavailable")
	}
	key, order, err := r.resolveOutsideAuthority(ctx, route)
	r.runtime.DecisionRW.RLock()
	currentView := r.runtime.Load()
	allowed := false
	if currentView != nil && currentView.Graph() != nil {
		current, currentErr := currentView.Graph().RouteTarget(endpoint, want.Provider, want.Model)
		allowed = currentErr == nil && configured.SameTarget(route, current)
	}
	if allowed {
		r.recordAttemptCredential(route, err, order)
	}
	r.runtime.DecisionRW.RUnlock()
	if ctx.Err() != nil {
		return PreparedCapacityTarget{}, ctx.Err()
	}
	if !allowed {
		return PreparedCapacityTarget{}, sessionErr(CodeConfigConflict, "the frozen capacity target changed")
	}
	if err != nil {
		return PreparedCapacityTarget{}, err
	}
	want.CredentialDigest, want.Origin = credentials.CredentialDigest(key), configured.UpstreamOrigin(route.BaseURL)
	return PreparedCapacityTarget{Want: want, Route: route, Key: key, Order: order}, nil
}

// PrepareCapacityWant performs credential I/O outside capacity and decision locks.
// Only the private digest/origin crosses into the selector; Commit must compare
// its own immutable key snapshot before it can use the reservation.
func (r *Router) PrepareCapacityWant(ctx context.Context, endpoint string, want capacity.Want) (capacity.Want, error) {
	prepared, err := r.PrepareCapacityTarget(ctx, endpoint, want)
	if err != nil {
		return want, err
	}
	return prepared.Want, nil
}

// AuthorizeCapacitySnapshot holds the publication read fence through the
// account authorization, in the existing DecisionRW -> capacity lock order.
// The caller still owns the original Dispatched/Finish accounting boundary.
func (r *Router) AuthorizeCapacitySnapshot(sel *RequestSelection, route configured.Route, key string, ticket *capacity.Ticket, send bool) (current, authorized bool) {
	r.runtime.DecisionRW.RLock()
	defer r.runtime.DecisionRW.RUnlock()
	if sel != nil && sel.frozenView != nil {
		current = r.attemptAllowedLocked(sel) && r.attemptTargetAllowedLocked(sel, route.ProviderID, route.ModelID)
	} else {
		view := r.runtime.Load()
		if view != nil && view.Graph() != nil {
			live, err := view.Graph().RouteModel(route.EndpointID, route.ProviderID, route.ModelID)
			current = err == nil && configured.SameTarget(route, live)
		}
	}
	if !current {
		return false, false
	}
	origin, digest := configured.UpstreamOrigin(route.BaseURL), credentials.CredentialDigest(key)
	if send {
		return true, ticket.AuthorizeSend(route.ProviderID, route.ModelID, origin, digest)
	}
	return true, ticket.Authorizes(route.ProviderID, route.ModelID, origin, digest)
}

// CapacityHold proposes the post-answer cache hold for one provider. The
// current view supplies the TTL; a removed provider or zero TTL has no hold.
// A tool-call answer starts strong for min(60s, TTL) and then turns weak.
func (r *Router) CapacityHold(provider string, finishReason *string, finished time.Time) *capacity.Hold {
	if r == nil || r.runtime == nil {
		return nil
	}
	spec, ok := r.graph().Provider(provider)
	if !ok || spec.CacheTTLSeconds <= 0 {
		return nil
	}
	ttl := time.Duration(spec.CacheTTLSeconds) * time.Second
	hold := &capacity.Hold{ExpiresAt: finished.Add(ttl)}
	if finishReason != nil && *finishReason == "tool_calls" {
		strong := ttl
		if strong > capacity.StrongHoldMax {
			strong = capacity.StrongHoldMax
		}
		hold.StrongUntil = finished.Add(strong)
	}
	return hold
}

// RecordAnswered remembers the last successful answer for hot-provider
// selection. A concurrent request may finish later but call this earlier; an
// existing later answer wins, so completion order rather than call order is
// authoritative.
func (r *Router) RecordAnswered(sel *RequestSelection, provider string, finished time.Time) {
	if r == nil || sel == nil || sel.state == nil {
		return
	}
	r.recordAnswered(sel, answeredRecord{provider: provider, model: sel.Route.ModelID, account: sel.Route.CredentialDigest, atMS: finished.UTC().UnixMilli()})
}

// RecordAnsweredTarget remembers the actual selected target of a successful
// send. The public model and credential digest come from the lease, not from
// the admission's initial route, so instance failover and sibling models are
// recorded exactly.
func (r *Router) RecordAnsweredTarget(sel *RequestSelection, route configured.Route, finished time.Time) {
	if r == nil || sel == nil || sel.state == nil {
		return
	}
	r.recordAnswered(sel, answeredRecord{provider: route.ProviderID, model: route.ModelID, account: route.CredentialDigest, atMS: finished.UTC().UnixMilli()})
}

func (r *Router) recordAnswered(sel *RequestSelection, next answeredRecord) {
	for {
		old := sel.state.lastAnswered.Load()
		if old != nil && old.atMS > next.atMS {
			return
		}
		if sel.state.lastAnswered.CompareAndSwap(old, &next) {
			return
		}
	}
}

// ForgetAnswered clears the hot provider and this session's cache hold. It is
// a real-upstream failure operation; Router.End never calls it because its
// failed flag is also true for local endings.
func (r *Router) ForgetAnswered(sel *RequestSelection) {
	if sel == nil {
		return
	}
	if sel.state != nil {
		sel.state.lastAnswered.Store(nil)
	}
	if r != nil && r.runtime != nil {
		if engine := r.runtime.Capacity(); engine != nil {
			// No DecisionRW is taken here; the engine mutex is innermost.
			engine.DropHold(sel.CapacityHolder())
		}
	}
}
