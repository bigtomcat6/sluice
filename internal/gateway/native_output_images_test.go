package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"sluice/internal/protocol"
)

const outputImagePNG = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNk+M9QDwADhgGAWjR9awAAAABJRU5ErkJggg=="
const outputImageGIF = "R0lGODlhAQABAIAAAAAAAP///yH5BAEAAAAALAAAAAABAAEAAAIBRAA7"
const outputImageAVIF = "U1lOVEhFVElDLUFWSUY="

func outputImagePart() map[string]any {
	return outputImageDataURL("image/png", outputImagePNG)
}

func outputImageDataURL(mediaType, payload string) map[string]any {
	return map[string]any{
		"type": "image_url",
		"image_url": map[string]any{
			"url": "data:" + mediaType + ";base64," + payload,
		},
	}
}

func outputImageURL(url string) map[string]any {
	return map[string]any{
		"type": "image_url",
		"image_url": map[string]any{
			"url": url,
		},
	}
}

func outputImageHTTPS() map[string]any {
	return outputImageURL("https://images.example.test/generated.png")
}

func outputChatChunk(delta map[string]any, finish any) map[string]any {
	return map[string]any{
		"id": "chatcmpl-output-image", "object": "chat.completion.chunk",
		"created": 1, "model": "wire-model",
		"choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}},
	}
}

func outputChatSSE(frames ...map[string]any) []byte {
	var body bytes.Buffer
	for _, frame := range frames {
		encoded, err := json.Marshal(frame)
		if err != nil {
			panic(err)
		}
		body.WriteString("data: ")
		body.Write(encoded)
		body.WriteString("\n\n")
	}
	body.WriteString("data: [DONE]\n\n")
	return body.Bytes()
}

func outputRelayOptions(target protocol.ID, stream bool) RelayOptions {
	options := relayOpts("", testRequestID, stream)
	options.ClientProtocol = target
	options.UpstreamProtocol = protocol.OpenAIChat
	return options
}

func outputJSON(t *testing.T, data []byte) map[string]any {
	t.Helper()
	var document map[string]any
	if err := json.Unmarshal(data, &document); err != nil {
		t.Fatalf("output is not JSON: %v\n%s", err, data)
	}
	return document
}

func outputArray(t *testing.T, document map[string]any) []any {
	t.Helper()
	output, ok := document["output"].([]any)
	if !ok {
		t.Fatalf("Responses output = %#v", document["output"])
	}
	return output
}

func outputText(document map[string]any) string {
	output, _ := document["output"].([]any)
	var text strings.Builder
	for _, rawItem := range output {
		item, _ := rawItem.(map[string]any)
		if item["type"] != "message" {
			continue
		}
		content, _ := item["content"].([]any)
		for _, rawPart := range content {
			part, _ := rawPart.(map[string]any)
			if value, ok := part["text"].(string); ok {
				text.WriteString(value)
			}
		}
	}
	return text.String()
}

func messagesText(document map[string]any) string {
	content, _ := document["content"].([]any)
	var text strings.Builder
	for _, rawBlock := range content {
		block, _ := rawBlock.(map[string]any)
		if block["type"] == "text" {
			value, _ := block["text"].(string)
			text.WriteString(value)
		}
	}
	return text.String()
}

func outputEvents(t *testing.T, data []byte) []map[string]any {
	t.Helper()
	var events []map[string]any
	for _, event := range downstreamEvents(t, data) {
		if len(event.Data) == 0 || event.Data[0] != '{' {
			continue
		}
		var value map[string]any
		if err := json.Unmarshal(event.Data, &value); err != nil {
			t.Fatalf("downstream event is not JSON: %v\n%s", err, event.Data)
		}
		events = append(events, value)
	}
	return events
}

func outputCompleted(t *testing.T, events []map[string]any) map[string]any {
	t.Helper()
	for _, event := range events {
		if event["type"] == "response.completed" {
			response, _ := event["response"].(map[string]any)
			return response
		}
	}
	t.Fatal("missing response.completed")
	return nil
}

