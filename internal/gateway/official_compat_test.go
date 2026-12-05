package gateway

import (
	"encoding/json"
	"errors"
	"testing"

	"sluice/internal/configured"
	"sluice/internal/protocol"
	"sluice/internal/upstream"
)

func officialGatewayRoute(api, model, thinking string) configured.Route {
	return configured.Route{
		ModelID:       model,
		UpstreamModel: model,
		API:           api,
		BaseURL:       "https://api.openai.com/v1",
		Thinking:      thinking,
		Limit:         configured.Limit{Context: 1 << 20, Output: 4096},
	}
}

func officialGatewayRequest(protocol protocol.ID, body string) ValidatedRequest {
	return ValidatedRequest{
		Model:    "client",
		Stream:   false,
		Body:     json.RawMessage(body),
		Protocol: protocol,
	}
}

func officialGatewayBody(t *testing.T, body json.RawMessage) map[string]json.RawMessage {
	t.Helper()
	var top map[string]json.RawMessage
	if err := json.Unmarshal(body, &top); err != nil {
		t.Fatalf("decode body: %v (%s)", err, body)
	}
	return top
}

func officialGatewayString(t *testing.T, raw json.RawMessage) string {
	t.Helper()
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		t.Fatalf("decode string: %v (%s)", err, raw)
	}
	return value
}

func officialGatewayRefusal(t *testing.T, err error) {
	t.Helper()
	var refusal *upstream.ThinkingUnsupportedError
	if !errors.As(err, &refusal) {
		t.Fatalf("error = %v, want a typed thinking refusal", err)
	}
}

func TestOfficialChatGatewayNormalizesLimitsAndChoice(t *testing.T) {
	body := `{"model":"client","messages":[{"role":"user","content":"hi"}],"stream":false,"max_tokens":77,"n":1,"temperature":0.25}`
	selected, err := ValidateSelectedRequestResult(
		officialGatewayRequest(protocol.OpenAIChat, body),
		officialGatewayRoute("openai-compatible", "gpt-5.4", "high"),
	)
	if err != nil {
		t.Fatalf("validate: %v", err)
	}
	top := officialGatewayBody(t, selected.Body)
	if _, exists := top["max_tokens"]; exists {
		t.Fatalf("official Chat kept max_tokens (%s)", selected.Body)
	}
	if raw := top["max_completion_tokens"]; string(raw) != "77" {
		t.Fatalf("max_completion_tokens = %s, want 77 (%s)", raw, selected.Body)
	}
	if _, exists := top["n"]; exists {
		t.Fatalf("official Chat kept n:1 (%s)", selected.Body)
	}
	if raw := top["temperature"]; string(raw) != "0.25" {
		t.Fatalf("temperature = %s (%s)", raw, selected.Body)
	}
	if raw := top["reasoning_effort"]; officialGatewayString(t, raw) != "high" {
		t.Fatalf("reasoning_effort = %s (%s)", raw, selected.Body)
	}
}

func TestOfficialChatGatewayRefusesTools(t *testing.T) {
	body := `{"model":"client","messages":[{"role":"user","content":"hi"}],"stream":false,"tools":[{"type":"function","function":{"name":"f","parameters":{"type":"object"}}}]}`
	_, err := ValidateSelectedRequestResult(
		officialGatewayRequest(protocol.OpenAIChat, body),
		officialGatewayRoute("openai-compatible", "gpt-6.1-terra", "follow"),
	)
	officialGatewayRefusal(t, err)
}

// TestOfficialChatConvertedToolHistoryGate proves the Chat tool gate sees the
// converted body: a Responses function call/output round trip with no tools
// definition still counts as tool use on an unlisted official model.
func TestOfficialChatConvertedToolHistoryGate(t *testing.T) {
	const history = `{"model":"client","stream":false,"input":[` +
		`{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]},` +
		`{"type":"function_call","call_id":"call_1","name":"f","arguments":"{}"},` +
		`{"type":"function_call_output","call_id":"call_1","output":"ok"}]`
	for _, reasoning := range []string{"", `,"reasoning":{"effort":"high"}`} {
		_, err := ValidateSelectedRequestResult(
			officialGatewayRequest(protocol.OpenAIResponses, history+reasoning+`}`),
			officialGatewayRoute("openai-compatible", "gpt-9-preview", "follow"),
		)
		officialGatewayRefusal(t, err)
	}

	selected, err := ValidateSelectedRequestResult(
		officialGatewayRequest(protocol.OpenAIResponses, history+`,"reasoning":{"effort":"none"}}`),
		officialGatewayRoute("openai-compatible", "gpt-9-preview", "follow"),
	)
	if err != nil {
		t.Fatalf("explicit none with converted history: %v", err)
	}
	top := officialGatewayBody(t, selected.Body)
	if effort := officialGatewayString(t, top["reasoning_effort"]); effort != "none" {
		t.Fatalf("reasoning_effort = %q, want none (%s)", effort, selected.Body)
	}
}

