package integration

// Real-Core P3 audio/video coverage. Requests enter the production data
// listener with the real admission, privacy, conversion and relay path; the
// owned fake upstream records the exact wire bytes. Every assertion parses the
// upstream body independently instead of calling the codec under test.
//
// This release is native-first. Chat carries user input_audio with bare WAV or
// MP3 base64 and a native format label. Gemini carries user inlineData WAV,
// MP3 or MP4 and the audited videoMetadata fields. Neither shape is converted
// to another protocol; Responses, Anthropic, Ollama and every cross-protocol
// audio/video request are rejected before send. The fake upstream only proves
// the Router wire contract. Actual hearing or video understanding, provider
// support and model capability are not tested; HTTP 200 is not such a proof.

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"sluice/internal/control"
	"sluice/internal/credentials"
	"sluice/internal/privacy"
	"sluice/internal/protocol"
)

const (
	avTextSentinel  = "AUDIO_VIDEO_CORE_TEXT_SENTINEL"
	avMediaSentinel = "AUDIO_VIDEO_CORE_MEDIA_SENTINEL"
)

type avPart struct {
	kind          string // text, audio, video or document
	text          string
	mediaType     string
	data          string
	format        string
	filename      string
	videoMetadata map[string]json.RawMessage
}

func avText(text string) avPart { return avPart{kind: "text", text: text} }

func avAudio(mediaType, data, format string) avPart {
	return avPart{kind: "audio", mediaType: mediaType, data: data, format: format}
}

func avVideo(data string, metadata map[string]json.RawMessage) avPart {
	return avPart{kind: "video", mediaType: "video/mp4", data: data, videoMetadata: metadata}
}

func avPDF(data, filename string) avPart {
	return avPart{kind: "document", mediaType: "application/pdf", data: data, filename: filename}
}

func avWAV(tag string) []byte {
	raw := []byte("RIFF\x24\x00\x00\x00WAVEfmt \x10\x00\x00\x00\x01\x00\x01\x00\x40\x1f\x00\x00\x80>\x00\x00\x02\x00\x10\x00data\x00\x00\x00\x00")
	return append(raw, []byte(tag)...)
}

func avMP3(tag string) []byte {
	return append([]byte("ID3\x04\x00\x00\x00\x00\x00\x00"), []byte(tag)...)
}

func avMP4(tag string) []byte {
	return append([]byte("\x00\x00\x00\x18ftypisom\x00\x00\x02\x00isomiso2"), []byte(tag)...)
}

func avEncodedWAV(tag string) string {
	return base64.StdEncoding.EncodeToString(avWAV(tag))
}

func avEncodedMP3(tag string) string {
	return base64.StdEncoding.EncodeToString(avMP3(tag))
}

func avEncodedMP4(tag string) string {
	return base64.StdEncoding.EncodeToString(avMP4(tag))
}

// avEncodedMarker returns media that carries marker as a literal base64 suffix.
// The same marker can then appear in ordinary text, so a media slot that is
// accidentally scanned produces a second hit instead of passing unnoticed.
func avEncodedMarker(kind, tag string) (data, marker string) {
	var raw []byte
	switch kind {
	case "wav":
		raw = avWAV(tag)
	case "mp3":
		raw = avMP3(tag)
	case "mp4":
		raw = avMP4(tag)
	default:
		panic("unsupported test media kind")
	}
	data = base64.StdEncoding.EncodeToString(raw)
	trimmed := strings.TrimRight(data, "=")
	return data, trimmed[len(trimmed)-18:]
}

func avUserRequest(in protocol.ID, stream bool, parts ...avPart) []byte {
	switch in {
	case protocol.OpenAIChat:
		var content []any
		for _, p := range parts {
			switch p.kind {
			case "text":
				content = append(content, map[string]any{"type": "text", "text": p.text})
			case "audio":
				content = append(content, map[string]any{"type": "input_audio", "input_audio": map[string]any{
					"data": p.data, "format": p.format,
				}})
			case "document":
				file := map[string]any{"file_data": p.data}
				if p.filename != "" {
					file["filename"] = p.filename
				}
				content = append(content, map[string]any{"type": "file", "file": file})
			default:
				panic("Chat test fixture cannot carry " + p.kind)
			}
		}
		return wireJSON(map[string]any{
			"model": protocolRouteID, "stream": stream, "max_tokens": 128,
			"messages": []any{
				map[string]any{"role": "system", "content": protocolTextSystem},
				map[string]any{"role": "user", "content": content},
			},
		})
	case protocol.Gemini:
		var partsOut []any
		for _, p := range parts {
			switch p.kind {
			case "text":
				partsOut = append(partsOut, map[string]any{"text": p.text})
			case "audio":
				partsOut = append(partsOut, map[string]any{"inlineData": map[string]any{
					"mimeType": p.mediaType, "data": p.data,
				}})
			case "video":
				part := map[string]any{"inlineData": map[string]any{
					"mimeType": p.mediaType, "data": p.data,
				}}
				if len(p.videoMetadata) > 0 {
					part["videoMetadata"] = p.videoMetadata
				}
				partsOut = append(partsOut, part)
			default:
				panic("Gemini test fixture cannot carry " + p.kind)
			}
		}
		return wireJSON(map[string]any{
			"systemInstruction": map[string]any{"parts": []any{map[string]any{"text": protocolTextSystem}}},
			"contents":          []any{map[string]any{"role": "user", "parts": partsOut}},
			"generationConfig":  map[string]any{"maxOutputTokens": 128},
		})
	}
	panic("unsupported audio/video fixture protocol")
}

type avWirePart struct {
	kind          string
	text          string
	mediaType     string
	data          string
	format        string
	filename      string
	videoMetadata map[string]json.RawMessage
}

func avWireString(t *testing.T, fields map[string]json.RawMessage, key string) string {
	t.Helper()
	var value string
	if err := json.Unmarshal(fields[key], &value); err != nil {
		t.Fatalf("decode %s: %v", key, err)
	}
	return value
}

func avWireKeys(t *testing.T, fields map[string]json.RawMessage, allowed ...string) {
	t.Helper()
	want := map[string]bool{}
	for _, key := range allowed {
		want[key] = true
	}
	for key := range fields {
		if !want[key] {
			t.Fatalf("unexpected wire field %q in audio/video fixture", key)
		}
	}
}