func TestDefaultGatewayNonStreamChatOutputImages(t *testing.T) {
	const notice = "An image was generated, but this interface cannot return it."
	cases := []struct {
		name       string
		message    map[string]any
		finish     string
		wantImage  string
		sourceText string
	}{
		{
			name: "image_only",
			message: map[string]any{
				"role": "assistant", "content": nil,
				"images": []any{outputImagePart()},
			},
			finish:    "stop",
			wantImage: outputImagePNG,
		},
		{
			name: "text_image",
			message: map[string]any{
				"role": "assistant",
				"content": []any{
					map[string]any{"type": "text", "text": "Here", "annotations": []any{}},
					outputImagePart(),
				},
			},
			finish:     "stop",
			wantImage:  outputImagePNG,
			sourceText: "Here",
		},
		{
			name: "tool_image",
			message: map[string]any{
				"role": "assistant", "content": nil,
				"images": []any{outputImagePart()},
				"tool_calls": []any{map[string]any{
					"id": "call_a", "type": "function",
					"function": map[string]any{"name": "lookup", "arguments": `{"q":1}`},
				}},
			},
			finish:    "tool_calls",
			wantImage: outputImagePNG,
		},
		{
			name: "tool_notice",
			message: map[string]any{
				"role": "assistant", "content": nil,
				"images": []any{outputImageURL("http://images.example.test/generated.png")},
				"tool_calls": []any{map[string]any{
					"id": "call_a", "type": "function",
					"function": map[string]any{"name": "lookup", "arguments": `{"q":1}`},
				}},
			},
			finish: "tool_calls",
		},
		{
			name: "gif",
			message: map[string]any{
				"role": "assistant", "content": nil,
				"images": []any{outputImageDataURL("image/gif", outputImageGIF)},
			},
			finish:    "stop",
			wantImage: outputImageGIF,
		},
		{
			name: "mislabeled_supported",
			message: map[string]any{
				"role": "assistant", "content": nil,
				"images": []any{outputImageDataURL("image/jpeg", outputImagePNG)},
			},
			finish:    "stop",
			wantImage: outputImagePNG,
		},
		{
			name: "https",
			message: map[string]any{
				"role": "assistant", "content": nil,
				"images": []any{outputImageHTTPS()},
			},
			finish: "stop",
		},
		{
			name: "http",
			message: map[string]any{
				"role": "assistant", "content": nil,
				"images": []any{outputImageURL("http://images.example.test/generated.png")},
			},
			finish: "stop",
		},
		{
			name: "avif",
			message: map[string]any{
				"role": "assistant", "content": nil,
				"images": []any{outputImageDataURL("image/avif", outputImageAVIF)},
			},
			finish: "stop",
		},
	}
	for _, target := range []protocol.ID{protocol.OpenAIResponses, protocol.AnthropicMessages} {
		for _, tc := range cases {
			t.Run(string(target)+"/"+tc.name, func(t *testing.T) {
				body, err := json.Marshal(map[string]any{
					"id": "chat_image", "model": "wire-model",
					"choices": []any{map[string]any{
						"index": 0, "message": tc.message, "finish_reason": tc.finish,
					}},
					"usage": map[string]any{"prompt_tokens": 5, "completion_tokens": 2},
				})
				if err != nil {
					t.Fatal(err)
				}
				result, rec, err := relayPrivacy(t, body, false, outputRelayOptions(target, false))
				if err != nil || result.TerminalState != TerminalCompleted {
					t.Fatalf("relay failed: terminal=%s error=%q err=%v", result.TerminalState, result.ErrorCode, err)
				}
				if !result.BusinessSuccess {
					t.Fatal("validated output image did not count as business success")
				}
				switch target {
				case protocol.OpenAIResponses:
					document := outputJSON(t, rec.Body.Bytes())
					wantText := tc.sourceText
					if tc.wantImage == "" {
						wantText += notice
					}
					if outputText(document) != wantText {
						t.Fatalf("text = %q, want %q", outputText(document), wantText)
					}
					images := outputImageItems(t, document)
					if tc.wantImage == "" {
						if len(images) != 0 {
							t.Fatalf("unexpected image items: %#v", images)
						}
					} else {
						if len(images) != 1 || images[0]["status"] != "completed" || images[0]["result"] != tc.wantImage {
							t.Fatalf("image item = %#v", images)
						}
					}
					if bytes.Contains(rec.Body.Bytes(), []byte("images.example.test")) ||
						bytes.Contains(rec.Body.Bytes(), []byte(outputImageAVIF)) ||
						bytes.Contains(rec.Body.Bytes(), []byte("data:image")) {
						t.Fatalf("Responses leaked the image source: %s", rec.Body.Bytes())
					}
					if tc.name == "tool_image" || tc.name == "tool_notice" {
						call := outputFunctionCall(t, document)
						if call["name"] != "lookup" || call["arguments"] != `{"q":1}` {
							t.Fatalf("tool item = %#v", call)
						}
					}
				case protocol.AnthropicMessages:
					document := outputJSON(t, rec.Body.Bytes())
					if messagesText(document) != tc.sourceText+notice {
						t.Fatalf("notice text = %q", messagesText(document))
					}
					if tc.name == "tool_image" || tc.name == "tool_notice" {
						content, _ := document["content"].([]any)
						if len(content) < 2 || content[1].(map[string]any)["type"] != "tool_use" {
							t.Fatalf("tool block = %#v", content)
						}
					}
					if bytes.Contains(rec.Body.Bytes(), []byte("images.example.test")) ||
						bytes.Contains(rec.Body.Bytes(), []byte(outputImagePNG)) ||
						bytes.Contains(rec.Body.Bytes(), []byte(outputImageGIF)) ||
						bytes.Contains(rec.Body.Bytes(), []byte(outputImageAVIF)) {
						t.Fatalf("Messages leaked image data: %s", rec.Body.Bytes())
					}
				}
			})
		}
	}
}

