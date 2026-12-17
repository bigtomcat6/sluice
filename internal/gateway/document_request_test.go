package gateway

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"

	"sluice/internal/configured"
	"sluice/internal/protocol"
	"sluice/internal/requestbudget"
)

func TestSelectedChatNormalizesUserMedia(t *testing.T) {
	const png = "iVBORw0KGgo="
	dataURL, bare := documentAdmissionPDF()
	route := configured.Route{API: "openai-compatible", UpstreamModel: "wire", Limit: configured.Limit{Output: 1000}}
	for _, tc := range []struct{ name, part, want string }{
		{"escaped_pdf_field", `{"type":"file","file":{"file_\u0064ata":"` + bare + `"}}`, `"file_data":"` + dataURL + `","filename":"document.pdf"`},
		{"named_text_file", `{"type":"file","file":{"file_data":"data:text/plain;base64,SGVsbG8=","filename":"note.txt"}}`, `"text":"note.txt\nHello"`},
		{"image_label", `{"type":"image_url","image_url":{"url":"data:image/jpg;base64,` + png + `","detail":"low"}}`, `"url":"data:image/png;base64,` + png + `"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := selectedChatRequest(t, `{"model":"router","messages":[{"role":"user","content":[`+tc.part+`]}]}`)
			body, err := ValidateSelectedRequest(req, route)
			if err != nil || !bytes.Contains(body, []byte(tc.want)) {
				t.Fatalf("selected body = %s, err = %v", body, err)
			}
			if tc.name == "image_label" {
				cached, err := EvaluateCandidateReuse(&RequestEvaluationCache{}, req, reuseEvaluationRoute("wire"), RequestBudget{Output: 100})
				if err != nil || !bytes.Contains(cached.Body, []byte(tc.want)) || !bytes.Contains(cached.Body, []byte(`"detail":"low"`)) {
					t.Fatalf("cached selected body = %s, err = %v", cached.Body, err)
				}
			}
		})
	}
}

// documentAdmissionPDF returns one valid inline PDF data URL and the bare
// base64 form the Chat wire slot carries.
func documentAdmissionPDF() (dataURL, encoded string) {
	encoded = base64.StdEncoding.EncodeToString([]byte("%PDF-1.7\nsynthetic-router-document\n"))
	return "data:application/pdf;base64," + encoded, encoded
}

type documentAdmissionPart struct {
	Type string `json:"type"`
	Text string `json:"text"`
	File struct {
		FileData string `json:"file_data"`
		Filename string `json:"filename"`
	} `json:"file"`
}

func documentAdmissionContent(t *testing.T, body json.RawMessage) []documentAdmissionPart {
	t.Helper()
	top := selectedBodyTop(t, body)
	var messages []struct {
		Content json.RawMessage `json:"content"`
	}
	if err := json.Unmarshal(top["messages"], &messages); err != nil || len(messages) != 1 {
		t.Fatalf("decode messages: %v", err)
	}
	var parts []documentAdmissionPart
	if err := json.Unmarshal(messages[0].Content, &parts); err != nil {
		t.Fatalf("decode content: %v", err)
	}
	return parts
}

func TestMediaDocumentAdmission(t *testing.T) {
	dataURL, encoded := documentAdmissionPDF()
	chatTarget := configured.Route{API: "openai-compatible", UpstreamModel: "wire", Limit: configured.Limit{Output: 1000}}

	userFile := func(file string) string {
		return `{"model":"router","messages":[{"role":"user","content":[` +
			`{"type":"text","text":"before"},` + file + `,` +
			`{"type":"text","text":"after"}]}]}`
	}

	t.Run("chat raw inline PDF keeps its source and order", func(t *testing.T) {
		valid := `{"type":"file","file":{"file_data":"` + dataURL + `","filename":"report.pdf"}}`
		req, err := ValidateRequest([]byte(userFile(valid)))
		if err != nil {
			t.Fatalf("valid user PDF rejected: %v", err)
		}
		body, err := ValidateSelectedRequest(req, chatTarget)
		if err != nil {
			t.Fatalf("valid user PDF not selected: %v", err)
		}
		parts := documentAdmissionContent(t, body)
		if len(parts) != 3 || parts[0].Type != "text" || parts[0].Text != "before" ||
			parts[1].Type != "file" || parts[1].File.FileData != dataURL ||
			parts[1].File.Filename != "report.pdf" ||
			parts[2].Type != "text" || parts[2].Text != "after" {
			t.Fatalf("Chat raw document source or order changed: %+v", parts)
		}
	})

	t.Run("chat accepts a bare PDF base64 source", func(t *testing.T) {
		valid := `{"type":"file","file":{"file_data":"` + encoded + `"}}`
		req, err := ValidateRequest([]byte(userFile(valid)))
		if err != nil {
			t.Fatalf("bare PDF source rejected: %v", err)
		}
		body, err := ValidateSelectedRequest(req, chatTarget)
		if err != nil {
			t.Fatalf("bare PDF source not selected: %v", err)
		}
		parts := documentAdmissionContent(t, body)
		if len(parts) != 3 || parts[1].File.FileData != dataURL || parts[1].File.Filename != "document.pdf" {
			t.Fatalf("bare PDF source was not normalized to the canonical Chat file: %+v", parts)
		}
	})

	t.Run("chat admission rejects unsupported document forms", func(t *testing.T) {
		cases := []struct {
			name string
			body string
			code string
		}{
			{"system file", `{"model":"router","messages":[{"role":"system","content":[{"type":"file","file":{"file_data":"` + dataURL + `"}}]}]}`, CodeUnsupportedContent},
			{"assistant file", `{"model":"router","messages":[{"role":"assistant","content":[{"type":"file","file":{"file_data":"` + dataURL + `"}}]}]}`, CodeUnsupportedContent},
			{"tool file", `{"model":"router","messages":[` +
				`{"role":"assistant","content":null,"tool_calls":[{"id":"one","type":"function","function":{"name":"f","arguments":""}}]},` +
				`{"role":"tool","tool_call_id":"one","content":[{"type":"file","file":{"file_data":"` + dataURL + `"}}]}]}`, CodeUnsupportedContent},
			{"file id", `{"model":"router","messages":[{"role":"user","content":[{"type":"file","file":{"file_id":"file-1"}}]}]}`, ""},
			{"file url", `{"model":"router","messages":[{"role":"user","content":[{"type":"file","file":{"file_url":"https://example.test/r.pdf"}}]}]}`, ""},
			{"null filename", `{"model":"router","messages":[{"role":"user","content":[{"type":"file","file":{"file_data":"` + dataURL + `","filename":null}}]}]}`, CodeUnsupportedContent},
			{"non-PDF data URL", `{"model":"router","messages":[{"role":"user","content":[{"type":"file","file":{"file_data":"data:image/png;base64,` + encoded + `"}}]}]}`, CodeUnsupportedContent},
			{"non-PDF office data URL", `{"model":"router","messages":[{"role":"user","content":[{"type":"file","file":{"file_data":"data:application/vnd.openxmlformats-officedocument.wordprocessingml.document;base64,` + encoded + `"}}]}]}`, CodeUnsupportedContent},
			{"PDF signature mismatch", `{"model":"router","messages":[{"role":"user","content":[{"type":"file","file":{"file_data":"data:application/pdf;base64,AA=="}}]}]}`, CodeInvalidMessages},
			{"invalid base64", `{"model":"router","messages":[{"role":"user","content":[{"type":"file","file":{"file_data":"data:application/pdf;base64,SYNTHETIC"}}]}]}`, CodeInvalidMessages},
			{"missing file object", `{"model":"router","messages":[{"role":"user","content":[{"type":"file"}]}]}`, CodeInvalidMessages},
			{"file value not object", `{"model":"router","messages":[{"role":"user","content":[{"type":"file","file":"data"}]}]}`, CodeInvalidMessages},
			{"unknown document part", `{"model":"router","messages":[{"role":"user","content":[{"type":"document","source":{"type":"url","url":"https://example.test/r.pdf"}}]}]}`, CodeUnsupportedContent},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				req, err := ValidateRequest([]byte(tc.body))
				if err == nil || req.Body != nil {
					t.Fatalf("unsupported document shape admitted: %+v", req)
				}
				// Known-but-unsupported file sources keep the refusal; the exact
				// classification belongs to the production media owner.
				if tc.code != "" {
					wantSelectedCode(t, err, tc.code)
				}
			})
		}
	})

	t.Run("overlay documents are audited on the effective body", func(t *testing.T) {
		plain := selectedChatRequest(t, `{"model":"router","messages":[{"role":"user","content":"plain"}]}`)
		introduce := chatTarget
		introduce.ModelBody = map[string]json.RawMessage{"messages": json.RawMessage(
			`[{"role":"user","content":[{"type":"file","file":{"file_data":"` + dataURL + `","filename":"report.pdf"}}]}]`)}
		body, err := ValidateSelectedRequest(plain, introduce)
		if err != nil {
			t.Fatalf("overlay document rejected: %v", err)
		}
		if parts := documentAdmissionContent(t, body); len(parts) != 1 ||
			parts[0].Type != "file" || parts[0].File.FileData != dataURL {
			t.Fatalf("overlay document changed: %+v", parts)
		}

		for _, tc := range []struct {
			name, messages string
		}{
			{"file id", `[{"role":"user","content":[{"type":"file","file":{"file_id":"file-1"}}]}]`},
			{"invalid PDF", `[{"role":"user","content":[{"type":"file","file":{"file_data":"data:application/pdf;base64,AA=="}}]}]`},
			{"assistant document", `[{"role":"assistant","content":[{"type":"file","file":{"file_data":"` + dataURL + `"}}]}]`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				route := chatTarget
				route.ProviderBody = map[string]json.RawMessage{"messages": json.RawMessage(tc.messages)}
				body, err := ValidateSelectedRequest(plain, route)
				if err == nil || body != nil {
					t.Fatalf("overlay introduced an unsupported document: %s", body)
				}
				wantSelectedCode(t, err, CodeUnsupportedContent)
			})
		}
	})

	t.Run("native document URLs refuse encoded provider resources", func(t *testing.T) {
		responsesTarget := configured.Route{API: "openai-responses", UpstreamModel: "wire", Limit: configured.Limit{Output: 1000}}
		messagesTarget := configured.Route{API: "anthropic-messages", UpstreamModel: "wire", Limit: configured.Limit{Output: 1000}}
		encoded := []string{
			"https://api.openai.com/v1/%66iles/file-abc/content",
			"https://api.anthropic.com/v1/%66iles/file-abc/content",
			"https://generativelanguage.googleapis.com/v1beta/%66iles/abc",
		}
		for _, ref := range encoded {
			responses := nativeRequest(t, configured.RequestContext{Protocol: protocol.OpenAIResponses},
				`{"model":"router","input":[{"type":"message","role":"user","content":[{"type":"input_file","file_url":"`+ref+`"}]}]}`)
			if body, err := ValidateSelectedRequest(responses, responsesTarget); err == nil || body != nil {
				t.Fatalf("Responses admitted encoded provider document %q: %s", ref, body)
			} else {
				wantSelectedCode(t, err, CodeUnsupportedFeature)
			}
			messages := nativeRequest(t, configured.RequestContext{Protocol: protocol.AnthropicMessages},
				`{"model":"router","max_tokens":10,"messages":[{"role":"user","content":[{"type":"document","source":{"type":"url","url":"`+ref+`"}}]}]}`)
			if body, err := ValidateSelectedRequest(messages, messagesTarget); err == nil || body != nil {
				t.Fatalf("Messages admitted encoded provider document %q: %s", ref, body)
			} else {
				wantSelectedCode(t, err, CodeUnsupportedFeature)
			}
		}
	})

	t.Run("unknown document siblings are stripped", func(t *testing.T) {
		for _, part := range []string{
			`{"type":"file","file":{"file_data":"` + dataURL + `","detail":"high"}}`,
			`{"type":"file","note":"x","file":{"file_data":"` + dataURL + `"}}`,
		} {
			req, err := ValidateRequest([]byte(userFile(part)))
			if err != nil {
				t.Fatalf("unknown document sibling blocked admission: %v", err)
			}
			body, err := ValidateSelectedRequest(req, chatTarget)
			if err != nil {
				t.Fatalf("unknown document sibling blocked selection: %v", err)
			}
			if bytes.Contains(body, []byte(`"detail"`)) || bytes.Contains(body, []byte(`"note"`)) {
				t.Fatalf("unknown document sibling reached the target: %s", body)
			}
			if parts := documentAdmissionContent(t, body); len(parts) != 3 || parts[1].File.FileData != dataURL {
				t.Fatalf("known document data lost beside a stripped sibling: %+v", parts)
			}
		}
	})

	t.Run("effective document body keeps the request budget", func(t *testing.T) {
		// A small injected bound exercises the same boundary without allocating
		// a production-sized body. Overlay assembly reserves a covering bound of
		// the admitted body plus one MiB of slack, so half the cap is the largest
		// body whose envelope still fits. `user` is a known Chat member, so it
		// survives C4b's unknown-member strip and still pads the selected body.
		const cap = int64(4 << 20)
		limits := requestbudget.Limits{HardCap: cap}
		base := userFile(`{"type":"file","file":{"file_data":"` + dataURL + `","filename":"report.pdf"}}`)
		base = strings.Replace(base, `{"model":"router",`, `{"model":"router","user":"",`, 1)
		pad := int(cap/2) - len(base)
		if pad < 0 {
			t.Fatal("document fixture exceeds the injected budget before padding")
		}
		body := strings.Replace(base, `"user":""`, `"user":"`+strings.Repeat("a", pad)+`"`, 1)
		if len(body) != int(cap/2) {
			t.Fatalf("document fixture is %d bytes", len(body))
		}
		req := selectedChatRequestWithin(t, body, limits)
		// Keep the upstream model the same byte length as the route id so the
		// selected body keeps its exact size.
		boundary := chatTarget
		boundary.UpstreamModel = "router"
		selected, err := ValidateSelectedRequest(req, boundary)
		if err != nil || len(selected) != int(cap/2) {
			t.Fatalf("boundary document not selected: %v %d", err, len(selected))
		}
		if parts := documentAdmissionContent(t, selected); len(parts) != 3 ||
			parts[1].Type != "file" || parts[1].File.FileData != dataURL {
			t.Fatalf("boundary document changed: %+v", parts)
		}

		// An overlay whose conservative envelope cannot fit is refused before the
		// assembled body is allocated; it is a shared-budget refusal, not a
		// measured over-cap result.
		grown := boundary
		grown.ModelBody = map[string]json.RawMessage{
			"user": json.RawMessage(`"` + strings.Repeat("a", int(cap/2)) + `"`),
		}
		if out, err := ValidateSelectedRequest(req, grown); err == nil || out != nil {
			t.Fatalf("overlay grew the document body past the budget: %d", len(out))
		} else {
			wantSelectedCode(t, err, CodeBudgetUnavailable)
		}
	})
}
