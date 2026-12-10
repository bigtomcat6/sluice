package app

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"sluice/internal/configured"
	"sluice/internal/credentials"
	"sluice/internal/gateway"
	"sluice/internal/privacy"
	"sluice/internal/protocol"
	"sluice/internal/session"
	"sluice/internal/store"
)

const (
	mediaAppTextSentinel = "MEDIA_APP_TEXT_SENTINEL"
	mediaAppURLSentinel  = "MEDIA_APP_URL_SENTINEL"
	mediaAppToolSentinel = "MEDIA_APP_TOOL_SENTINEL"
)

func mediaAppPNG(marker string) string {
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

func mediaAppWAV(marker string) string {
	raw := []byte{'R', 'I', 'F', 'F', 0x24, 0x00, 0x00, 0x00, 'W', 'A', 'V', 'E',
		'f', 'm', 't', ' ', 0x10, 0x00, 0x00, 0x00}
	raw = append(raw, []byte(marker)...)
	return base64.StdEncoding.EncodeToString(raw)
}

func mediaAppMP4(marker string) string {
	raw := []byte{0x00, 0x00, 0x00, 0x18, 'f', 't', 'y', 'p', 'i', 's', 'o', 'm'}
	raw = append(raw, []byte(marker)...)
	return base64.StdEncoding.EncodeToString(raw)
}

func mediaAppAudioPart(data, format string) map[string]any {
	return map[string]any{"type": "input_audio", "input_audio": map[string]any{"data": data, "format": format}}
}

func mediaAppChatBody(t *testing.T, content []any) []byte {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"model": "build", "max_tokens": 64,
		"messages": []any{map[string]any{"role": "user", "content": content}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func mediaAppImagePart(dataURL string) map[string]any {
	return map[string]any{"type": "image_url", "image_url": map[string]any{"url": dataURL}}
}

func mediaAppGeminiBody(t *testing.T, text, data string) []byte {
	t.Helper()
	parts := []any{map[string]any{"text": text}}
	if data != "" {
		parts = append(parts, map[string]any{"inlineData": map[string]any{"mimeType": "image/png", "data": data}})
	}
	raw, err := json.Marshal(map[string]any{"contents": []any{map[string]any{"role": "user", "parts": parts}}})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func mediaAppGeminiPartsBody(t *testing.T, text string, extra ...any) []byte {
	t.Helper()
	parts := []any{map[string]any{"text": text}}
	parts = append(parts, extra...)
	raw, err := json.Marshal(map[string]any{"contents": []any{map[string]any{"role": "user", "parts": parts}}})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// mediaAppPrivacy installs a private service on the dispatcher and publishes
// exactly the test policy. The fixture's synthetic words are replaced.
func mediaAppPrivacy(t *testing.T, d *Dispatcher, enabled, allow bool, words []string) *privacy.Service {
	t.Helper()
	s, _ := privacyFixture(t, d, enabled, "")
	doc := s.Inspect()
	settings := doc.Settings
	settings.Enabled = enabled
	settings.AllowOpaqueMedia = allow
	if words != nil {
		settings.Words = words
	}
	if _, err := s.Update(context.Background(), privacy.UpdateRequest{BaseRevision: doc.Revision, Settings: settings}); err != nil {
		t.Fatal(err)
	}
	return s
}

func mediaAppUpdatePrivacy(t testing.TB, s *privacy.Service, mutate func(*privacy.Settings)) {
	t.Helper()
	doc := s.Inspect()
	settings := doc.Settings
	mutate(&settings)
	if _, err := s.Update(context.Background(), privacy.UpdateRequest{BaseRevision: doc.Revision, Settings: settings}); err != nil {
		t.Fatal(err)
	}
}

func mediaAppConfig(t *testing.T, d *Dispatcher, mutate func(*credentials.RouterDocument)) {
	t.Helper()
	doc, err := credentials.ReadRouter(filepath.Join(os.Getenv("HOME"), "router.json"))
	if err != nil {
		t.Fatal(err)
	}
	mutate(&doc)
	if _, err := d.router.PutConfig(context.Background(), session.ConfigUpdate{
		BaseRevision: d.runtime.Load().Revision(),
		Models:       doc.Models,
		Providers:    doc.Providers,
		Links:        doc.Links,
	}); err != nil {
		t.Fatal(err)
	}
}

// Media-policy tests opt in to the independent model image declaration, so
// their privacy/codec assertions do not stop at the capability default.
func mediaAppDispatcher(t *testing.T, attempts int, rt http.RoundTripper, options ...func(*seams)) (*Dispatcher, *store.Store) {
	t.Helper()
	d, st := attemptDispatcher(t, attempts, rt, options...)
	mediaAppConfig(t, d, func(doc *credentials.RouterDocument) {
		images := true
		for i := range doc.Models {
			doc.Models[i].Capabilities = &credentials.CapabilityValues{Images: &images}
		}
	})
	return d, st
}

func mediaAppDispatch(t *testing.T, d *Dispatcher, body []byte, stream bool) (*httptest.ResponseRecorder, error) {
	t.Helper()
	w := httptest.NewRecorder()
	err := d.DispatchRequest(context.Background(), w, configured.RequestContext{Resource: "chat"},
		http.Header{"X-Session-Id": []string{"media-dispatch-session"}}, body)
	return w, err
}

func mediaAppDispatchGemini(t *testing.T, d *Dispatcher, body []byte) (*httptest.ResponseRecorder, error) {
	t.Helper()
	w := httptest.NewRecorder()
	err := d.DispatchRequest(context.Background(), w, configured.RequestContext{
		EndpointID: "build", Resource: string(protocol.Gemini), Protocol: protocol.Gemini,
	}, http.Header{"X-Session-Id": []string{"media-dispatch-session"}}, body)
	return w, err
}

func mediaAppDispatchResponses(t *testing.T, d *Dispatcher, body []byte) (*httptest.ResponseRecorder, error) {
	t.Helper()
	w := httptest.NewRecorder()
	err := d.DispatchRequest(context.Background(), w, configured.RequestContext{
		Resource: string(protocol.OpenAIResponses), Protocol: protocol.OpenAIResponses,
	}, http.Header{"X-Session-Id": []string{"media-dispatch-session"}}, body)
	return w, err
}

type mediaAppRecorder struct {
	mu     sync.Mutex
	bodies []string
	reply  func(*http.Request) (*http.Response, error)
}

func (r *mediaAppRecorder) RoundTrip(req *http.Request) (*http.Response, error) {
	raw, _ := io.ReadAll(req.Body)
	r.mu.Lock()
	r.bodies = append(r.bodies, string(raw))
	reply := r.reply
	r.mu.Unlock()
	if reply != nil {
		return reply(req)
	}
	return hotResponse(200, hotOK), nil
}

func (r *mediaAppRecorder) SetReply(reply func(*http.Request) (*http.Response, error)) {
	r.mu.Lock()
	r.reply = reply
	r.mu.Unlock()
}

func (r *mediaAppRecorder) Bodies() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.bodies...)
}

func mediaAppTransport() *mediaAppRecorder { return &mediaAppRecorder{} }

func TestMediaDispatchPolicy(t *testing.T) {
	t.Run("chat_image_rejects_nested_cache_control_when_allowed", func(t *testing.T) {
		rec := mediaAppTransport()
		d, _ := mediaAppDispatcher(t, 1, rec)
		mediaAppPrivacy(t, d, false, true, nil)
		const url = "https://example.invalid/image.png"
		image := mediaAppImagePart(url)
		source := image["image_url"].(map[string]any)
		source["synthetic_unknown"] = true
		source["cache_control"] = map[string]any{"type": "ephemeral"}
		w, err := mediaAppDispatch(t, d, mediaAppChatBody(t, []any{image}), false)
		if err == nil || w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), `"unsupported_content"`) {
			t.Fatalf("wrong-wire image field: status=%d err=%v body=%s", w.Code, err, w.Body.String())
		}
		if sent := rec.Bodies(); len(sent) != 0 {
			t.Fatalf("refused image dispatched %d sends", len(sent))
		}

		delete(source, "cache_control")
		w, err = mediaAppDispatch(t, d, mediaAppChatBody(t, []any{image}), false)
		if err != nil || w.Code != http.StatusOK {
			t.Fatalf("allowed image: status=%d err=%v body=%s", w.Code, err, w.Body.String())
		}
		if sent := rec.Bodies(); len(sent) != 1 || !strings.Contains(sent[0], url) || strings.Contains(sent[0], `"synthetic_unknown"`) {
			t.Fatalf("expected one image send with the unknown sibling stripped, got %v", sent)
		}
	})

	t.Run("default_deny_zero_send", func(t *testing.T) {
		rec := mediaAppTransport()
		d, _ := mediaAppDispatcher(t, 2, rec)
		mediaAppPrivacy(t, d, false, false, nil)
		data := mediaAppPNG("default-deny")
		w, err := mediaAppDispatch(t, d, mediaAppChatBody(t, []any{
			map[string]any{"type": "text", "text": "describe"},
			mediaAppImagePart("data:image/png;base64," + data),
		}), false)
		if err == nil || w.Code != http.StatusBadRequest {
			t.Fatalf("default media permission: status=%d err=%v", w.Code, err)
		}
		if sent := rec.Bodies(); len(sent) != 0 {
			t.Fatalf("denied media dispatched %d sends", len(sent))
		}
		if strings.Contains(w.Body.String(), data) || strings.Contains(w.Body.String(), mediaAppURLSentinel) {
			t.Fatalf("denial leaked media: %s", w.Body.String())
		}
	})

	t.Run("audio_default_deny_then_explicit_allow", func(t *testing.T) {
		rec := mediaAppTransport()
		d, _ := mediaAppDispatcher(t, 2, rec)
		s := mediaAppPrivacy(t, d, false, false, nil)
		data := mediaAppWAV("audio-default-deny")
		body := mediaAppChatBody(t, []any{
			map[string]any{"type": "text", "text": "ordinary " + mediaAppTextSentinel},
			mediaAppAudioPart(data, "wav"),
		})
		w, err := mediaAppDispatch(t, d, body, false)
		if err == nil || w.Code != http.StatusBadRequest {
			t.Fatalf("default audio permission: status=%d err=%v", w.Code, err)
		}
		if sent := rec.Bodies(); len(sent) != 0 {
			t.Fatalf("denied audio dispatched %d sends", len(sent))
		}
		if strings.Contains(w.Body.String(), data) {
			t.Fatalf("audio denial leaked bytes: %s", w.Body.String())
		}

		mediaAppUpdatePrivacy(t, s, func(settings *privacy.Settings) {
			settings.Enabled = true
			settings.AllowOpaqueMedia = true
			settings.Words = []string{mediaAppTextSentinel}
		})
		w, err = mediaAppDispatch(t, d, body, false)
		if err != nil || w.Code != http.StatusOK {
			t.Fatalf("allowed audio: status=%d err=%v body=%s", w.Code, err, w.Body.String())
		}
		sent := rec.Bodies()
		if len(sent) != 1 || !strings.Contains(sent[0], `"input_audio":{"data":"`+data+`","format":"wav"}`) {
			t.Fatalf("allowed audio bytes or format changed: %v", sent)
		}
		if strings.Contains(sent[0], mediaAppTextSentinel) {
			t.Fatalf("ordinary text was not masked beside audio: %s", sent[0])
		}
	})

	t.Run("overlay_audio_video_permission_follows_final_body", func(t *testing.T) {
		rec := mediaAppTransport()
		d, _ := mediaAppDispatcher(t, 1, rec, func(s *seams) {
			s.relay = func(context.Context, http.ResponseWriter, *http.Response, gateway.RelayOptions) (gateway.RelayResult, error) {
				return gateway.RelayResult{TerminalState: gateway.TerminalCompleted, CommitState: gateway.CommitYes, DownstreamStatus: 200, UpstreamStatus: 200}, nil
			}
		})
		protocolProvider(t, d, map[string]protocol.ID{"fake": protocol.Gemini})
		s := mediaAppPrivacy(t, d, true, true, nil)
		audioData := mediaAppWAV("overlay-audio-final")
		videoData := mediaAppMP4("overlay-video-final")
		audioPart := map[string]any{"inlineData": map[string]any{"mimeType": "audio/wav", "data": audioData}}
		videoPart := map[string]any{
			"inlineData":    map[string]any{"mimeType": "video/mp4", "data": videoData},
			"videoMetadata": map[string]any{"startOffset": "1.5s", "endOffset": "2s", "fps": 2.5},
		}
		overlayContents, err := json.Marshal([]any{map[string]any{"role": "user", "parts": []any{
			map[string]any{"text": "overlay audio and video"}, audioPart, videoPart,
		}}})
		if err != nil {
			t.Fatal(err)
		}
		mediaAppConfig(t, d, func(doc *credentials.RouterDocument) {
			doc.Links[0].Body = map[string]json.RawMessage{"contents": overlayContents}
		})
		w, err := mediaAppDispatchGemini(t, d, mediaAppGeminiPartsBody(t, "client text"))
		if err != nil || w.Code != http.StatusOK {
			t.Fatalf("overlay-introduced audio/video: status=%d err=%v", w.Code, err)
		}
		sent := rec.Bodies()
		if len(sent) != 1 || !strings.Contains(sent[0], `"mimeType":"audio/wav"`) ||
			!strings.Contains(sent[0], `"data":"`+audioData+`"`) ||
			!strings.Contains(sent[0], `"mimeType":"video/mp4"`) ||
			!strings.Contains(sent[0], `"data":"`+videoData+`"`) ||
			!strings.Contains(sent[0], `"startOffset":"1.5s"`) || !strings.Contains(sent[0], `"fps":2.5`) {
			t.Fatalf("overlay audio/video or metadata changed: %v", sent)
		}

		mediaAppUpdatePrivacy(t, s, func(settings *privacy.Settings) { settings.AllowOpaqueMedia = false })
		textContents, err := json.Marshal([]any{map[string]any{"role": "user", "parts": []any{
			map[string]any{"text": "final text only"},
		}}})
		if err != nil {
			t.Fatal(err)
		}
		mediaAppConfig(t, d, func(doc *credentials.RouterDocument) {
			doc.Links[0].Body = map[string]json.RawMessage{"contents": textContents}
		})
		w, err = mediaAppDispatchGemini(t, d, mediaAppGeminiPartsBody(t, "client text", audioPart, videoPart))
		if err != nil || w.Code != http.StatusOK {
			t.Fatalf("overlay-removed audio/video needed permission: status=%d err=%v", w.Code, err)
		}
		sent = rec.Bodies()
		if len(sent) != 2 || strings.Contains(sent[1], `"inlineData"`) || !strings.Contains(sent[1], "final text only") {
			t.Fatalf("overlay did not remove audio/video from the final body: %v", sent)
		}
	})

	t.Run("frozen_permission_and_next_request_revision", func(t *testing.T) {
		var mu sync.Mutex
		var bodies []string
		var s *privacy.Service
		rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
			raw, _ := io.ReadAll(r.Body)
			mu.Lock()
			bodies = append(bodies, string(raw))
			first := len(bodies) == 1
			mu.Unlock()
			if first {
				// A later publication must not rewrite the in-flight permit.
				mediaAppUpdatePrivacy(t, s, func(settings *privacy.Settings) { settings.AllowOpaqueMedia = false })
				return hotResponse(429, `{}`), nil
			}
			return hotResponse(200, hotOK), nil
		})
		d, _ := mediaAppDispatcher(t, 2, rt)
		s = mediaAppPrivacy(t, d, true, true, []string{mediaAppTextSentinel})
		data := mediaAppPNG("frozen-allow")
		imageURL := "https://images.example.test/a.png?signature=" + mediaAppURLSentinel
		body := mediaAppChatBody(t, []any{
			map[string]any{"type": "text", "text": "ordinary " + mediaAppTextSentinel},
			mediaAppImagePart("data:image/png;base64," + data),
			mediaAppImagePart(imageURL),
		})
		w, err := mediaAppDispatch(t, d, body, false)
		if err != nil || w.Code != http.StatusOK {
			t.Fatalf("frozen allow: status=%d err=%v body=%s", w.Code, err, w.Body.String())
		}
		mu.Lock()
		sent := append([]string(nil), bodies...)
		mu.Unlock()
		if len(sent) != 2 {
			t.Fatalf("attempts under one frozen permission=%d", len(sent))
		}
		waitCompletionIdle(t, d.queue)
		for i, body := range sent {
			if !strings.Contains(body, "data:image/png;base64,"+data) || !strings.Contains(body, imageURL) {
				t.Fatalf("send %d changed media bytes: %s", i, body)
			}
			if strings.Contains(body, mediaAppTextSentinel) {
				t.Fatalf("send %d did not mask ordinary text: %s", i, body)
			}
		}
		w, err = mediaAppDispatch(t, d, body, false)
		if err == nil || w.Code != http.StatusBadRequest {
			t.Fatalf("next request ignored revoked permission: status=%d err=%v", w.Code, err)
		}
		mu.Lock()
		defer mu.Unlock()
		if len(bodies) != 2 {
			t.Fatalf("revoked permission dispatched: %d", len(bodies))
		}
	})

	t.Run("overlay_adds_and_removes_media_by_final_body", func(t *testing.T) {
		rec := mediaAppTransport()
		d, _ := mediaAppDispatcher(t, 1, rec)
		s := mediaAppPrivacy(t, d, false, true, nil)
		data := mediaAppPNG("overlay-final")
		imageOverlay, err := json.Marshal([]any{map[string]any{"role": "user", "parts": []any{
			map[string]any{"text": "overlay text"},
			map[string]any{"inlineData": map[string]any{"mimeType": "image/png", "data": data}},
		}}})
		if err != nil {
			t.Fatal(err)
		}
		mediaAppConfig(t, d, func(doc *credentials.RouterDocument) {
			doc.Links[0].Body = map[string]json.RawMessage{"contents": imageOverlay}
		})
		w, err := mediaAppDispatchGemini(t, d, mediaAppGeminiBody(t, "client text", ""))
		if err != nil || w.Code != http.StatusOK {
			t.Fatalf("overlay-introduced media: status=%d err=%v", w.Code, err)
		}
		sent := rec.Bodies()
		if len(sent) != 1 || !strings.Contains(sent[0], `"url":"data:image/png;base64,`+data) {
			t.Fatalf("overlay media was not sent: %v", sent)
		}

		mediaAppUpdatePrivacy(t, s, func(settings *privacy.Settings) { settings.AllowOpaqueMedia = false })
		textOverlay, err := json.Marshal([]any{map[string]any{"role": "user", "parts": []any{
			map[string]any{"text": "final text only"},
		}}})
		if err != nil {
			t.Fatal(err)
		}
		mediaAppConfig(t, d, func(doc *credentials.RouterDocument) {
			doc.Links[0].Body = map[string]json.RawMessage{"contents": textOverlay}
		})
		w, err = mediaAppDispatchGemini(t, d, mediaAppGeminiBody(t, "client text", data))
		if err != nil || w.Code != http.StatusOK {
			t.Fatalf("overlay-removed media needed permission: status=%d err=%v", w.Code, err)
		}
		sent = rec.Bodies()
		if len(sent) != 2 || strings.Contains(sent[1], `"image_url"`) || !strings.Contains(sent[1], "final text only") {
			t.Fatalf("overlay did not remove media from the final body: %s", sent[1])
		}
	})

	t.Run("invalid_overlay_media_zero_send", func(t *testing.T) {
		rec := mediaAppTransport()
		d, _ := mediaAppDispatcher(t, 2, rec)
		mediaAppPrivacy(t, d, false, true, nil)
		badContents, err := json.Marshal([]any{map[string]any{"role": "user", "parts": []any{
			map[string]any{"text": "overlay text"},
			map[string]any{"inlineData": map[string]any{"mimeType": "image/png", "data": "not-base64", "unknown": true}},
		}}})
		if err != nil {
			t.Fatal(err)
		}
		mediaAppConfig(t, d, func(doc *credentials.RouterDocument) {
			doc.Links[0].Body = map[string]json.RawMessage{"contents": badContents}
		})
		w, err := mediaAppDispatchGemini(t, d, mediaAppGeminiBody(t, "client text", ""))
		if err == nil || w.Code >= http.StatusInternalServerError {
			t.Fatalf("invalid overlay media: status=%d err=%v", w.Code, err)
		}
		if sent := rec.Bodies(); len(sent) != 0 {
			t.Fatalf("invalid overlay media dispatched %d sends", len(sent))
		}
	})

	t.Run("local_conversion_failure_does_not_try_later_vision_candidate", func(t *testing.T) {
		rec := mediaAppTransport()
		rec.SetReply(func(*http.Request) (*http.Response, error) { return hotResponse(429, `{}`), nil })
		d, _ := attemptDispatcherWithProviders(t, 3, []string{"b", "c"}, rec)
		mediaAppConfig(t, d, func(doc *credentials.RouterDocument) {
			images := true
			for i := range doc.Models {
				doc.Models[i].Capabilities = &credentials.CapabilityValues{Images: &images}
			}
			for i := range doc.Providers {
				if doc.Providers[i].ID == "b" {
					doc.Providers[i].Protocol = protocol.Gemini
					doc.Providers[i].BaseURL = "https://b.invalid/v1beta"
				}
			}
		})
		mediaAppPrivacy(t, d, false, true, nil)
		body := mediaAppChatBody(t, []any{
			map[string]any{"type": "text", "text": "describe"},
			mediaAppImagePart("https://images.example.test/a.png?signature=" + mediaAppURLSentinel),
		})
		// The start point accepts the Chat image and rejects with a retryable
		// status. The second frozen target is Gemini and cannot represent a URL
		// image; the third Chat candidate must not be substituted.
		w, err := mediaAppDispatch(t, d, body, false)
		if err == nil || w.Code >= http.StatusInternalServerError {
			t.Fatalf("URL image conversion failure: status=%d err=%v", w.Code, err)
		}
		if sent := rec.Bodies(); len(sent) != 1 {
			t.Fatalf("local conversion failure caused %d sends, want the one admitted start send", len(sent))
		}
	})

	t.Run("content_rejection_advances", func(t *testing.T) {
		rec := mediaAppTransport()
		rec.SetReply(func(*http.Request) (*http.Response, error) {
			return hotResponse(http.StatusBadRequest, `{"error":{"code":"content_policy_violation","message":"`+mediaAppTextSentinel+`"}}`), nil
		})
		d, _ := mediaAppDispatcher(t, 2, rec)
		mediaAppPrivacy(t, d, false, true, nil)
		body := mediaAppChatBody(t, []any{
			map[string]any{"type": "text", "text": "describe"},
			mediaAppImagePart("data:image/png;base64," + mediaAppPNG("content-veto")),
		})
		w, err := mediaAppDispatch(t, d, body, false)
		if err == nil || w.Code != http.StatusBadRequest {
			t.Fatalf("content rejection: status=%d err=%v", w.Code, err)
		}
		if sent := rec.Bodies(); len(sent) != 2 {
			t.Fatalf("content rejection caused %d sends, want the whole attempt budget", len(sent))
		}
		if strings.Contains(w.Body.String(), mediaAppTextSentinel) {
			t.Fatalf("content rejection leaked upstream text: %s", w.Body.String())
		}
	})

	t.Run("ordinary_http_rejections_respect_attempts", func(t *testing.T) {
		rec := mediaAppTransport()
		rec.SetReply(func(*http.Request) (*http.Response, error) { return hotResponse(429, `{}`), nil })
		d, _ := mediaAppDispatcher(t, 2, rec)
		mediaAppPrivacy(t, d, false, true, nil)
		body := mediaAppChatBody(t, []any{
			map[string]any{"type": "text", "text": "describe"},
			mediaAppImagePart("data:image/png;base64," + mediaAppPNG("attempts")),
		})
		_, err := mediaAppDispatch(t, d, body, false)
		if err == nil {
			t.Fatal("two 429s unexpectedly succeeded")
		}
		if sent := rec.Bodies(); len(sent) != 2 {
			t.Fatalf("attempts limit sent %d media requests", len(sent))
		}
	})

	t.Run("tool_arguments_are_not_media", func(t *testing.T) {
		rec := mediaAppTransport()
		d, _ := mediaAppDispatcher(t, 1, rec)
		mediaAppPrivacy(t, d, false, false, nil)
		arguments := `{"type":"image","image_url":{"url":"data:image/png;base64,` + mediaAppPNG("tool-business") + `"}}`
		body := []byte(fmt.Sprintf(`{"model":"build","max_tokens":64,"tools":[{"type":"function","function":{"name":"lookup","parameters":{"type":"object"}}}],"messages":[
			{"role":"user","content":"use the tool"},
			{"role":"assistant","content":null,"tool_calls":[{"id":"call_media","type":"function","function":{"name":"lookup","arguments":%q}}]},
			{"role":"tool","tool_call_id":"call_media","content":"%s"},
			{"role":"user","content":"continue"}
		]}`, arguments, mediaAppToolSentinel))
		w, err := mediaAppDispatch(t, d, body, false)
		if err != nil || w.Code != http.StatusOK {
			t.Fatalf("tool business media-shaped value: status=%d err=%v", w.Code, err)
		}
		sent := rec.Bodies()
		if len(sent) != 1 || !strings.Contains(sent[0], `"arguments":`+fmt.Sprintf("%q", arguments)) ||
			!strings.Contains(sent[0], mediaAppToolSentinel) {
			t.Fatalf("raw tool arguments changed: %s", sent[0])
		}
	})

	t.Run("empty image detail rejects before send", func(t *testing.T) {
		rec := mediaAppTransport()
		d, _ := mediaAppDispatcher(t, 1, rec)
		mediaAppPrivacy(t, d, false, true, nil)
		body := mediaAppChatBody(t, []any{
			map[string]any{"type": "text", "text": "describe"},
			map[string]any{"type": "image_url", "image_url": map[string]any{
				"url": "https://images.example.test/a.png", "detail": "",
			}},
		})
		w, err := mediaAppDispatch(t, d, body, false)
		if err == nil || w.Code < http.StatusBadRequest || w.Code >= http.StatusInternalServerError {
			t.Fatalf("empty detail status=%d err=%v", w.Code, err)
		}
		if sent := rec.Bodies(); len(sent) != 0 {
			t.Fatalf("empty detail dispatched %d sends", len(sent))
		}
	})

	t.Run("privacy_unavailable_zero_send", func(t *testing.T) {
		rec := mediaAppTransport()
		d, _ := mediaAppDispatcher(t, 2, rec)
		s := mediaAppPrivacy(t, d, false, true, nil)
		if err := s.Close(context.Background()); err != nil {
			t.Fatal(err)
		}
		body := mediaAppChatBody(t, []any{
			map[string]any{"type": "text", "text": "describe"},
			mediaAppImagePart("data:image/png;base64," + mediaAppPNG("unavailable")),
		})
		w, err := mediaAppDispatch(t, d, body, false)
		if err == nil || w.Code != http.StatusServiceUnavailable {
			t.Fatalf("unavailable privacy: status=%d err=%v", w.Code, err)
		}
		if sent := rec.Bodies(); len(sent) != 0 {
			t.Fatalf("unavailable privacy dispatched %d sends", len(sent))
		}
	})
}

