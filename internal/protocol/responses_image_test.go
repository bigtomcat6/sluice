package protocol

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

func TestSameResponsesConversionKeepsStrictImageAdmission(t *testing.T) {
	for _, tc := range []struct {
		url  string
		code string
	}{
		{"data:image/gif;base64,R0lGODlhAQABAAAAACw=", CodeUnsupported},
		{"data:image/jpg;base64,/9j/", CodeUnsupported},
		{"data:image/jpeg;base64,iVBORw0KGgo=", CodeInvalidBody},
	} {
		body := []byte(`{"model":"m","input":[{"role":"user","content":[{"type":"input_image","image_url":"` + tc.url + `"}]}]}`)
		_, err := ConvertRequest(OpenAIResponses, OpenAIResponses, body, RequestOptions{Strict: true})
		if typed, ok := err.(*Error); !ok || typed.Code != tc.code {
			t.Fatalf("same Responses %q: got %v, want %v", tc.url, err, tc.code)
		}
	}
}

// Real one-pixel images, so the shared validator can check signature bytes.
const (
	responsesImagePNG64  = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNkYAAAAAYAAjCB0C8AAAAASUVORK5CYII="
	responsesImageJPEG64 = "/9j/4AAQSkZJRgABAQEAYABgAAD/2wBDAAgGBgcGBQgHBwcJCQgKDBQNDAsLDBkSEw8UHRofHh0aHBwgJC4nICIsIxwcKDcpLDAxNDQ0Hyc5PTgyPC4zNDL/wAALCAABAAEBAREA/8QAFAABAAAAAAAAAAAAAAAAAAAACf/EABQQAQAAAAAAAAAAAAAAAAAAAAD/2gAIAQEAAD8AVN//2Q=="
	responsesImageWebP64 = "UklGRiIAAABXRUJQVlA4IBYAAAAwAQCdASoBAAEADsD+JaQAA3AAAAAA"
	responsesImageGIF64  = "R0lGODlhAQABAIAAAAAAAP///ywAAAAAAQABAAACAUwAOw=="
)

type responsesImageWirePart struct {
	Type     string  `json:"type"`
	Text     string  `json:"text"`
	ImageURL string  `json:"image_url"`
	Detail   *string `json:"detail"`
}

type responsesImageWireMessage struct {
	Type    string                   `json:"type"`
	Role    string                   `json:"role"`
	Content []responsesImageWirePart `json:"content"`
}

type responsesImageWire struct {
	Model string                      `json:"model"`
	Input []responsesImageWireMessage `json:"input"`
	Store *bool                       `json:"store"`
}

func responsesImageRequest(t *testing.T, content string) *Request {
	t.Helper()
	body := `{"model":"m1","input":[{"type":"message","role":"user","content":` + content + `}]}`
	req, lossy, err := DecodeRequest(OpenAIResponses, []byte(body), RequestOptions{Strict: true})
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(lossy) != 0 {
		t.Fatalf("unexpected losses: %v", lossy)
	}
	return req
}

func responsesImageEncode(t *testing.T, req *Request) (responsesImageWire, []byte) {
	t.Helper()
	out, lossy, err := EncodeRequest(OpenAIResponses, req, RequestOptions{Strict: true})
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	if len(lossy) != 0 {
		t.Fatalf("unexpected losses: %v", lossy)
	}
	var wire responsesImageWire
	if err := json.Unmarshal(out, &wire); err != nil {
		t.Fatalf("encoded wire is not a Responses body: %v\n%s", err, out)
	}
	if wire.Store == nil || *wire.Store {
		t.Fatalf("converted request is not explicitly stateless: %s", out)
	}
	return wire, out
}

