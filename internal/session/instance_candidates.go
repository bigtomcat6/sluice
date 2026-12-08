package session

import (
	"encoding/json"
	"errors"
	"slices"
	"sync/atomic"

	"sluice/internal/configured"
	"sluice/internal/gateway"
	"sluice/internal/protocol"
	"sluice/internal/routepolicy"
	"sluice/internal/store"
	"sluice/internal/upstream"
)

// ImagePreSkip is one zero-send instance-target skip caused by image
// capability. It is buffered in the frozen request until the request has a
// durable row, then written as an instance-target skip with its model.
type ImagePreSkip = store.FailoverSkip

// ImageAdmissionRefusal carries the durable terminal ID only after the
// request and its target skips have been committed together.
type ImageAdmissionRefusal struct {
	RequestID string
	skips     []store.FailoverSkip
	cause     *gateway.Error
}

func (e *ImageAdmissionRefusal) Error() string { return e.cause.Error() }
func (e *ImageAdmissionRefusal) Unwrap() error { return e.cause }

// freezeInstanceTarget freezes one explicitly named instance and nothing else.
// It applies the same source tools audit, conversion, output budget and fit
// check as an ordinary instance candidate, but it never falls back to another
// reachable instance that could carry the request.
func freezeInstanceTarget(request gateway.ValidatedRequest, id string, target configured.Upstream, graph *configured.Graph, budget gateway.RequestBudget, attempts int, r *Router) (*failoverRequest, configured.Route, error) {
	// One request-local fence covers this fixed target exactly like the multi-
	// candidate path: a refusal this send observes is recorded against the
	// generation admission saw, never a later changed or re-created one.
	var eligibility *EligibilityFence
	if r != nil {
		eligibility = r.NewEligibilityFence(request.Protocol)
	}
	request.Body = append(json.RawMessage(nil), request.Body...)
	route, err := graph.RouteInstance(id, target.Provider, target.Model)
	if err != nil || route.ProviderID != target.Provider || route.ModelID != target.Model {
		return nil, configured.Route{}, sessionErr("target_unsupported", "the frozen instance is not part of the endpoint route")
	}
	spec, ok := graph.InstanceSpecFor(id, target.Provider, target.Model)
	if !ok {
		return nil, configured.Route{}, sessionErr("target_unsupported", "the frozen instance is not part of the endpoint route")
	}
	hasImages, err := gateway.RequestHasImages(request)
	if err != nil {
		return nil, configured.Route{}, err
	}
	if hasImages {
		if route.Capabilities == nil || !route.Capabilities.Images {
			return nil, configured.Route{}, gateway.FrozenImageUnsupportedError()
		}
	}
	source := request.Protocol
	if source == "" {
		source = protocol.OpenAIChat
	}
	descriptor, ok := protocol.Lookup(source)
	if !ok {
		return nil, configured.Route{}, &gateway.Error{Code: gateway.CodeInvalidRequest, Detail: "the request protocol is not supported"}
	}
	targetProtocol, ok := configured.ProtocolForAPI(route.API)
	if !ok {
		return nil, configured.Route{}, sessionErr(CodeInternal, "the frozen target protocol is unavailable")
	}
	targetDescriptor, ok := protocol.Lookup(targetProtocol)
	if !ok || targetDescriptor.Family != descriptor.Family {
		return nil, configured.Route{}, &gateway.Error{Code: gateway.CodeUnsupportedFeature, Detail: "the frozen target uses an incompatible protocol family"}
	}
	wires := make(map[configured.Upstream]protocol.ID, 1)
	route, err = selectWireInto(wires, request, route)
	if err != nil {
		return nil, configured.Route{}, err
	}
	if hasImages {
		// Image refusal evidence is scoped to the wire that observed it.
		// Admission holds the decision read lock, so this live read is the
		// admission-time generation; a stale entry from a changed or removed
		// target never refuses this explicit instance.
		if r != nil && r.ImageRefused(route, eligibility) {
			return nil, configured.Route{}, gateway.FrozenImageRefusedError()
		}
	}
	needsTools, err := gateway.CandidateSourceNeedsTools(request, route)
	if err != nil {
		return nil, configured.Route{}, err
	}
	if needsTools && !spec.Tools {
		return nil, configured.Route{}, &gateway.Error{Code: gateway.CodeUnsupportedFeature, Detail: "the frozen instance does not support tools"}
	}
	evaluation, err := gateway.EvaluateCandidate(request, route, budget)
	if err != nil {
		return nil, configured.Route{}, err
	}
	if evaluation.NeedsTools && !spec.Tools {
		return nil, configured.Route{}, &gateway.Error{Code: gateway.CodeUnsupportedFeature, Detail: "the frozen instance does not support tools"}
	}
	if evaluation.Fit.HardMismatch() != "" {
		return nil, configured.Route{}, gateway.OutputBudgetExceeded()
	}
	p := &failoverRequest{
		original: request, instance: true, targets: []configured.Upstream{target}, budget: budget,
		initialSelected: gateway.SelectedRequest{Body: evaluation.Body, Thinking: evaluation.Thinking, Lossy: evaluation.Lossy, ToolNames: evaluation.ToolNames}, limit: attemptBudget(attempts), unlimited: attempts == routepolicy.UnlimitedAttempts,
		initialProvider: target.Provider, started: map[string]bool{},
		startedTargets: map[configured.Upstream]bool{}, outcome: new(atomic.Pointer[effectiveOutcome]), eligibility: eligibility,
		imageCapabilities: map[configured.Upstream]bool{target: route.Capabilities != nil && route.Capabilities.Images},
		wires:             wires,
	}
	return p, route, nil
}