// outputImageItems returns every completed Responses image item.
func outputImageItems(t *testing.T, document map[string]any) []map[string]any {
	t.Helper()
	var images []map[string]any
	for _, raw := range outputArray(t, document) {
		item, _ := raw.(map[string]any)
		if item["type"] == "image_generation_call" {
			images = append(images, item)
		}
	}
	return images
}

func outputFunctionCall(t *testing.T, document map[string]any) map[string]any {
	t.Helper()
	for _, raw := range outputArray(t, document) {
		item, _ := raw.(map[string]any)
		if item["type"] == "function_call" {
			return item
		}
	}
	t.Fatal("missing function_call item")
	return nil
}

func TestDefaultGatewayStreamChatOutputImages(t *testing.T) {
	const notice = "An image was generated, but this interface cannot return it."
	cases := []struct {
		name          string
		delta         []map[string]any
		finish        string
		wantImage     string
		sourceText    string
		wantFirstText bool
	}{
		{
			name: "image_only",
			delta: []map[string]any{
				{"images": []any{outputImagePart()}},
			},
			finish:    "stop",
			wantImage: outputImagePNG,
		},
		{
			name: "text_image",
			delta: []map[string]any{
				{"content": []any{
					map[string]any{"type": "text", "text": "Here", "annotations": []any{}},
					outputImagePart(),
				}},
			},
			finish:        "stop",
			wantImage:     outputImagePNG,
			sourceText:    "Here",
			wantFirstText: true,
		},
		{
			name: "tool_image",
			delta: []map[string]any{
				{"tool_calls": []any{map[string]any{
					"index": 0, "id": "call_a", "type": "function",
					"function": map[string]any{"name": "lookup", "arguments": `{"q":`},
				}}},
				{"images": []any{outputImagePart()}},
				{"tool_calls": []any{map[string]any{
					"index": 0, "function": map[string]any{"arguments": `1}`},
				}}},
			},
			finish:    "tool_calls",
			wantImage: outputImagePNG,
		},
		{
			name: "tool_notice",
			delta: []map[string]any{
				{"tool_calls": []any{map[string]any{
					"index": 0, "id": "call_a", "type": "function",
					"function": map[string]any{"name": "lookup", "arguments": `{"q":`},
				}}},
				{"images": []any{outputImageURL("http://images.example.test/generated.png")}},
				{"tool_calls": []any{map[string]any{
					"index": 0, "function": map[string]any{"arguments": `1}`},
				}}},
			},
			finish: "tool_calls",
		},
		{
			name: "gif_images",
			delta: []map[string]any{
				{"images": []any{outputImageDataURL("image/gif", outputImageGIF)}},
			},
			finish:    "stop",
			wantImage: outputImageGIF,
		},
		{
			name: "mislabeled_content",
			delta: []map[string]any{
				{"content": []any{
					map[string]any{"type": "text", "text": "Here", "annotations": []any{}},
					outputImageDataURL("image/jpeg", outputImagePNG),
				}},
			},
			finish:        "stop",
			wantImage:     outputImagePNG,
			sourceText:    "Here",
			wantFirstText: true,
		},
		{
			name: "https",
			delta: []map[string]any{
				{"images": []any{outputImageHTTPS(), outputImageHTTPS()}},
			},
			finish: "stop",
		},
		{
			name: "http_images",
			delta: []map[string]any{
				{"images": []any{outputImageURL("http://images.example.test/generated.png")}},
			},
			finish: "stop",
		},
		{
			name: "avif_images",
			delta: []map[string]any{
				{"images": []any{outputImageDataURL("image/avif", outputImageAVIF)}},
			},
			finish: "stop",
		},
		{
			name: "avif_content",
			delta: []map[string]any{
				{"content": []any{
					map[string]any{"type": "text", "text": "Here", "annotations": []any{}},
					outputImageDataURL("image/avif", outputImageAVIF),
				}},
			},
			finish:        "stop",
			sourceText:    "Here",
			wantFirstText: true,
		},
	}
	for _, target := range []protocol.ID{protocol.OpenAIResponses, protocol.AnthropicMessages} {
		for _, tc := range cases {
			t.Run(string(target)+"/"+tc.name, func(t *testing.T) {
				frames := []map[string]any{outputChatChunk(map[string]any{"role": "assistant"}, nil)}
				for _, delta := range tc.delta {
					frames = append(frames, outputChatChunk(delta, nil))
				}
				frames = append(frames, outputChatChunk(map[string]any{}, tc.finish))
				result, rec, err := relayPrivacy(t, outputChatSSE(frames...), true, outputRelayOptions(target, true))
				if err != nil || result.TerminalState != TerminalCompleted {
					t.Fatalf("relay failed: terminal=%s error=%q err=%v", result.TerminalState, result.ErrorCode, err)
				}
				if !result.BusinessSuccess {
					t.Fatal("validated output image did not count as business success")
				}
				if got := result.FirstTextAt != nil; got != tc.wantFirstText {
					t.Fatalf("first answer text = %v, want %v", got, tc.wantFirstText)
				}
				events := outputEvents(t, rec.Body.Bytes())
				switch target {
				case protocol.OpenAIResponses:
					document := outputCompleted(t, events)
					wantText := tc.sourceText
					if tc.wantImage == "" {
						wantText += notice
					}
					if outputText(document) != wantText {
						t.Fatalf("text = %q, want %q", outputText(document), wantText)
					}
					images := outputImageItems(t, document)
					if tc.wantImage == "" {
						if len(images) != 0 {
							t.Fatalf("unexpected image items: %#v", images)
						}
					} else if len(images) != 1 || images[0]["result"] != tc.wantImage {
						t.Fatalf("image item = %#v", images)
					}
					if bytes.Contains(rec.Body.Bytes(), []byte("images.example.test")) ||
						bytes.Contains(rec.Body.Bytes(), []byte(outputImageAVIF)) ||
						bytes.Contains(rec.Body.Bytes(), []byte("data:image")) {
						t.Fatalf("Responses leaked the image source: %s", rec.Body.Bytes())
					}
					if tc.name == "tool_image" || tc.name == "tool_notice" {
						call := outputFunctionCall(t, document)
						if call["arguments"] != `{"q":1}` {
							t.Fatalf("tool arguments = %#v", call["arguments"])
						}
					}
					for index, event := range events {
						item, _ := event["item"].(map[string]any)
						if event["type"] == "response.output_item.added" && item["type"] == "image_generation_call" {
							next := events[index+1]
							if next["type"] != "response.output_item.done" || next["output_index"] != event["output_index"] {
								t.Fatalf("image added/done were not adjacent: %#v then %#v", event, next)
							}
						}
					}
				case protocol.AnthropicMessages:
					var text strings.Builder
					for _, event := range events {
						if event["type"] != "content_block_delta" {
							continue
						}
						delta, _ := event["delta"].(map[string]any)
						if value, ok := delta["text"].(string); ok {
							text.WriteString(value)
						}
					}
					if text.String() != tc.sourceText+notice {
						t.Fatalf("notice text = %q, want %q", text.String(), tc.sourceText+notice)
					}
					if bytes.Contains(rec.Body.Bytes(), []byte(outputImagePNG)) ||
						bytes.Contains(rec.Body.Bytes(), []byte(outputImageGIF)) ||
						bytes.Contains(rec.Body.Bytes(), []byte(outputImageAVIF)) ||
						bytes.Contains(rec.Body.Bytes(), []byte("images.example.test")) {
						t.Fatalf("Messages leaked image data: %s", rec.Body.Bytes())
					}
					if tc.name == "tool_image" || tc.name == "tool_notice" {
						var arguments strings.Builder
						for _, event := range events {
							if event["type"] != "content_block_delta" {
								continue
							}
							delta, _ := event["delta"].(map[string]any)
							if delta["type"] == "input_json_delta" {
								value, _ := delta["partial_json"].(string)
								arguments.WriteString(value)
							}
						}
						if arguments.String() != `{"q":1}` {
							t.Fatalf("tool arguments = %q", arguments.String())
						}
					}
				}
			})
		}
	}
}

