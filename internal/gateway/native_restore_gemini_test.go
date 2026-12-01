package gateway

import (
	"bytes"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"sluice/internal/protocol"
)

// Exercise the production event boundary in order, including the failure path:
// no finish/End is called after a failed restore, only the native failure frame.
func nativeGeminiRoundTrip(t *testing.T, restore *nativeRestore, target protocol.ID, payloads []string) ([]byte, error) {
	t.Helper()
	d, err := protocol.NewDecoder(protocol.Gemini)
	if err != nil {
		t.Fatal(err)
	}
	e, err := protocol.NewEncoder(target)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	encode := func(events []protocol.Event) error {
		for _, ev := range events {
			b, err := e.Encode(ev)
			if err != nil {
				return err
			}
			out.Write(b)
		}
		return nil
	}
	process := func(frames []protocol.Frame) error {
		for _, frame := range frames {
			for _, ev := range frame.Events {
				events, err := restore.push(ev)
				if err != nil {
					return err
				}
				if err := encode(events); err != nil {
					return err
				}
			}
		}
		return nil
	}
	fail := func(err error) ([]byte, error) {
		out.Write(e.Fail(protocol.ErrorInfo{Type: "transform_failed", Message: "conversion failed"}))
		if tail, finishErr := restore.finish(); finishErr == nil && len(tail) != 0 {
			t.Fatal("failed restore flushed a successful tail")
		}
		if terminal, endErr := e.End(); endErr == nil || len(terminal) != 0 {
			t.Fatal("failed encoder emitted a successful terminal")
		}
		return out.Bytes(), err
	}
	for _, payload := range payloads {
		wire := []byte("data: " + payload + "\n\n")
		for start := 0; start < len(wire); start += 13 {
			frames, err := d.Feed(wire[start:min(start+13, len(wire))])
			if err != nil {
				return fail(err)
			}
			if err := process(frames); err != nil {
				return fail(err)
			}
		}
	}
	frames, err := d.Close()
	if err != nil {
		return fail(err)
	}
	if err := process(frames); err != nil {
		return fail(err)
	}
	tail, err := restore.finish()
	if err != nil {
		return fail(err)
	}
	if err := encode(tail); err != nil {
		return fail(err)
	}
	terminal, err := e.End()
	if err != nil {
		return fail(err)
	}
	out.Write(terminal)
	return out.Bytes(), nil
}

func geminiPartsChunk(parts string) string {
	return `{"candidates":[{"index":0,"content":{"role":"model","parts":` + parts + `}}]}`
}

func nativeGeminiOutputParts(t *testing.T, wire []byte) []any {
	t.Helper()
	var parts []any
	for _, line := range strings.Split(string(wire), "\n") {
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		var body struct {
			Candidates []struct{ Content struct{ Parts []any } }
		}
		dec := json.NewDecoder(strings.NewReader(strings.TrimPrefix(line, "data: ")))
		dec.UseNumber()
		if err := dec.Decode(&body); err != nil {
			t.Fatal(err)
		}
		for _, c := range body.Candidates {
			parts = append(parts, c.Content.Parts...)
		}
	}
	return parts
}

func TestNativeRestoreGeminiSignedPartRoundTrip(t *testing.T) {
	const original = "NATIVE_GEMINI_CHAIN_a9f3"
	for _, nilRestorer := range []bool{false, true} {
		for _, part := range []string{
			`{"text":"SIGNED TEXT","thoughtSignature":"SIG"}`,
			`{"text":"SIGNED THOUGHT","thought":true,"thoughtSignature":"SIG"}`,
			`{"text":"","thoughtSignature":"SIG"}`,
			`{"thoughtSignature":"SIG"}`,
			`{"thought":true,"thoughtSignature":"SIG"}`,
			`{}`,
			`{"text":""}`,
			`{"text":"\"\\\n\u0001中文\u2028\u2029<>&","thoughtSignature":"SIG"}`,
			`{"text":"","thought":false,"thoughtSignature":"SIG"}`,
			`{"functionCall":{"name":"f","args":{"n":9007199254740993}},"thoughtSignature":"SIG"}`,
			`{"functionCall":{"id":"wire-id","name":"f"},"thoughtSignature":"SIG"}`,
			`{"functionCall":{"id":"","name":"f","args":{}},"thoughtSignature":"SIG"}`,
		} {
			t.Run(fmt.Sprintf("nil_%t/%s", nilRestorer, part), func(t *testing.T) {
				fixture := newPrivacyWordFixture(t, original)
				restore := newNativeRestore(fixture.restorer)
				if nilRestorer {
					restore = newNativeRestore(nil)
				}
				wire, err := nativeGeminiRoundTrip(t, restore, protocol.Gemini, []string{geminiPartsChunk("[" + part + "]"), `{"candidates":[{"index":0,"finishReason":"STOP"}]}`})
				if err != nil {
					t.Fatal(err)
				}
				var want any
				dec := json.NewDecoder(strings.NewReader(part))
				dec.UseNumber()
				if err := dec.Decode(&want); err != nil {
					t.Fatal(err)
				}
				if got := nativeGeminiOutputParts(t, wire); !reflect.DeepEqual(got, []any{want}) {
					t.Fatalf("native part/signature changed: got=%#v want=%#v", got, want)
				}
			})
		}
	}
}

