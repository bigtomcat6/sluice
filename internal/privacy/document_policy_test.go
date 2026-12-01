package privacy

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"

	"sluice/internal/protocol"
)

// documentPolicyPDF returns one valid inline PDF in data URL and bare base64
// form. The marker is a slice of the encoded bytes, so a test can use the same
// value in ordinary text and in a document slot without searching a hit
// summary for the media payload itself.
func documentPolicyPDF() (dataURL, bare, marker string) {
	bare = base64.StdEncoding.EncodeToString([]byte("%PDF-1.7\nsynthetic-document-marker\n"))
	return "data:application/pdf;base64," + bare, bare, bare[12:28]
}

func TestMediaDocumentPrivacy(t *testing.T) {
	const (
		textSentinel    = "SYNTHETIC_DOCUMENT_TEXT"
		urlSentinel     = "SYNTHETIC_DOCUMENT_URL"
		titleSentinel   = "SYNTHETIC_DOCUMENT_TITLE"
		contextSentinel = "SYNTHETIC_DOCUMENT_CONTEXT"
		toolSentinel    = "SYNTHETIC_DOCUMENT_TOOL"
	)
	dataURL, bare, mediaMarker := documentPolicyPDF()
	documentURL := "https://docs.example.test/report.pdf?signature=" + urlSentinel
	words := []string{textSentinel, urlSentinel, titleSentinel, contextSentinel, toolSentinel, mediaMarker}

	chatBody := []byte(`{"model":"m","messages":[{"role":"user","content":[` +
		`{"type":"text","text":"ordinary ` + textSentinel + `"},` +
		`{"type":"file","file":{"file_data":"` + dataURL + `","filename":"report.pdf"}}` +
		`]}]}`)

	t.Run("frozen settings still require the operator opt-in", func(t *testing.T) {
		fixture := newServiceFixture(t, func(s *Settings) { s.Words = words }, false)
		deny := fixture.svc.Freeze()
		prep, err := fixture.svc.PrepareProtocol(context.Background(), deny, RequestMeta{}, protocol.OpenAIChat, chatBody)
		if prep == nil {
			t.Fatal("denied prepare returned nil Prepared")
		}
		defer prep.Close()
		if err == nil || privacyErrorCode(t, err) != CodeBlocked || StatusCode(err) != 400 {
			t.Fatalf("expected privacy_blocked, got %v", err)
		}
		if prep.Body() != nil || prep.HasOpaqueMedia() {
			t.Fatal("denied document request kept a body or media marker")
		}
		if strings.Contains(err.Error(), urlSentinel) || strings.Contains(err.Error(), bare) {
			t.Fatal("denial error carries a document value")
		}

		fixture.update(t, func(s *Settings) { s.AllowOpaqueMedia = true })
		allow := fixture.svc.Freeze()
		prepAllow, err := fixture.svc.PrepareProtocol(context.Background(), allow, RequestMeta{}, protocol.OpenAIChat, chatBody)
		if err != nil {
			t.Fatalf("permitted document prepare failed: %v", err)
		}
		defer prepAllow.Close()
		if !prepAllow.HasOpaqueMedia() {
			t.Fatal("permitted document request has no media marker")
		}
		out := prepAllow.Body()
		if !bytes.Contains(out, []byte(dataURL)) || !bytes.Contains(out, []byte(`"filename":"report.pdf"`)) {
			t.Fatal("permitted Chat document source changed")
		}
		if bytes.Contains(out, []byte(textSentinel)) {
			t.Fatal("ordinary text was not masked")
		}
		foundText, foundMedia := false, false
		for _, hit := range prepAllow.Hits() {
			value, ok := prepAllow.Capture().Reveal(hit.ID)
			if !ok {
				continue
			}
			switch value {
			case textSentinel:
				foundText = true
			case mediaMarker, bare, urlSentinel:
				foundMedia = true
			}
		}
		if !foundText || foundMedia {
			t.Fatalf("document capture mismatch: text=%t media=%t", foundText, foundMedia)
		}

		again, err := fixture.svc.PrepareProtocol(context.Background(), deny, RequestMeta{}, protocol.OpenAIChat, chatBody)
		if again == nil {
			t.Fatal("stale frozen prepare returned nil")
		}
		defer again.Close()
		if err == nil || privacyErrorCode(t, err) != CodeBlocked {
			t.Fatalf("frozen deny handle changed: %v", err)
		}
	})

	t.Run("Enabled false and provider exemption cannot grant documents", func(t *testing.T) {
		disabled := newServiceFixture(t, nil, false)
		prep, err := disabled.svc.PrepareProtocol(context.Background(), disabled.svc.Freeze(), RequestMeta{}, protocol.OpenAIChat, chatBody)
		if prep == nil {
			t.Fatal("disabled prepare returned nil")
		}
		defer prep.Close()
		if err == nil || privacyErrorCode(t, err) != CodeBlocked {
			t.Fatalf("Enabled=false granted document media: %v", err)
		}
		if prep.Body() != nil || prep.HasOpaqueMedia() {
			t.Fatal("disabled denied document kept a body or marker")
		}

		fixture := newServiceFixture(t, func(s *Settings) {
			s.Words = words
			s.UnmaskedProviders = []string{"local"}
		}, false)
		fixture.update(t, func(s *Settings) { s.AllowOpaqueMedia = false })
		exempt := fixture.svc.Freeze()
		meta := RequestMeta{ProviderID: "local", BaseURL: "http://127.0.0.1:11434"}
		prepExempt, err := fixture.svc.PrepareProtocol(context.Background(), exempt, meta, protocol.OpenAIChat, chatBody)
		if prepExempt == nil {
			t.Fatal("exempt prepare returned nil")
		}
		defer prepExempt.Close()
		if err == nil || privacyErrorCode(t, err) != CodeBlocked {
			t.Fatalf("provider exemption granted document media: %v", err)
		}
		if prepExempt.Body() != nil {
			t.Fatal("provider-exempt denied document kept a body")
		}
	})

	t.Run("allowed documents pass through an Enabled false policy", func(t *testing.T) {
		disabled := newServiceFixture(t, nil, false)
		disabled.update(t, func(s *Settings) {
			s.AllowOpaqueMedia = true
			s.Words = []string{textSentinel}
		})
		prep, err := disabled.svc.PrepareProtocol(context.Background(), disabled.svc.Freeze(), RequestMeta{}, protocol.OpenAIChat, chatBody)
		if err != nil {
			t.Fatalf("disabled allowed document failed: %v", err)
		}
		defer prep.Close()
		if !prep.HasOpaqueMedia() {
			t.Fatal("disabled document request has no media marker")
		}
		if out := prep.Body(); !bytes.Contains(out, []byte(dataURL)) || !bytes.Contains(out, []byte(textSentinel)) {
			t.Fatal("disabled document body was rewritten")
		}
	})

	t.Run("each document source is opaque only at its exact slot", func(t *testing.T) {
		p := privacyTestPolicy(t, func(s *Settings) { s.Words = words; s.AllowOpaqueMedia = true })
		cases := []struct {
			name       string
			id         protocol.ID
			body       []byte
			scanned    []string
			opaqueURLs []string
			opaqueData string
		}{
			{
				name: "chat-inline-pdf",
				id:   protocol.OpenAIChat,
				body: chatBody,
				scanned: []string{
					"ordinary " + textSentinel,
				},
				opaqueData: dataURL,
			},
			{
				name: "responses-inline-pdf",
				id:   protocol.OpenAIResponses,
				body: []byte(`{"model":"m","input":[{"type":"message","role":"user","content":[` +
					`{"type":"input_text","text":"ordinary ` + textSentinel + `"},` +
					`{"type":"input_file","file_data":"` + dataURL + `","filename":"report.pdf"}` +
					`]}]}`),
				scanned:    []string{"ordinary " + textSentinel},
				opaqueData: dataURL,
			},
			{
				name: "responses-file-url",
				id:   protocol.OpenAIResponses,
				body: []byte(`{"model":"m","input":[{"type":"message","role":"user","content":[` +
					`{"type":"input_text","text":"ordinary ` + textSentinel + `"},` +
					`{"type":"input_file","file_url":"` + documentURL + `"}` +
					`]}]}`),
				scanned:    []string{"ordinary " + textSentinel},
				opaqueURLs: []string{documentURL},
			},
			{
				name: "anthropic-base64-pdf",
				id:   protocol.AnthropicMessages,
				body: []byte(`{"model":"m","max_tokens":16,"messages":[{"role":"user","content":[` +
					`{"type":"text","text":"ordinary ` + textSentinel + `"},` +
					`{"type":"document","source":{"type":"base64","media_type":"application/pdf","data":"` + bare + `"}}` +
					`]}]}`),
				scanned:    []string{"ordinary " + textSentinel},
				opaqueData: bare,
			},
			{
				name: "anthropic-url-document",
				id:   protocol.AnthropicMessages,
				body: []byte(`{"model":"m","max_tokens":16,"messages":[{"role":"user","content":[` +
					`{"type":"text","text":"ordinary ` + textSentinel + `"},` +
					`{"type":"document","title":"Report ` + titleSentinel + `","context":"Context ` + contextSentinel + `",` +
					`"source":{"type":"url","url":"` + documentURL + `"}}` +
					`]}]}`),
				scanned: []string{
					"ordinary " + textSentinel,
					"Report " + titleSentinel,
					"Context " + contextSentinel,
				},
				opaqueURLs: []string{documentURL},
			},
			{
				name: "gemini-inline-pdf",
				id:   protocol.Gemini,
				body: []byte(`{"contents":[{"role":"user","parts":[` +
					`{"text":"ordinary ` + textSentinel + `"},` +
					`{"inlineData":{"mimeType":"application/pdf","data":"` + bare + `"}}` +
					`]}]}`),
				scanned:    []string{"ordinary " + textSentinel},
				opaqueData: bare,
			},
		}

		for _, tc := range cases {
			tc := tc
			t.Run(tc.name, func(t *testing.T) {
				texts, err := collectProtocolTexts(tc.id, tc.body)
				if err != nil {
					t.Fatalf("collect failed: %v", err)
				}
				joined := strings.Join(texts, "\x00")
				for _, want := range tc.scanned {
					if !strings.Contains(joined, want) {
						t.Fatalf("expected scanned text is missing: %q", want)
					}
				}
				for _, want := range tc.opaqueURLs {
					if strings.Contains(joined, want) {
						t.Fatal("document URL entered the text scan")
					}
				}
				for _, absent := range []string{mediaMarker, urlSentinel, titleSentinel, contextSentinel} {
					if tc.name == "anthropic-url-document" && (absent == titleSentinel || absent == contextSentinel) {
						continue
					}
					if strings.Contains(joined, absent) {
						t.Fatalf("opaque document value %q entered the text scan", absent)
					}
				}

				prep, err := NewEngine(mustEngineStore(t), nil).MaskProtocolJSON(
					context.Background(), p, Scope{SessionHMAC: "synthetic-document-" + tc.name}, tc.id, tc.body, RequestPriority)
				if err != nil || prep == nil {
					t.Fatalf("mask failed: prep=%t err=%v", prep != nil, err)
				}
				defer prep.Close()
				if !prep.HasOpaqueMedia() {
					t.Fatal("document media marker missing")
				}
				out := prep.Body()
				if out == nil {
					t.Fatal("masked document body missing")
				}
				for _, want := range tc.opaqueURLs {
					if !bytes.Contains(out, []byte(want)) {
						t.Fatal("document URL changed")
					}
				}
				if tc.opaqueData != "" && !bytes.Contains(out, []byte(tc.opaqueData)) {
					t.Fatal("inline document bytes changed")
				}
				foundMedia := false
				foundScanned := make(map[string]bool)
				for _, hit := range prep.Hits() {
					value, ok := prep.Capture().Reveal(hit.ID)
					if !ok {
						continue
					}
					if strings.Contains(value, mediaMarker) {
						foundMedia = true
					}
					for _, sentinel := range []string{textSentinel, titleSentinel, contextSentinel} {
						if strings.Contains(value, sentinel) {
							foundScanned[sentinel] = true
						}
					}
				}
				if foundMedia {
					t.Fatal("document slot value entered capture")
				}
				if !foundScanned[textSentinel] {
					t.Fatal("ordinary text hit is missing")
				}
				if tc.name == "anthropic-url-document" &&
					(!foundScanned[titleSentinel] || !foundScanned[contextSentinel]) {
					t.Fatalf("document title/context were not scanned: %t/%t",
						foundScanned[titleSentinel], foundScanned[contextSentinel])
				}
			})
		}
	})

	t.Run("same value in text and a document URL is counted once", func(t *testing.T) {
		p := privacyTestPolicy(t, func(s *Settings) { s.Words = words; s.AllowOpaqueMedia = true })
		body := []byte(`{"model":"m","max_tokens":16,"messages":[{"role":"user","content":[` +
			`{"type":"text","text":"ordinary ` + urlSentinel + `"},` +
			`{"type":"document","source":{"type":"url","url":"` + documentURL + `"}}` +
			`]}]}`)
		prep, err := NewEngine(mustEngineStore(t), nil).MaskProtocolJSON(
			context.Background(), p, Scope{SessionHMAC: "synthetic-document-shared"}, protocol.AnthropicMessages, body, RequestPriority)
		if err != nil || prep == nil {
			t.Fatalf("shared value mask failed: prep=%t err=%v", prep != nil, err)
		}
		defer prep.Close()
		out := prep.Body()
		if !bytes.Contains(out, []byte(documentURL)) {
			t.Fatal("document URL with the shared value changed")
		}
		count := 0
		for _, hit := range prep.Hits() {
			if value, ok := prep.Capture().Reveal(hit.ID); ok && value == urlSentinel {
				count = hit.Count
			}
		}
		if count != 1 {
			t.Fatalf("shared text/document value count=%d, want 1", count)
		}
	})

	t.Run("plain text document content stays scanned", func(t *testing.T) {
		p := privacyTestPolicy(t, func(s *Settings) { s.Words = words; s.AllowOpaqueMedia = true })
		body := []byte(`{"model":"m","max_tokens":16,"messages":[{"role":"user","content":[` +
			`{"type":"document","source":{"type":"text","media_type":"text/plain","data":"inline ` + textSentinel + `"}}` +
			`]}]}`)
		prep, err := NewEngine(mustEngineStore(t), nil).MaskProtocolJSON(
			context.Background(), p, Scope{SessionHMAC: "synthetic-document-text"}, protocol.AnthropicMessages, body, RequestPriority)
		if err != nil || prep == nil {
			t.Fatalf("text document mask failed: prep=%t err=%v", prep != nil, err)
		}
		defer prep.Close()
		if !prep.HasOpaqueMedia() {
			t.Fatal("text document lost its media marker")
		}
		out := prep.Body()
		if bytes.Contains(out, []byte(textSentinel)) {
			t.Fatal("plain text document content was not scanned")
		}
		found := false
		for _, hit := range prep.Hits() {
			if value, ok := prep.Capture().Reveal(hit.ID); ok && value == textSentinel && hit.Count == 1 {
				found = true
			}
		}
		if !found {
			t.Fatal("plain text document content produced no hit")
		}
	})

	t.Run("Chat filename stays text while document bytes stay opaque", func(t *testing.T) {
		p := privacyTestPolicy(t, func(s *Settings) { s.Words = words; s.AllowOpaqueMedia = true })
		body := []byte(`{"model":"m","messages":[{"role":"user","content":[` +
			`{"type":"file","file":{"file_data":"` + dataURL + `","filename":"notes-` + titleSentinel + `.pdf"}}` +
			`]}]}`)
		prep, err := NewEngine(mustEngineStore(t), nil).MaskProtocolJSON(
			context.Background(), p, Scope{SessionHMAC: "synthetic-document-filename"}, protocol.OpenAIChat, body, RequestPriority)
		if err != nil || prep == nil {
			t.Fatalf("filename mask failed: prep=%t err=%v", prep != nil, err)
		}
		defer prep.Close()
		if !prep.HasOpaqueMedia() {
			t.Fatal("document marker missing")
		}
		out := prep.Body()
		if !bytes.Contains(out, []byte(dataURL)) {
			t.Fatal("inline document bytes changed")
		}
		if bytes.Contains(out, []byte(titleSentinel)) {
			t.Fatal("document filename was not scanned")
		}
		found := false
		for _, hit := range prep.Hits() {
			if value, ok := prep.Capture().Reveal(hit.ID); ok && value == titleSentinel && hit.Count == 1 {
				found = true
			}
		}
		if !found {
			t.Fatal("document filename produced no hit")
		}
	})

	t.Run("citations and file IDs are refused before a sendable body", func(t *testing.T) {
		fixture := newServiceFixture(t, func(s *Settings) { s.Words = words }, false)
		fixture.update(t, func(s *Settings) { s.AllowOpaqueMedia = true })
		p := fixture.svc.Freeze()
		cases := []struct {
			name string
			id   protocol.ID
			body []byte
		}{
			{
				name: "anthropic citations true",
				id:   protocol.AnthropicMessages,
				body: []byte(`{"model":"m","max_tokens":16,"messages":[{"role":"user","content":[` +
					`{"type":"document","citations":{"enabled":true},"source":{"type":"url","url":"` + documentURL + `"}}` +
					`]}]}`),
			},
			{
				name: "chat file id",
				id:   protocol.OpenAIChat,
				body: []byte(`{"model":"m","messages":[{"role":"user","content":[{"type":"file","file":{"file_id":"file-1"}}]}]}`),
			},
			{
				name: "responses file id",
				id:   protocol.OpenAIResponses,
				body: []byte(`{"model":"m","input":[{"type":"message","role":"user","content":[{"type":"input_file","file_id":"file-1"}]}]}`),
			},
			{
				name: "anthropic file source",
				id:   protocol.AnthropicMessages,
				body: []byte(`{"model":"m","max_tokens":16,"messages":[{"role":"user","content":[` +
					`{"type":"document","source":{"type":"file","file_id":"file-1"}}` +
					`]}]}`),
			},
		}
		for _, tc := range cases {
			tc := tc
			t.Run(tc.name, func(t *testing.T) {
				prep, err := fixture.svc.PrepareProtocol(context.Background(), p, RequestMeta{}, tc.id, tc.body)
				if prep == nil {
					t.Fatal("refused document prepare returned nil")
				}
				bodyOut := prep.Body()
				prep.Close()
				if err == nil || privacyErrorCode(t, err) != CodeInvalid || StatusCode(err) != 400 {
					t.Fatalf("expected privacy_invalid_request, got %v", err)
				}
				if bodyOut != nil {
					t.Fatal("refused document kept a sendable body")
				}
				if strings.Contains(err.Error(), documentURL) || strings.Contains(err.Error(), bare) {
					t.Fatal("refusal error carries a document value")
				}
			})
		}

		falseCitation := []byte(`{"model":"m","max_tokens":16,"messages":[{"role":"user","content":[` +
			`{"type":"document","citations":{"enabled":false},"source":{"type":"url","url":"` + documentURL + `"}}` +
			`]}]}`)
		prep, err := fixture.svc.PrepareProtocol(context.Background(), p, RequestMeta{}, protocol.AnthropicMessages, falseCitation)
		if err != nil {
			t.Fatalf("explicit false citation rejected: %v", err)
		}
		defer prep.Close()
		if out := prep.Body(); !bytes.Contains(out, []byte(`"citations":{"enabled":false}`)) {
			t.Fatal("explicit false citation was not preserved")
		}
	})

	t.Run("tool business keys stay text", func(t *testing.T) {
		p := privacyTestPolicy(t, func(s *Settings) { s.Words = words; s.AllowOpaqueMedia = true })
		arguments, err := json.Marshal(`{"type":"file","file":{"file_data":"data:application/pdf;base64,` + bare +
			`","file_url":"https://tool.example.test/` + urlSentinel + `"}}`)
		if err != nil {
			t.Fatalf("marshal arguments: %v", err)
		}
		body := []byte(`{"model":"m","messages":[
			{"role":"user","content":"ordinary ` + textSentinel + `"},
			{"role":"assistant","tool_calls":[{"id":"call_1","type":"function","function":{"name":"business","arguments":` + string(arguments) + `}}]}
		]}`)
		prep, err := NewEngine(mustEngineStore(t), nil).MaskProtocolJSON(
			context.Background(), p, Scope{SessionHMAC: "synthetic-document-tool"}, protocol.OpenAIChat, body, RequestPriority)
		if err != nil || prep == nil {
			t.Fatalf("tool mask failed: prep=%t err=%v", prep != nil, err)
		}
		defer prep.Close()
		if prep.HasOpaqueMedia() {
			t.Fatal("tool business document keys were treated as media")
		}
		found := map[string]bool{}
		for _, hit := range prep.Hits() {
			value, ok := prep.Capture().Reveal(hit.ID)
			if !ok {
				continue
			}
			for _, sentinel := range []string{textSentinel, urlSentinel, mediaMarker} {
				if strings.Contains(value, sentinel) {
					found[sentinel] = true
				}
			}
		}
		for _, sentinel := range []string{textSentinel, urlSentinel, mediaMarker} {
			if !found[sentinel] {
				t.Fatalf("tool business value %s was skipped", sentinel)
			}
		}
	})
}
