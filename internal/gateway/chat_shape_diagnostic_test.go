package gateway

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"sluice/internal/jsonstrict"
)

func shapeDiag(reason string) ChatShapeDiagnostic {
	return ChatShapeDiagnostic{Reason: reason, ChoiceIndex: -1, ToolIndex: -1}
}

func shapeField(reason, field string, present, null bool) ChatShapeDiagnostic {
	d := shapeDiag(reason)
	d.Field, d.FieldPresent, d.FieldNull = field, present, null
	return d
}

// This table is synthetic: it exercises the validator's structural rejection
// reasons. It does not claim to reproduce a captured production frame.
func TestChatShapeDiagnosticsAreFiniteAndContentFree(t *testing.T) {
	validChoice := `{"index":0,"message":{"role":"assistant","content":""},"finish_reason":"stop"}`
	choice := func(reason, field string, present, null bool) ChatShapeDiagnostic {
		d := shapeField(reason, field, present, null)
		d.ChoiceIndex = 0
		return d
	}
	for _, tc := range []struct {
		name   string
		raw    string
		stream bool
		want   ChatShapeDiagnostic
	}{
		{"invalid-utf8", "\xff", false, shapeDiag(chatShapeReasonInvalidUTF8)},
		{"duplicate-key", `{"choices":[],"choices":[]}`, false, shapeDiag(chatShapeReasonDuplicateKey)},
		// The strict scanner also fails on malformed JSON, a second complete
		// value and its depth budget. Only a real duplicate may say duplicate_key.
		{"malformed-json", `{"choices":[`, false, shapeDiag(chatShapeReasonInvalidJSON)},
		{"trailing-json-value", `{"choices":[]}{"choices":[]}`, false, shapeDiag(chatShapeReasonInvalidJSON)},
		{"excessive-depth", strings.Repeat(`{"x":`, jsonstrict.MaxDepth+1) + `1` + strings.Repeat(`}`, jsonstrict.MaxDepth+1), false, shapeDiag(chatShapeReasonJSONDepthExceeded)},
		{"top-not-object", `[]`, false, shapeDiag(chatShapeReasonTopNotObject)},
		{"error-field", `{"error":{"message":"secret"},"choices":[]}`, false, shapeField(chatShapeReasonErrorField, "error", true, false)},
		{"choices-missing", `{}`, false, shapeField(chatShapeReasonChoicesInvalid, "choices", false, false)},
		{"choices-null", `{"choices":null}`, false, shapeField(chatShapeReasonChoicesInvalid, "choices", true, true)},
		{"choices-count", `{"choices":[` + validChoice + `,` + validChoice + `]}`, false, shapeField(chatShapeReasonChoicesCount, "choices", true, false)},
		{"choice-not-object", `{"choices":[42]}`, false, shapeDiag(chatShapeReasonChoiceInvalid)},
		{"choice-index-invalid", `{"choices":[{"index":1,"message":{"role":"assistant","content":""},"finish_reason":"stop"}]}`, false, shapeField(chatShapeReasonChoiceIndexInvalid, "index", true, false)},
		{"message-not-object", `{"choices":[{"index":0,"message":null,"finish_reason":"stop"}]}`, false, choice(chatShapeReasonContainerInvalid, "message", true, true)},
		{"finish-reason-missing", `{"choices":[{"index":0,"message":{"role":"assistant","content":""}}]}`, false, choice(chatShapeReasonFinishReasonInvalid, "finish_reason", false, false)},
		{"role-missing", `{"choices":[{"index":0,"message":{"content":""},"finish_reason":"stop"}]}`, false, choice(chatShapeReasonRoleMissing, "role", false, false)},
		{"role-invalid", `{"choices":[{"index":0,"message":{"role":"user","content":""},"finish_reason":"stop"}]}`, false, choice(chatShapeReasonRoleInvalid, "role", true, false)},
		{"content-missing", `{"choices":[{"index":0,"message":{"role":"assistant"},"finish_reason":"stop"}]}`, false, choice(chatShapeReasonContentMissing, "content", false, false)},
		{"content-invalid", `{"choices":[{"index":0,"message":{"role":"assistant","content":42},"finish_reason":"stop"}]}`, false, choice(chatShapeReasonContentInvalid, "content", true, false)},
		{"tool-calls-invalid", `{"choices":[{"index":0,"message":{"role":"assistant","content":null,"tool_calls":{}},"finish_reason":"tool_calls"}]}`, false, choice(chatShapeReasonToolCallsInvalid, "tool_calls", true, false)},
		{"tool-call-not-object", `{"choices":[{"index":0,"message":{"role":"assistant","content":null,"tool_calls":[42]},"finish_reason":"tool_calls"}]}`, false, choice(chatShapeReasonToolCallInvalid, "", false, false)},
		{"tool-index-invalid", `{"choices":[{"index":0,"delta":{"tool_calls":[{"index":null,"id":"call-a","type":"function","function":{"name":"f","arguments":"{}"}}]}}]}`, true, choice(chatShapeReasonToolIndexInvalid, "index", true, true)},
		{"tool-id-invalid", `{"choices":[{"index":0,"message":{"role":"assistant","content":null,"tool_calls":[{"id":42,"type":"function","function":{"name":"f","arguments":"{}"}}]},"finish_reason":"tool_calls"}]}`, false, choice(chatShapeReasonToolFieldInvalid, "id", true, false)},
		{"tool-type-invalid", `{"choices":[{"index":0,"message":{"role":"assistant","content":null,"tool_calls":[{"id":"call-a","type":"other","function":{"name":"f","arguments":"{}"}}]},"finish_reason":"tool_calls"}]}`, false, choice(chatShapeReasonToolTypeInvalid, "type", true, false)},
		{"tool-function-invalid", `{"choices":[{"index":0,"message":{"role":"assistant","content":null,"tool_calls":[{"id":"call-a","type":"function","function":null}]},"finish_reason":"tool_calls"}]}`, false, choice(chatShapeReasonToolFunctionInvalid, "function", true, true)},
		{"tool-name-invalid", `{"choices":[{"index":0,"message":{"role":"assistant","content":null,"tool_calls":[{"id":"call-a","type":"function","function":{"name":42,"arguments":"{}"}}]},"finish_reason":"tool_calls"}]}`, false, choice(chatShapeReasonToolFunctionFieldInvalid, "name", true, false)},
		{"tool-arguments-invalid", `{"choices":[{"index":0,"message":{"role":"assistant","content":null,"tool_calls":[{"id":"call-a","type":"function","function":{"name":"f","arguments":[]}}]},"finish_reason":"tool_calls"}]}`, false, choice(chatShapeReasonToolFunctionFieldInvalid, "arguments", true, false)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := validateChatResponse([]byte(tc.raw), tc.stream)
			if !errors.Is(err, errChatShape) {
				t.Fatalf("rejection lost errChatShape identity: %v", err)
			}
			stage := chatShapeStageNonStream
			if tc.stream {
				stage = chatShapeStageStream
			}
			got := chatShapeDiagnosticOf(err, stage, false)
			if got == nil {
				t.Fatal("missing diagnostic")
			}
			want := tc.want
			want.Stage = stage
			if *got != want {
				t.Fatalf("diagnostic = %+v, want %+v", *got, want)
			}
		})
	}
}

