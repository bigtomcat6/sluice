package integration

// Real-Core media coverage for P1. Requests enter the production data listener
// with the real admission, privacy, conversion and relay path; the owned fake
// upstream records the exact wire bytes. Every assertion below parses the
// upstream body independently rather than calling the codec under test.
//
// The P1 closure is a trial: only self-contained JPEG/PNG/WebP images in a
// top-level user turn and ordinary HTTPS image URLs (Chat/Responses/Messages
// targets) are supported. Model vision, file IDs, provider file URIs and output
// media remain outside this release. P2 documents have their own positive/
// negative coverage in protocol_document_test.go; P3 audio/video is covered in
// protocol_audiovideo_test.go. Image-only rejection shapes stay here.

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"sluice/internal/credentials"
	"sluice/internal/privacy"
	"sluice/internal/privacy/journal"
	"sluice/internal/protocol"
)

const (
	mediaURLSentinel  = "MEDIA_CORE_URL_SENTINEL"
	mediaTextSentinel = "MEDIA_CORE_TEXT_SENTINEL"
)

type mediaPart struct {
	text      string
	mediaType string
	data      string
	url       string
	detail    string
}

func mediaText(text string) mediaPart { return mediaPart{text: text} }

func mediaInline(mediaType, data, detail string) mediaPart {
	return mediaPart{mediaType: mediaType, data: data, detail: detail}
}

func mediaURL(url, detail string) mediaPart { return mediaPart{url: url, detail: detail} }

// mediaImageBytes builds one valid header for the shared validator. Extra marker
// bytes let privacy tests use the same hit-able literal in text and media.
func mediaImageBytes(mediaType, marker string) []byte {
	switch mediaType {
	case "image/png":
		return append([]byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a}, []byte(marker)...)
	case "image/jpeg":
		return append([]byte{0xff, 0xd8, 0xff, 0xe0}, []byte(marker)...)
	case "image/gif":
		return append([]byte("GIF89a"), []byte(marker)...)
	case "image/webp":
		raw := append([]byte("RIFF\x00\x00\x00\x00WEBP"), []byte(marker)...)
		return raw
	}
	panic("unsupported test media type")
}

func mediaEncoded(mediaType, marker string) (data, encodedMarker string) {
	data = base64.StdEncoding.EncodeToString(mediaImageBytes(mediaType, marker))
	trimmed := strings.TrimRight(data, "=")
	encodedMarker = trimmed[len(trimmed)-18:]
	return data, encodedMarker
}

func mediaDataURL(mediaType, data string) string {
	return "data:" + mediaType + ";base64," + data
}

func mediaBody(t *testing.T, in protocol.ID, stream bool, parts ...mediaPart) []byte {
	t.Helper()
	switch in {
	case protocol.OpenAIChat:
		var content []any
		for _, p := range parts {
			if p.text != "" {
				content = append(content, map[string]any{"type": "text", "text": p.text})
				continue
			}
			source := map[string]any{}
			if p.url != "" {
				source["url"] = p.url
			} else {
				source["url"] = mediaDataURL(p.mediaType, p.data)
			}
			if p.detail != "" {
				source["detail"] = p.detail
			}
			content = append(content, map[string]any{"type": "image_url", "image_url": source})
		}
		return wireJSON(map[string]any{
			"model": protocolRouteID, "stream": stream, "max_tokens": 128,
			"messages": []any{
				map[string]any{"role": "system", "content": protocolTextSystem},
				map[string]any{"role": "user", "content": content},
			},
		})
	case protocol.OpenAIResponses:
		var content []any
		for _, p := range parts {
			if p.text != "" {
				content = append(content, map[string]any{"type": "input_text", "text": p.text})
				continue
			}
			source := map[string]any{"type": "input_image"}
			if p.url != "" {
				source["image_url"] = p.url
			} else {
				source["image_url"] = mediaDataURL(p.mediaType, p.data)
			}
			if p.detail != "" {
				source["detail"] = p.detail
			}
			content = append(content, source)
		}
		return wireJSON(map[string]any{
			"model": protocolRouteID, "stream": stream, "max_output_tokens": 128,
			"instructions": protocolTextSystem,
			"input":        []any{map[string]any{"type": "message", "role": "user", "content": content}},
		})
	case protocol.AnthropicMessages:
		var content []any
		for _, p := range parts {
			if p.text != "" {
				content = append(content, map[string]any{"type": "text", "text": p.text})
				continue
			}
			source := map[string]any{}
			if p.url != "" {
				source["type"], source["url"] = "url", p.url
			} else {
				source["type"], source["media_type"], source["data"] = "base64", p.mediaType, p.data
			}
			content = append(content, map[string]any{"type": "image", "source": source})
		}
		return wireJSON(map[string]any{
			"model": protocolRouteID, "stream": stream, "max_tokens": 128,
			"system":   protocolTextSystem,
			"messages": []any{map[string]any{"role": "user", "content": content}},
		})
	case protocol.Gemini:
		var geminiParts []any
		for _, p := range parts {
			if p.text != "" {
				geminiParts = append(geminiParts, map[string]any{"text": p.text})
				continue
			}
			geminiParts = append(geminiParts, map[string]any{"inlineData": map[string]any{"mimeType": p.mediaType, "data": p.data}})
		}
		return wireJSON(map[string]any{
			"systemInstruction": map[string]any{"parts": []any{map[string]any{"text": protocolTextSystem}}},
			"contents":          []any{map[string]any{"role": "user", "parts": geminiParts}},
			"generationConfig":  map[string]any{"maxOutputTokens": 128},
		})
	case protocol.Ollama:
		var images []any
		text := ""
		for _, p := range parts {
			if p.text != "" {
				text += p.text
			} else {
				images = append(images, p.data)
			}
		}
		message := map[string]any{"role": "user", "content": text}
		if len(images) > 0 {
			message["images"] = images
		}
		return wireJSON(map[string]any{
			"model": protocolRouteID, "stream": stream,
			"messages": []any{message},
			"options":  map[string]any{"num_predict": 128},
		})
	}
	t.Fatalf("unsupported media fixture protocol %s", in)
	return nil
}

type mediaWirePart struct {
	kind       string
	text       string
	url        string
	mediaType  string
	data       string
	detail     string
	hasDetail  bool
	sourceKeys []string
}

