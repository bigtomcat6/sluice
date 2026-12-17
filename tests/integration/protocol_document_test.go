package integration

// Real-Core P2 document coverage. Requests enter the production data listener
// with the real admission, privacy, conversion and relay path; the owned fake
// upstream records the exact wire bytes. Every assertion below parses the
// upstream body independently rather than calling the codec under test.
//
// This release is native-first: Chat accepts an inline PDF file, Responses
// accepts input_file for PDF/official non-PDF documents or an ordinary
// file_url, Anthropic accepts base64/URL PDFs and the explicit text source, and
// Gemini accepts inlineData PDF. Cross Chat/Responses/Messages conversion maps
// a PDF filename/title and a Messages context text part, drops citations, and
// turns plain text into a Chat text part; Gemini still refuses that metadata.
// Provider file IDs/URIs, Chat file URLs, Office in Chat/Anthropic/Gemini,
// citations outside inline PDF/plain-text Chat and Responses conversions, and
// non-user media remain rejected before send. The fake
// upstream only proves the Router wire contract and admitted metadata; model
// document understanding is not tested.

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"sluice/internal/control"
	"sluice/internal/credentials"
	"sluice/internal/privacy"
	"sluice/internal/protocol"
)

const (
	documentTextSentinel    = "DOCUMENT_CORE_TEXT_SENTINEL"
	documentPrivateSentinel = "DOCUMENT_CORE_PRIVATE_SENTINEL"
)

// documentPart is one interleaved text or document fixture. data is canonical
// bare base64 for PDFs (and for Responses text files); textData is the raw
// Anthropic text source. Nothing is converted by the fixture itself.
type documentPart struct {
	text      string
	mediaType string
	data      string
	textData  string
	url       string
	filename  string
	title     string
	context   string
	detail    string
	citations *bool
	bare      bool
}

func documentTextPart(text string) documentPart { return documentPart{text: text} }

func documentPDFPart(data []byte, filename string, bare bool) documentPart {
	return documentPart{
		mediaType: "application/pdf",
		data:      base64.StdEncoding.EncodeToString(data),
		filename:  filename,
		bare:      bare,
	}
}

func documentPDFDataPart(encoded, filename string) documentPart {
	return documentPart{mediaType: "application/pdf", data: encoded, filename: filename}
}

func documentURLPart(url, filename string) documentPart {
	return documentPart{url: url, filename: filename}
}

func documentTextDocumentPart(text, filename, title, context string, citations *bool) documentPart {
	return documentPart{
		mediaType: "text/plain",
		data:      base64.StdEncoding.EncodeToString([]byte(text)),
		textData:  text,
		filename:  filename,
		title:     title,
		context:   context,
		citations: citations,
	}
}

func documentBool(value bool) *bool { return &value }

func documentPDFBytes(tag string) []byte {
	return []byte("%PDF-1.7\n%" + tag + "\n1 0 obj\n<< /Type /Catalog >>\nendobj\ntrailer\n<< /Root 1 0 R >>\n%%EOF\n")
}

func documentWireDataURL(mediaType, data string) string {
	return "data:" + mediaType + ";base64," + data
}

func documentCoreBody(t *testing.T, in protocol.ID, stream bool, parts ...documentPart) []byte {
	t.Helper()
	switch in {
	case protocol.OpenAIChat:
		var content []any
		for _, p := range parts {
			if p.text != "" {
				content = append(content, map[string]any{"type": "text", "text": p.text})
				continue
			}
			if p.url != "" || p.mediaType != "application/pdf" {
				t.Fatalf("Chat fixture only carries inline PDF files")
			}
			file := map[string]any{}
			if p.bare {
				file["file_data"] = p.data
			} else {
				file["file_data"] = documentWireDataURL(p.mediaType, p.data)
			}
			if p.filename != "" {
				file["filename"] = p.filename
			}
			content = append(content, map[string]any{"type": "file", "file": file})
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
			block := map[string]any{"type": "input_file"}
			if p.url != "" {
				block["file_url"] = p.url
			} else {
				data := p.data
				if p.textData != "" {
					data = base64.StdEncoding.EncodeToString([]byte(p.textData))
				}
				block["file_data"] = documentWireDataURL(p.mediaType, data)
			}
			if p.filename != "" {
				block["filename"] = p.filename
			}
			if p.detail != "" {
				block["detail"] = p.detail
			}
			content = append(content, block)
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
			switch {
			case p.url != "":
				source["type"], source["url"] = "url", p.url
			case p.textData != "":
				source["type"], source["media_type"], source["data"] = "text", "text/plain", p.textData
			default:
				source["type"], source["media_type"], source["data"] = "base64", p.mediaType, p.data
			}
			block := map[string]any{"type": "document", "source": source}
			if p.title != "" {
				block["title"] = p.title
			}
			if p.context != "" {
				block["context"] = p.context
			}
			if p.citations != nil {
				block["citations"] = map[string]any{"enabled": *p.citations}
			}
			content = append(content, block)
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
			if p.url != "" || p.mediaType != "application/pdf" || p.filename != "" {
				t.Fatalf("Gemini fixture only carries inline PDF data")
			}
			geminiParts = append(geminiParts, map[string]any{
				"inlineData": map[string]any{"mimeType": p.mediaType, "data": p.data},
			})
		}
		return wireJSON(map[string]any{
			"systemInstruction": map[string]any{"parts": []any{map[string]any{"text": protocolTextSystem}}},
			"contents":          []any{map[string]any{"role": "user", "parts": geminiParts}},
			"generationConfig":  map[string]any{"maxOutputTokens": 128},
		})
	}
	t.Fatalf("unsupported document fixture protocol %s", in)
	return nil
}

type documentWirePart struct {
	kind             string
	text             string
	mediaType        string
	data             string
	textData         string
	url              string
	filename         string
	title            string
	context          string
	detail           string
	hasFilename      bool
	hasTitle         bool
	hasContext       bool
	hasDetail        bool
	citationsPresent bool
	citationsEnabled bool
}

func documentWireDataURLFormat(t *testing.T, raw string) (mediaType, data string, dataURL bool) {
	t.Helper()
	if !strings.HasPrefix(raw, "data:") {
		return "application/pdf", raw, false
	}
	meta, payload, ok := strings.Cut(raw, ",")
	if !ok || !strings.HasSuffix(meta, ";base64") {
		t.Fatalf("target document data URL is malformed: %q", raw)
	}
	return strings.TrimSuffix(strings.TrimPrefix(meta, "data:"), ";base64"), payload, true
}

func documentRawString(t *testing.T, obj map[string]json.RawMessage, key string) (string, bool) {
	t.Helper()
	raw, ok := obj[key]
	if !ok || string(raw) == "null" {
		return "", false
	}
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		t.Fatalf("target field %q is not a string: %s", key, raw)
	}
	return value, true
}

