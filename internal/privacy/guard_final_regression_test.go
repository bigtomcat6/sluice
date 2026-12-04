package privacy

// Final-output regressions for the guard/PII masking path. These tests exercise
// the production PrepareProtocol entry, protocol slot selectors, built-in
// rules and the final JSON edit. The detector itself is a deterministic
// contract double: it reports the synthetic spans listed below, so this file
// does not run the tokenizer, piece/window planner, scoring, ORT/ANE or a real
// model. That is deliberate: the default suite stays offline and portable.
// Coverage of real detector windows and thresholds lives in the opt-in
// pin-backed tests under internal/privacy/pii.

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"sluice/internal/protocol"
)

// gfrSpan is one synthetic detector result. The value is always this file's
// own inert test data; the label is the pinned model-card label it stands in
// for.
type gfrSpan struct {
	Value string
	Label string
}

// gfrClassSpan is one expected masked class in an output body.
type gfrClassSpan struct {
	Value string
	Kind  string
	By    string
}

// gfrFindManager reuses the production ModelManager contract through the
// package's existing fakeModelManager, but replaces Find with a fixed,
// deterministic mapping. Nothing here infers, loads or starts a process.
type gfrFindManager struct {
	*fakeModelManager
	spans []gfrSpan
}

func (m *gfrFindManager) Find(ctx context.Context, texts []string, priority Priority, expected ModelIdentity) (FindResult, error) {
	if err := ctx.Err(); err != nil {
		return FindResult{}, err
	}
	matches := make([][]Found, len(texts))
	for i, text := range texts {
		for _, span := range m.spans {
			at := strings.Index(text, span.Value)
			if at < 0 {
				continue
			}
			matches[i] = append(matches[i], Found{Start: at, End: at + len(span.Value), Label: span.Label})
		}
	}
	return FindResult{Matches: matches, ModelArtifact: m.identity}, nil
}

func newGFRManager(spans []gfrSpan) *gfrFindManager {
	return &gfrFindManager{
		fakeModelManager: &fakeModelManager{
			identity: testModelArtifact(),
			status: ModelStatus{
				Supported: true,
				Installed: true,
				Size:      1024,
				ModelID:   ModelAstrLinkGuard,
				Device:    ModelDeviceUnknown,
			},
		},
		spans: spans,
	}
}

func newGFRService(t *testing.T, manager ModelManager, mutate func(*Settings)) *Service {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "state")
	repo := mustOpenPrivacy(t, dir)
	settings := repo.Inspect().Settings
	settings.Enabled = true
	settings.Secrets = true
	settings.Personal = true
	settings.ModelEnabled = true
	settings.ModelID = ModelAstrLinkGuard
	if mutate != nil {
		mutate(&settings)
	}
	updateWithSettings(t, repo, repo.Inspect().Revision, func(s *Settings) { *s = settings })
	svc, err := NewService(context.Background(), repo, ServiceDeps{
		Guard:        manager,
		MemoryLimits: testMemoryLimits(nil),
	})
	if err != nil {
		t.Fatalf("new guard final service: %v", err)
	}
	return svc
}

func gfrChatBody(t *testing.T, text string) json.RawMessage {
	t.Helper()
	body, err := json.Marshal(struct {
		Model    string `json:"model"`
		Messages []struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		} `json:"messages"`
	}{
		Model: "synthetic-public-model",
		Messages: []struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		}{{Role: "user", Content: text}},
	})
	if err != nil {
		t.Fatalf("marshal chat body: %v", err)
	}
	return body
}

func gfrPrepare(t *testing.T, svc *Service, session string, id protocol.ID, body json.RawMessage) *Prepared {
	t.Helper()
	prep, err := svc.PrepareProtocol(context.Background(), svc.Freeze(), RequestMeta{
		SessionHMAC: session,
		ProviderID:  "synthetic-remote",
		BaseURL:     "https://api.synthetic.example/v1",
	}, id, body)
	if err != nil {
		t.Fatalf("prepare protocol %s: %s", id, codeOf(err))
	}
	if prep == nil || prep.Body() == nil {
		t.Fatalf("prepare protocol %s returned no body", id)
	}
	return prep
}

func gfrHitFor(t *testing.T, prep *Prepared, original string) Hit {
	t.Helper()
	capture := prep.Capture()
	for _, hit := range prep.Hits() {
		if value, ok := capture.Reveal(hit.ID); ok && value == original {
			return hit
		}
	}
	t.Fatalf("no hit captured the expected synthetic value")
	return Hit{}
}