func TestResponsesSameProtocolStrictImages(t *testing.T) {
	const gif = "R0lGODlhAQABAIAAAAAAAP///ywAAAAAAQABAAACAUwAOw=="
	body := func(content string) []byte {
		return []byte(`{"model":"m1","input":[{"type":"message","role":"user","content":[` + content + `]}]}`)
	}
	for name, raw := range map[string][]byte{
		"gif":          body(`{"type":"input_image","image_url":"data:image/gif;base64,` + gif + `"}`),
		"jpg_alias":    body(`{"type":"input_image","image_url":"data:image/jpg;base64,` + responsesImageJPEG64 + `"}`),
		"png_ad_jpeg":  body(`{"type":"input_image","image_url":"data:image/png;base64,` + responsesImageJPEG64 + `"}`),
		"unknown":      body(`{"type":"input_image","image_url":"data:image/png;base64,AAAA"}`),
		"escaped_type": body(`{"type":"input\u005fimage","image_url":"data:image/gif;base64,` + gif + `"}`),
	} {
		t.Run(name, func(t *testing.T) {
			top, err := decodeObject(raw, "request")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := InspectStrictResponsesMediaTop(top); err == nil {
				t.Fatal("same-protocol Responses image grammar was loosened")
			}
		})
	}
	valid := body(`{"type":"input_image","image_url":"data:image/png;base64,` + responsesImagePNG64 + `"}`)
	if top, err := decodeObject(valid, "request"); err != nil {
		t.Fatal(err)
	} else if _, err := InspectStrictResponsesMediaTop(top); err != nil {
		t.Fatalf("matching PNG rejected: %v", err)
	}
	textOnly := body(`{"type":"input_text","text":"mentions \"input_image\" but is not one"}`)
	if top, err := decodeObject(textOnly, "request"); err != nil {
		t.Fatal(err)
	} else if _, err := InspectStrictResponsesMediaTop(top); err != nil {
		t.Fatalf("text-only body rejected: %v", err)
	}
}

