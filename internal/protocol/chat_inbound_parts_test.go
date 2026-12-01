package protocol

import (
	"errors"
	"strings"
	"testing"
)

// inboundChatEvents feeds one synthetic wire stream to the Chat decoder and
// returns every decoded event. It never synthesizes a terminal.
func inboundChatEvents(t *testing.T, wire string) ([]Event, error) {
	t.Helper()
	decoder, err := NewDecoder(OpenAIChat)
	if err != nil {
		t.Fatalf("new Chat decoder: %v", err)
	}
	frames, err := decoder.Feed([]byte(wire))
	if err != nil {
		return nil, err
	}
	var events []Event
	for _, frame := range frames {
		events = append(events, frame.Events...)
	}
	return events, nil
}

func inboundChatStreamFrame(t *testing.T, first bool, delta, finish string) string {
	t.Helper()
	prefix := `{"choices":[{"index":0,"delta":` + delta + `,"finish_reason":` + finish + `}]`
	if first {
		prefix = `{"id":"chunk","model":"wire","choices":[{"index":0,"delta":` + delta + `,"finish_reason":` + finish + `}]`
	}
	return "data: " + prefix + "}\n\n"
}

func TestChatInboundContentPartsNonStream(t *testing.T) {
	t.Run("joins parts in order without separators", func(t *testing.T) {
		body := []byte(`{"model":"wire","choices":[{"index":0,"message":{"role":"assistant","content":[` +
			`{"type":"thinking","thinking":[{"type":"text","text":"plan "},{"type":"text","text":"carefully"}]},` +
			`{"type":"text","text":"answer "},{"type":"text","text":"now"}]},"finish_reason":"stop"}]}`)
		resp, _, err := DecodeResponse(OpenAIChat, body, ResponseOptions{Strict: true})
		if err != nil {
			t.Fatalf("decode response: %v", err)
		}
		if len(resp.Parts) != 2 {
			t.Fatalf("parts = %+v, want thinking then text", resp.Parts)
		}
		if resp.Parts[0].Kind != PartThinking || resp.Parts[0].Text != "plan carefully" {
			t.Fatalf("thinking part = %+v", resp.Parts[0])
		}
		if resp.Parts[1].Kind != PartText || resp.Parts[1].Text != "answer now" {
			t.Fatalf("text part = %+v", resp.Parts[1])
		}
	})

	t.Run("plain string thinking is joined", func(t *testing.T) {
		body := []byte(`{"model":"wire","choices":[{"index":0,"message":{"role":"assistant","content":[` +
			`{"type":"thinking","thinking":"plan "},{"type":"text","text":"answer"}]},"finish_reason":"stop"}]}`)
		resp, _, err := DecodeResponse(OpenAIChat, body, ResponseOptions{Strict: true})
		if err != nil {
			t.Fatalf("decode response: %v", err)
		}
		if len(resp.Parts) != 2 || resp.Parts[0].Kind != PartThinking || resp.Parts[0].Text != "plan " || resp.Parts[1].Text != "answer" {
			t.Fatalf("parts = %+v, want the string thinking then text", resp.Parts)
		}
	})

	t.Run("repeated parts are not deduplicated", func(t *testing.T) {
		body := []byte(`{"model":"wire","choices":[{"index":0,"message":{"role":"assistant","content":[` +
			`{"type":"thinking","thinking":[{"type":"text","text":"t"},{"type":"text","text":"t"}]},` +
			`{"type":"text","text":"x"},{"type":"text","text":"x"}]},"finish_reason":"stop"}]}`)
		resp, _, err := DecodeResponse(OpenAIChat, body, ResponseOptions{Strict: true})
		if err != nil {
			t.Fatalf("decode response: %v", err)
		}
		if len(resp.Parts) != 2 || resp.Parts[0].Text != "tt" || resp.Parts[1].Text != "xx" {
			t.Fatalf("repeated parts changed: %+v", resp.Parts)
		}
	})

	t.Run("official thinking metadata is dropped", func(t *testing.T) {
		body := []byte(`{"model":"wire","choices":[{"index":0,"message":{"role":"assistant","content":[` +
			`{"type":"thinking","closed":true,"signature":"synthetic-signature","thinking":[{"type":"text","text":"plan"}]},` +
			`{"type":"text","text":"answer"}]},"finish_reason":"stop"}]}`)
		resp, _, err := DecodeResponse(OpenAIChat, body, ResponseOptions{Strict: true})
		if err != nil {
			t.Fatalf("decode response: %v", err)
		}
		if len(resp.Parts) != 2 || resp.Parts[0].Kind != PartThinking || resp.Parts[0].Text != "plan" || resp.Parts[0].Signature != "" {
			t.Fatalf("metadata was not dropped: %+v", resp.Parts)
		}
	})

	for _, tc := range []struct {
		name    string
		message string
		want    []string
	}{
		{
			name:    "equal existing reasoning is emitted once",
			message: `{"role":"assistant","reasoning_content":"thought","content":[{"type":"thinking","thinking":[{"type":"text","text":"thought"}]},{"type":"text","text":"answer"}]}`,
			want:    []string{"thinking:thought", "text:answer"},
		},
		{
			name:    "null existing reasoning contributes nothing",
			message: `{"role":"assistant","reasoning_content":null,"content":[{"type":"thinking","thinking":[{"type":"text","text":"thought"}]},{"type":"text","text":"answer"}]}`,
			want:    []string{"thinking:thought", "text:answer"},
		},
		{
			name:    "empty existing reasoning is filled",
			message: `{"role":"assistant","reasoning_content":"","content":[{"type":"thinking","thinking":"thought"}]}`,
			want:    []string{"thinking:thought"},
		},
		{
			name:    "null canonical leaves the other reasoning field",
			message: `{"role":"assistant","reasoning_content":null,"reasoning":"thought","content":[{"type":"thinking","thinking":[{"type":"text","text":"thought"}]}]}`,
			want:    []string{"thinking:thought"},
		},
		{
			name:    "text-only parts leave reasoning alone",
			message: `{"role":"assistant","reasoning_content":"keep","content":[{"type":"text","text":"a"},{"type":"text","text":"b"}]}`,
			want:    []string{"thinking:keep", "text:ab"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := []byte(`{"model":"wire","choices":[{"index":0,"message":` + tc.message + `,"finish_reason":"stop"}]}`)
			resp, _, err := DecodeResponse(OpenAIChat, body, ResponseOptions{Strict: true})
			if err != nil {
				t.Fatalf("decode response: %v", err)
			}
			var got []string
			for _, part := range resp.Parts {
				switch part.Kind {
				case PartThinking:
					got = append(got, "thinking:"+part.Text)
				case PartText:
					got = append(got, "text:"+part.Text)
				}
			}
			if strings.Join(got, ",") != strings.Join(tc.want, ",") {
				t.Fatalf("parts = %v, want %v", got, tc.want)
			}
		})
	}

	for _, tc := range []struct {
		name     string
		body     string
		contains string
	}{
		{
			name:     "differing existing reasoning is a collision",
			body:     `{"model":"wire","choices":[{"index":0,"message":{"role":"assistant","reasoning_content":"different","content":[{"type":"thinking","thinking":[{"type":"text","text":"thought"}]}]},"finish_reason":"stop"}]}`,
			contains: "conflict",
		},
		{
			name:     "both reasoning fields keep the existing collision",
			body:     `{"model":"wire","choices":[{"index":0,"message":{"role":"assistant","reasoning_content":"same","reasoning":"same","content":[{"type":"thinking","thinking":[{"type":"text","text":"same"}]}]},"finish_reason":"stop"}]}`,
			contains: "two reasoning fields",
		},
		{
			name:     "non-string existing reasoning cannot be overwritten",
			body:     `{"model":"wire","choices":[{"index":0,"message":{"role":"assistant","reasoning_content":42,"content":[{"type":"thinking","thinking":[{"type":"text","text":"thought"}]}]},"finish_reason":"stop"}]}`,
			contains: "reasoning",
		},
		{
			name:     "unknown content part is rejected",
			body:     `{"model":"wire","choices":[{"index":0,"message":{"role":"assistant","content":[{"type":"image_url","image_url":{"url":"https://example.invalid/a.png"}}]},"finish_reason":"stop"}]}`,
			contains: "content part type",
		},
		{
			name:     "legacy refusal array still rejects unknown parts",
			body:     `{"choices":[{"index":0,"message":{"role":"assistant","content":[{"type":"refusal","refusal":"declined"},{"type":"unknown"}]},"finish_reason":"stop"}]}`,
			contains: "content part type",
		},
		{
			name:     "legacy refusal array still rejects malformed refusal parts",
			body:     `{"choices":[{"index":0,"message":{"role":"assistant","content":[{"type":"refusal","refusal":42}]},"finish_reason":"stop"}]}`,
			contains: "refusal part must be a string",
		},
		{
			name:     "malformed thinking part is rejected",
			body:     `{"model":"wire","choices":[{"index":0,"message":{"role":"assistant","content":[{"type":"thinking","thinking":[{"type":"text","text":42}]}]},"finish_reason":"stop"}]}`,
			contains: "thinking",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := DecodeResponse(OpenAIChat, []byte(tc.body), ResponseOptions{Strict: true})
			if err == nil {
				t.Fatal("response accepted")
			}
			if !strings.Contains(err.Error(), tc.contains) {
				t.Fatalf("error = %q, want %q", err, tc.contains)
			}
		})
	}
}