func gfrAssertMasked(t *testing.T, body string, prep *Prepared, want gfrClassSpan) Hit {
	t.Helper()
	if strings.Contains(body, want.Value) {
		t.Fatalf("%s value survived in final masked body", want.Kind)
	}
	hit := gfrHitFor(t, prep, want.Value)
	if hit.Action != maskAction || hit.Kind != want.Kind || hit.By != want.By {
		t.Fatalf("%s hit mismatch action=%s kind=%s by=%s", want.Kind, hit.Action, hit.Kind, hit.By)
	}
	if hit.Length != len(want.Value) || hit.Count != 1 {
		t.Fatalf("%s hit mismatch length=%d count=%d", want.Kind, hit.Length, hit.Count)
	}
	if !placeholderRe.MatchString(hit.Placeholder) || !strings.HasPrefix(hit.Placeholder, "{{"+want.Kind) {
		t.Fatalf("%s placeholder has the wrong shape", want.Kind)
	}
	if !strings.Contains(body, hit.Placeholder) {
		t.Fatalf("%s placeholder is absent from the final body", want.Kind)
	}
	return hit
}

func gfrAssertControl(t *testing.T, body string, control string) {
	t.Helper()
	if !strings.Contains(body, control) {
		t.Fatalf("preannotated must-keep control was altered")
	}
}

func TestGuardFinalMaskedClasses(t *testing.T) {
	const (
		person  = "Dora Ellery"
		phone   = "+1 202-555-0182"
		cnPhone = "13900002914"
		email   = "synthetic.01@mailbox01.internal"
		reserve = "contact.02@example.org"
		address = "21 Marigold Way, Riverton, ZZ 00001"
		account = "AC-8100-2300"
		secret  = "Q7mR2vK9pL4xT8nS"
		control = "order ORD-5000"
	)
	text := "Customer " + person + " called from " + phone + " (CN mobile " + cnPhone + ") about invoice " + account +
		". Reply to " + email + "; billing address is " + address + ". Reserved " + reserve + " stays. Signing material " +
		secret + ". " + control
	spans := []gfrSpan{
		{person, "private_person"},
		{phone, "private_phone"},
		{address, "private_address"},
		{account, "account_number"},
		{secret, "secret"},
		// The production EMAIL rule finds the .internal address first; this
		// overlapping model span proves the rule keeps its source priority.
		{email, "private_email"},
	}
	svc := newGFRService(t, newGFRManager(spans), nil)
	prep := gfrPrepare(t, svc, "guard-final-classes", protocol.OpenAIChat, gfrChatBody(t, text))
	defer prep.Close()
	body := string(prep.Body())
	if !json.Valid(prep.Body()) {
		t.Fatal("final masked body is not valid JSON")
	}

	wants := []gfrClassSpan{
		{person, "PERSON", ByModel},
		{phone, "PHONE", ByModel},
		{cnPhone, "PHONE", ByRule},
		{email, "EMAIL", ByRule},
		{address, "ADDRESS", ByModel},
		{account, "ACCOUNT", ByModel},
		{secret, "SECRET", ByModel},
	}
	for _, want := range wants {
		gfrAssertMasked(t, body, prep, want)
	}
	gfrAssertControl(t, body, control)
	gfrAssertControl(t, body, reserve)
	if hits := prep.Hits(); len(hits) != len(wants) {
		t.Fatalf("hit count=%d want=%d", len(hits), len(wants))
	}

	var decoded struct {
		Model    string `json:"model"`
		Messages []struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(prep.Body(), &decoded); err != nil {
		t.Fatalf("final masked body does not decode: %v", err)
	}
	if decoded.Model != "synthetic-public-model" || len(decoded.Messages) != 1 || decoded.Messages[0].Role != "user" {
		t.Fatal("final body changed protocol metadata outside a selected slot")
	}
	content := decoded.Messages[0].Content
	for _, want := range wants {
		hit := gfrHitFor(t, prep, want.Value)
		if !strings.Contains(content, hit.Placeholder) {
			t.Fatalf("%s placeholder was not written into the selected content slot", want.Kind)
		}
	}
	if !strings.Contains(content, "Customer ") || !strings.Contains(content, " called from ") ||
		!strings.Contains(content, "CN mobile ") || !strings.Contains(content, "billing address is ") {
		t.Fatal("final content lost surrounding ordinary text")
	}
}

func TestGuardFinalMaskedEmailActualVersusReserved(t *testing.T) {
	const (
		actual   = "synthetic.02@mailbox02.internal"
		reserved = "contact.03@example.test"
		control  = "ticket EM-02 open"
	)
	text := "Mailbox " + actual + " is active for this synthetic record.\nReserved non-address " + reserved +
		" stays as a negative.\n" + control + ".\n"
	spans := []gfrSpan{{actual, "private_email"}}
	svc := newGFRService(t, newGFRManager(spans), nil)
	prep := gfrPrepare(t, svc, "guard-final-email", protocol.OpenAIChat, gfrChatBody(t, text))
	defer prep.Close()
	body := string(prep.Body())
	if strings.Contains(body, actual) {
		t.Fatal("actual realEmail-sourced address survived plaintext")
	}
	if !strings.Contains(body, reserved) {
		t.Fatal("reserved example.test control was masked")
	}
	gfrAssertControl(t, body, control)
	hit := gfrAssertMasked(t, body, prep, gfrClassSpan{actual, "EMAIL", ByRule})
	if !strings.Contains(body, hit.Placeholder) {
		t.Fatal("actual email placeholder absent")
	}
	// The model saw the same synthetic address, but the production rule must
	// win the overlap; there is therefore one email hit, not a second model hit.
	if len(prep.Hits()) != 1 || prep.Hits()[0].By != ByRule {
		t.Fatalf("email hits=%d first_by=%s", len(prep.Hits()), prep.Hits()[0].By)
	}
	capture := prep.Capture()
	for _, h := range prep.Hits() {
		if value, ok := capture.Reveal(h.ID); ok && value == reserved {
			t.Fatal("reserved address was captured as a hit")
		}
	}
}

func TestGuardFinalMaskedUTF8MultiSlot(t *testing.T) {
	const (
		zhPerson  = "白露"
		zhAddress = "示例市晴川路100号1单元"
		actual    = "synthetic.03@mailbox03.internal"
		zhPhone   = "13900002007"
		enPerson  = "Ruth Ellery"
		enPhone   = "+1 202-555-1103"
		control   = "第03节"
	)
	first := "客户" + zhPerson + "的联系电话是 " + zhPhone + "，邮箱 " + actual + "，收货地址：" + zhAddress + "。" + control
	second := "Later callback: " + enPerson + " at " + enPhone + ". Keep " + control + ".\n"
	body, err := json.Marshal(struct {
		Model    string `json:"model"`
		Messages []struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		} `json:"messages"`
	}{
		Model: "synthetic-public-model",
		Messages: []struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		}{{Role: "user", Content: first}, {Role: "assistant", Content: second}},
	})
	if err != nil {
		t.Fatalf("marshal multi-slot body: %v", err)
	}
	spans := []gfrSpan{
		{zhPerson, "private_person"},
		{zhAddress, "private_address"},
		{actual, "private_email"},
		{enPerson, "private_person"},
		{enPhone, "private_phone"},
	}
	svc := newGFRService(t, newGFRManager(spans), nil)
	prep := gfrPrepare(t, svc, "guard-final-utf8", protocol.OpenAIChat, body)
	defer prep.Close()
	out := prep.Body()
	if !json.Valid(out) {
		t.Fatal("UTF-8 final body is not valid JSON")
	}
	bodyText := string(out)
	if !strings.Contains(bodyText, control) {
		t.Fatal("Chinese must-keep control was altered")
	}
	wants := []gfrClassSpan{
		{zhPerson, "PERSON", ByModel},
		{zhPhone, "PHONE", ByRule},
		{actual, "EMAIL", ByRule},
		{zhAddress, "ADDRESS", ByModel},
		{enPerson, "PERSON", ByModel},
		{enPhone, "PHONE", ByModel},
	}
	for _, want := range wants {
		gfrAssertMasked(t, bodyText, prep, want)
	}
	if !strings.Contains(bodyText, "客户") || !strings.Contains(bodyText, "的联系电话是 ") ||
		!strings.Contains(bodyText, "，收货地址：") {
		t.Fatal("UTF-8 surrounding text was not byte-preserved")
	}
}