func documentTargetParts(t *testing.T, out protocol.ID, body []byte) []documentWirePart {
	t.Helper()
	var top map[string]json.RawMessage
	if err := json.Unmarshal(body, &top); err != nil {
		t.Fatalf("target body is not JSON: %v", err)
	}
	var parts []documentWirePart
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
			var blocks []map[string]json.RawMessage
			if err := json.Unmarshal(message.Content, &blocks); err != nil {
				t.Fatal(err)
			}
			for _, block := range blocks {
				kind, _ := documentRawString(t, block, "type")
				if kind == "text" {
					text, _ := documentRawString(t, block, "text")
					parts = append(parts, documentWirePart{kind: "text", text: text})
					continue
				}
				if kind != "file" {
					parts = append(parts, documentWirePart{kind: kind})
					continue
				}
				rawFile, ok := block["file"]
				if !ok {
					t.Fatal("target file block has no file")
				}
				var file map[string]json.RawMessage
				if err := json.Unmarshal(rawFile, &file); err != nil {
					t.Fatal(err)
				}
				ref, _ := documentRawString(t, file, "file_data")
				mediaType, data, _ := documentWireDataURLFormat(t, ref)
				part := documentWirePart{kind: "document", mediaType: mediaType, data: data}
				part.filename, part.hasFilename = documentRawString(t, file, "filename")
				parts = append(parts, part)
			}
		}
	case protocol.OpenAIResponses:
		var input []struct {
			Type    string          `json:"type"`
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		}
		if err := json.Unmarshal(top["input"], &input); err != nil {
			t.Fatal(err)
		}
		for _, item := range input {
			if item.Type != "message" || item.Role != "user" || len(item.Content) == 0 {
				continue
			}
			var blocks []map[string]json.RawMessage
			if err := json.Unmarshal(item.Content, &blocks); err != nil {
				t.Fatal(err)
			}
			for _, block := range blocks {
				kind, _ := documentRawString(t, block, "type")
				if kind == "input_text" || kind == "text" {
					text, _ := documentRawString(t, block, "text")
					parts = append(parts, documentWirePart{kind: "text", text: text})
					continue
				}
				if kind != "input_file" {
					parts = append(parts, documentWirePart{kind: kind})
					continue
				}
				part := documentWirePart{kind: "document"}
				if raw, ok := block["file_data"]; ok && string(raw) != "null" {
					var dataURL string
					if err := json.Unmarshal(raw, &dataURL); err != nil {
						t.Fatal(err)
					}
					part.mediaType, part.data, _ = documentWireDataURLFormat(t, dataURL)
				}
				if raw, ok := block["file_url"]; ok && string(raw) != "null" {
					var fileURL string
					if err := json.Unmarshal(raw, &fileURL); err != nil {
						t.Fatal(err)
					}
					part.url = fileURL
				}
				part.filename, part.hasFilename = documentRawString(t, block, "filename")
				part.detail, part.hasDetail = documentRawString(t, block, "detail")
				parts = append(parts, part)
			}
		}
	case protocol.AnthropicMessages:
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
			var blocks []map[string]json.RawMessage
			if err := json.Unmarshal(message.Content, &blocks); err != nil {
				t.Fatal(err)
			}
			for _, block := range blocks {
				kind, _ := documentRawString(t, block, "type")
				if kind == "text" {
					text, _ := documentRawString(t, block, "text")
					parts = append(parts, documentWirePart{kind: "text", text: text})
					continue
				}
				if kind != "document" {
					parts = append(parts, documentWirePart{kind: kind})
					continue
				}
				rawSource, ok := block["source"]
				if !ok {
					t.Fatal("target document block has no source")
				}
				var source map[string]json.RawMessage
				if err := json.Unmarshal(rawSource, &source); err != nil {
					t.Fatal(err)
				}
				sourceType, _ := documentRawString(t, source, "type")
				part := documentWirePart{kind: "document"}
				switch sourceType {
				case "url":
					part.url, _ = documentRawString(t, source, "url")
				case "text":
					part.mediaType, _ = documentRawString(t, source, "media_type")
					part.textData, _ = documentRawString(t, source, "data")
				default:
					part.mediaType, _ = documentRawString(t, source, "media_type")
					part.data, _ = documentRawString(t, source, "data")
				}
				part.title, part.hasTitle = documentRawString(t, block, "title")
				part.context, part.hasContext = documentRawString(t, block, "context")
				if raw, ok := block["citations"]; ok && string(raw) != "null" {
					part.citationsPresent = true
					var citations map[string]json.RawMessage
					if err := json.Unmarshal(raw, &citations); err != nil {
						t.Fatal(err)
					}
					if rawEnabled, ok := citations["enabled"]; ok {
						if err := json.Unmarshal(rawEnabled, &part.citationsEnabled); err != nil {
							t.Fatal(err)
						}
					}
				}
				parts = append(parts, part)
			}
		}
	case protocol.Gemini:
		var contents []struct {
			Role  string          `json:"role"`
			Parts json.RawMessage `json:"parts"`
		}
		if err := json.Unmarshal(top["contents"], &contents); err != nil {
			t.Fatal(err)
		}
		for _, content := range contents {
			if content.Role != "user" || len(content.Parts) == 0 {
				continue
			}
			var blocks []map[string]json.RawMessage
			if err := json.Unmarshal(content.Parts, &blocks); err != nil {
				t.Fatal(err)
			}
			for _, block := range blocks {
				if text, ok := documentRawString(t, block, "text"); ok {
					parts = append(parts, documentWirePart{kind: "text", text: text})
					continue
				}
				rawInline, ok := block["inlineData"]
				if !ok {
					parts = append(parts, documentWirePart{kind: "other"})
					continue
				}
				var inline map[string]json.RawMessage
				if err := json.Unmarshal(rawInline, &inline); err != nil {
					t.Fatal(err)
				}
				part := documentWirePart{kind: "document"}
				part.mediaType, _ = documentRawString(t, inline, "mimeType")
				part.data, _ = documentRawString(t, inline, "data")
				parts = append(parts, part)
			}
		}
	}
	return parts
}

// documentRequireParts asserts the exact ordered text/document sequence and the
// admitted metadata. A document URL or inline byte string is never rewritten.
func documentRequireParts(t *testing.T, out protocol.ID, body []byte, want []documentPart) {
	t.Helper()
	got := documentTargetParts(t, out, body)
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
		if part.kind != "document" {
			t.Fatalf("target %s part %d kind=%q want document", out, i, part.kind)
		}
		if expected.url != "" {
			if part.url != expected.url || part.data != "" || part.textData != "" {
				t.Fatalf("target %s document %d URL changed: %+v", out, i, part)
			}
		} else {
			if part.mediaType != expected.mediaType {
				t.Fatalf("target %s document %d media type=%q want %q", out, i, part.mediaType, expected.mediaType)
			}
			if expected.mediaType == "text/plain" && out == protocol.AnthropicMessages {
				if part.textData != expected.textData {
					t.Fatalf("target %s text document %d changed: %+v", out, i, part)
				}
			} else if part.data != expected.data {
				t.Fatalf("target %s document %d data changed: %+v", out, i, part)
			}
		}
		switch out {
		case protocol.OpenAIChat:
			if part.hasFilename != (expected.filename != "") || part.filename != expected.filename {
				t.Fatalf("target %s document %d filename=%q present=%v want %q", out, i, part.filename, part.hasFilename, expected.filename)
			}
		case protocol.OpenAIResponses:
			if part.hasFilename != (expected.filename != "") || part.filename != expected.filename {
				t.Fatalf("target %s document %d filename=%q present=%v want %q", out, i, part.filename, part.hasFilename, expected.filename)
			}
			if part.hasDetail != (expected.detail != "") || part.detail != expected.detail {
				t.Fatalf("target %s document %d detail=%q present=%v want %q", out, i, part.detail, part.hasDetail, expected.detail)
			}
		case protocol.AnthropicMessages:
			if part.hasTitle != (expected.title != "") || part.title != expected.title {
				t.Fatalf("target %s document %d title=%q present=%v want %q", out, i, part.title, part.hasTitle, expected.title)
			}
			if part.hasContext != (expected.context != "") || part.context != expected.context {
				t.Fatalf("target %s document %d context=%q present=%v want %q", out, i, part.context, part.hasContext, expected.context)
			}
			if part.citationsPresent != (expected.citations != nil) {
				t.Fatalf("target %s document %d citations present=%v want=%v", out, i, part.citationsPresent, expected.citations != nil)
			}
			if expected.citations != nil && part.citationsEnabled != *expected.citations {
				t.Fatalf("target %s document %d citations enabled=%v want=%v", out, i, part.citationsEnabled, *expected.citations)
			}
		case protocol.Gemini:
			if part.hasFilename || part.hasTitle || part.hasContext || part.citationsPresent {
				t.Fatalf("target %s document %d has unsupported metadata: %+v", out, i, part)
			}
		}
	}
}

