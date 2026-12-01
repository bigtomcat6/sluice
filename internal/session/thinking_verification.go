package session

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"sync"

	"sluice/internal/configured"
	"sluice/internal/gateway"
	"sluice/internal/upstream"
)

type thinkingIdentity struct{ provider, wire string }
type thinkingPolicy struct {
	target configured.Upstream
	digest [32]byte
}

type thinkingEvidence struct {
	mu        sync.Mutex
	confirmed map[thinkingIdentity]struct{}
	policies  map[thinkingPolicy]*thinkingGeneration
}

type thinkingGeneration struct {
	identity thinkingIdentity
	zeros    int
}

const thinkingZeroLimit = 3

// ThinkingAttempt carries the pre-send generation even if a publication
// retires that generation while the upstream is still responding.
type ThinkingAttempt struct {
	policy     thinkingPolicy
	identity   thinkingIdentity
	generation *thinkingGeneration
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

func (p thinkingPolicy) matches(view *configured.View, endpoint, model string) bool {
	if view == nil {
		return false
	}
	route, err := view.Graph().RouteTarget(endpoint, p.target.Provider, model)
	return err == nil && thinkingConfiguration(route) == p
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
		if view != nil && view.Graph().HasWireModel(key.provider, key.wire) {
			if confirmed == nil {
				confirmed = make(map[thinkingIdentity]struct{})
			}
			confirmed[key] = struct{}{}
		}
	}
	e.confirmed = confirmed
}

func (r *Router) ThinkingRefusal(route configured.Route, requirement upstream.ThinkingSendRequirement) *upstream.ThinkingUnsupportedError {
	if r == nil || r.runtime == nil || requirement != upstream.ThinkingSendRequired {
		return nil
	}
	e := &r.runtime.thinking
	e.mu.Lock()
	defer e.mu.Unlock()
	if _, ok := e.confirmed[thinkingIdentity{route.ProviderID, route.UpstreamModel}]; ok {
		return nil
	}
	if len(e.policies) != 0 {
		if g := e.policies[thinkingConfiguration(route)]; g != nil && g.zeros >= thinkingZeroLimit {
			return upstream.UnobservedThinkingTarget(route)
		}
	}
	return nil
}

func (r *Router) ThinkingConfirmed(ctx context.Context, route configured.Route, requirement upstream.ThinkingSendRequirement) bool {
	if requirement != upstream.ThinkingSendRequired {
		return false
	}
	key := thinkingIdentity{route.ProviderID, route.UpstreamModel}
	e := &r.runtime.thinking
	e.mu.Lock()
	_, confirmed := e.confirmed[key]
	e.mu.Unlock()
	if confirmed || r.store == nil {
		return confirmed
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
	attempt := ThinkingAttempt{identity: thinkingIdentity{route.ProviderID, route.UpstreamModel}}
	if requirement != upstream.ThinkingSendRequired {
		return attempt
	}
	attempt.policy = thinkingConfiguration(route)
	e := &r.runtime.thinking
	e.mu.Lock()
	defer e.mu.Unlock()
	if _, confirmed := e.confirmed[attempt.identity]; confirmed {
		return attempt
	}
	g := e.policies[attempt.policy]
	if g == nil && attempt.policy.matches(r.runtime.Load(), route.EndpointID, route.ModelID) {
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
	if !normal {
		return observation == gateway.ThinkingZero
	}
	g := attempt.generation
	if g == nil || e.policies[attempt.policy] != g {
		return false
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
