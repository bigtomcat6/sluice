package session

import (
	"sluice/internal/configured"
	"sluice/internal/gateway"
	"sluice/internal/protocol"
	"sluice/internal/store"
)

// responsesHistory records the signer of any sealed Responses input items
// before candidate fit. It never creates storage: the previous turn binding is
// the issuer when present; otherwise only the frozen start target may receive
// the ciphertext unchanged.
func (r *Router) responsesHistory(request gateway.ValidatedRequest, graph *configured.Graph, endpoint string, binding store.TurnBinding, missing bool, start configured.Route) *gateway.ResponsesHistory {
	if request.Protocol != protocol.OpenAIResponses {
		return nil
	}
	var bound *configured.Route
	if !missing {
		route, err := graph.RouteModel(endpoint, binding.ProviderID, binding.ModelID)
		if err != nil {
			route, err = graph.RouteInstance(endpoint, binding.ProviderID, binding.ModelID)
		}
		if err == nil {
			copied := route
			bound = &copied
		}
	}
	return gateway.NewResponsesHistory(start, bound, !missing)
}

// applyResponsesHistory attaches the history origin to a request before its
// selected body is built. frozen.original is updated when an already-frozen
// request will be used for every later attempt.
func (r *Router) applyResponsesHistory(request *gateway.ValidatedRequest, frozen *failoverRequest, graph *configured.Graph, endpoint string, binding store.TurnBinding, missing bool, start configured.Route) {
	if request == nil {
		return
	}
	history := r.responsesHistory(*request, graph, endpoint, binding, missing, start)
	request.History = history
	if frozen != nil {
		frozen.original.History = history
	}
}
