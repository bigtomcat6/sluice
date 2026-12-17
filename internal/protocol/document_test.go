package protocol

import (
	"encoding/base64"
	"fmt"
	"strings"
	"testing"
)

func documentTestPDF() string {
	return base64.StdEncoding.EncodeToString([]byte("%PDF-1.7"))
}

func documentTestDataURL(mediaType, data string) string {
	return "data:" + mediaType + ";base64," + data
}

func documentTestBool(v bool) *bool { return &v }

func TestMediaDocumentSources(t *testing.T) {
	pdf := documentTestPDF()
	text := "plain document text"
	textBase64 := base64.StdEncoding.EncodeToString([]byte(text))
	docx := base64.StdEncoding.EncodeToString([]byte("PK\x03\x04synthetic"))

	t.Run("validate", func(t *testing.T) {
		valid := []struct {
			name string
			part Part
		}{
			{"pdf inline", Part{Kind: PartDocument, Document: &DocumentInput{
				MediaType: documentPDF, Data: pdf, Filename: "report.pdf", Detail: "high",
				CitationsEnabled: documentTestBool(false),
			}}},
			{"pdf url", Part{Kind: PartDocument, Document: &DocumentInput{
				URL: "https://example.com/report.pdf?token=a%2Fb", Filename: "report.pdf",
				Title: "Report", Context: "Quarterly", Detail: "auto",
			}}},
			{"text plain", Part{Kind: PartDocument, Document: &DocumentInput{
				MediaType: documentText, Data: text, Title: "Notes",
			}}},
			{"text starting with data", Part{Kind: PartDocument, Document: &DocumentInput{
				MediaType: documentText, Data: "data: not a data URL",
			}}},
			{"non-pdf inline", Part{Kind: PartDocument, Document: &DocumentInput{
				MediaType: "application/vnd.openxmlformats-officedocument.wordprocessingml.document",
				Data:      docx, Filename: "notes.docx",
			}}},
			{"citations omitted", Part{Kind: PartDocument, Document: &DocumentInput{
				MediaType: documentPDF, Data: pdf,
			}}},
			{"citations false", Part{Kind: PartDocument, Document: &DocumentInput{
				MediaType: documentPDF, Data: pdf, CitationsEnabled: documentTestBool(false),
			}}},
			{"citations true inline pdf", Part{Kind: PartDocument, Document: &DocumentInput{
				MediaType: documentPDF, Data: pdf, CitationsEnabled: documentTestBool(true),
			}}},
			{"citations true inline text", Part{Kind: PartDocument, Document: &DocumentInput{
				MediaType: documentText, Data: text, CitationsEnabled: documentTestBool(true),
			}}},
			{"citations false inline text", Part{Kind: PartDocument, Document: &DocumentInput{
				MediaType: documentText, Data: text, CitationsEnabled: documentTestBool(false),
			}}},
			{"url detail without media type", Part{Kind: PartDocument, Document: &DocumentInput{
				URL: "https://example.com/report", Detail: "low",
			}}},
		}
		for _, tc := range valid {
			t.Run(tc.name, func(t *testing.T) {
				if err := ValidateDocumentPart(tc.part); err != nil {
					t.Fatalf("valid document rejected: %v", err)
				}
			})
		}

		validText := Part{Kind: PartDocument, Document: &DocumentInput{MediaType: documentText, Data: text}}
		if err := ValidateDocumentPart(validText); err != nil {
			t.Fatalf("valid text document rejected: %v", err)
		}
		if validText.Document.Data != text {
			t.Fatalf("text document data changed: %q", validText.Document.Data)
		}

		decoded, err := documentPartFromWireSource(documentTestDataURL(documentText, textBase64), "notes.txt", "", false)
		if err != nil {
			t.Fatalf("text data URL rejected: %v", err)
		}
		if decoded.MediaType != documentText || decoded.Data != text || decoded.Filename != "notes.txt" {
			t.Fatalf("text data URL did not become raw text: %+v", decoded)
		}
		decoded, err = documentPartFromWireSource(pdf, "report.pdf", "", true)
		if err != nil {
			t.Fatalf("bare PDF rejected: %v", err)
		}
		if decoded.MediaType != documentPDF || decoded.Data != pdf {
			t.Fatalf("bare PDF changed: %+v", decoded)
		}
		if _, err := documentPartFromWireSource(pdf, "report.pdf", "", false); err == nil {
			t.Fatal("bare PDF accepted where a data URL is required")
		}

		invalid := []struct {
			name string
			part Part
			code string
		}{
			{"wrong kind", Part{Kind: PartText, Document: &DocumentInput{MediaType: documentPDF, Data: pdf}}, CodeInvalidBody},
			{"nil document", Part{Kind: PartDocument}, CodeInvalidBody},
			{"outer source", Part{Kind: PartDocument, URL: "https://example.com/a.pdf", Document: &DocumentInput{MediaType: documentPDF, Data: pdf}}, CodeUnsupported},
			{"outer detail", Part{Kind: PartDocument, Detail: "high", Document: &DocumentInput{MediaType: documentPDF, Data: pdf}}, CodeUnsupported},
			{"both sources", Part{Kind: PartDocument, Document: &DocumentInput{URL: "https://example.com/a.pdf", MediaType: documentPDF, Data: pdf}}, CodeInvalidBody},
			{"no source", Part{Kind: PartDocument, Document: &DocumentInput{}}, CodeInvalidBody},
			{"data without media", Part{Kind: PartDocument, Document: &DocumentInput{Data: pdf}}, CodeInvalidBody},
			{"media without data", Part{Kind: PartDocument, Document: &DocumentInput{MediaType: documentPDF}}, CodeInvalidBody},
			{"data url in data", Part{Kind: PartDocument, Document: &DocumentInput{MediaType: documentPDF, Data: documentTestDataURL(documentPDF, pdf)}}, CodeUnsupported},
			{"text null byte", Part{Kind: PartDocument, Document: &DocumentInput{MediaType: documentText, Data: "a\x00b"}}, CodeInvalidBody},
			{"data url in url", Part{Kind: PartDocument, Document: &DocumentInput{URL: documentTestDataURL(documentPDF, pdf)}}, CodeUnsupported},
			{"empty media type", Part{Kind: PartDocument, Document: &DocumentInput{MediaType: "", Data: pdf}}, CodeInvalidBody},
			{"malformed media type", Part{Kind: PartDocument, Document: &DocumentInput{MediaType: "application", Data: pdf}}, CodeInvalidBody},
			{"media type parameter", Part{Kind: PartDocument, Document: &DocumentInput{MediaType: "application/pdf; charset=utf-8", Data: pdf}}, CodeInvalidBody},
			{"uppercase media type", Part{Kind: PartDocument, Document: &DocumentInput{MediaType: "application/PDF", Data: pdf}}, CodeInvalidBody},
			{"image media type", Part{Kind: PartDocument, Document: &DocumentInput{MediaType: "image/png", Data: pdf}}, CodeUnsupported},
			{"audio media type", Part{Kind: PartDocument, Document: &DocumentInput{MediaType: "audio/mpeg", Data: pdf}}, CodeUnsupported},
			{"video media type", Part{Kind: PartDocument, Document: &DocumentInput{MediaType: "video/mp4", Data: pdf}}, CodeUnsupported},
			{"pdf signature mismatch", Part{Kind: PartDocument, Document: &DocumentInput{MediaType: documentPDF, Data: docx}}, CodeInvalidBody},
			{"unpadded base64", Part{Kind: PartDocument, Document: &DocumentInput{MediaType: documentPDF, Data: strings.TrimRight(pdf, "=")}}, CodeInvalidBody},
			{"newline base64", Part{Kind: PartDocument, Document: &DocumentInput{MediaType: documentPDF, Data: strings.Replace(pdf, "J", "J\n", 1)}}, CodeInvalidBody},
			{"text url detail", Part{Kind: PartDocument, Document: &DocumentInput{MediaType: documentText, Data: text, Detail: "high"}}, CodeUnsupported},
			{"invalid detail", Part{Kind: PartDocument, Document: &DocumentInput{MediaType: documentPDF, Data: pdf, Detail: "original"}}, CodeUnsupported},
			{"citations true url", Part{Kind: PartDocument, Document: &DocumentInput{URL: "https://example.com/a.pdf", CitationsEnabled: documentTestBool(true)}}, CodeUnsupported},
			{"filename control", Part{Kind: PartDocument, Document: &DocumentInput{MediaType: documentPDF, Data: pdf, Filename: "a\nb.pdf"}}, CodeInvalidBody},
			{"title null byte", Part{Kind: PartDocument, Document: &DocumentInput{MediaType: documentPDF, Data: pdf, Title: "a\x00b"}}, CodeInvalidBody},
			{"context null byte", Part{Kind: PartDocument, Document: &DocumentInput{MediaType: documentPDF, Data: pdf, Context: "a\x00b"}}, CodeInvalidBody},
			{"http url", Part{Kind: PartDocument, Document: &DocumentInput{URL: "http://example.com/a.pdf"}}, CodeUnsupported},
			{"file url", Part{Kind: PartDocument, Document: &DocumentInput{URL: "file:///tmp/a.pdf"}}, CodeUnsupported},
			{"gs url", Part{Kind: PartDocument, Document: &DocumentInput{URL: "gs://bucket/a.pdf"}}, CodeUnsupported},
			{"relative url", Part{Kind: PartDocument, Document: &DocumentInput{URL: "files/a.pdf"}}, CodeInvalidBody},
			{"userinfo", Part{Kind: PartDocument, Document: &DocumentInput{URL: "https://user:pass@example.com/a.pdf"}}, CodeInvalidBody},
			{"fragment", Part{Kind: PartDocument, Document: &DocumentInput{URL: "https://example.com/a.pdf#frag"}}, CodeInvalidBody},
			{"openai files url", Part{Kind: PartDocument, Document: &DocumentInput{URL: "https://api.openai.com/v1/files/file-abc/content"}}, CodeUnsupported},
			{"openai encoded files url", Part{Kind: PartDocument, Document: &DocumentInput{URL: "https://api.openai.com/v1/%66iles/file-abc/content"}}, CodeUnsupported},
			{"openai encoded slash document url", Part{Kind: PartDocument, Document: &DocumentInput{URL: "https://api.openai.com/v1/files%2Ffile-abc/content"}}, CodeUnsupported},
			{"openai dot segments document url", Part{Kind: PartDocument, Document: &DocumentInput{URL: "https://api.openai.com/v1/other/../files/file-abc/content"}}, CodeUnsupported},
			{"anthropic files url", Part{Kind: PartDocument, Document: &DocumentInput{URL: "https://api.anthropic.com/v1/files/file-abc/content"}}, CodeUnsupported},
			{"anthropic encoded files url", Part{Kind: PartDocument, Document: &DocumentInput{URL: "https://api.anthropic.com/v1/%66iles/file-abc/content"}}, CodeUnsupported},
			{"gemini files url", Part{Kind: PartDocument, Document: &DocumentInput{URL: "https://generativelanguage.googleapis.com/v1beta/files/abc"}}, CodeUnsupported},
			{"gemini encoded files url", Part{Kind: PartDocument, Document: &DocumentInput{URL: "https://generativelanguage.googleapis.com/v1beta/%66iles/abc"}}, CodeUnsupported},
		}
		for _, tc := range invalid {
			t.Run(tc.name, func(t *testing.T) {
				assertProtocolCode(t, ValidateDocumentPart(tc.part), tc.code)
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
				if summary.Images != 0 || summary.Documents != 0 {
					t.Fatalf("text request counted %+v", summary)
				}
			})
		}

		chatPDF := documentTestDataURL(documentPDF, pdf)
		cases := []struct {
			name      string
			id        ID
			body      string
			images    int
			documents int
			code      string
		}{
			{
				name:      "chat data url pdf",
				id:        OpenAIChat,
				body:      `{"model":"m1","messages":[{"role":"user","content":[{"type":"text","text":"read"},{"type":"file","file":{"file_data":"` + chatPDF + `","filename":"a.pdf"}}]}]}`,
				documents: 1,
			},
			{
				name:      "chat bare base64 pdf",
				id:        OpenAIChat,
				body:      `{"model":"m1","messages":[{"role":"user","content":[{"type":"file","file":{"file_data":"` + pdf + `"}}]}]}`,
				documents: 1,
			},
			{
				name:      "chat image and document",
				id:        OpenAIChat,
				body:      `{"model":"m1","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"https://example.com/a.png"}},{"type":"file","file":{"file_data":"` + chatPDF + `"}}]}]}`,
				images:    1,
				documents: 1,
			},
			{
				// file_id is outside the Chat file vocabulary, so the boundary
				// strips it and the part then lacks its inline source. It stays
				// a hard refusal, now typed invalid rather than unsupported.
				name: "chat file id",
				id:   OpenAIChat,
				body: `{"model":"m1","messages":[{"role":"user","content":[{"type":"file","file":{"file_id":"file-abc"}}]}]}`,
				code: CodeInvalidBody,
			},
			{
				// file_url is outside the Chat file vocabulary, so the boundary
				// strips it and the part then lacks its inline source.
				name: "chat file url",
				id:   OpenAIChat,
				body: `{"model":"m1","messages":[{"role":"user","content":[{"type":"file","file":{"file_url":"https://example.com/a.pdf"}}]}]}`,
				code: CodeInvalidBody,
			},
			{
				name: "chat non-pdf file",
				id:   OpenAIChat,
				body: `{"model":"m1","messages":[{"role":"user","content":[{"type":"file","file":{"file_data":"` + documentTestDataURL("text/markdown", textBase64) + `","filename":"a.md"}}]}]}`,
				code: CodeUnsupported,
			},
			{
				name: "chat assistant file",
				id:   OpenAIChat,
				body: `{"model":"m1","messages":[{"role":"assistant","content":[{"type":"file","file":{"file_data":"` + pdf + `"}}]}]}`,
				code: CodeUnsupported,
			},
			{
				name: "chat tool file",
				id:   OpenAIChat,
				body: `{"model":"m1","messages":[{"role":"tool","tool_call_id":"c","content":[{"type":"file","file":{"file_data":"` + pdf + `"}}]}]}`,
				code: CodeUnsupported,
			},
			{
				name: "chat file missing data",
				id:   OpenAIChat,
				body: `{"model":"m1","messages":[{"role":"user","content":[{"type":"file","file":{"filename":"a.pdf"}}]}]}`,
				code: CodeInvalidBody,
			},
			{
				name: "chat file null data",
				id:   OpenAIChat,
				body: `{"model":"m1","messages":[{"role":"user","content":[{"type":"file","file":{"file_data":null,"filename":"a.pdf"}}]}]}`,
				code: CodeUnsupported,
			},
			{
				name: "chat file null filename",
				id:   OpenAIChat,
				body: `{"model":"m1","messages":[{"role":"user","content":[{"type":"file","file":{"file_data":"` + pdf + `","filename":null}}]}]}`,
				code: CodeUnsupported,
			},
			{
				name: "chat file empty filename",
				id:   OpenAIChat,
				body: `{"model":"m1","messages":[{"role":"user","content":[{"type":"file","file":{"file_data":"` + pdf + `","filename":""}}]}]}`,
				code: CodeInvalidBody,
			},
			{
				// An unknown sibling of the Chat file object is stripped and
				// reported; the inline PDF itself stays valid.
				name:      "chat file detail",
				id:        OpenAIChat,
				body:      `{"model":"m1","messages":[{"role":"user","content":[{"type":"file","file":{"file_data":"` + pdf + `","detail":"high"}}]}]}`,
				documents: 1,
			},
			{
				name:      "responses inline pdf",
				id:        OpenAIResponses,
				body:      `{"model":"m1","input":[{"type":"message","role":"user","content":[{"type":"input_file","file_data":"` + chatPDF + `","filename":"a.pdf","detail":"high"},{"type":"input_text","text":"read"}]}]}`,
				documents: 1,
			},
			{
				name:      "responses file url",
				id:        OpenAIResponses,
				body:      `{"model":"m1","input":[{"role":"user","content":[{"type":"input_file","file_url":"https://example.com/a.pdf?x=1","filename":"a.pdf","detail":"low"}]}]}`,
				documents: 1,
			},
			{
				name:      "responses non-pdf inline",
				id:        OpenAIResponses,
				body:      `{"model":"m1","input":[{"role":"user","content":[{"type":"input_file","file_data":"` + documentTestDataURL("text/markdown", textBase64) + `","filename":"a.md"}]}]}`,
				documents: 1,
			},
			{
				name:      "responses text inline",
				id:        OpenAIResponses,
				body:      `{"model":"m1","input":[{"role":"user","content":[{"type":"input_file","file_data":"` + documentTestDataURL(documentText, textBase64) + `","filename":"a.txt"}]}]}`,
				documents: 1,
			},
			{
				name: "responses file id",
				id:   OpenAIResponses,
				body: `{"model":"m1","input":[{"type":"message","role":"user","content":[{"type":"input_file","file_id":"file-abc"}]}]}`,
				code: CodeUnsupported,
			},
			{
				name: "responses both sources",
				id:   OpenAIResponses,
				body: `{"model":"m1","input":[{"type":"message","role":"user","content":[{"type":"input_file","file_data":"` + chatPDF + `","file_url":"https://example.com/a.pdf"}]}]}`,
				code: CodeInvalidBody,
			},
			{
				name: "responses missing source",
				id:   OpenAIResponses,
				body: `{"model":"m1","input":[{"type":"message","role":"user","content":[{"type":"input_file","filename":"a.pdf"}]}]}`,
				code: CodeInvalidBody,
			},
			{
				name: "responses bare file data",
				id:   OpenAIResponses,
				body: `{"model":"m1","input":[{"type":"message","role":"user","content":[{"type":"input_file","file_data":"` + pdf + `","filename":"a.pdf"}]}]}`,
				code: CodeInvalidBody,
			},
			{
				name: "responses non-pdf detail",
				id:   OpenAIResponses,
				body: `{"model":"m1","input":[{"role":"user","content":[{"type":"input_file","file_data":"` + documentTestDataURL("text/markdown", textBase64) + `","filename":"a.md","detail":"high"}]}]}`,
				code: CodeUnsupported,
			},
			{
				name: "responses provider file url",
				id:   OpenAIResponses,
				body: `{"model":"m1","input":[{"role":"user","content":[{"type":"input_file","file_url":"https://api.openai.com/v1/files/file-abc/content"}]}]}`,
				code: CodeUnsupported,
			},
			{
				name: "responses top-level input file",
				id:   OpenAIResponses,
				body: `{"model":"m1","input":[{"type":"input_file","file_data":"` + chatPDF + `"}]}`,
				code: CodeUnsupported,
			},
			{
				name: "responses assistant input file",
				id:   OpenAIResponses,
				body: `{"model":"m1","input":[{"type":"message","role":"assistant","content":[{"type":"input_file","file_data":"` + chatPDF + `"}]}]}`,
				code: CodeUnsupported,
			},
			{
				name: "responses tool output file",
				id:   OpenAIResponses,
				body: `{"model":"m1","input":[{"type":"function_call_output","call_id":"c","output":[{"type":"input_file","file_data":"` + chatPDF + `"}]}]}`,
				code: CodeUnsupported,
			},
			{
				name:      "anthropic base64 pdf",
				id:        AnthropicMessages,
				body:      `{"model":"m1","max_tokens":64,"messages":[{"role":"user","content":[{"type":"document","source":{"type":"base64","media_type":"application/pdf","data":"` + pdf + `"},"title":"Doc","context":"Notes"}]}]}`,
				documents: 1,
			},
			{
				name:      "anthropic url pdf",
				id:        AnthropicMessages,
				body:      `{"model":"m1","max_tokens":64,"messages":[{"role":"user","content":[{"type":"document","source":{"type":"url","url":"https://example.com/a.pdf?token=a%2Fb"}}]}]}`,
				documents: 1,
			},
			{
				name:      "anthropic text document",
				id:        AnthropicMessages,
				body:      `{"model":"m1","max_tokens":64,"messages":[{"role":"user","content":[{"type":"document","source":{"type":"text","media_type":"text/plain","data":"` + text + `"},"title":"Notes"}]}]}`,
				documents: 1,
			},
			{
				name:      "anthropic citations false",
				id:        AnthropicMessages,
				body:      `{"model":"m1","max_tokens":64,"messages":[{"role":"user","content":[{"type":"document","source":{"type":"base64","media_type":"application/pdf","data":"` + pdf + `"},"citations":{"enabled":false}}]}]}`,
				documents: 1,
			},
			{
				name:      "anthropic citations true",
				id:        AnthropicMessages,
				body:      `{"model":"m1","max_tokens":64,"messages":[{"role":"user","content":[{"type":"document","source":{"type":"base64","media_type":"application/pdf","data":"` + pdf + `"},"citations":{"enabled":true}}]}]}`,
				documents: 1,
			},
			{
				name: "anthropic citations empty",
				id:   AnthropicMessages,
				body: `{"model":"m1","max_tokens":64,"messages":[{"role":"user","content":[{"type":"document","source":{"type":"base64","media_type":"application/pdf","data":"` + pdf + `"},"citations":{}}]}]}`,
				code: CodeInvalidBody,
			},
			{
				// citations.mode is an unknown sibling of the known citations
				// object: the boundary strips it and explicit enabled=false
				// still decodes as one document.
				name:      "anthropic citations unknown field",
				id:        AnthropicMessages,
				body:      `{"model":"m1","max_tokens":64,"messages":[{"role":"user","content":[{"type":"document","source":{"type":"base64","media_type":"application/pdf","data":"` + pdf + `"},"citations":{"enabled":false,"mode":"x"}}]}]}`,
				documents: 1,
			},
			{
				name: "anthropic citations null",
				id:   AnthropicMessages,
				body: `{"model":"m1","max_tokens":64,"messages":[{"role":"user","content":[{"type":"document","source":{"type":"base64","media_type":"application/pdf","data":"` + pdf + `"},"citations":null}]}]}`,
				code: CodeUnsupported,
			},
			{
				name: "anthropic file source",
				id:   AnthropicMessages,
				body: `{"model":"m1","max_tokens":64,"messages":[{"role":"user","content":[{"type":"document","source":{"type":"file","file_id":"file-abc"}}]}]}`,
				code: CodeUnsupported,
			},
			{
				name: "anthropic container upload",
				id:   AnthropicMessages,
				body: `{"model":"m1","max_tokens":64,"messages":[{"role":"user","content":[{"type":"document","source":{"type":"container_upload","file_id":"file-abc"}}]}]}`,
				code: CodeUnsupported,
			},
			{
				name: "anthropic base64 text",
				id:   AnthropicMessages,
				body: `{"model":"m1","max_tokens":64,"messages":[{"role":"user","content":[{"type":"document","source":{"type":"base64","media_type":"text/plain","data":"` + textBase64 + `"}}]}]}`,
				code: CodeUnsupported,
			},
			{
				name: "anthropic text pdf",
				id:   AnthropicMessages,
				body: `{"model":"m1","max_tokens":64,"messages":[{"role":"user","content":[{"type":"document","source":{"type":"text","media_type":"application/pdf","data":"` + pdf + `"}}]}]}`,
				code: CodeUnsupported,
			},
			{
				name: "anthropic url data",
				id:   AnthropicMessages,
				body: `{"model":"m1","max_tokens":64,"messages":[{"role":"user","content":[{"type":"document","source":{"type":"url","url":"` + chatPDF + `"}}]}]}`,
				code: CodeUnsupported,
			},
			{
				name: "anthropic assistant document",
				id:   AnthropicMessages,
				body: `{"model":"m1","max_tokens":64,"messages":[{"role":"assistant","content":[{"type":"document","source":{"type":"base64","media_type":"application/pdf","data":"` + pdf + `"}}]}]}`,
				code: CodeUnsupported,
			},
			{
				name: "anthropic system document",
				id:   AnthropicMessages,
				body: `{"model":"m1","max_tokens":64,"system":[{"type":"document","source":{"type":"base64","media_type":"application/pdf","data":"` + pdf + `"}}],"messages":[{"role":"user","content":"hi"}]}`,
				code: CodeUnsupported,
			},
			{
				name: "anthropic tool result document",
				id:   AnthropicMessages,
				body: `{"model":"m1","max_tokens":64,"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"c","content":[{"type":"document","source":{"type":"text","media_type":"text/plain","data":"x"}}]}]}]}`,
				code: CodeUnsupported,
			},
			{
				name:      "anthropic cache control",
				id:        AnthropicMessages,
				body:      `{"model":"m1","max_tokens":64,"messages":[{"role":"user","content":[{"type":"document","source":{"type":"base64","media_type":"application/pdf","data":"` + pdf + `"},"cache_control":{"type":"ephemeral"}}]}]}`,
				documents: 1,
			},
			{
				name: "anthropic title null",
				id:   AnthropicMessages,
				body: `{"model":"m1","max_tokens":64,"messages":[{"role":"user","content":[{"type":"document","source":{"type":"base64","media_type":"application/pdf","data":"` + pdf + `"},"title":null}]}]}`,
				code: CodeUnsupported,
			},
			{
				name:      "gemini inline pdf",
				id:        Gemini,
				body:      `{"contents":[{"role":"user","parts":[{"inlineData":{"mimeType":"application/pdf","data":"` + pdf + `"}}]}]}`,
				documents: 1,
			},
			{
				name:   "gemini image still image",
				id:     Gemini,
				body:   `{"contents":[{"role":"user","parts":[{"inlineData":{"mimeType":"image/png","data":"` + testPNGBase64 + `"}}]}]}`,
				images: 1,
			},
			{
				name: "gemini model pdf",
				id:   Gemini,
				body: `{"contents":[{"role":"model","parts":[{"inlineData":{"mimeType":"application/pdf","data":"` + pdf + `"}}]}]}`,
				code: CodeUnsupported,
			},
			{
				name: "gemini system pdf",
				id:   Gemini,
				body: `{"systemInstruction":{"parts":[{"inlineData":{"mimeType":"application/pdf","data":"` + pdf + `"}}]},"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`,
				code: CodeUnsupported,
			},
			{
				name: "gemini function response pdf",
				id:   Gemini,
				body: `{"contents":[{"role":"user","parts":[{"functionResponse":{"name":"f","parts":[{"inlineData":{"mimeType":"application/pdf","data":"` + pdf + `"}}]}}]}]}`,
				code: CodeUnsupported,
			},
			{
				name: "gemini file data pdf",
				id:   Gemini,
				body: `{"contents":[{"role":"user","parts":[{"fileData":{"mimeType":"application/pdf","fileUri":"https://example.com/a.pdf"}}]}]}`,
				code: CodeUnsupported,
			},
			{
				name: "gemini pdf data url",
				id:   Gemini,
				body: `{"contents":[{"role":"user","parts":[{"inlineData":{"mimeType":"application/pdf","data":"` + chatPDF + `"}}]}]}`,
				code: CodeUnsupported,
			},
			{
				name: "business document keys are not media",
				id:   OpenAIChat,
				body: `{"model":"m1","messages":[
				 {"role":"assistant","tool_calls":[{"id":"c","type":"function","function":{"name":"f","arguments":"{\"type\":\"file\",\"file\":{\"file_data\":\"` + pdf + `\"}}"}}]},
				 {"role":"tool","tool_call_id":"c","content":"{\"type\":\"document\",\"source\":{\"type\":\"base64\",\"media_type\":\"application/pdf\",\"data\":\"` + pdf + `\"}}"},
				 {"role":"user","content":"ok"}]}`,
			},
			{
				name: "responses business document keys are not media",
				id:   OpenAIResponses,
				body: `{"model":"m1","input":[
				 {"type":"function_call","call_id":"c","name":"f","arguments":"{\"type\":\"input_file\",\"file_data\":\"` + pdf + `\"}"},
				 {"type":"function_call_output","call_id":"c","output":"{\"type\":\"input_file\",\"file_id\":\"file-abc\"}"}]}`,
			},
			{
				name: "anthropic business document keys are not media",
				id:   AnthropicMessages,
				body: `{"model":"m1","max_tokens":64,"messages":[
				 {"role":"user","content":[{"type":"tool_use","id":"c","name":"f","input":{"type":"document","source":{"type":"base64","media_type":"application/pdf","data":"` + pdf + `"}}}]},
				 {"role":"user","content":[{"type":"tool_result","tool_use_id":"c","content":"{\"type\":\"document\"}"}]}]}`,
			},
			{
				name: "gemini business document keys are not media",
				id:   Gemini,
				body: `{"contents":[{"role":"user","parts":[{"functionCall":{"name":"f","args":{"type":"inlineData","inlineData":{"mimeType":"application/pdf","data":"` + pdf + `"}}}},{"functionResponse":{"name":"f","response":{"type":"inlineData"}}}]}]}`,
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
				if summary.Images != tc.images || summary.Documents != tc.documents {
					t.Fatalf("summary = %+v, want images=%d documents=%d", summary, tc.images, tc.documents)
				}
			})
		}

		// The direct inspector no longer owns unknown-sibling refusal: the
		// request boundary strips and reports those paths, and these bodies
		// are then accepted with the known document intact.
		requireUnknownStripped(t, OpenAIChat, []byte(
			`{"model":"m1","messages":[{"role":"user","content":[{"type":"file","file":{"file_data":"`+pdf+`","detail":"high"}}]}]}`),
			"/messages/0/content/0/file/detail")
		requireUnknownStripped(t, AnthropicMessages, []byte(
			`{"model":"m1","max_tokens":64,"messages":[{"role":"user","content":[{"type":"document","source":{"type":"base64","media_type":"application/pdf","data":"`+pdf+`"},"citations":{"enabled":false,"mode":"x"}}]}]}`),
			"/messages/0/content/0/citations/mode")

		if _, err := InspectRequestMedia(OpenAIChat, []byte(strings.Repeat(" ", maxRequestBytes+1))); err == nil {
			t.Fatal("oversize body accepted")
		} else {
			assertProtocolCode(t, err, CodeTooLarge)
		}
	})

	t.Run("errors carry no values", func(t *testing.T) {
		const sentinel = "sentinel-document-7c2e"
		url := "https://example.com/a.pdf?token=" + sentinel + "#frag"
		validURL := "https://example.com/a.pdf?token=" + sentinel
		for name, err := range map[string]error{
			"validate": ValidateDocumentPart(Part{Kind: PartDocument, Document: &DocumentInput{URL: url}}),
			"inspect": func() error {
				_, err := InspectRequestMedia(OpenAIResponses, []byte(
					`{"model":"m1","input":[{"role":"user","content":[{"type":"input_file","file_url":"`+url+`"}]}]}`))
				return err
			}(),
			"inspect title": func() error {
				_, err := InspectRequestMedia(AnthropicMessages, []byte(
					`{"model":"m1","max_tokens":64,"messages":[{"role":"user","content":[{"type":"document","source":{"type":"url","url":"`+validURL+`"},"title":"`+sentinel+`","citations":{"enabled":true}}]}]}`))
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
		if out := fmt.Sprintf("%+v", MediaSummary{Images: 1, Documents: 2}); out != "{Images:1 Documents:2 Audio:0 Video:0}" {
			t.Fatalf("summary carries unexpected fields: %s", out)
		}
	})
}