func TestChatShapeDiagnosticStreamUsageAndFrameReasons(t *testing.T) {
	err := validateChatResponse([]byte(`{"choices":[]}`), true)
	got := chatShapeDiagnosticOf(err, chatShapeStageStream, true)
	want := shapeField(chatShapeReasonUsageInvalid, "usage", false, false)
	want.Stage, want.Committed = chatShapeStageStream, true
	if got == nil || *got != want {
		t.Fatalf("stream usage diagnostic = %+v", got)
	}
	frame := chatShapeDiagnosticOf(chatShapeRejected(chatShapeReasonFrameInvalidUTF8), chatShapeStageStream, false)
	if frame == nil || frame.Reason != chatShapeReasonFrameInvalidUTF8 || frame.Stage != chatShapeStageStream || frame.ChoiceIndex != -1 || frame.ToolIndex != -1 {
		t.Fatalf("frame diagnostic = %+v", frame)
	}
	restore := chatShapeDiagnosticOf(chatShapeRejected(chatShapeReasonPrivacyRestore), chatShapeStageNonStream, false)
	if restore == nil || restore.Reason != chatShapeReasonPrivacyRestore || restore.Field != "" {
		t.Fatalf("restore diagnostic = %+v", restore)
	}
}

func TestChatShapeDiagnosticToolIdentityBudget(t *testing.T) {
	state := newChatToolIdentityState()
	outcome := state.observeOutcome(0, chatToolIdentity{id: strings.Repeat("x", MaxSSEEventBytes), hasID: true})
	if outcome != chatToolIdentityBudget {
		t.Fatalf("outcome = %v, want budget", outcome)
	}
	got := chatShapeDiagnosticOf(chatToolIdentityRejected(outcome, 0, 0), chatShapeStageStream, false)
	want := ChatShapeDiagnostic{Reason: chatShapeReasonToolIdentityBudget, Stage: chatShapeStageStream, ChoiceIndex: 0, ToolIndex: 0}
	if got == nil || *got != want {
		t.Fatalf("budget diagnostic = %+v, want %+v", got, want)
	}
}

