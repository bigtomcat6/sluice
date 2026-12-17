package integration

// Real-Core rejection coverage. Every request below enters the production data
// listener. Requests that cannot be represented are rejected before any
// upstream send; the one post-response incompatibility case proves an HTTP 200
// upstream fact never becomes a fabricated success or a second attempt.

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"sluice/internal/control"
	"sluice/internal/credentials"
	"sluice/internal/protocol"
)

const protocolRejectSentinel = "REJECT_PRIVATE_SENTINEL"

func TestProtocolCoreRejections(t *testing.T) {
	t.Run("stateful_responses", func(t *testing.T) {
		for _, outDesc := range protocolConversationDescriptors() {
			out := outDesc.ID
			t.Run(string(out), func(t *testing.T) {
				f := newProtocolCore(t, protocol.OpenAIResponses, out)
				cases := responsesStatefulCases(t)
				for name, body := range cases {
					if out == protocol.OpenAIResponses && (name == "include" || name == "verbosity" || name == "summary") {
						// Same-protocol acceptance is covered by the encrypted replay conformance case.
						continue
					}
					t.Run(name, func(t *testing.T) {
						before := len(f.Upstream.Sends())
						status, _, raw := f.SendClient(t, protocol.OpenAIResponses, false, protocolSessionID, body)
						requireRejectedBeforeSend(t, status, raw, before, len(f.Upstream.Sends()), protocolRejectSentinel)
					})
				}
				requireNoHistoryRows(t, f)
			})
		}
	})

	t.Run("forbidden_content_and_vendor", func(t *testing.T) {
		// The fixture bodies are conversation request shapes. A System One
		// request rejects unknown content at its own native profile boundary,
		// covered by the System One Core safety scenarios.
		for _, inDesc := range protocolConversationDescriptors() {
			for _, outDesc := range protocolConversationDescriptors() {
				in, out := inDesc.ID, outDesc.ID
				t.Run(string(in)+"/"+string(out), func(t *testing.T) {
					f := newProtocolCore(t, in, out)
					for name, body := range map[string][]byte{
						"invalid_image":     protocolInvalidImageBody(t, in),
						"unsupported_image": protocolUnsupportedImageBody(t, in),
						"server_tool":       protocolServerToolBody(t, in),
						"vendor_extension":  protocolVendorBody(t, in),
					} {
						t.Run(name, func(t *testing.T) {
							before := len(f.Upstream.Sends())
							if name == "vendor_extension" && (in == protocol.OpenAIChat || in == protocol.OpenAIResponses || in == protocol.AnthropicMessages) {
								// Chat, Responses and Messages have a fixed request
								// vocabulary: an unknown top-level sibling is stripped
								// before conversion and never reaches an upstream.
								setJSONReply(t, f, protocolUpstreamResponse(out, false, false))
								status, _, raw := f.SendClient(t, in, false, protocolSessionID, body)
								if status != http.StatusOK {
									t.Fatalf("unknown top-level field status=%d body=%s", status, raw)
								}
								sends := f.Upstream.Sends()
								if len(sends) != before+1 {
									t.Fatalf("unknown top-level field sends=%d want=1", len(sends)-before)
								}
								if bytes.Contains(sends[before].Body, []byte("vendor_extension")) || bytes.Contains(sends[before].Body, []byte(protocolRejectSentinel)) {
									t.Fatalf("unknown top-level field was forwarded: %s", sends[before].Body)
								}
								if bytes.Contains(raw, []byte(protocolRejectSentinel)) {
									t.Fatalf("unknown top-level field leaked to the client: %s", raw)
								}
								return
							}
							status, _, raw := f.SendClient(t, in, false, protocolSessionID, body)
							requireRejectedBeforeSend(t, status, raw, before, len(f.Upstream.Sends()), protocolRejectSentinel)
						})
					}
				})
			}
		}
	})

	t.Run("tool_precision", func(t *testing.T) {
		t.Run("forced_choice_ollama_rejected", func(t *testing.T) {
			f := newProtocolCore(t, protocol.OpenAIChat, protocol.Ollama)
			body := chatForcedChoiceBody(t)
			before := len(f.Upstream.Sends())
			status, _, raw := f.SendClient(t, protocol.OpenAIChat, false, protocolSessionID, body)
			requireRejectedBeforeSend(t, status, raw, before, len(f.Upstream.Sends()), "read_file")
		})
		t.Run("forced_choice_messages_preserved", func(t *testing.T) {
			f := newProtocolCore(t, protocol.OpenAIChat, protocol.AnthropicMessages)
			setJSONReply(t, f, protocolUpstreamResponse(protocol.AnthropicMessages, false, false))
			before := len(f.Upstream.Sends())
			status, _, raw := f.SendClient(t, protocol.OpenAIChat, false, protocolSessionID, chatForcedChoiceBody(t))
			if status != http.StatusOK {
				t.Fatalf("supported forced choice status=%d body=%s", status, raw)
			}
			sends := f.Upstream.Sends()
			if len(sends) != before+1 {
				t.Fatalf("supported forced choice sends=%d", len(sends)-before)
			}
			top := jsonObjectMap(t, sends[before].Body)
			var choice struct {
				Type string `json:"type"`
				Name string `json:"name"`
			}
			if json.Unmarshal(top["tool_choice"], &choice) != nil || choice.Type != "tool" || choice.Name != "read_file" {
				t.Fatalf("forced choice was lost: %s", sends[before].Body)
			}
		})
		t.Run("stop_responses_rejected", func(t *testing.T) {
			f := newProtocolCore(t, protocol.OpenAIChat, protocol.OpenAIResponses)
			body := chatStopBody(t)
			before := len(f.Upstream.Sends())
			status, _, raw := f.SendClient(t, protocol.OpenAIChat, false, protocolSessionID, body)
			requireRejectedBeforeSend(t, status, raw, before, len(f.Upstream.Sends()), "STOP")
		})
		t.Run("stop_chat_preserved", func(t *testing.T) {
			f := newProtocolCore(t, protocol.OpenAIChat, protocol.OpenAIChat)
			setJSONReply(t, f, legacyChatTextResponse())
			before := len(f.Upstream.Sends())
			status, _, raw := f.SendClient(t, protocol.OpenAIChat, false, protocolSessionID, chatStopBody(t))
			if status != http.StatusOK {
				t.Fatalf("same-protocol stop status=%d body=%s", status, raw)
			}
			sends := f.Upstream.Sends()
			if len(sends) != before+1 {
				t.Fatalf("same-protocol stop sends=%d", len(sends)-before)
			}
			top := jsonObjectMap(t, sends[before].Body)
			if string(top["stop"]) != `["STOP"]` {
				t.Fatalf("stop sequence was not preserved: %s", sends[before].Body)
			}
		})
		t.Run("response_format_messages_rejected", func(t *testing.T) {
			f := newProtocolCore(t, protocol.OpenAIChat, protocol.AnthropicMessages)
			body := wireJSON(map[string]any{
				"model": protocolRouteID, "max_tokens": 64,
				"response_format": map[string]any{"type": "json_object"},
				"messages":        []any{map[string]any{"role": "user", "content": "json please"}},
			})
			before := len(f.Upstream.Sends())
			status, _, raw := f.SendClient(t, protocol.OpenAIChat, false, protocolSessionID, body)
			requireRejectedBeforeSend(t, status, raw, before, len(f.Upstream.Sends()), "json please")
		})
		t.Run("raw_arguments_cross_protocol_rejected", func(t *testing.T) {
			f := newProtocolCore(t, protocol.OpenAIChat, protocol.AnthropicMessages)
			before := len(f.Upstream.Sends())
			status, _, raw := f.SendClient(t, protocol.OpenAIChat, false, protocolSessionID, chatInvalidArgumentsBody(t))
			requireRejectedBeforeSend(t, status, raw, before, len(f.Upstream.Sends()), "not-json")
		})
		t.Run("orphan_and_duplicate_tool_history", func(t *testing.T) {
			f := newProtocolCore(t, protocol.OpenAIChat, protocol.OpenAIChat)
			for name, body := range map[string][]byte{
				"orphan": chatOrphanResultBody(t),
				"duplicate": wireJSON(map[string]any{
					"model": protocolRouteID, "max_tokens": 64,
					"messages": []any{
						map[string]any{"role": "assistant", "content": nil, "tool_calls": []any{
							map[string]any{"id": "same", "type": "function", "function": map[string]any{"name": "read_file", "arguments": "{}"}},
							map[string]any{"id": "same", "type": "function", "function": map[string]any{"name": "read_file", "arguments": "{}"}},
						}},
						map[string]any{"role": "tool", "tool_call_id": "same", "content": "x"},
						map[string]any{"role": "tool", "tool_call_id": "same", "content": "x"},
					},
				}),
			} {
				t.Run(name, func(t *testing.T) {
					before := len(f.Upstream.Sends())
					status, _, raw := f.SendClient(t, protocol.OpenAIChat, false, protocolSessionID, body)
					requireRejectedBeforeSend(t, status, raw, before, len(f.Upstream.Sends()), protocolRejectSentinel)
				})
			}
		})
	})

	t.Run("reasoning_signatures", func(t *testing.T) {
		t.Run("cross_protocol_signature_dropped", func(t *testing.T) {
			// A previous turn's foreign signature cannot be replayed to this
			// candidate, so it is dropped and the request proceeds.
			f := newProtocolCore(t, protocol.AnthropicMessages, protocol.OpenAIChat)
			setJSONReply(t, f, protocolUpstreamResponse(protocol.OpenAIChat, false, false))
			before := len(f.Upstream.Sends())
			status, _, raw := f.SendClient(t, protocol.AnthropicMessages, false, protocolSessionID, messagesSignedHistoryBody(t))
			if status != http.StatusOK {
				t.Fatalf("cross-protocol signed history status=%d body=%s", status, raw)
			}
			sends := f.Upstream.Sends()
			if len(sends) != before+1 {
				t.Fatalf("cross-protocol signed history sends=%d", len(sends)-before)
			}
			if bytes.Contains(sends[before].Body, []byte("SIGNED_SENTINEL")) {
				t.Fatalf("foreign signature was forwarded: %s", sends[before].Body)
			}
		})
		t.Run("same_protocol_preserved", func(t *testing.T) {
			f := newProtocolCore(t, protocol.AnthropicMessages, protocol.AnthropicMessages)
			setJSONReply(t, f, protocolUpstreamResponse(protocol.AnthropicMessages, false, false))
			before := len(f.Upstream.Sends())
			status, _, raw := f.SendClient(t, protocol.AnthropicMessages, false, protocolSessionID, messagesSignedHistoryBody(t))
			if status != http.StatusOK {
				t.Fatalf("same-protocol signed history status=%d body=%s", status, raw)
			}
			sends := f.Upstream.Sends()
			if len(sends) != before+1 || !bytes.Contains(sends[before].Body, []byte(`"signature":"SIGNED_SENTINEL"`)) {
				t.Fatalf("signed history was stripped: %s", sends[before].Body)
			}
		})
	})

	t.Run("native_error_and_incompatible_response", func(t *testing.T) {
		t.Run("http_200_error_envelope", func(t *testing.T) {
			f := newProtocolCore(t, protocol.OpenAIChat, protocol.OpenAIChat)
			f.Configure(t, func(doc *credentials.RouterDocument) { doc.Links[0].Attempts = 2 })
			before := len(f.Upstream.Sends())
			f.Upstream.SetReply(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"error":{"message":"` + protocolRejectSentinel + `","type":"api_error"}}`))
			})
			status, _, raw := f.SendClient(t, protocol.OpenAIChat, false, protocolSessionID, protocolTextRequest(protocol.OpenAIChat, false))
			if status == http.StatusOK || bytes.Contains(raw, []byte(protocolRejectSentinel)) {
				t.Fatalf("HTTP 200 upstream error became client success or leaked: status=%d body=%s", status, raw)
			}
			if got := len(f.Upstream.Sends()) - before; got != 1 {
				t.Fatalf("HTTP 200 error caused %d upstream sends, want 1", got)
			}
		})
		t.Run("truncated_stream_no_fallback", func(t *testing.T) {
			f := newProtocolCore(t, protocol.OpenAIChat, protocol.AnthropicMessages)
			f.Configure(t, func(doc *credentials.RouterDocument) { doc.Links[0].Attempts = 2 })
			before := len(f.Upstream.Sends())
			f.Upstream.SetReply(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`event: message_start` + "\n" + `data: {"type":"message_start","message":{"id":"msg_trunc","model":"wire-large","role":"assistant","content":[],"usage":{"input_tokens":1,"cache_creation_input_tokens":0,"cache_read_input_tokens":0,"output_tokens":1}}}` + "\n\n"))
				_, _ = w.Write([]byte(`event: content_block_start` + "\n" + `data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}` + "\n\n"))
				_, _ = w.Write([]byte(`event: content_block_delta` + "\n" + `data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"partial"}}` + "\n\n"))
				// EOF without content_block_stop, message_delta or message_stop.
			})
			status, _, raw, readErr := f.DoRaw(t, f.DataAddr, "POST",
				protocolRoutes(protocol.OpenAIChat, true),
				protocolHeaders(protocol.OpenAIChat, protocolSessionID),
				protocolTextRequest(protocol.OpenAIChat, true))
			if status != http.StatusOK {
				t.Fatalf("truncated stream status=%d body=%s", status, raw)
			}
			if bytes.Contains(raw, []byte("[DONE]")) {
				t.Fatalf("truncated stream manufactured a success terminal: %s", raw)
			}
			if readErr == nil && bytes.Contains(raw, []byte(`"finish_reason":"stop"`)) {
				t.Fatalf("truncated stream completed without its source terminal: %s", raw)
			}
			if got := len(f.Upstream.Sends()) - before; got != 1 {
				t.Fatalf("truncated stream caused %d upstream sends, want 1", got)
			}
		})
		t.Run("unmapped_finish_no_fallback", func(t *testing.T) {
			f := newProtocolCore(t, protocol.AnthropicMessages, protocol.AnthropicMessages)
			f.Configure(t, func(doc *credentials.RouterDocument) { doc.Links[0].Attempts = 2 })
			before := len(f.Upstream.Sends())
			f.Upstream.SetReply(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"id":"msg_x","type":"message","role":"assistant","model":"wire-large","content":[{"type":"text","text":"partial"}],"stop_reason":"sparkle","stop_sequence":null,"usage":{"input_tokens":1,"cache_creation_input_tokens":0,"cache_read_input_tokens":0,"output_tokens":1}}`))
			})
			status, _, raw := f.SendClient(t, protocol.AnthropicMessages, false, protocolSessionID, protocolTextRequest(protocol.AnthropicMessages, false))
			if status == http.StatusOK || bytes.Contains(raw, []byte("partial")) {
				t.Fatalf("unmapped finish became success or leaked text: status=%d body=%s", status, raw)
			}
			if got := len(f.Upstream.Sends()) - before; got != 1 {
				t.Fatalf("unmapped finish caused %d upstream sends, want 1", got)
			}
		})
	})

	t.Run("oauth_config_rejected", func(t *testing.T) {
		f := newProtocolCore(t, protocol.OpenAIChat, protocol.OpenAIChat)
		status, raw := f.Control(t, "GET", "/api/v3/config", nil)
		if status != http.StatusOK {
			t.Fatalf("config GET status=%d", status)
		}
		var published control.ConfigDocument
		if err := json.Unmarshal(raw, &published); err != nil {
			t.Fatal(err)
		}
		f.mu.Lock()
		doc := f.doc
		f.mu.Unlock()
		doc.Providers[0].Auth = credentials.RouterAuth{Type: "oauth"}
		update, err := json.Marshal(control.ConfigUpdate{
			RouterVersion: credentials.RouterVersionCurrent,
			BaseRevision:  published.Revision,
			Models:        doc.Models,
			Providers:     doc.Providers,
			Links:         doc.Links,
		})
		if err != nil {
			t.Fatal(err)
		}
		status, raw = f.Control(t, "PUT", "/api/v3/config", update)
		if status >= 200 && status < 300 {
			t.Fatalf("OAuth auth type was accepted: %s", raw)
		}
		status, raw = f.Control(t, "GET", "/api/v3/config", nil)
		if status != http.StatusOK || strings.Contains(string(raw), `"type":"oauth"`) {
			t.Fatalf("rejected OAuth mutated configuration: status=%d body=%s", status, raw)
		}
		// The rejected write must leave a working routing document.
		setJSONReply(t, f, legacyChatTextResponse())
		status, _, raw = f.SendClient(t, protocol.OpenAIChat, false, protocolSessionID, protocolTextRequest(protocol.OpenAIChat, false))
		if status != http.StatusOK {
			t.Fatalf("valid routing after OAuth rejection status=%d body=%s", status, raw)
		}
	})
}

