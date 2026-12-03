package gateway

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"sluice/internal/configured"
	"sluice/internal/jsonstrict"
	"sluice/internal/protocol"
	"sluice/internal/requestbudget"
	"sluice/internal/upstream"
)

// legacyEvaluateCandidate already exists in candidate_reuse_test.go. These
// cases pin the admission fast path against it: every field, the exact body
// bytes and every error remain the complete path's result.

func TestEvaluateCandidateAdmissionMatchesLegacy(t *testing.T) {
	plain := reuseEvaluationRequest(t, `{"model":"router","messages":[{"role":"user","content":"hello"}],"max_tokens":1024,"stream":true}`)
	tooled := reuseEvaluationRequest(t, `{"model":"router","messages":[{"role":"user","content":"x"}],"tools":[{"type":"function","function":{"name":"x","parameters":{"type":"object"}}}],"max_tokens":1024}`)
	thinking := reuseEvaluationRequest(t, `{"model":"router","messages":[{"role":"user","content":"x"}],"reasoning_effort":"high","max_tokens":1024}`)
	template := reuseEvaluationRequest(t, `{"model":"router","messages":[{"role":"user","content":"x"}],"reasoning_effort":"high","chat_template_kwargs":{"enabled":true},"max_tokens":1024}`)
	history := reuseEvaluationRequest(t, `{"model":"router","messages":[{"role":"assistant","reasoning_content":"thought","content":"reply"},{"role":"user","content":"next"}],"max_tokens":1024}`)
	image := reuseEvaluationRequest(t, `{"model":"router","messages":[{"role":"user","content":[{"type":"text","text":"look"},{"type":"image_url","image_url":{"url":"https://media.example.test/a.png"}}]}],"max_tokens":1024}`)
	nearLimit := reuseEvaluationRequest(t, `{"model":"router","messages":[{"role":"user","content":"`+strings.Repeat("x", 240<<10)+`"}],"max_tokens":1024}`)
	tooBig := reuseEvaluationRequest(t, `{"model":"router","messages":[{"role":"user","content":"`+strings.Repeat("x", 512<<10)+`"}],"max_tokens":1024}`)

	base := reuseEvaluationRoute("shared-wire")
	base.ProviderBody = map[string]json.RawMessage{"temperature": json.RawMessage("0.2")}
	warm := reuseEvaluationRoute("shared-wire")
	warm.ProviderBody = map[string]json.RawMessage{"temperature": json.RawMessage("0.2"), "reasoning_effort": json.RawMessage(`"low"`)}
	hot := reuseEvaluationRoute("shared-wire")
	hot.ModelBody = map[string]json.RawMessage{"top_p": json.RawMessage("0.9"), "max_tokens": json.RawMessage("2048")}
	distinct := reuseEvaluationRoute("other-wire")
	distinct.API = "anthropic-messages"
	overBudget := tooLargeRoute()
	toolCapped := reuseEvaluationRoute("shared-wire")
	caps := configured.InstanceSpec{Limit: configured.Limit{Context: 1 << 20, Output: 8192}, Tools: false, Images: true}
	toolCapped.Capabilities = &caps
	imageCapped := reuseEvaluationRoute("shared-wire")
	caps = configured.InstanceSpec{Limit: configured.Limit{Context: 1 << 20, Output: 8192}, Tools: true, Images: false}
	imageCapped.Capabilities = &caps
	unknown := reuseEvaluationRoute("shared-wire")
	unknown.ProviderBody = map[string]json.RawMessage{"store": json.RawMessage("false")}
	vendorStream := reuseEvaluationRoute("shared-wire")
	vendorStream.ProviderBody = map[string]json.RawMessage{"stream_options": json.RawMessage(`{"vendor":true}`)}
	parallelNull := reuseEvaluationRoute("shared-wire")
	parallelNull.ProviderBody = map[string]json.RawMessage{"parallel_tool_calls": json.RawMessage(`null`)}
	parallelFalse := reuseEvaluationRoute("shared-wire")
	parallelFalse.ProviderBody = map[string]json.RawMessage{"parallel_tool_calls": json.RawMessage(`false`)}
	thinkingExtra := reuseEvaluationRoute("shared-wire")
	thinkingExtra.ProviderBody = map[string]json.RawMessage{"thinking": json.RawMessage(`{"type":"enabled","vendor":1}`)}
	thinkingNull := reuseEvaluationRoute("shared-wire")
	thinkingNull.ProviderBody = map[string]json.RawMessage{"thinking": json.RawMessage(`null`)}
	badResponse := reuseEvaluationRoute("shared-wire")
	badResponse.ProviderBody = map[string]json.RawMessage{"response_format": json.RawMessage(`{"type":"json_schema"}`)}
	official := reuseEvaluationRoute("gpt-5.2")
	official.BaseURL = "https://api.openai.com/v1"

	for _, tc := range []struct {
		name   string
		req    ValidatedRequest
		routes []configured.Route
		budget RequestBudget
		wantOK []bool
	}{
		{"safe-shapes", plain, []configured.Route{base, warm, hot, base}, RequestBudget{Output: 1024}, []bool{true, true, true, true}},
		{"thinking-source", thinking, []configured.Route{warm, hot}, RequestBudget{Output: 1024}, []bool{true, true}},
		{"template-fallback", template, []configured.Route{warm}, RequestBudget{Output: 1024}, []bool{false}},
		{"assistant-history", history, []configured.Route{base, hot}, RequestBudget{Output: 1024}, []bool{true, true}},
		{"tools", tooled, []configured.Route{base, toolCapped, toolCapped}, RequestBudget{Output: 1024}, []bool{true, true, true}},
		{"images", image, []configured.Route{base, imageCapped, imageCapped}, RequestBudget{Output: 1024}, []bool{true, true, true}},
		{"near-limit", nearLimit, []configured.Route{base}, RequestBudget{Output: 1024}, []bool{true}},
		{"size-refusal", tooBig, []configured.Route{base}, RequestBudget{Output: 1024}, []bool{true}},
		{"native-fallback", plain, []configured.Route{distinct}, RequestBudget{Output: 1024}, []bool{false}},
		{"unknown-overlay-fallback", plain, []configured.Route{unknown}, RequestBudget{Output: 1024}, []bool{false}},
		{"vendor-stream-fallback", plain, []configured.Route{vendorStream}, RequestBudget{Output: 1024}, []bool{false}},
		{"parallel-null-fallback", plain, []configured.Route{parallelNull}, RequestBudget{Output: 1024}, []bool{false}},
		{"parallel-false-fast", plain, []configured.Route{parallelFalse}, RequestBudget{Output: 1024}, []bool{true}},
		{"thinking-extra-fallback", plain, []configured.Route{thinkingExtra}, RequestBudget{Output: 1024}, []bool{false}},
		{"thinking-null-fallback", plain, []configured.Route{thinkingNull}, RequestBudget{Output: 1024}, []bool{false}},
		{"response-format-fallback", plain, []configured.Route{badResponse}, RequestBudget{Output: 1024}, []bool{false}},
		{"official-fallback", plain, []configured.Route{official}, RequestBudget{Output: 1024}, []bool{false}},
		{"over-budget", plain, []configured.Route{overBudget}, RequestBudget{Output: 5000}, []bool{true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cache := NewRequestEvaluationCache()
			for i, route := range tc.routes {
				legacy, legacyErr := legacyEvaluateCandidate(tc.req, route, tc.budget)
				cached, deferred, ok, cachedErr := EvaluateCandidateAdmission(cache, tc.req, route, tc.budget)
				if ok != tc.wantOK[i] {
					t.Fatalf("%d %s: fast path = %v, want %v", i, route.UpstreamModel, ok, tc.wantOK[i])
				}
				if deferred {
					if len(cached.Body) != 0 {
						t.Fatalf("%d: deferred evaluation carried a body", i)
					}
					cached, cachedErr = materializeAdmissionForTest(t, cache, tc.req, route, tc.budget, cached)
				}
				assertSameCandidateEvaluation(t, route, legacy, legacyErr, cached, cachedErr)
				if deferred && len(cached.Body) == 0 && cachedErr == nil {
					t.Fatalf("%d: materialized body is empty", i)
				}
			}
		})
	}
}