func mediaTargetParts(t *testing.T, out protocol.ID, body []byte) []mediaWirePart {
	t.Helper()
	var top map[string]json.RawMessage
	if err := json.Unmarshal(body, &top); err != nil {
		t.Fatalf("target body is not JSON: %v", err)
	}
	var parts []mediaWirePart
	switch out {
	case protocol.OpenAIChat:
		var messages []struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		}
		if err := json.Unmarshal(top["messages"], &messages); err != nil {
			t.Fatal(err)
		}
		for _, message := range messages {
			if message.Role != "user" || len(message.Content) == 0 || message.Content[0] != '[' {
				continue
			}
			var blocks []struct {
				Type     string `json:"type"`
				Text     string `json:"text"`
				ImageURL struct {
					URL    string `json:"url"`
					Detail string `json:"detail"`
				} `json:"image_url"`
			}
			if err := json.Unmarshal(message.Content, &blocks); err != nil {
				t.Fatal(err)
			}
			for _, block := range blocks {
				if block.Type == "text" {
					parts = append(parts, mediaWirePart{kind: "text", text: block.Text})
					continue
				}
				part := mediaWirePart{kind: "image", url: block.ImageURL.URL, detail: block.ImageURL.Detail, hasDetail: block.ImageURL.Detail != ""}
				if strings.HasPrefix(part.url, "data:") {
					meta, data, ok := strings.Cut(part.url, ",")
					if ok {
						part.mediaType = strings.TrimSuffix(strings.TrimPrefix(meta, "data:"), ";base64")
						part.data = data
					}
				}
				parts = append(parts, part)
			}
		}
	case protocol.OpenAIResponses:
		var input []struct {
			Type    string `json:"type"`
			Role    string `json:"role"`
			Content []struct {
				Type     string `json:"type"`
				Text     string `json:"text"`
				ImageURL string `json:"image_url"`
				Detail   string `json:"detail"`
			} `json:"content"`
		}
		if err := json.Unmarshal(top["input"], &input); err != nil {
			t.Fatal(err)
		}
		for _, item := range input {
			if item.Type != "message" || item.Role != "user" {
				continue
			}
			for _, block := range item.Content {
				if block.Type == "input_text" || block.Type == "text" {
					parts = append(parts, mediaWirePart{kind: "text", text: block.Text})
					continue
				}
				part := mediaWirePart{kind: "image", url: block.ImageURL, detail: block.Detail, hasDetail: block.Detail != ""}
				if strings.HasPrefix(part.url, "data:") {
					meta, data, ok := strings.Cut(part.url, ",")
					if ok {
						part.mediaType = strings.TrimSuffix(strings.TrimPrefix(meta, "data:"), ";base64")
						part.data = data
					}
				}
				parts = append(parts, part)
			}
		}
	case protocol.AnthropicMessages:
		var messages []struct {
			Role    string `json:"role"`
			Content []struct {
				Type   string `json:"type"`
				Text   string `json:"text"`
				Source struct {
					Type      string `json:"type"`
					URL       string `json:"url"`
					MediaType string `json:"media_type"`
					Data      string `json:"data"`
				} `json:"source"`
			} `json:"content"`
		}
		if err := json.Unmarshal(top["messages"], &messages); err != nil {
			t.Fatal(err)
		}
		for _, message := range messages {
			if message.Role != "user" {
				continue
			}
			for _, block := range message.Content {
				if block.Type == "text" {
					parts = append(parts, mediaWirePart{kind: "text", text: block.Text})
					continue
				}
				part := mediaWirePart{kind: "image", mediaType: block.Source.MediaType, data: block.Source.Data}
				if block.Source.Type == "url" {
					part.url = block.Source.URL
				}
				parts = append(parts, part)
			}
		}
	case protocol.Gemini:
		var contents []struct {
			Role  string `json:"role"`
			Parts []struct {
				Text       string `json:"text"`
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
			if content.Role != "user" {
				continue
			}
			for _, part := range content.Parts {
				if part.InlineData.Data == "" {
					parts = append(parts, mediaWirePart{kind: "text", text: part.Text})
					continue
				}
				parts = append(parts, mediaWirePart{kind: "image", mediaType: part.InlineData.MIMEType, data: part.InlineData.Data})
			}
		}
	}
	return parts
}

// mediaRequireParts asserts the exact ordered text/image sequence and the exact
// source representation the target protocol promises. The same bytes are never
// re-encoded, resized, replaced by a placeholder or given an unrequested field.
func mediaRequireParts(t *testing.T, out protocol.ID, body []byte, want []mediaPart) {
	t.Helper()
	got := mediaTargetParts(t, out, body)
	if len(got) != len(want) {
		t.Fatalf("target %s part count=%d want=%d: %+v", out, len(got), len(want), got)
	}
	for i, expected := range want {
		part := got[i]
		if expected.text != "" {
			if part.kind != "text" || part.text != expected.text {
				t.Fatalf("target %s part %d text=%+v want %q", out, i, part, expected.text)
			}
			continue
		}
		if part.kind != "image" {
			t.Fatalf("target %s part %d kind=%q want image", out, i, part.kind)
		}
		if expected.url != "" {
			if part.url != expected.url || part.data != "" {
				t.Fatalf("target %s image %d URL changed: %+v", out, i, part)
			}
		} else if out == protocol.OpenAIChat || out == protocol.OpenAIResponses {
			if part.url != mediaDataURL(expected.mediaType, expected.data) || part.data != expected.data {
				t.Fatalf("target %s image %d data URL changed: %+v", out, i, part)
			}
		} else {
			if part.mediaType != expected.mediaType || part.data != expected.data || part.url != "" {
				t.Fatalf("target %s image %d inline bytes changed: %+v", out, i, part)
			}
		}
		if part.detail != expected.detail || part.hasDetail != (expected.detail != "") {
			t.Fatalf("target %s image %d detail=%q present=%v want=%q", out, i, part.detail, part.hasDetail, expected.detail)
		}
	}
}

func protocolMediaPrivacy(t *testing.T, f *protocolCoreFixture, enabled, allow bool, mutate func(*privacy.Settings)) {
	t.Helper()
	status, raw := f.Control(t, "GET", "/api/v3/privacy", nil)
	if status != http.StatusOK {
		t.Fatalf("privacy GET status=%d body=%s", status, raw)
	}
	var doc privacy.PrivacyDocument
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	if !doc.Available {
		t.Fatalf("privacy unavailable: %s", raw)
	}
	settings := doc.Settings
	settings.Enabled = enabled
	settings.AllowOpaqueMedia = allow
	if mutate != nil {
		mutate(&settings)
	}
	update, err := json.Marshal(privacy.UpdateRequest{BaseRevision: doc.Revision, Settings: settings})
	if err != nil {
		t.Fatal(err)
	}
	status, raw = f.Control(t, "PUT", "/api/v3/privacy", update)
	if status != http.StatusOK {
		t.Fatalf("privacy PUT status=%d body=%s", status, raw)
	}
	var saved privacy.Snapshot
	if err := json.Unmarshal(raw, &saved); err != nil || saved.Revision == doc.Revision || saved.Settings.AllowOpaqueMedia != allow {
		t.Fatalf("privacy media revision not published: %v %s", err, raw)
	}
}

func mediaImageSet(t *testing.T) (png, jpeg, webp mediaPart) {
	t.Helper()
	pngData, _ := mediaEncoded("image/png", "inline-png")
	jpegData, _ := mediaEncoded("image/jpeg", "inline-jpeg")
	webpData, _ := mediaEncoded("image/webp", "inline-webp")
	return mediaInline("image/png", pngData, ""), mediaInline("image/jpeg", jpegData, ""), mediaInline("image/webp", webpData, "")
}

