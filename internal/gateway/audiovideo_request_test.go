package gateway

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"testing"

	"sluice/internal/configured"
	"sluice/internal/protocol"
)

func avRequestWAV() string {
	raw := []byte{'R', 'I', 'F', 'F', 0x24, 0x00, 0x00, 0x00, 'W', 'A', 'V', 'E',
		'f', 'm', 't', ' ', 0x10, 0x00, 0x00, 0x00}
	raw = append(raw, []byte("synthetic-gateway-wav")...)
	return base64.StdEncoding.EncodeToString(raw)
}

func avRequestMP4() string {
	raw := []byte{0x00, 0x00, 0x00, 0x18, 'f', 't', 'y', 'p', 'i', 's', 'o', 'm'}
	raw = append(raw, []byte("synthetic-gateway-mp4")...)
	return base64.StdEncoding.EncodeToString(raw)
}

func avRequestChatBody(part string) string {
	return `{"model":"router","messages":[{"role":"user","content":[` +
		`{"type":"text","text":"before"},` + part + `]}]}`
}

func TestMediaAudioVideoAdmission(t *testing.T) {
	wav := avRequestWAV()
	mp4 := avRequestMP4()
	chatTarget := configured.Route{API: "openai-compatible", UpstreamModel: "wire", Limit: configured.Limit{Output: 1000}}
	geminiTarget := configured.Route{API: "gemini", UpstreamModel: "wire", Limit: configured.Limit{Output: 1000}}

	t.Run("chat user audio keeps its native format and bytes", func(t *testing.T) {
		raw := avRequestChatBody(`{"type":"input_audio","input_audio":{"data":"` + wav + `","format":"wav"}}`)
		req, err := ValidateRequest([]byte(raw))
		if err != nil {
			t.Fatalf("valid Chat audio rejected: %v", err)
		}
		body, err := ValidateSelectedRequest(req, chatTarget)
		if err != nil {
			t.Fatalf("valid Chat audio not selected: %v", err)
		}
		top := selectedBodyTop(t, body)
		var messages []struct {
			Content []struct {
				Type       string `json:"type"`
				Text       string `json:"text"`
				InputAudio struct {
					Data   string `json:"data"`
					Format string `json:"format"`
				} `json:"input_audio"`
			} `json:"content"`
		}
		if err := json.Unmarshal(top["messages"], &messages); err != nil || len(messages) != 1 {
			t.Fatalf("decode Chat audio body: %v %s", err, body)
		}
		parts := messages[0].Content
		if len(parts) != 2 || parts[0].Type != "text" || parts[0].Text != "before" ||
			parts[1].Type != "input_audio" || parts[1].InputAudio.Data != wav ||
			parts[1].InputAudio.Format != "wav" {
			t.Fatalf("Chat audio source or order changed: %+v", parts)
		}
	})

	t.Run("chat audio rejects every non-native field and role", func(t *testing.T) {
		for _, tc := range []struct {
			name, body, code string
		}{
			{"system audio", `{"model":"router","messages":[{"role":"system","content":[{"type":"input_audio","input_audio":{"data":"` + wav + `","format":"wav"}}]}]}`, CodeUnsupportedContent},
			{"assistant audio", `{"model":"router","messages":[{"role":"assistant","content":[{"type":"input_audio","input_audio":{"data":"` + wav + `","format":"wav"}}]}]}`, CodeUnsupportedContent},
			{"tool audio", `{"model":"router","messages":[{"role":"assistant","content":null,"tool_calls":[{"id":"one","type":"function","function":{"name":"f","arguments":""}}]},{"role":"tool","tool_call_id":"one","content":[{"type":"input_audio","input_audio":{"data":"` + wav + `","format":"wav"}}]}]}`, CodeUnsupportedContent},
			{"output audio type", avRequestChatBody(`{"type":"audio","audio":{"data":"` + wav + `","format":"wav"}}`), CodeUnsupportedContent},
			{"audio URL field", avRequestChatBody(`{"type":"input_audio","input_audio":{"data":"` + wav + `","format":"wav","url":"https://audio.invalid/a.wav"}}`), CodeUnsupportedContent},
			{"null input audio", avRequestChatBody(`{"type":"input_audio","input_audio":null}`), CodeUnsupportedContent},
			{"missing data", avRequestChatBody(`{"type":"input_audio","input_audio":{"format":"wav"}}`), CodeInvalidMessages},
			{"null data", avRequestChatBody(`{"type":"input_audio","input_audio":{"data":null,"format":"wav"}}`), CodeUnsupportedContent},
			{"number data", avRequestChatBody(`{"type":"input_audio","input_audio":{"data":1,"format":"wav"}}`), CodeInvalidMessages},
			{"unsupported format", avRequestChatBody(`{"type":"input_audio","input_audio":{"data":"` + wav + `","format":"ogg"}}`), CodeUnsupportedContent},
			{"data URL audio", avRequestChatBody(`{"type":"input_audio","input_audio":{"data":"data:audio/wav;base64,` + wav + `","format":"wav"}}`), CodeUnsupportedContent},
			{"invalid audio base64", avRequestChatBody(`{"type":"input_audio","input_audio":{"data":"not-base64","format":"wav"}}`), CodeInvalidMessages},
		} {
			t.Run(tc.name, func(t *testing.T) {
				req, err := ValidateRequest([]byte(tc.body))
				if err == nil || req.Body != nil {
					t.Fatalf("unsupported audio shape admitted: %+v", req)
				}
				wantSelectedCode(t, err, tc.code)
			})
		}
	})

	t.Run("chat audio strips unknown siblings before selection", func(t *testing.T) {
		for _, part := range []string{
			`{"type":"input_audio","note":"x","input_audio":{"data":"` + wav + `","format":"wav"}}`,
			`{"type":"input_audio","input_audio":{"id":"file-1","data":"` + wav + `","format":"wav"}}`,
			`{"type":"input_audio","input_audio":{"file":{"file_id":"file-1"},"data":"` + wav + `","format":"wav"}}`,
		} {
			req, err := ValidateRequest([]byte(avRequestChatBody(part)))
			if err != nil {
				t.Fatalf("unknown audio sibling blocked admission: %v", err)
			}
			body, err := ValidateSelectedRequest(req, chatTarget)
			if err != nil {
				t.Fatalf("unknown audio sibling blocked selection: %v", err)
			}
			for _, gone := range []string{`"note"`, `"id"`, `"file"`, "file-1"} {
				if bytes.Contains(body, []byte(gone)) {
					t.Fatalf("unknown audio sibling %s reached the target: %s", gone, body)
				}
			}
			if !bytes.Contains(body, []byte(wav)) || !bytes.Contains(body, []byte(`"format":"wav"`)) {
				t.Fatalf("known audio data lost beside a stripped sibling: %s", body)
			}
		}
	})

	t.Run("gemini audio and video keep native bytes and metadata", func(t *testing.T) {
		raw := `{"contents":[{"role":"user","parts":[{"text":"before"},` +
			`{"inlineData":{"mimeType":"audio/wav","data":"` + wav + `"}},` +
			`{"inlineData":{"mimeType":"video/mp4","data":"` + mp4 + `"},` +
			`"videoMetadata":{"startOffset":"1.5s","endOffset":"2s","fps":2.5}}]}]}`
		req := nativeRequest(t, configured.RequestContext{Protocol: protocol.Gemini, EndpointID: "media"}, raw)
		body, err := ValidateSelectedRequest(req, geminiTarget)
		if err != nil {
			t.Fatalf("valid Gemini audio/video rejected: %v", err)
		}
		for _, want := range []string{
			`"mimeType":"audio/wav"`, `"data":"` + wav + `"`,
			`"mimeType":"video/mp4"`, `"data":"` + mp4 + `"`,
			`"startOffset":"1.5s"`, `"endOffset":"2s"`, `"fps":2.5`,
		} {
			if !bytes.Contains(body, []byte(want)) {
				t.Fatalf("Gemini native media value changed, missing %s: %s", want, body)
			}
		}
	})

	t.Run("gemini rejects metadata outside the video slot", func(t *testing.T) {
		for _, tc := range []struct {
			name, body string
		}{
			{"metadata on audio", `{"contents":[{"role":"user","parts":[{"inlineData":{"mimeType":"audio/wav","data":"` + wav + `"},"videoMetadata":{"startOffset":"1s"}}]}]}`},
			{"metadata on image", `{"contents":[{"role":"user","parts":[{"inlineData":{"mimeType":"image/png","data":"iVBORw0KGgo="},"videoMetadata":{"startOffset":"1s"}}]}]}`},
			{"unknown metadata field", `{"contents":[{"role":"user","parts":[{"inlineData":{"mimeType":"video/mp4","data":"` + mp4 + `"},"videoMetadata":{"startOffset":"1s","note":"x"}}]}]}`},
			{"file data audio", `{"contents":[{"role":"user","parts":[{"fileData":{"mimeType":"audio/wav","fileUri":"https://example.invalid/a.wav"}}]}]}`},
			{"video in system instruction", `{"systemInstruction":{"parts":[{"inlineData":{"mimeType":"video/mp4","data":"` + mp4 + `"}}]},"contents":[{"role":"user","parts":[{"text":"x"}]}]}`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				req := nativeRequest(t, configured.RequestContext{Protocol: protocol.Gemini, EndpointID: "media"}, tc.body)
				if body, err := ValidateSelectedRequest(req, geminiTarget); err == nil || body != nil {
					t.Fatalf("unsupported Gemini media admitted: %s", body)
				} else {
					wantSelectedCode(t, err, CodeUnsupportedFeature)
				}
			})
		}
	})

	t.Run("audio and video stay native to their source protocol", func(t *testing.T) {
		chatAudio := selectedChatRequest(t, avRequestChatBody(`{"type":"input_audio","input_audio":{"data":"`+wav+`","format":"wav"}}`))
		for name, target := range map[string]configured.Route{
			"responses": {API: "openai-responses", UpstreamModel: "wire", Limit: configured.Limit{Output: 1000}},
			"messages":  {API: "anthropic-messages", UpstreamModel: "wire", Limit: configured.Limit{Output: 1000}},
			"gemini":    geminiTarget,
		} {
			if body, err := ValidateSelectedRequest(chatAudio, target); err == nil || body != nil {
				t.Fatalf("Chat audio converted to %s: %s", name, body)
			} else {
				wantSelectedCode(t, err, CodeUnsupportedFeature)
			}
		}

		for name, raw := range map[string]string{
			"gemini audio": `{"contents":[{"role":"user","parts":[{"inlineData":{"mimeType":"audio/wav","data":"` + wav + `"}}]}]}`,
			"gemini video": `{"contents":[{"role":"user","parts":[{"inlineData":{"mimeType":"video/mp4","data":"` + mp4 + `"}}]}]}`,
		} {
			req := nativeRequest(t, configured.RequestContext{Protocol: protocol.Gemini, EndpointID: "media"}, raw)
			if body, err := ValidateSelectedRequest(req, chatTarget); err == nil || body != nil {
				t.Fatalf("%s converted to Chat: %s", name, body)
			} else {
				wantSelectedCode(t, err, CodeUnsupportedFeature)
			}
		}
	})

	t.Run("overlay audio is audited on the effective body", func(t *testing.T) {
		plain := selectedChatRequest(t, `{"model":"router","messages":[{"role":"user","content":"plain"}]}`)
		introduce := chatTarget
		introduce.ModelBody = map[string]json.RawMessage{"messages": json.RawMessage(
			`[{"role":"user","content":[{"type":"text","text":"overlay"},` +
				`{"type":"input_audio","input_audio":{"data":"` + wav + `","format":"wav"}}]}]`)}
		body, err := ValidateSelectedRequest(plain, introduce)
		if err != nil || !bytes.Contains(body, []byte(`"data":"`+wav+`"`)) || !bytes.Contains(body, []byte(`"format":"wav"`)) {
			t.Fatalf("overlay audio was not audited and kept: %v %s", err, body)
		}

		bad := chatTarget
		bad.ModelBody = map[string]json.RawMessage{"messages": json.RawMessage(
			`[{"role":"assistant","content":[{"type":"input_audio","input_audio":{"data":"` + wav + `","format":"wav"}}]}]`)}
		if body, err := ValidateSelectedRequest(plain, bad); err == nil || body != nil {
			t.Fatalf("overlay introduced non-user audio: %s", body)
		} else {
			wantSelectedCode(t, err, CodeUnsupportedContent)
		}
	})
}