func materializeAdmissionForTest(t *testing.T, cache *RequestEvaluationCache, req ValidatedRequest, route configured.Route, budget RequestBudget, evaluation CandidateEvaluation) (CandidateEvaluation, error) {
	t.Helper()
	body, thinking, err := MaterializeCandidateAdmissionBody(cache, req, route, budget)
	if err != nil {
		return CandidateEvaluation{}, err
	}
	evaluation.Body, evaluation.Thinking = body, thinking
	return evaluation, nil
}

// TestCandidateSourceNeedsToolsAdmissionMatchesFull pins the source preflight
// fast path, including the shapes it must hand back to the full assembly.
func TestCandidateSourceNeedsToolsAdmissionMatchesFull(t *testing.T) {
	plain := reuseEvaluationRequest(t, `{"model":"router","messages":[{"role":"user","content":"x"}]}`)
	tooled := reuseEvaluationRequest(t, `{"model":"router","messages":[{"role":"user","content":"x"}],"tools":[{"type":"function","function":{"name":"x","parameters":{"type":"object"}}}]}`)
	image := reuseEvaluationRequest(t, `{"model":"router","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"https://media.example.test/a.png"}}]}]}`)
	base := reuseEvaluationRoute("shared-wire")
	base.ProviderBody = map[string]json.RawMessage{"temperature": json.RawMessage("0.5")}
	contentOverlay := reuseEvaluationRoute("shared-wire")
	contentOverlay.ProviderBody = map[string]json.RawMessage{"store": json.RawMessage("false")}
	imageCapped := reuseEvaluationRoute("shared-wire")
	caps := configured.InstanceSpec{Limit: configured.Limit{Context: 1 << 20, Output: 8192}, Tools: true, Images: false}
	imageCapped.Capabilities = &caps
	for _, tc := range []struct {
		name  string
		req   ValidatedRequest
		route configured.Route
	}{
		{"plain", plain, base},
		{"tooled", tooled, base},
		{"image", image, imageCapped},
		{"fallback", plain, contentOverlay},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cache := NewRequestEvaluationCache()
			want, wantErr := CandidateSourceNeedsTools(tc.req, tc.route)
			got, gotErr := CandidateSourceNeedsToolsReuse(cache, tc.req, tc.route)
			if want != got || (wantErr == nil) != (gotErr == nil) || wantErr != nil && wantErr.Error() != gotErr.Error() {
				t.Fatalf("preflight differs: legacy=%v/%v cached=%v/%v", want, wantErr, got, gotErr)
			}
		})
	}
}

