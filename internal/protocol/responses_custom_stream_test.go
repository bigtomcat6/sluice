package protocol

import (
	"errors"
	"strings"
	"testing"
)

// TestResponsesStreamCustomToolUsesCustomItemsAndInputEvents pins the Chat
// function lane for a Responses custom tool: item/tool input events, never
// function_call_arguments, while text and reasoning still emit per frame.
func TestResponsesStreamCustomToolUsesCustomItemsAndInputEvents(t *testing.T) {
	encoder, err := NewEncoder(OpenAIResponses)
	if err != nil {
		t.Fatal(err)
	}
	encode := func(events ...Event) string {
		var out strings.Builder
		for _, event := range events {
			frame, err := encoder.Encode(event)
			if err != nil {
				t.Fatalf("encode %+v: %v", event, err)
			}
			out.Write(frame)
		}
		return out.String()
	}
	text := encode(Event{Kind: EventStart, ID: "resp_custom", Model: "wire"}, Event{Kind: EventText, ItemIndex: 0, Text: "answer"})
	if !strings.Contains(text, "response.output_text.delta") || !strings.Contains(text, "answer") {
		t.Fatalf("text delta = %s", text)
	}
	reasoning := encode(Event{Kind: EventThinking, ItemIndex: 1, Text: "reason"})
	if !strings.Contains(reasoning, "response.reasoning_summary_text.delta") || !strings.Contains(reasoning, "reason") {
		t.Fatalf("reasoning delta = %s", reasoning)
	}
	tool := encode(Event{
		Kind:      EventToolStart,
		Index:     0,
		ID:        "call_custom",
		Name:      "synthetic_custom",
		Custom:    true,
		Namespace: "synthetic_namespace",
	})
	if !strings.Contains(tool, `"type":"custom_tool_call"`) ||
		strings.Contains(tool, `"arguments"`) ||
		strings.Contains(tool, "function_call_arguments") {
		t.Fatalf("custom item added = %s", tool)
	}
	if _, err := encoder.Encode(Event{Kind: EventToolArgs, Index: 0, Text: `{"input":"free form"}`}); err != nil {
		t.Fatalf("custom arguments: %v", err)
	}
	if _, err := encoder.Encode(Event{Kind: EventFinish, Finish: FinishToolCalls}); err != nil {
		t.Fatalf("finish: %v", err)
	}
	end, err := encoder.End()
	if err != nil {
		t.Fatalf("end: %v", err)
	}
	joined := string(end)
	if !strings.Contains(joined, "response.custom_tool_call_input.delta") ||
		!strings.Contains(joined, "response.custom_tool_call_input.done") ||
		!strings.Contains(joined, `"input":"free form"`) ||
		strings.Contains(joined, "function_call_arguments") {
		t.Fatalf("custom close = %s", joined)
	}
	if !strings.Contains(joined, `"type":"custom_tool_call"`) ||
		!strings.Contains(joined, `"name":"synthetic_custom"`) ||
		!strings.Contains(joined, `"namespace":"synthetic_namespace"`) {
		t.Fatalf("custom terminal item = %s", joined)
	}
}

func TestResponsesStreamCustomToolRejectsMalformedInput(t *testing.T) {
	for _, arguments := range []string{"not json", `{}`, `{"input":1}`, `{"other":"x"}`, `{"INPUT":"x"}`} {
		encoder, err := NewEncoder(OpenAIResponses)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := encoder.Encode(Event{Kind: EventStart, ID: "resp_custom", Model: "wire"}); err != nil {
			t.Fatal(err)
		}
		if _, err := encoder.Encode(Event{Kind: EventToolStart, Index: 0, ID: "call_custom", Name: "synthetic_custom", Custom: true}); err != nil {
			t.Fatal(err)
		}
		if _, err := encoder.Encode(Event{Kind: EventToolArgs, Index: 0, Text: arguments}); err != nil {
			t.Fatal(err)
		}
		if _, err := encoder.Encode(Event{Kind: EventFinish, Finish: FinishToolCalls}); err != nil {
			t.Fatal(err)
		}
		if _, err := encoder.End(); err == nil {
			t.Fatalf("malformed custom arguments %q were accepted", arguments)
		}
	}
}

