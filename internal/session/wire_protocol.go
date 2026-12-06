package session

import (
	"sluice/internal/configured"
	"sluice/internal/gateway"
	"sluice/internal/protocol"
)

// wireKey is the frozen target identity used for per-request protocol memory.
func wireKey(provider, model string) configured.Upstream {
	return configured.Upstream{Provider: provider, Model: model}
}

// rememberWire records the one effective outbound protocol for a frozen target.
// The map is built during admission before the selection is published, so it is
// read-only afterwards and needs no lock.
func (p *failoverRequest) rememberWire(target configured.Upstream, id protocol.ID) {
	if p.wires == nil {
		p.wires = make(map[configured.Upstream]protocol.ID)
	}
	p.wires[target] = id
}

// frozenWire returns the protocol selected for one exact target.
func (p *failoverRequest) frozenWire(target configured.Upstream) (protocol.ID, bool) {
	if p == nil || p.wires == nil {
		return "", false
	}
	id, ok := p.wires[target]
	return id, ok
}

// applyWire reapplies the frozen wire spelling to a reconstructed route. It
// reports false only when the frozen protocol is no longer declared, which a
// caller must treat as a changed target rather than silently converting.
func (p *failoverRequest) applyWire(route configured.Route) (configured.Route, bool) {
	id, ok := p.frozenWire(wireKey(route.ProviderID, route.ModelID))
	if !ok {
		return route, true
	}
	return route.WithWireProtocol(id)
}

// SelectRouteWire derives the tool requirement from the validated request and
// returns the route carrying its one effective wire. It is the strict edge's
// post-body selection: the claim already bound the account, and this call
// performs no credential or capacity work.
func SelectRouteWire(route configured.Route, request gateway.ValidatedRequest) (configured.Route, error) {
	return selectRouteWire(nil, request, route)
}

// selectRouteWire derives the tool requirement from the frozen source and
// selects the one effective wire for this candidate. It performs no credential
// or capacity work; a caller may still record the answer in its frozen plan.
func selectRouteWire(wires map[configured.Upstream]protocol.ID, request gateway.ValidatedRequest, route configured.Route) (configured.Route, error) {
	if request.Protocol == protocol.SystemOne {
		return route, nil
	}
	return selectWireInto(wires, request, route)
}

// freezeCandidateWires selects and records the effective wire of every frozen
// legacy candidate, then returns the start route carrying its own selection.
func freezeCandidateWires(request gateway.ValidatedRequest, graph *configured.Graph, endpointID, modelID string, frozen *failoverRequest, start configured.Route) (configured.Route, error) {
	for _, provider := range frozen.candidates {
		candidate, err := graph.RouteModel(endpointID, provider, modelID)
		if err != nil {
			// The frozen order already dropped references it cannot resolve.
			continue
		}
		candidate = frozen.imageCapabilities.apply(candidate)
		wired, err := selectRouteWire(frozen.wires, request, candidate)
		if err != nil {
			if gateway.IsCandidateIncompatible(err) {
				continue
			}
			return configured.Route{}, err
		}
		if provider == start.ProviderID {
			start = wired
		}
	}
	return start, nil
}

// candidateNeedsTools reports the tool requirement of the candidate request
// after its configured overlays. A client body can be tool-free while the
// provider or model body adds tools, which is the request the send actually
// carries. The structural client read stays first so the common no-tools case
// never assembles a candidate; only a Chat source that could choose either
// declared wire needs the overlaid answer.
func candidateNeedsTools(request gateway.ValidatedRequest, route configured.Route) bool {
	if request.Protocol != "" && request.Protocol != protocol.OpenAIChat {
		return false
	}
	if needs, err := protocol.ChatBodyNeedsTools(request.Body); err == nil && needs {
		return true
	}
	if !route.DeclaresProtocol(protocol.OpenAIChat) || !route.DeclaresProtocol(protocol.OpenAIResponses) {
		return false
	}
	needs, err := gateway.CandidateSourceNeedsTools(request, route)
	return err == nil && needs
}

// selectWireInto chooses and records one candidate's effective protocol. The
// source request is already frozen; the overlaid tool requirement and the
// answer are never recomputed from a later live preference.
func selectWireInto(wires map[configured.Upstream]protocol.ID, request gateway.ValidatedRequest, route configured.Route) (configured.Route, error) {
	source := request.Protocol
	if source == "" {
		source = protocol.OpenAIChat
	}
	id := route.EffectiveProtocol(source, candidateNeedsTools(request, route))
	if wires != nil {
		wires[wireKey(route.ProviderID, route.ModelID)] = id
	}
	if id == protocol.SystemOne {
		return route, nil
	}
	selected, ok := route.WithWireProtocol(id)
	if !ok {
		return configured.Route{}, sessionErr(CodeInternal, "the frozen target protocol is not declared")
	}
	return selected, nil
}
