package gateway

import (
	"bytes"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"testing"

	"sluice/internal/configured"
	"sluice/internal/protocol"
	"sluice/internal/requestbudget"
)

func selectedChatRequest(t *testing.T, body string) ValidatedRequest {
	t.Helper()
	req, err := ValidateRequest([]byte(body))
	if err != nil {
		t.Fatalf("ValidateRequest: %v", err)
	}
	return req
}

// selectedChatRequestWithin uses an explicit small bound so a boundary test
// never allocates a production-sized body.
func selectedChatRequestWithin(t *testing.T, body string, limits requestbudget.Limits) ValidatedRequest {
	t.Helper()
	req, err := ValidateRequestWithin([]byte(body), limits)
	if err != nil {
		t.Fatalf("ValidateRequestWithin: %v", err)
	}
	return req
}

func wantSelectedCode(t *testing.T, err error, code string) {
	t.Helper()
	var e *Error
	if !errors.As(err, &e) || e.Code != code {
		t.Fatalf("got %v want code=%s", err, code)
	}
}

func TestSelectedNativeChatRawCompatibility(t *testing.T) {
	history := `[{"role":"assistant","content":null,"tool_calls":[` +
		`{"id":"one","type":"function","function":{"name":"f","arguments":""}},` +
		`{"id":"two","type":"function","function":{"name":"g","arguments":"not json {"}},` +
		`{"id":"three","type":"function","function":{"name":"h","arguments":"{"}}]},` +
		`{"role":"tool","tool_call_id":"one","content":"1"},` +
		`{"role":"tool","tool_call_id":"two","content":"2"},` +
		`{"role":"tool","tool_call_id":"three","content":"3"}]`
	raw := `{"model":"router","temperature":{"any":[1]},"reasoning_effort":null,` +
		`"metadata":{"big":9007199254740993,"precise":1.2300e+45},"messages":` + history + `}`
	req := selectedChatRequest(t, raw)
	body, err := ValidateSelectedRequest(req, configured.Route{API: "openai-compatible", UpstreamModel: "wire", Limit: configured.Limit{Output: 393216}})
	if err != nil {
		t.Fatal(err)
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(body, &top); err != nil {
		t.Fatal(err)
	}
	if string(top["model"]) != `"wire"` || string(top["temperature"]) != `{"any":[1]}` ||
		string(top["reasoning_effort"]) != "null" ||
		string(top["metadata"]) != `{"big":9007199254740993,"precise":1.2300e+45}` {
		t.Fatalf("Chat raw values changed: %s", body)
	}
	for _, arguments := range []string{`"arguments":""`, `"arguments":"not json {"`, `"arguments":"{"`} {
		if !bytes.Contains(top["messages"], []byte(arguments)) {
			t.Fatalf("Chat raw arguments %s changed: %s", arguments, top["messages"])
		}
	}

	invalidLimit := selectedChatRequest(t, `{"model":"router","messages":[{"role":"user","content":"x"}],"max_tokens":"client-invalid"}`)
	for _, tc := range []struct {
		limit int64
		ok    bool
	}{{393216, true}, {32768, false}} {
		route := configured.Route{API: "openai-compatible", UpstreamModel: "wire", Limit: configured.Limit{Output: tc.limit},
			ModelBody: map[string]json.RawMessage{"max_tokens": json.RawMessage("65536")}}
		body, err := ValidateSelectedRequest(invalidLimit, route)
		if tc.ok {
			if err != nil || !bytes.Contains(body, []byte(`"max_tokens":65536`)) {
				t.Fatalf("limit %d: effective override rejected: %v %s", tc.limit, err, body)
			}
		} else if err == nil || body != nil {
			t.Fatalf("limit %d: effective override admitted: %s", tc.limit, body)
		}
	}

	base := `{"model":"router","stream":true,"messages":[{"role":"user","content":"x"}]`
	for _, tc := range []struct {
		name, client, overlay string
		ok                    bool
	}{
		{"replace bad options", `,"stream_options":null`, `{"stream_options":{"include_usage":false}}`, true},
		{"bad options", `,"stream_options":null`, `{}`, false},
		{"bad overlay options", `,"stream_options":{"include_usage":false}`, `{"stream_options":null}`, false},
		{"replace bad flag", `,"stream_options":{"include_usage":"bad"}`, `{"stream_options":{}}`, true},
		{"bad flag", `,"stream_options":{"include_usage":"bad"}`, `{}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := selectedChatRequest(t, base+tc.client+`}`)
			var overlay map[string]json.RawMessage
			if err := json.Unmarshal([]byte(tc.overlay), &overlay); err != nil {
				t.Fatal(err)
			}
			body, err := ValidateSelectedRequest(req, configured.Route{API: "openai-compatible", UpstreamModel: "wire",
				Limit: configured.Limit{Output: 1000}, ModelBody: overlay})
			if (err == nil) != tc.ok || !tc.ok && body != nil {
				t.Fatalf("effective stream_options: err=%v body=%s", err, body)
			}
		})
	}
}

func selectedBodyTop(t *testing.T, body json.RawMessage) map[string]json.RawMessage {
	t.Helper()
	var top map[string]json.RawMessage
	if err := json.Unmarshal(body, &top); err != nil {
		t.Fatalf("decode selected body: %v", err)
	}
	return top
}

// TestSelectedNativeChatTargetThinkingPolicy proves that a non-Chat source
// reaching a Chat target consumes the same saved thinking and thinking_style
// policy as the legacy Chat raw path, in the same order. The legacy baseline is
// evaluated independently for each case so the native result cannot define its
// own expectation.
func TestSelectedNativeChatTargetThinkingPolicy(t *testing.T) {
	chatRequest := selectedChatRequest(t, `{"model":"build","messages":[{"role":"user","content":"synthetic-prompt"}],"reasoning_effort":"high"}`)
	responsesRequest := nativeRequest(t, configured.RequestContext{Protocol: protocol.OpenAIResponses},
		`{"model":"build","input":"synthetic-prompt","reasoning":{"effort":"high"}}`)
	geminiRequest := nativeRequest(t, configured.RequestContext{Protocol: protocol.Gemini, EndpointID: "build"},
		`{"contents":[{"role":"user","parts":[{"text":"synthetic-prompt"}]}],"generationConfig":{"thinkingConfig":{"thinkingLevel":"high"}}}`)
	ollamaRequest := nativeRequest(t, configured.RequestContext{Protocol: protocol.Ollama},
		`{"model":"build","stream":false,"messages":[{"role":"user","content":"synthetic-prompt"}],"think":"high"}`)

	for _, tc := range []struct {
		name, level, style       string
		wantThinking, wantEffort string
		wantKwargs               string
	}{
		{"deepseek off", "off", "deepseek", `{"type":"disabled"}`, "", ""},
		{"chat template high", "high", "chat_template_kwargs", "", `"high"`, `{"thinking":true}`},
		{"chat template off", "off", "chat_template_kwargs", "", "", `{"thinking":false}`},
		{"chat template follow", "follow", "chat_template_kwargs", "", `"high"`, `{"thinking":true}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			route := configured.Route{API: "openai-compatible", ModelID: "deepseek-v4.1-flash",
				UpstreamModel: "wire", Thinking: tc.level, ThinkingStyle: tc.style,
				Limit: configured.Limit{Output: 1000}}
			for name, request := range map[string]ValidatedRequest{
				"chat baseline": chatRequest, "responses source": responsesRequest,
				"gemini source": geminiRequest, "ollama source": ollamaRequest,
			} {
				body, err := ValidateSelectedRequest(request, route)
				if err != nil {
					t.Fatalf("%s: %v", name, err)
				}
				top := selectedBodyTop(t, body)
				if got := string(top["model"]); got != `"wire"` {
					t.Fatalf("%s: model=%s body=%s", name, got, body)
				}
				if tc.wantThinking == "" {
					if _, exists := top["thinking"]; exists {
						t.Fatalf("%s: thinking must be absent: %s", name, body)
					}
				} else if got := string(top["thinking"]); got != tc.wantThinking {
					t.Fatalf("%s: thinking=%s want=%s body=%s", name, got, tc.wantThinking, body)
				}
				if tc.wantEffort == "" {
					if _, exists := top["reasoning_effort"]; exists {
						t.Fatalf("%s: reasoning_effort must be absent: %s", name, body)
					}
				} else if got := string(top["reasoning_effort"]); got != tc.wantEffort {
					t.Fatalf("%s: reasoning_effort=%s want=%s body=%s", name, got, tc.wantEffort, body)
				}
				if tc.wantKwargs == "" {
					if _, exists := top["chat_template_kwargs"]; exists {
						t.Fatalf("%s: chat_template_kwargs must be absent: %s", name, body)
					}
				} else if got := string(top["chat_template_kwargs"]); got != tc.wantKwargs {
					t.Fatalf("%s: chat_template_kwargs=%s want=%s body=%s", name, got, tc.wantKwargs, body)
				}
				if _, exists := top["reasoning"]; exists {
					t.Fatalf("%s: Chat target must not carry reasoning: %s", name, body)
				}
			}
		})
	}
}

