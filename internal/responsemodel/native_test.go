package responsemodel

import (
	"strings"
	"testing"

	"sluice/internal/protocol"
)

// TestNativeResponseModelObservation covers each native declaration shape,
// later declarations, conflicts, invalid declarations and the boundary that an
// error envelope is never a model declaration.
func TestNativeResponseModelObservation(t *testing.T) {
	cases := []struct {
		name       string
		id         protocol.ID
		body       string
		want       string
		conflicted string
		invalid    bool
	}{
		{name: "chat top-level", id: protocol.OpenAIChat, body: `{"model":"vendor/chat"}`, want: "vendor/chat"},
		{name: "ollama top-level", id: protocol.Ollama, body: `{"model":"vendor/ollama"}`, want: "vendor/ollama"},
		{name: "gemini modelVersion", id: protocol.Gemini, body: `{"modelVersion":"vendor/gemini"}`, want: "vendor/gemini"},
		{name: "responses nested response", id: protocol.OpenAIResponses, body: `{"type":"response.created","response":{"model":"vendor/responses"}}`, want: "vendor/responses"},
		{name: "responses non-stream top-level", id: protocol.OpenAIResponses, body: `{"status":"completed","model":"vendor/responses"}`, want: "vendor/responses"},
		{name: "messages nested message", id: protocol.AnthropicMessages, body: `{"type":"message_start","message":{"model":"vendor/messages"}}`, want: "vendor/messages"},
		{name: "messages non-stream top-level", id: protocol.AnthropicMessages, body: `{"type":"message","model":"vendor/messages"}`, want: "vendor/messages"},
		{name: "chat error envelope", id: protocol.OpenAIChat, body: `{"model":"untrusted","error":{"message":"failed"}}`},
		{name: "responses error event", id: protocol.OpenAIResponses, body: `{"type":"error","response":{"model":"untrusted"}}`},
		{name: "responses failed event", id: protocol.OpenAIResponses, body: `{"type":"response.failed","response":{"status":"failed","model":"untrusted"}}`},
		{name: "messages error envelope", id: protocol.AnthropicMessages, body: `{"type":"error","model":"untrusted","error":{"type":"api_error"}}`},
		{name: "gemini error envelope", id: protocol.Gemini, body: `{"modelVersion":"untrusted","error":{"status":"UNAVAILABLE"}}`},
		{name: "ollama error envelope", id: protocol.Ollama, body: `{"model":"untrusted","error":"failed"}`},
		{name: "missing", id: protocol.OpenAIChat, body: `{"id":"chatcmpl-x"}`},
		{name: "null", id: protocol.OpenAIChat, body: `{"model":null}`},
		{name: "empty", id: protocol.OpenAIChat, body: `{"model":""}`},
		{name: "whitespace", id: protocol.OpenAIChat, body: `{"model":"  "}`, invalid: true},
		{name: "wrong type", id: protocol.OpenAIChat, body: `{"model":123}`, invalid: true},
		{name: "responses wrong nested type", id: protocol.OpenAIResponses, body: `{"response":{"model":123}}`, invalid: true},
		{name: "control character", id: protocol.OpenAIChat, body: `{"model":"bad\nname"}`, invalid: true},
		{name: "oversize", id: protocol.OpenAIChat, body: `{"model":"` + strings.Repeat("x", MaxModelBytes+1) + `"}`, invalid: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var observation Observation
			observation.ObserveNative(tc.id, []byte(tc.body))
			if observation.ReturnedModel != tc.want || observation.ConflictingModel != tc.conflicted || observation.Invalid != tc.invalid {
				t.Fatalf("observation=%+v, want model=%q conflict=%q invalid=%v", observation, tc.want, tc.conflicted, tc.invalid)
			}
		})
	}

	t.Run("later declarations and first conflict", func(t *testing.T) {
		var observation Observation
		observation.ObserveNative(protocol.OpenAIResponses, []byte(`{"type":"response.created","response":{"model":"model-a"}}`))
		observation.ObserveNative(protocol.OpenAIResponses, []byte(`{"type":"response.in_progress","response":{"model":"model-b"}}`))
		observation.ObserveNative(protocol.OpenAIResponses, []byte(`{"type":"response.completed","response":{"model":"model-c"}}`))
		if observation.ReturnedModel != "model-a" || observation.ConflictingModel != "model-b" || observation.Invalid {
			t.Fatalf("observation=%+v", observation)
		}
	})

	t.Run("invalid remains explicit without erasing a valid first declaration", func(t *testing.T) {
		var observation Observation
		observation.ObserveNative(protocol.OpenAIChat, []byte(`{"model":"model-a"}`))
		observation.ObserveNative(protocol.OpenAIChat, []byte(`{"model":[]}`))
		observation.ObserveNative(protocol.OpenAIChat, []byte(`{"model":"model-a"}`))
		if observation.ReturnedModel != "model-a" || !observation.Invalid {
			t.Fatalf("observation=%+v", observation)
		}
	})

	t.Run("observe json stays the chat delegate", func(t *testing.T) {
		body := []byte(`{"model":"vendor/chat"}`)
		var legacy, native Observation
		legacy.ObserveJSON(body)
		native.ObserveNative(protocol.OpenAIChat, body)
		if legacy != native {
			t.Fatalf("legacy=%+v native=%+v", legacy, native)
		}
	})
}