func TestOfficialResponsesToChatStoreFalse(t *testing.T) {
	tests := []struct {
		name   string
		body   string
		stream bool
	}{
		{name: "omitted", body: `{"model":"client","input":"hi","stream":false}`},
		{name: "explicit false", body: `{"model":"client","input":"hi","stream":false,"store":false}`},
		{name: "stream", body: `{"model":"client","input":"hi","stream":true}`, stream: true},
		{name: "tool history", body: `{"model":"client","stream":false,"input":[` +
			`{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]},` +
			`{"type":"function_call","call_id":"call_1","name":"f","arguments":"{}"},` +
			`{"type":"function_call_output","call_id":"call_1","output":"ok"}],` +
			`"tools":[{"type":"function","name":"f","parameters":{"type":"object","properties":{}}}],"tool_choice":"auto"}`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := officialGatewayRequest(protocol.OpenAIResponses, tc.body)
			req.Stream = tc.stream
			selected, err := ValidateSelectedRequestResult(
				req,
				officialGatewayRoute("openai-compatible", "gpt-5.4", "follow"),
			)
			if err != nil {
				t.Fatalf("validate: %v", err)
			}
			top := officialGatewayBody(t, selected.Body)
			if raw, exists := top["store"]; !exists || string(raw) != "false" {
				t.Fatalf("target store = %s (%s)", raw, selected.Body)
			}
			if _, exists := top["max_tokens"]; exists {
				t.Fatalf("target kept max_tokens (%s)", selected.Body)
			}
			if tc.name == "tool history" {
				var messages []map[string]json.RawMessage
				if err := json.Unmarshal(top["messages"], &messages); err != nil || len(messages) != 3 {
					t.Fatalf("tool history messages = %d err=%v (%s)", len(messages), err, selected.Body)
				}
			}
		})
	}

	body := `{"model":"client","input":"hi","stream":false,"store":true}`
	selected, err := ValidateSelectedRequestResult(
		officialGatewayRequest(protocol.OpenAIResponses, body),
		officialGatewayRoute("openai-compatible", "gpt-5.4", "follow"),
	)
	if err != nil {
		t.Fatalf("store:true was refused before the official stateless policy: %v", err)
	}
	if raw := officialGatewayBody(t, selected.Body)["store"]; string(raw) != "false" {
		t.Fatalf("official Chat target store = %s, want the documented stateless false", raw)
	}

	// Chat to Chat keeps its own store-free bytes unchanged.
	chat := `{"model":"client","messages":[{"role":"user","content":"hi"}],"stream":false}`
	if _, err := ValidateSelectedRequestResult(
		officialGatewayRequest(protocol.OpenAIChat, chat),
		officialGatewayRoute("openai-compatible", "gpt-5.4", "follow"),
	); err != nil {
		t.Fatalf("Chat to Chat: %v", err)
	}
}

func TestOfficialChatToResponsesAddsToolStrict(t *testing.T) {
	body := `{"model":"client","messages":[{"role":"user","content":"hi"}],"stream":false,"reasoning_effort":"none","tools":[{"type":"function","function":{"name":"f","parameters":{"type":"object","properties":{}}}}]}`
	selected, err := ValidateSelectedRequestResult(
		officialGatewayRequest(protocol.OpenAIChat, body),
		officialGatewayRoute("openai-responses", "gpt-5.4", "follow"),
	)
	if err != nil {
		t.Fatalf("validate: %v", err)
	}
	top := officialGatewayBody(t, selected.Body)
	if raw := top["reasoning"]; len(raw) == 0 {
		t.Fatalf("reasoning absent (%s)", selected.Body)
	} else {
		var reasoning map[string]json.RawMessage
		if err := json.Unmarshal(raw, &reasoning); err != nil {
			t.Fatal(err)
		}
		if got := officialGatewayString(t, reasoning["effort"]); got != "none" {
			t.Fatalf("reasoning.effort = %q (%s)", got, selected.Body)
		}
	}
	var tools []map[string]json.RawMessage
	if err := json.Unmarshal(top["tools"], &tools); err != nil {
		t.Fatalf("tools: %v (%s)", err, selected.Body)
	}
	if len(tools) != 1 {
		t.Fatalf("tools = %d (%s)", len(tools), selected.Body)
	}
	if raw, exists := tools[0]["strict"]; !exists || string(raw) != "false" {
		t.Fatalf("tool strict = %s, want false (%s)", raw, selected.Body)
	}
}

