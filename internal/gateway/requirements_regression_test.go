package gateway

import (
	"bytes"
	"encoding/json"
	"errors"
	"math"
	"strings"
	"testing"

	"sluice/internal/configured"
	"sluice/internal/protocol"
)

const capacityHistory = `[{"role":"system","content":"stay exact"},` +
	`{"role":"user","content":"中"},` +
	`{"role":"assistant","content":null,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"lookup","arguments":"{\"q\":1}"}}]},` +
	`{"role":"tool","tool_call_id":"call_1","content":"result"},` +
	`{"role":"assistant","content":"done"}]`

const capacityTools = `[{"type":"function","function":{"name":"lookup","parameters":{"type":"object","properties":{"q":{"type":"integer"}}}}}]`

func capacityRequest(t *testing.T, raw string) ValidatedRequest {
	t.Helper()
	req, err := ValidateRequest([]byte(raw))
	if err != nil {
		t.Fatalf("ValidateRequest: %v", err)
	}
	return req
}

func capacityRoute(api string, context, output int64) configured.Route {
	return configured.Route{API: api, ModelID: "route-model", UpstreamModel: "wire-model",
		Limit: configured.Limit{Context: context, Output: output}}
}

func capacityTop(t *testing.T, body []byte) map[string]json.RawMessage {
	t.Helper()
	var top map[string]json.RawMessage
	if err := json.Unmarshal(body, &top); err != nil {
		t.Fatalf("decode body: %v (%s)", err, body)
	}
	return top
}

func capacityInt(t *testing.T, raw json.RawMessage) int64 {
	t.Helper()
	var value int64
	if err := json.Unmarshal(raw, &value); err != nil {
		t.Fatalf("decode integer: %v (%s)", err, raw)
	}
	return value
}

// outputBudgetInBody reads whichever field the target protocol uses for the
// output budget, proving the wire value rather than a Go-side default.
func outputBudgetInBody(t *testing.T, api string, body []byte) int64 {
	t.Helper()
	top := capacityTop(t, body)
	switch api {
	case "openai-compatible", "anthropic-messages":
		return capacityInt(t, top["max_tokens"])
	case "openai-responses":
		return capacityInt(t, top["max_output_tokens"])
	case "gemini":
		var generation map[string]json.RawMessage
		if err := json.Unmarshal(top["generationConfig"], &generation); err != nil {
			t.Fatalf("gemini generationConfig: %v", err)
		}
		return capacityInt(t, generation["maxOutputTokens"])
	case "ollama":
		var options map[string]json.RawMessage
		if err := json.Unmarshal(top["options"], &options); err != nil {
			t.Fatalf("ollama options: %v", err)
		}
		return capacityInt(t, options["num_predict"])
	}
	t.Fatalf("unknown api %q", api)
	return 0
}

func capacityError(t *testing.T, err error, code string) *Error {
	t.Helper()
	var e *Error
	if !errors.As(err, &e) || e.Code != code {
		t.Fatalf("got %v want code=%s", err, code)
	}
	return e
}

