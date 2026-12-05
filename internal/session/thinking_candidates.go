package session

import (
	"errors"
	"slices"

	"sluice/internal/configured"
	"sluice/internal/gateway"
	"sluice/internal/upstream"
)

// thinkingRefusal returns the typed pre-send refusal carried by err, if any.
// Only this exact error may make routing skip a frozen candidate.
func thinkingRefusal(err error) *upstream.ThinkingUnsupportedError {
	var refusal *upstream.ThinkingUnsupportedError
	if errors.As(err, &refusal) {
		return refusal
	}
	return nil
}

// filterThinkingCapabilities removes frozen candidates whose exact target
// cannot express the request's effective thinking intent. It never widens the
// admission instant's order: a skipped candidate is dropped, and a rebind uses
// the first remaining candidate. A fixed target or live continuation is not
// rebound; its own typed refusal is returned instead.
func (r *Router) filterThinkingCapabilities(request gateway.ValidatedRequest, graph *configured.Graph, endpointID string, route *configured.Route, frozen *failoverRequest, allowRebind bool, fences ...*EligibilityFence) error {
	kept := make([]string, 0, len(frozen.candidates))
	var firstRefusal *upstream.ThinkingUnsupportedError
	var startRefusal *upstream.ThinkingUnsupportedError
	for _, provider := range frozen.candidates {
		candidate, err := graph.RouteModel(endpointID, provider, route.ModelID)
		if err != nil {
			// The frozen order already dropped references it cannot resolve.
			continue
		}
		candidate = frozen.imageCapabilities.apply(candidate)
		// Use the wire this candidate will actually send on. A target that only
		// declares the inbound protocol through its additional list is still
		// judged on that wire, never on a stale preferred spelling.
		if wired, ok := frozen.applyWire(candidate); ok {
			candidate = wired
		}
		selected, err := gateway.ValidateSelectedRequestResult(request, candidate)
		if err == nil {
			if _, refusal := r.SelectEligibleSend(candidate, selected, fences...); refusal != nil {
				err = refusal
			}
		}
		if refusal := thinkingRefusal(err); refusal != nil {
			if firstRefusal == nil {
				firstRefusal = refusal
			}
			if provider == route.ProviderID {
				startRefusal = refusal
			}
			continue
		}
		kept = append(kept, provider)
	}
	if len(kept) == 0 {
		if firstRefusal != nil {
			return firstRefusal
		}
		return &gateway.Error{Code: gateway.CodeUnsupportedFeature, Detail: "no configured provider supports the complete request"}
	}
	if !slices.Contains(kept, route.ProviderID) {
		if !allowRebind {
			if startRefusal != nil {
				return startRefusal
			}
			return &gateway.Error{Code: gateway.CodeUnsupportedFeature, Detail: "the frozen target does not support the complete request"}
		}
		rebound, err := graph.RouteModel(endpointID, kept[0], route.ModelID)
		if err != nil {
			return sessionErr("provider_not_in_endpoint", "selected provider is not an endpoint upstream")
		}
		*route = frozen.imageCapabilities.apply(rebound)
		// A rebind must keep the wire already frozen for that candidate.
		if wired, ok := frozen.applyWire(*route); ok {
			*route = wired
		}
		frozen.initialProvider = rebound.ProviderID
	}
	if frozen.hot != "" && !slices.Contains(kept, frozen.hot) {
		frozen.hot = ""
		frozen.hotExpiresAtMS = 0
	}
	frozen.candidates = kept
	return nil
}
