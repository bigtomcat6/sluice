package session

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"sync"
	"time"

	"sluice/internal/configured"
	"sluice/internal/gateway"
	"sluice/internal/protocol"
	"sluice/internal/upstream"
)

// thinkingIdentity is one provider, upstream wire model and the declared
// protocol wire that actually observed the evidence. The same model on a
// different protocol is a different target for thinking verification.
type thinkingIdentity struct {
	provider, wire string
	protocol       protocol.ID
}

type thinkingPolicy struct {
	target configured.Upstream
	digest [32]byte
}

func thinkingIdentityFor(route configured.Route) thinkingIdentity {
	id, _ := route.WireProtocol()
	return thinkingIdentity{provider: route.ProviderID, wire: route.UpstreamModel, protocol: id}
}

// routeUsesPreferredWire reports whether the selected wire is the provider's
// preferred spelling. Only that wire can be confirmed by protocol-less history
// written before multi-protocol providers existed.
func routeUsesPreferredWire(route configured.Route) bool {
	wire, ok := route.WireProtocol()
	if !ok {
		return false
	}
	if route.API == "" {
		return true
	}
	if route.PreferredProtocol != "" {
		return wire == route.PreferredProtocol
	}
	primary, ok := configured.ProtocolForAPI(route.API)
	return ok && wire == primary
}

type thinkingEvidence struct {
	mu        sync.Mutex
	confirmed map[thinkingIdentity]struct{}
	policies  map[thinkingPolicy]*thinkingGeneration
}

type thinkingGeneration struct {
	identity     thinkingIdentity
	zeros        int
	blockedUntil time.Time
}

const thinkingZeroLimit = 3

// thinkingBlockTTL limits a learned unobserved-thinking block. The evidence is
// an inference about one target, not a permanent configuration fact; a false
// inference must recover without restarting Core.
const thinkingBlockTTL = 10 * time.Minute

// ThinkingAttempt carries the pre-send generation even if a publication
// retires that generation while the upstream is still responding.
type ThinkingAttempt struct {
	policy     thinkingPolicy
	identity   thinkingIdentity
	generation *thinkingGeneration
	// official marks an official-address table model, whose normal
	// zero-reasoning answer is a legal adaptive choice rather than evidence.
	official bool
}

func thinkingConfiguration(route configured.Route) thinkingPolicy {
	// Hash the frozen policy, never the request. Overlay source matters for
	// thinking precedence; empty versus missing does not.
	target := configured.Upstream{Provider: route.ProviderID, Model: route.UpstreamModel}
	route.EndpointID, route.Limit, route.Capabilities = "", configured.Limit{}, nil
	route.ModelID = upstream.ThinkingModelContract(route)
	if len(route.ProviderBody) == 0 {
		route.ProviderBody = nil
	}
	if len(route.ModelBody) == 0 {
		route.ModelBody = nil
	}
	if len(route.EndpointBody) == 0 {
		route.EndpointBody = nil
	}
	raw, _ := json.Marshal(route) // The compiled configuration is JSON-safe.
	return thinkingPolicy{target, sha256.Sum256(raw)}
}

func (p thinkingPolicy) matches(view *configured.View, endpoint string, route configured.Route) bool {
	if view == nil {
		return false
	}
	live, err := view.Graph().RouteTarget(endpoint, p.target.Provider, route.ModelID)
	if err != nil {
		return false
	}
	// The policy was hashed from the wire this attempt actually selected. A
	// bare preferred RouteTarget would retire every additional-wire policy.
	if wire, ok := route.WireProtocol(); ok {
		if wired, declared := live.WithWireProtocol(wire); declared {
			live = wired
		}
	}
	return thinkingConfiguration(live) == p
}