func TestChatInboundContentPartsCrossProtocol(t *testing.T) {
	body := []byte(`{"id":"chatcmpl-1","object":"chat.completion","model":"wire","choices":[{"index":0,` +
		`"message":{"role":"assistant","content":[` +
		`{"type":"thinking","thinking":[{"type":"text","text":"plan "},{"type":"text","text":"carefully"}]},` +
		`{"type":"text","text":"answer "},{"type":"text","text":"now"}]},"finish_reason":"stop"}],` +
		`"usage":{"prompt_tokens":3,"completion_tokens":4}}`)
	out, err := ConvertResponse(OpenAIChat, Ollama, body, ResponseOptions{Strict: true})
	if err != nil {
		t.Fatalf("convert response: %v", err)
	}
	resp, _, err := DecodeResponse(Ollama, out.Body, ResponseOptions{Strict: true})
	if err != nil {
		t.Fatalf("decode converted response: %v", err)
	}
	var thinking []string
	var text []string
	for _, part := range resp.Parts {
		switch part.Kind {
		case PartThinking:
			thinking = append(thinking, part.Text)
		case PartText:
			text = append(text, part.Text)
		}
	}
	if strings.Join(thinking, ",") != "plan carefully" || strings.Join(text, ",") != "answer now" {
		t.Fatalf("cross-protocol parts = thinking %v text %v, want joined parts", thinking, text)
	}
}

