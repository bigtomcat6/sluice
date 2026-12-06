package gateway

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	"sluice/internal/configured"
	"sluice/internal/protocol"
	"sluice/internal/reasoningcarry"
)

// These tests pin the #66 per-record projection at the Rust request seam. The
// gateway decides `sealed` for each admitted record; the crate restores only
// what that decision allows, and Go publishes the fixed, sorted losses.

func carryTestRoute(t *testing.T, target protocol.ID) configured.Route {
	t.Helper()
	route := selectedOptionTarget(t, target)
	route.EndpointID = "link-a"
	route.ProviderID = "issuer"
	if target == protocol.OpenAIResponses {
		// Only an official Responses target can receive sealed reasoning.
		route.BaseURL = "https://api.openai.com/v1"
	}
	return route
}

func carryTwoTurnBody(idA, idB string) string {
	return `{"model":"link-a","messages":[` +
		`{"role":"user","content":"start"},` +
		`{"role":"assistant","content":"visibleA","tool_calls":[{"id":"` + idA + `","type":"function","function":{"name":"look","arguments":"{}"}}]},` +
		`{"role":"tool","tool_call_id":"` + idA + `","content":"okA"},` +
		`{"role":"assistant","content":"visibleB","tool_calls":[{"id":"` + idB + `","type":"function","function":{"name":"look","arguments":"{}"}}]},` +
		`{"role":"tool","tool_call_id":"` + idB + `","content":"okB"},` +
		`{"role":"user","content":"next"}]}`
}

func carryRequest(t *testing.T, body string, records map[string]reasoningcarry.Record) ValidatedRequest {
	t.Helper()
	req := selectedChatRequest(t, body)
	req.Carry = &ReasoningCarryRequest{records: records}
	return req
}

func TestSelectedCarryProjectsMixedIssuerRecordsIndependently(t *testing.T) {
	route := carryTestRoute(t, protocol.OpenAIResponses)
	foreignIssuer := carryIssuer(route)
	foreignIssuer.ProviderID = "other"
	records := map[string]reasoningcarry.Record{
		"rep_a": {
			Replacement: "rep_a", Original: "call_a", Endpoint: "link-a",
			Round: "r1", BeforeCall: 0, HasText: true, Phase: "final", HasPhase: true,
			Issuer: carryIssuer(route),
			Items:  []reasoningcarry.Item{{ID: "rs_a", Summary: "sumA", Ciphertext: "cipherA"}},
		},
		"rep_b": {
			Replacement: "rep_b", Original: "call_b", Endpoint: "link-b",
			Round: "r2", BeforeCall: 0, HasText: true, Phase: "later", HasPhase: true,
			Issuer: foreignIssuer,
			Items:  []reasoningcarry.Item{{ID: "rs_b", Summary: "sumB", Ciphertext: "cipherB"}},
		},
	}
	req := carryRequest(t, carryTwoTurnBody("rep_a", "rep_b"), records)
	body, losses, err := selectedOptionBody(t, req, route, true, nil)
	if err != nil {
		t.Fatalf("mixed issuer conversion: %v", err)
	}
	raw := string(body)
	// The matched record keeps its sealed item, original IDs and phase.
	for _, want := range []string{`"id":"rs_a"`, `"cipherA"`, `"call_a"`, `"phase":"final"`, `"visibleA"`} {
		if !strings.Contains(raw, want) {
			t.Fatalf("matched record lost %s: %s", want, raw)
		}
	}
	// The foreign record keeps only its replacement IDs; its summary has no
	// Responses item shape, so it is dropped and its sealed material never
	// reaches the wire.
	for _, absent := range []string{`"cipherB"`, `"call_b"`, `"sumB"`, `"rs_b"`} {
		if strings.Contains(raw, absent) {
			t.Fatalf("foreign record leaked %s: %s", absent, raw)
		}
	}
	if got := strings.Count(raw, `"call_id":"rep_b"`); got != 2 {
		t.Fatalf("foreign replacement call/result IDs = %d, want 2: %s", got, raw)
	}
	// The foreign assistant text survives with its recorded phase.
	if !strings.Contains(raw, `"phase":"later"`) || !strings.Contains(raw, `"visibleB"`) {
		t.Fatalf("foreign text phase was not projected: %s", raw)
	}
	wantLosses := []string{protocol.LossThinking, protocol.LossThinkingSignature}
	if !reflect.DeepEqual(losses, wantLosses) {
		t.Fatalf("mixed issuer losses = %v, want %v", losses, wantLosses)
	}
}