func requireNoHistoryRows(t *testing.T, f *protocolCoreFixture) {
	t.Helper()
	status, raw := f.Control(t, "POST", control.HistoryQueryPath, []byte(`{"endpoint":"build","limit":5}`))
	if status != http.StatusOK {
		t.Fatalf("history query status=%d body=%s", status, raw)
	}
	var page control.HistoryPage
	if err := json.Unmarshal(raw, &page); err != nil || len(page.Items) != 0 {
		t.Fatalf("rejected request created history or session state: %v %s", err, raw)
	}
}

func requireRejectedBeforeSend(t *testing.T, status int, raw []byte, before, after int, sentinel string) {
	t.Helper()
	if status >= 200 && status < 300 {
		t.Fatalf("rejected request became success status=%d body=%s", status, raw)
	}
	if status >= 500 {
		t.Fatalf("unsupported request produced an internal failure status=%d body=%s", status, raw)
	}
	if after != before {
		t.Fatalf("rejected request dispatched %d upstream sends", after-before)
	}
	if bytes.Contains(raw, []byte(sentinel)) {
		t.Fatalf("rejection leaked request content: %s", raw)
	}
}

func responsesStatefulCases(t *testing.T) map[string][]byte {
	t.Helper()
	base := func() map[string]any {
		var body map[string]any
		if json.Unmarshal(protocolTextRequest(protocol.OpenAIResponses, false), &body) != nil {
			t.Fatal("invalid responses fixture")
		}
		return body
	}
	with := func(mutate func(map[string]any)) []byte {
		body := base()
		mutate(body)
		return wireJSON(body)
	}
	return map[string][]byte{
		"store_nonbool": with(func(body map[string]any) { body["store"] = "yes" }),
		"previous_response_id": with(func(body map[string]any) {
			body["previous_response_id"] = "resp_" + protocolRejectSentinel
		}),
		"conversation": with(func(body map[string]any) { body["conversation"] = "conv_" + protocolRejectSentinel }),
		"item_reference": with(func(body map[string]any) {
			body["input"] = append(body["input"].([]any), map[string]any{"type": "item_reference", "id": "item_" + protocolRejectSentinel})
		}),
		"managed_prompt": with(func(body map[string]any) {
			body["prompt"] = map[string]any{"id": "prompt_" + protocolRejectSentinel}
		}),
		"background_true":    with(func(body map[string]any) { body["background"] = true }),
		"background_nonbool": with(func(body map[string]any) { body["background"] = "true" }),
		"include_other": with(func(body map[string]any) {
			body["include"] = []any{"reasoning.summary_text"}
		}),
		"stream_options": with(func(body map[string]any) {
			body["stream_options"] = map[string]any{"include_usage": true}
		}),
	}
}