func TestSelectedNativeChatTargetRejectsInexpressibleThinking(t *testing.T) {
	chatRequest := selectedChatRequest(t, `{"model":"build","messages":[{"role":"user","content":"synthetic-prompt"}],"reasoning_effort":"high"}`)
	responsesRequest := nativeRequest(t, configured.RequestContext{Protocol: protocol.OpenAIResponses},
		`{"model":"build","input":"synthetic-prompt","reasoning":{"effort":"high"}}`)
	for _, tc := range []struct {
		name  string
		route configured.Route
	}{
		{"unknown style", configured.Route{API: "openai-compatible", ModelID: "deepseek-v4.1-flash",
			UpstreamModel: "wire", Thinking: "high", ThinkingStyle: "invented", Limit: configured.Limit{Output: 1000}}},
		{"unsupported model level", configured.Route{API: "openai-compatible", ModelID: "glm-4.6",
			UpstreamModel: "wire", Thinking: "high", ThinkingStyle: "deepseek", Limit: configured.Limit{Output: 1000}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			baseline, baselineErr := ValidateSelectedRequest(chatRequest, tc.route)
			converted, convertedErr := ValidateSelectedRequest(responsesRequest, tc.route)
			if baselineErr == nil || convertedErr == nil || baseline != nil || converted != nil {
				t.Fatalf("inexpressible thinking admitted: chat=%s/%v converted=%s/%v",
					baseline, baselineErr, converted, convertedErr)
			}
			wantSelectedCode(t, convertedErr, CodeInvalidRequest)
		})
	}
}

