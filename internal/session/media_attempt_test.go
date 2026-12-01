package session

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"sluice/internal/credentials"
	"sluice/internal/gateway"
	"sluice/internal/protocol"
	"sluice/internal/routepolicy"
)

// mediaAttemptPNG returns one valid PNG byte string whose base64 encoding keeps
// a marker so the test can prove the exact bytes crossed the conversion.
func mediaAttemptPNG(marker string) string {
	png := []byte{
		0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a,
		0x00, 0x00, 0x00, 0x0d, 'I', 'H', 'D', 'R',
		0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01,
		0x08, 0x06, 0x00, 0x00, 0x00, 0x1f, 0x15, 0xc4,
		0x89, 0x00, 0x00, 0x00, 0x0d, 'I', 'D', 'A', 'T',
		0x78, 0xda, 0x63, 0xf8, 0xcf, 0x00, 0x00, 0x00,
		0x04, 0x00, 0x01, 0x00, 0x00, 0x00, 0x00, 0x49,
		0x45, 0x4e, 0x44, 0xae, 0x42, 0x60, 0x82,
	}
	png = append(png, []byte(marker)...)
	return base64.StdEncoding.EncodeToString(png)
}

func mediaAttemptWAV(marker string) string {
	raw := []byte{'R', 'I', 'F', 'F', 0x24, 0x00, 0x00, 0x00, 'W', 'A', 'V', 'E',
		'f', 'm', 't', ' ', 0x10, 0x00, 0x00, 0x00}
	raw = append(raw, []byte(marker)...)
	return base64.StdEncoding.EncodeToString(raw)
}