func protocolInvalidImageBody(t *testing.T, in protocol.ID) []byte {
	t.Helper()
	const invalid = "REJECTINVALIDBASE64"
	switch in {
	case protocol.OpenAIChat:
		return wireJSON(map[string]any{
			"model": protocolRouteID, "max_tokens": 64,
			"messages": []any{map[string]any{"role": "user", "content": []any{
				map[string]any{"type": "text", "text": protocolRejectSentinel},
				map[string]any{"type": "image_url", "image_url": map[string]any{"url": "data:image/png;base64," + invalid}},
			}}},
		})
	case protocol.OpenAIResponses:
		return wireJSON(map[string]any{
			"model": protocolRouteID, "max_output_tokens": 64,
			"input": []any{map[string]any{"type": "message", "role": "user", "content": []any{
				map[string]any{"type": "input_text", "text": protocolRejectSentinel},
				map[string]any{"type": "input_image", "image_url": "data:image/png;base64," + invalid},
			}}},
		})
	case protocol.AnthropicMessages:
		return wireJSON(map[string]any{
			"model": protocolRouteID, "max_tokens": 64,
			"messages": []any{map[string]any{"role": "user", "content": []any{
				map[string]any{"type": "text", "text": protocolRejectSentinel},
				map[string]any{"type": "image", "source": map[string]any{"type": "base64", "media_type": "image/png", "data": invalid}},
			}}},
		})
	case protocol.Gemini:
		return wireJSON(map[string]any{
			"contents": []any{map[string]any{"role": "user", "parts": []any{
				map[string]any{"text": protocolRejectSentinel},
				map[string]any{"inlineData": map[string]any{"mimeType": "image/png", "data": invalid}},
			}}},
			"generationConfig": map[string]any{"maxOutputTokens": 64},
		})
	case protocol.Ollama:
		return wireJSON(map[string]any{
			"model":    protocolRouteID,
			"messages": []any{map[string]any{"role": "user", "content": protocolRejectSentinel, "images": []any{invalid}}},
			"options":  map[string]any{"num_predict": 64},
		})
	}
	return nil
}

