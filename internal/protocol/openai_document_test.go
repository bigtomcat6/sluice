package protocol

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
)

type openAIChatFileWire struct {
	FileData string `json:"file_data"`
	Filename string `json:"filename"`
}

type openAIChatContentWire struct {
	Type string              `json:"type"`
	Text string              `json:"text"`
	File *openAIChatFileWire `json:"file"`
}

type openAIChatDocumentMessageWire struct {
	Role    string                  `json:"role"`
	Content []openAIChatContentWire `json:"content"`
}

type openAIResponsesFileWire struct {
	Type     string  `json:"type"`
	Text     string  `json:"text"`
	FileData string  `json:"file_data"`
	FileURL  string  `json:"file_url"`
	Filename string  `json:"filename"`
	Detail   *string `json:"detail"`
}

type openAIResponsesDocumentMessageWire struct {
	Type    string                    `json:"type"`
	Role    string                    `json:"role"`
	Content []openAIResponsesFileWire `json:"content"`
}

type openAIResponsesDocumentWire struct {
	Input []openAIResponsesDocumentMessageWire `json:"input"`
	Store *bool                                `json:"store"`
}

func openAIResponsesDocumentRequest(t *testing.T, parts string) *Request {
	t.Helper()
	body := `{"model":"m1","input":[{"type":"message","role":"user","content":` + parts + `}]}`
	req, lossy, err := DecodeRequest(OpenAIResponses, []byte(body), RequestOptions{Strict: true})
	if err != nil {
		t.Fatalf("decode responses documents: %v", err)
	}
	if len(lossy) != 0 {
		t.Fatalf("unexpected losses: %v", lossy)
	}
	return req
}

func openAIResponsesDocumentEncode(t *testing.T, req *Request) (openAIResponsesDocumentWire, []byte) {
	t.Helper()
	out, lossy, err := EncodeRequest(OpenAIResponses, req, RequestOptions{Strict: true})
	if err != nil {
		t.Fatalf("encode responses documents: %v", err)
	}
	if len(lossy) != 0 {
		t.Fatalf("unexpected losses: %v", lossy)
	}
	var wire openAIResponsesDocumentWire
	if err := json.Unmarshal(out, &wire); err != nil {
		t.Fatalf("encoded body is not Responses JSON: %v\n%s", err, out)
	}
	if wire.Store == nil || *wire.Store {
		t.Fatalf("document request is not explicitly stateless: %s", out)
	}
	return wire, out
}

func TestMediaOpenAIDocument(t *testing.T) { mediaOpenAIDocument(t) }

// TestMediaDocumentOpenAI is the TestMediaDocument* entry point for the same
// OpenAI native-document cases; both names are kept so targeted document runs
// and the plan's OpenAI-specific name select the same coverage.
func TestMediaDocumentOpenAI(t *testing.T) { mediaOpenAIDocument(t) }