// TestSystemOneReturnedModel fixes the decision protocol's returned-model
// observation: only the validated native response's top-level model counts.
// Missing or invalid declarations stay explicit, an error envelope or invalid
// answers never declares a model, and the client's route model in state is not
// an actual model.
func TestSystemOneReturnedModel(t *testing.T) {
	answers := `"answers":{"q":{"type":"noul","noul":0}}`
	for _, tc := range []struct {
		name        string
		body        string
		want        string
		conflicting string
		invalid     bool
	}{
		{name: "declared", body: `{"model":"vendor/decision",` + answers + `}`, want: "vendor/decision"},
		{name: "missing", body: `{` + answers + `}`},
		{name: "null", body: `{"model":null,` + answers + `}`},
		{name: "empty", body: `{"model":"",` + answers + `}`},
		{name: "wrong_type", body: `{"model":{},` + answers + `}`, invalid: true},
		{name: "whitespace", body: `{"model":"  ",` + answers + `}`, invalid: true},
		{name: "oversize", body: `{"model":"` + strings.Repeat("x", MaxModelBytes+1) + `",` + answers + `}`, invalid: true},
		{name: "invalid_usage_still_observes_model", body: `{"model":"vendor/decision",` + answers + `,"usage":{"input_tokens":-1}}`, want: "vendor/decision"},
		{name: "error_envelope", body: `{"error":{"message":"x"},"model":"untrusted",` + answers + `}`},
		{name: "invalid_answers", body: `{"model":"untrusted","answers":{"q":{}}}`},
		{name: "missing_answers", body: `{"model":"untrusted"}`},
		{name: "route_id_in_state_only", body: `{"state":{"model":"client-route"},` + answers + `}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var observation Observation
			observation.ObserveNative(protocol.SystemOne, []byte(tc.body))
			if observation.ReturnedModel != tc.want || observation.ConflictingModel != tc.conflicting || observation.Invalid != tc.invalid {
				t.Fatalf("observation=%+v, want model=%q conflict=%q invalid=%v", observation, tc.want, tc.conflicting, tc.invalid)
			}
		})
	}

	t.Run("later conflict keeps the first model", func(t *testing.T) {
		var observation Observation
		observation.ObserveNative(protocol.SystemOne, []byte(`{"model":"model-a",`+answers+`}`))
		observation.ObserveNative(protocol.SystemOne, []byte(`{"model":"model-b",`+answers+`}`))
		if observation.ReturnedModel != "model-a" || observation.ConflictingModel != "model-b" || observation.Invalid {
			t.Fatalf("observation=%+v", observation)
		}
	})

	t.Run("invalid declaration remains explicit", func(t *testing.T) {
		var observation Observation
		observation.ObserveNative(protocol.SystemOne, []byte(`{"model":"model-a",`+answers+`}`))
		observation.ObserveNative(protocol.SystemOne, []byte(`{"model":[],`+answers+`}`))
		if observation.ReturnedModel != "model-a" || !observation.Invalid {
			t.Fatalf("observation=%+v", observation)
		}
	})
}