func protocolUnsupportedImageBody(t *testing.T, in protocol.ID) []byte {
	t.Helper()
	const gif = "R0lGODlhAQABAIAAAAAAAP///ywAAAAAAQABAAACAUwAOw=="
	switch in {
	case protocol.OpenAIChat:
		return wireJSON(map[string]any{
			"model": protocolRouteID, "max_tokens": 64,
			"messages": []any{map[string]any{"role": "user", "content": []any{
				map[string]any{"type": "text", "text": protocolRejectSentinel},
				map[string]any{"type": "image_url", "image_url": map[string]any{"url": "data:image/avif;base64,AAAA"}},
			}}},
		})
	case protocol.OpenAIResponses:
		return wireJSON(map[string]any{
			"model": protocolRouteID, "max_output_tokens": 64,
			"input": []any{map[string]any{"type": "message", "role": "user", "content": []any{
				map[string]any{"type": "input_text", "text": protocolRejectSentinel},
				map[string]any{"type": "input_image", "image_url": "data:image/avif;base64,AAAA"},
			}}},
		})
	case protocol.AnthropicMessages:
		return wireJSON(map[string]any{
			"model": protocolRouteID, "max_tokens": 64,
			"messages": []any{map[string]any{"role": "user", "content": []any{
				map[string]any{"type": "text", "text": protocolRejectSentinel},
				map[string]any{"type": "image", "source": map[string]any{"type": "base64", "media_type": "image/avif", "data": "AAAA"}},
			}}},
		})
	case protocol.Gemini:
		return wireJSON(map[string]any{
			"contents": []any{map[string]any{"role": "user", "parts": []any{
				map[string]any{"text": protocolRejectSentinel},
				map[string]any{"inlineData": map[string]any{"mimeType": "image/gif", "data": gif}},
			}}},
			"generationConfig": map[string]any{"maxOutputTokens": 64},
		})
	case protocol.Ollama:
		return wireJSON(map[string]any{
			"model":    protocolRouteID,
			"messages": []any{map[string]any{"role": "user", "content": protocolRejectSentinel, "images": []any{gif}}},
			"options":  map[string]any{"num_predict": 64},
		})
	}
	return nil
}

