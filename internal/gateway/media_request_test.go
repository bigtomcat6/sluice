package gateway

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"sluice/internal/configured"
	"sluice/internal/protocol"
	"sluice/internal/requestbudget"
)

func mediaTestPayload(kind string) string {
	switch kind {
	case "png":
		return base64.StdEncoding.EncodeToString([]byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a})
	case "jpeg":
		return base64.StdEncoding.EncodeToString([]byte{0xff, 0xd8, 0xff})
	}
	return ""
}

func mediaTestDataURL(mediaType, payload string) string {
	return "data:" + mediaType + ";base64," + payload
}

type mediaTestChatPart struct {
	Type     string `json:"type"`
	Text     string `json:"text"`
	ImageURL struct {
		URL    string `json:"url"`
		Detail string `json:"detail"`
	} `json:"image_url"`
}

func mediaTestChatContent(t *testing.T, body json.RawMessage, messageIndex int) []mediaTestChatPart {
	t.Helper()
	top := selectedBodyTop(t, body)
	var messages []json.RawMessage
	if err := json.Unmarshal(top["messages"], &messages); err != nil {
		t.Fatalf("decode messages: %v", err)
	}
	var message struct {
		Content json.RawMessage `json:"content"`
	}
	if err := json.Unmarshal(messages[messageIndex], &message); err != nil {
		t.Fatalf("decode message: %v", err)
	}
	var parts []mediaTestChatPart
	if err := json.Unmarshal(message.Content, &parts); err != nil {
		t.Fatalf("decode content: %v", err)
	}
	return parts
}