func TestDefaultGatewayStreamHTTPSNoticeHasTextDelta(t *testing.T) {
	rec := httptest.NewRecorder()
	frames := []map[string]any{
		outputChatChunk(map[string]any{"role": "assistant"}, nil),
		outputChatChunk(map[string]any{"images": []any{outputImageHTTPS()}}, nil),
		outputChatChunk(map[string]any{}, "stop"),
	}
	result, err := Relay(context.Background(), rec, sseResponse(outputChatSSE(frames...)), outputRelayOptions(protocol.OpenAIResponses, true))
	if err != nil || result.TerminalState != TerminalCompleted {
		t.Fatalf("relay failed: terminal=%s error=%q err=%v", result.TerminalState, result.ErrorCode, err)
	}
	events := outputEvents(t, rec.Body.Bytes())
	found := false
	for _, event := range events {
		if event["type"] == "response.output_text.delta" &&
			event["delta"] == "An image was generated, but this interface cannot return it." {
			found = true
		}
	}
	if !found {
		t.Fatalf("missing HTTPS notice text delta: %s", rec.Body.Bytes())
	}
}

func TestDefaultGatewayChatImagePairsRequireNonStreamFinish(t *testing.T) {
	const body = `{"choices":[{"index":0,"message":{"role":"assistant","content":"answer"}}]}`
	for _, target := range []protocol.ID{protocol.OpenAIResponses, protocol.AnthropicMessages} {
		t.Run(string(target), func(t *testing.T) {
			result, _, err := relayPrivacy(t, []byte(body), false, outputRelayOptions(target, false))
			if err == nil || result.TerminalState != TerminalFailed || result.ErrorCode != CodeUpstreamProtocolMismatch {
				t.Fatalf("missing finish reason: terminal=%s code=%q err=%v", result.TerminalState, result.ErrorCode, err)
			}
		})
	}
}