func protocolServerToolBody(t *testing.T, in protocol.ID) []byte {
	t.Helper()
	switch in {
	case protocol.OpenAIChat:
		return wireJSON(map[string]any{"model": protocolRouteID, "max_tokens": 64,
			"tools":    []any{map[string]any{"type": "web_search"}},
			"messages": []any{map[string]any{"role": "user", "content": "search"}}})
	case protocol.OpenAIResponses:
		return wireJSON(map[string]any{"model": protocolRouteID, "max_output_tokens": 64,
			"tools": []any{map[string]any{"type": "web_search_preview"}},
			"input": []any{map[string]any{"type": "message", "role": "user", "content": []any{map[string]any{"type": "input_text", "text": "search"}}}}})
	case protocol.AnthropicMessages:
		return wireJSON(map[string]any{"model": protocolRouteID, "max_tokens": 64,
			"tools":    []any{map[string]any{"type": "computer_20241022", "name": "computer"}},
			"messages": []any{map[string]any{"role": "user", "content": "search"}}})
	case protocol.Gemini:
		return wireJSON(map[string]any{
			"tools":            []any{map[string]any{"googleSearch": map[string]any{}}},
			"contents":         []any{map[string]any{"role": "user", "parts": []any{map[string]any{"text": "search"}}}},
			"generationConfig": map[string]any{"maxOutputTokens": 64},
		})
	case protocol.Ollama:
		return wireJSON(map[string]any{"model": protocolRouteID,
			"tools":    []any{map[string]any{"type": "web_search"}},
			"messages": []any{map[string]any{"role": "user", "content": "search"}},
			"options":  map[string]any{"num_predict": 64}})
	}
	return nil
}

