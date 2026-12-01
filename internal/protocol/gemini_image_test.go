package protocol

import (
	"bytes"
	"encoding/json"
	"fmt"
	"testing"
)

// Real one-pixel images keep the shared validator's signature check meaningful.
const (
	geminiImagePNG64  = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII="
	geminiImageJPEG64 = "/9j/4AAQSkZJRgABAQEAYABgAAD/2wBDAAgGBgcGBQgHBwcJCQgKDBQNDAsLDBkSEw8UHRofHh0aHBwgJC4nICIsIxwcKDcpLDAxNDQ0Hyc5PTgyPC4zNDL/wAALCAABAAEBAREA/8QAFAABAAAAAAAAAAAAAAAAAAAACf/EABQQAQAAAAAAAAAAAAAAAAAAAAD/2gAIAQEAAD8AKp//2Q=="
	geminiImageWebP64 = "UklGRiIAAABXRUJQVlA4IBYAAAAwAQCdASoBAAEADsD+JaQAA3AAAAAA"
	geminiImageGIF64  = "R0lGODlhAQABAIAAAAAAAP///ywAAAAAAQABAAACAUwAOw=="
)

func geminiImageInline(mediaType, data string) string {
	return fmt.Sprintf(`{"mimeType":%q,"data":%q}`, mediaType, data)
}

func geminiImageUserRequest(parts string) []byte {
	return []byte(`{"contents":[{"role":"user","parts":[` + parts + `]}]}`)
}

func geminiImageOutput(parts string) []byte {
	return []byte(`{"candidates":[{"content":{"role":"model","parts":[` + parts + `]},"finishReason":"STOP","index":0}]}`)
}