func TestNativeRestoreGeminiConservativeDomains(t *testing.T) {
	const original = "NATIVE_GEMINI_DOMAIN_f6c8"
	for _, scenario := range []string{"same frame independent", "signed text rewrite", "signed thinking rewrite", "signed tool rewrite", "late empty signature", "late signature after bare body", "late signature after empty usage", "late signature after field switch", "late signature after independent part", "signature before rewrite", "signature before thinking rewrite", "unsigned cross frame", "same frame halves", "same frame empty boundary", "independent tool"} {
		t.Run(scenario, func(t *testing.T) {
			fixture := newPrivacyWordFixture(t, original)
			token := fixture.replacement[original]
			text := func(s string) string { return fmt.Sprintf(`{"text":%q}`, s) }
			cut := len(token) / 2
			var chunks []string
			wantFail := false
			switch scenario {
			case "same frame independent":
				chunks = []string{geminiPartsChunk("[" + text(token) + `,{"text":"","thought":false},{"text":"UNCHANGED","thoughtSignature":"SIG"}]`)}
			case "signed text rewrite":
				chunks = []string{geminiPartsChunk(fmt.Sprintf(`[{"text":%q,"thoughtSignature":"SIG"}]`, token))}
				wantFail = true
			case "signed thinking rewrite":
				chunks = []string{geminiPartsChunk(fmt.Sprintf(`[{"text":%q,"thought":true,"thoughtSignature":"SIG"}]`, token))}
				wantFail = true
			case "signed tool rewrite":
				chunks = []string{geminiPartsChunk(fmt.Sprintf(`[{"functionCall":{"name":"f","args":{"x":%q}},"thoughtSignature":"SIG"}]`, token))}
				wantFail = true
			case "late empty signature", "late signature after empty usage":
				chunks = []string{geminiPartsChunk("[" + text(token) + "]")}
				if scenario == "late signature after empty usage" {
					chunks = append(chunks, geminiPartsChunk("[]"), `{"usageMetadata":{"promptTokenCount":1}}`, geminiPartsChunk(`[{"text":""}]`))
				}
				chunks = append(chunks, geminiPartsChunk(`[{"text":"","thoughtSignature":"SIG"}]`))
				wantFail = true
			case "signature before rewrite", "signature before thinking rewrite":
				chunks = []string{geminiPartsChunk(`[{"text":"","thoughtSignature":"SIG"}]`)}
				if scenario == "signature before thinking rewrite" {
					chunks = append(chunks, geminiPartsChunk(fmt.Sprintf(`[{"text":%q,"thought":true}]`, token)))
				} else {
					chunks = append(chunks, geminiPartsChunk("["+text(token)+"]"))
				}
				wantFail = true
			case "late signature after field switch":
				chunks = []string{geminiPartsChunk("[" + text(token) + "]"), geminiPartsChunk(`[{"text":"UNCHANGED","thought":true}]`), geminiPartsChunk(`[{"thoughtSignature":"SIG"}]`)}
				wantFail = true
			case "late signature after independent part":
				chunks = []string{geminiPartsChunk("[" + text(token) + `,{"text":"UNCHANGED","thought":true}]`), geminiPartsChunk(`[{"thoughtSignature":"SIG"}]`)}
				wantFail = true
			case "late signature after bare body":
				chunks = []string{geminiPartsChunk("[" + text(nativeRestorePlaceholderBody(t, token)) + "]"), geminiPartsChunk(`[{"thoughtSignature":"SIG"}]`)}
				wantFail = true
			case "unsigned cross frame":
				chunks = []string{geminiPartsChunk("[" + text(token[:cut]) + "]"), geminiPartsChunk("[" + text(token[cut:]) + "]")}
			case "same frame halves":
				chunks = []string{geminiPartsChunk("[" + text(token[:cut]) + "," + text(token[cut:]) + "]")}
			case "same frame empty boundary":
				chunks = []string{geminiPartsChunk(`[{"text":"x"},{"text":""}]`), geminiPartsChunk("[" + text(nativeRestorePlaceholderBody(t, token)) + "]")}
			case "independent tool":
				chunks = []string{geminiPartsChunk(fmt.Sprintf(`[{"functionCall":{"name":"f","args":{"x":%q}}}]`, token)), geminiPartsChunk(`[{"text":"UNCHANGED","thoughtSignature":"SIG"}]`)}
			}
			chunks = append(chunks, `{"candidates":[{"index":0,"finishReason":"STOP"}]}`)
			wire, err := nativeGeminiRoundTrip(t, newNativeRestore(fixture.restorer), protocol.Gemini, chunks)
			if wantFail {
				if err == nil {
					t.Fatal("incompatible signature/restoration succeeded")
				}
				if bytes.Contains(wire, []byte(`"finishReason"`)) {
					t.Fatal("failure emitted a successful finish reason")
				}
				if scenario == "late signature after bare body" && bytes.Contains(wire, []byte(`"thoughtSignature"`)) {
					t.Fatal("signature-only part escaped before its pending domain was checked")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			parts := nativeGeminiOutputParts(t, wire)
			var joined string
			for _, raw := range parts {
				if p, ok := raw.(map[string]any); ok {
					if s, ok := p["text"].(string); ok {
						joined += s
					}
				}
			}
			switch scenario {
			case "same frame independent":
				if len(parts) != 3 || joined != original+"UNCHANGED" {
					t.Fatalf("part positions changed: %#v", parts)
				}
			case "unsigned cross frame":
				if joined != original {
					t.Fatalf("cross-frame restoration = %q", joined)
				}
			case "same frame halves":
				if joined != token {
					t.Fatalf("different native parts joined restoration tails: %q", joined)
				}
			case "same frame empty boundary":
				if joined != "x"+original {
					t.Fatalf("empty part inherited another part's lexical context: %q", joined)
				}
			case "independent tool":
				if joined != "UNCHANGED" || !bytes.Contains(wire, []byte(original)) {
					t.Fatal("tool restoration polluted signed text")
				}
			}
		})
	}
}

func TestNativeRestoreGeminiActivityAndMigration(t *testing.T) {
	for _, scenario := range []string{"nil input and output", "restored input and output", "expanded output", "foreign signature"} {
		t.Run(scenario, func(t *testing.T) {
			target := protocol.Gemini
			var restore *nativeRestore
			var part string
			switch scenario {
			case "nil input and output":
				restore = newNativeRestore(nil)
				part = fmt.Sprintf(`{"text":%q}`, strings.Repeat("a", 800<<10))
			case "restored input and output":
				fixture := newPrivacyWordFixture(t, "SYNTHETIC_UNUSED")
				restore = newNativeRestore(fixture.restorer)
				part = fmt.Sprintf(`{"text":%q}`, strings.Repeat("a", 600<<10))
			case "expanded output":
				r, _, token := newNativeRuleFixture(t, "NATIVE_GEMINI_FRAME_", (1<<20)+1, false)
				restore = newNativeRestore(r)
				part = fmt.Sprintf(`{"text":%q}`, token)
			case "foreign signature":
				restore = newNativeRestore(nil)
				target = protocol.OpenAIChat
				part = `{"text":"UNCHANGED","thoughtSignature":"SIG"}`
			}
			wire, err := nativeGeminiRoundTrip(t, restore, target, []string{geminiPartsChunk("[" + part + "]"), `{"candidates":[{"index":0,"finishReason":"STOP"}]}`})
			if err == nil {
				t.Fatal("over-budget or foreign signed content passed")
			}
			if bytes.Contains(wire, []byte(`"finishReason"`)) || bytes.Contains(wire, []byte("[DONE]")) {
				t.Fatal("failure invented a successful terminal")
			}
		})
	}
}
