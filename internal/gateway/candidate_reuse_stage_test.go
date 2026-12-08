package gateway

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"sluice/internal/credentials"
)

func TestCandidateReuseStageSourceThinkingRefusal(t *testing.T) {
	req := reuseEvaluationRequest(t, `{"model":"router","messages":[{"role":"user","content":"x"}]}`)
	plain := reuseEvaluationRoute("wire")
	bad := plain
	bad.ProviderBody = map[string]json.RawMessage{"chat_template_kwargs": json.RawMessage(`true`)}
	cache := NewRequestEvaluationCache()
	for _, route := range []struct {
		name string
		bad  bool
	}{{"plain", false}, {"invalid", true}, {"plain_again", false}} {
		t.Run(route.name, func(t *testing.T) {
			selected := plain
			if route.bad {
				selected = bad
			}
			want, wantErr := CandidateSourceNeedsTools(req, selected)
			if route.bad {
				assertStageError(t, wantErr, CodeInvalidRequest, "the selected request could not be assembled")
			} else if wantErr != nil {
				t.Fatal(wantErr)
			}
			got, gotErr := CandidateSourceNeedsToolsReuse(cache, req, selected)
			assertSameEvaluationError(t, wantErr, gotErr)
			if got != want {
				t.Fatalf("needs tools = %v, want %v", got, want)
			}
		})
	}
}

func TestCandidateReuseStageSelectedFit(t *testing.T) {
	req := reuseEvaluationRequest(t, `{"model":"router","stream":true,"messages":[{"role":"user","content":"`+strings.Repeat("x", 512)+`"}]}`)
	plain := reuseEvaluationRoute("wire")
	plain.Limit.Context = 100
	vendor := plain
	vendor.ProviderBody = map[string]json.RawMessage{"stream_options": json.RawMessage(`{"vendor_flag":true}`)}
	cache := NewRequestEvaluationCache()
	for i, route := range []struct {
		name  string
		plain bool
	}{{"plain", true}, {"vendor", false}, {"plain_again", true}} {
		t.Run(route.name, func(t *testing.T) {
			target := plain
			if i == 1 {
				target = vendor
			}
			budget := RequestBudget{Output: 32}
			want, wantErr := legacyEvaluateCandidate(req, target, budget)
			// The provider overlay's `stream_options.vendor_flag` is stripped as
			// an unknown sibling, so both routes now share a known, over-context
			// estimate. The reuse path must still match the legacy evaluation.
			if wantErr != nil || !want.Fit.InputKnown || want.Fit.Mismatch != MismatchContextEstimate {
				t.Fatalf("legacy fixture fit: %+v, err=%v", want.Fit, wantErr)
			}
			got, gotErr := EvaluateCandidateReuse(cache, req, target, budget)
			assertSameCandidateEvaluation(t, target, want, wantErr, got, gotErr)
		})
	}
}

func TestCandidateReuseStageSelectedHistory(t *testing.T) {
	req := reuseEvaluationRequest(t, `{"model":"router","messages":[{"role":"assistant","reasoning_content":"x","content":null}]}`)
	route := reuseEvaluationRoute("wire")
	route.ReasoningField = "vendor_reasoning"
	budget := RequestBudget{Output: 32}
	cache := NewRequestEvaluationCache()
	if needs, err := CandidateSourceNeedsToolsReuse(cache, req, route); err != nil || needs {
		t.Fatalf("source preflight = %v/%v", needs, err)
	}
	want, wantErr := legacyEvaluateCandidate(req, route, budget)
	assertStageError(t, wantErr, CodeInvalidMessages, "configured request is not supported")
	got, gotErr := EvaluateCandidateReuse(cache, req, route, budget)
	assertSameCandidateEvaluation(t, route, want, wantErr, got, gotErr)
}

func TestCandidateReuseStageAggregateTokens(t *testing.T) {
	req := reuseEvaluationRequest(t, `{"model":"router","messages":[{"role":"user","content":"x"}]}`)
	route := reuseEvaluationRoute("wire")
	// The assembled body has 16 framing tokens and exactly enough array
	// elements to reach the strict aggregate ceiling. The two tokens for the
	// frozen output must fail at the later selected-media boundary, not assembly.
	route.ProviderBody = map[string]json.RawMessage{"vendor": json.RawMessage(`[` + strings.Repeat(`0,`, (8<<20)-17) + `0]`)}
	budget := RequestBudget{Output: 32}
	want, wantErr := legacyEvaluateCandidate(req, route, budget)
	assertStageError(t, wantErr, CodeInvalidRequest, "the selected request carries invalid media")
	got, gotErr := EvaluateCandidateReuse(NewRequestEvaluationCache(), req, route, budget)
	assertSameCandidateEvaluation(t, route, want, wantErr, got, gotErr)
}

func TestCandidateReuseStageNativeAccounts(t *testing.T) {
	req := reuseEvaluationRequest(t, `{"model":"router","messages":[{"role":"user","content":"x"}]}`)
	first := reuseEvaluationRoute("wire")
	first.API = "anthropic-messages"
	second := first
	second.ProviderID, second.EndpointID, second.CredentialDigest = "alternate", "link-b", "digest-b"
	second.Credential = credentials.Ref{Kind: credentials.KindEnv, Env: "ALTERNATE_KEY"}
	budget := RequestBudget{Output: 32}
	cache := NewRequestEvaluationCache()
	a, err := EvaluateCandidateReuse(cache, req, first, budget)
	if err != nil || len(a.Body) == 0 {
		t.Fatalf("first evaluation has no body: %v", err)
	}
	got, gotErr := EvaluateCandidateReuse(cache, req, second, budget)
	want, wantErr := legacyEvaluateCandidate(req, second, budget)
	assertSameCandidateEvaluation(t, second, want, wantErr, got, gotErr)
	if &a.Body[0] != &got.Body[0] {
		t.Fatal("native body was rebuilt for an account-only change without carry")
	}
}

func assertStageError(t *testing.T, err error, code, detail string) {
	t.Helper()
	var failure *Error
	if !errors.As(err, &failure) || failure.Code != code || failure.Detail != detail {
		t.Fatalf("legacy stage error = %v, want %s: %s", err, code, detail)
	}
}
