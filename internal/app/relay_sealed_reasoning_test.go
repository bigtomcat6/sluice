package app

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"sluice/internal/protocol"
)

// A third-party Responses relay seals reasoning like the official API does, but
// nothing can carry that seal back to it. The answer must still reach a client
// that cannot represent sealed content.
func TestRelaySealedReasoningReachesOtherProtocols(t *testing.T) {
	const opaque = "SYNTH_RELAY_SEAL"
	const reasoning = `{"type":"reasoning","id":"rs_relay","summary":[],"content":[],"encrypted_content":"` + opaque + `"}`
	const summarized = `{"type":"reasoning","id":"rs_relay","summary":[{"type":"summary_text","text":"synthetic-summary"}],"encrypted_content":"` + opaque + `"}`
	const message = `{"type":"message","id":"msg_relay","role":"assistant","status":"completed","content":[{"type":"output_text","text":"synthetic-answer","annotations":[]}]}`
	const call = `{"type":"function_call","id":"fc_relay","call_id":"call_relay","name":"look","arguments":"{}","status":"completed"}`
	// Zero reasoning tokens on an unlisted model: the sealed item alone must
	// count as thinking, or the third turn is refused.
	const usage = `"usage":{"input_tokens":5,"output_tokens":6,"output_tokens_details":{"reasoning_tokens":0}}`
	completed := func(items string) string {
		return `{"id":"resp_relay","object":"response","model":"vendor/large","status":"completed","output":[` + items + `],` + usage + `}`
	}
	sse := func(items ...string) string {
		var out strings.Builder
		frame := func(body string) { out.WriteString("data: " + body + "\n\n") }
		frame(`{"type":"response.created","response":{"id":"resp_relay","object":"response","model":"vendor/large","status":"in_progress","output":[]}}`)
		for i, item := range items {
			index := string(rune('0' + i))
			switch {
			case strings.Contains(item, `"type":"reasoning"`):
				// A started item carries no summary text yet.
				frame(`{"type":"response.output_item.added","output_index":` + index + `,"item":` + reasoning + `}`)
				if strings.Contains(item, "synthetic-summary") {
					frame(`{"type":"response.reasoning_summary_text.delta","item_id":"rs_relay","output_index":` + index + `,"summary_index":0,"delta":"synthetic-summary"}`)
				}
			case strings.Contains(item, `"type":"message"`):
				frame(`{"type":"response.output_item.added","output_index":` + index + `,"item":{"type":"message","id":"msg_relay","role":"assistant","content":[]}}`)
				frame(`{"type":"response.output_text.delta","item_id":"msg_relay","output_index":` + index + `,"content_index":0,"delta":"synthetic-answer"}`)
			default:
				frame(`{"type":"response.output_item.added","output_index":` + index + `,"item":{"type":"function_call","id":"fc_relay","call_id":"call_relay","name":"look","arguments":""}}`)
				frame(`{"type":"response.function_call_arguments.delta","item_id":"fc_relay","output_index":` + index + `,"delta":"{}"}`)
			}
			frame(`{"type":"response.output_item.done","output_index":` + index + `,"item":` + item + `}`)
		}
		frame(`{"type":"response.completed","response":` + completed(strings.Join(items, ",")) + `}`)
		return out.String()
	}
	for _, tc := range []struct {
		name  string
		items []string
		want  string
	}{
		{"answer", []string{reasoning, message}, "synthetic-answer"},
		{"tool call", []string{reasoning, call}, "call_relay"},
		{"summary", []string{summarized, message}, "synthetic-summary"},
	} {
		for _, stream := range []bool{false, true} {
			name := tc.name + "/non-stream"
			flag := "false"
			if stream {
				name, flag = tc.name+"/stream", "true"
			}
			t.Run(name, func(t *testing.T) {
				d, _ := thinkingLegacyDispatcher(t, 1, []thinkingTarget{{id: "relay-a", baseURL: "https://relay-a.example/v1", upstream: "channel/vendor-large", protocol: protocol.OpenAIResponses}},
					hotRoundTripFunc(func(r *http.Request) (*http.Response, error) {
						if _, err := io.ReadAll(r.Body); err != nil {
							return nil, err
						}
						if !stream {
							return hotResponse(http.StatusOK, completed(strings.Join(tc.items, ","))), nil
						}
						resp := hotResponse(http.StatusOK, sse(tc.items...))
						resp.Header.Set("Content-Type", "text/event-stream")
						return resp, nil
					}))
				d.reasoningCarry = testReasoningCarryStore(t)
				for turn := 1; turn <= 3; turn++ {
					w, err := thinkingDispatch(d, "relay-seal", `{"model":"build","stream":`+flag+`,"reasoning_effort":"high","messages":[{"role":"user","content":"synthetic"}],"tools":[{"type":"function","function":{"name":"look","parameters":{"type":"object"}}}]}`)
					if err != nil || w.Code != http.StatusOK || !strings.Contains(w.Body.String(), tc.want) {
						t.Fatalf("turn %d: status=%d err=%v body=%s", turn, w.Code, err, w.Body)
					}
					if strings.Contains(w.Body.String(), opaque) || strings.Contains(w.Body.String(), `"error"`) {
						t.Fatalf("client received the seal or an error: %s", w.Body)
					}
					waitCompletionIdle(t, d.queue)
				}
			})
		}
	}
}