func TestSelectedCarryForeignTargetKeepsSummariesAndReplacementIDs(t *testing.T) {
	route := carryTestRoute(t, protocol.Ollama)
	records := map[string]reasoningcarry.Record{
		"rep_a": {
			Replacement: "rep_a", Original: "call_a", Endpoint: "link-b",
			Round: "r1", BeforeCall: 0,
			Issuer: carryIssuer(route),
			Items:  []reasoningcarry.Item{{ID: "rs_a", Summary: "sumA", Ciphertext: "cipherA"}},
		},
	}
	body := `{"model":"link-a","messages":[{"role":"user","content":"start"},` +
		`{"role":"assistant","content":"visible","tool_calls":[{"id":"rep_a","type":"function","function":{"name":"look","arguments":"{}"}}]},` +
		`{"role":"tool","tool_call_id":"rep_a","content":"ok"}]}`
	req := carryRequest(t, body, records)
	out, losses, err := selectedOptionBody(t, req, route, true, nil)
	if err != nil {
		t.Fatalf("foreign target conversion: %v", err)
	}
	raw := string(out)
	if !strings.Contains(raw, `"thinking":"sumA"`) {
		t.Fatalf("foreign summary was not projected to Ollama: %s", raw)
	}
	if strings.Contains(raw, "cipherA") || strings.Contains(raw, "call_a") {
		t.Fatalf("foreign target received sealed material: %s", raw)
	}
	if !strings.Contains(raw, `"id":"rep_a"`) || !strings.Contains(raw, `"tool_call_id":"rep_a"`) {
		t.Fatalf("foreign target lost a replacement ID: %s", raw)
	}
	if want := []string{protocol.LossThinkingSignature}; !reflect.DeepEqual(losses, want) {
		t.Fatalf("foreign target losses = %v, want %v", losses, want)
	}
}

func TestSelectedCarryForeignRecordWithoutItemsRecordsNoLoss(t *testing.T) {
	route := carryTestRoute(t, protocol.Ollama)
	records := map[string]reasoningcarry.Record{
		"rep_a": {
			Replacement: "rep_a", Original: "call_a", Endpoint: "link-b",
			Round: "r1", BeforeCall: 0,
			Issuer: carryIssuer(route),
		},
	}
	body := `{"model":"link-a","messages":[{"role":"user","content":"start"},` +
		`{"role":"assistant","content":"visible","tool_calls":[{"id":"rep_a","type":"function","function":{"name":"look","arguments":"{}"}}]},` +
		`{"role":"tool","tool_call_id":"rep_a","content":"ok"}]}`
	req := carryRequest(t, body, records)
	out, losses, err := selectedOptionBody(t, req, route, true, nil)
	if err != nil {
		t.Fatalf("empty item group conversion: %v", err)
	}
	if len(losses) != 0 {
		t.Fatalf("an empty item group recorded %v", losses)
	}
	if strings.Contains(string(out), "thinking") {
		t.Fatalf("an empty item group produced thinking: %s", out)
	}
}