func avChatTargetParts(t *testing.T, body []byte) []avWirePart {
	t.Helper()
	var top map[string]json.RawMessage
	if err := json.Unmarshal(body, &top); err != nil {
		t.Fatalf("target Chat body is not JSON: %v", err)
	}
	var messages []struct {
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	}
	if err := json.Unmarshal(top["messages"], &messages); err != nil {
		t.Fatal(err)
	}
	var parts []avWirePart
	for _, message := range messages {
		if message.Role != "user" || len(message.Content) == 0 || message.Content[0] != '[' {
			continue
		}
		var blocks []json.RawMessage
		if err := json.Unmarshal(message.Content, &blocks); err != nil {
			t.Fatal(err)
		}
		for _, raw := range blocks {
			var fields map[string]json.RawMessage
			if err := json.Unmarshal(raw, &fields); err != nil {
				t.Fatal(err)
			}
			kind := avWireString(t, fields, "type")
			switch kind {
			case "text":
				avWireKeys(t, fields, "type", "text")
				parts = append(parts, avWirePart{kind: "text", text: avWireString(t, fields, "text")})
			case "input_audio":
				avWireKeys(t, fields, "type", "input_audio")
				var audio map[string]json.RawMessage
				if err := json.Unmarshal(fields["input_audio"], &audio); err != nil {
					t.Fatal(err)
				}
				avWireKeys(t, audio, "data", "format")
				parts = append(parts, avWirePart{
					kind: "audio", data: avWireString(t, audio, "data"), format: avWireString(t, audio, "format"),
				})
			case "file":
				avWireKeys(t, fields, "type", "file")
				var file map[string]json.RawMessage
				if err := json.Unmarshal(fields["file"], &file); err != nil {
					t.Fatal(err)
				}
				avWireKeys(t, file, "file_data", "filename")
				data := avWireString(t, file, "file_data")
				// Chat accepts either a PDF data URL or bare base64; the raw
				// same-protocol path keeps whichever form the client sent.
				if prefix := "data:application/pdf;base64,"; strings.HasPrefix(data, prefix) {
					data = strings.TrimPrefix(data, prefix)
				}
				parts = append(parts, avWirePart{
					kind: "document", mediaType: "application/pdf",
					data: data, filename: avWireString(t, file, "filename"),
				})
			default:
				t.Fatalf("unexpected Chat target content type %q", kind)
			}
		}
	}
	return parts
}

func avGeminiTargetParts(t *testing.T, body []byte) []avWirePart {
	t.Helper()
	var top map[string]json.RawMessage
	if err := json.Unmarshal(body, &top); err != nil {
		t.Fatalf("target Gemini body is not JSON: %v", err)
	}
	var contents []struct {
		Role  string            `json:"role"`
		Parts []json.RawMessage `json:"parts"`
	}
	if err := json.Unmarshal(top["contents"], &contents); err != nil {
		t.Fatal(err)
	}
	var parts []avWirePart
	for _, content := range contents {
		if content.Role != "user" {
			continue
		}
		for _, raw := range content.Parts {
			var fields map[string]json.RawMessage
			if err := json.Unmarshal(raw, &fields); err != nil {
				t.Fatal(err)
			}
			if _, ok := fields["text"]; ok {
				avWireKeys(t, fields, "text")
				parts = append(parts, avWirePart{kind: "text", text: avWireString(t, fields, "text")})
				continue
			}
			rawInline, ok := fields["inlineData"]
			if !ok {
				t.Fatalf("unexpected Gemini target part: %s", raw)
			}
			avWireKeys(t, fields, "inlineData", "videoMetadata")
			var inline map[string]json.RawMessage
			if err := json.Unmarshal(rawInline, &inline); err != nil {
				t.Fatal(err)
			}
			avWireKeys(t, inline, "mimeType", "data")
			part := avWirePart{mediaType: avWireString(t, inline, "mimeType"), data: avWireString(t, inline, "data")}
			switch {
			case strings.HasPrefix(part.mediaType, "audio/"):
				part.kind = "audio"
			case part.mediaType == "video/mp4":
				part.kind = "video"
			default:
				t.Fatalf("unexpected Gemini media type %q", part.mediaType)
			}
			if rawMeta, ok := fields["videoMetadata"]; ok {
				var meta map[string]json.RawMessage
				if err := json.Unmarshal(rawMeta, &meta); err != nil {
					t.Fatal(err)
				}
				avWireKeys(t, meta, "startOffset", "endOffset", "fps")
				part.videoMetadata = meta
			}
			parts = append(parts, part)
		}
	}
	return parts
}

// avRequireParts asserts the exact ordered text/audio/video/document sequence
// and the exact source representation the target protocol promises. The same
// bytes are never re-encoded, resized, replaced by a placeholder or given an
// unrequested field.
func avRequireParts(t *testing.T, out protocol.ID, body []byte, want []avPart) {
	t.Helper()
	var got []avWirePart
	switch out {
	case protocol.OpenAIChat:
		got = avChatTargetParts(t, body)
	case protocol.Gemini:
		got = avGeminiTargetParts(t, body)
	default:
		t.Fatalf("unexpected audio/video target %s", out)
	}
	if len(got) != len(want) {
		t.Fatalf("target %s part count=%d want=%d: %+v", out, len(got), len(want), got)
	}
	for i, expected := range want {
		part := got[i]
		if expected.kind != part.kind {
			t.Fatalf("target %s part %d kind=%q want=%q", out, i, part.kind, expected.kind)
		}
		switch expected.kind {
		case "text":
			if part.text != expected.text {
				t.Fatalf("target %s part %d text changed: %q", out, i, part.text)
			}
		case "audio":
			if out == protocol.OpenAIChat {
				if part.data != expected.data || part.format != expected.format || part.mediaType != "" {
					t.Fatalf("target Chat audio %d changed: %+v", i, part)
				}
			} else if part.data != expected.data || part.mediaType != expected.mediaType || part.format != "" {
				t.Fatalf("target Gemini audio %d changed: %+v", i, part)
			}
		case "video":
			if part.data != expected.data || part.mediaType != expected.mediaType {
				t.Fatalf("target Gemini video %d changed: %+v", i, part)
			}
			if len(part.videoMetadata) != len(expected.videoMetadata) {
				t.Fatalf("target video %d metadata=%+v want=%+v", i, part.videoMetadata, expected.videoMetadata)
			}
			for key, raw := range expected.videoMetadata {
				if string(part.videoMetadata[key]) != string(raw) {
					t.Fatalf("target video %d metadata %s changed: %s", i, key, part.videoMetadata[key])
				}
			}
		case "document":
			if part.data != expected.data || part.filename != expected.filename {
				t.Fatalf("target Chat document %d changed: %+v", i, part)
			}
		}
	}
}

func avRequireRoundTrip(t *testing.T, in, out protocol.ID, parts []avPart) {
	t.Helper()
	f := newProtocolCore(t, in, out)
	protocolMediaPrivacy(t, f, true, true, nil)
	for _, stream := range []bool{false, true} {
		before := len(f.Upstream.Sends())
		if stream {
			setStreamReply(t, f, protocolUpstreamResponse(out, false, true), out)
		} else {
			setJSONReply(t, f, protocolUpstreamResponse(out, false, false))
		}
		status, _, raw := f.SendClient(t, in, stream, protocolSessionID, avUserRequest(in, stream, parts...))
		requireClientSuccess(t, status, raw)
		if stream {
			view := protocolStreamView(t, in, raw)
			if view.Text != protocolTextFinal || !view.Terminal {
				t.Fatalf("stream response text=%q terminal=%v", view.Text, view.Terminal)
			}
		} else if view := protocolResponseView(t, in, raw); view.Text != protocolTextFinal {
			t.Fatalf("JSON response text=%q", view.Text)
		}
		sends := f.Upstream.Sends()
		if len(sends) != before+1 {
			t.Fatalf("%s->%s stream=%v sends=%d want=1", in, out, stream, len(sends)-before)
		}
		avRequireParts(t, out, sends[before].Body, parts)
	}
}