func TestSelectedNativeChatTargetOverlayPriorityAndFrozenStream(t *testing.T) {
	route := configured.Route{API: "openai-compatible", ModelID: "deepseek-v4.1-flash",
		UpstreamModel: "wire", Thinking: "off", ThinkingStyle: "deepseek",
		Limit:        configured.Limit{Output: 1000},
		ProviderBody: map[string]json.RawMessage{"temperature": json.RawMessage("1.25")},
		ModelBody:    map[string]json.RawMessage{"temperature": json.RawMessage("2.5")},
		EndpointBody: map[string]json.RawMessage{"temperature": json.RawMessage("3.75")}}
	for _, stream := range []bool{false, true} {
		t.Run("stream="+strconv.FormatBool(stream), func(t *testing.T) {
			wireStream := strconv.FormatBool(stream)
			chatRequest := selectedChatRequest(t, `{"model":"build","stream":`+wireStream+
				`,"temperature":0.5,"messages":[{"role":"user","content":"synthetic-prompt"}]}`)
			responsesRequest := nativeRequest(t, configured.RequestContext{Protocol: protocol.OpenAIResponses},
				`{"model":"build","stream":`+wireStream+
					`,"temperature":0.5,"input":"synthetic-prompt","reasoning":{"effort":"high"}}`)
			for name, request := range map[string]ValidatedRequest{"chat baseline": chatRequest, "responses source": responsesRequest} {
				body, err := ValidateSelectedRequest(request, route)
				if err != nil {
					t.Fatalf("%s: %v", name, err)
				}
				top := selectedBodyTop(t, body)
				if string(top["model"]) != `"wire"` || string(top["temperature"]) != "3.75" ||
					string(top["stream"]) != wireStream {
					t.Fatalf("%s: effective overlays/frozen stream changed: %s", name, body)
				}
				if string(top["thinking"]) != `{"type":"disabled"}` {
					t.Fatalf("%s: saved thinking off ignored: %s", name, body)
				}
				if stream {
					if string(top["stream_options"]) != `{"include_usage":true}` {
						t.Fatalf("%s: stream usage not configured: %s", name, body)
					}
				} else if _, exists := top["stream_options"]; exists {
					t.Fatalf("%s: non-stream body carries stream_options: %s", name, body)
				}
			}
		})
	}
}