func TestChatInboundContentPartsStream(t *testing.T) {
	wire := inboundChatStreamFrame(t, true, `{"role":"assistant"}`, "null") +
		inboundChatStreamFrame(t, false, `{"content":[{"type":"thinking","thinking":[{"type":"text","text":"t1"}]}]}`, "null") +
		inboundChatStreamFrame(t, false, `{"content":[{"type":"thinking","thinking":[{"type":"text","text":"t2"}]},{"type":"text","text":"a"}]}`, "null") +
		inboundChatStreamFrame(t, false, `{"content":"b"}`, "null") +
		inboundChatStreamFrame(t, false, `{}`, `"stop"`) +
		"data: [DONE]\n\n"
	events, err := inboundChatEvents(t, wire)
	if err != nil {
		t.Fatalf("decode stream: %v", err)
	}
	var got []string
	for _, event := range events {
		switch event.Kind {
		case EventThinking:
			got = append(got, "thinking:"+event.Text)
		case EventText:
			got = append(got, "text:"+event.Text)
		}
	}
	want := []string{"thinking:t1", "thinking:t2", "text:a", "text:b"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("events = %v, want %v", got, want)
	}

	t.Run("equal existing reasoning is emitted once", func(t *testing.T) {
		events, err := inboundChatEvents(t, inboundChatStreamFrame(t, true, `{"reasoning":"thought","content":[{"type":"thinking","thinking":[{"type":"text","text":"thought"}]},{"type":"text","text":"answer"}]}`, "null"))
		if err != nil {
			t.Fatalf("decode stream: %v", err)
		}
		var got []string
		for _, event := range events {
			switch event.Kind {
			case EventThinking:
				got = append(got, "thinking:"+event.Text)
			case EventText:
				got = append(got, "text:"+event.Text)
			}
		}
		if strings.Join(got, ",") != "thinking:thought,text:answer" {
			t.Fatalf("events = %v", got)
		}
	})

	t.Run("text-only parts leave existing reasoning alone", func(t *testing.T) {
		events, err := inboundChatEvents(t, inboundChatStreamFrame(t, true, `{"reasoning":"keep","content":[{"type":"text","text":"a"},{"type":"text","text":"b"}]}`, "null"))
		if err != nil {
			t.Fatalf("decode stream: %v", err)
		}
		var got []string
		for _, event := range events {
			switch event.Kind {
			case EventThinking:
				got = append(got, "thinking:"+event.Text)
			case EventText:
				got = append(got, "text:"+event.Text)
			}
		}
		if strings.Join(got, ",") != "thinking:keep,text:ab" {
			t.Fatalf("events = %v", got)
		}
	})

	t.Run("successive equal deltas are not deduplicated", func(t *testing.T) {
		frame := inboundChatStreamFrame(t, true, `{"content":[{"type":"text","text":"x"}]}`, "null")
		events, err := inboundChatEvents(t, frame+inboundChatStreamFrame(t, false, `{"content":[{"type":"text","text":"x"}]}`, "null"))
		if err != nil {
			t.Fatalf("decode stream: %v", err)
		}
		var texts []string
		for _, event := range events {
			if event.Kind == EventText {
				texts = append(texts, event.Text)
			}
		}
		if strings.Join(texts, ",") != "x,x" {
			t.Fatalf("texts = %v, want both deltas", texts)
		}
	})

	for _, tc := range []struct {
		name string
		wire string
	}{
		{name: "differing existing reasoning is a collision", wire: inboundChatStreamFrame(t, true, `{"reasoning":"different","content":[{"type":"thinking","thinking":[{"type":"text","text":"thought"}]}]}`, "null")},
		{name: "both reasoning fields keep the existing collision", wire: inboundChatStreamFrame(t, true, `{"reasoning":"same","reasoning_content":"same","content":[{"type":"thinking","thinking":[{"type":"text","text":"same"}]}]}`, "null")},
		{name: "unknown content part is rejected", wire: inboundChatStreamFrame(t, true, `{"content":[{"type":"image_url","image_url":{"url":"https://example.invalid/a.png"}}]}`, "null")},
		{name: "thinking content after finish remains invalid", wire: inboundChatStreamFrame(t, true, `{}`, `"stop"`) + inboundChatStreamFrame(t, false, `{"content":[{"type":"thinking","thinking":"late"}]}`, "null")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := inboundChatEvents(t, tc.wire); err == nil {
				t.Fatal("stream chunk accepted")
			}
		})
	}
}