func TestFreezeRequestBudgetClientFirstThenPublished(t *testing.T) {
	chat := func(body string) ValidatedRequest { return capacityRequest(t, body) }
	native := func(id protocol.ID, body string) ValidatedRequest {
		rc := configured.RequestContext{Protocol: id}
		if id == protocol.Gemini {
			rc.EndpointID = "route"
		}
		return nativeRequest(t, rc, body)
	}
	cases := []struct {
		name      string
		req       ValidatedRequest
		published int64
		want      int64
	}{
		{"chat max_tokens", chat(`{"model":"route","max_tokens":100,"messages":[{"role":"user","content":"x"}]}`), 1000, 100},
		{"chat max_completion_tokens", chat(`{"model":"route","max_completion_tokens":200,"messages":[{"role":"user","content":"x"}]}`), 1000, 200},
		{"chat absent uses published", chat(`{"model":"route","messages":[{"role":"user","content":"x"}]}`), 1000, 1000},
		{"responses", native(protocol.OpenAIResponses, `{"model":"route","max_output_tokens":300,"input":"x"}`), 1000, 300},
		{"messages", native(protocol.AnthropicMessages, `{"model":"route","max_tokens":128,"messages":[{"role":"user","content":"x"}]}`), 1000, 128},
		{"gemini", native(protocol.Gemini, `{"contents":[{"role":"user","parts":[{"text":"x"}]}],"generationConfig":{"maxOutputTokens":64}}`), 1000, 64},
		{"ollama", native(protocol.Ollama, `{"model":"route","stream":false,"messages":[{"role":"user","content":"x"}],"options":{"num_predict":32}}`), 1000, 32},
		{"responses absent", native(protocol.OpenAIResponses, `{"model":"route","input":"x"}`), 777, 777},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			budget, err := FreezeRequestBudget(tc.req, tc.published)
			if err != nil || budget.Output != tc.want {
				t.Fatalf("budget=%+v err=%v want=%d", budget, err, tc.want)
			}
		})
	}
}

func TestFreezeRequestBudgetRejectsMalformedExplicitValues(t *testing.T) {
	for _, tc := range []struct {
		name, body, code string
	}{
		{"both chat fields", `{"model":"route","max_tokens":10,"max_completion_tokens":10,"messages":[{"role":"user","content":"x"}]}`, CodeConflictingTokens},
		{"zero", `{"model":"route","max_tokens":0,"messages":[{"role":"user","content":"x"}]}`, CodeInvalidRequest},
		{"negative", `{"model":"route","max_tokens":-1,"messages":[{"role":"user","content":"x"}]}`, CodeInvalidRequest},
		{"null", `{"model":"route","max_tokens":null,"messages":[{"role":"user","content":"x"}]}`, CodeInvalidRequest},
		{"quoted", `{"model":"route","max_tokens":"10","messages":[{"role":"user","content":"x"}]}`, CodeInvalidRequest},
		{"fraction", `{"model":"route","max_tokens":1.0,"messages":[{"role":"user","content":"x"}]}`, CodeInvalidRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := capacityRequest(t, tc.body)
			if req.RequestSnapshot() == nil {
				t.Fatal("validator did not attach a matching Chat snapshot")
			}
			_, err := FreezeRequestBudget(req, 1000)
			e := capacityError(t, err, tc.code)
			if e.Code == CodeInvalidRequest && e.reason != reasonOutputLimit {
				t.Fatalf("malformed budget must keep the output-limit reason: %v", e)
			}
		})
	}
	req := nativeRequest(t, configured.RequestContext{Protocol: protocol.OpenAIResponses},
		`{"model":"route","max_output_tokens":0,"input":"x"}`)
	if _, err := FreezeRequestBudget(req, 1000); err == nil {
		t.Fatal("zero native explicit budget admitted")
	}
	missing := capacityRequest(t, `{"model":"route","messages":[{"role":"user","content":"x"}]}`)
	if _, err := FreezeRequestBudget(missing, 0); err == nil {
		t.Fatal("absent client budget with no published output admitted")
	}
}

// FreezeRequestBudget reads the two Chat token members from the validator's
// immutable snapshot only while it still describes the exact request body. A
// rewritten body falls back to its own bytes, and client precedence is
// unchanged.
func TestFreezeRequestBudgetUsesMatchingChatSnapshotOnly(t *testing.T) {
	body := `{"model":"route","max_tokens":100,"messages":[{"role":"user","content":"x"}]}`
	req := capacityRequest(t, body)
	if req.RequestSnapshot() == nil {
		t.Fatal("validator did not attach a matching Chat snapshot")
	}
	if budget, err := FreezeRequestBudget(req, 1000); err != nil || budget.Output != 100 {
		t.Fatalf("snapshot client budget=%+v err=%v", budget, err)
	}

	// A same-length field rewrite must not borrow the original snapshot's
	// values; the exact bytes are decoded again.
	rewritten := strings.Replace(body, `"max_tokens":100`, `"max_tokens":200`, 1)
	req.Body = json.RawMessage(rewritten)
	if req.RequestSnapshot() != nil {
		t.Fatal("snapshot accepted a rewritten body")
	}
	if budget, err := FreezeRequestBudget(req, 1000); err != nil || budget.Output != 200 {
		t.Fatalf("rewritten body budget=%+v err=%v", budget, err)
	}

	// An absent client token keeps the published output precedence.
	req = capacityRequest(t, `{"model":"route","messages":[{"role":"user","content":"x"}]}`)
	if req.RequestSnapshot() == nil {
		t.Fatal("validator did not attach a matching Chat snapshot")
	}
	if budget, err := FreezeRequestBudget(req, 1000); err != nil || budget.Output != 1000 {
		t.Fatalf("snapshot absent token budget=%+v err=%v", budget, err)
	}
}

