package integration

// Real privacy delivery through the running Core. The privacy Service is
// enabled and revised through the authenticated control API, then every cell
// proves the uploaded native target contains a placeholder rather than the
// secret and that the client receives the restored original. Cross-frame,
// cross-slot, JSON escaping, expansion and journal facts are exercised on the
// same production path; no codec-only matrix stands in for this file.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"

	"sluice/internal/privacy"
	"sluice/internal/privacy/journal"
	"sluice/internal/protocol"
)

const (
	protocolPrivacySecretA = "sk-proj-Ab12_Cd34Ef56Gh78Ij90Kl12Mn34"
	protocolPrivacySecretB = "sk-proj-Qw12_Er34Ty56Ui78Op90As12Df34"
)

var protocolPlaceholderRE = regexp.MustCompile(`\{\{[A-Z][A-Z_]*_[a-z0-9]{16,}\}\}`)

func TestProtocolCorePrivacy(t *testing.T) {
	t.Run("text_and_tools_25_cells", func(t *testing.T) {
		// System One is a decision protocol: masking is not supported yet and
		// it never enters the conversation converter, so this restored-text
		// matrix stays at the original 25 conversation pairs.
		for _, inDesc := range protocolConversationDescriptors() {
			for _, outDesc := range protocolConversationDescriptors() {
				in, out := inDesc.ID, outDesc.ID
				t.Run(string(in)+"/"+string(out), func(t *testing.T) {
					f := newProtocolCore(t, in, out)
					protocolEnablePrivacy(t, f, nil)
					before := len(f.Upstream.Sends())

					// Text: the request carries the secret, upstream sees only a
					// placeholder, and a placeholder echo is restored downstream.
					setPrivacyEchoReply(t, f, out, "text echo ")
					body := protocolSetUserText(t, protocolTextRequest(in, false), "please handle "+protocolPrivacySecretA+" carefully")
					status, _, raw := f.SendClient(t, in, false, protocolSessionID, body)
					requireClientSuccess(t, status, raw)
					view := protocolResponseView(t, in, raw)
					requireText(t, view.Text, "text echo "+protocolPrivacySecretA)
					sends := f.Upstream.Sends()
					if len(sends) != before+1 {
						t.Fatalf("text sends=%d", len(sends)-before)
					}
					requireMaskedUpstream(t, sends[before].Body, protocolPrivacySecretA)

					// Tool result: the secret lives in a tool result, not the
					// prompt. A complete two-call history is uploaded.
					setPrivacyEchoReply(t, f, out, "tool echo ")
					calls := protocolPrivacyCalls()
					results := []wireResult{
						{Name: "read_file", Text: "tool result " + protocolPrivacySecretA},
						{Name: "list_dir", Text: "second result"},
					}
					status, _, raw = f.SendClient(t, in, false, protocolSessionID,
						protocolFollowupRequest(in, false, calls, results, in == protocol.Gemini))
					requireClientSuccess(t, status, raw)
					view = protocolResponseView(t, in, raw)
					requireText(t, view.Text, "tool echo "+protocolPrivacySecretA)
					sends = f.Upstream.Sends()
					if len(sends) != before+2 {
						t.Fatalf("tool sends=%d", len(sends)-before)
					}
					requireMaskedUpstream(t, sends[before+1].Body, protocolPrivacySecretA)
					if !bytes.Contains(sends[before+1].Body, []byte("second result")) {
						t.Fatalf("tool history lost unrelated result: %s", sends[before+1].Body)
					}
				})
			}
		}
	})

	t.Run("fragmented_placeholder_stream", func(t *testing.T) {
		f := newProtocolCore(t, protocol.OpenAIChat, protocol.OpenAIChat)
		protocolEnablePrivacy(t, f, nil)
		placeholder := make(chan string, 1)
		f.Upstream.SetReply(func(w http.ResponseWriter, _ *http.Request) {
			sends := f.Upstream.Sends()
			ph := protocolPlaceholderValue(sends[len(sends)-1].Body)
			if ph == "" {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			placeholder <- ph
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			flusher, _ := w.(http.Flusher)
			parts := []string{ph[:7], ph[7:19], ph[19:31], ph[31:]}
			_, _ = w.Write([]byte(`data: {"id":"chatcmpl-privacy","object":"chat.completion.chunk","created":1,"model":"wire-large","choices":[{"index":0,"delta":{"role":"assistant","content":""},"finish_reason":null}]}` + "\n\n"))
			for _, part := range parts {
				chunk := wireJSON(map[string]any{"choices": []any{map[string]any{"index": 0,
					"delta": map[string]any{"content": part}, "finish_reason": nil}}})
				_, _ = w.Write([]byte("data: " + string(chunk) + "\n\n"))
				if flusher != nil {
					flusher.Flush()
				}
			}
			_, _ = w.Write([]byte(`data: {"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}` + "\n\n"))
			_, _ = w.Write([]byte(`data: {"choices":[],"usage":{"prompt_tokens":2,"completion_tokens":2}}` + "\n\n"))
			_, _ = w.Write([]byte("data: [DONE]\n\n"))
		})
		body := protocolSetUserText(t, protocolTextRequest(protocol.OpenAIChat, true), "fragment "+protocolPrivacySecretA+" remains")
		status, _, raw := f.SendClient(t, protocol.OpenAIChat, true, protocolSessionID, body)
		requireClientSuccess(t, status, raw)
		view := protocolStreamView(t, protocol.OpenAIChat, raw)
		requireText(t, view.Text, protocolPrivacySecretA)
		if !view.Terminal {
			t.Fatalf("fragmented restore lost terminal: %s", raw)
		}
		select {
		case ph := <-placeholder:
			if ph == "" || strings.Contains(ph, protocolPrivacySecretA) {
				t.Fatal("placeholder fixture invalid")
			}
		default:
			t.Fatal("upstream did not observe a masked placeholder")
		}
	})

	t.Run("text_and_two_tool_slots_are_isolated", func(t *testing.T) {
		f := newProtocolCore(t, protocol.OpenAIChat, protocol.AnthropicMessages)
		protocolEnablePrivacy(t, f, nil)
		f.Upstream.SetReply(func(w http.ResponseWriter, _ *http.Request) {
			sends := f.Upstream.Sends()
			placeholders := protocolPlaceholderValues(sends[len(sends)-1].Body)
			if len(placeholders) != 2 {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			body := wireJSON(map[string]any{
				"id": "msg_iso", "type": "message", "role": "assistant", "model": "wire-large",
				"content": []any{
					map[string]any{"type": "text", "text": "slot:" + placeholders[0]},
					map[string]any{"type": "tool_use", "id": "call_a", "name": "read_file",
						"input": map[string]any{"path": placeholders[1]}},
					map[string]any{"type": "tool_use", "id": "call_b", "name": "list_dir",
						"input": map[string]any{"path": placeholders[0]}},
				},
				"stop_reason": "tool_use", "stop_sequence": nil,
				"usage": map[string]any{"input_tokens": 2, "cache_creation_input_tokens": 0, "cache_read_input_tokens": 0, "output_tokens": 1},
			})
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(body)
		})
		calls := protocolPrivacyCalls()
		results := []wireResult{
			{Name: "read_file", Text: "first " + protocolPrivacySecretA},
			{Name: "list_dir", Text: "second " + protocolPrivacySecretB},
		}
		before := len(f.Upstream.Sends())
		status, _, raw := f.SendClient(t, protocol.OpenAIChat, false, protocolSessionID,
			protocolFollowupRequest(protocol.OpenAIChat, false, calls, results, false))
		requireClientSuccess(t, status, raw)
		view := protocolResponseView(t, protocol.OpenAIChat, raw)
		requireText(t, view.Text, "slot:"+protocolPrivacySecretA)
		if len(view.Calls) != 2 {
			t.Fatalf("isolated tool calls=%+v", view.Calls)
		}
		if !strings.Contains(view.Calls[0].Args, protocolPrivacySecretB) || strings.Contains(view.Calls[0].Args, protocolPrivacySecretA) {
			t.Fatalf("first tool slot crossed: %+v", view.Calls[0])
		}
		if !strings.Contains(view.Calls[1].Args, protocolPrivacySecretA) || strings.Contains(view.Calls[1].Args, protocolPrivacySecretB) {
			t.Fatalf("second tool slot crossed: %+v", view.Calls[1])
		}
		sends := f.Upstream.Sends()
		if len(sends) != before+1 {
			t.Fatalf("isolation sends=%d", len(sends)-before)
		}
		requireMaskedUpstream(t, sends[before].Body, protocolPrivacySecretA)
		requireMaskedUpstream(t, sends[before].Body, protocolPrivacySecretB)
		requirePrivacyJournal(t, f, 1, 2)
	})

	t.Run("reasoning_text_is_isolated_and_restored", func(t *testing.T) {
		f := newProtocolCore(t, protocol.AnthropicMessages, protocol.AnthropicMessages)
		protocolEnablePrivacy(t, f, nil)
		f.Upstream.SetReply(func(w http.ResponseWriter, _ *http.Request) {
			sends := f.Upstream.Sends()
			ph := protocolPlaceholderValue(sends[len(sends)-1].Body)
			if ph == "" {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			body := wireJSON(map[string]any{
				"id": "msg_reason", "type": "message", "role": "assistant", "model": "wire-large",
				"content": []any{
					map[string]any{"type": "thinking", "thinking": "reasoning " + ph, "signature": ""},
					map[string]any{"type": "text", "text": "answer"},
				},
				"stop_reason": "end_turn", "stop_sequence": nil,
				"usage": map[string]any{"input_tokens": 2, "cache_creation_input_tokens": 0, "cache_read_input_tokens": 0, "output_tokens": 1},
			})
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(body)
		})
		request := wireJSON(map[string]any{
			"model": protocolRouteID, "max_tokens": 64,
			"messages": []any{
				map[string]any{"role": "user", "content": "one"},
				map[string]any{"role": "assistant", "content": []any{
					map[string]any{"type": "thinking", "thinking": "prior reasoning " + protocolPrivacySecretA, "signature": ""},
					map[string]any{"type": "text", "text": "answer"},
				}},
				map[string]any{"role": "user", "content": "two"},
			},
		})
		before := len(f.Upstream.Sends())
		status, _, raw := f.SendClient(t, protocol.AnthropicMessages, false, protocolSessionID, request)
		requireClientSuccess(t, status, raw)
		requireMaskedUpstream(t, f.Upstream.Sends()[before].Body, protocolPrivacySecretA)
		var doc struct {
			Content []struct {
				Type     string `json:"type"`
				Thinking string `json:"thinking"`
				Text     string `json:"text"`
			} `json:"content"`
		}
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatal(err)
		}
		if len(doc.Content) != 2 || doc.Content[0].Type != "thinking" ||
			doc.Content[0].Thinking != "reasoning "+protocolPrivacySecretA || doc.Content[1].Text != "answer" {
			t.Fatalf("reasoning restore/isolation failed: %s", raw)
		}
	})

	t.Run("json_escaping", func(t *testing.T) {
		f := newProtocolCore(t, protocol.OpenAIChat, protocol.OpenAIChat)
		protocolEnablePrivacy(t, f, func(settings *privacy.Settings) {
			settings.Rules = []privacy.Rule{{Kind: "TERM", Regex: `JSONSECRET[^ ]+`}}
		})
		secret := `JSONSECRET"quoted\slash`
		setPrivacyEchoReply(t, f, protocol.OpenAIChat, "escaped ")
		body := protocolSetUserText(t, protocolTextRequest(protocol.OpenAIChat, false), "before "+secret+" after")
		status, _, raw := f.SendClient(t, protocol.OpenAIChat, false, protocolSessionID, body)
		requireClientSuccess(t, status, raw)
		view := protocolResponseView(t, protocol.OpenAIChat, raw)
		requireText(t, view.Text, "escaped "+secret)
		sends := f.Upstream.Sends()
		if !json.Valid(sends[len(sends)-1].Body) || bytes.Contains(sends[len(sends)-1].Body, []byte(secret)) {
			t.Fatalf("JSON escaping or masking failed: %s", sends[len(sends)-1].Body)
		}
	})

	t.Run("restore_channel_exhaustion", func(t *testing.T) {
		f := newProtocolCore(t, protocol.OpenAIChat, protocol.OpenAIChat)
		protocolEnablePrivacy(t, f, func(settings *privacy.Settings) {
			settings.Rules = []privacy.Rule{{Kind: "TERM", Prefix: "CHANNEL"}}
		})
		const channels = 129 // one past the fixed 128-channel restore bound
		secrets := make([]string, channels)
		for i := range secrets {
			secrets[i] = fmt.Sprintf("CHANNEL%03d%s", i, strings.Repeat("a", 16))
		}
		f.Upstream.SetReply(func(w http.ResponseWriter, _ *http.Request) {
			sends := f.Upstream.Sends()
			placeholders := protocolPlaceholderValues(sends[len(sends)-1].Body)
			if len(placeholders) != channels {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			calls := make([]any, 0, channels)
			for i, ph := range placeholders {
				calls = append(calls, map[string]any{
					"index": i, "id": fmt.Sprintf("call_%03d", i), "type": "function",
					"function": map[string]any{"name": "read_file", "arguments": `{"path":"` + ph + `"}`},
				})
			}
			first := wireJSON(map[string]any{"choices": []any{map[string]any{"index": 0,
				"delta": map[string]any{"role": "assistant", "content": ""}, "finish_reason": nil}}})
			tools := wireJSON(map[string]any{"choices": []any{map[string]any{"index": 0,
				"delta": map[string]any{"tool_calls": calls}, "finish_reason": nil}}})
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("data: " + string(first) + "\n\n"))
			_, _ = w.Write([]byte("data: " + string(tools) + "\n\n"))
			_, _ = w.Write([]byte(`data: {"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}` + "\n\n"))
			_, _ = w.Write([]byte("data: [DONE]\n\n"))
		})
		before := len(f.Upstream.Sends())
		body := protocolSetUserText(t, protocolTextRequest(protocol.OpenAIChat, true), strings.Join(secrets, " "))
		status, _, raw, _ := f.DoRaw(t, f.DataAddr, "POST", protocolRoutes(protocol.OpenAIChat, true),
			protocolHeaders(protocol.OpenAIChat, protocolSessionID), body)
		if status != http.StatusOK {
			t.Fatalf("channel exhaustion status=%d body=%s", status, raw)
		}
		if bytes.Contains(raw, []byte("[DONE]")) {
			t.Fatalf("channel exhaustion manufactured a success terminal: %s", raw)
		}
		if got := len(f.Upstream.Sends()) - before; got != 1 {
			t.Fatalf("channel exhaustion caused %d upstream sends, want 1", got)
		}
	})

	t.Run("restore_expansion_chunk_boundary", func(t *testing.T) {
		f := newProtocolCore(t, protocol.OpenAIChat, protocol.OpenAIChat)
		const prefix = "LONGVALUE"
		secret := prefix + strings.Repeat("a", 256-len(prefix))
		protocolEnablePrivacy(t, f, func(settings *privacy.Settings) {
			settings.Rules = []privacy.Rule{{Kind: "TERM", Prefix: prefix}}
		})
		const n = 2037
		secrets := make([]string, n)
		for i := range secrets {
			secrets[i] = secret
		}
		requestText := strings.Join(secrets, " ")
		base := n*len(secret) + (n - 1)
		const boundary = 512 << 10
		for _, tc := range []struct {
			name string
			want int
		}{
			{"minus_one", boundary - 1},
			{"exact", boundary},
			{"plus_one", boundary + 1},
		} {
			t.Run(tc.name, func(t *testing.T) {
				f.Upstream.SetReply(func(w http.ResponseWriter, _ *http.Request) {
					sends := f.Upstream.Sends()
					placeholders := protocolPlaceholderValues(sends[len(sends)-1].Body)
					if len(placeholders) == 0 {
						w.WriteHeader(http.StatusInternalServerError)
						return
					}
					ph := placeholders[0]
					pad := tc.want - base
					if pad < 0 {
						w.WriteHeader(http.StatusInternalServerError)
						return
					}
					text := strings.Join(repeatString(ph, n), " ") + strings.Repeat("x", pad)
					chunk := wireJSON(map[string]any{"choices": []any{map[string]any{"index": 0,
						"delta": map[string]any{"content": text}, "finish_reason": nil}}})
					w.Header().Set("Content-Type", "text/event-stream")
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write([]byte(`data: {"id":"chatcmpl-expand","object":"chat.completion.chunk","created":1,"model":"wire-large","choices":[{"index":0,"delta":{"role":"assistant","content":""},"finish_reason":null}]}` + "\n\n"))
					_, _ = w.Write([]byte("data: " + string(chunk) + "\n\n"))
					_, _ = w.Write([]byte(`data: {"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}` + "\n\n"))
					_, _ = w.Write([]byte(`data: {"choices":[],"usage":{"prompt_tokens":2,"completion_tokens":2}}` + "\n\n"))
					_, _ = w.Write([]byte("data: [DONE]\n\n"))
				})
				body := protocolSetUserText(t, protocolTextRequest(protocol.OpenAIChat, true), requestText)
				status, _, raw := f.SendClient(t, protocol.OpenAIChat, true, protocolSessionID, body)
				requireClientSuccess(t, status, raw)
				view := protocolStreamView(t, protocol.OpenAIChat, raw)
				if !view.Terminal || len(view.Text) != tc.want {
					t.Fatalf("restored expansion len=%d want=%d terminal=%v", len(view.Text), tc.want, view.Terminal)
				}
				if !strings.HasPrefix(view.Text, secret) || !strings.HasSuffix(view.Text, strings.Repeat("x", tc.want-base)) {
					t.Fatalf("restored expansion content is wrong at the boundary")
				}
			})
		}
	})
}

func protocolSetUserText(t *testing.T, raw []byte, replacement string) []byte {
	t.Helper()
	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		t.Fatal(err)
	}
	if !protocolReplaceString(value, protocolTextUser, replacement) {
		t.Fatal("fixture user text not found")
	}
	return wireJSON(value)
}

func protocolReplaceString(value any, old, replacement string) bool {
	switch node := value.(type) {
	case string:
		return false
	case []any:
		for i, item := range node {
			if text, ok := item.(string); ok && text == old {
				node[i] = replacement
				return true
			}
			if protocolReplaceString(item, old, replacement) {
				return true
			}
		}
	case map[string]any:
		for key, item := range node {
			if text, ok := item.(string); ok && text == old {
				node[key] = replacement
				return true
			}
			if protocolReplaceString(item, old, replacement) {
				return true
			}
		}
	}
	return false
}

func protocolEnablePrivacy(t *testing.T, f *protocolCoreFixture, mutate func(*privacy.Settings)) {
	t.Helper()
	status, raw := f.Control(t, "GET", "/api/v3/privacy", nil)
	if status != http.StatusOK {
		t.Fatalf("privacy GET status=%d body=%s", status, raw)
	}
	var doc privacy.PrivacyDocument
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	if !doc.Available {
		t.Fatalf("privacy unavailable: %s", raw)
	}
	settings := doc.Settings
	settings.Enabled = true
	settings.Secrets = true
	if mutate != nil {
		mutate(&settings)
	}
	update, err := json.Marshal(privacy.UpdateRequest{BaseRevision: doc.Revision, Settings: settings})
	if err != nil {
		t.Fatal(err)
	}
	status, raw = f.Control(t, "PUT", "/api/v3/privacy", update)
	if status != http.StatusOK {
		t.Fatalf("privacy PUT status=%d body=%s", status, raw)
	}
	var saved privacy.Snapshot
	if err := json.Unmarshal(raw, &saved); err != nil || !saved.Settings.Enabled || saved.Revision == doc.Revision {
		t.Fatalf("privacy revision not published: %v %s", err, raw)
	}
}

func protocolPrivacyCalls() []wireCall {
	return []wireCall{
		{ID: "call_a", Name: "read_file", Args: `{"path":"alpha.txt"}`},
		{ID: "call_b", Name: "list_dir", Args: `{"path":"/"}`},
	}
}

func setPrivacyEchoReply(t *testing.T, f *protocolCoreFixture, out protocol.ID, prefix string) {
	t.Helper()
	f.Upstream.SetReply(func(w http.ResponseWriter, _ *http.Request) {
		sends := f.Upstream.Sends()
		ph := protocolPlaceholderValue(sends[len(sends)-1].Body)
		if ph == "" {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		body := protocolUpstreamResponseText(out, false, false, prefix+ph)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(body)
	})
}

func protocolPlaceholderValue(body []byte) string {
	values := protocolPlaceholderValues(body)
	if len(values) == 0 {
		return ""
	}
	return values[0]
}

func protocolPlaceholderValues(body []byte) []string {
	matches := protocolPlaceholderRE.FindAllString(string(body), -1)
	if len(matches) == 0 {
		return nil
	}
	seen := map[string]bool{}
	out := make([]string, 0, len(matches))
	for _, match := range matches {
		if seen[match] {
			continue
		}
		seen[match] = true
		out = append(out, match)
	}
	return out
}

func requireMaskedUpstream(t *testing.T, body []byte, secret string) {
	t.Helper()
	if bytes.Contains(body, []byte(secret)) {
		t.Fatalf("private value reached the upstream: %s", body)
	}
	if protocolPlaceholderValue(body) == "" {
		t.Fatalf("upstream body has no privacy placeholder: %s", body)
	}
}

func requirePrivacyJournal(t *testing.T, f *protocolCoreFixture, wantMasked, wantRestored uint64) {
	t.Helper()
	deadline := time.Now().Add(waitBudget(3 * time.Second))
	var summary journal.Summary
	for time.Now().Before(deadline) {
		status, raw := f.Control(t, "GET", "/api/v3/privacy/masking/summary", nil)
		if status != http.StatusOK {
			t.Fatalf("masking summary status=%d body=%s", status, raw)
		}
		if err := json.Unmarshal(raw, &summary); err != nil {
			t.Fatalf("masking summary: %v %s", err, raw)
		}
		if summary.Counts.Masked >= wantMasked && summary.Counts.Restored >= wantRestored {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if summary.Counts.Masked < wantMasked || summary.Counts.Restored < wantRestored {
		t.Fatalf("journal summary counts=%+v want masked>=%d restored>=%d", summary.Counts, wantMasked, wantRestored)
	}
	status, raw := f.Control(t, "GET", "/api/v3/privacy/masking/records?limit=50", nil)
	if status != http.StatusOK {
		t.Fatalf("masking records status=%d body=%s", status, raw)
	}
	var page journal.Page
	if err := json.Unmarshal(raw, &page); err != nil || len(page.Records) == 0 {
		t.Fatalf("masking records: %v %s", err, raw)
	}
	found := false
	for _, record := range page.Records {
		if record.Provider != "target" || record.Link != protocolRouteID {
			continue
		}
		if !record.DispatchAttempted || record.UpstreamStatus == nil || *record.UpstreamStatus != 200 ||
			record.DownstreamStatus == nil || *record.DownstreamStatus != 200 {
			t.Fatalf("journal record facts=%+v", record)
		}
		if len(record.Values) == 0 || record.Counts.Restored == 0 {
			t.Fatalf("journal record lost masking/restoration facts: %+v", record)
		}
		if bytes.Contains(raw, []byte(protocolPrivacySecretA)) || bytes.Contains(raw, []byte(protocolPrivacySecretB)) {
			t.Fatalf("journal leaked a private value: %s", raw)
		}
		found = true
	}
	if !found {
		t.Fatalf("journal has no target/link record: %s", raw)
	}
}

func repeatString(value string, n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = value
	}
	return out
}