func TestMediaResponsesImage(t *testing.T) {
	t.Run("gif_and_jpg_alias", func(t *testing.T) {
		for _, media := range []struct{ declared, want, data string }{
			{"image/gif", "image/gif", responsesImageGIF64},
			{"image/jpg", "image/jpeg", responsesImageJPEG64},
			{"image/png", "image/jpeg", responsesImageJPEG64},
		} {
			req := responsesImageRequest(t, `[{"type":"input_image","image_url":"data:`+media.declared+`;base64,`+media.data+`"}]`)
			img := req.Messages[0].Parts[0]
			if img.Kind != PartImage || img.MediaType != media.want || img.Data != media.data {
				t.Fatalf("%s source: %+v", media.declared, img)
			}
			wire, _ := responsesImageEncode(t, req)
			if got := wire.Input[0].Content[0].ImageURL; got != "data:"+media.want+";base64,"+media.data {
				t.Fatalf("%s canonical URL: %q", media.declared, got)
			}
		}
	})

	t.Run("string_url_and_order", func(t *testing.T) {
		const url = "https://cdn.example.com/a.png?token=synthetic-image-token"
		req := responsesImageRequest(t, `[
			{"type":"input_text","text":"before"},
			{"type":"input_image","image_url":"`+url+`"},
			{"type":"input_text","text":"after"}]`)
		parts := req.Messages[0].Parts
		if len(parts) != 3 {
			t.Fatalf("parts = %+v", parts)
		}
		if parts[0].Kind != PartText || parts[0].Text != "before" || parts[2].Kind != PartText || parts[2].Text != "after" {
			t.Fatalf("text order lost: %+v", parts)
		}
		img := parts[1]
		if img.Kind != PartImage || img.URL != url || img.Data != "" || img.MediaType != "" || img.Detail != "" {
			t.Fatalf("image source changed: %+v", img)
		}

		wire, raw := responsesImageEncode(t, req)
		if len(wire.Input) != 1 || len(wire.Input[0].Content) != 3 {
			t.Fatalf("encoded order lost: %+v", wire.Input)
		}
		content := wire.Input[0].Content
		if content[0].Type != "input_text" || content[0].Text != "before" ||
			content[1].Type != "input_image" || content[1].ImageURL != url || content[1].Detail != nil ||
			content[2].Type != "input_text" || content[2].Text != "after" {
			t.Fatalf("encoded content = %+v", content)
		}
		if bytes.Contains(raw, []byte("previous_response_id")) || bytes.Contains(raw, []byte("conversation")) {
			t.Fatalf("converted request carries server state: %s", raw)
		}

		round, _, err := DecodeRequest(OpenAIResponses, raw, RequestOptions{Strict: true})
		if err != nil {
			t.Fatalf("round-trip decode: %v", err)
		}
		if got := round.Messages[0].Parts[1]; got.Kind != PartImage || got.URL != url {
			t.Fatalf("round-trip image = %+v", got)
		}
	})

	t.Run("data_url_media_types", func(t *testing.T) {
		for _, tc := range []struct {
			name, mediaType, payload string
		}{
			{"png", "image/png", responsesImagePNG64},
			{"jpeg", "image/jpeg", responsesImageJPEG64},
			{"webp", "image/webp", responsesImageWebP64},
		} {
			t.Run(tc.name, func(t *testing.T) {
				dataURL := "data:" + tc.mediaType + ";base64," + tc.payload
				req := responsesImageRequest(t, `[{"type":"input_image","image_url":"`+dataURL+`"}]`)
				img := req.Messages[0].Parts[0]
				if img.Kind != PartImage || img.MediaType != tc.mediaType || img.Data != tc.payload || img.URL != "" || img.Detail != "" {
					t.Fatalf("data URL was not split into inline bytes: %+v", img)
				}
				wire, raw := responsesImageEncode(t, req)
				if got := wire.Input[0].Content[0].ImageURL; got != dataURL {
					t.Fatalf("data URL changed: got %q want %q", got, dataURL)
				}
				round, _, err := DecodeRequest(OpenAIResponses, raw, RequestOptions{Strict: true})
				if err != nil {
					t.Fatalf("round-trip decode: %v", err)
				}
				if got := round.Messages[0].Parts[0]; got.MediaType != tc.mediaType || got.Data != tc.payload {
					t.Fatalf("round-trip image = %+v", got)
				}
			})
		}
	})

	t.Run("multi_image_order_and_detail", func(t *testing.T) {
		pngURL := "data:image/png;base64," + responsesImagePNG64
		jpegURL := "data:image/jpeg;base64," + responsesImageJPEG64
		req := responsesImageRequest(t, `[
			{"type":"input_text","text":"one"},
			{"type":"input_image","image_url":"https://example.com/a.webp","detail":"high"},
			{"type":"input_image","image_url":"`+pngURL+`","detail":"low"},
			{"type":"input_text","text":"two"},
			{"type":"input_image","image_url":"https://example.com/b.jpg"},
			{"type":"input_image","image_url":"`+jpegURL+`","detail":"auto"}]`)
		parts := req.Messages[0].Parts
		wantKinds := []PartKind{PartText, PartImage, PartImage, PartText, PartImage, PartImage}
		wantDetail := []string{"", "high", "low", "", "", "auto"}
		if len(parts) != len(wantKinds) {
			t.Fatalf("parts = %+v", parts)
		}
		for i, p := range parts {
			if p.Kind != wantKinds[i] || p.Detail != wantDetail[i] {
				t.Fatalf("part %d = %+v, want kind %s detail %q", i, p, wantKinds[i], wantDetail[i])
			}
		}
		if parts[1].URL != "https://example.com/a.webp" || parts[4].URL != "https://example.com/b.jpg" {
			t.Fatalf("URLs changed: %+v", parts)
		}
		if parts[2].MediaType != "image/png" || parts[5].MediaType != "image/jpeg" {
			t.Fatalf("inline media types changed: %+v", parts)
		}

		wire, _ := responsesImageEncode(t, req)
		content := wire.Input[0].Content
		if len(content) != len(parts) {
			t.Fatalf("encoded content count %d, want %d: %+v", len(content), len(parts), content)
		}
		wantTypes := []string{"input_text", "input_image", "input_image", "input_text", "input_image", "input_image"}
		for i, c := range content {
			if c.Type != wantTypes[i] {
				t.Fatalf("content %d type = %q, want %q", i, c.Type, wantTypes[i])
			}
			if wantDetail[i] == "" {
				if c.Detail != nil {
					t.Fatalf("content %d invented detail %q", i, *c.Detail)
				}
			} else if c.Detail == nil || *c.Detail != wantDetail[i] {
				t.Fatalf("content %d detail lost: %+v", i, c.Detail)
			}
		}
		if content[1].ImageURL != "https://example.com/a.webp" || content[4].ImageURL != "https://example.com/b.jpg" {
			t.Fatalf("encoded URLs changed: %+v", content)
		}
		if content[2].ImageURL != pngURL || content[5].ImageURL != jpegURL {
			t.Fatalf("encoded inline images changed: %+v", content)
		}
	})

	t.Run("tool_business_image_fields_stay_text", func(t *testing.T) {
		body := `{"model":"m1","input":[
			{"type":"message","role":"user","content":[{"type":"input_text","text":"go"}]},
			{"type":"function_call","call_id":"call_1","name":"render","arguments":"{\"type\":\"image\",\"image_url\":\"https://example.com/not-media.png\"}"},
			{"type":"function_call_output","call_id":"call_1","output":"ok"}],
			"tools":[{"type":"function","name":"render","parameters":{"type":"object","properties":{"image":{"type":"image","image_url":{"type":"string"}}}}}]}`
		req, lossy, err := DecodeRequest(OpenAIResponses, []byte(body), RequestOptions{Strict: true})
		if err != nil || len(lossy) != 0 {
			t.Fatalf("decode: %v %v", err, lossy)
		}
		for _, m := range req.Messages {
			for _, p := range m.Parts {
				if p.Kind == PartImage {
					t.Fatalf("tool business field was read as media: %+v", p)
				}
			}
		}
		const args = `{"type":"image","image_url":"https://example.com/not-media.png"}`
		if got := req.Messages[1].Parts[0]; got.Kind != PartToolCall || got.ArgsText != args {
			t.Fatalf("tool call arguments changed: %+v", got)
		}

		out, _, err := EncodeRequest(OpenAIResponses, req, RequestOptions{Strict: true})
		if err != nil {
			t.Fatalf("encode: %v", err)
		}
		var wire struct {
			Input []struct {
				Type      string `json:"type"`
				Arguments string `json:"arguments"`
			} `json:"input"`
			Tools []struct {
				Parameters json.RawMessage `json:"parameters"`
			} `json:"tools"`
		}
		if err := json.Unmarshal(out, &wire); err != nil {
			t.Fatalf("encoded wire: %v\n%s", err, out)
		}
		if len(wire.Tools) != 1 {
			t.Fatalf("tools lost: %s", out)
		}
		var schema map[string]any
		if err := json.Unmarshal(wire.Tools[0].Parameters, &schema); err != nil {
			t.Fatalf("tool parameters: %v", err)
		}
		properties, _ := schema["properties"].(map[string]any)
		image, _ := properties["image"].(map[string]any)
		if image["type"] != "image" {
			t.Fatalf("tool schema changed: %v", schema)
		}
		for _, item := range wire.Input {
			if item.Type == "function_call" && item.Arguments != args {
				t.Fatalf("encoded tool arguments changed: %q", item.Arguments)
			}
		}
	})

	t.Run("rejects_unsupported_shapes", func(t *testing.T) {
		userBody := func(part string) string {
			return `{"model":"m1","input":[{"type":"message","role":"user","content":[` + part + `]}]}`
		}
		cases := map[string]string{
			"nested_chat_object":     `{"type":"input_image","image_url":{"url":"https://example.com/a.png"}}`,
			"file_id_only":           `{"type":"input_image","file_id":"file_123"}`,
			"url_and_file_id":        `{"type":"input_image","image_url":"https://example.com/a.png","file_id":"file_123"}`,
			"missing_url":            `{"type":"input_image"}`,
			"null_url":               `{"type":"input_image","image_url":null}`,
			"empty_url":              `{"type":"input_image","image_url":""}`,
			"detail_null":            `{"type":"input_image","image_url":"https://example.com/a.png","detail":null}`,
			"detail_original":        `{"type":"input_image","image_url":"https://example.com/a.png","detail":"original"}`,
			"detail_unknown":         `{"type":"input_image","image_url":"https://example.com/a.png","detail":"medium"}`,
			"detail_number":          `{"type":"input_image","image_url":"https://example.com/a.png","detail":1}`,
			"avif_data_url":          `{"type":"input_image","image_url":"data:image/avif;base64,AAAA"}`,
			"plain_data_url":         `{"type":"input_image","image_url":"data:text/plain;base64,aGVsbG8="}`,
			"data_url_no_base64":     `{"type":"input_image","image_url":"data:image/png,aGVsbG8="}`,
			"data_url_empty_payload": `{"type":"input_image","image_url":"data:image/png;base64,"}`,
			"data_url_bad_base64":    `{"type":"input_image","image_url":"data:image/png;base64,!!!!"}`,
			"data_url_bad_signature": `{"type":"input_image","image_url":"data:image/png;base64,aGVsbG8="}`,
			"http_url":               `{"type":"input_image","image_url":"http://example.com/a.png"}`,
			"url_fragment":           `{"type":"input_image","image_url":"https://example.com/a.png#frag"}`,
			"url_userinfo":           `{"type":"input_image","image_url":"https://user@example.com/a.png"}`,
			"file_scheme":            `{"type":"input_image","image_url":"file:///etc/passwd"}`,
			"gs_scheme":              `{"type":"input_image","image_url":"gs://bucket/a.png"}`,
			"input_file":             `{"type":"input_file","file_data":"JVBERi0="}`,
			"input_audio":            `{"type":"input_audio","input_audio":{"data":"AAAA","format":"wav"}}`,
		}
		for name, part := range cases {
			t.Run(name, func(t *testing.T) {
				if _, _, err := DecodeRequest(OpenAIResponses, []byte(userBody(part)), RequestOptions{Strict: true}); err == nil {
					t.Fatalf("unsupported image shape accepted: %s", part)
				}
			})
		}

		// An extra sibling of the known input_image is stripped and reported;
		// the known URL source still decodes.
		requireUnknownStripped(t, OpenAIResponses,
			[]byte(userBody(`{"type":"input_image","image_url":"https://example.com/a.png","private":true}`)),
			"/input/0/content/0/private")
	})

	t.Run("error_does_not_echo_media", func(t *testing.T) {
		const secret = "synthetic-media-value"
		body := `{"model":"m1","input":[{"type":"message","role":"user","content":[
			{"type":"input_image","image_url":"http://example.com/a.png?token=` + secret + `"}]}]}`
		_, _, err := DecodeRequest(OpenAIResponses, []byte(body), RequestOptions{Strict: true})
		if err == nil {
			t.Fatal("invalid URL accepted")
		}
		if strings.Contains(err.Error(), secret) {
			t.Fatalf("error leaked the media value: %v", err)
		}
	})

	t.Run("rejects_media_outside_user_message", func(t *testing.T) {
		const image = `{"type":"input_image","image_url":"https://example.com/a.png"}`
		cases := map[string]string{
			"system":      `{"model":"m1","input":[{"type":"message","role":"system","content":[` + image + `]}]}`,
			"developer":   `{"model":"m1","input":[{"type":"message","role":"developer","content":[` + image + `]}]}`,
			"assistant":   `{"model":"m1","input":[{"type":"message","role":"assistant","content":[` + image + `]}]}`,
			"tool_result": `{"model":"m1","input":[{"type":"function_call_output","call_id":"call_1","output":[` + image + `]}]}`,
		}
		for name, body := range cases {
			t.Run(name, func(t *testing.T) {
				if _, _, err := DecodeRequest(OpenAIResponses, []byte(body), RequestOptions{Strict: true}); err == nil {
					t.Fatalf("%s media accepted", name)
				}
			})
		}
	})

	t.Run("rejects_output_media", func(t *testing.T) {
		const output = `{"id":"resp_1","object":"response","status":"completed","model":"m1","output":[
			{"type":"message","id":"msg_1","status":"completed","role":"assistant","content":[
				{"type":"input_image","image_url":"https://example.com/a.png"}]}]}`
		if _, _, err := DecodeResponse(OpenAIResponses, []byte(output), ResponseOptions{Strict: true}); err == nil {
			t.Fatal("output image accepted")
		}

		resp := &Response{Model: "m1", Finish: FinishStop, Parts: []Part{{Kind: PartImage, URL: "https://example.com/a.png"}}}
		if _, _, err := EncodeResponse(OpenAIResponses, resp, ResponseOptions{Strict: true}); err == nil {
			t.Fatal("encoded response image")
		}

		requestCases := map[string]*Request{
			"system": {Model: "m1", System: []Part{{Kind: PartImage, URL: "https://example.com/a.png"}},
				Messages: []Message{{Role: RoleUser, Parts: []Part{{Kind: PartText, Text: "x"}}}}},
			"assistant": {Model: "m1",
				Messages: []Message{{Role: RoleAssistant, Parts: []Part{{Kind: PartImage, URL: "https://example.com/a.png"}}}}},
			"tool_result": {Model: "m1",
				Messages: []Message{{Role: RoleUser, Parts: []Part{{Kind: PartToolResult, CallID: "call_1",
					Content: []Part{{Kind: PartImage, URL: "https://example.com/a.png"}}}}}}},
		}
		for name, req := range requestCases {
			t.Run("encode_"+name, func(t *testing.T) {
				if _, _, err := EncodeRequest(OpenAIResponses, req, RequestOptions{Strict: true}); err == nil {
					t.Fatalf("%s image encoded", name)
				}
			})
		}
	})

	t.Run("rejects_stream_output_media", func(t *testing.T) {
		wire := "event: response.created\n" +
			"data: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_1\",\"object\":\"response\",\"model\":\"m1\",\"status\":\"in_progress\",\"output\":[]}}\n\n" +
			"event: response.content_part.added\n" +
			"data: {\"type\":\"response.content_part.added\",\"item_id\":\"msg_1\",\"output_index\":0,\"content_index\":0,\"part\":{\"type\":\"input_image\",\"image_url\":\"https://example.com/a.png\"}}\n\n"
		d, err := NewDecoder(OpenAIResponses)
		if err != nil {
			t.Fatal(err)
		}
		_, feedErr := d.Feed([]byte(wire))
		if feedErr == nil {
			_, feedErr = d.Close()
		}
		if feedErr == nil {
			t.Fatal("stream output image accepted")
		}
	})
}