func documentRequireRoundTrip(t *testing.T, in, out protocol.ID, parts []documentPart) {
	t.Helper()
	f := newProtocolCore(t, in, out)
	protocolMediaPrivacy(t, f, true, true, nil)
	for _, stream := range []bool{false, true} {
		before := len(f.Upstream.Sends())
		if stream {
			setStreamReply(t, f, protocolUpstreamResponse(out, false, true), out)
		} else {
			setJSONReply(t, f, protocolUpstreamResponse(out, false, false))
		}
		status, _, raw := f.SendClient(t, in, stream, protocolSessionID, documentCoreBody(t, in, stream, parts...))
		requireClientSuccess(t, status, raw)
		if stream {
			view := protocolStreamView(t, in, raw)
			if view.Text != protocolTextFinal || !view.Terminal {
				t.Fatalf("stream response text=%q terminal=%v", view.Text, view.Terminal)
			}
		} else if view := protocolResponseView(t, in, raw); view.Text != protocolTextFinal {
			t.Fatalf("JSON response text=%q", view.Text)
		}
		sends := f.Upstream.Sends()
		if len(sends) != before+1 {
			t.Fatalf("%s->%s stream=%v sends=%d want=1", in, out, stream, len(sends)-before)
		}
		documentRequireParts(t, out, sends[before].Body, parts)
	}
}

func documentRequirePrivacyBlocked(t *testing.T, f *protocolCoreFixture) {
	t.Helper()
	status, raw := f.Control(t, "POST", control.HistoryQueryPath, []byte(`{"endpoint":"build","limit":5}`))
	if status != http.StatusOK {
		t.Fatalf("history query status=%d body=%s", status, raw)
	}
	var page control.HistoryPage
	if err := json.Unmarshal(raw, &page); err != nil {
		t.Fatalf("history query: %v %s", err, raw)
	}
	for _, item := range page.Items {
		if item.ErrorCode != nil && *item.ErrorCode == "privacy_blocked" {
			return
		}
	}
	t.Fatalf("document request did not record privacy_blocked: %s", raw)
}

func documentRequireRejected(t *testing.T, in, out protocol.ID, body []byte) {
	t.Helper()
	f := newProtocolCore(t, in, out)
	protocolMediaPrivacy(t, f, true, true, nil)
	before := len(f.Upstream.Sends())
	status, _, raw := f.SendClient(t, in, false, protocolSessionID, body)
	requireRejectedBeforeSend(t, status, raw, before, len(f.Upstream.Sends()), documentPrivateSentinel)
	requireNoHistoryRows(t, f)
}