func TestMediaGeminiImage(t *testing.T) {
	png := geminiImageInline("image/png", geminiImagePNG64)
	jpeg := geminiImageInline("image/jpeg", geminiImageJPEG64)
	webp := geminiImageInline("image/webp", geminiImageWebP64)

	t.Run("user_inline_order_and_bytes", func(t *testing.T) {
		body := []byte(fmt.Sprintf(`{"contents":[
			{"role":"user","parts":[{"text":"before"},{"inlineData":%s},{"inlineData":%s},{"text":"middle"},{"inlineData":%s},{"text":"after"}]},
			{"role":"model","parts":[{"text":"ok"}]},
			{"role":"user","parts":[{"text":"again"},{"inlineData":%s}]}]}`, png, jpeg, webp, png))
		req, lossy, err := DecodeRequest(Gemini, body, RequestOptions{Model: "g", Strict: true})
		if err != nil || len(lossy) != 0 {
			t.Fatalf("decode: %v %v", err, lossy)
		}
		if len(req.Messages) != 3 || req.Messages[0].Role != RoleUser || req.Messages[1].Role != RoleAssistant || req.Messages[2].Role != RoleUser {
			t.Fatalf("turns changed: %#v", req.Messages)
		}
		wantKinds := []PartKind{PartText, PartImage, PartImage, PartText, PartImage, PartText}
		first := req.Messages[0].Parts
		if len(first) != len(wantKinds) {
			t.Fatalf("parts = %d, want %d", len(first), len(wantKinds))
		}
		wantImages := []struct{ mediaType, data string }{
			{"image/png", geminiImagePNG64},
			{"image/jpeg", geminiImageJPEG64},
			{"image/webp", geminiImageWebP64},
		}
		image := 0
		for i, want := range wantKinds {
			if first[i].Kind != want {
				t.Fatalf("part %d kind = %q, want %q", i, first[i].Kind, want)
			}
			if want != PartImage {
				continue
			}
			p := first[i]
			if p.URL != "" || p.Detail != "" || p.Signature != "" || p.Opaque != "" || p.Origin != "" {
				t.Fatalf("image %d gained a non-inline source: %#v", image, p)
			}
			if p.MediaType != wantImages[image].mediaType || p.Data != wantImages[image].data {
				t.Fatalf("image %d = %q/%q, want %q/%q", image, p.MediaType, p.Data, wantImages[image].mediaType, wantImages[image].data)
			}
			image++
		}
		if image != len(wantImages) {
			t.Fatalf("images = %d, want %d", image, len(wantImages))
		}
		last := req.Messages[2].Parts
		if len(last) != 2 || last[0].Kind != PartText || last[1].Kind != PartImage || last[1].Data != geminiImagePNG64 {
			t.Fatalf("later user turn changed: %#v", last)
		}

		out, lossy, err := EncodeRequest(Gemini, req, RequestOptions{Strict: true})
		if err != nil || len(lossy) != 0 {
			t.Fatalf("encode: %v %v", err, lossy)
		}
		for _, data := range []string{geminiImagePNG64, geminiImageJPEG64, geminiImageWebP64} {
			if !bytes.Contains(out, []byte(data)) {
				t.Fatalf("inline bytes changed on encode: %s", out)
			}
		}
		var wire struct {
			Contents []struct {
				Role  string            `json:"role"`
				Parts []json.RawMessage `json:"parts"`
			} `json:"contents"`
		}
		if err := json.Unmarshal(out, &wire); err != nil {
			t.Fatalf("encoded body is not Gemini JSON: %v", err)
		}
		if len(wire.Contents) != 3 || wire.Contents[0].Role != "user" || wire.Contents[1].Role != "model" || wire.Contents[2].Role != "user" {
			t.Fatalf("encoded turns changed: %#v", wire.Contents)
		}
		if len(wire.Contents[0].Parts) != len(wantKinds) {
			t.Fatalf("encoded parts = %d, want %d", len(wire.Contents[0].Parts), len(wantKinds))
		}
		image = 0
		for i, raw := range wire.Contents[0].Parts {
			var members map[string]json.RawMessage
			if err := json.Unmarshal(raw, &members); err != nil {
				t.Fatalf("encoded part %d is not an object: %v", i, err)
			}
			if wantKinds[i] == PartText {
				if len(members) != 1 || members["text"] == nil {
					t.Fatalf("encoded text part %d = %s", i, raw)
				}
				continue
			}
			if len(members) != 1 || members["inlineData"] == nil {
				t.Fatalf("encoded image part %d = %s", i, raw)
			}
			var inline struct {
				MimeType string `json:"mimeType"`
				Data     string `json:"data"`
			}
			if err := json.Unmarshal(members["inlineData"], &inline); err != nil {
				t.Fatalf("encoded inlineData %d: %v", i, err)
			}
			if inline.MimeType != wantImages[image].mediaType || inline.Data != wantImages[image].data {
				t.Fatalf("encoded image %d = %q/%q, want %q/%q", image, inline.MimeType, inline.Data, wantImages[image].mediaType, wantImages[image].data)
			}
			image++
		}
	})

	t.Run("rejects_unrepresentable_and_closed_positions", func(t *testing.T) {
		rejected := map[string][]byte{
			"file_data":               geminiImageUserRequest(`{"fileData":{"mimeType":"image/png","fileUri":"https://generativelanguage.googleapis.com/v1beta/files/abc"}}`),
			"file_data_public_url":    geminiImageUserRequest(`{"fileData":{"mimeType":"image/png","fileUri":"https://example.com/a.png"}}`),
			"assistant_turn":          []byte(`{"contents":[{"role":"model","parts":[{"inlineData":` + png + `}]}]}`),
			"system_instruction":      []byte(`{"contents":[{"role":"user","parts":[{"text":"x"}]}],"systemInstruction":{"parts":[{"inlineData":` + png + `}]}}`),
			"unknown_inline_field":    geminiImageUserRequest(`{"inlineData":{"mimeType":"image/png","data":"` + geminiImagePNG64 + `","displayName":"x"}}`),
			"unknown_part_field":      geminiImageUserRequest(`{"inlineData":` + png + `,"media_resolution":"MEDIA_RESOLUTION_HIGH"}`),
			"signed_image":            geminiImageUserRequest(`{"inlineData":` + png + `,"thoughtSignature":"SIG"}`),
			"null_inline":             geminiImageUserRequest(`{"inlineData":null}`),
			"null_mime":               geminiImageUserRequest(`{"inlineData":{"mimeType":null,"data":"` + geminiImagePNG64 + `"}}`),
			"null_data":               geminiImageUserRequest(`{"inlineData":{"mimeType":"image/png","data":null}}`),
			"data_url_in_data":        geminiImageUserRequest(`{"inlineData":{"mimeType":"image/png","data":"data:image/png;base64,` + geminiImagePNG64 + `"}}`),
			"unsupported_media":       geminiImageUserRequest(`{"inlineData":{"mimeType":"image/gif","data":"` + geminiImageGIF64 + `"}}`),
			"unsupported_audio":       geminiImageUserRequest(`{"inlineData":{"mimeType":"audio/aiff","data":"Rk9STQAAAABBSUZG"}}`),
			"unsupported_video":       geminiImageUserRequest(`{"inlineData":{"mimeType":"video/webm","data":"GkXf"}}`),
			"mime_mismatch":           geminiImageUserRequest(`{"inlineData":{"mimeType":"image/png","data":"` + geminiImageJPEG64 + `"}}`),
			"function_response_parts": []byte(`{"contents":[{"role":"user","parts":[{"functionResponse":{"name":"f","parts":[{"inlineData":` + png + `}]}}]}]}`),
			"function_response_media": []byte(`{"contents":[{"role":"user","parts":[{"functionResponse":{"name":"f","response":{"output":"x"}},"inlineData":` + png + `}]}]}`),
		}
		for name, body := range rejected {
			t.Run(name, func(t *testing.T) {
				if _, _, err := DecodeRequest(Gemini, body, RequestOptions{Model: "g"}); err == nil {
					t.Fatal("unaudited Gemini image accepted")
				}
			})
		}
	})

	t.Run("output_and_stream_media_stay_closed", func(t *testing.T) {
		for name, part := range map[string]string{
			"inline":    `{"inlineData":` + png + `}`,
			"file_data": `{"fileData":{"mimeType":"image/png","fileUri":"https://example.com/a.png"}}`,
		} {
			t.Run("response_"+name, func(t *testing.T) {
				if _, _, err := DecodeResponse(Gemini, geminiImageOutput(part), ResponseOptions{}); err == nil {
					t.Fatal("response media was admitted")
				}
			})
			t.Run("stream_"+name, func(t *testing.T) {
				d, err := NewDecoder(Gemini)
				if err != nil {
					t.Fatal(err)
				}
				wire := append([]byte("data: "), geminiImageOutput(part)...)
				wire = append(wire, '\n', '\n')
				_, err = d.Feed(wire)
				if err == nil {
					_, err = d.Close()
				}
				if err == nil {
					t.Fatal("stream media was admitted")
				}
			})
		}
		if _, _, err := EncodeResponse(Gemini, &Response{
			Finish: FinishStop,
			Parts:  []Part{{Kind: PartImage, MediaType: "image/png", Data: geminiImagePNG64}},
		}, ResponseOptions{}); err == nil {
			t.Fatal("image response was encoded")
		}
	})

	t.Run("target_cannot_express_url_detail_or_foreign_media", func(t *testing.T) {
		for name, part := range map[string]Part{
			"url":              {Kind: PartImage, URL: "https://images.example.com/a.png"},
			"detail":           {Kind: PartImage, MediaType: "image/png", Data: geminiImagePNG64, Detail: "high"},
			"unsupported_mime": {Kind: PartImage, MediaType: "image/gif", Data: geminiImageGIF64},
			"data_url":         {Kind: PartImage, MediaType: "image/png", Data: "data:image/png;base64," + geminiImagePNG64},
			"empty_data":       {Kind: PartImage, MediaType: "image/png"},
			"mime_mismatch":    {Kind: PartImage, MediaType: "image/png", Data: geminiImageJPEG64},
		} {
			t.Run("user_"+name, func(t *testing.T) {
				req := &Request{Model: "g", Messages: []Message{{Role: RoleUser, Parts: []Part{{Kind: PartText, Text: "x"}, part}}}}
				if _, _, err := EncodeRequest(Gemini, req, RequestOptions{Strict: true}); err == nil {
					t.Fatal("unrepresentable image was encoded")
				}
			})
		}
		assistant := &Request{Model: "g", Messages: []Message{{Role: RoleAssistant, Parts: []Part{
			{Kind: PartImage, MediaType: "image/png", Data: geminiImagePNG64},
		}}}}
		if _, _, err := EncodeRequest(Gemini, assistant, RequestOptions{Strict: true}); err == nil {
			t.Fatal("assistant image was encoded")
		}
		system := &Request{Model: "g", System: []Part{{Kind: PartImage, MediaType: "image/png", Data: geminiImagePNG64}}}
		if _, _, err := EncodeRequest(Gemini, system, RequestOptions{Strict: true}); err == nil {
			t.Fatal("system image was encoded")
		}
	})

	t.Run("tool_arguments_keep_business_image_shape", func(t *testing.T) {
		body := []byte(`{"contents":[
			{"role":"model","parts":[{"functionCall":{"name":"make","args":{"type":"image","inlineData":{"mimeType":"image/png","data":"not-base64"},"media_resolution":"HIGH"}}}]},
			{"role":"user","parts":[{"functionResponse":{"name":"make","response":{"output":"ok"}}}]}]}`)
		req, lossy, err := DecodeRequest(Gemini, body, RequestOptions{Model: "g", Strict: true})
		if err != nil || len(lossy) != 0 {
			t.Fatalf("decode: %v %v", err, lossy)
		}
		var call *Part
		for mi := range req.Messages {
			for pi := range req.Messages[mi].Parts {
				p := &req.Messages[mi].Parts[pi]
				if p.Kind == PartImage {
					t.Fatalf("business tool value became media: %#v", p)
				}
				if p.Kind == PartToolCall {
					call = p
				}
			}
		}
		if call == nil {
			t.Fatal("tool call was lost")
		}
		var args map[string]json.RawMessage
		if err := json.Unmarshal(call.Args, &args); err != nil {
			t.Fatalf("tool arguments: %v", err)
		}
		if string(args["type"]) != `"image"` || args["inlineData"] == nil || args["media_resolution"] == nil {
			t.Fatalf("business tool arguments changed: %s", call.Args)
		}
		out, _, err := EncodeRequest(Gemini, req, RequestOptions{Strict: true})
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Contains(out, []byte(`"type":"image"`)) || !bytes.Contains(out, []byte(`"inlineData":{"mimeType":"image/png","data":"not-base64"}`)) {
			t.Fatalf("business tool arguments did not survive: %s", out)
		}
		if bytes.Contains(out, []byte(`"parts":[{"inlineData"`)) {
			t.Fatalf("business value was promoted to a media part: %s", out)
		}
	})
}