// Called for every publication, including views on which no sends occur.
// Check only the provider/model pairs and wire identities that have been touched.
func (e *thinkingEvidence) retire(view *configured.View) {
	// A policy generation stays live until no configured link resolves to it.
	var policies map[thinkingPolicy]*thinkingGeneration
	if view != nil && len(e.policies) != 0 {
		targets := make(map[configured.Upstream]struct{})
		for key := range e.policies {
			targets[key.target] = struct{}{}
		}
		view.Graph().VisitWireRouteTargets(targets, func(route configured.Route) {
			key := thinkingConfiguration(route)
			if generation := e.policies[key]; generation != nil {
				if policies == nil {
					policies = make(map[thinkingPolicy]*thinkingGeneration)
				}
				policies[key] = generation
			}
		})
	}
	e.policies = policies
	var confirmed map[thinkingIdentity]struct{}
	for key := range e.confirmed {
		if thinkingIdentityConfigured(view, key) {
			if confirmed == nil {
				confirmed = make(map[thinkingIdentity]struct{})
			}
			confirmed[key] = struct{}{}
		}
	}
	e.confirmed = confirmed
}

// thinkingIdentityConfigured reports whether a publication still configures the
// exact provider, wire model and declared protocol that observed the evidence.
func thinkingIdentityConfigured(view *configured.View, key thinkingIdentity) bool {
	if view == nil || view.Graph() == nil || key.protocol == "" {
		return false
	}
	provider, ok := view.Graph().Provider(key.provider)
	if !ok || !view.Graph().HasWireModel(key.provider, key.wire) {
		return false
	}
	if provider.API == "" {
		if key.protocol == protocol.OpenAIChat {
			return true
		}
	} else if id, ok := configured.ProtocolForAPI(provider.API); ok && id == key.protocol {
		return true
	}
	for _, id := range provider.AdditionalProtocols {
		if id == key.protocol {
			return true
		}
	}
	return false
}

func (r *Router) ThinkingRefusal(route configured.Route, requirement upstream.ThinkingSendRequirement) *upstream.ThinkingUnsupportedError {
	if r == nil || r.runtime == nil || requirement != upstream.ThinkingSendRequired {
		return nil
	}
	// A table model on the official address may legally choose not to think.
	// Never let a learned proxy streak block it, even if an older generation
	// still exists in memory.
	if upstream.IsOfficialTableTarget(route) {
		return nil
	}
	e := &r.runtime.thinking
	e.mu.Lock()
	defer e.mu.Unlock()
	if _, ok := e.confirmed[thinkingIdentityFor(route)]; ok {
		return nil
	}
	if len(e.policies) != 0 {
		if g := e.policies[thinkingConfiguration(route)]; g != nil && g.zeros >= thinkingZeroLimit {
			now := r.thinkingNow()
			if g.expired(now) {
				g.zeros, g.blockedUntil = 0, time.Time{}
				return nil
			}
			if g.blockedUntil.IsZero() {
				g.blockedUntil = now.Add(thinkingBlockTTL)
			}
			refusal := upstream.UnobservedThinkingTarget(route)
			refusal.BlockedUntil = g.blockedUntil
			return refusal
		}
	}
	return nil
}

// thinkingNow keeps the memory-only evidence testable without a Router
// constructed through NewRouter.
func (r *Router) thinkingNow() time.Time {
	if r.now != nil {
		return r.now()
	}
	return time.Now()
}

// expired reports whether a learned block has reached its end. A blocked
// generation always carries an expiry; a zero expiry is stamped by the caller.
func (g *thinkingGeneration) expired(now time.Time) bool {
	return g != nil && g.zeros >= thinkingZeroLimit && !g.blockedUntil.IsZero() && !now.Before(g.blockedUntil)
}

