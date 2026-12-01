package protocol

import (
	"errors"
	"testing"
)

func TestResponsesCodecRejectsForeignStreamThinking(t *testing.T) {
	decoder, err := NewDecoder(Gemini)
	if err != nil {
		t.Fatal(err)
	}
	frames, err := decoder.Feed([]byte("data: {\"candidates\":[{\"index\":0,\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"private thought\",\"thought\":true}]},\"finishReason\":\"STOP\"}]}\n\n"))
	if err != nil {
		t.Fatal(err)
	}
	encoder, err := NewEncoder(OpenAIResponses)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, frame := range frames {
		for _, event := range frame.Events {
			out, err := encoder.Encode(event)
			if event.Kind != EventThinking {
				if err != nil {
					t.Fatal(err)
				}
				continue
			}
			found = true
			var protocolErr *Error
			if !errors.As(err, &protocolErr) || protocolErr.Code != CodeUnsupported || len(out) != 0 {
				t.Fatalf("foreign thinking must fail, not disappear: out=%q err=%v", out, err)
			}
			return
		}
	}
	if !found {
		t.Fatal("real Gemini decoder produced no thinking event")
	}
}