// Every supported target protocol must carry the one frozen budget in its own
// wire field; a client-provided value wins and no candidate re-derives it.
func TestEvaluateCandidateSendsOneFrozenBudgetOnEveryProtocol(t *testing.T) {
	req := capacityRequest(t, `{"model":"route","messages":`+capacityHistory+`,"tools":`+capacityTools+`}`)
	for _, api := range []string{"openai-compatible", "openai-responses", "anthropic-messages", "gemini", "ollama"} {
		t.Run(api, func(t *testing.T) {
			evaluation, err := EvaluateCandidate(req, capacityRoute(api, 1<<20, 8192), RequestBudget{Output: 4096})
			if err != nil {
				t.Fatalf("EvaluateCandidate: %v", err)
			}
			if !evaluation.Fit.Fits() || evaluation.Fit.Budget.Output != 4096 {
				t.Fatalf("fit=%+v", evaluation.Fit)
			}
			if got := outputBudgetInBody(t, api, evaluation.Body); got != 4096 {
				t.Fatalf("wire output budget=%d body=%s", got, evaluation.Body)
			}
			if !evaluation.Fit.InputKnown || evaluation.Fit.Input <= InputAllowance || evaluation.Fit.Input >= int64(len(evaluation.Body)) {
				t.Fatalf("decoded-content estimate out of range: %+v body=%d", evaluation.Fit, len(evaluation.Body))
			}
			for _, fragment := range []string{"stay exact", "result", "lookup"} {
				if !bytes.Contains(evaluation.Body, []byte(fragment)) {
					t.Fatalf("whole-request estimate lost %q: %s", fragment, evaluation.Body)
				}
			}
		})
	}
}

func TestEvaluateCandidateToolHistoryOnEveryProtocol(t *testing.T) {
	for _, tools := range []string{"", `,"tools":` + capacityTools} {
		req := capacityRequest(t, `{"model":"route","messages":`+capacityHistory+tools+`}`)
		for _, api := range []string{"openai-compatible", "openai-responses", "anthropic-messages", "gemini", "ollama"} {
			t.Run(api+map[bool]string{true: "/definitions", false: "/history"}[tools != ""], func(t *testing.T) {
				evaluation, err := EvaluateCandidate(req, capacityRoute(api, 1<<20, 8192), RequestBudget{Output: 100})
				if err != nil || !evaluation.NeedsTools {
					t.Fatalf("needsTools=%v err=%v", evaluation.NeedsTools, err)
				}
			})
		}
	}
}

