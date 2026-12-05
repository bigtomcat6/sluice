package session

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"sluice/internal/configured"
	"sluice/internal/gateway"
	"sluice/internal/protocol"
	"sluice/internal/routepolicy"
	"sluice/internal/store"
)

// multiWireAdmissionInput is the allocation fixture with Responses additionally
// declared by every provider, so a Responses client can stay on its own wire
// through admission, a capacity wait and the one 429 retry.
func multiWireAdmissionInput(t *testing.T, responsesOnly bool) configured.GraphInput {
	t.Helper()
	in := admissionGraphInput(map[string]int{})
	for i := range in.Providers {
		in.Providers[i].AdditionalProtocols = []protocol.ID{protocol.OpenAIResponses}
		if responsesOnly {
			for model, spec := range in.Providers[i].Models {
				spec.ResponsesOnly = true
				in.Providers[i].Models[model] = spec
			}
		}
	}
	return in
}

func prepareResponsesAllocation(t *testing.T, h *admissionHarness, hash string) *AllocationAdmission {
	t.Helper()
	request := protocolNativeRequest(t, configured.RequestContext{Protocol: protocol.OpenAIResponses}, `{"model":"m1","input":"hello"}`)
	a, err := h.r.PrepareAllocation(context.Background(), "seq", hash, request, h.now)
	if err != nil {
		t.Fatalf("prepare responses allocation: %v", err)
	}
	return a
}

func TestAllocationRetryKeepsFrozenResponsesWire(t *testing.T) {
	for _, responsesOnly := range []bool{false, true} {
		name := "inbound"
		if responsesOnly {
			name = "responses_only"
		}
		t.Run(name, func(t *testing.T) {
			h := allocationHarnessFromInput(t, multiWireAdmissionInput(t, responsesOnly))
			sel, _ := commitPrepared(t, h, prepareResponsesAllocation(t, h, strings.Repeat("a", 64)))
			if sel.Route.API != "openai-responses" {
				t.Fatalf("admission wire = %q, want responses", sel.Route.API)
			}
			first := t19Begin(t, h, sel, sel.Route.ProviderID)
			if first.Route.API != "openai-responses" {
				t.Fatalf("first send wire = %q, want responses", first.Route.API)
			}
			out := t19Finish429(t, h, sel, first.Number)
			permit, err := h.r.PrepareAllocationRetry(sel, t19Evidence(t, h, sel, out, sel.Route.ProviderID))
			if err != nil {
				t.Fatalf("prepare retry: %v", err)
			}
			retry, _, err := h.r.BeginAllocationRetry(context.Background(), sel, permit)
			if err != nil {
				t.Fatalf("begin retry: %v", err)
			}
			defer retry.End()
			if retry.Route.API != "openai-responses" {
				t.Fatalf("retry send wire = %q, want responses", retry.Route.API)
			}
		})
	}
}

// A queued allocation admission selected Responses before a publication dropped
// only the preferred Chat wire. The effective Responses declaration survives,
// so the frozen target is still current; removing it later is not.
func TestAllocationCommitKeepsEffectiveWireAcrossPublication(t *testing.T) {
	h := allocationHarnessFromInput(t, multiWireAdmissionInput(t, false))
	a := prepareResponsesAllocation(t, h, strings.Repeat("b", 64))

	responsesPrimary := multiWireAdmissionInput(t, false)
	for i := range responsesPrimary.Providers {
		responsesPrimary.Providers[i].API = "openai-responses"
		responsesPrimary.Providers[i].AdditionalProtocols = nil
	}
	h.r.runtime.publishCandidate(capacityView(t, responsesPrimary, strings.Repeat("d", 64)))

	sel, _ := commitPrepared(t, h, a)
	if sel.Route.API != "openai-responses" {
		t.Fatalf("selected wire = %q, want responses", sel.Route.API)
	}
	lease, _, err := h.r.BeginAttempt(context.Background(), sel, sel.Route.ProviderID)
	if err != nil {
		t.Fatalf("queued responses target was rejected after the Chat wire was removed: %v", err)
	}
	if lease.Route.API != "openai-responses" {
		t.Fatalf("send wire = %q, want responses", lease.Route.API)
	}
	lease.End()

	chatOnly := multiWireAdmissionInput(t, false)
	for i := range chatOnly.Providers {
		chatOnly.Providers[i].AdditionalProtocols = nil
	}
	h.r.runtime.publishCandidate(capacityView(t, chatOnly, strings.Repeat("e", 64)))
	if _, _, err := h.r.BeginAttempt(context.Background(), sel, sel.Route.ProviderID); err == nil {
		t.Fatal("a removed effective Responses wire was accepted")
	}
}

