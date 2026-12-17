package protocol

import (
	"fmt"
	"strings"
	"testing"
)

const (
	testJPEGBase64 = "/9j/4A=="
	testPNGBase64  = "iVBORw0KGgo="
	testGIFBase64  = "R0lGODlh"
	testWebPBase64 = "UklGRgAAAABXRUJQ"
)

func TestMediaImageSources(t *testing.T) {
	t.Run("validate", func(t *testing.T) {
		valid := []struct {
			name string
			part Part
		}{
			{"jpeg inline", Part{Kind: PartImage, MediaType: imageJPEG, Data: testJPEGBase64}},
			{"png inline", Part{Kind: PartImage, MediaType: imagePNG, Data: testPNGBase64}},
			{"gif inline", Part{Kind: PartImage, MediaType: imageGIF, Data: testGIFBase64}},
			{"webp inline", Part{Kind: PartImage, MediaType: imageWebP, Data: testWebPBase64}},
			{"jpg alias inline", Part{Kind: PartImage, MediaType: "image/jpg", Data: testJPEGBase64}},
			{"https url", Part{Kind: PartImage, URL: "https://example.com/a.png?b=2&a=1"}},
			{"ordinary files path on another host", Part{Kind: PartImage, URL: "https://images.example.test/v1/files/a.png"}},
			{"encoded files path on another host", Part{Kind: PartImage, URL: "https://images.example.test/v1/%66iles/a.png"}},
			{"signed https url", Part{Kind: PartImage, URL: "https://images.example.test/a.png?signature=a%2Fb&x=1"}},
			{"detail auto", Part{Kind: PartImage, URL: "https://example.com/a.png", Detail: "auto"}},
			{"detail low", Part{Kind: PartImage, URL: "https://example.com/a.png", Detail: "low"}},
			{"detail high", Part{Kind: PartImage, URL: "https://example.com/a.png", Detail: "high"}},
		}
		for _, tc := range valid {
			t.Run(tc.name, func(t *testing.T) {
				if err := ValidateImagePart(tc.part); err != nil {
					t.Fatalf("valid image rejected: %v", err)
				}
			})
		}

		ref := "https://example.com/a.png?token=sentinel&part=1"
		part := Part{Kind: PartImage, URL: ref}
		if err := ValidateImagePart(part); err != nil {
			t.Fatalf("valid URL rejected: %v", err)
		}
		if part.URL != ref {
			t.Fatalf("URL changed: %q", part.URL)
		}

		// A data URL is a wire form only: C/R inspectors unwrap it into bare
		// Data plus MediaType before the shared validator runs.
		wire := []struct {
			name      string
			ref       string
			mediaType string
			data      string
		}{
			{"jpeg", "data:image/jpeg;base64," + testJPEGBase64, imageJPEG, testJPEGBase64},
			{"jpg alias", "data:image/jpg;base64," + testJPEGBase64, imageJPEG, testJPEGBase64},
			{"png", "data:image/png;base64," + testPNGBase64, imagePNG, testPNGBase64},
			{"gif", "data:image/gif;base64," + testGIFBase64, imageGIF, testGIFBase64},
			{"webp", "data:image/webp;base64," + testWebPBase64, imageWebP, testWebPBase64},
			{"header wins over declaration", "data:image/png;base64," + testJPEGBase64, imageJPEG, testJPEGBase64},
		}
		for _, tc := range wire {
			t.Run(tc.name+" data url", func(t *testing.T) {
				part, err := imagePartFromWireSource(tc.ref, "high")
				if err != nil {
					t.Fatalf("valid wire data URL rejected: %v", err)
				}
				if part.URL != "" || part.MediaType != tc.mediaType || part.Data != tc.data || part.Detail != "high" {
					t.Fatalf("wire data URL shape: %+v", part)
				}
			})
		}
		badWire := []struct {
			name string
			ref  string
			code string
		}{
			{"data url charset", "data:image/png;charset=utf-8;base64," + testPNGBase64, CodeUnsupported},
			{"data url encoding", "data:image/png;base64x," + testPNGBase64, CodeUnsupported},
			{"data url non-image", "data:text/plain;base64," + testPNGBase64, CodeUnsupported},
			{"data url unknown header", "data:image/png;base64,AAAA", CodeInvalidBody},
			{"data url no payload", "data:image/png;base64", CodeInvalidBody},
		}
		for _, tc := range badWire {
			t.Run(tc.name, func(t *testing.T) {
				_, err := imagePartFromWireSource(tc.ref, "")
				assertProtocolCode(t, err, tc.code)
			})
		}

		invalid := []struct {
			name string
			part Part
			code string
		}{
			{"wrong kind", Part{Kind: PartText, URL: "https://example.com/a.png"}, CodeInvalidBody},
			{"no source", Part{Kind: PartImage}, CodeInvalidBody},
			{"both sources", Part{Kind: PartImage, URL: "https://example.com/a.png", MediaType: imagePNG, Data: testPNGBase64}, CodeInvalidBody},
			{"media type without data", Part{Kind: PartImage, MediaType: imagePNG}, CodeInvalidBody},
			{"data without media type", Part{Kind: PartImage, Data: testPNGBase64}, CodeInvalidBody},
			{"unsupported media", Part{Kind: PartImage, MediaType: "image/avif", Data: "AAAA"}, CodeUnsupported},
			{"mime mismatch", Part{Kind: PartImage, MediaType: imageJPEG, Data: testPNGBase64}, CodeInvalidBody},
			{"truncated signature", Part{Kind: PartImage, MediaType: imagePNG, Data: "iVBORw=="}, CodeInvalidBody},
			{"bad alphabet", Part{Kind: PartImage, MediaType: imagePNG, Data: "iVBO!w0KGgo="}, CodeInvalidBody},
			{"missing padding", Part{Kind: PartImage, MediaType: imagePNG, Data: "iVBORw0KGgo"}, CodeInvalidBody},
			{"newline base64", Part{Kind: PartImage, MediaType: imagePNG, Data: "iVBORw0K\nGgo="}, CodeInvalidBody},
			{"noncanonical padding", Part{Kind: PartImage, MediaType: imagePNG, Data: "iVBORw0KGgB="}, CodeInvalidBody},
			{"data url in data", Part{Kind: PartImage, MediaType: imagePNG, Data: "data:image/png;base64," + testPNGBase64}, CodeUnsupported},
			{"data url in url", Part{Kind: PartImage, URL: "data:image/png;base64," + testPNGBase64}, CodeUnsupported},
			{"http url", Part{Kind: PartImage, URL: "http://example.com/a.png"}, CodeUnsupported},
			{"file url", Part{Kind: PartImage, URL: "file:///tmp/a.png"}, CodeUnsupported},
			{"gs url", Part{Kind: PartImage, URL: "gs://bucket/a.png"}, CodeUnsupported},
			{"relative url", Part{Kind: PartImage, URL: "files/a.png"}, CodeInvalidBody},
			{"empty host", Part{Kind: PartImage, URL: "https:///a.png"}, CodeInvalidBody},
			{"userinfo", Part{Kind: PartImage, URL: "https://user:pass@example.com/a.png"}, CodeInvalidBody},
			{"fragment", Part{Kind: PartImage, URL: "https://example.com/a.png#frag"}, CodeInvalidBody},
			{"empty fragment", Part{Kind: PartImage, URL: "https://example.com/a.png#"}, CodeInvalidBody},
			{"space", Part{Kind: PartImage, URL: "https://example.com/a b.png"}, CodeInvalidBody},
			{"backslash", Part{Kind: PartImage, URL: `https://example.com\a.png`}, CodeInvalidBody},
			{"openai files", Part{Kind: PartImage, URL: "https://api.openai.com/v1/files/file-abc/content"}, CodeUnsupported},
			{"openai files trailing dot", Part{Kind: PartImage, URL: "https://api.openai.com./v1/files/file-abc/content"}, CodeUnsupported},
			{"openai encoded files", Part{Kind: PartImage, URL: "https://api.openai.com/v1/%66iles/file-abc/content"}, CodeUnsupported},
			{"openai encoded files trailing dot", Part{Kind: PartImage, URL: "https://api.openai.com./v1/%66iles/file-abc/content"}, CodeUnsupported},
			{"openai encoded slash", Part{Kind: PartImage, URL: "https://api.openai.com/v1/files%2Ffile-abc/content"}, CodeUnsupported},
			{"openai dot segments", Part{Kind: PartImage, URL: "https://api.openai.com/v1/other/../files/file-abc/content"}, CodeUnsupported},
			{"openai encoded dot segments", Part{Kind: PartImage, URL: "https://api.openai.com/v1/%2e%2e/files/file-abc/content"}, CodeUnsupported},
			{"openai repeated slash", Part{Kind: PartImage, URL: "https://api.openai.com/v1//files/file-abc/content"}, CodeUnsupported},
			{"openai double encoded files", Part{Kind: PartImage, URL: "https://api.openai.com/v1/%2566iles/file-abc/content"}, CodeUnsupported},
			{"openai path parameter", Part{Kind: PartImage, URL: "https://api.openai.com/v1/files;download/file-abc/content"}, CodeUnsupported},
			{"anthropic files", Part{Kind: PartImage, URL: "https://api.anthropic.com/v1/files/file-abc/content"}, CodeUnsupported},
			{"anthropic encoded files", Part{Kind: PartImage, URL: "https://api.anthropic.com/v1/%66iles/file-abc/content"}, CodeUnsupported},
			{"gemini files", Part{Kind: PartImage, URL: "https://generativelanguage.googleapis.com/v1beta/files/abc:download?alt=media"}, CodeUnsupported},
			{"gemini encoded files", Part{Kind: PartImage, URL: "https://generativelanguage.googleapis.com/v1beta/%66iles/abc"}, CodeUnsupported},
			{"gemini upload", Part{Kind: PartImage, URL: "https://generativelanguage.googleapis.com/upload/v1beta/files"}, CodeUnsupported},
			{"invalid detail", Part{Kind: PartImage, URL: "https://example.com/a.png", Detail: "original"}, CodeUnsupported},
			{"signed image", Part{Kind: PartImage, URL: "https://example.com/a.png", Signature: "sig"}, CodeUnsupported},
			{"origin image", Part{Kind: PartImage, URL: "https://example.com/a.png", Origin: Gemini}, CodeUnsupported},
			{"tool image", Part{Kind: PartImage, URL: "https://example.com/a.png", CallID: "c"}, CodeUnsupported},
		}
		for _, tc := range invalid {
			t.Run(tc.name, func(t *testing.T) {
				assertProtocolCode(t, ValidateImagePart(tc.part), tc.code)
			})
		}
	})

	t.Run("inspect", func(t *testing.T) {
		for id, body := range basicFixture {
			t.Run("text/"+string(id), func(t *testing.T) {
				summary, err := InspectRequestMedia(id, []byte(body))
				if err != nil {
					t.Fatalf("text request rejected: %v", err)
				}
				if summary.Images != 0 {
					t.Fatalf("text request counted %d images", summary.Images)
				}
			})
		}

		cases := []struct {
			name   string
			id     ID
			body   string
			images int
			code   string
		}{
			{
				name:   "chat data url",
				id:     OpenAIChat,
				body:   `{"model":"m1","messages":[{"role":"user","content":[{"type":"text","text":"look"},{"type":"image_url","image_url":{"url":"data:image/png;base64,` + testPNGBase64 + `"}}]}]}`,
				images: 1,
			},
			{
				name:   "chat two images with detail",
				id:     OpenAIChat,
				body:   `{"model":"m1","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"https://example.com/a.png?x=1","detail":"high"}},{"type":"image_url","image_url":{"url":"https://example.com/b.webp"}}]}]}`,
				images: 2,
			},
			{
				name: "chat tool arguments and results are not media",
				id:   OpenAIChat,
				body: `{"model":"m1","messages":[
				 {"role":"assistant","tool_calls":[{"id":"c","type":"function","function":{"name":"f","arguments":"{\"type\":\"image_url\",\"image_url\":{\"url\":\"https://example.com/a.png\"}}"}}]},
				 {"role":"tool","tool_call_id":"c","content":"{\"type\":\"image\",\"source\":{\"type\":\"base64\",\"media_type\":\"image/png\",\"data\":\"` + testPNGBase64 + `\"}}"},
				 {"role":"user","content":"ok"}]}`,
			},
			{
				name: "chat assistant image",
				id:   OpenAIChat,
				body: `{"model":"m1","messages":[{"role":"assistant","content":[{"type":"image_url","image_url":{"url":"https://example.com/a.png"}}]}]}`,
				code: CodeUnsupported,
			},
			{
				name: "chat tool image",
				id:   OpenAIChat,
				body: `{"model":"m1","messages":[{"role":"tool","tool_call_id":"c","content":[{"type":"image_url","image_url":{"url":"https://example.com/a.png"}}]}]}`,
				code: CodeUnsupported,
			},
			{
				name: "chat system image",
				id:   OpenAIChat,
				body: `{"model":"m1","messages":[{"role":"system","content":[{"type":"image_url","image_url":{"url":"https://example.com/a.png"}}]}]}`,
				code: CodeUnsupported,
			},
			{
				name: "chat image_url not object",
				id:   OpenAIChat,
				body: `{"model":"m1","messages":[{"role":"user","content":[{"type":"image_url","image_url":"https://example.com/a.png"}]}]}`,
				code: CodeInvalidBody,
			},
			{
				name: "chat image_url nested url",
				id:   OpenAIChat,
				body: `{"model":"m1","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":{"url":"https://example.com/a.png"}}}]}]}`,
				code: CodeInvalidBody,
			},
			{
				// file_id is an unknown sibling of the Chat image source, so
				// the boundary strips it; the source then has no URL and the
				// part is refused as invalid rather than unsupported.
				name: "chat image file id",
				id:   OpenAIChat,
				body: `{"model":"m1","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"file_id":"file-abc"}}]}]}`,
				code: CodeInvalidBody,
			},
			{
				name: "chat image bad url",
				id:   OpenAIChat,
				body: `{"model":"m1","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"x"}}]}]}`,
				code: CodeInvalidBody,
			},
			{
				name: "chat image http",
				id:   OpenAIChat,
				body: `{"model":"m1","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"http://example.com/a.png"}}]}]}`,
				code: CodeUnsupported,
			},
			{
				name: "chat image null detail",
				id:   OpenAIChat,
				body: `{"model":"m1","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"https://example.com/a.png","detail":null}}]}]}`,
				code: CodeUnsupported,
			},
			{
				name: "chat image empty detail",
				id:   OpenAIChat,
				body: `{"model":"m1","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"https://example.com/a.png","detail":""}}]}]}`,
				code: CodeUnsupported,
			},
			{
				name: "chat image unknown detail",
				id:   OpenAIChat,
				body: `{"model":"m1","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"https://example.com/a.png","detail":"original"}}]}]}`,
				code: CodeUnsupported,
			},
			{
				name: "chat unknown image content",
				id:   OpenAIChat,
				body: `{"model":"m1","messages":[{"role":"user","content":[{"type":"image","image_url":{"url":"https://example.com/a.png"}}]}]}`,
				code: CodeUnsupported,
			},
			{
				name:   "responses string image_url",
				id:     OpenAIResponses,
				body:   `{"model":"m1","input":[{"type":"message","role":"user","content":[{"type":"input_image","image_url":"https://example.com/a.png?x=1","detail":"low"}]}]}`,
				images: 1,
			},
			{
				name:   "responses data url",
				id:     OpenAIResponses,
				body:   `{"model":"m1","input":[{"role":"user","content":[{"type":"input_image","image_url":"data:image/jpeg;base64,` + testJPEGBase64 + `"}]}]}`,
				images: 1,
			},
			{
				name: "responses empty image detail",
				id:   OpenAIResponses,
				body: `{"model":"m1","input":[{"role":"user","content":[{"type":"input_image","image_url":"https://example.com/a.png","detail":""}]}]}`,
				code: CodeUnsupported,
			},
			{
				name: "responses empty document detail",
				id:   OpenAIResponses,
				body: `{"model":"m1","input":[{"role":"user","content":[{"type":"input_file","file_data":"data:application/pdf;base64,JVBERi0xLjc=","detail":""}]}]}`,
				code: CodeUnsupported,
			},
			{
				name: "responses tool arguments are not media",
				id:   OpenAIResponses,
				body: `{"model":"m1","input":[
				 {"type":"function_call","call_id":"c","name":"f","arguments":"{\"type\":\"input_image\",\"image_url\":\"https://example.com/a.png\"}"},
				 {"type":"function_call_output","call_id":"c","output":"{\"type\":\"input_image\"}"}]}`,
			},
			{
				name: "responses nested image object",
				id:   OpenAIResponses,
				body: `{"model":"m1","input":[{"type":"message","role":"user","content":[{"type":"input_image","image_url":{"url":"https://example.com/a.png"}}]}]}`,
				code: CodeInvalidBody,
			},
			{
				name: "responses file id",
				id:   OpenAIResponses,
				body: `{"model":"m1","input":[{"type":"message","role":"user","content":[{"type":"input_image","file_id":"file-abc"}]}]}`,
				code: CodeUnsupported,
			},
			{
				name: "responses assistant image",
				id:   OpenAIResponses,
				body: `{"model":"m1","input":[{"type":"message","role":"assistant","content":[{"type":"input_image","image_url":"https://example.com/a.png"}]}]}`,
				code: CodeUnsupported,
			},
			{
				name: "responses system image",
				id:   OpenAIResponses,
				body: `{"model":"m1","input":[{"type":"message","role":"system","content":[{"type":"input_image","image_url":"https://example.com/a.png"}]}]}`,
				code: CodeUnsupported,
			},
			{
				name: "responses top-level image",
				id:   OpenAIResponses,
				body: `{"model":"m1","input":[{"type":"input_image","image_url":"https://example.com/a.png"}]}`,
				code: CodeUnsupported,
			},
			{
				name: "responses tool output image",
				id:   OpenAIResponses,
				body: `{"model":"m1","input":[{"type":"function_call_output","call_id":"c","output":[{"type":"input_image","image_url":"https://example.com/a.png"}]}]}`,
				code: CodeUnsupported,
			},
			{
				name: "responses input file",
				id:   OpenAIResponses,
				body: `{"model":"m1","input":[{"type":"message","role":"user","content":[{"type":"input_file","file_id":"file-abc"}]}]}`,
				code: CodeUnsupported,
			},
			{
				name:   "anthropic base64",
				id:     AnthropicMessages,
				body:   `{"model":"m1","max_tokens":64,"messages":[{"role":"user","content":[{"type":"text","text":"look"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + testPNGBase64 + `"}}]}]}`,
				images: 1,
			},
			{
				name:   "anthropic url",
				id:     AnthropicMessages,
				body:   `{"model":"m1","max_tokens":64,"messages":[{"role":"user","content":[{"type":"image","source":{"type":"url","url":"https://example.com/a.png?x=1"}}]}]}`,
				images: 1,
			},
			{
				name:   "anthropic two images",
				id:     AnthropicMessages,
				body:   `{"model":"m1","max_tokens":64,"messages":[{"role":"user","content":[{"type":"image","source":{"type":"base64","media_type":"image/jpeg","data":"` + testJPEGBase64 + `"}},{"type":"image","source":{"type":"base64","media_type":"image/webp","data":"` + testWebPBase64 + `"}}]}]}`,
				images: 2,
			},
			{
				name: "anthropic tool input is not media",
				id:   AnthropicMessages,
				body: `{"model":"m1","max_tokens":64,"messages":[
				 {"role":"user","content":[{"type":"tool_use","id":"c","name":"f","input":{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + testPNGBase64 + `"}}}]},
				 {"role":"user","content":[{"type":"tool_result","tool_use_id":"c","content":"{\"type\":\"image\"}"}]}]}`,
			},
			{
				name: "anthropic assistant image",
				id:   AnthropicMessages,
				body: `{"model":"m1","max_tokens":64,"messages":[{"role":"assistant","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + testPNGBase64 + `"}}]}]}`,
				code: CodeUnsupported,
			},
			{
				name: "anthropic system image",
				id:   AnthropicMessages,
				body: `{"model":"m1","max_tokens":64,"system":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + testPNGBase64 + `"}}],"messages":[{"role":"user","content":"hi"}]}`,
				code: CodeUnsupported,
			},
			{
				name: "anthropic tool result image",
				id:   AnthropicMessages,
				body: `{"model":"m1","max_tokens":64,"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"c","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + testPNGBase64 + `"}}]}]}]}`,
				code: CodeUnsupported,
			},
			{
				name: "anthropic document",
				id:   AnthropicMessages,
				body: `{"model":"m1","max_tokens":64,"messages":[{"role":"user","content":[{"type":"document","source":{"type":"base64","media_type":"application/pdf","data":"AA=="}}]}]}`,
				code: CodeInvalidBody,
			},
			{
				name: "anthropic file source",
				id:   AnthropicMessages,
				body: `{"model":"m1","max_tokens":64,"messages":[{"role":"user","content":[{"type":"image","source":{"type":"file","file_id":"file-abc"}}]}]}`,
				code: CodeUnsupported,
			},
			{
				name: "anthropic data url in data",
				id:   AnthropicMessages,
				body: `{"model":"m1","max_tokens":64,"messages":[{"role":"user","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"data:image/png;base64,` + testPNGBase64 + `"}}]}]}`,
				code: CodeUnsupported,
			},
			{
				name: "anthropic data url source url",
				id:   AnthropicMessages,
				body: `{"model":"m1","max_tokens":64,"messages":[{"role":"user","content":[{"type":"image","source":{"type":"url","url":"data:image/png;base64,` + testPNGBase64 + `"}}]}]}`,
				code: CodeUnsupported,
			},
			{
				name:   "anthropic mime mismatch canonicalizes",
				id:     AnthropicMessages,
				body:   `{"model":"m1","max_tokens":64,"messages":[{"role":"user","content":[{"type":"image","source":{"type":"base64","media_type":"image/jpeg","data":"` + testPNGBase64 + `"}}]}]}`,
				images: 1,
			},
			{
				name:   "anthropic cache control",
				id:     AnthropicMessages,
				body:   `{"model":"m1","max_tokens":64,"messages":[{"role":"user","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + testPNGBase64 + `"},"cache_control":{"type":"ephemeral"}}]}]}`,
				images: 1,
			},
			{
				name: "anthropic missing source",
				id:   AnthropicMessages,
				body: `{"model":"m1","max_tokens":64,"messages":[{"role":"user","content":[{"type":"image"}]}]}`,
				code: CodeInvalidBody,
			},
			{
				name:   "gemini inline data",
				id:     Gemini,
				body:   `{"contents":[{"role":"user","parts":[{"text":"look"},{"inlineData":{"mimeType":"image/webp","data":"` + testWebPBase64 + `"}}]}]}`,
				images: 1,
			},
			{
				name:   "gemini default role and two images",
				id:     Gemini,
				body:   `{"contents":[{"parts":[{"inlineData":{"mimeType":"image/png","data":"` + testPNGBase64 + `"}},{"inlineData":{"mimeType":"image/jpeg","data":"` + testJPEGBase64 + `"}}]}]}`,
				images: 2,
			},
			{
				name: "gemini function args are not media",
				id:   Gemini,
				body: `{"contents":[{"role":"user","parts":[{"functionCall":{"name":"f","args":{"type":"inlineData","inlineData":{"mimeType":"image/png","data":"` + testPNGBase64 + `"}}}}]}]}`,
			},
			{
				name: "gemini function response business data",
				id:   Gemini,
				body: `{"contents":[{"role":"user","parts":[{"functionResponse":{"name":"f","response":{"inlineData":{"mimeType":"image/png","data":"` + testPNGBase64 + `"}}}}]}]}`,
			},
			{
				name: "gemini model image",
				id:   Gemini,
				body: `{"contents":[{"role":"model","parts":[{"inlineData":{"mimeType":"image/png","data":"` + testPNGBase64 + `"}}]}]}`,
				code: CodeUnsupported,
			},
			{
				name: "gemini system image",
				id:   Gemini,
				body: `{"systemInstruction":{"parts":[{"inlineData":{"mimeType":"image/png","data":"` + testPNGBase64 + `"}}]},"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`,
				code: CodeUnsupported,
			},
			{
				name: "gemini file data",
				id:   Gemini,
				body: `{"contents":[{"role":"user","parts":[{"fileData":{"mimeType":"image/png","fileUri":"https://example.com/a.png"}}]}]}`,
				code: CodeUnsupported,
			},
			{
				name: "gemini function response media",
				id:   Gemini,
				body: `{"contents":[{"role":"user","parts":[{"functionResponse":{"name":"f","parts":[{"inlineData":{"mimeType":"image/png","data":"` + testPNGBase64 + `"}}]}}]}]}`,
				code: CodeUnsupported,
			},
			{
				name: "gemini unsupported mime",
				id:   Gemini,
				body: `{"contents":[{"role":"user","parts":[{"inlineData":{"mimeType":"image/gif","data":"R0lGODlh"}}]}]}`,
				code: CodeUnsupported,
			},
			{
				name: "gemini mime mismatch",
				id:   Gemini,
				body: `{"contents":[{"role":"user","parts":[{"inlineData":{"mimeType":"image/png","data":"` + testJPEGBase64 + `"}}]}]}`,
				code: CodeInvalidBody,
			},
			{
				name: "gemini signed image",
				id:   Gemini,
				body: `{"contents":[{"role":"user","parts":[{"inlineData":{"mimeType":"image/png","data":"` + testPNGBase64 + `"},"thoughtSignature":"sig"}]}]}`,
				code: CodeUnsupported,
			},
			{
				name: "gemini data url inline",
				id:   Gemini,
				body: `{"contents":[{"role":"user","parts":[{"inlineData":{"mimeType":"image/png","data":"data:image/png;base64,` + testPNGBase64 + `"}}]}]}`,
				code: CodeUnsupported,
			},
			{
				name: "gemini missing inline data",
				id:   Gemini,
				body: `{"contents":[{"role":"user","parts":[{"inlineData":{"mimeType":"image/png"}}]}]}`,
				code: CodeInvalidBody,
			},
			{
				name: "gemini inline extra field",
				id:   Gemini,
				body: `{"contents":[{"role":"user","parts":[{"inlineData":{"mimeType":"image/png","data":"` + testPNGBase64 + `","displayName":"x"}}]}]}`,
				code: CodeUnsupported,
			},
			{
				name: "ollama images",
				id:   Ollama,
				body: `{"model":"m1","messages":[{"role":"user","content":"x","images":["` + testPNGBase64 + `"]}]}`,
				code: CodeUnsupported,
			},
			{
				name: "ollama assistant images",
				id:   Ollama,
				body: `{"model":"m1","messages":[{"role":"assistant","content":"","images":["` + testPNGBase64 + `"]}]}`,
				code: CodeUnsupported,
			},
			{
				name: "ollama empty images",
				id:   Ollama,
				body: `{"model":"m1","messages":[{"role":"user","content":"x","images":[]}]}`,
			},
			{
				name: "ollama images not array",
				id:   Ollama,
				body: `{"model":"m1","messages":[{"role":"user","content":"x","images":"` + testPNGBase64 + `"}]}`,
				code: CodeInvalidBody,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				summary, err := InspectRequestMedia(tc.id, []byte(tc.body))
				if tc.code != "" {
					if err == nil {
						t.Fatalf("expected %s, got summary %+v", tc.code, summary)
					}
					assertProtocolCode(t, err, tc.code)
					return
				}
				if err != nil {
					t.Fatalf("inspect: %v", err)
				}
				if summary.Images != tc.images {
					t.Fatalf("images = %d, want %d", summary.Images, tc.images)
				}
			})
		}

		if _, err := InspectRequestMedia(ID("unknown"), []byte(`{}`)); err == nil {
			t.Fatal("unknown protocol accepted")
		} else {
			assertProtocolCode(t, err, CodeUnknownProtocol)
		}
		if _, err := InspectRequestMedia(OpenAIChat, []byte(`[]`)); err == nil {
			t.Fatal("non-object request accepted")
		} else {
			assertProtocolCode(t, err, CodeInvalidBody)
		}
		if _, err := InspectRequestMedia(OpenAIChat, []byte(`{"messages":`)); err == nil {
			t.Fatal("invalid JSON accepted")
		} else {
			assertProtocolCode(t, err, CodeInvalidJSON)
		}
		if _, err := InspectRequestMedia(OpenAIChat, []byte(strings.Repeat(" ", maxRequestBytes+1))); err == nil {
			t.Fatal("oversize body accepted")
		} else {
			assertProtocolCode(t, err, CodeTooLarge)
		}
	})

	t.Run("codec rejects explicit empty detail", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			id   ID
			body string
			code string
		}{
			{
				name: "chat image",
				id:   OpenAIChat,
				body: `{"model":"m1","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"https://example.com/a.png","detail":""}}]}]}`,
				code: CodeUnsupported,
			},
			{
				name: "responses image",
				id:   OpenAIResponses,
				body: `{"model":"m1","input":[{"role":"user","content":[{"type":"input_image","image_url":"https://example.com/a.png","detail":""}]}]}`,
				code: CodeInvalidBody,
			},
			{
				name: "responses document",
				id:   OpenAIResponses,
				body: `{"model":"m1","input":[{"role":"user","content":[{"type":"input_file","file_data":"data:application/pdf;base64,JVBERi0xLjc=","detail":""}]}]}`,
				code: CodeUnsupported,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				_, _, err := DecodeRequest(tc.id, []byte(tc.body), RequestOptions{Strict: true})
				assertProtocolCode(t, err, tc.code)
			})
		}
	})

	t.Run("errors carry no values", func(t *testing.T) {
		const sentinel = "sentinel-token-9f4a"
		url := "https://example.com/a.png?token=" + sentinel + "#frag"
		for name, err := range map[string]error{
			"validate": ValidateImagePart(Part{Kind: PartImage, URL: url}),
			"inspect": func() error {
				_, err := InspectRequestMedia(OpenAIChat, []byte(
					`{"model":"m1","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"`+url+`"}}]}]}`))
				return err
			}(),
		} {
			if err == nil {
				t.Fatalf("%s: error expected", name)
			}
			if text := err.Error(); strings.Contains(text, sentinel) || strings.Contains(text, "example.com") {
				t.Fatalf("%s: error leaks a value: %q", name, text)
			}
		}
		if out := fmt.Sprintf("%+v", MediaSummary{Images: 2}); out != "{Images:2 Documents:0 Audio:0 Video:0}" {
			t.Fatalf("summary carries unexpected fields: %s", out)
		}
	})
}

