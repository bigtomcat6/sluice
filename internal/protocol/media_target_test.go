package protocol

import (
	"errors"
	"strings"
	"testing"
)

func TestValidateMediaTargetProjectsOnlyMedia(t *testing.T) {
	inline := chatImageDataURL(imagePNG)
	png := strings.TrimPrefix(inline, "data:image/png;base64,")
	chatImage := `{"type":"image_url","image_url":{"url":"` + inline + `"}}`
	chatURL := `{"type":"image_url","image_url":{"url":"https://media.example.test/a.png"}}`
	chatAudio := `{"type":"input_audio","input_audio":{"data":"` + testWAVBase64 + `","format":"wav"}}`
	chatPDF := `{"type":"file","file":{"file_data":"data:application/pdf;base64,` + documentTestPDF() + `"}}`
	geminiVideo := `{"inlineData":{"mimeType":"video/mp4","data":"` + testMP4Base64 + `"},"videoMetadata":{"startOffset":"1s","endOffset":"2.5s","fps":2}}`
	wrap := func(id ID, parts string) string {
		switch id {
		case Gemini:
			return `{"contents":[{"parts":[` + parts + `]}],"safetySettings":[{"category":"unsupported"}]}`
		case OpenAIResponses:
			return `{"input":[{"role":"user","content":[` + parts + `]}],"parallel_tool_calls":false,"vendor_option":true}`
		default:
			return `{"messages":[{"role":"user","content":[` + parts + `]}],"parallel_tool_calls":false,"vendor_option":true}`
		}
	}
	for _, tc := range []struct {
		name    string
		from    ID
		to      ID
		parts   string
		wantErr bool
	}{
		{"inline ignores non-media parameters", OpenAIChat, Gemini, chatImage, false},
		{"URL cannot become Gemini inline", OpenAIChat, Gemini, chatURL, true},
		{"later URL is not dropped", OpenAIChat, Gemini, chatImage + `,` + chatURL, true},
		{"URL stays valid for Chat", OpenAIChat, OpenAIChat, chatURL, false},
		{"URL stays valid for Messages", OpenAIChat, AnthropicMessages, chatURL, false},
		{"image cannot reach Ollama", OpenAIChat, Ollama, chatImage, true},
		{"Responses inline", OpenAIResponses, Gemini, `{"type":"input_image","image_url":"` + inline + `"}`, false},
		{"Responses detail cannot disappear", OpenAIResponses, Gemini, `{"type":"input_image","image_url":"` + inline + `","detail":"auto"}`, true},
		{"Messages inline", AnthropicMessages, Gemini, `{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + png + `"}}`, false},
		{"Gemini inline", Gemini, OpenAIChat, `{"inlineData":{"mimeType":"image/png","data":"` + png + `"}}`, false},
		{"PDF without metadata", OpenAIChat, Gemini, chatPDF, false},
		{"PDF filename cannot disappear", OpenAIChat, Gemini, strings.Replace(chatPDF, `"file_data":`, `"filename":"a.pdf","file_data":`, 1), true},
		{"native Chat audio", OpenAIChat, OpenAIChat, chatAudio, false},
		{"Chat audio remains native only", OpenAIChat, Gemini, chatAudio, true},
		{"native Gemini video metadata", Gemini, Gemini, geminiVideo, false},
		{"Gemini video remains native only", Gemini, OpenAIChat, geminiVideo, true},
		{"Gemini video metadata validated", Gemini, Gemini, strings.Replace(geminiVideo, `"fps":2`, `"fps":0`, 1), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateMediaTarget(tc.from, tc.to, []byte(wrap(tc.from, tc.parts)))
			if (err != nil) != tc.wantErr {
				t.Fatalf("error=%v, wantErr=%v", err, tc.wantErr)
			}
		})
	}

	for _, tc := range []struct {
		name string
		from ID
		body string
	}{
		{"assistant image", OpenAIChat, `{"messages":[{"role":"assistant","content":[` + chatImage + `]}]}`},
		{"system image", AnthropicMessages, `{"system":[{"type":"image","source":{"type":"url","url":"https://media.example.test/a.png"}}]}`},
		{"tool result image", OpenAIResponses, `{"input":[{"type":"function_call_output","call_id":"c","output":[{"type":"input_image","image_url":"` + inline + `"}]}]}`},
		{"Gemini file resource", Gemini, `{"contents":[{"parts":[{"fileData":{"mimeType":"image/png","fileUri":"https://media.example.test/a.png"}}]}]}`},
		{"provider URL resource", OpenAIChat, strings.Replace(wrap(OpenAIChat, chatURL), "https://media.example.test/a.png", "https://api.openai.com/v1/%66iles/a", 1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := ValidateMediaTarget(tc.from, OpenAIChat, []byte(tc.body)); err == nil {
				t.Fatal("projection hid an unsupported source media slot")
			}
		})
	}

	// Unknown siblings are removed by the request boundary before this
	// projection check, so an extra source member cannot hide a media slot.
	unknown := strings.Replace(wrap(OpenAIChat, chatImage), `"image_url":{"url":`, `"image_url":{"extra":true,"url":`, 1)
	if stripped, paths, err := StripUnknownRequestFields(OpenAIChat, []byte(unknown)); err != nil {
		t.Fatalf("strip: %v", err)
	} else if len(paths) != 2 || paths[0] != "/messages/0/content/0/image_url/extra" {
		t.Fatalf("paths = %v", paths)
	} else if err := ValidateMediaTarget(OpenAIChat, OpenAIChat, stripped); err != nil {
		t.Fatalf("stripped image structure rejected: %v", err)
	}
}

func TestValidateMediaTargetBoundsOriginalBody(t *testing.T) {
	body := `{"messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"` + chatImageDataURL(imagePNG) + `"}}]}],"ignored":"` + strings.Repeat("x", maxRequestBytes) + `"}`
	err := ValidateMediaTarget(OpenAIChat, Gemini, []byte(body))
	var pe *Error
	if !errors.As(err, &pe) || pe.Code != CodeTooLarge {
		t.Fatalf("source body size bound was lost: %v", err)
	}
}

func TestValidateMediaTargetBoundsEncodedMedia(t *testing.T) {
	const prefix = `{"contents":[{"parts":[{"inlineData":{"mimeType":"image/png","data":"`
	const suffix = `"}}]}]}`
	header := mediaBase64("\x89PNG\r\n\x1a\n1234")
	data := header + strings.Repeat("AAAA", (maxRequestBytes-len(prefix)-len(suffix)-len(header))/4)
	body := []byte(prefix + data + suffix)
	if _, err := InspectRequestMedia(Gemini, body); err != nil {
		t.Fatalf("source must fit the native budget: %v", err)
	}
	err := ValidateMediaTarget(Gemini, OpenAIChat, body)
	var pe *Error
	if !errors.As(err, &pe) || pe.Code != CodeTooLarge {
		t.Fatalf("larger Chat media wrapper bypassed the target budget: %v", err)
	}
}
