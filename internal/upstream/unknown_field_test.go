package upstream

import (
	"encoding/json"
	"strings"
	"testing"
)

// unknownFieldSignalForBody parses one bounded body exactly as the production
// failure reader does: strict object, then only the finite 400/422 signal.
func unknownFieldSignalForBody(t *testing.T, status int, body string) UnknownFieldSignal {
	t.Helper()
	top, _ := strictFailureObject([]byte(body))
	return unknownFieldSignal(status, top)
}

func TestUnknownFieldSignalExactForms(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
		want   UnknownFieldSignal
	}{
		{"fastapi detail loc", 422, `{"detail":[{"type":"extra_forbidden","loc":["body","store"],"msg":"Extra inputs are not permitted","input":false}]}`, UnknownFieldSignal{UnknownFieldStore, UnknownFieldLocationTopLevel, -1}},
		{"fastapi detail bare loc", 422, `{"detail":[{"type":"extra_forbidden","loc":["prompt_cache_key"]}]}`, UnknownFieldSignal{UnknownFieldPromptCacheKey, UnknownFieldLocationTopLevel, -1}},
		{"error extra forbidden", 400, `{"error":{"type":"extra_forbidden","loc":["body","safety_identifier"]}}`, UnknownFieldSignal{UnknownFieldSafetyIdentifier, UnknownFieldLocationTopLevel, -1}},
		{"unsupported parameter code", 400, `{"error":{"code":"unsupported_parameter","param":"stream_options"}}`, UnknownFieldSignal{UnknownFieldStreamOptions, UnknownFieldLocationBare, -1}},
		{"unsupported parameter with api_error type", 400, `{"error":{"type":"api_error","code":"unsupported_parameter","param":"store"}}`, UnknownFieldSignal{UnknownFieldStore, UnknownFieldLocationBare, -1}},
		{"unknown parameter prose", 400, `{"error":{"message":"Unknown parameter: reasoning_effort"}}`, UnknownFieldSignal{UnknownFieldReasoningEffort, UnknownFieldLocationBare, -1}},
		{"unrecognized parameter prose", 400, `{"error":{"message":"Unrecognized parameter: chat_template_kwargs"}}`, UnknownFieldSignal{UnknownFieldChatTemplateKwargs, UnknownFieldLocationBare, -1}},
		{"unsupported parameter prose", 422, `{"error":{"message":"Unsupported parameter: enable_thinking"}}`, UnknownFieldSignal{UnknownFieldEnableThinking, UnknownFieldLocationBare, -1}},
		{"detail prose", 422, `{"detail":[{"msg":"Unsupported parameter: prompt_cache_retention"}]}`, UnknownFieldSignal{UnknownFieldPromptCacheRetention, UnknownFieldLocationBare, -1}},
		{"retention", 400, `{"error":{"type":"extra_forbidden","loc":["body","prompt_cache_retention"]}}`, UnknownFieldSignal{UnknownFieldPromptCacheRetention, UnknownFieldLocationTopLevel, -1}},
		{"assistant history reasoning", 422, `{"detail":[{"type":"extra_forbidden","loc":["body","messages",0,"reasoning"]}]}`, UnknownFieldSignal{UnknownFieldReasoning, UnknownFieldLocationAssistantMessage, 0}},
		{"assistant history reasoning content", 400, `{"error":{"type":"extra_forbidden","loc":["body","messages",3,"reasoning_content"]}}`, UnknownFieldSignal{UnknownFieldReasoningContent, UnknownFieldLocationAssistantMessage, 3}},
		{"assistant history reasoning details", 422, `{"detail":[{"type":"extra_forbidden","loc":["body","messages",1,"reasoning_details"]}]}`, UnknownFieldSignal{UnknownFieldReasoningDetails, UnknownFieldLocationAssistantMessage, 1}},
		{"history field at top level is a lookalike", 400, `{"error":{"type":"extra_forbidden","loc":["body","reasoning_content"]}}`, UnknownFieldSignal{}},
		{"assistant loc must name a history field", 422, `{"detail":[{"type":"extra_forbidden","loc":["body","messages",0,"safety_identifier"]}]}`, UnknownFieldSignal{}},
		{"assistant loc must name an index", 422, `{"detail":[{"type":"extra_forbidden","loc":["body","messages","zero","reasoning_content"]}]}`, UnknownFieldSignal{}},
		{"negative assistant index", 422, `{"detail":[{"type":"extra_forbidden","loc":["body","messages",-1,"reasoning_content"]}]}`, UnknownFieldSignal{}},
		{"deeper nested loc", 422, `{"detail":[{"type":"extra_forbidden","loc":["body","messages",0,"tool_calls",1,"reasoning_content"]}]}`, UnknownFieldSignal{}},
		{"second body segment is not top level", 422, `{"detail":[{"type":"extra_forbidden","loc":["body","body","store"]}]}`, UnknownFieldSignal{}},
		{"non-string loc element", 422, `{"detail":[{"type":"extra_forbidden","loc":["body",7]}]}`, UnknownFieldSignal{}},
		{"missing loc", 422, `{"detail":[{"type":"extra_forbidden","msg":"Extra inputs are not permitted"}]}`, UnknownFieldSignal{}},
		{"unknown allowlist field", 400, `{"error":{"message":"Unsupported parameter: service_tier"}}`, UnknownFieldSignal{}},
		{"value failure is not an unknown field", 400, `{"error":{"type":"value_error","loc":["body","store"],"msg":"Input should be a valid boolean"}}`, UnknownFieldSignal{}},
		{"extra_forbidden value message", 422, `{"detail":[{"type":"value_error","loc":["body","store"],"msg":"Input should be a valid boolean"}]}`, UnknownFieldSignal{}},
		// Structured evidence is authoritative: a contradictory unit never
		// yields to its own prose, and a value-level param never claims unknown.
		{"value error loc beats prose", 422, `{"detail":[{"type":"value_error","loc":["body","store"],"msg":"Unsupported parameter: store"}]}`, UnknownFieldSignal{}},
		{"nested extra forbidden beats prose", 422, `{"detail":[{"type":"extra_forbidden","loc":["body","messages",0,"store"],"msg":"Unsupported parameter: store"}]}`, UnknownFieldSignal{}},
		{"named param without discriminator", 400, `{"error":{"type":"value_error","param":"store","message":"Unsupported parameter: store"}}`, UnknownFieldSignal{}},
		{"loc without discriminator", 400, `{"error":{"type":"api_error","loc":["body","store"],"message":"Unsupported parameter: store"}}`, UnknownFieldSignal{}},
		{"unlisted unsupported parameter", 400, `{"error":{"code":"unsupported_parameter","param":"service_tier"}}`, UnknownFieldSignal{}},
		{"unlisted structured loc beats prose", 422, `{"detail":[{"type":"extra_forbidden","loc":["body","service_tier"],"msg":"Unsupported parameter: store"}]}`, UnknownFieldSignal{}},
		{"unknown status", 429, `{"error":{"type":"extra_forbidden","loc":["body","store"]}}`, UnknownFieldSignal{}},
		{"200 is never an unknown field", 200, `{"error":{"type":"extra_forbidden","loc":["body","store"]}}`, UnknownFieldSignal{}},
		{"missing strict object", 400, `not json`, UnknownFieldSignal{}},
		{"duplicate keys are not parsed", 400, `{"error":{"type":"extra_forbidden","loc":["body","store"]},"error":{}}`, UnknownFieldSignal{}},
		{"prose without exact prefix", 400, `{"error":{"message":"Unknown input parameter: store"}}`, UnknownFieldSignal{}},
		{"prose with trailing text", 400, `{"error":{"message":"Unsupported parameter: store (see docs)"}}`, UnknownFieldSignal{}},
		{"empty detail", 422, `{"detail":[]}`, UnknownFieldSignal{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := unknownFieldSignalForBody(t, tc.status, tc.body); got != tc.want {
				t.Fatalf("unknownFieldSignal(%d, %s) = %+v, want %+v", tc.status, tc.body, got, tc.want)
			}
		})
	}
}

