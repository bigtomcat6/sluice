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

// mediaTestImage returns PNG bytes and a base64 encoding whose text contains a
// synthetic marker. The marker lets a test use the same hit-able value in
// ordinary text and in a media slot without searching hit summaries for the
// original value.
func mediaTestImage() (data, marker string) {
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
	png = append(png, []byte("synthetic-inline-image-bytes")...)
	data = base64.StdEncoding.EncodeToString(png)
	marker = data[len(data)-42 : len(data)-26]
	return data, marker
}

func mediaTestDataURL(data string) string {
	return "data:image/png;base64," + data
}

func TestMediaPrivacyAuthorization(t *testing.T) {
	const (
		textSentinel = "SYNTHETIC_MEDIA_TEXT"
		urlSentinel  = "SYNTHETIC_MEDIA_URL"
	)
	imageData, inlineMarker := mediaTestImage()
	imageURL := "https://images.example.test/a.png?signature=" + urlSentinel
	userChat := []byte(`{"model":"m","messages":[{"role":"user","content":[
		{"type":"text","text":"ordinary ` + textSentinel + `"},
		{"type":"image_url","image_url":{"url":"` + mediaTestDataURL(imageData) + `"}}
	]}]}`)
	userResponses := []byte(`{"model":"m","input":[{"type":"message","role":"user","content":[
		{"type":"input_text","text":"ordinary ` + textSentinel + `"},
		{"type":"input_image","image_url":"` + imageURL + `"}
	]}]}`)
	userAnthropic := []byte(`{"model":"m","max_tokens":16,"messages":[{"role":"user","content":[
		{"type":"text","text":"ordinary ` + textSentinel + `"},
		{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + imageData + `"}}
	]}]}`)

	fixture := newServiceFixture(t, func(s *Settings) {
		s.Words = []string{textSentinel, urlSentinel, inlineMarker}
	}, false)
	deny := fixture.svc.Freeze()
	body := append([]byte(nil), userChat...)
	body = bytes.Replace(body, []byte(`{"model":"m",`), []byte(`{"model":"m","allow_opaque_media":true,`), 1)

	t.Run("frozen settings deny until an explicit later revision", func(t *testing.T) {
		prep, err := fixture.svc.PrepareProtocol(context.Background(), deny, RequestMeta{}, protocol.OpenAIChat, body)
		if prep == nil {
			t.Fatal("denied prepare returned nil Prepared")
		}
		defer prep.Close()
		if err == nil || privacyErrorCode(t, err) != CodeBlocked || StatusCode(err) != 400 {
			t.Fatalf("expected privacy_blocked, got %v", err)
		}
		if prep.Body() != nil || prep.HasOpaqueMedia() {
			t.Fatal("denied media request kept a body or media marker")
		}
		if strings.Contains(err.Error(), urlSentinel) || strings.Contains(err.Error(), imageData) {
			t.Fatal("denial error carries a media value")
		}

		fixture.update(t, func(s *Settings) { s.AllowOpaqueMedia = true })
		allow := fixture.svc.Freeze()
		prepAllow, err := fixture.svc.PrepareProtocol(context.Background(), allow, RequestMeta{}, protocol.OpenAIChat, body)
		if err != nil {
			t.Fatalf("permitted media prepare failed: %v", err)
		}
		defer prepAllow.Close()
		if !prepAllow.HasOpaqueMedia() {
			t.Fatal("permitted media request has no media marker")
		}
		out := prepAllow.Body()
		if !bytes.Contains(out, []byte(mediaTestDataURL(imageData))) {
			t.Fatal("permitted data URL changed")
		}
		if bytes.Contains(out, []byte(textSentinel)) {
			t.Fatal("ordinary text was not masked")
		}
		foundText := false
		for _, hit := range prepAllow.Hits() {
			value, ok := prepAllow.Capture().Reveal(hit.ID)
			if ok && value == textSentinel {
				foundText = true
			}
			if ok && value == inlineMarker {
				t.Fatal("media slot value was captured")
			}
		}
		if !foundText {
			t.Fatal("ordinary text hit is missing")
		}

		// The old frozen handle still denies after the new revision is saved.
		again, err := fixture.svc.PrepareProtocol(context.Background(), deny, RequestMeta{}, protocol.OpenAIChat, body)
		if again == nil {
			t.Fatal("stale frozen prepare returned nil")
		}
		defer again.Close()
		if err == nil || privacyErrorCode(t, err) != CodeBlocked {
			t.Fatalf("frozen deny handle changed: %v", err)
		}
	})

	t.Run("provider exemption and Enabled false cannot grant media", func(t *testing.T) {
		fixture.update(t, func(s *Settings) {
			s.Enabled = true
			s.AllowOpaqueMedia = false
			s.UnmaskedProviders = []string{"local"}
		})
		exempt := fixture.svc.Freeze()
		meta := RequestMeta{ProviderID: "local", BaseURL: "http://127.0.0.1:11434"}
		prep, err := fixture.svc.PrepareProtocol(context.Background(), exempt, meta, protocol.OpenAIChat, userChat)
		if prep == nil {
			t.Fatal("exempt prepare returned nil")
		}
		defer prep.Close()
		if err == nil || privacyErrorCode(t, err) != CodeBlocked {
			t.Fatalf("provider exemption granted media: %v", err)
		}
		if prep.Body() != nil {
			t.Fatal("provider-exempt denied media kept a body")
		}

		disabled := newServiceFixture(t, nil, false)
		disabled.update(t, func(s *Settings) { s.AllowOpaqueMedia = false })
		prepDisabled, err := disabled.svc.PrepareProtocol(context.Background(), disabled.svc.Freeze(), RequestMeta{}, protocol.OpenAIChat, userChat)
		if prepDisabled == nil {
			t.Fatal("disabled prepare returned nil")
		}
		defer prepDisabled.Close()
		if err == nil || privacyErrorCode(t, err) != CodeBlocked {
			t.Fatalf("Enabled=false granted media: %v", err)
		}
	})

	t.Run("allowed media bypasses text scanning but keeps Enabled false pass-through", func(t *testing.T) {
		disabled := newServiceFixture(t, nil, false)
		disabled.update(t, func(s *Settings) {
			s.AllowOpaqueMedia = true
			s.Words = []string{textSentinel}
		})
		prep, err := disabled.svc.PrepareProtocol(context.Background(), disabled.svc.Freeze(), RequestMeta{}, protocol.OpenAIChat, userChat)
		if err != nil {
			t.Fatalf("disabled allowed media failed: %v", err)
		}
		defer prep.Close()
		if !prep.HasOpaqueMedia() {
			t.Fatal("disabled media request has no media marker")
		}
		if out := prep.Body(); !bytes.Contains(out, []byte(mediaTestDataURL(imageData))) ||
			!bytes.Contains(out, []byte(textSentinel)) {
			t.Fatal("disabled media body was rewritten")
		}
	})

	t.Run("final body decides the media marker", func(t *testing.T) {
		fixture.update(t, func(s *Settings) {
			s.Enabled = true
			s.AllowOpaqueMedia = true
		})
		p := fixture.svc.Freeze()
		for i, tc := range []struct {
			id        protocol.ID
			body      []byte
			wantMedia bool
		}{
			{id: protocol.OpenAIChat, body: userChat, wantMedia: true},
			{id: protocol.OpenAIResponses, body: userResponses, wantMedia: true},
			{id: protocol.AnthropicMessages, body: userAnthropic, wantMedia: true},
			{id: protocol.OpenAIChat, body: []byte(`{"model":"m","messages":[{"role":"user","content":"plain ` + textSentinel + `"}]}`), wantMedia: false},
		} {
			prep, err := fixture.svc.PrepareProtocol(context.Background(), p, RequestMeta{}, tc.id, tc.body)
			if err != nil || prep == nil {
				t.Fatalf("case %d prepare failed: prep=%t err=%v", i, prep != nil, err)
			}
			if got := prep.HasOpaqueMedia(); got != tc.wantMedia {
				t.Fatalf("case %d media marker=%t want=%t", i, got, tc.wantMedia)
			}
			prep.Close()
		}
	})

	t.Run("unavailable configuration still fails closed with 503", func(t *testing.T) {
		unavailable := newServiceFixture(t, func(s *Settings) { s.AllowOpaqueMedia = true }, false)
		p := unavailable.svc.Freeze()
		if err := unavailable.svc.Close(context.Background()); err != nil {
			t.Fatalf("close service: %v", err)
		}
		prep, err := unavailable.svc.PrepareProtocol(context.Background(), p, RequestMeta{}, protocol.OpenAIChat, userChat)
		if prep == nil {
			t.Fatal("unavailable prepare returned nil")
		}
		defer prep.Close()
		if err == nil || privacyErrorCode(t, err) != CodeConfigurationUnavailable || StatusCode(err) != 503 {
			t.Fatalf("expected unavailable 503, got %v", err)
		}
		if prep.Body() != nil {
			t.Fatal("unavailable media request kept a body")
		}

		enginePrep, engineErr := NewEngine(nil, nil).MaskProtocolJSON(
			context.Background(), p, Scope{SessionHMAC: "synthetic-media-unavailable"}, protocol.OpenAIChat, userChat, RequestPriority)
		if enginePrep == nil {
			t.Fatal("nil-store engine returned nil")
		}
		defer enginePrep.Close()
		if engineErr == nil || privacyErrorCode(t, engineErr) != CodeConfigurationUnavailable || StatusCode(engineErr) != 503 {
			t.Fatalf("expected unavailable 503 from missing store, got %v", engineErr)
		}
		if enginePrep.Body() != nil || enginePrep.HasOpaqueMedia() {
			t.Fatal("missing store kept a body or media marker")
		}
	})

	t.Run("direct Engine cannot bypass authorization", func(t *testing.T) {
		fixture.update(t, func(s *Settings) {
			s.Enabled = true
			s.AllowOpaqueMedia = false
		})
		denied := fixture.svc.Freeze()
		engine := NewEngine(mustEngineStore(t), nil)
		prep, err := engine.MaskProtocolJSON(context.Background(), denied, Scope{SessionHMAC: "synthetic-media-direct"}, protocol.OpenAIChat, userChat, RequestPriority)
		if prep == nil {
			t.Fatal("direct denied engine returned nil")
		}
		defer prep.Close()
		if err == nil || privacyErrorCode(t, err) != CodeBlocked || prep.Body() != nil {
			t.Fatalf("direct Engine bypassed media denial: %v", err)
		}

		fixture.update(t, func(s *Settings) { s.AllowOpaqueMedia = true })
		allowed := fixture.svc.Freeze()
		prep2, err := engine.MaskProtocolJSON(context.Background(), allowed, Scope{SessionHMAC: "synthetic-media-direct-allow"}, protocol.OpenAIChat, userChat, RequestPriority)
		if err != nil || prep2 == nil {
			t.Fatalf("direct allowed engine failed: prep=%t err=%v", prep2 != nil, err)
		}
		defer prep2.Close()
		if !prep2.HasOpaqueMedia() {
			t.Fatal("direct allowed engine lost the media marker")
		}
	})

	t.Run("invalid media forms are rejected without leaking values", func(t *testing.T) {
		fixture.update(t, func(s *Settings) {
			s.Enabled = true
			s.AllowOpaqueMedia = true
		})
		p := fixture.svc.Freeze()
		cases := []struct {
			name string
			id   protocol.ID
			body []byte
		}{
			{
				name: "invalid base64",
				id:   protocol.OpenAIChat,
				body: []byte(`{"model":"m","messages":[{"role":"user","content":[
					{"type":"image_url","image_url":{"url":"data:image/png;base64,SYNTHETIC_MEDIA"}}
				]}]}`),
			},
			{
				name: "assistant image",
				id:   protocol.OpenAIChat,
				body: []byte(`{"model":"m","messages":[
					{"role":"user","content":"hello"},
					{"role":"assistant","content":[{"type":"image_url","image_url":{"url":"` + mediaTestDataURL(imageData) + `"}}]}
				]}`),
			},
			{
				name: "responses object source",
				id:   protocol.OpenAIResponses,
				body: []byte(`{"model":"m","input":[{"type":"message","role":"user","content":[
					{"type":"input_image","image_url":{"url":"` + imageURL + `"}}
				]}]}`),
			},
		}
		for _, tc := range cases {
			prep, err := fixture.svc.PrepareProtocol(context.Background(), p, RequestMeta{}, tc.id, tc.body)
			if prep == nil {
				t.Fatalf("case %s prepare returned nil", tc.name)
			}
			bodyOut := prep.Body()
			prep.Close()
			if err == nil || privacyErrorCode(t, err) != CodeInvalid {
				t.Fatalf("case %s expected privacy_invalid_request, got %v", tc.name, err)
			}
			if bodyOut != nil {
				t.Fatalf("case %s invalid media kept a body", tc.name)
			}
			if strings.Contains(err.Error(), urlSentinel) || strings.Contains(err.Error(), imageData) {
				t.Fatalf("case %s error carries media", tc.name)
			}
		}
	})
}

func TestMediaOpaqueSlots(t *testing.T) {
	const (
		textSentinel   = "SYNTHETIC_OPAQUE_TEXT"
		urlSentinel    = "SYNTHETIC_OPAQUE_URL"
		sharedSentinel = "SYNTHETIC_OPAQUE_SHARED"
		toolSentinel   = "SYNTHETIC_OPAQUE_TOOL"
	)
	imageData, inlineMarker := mediaTestImage()
	dataURL := mediaTestDataURL(imageData)
	imageURL := "https://images.example.test/b.png?signature=" + urlSentinel + "&shared=" + sharedSentinel
	textPart := "ordinary " + textSentinel + " " + sharedSentinel

	words := []string{textSentinel, urlSentinel, sharedSentinel, inlineMarker, toolSentinel}
	p := privacyTestPolicy(t, func(s *Settings) {
		s.Words = words
		s.AllowOpaqueMedia = true
	})

	type slotCase struct {
		name     string
		id       protocol.ID
		body     []byte
		texts    []string
		wantURLs []string
		wantData string
	}
	cases := []slotCase{
		{
			name: "chat-image-url",
			id:   protocol.OpenAIChat,
			body: []byte(`{"model":"m","messages":[{"role":"user","content":[
				{"type":"text","text":"` + textPart + `"},
				{"type":"image_url","image_url":{"url":"` + dataURL + `","detail":"high"}},
				{"type":"image_url","image_url":{"url":"` + imageURL + `"}}
			]}]}`),
			texts:    []string{textPart},
			wantURLs: []string{dataURL, imageURL},
			wantData: imageData,
		},
		{
			name: "responses-input-image-string",
			id:   protocol.OpenAIResponses,
			body: []byte(`{"model":"m","input":[{"type":"message","role":"user","content":[
				{"type":"input_text","text":"` + textPart + `"},
				{"type":"input_image","image_url":"` + imageURL + `"}
			]}]}`),
			texts:    []string{textPart},
			wantURLs: []string{imageURL},
		},
		{
			name: "anthropic-image-source",
			id:   protocol.AnthropicMessages,
			body: []byte(`{"model":"m","max_tokens":16,"messages":[{"role":"user","content":[
				{"type":"text","text":"` + textPart + `"},
				{"type":"image","source":{"type":"url","url":"` + imageURL + `"}},
				{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + imageData + `"}}
			]}]}`),
			texts:    []string{textPart},
			wantURLs: []string{imageURL},
			wantData: imageData,
		},
		{
			name: "gemini-inline-data",
			id:   protocol.Gemini,
			body: []byte(`{"contents":[{"role":"user","parts":[
				{"text":"` + textPart + `"},
				{"inlineData":{"mimeType":"image/png","data":"` + imageData + `"}}
			]}]}`),
			texts:    []string{textPart},
			wantData: imageData,
		},
		{
			name:  "ollama-images",
			id:    protocol.Ollama,
			body:  []byte(`{"model":"m","messages":[{"role":"user","content":"` + textPart + `","images":["` + imageData + `"]}]}`),
			texts: []string{textPart},
		},
		{
			name: "gemini-file-data",
			id:   protocol.Gemini,
			body: []byte(`{"contents":[{"role":"user","parts":[
				{"text":"` + textPart + `"},
				{"fileData":{"mimeType":"image/png","fileUri":"https://example.test/` + urlSentinel + `"}}
			]}]}`),
			texts: []string{textPart},
		},
	}

	for i := range cases {
		tc := cases[i]
		t.Run(tc.name, func(t *testing.T) {
			texts, err := collectProtocolTexts(tc.id, tc.body)
			if err != nil {
				t.Fatalf("collect failed: %v", err)
			}
			if len(texts) != len(tc.texts) {
				t.Fatalf("collected %d texts, want %d: %q", len(texts), len(tc.texts), texts)
			}
			for j := range texts {
				if texts[j] != tc.texts[j] {
					t.Fatalf("text %d = %q, want %q", j, texts[j], tc.texts[j])
				}
			}
			if bytes.Contains([]byte(strings.Join(texts, "\x00")), []byte(urlSentinel)) ||
				bytes.Contains([]byte(strings.Join(texts, "\x00")), []byte(inlineMarker)) {
				t.Fatal("media value entered the text scan")
			}

			// Ollama images and Gemini fileData are not admitted by this release;
			// their walker slots are opaque, but the media inspector must still
			// refuse to give them send permission.
			if tc.id == protocol.Ollama || tc.name == "gemini-file-data" {
				if _, err := protocol.InspectRequestMedia(tc.id, tc.body); err == nil {
					t.Fatal("unadmitted media slot was accepted")
				}
				return
			}

			prep, err := NewEngine(mustEngineStore(t), nil).MaskProtocolJSON(
				context.Background(), p, Scope{SessionHMAC: "synthetic-opaque-" + tc.name}, tc.id, tc.body, RequestPriority)
			if err != nil || prep == nil {
				t.Fatalf("mask failed: prep=%t err=%v", prep != nil, err)
			}
			defer prep.Close()
			if !prep.HasOpaqueMedia() {
				t.Fatal("media marker missing")
			}
			out := prep.Body()
			if out == nil {
				t.Fatal("masked body missing")
			}
			for _, want := range tc.wantURLs {
				if !bytes.Contains(out, []byte(want)) {
					t.Fatal("media URL changed")
				}
			}
			if tc.wantData != "" && !bytes.Contains(out, []byte(tc.wantData)) {
				t.Fatal("inline media bytes changed")
			}
			foundText, foundShared, foundMedia := false, false, false
			sharedCount := 0
			for _, hit := range prep.Hits() {
				value, ok := prep.Capture().Reveal(hit.ID)
				if !ok {
					continue
				}
				switch value {
				case textSentinel:
					foundText = true
				case sharedSentinel:
					foundShared = true
					sharedCount = hit.Count
				case urlSentinel, inlineMarker:
					foundMedia = true
				}
			}
			if !foundText || !foundShared {
				t.Fatalf("ordinary text produced no hit: text=%t shared=%t", foundText, foundShared)
			}
			if sharedCount != 1 {
				t.Fatalf("shared text/media value hit count=%d, want 1", sharedCount)
			}
			if foundMedia {
				t.Fatal("media slot value entered capture")
			}
		})
	}

	t.Run("responses image and file detail stay protocol metadata", func(t *testing.T) {
		pdf := base64.StdEncoding.EncodeToString([]byte("%PDF-1.7\nsynthetic-detail\n"))
		body := []byte(`{"model":"m","input":[{"type":"message","role":"user","content":[
			{"type":"input_text","text":"ordinary high low"},
			{"type":"input_image","image_url":"` + imageURL + `","detail":"high"},
			{"type":"input_file","file_data":"data:application/pdf;base64,` + pdf + `","detail":"low"}
		]}]}`)
		texts, err := collectProtocolTexts(protocol.OpenAIResponses, body)
		if err != nil {
			t.Fatalf("collect failed: %v", err)
		}
		if len(texts) != 1 || texts[0] != "ordinary high low" {
			t.Fatalf("detail entered the text scan: %q", texts)
		}
		detailPolicy := privacyTestPolicy(t, func(s *Settings) {
			s.Words = []string{"high", "low"}
			s.AllowOpaqueMedia = true
		})
		prep, err := NewEngine(mustEngineStore(t), nil).MaskProtocolJSON(
			context.Background(), detailPolicy, Scope{SessionHMAC: "synthetic-detail"}, protocol.OpenAIResponses, body, RequestPriority)
		if err != nil || prep == nil {
			t.Fatalf("mask failed: prep=%t err=%v", prep != nil, err)
		}
		defer prep.Close()
		out := prep.Body()
		if !bytes.Contains(out, []byte(`"detail":"high"`)) || !bytes.Contains(out, []byte(`"detail":"low"`)) {
			t.Fatalf("media detail changed: %s", out)
		}
		if !bytes.Contains(out, []byte(imageURL)) || !bytes.Contains(out, []byte(pdf)) {
			t.Fatalf("media source changed: %s", out)
		}
		counts := map[string]int{}
		for _, hit := range prep.Hits() {
			if value, ok := prep.Capture().Reveal(hit.ID); ok {
				counts[value] = hit.Count
			}
		}
		if len(counts) != 2 || counts["high"] != 1 || counts["low"] != 1 {
			t.Fatalf("detail was scanned as text: %v", counts)
		}
	})

	t.Run("tool business keys stay text", func(t *testing.T) {
		arguments, err := json.Marshal(`{"type":"image","image_url":"` + dataURL + `","source":{"url":"` + imageURL + `","data":"` + imageData + `"},"signature":"` + toolSentinel + `"}`)
		if err != nil {
			t.Fatalf("marshal arguments: %v", err)
		}
		body := []byte(`{"model":"m","messages":[
			{"role":"user","content":"ordinary ` + textSentinel + `"},
			{"role":"assistant","tool_calls":[{"id":"call_1","type":"function","function":{"name":"business","arguments":` + string(arguments) + `}}]}
		]}`)
		prep, err := NewEngine(mustEngineStore(t), nil).MaskProtocolJSON(
			context.Background(), p, Scope{SessionHMAC: "synthetic-opaque-tool"}, protocol.OpenAIChat, body, RequestPriority)
		if err != nil || prep == nil {
			t.Fatalf("tool mask failed: prep=%t err=%v", prep != nil, err)
		}
		defer prep.Close()
		if prep.HasOpaqueMedia() {
			t.Fatal("tool business image keys were treated as media")
		}
		foundURL, foundInline, foundTool := false, false, false
		for _, hit := range prep.Hits() {
			value, ok := prep.Capture().Reveal(hit.ID)
			if !ok {
				continue
			}
			switch value {
			case urlSentinel:
				foundURL = true
			case inlineMarker:
				foundInline = true
			case toolSentinel:
				foundTool = true
			}
		}
		if !foundURL || !foundInline || !foundTool {
			t.Fatalf("tool business values were skipped: url=%t inline=%t tool=%t", foundURL, foundInline, foundTool)
		}
	})

	t.Run("responses tool argument detail stays text", func(t *testing.T) {
		arguments, err := json.Marshal(`{"type":"input_file","detail":"` + toolSentinel + `"}`)
		if err != nil {
			t.Fatalf("marshal arguments: %v", err)
		}
		body := []byte(`{"model":"m","input":[
			{"type":"function_call","call_id":"call_1","name":"business","arguments":` + string(arguments) + `},
			{"type":"function_call_output","call_id":"call_1","output":"ok"}
		]}`)
		prep, err := NewEngine(mustEngineStore(t), nil).MaskProtocolJSON(
			context.Background(), p, Scope{SessionHMAC: "synthetic-opaque-tool-detail"}, protocol.OpenAIResponses, body, RequestPriority)
		if err != nil || prep == nil {
			t.Fatalf("tool detail mask failed: prep=%t err=%v", prep != nil, err)
		}
		defer prep.Close()
		if prep.HasOpaqueMedia() {
			t.Fatal("tool business detail was treated as media")
		}
		found := false
		for _, hit := range prep.Hits() {
			if value, ok := prep.Capture().Reveal(hit.ID); ok && value == toolSentinel {
				found = true
			}
		}
		if !found {
			t.Fatal("tool business detail was not scanned")
		}
	})

	t.Run("Responses nested object stays scanned and rejected", func(t *testing.T) {
		body := []byte(`{"model":"m","input":[{"type":"message","role":"user","content":[
			{"type":"input_image","image_url":{"url":"` + imageURL + `"}}
		]}]}`)
		texts, err := collectProtocolTexts(protocol.OpenAIResponses, body)
		if err != nil {
			t.Fatalf("collect failed: %v", err)
		}
		found := false
		for _, text := range texts {
			if text == imageURL {
				found = true
			}
		}
		if !found {
			t.Fatal("object image_url was made opaque without admission")
		}
		if _, err := protocol.InspectRequestMedia(protocol.OpenAIResponses, body); err == nil {
			t.Fatal("nested object image_url was accepted")
		}
	})
}

// TestMediaAuditCacheKeepsPolicyAuthorization proves the request-local audit
// memo shares only the structural media count. The permission itself must still
// come from each caller's frozen policy, so a cache filled under an allowing
// policy cannot authorize a denied one (or the reverse) within one request.
func TestMediaAuditCacheKeepsPolicyAuthorization(t *testing.T) {
	imageData, _ := mediaTestImage()
	imageBody := []byte(`{"model":"m","messages":[{"role":"user","content":[
		{"type":"image_url","image_url":{"url":"` + mediaTestDataURL(imageData) + `"}}
	]}]}`)
	textBody := []byte(`{"model":"m","messages":[{"role":"user","content":"plain text"}]}`)

	allow := mustSettingsPolicy(t, Settings{AllowOpaqueMedia: true})
	deny := mustSettingsPolicy(t, Settings{AllowOpaqueMedia: false})
	cache := protocol.NewRequestAuditCache()

	media, _, err := inspectRequestPrivacyCached(cache, allow, protocol.OpenAIChat, imageBody, 0)
	if err != nil || !media {
		t.Fatalf("allow policy: media=%v err=%v", media, err)
	}
	// The same exact bytes now hit the memo, but the deny policy still decides.
	media, _, err = inspectRequestPrivacyCached(cache, deny, protocol.OpenAIChat, imageBody, 0)
	if err == nil || privacyErrorCode(t, err) != CodeBlocked || media {
		t.Fatalf("deny policy reused another policy's permission: media=%v err=%v", media, err)
	}
	// A cached text verdict stays no-media and needs no permission.
	media, _, err = inspectRequestPrivacyCached(cache, deny, protocol.OpenAIChat, textBody, 0)
	if err != nil || media {
		t.Fatalf("text body: media=%v err=%v", media, err)
	}
	media, _, err = inspectRequestPrivacyCached(cache, allow, protocol.OpenAIChat, textBody, 0)
	if err != nil || media {
		t.Fatalf("text body hit: media=%v err=%v", media, err)
	}
}