func TestDefaultGatewayChatUnsupportedOutputImagesUseTheFixedNotice(t *testing.T) {
	const notice = "An image was generated, but this interface cannot return it."
	const httpURL = "http://images.example.test/generated.png"
	for _, target := range []protocol.ID{protocol.OpenAIResponses, protocol.AnthropicMessages} {
		for _, tc := range []struct {
			name   string
			fields map[string]any
			leak   string
		}{
			{"http_images", map[string]any{"content": nil, "images": []any{outputImageURL(httpURL)}}, httpURL},
			{"http_content", map[string]any{"content": []any{outputImageURL(httpURL)}}, httpURL},
			{"avif_images", map[string]any{"content": nil, "images": []any{outputImageDataURL("image/avif", outputImageAVIF)}}, outputImageAVIF},
			{"avif_content", map[string]any{"content": []any{outputImageDataURL("image/avif", outputImageAVIF)}}, outputImageAVIF},
		} {
			assertNotice := func(t *testing.T, body []byte, stream bool) {
				t.Helper()
				result, rec, err := relayPrivacy(t, body, stream, outputRelayOptions(target, stream))
				if err != nil || result.TerminalState != TerminalCompleted {
					t.Fatalf("notice conversion failed: terminal=%s code=%q err=%v", result.TerminalState, result.ErrorCode, err)
				}
				if !result.BusinessSuccess {
					t.Fatal("notice output did not count as business success")
				}
				if stream && result.FirstTextAt != nil {
					t.Fatal("notice-only output was counted as answer text")
				}
				if strings.Contains(rec.Body.String(), tc.leak) {
					t.Fatal("unsupported image source leaked into the notice")
				}
				switch target {
				case protocol.OpenAIResponses:
					var document map[string]any
					if stream {
						document = outputCompleted(t, outputEvents(t, rec.Body.Bytes()))
					} else {
						document = outputJSON(t, rec.Body.Bytes())
					}
					if outputText(document) != notice {
						t.Fatalf("Responses notice = %q", outputText(document))
					}
					if len(outputImageItems(t, document)) != 0 {
						t.Fatalf("Responses emitted an image item: %s", rec.Body.Bytes())
					}
				case protocol.AnthropicMessages:
					text := ""
					if stream {
						for _, event := range outputEvents(t, rec.Body.Bytes()) {
							if event["type"] != "content_block_delta" {
								continue
							}
							delta, _ := event["delta"].(map[string]any)
							if value, ok := delta["text"].(string); ok {
								text += value
							}
						}
					} else {
						text = messagesText(outputJSON(t, rec.Body.Bytes()))
					}
					if text != notice {
						t.Fatalf("Messages notice = %q", text)
					}
				}
			}
			t.Run(string(target)+"/"+tc.name+"/nonstream", func(t *testing.T) {
				body, err := json.Marshal(map[string]any{"choices": []any{
					map[string]any{"index": 0, "message": tc.fields, "finish_reason": "stop"},
				}})
				if err != nil {
					t.Fatal(err)
				}
				assertNotice(t, body, false)
			})
			t.Run(string(target)+"/"+tc.name+"/stream", func(t *testing.T) {
				assertNotice(t, outputChatSSE(outputChatChunk(tc.fields, nil), outputChatChunk(nil, "stop")), true)
			})
		}
	}
}

