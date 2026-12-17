package protocol

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

// chatImageDataURL builds a minimal but structurally plausible image source.
// The codec tests only need the signature bytes the shared validator checks.
func chatImageDataURL(mediaType string) string {
	var header []byte
	switch mediaType {
	case "image/png":
		header = []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR")
	case "image/jpeg", "image/jpg":
		header = []byte{0xff, 0xd8, 0xff, 0xe0, 0x00, 0x10, 'J', 'F', 'I', 'F', 0}
	case "image/gif":
		header = []byte("GIF89a\x01\x00\x01\x00\x00\x00\x00;")
	case "image/webp":
		header = []byte("RIFF\x24\x00\x00\x00WEBPVP8 ")
	default:
		panic("unsupported test media type")
	}
	return "data:" + mediaType + ";base64," + base64.StdEncoding.EncodeToString(header)
}

func chatImageJSON(t *testing.T, value string) string {
	t.Helper()
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded)
}

func TestMediaChatImage(t *testing.T) {
	png := chatImageDataURL("image/png")
	jpeg := chatImageDataURL("image/jpeg")
	webp := chatImageDataURL("image/webp")
	url := "https://images.example.invalid/cat.png?x=1&sig=a%2Fb"
	body := []byte(fmt.Sprintf(`{"model":"m","messages":[{"role":"user","content":[
		{"type":"text","text":"before"},
		{"type":"image_url","image_url":{"url":%s}},
		{"type":"image_url","image_url":{"url":%s,"detail":"high"}},
		{"type":"text","text":"middle"},
		{"type":"image_url","image_url":{"url":%s,"detail":"auto"}},
		{"type":"image_url","image_url":{"url":%s,"detail":"low"}},
		{"type":"text","text":"after"}]}]}`,
		chatImageJSON(t, png), chatImageJSON(t, url), chatImageJSON(t, jpeg), chatImageJSON(t, webp)))

	req, loss, err := DecodeRequest(OpenAIChat, body, RequestOptions{Strict: true})
	if err != nil || len(loss) != 0 {
		t.Fatalf("decode: %v %v", err, loss)
	}
	if len(req.Messages) != 1 || req.Messages[0].Role != RoleUser {
		t.Fatalf("unexpected messages: %#v", req.Messages)
	}
	parts := req.Messages[0].Parts
	kinds := []PartKind{PartText, PartImage, PartImage, PartText, PartImage, PartImage, PartText}
	if len(parts) != len(kinds) {
		t.Fatalf("parts count = %d, want %d", len(parts), len(kinds))
	}
	for i, kind := range kinds {
		if parts[i].Kind != kind {
			t.Fatalf("part %d kind = %q, want %q", i, parts[i].Kind, kind)
		}
	}
	if parts[1].URL != "" || parts[1].MediaType != "image/png" || parts[1].Detail != "" {
		t.Fatalf("plain data URL source = %#v", parts[1])
	}
	if parts[2].URL != url || parts[2].MediaType != "" || parts[2].Detail != "high" {
		t.Fatalf("URL source = %#v", parts[2])
	}
	if parts[4].MediaType != "image/jpeg" || parts[4].Detail != "auto" || parts[4].URL != "" {
		t.Fatalf("auto detail source = %#v", parts[4])
	}
	if parts[5].MediaType != "image/webp" || parts[5].Detail != "low" || parts[5].URL != "" {
		t.Fatalf("low detail source = %#v", parts[5])
	}

	out, _, err := EncodeRequest(OpenAIChat, req, RequestOptions{Strict: true})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(out, []byte(png)) || !bytes.Contains(out, []byte(srcPayload(t, png))) ||
		!bytes.Contains(out, []byte(srcPayload(t, jpeg))) || !bytes.Contains(out, []byte(srcPayload(t, webp))) {
		t.Fatal("inline bytes or data URL changed on encode")
	}
	if !bytes.Contains(out, []byte(url)) {
		t.Fatal("URL string changed on encode")
	}
	var wire struct {
		Messages []struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(out, &wire); err != nil {
		t.Fatal(err)
	}
	if len(wire.Messages) != 1 || wire.Messages[0].Role != "user" {
		t.Fatalf("wire messages = %#v", wire.Messages)
	}
	var content []struct {
		Type     string `json:"type"`
		Text     string `json:"text"`
		ImageURL *struct {
			URL    string  `json:"url"`
			Detail *string `json:"detail"`
		} `json:"image_url"`
	}
	if err := json.Unmarshal(wire.Messages[0].Content, &content); err != nil {
		t.Fatalf("user content is not a parts array: %v", err)
	}
	if len(content) != len(kinds) {
		t.Fatalf("wire parts count = %d, want %d", len(content), len(kinds))
	}
	wantTypes := []string{"text", "image_url", "image_url", "text", "image_url", "image_url", "text"}
	for i, want := range wantTypes {
		if content[i].Type != want {
			t.Fatalf("wire part %d type = %q, want %q", i, content[i].Type, want)
		}
	}
	if content[1].ImageURL == nil || content[1].ImageURL.URL != png || content[1].ImageURL.Detail != nil {
		t.Fatalf("first image lost URL or gained detail: %#v", content[1].ImageURL)
	}
	if content[2].ImageURL == nil || content[2].ImageURL.URL != url ||
		content[2].ImageURL.Detail == nil || *content[2].ImageURL.Detail != "high" {
		t.Fatalf("URL image changed: %#v", content[2].ImageURL)
	}
	if content[4].ImageURL == nil || content[4].ImageURL.URL != jpeg ||
		content[4].ImageURL.Detail == nil || *content[4].ImageURL.Detail != "auto" {
		t.Fatalf("jpeg image changed: %#v", content[4].ImageURL)
	}
	if content[5].ImageURL == nil || content[5].ImageURL.URL != webp ||
		content[5].ImageURL.Detail == nil || *content[5].ImageURL.Detail != "low" {
		t.Fatalf("webp image changed: %#v", content[5].ImageURL)
	}

	converted, err := ConvertRequest(OpenAIChat, OpenAIChat, body, RequestOptions{Strict: true})
	if err != nil || len(converted.Lossy) != 0 {
		t.Fatalf("same-protocol convert: %v %v", err, converted.Lossy)
	}
	if !bytes.Contains(converted.Body, []byte(png)) || !bytes.Contains(converted.Body, []byte(url)) {
		t.Fatal("same-protocol conversion changed an image source")
	}

	// A source protocol that already produced IR parts (Anthropic/Gemini in
	// their own codecs) must reach Chat without losing bytes, fields or order.
	ir := &Request{Model: "m", Messages: []Message{{Role: RoleUser, Parts: []Part{
		{Kind: PartText, Text: "look"},
		{Kind: PartImage, MediaType: "image/png", Data: srcPayload(t, png), Detail: "high"},
		{Kind: PartImage, URL: url},
	}}}}
	irOut, _, err := EncodeRequest(OpenAIChat, ir, RequestOptions{Strict: true})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(irOut, []byte(`"data:image/png;base64,`+srcPayload(t, png)+`"`)) {
		t.Fatal("inline IR image was not wrapped byte-for-byte")
	}
	if !bytes.Contains(irOut, []byte(`"detail":"high"`)) || !bytes.Contains(irOut, []byte(`"url":"`+url+`"`)) {
		t.Fatalf("IR image fields changed: %s", irOut)
	}
	if !bytes.Contains(irOut, []byte(`{"type":"text","text":"look"},{"type":"image_url"`)) {
		t.Fatal("IR image order changed")
	}
}

func srcPayload(t *testing.T, dataURL string) string {
	t.Helper()
	_, payload, ok := strings.Cut(dataURL, ",")
	if !ok {
		t.Fatalf("not a data URL: %q", dataURL)
	}
	return payload
}

func TestMediaChatImageTextAndToolPaths(t *testing.T) {
	body := []byte(`{"model":"m","messages":[{"role":"user","content":[{"type":"text","text":"a"},{"type":"text","text":"b"}]}]}`)
	req, _, err := DecodeRequest(OpenAIChat, body, RequestOptions{Strict: true})
	if err != nil {
		t.Fatal(err)
	}
	out, _, err := EncodeRequest(OpenAIChat, req, RequestOptions{Strict: true})
	if err != nil {
		t.Fatal(err)
	}
	var wire struct {
		Messages []struct {
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(out, &wire); err != nil {
		t.Fatal(err)
	}
	var text string
	if err := json.Unmarshal(wire.Messages[0].Content, &text); err != nil || text != "ab" {
		t.Fatalf("text-only content no longer uses the string form: %q %v", text, err)
	}

	args := `{"type":"image_url","image_url":{"url":"https://example.invalid/inner.png"},"detail":"high","note":"type:image"}`
	toolBody := []byte(fmt.Sprintf(`{"model":"m","messages":[
		{"role":"assistant","tool_calls":[{"id":"c1","type":"function","function":{"name":"f","arguments":%s}}]}]}`,
		chatImageJSON(t, args)))
	toolReq, _, err := DecodeRequest(OpenAIChat, toolBody, RequestOptions{Strict: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(toolReq.Messages) != 1 || len(toolReq.Messages[0].Parts) != 1 ||
		toolReq.Messages[0].Parts[0].ArgsText != args {
		t.Fatalf("tool argument string changed: %#v", toolReq.Messages)
	}
	toolOut, _, err := EncodeRequest(OpenAIChat, toolReq, RequestOptions{Strict: true})
	if err != nil {
		t.Fatal(err)
	}
	var toolWire struct {
		Messages []struct {
			ToolCalls []struct {
				Function struct {
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(toolOut, &toolWire); err != nil {
		t.Fatal(err)
	}
	if toolWire.Messages[0].ToolCalls[0].Function.Arguments != args {
		t.Fatal("tool argument JSON was treated as an image part")
	}
}

func TestMediaChatImageGIFAndJPGAlias(t *testing.T) {
	gif := chatImageDataURL("image/gif")
	jpg := chatImageDataURL("image/jpg")
	body := []byte(fmt.Sprintf(`{"model":"m","messages":[{"role":"user","content":[
		{"type":"text","text":"before"},
		{"type":"image_url","image_url":{"url":%s}},
		{"type":"image_url","image_url":{"url":%s}}]}]}`,
		chatImageJSON(t, gif), chatImageJSON(t, jpg)))
	req, _, err := DecodeRequest(OpenAIChat, body, RequestOptions{Strict: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(req.Messages) != 1 || len(req.Messages[0].Parts) != 3 {
		t.Fatalf("parts = %#v", req.Messages)
	}
	if req.Messages[0].Parts[1].MediaType != imageGIF {
		t.Fatalf("GIF media type = %q", req.Messages[0].Parts[1].MediaType)
	}
	if req.Messages[0].Parts[2].MediaType != imageJPEG {
		t.Fatalf("jpg alias media type = %q", req.Messages[0].Parts[2].MediaType)
	}
	out, _, err := EncodeRequest(OpenAIChat, req, RequestOptions{Strict: true})
	if err != nil {
		t.Fatal(err)
	}
	var wire struct {
		Messages []struct {
			Content []struct {
				ImageURL struct {
					URL string `json:"url"`
				} `json:"image_url"`
			} `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(out, &wire); err != nil {
		t.Fatal(err)
	}
	if wire.Messages[0].Content[1].ImageURL.URL != gif {
		t.Fatalf("GIF data URL changed: %q", wire.Messages[0].Content[1].ImageURL.URL)
	}
	if wire.Messages[0].Content[2].ImageURL.URL != "data:image/jpeg;base64,"+srcPayload(t, jpg) {
		t.Fatalf("jpg alias was not normalized: %q", wire.Messages[0].Content[2].ImageURL.URL)
	}
}

func TestMediaChatImageRejections(t *testing.T) {
	validURL := "https://images.example.invalid/secret-token.png?token=SECRETVALUE"
	image := `{"type":"image_url","image_url":{"url":` + chatImageJSON(t, validURL) + `}}`
	dataPrefix := `{"type":"image_url","image_url":{"url":`
	badMagic := "data:image/png;base64," + base64.StdEncoding.EncodeToString([]byte("not a png"))
	for name, body := range map[string]string{
		"system":            `{"model":"m","messages":[{"role":"system","content":[` + image + `]}]}`,
		"developer":         `{"model":"m","messages":[{"role":"developer","content":[` + image + `]}]}`,
		"assistant":         `{"model":"m","messages":[{"role":"assistant","content":[` + image + `]}]}`,
		"tool_result":       `{"model":"m","messages":[{"role":"assistant","tool_calls":[{"id":"c","type":"function","function":{"name":"f","arguments":"{}"}}]},{"role":"tool","tool_call_id":"c","content":[` + image + `]}]}`,
		"audio_type":        `{"model":"m","messages":[{"role":"user","content":[{"type":"audio","audio":{"data":"SUQz","format":"mp3"}}]}]}`,
		"file":              `{"model":"m","messages":[{"role":"user","content":[{"type":"file","file":{"file_id":"f"}}]}]}`,
		"type_image":        `{"model":"m","messages":[{"role":"user","content":[{"type":"image","image_url":{"url":"https://example.invalid/a.png"}}]}]}`,
		"file_id_source":    `{"model":"m","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"file_id":"file-1"}}]}]}`,
		"data_url_heic":     `{"model":"m","messages":[{"role":"user","content":[` + dataPrefix + `"data:image/heic;base64,AAAA"}}]}]}`,
		"missing_image_url": `{"model":"m","messages":[{"role":"user","content":[{"type":"image_url"}]}]}`,
		"null_image_url":    `{"model":"m","messages":[{"role":"user","content":[{"type":"image_url","image_url":null}]}]}`,
		"string_image_url":  `{"model":"m","messages":[{"role":"user","content":[{"type":"image_url","image_url":"https://example.invalid/a.png"}]}]}`,
		"missing_url":       `{"model":"m","messages":[{"role":"user","content":[{"type":"image_url","image_url":{}}]}]}`,
		"null_url":          `{"model":"m","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":null}}]}]}`,
		"number_url":        `{"model":"m","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":1}}]}]}`,
		"null_detail":       `{"model":"m","messages":[{"role":"user","content":[` + dataPrefix + `"https://example.invalid/a.png","detail":null}}]}]}`,
		"number_detail":     `{"model":"m","messages":[{"role":"user","content":[` + dataPrefix + `"https://example.invalid/a.png","detail":1}}]}]}`,
		"detail_original":   `{"model":"m","messages":[{"role":"user","content":[` + dataPrefix + `"https://example.invalid/a.png","detail":"original"}}]}]}`,
		"detail_case":       `{"model":"m","messages":[{"role":"user","content":[` + dataPrefix + `"https://example.invalid/a.png","detail":"HIGH"}}]}]}`,
		"data_url_avif":     `{"model":"m","messages":[{"role":"user","content":[` + dataPrefix + `"data:image/avif;base64,AAAA"}}]}]}`,
		"data_url_no_b64":   `{"model":"m","messages":[{"role":"user","content":[` + dataPrefix + `"data:image/png,AAAA"}}]}]}`,
		"data_url_bad_b64":  `{"model":"m","messages":[{"role":"user","content":[` + dataPrefix + `"data:image/png;base64,!!!!"}}]}]}`,
		"data_url_magic":    `{"model":"m","messages":[{"role":"user","content":[` + dataPrefix + chatImageJSON(t, badMagic) + `}}]}]}`,
		"http_url":          `{"model":"m","messages":[{"role":"user","content":[` + dataPrefix + `"http://example.invalid/a.png"}}]}]}`,
		"relative_url":      `{"model":"m","messages":[{"role":"user","content":[` + dataPrefix + `"a.png"}}]}]}`,
		"file_url":          `{"model":"m","messages":[{"role":"user","content":[` + dataPrefix + `"file:///etc/passwd"}}]}]}`,
		"gs_url":            `{"model":"m","messages":[{"role":"user","content":[` + dataPrefix + `"gs://bucket/a.png"}}]}]}`,
		"files_api":         `{"model":"m","messages":[{"role":"user","content":[` + dataPrefix + `"https://api.openai.com/v1/files/file-abc/content"}}]}]}`,
		"userinfo":          `{"model":"m","messages":[{"role":"user","content":[` + dataPrefix + `"https://user:pass@example.invalid/a.png"}}]}]}`,
		"fragment":          `{"model":"m","messages":[{"role":"user","content":[` + dataPrefix + `"https://example.invalid/a.png#frag"}}]}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			_, _, err := DecodeRequest(OpenAIChat, []byte(body), RequestOptions{})
			if err == nil {
				t.Fatal("image wire shape accepted")
			}
			if strings.Contains(err.Error(), "secret-token") || strings.Contains(err.Error(), "SECRETVALUE") {
				t.Fatal("diagnostic leaked an image value")
			}
			if _, err := ConvertRequest(OpenAIChat, OpenAIChat, []byte(body), RequestOptions{}); err == nil {
				t.Fatal("same-protocol bypass accepted")
			}
		})
	}

	// Unknown siblings on a known Chat image part are stripped and reported,
	// not refused; the known URL source still decodes.
	for name, tc := range map[string]struct {
		body string
		path string
	}{
		"part_unknown": {`{"model":"m","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"https://example.invalid/a.png"},"cache_control":{}}]}]}`, "/messages/0/content/0/cache_control"},
		"part_id":      {`{"model":"m","messages":[{"role":"user","content":[{"type":"image_url","id":"img_1","image_url":{"url":"https://example.invalid/a.png"}}]}]}`, "/messages/0/content/0/id"},
		"url_unknown":  {`{"model":"m","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"https://example.invalid/a.png","private":true}}]}]}`, "/messages/0/content/0/image_url/private"},
	} {
		t.Run("stripped_"+name, func(t *testing.T) {
			requireUnknownStripped(t, OpenAIChat, []byte(tc.body), tc.path)
			if _, err := ConvertRequest(OpenAIChat, OpenAIChat, []byte(tc.body), RequestOptions{Strict: true}); err != nil {
				t.Fatalf("same-protocol convert: %v", err)
			}
		})
	}

	response := []byte(fmt.Sprintf(`{"model":"m","choices":[{"index":0,"message":{"role":"assistant","content":[%s]},"finish_reason":"stop"}]}`, image))
	if _, _, err := DecodeResponse(OpenAIChat, response, ResponseOptions{}); err == nil {
		t.Fatal("response image content accepted")
	}
	if _, err := ConvertResponse(OpenAIChat, OpenAIChat, response, ResponseOptions{}); err == nil {
		t.Fatal("response image content bypassed the audit")
	}
}
