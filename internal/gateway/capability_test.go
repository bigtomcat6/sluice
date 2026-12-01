package gateway

import (
	"encoding/json"
	"errors"
	"testing"

	"sluice/internal/configured"
	"sluice/internal/protocol"
)

func TestValidateSelectedMediaUsesTargetProtocolNotDeclarations(t *testing.T) {
	request := func(raw string) ValidatedRequest {
		t.Helper()
		req, err := ValidateRequest([]byte(raw))
		if err != nil {
			t.Fatalf("ValidateRequest: %v", err)
		}
		return req
	}
	tools := `,"tools":[{"type":"function","function":{"name":"f","parameters":{"type":"object"}}}],"parallel_tool_calls":false`
	image := func(url string) string {
		return `{"model":"route","messages":[{"role":"user","content":[{"type":"text","text":"x"},` +
			`{"type":"image_url","image_url":{"url":"` + url + `"}}]}]` + tools + `}`
	}
	gemini := configured.Route{API: "gemini", UpstreamModel: "wire", Limit: configured.Limit{Context: 10000, Output: 100}}
	// Capability declarations are intentionally ignored here: this check owns
	// actual protocol representability only.
	gemini.Capabilities = &configured.InstanceSpec{}
	chat := configured.Route{API: "openai-compatible", UpstreamModel: "wire", Limit: configured.Limit{Context: 10000, Output: 100}}
	chat.Capabilities = &configured.InstanceSpec{}

	if err := ValidateSelectedMedia(request(image("https://media.example.test/a.png")), chat); err != nil {
		t.Fatalf("Chat URL image rejected: %v", err)
	}
	if err := ValidateSelectedMedia(request(image("https://media.example.test/a.png")), gemini); err == nil {
		t.Fatal("Gemini accepted a URL image")
	} else {
		var ge *Error
		if !errors.As(err, &ge) || ge.Code != CodeUnsupportedFeature {
			t.Fatalf("Gemini URL image error=%v", err)
		}
	}
	inline := mediaTestDataURL("image/png", mediaTestPayload("png"))
	if err := ValidateSelectedMedia(request(image(inline)), gemini); err != nil {
		t.Fatalf("Gemini inline image rejected: %v", err)
	}
	gemini.Capabilities = nil
	if _, err := ValidateSelectedRequest(request(image(inline)), gemini); err == nil {
		t.Fatal("media-only preflight bypassed full final-candidate tool validation")
	}
	plain, err := ValidateRequest([]byte(`{"model":"route","messages":[{"role":"user","content":"x"}]` + tools + `}`))
	if err != nil {
		t.Fatal(err)
	}
	if err := ValidateSelectedMedia(plain, gemini); err != nil {
		t.Fatalf("text-only tool request was media-gated: %v", err)
	}
}

func TestValidateSelectedMediaUsesCompleteOverlaidMedia(t *testing.T) {
	inline := mediaTestDataURL("image/png", mediaTestPayload("png"))
	request, err := ValidateRequest([]byte(`{"model":"route","messages":[{"role":"user","content":[` +
		`{"type":"image_url","image_url":{"url":"` + inline + `"}}]}],"parallel_tool_calls":false}`))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name     string
		messages string
	}{
		{"URL", `[{"role":"user","content":[{"type":"image_url","image_url":{"url":"https://media.example.test/a.png"}}]}]`},
		{"detail", `[{"role":"user","content":[{"type":"image_url","image_url":{"url":"` + inline + `","detail":"high"}}]}]`},
		{"position", `[{"role":"assistant","content":[{"type":"image_url","image_url":{"url":"` + inline + `"}}]}]`},
		{"provider resource", `[{"role":"user","content":[{"type":"image_url","image_url":{"url":"https://api.openai.com/v1/%66iles/a"}}]}]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for scope := 0; scope < 3; scope++ {
				route := configured.Route{API: "gemini", UpstreamModel: "wire"}
				overlay := map[string]json.RawMessage{"messages": json.RawMessage(tc.messages)}
				switch scope {
				case 0:
					route.ProviderBody = overlay
				case 1:
					route.ModelBody = overlay
				case 2:
					route.EndpointBody = overlay
				}
				if err := ValidateSelectedMedia(request, route); err == nil {
					t.Fatalf("scope %d hid unrepresentable overlaid media", scope)
				}
			}
		})
	}
	var body map[string]json.RawMessage
	if err := json.Unmarshal(request.Body, &body); err != nil {
		t.Fatal(err)
	}
	route := configured.Route{API: "gemini", UpstreamModel: "wire",
		ProviderBody: map[string]json.RawMessage{"messages": json.RawMessage(`[{"role":"assistant","content":[{"type":"image_url","image_url":{"url":"https://media.example.test/a.png"}}]}]`)},
		EndpointBody: map[string]json.RawMessage{"messages": body["messages"]}}
	if err := ValidateSelectedMedia(request, route); err != nil {
		t.Fatalf("replaced media must not override the final effective source: %v", err)
	}
}

func TestCapabilityGateUsesOverlaidSourceAndFinalBody(t *testing.T) {
	request, err := ValidateRequest([]byte(`{"model":"route","messages":[{"role":"user","content":"hello"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	tools := json.RawMessage(`[{"type":"function","function":{"name":"f","parameters":{"type":"object"}}}]`)
	route := configured.Route{API: "openai-compatible", UpstreamModel: "wire", Limit: configured.Limit{Context: 10000, Output: 100}, Capabilities: &configured.InstanceSpec{}, ModelBody: map[string]json.RawMessage{"tools": tools}}
	_, err = ValidateSelectedRequest(request, route)
	var ge *Error
	if !errors.As(err, &ge) || ge.Code != CodeUnsupportedFeature {
		t.Fatalf("overlaid tools bypassed disabled capability: %v", err)
	}
	route.ModelBody = nil
	final := []byte(`{"model":"wire","messages":[{"role":"user","content":"hello"}],"tools":` + string(tools) + `}`)
	if err := CheckRouteBodyCapabilities(route, final); !errors.As(err, &ge) || ge.Code != CodeUnsupportedFeature {
		t.Fatalf("final tools bypassed disabled capability: %v", err)
	}
	image := []byte(`{"model":"wire","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"https://media.example.test/a.png"}}]}]}`)
	if err := CheckRouteBodyCapabilities(route, image); !errors.As(err, &ge) || ge.Code != CodeUnsupportedContent {
		t.Fatalf("final image bypassed disabled capability: %v", err)
	}
	route.Capabilities.Images = true
	if err := CheckRouteBodyCapabilities(route, image); err != nil {
		t.Fatal(err)
	}
	if err := AuditInstanceBody(protocol.OpenAIChat, image); err != nil {
		t.Fatalf("strict image audit rejected a user image: %v", err)
	}
	audio := []byte(`{"model":"wire","messages":[{"role":"user","content":[{"type":"input_audio","input_audio":{"data":"AA==","format":"wav"}}]}]}`)
	if err := AuditInstanceBody(protocol.OpenAIChat, audio); !errors.As(err, &ge) || ge.Code != CodeUnsupportedContent {
		t.Fatalf("strict image audit admitted audio: %v", err)
	}
}
