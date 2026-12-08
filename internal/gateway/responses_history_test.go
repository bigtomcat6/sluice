package gateway

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"sluice/internal/configured"
	"sluice/internal/protocol"
)

func TestStripResponsesReasoningHistoryKeepsOtherItemsAndSource(t *testing.T) {
	body := []byte(`{"model":"build","input":[` +
		`{"type":"message","role":"user","content":"one"},` +
		`{"type":"reasoning","id":"rs_1","summary":[{"type":"summary_text","text":"private"}],"encrypted_content":"SYNTHETIC_SEALED"},` +
		`{"type":"function_call","call_id":"call_1","name":"look","arguments":"{}"},` +
		`{"type":"function_call_output","call_id":"call_1","output":"ok"}],` +
		`"include":["reasoning.encrypted_content"]}`)
	original := append([]byte(nil), body...)
	clean, dropped, textDropped, err := StripResponsesReasoningHistory(body)
	if err != nil || !dropped || !textDropped {
		t.Fatalf("strip = dropped=%t text=%t err=%v", dropped, textDropped, err)
	}
	if !bytes.Equal(body, original) {
		t.Fatal("source body was mutated")
	}
	var top struct {
		Input []json.RawMessage `json:"input"`
	}
	if err := json.Unmarshal(clean, &top); err != nil {
		t.Fatal(err)
	}
	if len(top.Input) != 3 || strings.Contains(string(clean), "SYNTHETIC_SEALED") || strings.Contains(string(clean), `"type":"reasoning"`) {
		t.Fatalf("stripped body = %s", clean)
	}
	if string(top.Input[0]) != `{"type":"message","role":"user","content":"one"}` || string(top.Input[1]) != `{"type":"function_call","call_id":"call_1","name":"look","arguments":"{}"}` {
		t.Fatalf("other items changed: %s", clean)
	}
}

// TestStripResponsesReasoningHistorySealsUnexpectedSummaryShapes proves that
// the seal decision depends only on the item type and encrypted_content. A
// relay may return summary in a shape this path does not expect; that must not
// keep the ciphertext in a foreign-target passthrough or a clean retry. The
// optional text is inspected separately, so an unreadable shape only changes
// the reported text loss.
func TestStripResponsesReasoningHistorySealsUnexpectedSummaryShapes(t *testing.T) {
	const first = `{"type":"message","id":"msg_keep","role":"user","content":"one"}`
	const last = `{"type":"function_call","call_id":"call_keep","name":"look","arguments":"{}"}`
	cases := []struct {
		name        string
		reasoning   string
		textDropped bool
	}{
		{
			name:        "plain string summary carries text",
			reasoning:   `{"type":"reasoning","id":"rs_odd","summary":"relay summary","encrypted_content":"SYNTHETIC_SEALED_ODD"}`,
			textDropped: true,
		},
		{
			name:        "non-text summary object is still sealed",
			reasoning:   `{"type":"reasoning","id":"rs_odd","summary":{"unexpected":"shape"},"encrypted_content":"SYNTHETIC_SEALED_ODD"}`,
			textDropped: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := []byte(`{"model":"build","input":[` + first + `,` + tc.reasoning + `,` + last + `],"include":["reasoning.encrypted_content"]}`)
			clean, dropped, textDropped, err := StripResponsesReasoningHistory(body)
			if err != nil || !dropped {
				t.Fatalf("strip = dropped=%t err=%v", dropped, err)
			}
			if textDropped != tc.textDropped {
				t.Fatalf("textDropped = %t, want %t", textDropped, tc.textDropped)
			}
			var top struct {
				Input []json.RawMessage `json:"input"`
			}
			if err := json.Unmarshal(clean, &top); err != nil {
				t.Fatal(err)
			}
			if len(top.Input) != 2 || string(top.Input[0]) != first || string(top.Input[1]) != last {
				t.Fatalf("other items changed: %s", clean)
			}
			if strings.Contains(string(clean), "SYNTHETIC_SEALED_ODD") || strings.Contains(string(clean), `"id":"rs_odd"`) {
				t.Fatalf("sealed item survived: %s", clean)
			}
		})
	}
}