func mediaOpenAIDocument(t *testing.T) {
	pdf := documentTestPDF()
	pdfURL := documentTestDataURL(documentPDF, pdf)
	docx := base64.StdEncoding.EncodeToString([]byte("PK\x03\x04synthetic-docx"))
	docxURL := documentTestDataURL("application/vnd.openxmlformats-officedocument.wordprocessingml.document", docx)
	markdownURL := documentTestDataURL("text/markdown", base64.StdEncoding.EncodeToString([]byte("# synthetic")))
	text := "plain document text"
	textURL := documentTestDataURL(documentText, base64.StdEncoding.EncodeToString([]byte(text)))

	t.Run("chat_inline_pdf_roundtrip", func(t *testing.T) {
		for name, payload := range map[string]string{"bare": pdf, "data_url": pdfURL} {
			t.Run(name, func(t *testing.T) {
				body := []byte(`{"model":"m1","messages":[{"role":"user","content":[
					{"type":"text","text":"before"},
					{"type":"file","file":{"file_data":"` + payload + `","filename":"report.pdf"}},
					{"type":"text","text":"after"}]}]}`)
				req, lossy, err := DecodeRequest(OpenAIChat, body, RequestOptions{Strict: true})
				if err != nil || len(lossy) != 0 {
					t.Fatalf("decode: %v %v", err, lossy)
				}
				parts := req.Messages[0].Parts
				if len(parts) != 3 || parts[0].Text != "before" || parts[2].Text != "after" {
					t.Fatalf("content order changed: %+v", parts)
				}
				d := parts[1].Document
				if parts[1].Kind != PartDocument || d == nil {
					t.Fatalf("document part missing: %+v", parts[1])
				}
				if d.MediaType != documentPDF || d.Data != pdf || d.URL != "" ||
					d.Filename != "report.pdf" || d.Detail != "" || d.Title != "" ||
					d.Context != "" || d.CitationsEnabled != nil {
					t.Fatalf("document source or metadata changed: %+v", d)
				}

				out, lossy, err := EncodeRequest(OpenAIChat, req, RequestOptions{Strict: true})
				if err != nil || len(lossy) != 0 {
					t.Fatalf("encode: %v %v", err, lossy)
				}
				var wire struct {
					Messages []openAIChatDocumentMessageWire `json:"messages"`
				}
				if err := json.Unmarshal(out, &wire); err != nil {
					t.Fatalf("encoded body: %v", err)
				}
				content := wire.Messages[0].Content
				if len(content) != 3 || content[0].Text != "before" || content[2].Text != "after" {
					t.Fatalf("encoded order changed: %+v", content)
				}
				if content[1].Type != "file" || content[1].File == nil ||
					content[1].File.FileData != pdfURL || content[1].File.Filename != "report.pdf" {
					t.Fatalf("Chat file was not written as a PDF data URL: %+v", content[1])
				}

				round, _, err := DecodeRequest(OpenAIChat, out, RequestOptions{Strict: true})
				if err != nil {
					t.Fatalf("round-trip decode: %v", err)
				}
				roundDoc := round.Messages[0].Parts[1].Document
				if roundDoc == nil || roundDoc.Data != pdf || roundDoc.Filename != "report.pdf" {
					t.Fatalf("round-trip document changed: %+v", roundDoc)
				}
			})
		}
	})

	t.Run("chat_document_filename_and_text_rules", func(t *testing.T) {
		encodeChat := func(document DocumentInput) struct {
			Messages []openAIChatDocumentMessageWire `json:"messages"`
		} {
			t.Helper()
			req := &Request{Model: "m1", Messages: []Message{{Role: RoleUser, Parts: []Part{{Kind: PartDocument, Document: &document}}}}}
			out, _, err := EncodeRequest(OpenAIChat, req, RequestOptions{Strict: true})
			if err != nil {
				t.Fatal(err)
			}
			var wire struct {
				Messages []openAIChatDocumentMessageWire `json:"messages"`
			}
			if err := json.Unmarshal(out, &wire); err != nil {
				t.Fatal(err)
			}
			return wire
		}

		wire := encodeChat(DocumentInput{MediaType: documentPDF, Data: pdf})
		if file := wire.Messages[0].Content[0].File; file == nil || file.FileData != pdfURL || file.Filename != "document.pdf" {
			t.Fatalf("synthetic filename: %+v", file)
		}
		wire = encodeChat(DocumentInput{MediaType: documentPDF, Data: pdf, Title: "Quarterly report"})
		if file := wire.Messages[0].Content[0].File; file == nil || file.Filename != "Quarterly report.pdf" {
			t.Fatalf("title filename: %+v", file)
		}
		wire = encodeChat(DocumentInput{MediaType: documentPDF, Data: pdf, Title: "Report.PDF"})
		if file := wire.Messages[0].Content[0].File; file == nil || file.Filename != "Report.PDF" {
			t.Fatalf("existing pdf suffix: %+v", file)
		}
		wire = encodeChat(DocumentInput{MediaType: documentPDF, Data: pdf, Filename: "report.log", Title: "Report"})
		if file := wire.Messages[0].Content[0].File; file == nil || file.Filename != "report.log" {
			t.Fatalf("explicit filename precedence: %+v", file)
		}

		document := DocumentInput{MediaType: documentPDF, Data: pdf, Title: "Quarterly report", Context: "Use the tables.", CitationsEnabled: documentTestBool(false)}
		wire = encodeChat(document)
		content := wire.Messages[0].Content
		if len(content) != 2 || content[0].Text != "Use the tables." || content[1].File == nil || content[1].File.Filename != "Quarterly report.pdf" {
			t.Fatalf("context and title mapping: %+v", content)
		}

		textWire := encodeChat(DocumentInput{MediaType: documentText, Data: text, Filename: "notes.txt"})
		if got := textWire.Messages[0].Content[0].Text; got != "notes.txt\n"+text {
			t.Fatalf("text document text = %q", got)
		}

		for _, payload := range []string{
			`{"type":"file","file":{"file_data":"data:text/plain;base64,/w=="}}`,
			`{"type":"file","file":{"file_data":"data:text/plain;base64,` + base64.StdEncoding.EncodeToString([]byte{0xff}) + `"}}`,
		} {
			body := []byte(`{"model":"m1","messages":[{"role":"user","content":[` + payload + `]}]}`)
			if _, _, err := DecodeRequest(OpenAIChat, body, RequestOptions{Strict: true}); err == nil {
				t.Fatal("invalid UTF-8 text document was accepted")
			}
		}
	})

	t.Run("messages_metadata_maps_to_chat", func(t *testing.T) {
		for _, citations := range []string{"true", "false"} {
			body := []byte(`{"model":"m1","max_tokens":64,"messages":[{"role":"user","content":[
			{"type":"text","text":"read"},
			{"type":"document","source":{"type":"base64","media_type":"application/pdf","data":"` + pdf + `"},
			 "title":"Quarterly report","context":"Use the tables.","citations":{"enabled":` + citations + `}}]}]}`)
			out, err := ConvertRequest(AnthropicMessages, OpenAIChat, body, RequestOptions{Model: "wire", Strict: true, DefaultMaxTokens: 64})
			if err != nil {
				t.Fatalf("citations=%s: %v", citations, err)
			}
			var wire struct {
				Messages []openAIChatDocumentMessageWire `json:"messages"`
			}
			if err := json.Unmarshal(out.Body, &wire); err != nil {
				t.Fatal(err)
			}
			content := wire.Messages[0].Content
			if len(content) != 3 || content[0].Text != "read" || content[1].Text != "Use the tables." {
				t.Fatalf("citations=%s context did not lead the PDF: %+v", citations, content)
			}
			if content[2].File == nil || content[2].File.FileData != pdfURL || content[2].File.Filename != "Quarterly report.pdf" {
				t.Fatalf("citations=%s title did not become the filename: %+v", citations, content[2])
			}
			if bytes.Contains(out.Body, []byte("citations")) {
				t.Fatalf("citations=%s Chat carried a citations flag: %s", citations, out.Body)
			}
		}

		for _, citations := range []string{"true", "false"} {
			textBody := []byte(`{"model":"m1","max_tokens":64,"messages":[{"role":"user","content":[
				{"type":"document","source":{"type":"text","media_type":"text/plain","data":"plain body"},"title":"notes","citations":{"enabled":` + citations + `}}]}]}`)
			textOut, err := ConvertRequest(AnthropicMessages, OpenAIChat, textBody, RequestOptions{Model: "wire", Strict: true, DefaultMaxTokens: 64})
			if err != nil {
				t.Fatalf("text citations=%s: %v", citations, err)
			}
			var wire struct {
				Messages []openAIChatDocumentMessageWire `json:"messages"`
			}
			if err := json.Unmarshal(textOut.Body, &wire); err != nil {
				t.Fatal(err)
			}
			if got := wire.Messages[0].Content[0].Text; got != "notes\nplain body" {
				t.Fatalf("text citations=%s document = %q", citations, got)
			}
			if bytes.Contains(textOut.Body, []byte("citations")) {
				t.Fatalf("text citations=%s Chat carried a citations flag: %s", citations, textOut.Body)
			}
		}
	})

	t.Run("chat_rejections", func(t *testing.T) {
		userPart := func(part string) string {
			return `{"model":"m1","messages":[{"role":"user","content":[` + part + `]}]}`
		}
		for name, body := range map[string]string{
			"file_id":           userPart(`{"type":"file","file":{"file_id":"file-abc"}}`),
			"file_url":          userPart(`{"type":"file","file":{"file_url":"https://example.com/a.pdf"}}`),
			"missing_source":    userPart(`{"type":"file","file":{"filename":"a.pdf"}}`),
			"null_source":       userPart(`{"type":"file","file":{"file_data":null}}`),
			"null_filename":     userPart(`{"type":"file","file":{"file_data":"` + pdf + `","filename":null}}`),
			"empty_filename":    userPart(`{"type":"file","file":{"file_data":"` + pdf + `","filename":""}}`),
			"non_pdf":           userPart(`{"type":"file","file":{"file_data":"` + docxURL + `","filename":"a.docx"}}`),
			"markdown":          userPart(`{"type":"file","file":{"file_data":"` + markdownURL + `","filename":"a.md"}}`),
			"bare_non_pdf":      userPart(`{"type":"file","file":{"file_data":"` + docx + `","filename":"a.docx"}}`),
			"bad_base64":        userPart(`{"type":"file","file":{"file_data":"!!!!"}}`),
			"bad_pdf_signature": userPart(`{"type":"file","file":{"file_data":"` + docx + `"}}`),
			"assistant":         `{"model":"m1","messages":[{"role":"assistant","content":[{"type":"file","file":{"file_data":"` + pdf + `"}}]}]}`,
			"system":            `{"model":"m1","messages":[{"role":"system","content":[{"type":"file","file":{"file_data":"` + pdf + `"}}]}]}`,
			"tool_result":       `{"model":"m1","messages":[{"role":"assistant","tool_calls":[{"id":"c","type":"function","function":{"name":"f","arguments":"{}"}}]},{"role":"tool","tool_call_id":"c","content":[{"type":"file","file":{"file_data":"` + pdf + `"}}]}]}`,
		} {
			t.Run(name, func(t *testing.T) {
				if _, _, err := DecodeRequest(OpenAIChat, []byte(body), RequestOptions{}); err == nil {
					t.Fatal("unsupported Chat file accepted")
				}
				if _, err := ConvertRequest(OpenAIChat, OpenAIChat, []byte(body), RequestOptions{}); err == nil {
					t.Fatal("same-protocol Chat file bypass accepted")
				}
			})
		}

		// file_url and detail are outside the Chat file vocabulary; the
		// boundary strips them and keeps the known inline source.
		for name, tc := range map[string]struct {
			body string
			path string
		}{
			"unknown_file_field": {userPart(`{"type":"file","file":{"file_data":"` + pdf + `","private":true}}`), "/messages/0/content/0/file/private"},
			"file_data_and_url":  {userPart(`{"type":"file","file":{"file_data":"` + pdf + `","file_url":"https://example.com/a.pdf"}}`), "/messages/0/content/0/file/file_url"},
			"detail":             {userPart(`{"type":"file","file":{"file_data":"` + pdf + `","detail":"high"}}`), "/messages/0/content/0/file/detail"},
		} {
			t.Run("stripped_"+name, func(t *testing.T) {
				requireUnknownStripped(t, OpenAIChat, []byte(tc.body), tc.path)
			})
		}
	})

	t.Run("chat_ir_metadata_is_mapped", func(t *testing.T) {
		base := Part{Kind: PartDocument, Document: &DocumentInput{MediaType: documentPDF, Data: pdf}}
		for name, part := range map[string]Part{
			"url": func() Part {
				p := base
				d := *base.Document
				d.URL, d.MediaType, d.Data = "https://example.com/a.pdf", "", ""
				p.Document = &d
				return p
			}(),
			"detail": func() Part {
				p, d := base, *base.Document
				d.Detail = "high"
				p.Document = &d
				return p
			}(),
		} {
			t.Run("rejected_"+name, func(t *testing.T) {
				req := &Request{Model: "m1", Messages: []Message{{Role: RoleUser, Parts: []Part{part}}}}
				if _, _, err := EncodeRequest(OpenAIChat, req, RequestOptions{}); err == nil {
					t.Fatal("Chat dropped a document form it cannot represent")
				}
			})
		}

		document := *base.Document
		document.Title = "Report"
		document.Context = "Notes"
		document.CitationsEnabled = documentTestBool(false)
		req := &Request{Model: "m1", Messages: []Message{{Role: RoleUser, Parts: []Part{
			{Kind: PartText, Text: "before"},
			{Kind: PartDocument, Document: &document},
		}}}}
		out, _, err := EncodeRequest(OpenAIChat, req, RequestOptions{Strict: true})
		if err != nil {
			t.Fatal(err)
		}
		var wire struct {
			Messages []openAIChatDocumentMessageWire `json:"messages"`
		}
		if err := json.Unmarshal(out, &wire); err != nil {
			t.Fatal(err)
		}
		content := wire.Messages[0].Content
		if len(content) != 3 || content[0].Text != "before" || content[1].Text != "Notes" {
			t.Fatalf("Messages context did not lead the PDF: %+v", content)
		}
		if content[2].File == nil || content[2].File.FileData != pdfURL || content[2].File.Filename != "Report.pdf" {
			t.Fatalf("Messages title did not become the PDF filename: %+v", content[2])
		}
		if bytes.Contains(out, []byte("citations")) {
			t.Fatalf("Chat carried a citations flag: %s", out)
		}

		for _, citations := range []bool{false, true} {
			textDocument := DocumentInput{MediaType: documentText, Data: text, Filename: "a.txt", CitationsEnabled: documentTestBool(citations)}
			req = &Request{Model: "m1", Messages: []Message{{Role: RoleUser, Parts: []Part{
				{Kind: PartDocument, Document: &textDocument},
			}}}}
			out, _, err = EncodeRequest(OpenAIChat, req, RequestOptions{Strict: true})
			if err != nil {
				t.Fatalf("text citations=%v: %v", citations, err)
			}
			if err := json.Unmarshal(out, &wire); err != nil {
				t.Fatal(err)
			}
			if got := wire.Messages[0].Content[0].Text; got != "a.txt\n"+text {
				t.Fatalf("plain-text citations=%v document text = %q", citations, got)
			}
			if bytes.Contains(out, []byte("citations")) {
				t.Fatalf("plain-text citations=%v Chat carried a citations flag: %s", citations, out)
			}
		}
	})

	t.Run("responses_inline_and_order", func(t *testing.T) {
		req := openAIResponsesDocumentRequest(t, `[
			{"type":"input_text","text":"before"},
			{"type":"input_file","file_data":"`+pdfURL+`","filename":"report.pdf","detail":"high"},
			{"type":"input_text","text":"after"}]`)
		parts := req.Messages[0].Parts
		if len(parts) != 3 || parts[0].Text != "before" || parts[2].Text != "after" {
			t.Fatalf("content order changed: %+v", parts)
		}
		d := parts[1].Document
		if parts[1].Kind != PartDocument || d == nil || d.MediaType != documentPDF ||
			d.Data != pdf || d.URL != "" || d.Filename != "report.pdf" ||
			d.Detail != "high" || d.Title != "" || d.Context != "" || d.CitationsEnabled != nil {
			t.Fatalf("document changed: %+v", d)
		}

		wire, raw := openAIResponsesDocumentEncode(t, req)
		if len(wire.Input) != 1 || len(wire.Input[0].Content) != 3 {
			t.Fatalf("encoded order changed: %+v", wire.Input)
		}
		content := wire.Input[0].Content
		if content[0].Text != "before" || content[2].Text != "after" ||
			content[1].Type != "input_file" || content[1].FileData != pdfURL ||
			content[1].Filename != "report.pdf" || content[1].Detail == nil || *content[1].Detail != "high" {
			t.Fatalf("encoded file changed: %+v", content[1])
		}
		if bytes.Contains(raw, []byte("file_id")) {
			t.Fatalf("encoded request invented a file ID: %s", raw)
		}

		round, _, err := DecodeRequest(OpenAIResponses, raw, RequestOptions{Strict: true})
		if err != nil {
			t.Fatalf("round-trip decode: %v", err)
		}
		roundDoc := round.Messages[0].Parts[1].Document
		if roundDoc == nil || roundDoc.Data != pdf || roundDoc.Filename != "report.pdf" || roundDoc.Detail != "high" {
			t.Fatalf("round-trip document changed: %+v", roundDoc)
		}
	})

	t.Run("responses_native_documents", func(t *testing.T) {
		for _, tc := range []struct {
			name, mediaType, data, filename, wantData string
		}{
			{"docx", "application/vnd.openxmlformats-officedocument.wordprocessingml.document", docx, "notes.docx", docx},
			{"text", documentText, base64.StdEncoding.EncodeToString([]byte(text)), "notes.txt", text},
			{"markdown", "text/markdown", base64.StdEncoding.EncodeToString([]byte("# synthetic")), "notes.md", base64.StdEncoding.EncodeToString([]byte("# synthetic"))},
			{"csv", "text/csv", base64.StdEncoding.EncodeToString([]byte("a,b\n1,2\n")), "data.csv", base64.StdEncoding.EncodeToString([]byte("a,b\n1,2\n"))},
		} {
			t.Run(tc.name, func(t *testing.T) {
				dataURL := documentTestDataURL(tc.mediaType, tc.data)
				req := openAIResponsesDocumentRequest(t, `[{"type":"input_file","file_data":"`+dataURL+`","filename":"`+tc.filename+`"}]`)
				d := req.Messages[0].Parts[0].Document
				if d == nil || d.MediaType != tc.mediaType || d.Data != tc.wantData || d.Filename != tc.filename {
					t.Fatalf("native document changed: %+v", d)
				}
				wire, _ := openAIResponsesDocumentEncode(t, req)
				item := wire.Input[0].Content[0]
				if item.Type != "input_file" || item.FileData != dataURL || item.Filename != tc.filename {
					t.Fatalf("native document did not round-trip: %+v", item)
				}
			})
		}
	})

	t.Run("multiple_documents_order", func(t *testing.T) {
		pdf2 := base64.StdEncoding.EncodeToString([]byte("%PDF-1.4"))
		chatBody := []byte(`{"model":"m1","messages":[{"role":"user","content":[
			{"type":"text","text":"first"},
			{"type":"file","file":{"file_data":"` + pdf + `","filename":"one.pdf"}},
			{"type":"text","text":"middle"},
			{"type":"file","file":{"file_data":"` + pdf2 + `","filename":"two.pdf"}},
			{"type":"text","text":"last"}]}]}`)
		chatReq, _, err := DecodeRequest(OpenAIChat, chatBody, RequestOptions{Strict: true})
		if err != nil {
			t.Fatal(err)
		}
		parts := chatReq.Messages[0].Parts
		if len(parts) != 5 || parts[0].Text != "first" || parts[2].Text != "middle" || parts[4].Text != "last" ||
			parts[1].Document == nil || parts[1].Document.Filename != "one.pdf" ||
			parts[3].Document == nil || parts[3].Document.Filename != "two.pdf" {
			t.Fatalf("Chat document order changed: %+v", parts)
		}
		chatOut, _, err := EncodeRequest(OpenAIChat, chatReq, RequestOptions{Strict: true})
		if err != nil {
			t.Fatal(err)
		}
		var chatWire struct {
			Messages []openAIChatDocumentMessageWire `json:"messages"`
		}
		if err := json.Unmarshal(chatOut, &chatWire); err != nil {
			t.Fatal(err)
		}
		if len(chatWire.Messages[0].Content) != 5 ||
			chatWire.Messages[0].Content[1].File == nil ||
			chatWire.Messages[0].Content[1].File.Filename != "one.pdf" ||
			chatWire.Messages[0].Content[3].File == nil ||
			chatWire.Messages[0].Content[3].File.Filename != "two.pdf" {
			t.Fatalf("Chat encoded document order changed: %+v", chatWire.Messages[0].Content)
		}

		responsesReq := openAIResponsesDocumentRequest(t, `[
			{"type":"input_text","text":"first"},
			{"type":"input_file","file_data":"`+pdfURL+`","filename":"one.pdf"},
			{"type":"input_file","file_data":"`+docxURL+`","filename":"two.docx"},
			{"type":"input_text","text":"last"},
			{"type":"input_file","file_url":"https://example.com/three.pdf"}]`)
		parts = responsesReq.Messages[0].Parts
		if len(parts) != 5 || parts[0].Text != "first" || parts[3].Text != "last" ||
			parts[1].Document == nil || parts[1].Document.Filename != "one.pdf" ||
			parts[2].Document == nil || parts[2].Document.Filename != "two.docx" ||
			parts[4].Document == nil || parts[4].Document.URL != "https://example.com/three.pdf" {
			t.Fatalf("Responses document order changed: %+v", parts)
		}
		wire, _ := openAIResponsesDocumentEncode(t, responsesReq)
		if len(wire.Input[0].Content) != 5 ||
			wire.Input[0].Content[1].Filename != "one.pdf" ||
			wire.Input[0].Content[2].Filename != "two.docx" ||
			wire.Input[0].Content[4].FileURL != "https://example.com/three.pdf" {
			t.Fatalf("Responses encoded document order changed: %+v", wire.Input[0].Content)
		}
	})

	t.Run("responses_file_url", func(t *testing.T) {
		const url = "https://example.com/reports/a.pdf?token=a%2Fb"
		req := openAIResponsesDocumentRequest(t, `[{"type":"input_file","file_url":"`+url+`","filename":"a.pdf","detail":"low"}]`)
		d := req.Messages[0].Parts[0].Document
		if d == nil || d.URL != url || d.Data != "" || d.MediaType != "" ||
			d.Filename != "a.pdf" || d.Detail != "low" {
			t.Fatalf("file URL changed: %+v", d)
		}
		wire, _ := openAIResponsesDocumentEncode(t, req)
		item := wire.Input[0].Content[0]
		if item.Type != "input_file" || item.FileURL != url || item.FileData != "" ||
			item.Filename != "a.pdf" || item.Detail == nil || *item.Detail != "low" {
			t.Fatalf("encoded file URL changed: %+v", item)
		}

		const bareURL = "https://example.com/download?id=7"
		req = openAIResponsesDocumentRequest(t, `[{"type":"input_file","file_url":"`+bareURL+`"}]`)
		d = req.Messages[0].Parts[0].Document
		if d == nil || d.URL != bareURL || d.Filename != "" || d.Detail != "" {
			t.Fatalf("bare file URL changed: %+v", d)
		}
		wire, _ = openAIResponsesDocumentEncode(t, req)
		if got := wire.Input[0].Content[0]; got.FileURL != bareURL || got.Filename != "" || got.Detail != nil {
			t.Fatalf("encoded bare file URL changed: %+v", got)
		}
	})

	t.Run("responses_rejections", func(t *testing.T) {
		userPart := func(part string) string {
			return `{"model":"m1","input":[{"type":"message","role":"user","content":[` + part + `]}]}`
		}
		for name, body := range map[string]string{
			"file_id":              userPart(`{"type":"input_file","file_id":"file-abc"}`),
			"both_sources":         userPart(`{"type":"input_file","file_data":"` + pdfURL + `","file_url":"https://example.com/a.pdf"}`),
			"missing_source":       userPart(`{"type":"input_file","filename":"a.pdf"}`),
			"bare_base64":          userPart(`{"type":"input_file","file_data":"` + pdf + `"}`),
			"null_filename":        userPart(`{"type":"input_file","file_data":"` + pdfURL + `","filename":null}`),
			"empty_filename":       userPart(`{"type":"input_file","file_data":"` + pdfURL + `","filename":""}`),
			"null_detail":          userPart(`{"type":"input_file","file_data":"` + pdfURL + `","filename":"a.pdf","detail":null}`),
			"unknown_mime":         userPart(`{"type":"input_file","file_data":"` + documentTestDataURL("application/x-msdownload", "AA==") + `","filename":"a.exe"}`),
			"unknown_application":  userPart(`{"type":"input_file","file_data":"` + documentTestDataURL("application/x-synthetic", "AA==") + `","filename":"a.bin"}`),
			"bad_filename":         userPart(`{"type":"input_file","file_data":"` + pdfURL + `","filename":"a.exe"}`),
			"non_pdf_detail":       userPart(`{"type":"input_file","file_data":"` + docxURL + `","filename":"a.docx","detail":"high"}`),
			"url_detail_not_pdf":   userPart(`{"type":"input_file","file_url":"https://example.com/a.docx","detail":"high"}`),
			"provider_file_url":    userPart(`{"type":"input_file","file_url":"https://api.openai.com/v1/files/file-abc/content"}`),
			"http_url":             userPart(`{"type":"input_file","file_url":"http://example.com/a.pdf"}`),
			"url_fragment":         userPart(`{"type":"input_file","file_url":"https://example.com/a.pdf#frag"}`),
			"top_level":            `{"model":"m1","input":[{"type":"input_file","file_data":"` + pdfURL + `"}]}`,
			"assistant":            `{"model":"m1","input":[{"type":"message","role":"assistant","content":[{"type":"input_file","file_data":"` + pdfURL + `"}]}]}`,
			"system":               `{"model":"m1","input":[{"type":"message","role":"system","content":[{"type":"input_file","file_data":"` + pdfURL + `"}]}]}`,
			"tool_output":          `{"model":"m1","input":[{"type":"function_call_output","call_id":"c","output":[{"type":"input_file","file_data":"` + pdfURL + `"}]}]}`,
			"audio_still_rejected": userPart(`{"type":"input_audio","input_audio":{"data":"AAAA","format":"wav"}}`),
		} {
			t.Run(name, func(t *testing.T) {
				if _, _, err := DecodeRequest(OpenAIResponses, []byte(body), RequestOptions{}); err == nil {
					t.Fatal("unsupported Responses file accepted")
				}
				if _, err := ConvertRequest(OpenAIResponses, OpenAIResponses, []byte(body), RequestOptions{}); err == nil {
					t.Fatal("same-protocol Responses file bypass accepted")
				}
			})
		}

		// A private sibling of a known input_file is stripped and reported.
		requireUnknownStripped(t, OpenAIResponses,
			[]byte(userPart(`{"type":"input_file","file_data":"`+pdfURL+`","private":true}`)),
			"/input/0/content/0/private")
	})

	t.Run("responses_ir_metadata_is_mapped", func(t *testing.T) {
		base := &DocumentInput{MediaType: documentPDF, Data: pdf, Filename: "a.pdf"}
		for name, mutate := range map[string]func(*DocumentInput){
			"unknown_mime":     func(d *DocumentInput) { d.MediaType = "application/x-synthetic" },
			"unknown_filename": func(d *DocumentInput) { d.Filename = "a.exe" },
			"detail_no_pdf": func(d *DocumentInput) {
				d.MediaType, d.Data, d.Filename, d.Detail = "text/plain", text, "a.txt", "low"
			},
		} {
			t.Run("rejected_"+name, func(t *testing.T) {
				d := *base
				mutate(&d)
				req := &Request{Model: "m1", Messages: []Message{{Role: RoleUser, Parts: []Part{{Kind: PartDocument, Document: &d}}}}}
				if _, _, err := EncodeRequest(OpenAIResponses, req, RequestOptions{}); err == nil {
					t.Fatal("Responses dropped a document form it cannot represent")
				}
			})
		}
		for name, document := range map[string]DocumentInput{
			"url_title":   {URL: "https://example.test/a.pdf", Title: "Report"},
			"url_context": {URL: "https://example.test/a.pdf", Context: "Notes"},
			"url_citations_true": {
				URL: "https://example.test/a.pdf", CitationsEnabled: documentTestBool(true),
			},
			"url_citations_false": {
				URL: "https://example.test/a.pdf", CitationsEnabled: documentTestBool(false),
			},
		} {
			t.Run("rejected_"+name, func(t *testing.T) {
				d := document
				req := &Request{Model: "m1", Messages: []Message{{Role: RoleUser, Parts: []Part{{Kind: PartDocument, Document: &d}}}}}
				if _, _, err := EncodeRequest(OpenAIResponses, req, RequestOptions{}); err == nil {
					t.Fatal("Responses dropped a metadata form it does not represent")
				}
			})
		}

		document := *base
		document.Filename = ""
		document.Title = "Report"
		document.Context = "Notes"
		document.CitationsEnabled = documentTestBool(true)
		req := &Request{Model: "m1", Messages: []Message{{Role: RoleUser, Parts: []Part{{Kind: PartDocument, Document: &document}}}}}
		out, _, err := EncodeRequest(OpenAIResponses, req, RequestOptions{Strict: true})
		if err != nil {
			t.Fatal(err)
		}
		var wire struct {
			Input []struct {
				Content []struct {
					Type     string `json:"type"`
					Text     string `json:"text"`
					FileData string `json:"file_data"`
					Filename string `json:"filename"`
				} `json:"content"`
			} `json:"input"`
		}
		if err := json.Unmarshal(out, &wire); err != nil {
			t.Fatal(err)
		}
		content := wire.Input[0].Content
		if len(content) != 2 || content[0].Type != "input_text" || content[0].Text != "Notes" {
			t.Fatalf("Messages context did not lead the file: %+v", content)
		}
		if content[1].Type != "input_file" || content[1].FileData != pdfURL || content[1].Filename != "Report.pdf" {
			t.Fatalf("Messages title did not become the filename: %+v", content[1])
		}
		if bytes.Contains(out, []byte("citations")) {
			t.Fatalf("Responses carried a citations flag: %s", out)
		}

		for _, citations := range []bool{false, true} {
			textDocument := DocumentInput{MediaType: documentText, Data: text, CitationsEnabled: documentTestBool(citations)}
			req := &Request{Model: "m1", Messages: []Message{{Role: RoleUser, Parts: []Part{{Kind: PartDocument, Document: &textDocument}}}}}
			out, _, err := EncodeRequest(OpenAIResponses, req, RequestOptions{Strict: true})
			if err != nil {
				t.Fatalf("text citations=%v: %v", citations, err)
			}
			if !bytes.Contains(out, []byte(`"type":"input_file"`)) || !bytes.Contains(out, []byte(`"file_data":"`+textURL+`"`)) {
				t.Fatalf("text citations=%v did not become an input_file: %s", citations, out)
			}
			if bytes.Contains(out, []byte("citations")) || bytes.Contains(out, []byte(`"filename"`)) {
				t.Fatalf("text citations=%v carried metadata: %s", citations, out)
			}
		}
	})

	t.Run("cross_protocol_exactness", func(t *testing.T) {
		chatBody := []byte(`{"model":"m1","messages":[{"role":"user","content":[{"type":"file","file":{"file_data":"` + pdf + `","filename":"a.pdf"}}]}]}`)
		if _, _, err := DecodeRequest(OpenAIChat, chatBody, RequestOptions{Strict: true}); err != nil {
			t.Fatal(err)
		}
		converted, err := ConvertRequest(OpenAIChat, OpenAIResponses, chatBody, RequestOptions{Strict: true})
		if err != nil || len(converted.Lossy) != 0 {
			t.Fatalf("Chat to Responses: %v %v", err, converted.Lossy)
		}
		round, _, err := DecodeRequest(OpenAIResponses, converted.Body, RequestOptions{Strict: true})
		if err != nil {
			t.Fatalf("decode converted body: %v", err)
		}
		d := round.Messages[0].Parts[0].Document
		if d == nil || d.Data != pdf || d.Filename != "a.pdf" {
			t.Fatalf("Chat to Responses lost document data: %+v", d)
		}

		responsesBody := []byte(`{"model":"m1","input":[{"type":"message","role":"user","content":[{"type":"input_file","file_data":"` + pdfURL + `","filename":"a.pdf"}]}]}`)
		back, err := ConvertRequest(OpenAIResponses, OpenAIChat, responsesBody, RequestOptions{Strict: true})
		if err != nil || len(back.Lossy) != 0 {
			t.Fatalf("Responses to Chat: %v %v", err, back.Lossy)
		}
		var wire struct {
			Messages []openAIChatDocumentMessageWire `json:"messages"`
		}
		if err := json.Unmarshal(back.Body, &wire); err != nil {
			t.Fatal(err)
		}
		if wire.Messages[0].Content[0].File == nil || wire.Messages[0].Content[0].File.FileData != pdfURL {
			t.Fatalf("Responses to Chat lost bytes: %+v", wire.Messages[0].Content)
		}

		textBack, err := ConvertRequest(OpenAIResponses, OpenAIChat, []byte(`{"model":"m1","input":[{"type":"message","role":"user","content":[{"type":"input_file","file_data":"`+textURL+`","filename":"a.txt"}]}]}`), RequestOptions{Strict: true})
		if err != nil {
			t.Fatalf("Responses text document to Chat: %v", err)
		}
		if err := json.Unmarshal(textBack.Body, &wire); err != nil {
			t.Fatal(err)
		}
		if got := wire.Messages[0].Content[0].Text; got != "a.txt\n"+text {
			t.Fatalf("Responses text document = %q", got)
		}

		for name, body := range map[string]string{
			"detail":   `{"model":"m1","input":[{"type":"message","role":"user","content":[{"type":"input_file","file_data":"` + pdfURL + `","filename":"a.pdf","detail":"high"}]}]}`,
			"non_pdf":  `{"model":"m1","input":[{"type":"message","role":"user","content":[{"type":"input_file","file_data":"` + docxURL + `","filename":"a.docx"}]}]}`,
			"file_url": `{"model":"m1","input":[{"type":"message","role":"user","content":[{"type":"input_file","file_url":"https://example.com/a.pdf"}]}]}`,
		} {
			t.Run("responses_to_chat_"+name, func(t *testing.T) {
				if _, err := ConvertRequest(OpenAIResponses, OpenAIChat, []byte(body), RequestOptions{}); err == nil {
					t.Fatal("Responses to Chat silently lost an unsupported document form")
				}
			})
		}

		if _, err := ConvertRequest(OpenAIChat, OpenAIChat, chatBody, RequestOptions{Strict: true}); err != nil {
			t.Fatalf("Chat to Chat: %v", err)
		}
		if _, err := ConvertRequest(OpenAIResponses, OpenAIResponses, responsesBody, RequestOptions{Strict: true}); err != nil {
			t.Fatalf("Responses to Responses: %v", err)
		}
	})

	t.Run("budget_and_error_hygiene", func(t *testing.T) {
		huge := base64.StdEncoding.EncodeToString(append([]byte(pdfSignature), bytes.Repeat([]byte{'A'}, maxRequestBytes)...))
		for _, id := range []ID{OpenAIChat, OpenAIResponses} {
			req := &Request{Model: "m1", Messages: []Message{{Role: RoleUser, Parts: []Part{
				{Kind: PartDocument, Document: &DocumentInput{MediaType: documentPDF, Data: huge, Filename: "a.pdf"}},
			}}}}
			if out, _, err := EncodeRequest(id, req, RequestOptions{}); err == nil {
				t.Fatalf("%s encoded an over-budget document of %d bytes", id, len(out))
			} else {
				assertProtocolCode(t, err, CodeTooLarge)
			}
		}

		const sentinel = "synthetic-document-secret"
		body := []byte(`{"model":"m1","input":[{"type":"message","role":"user","content":[{"type":"input_file","file_url":"https://example.com/a.pdf?token=` + sentinel + `#frag"}]}]}`)
		_, _, err := DecodeRequest(OpenAIResponses, body, RequestOptions{})
		if err == nil {
			t.Fatal("invalid document URL accepted")
		}
		if strings.Contains(err.Error(), sentinel) || strings.Contains(err.Error(), "example.com") {
			t.Fatalf("error leaked a document value: %v", err)
		}
	})
}