func TestMediaCoreImages(t *testing.T) {
	inputs := []protocol.ID{protocol.OpenAIChat, protocol.OpenAIResponses, protocol.AnthropicMessages, protocol.Gemini}
	outputs := []protocol.ID{protocol.OpenAIChat, protocol.OpenAIResponses, protocol.AnthropicMessages, protocol.Gemini}
	png, jpeg, webp := mediaImageSet(t)
	for _, in := range inputs {
		for _, out := range outputs {
			t.Run(string(in)+"/"+string(out), func(t *testing.T) {
				f := newProtocolCore(t, in, out)
				protocolMediaPrivacy(t, f, false, true, nil)
				parts := []mediaPart{mediaText("before"), png, mediaText("middle"), jpeg, mediaText("after"), webp}
				before := len(f.Upstream.Sends())
				setJSONReply(t, f, protocolUpstreamResponse(out, false, false))
				status, _, raw := f.SendClient(t, in, false, protocolSessionID, mediaBody(t, in, false, parts...))
				requireClientSuccess(t, status, raw)
				if got := protocolResponseView(t, in, raw); got.Text != protocolTextFinal {
					t.Fatalf("JSON response text=%q", got.Text)
				}
				sends := f.Upstream.Sends()
				if len(sends) != before+1 {
					t.Fatalf("JSON sends=%d", len(sends)-before)
				}
				mediaRequireParts(t, out, sends[before].Body, parts)

				setStreamReply(t, f, protocolUpstreamResponse(out, false, true), out)
				status, _, raw = f.SendClient(t, in, true, protocolSessionID, mediaBody(t, in, true, parts...))
				requireClientSuccess(t, status, raw)
				if got := protocolStreamView(t, in, raw); got.Text != protocolTextFinal || !got.Terminal {
					t.Fatalf("stream response text=%q terminal=%v", got.Text, got.Terminal)
				}
				sends = f.Upstream.Sends()
				if len(sends) != before+2 {
					t.Fatalf("stream sends=%d", len(sends)-before)
				}
				mediaRequireParts(t, out, sends[before+1].Body, parts)

				if in == protocol.OpenAIChat || in == protocol.OpenAIResponses {
					detailParts := []mediaPart{mediaText("detail"), mediaInline("image/png", png.data, "high")}
					if out == protocol.OpenAIChat || out == protocol.OpenAIResponses {
						setJSONReply(t, f, protocolUpstreamResponse(out, false, false))
						status, _, raw = f.SendClient(t, in, false, protocolSessionID, mediaBody(t, in, false, detailParts...))
						requireClientSuccess(t, status, raw)
						sends = f.Upstream.Sends()
						mediaRequireParts(t, out, sends[len(sends)-1].Body, detailParts)
					}
				}

				if in != protocol.Gemini && out != protocol.Gemini && !(in == protocol.OpenAIResponses && out == protocol.OpenAIResponses) {
					gifData := base64.StdEncoding.EncodeToString([]byte("GIF89a" + strings.Repeat("g", 16)))
					gifParts := []mediaPart{mediaText("gif"), mediaInline("image/gif", gifData, "")}
					setJSONReply(t, f, protocolUpstreamResponse(out, false, false))
					status, _, raw = f.SendClient(t, in, false, protocolSessionID, mediaBody(t, in, false, gifParts...))
					requireClientSuccess(t, status, raw)
					sends = f.Upstream.Sends()
					mediaRequireParts(t, out, sends[len(sends)-1].Body, gifParts)
				}

				if out == protocol.OpenAIChat || out == protocol.OpenAIResponses || out == protocol.AnthropicMessages {
					if in == protocol.OpenAIChat || in == protocol.OpenAIResponses || in == protocol.AnthropicMessages {
						urlParts := []mediaPart{
							mediaText("urls"),
							mediaURL("https://images.example.test/a.png?signature="+mediaURLSentinel+"&x=%2F", ""),
							mediaText("between"),
							mediaURL("https://cdn.example.test/b.webp?expires=1", ""),
						}
						setJSONReply(t, f, protocolUpstreamResponse(out, false, false))
						status, _, raw = f.SendClient(t, in, false, protocolSessionID, mediaBody(t, in, false, urlParts...))
						requireClientSuccess(t, status, raw)
						sends = f.Upstream.Sends()
						mediaRequireParts(t, out, sends[len(sends)-1].Body, urlParts)
					}
				}
			})
		}
	}
}

