package protocol

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
)

// These fixtures are leading image signature bytes, not whole images: the
// codec must keep the bytes opaque, and the shared audit only checks that a
// declared media type agrees with the signature.
var (
	messagesPNG  = messagesImageBytes("\x89PNG\r\n\x1a\n", "\x00\x00\x00\rIHDR")
	messagesJPEG = messagesImageBytes("\xff\xd8\xff\xe0\x00\x10JFIF\x00\x01")
	messagesWebP = messagesImageBytes("RIFF\x04\x00\x00\x00WEBPVP8 ", "\x00\x00\x00\x00")
	messagesGIF  = messagesImageBytes("GIF89a\x01\x00\x01\x00")
)

// messagesURL carries a signature parameter so a round trip that re-encodes
// the query would be visible. Nothing may fetch it.
const messagesURL = "https://cdn.example.test/p.png?w=1&h=2&X-Amz-Signature=SENTINELSIG"

func messagesImageBytes(fields ...string) string {
	return base64.StdEncoding.EncodeToString([]byte(strings.Join(fields, "")))
}

func messagesImageBody(content string) []byte {
	return []byte(`{"model":"m1","max_tokens":64,"messages":[` + content + `]}`)
}

func messagesUserImageBlock(source string) string {
	return `{"type":"image","source":` + source + `}`
}

func messagesUserImageMessage(source string) string {
	return `{"role":"user","content":[` + messagesUserImageBlock(source) + `]}`
}