func TestMediaGatewayAudit(t *testing.T) {
	png := mediaTestPayload("png")
	jpeg := mediaTestPayload("jpeg")
	pngURL := mediaTestDataURL("image/png", png)
	signedURL := "https://images.example.invalid/cat.png?X-Signature=a%2Fb&x=1"
	chatTarget := configured.Route{API: "openai-compatible", UpstreamModel: "wire", Limit: configured.Limit{Output: 1000}}
	anthropicTarget := configured.Route{API: "anthropic-messages", UpstreamModel: "wire", Limit: configured.Limit{Output: 1000}}
	responsesTarget := configured.Route{API: "openai-responses", UpstreamModel: "wire", Limit: configured.Limit{Output: 1000}}
	geminiTarget := configured.Route{API: "gemini", UpstreamModel: "wire", Limit: configured.Limit{Output: 1000}}

	t.Run("chat raw images keep their source and order", func(t *testing.T) {
		raw := `{"model":"router","messages":[` +
			`{"role":"user","content":[` +
			`{"type":"text","text":"before"},` +
			`{"type":"image_url","image_url":{"url":"` + signedURL + `"}},` +
			`{"type":"text","text":"middle"},` +
			`{"type":"image_url","image_url":{"url":"` + pngURL + `","detail":"high"}}]},` +
			`{"role":"assistant","content":null,"tool_calls":[{"id":"one","type":"function",` +
			`"function":{"name":"f","arguments":"{\"type\":\"image_url\",\"image_url\":{\"url\":\"https://tool.invalid/x.png\"}}"}}]},` +
			`{"role":"tool","tool_call_id":"one","content":"1"}]}`
		req, err := ValidateRequest([]byte(raw))
		if err != nil {
			t.Fatalf("valid user image rejected: %v", err)
		}
		body, err := ValidateSelectedRequest(req, chatTarget)
		if err != nil {
			t.Fatalf("valid user image not selected: %v", err)
		}
		parts := mediaTestChatContent(t, body, 0)
		if len(parts) != 4 || parts[0].Type != "text" || parts[0].Text != "before" ||
			parts[1].Type != "image_url" || parts[1].ImageURL.URL != signedURL || parts[1].ImageURL.Detail != "" ||
			parts[2].Type != "text" || parts[2].Text != "middle" ||
			parts[3].Type != "image_url" || parts[3].ImageURL.URL != pngURL || parts[3].ImageURL.Detail != "high" {
			t.Fatalf("Chat raw image source or order changed: %+v", parts)
		}
		top := selectedBodyTop(t, body)
		var messages []struct {
			ToolCalls []struct {
				Function struct {
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		}
		if err := json.Unmarshal(top["messages"], &messages); err != nil {
			t.Fatal(err)
		}
		arguments := `{"type":"image_url","image_url":{"url":"https://tool.invalid/x.png"}}`
		if len(messages) != 3 || len(messages[1].ToolCalls) != 1 || messages[1].ToolCalls[0].Function.Arguments != arguments {
			t.Fatalf("tool argument media-like text was treated as media: %s", top["messages"])
		}
	})

	t.Run("chat admission rejects media outside the user image slot", func(t *testing.T) {
		for _, tc := range []struct {
			name, body, code string
		}{
			{"system image", `{"model":"router","messages":[{"role":"system","content":[{"type":"image_url","image_url":{"url":"` + signedURL + `"}}]}]}`, CodeUnsupportedContent},
			{"assistant image", `{"model":"router","messages":[{"role":"assistant","content":[{"type":"image_url","image_url":{"url":"` + signedURL + `"}}]}]}`, CodeUnsupportedContent},
			{"nested image url object", `{"model":"router","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":{"url":"` + signedURL + `"}}}]}]}`, CodeInvalidMessages},
			{"non-string image url", `{"model":"router","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":1}}]}]}`, CodeInvalidMessages},
			{"null image detail", `{"model":"router","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"` + signedURL + `","detail":null}}]}]}`, CodeUnsupportedContent},
			{"empty image detail", `{"model":"router","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"` + signedURL + `","detail":""}}]}]}`, CodeUnsupportedContent},
			{"unknown image detail", `{"model":"router","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"` + signedURL + `","detail":"original"}}]}]}`, CodeUnsupportedContent},
			{"unsupported data url media", `{"model":"router","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"data:image/gif;base64,R0lGODlh"}}]}]}`, CodeUnsupportedContent},
			{"provider file url", `{"model":"router","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"https://api.openai.com/v1/files/file-abc/content"}}]}]}`, CodeUnsupportedContent},
			{"encoded openai file url", `{"model":"router","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"https://api.openai.com/v1/%66iles/file-abc/content"}}]}]}`, CodeUnsupportedContent},
			{"encoded anthropic file url", `{"model":"router","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"https://api.anthropic.com/v1/%66iles/file-abc/content"}}]}]}`, CodeUnsupportedContent},
			{"encoded gemini file url", `{"model":"router","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"https://generativelanguage.googleapis.com/v1beta/%66iles/abc"}}]}]}`, CodeUnsupportedContent},
			{"file id part", `{"model":"router","messages":[{"role":"user","content":[{"type":"file","file":{"file_id":"file-1"}}]}]}`, ""},
			{"audio part with unsupported field", `{"model":"router","messages":[{"role":"user","content":[{"type":"input_audio","input_audio":{"data":"AA==","format":"wav","url":"https://audio.invalid/a.wav"}}]}]}`, CodeUnsupportedContent},
			{"audio part outside user", `{"model":"router","messages":[{"role":"assistant","content":[{"type":"input_audio","input_audio":{"data":"AA==","format":"wav"}}]}]}`, CodeUnsupportedContent},
			{"missing image source", `{"model":"router","messages":[{"role":"user","content":[{"type":"image_url"}]}]}`, CodeInvalidMessages},
			{"string image source", `{"model":"router","messages":[{"role":"user","content":[{"type":"image_url","image_url":"` + signedURL + `"}]}]}`, CodeInvalidMessages},
		} {
			t.Run(tc.name, func(t *testing.T) {
				req, err := ValidateRequest([]byte(tc.body))
				if err == nil || req.Body != nil {
					t.Fatalf("unsupported image shape admitted: %+v", req)
				}
				if tc.code != "" {
					wantSelectedCode(t, err, tc.code)
				}
			})
		}
	})

	t.Run("chat image strips unknown siblings before selection", func(t *testing.T) {
		for _, content := range []string{
			`{"type":"image_url","note":"x","image_url":{"url":"` + signedURL + `"}}`,
			`{"type":"image_url","image_url":{"url":"` + signedURL + `","file_id":"file-1"}}`,
		} {
			req, err := ValidateRequest([]byte(`{"model":"router","messages":[{"role":"user","content":[` + content + `]}]}`))
			if err != nil {
				t.Fatalf("unknown image sibling blocked admission: %v", err)
			}
			body, err := ValidateSelectedRequest(req, chatTarget)
			if err != nil {
				t.Fatalf("unknown image sibling blocked selection: %v", err)
			}
			if bytes.Contains(body, []byte(`"note"`)) || bytes.Contains(body, []byte("file-1")) {
				t.Fatalf("unknown image sibling reached the target: %s", body)
			}
			if !bytes.Contains(body, []byte(signedURL)) {
				t.Fatalf("known image URL lost beside a stripped sibling: %s", body)
			}
		}
	})

	t.Run("tool image moves after the tool result", func(t *testing.T) {
		raw := `{"model":"router","messages":[{"role":"assistant","content":null,"tool_calls":[{"id":"one","type":"function","function":{"name":"f","arguments":""}}]},{"role":"tool","tool_call_id":"one","content":[{"type":"image_url","image_url":{"url":"` + signedURL + `"}}]}]}`
		req, err := ValidateRequest([]byte(raw))
		if err != nil {
			t.Fatalf("tool image was not relocated: %v", err)
		}
		var top map[string]json.RawMessage
		if err := json.Unmarshal(req.Body, &top); err != nil {
			t.Fatal(err)
		}
		var messages []struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		}
		if err := json.Unmarshal(top["messages"], &messages); err != nil {
			t.Fatal(err)
		}
		if len(messages) != 3 || messages[1].Role != "tool" || messages[2].Role != "user" {
			t.Fatalf("relocated message order: %+v", messages)
		}
		if !bytes.Contains(messages[1].Content, []byte("Images from this tool result follow.")) ||
			bytes.Contains(messages[1].Content, []byte("image_url")) {
			t.Fatalf("tool content kept the image or lost its note: %s", messages[1].Content)
		}
		if !bytes.Contains(messages[2].Content, []byte(signedURL)) {
			t.Fatalf("image bytes were not preserved in the user message: %s", messages[2].Content)
		}
	})

	t.Run("parallel tool images move once after the whole batch", func(t *testing.T) {
		raw := `{"model":"router","messages":[` +
			`{"role":"user","content":"look"},` +
			`{"role":"assistant","content":null,"tool_calls":[` +
			`{"id":"one","type":"function","function":{"name":"f","arguments":"{}"}},` +
			`{"id":"two","type":"function","function":{"name":"g","arguments":"{}"}}]},` +
			`{"role":"tool","tool_call_id":"one","content":[{"type":"text","text":"one"},{"type":"image_url","image_url":{"url":"` + signedURL + `"}}]},` +
			`{"role":"tool","tool_call_id":"two","content":[{"type":"image_url","image_url":{"url":"` + pngURL + `"}}]},` +
			`{"role":"assistant","content":"done"}]}`
		req, err := ValidateRequest([]byte(raw))
		if err != nil {
			t.Fatalf("legal parallel tool batch rejected: %v", err)
		}
		if req.TurnKind != "continuation" {
			t.Fatalf("turn kind=%q", req.TurnKind)
		}
		var top map[string]json.RawMessage
		if err := json.Unmarshal(req.Body, &top); err != nil {
			t.Fatal(err)
		}
		var messages []struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		}
		if err := json.Unmarshal(top["messages"], &messages); err != nil {
			t.Fatal(err)
		}
		if len(messages) != 6 || messages[0].Role != "user" || messages[1].Role != "assistant" ||
			messages[2].Role != "tool" || messages[3].Role != "tool" || messages[4].Role != "user" || messages[5].Role != "assistant" {
			t.Fatalf("parallel batch message order: %+v", messages)
		}
		if bytes.Contains(messages[2].Content, []byte("image_url")) || bytes.Contains(messages[3].Content, []byte("image_url")) {
			t.Fatalf("a tool result kept its image: %s %s", messages[2].Content, messages[3].Content)
		}
		if !bytes.Contains(messages[2].Content, []byte(`"text":"one"`)) {
			t.Fatalf("text tool result lost its text: %s", messages[2].Content)
		}
		if !bytes.Contains(messages[3].Content, []byte("Images from this tool result follow.")) {
			t.Fatalf("image-only tool result lost its note: %s", messages[3].Content)
		}
		merged := string(messages[4].Content)
		first, second := strings.Index(merged, signedURL), strings.Index(merged, pngURL)
		if first < 0 || second < 0 || first > second {
			t.Fatalf("batch images not in one ordered user message: %s", merged)
		}
		if strings.Count(string(req.Body), signedURL) != 1 || strings.Count(string(req.Body), pngURL) != 1 {
			t.Fatalf("tool image bytes were duplicated or dropped: %s", req.Body)
		}
	})

	t.Run("overlay images are audited on the effective body", func(t *testing.T) {
		plain := selectedChatRequest(t, `{"model":"router","messages":[{"role":"user","content":"plain"}]}`)
		introduce := chatTarget
		introduce.ModelBody = map[string]json.RawMessage{"messages": json.RawMessage(
			`[{"role":"user","content":[{"type":"text","text":"overlay"},{"type":"image_url","image_url":{"url":"` + signedURL + `"}}]}]`)}
		body, err := ValidateSelectedRequest(plain, introduce)
		if err != nil || !bytes.Contains(body, []byte(signedURL)) || bytes.Contains(body, []byte(`"plain"`)) {
			t.Fatalf("overlay image was not audited and kept: %v %s", err, body)
		}

		original := selectedChatRequest(t, `{"model":"router","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"`+pngURL+`"}}]}]}`)
		replace := chatTarget
		replace.EndpointBody = map[string]json.RawMessage{"messages": json.RawMessage(
			`[{"role":"user","content":[{"type":"image_url","image_url":{"url":"` + signedURL + `"}}]}]`)}
		body, err = ValidateSelectedRequest(original, replace)
		if err != nil || !bytes.Contains(body, []byte(signedURL)) || bytes.Contains(body, []byte(pngURL)) {
			t.Fatalf("overlay replacement image was not audited: %v %s", err, body)
		}

		for _, tc := range []struct {
			name, messages string
			ok             bool
		}{
			{"assistant overlay image", `[{"role":"assistant","content":[{"type":"image_url","image_url":{"url":"` + signedURL + `"}}]}]`, false},
			{"file overlay part", `[{"role":"user","content":[{"type":"file","file":{"file_id":"file-1"}}]}]`, false},
			{"unknown overlay image field", `[{"role":"user","content":[{"type":"image_url","image_url":{"url":"` + signedURL + `","file_id":"file-1"}}]}]`, true},
			{"empty overlay image detail", `[{"role":"user","content":[{"type":"image_url","image_url":{"url":"` + signedURL + `","detail":""}}]}]`, false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				route := chatTarget
				route.ProviderBody = map[string]json.RawMessage{"messages": json.RawMessage(tc.messages)}
				selected, err := ValidateSelectedRequestResult(plain, route)
				if tc.ok {
					if err != nil {
						t.Fatalf("trusted overlay member blocked selection: %v", err)
					}
					// Provider/config overlays are trusted target input: the unknown
					// sibling is forwarded as assembled, not treated as an inbound
					// unknown member and not counted in the source losses.
					if !bytes.Contains(selected.Body, []byte(signedURL)) || !bytes.Contains(selected.Body, []byte("file-1")) {
						t.Fatalf("overlay image source changed: %s", selected.Body)
					}
					if slices.Contains(selected.Lossy, protocol.LossUnknownField) {
						t.Fatalf("trusted overlay member was counted as inbound unknown: %v", selected.Lossy)
					}
					return
				}
				if err == nil || selected.Body != nil {
					t.Fatalf("overlay introduced unsupported media: %s", selected.Body)
				}
				wantSelectedCode(t, err, CodeUnsupportedContent)
			})
		}
	})

	t.Run("selected conversions keep image bytes and detail", func(t *testing.T) {
		chat := selectedChatRequest(t, `{"model":"router","messages":[{"role":"user","content":[`+
			`{"type":"text","text":"before"},`+
			`{"type":"image_url","image_url":{"url":"`+pngURL+`"}},`+
			`{"type":"image_url","image_url":{"url":"`+signedURL+`"}},`+
			`{"type":"text","text":"after"}]}]}`)
		body, err := ValidateSelectedRequest(chat, anthropicTarget)
		if err != nil {
			t.Fatalf("Chat image to Messages rejected: %v", err)
		}
		var messages struct {
			Messages []struct {
				Role    string `json:"role"`
				Content []struct {
					Type   string `json:"type"`
					Text   string `json:"text"`
					Source struct {
						Type      string `json:"type"`
						MediaType string `json:"media_type"`
						Data      string `json:"data"`
						URL       string `json:"url"`
					} `json:"source"`
				} `json:"content"`
			} `json:"messages"`
		}
		if err := json.Unmarshal(body, &messages); err != nil || len(messages.Messages) != 1 {
			t.Fatalf("decode Messages body: %v %s", err, body)
		}
		content := messages.Messages[0].Content
		if len(content) != 4 || content[0].Type != "text" || content[0].Text != "before" ||
			content[1].Type != "image" || content[1].Source.Type != "base64" ||
			content[1].Source.MediaType != "image/png" || content[1].Source.Data != png ||
			content[2].Type != "image" || content[2].Source.Type != "url" || content[2].Source.URL != signedURL ||
			content[3].Type != "text" || content[3].Text != "after" {
			t.Fatalf("Chat image did not convert byte for byte: %+v", content)
		}

		messagesSource := nativeRequest(t, configured.RequestContext{Protocol: protocol.AnthropicMessages},
			`{"model":"router","max_tokens":10,"messages":[{"role":"user","content":[`+
				`{"type":"text","text":"before"},`+
				`{"type":"image","source":{"type":"base64","media_type":"image/jpeg","data":"`+jpeg+`"}},`+
				`{"type":"text","text":"after"}]}]}`)
		body, err = ValidateSelectedRequest(messagesSource, geminiTarget)
		if err != nil {
			t.Fatalf("Messages image to Gemini rejected: %v", err)
		}
		var gemini struct {
			Contents []struct {
				Parts []struct {
					Text       string `json:"text"`
					InlineData struct {
						MimeType string `json:"mimeType"`
						Data     string `json:"data"`
					} `json:"inlineData"`
				} `json:"parts"`
			} `json:"contents"`
		}
		if err := json.Unmarshal(body, &gemini); err != nil || len(gemini.Contents) != 1 {
			t.Fatalf("decode Gemini body: %v %s", err, body)
		}
		parts := gemini.Contents[0].Parts
		if len(parts) != 3 || parts[0].Text != "before" || parts[1].InlineData.MimeType != "image/jpeg" ||
			parts[1].InlineData.Data != jpeg || parts[2].Text != "after" {
			t.Fatalf("Messages image did not convert byte for byte: %+v", parts)
		}

		detailed := selectedChatRequest(t, `{"model":"router","messages":[{"role":"user","content":[`+
			`{"type":"image_url","image_url":{"url":"`+signedURL+`","detail":"high"}}]}]}`)
		body, err = ValidateSelectedRequest(detailed, responsesTarget)
		if err != nil || !bytes.Contains(body, []byte(`"detail":"high"`)) ||
			!bytes.Contains(body, []byte(`"image_url":"`+signedURL+`"`)) {
			t.Fatalf("Chat detail did not convert to Responses: %v %s", err, body)
		}
		responsesDetailed := nativeRequest(t, configured.RequestContext{Protocol: protocol.OpenAIResponses},
			`{"model":"router","input":[{"type":"message","role":"user","content":[`+
				`{"type":"input_image","image_url":"`+signedURL+`","detail":"low"}]}]}`)
		body, err = ValidateSelectedRequest(responsesDetailed, chatTarget)
		if err != nil {
			t.Fatalf("Responses detail to Chat rejected: %v", err)
		}
		chatParts := mediaTestChatContent(t, body, 0)
		if len(chatParts) != 1 || chatParts[0].ImageURL.URL != signedURL || chatParts[0].ImageURL.Detail != "low" {
			t.Fatalf("Responses detail did not survive Chat conversion: %+v", chatParts)
		}
		for name, route := range map[string]configured.Route{"messages": anthropicTarget, "gemini": geminiTarget} {
			if _, err := ValidateSelectedRequest(detailed, route); err == nil {
				t.Fatalf("Chat detail converted to %s", name)
			} else {
				wantSelectedCode(t, err, CodeUnsupportedFeature)
			}
		}
	})

	t.Run("effective and converted bodies keep the request budget", func(t *testing.T) {
		// A small injected bound exercises the same boundary without allocating
		// a production-sized body.
		const cap = int64(4 << 20)
		limits := requestbudget.Limits{HardCap: cap}

		plain := selectedChatRequestWithin(t, `{"model":"router","messages":[{"role":"user","content":"x"}]}`, limits)
		overlaid := chatTarget
		overlaid.ModelBody = map[string]json.RawMessage{
			"padding": json.RawMessage(`"` + strings.Repeat("a", int(cap)) + `"`),
		}
		if body, err := ValidateSelectedRequest(plain, overlaid); err == nil || body != nil {
			t.Fatalf("overlay grew the selected body past the budget: %s", body)
		} else {
			wantSelectedCode(t, err, CodeBudgetUnavailable)
		}

		// Gemini inline bytes are bare base64; converting them to an Anthropic
		// source adds the source envelope without changing the image bytes. The
		// conversion reserves four body copies plus one MiB, so a body at a
		// quarter of the cap has no admissible envelope and is refused before any
		// codec allocates its output.
		head := `{"contents":[{"role":"user","parts":[{"text":"`
		tail := `"},{"inlineData":{"mimeType":"image/jpeg","data":"` + jpeg + `"}}]}]}`
		pad := int(cap/4) - len(head) - len(tail)
		if pad < 0 {
			t.Fatal("conversion fixture exceeds the budget before padding")
		}
		geminiBody := head + strings.Repeat("a", pad) + tail
		if int64(len(geminiBody)) != cap/4 {
			t.Fatalf("conversion fixture is %d bytes", len(geminiBody))
		}
		geminiRequest := nativeRequestWithin(t, configured.RequestContext{Protocol: protocol.Gemini, EndpointID: "media"}, geminiBody, limits)
		if body, err := ValidateSelectedRequest(geminiRequest, anthropicTarget); err == nil || body != nil {
			t.Fatalf("converted growth exceeded the budget but was admitted: %d bytes", len(body))
		} else {
			wantSelectedCode(t, err, CodeBudgetUnavailable)
		}
	})
}