func mediaRejectionCases(t *testing.T, in protocol.ID) map[string][]byte {
	t.Helper()
	png, _, _ := mediaImageSet(t)
	invalid := "REJECTPRIVATEIMAGE"
	gif := "R0lGODlhAQABAIAAAAAAAP///ywAAAAAAQABAAACAUwAOw=="
	text := map[string]any{"type": "text", "text": mediaTextSentinel}
	cases := map[string][]byte{}
	switch in {
	case protocol.OpenAIChat:
		cases["assistant_image"] = wireJSON(map[string]any{"model": protocolRouteID, "max_tokens": 64, "messages": []any{
			map[string]any{"role": "user", "content": mediaTextSentinel},
			map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "image_url", "image_url": map[string]any{"url": mediaDataURL("image/png", png.data)}}}},
		}})
		cases["system_image"] = wireJSON(map[string]any{"model": protocolRouteID, "max_tokens": 64, "messages": []any{
			map[string]any{"role": "system", "content": []any{map[string]any{"type": "image_url", "image_url": map[string]any{"url": mediaDataURL("image/png", png.data)}}}},
			map[string]any{"role": "user", "content": mediaTextSentinel},
		}})
		cases["tool_image"] = wireJSON(map[string]any{"model": protocolRouteID, "max_tokens": 64, "messages": []any{
			map[string]any{"role": "user", "content": mediaTextSentinel},
			map[string]any{"role": "tool", "tool_call_id": "call_x", "content": []any{map[string]any{"type": "image_url", "image_url": map[string]any{"url": mediaDataURL("image/png", png.data)}}}},
		}})
		cases["file_part"] = wireJSON(map[string]any{"model": protocolRouteID, "max_tokens": 64, "messages": []any{
			map[string]any{"role": "user", "content": []any{text, map[string]any{"type": "file", "file": map[string]any{"file_id": mediaURLSentinel}}}},
		}})
		cases["invalid_base64"] = wireJSON(map[string]any{"model": protocolRouteID, "max_tokens": 64, "messages": []any{
			map[string]any{"role": "user", "content": []any{text, map[string]any{"type": "image_url", "image_url": map[string]any{"url": "data:image/png;base64," + invalid}}}},
		}})
		cases["avif"] = wireJSON(map[string]any{"model": protocolRouteID, "max_tokens": 64, "messages": []any{
			map[string]any{"role": "user", "content": []any{text, map[string]any{"type": "image_url", "image_url": map[string]any{"url": mediaDataURL("image/avif", "AAAA")}}}},
		}})
		cases["unknown_header"] = wireJSON(map[string]any{"model": protocolRouteID, "max_tokens": 64, "messages": []any{
			map[string]any{"role": "user", "content": []any{text, map[string]any{"type": "image_url", "image_url": map[string]any{"url": mediaDataURL("image/png", invalid)}}}},
		}})
		cases["unknown_field"] = wireJSON(map[string]any{"model": protocolRouteID, "max_tokens": 64, "messages": []any{
			map[string]any{"role": "user", "content": []any{text, map[string]any{"type": "image_url", "image_url": map[string]any{"url": mediaDataURL("image/png", png.data), "cache_control": mediaURLSentinel}}}},
		}})
		cases["file_id_url"] = wireJSON(map[string]any{"model": protocolRouteID, "max_tokens": 64, "messages": []any{
			map[string]any{"role": "user", "content": []any{text, map[string]any{"type": "image_url", "image_url": map[string]any{"url": "file_" + mediaURLSentinel}}}},
		}})
	case protocol.OpenAIResponses:
		cases["nested_object"] = wireJSON(map[string]any{"model": protocolRouteID, "max_output_tokens": 64, "input": []any{
			map[string]any{"type": "message", "role": "user", "content": []any{
				map[string]any{"type": "input_text", "text": mediaTextSentinel},
				map[string]any{"type": "input_image", "image_url": map[string]any{"url": mediaURLSentinel}},
			}},
		}})
		cases["input_file"] = wireJSON(map[string]any{"model": protocolRouteID, "max_output_tokens": 64, "input": []any{
			map[string]any{"type": "message", "role": "user", "content": []any{
				map[string]any{"type": "input_text", "text": mediaTextSentinel},
				map[string]any{"type": "input_file", "file_id": mediaURLSentinel},
			}},
		}})
		cases["assistant_image"] = wireJSON(map[string]any{"model": protocolRouteID, "max_output_tokens": 64, "input": []any{
			map[string]any{"type": "message", "role": "user", "content": []any{map[string]any{"type": "input_text", "text": mediaTextSentinel}}},
			map[string]any{"type": "message", "role": "assistant", "content": []any{map[string]any{"type": "input_image", "image_url": mediaDataURL("image/png", png.data)}}},
		}})
		cases["file_id_only"] = wireJSON(map[string]any{"model": protocolRouteID, "max_output_tokens": 64, "input": []any{
			map[string]any{"type": "message", "role": "user", "content": []any{
				map[string]any{"type": "input_text", "text": mediaTextSentinel},
				map[string]any{"type": "input_image", "file_id": "file_" + mediaURLSentinel},
			}},
		}})
		cases["invalid_base64"] = wireJSON(map[string]any{"model": protocolRouteID, "max_output_tokens": 64, "input": []any{
			map[string]any{"type": "message", "role": "user", "content": []any{
				map[string]any{"type": "input_text", "text": mediaTextSentinel},
				map[string]any{"type": "input_image", "image_url": "data:image/png;base64," + invalid},
			}},
		}})
		cases["avif"] = wireJSON(map[string]any{"model": protocolRouteID, "max_output_tokens": 64, "input": []any{
			map[string]any{"type": "message", "role": "user", "content": []any{
				map[string]any{"type": "input_text", "text": mediaTextSentinel},
				map[string]any{"type": "input_image", "image_url": mediaDataURL("image/avif", "AAAA")},
			}},
		}})
		cases["unknown_field"] = wireJSON(map[string]any{"model": protocolRouteID, "max_output_tokens": 64, "input": []any{
			map[string]any{"type": "message", "role": "user", "content": []any{
				map[string]any{"type": "input_text", "text": mediaTextSentinel},
				map[string]any{"type": "input_image", "image_url": mediaDataURL("image/png", png.data), "detail": mediaURLSentinel},
			}},
		}})
	case protocol.AnthropicMessages:
		cases["file_source"] = wireJSON(map[string]any{"model": protocolRouteID, "max_tokens": 64, "messages": []any{
			map[string]any{"role": "user", "content": []any{text, map[string]any{"type": "image", "source": map[string]any{"type": "file", "file_id": mediaURLSentinel}}}},
		}})
		cases["assistant_image"] = wireJSON(map[string]any{"model": protocolRouteID, "max_tokens": 64, "messages": []any{
			map[string]any{"role": "user", "content": mediaTextSentinel},
			map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "image", "source": map[string]any{"type": "base64", "media_type": "image/png", "data": png.data}}}},
		}})
		cases["tool_result_image"] = wireJSON(map[string]any{"model": protocolRouteID, "max_tokens": 64, "messages": []any{
			map[string]any{"role": "user", "content": []any{text, map[string]any{"type": "tool_result", "tool_use_id": "call_x", "content": []any{map[string]any{"type": "image", "source": map[string]any{"type": "base64", "media_type": "image/png", "data": png.data}}}}}},
		}})
		cases["data_url"] = wireJSON(map[string]any{"model": protocolRouteID, "max_tokens": 64, "messages": []any{
			map[string]any{"role": "user", "content": []any{text, map[string]any{"type": "image", "source": map[string]any{"type": "base64", "media_type": "image/png", "data": mediaDataURL("image/png", png.data)}}}},
		}})
		cases["avif"] = wireJSON(map[string]any{"model": protocolRouteID, "max_tokens": 64, "messages": []any{
			map[string]any{"role": "user", "content": []any{text, map[string]any{"type": "image", "source": map[string]any{"type": "base64", "media_type": "image/avif", "data": "AAAA"}}}},
		}})
		cases["invalid_base64"] = wireJSON(map[string]any{"model": protocolRouteID, "max_tokens": 64, "messages": []any{
			map[string]any{"role": "user", "content": []any{text, map[string]any{"type": "image", "source": map[string]any{"type": "base64", "media_type": "image/png", "data": invalid}}}},
		}})
		cases["unknown_field"] = wireJSON(map[string]any{"model": protocolRouteID, "max_tokens": 64, "messages": []any{
			map[string]any{"role": "user", "content": []any{text, map[string]any{"type": "image", "source": map[string]any{"type": "base64", "media_type": "image/png", "data": png.data}, "cache_control": mediaURLSentinel}}},
		}})
	case protocol.Gemini:
		cases["file_data"] = wireJSON(map[string]any{"contents": []any{map[string]any{"role": "user", "parts": []any{
			map[string]any{"text": mediaTextSentinel},
			map[string]any{"fileData": map[string]any{"mimeType": "image/png", "fileUri": "gs://bucket/" + mediaURLSentinel}},
		}}}, "generationConfig": map[string]any{"maxOutputTokens": 64}})
		cases["function_response_image"] = wireJSON(map[string]any{"contents": []any{
			map[string]any{"role": "user", "parts": []any{map[string]any{"text": mediaTextSentinel}}},
			map[string]any{"role": "model", "parts": []any{map[string]any{"functionCall": map[string]any{"name": "read", "args": map[string]any{}}}}},
			map[string]any{"role": "user", "parts": []any{map[string]any{
				"functionResponse": map[string]any{"name": "read", "response": map[string]any{"output": "x"}},
				"inlineData":       map[string]any{"mimeType": "image/png", "data": png.data},
			}}},
		}, "generationConfig": map[string]any{"maxOutputTokens": 64}})
		cases["model_image"] = wireJSON(map[string]any{"contents": []any{
			map[string]any{"role": "user", "parts": []any{map[string]any{"text": mediaTextSentinel}}},
			map[string]any{"role": "model", "parts": []any{map[string]any{"inlineData": map[string]any{"mimeType": "image/png", "data": png.data}}}},
		}, "generationConfig": map[string]any{"maxOutputTokens": 64}})
		cases["data_url"] = wireJSON(map[string]any{"contents": []any{map[string]any{"role": "user", "parts": []any{
			map[string]any{"text": mediaTextSentinel},
			map[string]any{"inlineData": map[string]any{"mimeType": "image/png", "data": mediaDataURL("image/png", png.data)}},
		}}}, "generationConfig": map[string]any{"maxOutputTokens": 64}})
		cases["gif"] = wireJSON(map[string]any{"contents": []any{map[string]any{"role": "user", "parts": []any{
			map[string]any{"text": mediaTextSentinel},
			map[string]any{"inlineData": map[string]any{"mimeType": "image/gif", "data": gif}},
		}}}, "generationConfig": map[string]any{"maxOutputTokens": 64}})
		cases["invalid_base64"] = wireJSON(map[string]any{"contents": []any{map[string]any{"role": "user", "parts": []any{
			map[string]any{"text": mediaTextSentinel},
			map[string]any{"inlineData": map[string]any{"mimeType": "image/png", "data": invalid}},
		}}}, "generationConfig": map[string]any{"maxOutputTokens": 64}})
		cases["unknown_field"] = wireJSON(map[string]any{"contents": []any{map[string]any{"role": "user", "parts": []any{
			map[string]any{"text": mediaTextSentinel},
			map[string]any{"inlineData": map[string]any{"mimeType": "image/png", "data": png.data}, "thoughtSignature": mediaURLSentinel},
		}}}, "generationConfig": map[string]any{"maxOutputTokens": 64}})
	case protocol.Ollama:
		cases["images"] = wireJSON(map[string]any{"model": protocolRouteID,
			"messages": []any{map[string]any{"role": "user", "content": mediaTextSentinel, "images": []any{png.data}}},
			"options":  map[string]any{"num_predict": 64}})
	}
	return cases
}