func TestGuardFinalMaskedProtocolSelectors(t *testing.T) {
	const (
		person  = "Nadia Corwin"
		phone   = "+1 415-555-0199"
		email   = "synthetic.04@mailbox04.internal"
		address = "88 Alder Court, Eastvale, ZZ 00004"
		account = "AC-9100-3300"
		secret  = "Rd5fM8qT3zV6yB1p"
		control = "build-04-green"
	)
	text := "Owner " + person + ", phone " + phone + ", email " + email + ", address " + address +
		", account " + account + ", secret " + secret + ". Keep " + control + "."
	spans := []gfrSpan{
		{person, "private_person"},
		{phone, "private_phone"},
		{email, "private_email"},
		{address, "private_address"},
		{account, "account_number"},
		{secret, "secret"},
	}
	svc := newGFRService(t, newGFRManager(spans), nil)
	testCases := []struct {
		name string
		id   protocol.ID
		body string
	}{
		{
			name: "openai-chat-system-user-tool-args",
			id:   protocol.OpenAIChat,
			body: `{"model":"synthetic-public-model","messages":[` +
				`{"role":"system","content":"System ` + text + `"},` +
				`{"role":"user","content":"User ` + text + `"},` +
				`{"role":"assistant","tool_calls":[{"id":"call_1","type":"function","function":{"name":"lookup","arguments":"{\"note\":\"Tool ` + text + `\"}"}}]}]}`,
		},
		{
			name: "openai-responses-instructions-input",
			id:   protocol.OpenAIResponses,
			body: `{"model":"synthetic-public-model","instructions":"Instructions ` + text + `","input":"Input ` + text + `"}`,
		},
		{
			name: "anthropic-system-content-blocks",
			id:   protocol.AnthropicMessages,
			body: `{"model":"synthetic-public-model","system":[{"type":"text","text":"System ` + text + `"}],` +
				`"messages":[{"role":"user","content":[{"type":"text","text":"User ` + text + `"}]}]}`,
		},
		{
			name: "gemini-system-parts",
			id:   protocol.Gemini,
			body: `{"model":"synthetic-public-model","contents":[{"role":"user","parts":[{"text":"User ` + text + `"}]}],` +
				`"systemInstruction":{"parts":[{"text":"System ` + text + `"}]}}`,
		},
		{
			name: "ollama-messages",
			id:   protocol.Ollama,
			body: `{"model":"synthetic-public-model","messages":[{"role":"user","content":"User ` + text + `"}]}`,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			prep := gfrPrepare(t, svc, "guard-final-selectors-"+tc.name, tc.id, json.RawMessage(tc.body))
			defer prep.Close()
			out := prep.Body()
			if !json.Valid(out) {
				t.Fatal("final body is not valid JSON")
			}
			bodyText := string(out)
			for _, span := range spans {
				if strings.Contains(bodyText, span.Value) {
					t.Fatalf("%s value survived in %s", span.Label, tc.name)
				}
			}
			if !strings.Contains(bodyText, control) {
				t.Fatal("must-keep control was altered")
			}
			if !strings.Contains(bodyText, "synthetic-public-model") {
				t.Fatal("opaque model selector was altered")
			}
			hits := prep.Hits()
			if len(hits) == 0 {
				t.Fatal("selector path produced no hits")
			}
			for _, hit := range hits {
				if hit.Action != maskAction || hit.Placeholder == "" || !placeholderRe.MatchString(hit.Placeholder) {
					t.Fatalf("selector hit has wrong mask shape kind=%s", hit.Kind)
				}
			}
		})
	}
}