func protocolVendorBody(t *testing.T, in protocol.ID) []byte {
	t.Helper()
	var body map[string]any
	if err := json.Unmarshal(protocolTextRequest(in, false), &body); err != nil {
		t.Fatal(err)
	}
	body["vendor_extension"] = map[string]any{"trace": protocolRejectSentinel}
	return wireJSON(body)
}

func chatForcedChoiceBody(t *testing.T) []byte {
	t.Helper()
	var body map[string]any
	if err := json.Unmarshal(protocolToolsRequest(protocol.OpenAIChat, false), &body); err != nil {
		t.Fatal(err)
	}
	body["tool_choice"] = map[string]any{"type": "function", "function": map[string]any{"name": "read_file"}}
	return wireJSON(body)
}

func chatStopBody(t *testing.T) []byte {
	t.Helper()
	var body map[string]any
	if err := json.Unmarshal(protocolTextRequest(protocol.OpenAIChat, false), &body); err != nil {
		t.Fatal(err)
	}
	body["stop"] = []any{"STOP"}
	return wireJSON(body)
}

func chatInvalidArgumentsBody(t *testing.T) []byte {
	t.Helper()
	return wireJSON(map[string]any{
		"model": protocolRouteID, "max_tokens": 64,
		"tools": []any{map[string]any{"type": "function", "function": map[string]any{"name": "read_file", "parameters": map[string]any{"type": "object"}}}},
		"messages": []any{
			map[string]any{"role": "assistant", "content": nil, "tool_calls": []any{
				map[string]any{"id": "call_bad", "type": "function", "function": map[string]any{"name": "read_file", "arguments": "not-json"}},
			}},
			map[string]any{"role": "tool", "tool_call_id": "call_bad", "content": "x"},
			map[string]any{"role": "user", "content": "continue"},
		},
	})
}

