package gateway

import (
	"strings"
	"testing"
)

// The context estimate counts decoded protocol content, not the compact wire
// body: JSON escaping, whitespace and member names are free, while UTF-8 text
// bytes, tool arguments and tool definitions contribute.
func TestContextEstimateUsesDecodedContent(t *testing.T) {
	const route = "openai-compatible"
	estimate := func(raw string) FitCheck {
		t.Helper()
		e, err := EvaluateCandidate(capacityRequest(t, raw), capacityRoute(route, 1<<20, 8192), RequestBudget{Output: 64})
		if err != nil {
			t.Fatalf("EvaluateCandidate: %v", err)
		}
		return e.Fit
	}

	literal := estimate(`{"model":"route","messages":[{"role":"user","content":"` + strings.Repeat("中", 40) + `"}]}`)
	escaped := estimate(`{"model":"route","messages":[{"role":"user","content":"` + strings.Repeat(`\u4e2d`, 40) + `"}]}`)
	if escaped.Input != literal.Input || escaped.InputKnown != literal.InputKnown {
		t.Fatalf("JSON escaping changed the decoded estimate: literal=%+v escaped=%+v", literal, escaped)
	}
	if want := int64(120/4) + InputAllowance; literal.Input != want {
		t.Fatalf("decoded UTF-8 estimate=%d want=%d", literal.Input, want)
	}

	spaced := estimate(`{ "model" : "route" , "messages" : [ { "role" : "user" , "content" : "` + strings.Repeat("中", 40) + `" } ] }`)
	if spaced.Input != literal.Input {
		t.Fatalf("wire whitespace changed the decoded estimate: spaced=%d literal=%d", spaced.Input, literal.Input)
	}

	ascii := estimate(`{"model":"route","messages":[{"role":"user","content":"` + strings.Repeat("a", 120) + `"}]}`)
	if ascii.Input != literal.Input {
		t.Fatalf("same byte count must estimate the same: ascii=%d cjk=%d", ascii.Input, literal.Input)
	}

	base := estimate(`{"model":"route","messages":[{"role":"user","content":"aaaa"}]}`)
	withTool := estimate(`{"model":"route","messages":[{"role":"user","content":"aaaa"}],"tools":[{"type":"function","function":{"name":"abcd","parameters":{"a":"bbbb"}}}]}`)
	// 4 name bytes + 12 schema bytes = 16 bytes = 4 tokens.
	if got := withTool.Input - base.Input; got != 4 {
		t.Fatalf("tool definition delta=%d want=4", got)
	}

	toolResult := func(result string) int64 {
		t.Helper()
		raw := `{"model":"route","messages":[
			{"role":"assistant","content":null,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"f","arguments":"{}"}}]},
			{"role":"tool","tool_call_id":"call_1","content":"` + result + `"}]}`
		return estimate(raw).Input
	}
	if got := toolResult(strings.Repeat("r", 404)) - toolResult(strings.Repeat("r", 4)); got != 100 {
		t.Fatalf("tool result delta=%d want=100", got)
	}
}

// A body that the raw Chat path preserves but the strict codec cannot decode
// has an unknown size. Unknown never becomes a context mismatch. C4b strips
// unknown siblings, so this uses a known opaque member whose tolerated shape
// keeps the strict decode unavailable.
func TestUnknownContextEstimateNeverRejects(t *testing.T) {
	raw := `{"model":"route","temperature":{"any":["` + strings.Repeat("v", 1<<16) + `"]},"messages":[{"role":"user","content":"x"}]}`
	evaluation, err := EvaluateCandidate(capacityRequest(t, raw), capacityRoute("openai-compatible", 1, 1024), RequestBudget{Output: 64})
	if err != nil {
		t.Fatal(err)
	}
	if evaluation.Fit.InputKnown || evaluation.Fit.Input != 0 {
		t.Fatalf("tolerated Chat field produced a known estimate: %+v", evaluation.Fit)
	}
	if evaluation.Fit.Mismatch != "" {
		t.Fatalf("unknown estimate must not mismatch: %+v", evaluation.Fit)
	}

	// The output budget remains a hard mismatch even when the input estimate
	// is unavailable.
	over, err := EvaluateCandidate(capacityRequest(t, raw), capacityRoute("openai-compatible", mathMax, 100), RequestBudget{Output: 200})
	if err != nil {
		t.Fatal(err)
	}
	if over.Fit.Mismatch != MismatchOutputBudget {
		t.Fatalf("output mismatch lost with unknown input: %+v", over.Fit)
	}
}

// The decoded-content estimate replaces only the context gate. The admitted
// hard body-size bound still refuses an over-limit wire body even when its
// decoded conversation would estimate small.
func TestContextEstimateKeepsHardBodyCap(t *testing.T) {
	// Wire-only whitespace keeps the decoded estimate tiny while the body is
	// well over a small injected bound.
	body := []byte(`{"model":"route",` + strings.Repeat(" ", 2048) + `"messages":[{"role":"user","content":"x"}]}`)
	route := capacityRoute("openai-compatible", 1<<20, 64)
	if _, err := CheckCandidateBodyWithin(body, route, RequestBudget{Output: 64}, 1024); err == nil {
		t.Fatal("over-cap body admitted")
	} else if gatewayCode(t, err) != CodeBodyTooLarge {
		t.Fatalf("over-cap body code=%v", err)
	}
	fit, err := CheckCandidateBodyWithin(body, route, RequestBudget{Output: 64}, 1<<20)
	if err != nil || !fit.InputKnown || fit.Mismatch != "" {
		t.Fatalf("under-cap body: %+v %v", fit, err)
	}
}

const mathMax = int64(1<<63 - 1)