func strictResponsesSelection(t *testing.T, r *Router, request gateway.ValidatedRequest) (*RequestSelection, configured.Route) {
	t.Helper()
	route, err := r.runtime.Load().Graph().RouteTarget("deepseek", "a", "deepseek")
	if err != nil {
		t.Fatal(err)
	}
	route, err = SelectRouteWire(route, request)
	if err != nil {
		t.Fatal(err)
	}
	selected, err := gateway.ValidateSelectedRequestResult(request, route)
	if err != nil {
		t.Fatal(err)
	}
	sel, release, err := r.StrictSelection(strings.Repeat("f", 64), route, request, selected, r.NewEligibilityFence(request.Protocol))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(release)
	return sel, route
}

// The strict turn freezes the selected wire, not only the preferred spelling,
// so a publication that keeps Responses but drops Chat does not revoke a queued
// turn. A removed effective wire or credential drift still fails the fence.
func TestStrictSelectionKeepsEffectiveWireAcrossPublication(t *testing.T) {
	in := hotInput()
	in.Endpoints[0].Model, in.Endpoints[0].Models = "deepseek", []string{"deepseek"}
	in.Providers[0].AdditionalProtocols = []protocol.ID{protocol.OpenAIResponses}
	view := capacityView(t, in, strings.Repeat("a", 64))
	st, _ := hotStore(t)
	r := hotNew(t, NewRuntime(view), st)
	request := responsesRequest(t, `{"model":"deepseek","input":"hello"}`)
	sel, route := strictResponsesSelection(t, r, request)
	if route.API != "openai-responses" {
		t.Fatalf("selected wire = %q, want responses", route.API)
	}
	if wire, ok := sel.failover.frozenWire(wireKey("a", "deepseek")); !ok || wire != protocol.OpenAIResponses {
		t.Fatalf("strict selection did not record its wire: %q %v", wire, ok)
	}
	if current, _ := r.AuthorizeCapacitySnapshot(sel, route, "synthetic-key", nil, false); !current {
		t.Fatal("unchanged strict target was not current")
	}

	responsesPrimary := hotInput()
	responsesPrimary.Endpoints[0].Model, responsesPrimary.Endpoints[0].Models = "deepseek", []string{"deepseek"}
	responsesPrimary.Providers[0].API = "openai-responses"
	responsesPrimary.Providers[0].AdditionalProtocols = nil
	r.runtime.publishCandidate(capacityView(t, responsesPrimary, strings.Repeat("b", 64)))
	if current, _ := r.AuthorizeCapacitySnapshot(sel, route, "synthetic-key", nil, false); !current {
		t.Fatal("a retained effective Responses wire was rejected")
	}

	chatOnly := hotInput()
	chatOnly.Endpoints[0].Model, chatOnly.Endpoints[0].Models = "deepseek", []string{"deepseek"}
	chatOnly.Providers[0].AdditionalProtocols = nil
	r.runtime.publishCandidate(capacityView(t, chatOnly, strings.Repeat("c", 64)))
	if current, _ := r.AuthorizeCapacitySnapshot(sel, route, "synthetic-key", nil, false); current {
		t.Fatal("a removed effective Responses wire was accepted")
	}

	responsesPrimary.Providers[0].Credential.Env = "HOT_A_ROTATED"
	r.runtime.publishCandidate(capacityView(t, responsesPrimary, strings.Repeat("d", 64)))
	if current, _ := r.AuthorizeCapacitySnapshot(sel, route, "synthetic-key", nil, false); current {
		t.Fatal("credential drift was accepted")
	}
}