func TestCandidateAdmissionSkipsAnalysisForExcludedRoutes(t *testing.T) {
	plain := reuseEvaluationRequest(t, `{"model":"router","messages":[{"role":"user","content":"x"}]}`)
	large := reuseEvaluationRequest(t, `{"model":"router","messages":[{"role":"user","content":"`+strings.Repeat("x", jsonstrict.MaxBytes)+`"}]}`)
	chat := reuseEvaluationRoute("wire")
	native := chat
	native.API = "anthropic-messages"
	unsupported := chat
	unsupported.ProviderBody = map[string]json.RawMessage{"store": json.RawMessage("false")}
	for _, tc := range []struct {
		name  string
		req   ValidatedRequest
		route configured.Route
	}{
		{"large-chat", large, chat},
		{"native-target", plain, native},
		{"unsupported-overlay", plain, unsupported},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cache := NewRequestEvaluationCache()
			want, wantErr := CandidateSourceNeedsTools(tc.req, tc.route)
			got, gotErr := CandidateSourceNeedsToolsReuse(cache, tc.req, tc.route)
			assertSameEvaluationError(t, wantErr, gotErr)
			if want != got || cache.request != nil {
				t.Errorf("preflight needs tools=%v want %v; built fast analysis=%v", got, want, cache.request != nil)
			}
			cache = NewRequestEvaluationCache()
			budget := RequestBudget{Output: 1024}
			legacy, legacyErr := legacyEvaluateCandidate(tc.req, tc.route, budget)
			cached, deferred, fast, cachedErr := EvaluateCandidateAdmission(cache, tc.req, tc.route, budget)
			assertSameCandidateEvaluation(t, tc.route, legacy, legacyErr, cached, cachedErr)
			if deferred || fast || cache.request != nil {
				t.Errorf("evaluation deferred=%v fast=%v built fast analysis=%v", deferred, fast, cache.request != nil)
			}
		})
	}
}