func TestResponsesStreamCustomToolRequiresExactLowercaseInput(t *testing.T) {
	for _, tc := range []struct {
		arguments string
		ok        bool
		input     string
	}{
		{arguments: `{"input":"exact"}`, ok: true, input: "exact"},
		{arguments: `{"input":""}`, ok: true, input: ""},
		{arguments: `{"input":null}`, ok: false},
		{arguments: `{"INPUT":"upper"}`, ok: false},
		{arguments: `{"INPUT":"wrong","input":"right"}`, ok: true, input: "right"},
	} {
		t.Run(tc.arguments, func(t *testing.T) {
			encoder, err := NewEncoder(OpenAIResponses)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := encoder.Encode(Event{Kind: EventStart, ID: "resp_custom", Model: "wire"}); err != nil {
				t.Fatal(err)
			}
			if _, err := encoder.Encode(Event{Kind: EventToolStart, Index: 0, ID: "call_custom", Name: "synthetic_custom", Custom: true}); err != nil {
				t.Fatal(err)
			}
			if _, err := encoder.Encode(Event{Kind: EventToolArgs, Index: 0, Text: tc.arguments}); err != nil {
				t.Fatal(err)
			}
			if _, err := encoder.Encode(Event{Kind: EventFinish, Finish: FinishToolCalls}); err != nil {
				t.Fatal(err)
			}
			end, err := encoder.End()
			if tc.ok {
				if err != nil || !strings.Contains(string(end), `"input":"`+tc.input+`"`) {
					t.Fatalf("exact input %q: err=%v frames=%s", tc.input, err, end)
				}
			} else {
				var protocolErr *Error
				if !errors.As(err, &protocolErr) || protocolErr.Code != CodeStreamProtocol || len(end) != 0 {
					t.Fatalf("invalid input %q: err=%v frames=%s", tc.arguments, err, end)
				}
			}
		})
	}
}

func TestResponsesStreamOversizedFunctionTerminalKeepsLegacySilentEOF(t *testing.T) {
	encoder, err := NewEncoder(OpenAIResponses)
	if err != nil {
		t.Fatal(err)
	}
	fragment := strings.Repeat("a", maxFrameBytes/2)
	for _, event := range []Event{
		{Kind: EventStart, ID: "resp_fn", Model: "wire"},
		{Kind: EventToolStart, ID: "call_fn", Name: "tool_1"},
		{Kind: EventToolArgs, Text: fragment},
		{Kind: EventToolArgs, Text: fragment},
		{Kind: EventFinish, Finish: FinishToolCalls},
	} {
		if _, err := encoder.Encode(event); err != nil {
			t.Fatalf("encode %v: %v", event.Kind, err)
		}
	}
	end, err := encoder.End()
	var protocolErr *Error
	if !errors.As(err, &protocolErr) || protocolErr.Code != CodeFrameTooLarge || len(end) != 0 {
		t.Fatalf("oversized function terminal: err=%v, bytes=%d", err, len(end))
	}
	if out := encoder.Fail(ErrorInfo{Type: "frame_too_large", Message: "oversized"}); len(out) != 0 {
		t.Fatalf("legacy failed terminal wrote extra bytes: %s", out)
	}
}

func TestResponsesStreamCustomToolSurvivesInterleavedTextAndReasoning(t *testing.T) {
	encoder, err := NewEncoder(OpenAIResponses)
	if err != nil {
		t.Fatal(err)
	}
	encode := func(event Event) string {
		out, err := encoder.Encode(event)
		if err != nil {
			t.Fatalf("encode %+v: %v", event, err)
		}
		return string(out)
	}
	_ = encode(Event{Kind: EventStart, ID: "resp_custom", Model: "wire"})
	_ = encode(Event{Kind: EventToolStart, Index: 0, ID: "call_custom", Name: "synthetic_custom", Custom: true})
	_ = encode(Event{Kind: EventToolArgs, Index: 0, Text: `{"input":"free `})
	text := encode(Event{Kind: EventText, ItemIndex: 0, Text: "interleaved text"})
	if !strings.Contains(text, "response.output_text.delta") || !strings.Contains(text, "interleaved text") {
		t.Fatalf("text after custom start = %s", text)
	}
	reasoning := encode(Event{Kind: EventThinking, ItemIndex: 1, Text: "interleaved reasoning"})
	if !strings.Contains(reasoning, "response.reasoning_summary_text.delta") || !strings.Contains(reasoning, "interleaved reasoning") {
		t.Fatalf("reasoning after custom start = %s", reasoning)
	}
	_ = encode(Event{Kind: EventToolArgs, Index: 0, Text: `form"}`})
	_ = encode(Event{Kind: EventFinish, Finish: FinishToolCalls})
	end, err := encoder.End()
	if err != nil {
		t.Fatalf("interleaved custom completion: %v", err)
	}
	joined := string(end)
	if !strings.Contains(joined, `"type":"custom_tool_call"`) ||
		!strings.Contains(joined, `"input":"free form"`) ||
		strings.Contains(joined, "function_call_arguments") ||
		!strings.Contains(joined, "response.completed") {
		t.Fatalf("interleaved custom terminal = %s", joined)
	}
}