// The observation must expose only the finite field enum and location class; the
// raw loc, message and FastAPI input echo never survive the read.
func TestReadHTTPFailureSurfacesOnlyFiniteUnknownField(t *testing.T) {
	observation := failureRead(t, 422, `{"detail":[{"type":"extra_forbidden","loc":["body","prompt_cache_key"],"input":"ECHO_SENTINEL"}]}`, FailureClassifier{})
	if observation.UnknownField != (UnknownFieldSignal{UnknownFieldPromptCacheKey, UnknownFieldLocationTopLevel, -1}) {
		t.Fatalf("unknown field = %+v, want prompt_cache_key at top level", observation.UnknownField)
	}
	if observation.Failure != (Failure{}) || observation.RawUsage != nil || observation.ContextOverflow || observation.RateLimitSignal {
		t.Fatalf("ordinary observation changed: %+v", observation)
	}
	history := failureRead(t, 400, `{"error":{"type":"extra_forbidden","loc":["body","messages",2,"reasoning_content"],"input":"ECHO_SENTINEL"}}`, FailureClassifier{})
	if history.UnknownField != (UnknownFieldSignal{UnknownFieldReasoningContent, UnknownFieldLocationAssistantMessage, 2}) {
		t.Fatalf("history observation = %+v", history.UnknownField)
	}
}