// TestMaterializeCandidateAdmissionBodyMatchesCompleteAssembly pins the exact
// selected bytes and thinking requirement, including the request's own output
// rewrite and `stream_options` target policy.
func TestMaterializeCandidateAdmissionBodyMatchesCompleteAssembly(t *testing.T) {
	for _, tc := range []struct {
		name  string
		raw   string
		value json.RawMessage
	}{
		{"compact", `{"model":"router","messages":[{"role":"user","content":"x"}],"max_tokens":99,"stream":true}`, json.RawMessage("0.3")},
		{"whitespace", "{\n \"model\": \"router\",\n \"messages\": [ { \"role\": \"user\", \"content\": \"x\" } ],\n \"max_tokens\": 99,\n \"stream\": true\n}", json.RawMessage(" 0.3 ")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := reuseEvaluationRequest(t, tc.raw)
			route := reuseEvaluationRoute("shared-wire")
			route.ProviderBody = map[string]json.RawMessage{"temperature": tc.value}
			cache := NewRequestEvaluationCache()
			want, wantErr := legacyEvaluateCandidate(req, route, RequestBudget{Output: 1024})
			body, thinking, err := MaterializeCandidateAdmissionBody(cache, req, route, RequestBudget{Output: 1024})
			if wantErr != nil || err != nil {
				t.Fatalf("errors: legacy=%v fast=%v", wantErr, err)
			}
			if !bytes.Equal(want.Body, body) || want.Thinking != thinking {
				t.Fatalf("materialized body differs:\n legacy=%s\n fast=%s\n thinking %v/%v", want.Body, body, want.Thinking, thinking)
			}
		})
	}
}

func TestEvaluateCandidateAdmissionStrictBoundaryParity(t *testing.T) {
	const prefix = `{"model":"router","messages":[{"role":"user","content":"x"}]`
	req := reuseEvaluationRequest(t, prefix+`}`)
	for _, tc := range []struct {
		name    string
		value   string
		counter error
	}{
		{"depth", strings.Repeat("[", jsonstrict.MaxDepth) + "0" + strings.Repeat("]", jsonstrict.MaxDepth), jsonstrict.ErrTooDeep},
		// Array delimiters plus scalar tokens; only the token counter can fail.
		{"tokens", "[" + strings.Repeat("0,", jsonstrict.MaxBytes-3) + "0]", jsonstrict.ErrTooLarge},
		// Two members per object, three tokens per member: the composed body
		// exceeds the member budget well before reaching the token budget.
		{"members", "[" + strings.Repeat(`{"a":0,"b":0},`, jsonstrict.MaxBytes/8-1) + `{"a":0,"b":0}]`, jsonstrict.ErrTooLarge},
	} {
		t.Run(tc.name, func(t *testing.T) {
			route := reuseEvaluationRoute("shared-wire")
			if !chatAdmissionRouteEligible(req, route) {
				t.Fatal("base route is not eligible")
			}
			// The output rewrite owns this field, but the pre-rewrite assembly
			// must still validate it. A standalone overlay is structurally valid.
			route.ProviderBody = map[string]json.RawMessage{"max_tokens": json.RawMessage(tc.value)}
			if !chatAdmissionOverlaySafe(route) || chatAdmissionRouteEligible(req, route) {
				t.Fatal("expected an allowlisted overlay excluded only by a structural guard")
			}
			withinBytes := int64(len(req.Body))+RouteOverlayBytes(route) <= jsonstrict.MaxBytes
			if withinBytes != (tc.name == "depth") || (withinBytes && overlayDepthSafe(route)) {
				t.Fatal("depth must hit the overlay depth guard; aggregate cases must hit the earlier byte guard")
			}
			if err := jsonstrict.CheckNoDuplicateKeys(route.ProviderBody["max_tokens"]); err != nil {
				t.Fatalf("standalone overlay must pass strict validation: %v", err)
			}
			if err := jsonstrict.CheckNoDuplicateKeys([]byte(prefix + `,"max_tokens":` + tc.value + `}`)); !errors.Is(err, tc.counter) {
				t.Fatalf("composed strict scanner got %v, want %v", err, tc.counter)
			}
			cache := NewRequestEvaluationCache()
			want, wantErr := CandidateSourceNeedsTools(req, route)
			got, gotErr := CandidateSourceNeedsToolsReuse(cache, req, route)
			assertSameEvaluationError(t, &Error{Code: CodeInvalidRequest, Detail: "the selected request could not be assembled"}, wantErr)
			assertSameEvaluationError(t, wantErr, gotErr)
			if got != want || cache.request != nil {
				t.Fatal("preflight did not use the complete path")
			}
			budget := RequestBudget{Output: 1024}
			legacy, legacyErr := legacyEvaluateCandidate(req, route, budget)
			cached, deferred, fast, cachedErr := EvaluateCandidateAdmission(cache, req, route, budget)
			if deferred || fast || cache.request != nil {
				t.Fatal("evaluation did not use the complete path")
			}
			assertSameEvaluationError(t, &Error{Code: CodeInvalidRequest, Detail: "selected request could not be assembled"}, legacyErr)
			assertSameCandidateEvaluation(t, route, legacy, legacyErr, cached, cachedErr)
		})
	}
}