func TestCandidateSourceNeedsToolsOverlaysAndErrors(t *testing.T) {
	plain := capacityRequest(t, `{"model":"route","messages":[{"role":"user","content":"x"}],"tools":`+capacityTools+`}`)
	for _, tc := range []struct {
		name          string
		endpoint      map[string]json.RawMessage
		want, wantErr bool
	}{
		{"model removes tools", nil, false, false},
		{"endpoint restores tools", map[string]json.RawMessage{"tools": json.RawMessage(capacityTools)}, true, false},
		{"overlay history", map[string]json.RawMessage{"messages": json.RawMessage(capacityHistory)}, true, false},
		{"malformed overlay", map[string]json.RawMessage{"tools": json.RawMessage(`[{`)}, false, true},
		{"invalid tool definition", map[string]json.RawMessage{"tools": json.RawMessage(`[{"type":"function","function":{}}]`)}, false, true},
		{"invalid tool history", map[string]json.RawMessage{"messages": json.RawMessage(`[{"role":"tool","tool_call_id":"missing","content":"x"}]`)}, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			route := capacityRoute("anthropic-messages", 8192, 1024)
			route.ProviderBody = map[string]json.RawMessage{"tools": json.RawMessage(capacityTools)}
			route.ModelBody = map[string]json.RawMessage{"tools": json.RawMessage(`[ ]`)}
			route.EndpointBody = tc.endpoint
			needs, err := CandidateSourceNeedsTools(plain, route)
			if (err != nil) != tc.wantErr || needs != tc.want {
				t.Fatalf("needsTools=%v err=%v", needs, err)
			}
		})
	}
}

// Chat-to-Chat keeps the raw assembled body: original tool-call arguments,
// numeric literals and opaque configured metadata are not re-encoded through a
// shared IR, while the frozen budget is still written. C4b strips only unknown
// siblings, so the opaque map uses a known member.
func TestEvaluateCandidateChatRawCompatibilityAndBudget(t *testing.T) {
	raw := `{"model":"route","temperature":{"any":[1]},"reasoning_effort":null,"metadata":{"keep":"{env:KEEP}"},` +
		`"messages":[{"role":"assistant","content":null,"tool_calls":[{"id":"one","type":"function","function":{"name":"f","arguments":"not json {"}}]},` +
		`{"role":"tool","tool_call_id":"one","content":"x"}]}`
	req := capacityRequest(t, raw)
	evaluation, err := EvaluateCandidate(req, capacityRoute("openai-compatible", 1<<20, 8192), RequestBudget{Output: 512})
	if err != nil {
		t.Fatal(err)
	}
	top := capacityTop(t, evaluation.Body)
	for _, want := range []string{`"temperature":{"any":[1]}`, `"reasoning_effort":null`, `"metadata":{"keep":"{env:KEEP}"}`, `"arguments":"not json {"`} {
		if !bytes.Contains(evaluation.Body, []byte(want)) {
			t.Fatalf("raw Chat member %s changed: %s", want, evaluation.Body)
		}
	}
	if got := capacityInt(t, top["max_tokens"]); got != 512 {
		t.Fatalf("max_tokens=%d", got)
	}
	if string(top["model"]) != `"wire-model"` {
		t.Fatalf("model=%s", top["model"])
	}

	multimodal := nativeRequest(t, configured.RequestContext{Protocol: protocol.OpenAIResponses},
		`{"model":"route","input":[{"type":"message","role":"user","content":[{"type":"input_image","image_url":"https://image.invalid"}]}]}`)
	route := capacityRoute("openai-compatible", 1<<20, 8192)
	route.Capabilities = &configured.InstanceSpec{Images: false}
	if _, err := EvaluateCandidate(multimodal, route, RequestBudget{Output: 64}); !errors.Is(err, ErrCandidateImages) {
		t.Fatalf("image-incapable candidate was not a local image skip: %v", err)
	}
	route.Capabilities.Images = true
	if _, err := EvaluateCandidate(multimodal, route, RequestBudget{Output: 64}); err != nil {
		t.Fatalf("image-capable candidate rejected: %v", err)
	}
}