func TestChatInboundContentPartsStrictStreamWhitespace(t *testing.T) {
	valid := inboundChatStreamFrame(t, true, `{"content":[{"type":"text","text":"answer"}]}`, `"stop"`)
	payload := strings.TrimSuffix(strings.TrimPrefix(valid, "data: "), "\n\n")
	for _, tc := range []struct {
		name string
		wire string
	}{
		{name: "non-JSON whitespace around array frame", wire: "data: \u00a0" + payload + "\u00a0\n\n"},
		{name: "non-JSON whitespace is not a blank frame", wire: "data: \u00a0\n\n"},
		{name: "non-JSON whitespace around terminal", wire: valid + "data: \u00a0[DONE]\u00a0\n\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := inboundChatEvents(t, tc.wire)
			var protocolError *Error
			if !errors.As(err, &protocolError) || protocolError.Code != CodeStreamProtocol {
				t.Fatalf("expected strict stream protocol rejection, got %v", err)
			}
		})
	}
	if _, err := inboundChatEvents(t, "data: \t \n\ndata: \t"+payload+" \t\n\ndata: \t[DONE] \t\n\n"); err != nil {
		t.Fatalf("valid JSON whitespace rejected: %v", err)
	}
}

func TestChatInboundContentPartsDoesNotOverrideUpstreamError(t *testing.T) {
	for _, stream := range []bool{false, true} {
		field := "message"
		if stream {
			field = "delta"
		}
		body := `{"error":{"message":"synthetic error"},"choices":[{"index":0,"` + field + `":{"content":[{"type":"image_url"}]}}]}`
		var err error
		if stream {
			_, err = inboundChatEvents(t, "data: "+body+"\n\n")
		} else {
			_, _, err = DecodeResponse(OpenAIChat, []byte(body), ResponseOptions{Strict: true})
		}
		var protocolError *Error
		if !errors.As(err, &protocolError) || protocolError.Code != CodeUpstreamFailed {
			t.Fatalf("stream=%t: got %v, want upstream-declared failure", stream, err)
		}
	}
}
