package gateway

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http/httptest"
	"testing"
	"time"

	"sluice/internal/protocol"
	"sluice/internal/usage"
)

// Delay the tail only after the first text has been delivered, so a short window
// or incomplete usage cannot mask a shape-classification failure.
type answerTPSReviewTail struct {
	io.Reader
	delayed bool
}

func (r *answerTPSReviewTail) Read(p []byte) (int, error) {
	if !r.delayed {
		r.delayed = true
		time.Sleep(210 * time.Millisecond)
	}
	return r.Reader.Read(p)
}

func answerTPSReviewRelay(t *testing.T, id, client protocol.ID, first, tail []byte, eligible bool) (RelayResult, *httptest.ResponseRecorder) {
	t.Helper()
	resp := sseResponse(nil)
	resp.Body = io.NopCloser(io.MultiReader(bytes.NewReader(first), &answerTPSReviewTail{Reader: bytes.NewReader(tail)}))
	rec := httptest.NewRecorder()
	result, err := Relay(context.Background(), rec, resp, RelayOptions{
		RequestID: testRequestID, ProviderID: "a", ExpectedStream: true, ClientProtocol: client, UpstreamProtocol: id,
	})
	if err != nil || result.TerminalState != TerminalCompleted {
		t.Fatalf("relay: %+v %v", result, err)
	}
	if result.FirstTextAt == nil || result.FirstSemanticAt == nil || result.FinishedAt.Sub(*result.FirstTextAt) < 200*time.Millisecond {
		t.Fatalf("fixture lacks an otherwise eligible delivery window: %+v", result)
	}
	if result.Usage == nil || result.Usage.State != usage.UsageComplete || result.Usage.Usage.OutputTokens == nil ||
		*result.Usage.Usage.OutputTokens != 10 || result.Usage.Usage.ReasoningTokens == nil || *result.Usage.Usage.ReasoningTokens != 0 {
		t.Fatalf("fixture lacks complete same-report usage with explicit reasoning zero: %+v", result.Usage)
	}
	if eligible {
		requireAnswerWindow(t, result)
		if *result.AnswerGenerationMS < 200 {
			t.Fatalf("window=%d", *result.AnswerGenerationMS)
		}
	} else {
		requireNoAnswerWindow(t, result, "raw output is not a provable single text answer")
	}
	return result, rec
}

func TestAnswerTPSReviewFixChatRawOutput(t *testing.T) {
	for _, tc := range []struct {
		name, extra, later string
		eligible           bool
	}{
		{"plain text", "", "", true},
		{"null extras", `,"audio":null,"function_call":null,"tool_calls":[]`, "", true},
		{"audio with text", `,"audio":{"data":"synthetic"}`, "", false},
		{"empty audio envelope", `,"audio":{}`, "", false},
		{"legacy function with text", `,"function_call":{"name":"lookup","arguments":"{}"}`, "", false},
		{"empty legacy function", `,"function_call":{}`, "", false},
		{"audio after text", "", `{"audio":{}}`, false},
		{"legacy function after text", "", `{"function_call":{}}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			first := answerSSEFrame(`{"choices":[{"index":0,"delta":{"content":"answer"` + tc.extra + `}}]}`)
			tail := answerChatWire(answerSSEFrame(`{"choices":[],"usage":{"prompt_tokens":4,"prompt_tokens_details":{"cached_tokens":0},"completion_tokens":10,"completion_tokens_details":{"reasoning_tokens":0}}}`), answerDONE())
			if tc.later != "" {
				tail = answerChatWire(answerSSEFrame(`{"choices":[{"index":0,"delta":`+tc.later+`}]}`), tail)
			}
			_, rec := answerTPSReviewRelay(t, protocol.OpenAIChat, protocol.OpenAIChat, first, tail, tc.eligible)
			if !bytes.Equal(rec.Body.Bytes(), answerChatWire(first, tail)) {
				t.Fatal("classification changed the forwarded Chat bytes")
			}
		})
	}
}

func TestAnswerTPSReviewFixResponsesRawOutput(t *testing.T) {
	const message = `{"type":"message","id":"msg_1","role":"assistant","content":[{"type":"output_text","text":"answer","annotations":[]}]}`
	const reasoning = `{"type":"reasoning","id":"rs_1","summary":[{"type":"summary_text","text":"think"}]}`
	for _, tc := range []struct {
		name, extra string
		eligible    bool
	}{
		{"reasoning and single message", "", true},
		{"image generation only in completed output", `,{"type":"image_generation_call","id":"img_1","result":"synthetic"}`, false},
		{"unknown completed output type", `,{"type":"future_output","id":"unknown_1"}`, false},
		{"empty function only in completed output", `,{"type":"function_call","id":"fc_1","name":"lookup","arguments":""}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			first := answerChatWire(
				answerSSEFrame(`{"type":"response.created","response":{"id":"resp_1","model":"vendor/answer"}}`),
				answerSSEFrame(`{"type":"response.reasoning_summary_text.delta","item_id":"rs_1","output_index":0,"summary_index":0,"delta":"think"}`),
				answerSSEFrame(`{"type":"response.output_text.delta","item_id":"msg_1","output_index":1,"content_index":0,"delta":"answer"}`),
			)
			tail := answerSSEFrame(`{"type":"response.completed","response":{"id":"resp_1","status":"completed","output":[` + reasoning + `,` + message + tc.extra + `],"usage":{"input_tokens":4,"input_tokens_details":{"cached_tokens":0},"output_tokens":10,"output_tokens_details":{"reasoning_tokens":0}}}}`)
			_, rec := answerTPSReviewRelay(t, protocol.OpenAIResponses, protocol.OpenAIChat, first, tail, tc.eligible)
			if !bytes.Contains(rec.Body.Bytes(), []byte("answer")) || !bytes.Contains(rec.Body.Bytes(), []byte("[DONE]")) {
				t.Fatal("classification changed normal text conversion/completion")
			}
		})
	}
	// These shapes can be rejected by the decoder too; isolate the raw guard so
	// that decoder validation cannot accidentally stand in for classification.
	for _, item := range []string{
		`{"type":"message","content":[{"type":"output_audio","data":"synthetic"}]}`,
		`{"type":"message","content":[{"type":"future_part","text":"answer"}]}`,
		`{"type":"reasoning","summary":[{"type":"image","text":"synthetic"}]}`,
	} {
		raw := []byte(`{"type":"response.completed","response":{"output":[` + item + `]}}`)
		if !nativeDroppedToolFrame(protocol.OpenAIResponses, raw) {
			t.Errorf("raw non-text output was not disqualified: %s", item)
		}
	}
}