// The official ChatTools decision reads the candidate request after its
// overlays. A configuration-only tools member on gpt-6.2-sol must select
// Responses even though the client body has no tools.
func TestSelectRouteWireUsesOverlaidCandidateTools(t *testing.T) {
	route := configured.Route{
		ModelID: "m1", EndpointID: "deepseek", ProviderID: "official",
		UpstreamModel: "gpt-6.2-sol", API: "openai-compatible",
		PreferredProtocol:   protocol.OpenAIChat,
		AdditionalProtocols: []protocol.ID{protocol.OpenAIResponses},
		BaseURL:             "https://api.openai.com/v1",
		Limit:               configured.Limit{Context: 128000, Output: 4096},
		ModelBody:           map[string]json.RawMessage{"tools": json.RawMessage(`[{"type":"function","function":{"name":"lookup"}}]`)},
	}
	request := protocolNativeRequest(t, configured.RequestContext{Protocol: protocol.OpenAIChat}, `{"model":"m1","messages":[{"role":"user","content":"hello"}]}`)
	if needs, err := gateway.CandidateSourceNeedsTools(request, route); err != nil || !needs {
		t.Fatalf("overlaid source tools = %v, %v", needs, err)
	}
	wired, err := SelectRouteWire(route, request)
	if err != nil {
		t.Fatal(err)
	}
	if wired.API != "openai-responses" {
		t.Fatalf("wire = %q, want responses for overlaid tools", wired.API)
	}

	plain := route
	plain.ModelBody = nil
	wired, err = SelectRouteWire(plain, request)
	if err != nil {
		t.Fatal(err)
	}
	if wired.API != "openai-compatible" {
		t.Fatalf("wire = %q, want preferred Chat without tools", wired.API)
	}
}

// Runtime image refusal evidence belongs to the wire that observed it. A
// Responses-only target's refusal must filter later Requests even though the
// provider's preferred spelling is still Chat.
func TestInstanceImageRefusalFollowsEffectiveWire(t *testing.T) {
	in := imageCapabilityInput([]routepolicy.Card{
		{Provider: "a", Model: "m1"},
		{Provider: "b", Model: "m1"},
	}, map[configured.Upstream]bool{
		{Provider: "a", Model: "m1"}: true,
		{Provider: "b", Model: "m1"}: true,
	})
	for i := range in.Providers {
		in.Providers[i].AdditionalProtocols = []protocol.ID{protocol.OpenAIResponses}
	}
	for model, spec := range in.Providers[0].Models {
		spec.ResponsesOnly = true
		in.Providers[0].Models[model] = spec
	}
	r := imageRouterFor(t, in)
	preferred := imageInstanceRoute(t, in, "a", "m1")
	responses, err := SelectRouteWire(preferred, responsesRequest(t, `{"model":"m1","input":"hello"}`))
	if err != nil {
		t.Fatal(err)
	}
	if responses.API != "openai-responses" {
		t.Fatalf("recorded wire = %q, want responses", responses.API)
	}
	if !r.RecordImageRefusal(instanceTarget("a", "m1"), responses, responses.UpstreamModel, r.NewEligibilityFence("").For(responses)) {
		t.Fatal("responses wire refusal was not recorded")
	}
	sel, _, err := r.Begin(context.Background(), "route", strings.Repeat("e", 64), imageRequest(t), hotTime)
	if err != nil {
		t.Fatal(err)
	}
	defer r.End(sel, hotTime, nil, false)
	skips := sel.ImagePreSkips()
	if len(skips) != 1 || skips[0].Provider != "a" || skips[0].Reason != store.SkipReasonImageRefused {
		t.Fatalf("effective-wire image refusal was not applied: %+v", skips)
	}
	if sel.Route.ProviderID != "b" {
		t.Fatalf("start = %s, want b", sel.Route.ProviderID)
	}
}