// Configured overlays may not lower or replace the frozen budget, on the raw
// Chat path or through a native target.
func TestEvaluateCandidateOverlayCannotChangeBudget(t *testing.T) {
	req := capacityRequest(t, `{"model":"route","max_tokens":100,"messages":[{"role":"user","content":"x"}]}`)
	chat := capacityRoute("openai-compatible", 1<<20, 8192)
	chat.ModelBody = map[string]json.RawMessage{"max_tokens": json.RawMessage("10")}
	evaluation, err := EvaluateCandidate(req, chat, RequestBudget{Output: 100})
	if err != nil {
		t.Fatalf("overlay value replaced the frozen budget: %v", err)
	}
	if got := capacityInt(t, capacityTop(t, evaluation.Body)["max_tokens"]); got != 100 {
		t.Fatalf("chat overlay lowered the budget: %d", got)
	}

	conflict := chat
	conflict.EndpointBody = map[string]json.RawMessage{"max_completion_tokens": json.RawMessage("20")}
	if _, err := EvaluateCandidate(req, conflict, RequestBudget{Output: 100}); err == nil {
		t.Fatal("an overlay introduced a second budget field")
	} else {
		capacityError(t, err, CodeConflictingTokens)
	}

	defaulted := capacityRequest(t, `{"model":"route","messages":[{"role":"user","content":"x"}]}`)
	body, err := EvaluateCandidate(defaulted, chat, RequestBudget{Output: 8192})
	if err != nil {
		t.Fatal(err)
	}
	if got := capacityInt(t, capacityTop(t, body.Body)["max_tokens"]); got != 8192 {
		t.Fatalf("default budget did not win over the overlay: %d", got)
	}

	native := capacityRoute("anthropic-messages", 1<<20, 8192)
	native.ModelBody = map[string]json.RawMessage{"max_tokens": json.RawMessage("10")}
	converted, err := EvaluateCandidate(req, native, RequestBudget{Output: 100})
	if err != nil {
		t.Fatal(err)
	}
	if got := capacityInt(t, capacityTop(t, converted.Body)["max_tokens"]); got != 100 {
		t.Fatalf("native overlay lowered the budget: %d", got)
	}
}

func TestEvaluateCandidateCapacityBoundaries(t *testing.T) {
	req := capacityRequest(t, `{"model":"route","messages":[{"role":"user","content":"x"}]}`)
	baseline, err := EvaluateCandidate(req, capacityRoute("openai-compatible", math.MaxInt64, 1<<20), RequestBudget{Output: 100})
	if err != nil {
		t.Fatal(err)
	}
	input := baseline.Fit.Input

	exactOutput := capacityRoute("openai-compatible", 1<<20, 100)
	if fits, err := EvaluateCandidate(req, exactOutput, RequestBudget{Output: 100}); err != nil || !fits.Fit.Fits() {
		t.Fatalf("B == output must fit: %+v %v", fits.Fit, err)
	}
	overOutput := capacityRoute("openai-compatible", 1<<20, 99)
	if over, err := EvaluateCandidate(req, overOutput, RequestBudget{Output: 100}); err != nil || over.Fit.Mismatch != MismatchOutputBudget {
		t.Fatalf("B == output+1 mismatch: mismatch=%s err=%v", over.Fit.Mismatch, err)
	}

	exactContext := capacityRoute("openai-compatible", input+100, 100)
	if fits, err := EvaluateCandidate(req, exactContext, RequestBudget{Output: 100}); err != nil || !fits.Fit.Fits() {
		t.Fatalf("I+B == context must fit: %+v %v", fits.Fit, err)
	}
	overContext := capacityRoute("openai-compatible", input+99, 100)
	if over, err := EvaluateCandidate(req, overContext, RequestBudget{Output: 100}); err != nil || over.Fit.Mismatch != MismatchContextEstimate {
		t.Fatalf("I+B == context+1 mismatch: mismatch=%s err=%v", over.Fit.Mismatch, err)
	}

	overflow := capacityRoute("openai-compatible", math.MaxInt64, math.MaxInt64)
	if over, err := EvaluateCandidate(req, overflow, RequestBudget{Output: math.MaxInt64}); err != nil || over.Fit.Mismatch != MismatchContextEstimate {
		t.Fatalf("integer overflow must mismatch context: mismatch=%s err=%v", over.Fit.Mismatch, err)
	}

	for _, budget := range []RequestBudget{{Output: 0}, {Output: -1}} {
		if _, err := EvaluateCandidate(req, exactContext, budget); err == nil {
			t.Fatalf("budget %d admitted", budget.Output)
		} else {
			capacityError(t, err, CodeInvalidRequest)
		}
	}
	noLimit := configured.Route{API: "openai-compatible", UpstreamModel: "wire-model"}
	if _, err := EvaluateCandidate(req, noLimit, RequestBudget{Output: 1}); err == nil {
		t.Fatal("a route without declared capacity admitted")
	} else {
		capacityError(t, err, CodeInvalidRequest)
	}
}