func TestChatShapeDiagnosticDoesNotRetainInputValues(t *testing.T) {
	cases := []string{
		`{"error":{"message":"TOP_SENTINEL"},"choices":[]}`,
		`{"choices":[{"index":0,"message":{"role":"assistant","content":null,"tool_calls":[{"id":42}]},"finish_reason":"tool_calls"}]}`,
		`{"choices":[{"index":0,"message":{"role":"assistant","content":null,"tool_calls":[{"id":"ID_SENTINEL","type":"function","function":{"name":42,"arguments":"ARG_SENTINEL"}}]},"finish_reason":"tool_calls"}]}`,
		// Strict-scanner failures must not copy the decoder's message either.
		`{"choices":[{"LEAK_SENTINEL":`,
		`{"choices":[]}{"LEAK_SENTINEL":1}`,
		`{"LEAK_SENTINEL":`,
	}
	for _, raw := range cases {
		err := validateChatResponse([]byte(raw), false)
		diag := chatShapeDiagnosticOf(err, chatShapeStageNonStream, false)
		if diag == nil {
			t.Fatalf("missing diagnostic for %s", raw)
		}
		blob, _ := json.Marshal(diag)
		for _, sentinel := range []string{"TOP_SENTINEL", "ID_SENTINEL", "ARG_SENTINEL", "LEAK_SENTINEL"} {
			if strings.Contains(string(blob), sentinel) || strings.Contains(err.Error(), sentinel) {
				t.Fatalf("diagnostic retained input sentinel %q: %s / %v", sentinel, blob, err)
			}
		}
	}
}

// The strict scanner returns its own fixed error values plus stdlib decoder
// errors. Every failure is attributed to one of these enums, never to the
// scanner's message text, and every failure keeps errChatShape identity.
func TestChatShapeStrictJSONFailureReasonsAreFinite(t *testing.T) {
	overDeep := strings.Repeat(`{"x":`, jsonstrict.MaxDepth+1) + `1` + strings.Repeat(`}`, jsonstrict.MaxDepth+1)
	allowed := map[string]bool{
		chatShapeReasonInvalidJSON:       true,
		chatShapeReasonDuplicateKey:      true,
		chatShapeReasonJSONDepthExceeded: true,
	}
	for _, raw := range []string{`{`, `{"choices":[]}{"choices":[]}`, `{"choices":[]} x`, overDeep, ``, `   `} {
		err := validateChatResponse([]byte(raw), false)
		if !errors.Is(err, errChatShape) {
			t.Fatalf("%q lost errChatShape identity: %v", raw, err)
		}
		diag := chatShapeDiagnosticOf(err, chatShapeStageNonStream, false)
		if diag == nil || !allowed[diag.Reason] {
			t.Fatalf("%q attributed to %+v, want one finite reason", raw, diag)
		}
		for _, scannerText := range []string{"EOF", "after the first value", "maximum nesting depth", "structural scan budget", "duplicate JSON object key"} {
			if strings.Contains(diag.Reason, scannerText) || strings.Contains(err.Error(), scannerText) {
				t.Fatalf("%q reflected scanner text %q: %v / %+v", raw, scannerText, err, diag)
			}
		}
	}
}