// TestEvaluateCandidateAdmissionPostOutputStructureFallback pins the second
// composed-size gate: a pre-output body can fit the scanner reference size while
// the output rewrite crosses it. The fast path must defer to the complete
// evaluation with identical Fit.
func TestEvaluateCandidateAdmissionPostOutputStructureFallback(t *testing.T) {
	prefix := `{"model":"router","messages":[{"role":"user","content":"`
	suffix := `"}]}`
	content := strings.Repeat("x", jsonstrict.MaxBytes-10-len(prefix)-len(suffix))
	req := ValidatedRequest{Protocol: protocol.OpenAIChat, Body: json.RawMessage(prefix + content + suffix), Limits: requestbudget.Limits{HardCap: 16 << 20}}
	route := reuseEvaluationRoute("shared-wire")
	cache := NewRequestEvaluationCache()
	analysis := cache.eligibleChatAnalysis(req, route)
	if analysis == nil {
		t.Fatal("fixture failed before composition")
	}
	top, _, err := chatCandidateTop(analysis, route)
	if err != nil || !chatCandidateEstimateSafe(top) || !chatComposedStructureSafe(top) {
		t.Fatalf("fixture failed before the output rewrite: %v", err)
	}
	if err := singleChoice(top); err != nil {
		t.Fatal(err)
	}
	if err := setChatOutputBudget(top, 1024, false); err != nil {
		t.Fatal(err)
	}
	if chatComposedStructureSafe(top) || upstream.RawObjectSize(top) > req.Limits.HardCap {
		t.Fatal("fixture must hit the post-output structural byte guard, not the hard cap")
	}
	legacy, legacyErr := legacyEvaluateCandidate(req, route, RequestBudget{Output: 1024})
	cached, _, ok, cachedErr := EvaluateCandidateAdmission(cache, req, route, RequestBudget{Output: 1024})
	if ok {
		t.Fatalf("fast path accepted a post-output composed body above the scanner reference size")
	}
	assertSameCandidateEvaluation(t, route, legacy, legacyErr, cached, cachedErr)
}

// TestEvaluateCandidateAdmissionLegacyFunctions pins the Chat legacy function
// declaration: the snapshot counts it exactly like ChatBodyNeedsTools, and the
// source codec rejects the legacy member, so admission keeps the complete path
// and its tool-capped refusal rather than materializing a deferred body.
func TestEvaluateCandidateAdmissionLegacyFunctions(t *testing.T) {
	req := reuseEvaluationRequest(t, `{"model":"router","messages":[{"role":"user","content":"x"}],"functions":[{"name":"x","parameters":{"type":"object"}}],"max_tokens":1024}`)
	base := reuseEvaluationRoute("shared-wire")
	toolCapped := reuseEvaluationRoute("shared-wire")
	caps := configured.InstanceSpec{Limit: configured.Limit{Context: 1 << 20, Output: 8192}, Tools: false, Images: true}
	toolCapped.Capabilities = &caps
	budget := RequestBudget{Output: 1024}
	for _, route := range []configured.Route{base, toolCapped} {
		legacy, legacyErr := legacyEvaluateCandidate(req, route, budget)
		cache := NewRequestEvaluationCache()
		cached, deferred, ok, cachedErr := EvaluateCandidateAdmission(cache, req, route, budget)
		if ok || deferred {
			t.Fatalf("%s: legacy functions must keep the complete path", route.UpstreamModel)
		}
		if !cached.NeedsTools {
			t.Fatalf("%s: legacy functions were not counted as tools", route.UpstreamModel)
		}
		assertSameCandidateEvaluation(t, route, legacy, legacyErr, cached, cachedErr)
	}
}

