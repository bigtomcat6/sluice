package app

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"sluice/internal/gateway"
)

// Actual Dispatcher -> fake RoundTrip -> Relay -> HTTP, not a restorer double.
func TestPrivacyTrialHTTPMultiToolFields(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(map[bool]string{false: "ordinary", true: "stream"}[stream], func(t *testing.T) {
			rt := &recordingTransport{}
			rt.set(func(request *http.Request, _ int) (*http.Response, error) {
				raw, err := io.ReadAll(request.Body)
				var sent struct {
					Messages []struct{ Content string } `json:"messages"`
				}
				if err != nil || json.Unmarshal(raw, &sent) != nil || len(sent.Messages) != 1 || request.Header.Get("Authorization") != "Bearer synthetic-key" {
					t.Fatal("trial_wire")
				}
				token := sent.Messages[0].Content
				if token == "synthetic-prompt" || !strings.HasPrefix(token, "{{") {
					t.Fatal("trial_unmasked")
				}
				args, _ := json.Marshal(map[string]string{"value": token})
				tools := []any{}
				for index := range 2 {
					tool := map[string]any{"id": "call-" + string(rune('0'+index)), "type": "function", "function": map[string]any{"name": "synthetic_tool", "arguments": string(args)}}
					if stream {
						tool["index"] = index
					}
					tools = append(tools, tool)
				}
				message := map[string]any{"role": "assistant", "content": token, "reasoning_content": token, "tool_calls": tools}
				field := "message"
				if stream {
					field = "delta"
				}
				encoded, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"index": 0, field: message, "finish_reason": "tool_calls"}}})
				wire := string(encoded)
				if stream {
					wire = "data: " + wire + "\n\ndata: [DONE]\n\n"
				}
				response := hotResponse(200, wire)
				if stream {
					response.Header.Set("Content-Type", "text/event-stream")
				}
				return response, nil
			})
			d, _, _, _ := hotHarness(t, seams{roundTrip: rt})
			privacyFixture(t, d, true, "")
			h := &dataHandler{dispatcher: d, limiter: gateway.NewLimiter(gateway.MaxConcurrentRequests)}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				h.serveChatContext(w, r, &hotRC, nil)
			}))
			defer server.Close()
			body := strings.TrimSuffix(string(hotBody), "}") + `,"n":1,"stream":` + map[bool]string{false: "false", true: "true"}[stream] + `}`
			request, _ := http.NewRequest("POST", server.URL, strings.NewReader(body))
			request.Header.Set("Content-Type", "application/json")
			request.Header.Set("X-Session-ID", "synthetic-session")
			response, err := server.Client().Do(request)
			if err != nil {
				t.Fatal("trial_http")
			}
			defer response.Body.Close()
			raw, err := io.ReadAll(response.Body)
			if err != nil || response.StatusCode != 200 || rt.callCount() != 1 {
				t.Fatal("trial_dispatch")
			}
			// Four fields must actually be restored (content, reasoning, two tools).
			if strings.Count(string(raw), "synthetic-prompt") != 4 || strings.Contains(string(raw), "{{") {
				t.Fatal("trial_restore_fields")
			}
			if stream && !strings.Contains(string(raw), "[DONE]") {
				t.Fatal("trial_terminal")
			}
			h.drain()
		})
	}
}