func TestMediaMessagesImage(t *testing.T) {
	t.Run("accepted_sources_round_trip", func(t *testing.T) {
		body := messagesImageBody(`{"role":"user","content":[` +
			`{"type":"text","text":"look"},` +
			messagesUserImageBlock(`{"type":"base64","media_type":"image/png","data":"`+messagesPNG+`"}`) + `,` +
			messagesUserImageBlock(`{"type":"url","url":"`+messagesURL+`"}`) + `,` +
			`{"type":"text","text":"done"}]}`)
		req, loss, err := DecodeRequest(AnthropicMessages, body, RequestOptions{Strict: true})
		if err != nil || len(loss) != 0 {
			t.Fatalf("decode: %v %v", err, loss)
		}
		if len(req.Messages) != 1 {
			t.Fatalf("messages: %+v", req.Messages)
		}
		parts := req.Messages[0].Parts
		wantKinds := []PartKind{PartText, PartImage, PartImage, PartText}
		if len(parts) != len(wantKinds) {
			t.Fatalf("parts: %+v", parts)
		}
		for i, kind := range wantKinds {
			if parts[i].Kind != kind {
				t.Fatalf("part %d kind %q want %q", i, parts[i].Kind, kind)
			}
		}
		if parts[1].MediaType != "image/png" || parts[1].Data != messagesPNG ||
			parts[1].URL != "" || parts[1].Detail != "" {
			t.Fatalf("base64 image shape: %+v", parts[1])
		}
		if parts[2].URL != messagesURL || parts[2].Data != "" ||
			parts[2].MediaType != "" || parts[2].Detail != "" {
			t.Fatalf("url image shape: %+v", parts[2])
		}

		out, loss, err := EncodeRequest(AnthropicMessages, req, RequestOptions{Strict: true})
		if err != nil || len(loss) != 0 {
			t.Fatalf("encode: %v %v", err, loss)
		}
		if bytes.Contains(out, []byte(`"detail"`)) {
			t.Fatalf("detail invented: %s", out)
		}
		if !bytes.Contains(out, []byte(`"type":"image","source":{"type":"base64","media_type":"image/png","data":"`+messagesPNG+`"}`)) {
			t.Fatalf("base64 source not exact: %s", out)
		}
		if !bytes.Contains(out, []byte(`"type":"image","source":{"type":"url","url":"`+messagesURL+`"}`)) {
			t.Fatalf("url source not exact: %s", out)
		}
		var shape struct {
			Messages []struct {
				Role    string `json:"role"`
				Content []struct {
					Type string `json:"type"`
				} `json:"content"`
			} `json:"messages"`
		}
		if err := json.Unmarshal(out, &shape); err != nil {
			t.Fatal(err)
		}
		if len(shape.Messages) != 1 || shape.Messages[0].Role != "user" ||
			len(shape.Messages[0].Content) != len(wantKinds) {
			t.Fatalf("encoded shape: %s", out)
		}
		for i, part := range shape.Messages[0].Content {
			want := "text"
			if wantKinds[i] == PartImage {
				want = "image"
			}
			if part.Type != want {
				t.Fatalf("encoded order %d: %q want %q", i, part.Type, want)
			}
		}

		round, loss, err := DecodeRequest(AnthropicMessages, out, RequestOptions{Strict: true})
		if err != nil || len(loss) != 0 {
			t.Fatalf("round trip: %v %v", err, loss)
		}
		if len(round.Messages) != 1 || len(round.Messages[0].Parts) != len(wantKinds) {
			t.Fatalf("round trip parts: %+v", round.Messages)
		}
		back := round.Messages[0].Parts
		if back[1].MediaType != "image/png" || back[1].Data != messagesPNG || back[1].Detail != "" {
			t.Fatalf("round trip bytes: %+v", back[1])
		}
		if back[2].URL != messagesURL {
			t.Fatalf("round trip url: %+v", back[2])
		}

		// The production same-protocol path decodes and encodes the audited
		// body rather than passing it through.
		if _, err := ConvertRequest(AnthropicMessages, AnthropicMessages, body, RequestOptions{Strict: true}); err != nil {
			t.Fatalf("same-protocol conversion: %v", err)
		}
	})

	t.Run("jpeg_and_webp_base64", func(t *testing.T) {
		for _, media := range []struct{ name, data string }{
			{"image/jpeg", messagesJPEG},
			{"image/webp", messagesWebP},
		} {
			body := messagesImageBody(messagesUserImageMessage(`{"type":"base64","media_type":"` + media.name + `","data":"` + media.data + `"}`))
			req, loss, err := DecodeRequest(AnthropicMessages, body, RequestOptions{Strict: true})
			if err != nil || len(loss) != 0 {
				t.Fatalf("%s decode: %v %v", media.name, err, loss)
			}
			part := req.Messages[0].Parts[0]
			if part.Kind != PartImage || part.MediaType != media.name || part.Data != media.data || part.Detail != "" {
				t.Fatalf("%s shape: %+v", media.name, part)
			}
			out, _, err := EncodeRequest(AnthropicMessages, req, RequestOptions{Strict: true})
			if err != nil {
				t.Fatalf("%s encode: %v", media.name, err)
			}
			if !bytes.Contains(out, []byte(`"media_type":"`+media.name+`","data":"`+media.data+`"`)) {
				t.Fatalf("%s bytes not preserved: %s", media.name, out)
			}
		}
	})

	t.Run("gif_and_jpg_alias", func(t *testing.T) {
		for _, media := range []struct{ declared, want, data string }{
			{"image/gif", "image/gif", messagesGIF},
			{"image/jpg", "image/jpeg", messagesJPEG},
			{"image/jpeg", "image/png", messagesPNG},
		} {
			body := messagesImageBody(messagesUserImageMessage(`{"type":"base64","media_type":"` + media.declared + `","data":"` + media.data + `"}`))
			req, loss, err := DecodeRequest(AnthropicMessages, body, RequestOptions{Strict: true})
			if err != nil || len(loss) != 0 {
				t.Fatalf("%s decode: %v %v", media.declared, err, loss)
			}
			part := req.Messages[0].Parts[0]
			if part.Kind != PartImage || part.MediaType != media.want || part.Data != media.data {
				t.Fatalf("%s shape: %+v", media.declared, part)
			}
			out, _, err := EncodeRequest(AnthropicMessages, req, RequestOptions{Strict: true})
			if err != nil {
				t.Fatalf("%s encode: %v", media.declared, err)
			}
			if !bytes.Contains(out, []byte(`"media_type":"`+media.want+`","data":"`+media.data+`"`)) {
				t.Fatalf("%s canonical media type not written: %s", media.declared, out)
			}
		}
	})

	t.Run("explicit_detail_is_not_dropped", func(t *testing.T) {
		for _, detail := range []string{"auto", "low", "high", "original"} {
			for _, part := range []Part{
				{Kind: PartImage, MediaType: "image/png", Data: messagesPNG, Detail: detail},
				{Kind: PartImage, URL: messagesURL, Detail: detail},
			} {
				req := &Request{Model: "m1", MaxTokens: int64p(64),
					Messages: []Message{{Role: RoleUser, Parts: []Part{part}}}}
				if _, _, err := EncodeRequest(AnthropicMessages, req, RequestOptions{Strict: true}); err == nil {
					t.Fatalf("detail %q was dropped", detail)
				}
			}
		}
	})

	t.Run("unrepresentable_ir_is_rejected", func(t *testing.T) {
		request := func(role Role, parts ...Part) *Request {
			return &Request{Model: "m1", MaxTokens: int64p(64),
				Messages: []Message{{Role: role, Parts: parts}}}
		}
		cases := map[string]*Request{
			"assistant_role": request(RoleAssistant, Part{Kind: PartImage, MediaType: "image/png", Data: messagesPNG}),
			"system":         {Model: "m1", MaxTokens: int64p(64), System: []Part{{Kind: PartImage, MediaType: "image/png", Data: messagesPNG}}, Messages: []Message{{Role: RoleUser, Parts: []Part{{Kind: PartText, Text: "x"}}}}},
			"tool_result":    request(RoleUser, Part{Kind: PartToolResult, CallID: "call_1", Content: []Part{{Kind: PartImage, MediaType: "image/png", Data: messagesPNG}}}),
			"both_sources":   request(RoleUser, Part{Kind: PartImage, MediaType: "image/png", Data: messagesPNG, URL: messagesURL}),
			"data_url_source": request(RoleUser,
				Part{Kind: PartImage, URL: "data:image/png;base64," + messagesPNG}),
			"unlisted_media": request(RoleUser,
				Part{Kind: PartImage, MediaType: "image/avif", Data: "AAAA"}),
			"no_source": request(RoleUser, Part{Kind: PartImage}),
		}
		for name, req := range cases {
			t.Run(name, func(t *testing.T) {
				if _, _, err := EncodeRequest(AnthropicMessages, req, RequestOptions{Strict: true}); err == nil {
					t.Fatal("unrepresentable image was encoded")
				}
			})
		}
	})

	t.Run("rejected_sources", func(t *testing.T) {
		sources := map[string]string{
			"file_source":         `{"type":"file","file_id":"file_1"}`,
			"unknown_source_type": `{"type":"auto","url":"` + messagesURL + `"}`,
			"missing_source_type": `{"media_type":"image/png","data":"` + messagesPNG + `"}`,
			"null_source_type":    `{"type":null,"media_type":"image/png","data":"` + messagesPNG + `"}`,
			"missing_media_type":  `{"type":"base64","data":"` + messagesPNG + `"}`,
			"null_media_type":     `{"type":"base64","media_type":null,"data":"` + messagesPNG + `"}`,
			"typed_media_type":    `{"type":"base64","media_type":7,"data":"` + messagesPNG + `"}`,
			"missing_data":        `{"type":"base64","media_type":"image/png"}`,
			"null_data":           `{"type":"base64","media_type":"image/png","data":null}`,
			"data_url_not_bare":   `{"type":"base64","media_type":"image/png","data":"data:image/png;base64,` + messagesPNG + `"}`,
			"bad_base64":          `{"type":"base64","media_type":"image/png","data":"iVBORw0KGgo*"}`,
			"unlisted_media_type": `{"type":"base64","media_type":"image/avif","data":"AAAA"}`,
			"empty_data":          `{"type":"base64","media_type":"image/png","data":""}`,
			"missing_url":         `{"type":"url"}`,
			"null_url":            `{"type":"url","url":null}`,
			"empty_url":           `{"type":"url","url":""}`,
			"data_url_in_url":     `{"type":"url","url":"data:image/png;base64,` + messagesPNG + `"}`,
			"http_url":            `{"type":"url","url":"http://cdn.example.test/x.png?X-Amz-Signature=SENTINELSIG"}`,
			"url_userinfo":        `{"type":"url","url":"https://user:pass@cdn.example.test/x.png"}`,
			"url_fragment":        `{"type":"url","url":"https://cdn.example.test/x.png#SENTINELSIG"}`,
		}
		for name, source := range sources {
			t.Run(name, func(t *testing.T) {
				_, _, err := DecodeRequest(AnthropicMessages, messagesImageBody(messagesUserImageMessage(source)), RequestOptions{})
				if err == nil {
					t.Fatal("unrepresentable image source was accepted")
				}
				if strings.Contains(err.Error(), "SENTINEL") || strings.Contains(err.Error(), "iVBOR") {
					t.Fatalf("diagnostic leaked media: %v", err)
				}
			})
		}

		blocks := map[string]string{
			"missing_source": `{"type":"image"}`,
			"null_source":    `{"type":"image","source":null}`,
			"string_source":  `{"type":"image","source":"` + messagesURL + `"}`,
			"array_source":   `{"type":"image","source":[]}`,
			"document":       `{"type":"document","source":{"type":"text","data":"x"}}`,
			"audio_block":    `{"type":"audio","source":{}}`,
		}
		for name, block := range blocks {
			t.Run(name, func(t *testing.T) {
				_, _, err := DecodeRequest(AnthropicMessages, messagesImageBody(`{"role":"user","content":[`+block+`]}`), RequestOptions{})
				if err == nil {
					t.Fatal("unsupported block was accepted")
				}
				if strings.Contains(err.Error(), "SENTINEL") {
					t.Fatalf("diagnostic leaked media: %v", err)
				}
			})
		}

		// A known source/block carrying an extra member from another variant is
		// an unknown sibling: the boundary strips and reports it, and the known
		// source stays representable.
		for name, tc := range map[string]struct {
			body []byte
			path string
		}{
			"base64_with_url":      {messagesImageBody(messagesUserImageMessage(`{"type":"base64","media_type":"image/png","data":"` + messagesPNG + `","url":"` + messagesURL + `"}`)), "/messages/0/content/0/source/url"},
			"url_with_media_type":  {messagesImageBody(messagesUserImageMessage(`{"type":"url","url":"` + messagesURL + `","media_type":"image/png"}`)), "/messages/0/content/0/source/media_type"},
			"source_unknown_field": {messagesImageBody(messagesUserImageMessage(`{"type":"base64","media_type":"image/png","data":"` + messagesPNG + `","private-extension":true}`)), "/messages/0/content/0/source/private-extension"},
			"detail_field":         {messagesImageBody(`{"role":"user","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + messagesPNG + `"},"detail":"high"}]}`), "/messages/0/content/0/detail"},
			"unknown_block_field":  {messagesImageBody(`{"role":"user","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + messagesPNG + `"},"private-extension":true}]}`), "/messages/0/content/0/private-extension"},
		} {
			t.Run("stripped_"+name, func(t *testing.T) {
				requireUnknownStripped(t, AnthropicMessages, tc.body, tc.path)
			})
		}
	})

	t.Run("rejected_contexts", func(t *testing.T) {
		image := messagesUserImageBlock(`{"type":"base64","media_type":"image/png","data":"` + messagesPNG + `"}`)
		rejected := map[string]string{
			"assistant":   `{"role":"assistant","content":[` + image + `]}`,
			"system":      `{"model":"m1","max_tokens":64,"system":[` + image + `],"messages":[{"role":"user","content":"x"}]}`,
			"tool_result": `{"role":"user","content":[{"type":"tool_result","tool_use_id":"call_1","content":[` + image + `]}]}`,
		}
		for name, content := range rejected {
			t.Run(name, func(t *testing.T) {
				var body []byte
				if name == "system" {
					body = []byte(content)
				} else {
					body = messagesImageBody(content)
				}
				if _, _, err := DecodeRequest(AnthropicMessages, body, RequestOptions{}); err == nil {
					t.Fatal("media outside a user turn was accepted")
				}
			})
		}

		response := []byte(`{"id":"m","type":"message","role":"assistant","model":"m1","content":[` + image + `],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`)
		if _, _, err := DecodeResponse(AnthropicMessages, response, ResponseOptions{Strict: true}); err == nil {
			t.Fatal("response image was accepted")
		}
		resp := &Response{Parts: []Part{{Kind: PartImage, MediaType: "image/png", Data: messagesPNG}}, Finish: FinishStop}
		if _, _, err := EncodeResponse(AnthropicMessages, resp, ResponseOptions{Strict: true}); err == nil {
			t.Fatal("response image was encoded")
		}
	})

	t.Run("stream_images_stay_rejected", func(t *testing.T) {
		wire := "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m\",\"model\":\"m1\",\"role\":\"assistant\",\"content\":[]}}\n\n" +
			"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\": {\"type\":\"image\",\"source\":{\"type\":\"url\",\"url\":\"" + messagesURL + "\"}}}\n\n"
		d, err := NewDecoder(AnthropicMessages)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := d.Feed([]byte(wire)); err == nil {
			if _, err = d.Close(); err == nil {
				t.Fatal("stream image was accepted")
			}
		}
	})

	t.Run("tool_arguments_keep_business_image_fields", func(t *testing.T) {
		args := `{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + messagesPNG + `"},"image_url":"` + messagesURL + `"}`
		body := messagesImageBody(`{"role":"user","content":"draw"},` +
			`{"role":"assistant","content":[{"type":"tool_use","id":"call_1","name":"draw","input":` + args + `}]}`)
		req, loss, err := DecodeRequest(AnthropicMessages, body, RequestOptions{Strict: true})
		if err != nil || len(loss) != 0 {
			t.Fatalf("decode: %v %v", err, loss)
		}
		parts := req.Messages[1].Parts
		if len(parts) != 1 || parts[0].Kind != PartToolCall || string(parts[0].Args) != args {
			t.Fatalf("tool arguments were parsed as media: %+v", parts)
		}
		out, _, err := EncodeRequest(AnthropicMessages, req, RequestOptions{Strict: true})
		if err != nil {
			t.Fatalf("encode: %v", err)
		}
		if !bytes.Contains(out, []byte(`"input":`+args)) {
			t.Fatalf("tool arguments changed: %s", out)
		}
	})
}