// TestMaterializeCandidateAdmissionBodyKeepsCandidateKey pins the one deferred
// slot: materializing a different candidate must rebuild its own body, never
// return the candidate that happened to be evaluated last.
func TestMaterializeCandidateAdmissionBodyKeepsCandidateKey(t *testing.T) {
	req := reuseEvaluationRequest(t, `{"model":"router","messages":[{"role":"user","content":"x"}],"max_tokens":1024}`)
	a := reuseEvaluationRoute("wire-a")
	b := reuseEvaluationRoute("wire-b")
	budget := RequestBudget{Output: 1024}
	cache := NewRequestEvaluationCache()

	if _, deferred, ok, err := EvaluateCandidateAdmission(cache, req, a, budget); !ok || !deferred || err != nil {
		t.Fatalf("candidate a: deferred=%v ok=%v err=%v", deferred, ok, err)
	}
	if _, deferred, ok, err := EvaluateCandidateAdmission(cache, req, b, budget); !ok || !deferred || err != nil {
		t.Fatalf("candidate b: deferred=%v ok=%v err=%v", deferred, ok, err)
	}

	wantA, wantErrA := legacyEvaluateCandidate(req, a, budget)
	bodyA, thinkingA, errA := MaterializeCandidateAdmissionBody(cache, req, a, budget)
	if wantErrA != nil || errA != nil || !bytes.Equal(wantA.Body, bodyA) || wantA.Thinking != thinkingA {
		t.Fatalf("candidate a rebuild differs: legacy err=%v fast err=%v", wantErrA, errA)
	}

	wantB, wantErrB := legacyEvaluateCandidate(req, b, budget)
	bodyB, thinkingB, errB := MaterializeCandidateAdmissionBody(cache, req, b, budget)
	if wantErrB != nil || errB != nil || !bytes.Equal(wantB.Body, bodyB) || wantB.Thinking != thinkingB {
		t.Fatalf("candidate b rebuild differs: legacy err=%v fast err=%v", wantErrB, errB)
	}
	if bytes.Equal(bodyA, bodyB) {
		t.Fatal("two distinct upstream models produced the same body")
	}

	// The slot was consumed by b; a later a materialization must still rebuild.
	bodyAAgain, _, errAAgain := MaterializeCandidateAdmissionBody(cache, req, a, budget)
	if errAAgain != nil || !bytes.Equal(bodyA, bodyAAgain) {
		t.Fatal("cleared deferred slot did not rebuild candidate a")
	}
}

// TestEvaluateCandidateAdmissionRejectsReplacedBody proves the snapshot is
// bound to the exact admitted bytes: a replaced body must be analyzed again and
// keep the original image capability refusal.
func TestEvaluateCandidateAdmissionRejectsReplacedBody(t *testing.T) {
	req := reuseEvaluationRequest(t, `{"model":"router","messages":[{"role":"user","content":"x"}],"max_tokens":1024}`)
	req.Body = []byte(`{"model":"router","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"https://media.example.test/a.png"}}]}],"max_tokens":1024}`)
	route := reuseEvaluationRoute("shared-wire")
	caps := configured.InstanceSpec{Limit: configured.Limit{Context: 1 << 20, Output: 8192}, Tools: true, Images: false}
	route.Capabilities = &caps
	budget := RequestBudget{Output: 1024}

	legacy, legacyErr := legacyEvaluateCandidate(req, route, budget)
	cache := NewRequestEvaluationCache()
	cached, deferred, ok, cachedErr := EvaluateCandidateAdmission(cache, req, route, budget)
	if !ok || deferred {
		t.Fatalf("fast path deferred=%v ok=%v", deferred, ok)
	}
	if !errors.Is(cachedErr, ErrCandidateImages) || !errors.Is(legacyErr, ErrCandidateImages) {
		t.Fatalf("image refusal lost: legacy=%v fast=%v", legacyErr, cachedErr)
	}
	assertSameCandidateEvaluation(t, route, legacy, legacyErr, cached, cachedErr)
}

// TestRequestHasImagesUsesNativeSnapshot pins the native request facts path:
// the snapshot's media walk answers the image question without parsing the
// source again, and a replaced body is still measured from its new bytes.
func TestRequestHasImagesUsesNativeSnapshot(t *testing.T) {
	png := mediaTestPayload("png")
	rc := configured.RequestContext{Protocol: protocol.AnthropicMessages}
	req := nativeRequest(t, rc, `{"model":"router","max_tokens":10,"messages":[{"role":"user","content":[`+
		`{"type":"image","source":{"type":"base64","media_type":"image/png","data":"`+png+`"}}]}]}`)
	if req.RequestSnapshot() == nil {
		t.Fatal("native request has no snapshot")
	}
	has, err := RequestHasImages(req)
	if err != nil || !has {
		t.Fatalf("native image not detected: has=%v err=%v", has, err)
	}
	req.Body = []byte(`{"model":"router","max_tokens":10,"messages":[{"role":"user","content":"plain text"}]}`)
	if req.RequestSnapshot() != nil {
		t.Fatal("snapshot still matches a replaced body")
	}
	has, err = RequestHasImages(req)
	if err != nil || has {
		t.Fatalf("replaced text body reported media: has=%v err=%v", has, err)
	}
}
