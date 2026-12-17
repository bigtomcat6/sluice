package protocol

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"testing"
)

var (
	nativeDocumentPDF  = base64.StdEncoding.EncodeToString([]byte("%PDF-1.7\nnative document fixture\n%%EOF"))
	nativeDocumentText = "line one\nline two: \"quoted\" text stays raw"
	nativeDocumentURL  = "https://docs.example.test/report.pdf?token=nativeDoc&X-Amz-Signature=SENTINELSIG"
)

func nativeDocumentBool(v bool) *bool { return &v }

func nativeDocumentRequest(doc DocumentInput) *Request {
	maxTokens := int64(64)
	return &Request{
		Model: "m1", MaxTokens: &maxTokens,
		Messages: []Message{{Role: RoleUser, Parts: []Part{{Kind: PartDocument, Document: &doc}}}},
	}
}

func TestMediaNativeDocument(t *testing.T) {
	pdf, text, docURL := nativeDocumentPDF, nativeDocumentText, nativeDocumentURL

	t.Run("anthropic_sources_round_trip", func(t *testing.T) {
		body := []byte(fmt.Sprintf(`{"model":"m1","max_tokens":64,"messages":[{"role":"user","content":[
			{"type":"text","text":"before"},
			{"type":"document","source":{"type":"base64","media_type":"application/pdf","data":%q},"title":"Report","context":"Q3","citations":{"enabled":false}},
			{"type":"document","source":{"type":"url","url":%q}},
			{"type":"document","source":{"type":"text","media_type":"text/plain","data":%q},"title":"Notes"},
			{"type":"text","text":"after"}]}]}`, pdf, docURL, text))
		req, loss, err := DecodeRequest(AnthropicMessages, body, RequestOptions{Strict: true})
		if err != nil || len(loss) != 0 {
			t.Fatalf("decode: %v %v", err, loss)
		}
		if len(req.Messages) != 1 {
			t.Fatalf("messages: %+v", req.Messages)
		}
		parts := req.Messages[0].Parts
		wantKinds := []PartKind{PartText, PartDocument, PartDocument, PartDocument, PartText}
		if len(parts) != len(wantKinds) {
			t.Fatalf("parts: %+v", parts)
		}
		for i, want := range wantKinds {
			if parts[i].Kind != want {
				t.Fatalf("part %d kind = %q, want %q", i, parts[i].Kind, want)
			}
		}
		first := parts[1].Document
		if first == nil || first.MediaType != documentPDF || first.Data != pdf ||
			first.Title != "Report" || first.Context != "Q3" || first.CitationsEnabled == nil ||
			*first.CitationsEnabled || first.Filename != "" || first.Detail != "" {
			t.Fatalf("base64 document: %+v", first)
		}
		if url := parts[2].Document; url == nil || url.URL != docURL || url.Data != "" || url.MediaType != "" ||
			url.Title != "" || url.Context != "" || url.CitationsEnabled != nil {
			t.Fatalf("URL document: %+v", url)
		}
		if plain := parts[3].Document; plain == nil || plain.MediaType != documentText || plain.Data != text ||
			plain.Title != "Notes" || plain.CitationsEnabled != nil {
			t.Fatalf("text document: %+v", plain)
		}

		out, loss, err := EncodeRequest(AnthropicMessages, req, RequestOptions{Strict: true})
		if err != nil || len(loss) != 0 {
			t.Fatalf("encode: %v %v", err, loss)
		}
		for _, want := range []string{
			`{"type":"base64","media_type":"application/pdf","data":"` + pdf + `"}`,
			`{"type":"url","url":"` + docURL + `"}`,
			`{"type":"text","media_type":"text/plain","data":` + fmt.Sprintf("%q", text) + `}`,
			`"title":"Report"`, `"context":"Q3"`, `"title":"Notes"`,
			`"citations":{"enabled":false}`,
		} {
			if !bytes.Contains(out, []byte(want)) {
				t.Fatalf("missing %s: %s", want, out)
			}
		}
		if got := bytes.Count(out, []byte(`"citations"`)); got != 1 {
			t.Fatalf("citations written %d times, want only the explicit false: %s", got, out)
		}

		round, loss, err := DecodeRequest(AnthropicMessages, out, RequestOptions{Strict: true})
		if err != nil || len(loss) != 0 {
			t.Fatalf("round trip: %v %v\n%s", err, loss, out)
		}
		back := round.Messages[0].Parts
		if len(back) != len(wantKinds) || back[1].Document.Data != pdf ||
			back[2].Document.URL != docURL || back[3].Document.Data != text {
			t.Fatalf("round trip documents: %+v", round.Messages)
		}
		if back[1].Document.CitationsEnabled == nil || *back[1].Document.CitationsEnabled {
			t.Fatalf("explicit citations false lost: %+v", back[1].Document)
		}
	})

	t.Run("anthropic_citations_false_preserved_true_refused", func(t *testing.T) {
		base := `{"model":"m1","max_tokens":64,"messages":[{"role":"user","content":[{"type":"document","source":{"type":"base64","media_type":"application/pdf","data":"%s"},"citations":%s}]}]}`
		doc, _, err := DecodeRequest(AnthropicMessages, []byte(fmt.Sprintf(base, pdf, `{"enabled":false}`)), RequestOptions{Strict: true})
		if err != nil || doc.Messages[0].Parts[0].Document.CitationsEnabled == nil || *doc.Messages[0].Parts[0].Document.CitationsEnabled {
			t.Fatalf("citations false not preserved: %v %+v", err, doc)
		}
		doc, _, err = DecodeRequest(AnthropicMessages, []byte(fmt.Sprintf(base, pdf, `{"enabled":true}`)), RequestOptions{Strict: true})
		if err != nil || doc.Messages[0].Parts[0].Document.CitationsEnabled == nil || !*doc.Messages[0].Parts[0].Document.CitationsEnabled {
			t.Fatalf("citations true not retained for cross-protocol targets: %v %+v", err, doc)
		}
		_, _, err = EncodeRequest(AnthropicMessages, nativeDocumentRequest(DocumentInput{
			MediaType: documentPDF, Data: pdf, CitationsEnabled: nativeDocumentBool(true),
		}), RequestOptions{Strict: true})
		assertProtocolCode(t, err, CodeUnsupported)
	})

	t.Run("url_metadata_guards_and_text_citations_cross", func(t *testing.T) {
		messagesURL := `{"model":"m1","max_tokens":64,"messages":[{"role":"user","content":[{"type":"document","source":{"type":"url","url":"https://example.test/a.pdf"},"title":"Doc","context":"Notes","citations":{"enabled":false}}]}]}`
		if _, err := ConvertRequest(AnthropicMessages, OpenAIResponses, []byte(messagesURL), RequestOptions{Model: "wire", Strict: true, DefaultMaxTokens: 64}); err == nil {
			t.Fatal("Messages URL metadata crossed to Responses")
		}
		responsesURL := `{"model":"m1","input":[{"type":"message","role":"user","content":[{"type":"input_file","file_url":"https://example.test/a.pdf","filename":"report.pdf"}]}]}`
		if _, err := ConvertRequest(OpenAIResponses, AnthropicMessages, []byte(responsesURL), RequestOptions{Model: "wire", Strict: true, DefaultMaxTokens: 64}); err == nil {
			t.Fatal("Responses URL filename crossed to Messages")
		}
		for _, citations := range []string{"true", "false"} {
			for _, stream := range []bool{false, true} {
				textDoc := fmt.Sprintf(`{"model":"m1","stream":%t,"max_tokens":64,"messages":[{"role":"user","content":[{"type":"document","source":{"type":"text","media_type":"text/plain","data":"body"},"citations":{"enabled":%s}}]}]}`, stream, citations)
				for _, out := range []ID{OpenAIChat, OpenAIResponses} {
					converted, err := ConvertRequest(AnthropicMessages, out, []byte(textDoc), RequestOptions{Model: "wire", Strict: true, DefaultMaxTokens: 64})
					if err != nil {
						t.Fatalf("Messages text citations=%s stream=%v crossed to %s: %v", citations, stream, out, err)
					}
					if converted.Stream != stream {
						t.Fatalf("Messages text citations=%s stream=%v to %s kept stream=%v", citations, stream, out, converted.Stream)
					}
					if bytes.Contains(converted.Body, []byte("citations")) {
						t.Fatalf("Messages text citations=%s stream=%v to %s carried citations: %s", citations, stream, out, converted.Body)
					}
					want := `"text":"body"`
					if out == OpenAIResponses {
						want = `"file_data":"data:text/plain;base64,` + base64.StdEncoding.EncodeToString([]byte("body")) + `"`
					}
					if !bytes.Contains(converted.Body, []byte(want)) {
						t.Fatalf("Messages text citations=%s stream=%v to %s lost text content: %s", citations, stream, out, converted.Body)
					}
				}
			}
		}
		for _, field := range []string{"title", "context"} {
			for _, citations := range []string{"true", "false"} {
				textDoc := fmt.Sprintf(`{"model":"m1","max_tokens":64,"messages":[{"role":"user","content":[{"type":"document","source":{"type":"text","media_type":"text/plain","data":"body"},"%s":null,"citations":{"enabled":%s}}]}]}`, field, citations)
				for _, out := range []ID{OpenAIChat, OpenAIResponses} {
					if _, err := ConvertRequest(AnthropicMessages, out, []byte(textDoc), RequestOptions{Model: "wire", Strict: true, DefaultMaxTokens: 64}); err == nil {
						t.Fatalf("Messages text %s=null citations=%s crossed to %s", field, citations, out)
					}
				}
			}
		}
		if _, err := ConvertRequest(AnthropicMessages, AnthropicMessages, []byte(fmt.Sprintf(`{"model":"m1","max_tokens":64,"messages":[{"role":"user","content":[{"type":"document","source":{"type":"base64","media_type":"application/pdf","data":"%s"},"citations":{"enabled":true}}]}]}`, pdf)), RequestOptions{Model: "wire", Strict: true, DefaultMaxTokens: 64}); err == nil {
			t.Fatal("same-wire Messages accepted enabled citations")
		}
	})

	t.Run("anthropic_rejected_sources_and_metadata", func(t *testing.T) {
		body := func(content string) []byte {
			return []byte(fmt.Sprintf(`{"model":"m1","max_tokens":64,"messages":[{"role":"user","content":[%s]}]}`, content))
		}
		document := func(source, extra string) string {
			return `{"type":"document","source":` + source + extra + `}`
		}
		rejected := map[string][]byte{
			"file source":                 body(document(`{"type":"file","file_id":"file-abc"}`, "")),
			"container upload":            body(document(`{"type":"container_upload","file_id":"file-abc"}`, "")),
			"unknown source":              body(document(`{"type":"content","content":"x"}`, "")),
			"base64 text":                 body(document(`{"type":"base64","media_type":"text/plain","data":"`+pdf+`"}`, "")),
			"text pdf":                    body(document(`{"type":"text","media_type":"application/pdf","data":"`+pdf+`"}`, "")),
			"url data":                    body(document(`{"type":"url","url":"data:application/pdf;base64,`+pdf+`"}`, "")),
			"citations null":              body(document(`{"type":"base64","media_type":"application/pdf","data":"`+pdf+`"}`, `,"citations":null`)),
			"citations empty":             body(document(`{"type":"base64","media_type":"application/pdf","data":"`+pdf+`"}`, `,"citations":{}`)),
			"text citations title null":   body(document(`{"type":"text","media_type":"text/plain","data":"plain body"}`, `,"citations":{"enabled":false},"title":null`)),
			"text citations context null": body(document(`{"type":"text","media_type":"text/plain","data":"plain body"}`, `,"citations":{"enabled":true},"context":null`)),
			"title null":                  body(document(`{"type":"base64","media_type":"application/pdf","data":"`+pdf+`"}`, `,"title":null`)),
			"title empty":                 body(document(`{"type":"base64","media_type":"application/pdf","data":"`+pdf+`"}`, `,"title":""`)),
			"assistant document":          []byte(`{"model":"m1","max_tokens":64,"messages":[{"role":"assistant","content":[` + document(`{"type":"base64","media_type":"application/pdf","data":"`+pdf+`"}`, "") + `]}]}`),
			"system document":             []byte(`{"model":"m1","max_tokens":64,"system":[` + document(`{"type":"base64","media_type":"application/pdf","data":"`+pdf+`"}`, "") + `],"messages":[{"role":"user","content":"x"}]}`),
			"tool result document":        []byte(`{"model":"m1","max_tokens":64,"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"c","content":[` + document(`{"type":"base64","media_type":"application/pdf","data":"`+pdf+`"}`, "") + `]}]}]}`),
		}
		for name, raw := range rejected {
			t.Run(name, func(t *testing.T) {
				if _, _, err := DecodeRequest(AnthropicMessages, raw, RequestOptions{Strict: true}); err == nil {
					t.Fatal("unsupported document accepted")
				}
			})
		}

		// Unknown siblings of the known document block, media source and
		// citations object are stripped and reported, not refused.
		for name, tc := range map[string]struct {
			body string
			path string
		}{
			"unknown source field": {string(body(document(`{"type":"url","url":"`+docURL+`","media_type":"application/pdf"}`, ""))), "/messages/0/content/0/source/media_type"},
			"citations unknown":    {string(body(document(`{"type":"base64","media_type":"application/pdf","data":"`+pdf+`"}`, `,"citations":{"enabled":false,"mode":"x"}`))), "/messages/0/content/0/citations/mode"},
			"filename field":       {string(body(document(`{"type":"base64","media_type":"application/pdf","data":"`+pdf+`"}`, `,"filename":"a.pdf"`))), "/messages/0/content/0/filename"},
		} {
			t.Run("stripped_"+name, func(t *testing.T) {
				requireUnknownStripped(t, AnthropicMessages, []byte(tc.body), tc.path)
			})
		}

		for name, doc := range map[string]DocumentInput{
			"detail": {MediaType: documentPDF, Data: pdf, Detail: "high"},
			"url detail": {
				URL: docURL, Detail: "high",
			},
			"docx": {MediaType: "application/vnd.openxmlformats-officedocument.wordprocessingml.document",
				Data: base64.StdEncoding.EncodeToString([]byte("PK\x03\x04synthetic"))},
		} {
			t.Run("encode "+name, func(t *testing.T) {
				_, _, err := EncodeRequest(AnthropicMessages, nativeDocumentRequest(doc), RequestOptions{Strict: true})
				assertProtocolCode(t, err, CodeUnsupported)
			})
		}

		filenameDoc := DocumentInput{MediaType: documentPDF, Data: pdf, Filename: "report.pdf"}
		out, _, err := EncodeRequest(AnthropicMessages, nativeDocumentRequest(filenameDoc), RequestOptions{Strict: true})
		if err != nil {
			t.Fatalf("filename to title: %v", err)
		}
		if !bytes.Contains(out, []byte(`"title":"report.pdf"`)) {
			t.Fatalf("filename did not become the Messages title: %s", out)
		}

		_, _, err = EncodeRequest(AnthropicMessages, &Request{
			Model: "m1", MaxTokens: int64p(64),
			Messages: []Message{{Role: RoleAssistant, Parts: []Part{{Kind: PartDocument, Document: &DocumentInput{MediaType: documentPDF, Data: pdf}}}}},
		}, RequestOptions{Strict: true})
		assertProtocolCode(t, err, CodeUnsupported)
	})

	t.Run("anthropic_response_boundary_stays_closed", func(t *testing.T) {
		for name, body := range map[string]string{
			"document":       `{"id":"m","type":"message","role":"assistant","model":"m1","content":[{"type":"document","source":{"type":"base64","media_type":"application/pdf","data":"` + pdf + `"}}],"stop_reason":"end_turn"}`,
			"text citations": `{"id":"m","type":"message","role":"assistant","model":"m1","content":[{"type":"text","text":"x","citations":[{"type":"char_location"}]}],"stop_reason":"end_turn"}`,
			"search result":  `{"id":"m","type":"message","role":"assistant","model":"m1","content":[{"type":"search_result","source":"x","title":"y"}],"stop_reason":"end_turn"}`,
		} {
			t.Run(name, func(t *testing.T) {
				if _, _, err := DecodeResponse(AnthropicMessages, []byte(body), ResponseOptions{Strict: true}); err == nil {
					t.Fatal("response citation or document accepted")
				}
			})
		}
		if _, _, err := EncodeResponse(AnthropicMessages, &Response{Finish: FinishStop, Parts: []Part{{
			Kind: PartDocument, Document: &DocumentInput{MediaType: documentPDF, Data: pdf},
		}}}, ResponseOptions{Strict: true}); err == nil {
			t.Fatal("response document encoded")
		}
		wire := []byte("data: {\"type\":\"message_start\",\"message\":{\"id\":\"m\",\"model\":\"m1\",\"content\":[]}}\n\n" +
			"data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"x\"}}\n\n" +
			"data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"citations_delta\",\"citation\":{\"type\":\"char_location\"}}}\n\n")
		d, err := NewDecoder(AnthropicMessages)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := d.Feed(wire); err == nil {
			t.Fatal("stream citations delta accepted")
		}
		documentStream := []byte("data: {\"type\":\"message_start\",\"message\":{\"id\":\"m\",\"model\":\"m1\",\"content\":[]}}\n\n" +
			"data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"document\",\"source\":{\"type\":\"base64\",\"media_type\":\"application/pdf\",\"data\":\"" + pdf + "\"}}}\n\n")
		d, err = NewDecoder(AnthropicMessages)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := d.Feed(documentStream); err == nil {
			t.Fatal("stream document accepted")
		}
	})

	t.Run("gemini_inline_pdf_order_and_bytes", func(t *testing.T) {
		inline := func() string {
			return `{"inlineData":{"mimeType":"application/pdf","data":"` + pdf + `"}}`
		}
		body := []byte(fmt.Sprintf(`{"contents":[
			{"role":"user","parts":[{"text":"before"},%s,{"text":"middle"},%s,{"text":"after"}]},
			{"role":"model","parts":[{"text":"ok"}]},
			{"role":"user","parts":[{"text":"again"},%s]}]}`, inline(), inline(), inline()))
		req, loss, err := DecodeRequest(Gemini, body, RequestOptions{Model: "g", Strict: true})
		if err != nil || len(loss) != 0 {
			t.Fatalf("decode: %v %v", err, loss)
		}
		if len(req.Messages) != 3 || req.Messages[0].Role != RoleUser || req.Messages[1].Role != RoleAssistant {
			t.Fatalf("turns: %+v", req.Messages)
		}
		wantKinds := []PartKind{PartText, PartDocument, PartText, PartDocument, PartText}
		parts := req.Messages[0].Parts
		if len(parts) != len(wantKinds) {
			t.Fatalf("parts: %+v", parts)
		}
		documents := 0
		for i, want := range wantKinds {
			if parts[i].Kind != want {
				t.Fatalf("part %d kind = %q, want %q", i, parts[i].Kind, want)
			}
			if want != PartDocument {
				continue
			}
			doc := parts[i].Document
			if doc == nil || doc.MediaType != documentPDF || doc.Data != pdf ||
				doc.URL != "" || doc.Filename != "" || doc.Title != "" || doc.Context != "" ||
				doc.Detail != "" || doc.CitationsEnabled != nil {
				t.Fatalf("inline document %d: %+v", documents, doc)
			}
			documents++
		}
		if documents != 2 {
			t.Fatalf("documents = %d, want 2", documents)
		}

		out, loss, err := EncodeRequest(Gemini, req, RequestOptions{Strict: true})
		if err != nil || len(loss) != 0 {
			t.Fatalf("encode: %v %v", err, loss)
		}
		if got := bytes.Count(out, []byte(`"inlineData":{"mimeType":"application/pdf","data":"`+pdf+`"}`)); got != 3 {
			t.Fatalf("inline PDFs written %d times, want 3: %s", got, out)
		}
		if bytes.Index(out, []byte(`"text":"before"`)) > bytes.Index(out, []byte(`"inlineData"`)) {
			t.Fatalf("document order changed: %s", out)
		}
		round, loss, err := DecodeRequest(Gemini, out, RequestOptions{Model: "g", Strict: true})
		if err != nil || len(loss) != 0 {
			t.Fatalf("round trip: %v %v", err, loss)
		}
		if round.Messages[0].Parts[1].Document.Data != pdf || round.Messages[2].Parts[1].Document.Data != pdf {
			t.Fatalf("round trip bytes changed: %+v", round.Messages)
		}
	})

	t.Run("gemini_rejected_sources_and_metadata", func(t *testing.T) {
		inline := func(mime, data string) string {
			return fmt.Sprintf(`{"inlineData":{"mimeType":%q,"data":%q}}`, mime, data)
		}
		body := func(parts string) []byte {
			return []byte(`{"contents":[{"role":"user","parts":[` + parts + `]}]}`)
		}
		rejected := map[string][]byte{
			"model":                   []byte(`{"contents":[{"role":"model","parts":[` + inline(documentPDF, pdf) + `]}]}`),
			"system":                  []byte(`{"systemInstruction":{"parts":[` + inline(documentPDF, pdf) + `]},"contents":[{"role":"user","parts":[{"text":"x"}]}]}`),
			"function response":       body(`{"functionResponse":{"name":"f","parts":[` + inline(documentPDF, pdf) + `]}}`),
			"function response media": body(`{"functionResponse":{"name":"f","response":{"output":"x"}},"inlineData":` + inline(documentPDF, pdf) + `}`),
			"file data":               body(`{"fileData":{"mimeType":"application/pdf","fileUri":"https://example.com/a.pdf"}}`),
			"docx":                    body(inline("application/vnd.openxmlformats-officedocument.wordprocessingml.document", base64.StdEncoding.EncodeToString([]byte("PK\x03\x04synthetic")))),
			"signature mismatch":      body(inline(documentPDF, base64.StdEncoding.EncodeToString([]byte("not a pdf")))),
			"data url":                body(inline(documentPDF, "data:application/pdf;base64,"+pdf)),
			"text plain":              body(inline(documentText, base64.StdEncoding.EncodeToString([]byte(text)))),
			"signed":                  body(`{"inlineData":{"mimeType":"application/pdf","data":"` + pdf + `"},"thoughtSignature":"SIG"}`),
			"unknown inline field":    body(`{"inlineData":{"mimeType":"application/pdf","data":"` + pdf + `","displayName":"x"}}`),
			"null inline":             body(`{"inlineData":null}`),
			"null mime":               body(`{"inlineData":{"mimeType":null,"data":"` + pdf + `"}}`),
			"null data":               body(`{"inlineData":{"mimeType":"application/pdf","data":null}}`),
		}
		for name, raw := range rejected {
			t.Run(name, func(t *testing.T) {
				if _, _, err := DecodeRequest(Gemini, raw, RequestOptions{Model: "g", Strict: true}); err == nil {
					t.Fatal("unsupported Gemini document accepted")
				}
			})
		}

		docx := base64.StdEncoding.EncodeToString([]byte("PK\x03\x04synthetic"))
		for name, doc := range map[string]DocumentInput{
			"url":       {URL: docURL},
			"text":      {MediaType: documentText, Data: text},
			"docx":      {MediaType: "application/vnd.openxmlformats-officedocument.wordprocessingml.document", Data: docx},
			"filename":  {MediaType: documentPDF, Data: pdf, Filename: "report.pdf"},
			"title":     {MediaType: documentPDF, Data: pdf, Title: "Report"},
			"context":   {MediaType: documentPDF, Data: pdf, Context: "Q3"},
			"detail":    {MediaType: documentPDF, Data: pdf, Detail: "high"},
			"citations": {MediaType: documentPDF, Data: pdf, CitationsEnabled: nativeDocumentBool(false)},
		} {
			t.Run("encode "+name, func(t *testing.T) {
				_, _, err := EncodeRequest(Gemini, nativeDocumentRequest(doc), RequestOptions{Strict: true})
				assertProtocolCode(t, err, CodeUnsupported)
			})
		}

		_, _, err := EncodeRequest(Gemini, &Request{
			Model: "g",
			Messages: []Message{{Role: RoleAssistant, Parts: []Part{{
				Kind: PartDocument, Document: &DocumentInput{MediaType: documentPDF, Data: pdf},
			}}}},
		}, RequestOptions{Strict: true})
		assertProtocolCode(t, err, CodeUnsupported)

		if _, _, err := DecodeResponse(Gemini, geminiImageOutput(inline(documentPDF, pdf)), ResponseOptions{Strict: true}); err == nil {
			t.Fatal("Gemini response document accepted")
		}
		if _, _, err := DecodeResponse(Gemini, geminiImageOutput(`{"text":"x"}`), ResponseOptions{Strict: true}); err != nil {
			t.Fatalf("plain Gemini response text rejected: %v", err)
		}
		if _, _, err := EncodeResponse(Gemini, &Response{Finish: FinishStop, Parts: []Part{{
			Kind: PartDocument, Document: &DocumentInput{MediaType: documentPDF, Data: pdf},
		}}}, ResponseOptions{Strict: true}); err == nil {
			t.Fatal("Gemini response document encoded")
		}
		stream := append([]byte("data: "), geminiImageOutput(inline(documentPDF, pdf))...)
		stream = append(stream, '\n', '\n')
		d, err := NewDecoder(Gemini)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := d.Feed(stream); err == nil {
			t.Fatal("Gemini stream document accepted")
		}
	})

	t.Run("cross_protocol_pdf_bytes", func(t *testing.T) {
		fromAnthropic := []byte(`{"model":"m1","max_tokens":64,"messages":[{"role":"user","content":[{"type":"document","source":{"type":"base64","media_type":"application/pdf","data":"` + pdf + `"}}]}]}`)
		req, _, err := DecodeRequest(AnthropicMessages, fromAnthropic, RequestOptions{Strict: true})
		if err != nil {
			t.Fatal(err)
		}
		out, _, err := EncodeRequest(Gemini, req, RequestOptions{Strict: true})
		if err != nil {
			t.Fatalf("A->G: %v", err)
		}
		if !bytes.Contains(out, []byte(`"mimeType":"application/pdf","data":"`+pdf+`"`)) {
			t.Fatalf("A->G bytes changed: %s", out)
		}

		fromGemini := []byte(`{"contents":[{"role":"user","parts":[{"inlineData":{"mimeType":"application/pdf","data":"` + pdf + `"}}]}]}`)
		req, _, err = DecodeRequest(Gemini, fromGemini, RequestOptions{Model: "m1", Strict: true})
		if err != nil {
			t.Fatal(err)
		}
		out, _, err = EncodeRequest(AnthropicMessages, req, RequestOptions{Strict: true, DefaultMaxTokens: 64})
		if err != nil {
			t.Fatalf("G->A: %v", err)
		}
		if !bytes.Contains(out, []byte(`"type":"base64","media_type":"application/pdf","data":"`+pdf+`"`)) {
			t.Fatalf("G->A bytes changed: %s", out)
		}
	})
}