// TestGuardFinalMaskedOverlap is the contract-level overlap case. The
// detector deliberately reports a nested PERSON and SECRET on the same bytes;
// production resolution must keep one complete mask, never leak the original
// and never leave the must-keep control altered. A real detector usually
// resolves these labels before this point; the assertion is about the final
// edit, not about model scoring.
func TestGuardFinalMaskedOverlap(t *testing.T) {
	const (
		value   = "Mira Quillon"
		control = "schema v9.04"
	)
	text := "owner " + value + " keeps " + control
	spans := []gfrSpan{
		{value, "private_person"},
		{value, "secret"},
	}
	svc := newGFRService(t, newGFRManager(spans), nil)
	prep := gfrPrepare(t, svc, "guard-final-overlap", protocol.OpenAIChat, gfrChatBody(t, text))
	defer prep.Close()
	body := string(prep.Body())
	if strings.Contains(body, value) {
		t.Fatal("overlapping labels leaked the source value")
	}
	gfrAssertControl(t, body, control)
	hits := prep.Hits()
	if len(hits) != 1 {
		t.Fatalf("overlap produced %d hits want 1", len(hits))
	}
	if hits[0].Kind != "PERSON" || hits[0].By != ByModel || hits[0].Count != 1 {
		t.Fatalf("overlap winner kind=%s by=%s count=%d", hits[0].Kind, hits[0].By, hits[0].Count)
	}
	if !placeholderRe.MatchString(hits[0].Placeholder) || !strings.Contains(body, hits[0].Placeholder) {
		t.Fatal("overlap winner has no emitted placeholder")
	}
}

// TestGuardFinalMaskedMalformedSelector proves the final path fails closed
// before dispatch when a native selector is not the expected shape; no
// partial body or restorer escapes.
func TestGuardFinalMaskedMalformedSelector(t *testing.T) {
	svc := newGFRService(t, newGFRManager(nil), nil)
	for _, body := range []string{
		`{"input":[{"role":"user","content":"unterminated`,
		`{"messages":[{"role":"user","content":"same"}],"messages":[]}`,
	} {
		prep, err := svc.PrepareProtocol(context.Background(), svc.Freeze(), RequestMeta{}, protocol.OpenAIChat, json.RawMessage(body))
		if err == nil || prep == nil || prep.Body() != nil || prep.Restorer() != nil {
			t.Fatalf("malformed selector did not fail closed")
		}
		prep.Close()
	}
}
