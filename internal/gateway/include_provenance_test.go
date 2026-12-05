package gateway

import (
	"encoding/json"
	"slices"
	"testing"

	"sluice/internal/configured"
	"sluice/internal/protocol"
)

// A valid include from the client or an overlay is kept on the native target
// but reported as a lost hint on a conversion target that cannot send it.
func TestClientIncludeIsAdmitted(t *testing.T) {
	route := configured.Route{
		ModelID: "build", EndpointID: "build", ProviderID: "target",
		API: "openai-responses", BaseURL: "https://api.openai.com/v1", UpstreamModel: "gpt-5.2",
		Limit: configured.Limit{Context: 1_000_000, Output: 384_000},
	}
	const plain = `{"model":"build","stream":false,"max_output_tokens":128,"input":"hi"}`
	const included = `{"model":"build","stream":false,"max_output_tokens":128,"input":"hi","include":["reasoning.encrypted_content"]}`

	admitted := func(t *testing.T, name string, request ValidatedRequest, candidate configured.Route) {
		t.Helper()
		t.Run(name, func(t *testing.T) {
			if _, _, err := CandidateSourceCapabilities(request, candidate); err != nil {
				t.Fatalf("client include was refused by source capabilities: %v", err)
			}
			if _, err := PreflightLegacySource(request, candidate); err != nil {
				t.Fatalf("client include was refused by legacy preflight: %v", err)
			}
			selected, err := ValidateSelectedRequestResult(request, candidate)
			if err != nil || selected.Body == nil {
				t.Fatalf("client include produced no selected body: %v", err)
			}
			if top := selectedBodyTop(t, selected.Body); candidate.API == "openai-responses" {
				if string(top["include"]) != carryInclude || len(selected.Lossy) != 0 {
					t.Fatalf("native include changed: %s losses=%v", selected.Body, selected.Lossy)
				}
			} else if _, present := top["include"]; present || !slices.Equal(selected.Lossy, []string{protocol.LossHintField}) {
				t.Fatalf("conversion did not drop include as a hint: %s losses=%v", selected.Body, selected.Lossy)
			}
		})
	}

	for _, api := range []string{"openai-responses", "openai-compatible"} {
		route.API = api
		admitted(t, api+"/client", nativeRequest(t, configured.RequestContext{Protocol: protocol.OpenAIResponses}, included), route)
		overlay := route
		overlay.ModelBody = map[string]json.RawMessage{"include": json.RawMessage(carryInclude)}
		admitted(t, api+"/overlay", nativeRequest(t, configured.RequestContext{Protocol: protocol.OpenAIResponses}, plain), overlay)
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