// TestMediaDispatchEncodedProviderResources proves encoded Files API paths are
// refused locally for all three known provider hosts before any send. The
// permission is enabled so the URL trust boundary, not privacy denial, is the
// reason for each failure.
func TestMediaDispatchEncodedProviderResources(t *testing.T) {
	refs := map[string]string{
		"openai":    "https://api.openai.com/v1/%66iles/file-abc/content",
		"anthropic": "https://api.anthropic.com/v1/%66iles/file-abc/content",
		"gemini":    "https://generativelanguage.googleapis.com/v1beta/%66iles/abc",
	}

	t.Run("images", func(t *testing.T) {
		rec := mediaAppTransport()
		d, _ := mediaAppDispatcher(t, 1, rec)
		mediaAppPrivacy(t, d, false, true, nil)
		for name, ref := range refs {
			body := mediaAppChatBody(t, []any{
				map[string]any{"type": "text", "text": "describe"},
				mediaAppImagePart(ref),
			})
			w, err := mediaAppDispatch(t, d, body, false)
			if err == nil || w.Code < http.StatusBadRequest || w.Code >= http.StatusInternalServerError {
				t.Fatalf("%s: encoded image resource status=%d err=%v", name, w.Code, err)
			}
			if strings.Contains(w.Body.String(), "%66iles") {
				t.Fatalf("%s: denial echoed the encoded URL", name)
			}
		}
		if sent := rec.Bodies(); len(sent) != 0 {
			t.Fatalf("encoded image resources dispatched %d sends", len(sent))
		}
	})

	t.Run("documents", func(t *testing.T) {
		rec := mediaAppTransport()
		d, _ := mediaAppDispatcher(t, 1, rec)
		protocolProvider(t, d, map[string]protocol.ID{"fake": protocol.OpenAIResponses})
		mediaAppPrivacy(t, d, false, true, nil)
		for name, ref := range refs {
			body := []byte(fmt.Sprintf(`{"model":"build","input":[{"type":"message","role":"user","content":[{"type":"input_file","file_url":%q}]}]}`, ref))
			w, err := mediaAppDispatchResponses(t, d, body)
			if err == nil || w.Code < http.StatusBadRequest || w.Code >= http.StatusInternalServerError {
				t.Fatalf("%s: encoded document resource status=%d err=%v", name, w.Code, err)
			}
			if strings.Contains(w.Body.String(), "%66iles") {
				t.Fatalf("%s: denial echoed the encoded URL", name)
			}
		}
		if sent := rec.Bodies(); len(sent) != 0 {
			t.Fatalf("encoded document resources dispatched %d sends", len(sent))
		}
	})
}