func TestSelectedNativeChatTargetPrecisionPolicy(t *testing.T) {
	route := configured.Route{API: "openai-compatible", ModelID: "deepseek-v4.1-flash",
		UpstreamModel: "wire", Thinking: "off", ThinkingStyle: "deepseek",
		TemplateID: "openrouter", OpenRouterQuantizations: []string{"fp8"},
		Limit: configured.Limit{Output: 1000}}
	chatRequest := selectedChatRequest(t, `{"model":"build","messages":[{"role":"user","content":"synthetic-prompt"}]}`)
	responsesRequest := nativeRequest(t, configured.RequestContext{Protocol: protocol.OpenAIResponses},
		`{"model":"build","input":"synthetic-prompt"}`)
	for name, request := range map[string]ValidatedRequest{"chat baseline": chatRequest, "responses source": responsesRequest} {
		body, err := ValidateSelectedRequest(request, route)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		top := selectedBodyTop(t, body)
		if string(top["provider"]) != `{"quantizations":["fp8"]}` {
			t.Fatalf("%s: account precision lost: %s", name, body)
		}
		if string(top["reasoning"]) != `{"effort":"none"}` {
			t.Fatalf("%s: openrouter thinking shape lost: %s", name, body)
		}
	}
}

func TestSelectedNativeChatTargetEffectiveOutputLimit(t *testing.T) {
	for _, source := range []struct {
		name, field string
		request     ValidatedRequest
	}{
		{"responses", "max_output_tokens", nativeRequest(t, configured.RequestContext{Protocol: protocol.OpenAIResponses},
			`{"model":"build","input":"synthetic-prompt","max_output_tokens":"client-invalid"}`)},
		{"messages", "max_tokens", nativeRequest(t, configured.RequestContext{Protocol: protocol.AnthropicMessages},
			`{"model":"build","max_tokens":128,"messages":[{"role":"user","content":"synthetic-prompt"}]}`)},
	} {
		t.Run(source.name, func(t *testing.T) {
			route := configured.Route{API: "openai-compatible", ModelID: "deepseek-v4.1-flash",
				UpstreamModel: "wire", Thinking: "off", ThinkingStyle: "deepseek",
				ModelBody: map[string]json.RawMessage{source.field: json.RawMessage("65536")}}
			for _, tc := range []struct {
				limit int64
				ok    bool
			}{{393216, true}, {32768, false}} {
				route.Limit.Output = tc.limit
				body, err := ValidateSelectedRequest(source.request, route)
				if tc.ok {
					if err != nil || string(selectedBodyTop(t, body)["max_tokens"]) != "65536" {
						t.Fatalf("limit %d: effective override rejected: %v %s", tc.limit, err, body)
					}
					continue
				}
				var failure *Error
				if err == nil || body != nil || !errors.As(err, &failure) || failure.reason != reasonOutputLimit {
					t.Fatalf("limit %d: effective override admitted or misclassified: %v %s", tc.limit, err, body)
				}
			}
		})
	}
}

func TestSelectedNativeChatPolicyDoesNotLeakToNativeTargets(t *testing.T) {
	route := configured.Route{API: "anthropic-messages", ModelID: "deepseek-v4.1-flash",
		UpstreamModel: "claude-opus-4-6", BaseURL: "https://api.anthropic.com",
		Thinking: "off", ThinkingStyle: "deepseek",
		Limit: configured.Limit{Output: 1000}}
	body, err := ValidateSelectedRequest(nativeRequest(t, configured.RequestContext{Protocol: protocol.OpenAIResponses},
		`{"model":"build","input":"synthetic-prompt"}`), route)
	if err != nil {
		t.Fatal(err)
	}
	top := selectedBodyTop(t, body)
	if string(top["model"]) != `"claude-opus-4-6"` {
		t.Fatalf("wire model changed: %s", body)
	}
	for _, key := range []string{"reasoning_effort", "chat_template_kwargs"} {
		if _, exists := top[key]; exists {
			t.Fatalf("Chat target policy leaked %s into a native target: %s", key, body)
		}
	}
	// The forced route level still belongs on the native target in its own
	// exact spelling; only the Chat wire shape must stay out.
	if string(top["thinking"]) != `{"type":"disabled"}` {
		t.Fatalf("native target lost its exact off spelling: %s", body)
	}
}