func (r *Router) ThinkingConfirmed(ctx context.Context, route configured.Route, requirement upstream.ThinkingSendRequirement) bool {
	if requirement != upstream.ThinkingSendRequired {
		return false
	}
	key := thinkingIdentityFor(route)
	e := &r.runtime.thinking
	e.mu.Lock()
	_, confirmed := e.confirmed[key]
	e.mu.Unlock()
	if confirmed || r.store == nil {
		return confirmed
	}
	// Durable history has no per-attempt protocol, so it can only prove the
	// provider's preferred wire. An additional wire builds its own live proof.
	if !routeUsesPreferredWire(route) {
		return false
	}
	confirmed, err := r.store.HasObservedThinking(ctx, route.ProviderID, route.UpstreamModel)
	if err != nil || !confirmed {
		return false // No readable evidence is not proof of a zero count.
	}
	e.mu.Lock()
	r.rememberThinking(key)
	e.mu.Unlock()
	return true
}

func (r *Router) CaptureThinkingAttempt(route configured.Route, requirement upstream.ThinkingSendRequirement) ThinkingAttempt {
	attempt := ThinkingAttempt{identity: thinkingIdentityFor(route)}
	if requirement != upstream.ThinkingSendRequired {
		return attempt
	}
	attempt.policy = thinkingConfiguration(route)
	attempt.official = upstream.IsOfficialTableTarget(route)
	e := &r.runtime.thinking
	e.mu.Lock()
	defer e.mu.Unlock()
	if _, confirmed := e.confirmed[attempt.identity]; confirmed {
		return attempt
	}
	if attempt.official {
		// Official table models adapt their thinking per request. Do not open a
		// zero streak for an answer that was allowed not to think.
		return attempt
	}
	g := e.policies[attempt.policy]
	if g == nil && attempt.policy.matches(r.runtime.Load(), route.EndpointID, route) {
		g = &thinkingGeneration{identity: attempt.identity}
		if e.policies == nil {
			e.policies = make(map[thinkingPolicy]*thinkingGeneration)
		}
		e.policies[attempt.policy] = g
	}
	attempt.generation = g
	return attempt
}

// VerifyThinking decides before downstream commit. The live proof check and
// the zero-streak update must share a lock with proof and publication.
func (r *Router) VerifyThinking(attempt ThinkingAttempt, observation gateway.ThinkingObservation, normal bool) (reject bool) {
	e := &r.runtime.thinking
	e.mu.Lock()
	defer e.mu.Unlock()
	if observation == gateway.ThinkingObserved {
		r.rememberThinking(attempt.identity)
		return false
	}
	if _, confirmed := e.confirmed[attempt.identity]; confirmed {
		return false
	}
	if attempt.official && normal {
		// Normal zero reasoning from a table model on the official address is
		// adaptive behavior, not a swallowed-thinking signal.
		return false
	}
	if !normal {
		return observation == gateway.ThinkingZero
	}
	g := attempt.generation
	if g == nil || e.policies[attempt.policy] != g {
		return false
	}
	now := r.thinkingNow()
	if g.expired(now) {
		g.zeros, g.blockedUntil = 0, time.Time{}
	}
	if observation != gateway.ThinkingZero {
		// A held unknown completion must not undo an already learned refusal.
		if g.zeros < thinkingZeroLimit {
			g.zeros = 0
		}
		return false
	}
	if g.zeros < thinkingZeroLimit {
		g.zeros++
		if g.zeros >= thinkingZeroLimit {
			g.blockedUntil = now.Add(thinkingBlockTTL)
		}
	}
	return g.zeros >= thinkingZeroLimit
}

// The thinking mutex binds the live evidence to the published graph.
func (r *Router) rememberThinking(key thinkingIdentity) {
	e := &r.runtime.thinking
	if _, ok := e.confirmed[key]; ok {
		return
	}
	if view := r.runtime.Load(); view != nil && view.Graph().HasWireModel(key.provider, key.wire) {
		if e.confirmed == nil {
			e.confirmed = make(map[thinkingIdentity]struct{})
		}
		e.confirmed[key] = struct{}{}
		for policy, generation := range e.policies {
			if generation.identity == key {
				delete(e.policies, policy)
			}
		}
	}
}