func freezeInstanceAttempts(request gateway.ValidatedRequest, id string, plan routepolicy.Plan, graph *configured.Graph, budget gateway.RequestBudget, attempts int, r *Router) (*failoverRequest, configured.Route, error) {
	// One request-local fence covers every instance candidate evaluated here,
	// and the frozen request carries it so later sends reuse the same snapshots.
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
	// Compare the entire expanded family before tools/capacity filtering.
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
	wires := make(map[configured.Upstream]protocol.ID, len(order))
	imageCapabilities := make(map[configured.Upstream]bool, len(order))
	var preSkips []ImagePreSkip
	var initial configured.Route
	var selected gateway.SelectedRequest
	var thinkingBlocked *upstream.ThinkingUnsupportedError
	var representationBlocked error
	outputBlocked, capabilityBlocked := false, false
	imageEligible := false
	fastAdmission := false
	// One request-scoped cache keeps source-only work and repeated transformation
	// inputs from being recomputed per candidate. It retains at most one body and
	// lives only for this admission call; it is never shared or retained. The
	// fast admission path derives each candidate's facts from one request-level
	// analysis; the full path remains the fallback for any unproven shape.
	cache := gateway.NewRequestEvaluationCache()
	unboundHistory := request.Protocol == protocol.OpenAIResponses && request.History == nil
	// Keep only the current winner's rewritten body; later attempts rebuild.
	for _, item := range order {
		if item.Route.Capabilities != nil {
			imageCapabilities[item.Upstream] = item.Route.Capabilities.Images
		}
		if hasImages {
			if item.Route.Capabilities == nil || !item.Route.Capabilities.Images {
				preSkips = append(preSkips, ImagePreSkip{Provider: item.Upstream.Provider, Model: item.Upstream.Model, Reason: store.SkipReasonImageUnsupported})
				continue
			}
		}
		// Choose this target's effective wire once, before any evaluation,
		// credential or capacity work; every later phase reuses the entry.
		// The official ChatTools rule reads the overlaid candidate request.
		wireRoute, err := selectWireInto(wires, request, item.Route)
		if err != nil {
			return nil, configured.Route{}, err
		}
		if hasImages {
			if r != nil && r.ImageRefused(wireRoute, eligibility) {
				preSkips = append(preSkips, ImagePreSkip{Provider: item.Upstream.Provider, Model: item.Upstream.Model, Reason: store.SkipReasonImageRefused})
				continue
			}
			imageEligible = true
		}
		needsTools, err := gateway.CandidateSourceNeedsToolsReuse(cache, request, wireRoute)
		if err != nil {
			if gateway.IsCandidateIncompatible(err) {
				// This target cannot represent the source request; skip only it so
				// an incompatible fallback cannot abort an eligible primary.
				if representationBlocked == nil {
					representationBlocked = err
				}
				continue
			}
			return nil, configured.Route{}, err
		}
		if needsTools && !item.Spec.Tools {
			capabilityBlocked = true
			continue
		}
		// Until a start fits, judge each prospective start with its ciphertext.
		// Once one fits, later candidates strip the history before their fit check.
		if unboundHistory && len(targets) == 0 {
			request.History = gateway.NewResponsesHistory(wireRoute, nil, false)
		}
		e, deferred, fast, err := gateway.EvaluateCandidateAdmission(cache, request, wireRoute, budget)
		if err == nil && deferred && r.needsSendEligibilityBody(wireRoute, eligibility) {
			e, err = materializeInstanceCandidateBody(cache, request, wireRoute, budget, e)
		}
		if err == nil {
			if _, refusal := r.SelectEligibleSend(wireRoute, gateway.SelectedRequest{Body: e.Body, Thinking: e.Thinking, Lossy: e.Lossy}, eligibility); refusal != nil {
				err = refusal
			}
		}
		if err != nil {
			// A thinking refusal skips only this instance; every other local
			// error keeps aborting the frozen plan as before.
			if refusal := thinkingRefusal(err); refusal != nil {
				if thinkingBlocked == nil {
					thinkingBlocked = refusal
				}
				continue
			}
			if gateway.IsCandidateIncompatible(err) {
				if representationBlocked == nil {
					representationBlocked = err
				}
				continue
			}
			if errors.Is(err, gateway.ErrCandidateImages) {
				// The final/overlaid body carried an image even though the
				// resolved declaration did not. Use the already-audited media
				// skip rather than turning this into a request-wide failure.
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
			// The frozen output cannot be reduced to fit this target.
			outputBlocked = true
		case gateway.MismatchContextEstimate:
			// A decoded-content estimate is advisory. Remember it, but keep
			// the candidate for the last resort below.
			if len(targets) == 0 {
				if len(estimatedSmall) == 0 {
					if e.Body == nil {
						if e, err = materializeInstanceCandidateBody(cache, request, wireRoute, budget, e); err != nil {
							return nil, configured.Route{}, err
						}
					}
					initial, selected = wireRoute, gateway.SelectedRequest{Body: e.Body, Thinking: e.Thinking, Lossy: e.Lossy, ToolNames: e.ToolNames}
					fastAdmission = fast
				}
				estimatedSmall = append(estimatedSmall, item.Upstream)
			}
		default:
			if len(targets) == 0 {
				if e.Body == nil {
					if e, err = materializeInstanceCandidateBody(cache, request, wireRoute, budget, e); err != nil {
						return nil, configured.Route{}, err
					}
				}
				initial, selected = wireRoute, gateway.SelectedRequest{Body: e.Body, Thinking: e.Thinking, Lossy: e.Lossy, ToolNames: e.ToolNames}
				fastAdmission = fast
			}
			targets = append(targets, item.Upstream)
		}
	}
	// Pass over a clearly small model only when another eligible candidate
	// may still carry the request. A lone candidate, or one whose every
	// alternative is also estimated too small, is sent as-is: the upstream's
	// real refusal is the only evidence that may reject it.
	if len(targets) == 0 {
		targets = estimatedSmall
	}
	if len(targets) == 0 {
		if hasImages && !imageEligible {
			refusal := gateway.NoImageCandidateError()
			if len(preSkips) != 0 {
				// The request row requires a target identity. Use the first
				// skipped one as metadata, never as an effective provider.
				return nil, order[0].Route, &ImageAdmissionRefusal{skips: preSkips[:min(len(preSkips), store.MaxFailoverSkips)], cause: refusal}
			}
			return nil, configured.Route{}, refusal
		}
		// A thinking refusal names the no-target outcome only when every
		// candidate refused that way. A candidate removed for an existing local
		// reason keeps that reason's established terminal.
		if thinkingBlocked != nil && !outputBlocked && !capabilityBlocked {
			return nil, configured.Route{}, thinkingBlocked
		}
		if representationBlocked != nil && !outputBlocked && !capabilityBlocked {
			return nil, configured.Route{}, representationBlocked
		}
		if capabilityBlocked && !outputBlocked {
			return nil, configured.Route{}, &gateway.Error{Code: gateway.CodeUnsupportedFeature, Detail: "no declared instance supports the complete request"}
		}
		return nil, configured.Route{}, gateway.OutputBudgetExceeded()
	}
	if unboundHistory {
		// With only advisory context mismatches, the first viable route is still
		// the start. Freeze its identity for the later candidates' send-time fit.
		request.History = gateway.NewResponsesHistory(initial, nil, false)
	}
	p := &failoverRequest{original: request, instance: true, targets: targets, budget: budget, initialSelected: selected, fastAdmission: fastAdmission, limit: attemptBudget(attempts), unlimited: attempts == routepolicy.UnlimitedAttempts, initialProvider: initial.ProviderID, started: map[string]bool{}, startedTargets: map[configured.Upstream]bool{}, outcome: new(atomic.Pointer[effectiveOutcome]), eligibility: eligibility, imagePreSkips: preSkips, imageCapabilities: imageCapabilities, instanceAllocation: instanceAllocationGroups(graph, order, targets), wires: wires}
	return p, initial, nil
}

// materializeInstanceCandidateBody builds the one admitted body for a candidate
// whose fast evaluation deferred it. Only the initial winner and a candidate
// with learned target evidence need it during admission; every later send keeps
// its existing rebuild path.
func materializeInstanceCandidateBody(cache *gateway.RequestEvaluationCache, request gateway.ValidatedRequest, route configured.Route, budget gateway.RequestBudget, evaluation gateway.CandidateEvaluation) (gateway.CandidateEvaluation, error) {
	body, thinking, err := gateway.MaterializeCandidateAdmissionBody(cache, request, route, budget)
	if err != nil {
		return gateway.CandidateEvaluation{}, err
	}
	evaluation.Body = body
	evaluation.Thinking = thinking
	return evaluation, nil
}

// needsSendEligibilityBody reports whether this exact frozen target has learned
// evidence that must inspect the selected body during admission. Without such
// evidence PrepareSelectedSend is a no-op, so a deferred body can stay deferred.
func (r *Router) needsSendEligibilityBody(route configured.Route, fences ...*EligibilityFence) bool {
	if r == nil || r.runtime == nil {
		return false
	}
	snapshot := r.eligibilitySnapshot(route, fences...)
	return snapshot != nil && !snapshot.evidence.empty()
}

// AdmissionFastPath reports whether the selected initial candidate used the
// request-level admission analysis. It is diagnostic only.
func (sel *RequestSelection) AdmissionFastPath() bool {
	return sel != nil && sel.failover != nil && sel.failover.fastAdmission
}

func (sel *RequestSelection) instanceRequest() bool {
	return sel != nil && sel.failover != nil && sel.failover.instance
}
func (sel *RequestSelection) RequestBudget() (gateway.RequestBudget, bool) {
	if !sel.instanceRequest() {
		return gateway.RequestBudget{}, false
	}
	return sel.failover.budget, true
}

func (r *Router) instanceEndpoint(id string) bool {
	v := r.runtime.Load()
	if v == nil {
		return false
	}
	ep, ok := v.Graph().Endpoint(id)
	return ok && ep.SpecMode.Instance()
}

func (sel *RequestSelection) TargetForProvider(provider string) configured.Upstream {
	return configured.Upstream{Provider: provider, Model: sel.Route.ModelID}
}
func (sel *RequestSelection) FailoverTargets() []configured.Upstream {
	if !sel.FailoverEnabled() {
		return nil
	}
	if sel.instanceRequest() {
		return slices.Clone(sel.failover.targets)
	}
	out := make([]configured.Upstream, 0, len(sel.failover.candidates))
	for _, p := range sel.failover.candidates {
		out = append(out, sel.TargetForProvider(p))
	}
	return out
}
func (sel *RequestSelection) TargetStarted(target configured.Upstream) bool {
	if !sel.instanceRequest() {
		return sel.AttemptStarted(target.Provider)
	}
	sel.failover.mu.Lock()
	defer sel.failover.mu.Unlock()
	return sel.failover.startedTargets[target]
}

// ImagePreSkips returns the admission-time image capability skips that must
// appear as zero-send diagnostics once the request row exists.
func (sel *RequestSelection) ImagePreSkips() []ImagePreSkip {
	if sel == nil || sel.failover == nil || len(sel.failover.imagePreSkips) == 0 {
		return nil
	}
	return slices.Clone(sel.failover.imagePreSkips)
}
