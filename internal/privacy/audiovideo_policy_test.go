package privacy

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"

	"sluice/internal/protocol"
)

func mediaAVWAV(extra string) (data, marker string) {
	raw := []byte{'R', 'I', 'F', 'F', 0x24, 0x00, 0x00, 0x00, 'W', 'A', 'V', 'E',
		'f', 'm', 't', ' ', 0x10, 0x00, 0x00, 0x00}
	raw = append(raw, []byte(extra)...)
	data = base64.StdEncoding.EncodeToString(raw)
	marker = data[len(data)-36 : len(data)-20]
	return data, marker
}

func mediaAVMP4(extra string) (data, marker string) {
	raw := []byte{0x00, 0x00, 0x00, 0x18, 'f', 't', 'y', 'p', 'i', 's', 'o', 'm'}
	raw = append(raw, []byte(extra)...)
	data = base64.StdEncoding.EncodeToString(raw)
	marker = data[len(data)-36 : len(data)-20]
	return data, marker
}

func TestMediaAudioVideoPrivacy(t *testing.T) {
	t.Run("chat audio is an exact opaque slot", func(t *testing.T) {
		const textSentinel = "SYNTHETIC_AV_TEXT"
		audioData, audioMarker := mediaAVWAV("synthetic-chat-audio")
		text := "ordinary " + textSentinel + " " + audioMarker
		body := []byte(`{"model":"m","messages":[{"role":"user","content":[` +
			`{"type":"text","text":"` + text + `"},` +
			`{"type":"input_audio","input_audio":{"data":"` + audioData + `","format":"wav"}}]}]}`)
		p := privacyTestPolicy(t, func(s *Settings) {
			s.Words = []string{textSentinel, audioMarker}
			s.AllowOpaqueMedia = true
		})

		texts, err := collectProtocolTexts(protocol.OpenAIChat, body)
		if err != nil {
			t.Fatalf("collect failed: %v", err)
		}
		if len(texts) != 1 || texts[0] != text {
			t.Fatalf("Chat audio entered the text scan: %q", texts)
		}
		prep, err := NewEngine(mustEngineStore(t), nil).MaskProtocolJSON(
			context.Background(), p, Scope{SessionHMAC: "synthetic-av-chat"}, protocol.OpenAIChat, body, RequestPriority)
		if err != nil || prep == nil {
			t.Fatalf("mask failed: prep=%t err=%v", prep != nil, err)
		}
		defer prep.Close()
		if !prep.HasOpaqueMedia() {
			t.Fatal("Chat audio did not set the opaque media marker")
		}
		out := prep.Body()
		if !bytes.Contains(out, []byte(`"input_audio":{"data":"`+audioData+`","format":"wav"}`)) {
			t.Fatal("Chat audio bytes or format changed")
		}
		foundText, foundSame, mediaCaptured := false, false, false
		for _, hit := range prep.Hits() {
			value, ok := prep.Capture().Reveal(hit.ID)
			if !ok {
				continue
			}
			switch value {
			case textSentinel:
				foundText = true
			case audioMarker:
				foundSame = true
				if hit.Count != 1 {
					t.Fatalf("same-value text/audio hit count=%d, want 1", hit.Count)
				}
			case audioData:
				mediaCaptured = true
			}
		}
		if !foundText || !foundSame {
			t.Fatalf("ordinary text did not produce the expected hits: text=%t marker=%t", foundText, foundSame)
		}
		if mediaCaptured {
			t.Fatal("Chat audio bytes entered capture")
		}
	})

	t.Run("gemini audio and video metadata are opaque", func(t *testing.T) {
		const textSentinel = "SYNTHETIC_AV_GEMINI_TEXT"
		audioData, audioMarker := mediaAVWAV("synthetic-gemini-audio")
		videoData, videoMarker := mediaAVMP4("synthetic-gemini-video")
		text := "ordinary " + textSentinel + " " + audioMarker + " " + videoMarker
		body := []byte(`{"contents":[{"role":"user","parts":[` +
			`{"text":"` + text + `"},` +
			`{"inlineData":{"mimeType":"audio/wav","data":"` + audioData + `"}},` +
			`{"inlineData":{"mimeType":"video/mp4","data":"` + videoData + `"},` +
			`"videoMetadata":{"startOffset":"1.5s","endOffset":"2s","fps":2.5}}]}]}`)
		p := privacyTestPolicy(t, func(s *Settings) {
			s.Words = []string{textSentinel, audioMarker, videoMarker, "1.5s", "2s"}
			s.AllowOpaqueMedia = true
		})

		texts, err := collectProtocolTexts(protocol.Gemini, body)
		if err != nil {
			t.Fatalf("collect failed: %v", err)
		}
		if len(texts) != 1 || texts[0] != text {
			t.Fatalf("Gemini media or metadata entered the text scan: %q", texts)
		}
		prep, err := NewEngine(mustEngineStore(t), nil).MaskProtocolJSON(
			context.Background(), p, Scope{SessionHMAC: "synthetic-av-gemini"}, protocol.Gemini, body, RequestPriority)
		if err != nil || prep == nil {
			t.Fatalf("mask failed: prep=%t err=%v", prep != nil, err)
		}
		defer prep.Close()
		if !prep.HasOpaqueMedia() {
			t.Fatal("Gemini audio/video did not set the opaque media marker")
		}
		out := prep.Body()
		for _, want := range []string{
			`"mimeType":"audio/wav"`, `"data":"` + audioData + `"`,
			`"mimeType":"video/mp4"`, `"data":"` + videoData + `"`,
			`"startOffset":"1.5s"`, `"endOffset":"2s"`, `"fps":2.5`,
		} {
			if !bytes.Contains(out, []byte(want)) {
				t.Fatalf("Gemini native media or metadata changed, missing %s", want)
			}
		}
		counts := map[string]int{}
		mediaCaptured := false
		for _, hit := range prep.Hits() {
			value, ok := prep.Capture().Reveal(hit.ID)
			if !ok {
				continue
			}
			counts[value] = hit.Count
			if value == audioData || value == videoData {
				mediaCaptured = true
			}
		}
		if counts[textSentinel] == 0 || counts[audioMarker] != 1 || counts[videoMarker] != 1 {
			t.Fatalf("ordinary same-value text hits=%v, want audio/video marker count 1", counts)
		}
		if counts["1.5s"] != 0 || counts["2s"] != 0 {
			t.Fatalf("video metadata was captured: %v", counts)
		}
		if mediaCaptured {
			t.Fatal("Gemini media bytes entered capture")
		}
	})

	t.Run("default deny covers audio and video", func(t *testing.T) {
		audioData, _ := mediaAVWAV("synthetic-deny-audio")
		videoData, _ := mediaAVMP4("synthetic-deny-video")
		chatBody := []byte(`{"model":"m","messages":[{"role":"user","content":[{"type":"input_audio","input_audio":{"data":"` + audioData + `","format":"wav"}}]}]}`)
		videoBody := []byte(`{"contents":[{"role":"user","parts":[{"inlineData":{"mimeType":"video/mp4","data":"` + videoData + `"}}]}]}`)
		for _, tc := range []struct {
			name    string
			id      protocol.ID
			body    []byte
			mutate  func(*Settings)
			wantErr string
		}{
			{name: "chat audio default false", id: protocol.OpenAIChat, body: chatBody},
			{name: "gemini video default false", id: protocol.Gemini, body: videoBody},
			{name: "enabled false cannot grant", id: protocol.Gemini, body: videoBody, mutate: func(s *Settings) {
				s.Enabled = false
			}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				p := privacyTestPolicy(t, tc.mutate)
				prep, err := NewEngine(mustEngineStore(t), nil).MaskProtocolJSON(
					context.Background(), p, Scope{SessionHMAC: "synthetic-av-deny"}, tc.id, tc.body, RequestPriority)
				if err == nil || prep == nil {
					t.Fatalf("media was not denied: prep=%t err=%v", prep != nil, err)
				}
				defer prep.Close()
				if privacyErrorCode(t, err) != CodeBlocked {
					t.Fatalf("expected privacy_blocked, got %v", err)
				}
				if prep.Body() != nil || prep.HasOpaqueMedia() {
					t.Fatal("denied audio/video kept a body or marker")
				}
				if strings.Contains(err.Error(), audioData) || strings.Contains(err.Error(), videoData) {
					t.Fatal("denial error carries audio/video bytes")
				}
			})
		}
	})

	t.Run("provider exemption cannot grant audio", func(t *testing.T) {
		audioData, _ := mediaAVWAV("synthetic-exempt-audio")
		fixture := newServiceFixture(t, func(s *Settings) {
			s.AllowOpaqueMedia = false
			s.UnmaskedProviders = []string{"local"}
		}, false)
		body := []byte(`{"model":"m","messages":[{"role":"user","content":[{"type":"input_audio","input_audio":{"data":"` + audioData + `","format":"wav"}}]}]}`)
		prep, err := fixture.svc.PrepareProtocol(context.Background(), fixture.svc.Freeze(),
			RequestMeta{ProviderID: "local", BaseURL: "http://127.0.0.1:11434"}, protocol.OpenAIChat, body)
		if err == nil || prep == nil {
			t.Fatalf("provider exemption granted audio: prep=%t err=%v", prep != nil, err)
		}
		defer prep.Close()
		if privacyErrorCode(t, err) != CodeBlocked || prep.Body() != nil {
			t.Fatalf("expected media denial with no body, got %v", err)
		}
	})

	t.Run("business tool keys stay scanned text", func(t *testing.T) {
		audioData, audioMarker := mediaAVWAV("synthetic-tool-audio")
		const offsetSentinel = "1.5s"
		arguments, err := json.Marshal(`{"input_audio":{"data":"` + audioData + `","format":"wav"},"videoMetadata":{"startOffset":"` + offsetSentinel + `"}}`)
		if err != nil {
			t.Fatal(err)
		}
		chatBody := []byte(`{"model":"m","messages":[
			{"role":"user","content":"ordinary text"},
			{"role":"assistant","tool_calls":[{"id":"call_1","type":"function","function":{"name":"business","arguments":` + string(arguments) + `}}]}
		]}`)
		p := privacyTestPolicy(t, func(s *Settings) {
			s.Words = []string{audioMarker, offsetSentinel}
			s.AllowOpaqueMedia = true
		})
		prep, err := NewEngine(mustEngineStore(t), nil).MaskProtocolJSON(
			context.Background(), p, Scope{SessionHMAC: "synthetic-av-tool"}, protocol.OpenAIChat, chatBody, RequestPriority)
		if err != nil || prep == nil {
			t.Fatalf("Chat tool mask failed: prep=%t err=%v", prep != nil, err)
		}
		if prep.HasOpaqueMedia() {
			prep.Close()
			t.Fatal("Chat tool business keys were treated as media")
		}
		foundMarker, foundOffset := false, false
		for _, hit := range prep.Hits() {
			value, ok := prep.Capture().Reveal(hit.ID)
			if !ok {
				continue
			}
			switch value {
			case audioMarker:
				foundMarker = true
			case offsetSentinel:
				foundOffset = true
			}
		}
		prep.Close()
		if !foundMarker || !foundOffset {
			t.Fatalf("Chat tool business keys were skipped: marker=%t offset=%t", foundMarker, foundOffset)
		}

		geminiBody := []byte(`{"contents":[{"role":"user","parts":[` +
			`{"text":"ordinary text"},` +
			`{"functionCall":{"name":"business","args":{"videoMetadata":{"startOffset":"` + offsetSentinel + `"},"inlineData":{"mimeType":"audio/wav","data":"` + audioData + `"}}}}]}]}`)
		prepGemini, err := NewEngine(mustEngineStore(t), nil).MaskProtocolJSON(
			context.Background(), p, Scope{SessionHMAC: "synthetic-av-gemini-tool"}, protocol.Gemini, geminiBody, RequestPriority)
		if err != nil || prepGemini == nil {
			t.Fatalf("Gemini tool mask failed: prep=%t err=%v", prepGemini != nil, err)
		}
		if prepGemini.HasOpaqueMedia() {
			prepGemini.Close()
			t.Fatal("Gemini tool business keys were treated as media")
		}
		foundMarker, foundOffset = false, false
		for _, hit := range prepGemini.Hits() {
			value, ok := prepGemini.Capture().Reveal(hit.ID)
			if !ok {
				continue
			}
			switch value {
			case audioMarker:
				foundMarker = true
			case offsetSentinel:
				foundOffset = true
			}
		}
		prepGemini.Close()
		if !foundMarker || !foundOffset {
			t.Fatalf("Gemini tool business keys were skipped: marker=%t offset=%t", foundMarker, foundOffset)
		}
	})

	t.Run("invalid audio and video fail closed without values", func(t *testing.T) {
		audioData, audioMarker := mediaAVWAV("synthetic-invalid-audio")
		videoData, videoMarker := mediaAVMP4("synthetic-invalid-video")
		p := privacyTestPolicy(t, func(s *Settings) {
			s.Words = []string{audioMarker, videoMarker}
			s.AllowOpaqueMedia = true
		})
		cases := []struct {
			name string
			id   protocol.ID
			body []byte
		}{
			{
				name: "chat invalid base64",
				id:   protocol.OpenAIChat,
				body: []byte(`{"model":"m","messages":[{"role":"user","content":[{"type":"input_audio","input_audio":{"data":"` + audioMarker + `!","format":"wav"}}]}]}`),
			},
			{
				name: "gemini invalid video offset",
				id:   protocol.Gemini,
				body: []byte(`{"contents":[{"role":"user","parts":[{"inlineData":{"mimeType":"video/mp4","data":"` + videoData + `"},"videoMetadata":{"startOffset":"` + videoMarker + `"}}]}]}`),
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				prep, err := NewEngine(mustEngineStore(t), nil).MaskProtocolJSON(
					context.Background(), p, Scope{SessionHMAC: "synthetic-av-invalid"}, tc.id, tc.body, RequestPriority)
				if err == nil || prep == nil {
					t.Fatalf("invalid media was not rejected: prep=%t err=%v", prep != nil, err)
				}
				defer prep.Close()
				if privacyErrorCode(t, err) != CodeInvalid || prep.Body() != nil {
					t.Fatalf("expected invalid media with no body, got %v", err)
				}
				if strings.Contains(err.Error(), audioData) || strings.Contains(err.Error(), videoData) ||
					strings.Contains(err.Error(), audioMarker) || strings.Contains(err.Error(), videoMarker) {
					t.Fatal("invalid media error carries a media value")
				}
			})
		}
	})
}