func TestMediaEncodedBudget(t *testing.T) {
	opts := RequestOptions{}
	tiny := &Request{
		Model:    "m1",
		Messages: []Message{{Role: RoleUser, Parts: []Part{{Kind: PartText, Text: "a"}}}},
	}
	tinyBody, _, err := EncodeRequest(OpenAIChat, tiny, opts)
	if err != nil {
		t.Fatalf("encode tiny: %v", err)
	}
	overhead := len(tinyBody) - 1

	atLimit := &Request{
		Model:    "m1",
		Messages: []Message{{Role: RoleUser, Parts: []Part{{Kind: PartText, Text: strings.Repeat("a", maxRequestBytes-overhead)}}}},
	}
	out, _, err := EncodeRequest(OpenAIChat, atLimit, opts)
	if err != nil {
		t.Fatalf("encode at limit: %v", err)
	}
	if len(out) != maxRequestBytes {
		t.Fatalf("encoded size = %d, want %d", len(out), maxRequestBytes)
	}

	overLimit := &Request{
		Model:    "m1",
		Messages: []Message{{Role: RoleUser, Parts: []Part{{Kind: PartText, Text: strings.Repeat("a", maxRequestBytes-overhead+1)}}}},
	}
	if out, _, err := EncodeRequest(OpenAIChat, overLimit, opts); err == nil {
		t.Fatalf("encode over limit produced %d bytes", len(out))
	} else {
		assertProtocolCode(t, err, CodeTooLarge)
	}

	// U+2028 is three bytes in the ingress body but six bytes when a JSON
	// encoder escapes it, so a legal input converts past the limit.
	const prefix = `{"model":"m1","messages":[{"role":"user","content":"`
	const suffix = `"}]}`
	count := (maxRequestBytes - len(prefix) - len(suffix) - 64) / 3
	body := prefix + strings.Repeat("\u2028", count) + suffix
	if len(body) >= maxRequestBytes {
		t.Fatalf("expanding fixture is %d bytes, want below %d", len(body), maxRequestBytes)
	}
	result, err := ConvertRequest(OpenAIChat, AnthropicMessages, []byte(body), RequestOptions{DefaultMaxTokens: 64})
	if err == nil {
		t.Fatalf("expanded conversion produced %d bytes", len(result.Body))
	}
	assertProtocolCode(t, err, CodeTooLarge)
	if len(result.Body) != 0 {
		t.Fatalf("failed conversion returned a body of %d bytes", len(result.Body))
	}

	// A near-limit ASCII request is unchanged by same-protocol conversion.
	ascii := prefix + strings.Repeat("a", maxRequestBytes-len(prefix)-len(suffix)-64) + suffix
	same, err := ConvertRequest(OpenAIChat, OpenAIChat, []byte(ascii), opts)
	if err != nil {
		t.Fatalf("same-protocol conversion rejected: %v", err)
	}
	if len(same.Body) > maxRequestBytes {
		t.Fatalf("same-protocol body = %d bytes", len(same.Body))
	}

	// Numbers keep their source text and Chat tool arguments stay byte for byte.
	plain := `{"model":"m1","temperature":0.70,"messages":[
	 {"role":"user","content":"hi"},
	 {"role":"assistant","tool_calls":[{"id":"c","type":"function","function":{"name":"f","arguments":"{\"a\":1}"}}]},
	 {"role":"user","content":"go"}]}`
	converted, err := ConvertRequest(OpenAIChat, OpenAIChat, []byte(plain), opts)
	if err != nil {
		t.Fatalf("plain conversion: %v", err)
	}
	if !strings.Contains(string(converted.Body), `"temperature":0.70`) {
		t.Fatalf("number text changed: %s", converted.Body)
	}
	if !strings.Contains(string(converted.Body), `"arguments":"{\"a\":1}"`) {
		t.Fatalf("tool arguments changed: %s", converted.Body)
	}
}