func TestMediaCoreDocuments(t *testing.T) {
	t.Run("native_chat_pdf_fidelity", func(t *testing.T) {
		first := documentPDFPart(documentPDFBytes("chat-first"), "first.pdf", false)
		second := documentPDFPart(documentPDFBytes("chat-second"), "second.pdf", true)
		parts := []documentPart{
			documentTextPart("before"),
			first,
			documentTextPart("middle"),
			second,
			documentTextPart("after"),
		}
		documentRequireRoundTrip(t, protocol.OpenAIChat, protocol.OpenAIChat, parts)
	})

	t.Run("native_responses_documents", func(t *testing.T) {
		pdf := documentPDFPart(documentPDFBytes("responses-pdf"), "report.pdf", false)
		pdf.detail = "high"
		text := documentTextDocumentPart("plain responses document", "notes.txt", "", "", nil)
		linked := documentURLPart("https://docs.example.test/a.pdf?signature="+documentPrivateSentinel+"&keep=%2F", "linked.pdf")
		parts := []documentPart{
			documentTextPart("before"),
			pdf,
			documentTextPart("middle"),
			text,
			documentTextPart("between"),
			linked,
			documentTextPart("after"),
		}
		documentRequireRoundTrip(t, protocol.OpenAIResponses, protocol.OpenAIResponses, parts)
	})

	t.Run("native_anthropic_documents", func(t *testing.T) {
		base := documentPDFPart(documentPDFBytes("anthropic-base"), "", false)
		base.title = "Base PDF"
		base.context = "First context"
		linked := documentURLPart("https://docs.example.test/b.pdf?signature="+documentPrivateSentinel+"&x=%2F", "")
		linked.title = "Linked PDF"
		linked.context = "Second context"
		plain := documentTextDocumentPart("explicit anthropic text", "", "Notes", "Plain context", documentBool(false))
		parts := []documentPart{
			documentTextPart("before"),
			base,
			documentTextPart("middle"),
			linked,
			documentTextPart("between"),
			plain,
			documentTextPart("after"),
		}
		documentRequireRoundTrip(t, protocol.AnthropicMessages, protocol.AnthropicMessages, parts)
	})

	t.Run("anthropic_unknown_citation_field_is_stripped", func(t *testing.T) {
		const unknownValue = "DOCUMENT_CORE_CITATION_MODE_SENTINEL"
		document := documentPDFPart(documentPDFBytes("citation-unknown"), "", false)
		document.citations = documentBool(false)
		f := newProtocolCore(t, protocol.AnthropicMessages, protocol.AnthropicMessages)
		protocolMediaPrivacy(t, f, true, true, nil)
		setJSONReply(t, f, protocolUpstreamResponse(protocol.AnthropicMessages, false, false))
		body := wireJSON(map[string]any{
			"model": protocolRouteID, "max_tokens": 64,
			"messages": []any{map[string]any{"role": "user", "content": []any{
				map[string]any{"type": "text", "text": documentPrivateSentinel},
				map[string]any{"type": "document", "citations": map[string]any{"enabled": false, "mode": unknownValue}, "source": map[string]any{
					"type": "base64", "media_type": "application/pdf", "data": document.data,
				}},
			}}},
		})
		before := len(f.Upstream.Sends())
		status, _, raw := f.SendClient(t, protocol.AnthropicMessages, false, protocolSessionID, body)
		requireClientSuccess(t, status, raw)
		sends := f.Upstream.Sends()
		if len(sends) != before+1 {
			t.Fatalf("unknown citation field sends=%d want=1", len(sends)-before)
		}
		documentRequireParts(t, protocol.AnthropicMessages, sends[before].Body, []documentPart{
			documentTextPart(documentPrivateSentinel),
			document,
		})
		if bytes.Contains(sends[before].Body, []byte(`"mode"`)) || bytes.Contains(sends[before].Body, []byte(unknownValue)) {
			t.Fatalf("unknown citation field was forwarded: %s", sends[before].Body)
		}
		if bytes.Contains(raw, []byte(unknownValue)) {
			t.Fatalf("unknown citation field leaked to the client: %s", raw)
		}
	})

	t.Run("native_gemini_pdf", func(t *testing.T) {
		first := documentPDFPart(documentPDFBytes("gemini-first"), "", false)
		second := documentPDFPart(documentPDFBytes("gemini-second"), "", false)
		parts := []documentPart{
			documentTextPart("before"),
			first,
			documentTextPart("middle"),
			second,
			documentTextPart("after"),
		}
		documentRequireRoundTrip(t, protocol.Gemini, protocol.Gemini, parts)
	})

	t.Run("expressible_cross_protocol", func(t *testing.T) {
		// Chat and Responses both carry inline PDF data plus an optional
		// filename, so this conversion has no admitted metadata loss.
		f := newProtocolCore(t, protocol.OpenAIChat, protocol.OpenAIResponses)
		protocolMediaPrivacy(t, f, true, true, nil)
		setJSONReply(t, f, protocolUpstreamResponse(protocol.OpenAIResponses, false, false))
		parts := []documentPart{
			documentTextPart("cross"),
			documentPDFPart(documentPDFBytes("cross-pdf"), "cross.pdf", false),
		}
		before := len(f.Upstream.Sends())
		status, _, raw := f.SendClient(t, protocol.OpenAIChat, false, protocolSessionID, documentCoreBody(t, protocol.OpenAIChat, false, parts...))
		requireClientSuccess(t, status, raw)
		sends := f.Upstream.Sends()
		if len(sends) != before+1 {
			t.Fatalf("cross-protocol sends=%d", len(sends)-before)
		}
		documentRequireParts(t, protocol.OpenAIResponses, sends[before].Body, parts)
	})

	t.Run("citations_closure", func(t *testing.T) {
		nonPDF := documentPDFPart(documentPDFBytes("citation"), "", false)
		nonPDF.title = documentPrivateSentinel
		nonPDF.context = "context"
		// Same-wire Messages keeps its old refusal for enabled citations.
		nonPDF.citations = documentBool(true)
		body := documentCoreBody(t, protocol.AnthropicMessages, false, documentTextPart("reads "+documentPrivateSentinel), nonPDF)
		documentRequireRejected(t, protocol.AnthropicMessages, protocol.AnthropicMessages, body)
	})

	t.Run("cross_protocol_metadata_loss", func(t *testing.T) {
		pdf := documentPDFBytes("metadata")
		chatFile := documentPDFPart(pdf, documentPrivateSentinel+".pdf", false)
		anthropicTitle := documentPDFPart(pdf, "", false)
		anthropicTitle.title = documentPrivateSentinel
		anthropicTitle.context = "private context"
		responsesDetail := documentPDFPart(pdf, documentPrivateSentinel+".pdf", false)
		responsesDetail.detail = "high"
		responsesText := documentTextDocumentPart("plain text", documentPrivateSentinel+".txt", "", "", nil)
		messagesURLMeta := documentPart{url: "https://docs.example.test/a.pdf", title: "Doc", context: "Notes", citations: documentBool(false)}
		responsesURLName := documentPart{url: "https://docs.example.test/a.pdf", filename: "report.pdf"}
		cases := []struct {
			name string
			in   protocol.ID
			out  protocol.ID
			body []byte
		}{
			{"chat_filename_to_gemini", protocol.OpenAIChat, protocol.Gemini,
				documentCoreBody(t, protocol.OpenAIChat, false, documentTextPart("x"), chatFile)},
			{"responses_detail_to_chat", protocol.OpenAIResponses, protocol.OpenAIChat,
				documentCoreBody(t, protocol.OpenAIResponses, false, documentTextPart("x"), responsesDetail)},
			{"anthropic_title_to_gemini", protocol.AnthropicMessages, protocol.Gemini,
				documentCoreBody(t, protocol.AnthropicMessages, false, documentTextPart("x"), anthropicTitle)},
			{"responses_text_to_gemini", protocol.OpenAIResponses, protocol.Gemini,
				documentCoreBody(t, protocol.OpenAIResponses, false, documentTextPart("x"), responsesText)},
			{"messages_url_metadata_to_responses", protocol.AnthropicMessages, protocol.OpenAIResponses,
				documentCoreBody(t, protocol.AnthropicMessages, false, documentTextPart("x"), messagesURLMeta)},
			{"responses_url_filename_to_messages", protocol.OpenAIResponses, protocol.AnthropicMessages,
				documentCoreBody(t, protocol.OpenAIResponses, false, documentTextPart("x"), responsesURLName)},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				documentRequireRejected(t, tc.in, tc.out, tc.body)
			})
		}
	})

	t.Run("cross_protocol_metadata_mapping", func(t *testing.T) {
		pdf := documentPDFBytes("metadata")
		chatFile := documentPDFPart(pdf, documentPrivateSentinel+".pdf", false)
		anthropicTitle := documentPDFPart(pdf, "", false)
		anthropicTitle.title = documentPrivateSentinel
		anthropicTitle.context = "private context"
		anthropicFalse := documentPDFPart(pdf, "", false)
		anthropicFalse.citations = documentBool(false)
		responsesText := documentTextDocumentPart("plain text", documentPrivateSentinel+".txt", "", "", nil)

		t.Run("chat_filename_to_anthropic", func(t *testing.T) {
			f := newProtocolCore(t, protocol.OpenAIChat, protocol.AnthropicMessages)
			protocolMediaPrivacy(t, f, true, true, nil)
			setJSONReply(t, f, protocolUpstreamResponse(protocol.AnthropicMessages, false, false))
			body := documentCoreBody(t, protocol.OpenAIChat, false, documentTextPart("x"), chatFile)
			status, _, raw := f.SendClient(t, protocol.OpenAIChat, false, protocolSessionID, body)
			requireClientSuccess(t, status, raw)
			sends := f.Upstream.Sends()
			if len(sends) == 0 {
				t.Fatal("Chat filename to Messages sent nothing")
			}
			documentRequireParts(t, protocol.AnthropicMessages, sends[len(sends)-1].Body, []documentPart{
				documentTextPart("x"),
				{mediaType: "application/pdf", data: chatFile.data, title: chatFile.filename},
			})
		})

		for _, out := range []protocol.ID{protocol.OpenAIResponses, protocol.OpenAIChat} {
			t.Run("anthropic_title_to_"+string(out), func(t *testing.T) {
				f := newProtocolCore(t, protocol.AnthropicMessages, out)
				protocolMediaPrivacy(t, f, true, true, nil)
				setJSONReply(t, f, protocolUpstreamResponse(out, false, false))
				body := documentCoreBody(t, protocol.AnthropicMessages, false, documentTextPart("x"), anthropicTitle)
				status, _, raw := f.SendClient(t, protocol.AnthropicMessages, false, protocolSessionID, body)
				requireClientSuccess(t, status, raw)
				sends := f.Upstream.Sends()
				if len(sends) != 1 {
					t.Fatalf("%s Anthropic title sends=%d want=1", out, len(sends))
				}
				target := sends[0].Body
				documentRequireParts(t, out, target, []documentPart{
					documentTextPart("x"),
					documentTextPart("private context"),
					{mediaType: "application/pdf", data: anthropicTitle.data, filename: documentPrivateSentinel + ".pdf"},
				})
				if bytes.Contains(target, []byte("citations")) {
					t.Fatalf("%s target carried a citations flag: %s", out, target)
				}
			})
		}

		t.Run("anthropic_citations_to_responses", func(t *testing.T) {
			for _, tc := range []struct {
				name    string
				enabled bool
			}{{"enabled_true", true}, {"disabled", false}} {
				t.Run(tc.name, func(t *testing.T) {
					f := newProtocolCore(t, protocol.AnthropicMessages, protocol.OpenAIResponses)
					protocolMediaPrivacy(t, f, true, true, nil)
					setJSONReply(t, f, protocolUpstreamResponse(protocol.OpenAIResponses, false, false))
					part := anthropicFalse
					part.citations = documentBool(tc.enabled)
					body := documentCoreBody(t, protocol.AnthropicMessages, false, documentTextPart("x"), part)
					status, _, raw := f.SendClient(t, protocol.AnthropicMessages, false, protocolSessionID, body)
					requireClientSuccess(t, status, raw)
					sends := f.Upstream.Sends()
					if len(sends) != 1 {
						t.Fatalf("Anthropic citations %s to Responses sends=%d want=1", tc.name, len(sends))
					}
					if bytes.Contains(sends[0].Body, []byte("citations")) {
						t.Fatalf("Responses carried citations: %s", sends[0].Body)
					}
					documentRequireParts(t, protocol.OpenAIResponses, sends[0].Body, []documentPart{
						documentTextPart("x"),
						{mediaType: "application/pdf", data: anthropicFalse.data},
					})
				})
			}
		})

		t.Run("responses_text_to_chat", func(t *testing.T) {
			f := newProtocolCore(t, protocol.OpenAIResponses, protocol.OpenAIChat)
			protocolMediaPrivacy(t, f, true, true, nil)
			setJSONReply(t, f, protocolUpstreamResponse(protocol.OpenAIChat, false, false))
			body := documentCoreBody(t, protocol.OpenAIResponses, false, documentTextPart("x"), responsesText)
			status, _, raw := f.SendClient(t, protocol.OpenAIResponses, false, protocolSessionID, body)
			requireClientSuccess(t, status, raw)
			sends := f.Upstream.Sends()
			if len(sends) != 1 {
				t.Fatalf("Responses text to Chat sends=%d want=1", len(sends))
			}
			documentRequireParts(t, protocol.OpenAIChat, sends[0].Body, []documentPart{
				documentTextPart("x"),
				documentTextPart(documentPrivateSentinel + ".txt\nplain text"),
			})
		})

		t.Run("anthropic_text_citations_to_chat_and_responses", func(t *testing.T) {
			for _, enabled := range []bool{true, false} {
				for _, stream := range []bool{false, true} {
					for _, out := range []protocol.ID{protocol.OpenAIChat, protocol.OpenAIResponses} {
						t.Run(fmt.Sprintf("%s_citations_%v_stream_%v", out, enabled, stream), func(t *testing.T) {
							f := newProtocolCore(t, protocol.AnthropicMessages, out)
							protocolMediaPrivacy(t, f, true, true, nil)
							if stream {
								setStreamReply(t, f, protocolUpstreamResponse(out, false, true), out)
							} else {
								setJSONReply(t, f, protocolUpstreamResponse(out, false, false))
							}
							part := documentTextDocumentPart("plain text", "", "Notes", "Plain context", documentBool(enabled))
							body := documentCoreBody(t, protocol.AnthropicMessages, stream, documentTextPart("x"), part)
							status, _, raw := f.SendClient(t, protocol.AnthropicMessages, stream, protocolSessionID, body)
							requireClientSuccess(t, status, raw)
							sends := f.Upstream.Sends()
							if len(sends) != 1 {
								t.Fatalf("Anthropic text citations=%v stream=%v to %s sends=%d want=1", enabled, stream, out, len(sends))
							}
							target := sends[0].Body
							if bytes.Contains(target, []byte("citations")) {
								t.Fatalf("Anthropic text citations=%v stream=%v to %s carried citations: %s", enabled, stream, out, target)
							}
							want := []documentPart{documentTextPart("x"), documentTextPart("Plain context")}
							if out == protocol.OpenAIChat {
								want = append(want, documentTextPart("Notes\nplain text"))
							} else {
								want = append(want, documentPart{
									mediaType: "text/plain",
									data:      base64.StdEncoding.EncodeToString([]byte("plain text")),
									filename:  "Notes",
								})
							}
							documentRequireParts(t, out, target, want)
						})
					}
				}
			}
		})
	})

	t.Run("file_reference_and_shape_rejections", func(t *testing.T) {
		pdf := base64.StdEncoding.EncodeToString(documentPDFBytes("reject"))
		docx := base64.StdEncoding.EncodeToString([]byte("PK\x03\x04synthetic office bytes"))
		text := base64.StdEncoding.EncodeToString([]byte("plain text"))
		cases := []struct {
			name string
			in   protocol.ID
			out  protocol.ID
			body []byte
		}{
			{"chat_file_url", protocol.OpenAIChat, protocol.OpenAIChat, wireJSON(map[string]any{
				"model": protocolRouteID, "max_tokens": 64, "messages": []any{map[string]any{"role": "user", "content": []any{
					map[string]any{"type": "text", "text": documentPrivateSentinel},
					map[string]any{"type": "file", "file": map[string]any{"file_url": "https://docs.example.test/a.pdf", "filename": documentPrivateSentinel + ".pdf"}},
				}}},
			})},
			{"chat_file_id", protocol.OpenAIChat, protocol.OpenAIChat, wireJSON(map[string]any{
				"model": protocolRouteID, "max_tokens": 64, "messages": []any{map[string]any{"role": "user", "content": []any{
					map[string]any{"type": "text", "text": documentPrivateSentinel},
					map[string]any{"type": "file", "file": map[string]any{"file_id": "file-abc"}},
				}}},
			})},
			{"chat_office", protocol.OpenAIChat, protocol.OpenAIChat, wireJSON(map[string]any{
				"model": protocolRouteID, "max_tokens": 64, "messages": []any{map[string]any{"role": "user", "content": []any{
					map[string]any{"type": "text", "text": documentPrivateSentinel},
					map[string]any{"type": "file", "file": map[string]any{
						"file_data": "data:application/vnd.openxmlformats-officedocument.wordprocessingml.document;base64," + docx,
						"filename":  "a.docx",
					}},
				}}},
			})},
			{"chat_assistant_file", protocol.OpenAIChat, protocol.OpenAIChat, wireJSON(map[string]any{
				"model": protocolRouteID, "max_tokens": 64, "messages": []any{
					map[string]any{"role": "user", "content": documentPrivateSentinel},
					map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "file", "file": map[string]any{
						"file_data": documentWireDataURL("application/pdf", pdf),
					}}}},
				},
			})},
			{"chat_system_file", protocol.OpenAIChat, protocol.OpenAIChat, wireJSON(map[string]any{
				"model": protocolRouteID, "max_tokens": 64, "messages": []any{
					map[string]any{"role": "system", "content": []any{map[string]any{"type": "file", "file": map[string]any{
						"file_data": documentWireDataURL("application/pdf", pdf),
					}}}},
					map[string]any{"role": "user", "content": documentPrivateSentinel},
				},
			})},
			{"chat_tool_file", protocol.OpenAIChat, protocol.OpenAIChat, wireJSON(map[string]any{
				"model": protocolRouteID, "max_tokens": 64, "messages": []any{
					map[string]any{"role": "user", "content": documentPrivateSentinel},
					map[string]any{"role": "tool", "tool_call_id": "call_x", "content": []any{map[string]any{"type": "file", "file": map[string]any{
						"file_data": documentWireDataURL("application/pdf", pdf),
					}}}},
				},
			})},
			{"responses_file_id", protocol.OpenAIResponses, protocol.OpenAIResponses, wireJSON(map[string]any{
				"model": protocolRouteID, "max_output_tokens": 64, "input": []any{map[string]any{"type": "message", "role": "user", "content": []any{
					map[string]any{"type": "input_text", "text": documentPrivateSentinel},
					map[string]any{"type": "input_file", "file_id": "file-abc"},
				}}},
			})},
			{"responses_provider_file_url", protocol.OpenAIResponses, protocol.OpenAIResponses, wireJSON(map[string]any{
				"model": protocolRouteID, "max_output_tokens": 64, "input": []any{map[string]any{"type": "message", "role": "user", "content": []any{
					map[string]any{"type": "input_text", "text": documentPrivateSentinel},
					map[string]any{"type": "input_file", "file_url": "https://api.openai.com/v1/files/file-abc/content"},
				}}},
			})},
			{"responses_bare_file_data", protocol.OpenAIResponses, protocol.OpenAIResponses, wireJSON(map[string]any{
				"model": protocolRouteID, "max_output_tokens": 64, "input": []any{map[string]any{"type": "message", "role": "user", "content": []any{
					map[string]any{"type": "input_text", "text": documentPrivateSentinel},
					map[string]any{"type": "input_file", "file_data": pdf, "filename": "a.pdf"},
				}}},
			})},
			{"responses_two_sources", protocol.OpenAIResponses, protocol.OpenAIResponses, wireJSON(map[string]any{
				"model": protocolRouteID, "max_output_tokens": 64, "input": []any{map[string]any{"type": "message", "role": "user", "content": []any{
					map[string]any{"type": "input_text", "text": documentPrivateSentinel},
					map[string]any{"type": "input_file", "file_data": documentWireDataURL("application/pdf", pdf), "file_url": "https://docs.example.test/a.pdf"},
				}}},
			})},
			{"responses_assistant_file", protocol.OpenAIResponses, protocol.OpenAIResponses, wireJSON(map[string]any{
				"model": protocolRouteID, "max_output_tokens": 64, "input": []any{
					map[string]any{"type": "message", "role": "user", "content": []any{map[string]any{"type": "input_text", "text": documentPrivateSentinel}}},
					map[string]any{"type": "message", "role": "assistant", "content": []any{map[string]any{"type": "input_file", "file_data": documentWireDataURL("application/pdf", pdf)}}},
				},
			})},
			{"responses_function_output_file", protocol.OpenAIResponses, protocol.OpenAIResponses, wireJSON(map[string]any{
				"model": protocolRouteID, "max_output_tokens": 64, "input": []any{
					map[string]any{"type": "message", "role": "user", "content": []any{map[string]any{"type": "input_text", "text": documentPrivateSentinel}}},
					map[string]any{"type": "function_call_output", "call_id": "call_x", "output": []any{map[string]any{"type": "input_file", "file_data": documentWireDataURL("application/pdf", pdf)}}},
				},
			})},
			{"responses_text_detail", protocol.OpenAIResponses, protocol.OpenAIResponses, wireJSON(map[string]any{
				"model": protocolRouteID, "max_output_tokens": 64, "input": []any{map[string]any{"type": "message", "role": "user", "content": []any{
					map[string]any{"type": "input_text", "text": documentPrivateSentinel},
					map[string]any{"type": "input_file", "file_data": documentWireDataURL("text/plain", text), "filename": "a.txt", "detail": "high"},
				}}},
			})},
			{"anthropic_file_source", protocol.AnthropicMessages, protocol.AnthropicMessages, wireJSON(map[string]any{
				"model": protocolRouteID, "max_tokens": 64, "messages": []any{map[string]any{"role": "user", "content": []any{
					map[string]any{"type": "text", "text": documentPrivateSentinel},
					map[string]any{"type": "document", "source": map[string]any{"type": "file", "file_id": "file-abc"}},
				}}},
			})},
			{"anthropic_container_upload", protocol.AnthropicMessages, protocol.AnthropicMessages, wireJSON(map[string]any{
				"model": protocolRouteID, "max_tokens": 64, "messages": []any{map[string]any{"role": "user", "content": []any{
					map[string]any{"type": "text", "text": documentPrivateSentinel},
					map[string]any{"type": "document", "source": map[string]any{"type": "container_upload", "file_id": "file-abc"}},
				}}},
			})},
			{"anthropic_base64_text", protocol.AnthropicMessages, protocol.AnthropicMessages, wireJSON(map[string]any{
				"model": protocolRouteID, "max_tokens": 64, "messages": []any{map[string]any{"role": "user", "content": []any{
					map[string]any{"type": "text", "text": documentPrivateSentinel},
					map[string]any{"type": "document", "source": map[string]any{"type": "base64", "media_type": "text/plain", "data": text}},
				}}},
			})},
			{"anthropic_provider_file_url", protocol.AnthropicMessages, protocol.AnthropicMessages, wireJSON(map[string]any{
				"model": protocolRouteID, "max_tokens": 64, "messages": []any{map[string]any{"role": "user", "content": []any{
					map[string]any{"type": "text", "text": documentPrivateSentinel},
					map[string]any{"type": "document", "source": map[string]any{"type": "url", "url": "https://api.anthropic.com/v1/files/file-abc/content"}},
				}}},
			})},
			{"anthropic_assistant_document", protocol.AnthropicMessages, protocol.AnthropicMessages, wireJSON(map[string]any{
				"model": protocolRouteID, "max_tokens": 64, "messages": []any{
					map[string]any{"role": "user", "content": documentPrivateSentinel},
					map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "document", "source": map[string]any{
						"type": "base64", "media_type": "application/pdf", "data": pdf,
					}}}},
				},
			})},
			{"anthropic_system_document", protocol.AnthropicMessages, protocol.AnthropicMessages, wireJSON(map[string]any{
				"model": protocolRouteID, "max_tokens": 64,
				"system": []any{map[string]any{"type": "document", "source": map[string]any{
					"type": "base64", "media_type": "application/pdf", "data": pdf,
				}}},
				"messages": []any{map[string]any{"role": "user", "content": documentPrivateSentinel}},
			})},
			{"anthropic_tool_result_document", protocol.AnthropicMessages, protocol.AnthropicMessages, wireJSON(map[string]any{
				"model": protocolRouteID, "max_tokens": 64, "messages": []any{map[string]any{"role": "user", "content": []any{
					map[string]any{"type": "text", "text": documentPrivateSentinel},
					map[string]any{"type": "tool_result", "tool_use_id": "call_x", "content": []any{map[string]any{
						"type": "document", "source": map[string]any{"type": "text", "media_type": "text/plain", "data": "hidden"},
					}}},
				}}},
			})},
			{"anthropic_citations_null", protocol.AnthropicMessages, protocol.AnthropicMessages, wireJSON(map[string]any{
				"model": protocolRouteID, "max_tokens": 64, "messages": []any{map[string]any{"role": "user", "content": []any{
					map[string]any{"type": "text", "text": documentPrivateSentinel},
					map[string]any{"type": "document", "citations": nil, "source": map[string]any{
						"type": "base64", "media_type": "application/pdf", "data": pdf,
					}},
				}}},
			})},
			{"gemini_file_data", protocol.Gemini, protocol.Gemini, wireJSON(map[string]any{
				"contents": []any{map[string]any{"role": "user", "parts": []any{
					map[string]any{"text": documentPrivateSentinel},
					map[string]any{"fileData": map[string]any{"mimeType": "application/pdf", "fileUri": "gs://bucket/a.pdf"}},
				}}}, "generationConfig": map[string]any{"maxOutputTokens": 64},
			})},
			{"gemini_office_inline", protocol.Gemini, protocol.Gemini, wireJSON(map[string]any{
				"contents": []any{map[string]any{"role": "user", "parts": []any{
					map[string]any{"text": documentPrivateSentinel},
					map[string]any{"inlineData": map[string]any{"mimeType": "application/vnd.openxmlformats-officedocument.wordprocessingml.document", "data": docx}},
				}}}, "generationConfig": map[string]any{"maxOutputTokens": 64},
			})},
			{"gemini_text_inline", protocol.Gemini, protocol.Gemini, wireJSON(map[string]any{
				"contents": []any{map[string]any{"role": "user", "parts": []any{
					map[string]any{"text": documentPrivateSentinel},
					map[string]any{"inlineData": map[string]any{"mimeType": "text/plain", "data": text}},
				}}}, "generationConfig": map[string]any{"maxOutputTokens": 64},
			})},
			{"gemini_model_document", protocol.Gemini, protocol.Gemini, wireJSON(map[string]any{
				"contents": []any{
					map[string]any{"role": "user", "parts": []any{map[string]any{"text": documentPrivateSentinel}}},
					map[string]any{"role": "model", "parts": []any{map[string]any{"inlineData": map[string]any{"mimeType": "application/pdf", "data": pdf}}}},
				}, "generationConfig": map[string]any{"maxOutputTokens": 64},
			})},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				documentRequireRejected(t, tc.in, tc.out, tc.body)
			})
		}
	})

	t.Run("default_permission_and_exemption", func(t *testing.T) {
		valid := map[protocol.ID][]byte{
			protocol.OpenAIChat:      documentCoreBody(t, protocol.OpenAIChat, false, documentTextPart(documentPrivateSentinel), documentPDFPart(documentPDFBytes("deny-chat"), documentPrivateSentinel+".pdf", false)),
			protocol.OpenAIResponses: documentCoreBody(t, protocol.OpenAIResponses, false, documentTextPart(documentPrivateSentinel), documentPDFPart(documentPDFBytes("deny-responses"), documentPrivateSentinel+".pdf", false)),
			protocol.AnthropicMessages: documentCoreBody(t, protocol.AnthropicMessages, false, documentTextPart(documentPrivateSentinel), func() documentPart {
				p := documentPDFPart(documentPDFBytes("deny-anthropic"), "", false)
				p.title = documentPrivateSentinel
				return p
			}()),
			protocol.Gemini: documentCoreBody(t, protocol.Gemini, false, documentTextPart(documentPrivateSentinel), documentPDFPart(documentPDFBytes("deny-gemini"), "", false)),
		}
		for _, inDesc := range protocol.All() {
			in := inDesc.ID
			if inDesc.Family != protocol.FamilyConversation || in == protocol.Ollama {
				continue
			}
			t.Run(string(in), func(t *testing.T) {
				f := newProtocolCore(t, in, in)
				protocolMediaPrivacy(t, f, true, false, nil)
				before := len(f.Upstream.Sends())
				status, _, raw := f.SendClient(t, in, false, protocolSessionID, valid[in])
				if status != http.StatusBadRequest {
					t.Fatalf("default media permission status=%d body=%s", status, raw)
				}
				if len(f.Upstream.Sends()) != before {
					t.Fatal("default media permission dispatched")
				}
				if bytes.Contains(raw, []byte(documentPrivateSentinel)) {
					t.Fatalf("denial leaked request values: %s", raw)
				}
				documentRequirePrivacyBlocked(t, f)
			})
		}
		t.Run("provider_exemption", func(t *testing.T) {
			f := newProtocolCore(t, protocol.AnthropicMessages, protocol.AnthropicMessages)
			protocolMediaPrivacy(t, f, true, false, func(settings *privacy.Settings) {
				settings.UnmaskedProviders = []string{"target"}
			})
			before := len(f.Upstream.Sends())
			status, _, raw := f.SendClient(t, protocol.AnthropicMessages, false, protocolSessionID, valid[protocol.AnthropicMessages])
			if status != http.StatusBadRequest {
				t.Fatalf("provider exemption granted documents status=%d body=%s", status, raw)
			}
			if len(f.Upstream.Sends()) != before {
				t.Fatal("provider exemption dispatched a document")
			}
			if bytes.Contains(raw, []byte(documentPrivateSentinel)) {
				t.Fatalf("provider exemption denial leaked values: %s", raw)
			}
			documentRequirePrivacyBlocked(t, f)
		})
		t.Run("overlay_added_document", func(t *testing.T) {
			f := newProtocolCore(t, protocol.Gemini, protocol.Gemini)
			protocolMediaPrivacy(t, f, true, false, nil)
			overlay, err := json.Marshal([]any{map[string]any{"role": "user", "parts": []any{
				map[string]any{"text": documentPrivateSentinel},
				map[string]any{"inlineData": map[string]any{
					"mimeType": "application/pdf",
					"data":     base64.StdEncoding.EncodeToString(documentPDFBytes("overlay-document")),
				}},
			}}})
			if err != nil {
				t.Fatal(err)
			}
			f.Stop()
			doc := f.doc
			doc.Links[0].Body = map[string]json.RawMessage{"contents": overlay}
			if _, err := credentials.WriteRouter(filepath.Join(f.StateDir, "router.json"), doc); err != nil {
				t.Fatal(err)
			}
			f.Restart(t)
			before := len(f.Upstream.Sends())
			status, _, raw := f.SendClient(t, protocol.Gemini, false, protocolSessionID,
				documentCoreBody(t, protocol.Gemini, false, documentTextPart(documentPrivateSentinel)))
			if status != http.StatusBadRequest {
				t.Fatalf("overlay document without permission status=%d body=%s", status, raw)
			}
			if len(f.Upstream.Sends()) != before {
				t.Fatal("overlay-introduced document dispatched without permission")
			}
			if bytes.Contains(raw, []byte(documentPrivateSentinel)) {
				t.Fatalf("overlay denial leaked values: %s", raw)
			}
			documentRequirePrivacyBlocked(t, f)
		})
	})

	t.Run("unexpected_response_citations", func(t *testing.T) {
		f := newProtocolCore(t, protocol.AnthropicMessages, protocol.AnthropicMessages)
		protocolMediaPrivacy(t, f, true, true, nil)
		body := documentCoreBody(t, protocol.AnthropicMessages, false,
			documentTextPart("read"), documentPDFPart(documentPDFBytes("response-citation"), "", false))
		setJSONReply(t, f, wireJSON(map[string]any{
			"id": "msg_up", "type": "message", "role": "assistant", "model": protocolWireModel,
			"content": []any{map[string]any{
				"type": "text", "text": protocolTextFinal,
				"citations": []any{map[string]any{"type": "char_location", "cited_text": documentPrivateSentinel}},
			}},
			"stop_reason": "end_turn", "stop_sequence": nil,
			"usage": map[string]any{"input_tokens": 11, "cache_creation_input_tokens": 0, "cache_read_input_tokens": 0, "output_tokens": 7},
		}))
		before := len(f.Upstream.Sends())
		status, _, raw := f.SendClient(t, protocol.AnthropicMessages, false, protocolSessionID, body)
		if status == http.StatusOK {
			t.Fatalf("unexpected response citations became a success: %s", raw)
		}
		if len(f.Upstream.Sends()) != before+1 {
			t.Fatalf("unexpected response citations sends=%d want=1", len(f.Upstream.Sends())-before)
		}
		if bytes.Contains(raw, []byte(documentPrivateSentinel)) {
			t.Fatalf("response citations leaked cited text: %s", raw)
		}
	})

	t.Run("unexpected_response_document", func(t *testing.T) {
		f := newProtocolCore(t, protocol.AnthropicMessages, protocol.AnthropicMessages)
		protocolMediaPrivacy(t, f, true, true, nil)
		body := documentCoreBody(t, protocol.AnthropicMessages, false,
			documentTextPart("read"), documentPDFPart(documentPDFBytes("response-document"), "", false))
		setJSONReply(t, f, wireJSON(map[string]any{
			"id": "msg_up", "type": "message", "role": "assistant", "model": protocolWireModel,
			"content": []any{map[string]any{
				"type": "document",
				"source": map[string]any{
					"type": "base64", "media_type": "application/pdf",
					"data": base64.StdEncoding.EncodeToString(documentPDFBytes("output-document")),
				},
			}},
			"stop_reason": "end_turn", "stop_sequence": nil,
			"usage": map[string]any{"input_tokens": 11, "cache_creation_input_tokens": 0, "cache_read_input_tokens": 0, "output_tokens": 7},
		}))
		before := len(f.Upstream.Sends())
		status, _, raw := f.SendClient(t, protocol.AnthropicMessages, false, protocolSessionID, body)
		if status == http.StatusOK {
			t.Fatalf("unexpected response document became a success: %s", raw)
		}
		if len(f.Upstream.Sends()) != before+1 {
			t.Fatalf("unexpected response document sends=%d want=1", len(f.Upstream.Sends())-before)
		}
	})

	t.Run("unexpected_stream_citations", func(t *testing.T) {
		f := newProtocolCore(t, protocol.AnthropicMessages, protocol.AnthropicMessages)
		protocolMediaPrivacy(t, f, true, true, nil)
		body := documentCoreBody(t, protocol.AnthropicMessages, true,
			documentTextPart("read"), documentPDFPart(documentPDFBytes("stream-citation"), "", false))
		stream := `event: message_start` + "\n" +
			`data: {"type":"message_start","message":{"id":"msg_up","model":"wire-large","role":"assistant","content":[],"usage":{"input_tokens":11,"cache_creation_input_tokens":0,"cache_read_input_tokens":0,"output_tokens":7}}}` + "\n\n" +
			`event: content_block_start` + "\n" +
			`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}` + "\n\n" +
			`event: content_block_delta` + "\n" +
			`data: {"type":"content_block_delta","index":0,"delta":{"type":"citations_delta","citation":{"type":"char_location","cited_text":"` + documentPrivateSentinel + `"}}}` + "\n\n" +
			`event: message_stop` + "\n" +
			`data: {"type":"message_stop"}` + "\n\n"
		f.Upstream.SetReply(func(w http.ResponseWriter, _ *http.Request) {
			d, _ := protocol.Lookup(protocol.AnthropicMessages)
			w.Header().Set("Content-Type", d.StreamContentType)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(stream))
		})
		before := len(f.Upstream.Sends())
		status, _, raw, _ := f.DoRaw(t, f.DataAddr, "POST", protocolRoutes(protocol.AnthropicMessages, true),
			protocolHeaders(protocol.AnthropicMessages, protocolSessionID), body)
		if len(f.Upstream.Sends()) != before+1 {
			t.Fatalf("stream citations sends=%d want=1", len(f.Upstream.Sends())-before)
		}
		if status == http.StatusOK {
			if view := protocolStreamView(t, protocol.AnthropicMessages, raw); view.Terminal {
				t.Fatalf("citations_delta stream produced a successful terminal: %s", raw)
			}
		}
		if bytes.Contains(raw, []byte(documentPrivateSentinel)) {
			t.Fatalf("citations_delta leaked cited text: %s", raw)
		}
	})

	t.Run("privacy_opaque_documents", func(t *testing.T) {
		t.Run("anthropic_url", func(t *testing.T) {
			marker := "DOCUMENT_PRIVACY_URL_MARKER"
			f := newProtocolCore(t, protocol.AnthropicMessages, protocol.AnthropicMessages)
			protocolMediaPrivacy(t, f, true, true, func(settings *privacy.Settings) {
				settings.Words = []string{marker}
			})
			setJSONReply(t, f, protocolUpstreamResponse(protocol.AnthropicMessages, false, false))
			wire := "https://docs.example.test/a.pdf?signature=" + marker + "&keep=%2F"
			parts := []documentPart{
				documentTextPart("ordinary " + marker),
				documentURLPart(wire, ""),
			}
			status, _, raw := f.SendClient(t, protocol.AnthropicMessages, false, protocolSessionID,
				documentCoreBody(t, protocol.AnthropicMessages, false, parts...))
			requireClientSuccess(t, status, raw)
			sends := f.Upstream.Sends()
			targetParts := documentTargetParts(t, protocol.AnthropicMessages, sends[len(sends)-1].Body)
			if len(targetParts) != 2 || targetParts[0].kind != "text" ||
				targetParts[0].text == marker || !strings.Contains(targetParts[0].text, "{{") {
				t.Fatalf("ordinary text was not masked: %+v", targetParts)
			}
			if targetParts[1].url != wire {
				t.Fatalf("signed document URL changed: %q", targetParts[1].url)
			}
			mediaRequireJournalTextOnly(t, f, marker)
		})
		t.Run("chat_inline", func(t *testing.T) {
			marker := "DOCUMENT_PRIVACY_INLINE_MARKER"
			encoded := base64.StdEncoding.EncodeToString(append(documentPDFBytes("privacy-inline"), []byte(marker)...))
			f := newProtocolCore(t, protocol.OpenAIChat, protocol.OpenAIChat)
			protocolMediaPrivacy(t, f, true, true, func(settings *privacy.Settings) {
				settings.Words = []string{marker}
			})
			setJSONReply(t, f, protocolUpstreamResponse(protocol.OpenAIChat, false, false))
			parts := []documentPart{
				documentTextPart("ordinary " + marker),
				documentPDFDataPart(encoded, "privacy.pdf"),
			}
			status, _, raw := f.SendClient(t, protocol.OpenAIChat, false, protocolSessionID,
				documentCoreBody(t, protocol.OpenAIChat, false, parts...))
			requireClientSuccess(t, status, raw)
			sends := f.Upstream.Sends()
			targetParts := documentTargetParts(t, protocol.OpenAIChat, sends[len(sends)-1].Body)
			if len(targetParts) != 2 || targetParts[0].kind != "text" ||
				targetParts[0].text == marker || !strings.Contains(targetParts[0].text, "{{") {
				t.Fatalf("ordinary text was not masked: %+v", targetParts)
			}
			if targetParts[1].kind != "document" || targetParts[1].data != encoded {
				t.Fatalf("inline document bytes changed: %+v", targetParts[1])
			}
			mediaRequireJournalTextOnly(t, f, marker)
		})
	})

	t.Run("budget", func(t *testing.T) {
		t.Run("four_mib_document_payload_stays_unavailable", func(t *testing.T) {
			marker := "DOCUMENT_BUDGET_MARKER"
			encoded := base64.StdEncoding.EncodeToString(append(documentPDFBytes("budget"), []byte(strings.Repeat("b", 2<<20))...))
			f := newProtocolCore(t, protocol.OpenAIChat, protocol.OpenAIChat)
			protocolMediaPrivacy(t, f, true, true, func(settings *privacy.Settings) {
				settings.Words = []string{marker}
			})
			setJSONReply(t, f, protocolUpstreamResponse(protocol.OpenAIChat, false, false))
			body := documentSizedChatBody(t, (4<<20)+1, encoded, marker)
			// This checks document masking and payload unavailability, not
			// request latency. Race instrumentation or a CPU-restricted CI
			// host can exceed the fixture's usual 10s client budget while
			// processing the legal 4 MiB document; keep this wait bounded.
			f.Client.Timeout = waitBudget(60 * time.Second)
			status, _, raw := f.SendClient(t, protocol.OpenAIChat, false, protocolSessionID, body)
			requireClientSuccess(t, status, raw)
			mediaRequireJournalTextOnly(t, f, marker)
		})
		t.Run("over_injected_hard_cap_rejected_zero_send", func(t *testing.T) {
			t.Setenv("ROUTER_TEST_REQUEST_HARD_CAP", "65536")
			encoded := base64.StdEncoding.EncodeToString(documentPDFBytes("over-budget"))
			f := newProtocolCore(t, protocol.OpenAIChat, protocol.OpenAIChat)
			protocolMediaPrivacy(t, f, true, true, nil)
			body := documentSizedChatBody(t, 65537, encoded, documentTextSentinel)
			before := len(f.Upstream.Sends())
			status, _, raw := f.SendClient(t, protocol.OpenAIChat, false, protocolSessionID, body)
			if status != http.StatusRequestEntityTooLarge {
				t.Fatalf("over-cap document status=%d body=%s", status, raw)
			}
			if len(f.Upstream.Sends()) != before {
				t.Fatal("over-cap document dispatched upstream")
			}
			requireNoHistoryRows(t, f)
		})
	})
}

func documentSizedChatBody(t *testing.T, target int, encoded, marker string) []byte {
	t.Helper()
	filler := "ordinary " + marker
	for attempts := 0; attempts < 6; attempts++ {
		parts := []documentPart{
			documentTextPart(filler),
			documentPDFDataPart(encoded, "sized.pdf"),
		}
		body := documentCoreBody(t, protocol.OpenAIChat, false, parts...)
		diff := target - len(body)
		if diff == 0 {
			return body
		}
		if diff > 0 {
			filler += strings.Repeat("a", diff)
			continue
		}
		if len(filler)+diff < len("ordinary ")+len(marker) {
			t.Fatalf("document budget fixture cannot reach %d bytes", target)
		}
		filler = filler[:len(filler)+diff]
	}
	t.Fatalf("document budget fixture did not converge")
	return nil
}