func mediaRequireRejected(t *testing.T, f *protocolCoreFixture, in protocol.ID, body []byte, sentinel string) {
	t.Helper()
	before := len(f.Upstream.Sends())
	status, _, raw := f.SendClient(t, in, false, protocolSessionID, body)
	requireRejectedBeforeSend(t, status, raw, before, len(f.Upstream.Sends()), sentinel)
}

func TestMediaCoreRejections(t *testing.T) {
	png, _, _ := mediaImageSet(t)

	t.Run("unsupported_inbound_shapes", func(t *testing.T) {
		for _, inDesc := range protocol.All() {
			in := inDesc.ID
			if inDesc.Family != protocol.FamilyConversation {
				continue
			}
			t.Run(string(in), func(t *testing.T) {
				f := newProtocolCore(t, in, protocol.OpenAIChat)
				for name, body := range mediaRejectionCases(t, in) {
					t.Run(name, func(t *testing.T) {
						mediaRequireRejected(t, f, in, body, mediaTextSentinel)
					})
				}
				requireNoHistoryRows(t, f)
			})
		}
	})

	t.Run("unsupported_target_forms", func(t *testing.T) {
		cases := []struct {
			name string
			in   protocol.ID
			out  protocol.ID
			body []byte
		}{
			{"chat_url_to_gemini", protocol.OpenAIChat, protocol.Gemini, mediaBody(t, protocol.OpenAIChat, false,
				mediaText(mediaTextSentinel), mediaURL("https://images.example.test/a.png?signature="+mediaURLSentinel, ""))},
			{"responses_url_to_gemini", protocol.OpenAIResponses, protocol.Gemini, mediaBody(t, protocol.OpenAIResponses, false,
				mediaText(mediaTextSentinel), mediaURL("https://images.example.test/a.png?signature="+mediaURLSentinel, ""))},
			{"messages_url_to_gemini", protocol.AnthropicMessages, protocol.Gemini, mediaBody(t, protocol.AnthropicMessages, false,
				mediaText(mediaTextSentinel), mediaURL("https://images.example.test/a.png?signature="+mediaURLSentinel, ""))},
			{"chat_inline_to_ollama", protocol.OpenAIChat, protocol.Ollama, mediaBody(t, protocol.OpenAIChat, false,
				mediaText(mediaTextSentinel), png)},
			{"responses_inline_to_ollama", protocol.OpenAIResponses, protocol.Ollama, mediaBody(t, protocol.OpenAIResponses, false,
				mediaText(mediaTextSentinel), png)},
			{"messages_inline_to_ollama", protocol.AnthropicMessages, protocol.Ollama, mediaBody(t, protocol.AnthropicMessages, false,
				mediaText(mediaTextSentinel), png)},
			{"chat_detail_to_messages", protocol.OpenAIChat, protocol.AnthropicMessages, mediaBody(t, protocol.OpenAIChat, false,
				mediaText(mediaTextSentinel), mediaInline("image/png", png.data, "high"))},
			{"responses_detail_to_gemini", protocol.OpenAIResponses, protocol.Gemini, mediaBody(t, protocol.OpenAIResponses, false,
				mediaText(mediaTextSentinel), mediaInline("image/png", png.data, "high"))},
			{"chat_detail_to_ollama", protocol.OpenAIChat, protocol.Ollama, mediaBody(t, protocol.OpenAIChat, false,
				mediaText(mediaTextSentinel), mediaInline("image/png", png.data, "high"))},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				f := newProtocolCore(t, tc.in, tc.out)
				mediaRequireRejected(t, f, tc.in, tc.body, mediaURLSentinel)
				requireNoHistoryRows(t, f)
			})
		}
	})

	t.Run("default_permission_denies_media_zero_send", func(t *testing.T) {
		for _, inDesc := range protocol.All() {
			in := inDesc.ID
			if inDesc.Family != protocol.FamilyConversation || in == protocol.Ollama {
				continue
			}
			t.Run(string(in), func(t *testing.T) {
				f := newProtocolCore(t, in, protocol.OpenAIChat)
				protocolMediaPrivacy(t, f, false, false, nil)
				body := mediaBody(t, in, false, mediaText(mediaTextSentinel), mediaInline("image/png", png.data, ""))
				before := len(f.Upstream.Sends())
				status, _, raw := f.SendClient(t, in, false, protocolSessionID, body)
				if status != http.StatusBadRequest {
					t.Fatalf("default media permission status=%d body=%s", status, raw)
				}
				if len(f.Upstream.Sends()) != before {
					t.Fatal("default media permission dispatched")
				}
				if bytes.Contains(raw, []byte(mediaTextSentinel)) || bytes.Contains(raw, []byte(png.data)) {
					t.Fatalf("denial leaked media: %s", raw)
				}
			})
		}
	})
}