func TestReadHTTPFailureOversizedBodyHasNoUnknownField(t *testing.T) {
	body := `{"error":{"type":"extra_forbidden","loc":["body","store"]}}` + strings.Repeat(" ", maxFailureObservationBytes)
	observation, err := ReadHTTPFailure(strings.NewReader(body), 400, FailureClassifier{})
	if err == nil || !observation.UnknownField.IsZero() {
		t.Fatalf("oversized body err=%v field=%+v", err, observation.UnknownField)
	}
}

func TestUnknownFieldClassification(t *testing.T) {
	for _, field := range []UnknownField{
		UnknownFieldPromptCacheKey, UnknownFieldSafetyIdentifier, UnknownFieldStore,
		UnknownFieldPromptCacheRetention, UnknownFieldStreamOptions, UnknownFieldThinking,
		UnknownFieldReasoning, UnknownFieldReasoningEffort, UnknownFieldChatTemplateKwargs,
		UnknownFieldEnableThinking, UnknownFieldReasoningContent, UnknownFieldReasoningDetails,
	} {
		parsed, ok := ParseUnknownField(field.String())
		if !ok || parsed != field {
			t.Fatalf("round trip %v -> %q -> %v/%v", field, field.String(), parsed, ok)
		}
	}
	if UnknownFieldNone.Learnable() || UnknownFieldSafetyIdentifier.Learnable() {
		t.Fatal("none or safety_identifier learned")
	}
	for _, field := range []UnknownField{UnknownFieldStore, UnknownFieldPromptCacheRetention, UnknownFieldStreamOptions,
		UnknownFieldThinking, UnknownFieldReasoning, UnknownFieldReasoningEffort, UnknownFieldChatTemplateKwargs,
		UnknownFieldEnableThinking} {
		if !field.Learnable() || field.Removable() || !field.TopLevelLocated() || field.AssistantLocated() {
			t.Fatalf("%v must be learnable, top-level and never removable", field)
		}
	}
	for _, field := range []UnknownField{UnknownFieldReasoningContent, UnknownFieldReasoningDetails} {
		if !field.Learnable() || field.Removable() || !field.AssistantLocated() || field.TopLevelLocated() {
			t.Fatalf("%v must be learnable assistant history and never removable", field)
		}
	}
	// reasoning is both a top-level control and a real assistant-history member.
	if !UnknownFieldReasoning.Learnable() || UnknownFieldReasoning.Removable() || !UnknownFieldReasoning.TopLevelLocated() || !UnknownFieldReasoning.AssistantHistory() {
		t.Fatal("reasoning must remain learnable at both real locations")
	}
	if !UnknownFieldPromptCacheKey.Learnable() || !UnknownFieldPromptCacheKey.Removable() {
		t.Fatal("prompt_cache_key must be learnable and removable")
	}
	if _, ok := ParseUnknownField("service_tier"); ok {
		t.Fatal("unlisted field parsed")
	}
}