func TestSelectedNativeExactness(t *testing.T) {
	chatTarget := configured.Route{API: "openai-compatible", UpstreamModel: "wire", Limit: configured.Limit{Output: 1000}}
	messagesTarget := configured.Route{API: "anthropic-messages", UpstreamModel: "claude-opus-4-6",
		BaseURL: "https://api.anthropic.com", Limit: configured.Limit{Output: 393216}}
	ollamaTarget := configured.Route{API: "ollama", UpstreamModel: "wire", Limit: configured.Limit{Output: 1000}}

	multimodal := nativeRequest(t, configured.RequestContext{Protocol: protocol.OpenAIResponses},
		`{"model":"router","input":[{"type":"message","role":"user","content":[`+
			`{"type":"input_image","image_url":"https://images.example.invalid/cat.png?X-Signature=a%2Fb"}]}]}`)
	multimodalBody, err := ValidateSelectedRequest(multimodal, messagesTarget)
	if err != nil || !bytes.Contains(multimodalBody, []byte(`"type":"url"`)) ||
		!bytes.Contains(multimodalBody, []byte(`"url":"https://images.example.invalid/cat.png?X-Signature=a%2Fb"`)) {
		t.Fatalf("supported image URL did not convert: %v %s", err, multimodalBody)
	}
	nestedImage := nativeRequest(t, configured.RequestContext{Protocol: protocol.OpenAIResponses},
		`{"model":"router","input":[{"type":"message","role":"user","content":[`+
			`{"type":"input_image","image_url":{"url":"https://images.example.invalid/cat.png"}}]}]}`)
	if _, err := ValidateSelectedRequest(nestedImage, messagesTarget); err == nil {
		t.Fatal("Responses object image_url converted")
	} else {
		wantSelectedCode(t, err, CodeInvalidRequest)
	}

	builtin := nativeRequest(t, configured.RequestContext{Protocol: protocol.OpenAIResponses},
		`{"model":"router","input":"x","tools":[{"type":"web_search"}]}`)
	if _, err := ValidateSelectedRequest(builtin, chatTarget); err == nil {
		t.Fatal("builtin tool converted")
	} else {
		wantSelectedCode(t, err, CodeUnsupportedFeature)
	}

	signature := nativeRequest(t, configured.RequestContext{Protocol: protocol.AnthropicMessages},
		`{"model":"router","max_tokens":10,"messages":[{"role":"assistant","content":[{"type":"thinking","thinking":"plan","signature":"synthetic-signature"}]}]}`)
	selectedSignature, signatureErr := ValidateSelectedRequestResult(signature, chatTarget)
	if signatureErr != nil {
		t.Fatalf("foreign thinking signature was refused instead of dropped: %v", signatureErr)
	}
	if bytes.Contains(selectedSignature.Body, []byte("synthetic-signature")) || !slices.Contains(selectedSignature.Lossy, protocol.LossThinkingSignature) {
		t.Fatalf("foreign thinking signature was not dropped and recorded: %s %v", selectedSignature.Body, selectedSignature.Lossy)
	}

	forced := selectedChatRequest(t, `{"model":"router","messages":[{"role":"user","content":"x"}],`+
		`"tools":[{"type":"function","function":{"name":"f","parameters":{"type":"object","properties":{}}}}],`+
		`"tool_choice":{"type":"function","function":{"name":"f"}}}`)
	if _, err := ValidateSelectedRequest(forced, ollamaTarget); err == nil {
		t.Fatal("forced tool choice converted to Ollama")
	} else {
		wantSelectedCode(t, err, CodeUnsupportedFeature)
	}

	unknownNested := selectedChatRequest(t, `{"model":"router","vendor":{"nested":true},"messages":[{"role":"user","content":"x"}]}`)
	converted, err := ValidateSelectedRequest(unknownNested, messagesTarget)
	if err != nil {
		t.Fatalf("unknown nested field was not stripped before conversion: %v", err)
	}
	if bytes.Contains(converted, []byte(`"vendor"`)) || bytes.Contains(converted, []byte(`"nested"`)) {
		t.Fatalf("unknown nested field reached the converted target: %s", converted)
	}

	badArgs := selectedChatRequest(t, `{"model":"router","messages":[`+
		`{"role":"assistant","content":null,"tool_calls":[{"id":"one","type":"function","function":{"name":"f","arguments":"not json {"}}]},`+
		`{"role":"tool","tool_call_id":"one","content":"x"}]}`)
	if _, err := ValidateSelectedRequest(badArgs, messagesTarget); err == nil {
		t.Fatal("tool arguments repaired")
	} else {
		wantSelectedCode(t, err, CodeInvalidRequest)
	}

	noLimit := selectedChatRequest(t, `{"model":"router","messages":[{"role":"user","content":"x"}]}`)
	body, err := ValidateSelectedRequest(noLimit, messagesTarget)
	if err != nil || !bytes.Contains(body, []byte(`"max_tokens":393216`)) {
		t.Fatalf("configured output limit not used: %v %s", err, body)
	}
	if _, err := ValidateSelectedRequest(noLimit, configured.Route{API: "anthropic-messages", UpstreamModel: "wire"}); err == nil {
		t.Fatal("missing output limit admitted")
	} else {
		wantSelectedCode(t, err, CodeInvalidRequest)
	}
	over := selectedChatRequest(t, `{"model":"router","max_tokens":393217,"messages":[{"role":"user","content":"x"}]}`)
	if _, err := ValidateSelectedRequest(over, messagesTarget); err == nil {
		t.Fatal("out-of-range output limit admitted")
	} else {
		wantSelectedCode(t, err, CodeInvalidRequest)
	}

	chatOnly := messagesTarget
	chatOnly.Thinking, chatOnly.ThinkingStyle = "high", "deepseek"
	chatOnly.TemplateID, chatOnly.OpenRouterQuantizations = "openrouter", []string{"fp8"}
	body, err = ValidateSelectedRequest(noLimit, chatOnly)
	if err != nil || bytes.Contains(body, []byte("reasoning_effort")) ||
		bytes.Contains(body, []byte("chat_template_kwargs")) || bytes.Contains(body, []byte("quantizations")) {
		t.Fatalf("Chat-only settings leaked into a native target: %v %s", err, body)
	}
}

