package session

import (
	"encoding/json"
	"errors"
	"sync/atomic"

	"sluice/internal/configured"
	"sluice/internal/gateway"
	"sluice/internal/protocol"
	"sluice/internal/routepolicy"
	"sluice/internal/store"
	"sluice/internal/upstream"
)

// mainFreezeInstanceAttempts is the exact d58c5bf6 (main) admission loop, kept
// only as the benchmark baseline for Task A3. It has the #320 request-scoped
// reuse but not the request-level fast analysis. Do not change its behavior.
func mainFreezeInstanceAttempts(request gateway.ValidatedRequest, id string, plan routepolicy.Plan, graph *configured.Graph, budget gateway.RequestBudget, attempts int, r *Router) (*failoverRequest, configured.Route, error) {
	var eligibility *EligibilityFence
	if r != nil {
		eligibility = r.NewEligibilityFence(request.Protocol)
	}
	request.Body = append(json.RawMessage(nil), request.Body...)
	order, err := graph.ResolveInstanceOrder(id, plan.Items)
	if err != nil {
		return nil, configured.Route{}, err
	}
	hasImages, err := gateway.RequestHasImages(request)
	if err != nil {
		return nil, configured.Route{}, err
	}
	source := request.Protocol
	if source == "" {
		source = protocol.OpenAIChat
	}
	descriptor, ok := protocol.Lookup(source)
	if !ok {
		return nil, configured.Route{}, &gateway.Error{Code: gateway.CodeInvalidRequest, Detail: "the request protocol is not supported"}
	}
	for _, item := range order {
		target, ok := configured.ProtocolForAPI(item.Route.API)
		if !ok {
			return nil, configured.Route{}, sessionErr(CodeInternal, "the frozen target protocol is unavailable")
		}
		d, ok := protocol.Lookup(target)
		if !ok || d.Family != descriptor.Family {
			return nil, configured.Route{}, &gateway.Error{Code: gateway.CodeUnsupportedFeature, Detail: "the frozen plan mixes conversation and decision protocols"}
		}
	}
	var targets, estimatedSmall []configured.Upstream
	imageCapabilities := make(map[configured.Upstream]bool, len(order))
	var preSkips []ImagePreSkip
	var initial configured.Route
	var selected gateway.SelectedRequest
	var thinkingBlocked *upstream.ThinkingUnsupportedError
	outputBlocked, capabilityBlocked := false, false
	imageEligible := false
	cache := gateway.NewRequestEvaluationCache()
	for _, item := range order {
		if item.Route.Capabilities != nil {
			imageCapabilities[item.Upstream] = item.Route.Capabilities.Images
		}
		if hasImages {
			if item.Route.Capabilities == nil || !item.Route.Capabilities.Images {
				preSkips = append(preSkips, ImagePreSkip{Provider: item.Upstream.Provider, Model: item.Upstream.Model, Reason: store.SkipReasonImageUnsupported})
				continue
			}
			if r != nil && r.ImageRefused(item.Route, eligibility) {
				preSkips = append(preSkips, ImagePreSkip{Provider: item.Upstream.Provider, Model: item.Upstream.Model, Reason: store.SkipReasonImageRefused})
				continue
			}
			imageEligible = true
		}
		needsTools, err := gateway.CandidateSourceNeedsToolsComplete(cache, request, item.Route)
		if err != nil {
			return nil, configured.Route{}, err
		}
		if needsTools && !item.Spec.Tools {
			capabilityBlocked = true
			continue
		}
		e, err := gateway.EvaluateCandidateReuse(cache, request, item.Route, budget)
		if err == nil {
			if _, refusal := r.SelectEligibleSend(item.Route, gateway.SelectedRequest{Body: e.Body, Thinking: e.Thinking}, eligibility); refusal != nil {
				err = refusal
			}
		}
		if err != nil {
			if refusal := thinkingRefusal(err); refusal != nil {
				if thinkingBlocked == nil {
					thinkingBlocked = refusal
				}
				continue
			}
			if errors.Is(err, gateway.ErrCandidateImages) {
				preSkips = append(preSkips, ImagePreSkip{Provider: item.Upstream.Provider, Model: item.Upstream.Model, Reason: store.SkipReasonImageUnsupported})
				continue
			}
			return nil, configured.Route{}, err
		}
		if e.NeedsTools && !item.Spec.Tools {
			capabilityBlocked = true
			continue
		}
		switch e.Fit.Mismatch {
		case gateway.MismatchOutputBudget:
			outputBlocked = true
		case gateway.MismatchContextEstimate:
			if len(targets) == 0 {
				if len(estimatedSmall) == 0 {
					initial, selected = item.Route, gateway.SelectedRequest{Body: e.Body, Thinking: e.Thinking}
				}
				estimatedSmall = append(estimatedSmall, item.Upstream)
			}
		default:
			if len(targets) == 0 {
				initial, selected = item.Route, gateway.SelectedRequest{Body: e.Body, Thinking: e.Thinking}
			}
			targets = append(targets, item.Upstream)
		}
	}
	if len(targets) == 0 {
		targets = estimatedSmall
	}
	if len(targets) == 0 {
		if hasImages && !imageEligible {
			refusal := gateway.NoImageCandidateError()
			if len(preSkips) != 0 {
				return nil, order[0].Route, &ImageAdmissionRefusal{skips: preSkips[:min(len(preSkips), store.MaxFailoverSkips)], cause: refusal}
			}
			return nil, configured.Route{}, refusal
		}
		if thinkingBlocked != nil && !outputBlocked && !capabilityBlocked {
			return nil, configured.Route{}, thinkingBlocked
		}
		if capabilityBlocked && !outputBlocked {
			return nil, configured.Route{}, &gateway.Error{Code: gateway.CodeUnsupportedFeature, Detail: "no declared instance supports the complete request"}
		}
		return nil, configured.Route{}, gateway.OutputBudgetExceeded()
	}
	p := &failoverRequest{original: request, instance: true, targets: targets, budget: budget, initialSelected: selected, limit: attemptBudget(attempts), unlimited: attempts == routepolicy.UnlimitedAttempts, initialProvider: initial.ProviderID, started: map[string]bool{}, startedTargets: map[configured.Upstream]bool{}, outcome: new(atomic.Pointer[effectiveOutcome]), eligibility: eligibility, imagePreSkips: preSkips, imageCapabilities: imageCapabilities}
	return p, initial, nil
}