func TestAnswerTPSReviewFixNativeBranchIdentity(t *testing.T) {
	for _, id := range []protocol.ID{protocol.OpenAIChat, protocol.Gemini} {
		for _, tc := range []struct {
			name, firstIndex, secondIndex string
			eligible                      bool
		}{
			{"same zero", `"index":0,`, `"index":0,`, true},
			{"same nonzero", `"index":1,`, `"index":1,`, true},
			{"switch zero to one", `"index":0,`, `"index":1,`, false},
			{"omitted single branch", "", "", true},
			{"zero then omitted", `"index":0,`, "", true},
			{"nonzero then omitted is ambiguous", `"index":1,`, "", false},
			{"null identity is unknown", `"index":null,`, `"index":null,`, false},
		} {
			t.Run(string(id)+"/"+tc.name, func(t *testing.T) {
				var first, tail []byte
				client := protocol.OpenAIChat
				if id == protocol.OpenAIChat {
					client = protocol.AnthropicMessages // Force native Chat decoding, not raw Chat relay.
					first = answerSSEFrame(`{"choices":[{` + tc.firstIndex + `"delta":{"content":"answer"}}]}`)
					tail = answerChatWire(
						answerSSEFrame(`{"choices":[{`+tc.secondIndex+`"delta":{"content":"!"}}]}`),
						answerSSEFrame(`{"choices":[{`+tc.secondIndex+`"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":4,"prompt_tokens_details":{"cached_tokens":0},"completion_tokens":10,"completion_tokens_details":{"reasoning_tokens":0}}}`), answerDONE())
				} else {
					first = answerSSEFrame(`{"candidates":[{` + tc.firstIndex + `"content":{"role":"model","parts":[{"text":"answer"}]}}]}`)
					tail = answerSSEFrame(`{"candidates":[{` + tc.secondIndex + `"content":{"role":"model","parts":[{"text":"!"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":4,"cachedContentTokenCount":0,"candidatesTokenCount":10,"thoughtsTokenCount":0}}`)
				}
				answerTPSReviewRelay(t, id, client, first, tail, tc.eligible)
			})
		}
	}
	for _, id := range []protocol.ID{protocol.OpenAIChat, protocol.Gemini} {
		key := "choices"
		if id == protocol.Gemini {
			key = "candidates"
		}
		for _, index := range []string{`"bad"`, `-1`, `0.5`, `9223372036854775808`} {
			raw := []byte(fmt.Sprintf(`{"%s":[{"index":%s}]}`, key, index))
			if got := nativeAnswerBranch(id, raw); got != -1 {
				t.Errorf("%s invalid branch %s became %d", id, index, got)
			}
		}
	}
}