// CheckCandidateBody is the final pre-send gate after privacy processing. Its
// context estimate follows decoded content, so wire-only growth does not move
// it; only content growth does. Output capacity remains a hard mismatch.
func TestCheckCandidateBodyUsesFinalDecodedContent(t *testing.T) {
	finalBody := []byte(`{"max_tokens":100,"messages":[{"role":"user","content":"masked"}]}`)
	wide := capacityRoute("openai-compatible", 1<<20, 100)
	baseline, err := CheckCandidateBody(finalBody, wide, RequestBudget{Output: 100})
	if err != nil || !baseline.InputKnown || baseline.Mismatch != "" {
		t.Fatalf("baseline final body: %+v %v", baseline, err)
	}
	input := baseline.Input
	exact := capacityRoute("openai-compatible", input+100, 100)
	if fit, err := CheckCandidateBody(finalBody, exact, RequestBudget{Output: 100}); err != nil || fit.Mismatch != "" || fit.Input != input {
		t.Fatalf("exact final content must fit: %+v %v", fit, err)
	}
	grown := capacityRoute("openai-compatible", input+99, 100)
	if fit, err := CheckCandidateBody(finalBody, grown, RequestBudget{Output: 100}); err != nil || fit.Mismatch != MismatchContextEstimate {
		t.Fatalf("one token past the window must mismatch: %+v %v", fit, err)
	}
	// Privacy masking and raw Chat preservation can add or reshape wire members
	// without changing the decoded conversation. That must not consume context.
	wireGrown := []byte(`{ "max_tokens" : 100 , "messages" : [ { "role" : "user" , "content" : "masked" } ] , "stream" : false }`)
	if fit, err := CheckCandidateBody(wireGrown, exact, RequestBudget{Output: 100}); err != nil || fit.Input != input || fit.Mismatch != "" {
		t.Fatalf("wire-only growth changed the decoded estimate: %+v %v", fit, err)
	}
	// A masked value can grow the decoded content, which does move the estimate.
	contentGrown := []byte(`{"max_tokens":100,"messages":[{"role":"user","content":"` + strings.Repeat("m", 400) + `"}]}`)
	if fit, err := CheckCandidateBody(contentGrown, exact, RequestBudget{Output: 100}); err != nil || fit.Mismatch != MismatchContextEstimate {
		t.Fatalf("grown final content must mismatch: %+v %v", fit, err)
	}
	small := capacityRoute("openai-compatible", 1<<20, 99)
	if fit, err := CheckCandidateBody(finalBody, small, RequestBudget{Output: 100}); err != nil || fit.HardMismatch() != MismatchOutputBudget {
		t.Fatalf("final output mismatch: %+v %v", fit, err)
	}
	if _, err := CheckCandidateBody([]byte{'{', 0xff, '}'}, exact, RequestBudget{Output: 100}); err == nil {
		t.Fatal("invalid UTF-8 final body admitted")
	} else {
		capacityError(t, err, CodeInvalidJSON)
	}
	if _, err := CheckCandidateBody([]byte(`{"max_tokens":100,}`), exact, RequestBudget{Output: 100}); err == nil {
		t.Fatal("invalid JSON final body admitted")
	} else {
		capacityError(t, err, CodeInvalidJSON)
	}
	if _, err := CheckCandidateBody(nil, exact, RequestBudget{Output: 100}); err == nil {
		t.Fatal("empty final body admitted")
	}
}