// TestStripResponsesOriginHistoryDropsSealedCompaction pins the second
// origin-bound item kind: a sealed compaction item is removed and classified
// separately from sealed reasoning, while an unsealed compaction summary stays.
func TestStripResponsesOriginHistoryDropsSealedCompaction(t *testing.T) {
	body := []byte(`{"model":"build","input":[` +
		`{"type":"message","role":"user","content":"one"},` +
		`{"type":"compaction","id":"cmp_1","encrypted_content":"SYNTHETIC_SEALED_COMPACTION","summary":"visible summary"},` +
		`{"type":"compaction","summary":"plain summary"},` +
		`{"type":"function_call","call_id":"call_1","name":"look","arguments":"{}"}],` +
		`"include":["reasoning.encrypted_content"]}`)
	original := append([]byte(nil), body...)
	clean, drop, err := StripResponsesOriginHistory(body)
	if err != nil || !drop.Compaction || drop.Reasoning || !drop.CompactionText {
		t.Fatalf("strip = %+v err=%v", drop, err)
	}
	if !bytes.Equal(body, original) {
		t.Fatal("source body was mutated")
	}
	var top struct {
		Input []json.RawMessage `json:"input"`
	}
	if err := json.Unmarshal(clean, &top); err != nil {
		t.Fatal(err)
	}
	if len(top.Input) != 3 || strings.Contains(string(clean), "SYNTHETIC_SEALED_COMPACTION") {
		t.Fatalf("stripped body = %s", clean)
	}
	if string(top.Input[1]) != `{"type":"compaction","summary":"plain summary"}` {
		t.Fatalf("unsealed compaction changed: %s", clean)
	}
}

func TestResponsesHistoryAllowsOnlyIssuerOrStart(t *testing.T) {
	start := configured.Route{EndpointID: "endpoint", ProviderID: "start", ModelID: "large", UpstreamModel: "wire", API: "openai-responses", BaseURL: "https://relay-a.example/v1"}
	other := start
	other.ProviderID = "other"
	bound := start
	history := NewResponsesHistory(start, &bound, true)
	if !history.Allows(start) {
		t.Fatal("bound issuer was refused")
	}
	if history.Allows(other) {
		t.Fatal("another provider received bound sealed history")
	}
	unbound := NewResponsesHistory(start, nil, false)
	if !unbound.Allows(start) || unbound.Allows(other) {
		t.Fatal("unbound history did not keep the ciphertext on the start candidate only")
	}
	unknown := NewResponsesHistory(start, nil, true)
	if unknown.Allows(start) || unknown.Allows(other) {
		t.Fatal("unresolved binding let a target receive sealed history")
	}
}

func TestResponsesHistoryBindingPinsResponsesProtocol(t *testing.T) {
	start := configured.Route{EndpointID: "endpoint", ProviderID: "multi", ModelID: "large", UpstreamModel: "wire", API: "openai-responses", BaseURL: "https://relay-a.example/v1"}
	bound := start
	// The provider's preferred spelling changed to Chat while this binding
	// still answered the previous Responses turn.
	bound.API = "openai-compatible"
	history := NewResponsesHistory(start, &bound, true)
	if !history.Allows(start) {
		t.Fatal("a multi-protocol binding did not keep its Responses issuer")
	}
}

func TestResponsesHistoryLossesAreFixedLabels(t *testing.T) {
	req := nativeRequest(t, configured.RequestContext{Protocol: protocol.OpenAIResponses}, responsesPassthroughRequest)
	req.History = NewResponsesHistory(responsesPassthroughRoute(), nil, false)
	start := responsesPassthroughRoute()
	selected, err := ValidateSelectedRequestResult(req, start)
	if err != nil || len(selected.Lossy) != 0 || !strings.Contains(string(selected.Body), "SYNTHETIC_ENCRYPTED") {
		t.Fatalf("start issuer body=%s losses=%v err=%v", selected.Body, selected.Lossy, err)
	}
	other := start
	other.ProviderID = "other"
	selected, err = ValidateSelectedRequestResult(req, other)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(selected.Body), "SYNTHETIC_ENCRYPTED") || !bytes.Contains([]byte(strings.Join(selected.Lossy, ",")), []byte(protocol.LossThinkingSignature)) {
		t.Fatalf("alternate body=%s losses=%v", selected.Body, selected.Lossy)
	}
}

func TestResponsesHistoryCandidateReuseSeparatesIssuer(t *testing.T) {
	req := nativeRequest(t, configured.RequestContext{Protocol: protocol.OpenAIResponses}, responsesPassthroughRequest)
	issuer := responsesPassthroughRoute()
	issuer.ProviderID = "relay-a"
	other := issuer
	other.ProviderID = "relay-b"
	req.History = NewResponsesHistory(issuer, &issuer, true)
	cache := NewRequestEvaluationCache()
	for _, route := range []configured.Route{issuer, other, issuer} {
		eval, err := EvaluateCandidateReuse(cache, req, route, RequestBudget{Output: 4321})
		if err != nil {
			t.Fatal(err)
		}
		if kept := bytes.Contains(eval.Body, []byte("SYNTHETIC_ENCRYPTED")); kept != (route.ProviderID == "relay-a") {
			t.Fatalf("%s got ciphertext=%t, losses=%v", route.ProviderID, kept, eval.Lossy)
		}
	}
}