func TestDefaultGatewayResponsesStreamKeepsTextOnEachSideOfImage(t *testing.T) {
	const notice = "An image was generated, but this interface cannot return it."
	for _, tc := range []struct {
		name, kind, text string
		image            map[string]any
	}{
		{"inline", "image_generation_call", "", outputImagePart()},
		{"https", "message", notice, outputImageHTTPS()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			content := []any{
				map[string]any{"type": "text", "text": "before"}, tc.image,
				map[string]any{"type": "text", "text": "after"},
			}
			wire := outputChatSSE(outputChatChunk(map[string]any{"content": content}, nil), outputChatChunk(nil, "stop"))
			result, rec, err := relayPrivacy(t, wire, true, outputRelayOptions(protocol.OpenAIResponses, true))
			if err != nil || result.TerminalState != TerminalCompleted {
				t.Fatalf("relay failed: terminal=%s code=%q err=%v", result.TerminalState, result.ErrorCode, err)
			}
			events := outputEvents(t, rec.Body.Bytes())
			output := outputArray(t, outputCompleted(t, events))
			wantKinds := []string{"message", tc.kind, "message"}
			wantText := []string{"before", tc.text, "after"}
			if len(output) != len(wantKinds) {
				t.Fatalf("completed output = %#v", output)
			}
			for index, raw := range output {
				item := raw.(map[string]any)
				text := outputText(map[string]any{"output": []any{item}})
				if item["type"] != wantKinds[index] || text != wantText[index] {
					t.Fatalf("output slot %d: kind=%q text=%q", index, item["type"], text)
				}
			}
			var doneIndices []float64
			for _, event := range events {
				if event["type"] == "response.output_item.done" {
					doneIndices = append(doneIndices, event["output_index"].(float64))
				}
			}
			if len(doneIndices) != 3 || doneIndices[0] != 0 || doneIndices[1] != 1 || doneIndices[2] != 2 {
				t.Fatalf("output_item.done indices = %v", doneIndices)
			}
		})
	}
}