// TestSelectedMistralChatConfiguredMetadataAfterConversion proves a configured
// target-only metadata member survives an Anthropic Messages to Chat
// conversion. It must not enter the source decoder, which rejects unknown
// fields, and it must keep normal Provider < Model < Endpoint precedence,
// including an empty object opt-out and non-object values allowed by config.
func TestSelectedMistralChatConfiguredMetadataAfterConversion(t *testing.T) {
	req := nativeRequest(t, configured.RequestContext{Protocol: protocol.AnthropicMessages},
		`{"model":"build","max_tokens":10,"messages":[{"role":"user","content":"hi"}]}`)
	base := func() configured.Route {
		return configured.Route{API: "openai-compatible", BaseURL: "https://api.mistral.ai/v1", UpstreamModel: "wire", Limit: configured.Limit{Output: 1000}}
	}
	for _, tc := range []struct {
		name         string
		provider     string
		model        string
		endpoint     string
		wantMetadata string
	}{
		{"provider", `{"configured":"provider"}`, "", "", `{"configured":"provider"}`},
		{"model", "", `{"configured":"model"}`, "", `{"configured":"model"}`},
		{"endpoint", "", "", `{"configured":"endpoint"}`, `{"configured":"endpoint"}`},
		{"endpoint precedence", `{"configured":"provider"}`, `{"configured":"model"}`, `{"configured":"endpoint"}`, `{"configured":"endpoint"}`},
		{"empty endpoint wins", `{"configured":"provider"}`, "", `{}`, `{}`},
		{"null allowed", "", "", `null`, `null`},
		{"non-object allowed", "", "", `"configured"`, `"configured"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			route := base()
			if tc.provider != "" {
				route.ProviderBody = map[string]json.RawMessage{"metadata": json.RawMessage(tc.provider)}
			}
			if tc.model != "" {
				route.ModelBody = map[string]json.RawMessage{"metadata": json.RawMessage(tc.model)}
			}
			if tc.endpoint != "" {
				route.EndpointBody = map[string]json.RawMessage{"metadata": json.RawMessage(tc.endpoint)}
			}
			body, err := ValidateSelectedRequest(req, route)
			if err != nil {
				t.Fatalf("conversion refused configured metadata: %v", err)
			}
			if got := string(selectedBodyTop(t, body)["metadata"]); got != tc.wantMetadata {
				t.Fatalf("metadata = %s, want %s; body=%s", got, tc.wantMetadata, body)
			}
		})
	}

	// Only the router's configured member is moved past the source decoder. The
	// client-supplied Anthropic metadata has no supported source consumer:
	// production strips it, so conversion succeeds but it cannot appear on the
	// outgoing Chat metadata.
	clientMetadata := nativeRequest(t, configured.RequestContext{Protocol: protocol.AnthropicMessages},
		`{"model":"build","max_tokens":10,"metadata":{"configured":true},"messages":[{"role":"user","content":"hi"}]}`)
	selected, err := ValidateSelectedRequest(clientMetadata, base())
	if err != nil {
		t.Fatalf("client Anthropic metadata blocked conversion: %v", err)
	}
	if metadata, ok := selectedBodyTop(t, selected)["metadata"]; ok && bytes.Contains(metadata, []byte(`"configured"`)) {
		t.Fatalf("client Anthropic metadata bypassed the source decoder: %s", metadata)
	}
}
