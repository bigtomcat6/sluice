package privacy

import (
	"bytes"
	"context"
	"testing"
	"unicode/utf8"

	"sluice/internal/jsonstrict"
	"sluice/internal/protocol"
	"sluice/internal/requestbudget"
)

// TestPrivacyJSONWalkerKeepsUntouchedBytes proves the walker is a byte-range
// transform: whitespace, key order, escapes and number precision survive when
// there is nothing to mask.
func TestPrivacyJSONWalkerKeepsUntouchedBytes(t *testing.T) {
	p := privacyTestPolicy(t, func(s *Settings) {
		s.Secrets = false
		s.Personal = false
		s.Words = []string{}
	})
	body := []byte("{\n  \"z\" : 1,\n  \"model\"\t: \"wire\",\n  \"big\": 9007199254740993,\n  \"small\": 0.123456789123456789,\n  \"nested\" : [ { \"b\" : true, \"a\" : null }, \"\\u00e9\\n\" ]\n}\n")
	original := append([]byte(nil), body...)
	prep, err := NewEngine(mustEngineStore(t), nil).MaskJSON(context.Background(), p, Scope{SessionHMAC: "synthetic-walker"}, body, RequestPriority)
	if err != nil {
		t.Fatalf("walker round trip: %v", err)
	}
	defer prep.Close()
	if len(prep.Hits()) != 0 {
		t.Fatal("a no-candidate body produced hits")
	}
	if !bytes.Equal(prep.Body(), original) {
		t.Fatal("walker changed bytes with nothing selected")
	}
	if !utf8Valid(prep.Body()) || jsonstrict.CheckNoDuplicateKeys(prep.Body()) != nil {
		t.Fatal("walker output is not strict UTF-8 JSON")
	}
}

func utf8Valid(b []byte) bool { return utf8.Valid(b) }

// TestApplyUnitReplacementsReservesCumulativePlan proves the plan builder takes
// the request's cumulative representation before it grows its builder. A plan
// that would exceed the shared room is refused with the fixed 503 and no bytes
// are charged for it, while a plan inside the room grows the one reservation.
func TestApplyUnitReplacementsReservesCumulativePlan(t *testing.T) {
	const budgetBytes = 20
	limits := requestbudget.Limits{HardCap: 1 << 20, Budget: requestbudget.NewBudget(budgetBytes)}
	hold := limits.NewHold()
	defer hold.Release()
	if err := hold.ReserveRepresentation(10); err != nil {
		t.Fatalf("initial reservation: %v", err)
	}
	text := "aaaa"
	replacements := []unitReplacement{{start: 0, end: 4, value: "0123456789"}}

	// newLen=10 and base=15 would need 25 bytes; only 10 remain.
	if _, err := applyUnitReplacementsWithin(text, replacements, limits.HardCap, hold, 15); err == nil {
		t.Fatal("cumulative plan beyond the shared budget was accepted")
	} else if privacyErrorCode(t, err) != CodeBudgetUnavailable || StatusCode(err) != 503 {
		t.Fatalf("plan budget refusal = %v, want fixed 503", err)
	}
	if got := hold.Representation(); got != 10 {
		t.Fatalf("refused plan changed the reservation: %d", got)
	}

	out, err := applyUnitReplacementsWithin(text, replacements, limits.HardCap, hold, 5)
	if err != nil {
		t.Fatalf("admitted plan: %v", err)
	}
	if out != "0123456789" {
		t.Fatalf("admitted plan output = %q", out)
	}
	if got := hold.Representation(); got != 15 {
		t.Fatalf("admitted plan reservation = %d, want 15", got)
	}
}

// TestApplyUnitReplacementsCumulativePlanOverHardCap proves the cumulative
// plan representation is measured against the same hard cap before allocation.
func TestApplyUnitReplacementsCumulativePlanOverHardCap(t *testing.T) {
	limits := requestbudget.Limits{HardCap: 12}
	hold := limits.NewHold()
	defer hold.Release()
	if err := hold.ReserveRepresentation(10); err != nil {
		t.Fatalf("initial reservation: %v", err)
	}
	_, err := applyUnitReplacementsWithin("aaaa", []unitReplacement{{start: 0, end: 4, value: "0123456789"}}, limits.HardCap, hold, 5)
	if err == nil || privacyErrorCode(t, err) != CodePayloadTooLarge || StatusCode(err) != 413 {
		t.Fatalf("over-cap cumulative plan error = %v, want fixed 413", err)
	}
	if got := hold.Representation(); got != 10 {
		t.Fatalf("over-cap plan changed the reservation: %d", got)
	}
}

// TestPrivacyVibeGeneratedMetadataRequiresProvenance proves the four generated
// metadata values become opaque only when the request carries preparation
// provenance. The metadata object's other member and the same literal in an
// ordinary message are still collected.
func TestPrivacyVibeGeneratedMetadataRequiresProvenance(t *testing.T) {
	const body = `{"metadata":{"version":"3.2.0","call_type":"main_call","call_source":"vibe_code","host_kind":"local","other":"vibe_code"},"messages":[{"role":"user","content":"vibe_code"}]}`
	generated, err := collectProtocolTextsWithin(protocol.OpenAIChat, []byte(body), requestbudget.Limits{}, walkOptions{vibeAttribution: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(generated) != 2 || generated[0] != "vibe_code" || generated[1] != "vibe_code" {
		t.Fatalf("generated path collected %q, want only the non-generated members", generated)
	}
	plain, err := collectProtocolTextsWithin(protocol.OpenAIChat, []byte(body), requestbudget.Limits{}, walkOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(plain) != 6 {
		t.Fatalf("ordinary path collected %q, want every metadata value scanned", plain)
	}
}