func TestCheckCandidateBodyNativeEffectiveDecode(t *testing.T) {
	body := []byte(`{"model":"wire-model","max_output_tokens":100,"input":"abcdefgh","reasoning":{"effort":"medium"}}`)
	route := capacityRoute("openai-responses", 118, 100)
	fit, err := CheckCandidateBodyWithin(body, route, RequestBudget{Output: 100}, 1024)
	if err != nil || !fit.InputKnown || fit.Input != 18 || !fit.Fits() {
		t.Fatalf("native fit at the exact context boundary: %+v %v", fit, err)
	}
}

func TestCheckCandidateBodyMemoKeepsExactBytesAndBound(t *testing.T) {
	body := []byte(`{"max_tokens":100,"messages":[{"role":"user","content":"masked"}]}`)
	cache := protocol.NewRequestAuditCache()
	const limit = 1024
	if err := AuditInstanceBodyWithinCache(cache, protocol.OpenAIChat, body, limit); err != nil {
		t.Fatal(err)
	}
	route, budget := capacityRoute("openai-compatible", 200, 100), RequestBudget{Output: 100}
	if fit, err := CheckCandidateBodyWithinCache(cache, bytes.Clone(body), route, budget, limit); err != nil || !fit.Fits() {
		t.Fatalf("identical body failed fit: %+v %v", fit, err)
	}
	_, err := CheckCandidateBodyWithinCache(cache, body, route, budget, int64(len(body)-1))
	capacityError(t, err, CodeBodyTooLarge)
	rewritten := bytes.Replace(body, []byte(`masked`), []byte(`\ud800`), 1)
	_, err = CheckCandidateBodyWithinCache(cache, rewritten, route, budget, limit)
	capacityError(t, err, CodeInvalidRequest)
	newOutput := bytes.Replace(body, []byte(`100`), []byte(`101`), 1)
	_, err = CheckCandidateBodyWithinCache(cache, newOutput, route, budget, limit)
	if e := capacityError(t, err, CodeInvalidRequest); e.reason != reasonOutputBudgetChanged {
		t.Fatalf("rewritten output lost its budget-change refusal: %v", err)
	}
}

func TestCheckCandidateBodyNativeDefaultEstimateBound(t *testing.T) {
	// An omitted limit keeps the codec's smaller default for the advisory
	// estimate, even though the frozen budget check uses the gateway hard cap.
	body := []byte(`{"model":"wire-model","max_output_tokens":100,"input":"` + strings.Repeat("x", 8<<20) + `"}`)
	route := capacityRoute("openai-responses", 200, 100)
	if fit, err := CheckCandidateBody(body, route, RequestBudget{Output: 100}); err != nil || fit.InputKnown || !fit.Fits() {
		t.Fatalf("unbounded-call advisory estimate: %+v %v", fit, err)
	}
	if fit, err := CheckCandidateBodyWithin(body, route, RequestBudget{Output: 100}, int64(len(body))); err != nil || !fit.InputKnown || fit.Mismatch != MismatchContextEstimate {
		t.Fatalf("explicitly bounded advisory estimate: %+v %v", fit, err)
	}
}