func avRequireHistoryCode(t *testing.T, f *protocolCoreFixture, code string) {
	t.Helper()
	status, raw := f.Control(t, "POST", control.HistoryQueryPath, []byte(`{"endpoint":"build","limit":5}`))
	if status != http.StatusOK {
		t.Fatalf("history query status=%d body=%s", status, raw)
	}
	var page control.HistoryPage
	if err := json.Unmarshal(raw, &page); err != nil {
		t.Fatalf("history query: %v %s", err, raw)
	}
	for _, item := range page.Items {
		if item.ErrorCode != nil && *item.ErrorCode == code {
			return
		}
	}
	t.Fatalf("request did not record %s: %s", code, raw)
}

func avRequireRejected(t *testing.T, in, out protocol.ID, body []byte) {
	t.Helper()
	f := newProtocolCore(t, in, out)
	protocolMediaPrivacy(t, f, true, true, nil)
	before := len(f.Upstream.Sends())
	status, _, raw := f.SendClient(t, in, false, protocolSessionID, body)
	requireRejectedBeforeSend(t, status, raw, before, len(f.Upstream.Sends()), avMediaSentinel)
	requireNoHistoryRows(t, f)
}

func TestMediaCoreAudioVideo(t *testing.T) {
	t.Run("native_chat_audio_and_document_order", func(t *testing.T) {
		wav := avEncodedWAV("chat-wav")
		mp3 := avEncodedMP3("chat-mp3")
		pdf := base64.StdEncoding.EncodeToString([]byte("%PDF-1.7\n% chat mixed\n1 0 obj\n<< /Type /Catalog >>\nendobj\n%%EOF\n"))
		parts := []avPart{
			avText("before"),
			avPDF(pdf, "mixed.pdf"),
			avAudio("", wav, "wav"),
			avText("middle"),
			avAudio("", mp3, "mp3"),
			avText("after"),
		}
		avRequireRoundTrip(t, protocol.OpenAIChat, protocol.OpenAIChat, parts)
	})

	t.Run("chat_unknown_audio_part_field_is_stripped", func(t *testing.T) {
		const unknownValue = "AUDIO_VIDEO_CORE_UNKNOWN_FIELD_SENTINEL"
		wav := avEncodedWAV("chat-unknown-duration")
		f := newProtocolCore(t, protocol.OpenAIChat, protocol.OpenAIChat)
		protocolMediaPrivacy(t, f, true, true, nil)
		setJSONReply(t, f, protocolUpstreamResponse(protocol.OpenAIChat, false, false))
		body := wireJSON(map[string]any{"model": protocolRouteID, "max_tokens": 64, "messages": []any{
			map[string]any{"role": "user", "content": []any{
				map[string]any{"type": "input_audio", "input_audio": map[string]any{
					"data": wav, "format": "wav",
				}, "duration": unknownValue},
			}},
		}})
		before := len(f.Upstream.Sends())
		status, _, raw := f.SendClient(t, protocol.OpenAIChat, false, protocolSessionID, body)
		requireClientSuccess(t, status, raw)
		sends := f.Upstream.Sends()
		if len(sends) != before+1 {
			t.Fatalf("unknown audio field sends=%d want=1", len(sends)-before)
		}
		avRequireParts(t, protocol.OpenAIChat, sends[before].Body, []avPart{avAudio("", wav, "wav")})
		if bytes.Contains(sends[before].Body, []byte("duration")) || bytes.Contains(sends[before].Body, []byte(unknownValue)) {
			t.Fatalf("unknown audio field was forwarded: %s", sends[before].Body)
		}
		if bytes.Contains(raw, []byte(unknownValue)) {
			t.Fatalf("unknown audio field leaked to the client: %s", raw)
		}
	})

	t.Run("native_gemini_audio_video_and_metadata", func(t *testing.T) {
		wav := avEncodedWAV("gemini-wav")
		mp3 := avEncodedMP3("gemini-mp3")
		mp4 := avEncodedMP4("gemini-mp4")
		meta := map[string]json.RawMessage{
			"startOffset": json.RawMessage(`"1s"`),
			"endOffset":   json.RawMessage(`"2.50s"`),
			"fps":         json.RawMessage(`1.50`),
		}
		parts := []avPart{
			avText("before"),
			avAudio("audio/wav", wav, ""),
			avText("middle"),
			avVideo(mp4, meta),
			avAudio("audio/mp3", mp3, ""),
			avAudio("audio/mpeg", mp3, ""),
			avText("after"),
		}
		avRequireRoundTrip(t, protocol.Gemini, protocol.Gemini, parts)
	})

	t.Run("chat_rejections", func(t *testing.T) {
		wav := avEncodedWAV("chat-reject-wav")
		mp3 := avEncodedMP3("chat-reject-mp3")
		audio := func(data, format any) map[string]any {
			return map[string]any{"type": "input_audio", "input_audio": map[string]any{"data": data, "format": format}}
		}
		chatBody := func(messages []any) []byte {
			return wireJSON(map[string]any{"model": protocolRouteID, "max_tokens": 64, "messages": messages})
		}
		// Unknown audio-part metadata is stripped at the request boundary. A
		// remote audio reference or video metadata on an audio part stays an
		// explicit semantic refusal.
		cases := []struct {
			name string
			body []byte
		}{
			{"system_audio", chatBody([]any{
				map[string]any{"role": "system", "content": []any{audio(wav, "wav")}},
				map[string]any{"role": "user", "content": avTextSentinel},
			})},
			{"assistant_audio", chatBody([]any{
				map[string]any{"role": "user", "content": avTextSentinel},
				map[string]any{"role": "assistant", "content": []any{audio(wav, "wav")}},
			})},
			{"tool_audio", chatBody([]any{
				map[string]any{"role": "user", "content": avTextSentinel},
				map[string]any{"role": "tool", "tool_call_id": "call_x", "content": []any{audio(wav, "wav")}},
			})},
			{"video_part_type", chatBody([]any{map[string]any{"role": "user", "content": []any{
				map[string]any{"type": "video", "video": map[string]any{"mimeType": "video/mp4", "data": avEncodedMP4("chat-video")}},
			}}})},
			{"audio_url_field", chatBody([]any{map[string]any{"role": "user", "content": []any{
				func() map[string]any {
					part := audio(wav, "wav")
					part["input_audio"].(map[string]any)["url"] = "https://audio.example.test/a.wav"
					return part
				}(),
			}}})},
			{"audio_file_id", chatBody([]any{map[string]any{"role": "user", "content": []any{
				func() map[string]any {
					part := audio(wav, "wav")
					part["input_audio"].(map[string]any)["file_id"] = "file_" + avMediaSentinel
					return part
				}(),
			}}})},
			{"null_input_audio", chatBody([]any{map[string]any{"role": "user", "content": []any{
				map[string]any{"type": "input_audio", "input_audio": nil},
			}}})},
			{"null_data", chatBody([]any{map[string]any{"role": "user", "content": []any{
				audio(nil, "wav"),
			}}})},
			{"unsupported_format", chatBody([]any{map[string]any{"role": "user", "content": []any{audio(wav, "ogg")}}})},
			{"data_url_audio", chatBody([]any{map[string]any{"role": "user", "content": []any{
				audio("data:audio/wav;base64,"+wav, "wav"),
			}}})},
			{"magic_mismatch", chatBody([]any{map[string]any{"role": "user", "content": []any{audio(mp3, "wav")}}})},
			{"invalid_base64", chatBody([]any{map[string]any{"role": "user", "content": []any{audio("!!!!", "wav")}}})},
			{"video_metadata_on_audio", chatBody([]any{map[string]any{"role": "user", "content": []any{
				map[string]any{"type": "input_audio", "input_audio": map[string]any{"data": wav, "format": "wav"}, "videoMetadata": map[string]any{"fps": 1}},
			}}})},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				avRequireRejected(t, protocol.OpenAIChat, protocol.OpenAIChat, tc.body)
			})
		}
	})

	t.Run("gemini_rejections", func(t *testing.T) {
		wav := avEncodedWAV("gemini-reject-wav")
		mp4 := avEncodedMP4("gemini-reject-mp4")
		audio := func(mimeType, data any) map[string]any {
			return map[string]any{"inlineData": map[string]any{"mimeType": mimeType, "data": data}}
		}
		video := func(data string, metadata any) map[string]any {
			part := audio("video/mp4", data)
			if metadata != nil {
				part["videoMetadata"] = metadata
			}
			return part
		}
		geminiBody := func(parts []any) []byte {
			return wireJSON(map[string]any{
				"contents":         []any{map[string]any{"role": "user", "parts": parts}},
				"generationConfig": map[string]any{"maxOutputTokens": 64},
			})
		}
		cases := []struct {
			name string
			body []byte
		}{
			{"model_audio", wireJSON(map[string]any{"contents": []any{
				map[string]any{"role": "user", "parts": []any{map[string]any{"text": avTextSentinel}}},
				map[string]any{"role": "model", "parts": []any{audio("audio/wav", wav)}},
			}})},
			{"system_audio", wireJSON(map[string]any{
				"systemInstruction": map[string]any{"parts": []any{audio("audio/wav", wav)}},
				"contents":          []any{map[string]any{"role": "user", "parts": []any{map[string]any{"text": avTextSentinel}}}},
			})},
			{"function_response_audio", wireJSON(map[string]any{"contents": []any{
				map[string]any{"role": "user", "parts": []any{map[string]any{"text": avTextSentinel}}},
				map[string]any{"role": "model", "parts": []any{map[string]any{"functionCall": map[string]any{"name": "read", "args": map[string]any{}}}}},
				map[string]any{"role": "user", "parts": []any{map[string]any{
					"functionResponse": map[string]any{"name": "read", "response": map[string]any{"output": "x"}},
					"inlineData":       map[string]any{"mimeType": "audio/wav", "data": wav},
				}}},
			}})},
			{"file_data_audio_url", geminiBody([]any{
				map[string]any{"fileData": map[string]any{"mimeType": "audio/wav", "fileUri": "https://audio.example.test/a.wav"}},
			})},
			{"file_data_video_gcs", geminiBody([]any{
				map[string]any{"fileData": map[string]any{"mimeType": "video/mp4", "fileUri": "gs://bucket/v.mp4"}},
			})},
			{"unsupported_audio_mime", geminiBody([]any{audio("audio/ogg", base64.StdEncoding.EncodeToString([]byte("OggS")))})},
			{"unsupported_video_mime", geminiBody([]any{audio("video/webm", base64.StdEncoding.EncodeToString([]byte("\x1a\x45\xdf\xa3")))})},
			{"audio_magic_mismatch", geminiBody([]any{audio("audio/mp3", wav)})},
			{"video_magic_mismatch", geminiBody([]any{video(wav, nil)})},
			{"unknown_inline_field", geminiBody([]any{
				map[string]any{"inlineData": map[string]any{"mimeType": "audio/wav", "data": wav, "displayName": "x"}},
			})},
			{"unknown_part_field", geminiBody([]any{func() map[string]any {
				part := audio("audio/wav", wav)
				part["cacheControl"] = "x"
				return part
			}()})},
			{"null_inline", geminiBody([]any{map[string]any{"inlineData": nil}})},
			{"null_data", geminiBody([]any{audio("audio/wav", nil)})},
			{"metadata_on_audio", geminiBody([]any{func() map[string]any {
				part := audio("audio/wav", wav)
				part["videoMetadata"] = map[string]any{"fps": 1}
				return part
			}()})},
			{"metadata_null", geminiBody([]any{func() map[string]any {
				part := video(mp4, nil)
				part["videoMetadata"] = nil
				return part
			}()})},
			{"metadata_unknown", geminiBody([]any{video(mp4, map[string]any{"startOffset": "1s", "unit": "s"})})},
			{"metadata_start_type", geminiBody([]any{video(mp4, map[string]any{"startOffset": 1})})},
			{"metadata_range", geminiBody([]any{video(mp4, map[string]any{"startOffset": "2s", "endOffset": "1s"})})},
			{"metadata_fps_type", geminiBody([]any{video(mp4, map[string]any{"fps": "1.5"})})},
			{"metadata_fps_range", geminiBody([]any{video(mp4, map[string]any{"fps": 25})})},
			{"inline_data_url", geminiBody([]any{audio("audio/wav", "data:audio/wav;base64,"+wav)})},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				avRequireRejected(t, protocol.Gemini, protocol.Gemini, tc.body)
			})
		}
	})

	t.Run("other_inbound_protocols_reject_audio_video", func(t *testing.T) {
		wav := avEncodedWAV("other-wav")
		mp4 := avEncodedMP4("other-mp4")
		cases := []struct {
			name string
			in   protocol.ID
			body []byte
		}{
			{"responses_input_audio", protocol.OpenAIResponses, wireJSON(map[string]any{
				"model": protocolRouteID, "max_output_tokens": 64, "input": []any{map[string]any{
					"type": "message", "role": "user", "content": []any{
						map[string]any{"type": "input_text", "text": avTextSentinel},
						map[string]any{"type": "input_audio", "data": wav, "format": "wav"},
					},
				}},
			})},
			{"responses_input_video", protocol.OpenAIResponses, wireJSON(map[string]any{
				"model": protocolRouteID, "max_output_tokens": 64, "input": []any{map[string]any{
					"type": "message", "role": "user", "content": []any{
						map[string]any{"type": "input_text", "text": avTextSentinel},
						map[string]any{"type": "input_video", "data": mp4, "format": "mp4"},
					},
				}},
			})},
			{"anthropic_audio_block", protocol.AnthropicMessages, wireJSON(map[string]any{
				"model": protocolRouteID, "max_tokens": 64, "messages": []any{map[string]any{"role": "user", "content": []any{
					map[string]any{"type": "text", "text": avTextSentinel},
					map[string]any{"type": "audio", "source": map[string]any{"type": "base64", "media_type": "audio/wav", "data": wav}},
				}}},
			})},
			{"anthropic_video_block", protocol.AnthropicMessages, wireJSON(map[string]any{
				"model": protocolRouteID, "max_tokens": 64, "messages": []any{map[string]any{"role": "user", "content": []any{
					map[string]any{"type": "text", "text": avTextSentinel},
					map[string]any{"type": "video", "source": map[string]any{"type": "base64", "media_type": "video/mp4", "data": mp4}},
				}}},
			})},
			{"anthropic_audio_image_source", protocol.AnthropicMessages, wireJSON(map[string]any{
				"model": protocolRouteID, "max_tokens": 64, "messages": []any{map[string]any{"role": "user", "content": []any{
					map[string]any{"type": "text", "text": avTextSentinel},
					map[string]any{"type": "image", "source": map[string]any{"type": "base64", "media_type": "audio/wav", "data": wav}},
				}}},
			})},
			{"ollama_audio_field", protocol.Ollama, wireJSON(map[string]any{
				"model": protocolRouteID, "messages": []any{map[string]any{
					"role": "user", "content": avTextSentinel,
					"audio": map[string]any{"data": wav, "format": "wav"},
				}}, "options": map[string]any{"num_predict": 64},
			})},
			{"ollama_wav_in_images", protocol.Ollama, wireJSON(map[string]any{
				"model": protocolRouteID, "messages": []any{map[string]any{
					"role": "user", "content": avTextSentinel, "images": []any{wav},
				}}, "options": map[string]any{"num_predict": 64},
			})},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				avRequireRejected(t, tc.in, tc.in, tc.body)
			})
		}
	})

	t.Run("cross_protocol_rejected", func(t *testing.T) {
		wav := avEncodedWAV("cross-wav")
		mp3 := avEncodedMP3("cross-mp3")
		mp4 := avEncodedMP4("cross-mp4")
		chatAudio := avUserRequest(protocol.OpenAIChat, false, avText(avTextSentinel), avAudio("", wav, "wav"))
		geminiAudio := avUserRequest(protocol.Gemini, false, avText(avTextSentinel), avAudio("audio/wav", wav, ""))
		geminiMP3 := avUserRequest(protocol.Gemini, false, avText(avTextSentinel), avAudio("audio/mp3", mp3, ""))
		geminiVideo := avUserRequest(protocol.Gemini, false, avText(avTextSentinel), avVideo(mp4, map[string]json.RawMessage{"fps": json.RawMessage(`2`)}))
		cases := []struct {
			name string
			in   protocol.ID
			out  protocol.ID
			body []byte
		}{
			{"chat_audio_to_gemini", protocol.OpenAIChat, protocol.Gemini, chatAudio},
			{"chat_audio_to_responses", protocol.OpenAIChat, protocol.OpenAIResponses, chatAudio},
			{"chat_audio_to_messages", protocol.OpenAIChat, protocol.AnthropicMessages, chatAudio},
			{"chat_audio_to_ollama", protocol.OpenAIChat, protocol.Ollama, chatAudio},
			{"gemini_audio_to_chat", protocol.Gemini, protocol.OpenAIChat, geminiAudio},
			{"gemini_audio_to_responses", protocol.Gemini, protocol.OpenAIResponses, geminiAudio},
			{"gemini_audio_to_messages", protocol.Gemini, protocol.AnthropicMessages, geminiAudio},
			{"gemini_audio_to_ollama", protocol.Gemini, protocol.Ollama, geminiAudio},
			{"gemini_mpeg_to_chat", protocol.Gemini, protocol.OpenAIChat, geminiMP3},
			{"gemini_video_to_chat", protocol.Gemini, protocol.OpenAIChat, geminiVideo},
			{"gemini_video_to_responses", protocol.Gemini, protocol.OpenAIResponses, geminiVideo},
			{"gemini_video_to_messages", protocol.Gemini, protocol.AnthropicMessages, geminiVideo},
			{"gemini_video_to_ollama", protocol.Gemini, protocol.Ollama, geminiVideo},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				avRequireRejected(t, tc.in, tc.out, tc.body)
			})
		}
	})

	t.Run("default_permission_and_exemption", func(t *testing.T) {
		wav := avEncodedWAV("deny-wav")
		chatBody := avUserRequest(protocol.OpenAIChat, false, avText(avTextSentinel), avAudio("", wav, "wav"))
		geminiBody := avUserRequest(protocol.Gemini, false, avText(avTextSentinel), avAudio("audio/wav", wav, ""))
		cases := []struct {
			name   string
			in     protocol.ID
			out    protocol.ID
			body   []byte
			mutate func(*privacy.Settings)
			enable bool
			allow  bool
		}{
			{"default_allow_false", protocol.OpenAIChat, protocol.OpenAIChat, chatBody, nil, true, false},
			{"enabled_false_without_allow", protocol.OpenAIChat, protocol.OpenAIChat, chatBody, nil, false, false},
			{"gemini_default_allow_false", protocol.Gemini, protocol.Gemini, geminiBody, nil, true, false},
			{"provider_exemption_is_not_consent", protocol.Gemini, protocol.Gemini, geminiBody, func(settings *privacy.Settings) {
				settings.UnmaskedProviders = []string{"target"}
			}, true, false},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				f := newProtocolCore(t, tc.in, tc.out)
				protocolMediaPrivacy(t, f, tc.enable, tc.allow, tc.mutate)
				before := len(f.Upstream.Sends())
				status, _, raw := f.SendClient(t, tc.in, false, protocolSessionID, tc.body)
				if status != http.StatusBadRequest {
					t.Fatalf("denied audio/video status=%d body=%s", status, raw)
				}
				if len(f.Upstream.Sends()) != before {
					t.Fatal("denied audio/video was dispatched")
				}
				if bytes.Contains(raw, []byte(avTextSentinel)) || bytes.Contains(raw, []byte(wav)) {
					t.Fatalf("denial leaked audio/video content: %s", raw)
				}
				avRequireHistoryCode(t, f, "privacy_blocked")
			})
		}
	})

	t.Run("overlay_audio_is_audited_on_the_final_body", func(t *testing.T) {
		wav := avEncodedWAV("overlay-wav")
		overlayAudio := avEncodedWAV("overlay-replacement")
		installOverlay := func(t *testing.T, f *protocolCoreFixture, contents []any) {
			t.Helper()
			raw, err := json.Marshal(contents)
			if err != nil {
				t.Fatal(err)
			}
			f.Stop()
			doc := f.doc
			doc.Links[0].Body = map[string]json.RawMessage{"contents": raw}
			if _, err := credentials.WriteRouter(filepath.Join(f.StateDir, "router.json"), doc); err != nil {
				t.Fatal(err)
			}
			f.Restart(t)
		}

		t.Run("without_permission_zero_send", func(t *testing.T) {
			f := newProtocolCore(t, protocol.Gemini, protocol.Gemini)
			protocolMediaPrivacy(t, f, true, false, nil)
			installOverlay(t, f, []any{map[string]any{"role": "user", "parts": []any{
				map[string]any{"text": avTextSentinel},
				map[string]any{"inlineData": map[string]any{"mimeType": "audio/wav", "data": wav}},
			}}})
			before := len(f.Upstream.Sends())
			status, _, raw := f.SendClient(t, protocol.Gemini, false, protocolSessionID,
				avUserRequest(protocol.Gemini, false, avText(avTextSentinel)))
			if status != http.StatusBadRequest {
				t.Fatalf("overlay audio without permission status=%d body=%s", status, raw)
			}
			if len(f.Upstream.Sends()) != before {
				t.Fatal("overlay-introduced audio dispatched without permission")
			}
			if bytes.Contains(raw, []byte(avTextSentinel)) || bytes.Contains(raw, []byte(wav)) {
				t.Fatalf("overlay denial leaked values: %s", raw)
			}
			avRequireHistoryCode(t, f, "privacy_blocked")
		})

		t.Run("with_permission_replaces_source_audio", func(t *testing.T) {
			f := newProtocolCore(t, protocol.Gemini, protocol.Gemini)
			protocolMediaPrivacy(t, f, true, true, nil)
			installOverlay(t, f, []any{map[string]any{"role": "user", "parts": []any{
				map[string]any{"text": "overlay"},
				map[string]any{"inlineData": map[string]any{"mimeType": "audio/wav", "data": overlayAudio}},
			}}})
			setJSONReply(t, f, protocolUpstreamResponse(protocol.Gemini, false, false))
			before := len(f.Upstream.Sends())
			status, _, raw := f.SendClient(t, protocol.Gemini, false, protocolSessionID,
				avUserRequest(protocol.Gemini, false, avText("original"), avAudio("audio/wav", wav, "")))
			requireClientSuccess(t, status, raw)
			sends := f.Upstream.Sends()
			if len(sends) != before+1 {
				t.Fatalf("overlay request sends=%d", len(sends)-before)
			}
			want := []avPart{avText("overlay"), avAudio("audio/wav", overlayAudio, "")}
			avRequireParts(t, protocol.Gemini, sends[before].Body, want)
			if bytes.Contains(sends[before].Body, []byte(wav)) {
				t.Fatal("overlay did not replace the original audio")
			}
		})
	})

	t.Run("privacy_keeps_media_opaque_and_text_scanned", func(t *testing.T) {
		t.Run("chat_wav", func(t *testing.T) {
			data, marker := avEncodedMarker("wav", "privacy-chat")
			f := newProtocolCore(t, protocol.OpenAIChat, protocol.OpenAIChat)
			protocolMediaPrivacy(t, f, true, true, func(settings *privacy.Settings) {
				settings.Words = []string{marker}
			})
			setJSONReply(t, f, protocolUpstreamResponse(protocol.OpenAIChat, false, false))
			parts := []avPart{avText("ordinary " + marker), avAudio("", data, "wav")}
			status, _, raw := f.SendClient(t, protocol.OpenAIChat, false, protocolSessionID,
				avUserRequest(protocol.OpenAIChat, false, parts...))
			requireClientSuccess(t, status, raw)
			sends := f.Upstream.Sends()
			got := avChatTargetParts(t, sends[len(sends)-1].Body)
			if len(got) != 2 || got[0].kind != "text" || got[0].text == marker || !strings.Contains(got[0].text, "{{") {
				t.Fatalf("ordinary text was not masked: %+v", got)
			}
			avRequireParts(t, protocol.OpenAIChat, sends[len(sends)-1].Body, []avPart{
				avText(got[0].text), avAudio("", data, "wav"),
			})
			mediaRequireJournalTextOnly(t, f, marker)
		})

		t.Run("gemini_audio_and_video", func(t *testing.T) {
			audioData, audioMarker := avEncodedMarker("wav", "privacy-gemini-audio")
			videoData, videoMarker := avEncodedMarker("mp4", "privacy-gemini-video")
			f := newProtocolCore(t, protocol.Gemini, protocol.Gemini)
			protocolMediaPrivacy(t, f, true, true, func(settings *privacy.Settings) {
				settings.Words = []string{audioMarker, videoMarker}
			})
			setJSONReply(t, f, protocolUpstreamResponse(protocol.Gemini, false, false))
			meta := map[string]json.RawMessage{
				"startOffset": json.RawMessage(`"1s"`),
				"endOffset":   json.RawMessage(`"2.5s"`),
				"fps":         json.RawMessage(`2`),
			}
			parts := []avPart{
				avText("ordinary " + audioMarker),
				avAudio("audio/wav", audioData, ""),
				avVideo(videoData, meta),
			}
			status, _, raw := f.SendClient(t, protocol.Gemini, false, protocolSessionID,
				avUserRequest(protocol.Gemini, false, parts...))
			requireClientSuccess(t, status, raw)
			sends := f.Upstream.Sends()
			upstream := sends[len(sends)-1].Body
			got := avGeminiTargetParts(t, upstream)
			if len(got) != 3 || got[0].kind != "text" || strings.Contains(got[0].text, audioMarker) ||
				strings.Contains(got[0].text, videoMarker) || !strings.Contains(got[0].text, "{{") {
				t.Fatalf("ordinary text was not masked: %+v", got)
			}
			want := []avPart{avText(got[0].text), avAudio("audio/wav", audioData, ""), avVideo(videoData, meta)}
			avRequireParts(t, protocol.Gemini, upstream, want)
			mediaRequireJournalTextOnly(t, f, audioMarker)
		})
	})

	t.Run("budget", func(t *testing.T) {
		const maxWire = 8 << 20
		smallAudio := avEncodedWAV("budget-small")

		t.Run("four_mib_audio_payload_stays_unavailable", func(t *testing.T) {
			data, marker := avEncodedMarker("wav", strings.Repeat("b", 2<<20))
			f := newProtocolCore(t, protocol.OpenAIChat, protocol.OpenAIChat)
			f.Client.Timeout = waitBudget(120 * time.Second)
			protocolMediaPrivacy(t, f, true, true, func(settings *privacy.Settings) {
				settings.Words = []string{marker}
			})
			setJSONReply(t, f, protocolUpstreamResponse(protocol.OpenAIChat, false, false))
			body := avSizedChatBody(t, (4<<20)+1, data, marker)
			status, _, raw := f.SendClient(t, protocol.OpenAIChat, false, protocolSessionID, body)
			requireClientSuccess(t, status, raw)
			mediaRequireJournalTextOnly(t, f, marker)
		})

		t.Run("chat_exact_eight_mib_sends", func(t *testing.T) {
			f := newProtocolCore(t, protocol.OpenAIChat, protocol.OpenAIChat)
			f.Client.Timeout = waitBudget(120 * time.Second)
			protocolMediaPrivacy(t, f, true, true, nil)
			delta := avChatWireDelta(t, f, smallAudio)
			body := avSizedChatBody(t, maxWire-delta, smallAudio, avTextSentinel)
			before := len(f.Upstream.Sends())
			status, _, raw := f.SendClient(t, protocol.OpenAIChat, false, protocolSessionID, body)
			requireClientSuccess(t, status, raw)
			sends := f.Upstream.Sends()
			if len(sends) != before+1 {
				t.Fatal("exact 8 MiB audio request was not sent")
			}
			if len(sends[before].Body) != maxWire {
				t.Fatalf("final audio wire size=%d want=%d", len(sends[before].Body), maxWire)
			}
		})

		t.Run("chat_final_eight_mib_plus_one_sends", func(t *testing.T) {
			// The fixed 8 MiB request bound is gone: the final audio request one
			// byte past the old wire boundary is admitted and sent.
			f := newProtocolCore(t, protocol.OpenAIChat, protocol.OpenAIChat)
			f.Client.Timeout = waitBudget(120 * time.Second)
			protocolMediaPrivacy(t, f, true, true, nil)
			delta := avChatWireDelta(t, f, smallAudio)
			body := avSizedChatBody(t, maxWire-delta+1, smallAudio, avTextSentinel)
			before := len(f.Upstream.Sends())
			status, _, raw := f.SendClient(t, protocol.OpenAIChat, false, protocolSessionID, body)
			requireClientSuccess(t, status, raw)
			sends := f.Upstream.Sends()
			if len(sends) != before+1 {
				t.Fatal("8 MiB + 1 audio request was not sent")
			}
			if len(sends[before].Body) != maxWire+1 {
				t.Fatalf("final audio wire size=%d want=%d", len(sends[before].Body), maxWire+1)
			}
		})

		t.Run("admission_over_injected_hard_cap_rejected", func(t *testing.T) {
			t.Setenv("ROUTER_TEST_REQUEST_HARD_CAP", "65536")
			f := newProtocolCore(t, protocol.OpenAIChat, protocol.OpenAIChat)
			f.Client.Timeout = waitBudget(120 * time.Second)
			protocolMediaPrivacy(t, f, true, true, nil)
			body := avSizedChatBody(t, 65537, smallAudio, avTextSentinel)
			before := len(f.Upstream.Sends())
			status, _, raw := f.SendClient(t, protocol.OpenAIChat, false, protocolSessionID, body)
			if status != http.StatusRequestEntityTooLarge {
				t.Fatalf("over-cap audio status=%d body=%s", status, raw)
			}
			if len(f.Upstream.Sends()) != before {
				t.Fatal("over-cap audio dispatched upstream")
			}
		})

		t.Run("overlay_inflation_rejected", func(t *testing.T) {
			t.Setenv("ROUTER_TEST_REQUEST_HARD_CAP", "2097152")
			f := newProtocolCore(t, protocol.OpenAIChat, protocol.OpenAIChat)
			f.Client.Timeout = waitBudget(120 * time.Second)
			protocolMediaPrivacy(t, f, true, true, nil)
			padding, err := json.Marshal(strings.Repeat("p", 600<<10))
			if err != nil {
				t.Fatal(err)
			}
			f.Stop()
			doc := f.doc
			doc.Links[0].Body = map[string]json.RawMessage{"padding": padding}
			if _, err := credentials.WriteRouter(filepath.Join(f.StateDir, "router.json"), doc); err != nil {
				t.Fatal(err)
			}
			f.Restart(t)
			body := avSizedChatBody(t, 1<<20, smallAudio, avTextSentinel)
			before := len(f.Upstream.Sends())
			status, _, raw := f.SendClient(t, protocol.OpenAIChat, false, protocolSessionID, body)
			if status != http.StatusServiceUnavailable || !strings.Contains(string(raw), `"request_budget_unavailable"`) {
				t.Fatalf("overlay inflation status=%d body=%s", status, raw)
			}
			if len(f.Upstream.Sends()) != before {
				t.Fatal("overlay inflation dispatched upstream")
			}
		})

		t.Run("gemini_reencoded_over_eight_mib_sends", func(t *testing.T) {
			f := newProtocolCore(t, protocol.Gemini, protocol.Gemini)
			f.Client.Timeout = waitBudget(120 * time.Second)
			protocolMediaPrivacy(t, f, true, true, nil)
			setJSONReply(t, f, protocolUpstreamResponse(protocol.Gemini, false, false))
			body := avSizedGeminiBody(t, maxWire+1, smallAudio, avTextSentinel)
			before := len(f.Upstream.Sends())
			status, _, raw := f.SendClient(t, protocol.Gemini, false, protocolSessionID, body)
			requireClientSuccess(t, status, raw)
			sends := f.Upstream.Sends()
			if len(sends) != before+1 {
				t.Fatal("8 MiB + 1 Gemini audio request was not sent")
			}
			if len(sends[before].Body) <= maxWire {
				t.Fatalf("re-encoded Gemini audio body=%d did not pass the old 8 MiB wire bound", len(sends[before].Body))
			}
		})
	})

	t.Run("incompatible_first_candidate_does_not_rescue", func(t *testing.T) {
		f := newProtocolCore(t, protocol.OpenAIChat, protocol.Gemini)
		protocolMediaPrivacy(t, f, true, true, nil)
		f.Configure(t, func(doc *credentials.RouterDocument) {
			doc.Providers[0].Protocol = protocol.Gemini
			doc.Providers[0].BaseURL = protocolBaseURL(protocol.Gemini, f.Upstream.URL)
			doc.Providers[1].Protocol = protocol.OpenAIChat
			doc.Providers[1].BaseURL = protocolBaseURL(protocol.OpenAIChat, f.Upstream.URL)
			doc.Links[0].Attempts = 2
		})
		wav := avEncodedWAV("first-candidate-wav")
		body := avUserRequest(protocol.OpenAIChat, false, avText(avTextSentinel), avAudio("", wav, "wav"))
		before := len(f.Upstream.Sends())
		status, _, raw := f.SendClient(t, protocol.OpenAIChat, false, protocolSessionID, body)
		if status >= 200 && status < 300 {
			t.Fatalf("incompatible first candidate became success: %s", raw)
		}
		if status >= 500 {
			t.Fatalf("incompatible first candidate produced an internal failure status=%d body=%s", status, raw)
		}
		if len(f.Upstream.Sends()) != before {
			t.Fatalf("incompatible first candidate dispatched %d sends", len(f.Upstream.Sends())-before)
		}
		if bytes.Contains(raw, []byte(avTextSentinel)) || bytes.Contains(raw, []byte(wav)) {
			t.Fatalf("incompatible candidate error leaked media: %s", raw)
		}
	})

	t.Run("output_and_stream_media_rejected", func(t *testing.T) {
		wav := avEncodedWAV("output-wav")

		t.Run("chat_output_audio", func(t *testing.T) {
			f := newProtocolCore(t, protocol.OpenAIChat, protocol.OpenAIChat)
			protocolMediaPrivacy(t, f, true, true, nil)
			setJSONReply(t, f, wireJSON(map[string]any{
				"id": "chatcmpl-up", "object": "chat.completion", "created": 1, "model": protocolWireModel,
				"choices": []any{map[string]any{
					"index": 0,
					"message": map[string]any{"role": "assistant", "content": []any{
						map[string]any{"type": "input_audio", "input_audio": map[string]any{"data": wav, "format": "wav"}},
					}},
					"finish_reason": "stop",
				}},
				"usage": map[string]any{"prompt_tokens": 11, "completion_tokens": 7},
			}))
			before := len(f.Upstream.Sends())
			status, _, raw := f.SendClient(t, protocol.OpenAIChat, false, protocolSessionID,
				avUserRequest(protocol.OpenAIChat, false, avText(avTextSentinel)))
			if status == http.StatusOK {
				t.Fatalf("Chat output audio became a success: %s", raw)
			}
			if len(f.Upstream.Sends()) != before+1 {
				t.Fatalf("Chat output media sends=%d want=1", len(f.Upstream.Sends())-before)
			}
			if bytes.Contains(raw, []byte(wav)) {
				t.Fatalf("Chat output media leaked bytes: %s", raw)
			}
		})

		request := avUserRequest(protocol.Gemini, false, avText(avTextSentinel))
		f := newProtocolCore(t, protocol.Gemini, protocol.Gemini)
		protocolMediaPrivacy(t, f, true, true, nil)
		setJSONReply(t, f, wireJSON(map[string]any{
			"candidates": []any{map[string]any{
				"content": map[string]any{"role": "model", "parts": []any{
					map[string]any{"inlineData": map[string]any{"mimeType": "audio/wav", "data": wav}},
				}},
				"finishReason": "STOP", "index": 0,
			}},
			"modelVersion": protocolWireModel,
		}))
		before := len(f.Upstream.Sends())
		status, _, raw := f.SendClient(t, protocol.Gemini, false, protocolSessionID, request)
		if status == http.StatusOK {
			t.Fatalf("output audio became a success: %s", raw)
		}
		if len(f.Upstream.Sends()) != before+1 {
			t.Fatalf("output media sends=%d want=1", len(f.Upstream.Sends())-before)
		}
		if bytes.Contains(raw, []byte(wav)) {
			t.Fatalf("output media leaked bytes: %s", raw)
		}

		stream := "data: " + string(wireJSON(map[string]any{
			"candidates": []any{map[string]any{
				"content": map[string]any{"role": "model", "parts": []any{
					map[string]any{"inlineData": map[string]any{"mimeType": "audio/wav", "data": wav}},
				}},
				"index": 0,
			}},
			"modelVersion": protocolWireModel,
		})) + "\n\n"
		f.Upstream.SetReply(func(w http.ResponseWriter, _ *http.Request) {
			d, _ := protocol.Lookup(protocol.Gemini)
			w.Header().Set("Content-Type", d.StreamContentType)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(stream))
		})
		before = len(f.Upstream.Sends())
		status, _, raw, _ = f.DoRaw(t, f.DataAddr, "POST", protocolRoutes(protocol.Gemini, true),
			protocolHeaders(protocol.Gemini, protocolSessionID), avUserRequest(protocol.Gemini, true, avText(avTextSentinel)))
		if len(f.Upstream.Sends()) != before+1 {
			t.Fatalf("stream output media sends=%d want=1", len(f.Upstream.Sends())-before)
		}
		if status == http.StatusOK {
			if view := protocolStreamView(t, protocol.Gemini, raw); view.Terminal {
				t.Fatalf("stream output audio produced a successful terminal: %s", raw)
			}
		}
		if bytes.Contains(raw, []byte(wav)) {
			t.Fatalf("stream output media leaked bytes: %s", raw)
		}
	})

	t.Run("text_and_tool_regression", func(t *testing.T) {
		for _, id := range []protocol.ID{protocol.OpenAIChat, protocol.Gemini} {
			t.Run(string(id), func(t *testing.T) {
				f := newProtocolCore(t, id, id)
				protocolMediaPrivacy(t, f, true, true, nil)
				testProtocolToolsJSON(t, f, id, id, 0)
			})
		}
	})
}