func TestOfficialChatToResponsesRefusesThinking(t *testing.T) {
	body := `{"model":"client","messages":[{"role":"user","content":"hi"}],"stream":false}`
	_, err := ValidateSelectedRequestResult(
		officialGatewayRequest(protocol.OpenAIChat, body),
		officialGatewayRoute("openai-responses", "gpt-5.4", "follow"),
	)
	officialGatewayRefusal(t, err)

	body = `{"model":"client","messages":[{"role":"user","content":"hi"}],"stream":false,"reasoning_effort":"high"}`
	_, err = ValidateSelectedRequestResult(
		officialGatewayRequest(protocol.OpenAIChat, body),
		officialGatewayRoute("openai-responses", "gpt-5.4", "follow"),
	)
	officialGatewayRefusal(t, err)
}

func TestOfficialResponsesMaxEffort(t *testing.T) {
	body := `{"model":"client","input":"hi","stream":false,"reasoning":{"effort":"max"}}`
	selected, err := ValidateSelectedRequestResult(
		officialGatewayRequest(protocol.OpenAIResponses, body),
		officialGatewayRoute("openai-responses", "gpt-6.1-terra", "follow"),
	)
	if err != nil {
		t.Fatalf("validate: %v", err)
	}
	top := officialGatewayBody(t, selected.Body)
	var reasoning map[string]json.RawMessage
	if err := json.Unmarshal(top["reasoning"], &reasoning); err != nil {
		t.Fatalf("reasoning: %v (%s)", err, selected.Body)
	}
	if got := officialGatewayString(t, reasoning["effort"]); got != "max" {
		t.Fatalf("reasoning.effort = %q (%s)", got, selected.Body)
	}

	_, err = ValidateSelectedRequestResult(
		officialGatewayRequest(protocol.OpenAIResponses, body),
		officialGatewayRoute("openai-responses", "gpt-5.5", "follow"),
	)
	officialGatewayRefusal(t, err)
}

// TestOfficialChatInjectedBudgetUsesCompletionTokens pins the frozen cap path:
// after official normalization has removed max_tokens, injecting the candidate
// budget must use the official key instead of resurrecting the legacy one.
func TestOfficialChatInjectedBudgetUsesCompletionTokens(t *testing.T) {
	req := officialGatewayRequest(protocol.OpenAIChat,
		`{"model":"client","messages":[{"role":"user","content":"hi"}],"stream":false}`)
	evaluation, err := EvaluateCandidate(req, officialGatewayRoute("openai-compatible", "gpt-5.4", "follow"), RequestBudget{Output: 321})
	if err != nil {
		t.Fatalf("evaluate: %v", err)
	}
	top := officialGatewayBody(t, evaluation.Body)
	if raw, exists := top["max_completion_tokens"]; !exists || string(raw) != "321" {
		t.Fatalf("max_completion_tokens = %s, want 321 (%s)", raw, evaluation.Body)
	}
	if _, exists := top["max_tokens"]; exists {
		t.Fatalf("official Chat budget resurrected max_tokens (%s)", evaluation.Body)
	}

	// A non-official Chat target keeps the legacy budget key.
	other := officialGatewayRoute("openai-compatible", "gpt-5.4", "follow")
	other.BaseURL = "https://api.openai.com.evil/v1"
	evaluation, err = EvaluateCandidate(req, other, RequestBudget{Output: 321})
	if err != nil {
		t.Fatalf("evaluate non-official: %v", err)
	}
	top = officialGatewayBody(t, evaluation.Body)
	if raw, exists := top["max_tokens"]; !exists || string(raw) != "321" {
		t.Fatalf("non-official max_tokens = %s, want 321 (%s)", raw, evaluation.Body)
	}
}

func TestOfficialResponsesDefaultRequirement(t *testing.T) {
	body := `{"model":"client","input":"hi","stream":false}`
	medium, err := ValidateSelectedRequestResult(
		officialGatewayRequest(protocol.OpenAIResponses, body),
		officialGatewayRoute("openai-responses", "gpt-6.1-terra", "follow"),
	)
	if err != nil {
		t.Fatalf("medium default: %v", err)
	}
	if medium.Thinking != upstream.ThinkingSendRequired {
		t.Fatalf("medium default requirement = %v, want required", medium.Thinking)
	}
	none, err := ValidateSelectedRequestResult(
		officialGatewayRequest(protocol.OpenAIResponses, body),
		officialGatewayRoute("openai-responses", "gpt-5.4", "follow"),
	)
	if err != nil {
		t.Fatalf("none default: %v", err)
	}
	if none.Thinking != upstream.ThinkingSendNotRequired {
		t.Fatalf("none default requirement = %v, want not required", none.Thinking)
	}
	unknown, err := ValidateSelectedRequestResult(
		officialGatewayRequest(protocol.OpenAIResponses, body),
		officialGatewayRoute("openai-responses", "gpt-9-preview", "follow"),
	)
	if err != nil {
		t.Fatalf("unknown default: %v", err)
	}
	if unknown.Thinking != upstream.ThinkingSendUnset {
		t.Fatalf("unknown default requirement = %v, want unset", unknown.Thinking)
	}
}