func TestSelectedCarryInvalidStatePublishesNoRestoreLoss(t *testing.T) {
	route := carryTestRoute(t, protocol.OpenAIResponses)
	base := reasoningcarry.Record{
		Replacement: "rep_a", Original: "call_a", Endpoint: "link-b",
		Round: "r1", BeforeCall: 0,
		Issuer: carryIssuer(route),
		Items:  []reasoningcarry.Item{{ID: "rs_a", Summary: "sumA", Ciphertext: "cipherA"}},
	}
	oneTurn := `{"model":"link-a","messages":[{"role":"user","content":"start"},` +
		`{"role":"assistant","content":"visible","tool_calls":[{"id":"rep_a","type":"function","function":{"name":"look","arguments":"{}"}}]},` +
		`{"role":"tool","tool_call_id":"rep_a","content":"ok"}]}`

	t.Run("position", func(t *testing.T) {
		record := base
		record.BeforeCall = 1
		req := carryRequest(t, oneTurn, map[string]reasoningcarry.Record{"rep_a": record})
		body, losses, err := selectedOptionBody(t, req, route, true, nil)
		if err == nil || len(body) != 0 {
			t.Fatalf("position mismatch admitted: %s", body)
		}
		wantSelectedCode(t, err, CodeCarryState)
		if losses != nil {
			t.Fatalf("restore failure published losses: %v", losses)
		}
	})

	t.Run("round", func(t *testing.T) {
		first := base
		first.Round = "r1"
		second := base
		second.Replacement, second.BeforeCall, second.Round = "rep_b", 1, "r2"
		body := `{"model":"link-a","messages":[{"role":"user","content":"start"},` +
			`{"role":"assistant","content":"visible","tool_calls":[` +
			`{"id":"rep_a","type":"function","function":{"name":"look","arguments":"{}"}},` +
			`{"id":"rep_b","type":"function","function":{"name":"look","arguments":"{}"}}]},` +
			`{"role":"tool","tool_call_id":"rep_a","content":"ok"},` +
			`{"role":"tool","tool_call_id":"rep_b","content":"ok"}]}`
		req := carryRequest(t, body, map[string]reasoningcarry.Record{"rep_a": first, "rep_b": second})
		out, losses, err := selectedOptionBody(t, req, route, true, nil)
		if err == nil || len(out) != 0 {
			t.Fatalf("round mismatch admitted: %s", out)
		}
		wantSelectedCode(t, err, CodeCarryState)
		if losses != nil {
			t.Fatalf("restore failure published losses: %v", losses)
		}
	})

	t.Run("missing record", func(t *testing.T) {
		missing := base
		missing.Replacement = "rep_missing"
		req := carryRequest(t, oneTurn, map[string]reasoningcarry.Record{"rep_a": base, "rep_missing": missing})
		out, losses, err := selectedOptionBody(t, req, route, true, nil)
		if err == nil || len(out) != 0 {
			t.Fatalf("missing record admitted: %s", out)
		}
		wantSelectedCode(t, err, CodeCarryState)
		if losses != nil {
			t.Fatalf("restore failure published losses: %v", losses)
		}
	})
}

func TestSelectedCarryLaterBoundErrorRetainsCompletedRestoreLosses(t *testing.T) {
	route := carryTestRoute(t, protocol.Ollama)
	records := map[string]reasoningcarry.Record{
		"rep_a": {
			Replacement: "rep_a", Original: "call_a", Endpoint: "link-b",
			Round: "r1", BeforeCall: 0,
			Issuer: carryIssuer(route),
			Items:  []reasoningcarry.Item{{ID: "rs_a", Summary: "sumA", Ciphertext: "cipherA"}},
		},
	}
	body := `{"model":"link-a","messages":[{"role":"user","content":"start"},` +
		`{"role":"assistant","content":"visible","tool_calls":[{"id":"rep_a","type":"function","function":{"name":"look","arguments":"{}"}}]},` +
		`{"role":"tool","tool_call_id":"rep_a","content":"ok"}]}`
	req := carryRequest(t, body, records)
	// The restore completes, then the effective account override exceeds the
	// route bound. The completed sealed loss must survive that later refusal,
	// and the target encoder never ran, so no thinking loss is published.
	override := int64(778)
	out, losses, err := selectedOptionBody(t, req, route, true, &override)
	if err == nil || len(out) != 0 {
		t.Fatalf("overflow admitted: %s", out)
	}
	var gatewayError *Error
	if !errors.As(err, &gatewayError) || gatewayError.Code != CodeInvalidRequest || gatewayError.reason != reasonOutputLimit {
		t.Fatalf("overflow error = %v", err)
	}
	if want := []string{protocol.LossThinkingSignature}; !reflect.DeepEqual(losses, want) {
		t.Fatalf("post-restore error losses = %v, want %v", losses, want)
	}
}