// TestMediaDispatchDetailProtocolMetadata proves the privacy walker keeps the
// Responses detail enumeration byte for byte on the actual sent body while the
// same value in ordinary text is still scanned.
func TestMediaDispatchDetailProtocolMetadata(t *testing.T) {
	relayCompletes := func(s *seams) {
		s.relay = func(context.Context, http.ResponseWriter, *http.Response, gateway.RelayOptions) (gateway.RelayResult, error) {
			return gateway.RelayResult{TerminalState: gateway.TerminalCompleted, CommitState: gateway.CommitYes, DownstreamStatus: 200, UpstreamStatus: 200}, nil
		}
	}

	t.Run("chat_to_responses_image", func(t *testing.T) {
		rec := mediaAppTransport()
		d, _ := mediaAppDispatcher(t, 1, rec, relayCompletes)
		protocolProvider(t, d, map[string]protocol.ID{"fake": protocol.OpenAIResponses})
		mediaAppPrivacy(t, d, true, true, []string{"high"})
		body := mediaAppChatBody(t, []any{
			map[string]any{"type": "text", "text": "high"},
			map[string]any{"type": "image_url", "image_url": map[string]any{
				"url": "https://images.example.test/a.png?signature=" + mediaAppURLSentinel, "detail": "high",
			}},
		})
		w, err := mediaAppDispatch(t, d, body, false)
		if err != nil || w.Code != http.StatusOK {
			t.Fatalf("dispatch failed: status=%d err=%v", w.Code, err)
		}
		sent := rec.Bodies()
		if len(sent) != 1 {
			t.Fatalf("sends=%d", len(sent))
		}
		if !strings.Contains(sent[0], `"detail":"high"`) || !strings.Contains(sent[0], mediaAppURLSentinel) {
			t.Fatalf("media metadata changed: %s", sent[0])
		}
		if strings.Count(sent[0], "high") != 1 {
			t.Fatalf("ordinary text was not masked beside the opaque detail: %s", sent[0])
		}
		if _, _, err := protocol.DecodeRequest(protocol.OpenAIResponses, []byte(sent[0]), protocol.RequestOptions{Strict: true}); err != nil {
			t.Fatalf("actual sent body is invalid to the strict target: %v", err)
		}
	})

	t.Run("responses_pdf_detail", func(t *testing.T) {
		rec := mediaAppTransport()
		d, _ := mediaAppDispatcher(t, 1, rec, relayCompletes)
		protocolProvider(t, d, map[string]protocol.ID{"fake": protocol.OpenAIResponses})
		mediaAppPrivacy(t, d, true, true, []string{"high"})
		pdf := base64.StdEncoding.EncodeToString([]byte("%PDF-1.7\nsynthetic-media-dispatch\n"))
		body := []byte(`{"model":"build","input":[{"type":"message","role":"user","content":[
			{"type":"input_text","text":"high"},
			{"type":"input_file","file_data":"data:application/pdf;base64,` + pdf + `","filename":"a.pdf","detail":"high"}
		]}]}`)
		w, err := mediaAppDispatchResponses(t, d, body)
		if err != nil || w.Code != http.StatusOK {
			t.Fatalf("dispatch failed: status=%d err=%v", w.Code, err)
		}
		sent := rec.Bodies()
		if len(sent) != 1 {
			t.Fatalf("sends=%d", len(sent))
		}
		if !strings.Contains(sent[0], `"detail":"high"`) || !strings.Contains(sent[0], pdf) {
			t.Fatalf("PDF media metadata changed: %s", sent[0])
		}
		if _, _, err := protocol.DecodeRequest(protocol.OpenAIResponses, []byte(sent[0]), protocol.RequestOptions{Strict: true}); err != nil {
			t.Fatalf("actual sent body is invalid to the strict target: %v", err)
		}
	})
}
