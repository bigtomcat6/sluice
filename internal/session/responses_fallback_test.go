package session

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"sluice/internal/configured"
	"sluice/internal/gateway"
	"sluice/internal/protocol"
	"sluice/internal/routepolicy"
)

const responsesNativeFallbackInput = `"input":[{"role":"assistant","content":[{"type":"output_text","text":"prior","logprobs":[]}]},` +
	`{"role":"user","content":"hi"}]`

// An unsupported optional Responses member on a conversion fallback must skip
// only that candidate. It must never abort admission of an eligible raw
// Responses primary and leave the request unsent.
func TestInstanceResponsesReplaySkipsOnlyIncompatibleChatFallback(t *testing.T) {
	in := instanceInput([]routepolicy.Card{
		{Provider: "a", Model: "m1"},
		{Provider: "b", Model: "m1"},
	}, 2)
	in.Providers[0].API = "openai-responses"
	r := instanceRouter(t, in)
	request := protocolNativeRequest(t, configured.RequestContext{Protocol: protocol.OpenAIResponses}, `{"model":"m1",`+responsesNativeFallbackInput+`}`)

	sel, _, err := r.Begin(context.Background(), "route", strings.Repeat("a", 64), request, hotTime)
	if err != nil {
		t.Fatalf("incompatible fallback aborted the eligible primary: %v", err)
	}
	defer r.End(sel, hotTime, nil, false)
	if sel.Route.ProviderID != "a" {
		t.Fatalf("selected provider=%s, want the raw Responses primary", sel.Route.ProviderID)
	}
	if got := sel.FailoverCandidates(); len(got) != 1 || got[0] != "a" {
		t.Fatalf("incompatible instance fallback stayed frozen: %v", got)
	}
}

// The legacy capability filter must also skip only the incompatible fallback.
func TestLegacyResponsesReplaySkipsOnlyIncompatibleChatFallback(t *testing.T) {
	in := legacyCapabilityInput(true, true)
	in.Providers[0].API = "openai-responses"
	r := hotNew(t, NewRuntime(capacityView(t, in, strings.Repeat("f", 64))), hotStoreReturn(t))
	request := protocolNativeRequest(t, configured.RequestContext{Protocol: protocol.OpenAIResponses},
		`{"model":"deepseek",`+responsesNativeFallbackInput+`}`)

	sel, _, err := r.Begin(context.Background(), "deepseek", strings.Repeat("a", 64), request, hotTime)
	if err != nil {
		t.Fatalf("incompatible legacy fallback aborted the eligible start: %v", err)
	}
	defer r.End(sel, hotTime, nil, false)
	if sel.Route.ProviderID != "a" {
		t.Fatalf("selected provider=%s, want the raw Responses start", sel.Route.ProviderID)
	}
	if got := legacyProviders(sel); len(got) != 1 || got[0] != "a" {
		t.Fatalf("incompatible legacy fallback stayed frozen: %v", got)
	}
}

func TestLegacyResponsesFallbackDoesNotSkipInvalidSource(t *testing.T) {
	in := legacyCapabilityInput(true, true)
	in.Providers[0].API = "openai-responses"
	model := in.Providers[1].Models["deepseek"]
	// An unknown top-level member is now tolerated by the request unknown-field
	// work, so this invalid source uses an unsupported Responses input item
	// type: a genuine semantic refusal that is not a candidate-only
	// incompatibility.
	model.Body = map[string]json.RawMessage{"input": json.RawMessage(`[{"type":"vendor_unsupported"}]`)}
	in.Providers[1].Models["deepseek"] = model
	r := hotNew(t, NewRuntime(capacityView(t, in, strings.Repeat("f", 64))), hotStoreReturn(t))
	request := protocolNativeRequest(t, configured.RequestContext{Protocol: protocol.OpenAIResponses},
		`{"model":"deepseek","input":"hi","include":["reasoning.encrypted_content"]}`)
	_, _, err := r.Begin(context.Background(), "deepseek", strings.Repeat("a", 64), request, hotTime)
	if err == nil || gateway.IsCandidateIncompatible(err) {
		t.Fatalf("invalid source overlay treated as candidate-only incompatibility: %v", err)
	}
}
