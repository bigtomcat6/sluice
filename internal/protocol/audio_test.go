package protocol

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func mediaBase64(raw string) string { return base64.StdEncoding.EncodeToString([]byte(raw)) }

var (
	testWAVBase64     = mediaBase64("RIFF\x24\x00\x00\x00WAVEfmt \x10\x00\x00\x00\x01\x00\x01\x00\x40\x1f\x00\x00\x80>\x00\x00\x02\x00\x10\x00data\x00\x00\x00\x00")
	testMP3Base64     = mediaBase64("ID3\x04\x00\x00\x00\x00\x00\x00")
	testMP3Frame64    = mediaBase64("\xff\xfb\x90\x64")
	testWAVPrefix13   = mediaBase64("RIFF\x00\x00\x00\x00WAVE\x00")
	testWAVBadPadding = testWAVPrefix13[:len(testWAVPrefix13)-4] + "AB=="
)

func TestMediaNativeAudio(t *testing.T) {
	t.Run("chat round trip preserves order bytes and format", func(t *testing.T) {
		body := fmt.Sprintf(`{"model":"m","messages":[{"role":"user","content":[
			{"type":"text","text":"before"},
			{"type":"input_audio","input_audio":{"data":%q,"format":"wav"}},
			{"type":"text","text":"between"},
			{"type":"input_audio","input_audio":{"data":%q,"format":"mp3"}},
			{"type":"text","text":"after"}]}]}`, testWAVBase64, testMP3Base64)

		req, lossy, err := DecodeRequest(OpenAIChat, []byte(body), RequestOptions{})
		if err != nil || len(lossy) != 0 {
			t.Fatalf("decode: %v %v", err, lossy)
		}
		if len(req.Messages) != 1 || req.Messages[0].Role != RoleUser {
			t.Fatalf("messages: %+v", req.Messages)
		}
		parts := req.Messages[0].Parts
		wantKinds := []PartKind{PartText, PartAudio, PartText, PartAudio, PartText}
		if len(parts) != len(wantKinds) {
			t.Fatalf("parts = %d, want %d", len(parts), len(wantKinds))
		}
		for i, kind := range wantKinds {
			if parts[i].Kind != kind {
				t.Fatalf("part %d kind = %s, want %s", i, parts[i].Kind, kind)
			}
		}
		wantAudio := []struct{ data, format string }{{testWAVBase64, "wav"}, {testMP3Base64, "mp3"}}
		for i, want := range wantAudio {
			a := parts[1+2*i].Audio
			if a == nil || a.Data != want.data || a.Format != want.format || a.MediaType != "" {
				t.Fatalf("audio %d = %+v", i, a)
			}
		}
		if parts[0].Text != "before" || parts[2].Text != "between" || parts[4].Text != "after" {
			t.Fatalf("text order changed: %+v", parts)
		}

		summary, err := InspectRequestMedia(OpenAIChat, []byte(body))
		if err != nil {
			t.Fatalf("inspect: %v", err)
		}
		if summary.Audio != 2 || summary.Images != 0 || summary.Documents != 0 || summary.Video != 0 {
			t.Fatalf("summary = %+v", summary)
		}

		out, lossy, err := EncodeRequest(OpenAIChat, req, RequestOptions{})
		if err != nil || len(lossy) != 0 {
			t.Fatalf("encode: %v %v", err, lossy)
		}
		var wire struct {
			Messages []struct {
				Content []struct {
					Type       string `json:"type"`
					Text       string `json:"text"`
					InputAudio struct {
						Data   string `json:"data"`
						Format string `json:"format"`
					} `json:"input_audio"`
				} `json:"content"`
			} `json:"messages"`
		}
		if err := json.Unmarshal(out, &wire); err != nil {
			t.Fatalf("wire: %v", err)
		}
		if len(wire.Messages) != 1 || len(wire.Messages[0].Content) != 5 {
			t.Fatalf("wire messages: %s", out)
		}
		wantTypes := []string{"text", "input_audio", "text", "input_audio", "text"}
		for i, want := range wantTypes {
			if wire.Messages[0].Content[i].Type != want {
				t.Fatalf("wire part %d type = %q, want %q", i, wire.Messages[0].Content[i].Type, want)
			}
		}
		for i, want := range wantAudio {
			got := wire.Messages[0].Content[1+2*i].InputAudio
			if got.Data != want.data || got.Format != want.format {
				t.Fatalf("wire audio %d = %+v", i, got)
			}
		}

		converted, err := ConvertRequest(OpenAIChat, OpenAIChat, []byte(body), RequestOptions{})
		if err != nil {
			t.Fatalf("same-protocol conversion: %v", err)
		}
		if summary, err := InspectRequestMedia(OpenAIChat, converted.Body); err != nil || summary.Audio != 2 {
			t.Fatalf("converted inspect: %+v %v", summary, err)
		}
	})

	t.Run("validator", func(t *testing.T) {
		valid := []struct {
			name string
			part Part
		}{
			{"chat wav", Part{Kind: PartAudio, Audio: &AudioInput{Data: testWAVBase64, Format: "wav"}}},
			{"chat mp3", Part{Kind: PartAudio, Audio: &AudioInput{Data: testMP3Base64, Format: "mp3"}}},
			{"chat mp3 frame sync", Part{Kind: PartAudio, Audio: &AudioInput{Data: testMP3Frame64, Format: "mp3"}}},
			{"gemini wav", Part{Kind: PartAudio, Audio: &AudioInput{MediaType: audioWAV, Data: testWAVBase64}}},
			{"gemini mp3", Part{Kind: PartAudio, Audio: &AudioInput{MediaType: audioMP3, Data: testMP3Base64}}},
			{"gemini mpeg", Part{Kind: PartAudio, Audio: &AudioInput{MediaType: audioMPEG, Data: testMP3Base64}}},
		}
		for _, tc := range valid {
			t.Run(tc.name, func(t *testing.T) {
				if err := ValidateAudioPart(tc.part); err != nil {
					t.Fatalf("valid audio rejected: %v", err)
				}
			})
		}

		invalid := []struct {
			name string
			part Part
			code string
		}{
			{"wrong kind", Part{Kind: PartText, Audio: &AudioInput{Data: testWAVBase64, Format: "wav"}}, CodeInvalidBody},
			{"no audio", Part{Kind: PartAudio}, CodeInvalidBody},
			{"no data", Part{Kind: PartAudio, Audio: &AudioInput{Format: "wav"}}, CodeInvalidBody},
			{"no labels", Part{Kind: PartAudio, Audio: &AudioInput{Data: testWAVBase64}}, CodeInvalidBody},
			{"both labels", Part{Kind: PartAudio, Audio: &AudioInput{MediaType: audioWAV, Data: testWAVBase64, Format: "wav"}}, CodeInvalidBody},
			{"unknown format", Part{Kind: PartAudio, Audio: &AudioInput{Data: testWAVBase64, Format: "ogg"}}, CodeUnsupported},
			{"uppercase format", Part{Kind: PartAudio, Audio: &AudioInput{Data: testWAVBase64, Format: "WAV"}}, CodeUnsupported},
			{"mpeg alias", Part{Kind: PartAudio, Audio: &AudioInput{MediaType: "audio/x-mp3", Data: testMP3Base64}}, CodeUnsupported},
			{"aiff mime", Part{Kind: PartAudio, Audio: &AudioInput{MediaType: "audio/aiff", Data: testWAVBase64}}, CodeUnsupported},
			{"format magic mismatch", Part{Kind: PartAudio, Audio: &AudioInput{Data: testWAVBase64, Format: "mp3"}}, CodeInvalidBody},
			{"mime magic mismatch", Part{Kind: PartAudio, Audio: &AudioInput{MediaType: audioMP3, Data: testWAVBase64}}, CodeInvalidBody},
			{"wav magic mismatch", Part{Kind: PartAudio, Audio: &AudioInput{Data: testMP3Base64, Format: "wav"}}, CodeInvalidBody},
			{"data url", Part{Kind: PartAudio, Audio: &AudioInput{Data: "data:audio/wav;base64," + testWAVBase64, Format: "wav"}}, CodeUnsupported},
			{"bad alphabet", Part{Kind: PartAudio, Audio: &AudioInput{Data: "UklGRiQAAAB!QVZF", Format: "wav"}}, CodeInvalidBody},
			{"missing padding", Part{Kind: PartAudio, Audio: &AudioInput{Data: strings.TrimRight(testWAVBase64, "="), Format: "wav"}}, CodeInvalidBody},
			{"noncanonical padding", Part{Kind: PartAudio, Audio: &AudioInput{Data: testWAVBadPadding, Format: "wav"}}, CodeInvalidBody},
			{"document field", Part{Kind: PartAudio, Document: &DocumentInput{MediaType: documentPDF, Data: documentTestPDF()}, Audio: &AudioInput{Data: testWAVBase64, Format: "wav"}}, CodeUnsupported},
			{"video field", Part{Kind: PartAudio, Video: &VideoInput{MediaType: videoMP4, Data: testMP4Base64}, Audio: &AudioInput{Data: testWAVBase64, Format: "wav"}}, CodeUnsupported},
			{"outer text", Part{Kind: PartAudio, Text: "x", Audio: &AudioInput{Data: testWAVBase64, Format: "wav"}}, CodeUnsupported},
		}
		for _, tc := range invalid {
			t.Run(tc.name, func(t *testing.T) {
				assertProtocolCode(t, ValidateAudioPart(tc.part), tc.code)
			})
		}
	})

	t.Run("chat rejections", func(t *testing.T) {
		validPart := `{"type":"input_audio","input_audio":{"data":"` + testWAVBase64 + `","format":"wav"}}`
		toolPrefix := `{"model":"m","messages":[` +
			`{"role":"assistant","tool_calls":[{"id":"c","type":"function","function":{"name":"f","arguments":"{}"}}]},` +
			`{"role":"tool","tool_call_id":"c","content":[`
		cases := map[string]string{
			"system":          `{"model":"m","messages":[{"role":"system","content":[` + validPart + `]}]}`,
			"developer":       `{"model":"m","messages":[{"role":"developer","content":[` + validPart + `]}]}`,
			"assistant":       `{"model":"m","messages":[{"role":"assistant","content":[` + validPart + `]}]}`,
			"tool result":     toolPrefix + validPart + `]}]}`,
			"missing source":  `{"model":"m","messages":[{"role":"user","content":[{"type":"input_audio"}]}]}`,
			"null source":     `{"model":"m","messages":[{"role":"user","content":[{"type":"input_audio","input_audio":null}]}]}`,
			"null data":       `{"model":"m","messages":[{"role":"user","content":[{"type":"input_audio","input_audio":{"data":null,"format":"wav"}}]}]}`,
			"null format":     `{"model":"m","messages":[{"role":"user","content":[{"type":"input_audio","input_audio":{"data":"` + testWAVBase64 + `","format":null}}]}]}`,
			"number data":     `{"model":"m","messages":[{"role":"user","content":[{"type":"input_audio","input_audio":{"data":1,"format":"wav"}}]}]}`,
			"empty data":      `{"model":"m","messages":[{"role":"user","content":[{"type":"input_audio","input_audio":{"data":"","format":"wav"}}]}]}`,
			"empty format":    `{"model":"m","messages":[{"role":"user","content":[{"type":"input_audio","input_audio":{"data":"` + testWAVBase64 + `","format":""}}]}]}`,
			"unknown format":  `{"model":"m","messages":[{"role":"user","content":[{"type":"input_audio","input_audio":{"data":"` + testWAVBase64 + `","format":"ogg"}}]}]}`,
			"bad base64":      `{"model":"m","messages":[{"role":"user","content":[{"type":"input_audio","input_audio":{"data":"!!!!","format":"wav"}}]}]}`,
			"data url":        `{"model":"m","messages":[{"role":"user","content":[{"type":"input_audio","input_audio":{"data":"data:audio/wav;base64,` + testWAVBase64 + `","format":"wav"}}]}]}`,
			"magic mismatch":  `{"model":"m","messages":[{"role":"user","content":[{"type":"input_audio","input_audio":{"data":"` + testWAVBase64 + `","format":"mp3"}}]}]}`,
			"audio part type": `{"model":"m","messages":[{"role":"user","content":[{"type":"audio","audio":{"data":"` + testMP3Base64 + `","format":"mp3"}}]}]}`,
		}
		for name, body := range cases {
			t.Run(name, func(t *testing.T) {
				_, _, err := DecodeRequest(OpenAIChat, []byte(body), RequestOptions{})
				if err == nil {
					t.Fatal("invalid Chat audio accepted")
				}
				if _, err := ConvertRequest(OpenAIChat, OpenAIChat, []byte(body), RequestOptions{}); err == nil {
					t.Fatal("same-protocol bypass accepted")
				}
				if _, err := InspectRequestMedia(OpenAIChat, []byte(body)); err == nil {
					t.Fatal("inspector accepted invalid Chat audio")
				}
			})
		}

		// Unknown part/audio siblings are stripped and reported at the
		// boundary; the known audio payload still decodes.
		for name, tc := range map[string]struct {
			body string
			path string
		}{
			"unknown part field":  {`{"model":"m","messages":[{"role":"user","content":[{"type":"input_audio","id":"a","input_audio":{"data":"` + testWAVBase64 + `","format":"wav"}}]}]}`, "/messages/0/content/0/id"},
			"unknown audio field": {`{"model":"m","messages":[{"role":"user","content":[{"type":"input_audio","input_audio":{"data":"` + testWAVBase64 + `","format":"wav","duration":1}}]}]}`, "/messages/0/content/0/input_audio/duration"},
		} {
			t.Run("stripped "+name, func(t *testing.T) {
				requireUnknownStripped(t, OpenAIChat, []byte(tc.body), tc.path)
			})
		}
	})

	t.Run("inspector keeps real parent containers", func(t *testing.T) {
		args := `{\"type\":\"input_audio\",\"input_audio\":{\"data\":\"SUQz\",\"format\":\"mp3\"}}`
		body := `{"model":"m","messages":[` +
			`{"role":"user","content":"run"},` +
			`{"role":"assistant","tool_calls":[{"id":"c","type":"function","function":{"name":"f","arguments":"` + args + `"}}]},` +
			`{"role":"tool","tool_call_id":"c","content":"ok"}]}`
		summary, err := InspectRequestMedia(OpenAIChat, []byte(body))
		if err != nil {
			t.Fatalf("business tool value was treated as media: %v", err)
		}
		if summary.Audio != 0 || summary.Images != 0 {
			t.Fatalf("business tool value counted: %+v", summary)
		}
		req, _, err := DecodeRequest(OpenAIChat, []byte(body), RequestOptions{})
		if err != nil {
			t.Fatalf("decode: %v", err)
		}
		out, _, err := EncodeRequest(OpenAIChat, req, RequestOptions{})
		if err != nil {
			t.Fatalf("encode: %v", err)
		}
		var wire struct {
			Messages []struct {
				ToolCalls []struct {
					Function struct {
						Arguments string `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"messages"`
		}
		if err := json.Unmarshal(out, &wire); err != nil {
			t.Fatal(err)
		}
		if len(wire.Messages) < 2 || len(wire.Messages[1].ToolCalls) != 1 ||
			wire.Messages[1].ToolCalls[0].Function.Arguments != `{"type":"input_audio","input_audio":{"data":"SUQz","format":"mp3"}}` {
			t.Fatalf("business tool arguments changed: %s", out)
		}

		textBody := `{"model":"m","messages":[{"role":"user","content":[{"type":"text","text":"{\"type\":\"input_audio\"}"}]}]}`
		if summary, err := InspectRequestMedia(OpenAIChat, []byte(textBody)); err != nil || summary.Audio != 0 {
			t.Fatalf("text media-shaped value counted: %+v %v", summary, err)
		}
	})

	t.Run("output and stream stay closed", func(t *testing.T) {
		part := `{"type":"input_audio","input_audio":{"data":"` + testWAVBase64 + `","format":"wav"}}`
		response := []byte(`{"model":"m","choices":[{"index":0,"message":{"role":"assistant","content":[` + part + `]},"finish_reason":"stop"}]}`)
		if _, _, err := DecodeResponse(OpenAIChat, response, ResponseOptions{}); err == nil {
			t.Fatal("response audio was admitted")
		}
		if _, err := ConvertResponse(OpenAIChat, OpenAIChat, response, ResponseOptions{}); err == nil {
			t.Fatal("response audio bypassed the audit")
		}
		stream := []byte(`data: {"choices":[{"index":0,"delta":{"content":[` + part + `]}}]}` + "\n\n")
		d, err := NewDecoder(OpenAIChat)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = d.Feed(stream); err == nil {
			_, err = d.Close()
		}
		if err == nil {
			t.Fatal("stream audio was admitted")
		}
	})

	t.Run("cross protocol audio is not invented", func(t *testing.T) {
		body := []byte(`{"model":"m","messages":[{"role":"user","content":[{"type":"input_audio","input_audio":{"data":"` + testWAVBase64 + `","format":"wav"}}]}]}`)
		for _, target := range []ID{OpenAIResponses, AnthropicMessages, Gemini, Ollama} {
			if _, err := ConvertRequest(OpenAIChat, target, body, RequestOptions{Model: "g"}); err == nil {
				t.Fatalf("Chat audio converted to %s", target)
			}
		}
		req, _, err := DecodeRequest(OpenAIChat, body, RequestOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := EncodeRequest(Gemini, req, RequestOptions{Model: "g"}); err == nil {
			t.Fatal("Chat-native audio encoded as Gemini")
		}

		geminiBody := []byte(`{"contents":[{"role":"user","parts":[{"inlineData":{"mimeType":"audio/wav","data":"` + testWAVBase64 + `"}}]}]}`)
		if _, err := ConvertRequest(Gemini, OpenAIChat, geminiBody, RequestOptions{Model: "g"}); err == nil {
			t.Fatal("Gemini-native audio converted to Chat")
		}
		geminiReq, _, err := DecodeRequest(Gemini, geminiBody, RequestOptions{Model: "g"})
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := EncodeRequest(OpenAIChat, geminiReq, RequestOptions{}); err == nil {
			t.Fatal("Gemini-native audio encoded as Chat")
		}
	})

	t.Run("encoded budget applies", func(t *testing.T) {
		// A six-megabyte WAV expands to at least eight mebibytes of base64
		// before the surrounding JSON, so the existing post-encode limit must
		// reject it without a new audio-specific budget.
		raw := make([]byte, 6<<20)
		copy(raw, "RIFF\x24\x00\x00\x00WAVE")
		data := base64.StdEncoding.EncodeToString(raw)
		req := &Request{
			Model: "m",
			Messages: []Message{{Role: RoleUser, Parts: []Part{{
				Kind: PartAudio, Audio: &AudioInput{Data: data, Format: "wav"},
			}}}},
		}
		if _, _, err := EncodeRequest(OpenAIChat, req, RequestOptions{}); err == nil {
			t.Fatal("oversized encoded audio was accepted")
		} else {
			assertProtocolCode(t, err, CodeTooLarge)
		}
		body := []byte(`{"model":"m","messages":[{"role":"user","content":[{"type":"input_audio","input_audio":{"data":"` + data + `","format":"wav"}}]}]}`)
		if len(body) <= maxRequestBytes {
			t.Fatal("budget fixture is not oversized")
		}
		if _, err := ConvertRequest(OpenAIChat, OpenAIChat, body, RequestOptions{}); err == nil {
			t.Fatal("oversized ingress audio was accepted")
		} else {
			assertProtocolCode(t, err, CodeTooLarge)
		}
	})
}