func TestBodyCarriesField(t *testing.T) {
	body := []byte(`{"model":"m","store":false,"prompt_cache_key":"k","stream_options":{"include_usage":true},"messages":[{"role":"assistant","content":"a","reasoning_content":"r","reasoning_details":[{"text":"d"}]},{"role":"user","content":"u"}]}`)
	for _, tc := range []struct {
		field UnknownField
		want  bool
	}{
		{UnknownFieldStore, true},
		{UnknownFieldPromptCacheKey, true},
		{UnknownFieldStreamOptions, true},
		{UnknownFieldReasoningContent, true},
		{UnknownFieldReasoningDetails, true},
		{UnknownFieldReasoning, false},
		{UnknownFieldThinking, false},
		{UnknownFieldEnableThinking, false},
		{UnknownFieldSafetyIdentifier, false},
		{UnknownFieldNone, false},
	} {
		if got := BodyCarriesField(body, tc.field); got != tc.want {
			t.Fatalf("BodyCarriesField(%v) = %v, want %v", tc.field, got, tc.want)
		}
	}
	if BodyCarriesField([]byte(`{"messages":[{"role":"user","content":"x","reasoning_content":"u"}]}`), UnknownFieldReasoningContent) {
		t.Fatal("non-assistant reasoning history counted as carried")
	}
	if BodyCarriesField([]byte(`{"messages":[{"role":"assistant","content":"x"}]}`), UnknownFieldStore) {
		t.Fatal("absent store counted")
	}
	if BodyCarriesField([]byte(`{"messages":[{"role":"assistant","content":"x","nested":{"store":false}}]}`), UnknownFieldStore) {
		t.Fatal("nested lookalike counted as a top-level field")
	}
}

func TestStripTopLevelFieldOnlyRemovesPromptCacheKey(t *testing.T) {
	body := []byte(`{"model":"m","prompt_cache_key":"k","store":false,"messages":[{"role":"assistant","content":"a","reasoning_content":"r"}]}`)
	stripped, changed := StripTopLevelField(body, UnknownFieldPromptCacheKey)
	if !changed {
		t.Fatal("prompt_cache_key was not removed")
	}
	var top map[string]any
	if err := json.Unmarshal(stripped, &top); err != nil {
		t.Fatalf("stripped body invalid: %v", err)
	}
	if _, ok := top["prompt_cache_key"]; ok {
		t.Fatalf("prompt_cache_key survived: %s", stripped)
	}
	for _, key := range []string{"store", "messages", "model"} {
		if _, ok := top[key]; !ok {
			t.Fatalf("%s was removed: %s", key, stripped)
		}
	}
	for _, field := range []UnknownField{UnknownFieldStore, UnknownFieldStreamOptions, UnknownFieldReasoningContent, UnknownFieldSafetyIdentifier} {
		if got, changed := StripTopLevelField(body, field); changed || string(got) != string(body) {
			t.Fatalf("%v was stripped", field)
		}
	}
	without := []byte(`{"model":"m"}`)
	if got, changed := StripTopLevelField(without, UnknownFieldPromptCacheKey); changed || string(got) != string(without) {
		t.Fatal("absent prompt_cache_key reported as removed")
	}
}