func mediaWaitJournalRecord(t *testing.T, f *protocolCoreFixture) journal.Record {
	t.Helper()
	deadline := time.Now().Add(waitBudget(5 * time.Second))
	var record journal.Record
	for time.Now().Before(deadline) {
		status, raw := f.Control(t, "GET", "/api/v3/privacy/masking/records?limit=50", nil)
		if status != http.StatusOK {
			t.Fatalf("masking records status=%d body=%s", status, raw)
		}
		var page journal.Page
		if err := json.Unmarshal(raw, &page); err != nil {
			t.Fatalf("masking records: %v %s", err, raw)
		}
		for _, candidate := range page.Records {
			if candidate.Link == protocolRouteID && candidate.Provider == "target" && candidate.DispatchAttempted {
				record = candidate
				return record
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("media request produced no privacy journal record")
	return record
}

func mediaRequireJournalTextOnly(t *testing.T, f *protocolCoreFixture, marker string) {
	t.Helper()
	record := mediaWaitJournalRecord(t, f)
	if record.Counts.Masked != 1 || record.Counts.Restored != 0 {
		t.Fatalf("journal counts=%+v want exactly one text hit", record.Counts)
	}
	if len(record.Values) != 1 || record.Values[0].Count != 1 {
		t.Fatalf("journal hits=%+v want one text-only hit", record.Values)
	}
	if record.PayloadAvailable {
		t.Fatal("media request kept a reviewable payload")
	}
	status, raw := f.Control(t, "GET", "/api/v3/privacy/masking/records/"+record.ID, nil)
	if status != http.StatusOK || bytes.Contains(raw, []byte(marker)) {
		t.Fatalf("journal record detail status=%d leaked media: %s", status, raw)
	}
	// Media requests keep only the bounded text summary. The T12 contract
	// intentionally withholds capture/reveal for the whole request, so neither
	// the media value nor an original text value can be recovered here.
	status, raw = f.Control(t, "POST", "/api/v3/privacy/masking/records/"+record.ID+"/reveal",
		[]byte(`{"hit_id":"`+record.Values[0].ID+`"}`))
	if status == http.StatusOK {
		t.Fatalf("media request exposed a reveal value: %s", raw)
	}
	if bytes.Contains(raw, []byte(marker)) {
		t.Fatalf("reveal error leaked media: %s", raw)
	}
	status, raw = f.Control(t, "GET", "/api/v3/privacy/masking/records/"+record.ID+"/payload", nil)
	if status == http.StatusOK {
		t.Fatalf("media request payload was available: %s", raw)
	}
	if bytes.Contains(raw, []byte(marker)) {
		t.Fatalf("payload error leaked media: %s", raw)
	}
}

func TestMediaCorePrivacy(t *testing.T) {
	cases := []struct {
		name string
		in   protocol.ID
		url  bool
	}{
		{"chat_inline", protocol.OpenAIChat, false},
		{"responses_url", protocol.OpenAIResponses, true},
		{"messages_inline", protocol.AnthropicMessages, false},
		{"gemini_inline", protocol.Gemini, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newProtocolCore(t, tc.in, tc.in)
			data, marker := mediaEncoded("image/png", "privacy-"+tc.name)
			var image mediaPart
			var wire string
			if tc.url {
				wire = "https://images.example.test/a.png?signature=" + marker + "&keep=%2F"
				image = mediaURL(wire, "")
			} else {
				image = mediaInline("image/png", data, "")
				wire = data
				if tc.in == protocol.OpenAIChat || tc.in == protocol.OpenAIResponses {
					wire = mediaDataURL("image/png", data)
				}
			}
			protocolMediaPrivacy(t, f, true, true, func(settings *privacy.Settings) {
				settings.Words = []string{marker}
			})
			setJSONReply(t, f, protocolUpstreamResponse(tc.in, false, false))
			parts := []mediaPart{mediaText("ordinary " + marker), image}
			body := mediaBody(t, tc.in, false, parts...)
			if strings.Count(string(body), marker) < 2 {
				t.Fatalf("fixture does not carry the same marker in text and media")
			}
			status, _, raw := f.SendClient(t, tc.in, false, protocolSessionID, body)
			requireClientSuccess(t, status, raw)
			sends := f.Upstream.Sends()
			upstream := sends[len(sends)-1].Body
			targetParts := mediaTargetParts(t, tc.in, upstream)
			if len(targetParts) != 2 || targetParts[0].kind != "text" || targetParts[0].text == marker || !strings.Contains(targetParts[0].text, "{{") {
				t.Fatalf("ordinary text was not masked: %+v", targetParts)
			}
			if targetParts[1].kind != "image" {
				t.Fatalf("image part missing: %+v", targetParts)
			}
			if tc.url {
				if targetParts[1].url != wire {
					t.Fatalf("signed image URL changed: %q", targetParts[1].url)
				}
			} else if tc.in == protocol.OpenAIChat || tc.in == protocol.OpenAIResponses {
				if targetParts[1].url != mediaDataURL("image/png", data) {
					t.Fatalf("data URL changed: %q", targetParts[1].url)
				}
			} else if targetParts[1].data != data || targetParts[1].mediaType != "image/png" {
				t.Fatalf("inline image changed: %+v", targetParts[1])
			}
			mediaRequireJournalTextOnly(t, f, marker)
		})
	}
}

// mediaScreenshotBytes builds one deterministic PNG-shaped screenshot payload.
// The marker is embedded after the signature so a text scanner cannot claim the
// media was scanned: the opaque bytes must survive byte for byte.
func mediaScreenshotBytes(index, size int, marker string) []byte {
	raw := make([]byte, size)
	copy(raw, []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a})
	copy(raw[8:], marker)
	for i := 8 + len(marker); i < len(raw); i++ {
		raw[i] = byte((i*31 + index*17) % 251)
	}
	return raw
}

// mediaScreenshotBatchBody is the offline batch fixture: 28 inline PNGs whose
// encoded payloads total about 6.46 MiB, ordinary text with one maskable
// sentinel, and a tool definition. The complete request is deliberately larger
// than the old fixed 8 MiB request bound.
func mediaScreenshotBatchBody(t *testing.T) ([]byte, []string) {
	t.Helper()
	const (
		imageCount = 28
		// 181440 raw bytes encode to exactly 241920 base64 characters, so 28
		// images carry 6,773,760 encoded bytes (about 6.46 MiB).
		imageRawBytes = 181_440
	)
	encoded := make([]string, 0, imageCount)
	parts := []mediaPart{mediaText("ordinary " + mediaTextSentinel + " screen context " + strings.Repeat("capture ", 250_000))}
	for i := 0; i < imageCount; i++ {
		data := base64.StdEncoding.EncodeToString(mediaScreenshotBytes(i, imageRawBytes, mediaTextSentinel))
		if len(data) != 241_920 {
			t.Fatalf("screenshot %d encoded size=%d", i, len(data))
		}
		encoded = append(encoded, data)
		parts = append(parts, mediaInline("image/png", data, ""))
	}
	body := mediaBody(t, protocol.OpenAIChat, false, parts...)
	var document map[string]any
	if err := json.Unmarshal(body, &document); err != nil {
		t.Fatal(err)
	}
	document["tools"] = []any{map[string]any{
		"type": "function",
		"function": map[string]any{
			"name":        "screen_capture",
			"description": "inspect the captured screen",
			"parameters": map[string]any{
				"type":       "object",
				"properties": map[string]any{"query": map[string]any{"type": "string"}},
			},
		},
	}}
	body = wireJSON(document)
	if len(body) <= 8<<20 {
		t.Fatalf("offline screenshot batch is only %d bytes; the fixture must pass the old 8 MiB bound", len(body))
	}
	return body, encoded
}

// TestMediaCoreOfflineScreenshotBatch proves the removed 8 MiB request bound
// end to end with the real privacy chain: 28 screenshots plus text and a tool
// definition exceed 8 MiB, the text is masked, the tool definition survives,
// and every image payload reaches the upstream byte for byte. The same batch
// without the media permission is refused before any send.
func TestMediaCoreOfflineScreenshotBatch(t *testing.T) {
	t.Run("permitted_batch_is_masked_and_byte_identical", func(t *testing.T) {
		body, encoded := mediaScreenshotBatchBody(t)
		f := newProtocolCore(t, protocol.OpenAIChat, protocol.OpenAIChat)
		f.Client.Timeout = waitBudget(120 * time.Second)
		protocolMediaPrivacy(t, f, true, true, func(settings *privacy.Settings) {
			settings.Words = []string{mediaTextSentinel}
		})
		setJSONReply(t, f, protocolUpstreamResponse(protocol.OpenAIChat, false, false))
		status, _, raw := f.SendClient(t, protocol.OpenAIChat, false, protocolSessionID, body)
		requireClientSuccess(t, status, raw)

		sends := f.Upstream.Sends()
		if len(sends) != 1 {
			t.Fatalf("sends=%d", len(sends))
		}
		parts := mediaTargetParts(t, protocol.OpenAIChat, sends[0].Body)
		if len(parts) != len(encoded)+1 {
			t.Fatalf("upstream parts=%d want=%d", len(parts), len(encoded)+1)
		}
		if parts[0].kind != "text" || strings.Contains(parts[0].text, mediaTextSentinel) || !strings.Contains(parts[0].text, "{{") {
			t.Fatalf("ordinary text was not masked: %+v", parts[0])
		}
		for i, want := range encoded {
			if parts[i+1].kind != "image" || parts[i+1].data != want || parts[i+1].mediaType != "image/png" {
				t.Fatalf("screenshot %d changed on the wire", i)
			}
		}
		var sent map[string]json.RawMessage
		if err := json.Unmarshal(sends[0].Body, &sent); err != nil {
			t.Fatal(err)
		}
		if !bytes.Contains(sent["tools"], []byte(`"screen_capture"`)) {
			t.Fatalf("tool definition missing: %s", sent["tools"])
		}
		mediaRequireJournalTextOnly(t, f, mediaTextSentinel)
	})

	t.Run("permission_denied_batch_is_refused", func(t *testing.T) {
		body, _ := mediaScreenshotBatchBody(t)
		f := newProtocolCore(t, protocol.OpenAIChat, protocol.OpenAIChat)
		f.Client.Timeout = waitBudget(120 * time.Second)
		protocolMediaPrivacy(t, f, true, false, nil)
		mediaRequireRejected(t, f, protocol.OpenAIChat, body, mediaTextSentinel)
	})
}

func mediaSizedChatBody(t *testing.T, target int, image string) []byte {
	t.Helper()
	filler := ""
	for attempts := 0; attempts < 4; attempts++ {
		parts := []mediaPart{mediaText(filler)}
		if image != "" {
			parts = append(parts, mediaInline("image/png", image, ""))
		}
		body := mediaBody(t, protocol.OpenAIChat, false, parts...)
		diff := target - len(body)
		if diff == 0 {
			return body
		}
		if diff > 0 {
			filler += strings.Repeat("a", diff)
		} else {
			if len(filler)+diff < 0 {
				t.Fatalf("media budget fixture cannot reach %d bytes", target)
			}
			filler = filler[:len(filler)+diff]
		}
	}
	t.Fatalf("media budget fixture did not converge")
	return nil
}

func mediaSizedGeminiBody(t *testing.T, target int, data string) []byte {
	t.Helper()
	filler := ""
	for attempts := 0; attempts < 4; attempts++ {
		parts := []mediaPart{mediaText(filler), mediaInline("image/png", data, "")}
		body := mediaBody(t, protocol.Gemini, false, parts...)
		diff := target - len(body)
		if diff == 0 {
			return body
		}
		if diff > 0 {
			filler += strings.Repeat("b", diff)
		} else {
			if len(filler)+diff < 0 {
				t.Fatalf("Gemini budget fixture cannot reach %d bytes", target)
			}
			filler = filler[:len(filler)+diff]
		}
	}
	t.Fatalf("Gemini budget fixture did not converge")
	return nil
}

func TestMediaCoreBudget(t *testing.T) {
	const maxWire = 8 << 20
	image, _ := mediaEncoded("image/png", "budget-image")

	t.Run("four_mib_media_payload_stays_unavailable", func(t *testing.T) {
		f := newProtocolCore(t, protocol.OpenAIChat, protocol.OpenAIChat)
		data, marker := mediaEncoded("image/png", "payload-marker")
		protocolMediaPrivacy(t, f, true, true, func(settings *privacy.Settings) {
			settings.Words = []string{marker}
		})
		setJSONReply(t, f, protocolUpstreamResponse(protocol.OpenAIChat, false, false))
		filler := "ordinary " + marker + strings.Repeat("a", 0)
		body := mediaSizedChatBody(t, (4<<20)+1, data)
		// Rebuild with the hit-able marker in the leading text while keeping the
		// exact encoded size.
		var sized map[string]any
		if err := json.Unmarshal(body, &sized); err != nil {
			t.Fatal(err)
		}
		text := ""
		for _, message := range sized["messages"].([]any) {
			m := message.(map[string]any)
			if m["role"] == "user" {
				content := m["content"].([]any)
				text = content[0].(map[string]any)["text"].(string)
				content[0].(map[string]any)["text"] = "ordinary " + marker + text[len(filler):]
			}
		}
		body = wireJSON(sized)
		if len(body) != (4<<20)+1 {
			t.Fatalf("4 MiB fixture size=%d", len(body))
		}
		// This checks media masking and payload unavailability, not request
		// latency. Race instrumentation can exceed the fixture's usual 10s
		// client budget while processing the legal 4 MiB body; keep this wait
		// bounded.
		f.Client.Timeout = waitBudget(30 * time.Second)
		status, _, raw := f.SendClient(t, protocol.OpenAIChat, false, protocolSessionID, body)
		requireClientSuccess(t, status, raw)
		mediaRequireJournalTextOnly(t, f, marker)
	})

	t.Run("eight_mib_wire_boundary", func(t *testing.T) {
		// The fixture route rewrites the model and overlays, so measure the
		// actual admission-to-wire delta with a small request instead of
		// duplicating the assembler in the test.
		modelDelta := func(t *testing.T, f *protocolCoreFixture) int {
			t.Helper()
			small := mediaSizedChatBody(t, 4096, image)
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
		t.Run("final_exact_8_mib_sends", func(t *testing.T) {
			f := newProtocolCore(t, protocol.OpenAIChat, protocol.OpenAIChat)
			protocolMediaPrivacy(t, f, false, true, nil)
			delta := modelDelta(t, f)
			body := mediaSizedChatBody(t, maxWire-delta, image)
			before := len(f.Upstream.Sends())
			// This checks the encoded byte boundary, not request latency. Race
			// instrumentation can exceed the fixture's usual 10s client budget
			// while processing the legal 8 MiB body; keep this wait bounded.
			f.Client.Timeout = waitBudget(30 * time.Second)
			status, _, raw := f.SendClient(t, protocol.OpenAIChat, false, protocolSessionID, body)
			requireClientSuccess(t, status, raw)
			sends := f.Upstream.Sends()
			if len(sends) != before+1 {
				t.Fatal("8 MiB final media request was not sent")
			}
			if len(sends[before].Body) != maxWire {
				t.Fatalf("final wire body size=%d want=%d", len(sends[before].Body), maxWire)
			}
		})
		t.Run("final_8_mib_plus_one_sends", func(t *testing.T) {
			// The fixed 8 MiB request bound is gone: a final media request one
			// byte past the old wire boundary is admitted, fully masked and sent.
			f := newProtocolCore(t, protocol.OpenAIChat, protocol.OpenAIChat)
			protocolMediaPrivacy(t, f, false, true, nil)
			setJSONReply(t, f, protocolUpstreamResponse(protocol.OpenAIChat, false, false))
			delta := modelDelta(t, f)
			body := mediaSizedChatBody(t, maxWire-delta+1, image)
			before := len(f.Upstream.Sends())
			f.Client.Timeout = waitBudget(30 * time.Second)
			status, _, raw := f.SendClient(t, protocol.OpenAIChat, false, protocolSessionID, body)
			requireClientSuccess(t, status, raw)
			sends := f.Upstream.Sends()
			if len(sends) != before+1 {
				t.Fatal("8 MiB + 1 final media request was not sent")
			}
			if len(sends[before].Body) != maxWire+1 {
				t.Fatalf("final wire body size=%d want=%d", len(sends[before].Body), maxWire+1)
			}
		})
	})

	t.Run("admission_beyond_injected_hard_cap_rejected_zero_send", func(t *testing.T) {
		// A small injected hard cap exercises the admission boundary without
		// allocating a production-sized body.
		t.Setenv("ROUTER_TEST_REQUEST_HARD_CAP", "65536")
		f := newProtocolCore(t, protocol.OpenAIChat, protocol.OpenAIChat)
		protocolMediaPrivacy(t, f, false, true, nil)
		body := mediaSizedChatBody(t, 65537, image)
		before := len(f.Upstream.Sends())
		status, _, raw := f.SendClient(t, protocol.OpenAIChat, false, protocolSessionID, body)
		if status != http.StatusRequestEntityTooLarge {
			t.Fatalf("over-cap admission status=%d body=%s", status, raw)
		}
		if len(f.Upstream.Sends()) != before {
			t.Fatal("over-cap admission dispatched upstream")
		}
		requireNoHistoryRows(t, f)
	})

	t.Run("overlay_inflation_rejected_zero_send", func(t *testing.T) {
		// A small injected hard cap makes the covering assembly envelope the
		// refusal reason: the body itself fits, but body + overlay + one MiB
		// of assembly slack cannot.
		t.Setenv("ROUTER_TEST_REQUEST_HARD_CAP", "2097152")
		f := newProtocolCore(t, protocol.OpenAIChat, protocol.OpenAIChat)
		protocolMediaPrivacy(t, f, false, true, nil)
		padding, err := json.Marshal(strings.Repeat("p", 600<<10))
		if err != nil {
			t.Fatal(err)
		}
		// The control PUT body is deliberately smaller than the final request
		// limit, so install the overlay through the same router.json the Core
		// loads instead of bypassing its control budget.
		f.Stop()
		doc := f.doc
		doc.Links[0].Body = map[string]json.RawMessage{"padding": padding}
		if _, err := credentials.WriteRouter(filepath.Join(f.StateDir, "router.json"), doc); err != nil {
			t.Fatal(err)
		}
		f.Restart(t)
		body := mediaSizedChatBody(t, 1<<20, image)
		before := len(f.Upstream.Sends())
		status, _, raw := f.SendClient(t, protocol.OpenAIChat, false, protocolSessionID, body)
		if status != http.StatusServiceUnavailable || !strings.Contains(string(raw), `"request_budget_unavailable"`) {
			t.Fatalf("overlay inflation status=%d body=%s", status, raw)
		}
		if len(f.Upstream.Sends()) != before {
			t.Fatal("overlay inflation dispatched upstream")
		}
	})

	t.Run("conversion_inflation_rejected_zero_send", func(t *testing.T) {
		// A cross-protocol conversion reserves four body copies plus one MiB.
		// A 512 KiB Gemini body fits the injected 2 MiB cap, but its covering
		// conversion envelope does not.
		t.Setenv("ROUTER_TEST_REQUEST_HARD_CAP", "2097152")
		f := newProtocolCore(t, protocol.Gemini, protocol.OpenAIChat)
		protocolMediaPrivacy(t, f, false, true, nil)
		body := mediaSizedGeminiBody(t, 512<<10, image)
		if len(body) != 512<<10 {
			t.Fatalf("Gemini wire fixture size=%d", len(body))
		}
		before := len(f.Upstream.Sends())
		status, _, raw := f.SendClient(t, protocol.Gemini, false, protocolSessionID, body)
		// The Gemini error envelope renders the fixed status, not the Router code
		// string; the refusal category is still the shared-budget 503.
		if status != http.StatusServiceUnavailable {
			t.Fatalf("conversion inflation status=%d body=%s", status, raw)
		}
		if len(f.Upstream.Sends()) != before {
			t.Fatal("conversion inflation dispatched upstream")
		}
	})
}
