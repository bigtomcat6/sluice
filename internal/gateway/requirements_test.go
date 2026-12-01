package gateway

import (
	"encoding/json"
	"math"
	"sluice/internal/configured"
	"sluice/internal/protocol"
	"testing"
)

func TestInstanceRequirementsFiveProtocolToolsMatrix(t *testing.T) {
	raw := []byte(`{"model":"route","max_tokens":64,"messages":[{"role":"user","content":"中"},{"role":"assistant","content":null,"tool_calls":[{"id":"call_x","type":"function","function":{"name":"x","arguments":"{}"}}]},{"role":"tool","tool_call_id":"call_x","content":"complete result"},{"role":"user","content":"summarize"}],"tools":[{"type":"function","function":{"name":"x","parameters":{"type":"object"}}}]}`)
	opts := protocol.RequestOptions{Model: "wire", DefaultMaxTokens: 64, Strict: true}
	decoded, _, err := protocol.DecodeRequest(protocol.OpenAIChat, raw, opts)
	if err != nil {
		t.Fatal(err)
	}
	var baseline int64 = -1
	for _, source := range []protocol.ID{protocol.OpenAIChat, protocol.OpenAIResponses, protocol.AnthropicMessages, protocol.Gemini, protocol.Ollama} {
		body, _, err := protocol.EncodeRequest(source, decoded, opts)
		if err != nil {
			t.Fatal(err)
		}
		for _, api := range []string{"openai-compatible", "openai-responses", "anthropic-messages", "gemini", "ollama"} {
			t.Run(string(source)+"/"+api, func(t *testing.T) {
				req := ValidatedRequest{Protocol: source, Body: body}
				route := configured.Route{API: api, UpstreamModel: "wire", Limit: configured.Limit{Context: 100000, Output: 1000}}
				needs, err := CandidateSourceNeedsTools(req, route)
				if err != nil || !needs {
					t.Fatalf("tools=%v err=%v", needs, err)
				}
				e, err := EvaluateCandidate(req, route, RequestBudget{64})
				if err != nil || !e.Fit.Fits() || !e.NeedsTools || !e.Fit.InputKnown {
					t.Fatalf("eval=%+v err=%v", e, err)
				}
				// The estimate follows decoded content, so neither the source
				// protocol nor the target API may change it for one conversation.
				if baseline < 0 {
					baseline = e.Fit.Input
				}
				if e.Fit.Input != baseline {
					t.Fatalf("estimate=%d want=%d", e.Fit.Input, baseline)
				}
			})
		}
	}
}

func TestInstanceRequirementsFitBoundariesAndOverflow(t *testing.T) {
	req, err := ValidateRequest([]byte(`{"model":"route","messages":[{"role":"user","content":"中"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	route := configured.Route{API: "openai-compatible", UpstreamModel: "wire", Limit: configured.Limit{Context: math.MaxInt64, Output: math.MaxInt64}, ModelBody: map[string]json.RawMessage{"max_tokens": json.RawMessage(`1`)}}
	b := RequestBudget{100}
	e, err := EvaluateCandidate(req, route, b)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		c, o int64
		want MismatchReason
	}{{e.Fit.Input + 100, 100, ""}, {e.Fit.Input + 99, 100, MismatchContextEstimate}, {100000, 99, MismatchOutputBudget}, {math.MaxInt64, math.MaxInt64, MismatchContextEstimate}} {
		route.Limit = configured.Limit{Context: tc.c, Output: tc.o}
		budget := b
		if tc.c == math.MaxInt64 {
			budget.Output = math.MaxInt64
		}
		got, err := EvaluateCandidate(req, route, budget)
		if err != nil || got.Fit.Mismatch != tc.want {
			t.Fatalf("fit=%+v want=%s err=%v", got.Fit, tc.want, err)
		}
	}
}