// avChatWireDelta measures the production assembly delta between the client
// body and the final wire body for the same target. It carries audio so the
// budget test exercises the audio slot rather than a generic text body.
func avChatWireDelta(t *testing.T, f *protocolCoreFixture, audio string) int {
	t.Helper()
	small := avSizedChatBody(t, 4096, audio, avTextSentinel)
	setJSONReply(t, f, protocolUpstreamResponse(protocol.OpenAIChat, false, false))
	before := len(f.Upstream.Sends())
	status, _, raw := f.SendClient(t, protocol.OpenAIChat, false, protocolSessionID, small)
	requireClientSuccess(t, status, raw)
	sends := f.Upstream.Sends()
	if len(sends) != before+1 {
		t.Fatal("size probe was not sent")
	}
	return len(sends[before].Body) - len(small)
}

func avSizedChatBody(t *testing.T, target int, audio, marker string) []byte {
	t.Helper()
	filler := "ordinary " + marker
	for attempts := 0; attempts < 6; attempts++ {
		body := avUserRequest(protocol.OpenAIChat, false, avText(filler), avAudio("", audio, "wav"))
		diff := target - len(body)
		if diff == 0 {
			return body
		}
		if diff > 0 {
			filler += strings.Repeat("a", diff)
			continue
		}
		if len(filler)+diff < len("ordinary ")+len(marker) {
			t.Fatalf("audio budget fixture cannot reach %d bytes", target)
		}
		filler = filler[:len(filler)+diff]
	}
	t.Fatalf("audio budget fixture did not converge")
	return nil
}

func avSizedGeminiBody(t *testing.T, target int, audio, marker string) []byte {
	t.Helper()
	filler := "ordinary " + marker
	for attempts := 0; attempts < 6; attempts++ {
		body := avUserRequest(protocol.Gemini, false, avText(filler), avAudio("audio/wav", audio, ""))
		diff := target - len(body)
		if diff == 0 {
			return body
		}
		if diff > 0 {
			filler += strings.Repeat("b", diff)
			continue
		}
		if len(filler)+diff < len("ordinary ")+len(marker) {
			t.Fatalf("Gemini audio budget fixture cannot reach %d bytes", target)
		}
		filler = filler[:len(filler)+diff]
	}
	t.Fatalf("Gemini audio budget fixture did not converge")
	return nil
}
