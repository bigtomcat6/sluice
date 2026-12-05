package gateway

import (
	"encoding/json"
	"testing"

	"sluice/internal/configured"
	"sluice/internal/protocol"
)

// The router's private singleton include is byte-identical to a client token,
// so only the body's provenance may decide it: a body this router assembled is
// relieved of that member for decoding a converted output. The same member
// remains unrepresentable when it comes from the client or an overlay on a
// Responses request selected for a different protocol.
func TestCrossProtocolIncludeRefusalFollowsBodyProvenance(t *testing.T) {
	route := configured.Route{
		ModelID: "build", EndpointID: "build", ProviderID: "target",
		API: "openai-compatible", BaseURL: "https://api.openai.com/v1", UpstreamModel: "gpt-5.2",
		Limit: configured.Limit{Context: 1_000_000, Output: 384_000},
	}
	const plain = `{"model":"build","stream":false,"max_output_tokens":128,"input":"hi"}`
	const included = `{"model":"build","stream":false,"max_output_tokens":128,"input":"hi","include":["reasoning.encrypted_content"]}`

	refused := func(t *testing.T, name string, request ValidatedRequest, candidate configured.Route) {
		t.Helper()
		t.Run(name, func(t *testing.T) {
			if tools, _, err := CandidateSourceCapabilities(request, candidate); err == nil {
				t.Fatalf("client include was admitted by source capabilities: tools=%v", tools)
			}
			if tools, err := PreflightLegacySource(request, candidate); err == nil {
				t.Fatalf("client include was admitted by legacy preflight: tools=%v", tools)
			}
			if selected, err := ValidateSelectedRequestResult(request, candidate); err == nil || selected.Body != nil {
				t.Fatalf("client include produced a selected body: %s", selected.Body)
			}
		})
	}

	refused(t, "client", nativeRequest(t, configured.RequestContext{Protocol: protocol.OpenAIResponses}, included), route)

	overlay := route
	overlay.ModelBody = map[string]json.RawMessage{"include": json.RawMessage(carryInclude)}
	refused(t, "overlay", nativeRequest(t, configured.RequestContext{Protocol: protocol.OpenAIResponses}, plain), overlay)

	// The ordinary stateless request without the token keeps its admitted paths.
	plainRequest := nativeRequest(t, configured.RequestContext{Protocol: protocol.OpenAIResponses}, plain)
	if _, _, err := CandidateSourceCapabilities(plainRequest, route); err != nil {
		t.Fatalf("plain request refused: %v", err)
	}
	if _, err := PreflightLegacySource(plainRequest, route); err != nil {
		t.Fatalf("plain request refused by preflight: %v", err)
	}
}

// TestRouterOwnedIncludeSurvivesCarryPreflight pins the Chat carry path: the
// include this router writes after conversion stays acceptable to the outgoing
// capability and candidate gates even when the instance declares no tools.
func TestRouterOwnedIncludeSurvivesCarryPreflight(t *testing.T) {
	route := configured.Route{
		ModelID: "build", EndpointID: "build", ProviderID: "target",
		API: "openai-responses", BaseURL: "https://api.openai.com/v1", UpstreamModel: "gpt-5.2",
		Limit: configured.Limit{Context: 1_000_000, Output: 384_000},
	}
	request, err := ValidateRequest([]byte(`{"model":"build","reasoning_effort":"high","messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if err := AdmitReasoningCarry(&request, testCarryStore(t), route.EndpointID, func(string) (string, error) { return "chain:build", nil }); err != nil {
		t.Fatal(err)
	}
	selected, err := ValidateSelectedRequestResult(request, route)
	if err != nil {
		t.Fatal(err)
	}
	if top := selectedBodyTop(t, selected.Body); string(top["include"]) != carryInclude {
		t.Fatalf("router-owned include was lost: %s", selected.Body)
	}

	noTools := route
	noTools.Capabilities = &configured.InstanceSpec{}
	if err := CheckRouteBodyCapabilitiesWithin(noTools, selected.Body, request.bodyLimits().HardCapLimit()); err != nil {
		t.Fatalf("outgoing capability gate refused the router-owned include: %v", err)
	}
	evaluation, err := EvaluateCandidate(request, noTools, RequestBudget{Output: route.Limit.Output})
	if err != nil || evaluation.NeedsTools {
		t.Fatalf("candidate evaluation: needsTools=%v err=%v", evaluation.NeedsTools, err)
	}
}