func mediaAttemptChatAudioBody(t *testing.T, text, data string) []byte {
	t.Helper()
	body := map[string]any{
		"model": "m1", "max_tokens": 64,
		"messages": []any{map[string]any{"role": "user", "content": []any{
			map[string]any{"type": "text", "text": text},
			map[string]any{"type": "input_audio", "input_audio": map[string]any{"data": data, "format": "wav"}},
		}}},
	}
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func mediaAttemptChatBody(t *testing.T, text string, dataURLs ...string) []byte {
	t.Helper()
	content := []any{map[string]any{"type": "text", "text": text}}
	for _, ref := range dataURLs {
		content = append(content, map[string]any{"type": "image_url", "image_url": map[string]any{"url": ref}})
	}
	body := map[string]any{
		"model": "m1", "max_tokens": 64,
		"messages": []any{map[string]any{"role": "user", "content": content}},
	}
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func mediaAttemptValidated(t *testing.T, raw []byte) gateway.ValidatedRequest {
	t.Helper()
	return gateway.ValidatedRequest{Model: "m1", Protocol: protocol.OpenAIChat, Body: raw, TurnKind: "new_turn"}
}

func mediaAttemptValidatedGemini(t *testing.T, raw []byte) gateway.ValidatedRequest {
	t.Helper()
	return gateway.ValidatedRequest{Model: "m1", Protocol: protocol.Gemini, Body: raw, TurnKind: "new_turn"}
}

func mediaAttemptGeminiBody(t *testing.T, text, data string) []byte {
	t.Helper()
	parts := []any{map[string]any{"text": text}}
	if data != "" {
		parts = append(parts, map[string]any{"inlineData": map[string]any{"mimeType": "image/png", "data": data}})
	}
	raw, err := json.Marshal(map[string]any{
		"contents": []any{map[string]any{"role": "user", "parts": parts}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func mediaAttemptDocument(t *testing.T, mutate func(*credentials.RouterDocument)) credentials.RouterDocument {
	t.Helper()
	doc := c2Document()
	images := true
	for i := range doc.Models {
		doc.Models[i].Capabilities = &credentials.CapabilityValues{Images: &images}
	}
	doc.Providers[1].Protocol = protocol.Gemini
	doc.Providers[1].BaseURL = "https://fake.invalid/b/v1beta"
	doc.Links[0].Route = []routepolicy.Card{{Provider: "a"}, {Provider: "b"}}
	doc.Links[0].Attempts = 2
	doc.Links[0].Body = nil
	if mutate != nil {
		mutate(&doc)
	}
	return doc
}

// mediaAttemptImages reads the exact target image sources in part order. It
// deliberately does not call the production codec: the same bytes are asserted
// from independent wire parsing.
func mediaAttemptImages(t *testing.T, id protocol.ID, body []byte) []map[string]string {
	t.Helper()
	var top map[string]json.RawMessage
	if err := json.Unmarshal(body, &top); err != nil {
		t.Fatal(err)
	}
	var out []map[string]string
	switch id {
	case protocol.OpenAIChat:
		var messages []struct {
			Content json.RawMessage `json:"content"`
		}
		if err := json.Unmarshal(top["messages"], &messages); err != nil {
			t.Fatal(err)
		}
		for _, message := range messages {
			if len(message.Content) == 0 || message.Content[0] != '[' {
				continue
			}
			var parts []struct {
				Type     string `json:"type"`
				ImageURL struct {
					URL    string `json:"url"`
					Detail string `json:"detail"`
				} `json:"image_url"`
			}
			if err := json.Unmarshal(message.Content, &parts); err != nil {
				t.Fatal(err)
			}
			for _, part := range parts {
				if part.Type == "image_url" {
					out = append(out, map[string]string{"url": part.ImageURL.URL, "detail": part.ImageURL.Detail})
				}
			}
		}
	case protocol.Gemini:
		var contents []struct {
			Parts []struct {
				InlineData struct {
					MIMEType string `json:"mimeType"`
					Data     string `json:"data"`
				} `json:"inlineData"`
			} `json:"parts"`
		}
		if err := json.Unmarshal(top["contents"], &contents); err != nil {
			t.Fatal(err)
		}
		for _, content := range contents {
			for _, part := range content.Parts {
				if part.InlineData.Data != "" {
					out = append(out, map[string]string{"media_type": part.InlineData.MIMEType, "data": part.InlineData.Data})
				}
			}
		}
	}
	return out
}

// mediaAttemptChatAudio reads Chat input_audio sources independently of the
// production codec.
func mediaAttemptChatAudio(t *testing.T, body []byte) []map[string]string {
	t.Helper()
	var top map[string]json.RawMessage
	if err := json.Unmarshal(body, &top); err != nil {
		t.Fatal(err)
	}
	var messages []struct {
		Content []struct {
			Type       string `json:"type"`
			InputAudio struct {
				Data   string `json:"data"`
				Format string `json:"format"`
			} `json:"input_audio"`
		} `json:"content"`
	}
	if err := json.Unmarshal(top["messages"], &messages); err != nil {
		t.Fatal(err)
	}
	var out []map[string]string
	for _, message := range messages {
		for _, part := range message.Content {
			if part.Type == "input_audio" {
				out = append(out, map[string]string{"data": part.InputAudio.Data, "format": part.InputAudio.Format})
			}
		}
	}
	return out
}

func TestMediaFrozenAttempts(t *testing.T) {
	t.Run("candidates_public_model_and_converted_bodies", func(t *testing.T) {
		h := newConfigHarness(t, mediaAttemptDocument(t, nil))
		data1 := mediaAttemptPNG("first-image")
		data2 := mediaAttemptPNG("second-image")
		raw := mediaAttemptChatBody(t, "before", "data:image/png;base64,"+data1, "data:image/png;base64,"+data2)
		sel, key, err := h.r.Begin(context.Background(), "build", strings.Repeat("a", 64), mediaAttemptValidated(t, raw), h.now)
		if err != nil {
			t.Fatal(err)
		}
		defer h.r.End(sel, h.now, nil, false)
		if key != "fake-a" {
			t.Fatalf("initial credential=%q", key)
		}
		if !reflect.DeepEqual(sel.FailoverCandidates(), []string{"a", "b"}) {
			t.Fatalf("frozen candidates=%v", sel.FailoverCandidates())
		}
		if sel.Route.ModelID != "m1" || sel.Route.UpstreamModel != "a-one" {
			t.Fatalf("public model mapping changed: %+v", sel.Route)
		}

		first, _, err := h.r.BeginAttempt(context.Background(), sel, "a")
		if err != nil {
			t.Fatal(err)
		}
		if first.Route.ModelID != "m1" || first.Route.UpstreamModel != "a-one" {
			t.Fatalf("first target lost the public model mapping: %+v", first.Route)
		}
		firstImages := mediaAttemptImages(t, protocol.OpenAIChat, first.Body)
		if len(firstImages) != 2 || firstImages[0]["url"] != "data:image/png;base64,"+data1 ||
			firstImages[1]["url"] != "data:image/png;base64,"+data2 {
			t.Fatalf("same-protocol image bytes changed: %+v", firstImages)
		}
		first.End()

		second, _, err := h.r.BeginAttempt(context.Background(), sel, "b")
		if err != nil {
			t.Fatal(err)
		}
		if second.Route.ModelID != "m1" || second.Route.UpstreamModel != "b-one" {
			t.Fatalf("second target lost the public model mapping: %+v", second.Route)
		}
		converted := mediaAttemptImages(t, protocol.Gemini, second.Body)
		if len(converted) != 2 || converted[0]["media_type"] != "image/png" || converted[0]["data"] != data1 ||
			converted[1]["media_type"] != "image/png" || converted[1]["data"] != data2 {
			t.Fatalf("cross-protocol image bytes changed: %+v", converted)
		}
		second.End()

		if _, _, err := h.r.BeginAttempt(context.Background(), sel, "a"); err == nil {
			t.Fatal("a third send exceeded the frozen attempts limit")
		}
	})

	t.Run("audio_is_native_and_candidates_stay_frozen", func(t *testing.T) {
		h := newConfigHarness(t, mediaAttemptDocument(t, nil))
		data := mediaAttemptWAV("first-audio")
		raw := mediaAttemptChatAudioBody(t, "before", data)
		sel, key, err := h.r.Begin(context.Background(), "build", strings.Repeat("a", 64), mediaAttemptValidated(t, raw), h.now)
		if err != nil {
			t.Fatal(err)
		}
		defer h.r.End(sel, h.now, nil, false)
		if key != "fake-a" {
			t.Fatalf("initial credential=%q", key)
		}
		if !reflect.DeepEqual(sel.FailoverCandidates(), []string{"a", "b"}) {
			t.Fatalf("frozen candidates=%v", sel.FailoverCandidates())
		}
		first, _, err := h.r.BeginAttempt(context.Background(), sel, "a")
		if err != nil {
			t.Fatal(err)
		}
		audio := mediaAttemptChatAudio(t, first.Body)
		if len(audio) != 1 || audio[0]["data"] != data || audio[0]["format"] != "wav" {
			t.Fatalf("native Chat audio changed: %+v", audio)
		}
		first.End()

		// The second frozen candidate is Gemini, which cannot carry Chat's
		// input_audio. This is a local conversion failure, not a reason to
		// choose another candidate or exceed the frozen attempts.
		if second, _, err := h.r.BeginAttempt(context.Background(), sel, "b"); err == nil {
			second.End()
			t.Fatal("Chat audio converted to a Gemini candidate")
		}
	})

	t.Run("overlay_adds_or_removes_audio_video_by_final_body", func(t *testing.T) {
		data := mediaAttemptWAV("overlay-audio")
		videoData := base64.StdEncoding.EncodeToString(append(
			[]byte{0x00, 0x00, 0x00, 0x18, 'f', 't', 'y', 'p', 'i', 's', 'o', 'm'},
			[]byte("overlay-video")...))
		overlayContents := func(parts []any) map[string]json.RawMessage {
			contents, err := json.Marshal([]any{map[string]any{"role": "user", "parts": parts}})
			if err != nil {
				t.Fatal(err)
			}
			return map[string]json.RawMessage{"contents": contents}
		}
		nativeGemini := func(doc *credentials.RouterDocument) {
			doc.Providers[0].Protocol = protocol.Gemini
			doc.Providers[0].BaseURL = "https://fake.invalid/a/v1beta"
		}

		t.Run("client_media_removed", func(t *testing.T) {
			h := newConfigHarness(t, mediaAttemptDocument(t, func(doc *credentials.RouterDocument) {
				nativeGemini(doc)
				doc.Links[0].Body = overlayContents([]any{map[string]any{"text": "final text only"}})
			}))
			raw := []byte(`{"contents":[{"role":"user","parts":[` +
				`{"text":"before"},` +
				`{"inlineData":{"mimeType":"video/mp4","data":"` + videoData + `"},` +
				`"videoMetadata":{"startOffset":"1.5s","endOffset":"2s","fps":2.5}}]}]}`)
			sel, _, err := h.r.Begin(context.Background(), "build", strings.Repeat("a", 64), mediaAttemptValidatedGemini(t, raw), h.now)
			if err != nil {
				t.Fatal(err)
			}
			defer h.r.End(sel, h.now, nil, false)
			if got := mediaAttemptImages(t, protocol.Gemini, sel.Body); len(got) != 0 {
				t.Fatalf("overlay-removed video survived the final body: %+v", got)
			}
		})

		t.Run("client_text_gains_audio_and_video", func(t *testing.T) {
			h := newConfigHarness(t, mediaAttemptDocument(t, func(doc *credentials.RouterDocument) {
				nativeGemini(doc)
				doc.Links[0].Body = overlayContents([]any{
					map[string]any{"text": "final text"},
					map[string]any{"inlineData": map[string]any{"mimeType": "audio/wav", "data": data}},
					map[string]any{"inlineData": map[string]any{"mimeType": "video/mp4", "data": videoData},
						"videoMetadata": map[string]any{"startOffset": "1.5s", "endOffset": "2s", "fps": 2.5}},
				})
			}))
			raw := mediaAttemptGeminiBody(t, "before", "")
			sel, _, err := h.r.Begin(context.Background(), "build", strings.Repeat("a", 64), mediaAttemptValidatedGemini(t, raw), h.now)
			if err != nil {
				t.Fatal(err)
			}
			defer h.r.End(sel, h.now, nil, false)
			media := mediaAttemptImages(t, protocol.Gemini, sel.Body)
			if len(media) != 2 || media[0]["media_type"] != "audio/wav" || media[0]["data"] != data ||
				media[1]["media_type"] != "video/mp4" || media[1]["data"] != videoData {
				t.Fatalf("overlay-introduced audio/video is not byte exact: %+v", media)
			}
			body := string(sel.Body)
			if !strings.Contains(body, `"startOffset":"1.5s"`) ||
				!strings.Contains(body, `"endOffset":"2s"`) || !strings.Contains(body, `"fps":2.5`) {
				t.Fatalf("overlay video metadata changed: %s", body)
			}
		})
	})

	t.Run("overlay_adds_or_removes_media_by_final_body", func(t *testing.T) {
		data := mediaAttemptPNG("overlay-image")
		overlayContents := func(parts []any) map[string]json.RawMessage {
			contents, err := json.Marshal([]any{map[string]any{"role": "user", "parts": parts}})
			if err != nil {
				t.Fatal(err)
			}
			return map[string]json.RawMessage{"contents": contents}
		}

		t.Run("client_media_removed", func(t *testing.T) {
			h := newConfigHarness(t, mediaAttemptDocument(t, func(doc *credentials.RouterDocument) {
				doc.Links[0].Body = overlayContents([]any{map[string]any{"text": "final text only"}})
			}))
			raw := mediaAttemptGeminiBody(t, "before", data)
			sel, _, err := h.r.Begin(context.Background(), "build", strings.Repeat("a", 64), mediaAttemptValidatedGemini(t, raw), h.now)
			if err != nil {
				t.Fatal(err)
			}
			defer h.r.End(sel, h.now, nil, false)
			if got := mediaAttemptImages(t, protocol.OpenAIChat, sel.Body); len(got) != 0 {
				t.Fatalf("overlay-removed image survived the final body: %+v", got)
			}
		})

		t.Run("client_text_gains_media", func(t *testing.T) {
			h := newConfigHarness(t, mediaAttemptDocument(t, func(doc *credentials.RouterDocument) {
				doc.Links[0].Body = overlayContents([]any{map[string]any{"text": "final text"}, map[string]any{
					"inlineData": map[string]any{"mimeType": "image/png", "data": data},
				}})
			}))
			raw := mediaAttemptGeminiBody(t, "before", "")
			sel, _, err := h.r.Begin(context.Background(), "build", strings.Repeat("a", 64), mediaAttemptValidatedGemini(t, raw), h.now)
			if err != nil {
				t.Fatal(err)
			}
			defer h.r.End(sel, h.now, nil, false)
			images := mediaAttemptImages(t, protocol.OpenAIChat, sel.Body)
			if len(images) != 1 || images[0]["url"] != "data:image/png;base64,"+data {
				t.Fatalf("overlay-introduced image is not in the final body: %+v", images)
			}
		})
	})
}