// The decoded estimate ignores wire-only growth: escaping, whitespace, the
// compacted top level and configured route body members are not conversation
// content and do not consume the caller's window.
func TestCandidateEstimateIgnoresWireForm(t *testing.T) {
	wide := capacityRoute("openai-compatible", 1<<20, 8192)
	estimate := func(raw string) int64 {
		t.Helper()
		evaluation, err := EvaluateCandidate(capacityRequest(t, raw), wide, RequestBudget{Output: 64})
		if err != nil {
			t.Fatal(err)
		}
		if !evaluation.Fit.InputKnown {
			t.Fatalf("known estimate expected: %+v", evaluation.Fit)
		}
		return evaluation.Fit.Input
	}
	literal := estimate(`{"model":"route","messages":[{"role":"user","content":"中"}]}`)
	escaped := estimate(`{"model":"route","messages":[{"role":"user","content":"\u4e2d"}]}`)
	if escaped != literal {
		t.Fatalf("escaped text changed the decoded estimate: literal=%d escaped=%d", literal, escaped)
	}
	spacedRaw := `{ "model" : "route" , "messages" : [ { "role" : "user" , "content" : "x" } ] }`
	spaced := estimate(spacedRaw)
	if compact := estimate(`{"model":"route","messages":[{"role":"user","content":"x"}]}`); spaced != compact {
		t.Fatalf("wire whitespace changed the decoded estimate: spaced=%d compact=%d", spaced, compact)
	}

	evaluation, err := EvaluateCandidate(capacityRequest(t, spacedRaw), wide, RequestBudget{Output: 10})
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(evaluation.Body, []byte(`"model" : "wire-model"`)) || !bytes.HasPrefix(evaluation.Body, []byte(`{"max_tokens":10,"messages":[ { "role" : "user" , "content" : "x" } ],"model":"wire-model"}`)) {
		t.Fatalf("top level must be compact while preserved member bytes stay raw: %s", evaluation.Body)
	}

	longRoute := wide
	longRoute.ModelBody = map[string]json.RawMessage{"template": json.RawMessage(`"long-value"`)}
	shortRoute := wide
	shortRoute.ModelBody = map[string]json.RawMessage{"template": json.RawMessage(`"x"`)}
	long, err := EvaluateCandidate(capacityRequest(t, spacedRaw), longRoute, RequestBudget{Output: 10})
	if err != nil {
		t.Fatal(err)
	}
	short, err := EvaluateCandidate(capacityRequest(t, spacedRaw), shortRoute, RequestBudget{Output: 10})
	if err != nil {
		t.Fatal(err)
	}
	if long.Fit.Input != short.Fit.Input {
		t.Fatalf("configured route body changed the decoded estimate: long=%d short=%d", long.Fit.Input, short.Fit.Input)
	}
}

func TestFreezeRequestBudgetDoesNotDeriveFromBodyEstimate(t *testing.T) {
	req := capacityRequest(t, `{"model":"route","messages":[{"role":"user","content":"`+strings.Repeat("x", 2048)+`"}]}`)
	budget, err := FreezeRequestBudget(req, 321)
	if err != nil {
		t.Fatal(err)
	}
	if budget.Output != 321 {
		t.Fatalf("budget=%+v", budget)
	}
	evaluation, err := EvaluateCandidate(req, capacityRoute("openai-compatible", 1<<20, 8192), budget)
	if err != nil || !evaluation.Fit.Fits() || evaluation.Fit.Input <= InputAllowance {
		t.Fatalf("estimate=%+v err=%v", evaluation.Fit, err)
	}
}

// Admission composes the frozen budget with each saved member: a small member is
// a mismatch (skip), not a request-level failure, so the next candidate can
// still serve the same complete request.
func TestCandidateOrderSkipsSmallMemberWithoutFailing(t *testing.T) {
	req := capacityRequest(t, `{"model":"route","messages":[{"role":"user","content":"`+strings.Repeat("x", 2048)+`"}]}`)
	budget, err := FreezeRequestBudget(req, 4096)
	if err != nil {
		t.Fatal(err)
	}
	small := capacityRoute("openai-compatible", 4096, 8192)
	smallEvaluation, err := EvaluateCandidate(req, small, budget)
	if err != nil {
		t.Fatalf("a smaller member must be a mismatch, not an error: %v", err)
	}
	if smallEvaluation.Fit.Mismatch != MismatchContextEstimate || smallEvaluation.Body == nil {
		t.Fatalf("small member fit=%+v", smallEvaluation.Fit)
	}
	large := capacityRoute("openai-compatible", 1<<20, 8192)
	largeEvaluation, err := EvaluateCandidate(req, large, budget)
	if err != nil || !largeEvaluation.Fit.Fits() {
		t.Fatalf("later member must still fit: %+v %v", largeEvaluation.Fit, err)
	}
	if got := capacityInt(t, capacityTop(t, largeEvaluation.Body)["max_tokens"]); got != budget.Output {
		t.Fatalf("later member budget=%d", got)
	}
}