func chatOrphanResultBody(t *testing.T) []byte {
	t.Helper()
	return wireJSON(map[string]any{
		"model": protocolRouteID, "max_tokens": 64,
		"messages": []any{
			map[string]any{"role": "tool", "tool_call_id": "missing", "content": "x"},
		},
	})
}

func messagesSignedHistoryBody(t *testing.T) []byte {
	t.Helper()
	return wireJSON(map[string]any{
		"model": protocolRouteID, "max_tokens": 64,
		"messages": []any{
			map[string]any{"role": "user", "content": "one"},
			map[string]any{"role": "assistant", "content": []any{
				map[string]any{"type": "thinking", "thinking": "private thought", "signature": "SIGNED_SENTINEL"},
				map[string]any{"type": "text", "text": "answer"},
			}},
			map[string]any{"role": "user", "content": "two"},
		},
	})
}

// TestProtocolCoreFieldLabelsReachClientAndLog pins Task A's field-shaped
// refusal contract through the real data listener: the client message names a
// fixed field, an unknown client key is never echoed, and the request log
// records the same fixed label. A genuinely unknown top-level sibling is no
// longer a refusal: it is stripped before conversion and never logged.
func TestProtocolCoreFieldLabelsReachClientAndLog(t *testing.T) {
	const sentinel = "FIELD_PRIVATE_SENTINEL"
	tests := []struct {
		name      string
		body      string
		wantField string
	}{
		{
			name:      "input item reference",
			body:      `{"model":"build","stream":false,"input":[{"type":"item_reference","id":"` + sentinel + `"}]}`,
			wantField: "item_reference",
		},
		{
			name:      "hosted input item type",
			body:      `{"model":"build","stream":false,"input":[{"type":"web_search_call_` + sentinel + `"}]}`,
			wantField: "input",
		},
		{
			name:      "hosted tool declaration",
			body:      `{"model":"build","stream":false,"input":"hi","tools":[{"type":"web_search_` + sentinel + `"}]}`,
			wantField: "tools",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newProtocolCore(t, protocol.OpenAIResponses, protocol.OpenAIChat)
			before := len(f.Upstream.Sends())
			status, _, raw := f.SendClient(t, protocol.OpenAIResponses, false, protocolSessionID, []byte(tc.body))
			if status != http.StatusBadRequest {
				t.Fatalf("status=%d body=%s", status, raw)
			}
			if !bytes.Contains(raw, []byte(tc.wantField)) {
				t.Fatalf("client message did not name %q: %s", tc.wantField, raw)
			}
			if bytes.Contains(raw, []byte(sentinel)) {
				t.Fatalf("client message echoed the client key or value: %s", raw)
			}
			if after := len(f.Upstream.Sends()); after != before {
				t.Fatalf("refused request dispatched %d upstream sends", after-before)
			}
			field, line := waitProtocolRequestLog(t, f, "unsupported_feature")
			if field != tc.wantField {
				t.Fatalf("log error_field=%q, want %q: %s", field, tc.wantField, line)
			}
			if strings.Contains(line, sentinel) {
				t.Fatalf("request log echoed the client key or value: %s", line)
			}
		})
	}
	t.Run("unknown top-level field", func(t *testing.T) {
		key := "private_extension_" + sentinel
		f := newProtocolCore(t, protocol.OpenAIResponses, protocol.OpenAIChat)
		setJSONReply(t, f, protocolUpstreamResponse(protocol.OpenAIChat, false, false))
		before := len(f.Upstream.Sends())
		status, _, raw := f.SendClient(t, protocol.OpenAIResponses, false, protocolSessionID,
			[]byte(`{"model":"build","stream":false,"input":"hi","`+key+`":true}`))
		if status != http.StatusOK {
			t.Fatalf("unknown top-level field status=%d body=%s", status, raw)
		}
		sends := f.Upstream.Sends()
		if len(sends) != before+1 {
			t.Fatalf("unknown top-level field sends=%d want=1", len(sends)-before)
		}
		if bytes.Contains(sends[before].Body, []byte(key)) || bytes.Contains(sends[before].Body, []byte(sentinel)) {
			t.Fatalf("unknown top-level field was forwarded: %s", sends[before].Body)
		}
		if bytes.Contains(raw, []byte(sentinel)) {
			t.Fatalf("client response echoed the client key or value: %s", raw)
		}
		waitForRequestLog(t, f, `"status":"completed"`)
		if strings.Contains(f.stderr.String(), sentinel) {
			t.Fatalf("request log echoed the client key or value: %s", f.stderr.String())
		}
	})
}

func waitProtocolRequestLog(t *testing.T, f *protocolCoreFixture, code string) (string, string) {
	t.Helper()
	deadline := time.Now().Add(waitBudget(5 * time.Second))
	for {
		for _, line := range strings.Split(strings.TrimSpace(f.stderr.String()), "\n") {
			var entry struct {
				Message    string `json:"msg"`
				ErrorCode  string `json:"error_code"`
				ErrorField string `json:"error_field"`
			}
			if json.Unmarshal([]byte(line), &entry) != nil || entry.Message != "request" || entry.ErrorCode != code {
				continue
			}
			return entry.ErrorField, line
		}
		if time.Now().After(deadline) {
			t.Fatalf("no request log with error_code %q: %s", code, f.stderr.String())
		}
		time.Sleep(5 * time.Millisecond)
	}
}
