package gateway

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"sluice/internal/configured"
	"sluice/internal/credentials"
	"sluice/internal/protocol"
	"sluice/internal/reasoningcarry"
	"sluice/internal/upstream"
)

// legacyEvaluateCandidate is a frozen reference copy of EvaluateCandidate from
// before request-scoped candidate reuse. It exists only to prove the cached
// path is equivalent; do not change its behavior.
func legacyEvaluateCandidate(req ValidatedRequest, route configured.Route, budget RequestBudget) (CandidateEvaluation, error) {
	if err := checkCapacityInputs(route, budget); err != nil {
		return CandidateEvaluation{}, err
	}
	selected, err := validateSelectedWithin(req, route, false, &budget.Output)
	if err == errCandidateTools {
		return CandidateEvaluation{NeedsTools: true}, nil
	}
	if err != nil {
		return CandidateEvaluation{}, err
	}
	id, ok := configured.ProtocolForAPI(route.API)
	if !ok {
		return CandidateEvaluation{}, errf(CodeInvalidRequest, "selected protocol is unavailable")
	}
	media, err := auditInstanceMediaWithin(id, selected.Body, req.bodyLimits().HardCapLimit())
	if err != nil {
		return CandidateEvaluation{}, err
	}
	if media.Images > 0 && route.Capabilities != nil && !route.Capabilities.Images {
		return CandidateEvaluation{NeedsImages: true}, ErrCandidateImages
	}
	needs, err := requestBodyNeedsToolsWithin(stripInternalCarryInclude(id, selected.Body), id, protocol.RequestOptions{Model: route.UpstreamModel}, req.bodyLimits().HardCapLimit())
	if err != nil {
		return CandidateEvaluation{}, err
	}
	fit, err := CheckCandidateBodyWithin(selected.Body, route, budget, req.bodyLimits().HardCapLimit())
	return CandidateEvaluation{Body: selected.Body, Fit: fit, NeedsTools: needs, NeedsImages: media.Images > 0, Thinking: selected.Thinking}, err
}

func reuseEvaluationRequest(t *testing.T, raw string) ValidatedRequest {
	t.Helper()
	req, err := ValidateRequest([]byte(raw))
	if err != nil {
		t.Fatalf("ValidateRequest: %v", err)
	}
	return req
}

func reuseEvaluationRoute(model string) configured.Route {
	caps := configured.InstanceSpec{Limit: configured.Limit{Context: 1 << 20, Output: 8192}, Tools: true, Images: true}
	return configured.Route{
		ModelID: "public-model", UpstreamModel: model, API: "openai-compatible",
		BaseURL: "https://reuse.example.invalid/v1",
		Limit:   caps.Limit, Capabilities: &caps,
	}
}

func assertSameCandidateEvaluation(t *testing.T, route configured.Route, legacy CandidateEvaluation, legacyErr error, cached CandidateEvaluation, cachedErr error) {
	t.Helper()
	assertSameEvaluationError(t, legacyErr, cachedErr)
	if !bytes.Equal(legacy.Body, cached.Body) ||
		!reflect.DeepEqual(legacy.Fit, cached.Fit) ||
		legacy.NeedsTools != cached.NeedsTools ||
		legacy.NeedsImages != cached.NeedsImages ||
		legacy.Thinking != cached.Thinking {
		t.Fatalf("route %s/%s/%s evaluation differs\n legacy=%+v\n cached=%+v", route.ProviderID, route.UpstreamModel, route.API, legacy, cached)
	}
}

func assertSameEvaluationError(t *testing.T, legacy, cached error) {
	t.Helper()
	if (legacy == nil) != (cached == nil) {
		t.Fatalf("error presence differs: legacy=%v cached=%v", legacy, cached)
	}
	if legacy == nil {
		return
	}
	var legacyGateway, cachedGateway *Error
	if errors.As(legacy, &legacyGateway) && errors.As(cached, &cachedGateway) {
		if legacyGateway.Code != cachedGateway.Code || legacyGateway.Detail != cachedGateway.Detail || legacyGateway.reason != cachedGateway.reason {
			t.Fatalf("gateway error differs: legacy=%+v cached=%+v", legacyGateway, cachedGateway)
		}
		return
	}
	var legacyThinking, cachedThinking *upstream.ThinkingUnsupportedError
	if errors.As(legacy, &legacyThinking) && errors.As(cached, &cachedThinking) {
		if !reflect.DeepEqual(legacyThinking, cachedThinking) {
			t.Fatalf("thinking error differs: legacy=%+v cached=%+v", legacyThinking, cachedThinking)
		}
		return
	}
	if reflect.TypeOf(legacy) != reflect.TypeOf(cached) || legacy.Error() != cached.Error() {
		t.Fatalf("error differs: legacy=%T %v cached=%T %v", legacy, legacy, cached, cached)
	}
}

// TestEvaluateCandidateReuseMatchesLegacy covers the required equivalence
// matrix: several candidates, identical and distinct upstream models, mixed
// protocols, images, tools, over-budget targets and thinking controls. Errors
// keep their exact type, code and Detail.
func TestEvaluateCandidateReuseMatchesLegacy(t *testing.T) {
	plain := reuseEvaluationRequest(t, `{"model":"router","messages":[{"role":"user","content":"hello"}]}`)
	long := reuseEvaluationRequest(t, `{"model":"router","messages":[{"role":"user","content":"`+strings.Repeat("x", 32<<10)+`"}]}`)
	image := reuseEvaluationRequest(t, `{"model":"router","messages":[{"role":"user","content":[{"type":"text","text":"look"},{"type":"image_url","image_url":{"url":"https://media.example.test/a.png"}}]}]}`)
	tools := reuseEvaluationRequest(t, `{"model":"router","messages":[{"role":"user","content":"x"}],"tools":[{"type":"function","function":{"name":"x","parameters":{"type":"object"}}}]}`)
	thinking := reuseEvaluationRequest(t, `{"model":"router","messages":[{"role":"user","content":"x"}],"reasoning_effort":"high"}`)
	tooLarge := RequestBudget{Output: 5000}
	smallContext := configured.InstanceSpec{Limit: configured.Limit{Context: 1000, Output: 8192}, Tools: true, Images: true}
	imageCapable := configured.InstanceSpec{Limit: configured.Limit{Context: 1 << 20, Output: 8192}, Tools: true, Images: true}
	imageIncapable := configured.InstanceSpec{Limit: configured.Limit{Context: 1 << 20, Output: 8192}, Tools: true, Images: false}
	toolIncapable := configured.InstanceSpec{Limit: configured.Limit{Context: 1 << 20, Output: 8192}, Tools: false, Images: true}

	shared := reuseEvaluationRoute("shared-wire")
	sharedA := shared
	sharedA.ProviderID, sharedA.EndpointID = "account-a", "endpoint"
	sharedA.Credential = credentials.Ref{Kind: credentials.KindEnv, Env: "REUSE_KEY_A"}
	sharedA.CredentialDigest = strings.Repeat("a", 64)
	sharedB := shared
	sharedB.ProviderID = "account-b"
	sharedB.Credential = credentials.Ref{Kind: credentials.KindEnv, Env: "REUSE_KEY_B"}
	sharedB.Headers = map[string]string{"X-Static": "different"}

	distinctA := reuseEvaluationRoute("wire-a")
	distinctB := reuseEvaluationRoute("wire-b")
	distinctB.API = "anthropic-messages"
	distinctB.ModelID = "public-model"
	distinctC := reuseEvaluationRoute("wire-c")
	distinctC.ModelID = "other-public-model"

	imageIncapableA := reuseEvaluationRoute("shared-wire")
	imageIncapableA.Capabilities = &imageIncapable
	imageIncapableB := imageIncapableA
	imageIncapableB.ProviderID = "image-account-b"
	imageIncapableB.Credential = credentials.Ref{Kind: credentials.KindEnv, Env: "REUSE_IMAGE_B"}
	imageCapableRoute := reuseEvaluationRoute("shared-wire")
	imageCapableRoute.Capabilities = &imageCapable
	toolIncapableA := reuseEvaluationRoute("shared-wire")
	toolIncapableA.Capabilities = &toolIncapable
	toolIncapableB := toolIncapableA
	toolIncapableB.ProviderID = "tool-account-b"
	toolIncapableB.Credential = credentials.Ref{Kind: credentials.KindEnv, Env: "REUSE_TOOL_B"}
	mistral := reuseEvaluationRoute("deepseek-v4-1-flash-1017")
	mistral.BaseURL = "https://api.mistral.ai/v1"
	mistral.Thinking = "low"
	mistralB := mistral
	mistralB.ProviderID = "mistral-account-b"
	mistralB.Credential = credentials.Ref{Kind: credentials.KindEnv, Env: "REUSE_MISTRAL_B"}
	follow := reuseEvaluationRoute("shared-wire")
	follow.Thinking = "follow"
	small := reuseEvaluationRoute("small-wire")
	small.Limit = smallContext.Limit
	small.Capabilities = &smallContext
	invalidAPI := reuseEvaluationRoute("wire")
	invalidAPI.API = "not-a-protocol"
	noCapacity := reuseEvaluationRoute("wire")
	noCapacity.Limit = configured.Limit{}
	noCapacity.Capabilities = nil

	for _, tc := range []struct {
		name   string
		req    ValidatedRequest
		routes []configured.Route
		budget RequestBudget
	}{
		{"shared-route-inputs", plain, []configured.Route{sharedA, sharedB}, RequestBudget{Output: 1024}},
		{"distinct-models-and-protocols", plain, []configured.Route{distinctA, distinctB, distinctC}, RequestBudget{Output: 1024}},
		{"images", image, []configured.Route{imageIncapableA, imageIncapableB, imageCapableRoute}, RequestBudget{Output: 1024}},
		{"tools", tools, []configured.Route{toolIncapableA, toolIncapableB, sharedA}, RequestBudget{Output: 1024}},
		{"thinking-refusal", thinking, []configured.Route{mistral, mistralB, follow}, RequestBudget{Output: 1024}},
		{"over-budget", plain, []configured.Route{tooLargeRoute(), sharedA}, tooLarge},
		{"small-context", long, []configured.Route{small, sharedA}, RequestBudget{Output: 1024}},
		{"invalid-api", plain, []configured.Route{invalidAPI, sharedA}, RequestBudget{Output: 1024}},
		{"no-capacity", plain, []configured.Route{noCapacity}, RequestBudget{Output: 1024}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cache := NewRequestEvaluationCache()
			for i, route := range tc.routes {
				legacy, legacyErr := legacyEvaluateCandidate(tc.req, route, tc.budget)
				cached, cachedErr := EvaluateCandidateReuse(cache, tc.req, route, tc.budget)
				assertSameCandidateEvaluation(t, route, legacy, legacyErr, cached, cachedErr)
				if i > 0 {
					// A repeated candidate must not change the result either.
					again, againErr := EvaluateCandidateReuse(cache, tc.req, route, tc.budget)
					assertSameCandidateEvaluation(t, route, cached, cachedErr, again, againErr)
				}
			}
		})
	}
}

func tooLargeRoute() configured.Route {
	caps := configured.InstanceSpec{Limit: configured.Limit{Context: 1 << 20, Output: 100}, Tools: true, Images: true}
	route := reuseEvaluationRoute("small-output")
	route.Limit = caps.Limit
	route.Capabilities = &caps
	return route
}

// TestEvaluateCandidateReuseNilCacheIsLegacy pins that the exported wrapper
// without a cache takes the exact same path as the frozen reference.
func TestEvaluateCandidateReuseNilCacheIsLegacy(t *testing.T) {
	req := reuseEvaluationRequest(t, `{"model":"router","messages":[{"role":"user","content":"x"}],"tools":[{"type":"function","function":{"name":"x","parameters":{"type":"object"}}}]}`)
	for _, route := range []configured.Route{reuseEvaluationRoute("m1"), tooLargeRoute(), {API: "not-a-protocol"}} {
		legacy, legacyErr := legacyEvaluateCandidate(req, route, RequestBudget{Output: 5000})
		cached, cachedErr := EvaluateCandidate(req, route, RequestBudget{Output: 5000})
		assertSameCandidateEvaluation(t, route, legacy, legacyErr, cached, cachedErr)
	}
}

// TestCandidateSourceNeedsToolsReuseMatchesLegacy pins the source preflight
// reuse against the uncached path, including a configured overlay that changes
// the wire model only.
func TestCandidateSourceNeedsToolsReuseMatchesLegacy(t *testing.T) {
	plain := reuseEvaluationRequest(t, `{"model":"router","messages":[{"role":"user","content":"x"}]}`)
	tooled := reuseEvaluationRequest(t, `{"model":"router","messages":[{"role":"user","content":"x"}],"tools":[{"type":"function","function":{"name":"x","parameters":{"type":"object"}}}]}`)
	base := reuseEvaluationRoute("m1")
	overlaid := base
	overlaid.UpstreamModel = "m2"
	overlaid.ProviderBody = map[string]json.RawMessage{"temperature": json.RawMessage("0.5")}
	other := base
	other.ProviderID = "other-account"
	other.Credential = credentials.Ref{Kind: credentials.KindEnv, Env: "OTHER"}
	for _, tc := range []struct {
		req    ValidatedRequest
		routes []configured.Route
	}{
		{plain, []configured.Route{base, other, base}},
		{tooled, []configured.Route{base, overlaid, other}},
	} {
		cache := NewRequestEvaluationCache()
		for _, route := range tc.routes {
			legacy, legacyErr := CandidateSourceNeedsTools(tc.req, route)
			cached, cachedErr := CandidateSourceNeedsToolsReuse(cache, tc.req, route)
			if legacy != cached || (legacyErr == nil) != (cachedErr == nil) {
				t.Fatalf("source tools differ for %+v: legacy=%v/%v cached=%v/%v", route, legacy, legacyErr, cached, cachedErr)
			}
			if legacyErr != nil && legacyErr.Error() != cachedErr.Error() {
				t.Fatalf("source tools error differs: legacy=%v cached=%v", legacyErr, cachedErr)
			}
		}
	}
}

func TestNativeAdmissionConsumesOnePreflightAssembly(t *testing.T) {
	req := nativeRequest(t, configured.RequestContext{Protocol: protocol.AnthropicMessages},
		`{"model":"build","max_tokens":10,"messages":[{"role":"user","content":"hi"}]}`)
	a := reuseEvaluationRoute("same-wire-model")
	a.ProviderBody = map[string]json.RawMessage{"temperature": json.RawMessage(`0.2`)}
	b := a
	b.ProviderBody = map[string]json.RawMessage{"temperature": json.RawMessage(`0.8`)}
	budget := RequestBudget{Output: 1024}
	for _, route := range []configured.Route{a, b} {
		cache := NewRequestEvaluationCache()
		if _, err := CandidateSourceNeedsToolsReuse(cache, req, a); err != nil {
			t.Fatal(err)
		}
		if !cache.nativeSource.valid {
			t.Fatal("native preflight did not retain its assembly for evaluation")
		}
		got, deferred, fast, err := EvaluateCandidateAdmission(cache, req, route, budget)
		if cache.nativeSource.valid || len(cache.nativeSource.body) != 0 {
			t.Fatal("evaluation retained preflight bytes after hit or mismatch")
		}
		if deferred || fast {
			t.Fatal("native conversion bypassed complete evaluation")
		}
		want, wantErr := legacyEvaluateCandidate(req, route, budget)
		assertSameCandidateEvaluation(t, route, want, wantErr, got, err)
	}
}

// TestCandidateSourceNeedsToolsReuseAcceptsMessagesMetadataHint pins that a
// Messages metadata object is an accepted source hint now, even when a
// non-Mistral proxy carries it through the generic overlay. The Mistral
// target's own metadata application remains a later target policy step.
func TestCandidateSourceNeedsToolsReuseAcceptsMessagesMetadataHint(t *testing.T) {
	req := nativeRequest(t, configured.RequestContext{Protocol: protocol.AnthropicMessages},
		`{"model":"build","max_tokens":10,"messages":[{"role":"user","content":"hi"}]}`)
	mistral := reuseEvaluationRoute("same-wire-model")
	mistral.BaseURL = "https://api.mistral.ai/v1"
	mistral.ProviderBody = map[string]json.RawMessage{"metadata": json.RawMessage(`{"scope":"provider"}`)}
	mistral.ModelBody = map[string]json.RawMessage{"metadata": json.RawMessage(`{"scope":"model"}`)}
	mistral.EndpointBody = map[string]json.RawMessage{"metadata": json.RawMessage(`{"scope":"endpoint"}`)}
	proxy := mistral
	proxy.BaseURL = "https://api.mistral.ai/proxy/v1"
	for _, order := range [][]configured.Route{{mistral, proxy}, {proxy, mistral}} {
		cache := NewRequestEvaluationCache()
		for _, route := range order {
			needs, err := CandidateSourceNeedsToolsReuse(cache, req, route)
			if err != nil || needs {
				t.Fatalf("%s source preflight: tools=%v err=%v", route.BaseURL, needs, err)
			}
		}
	}
}

// TestRequestEvaluationCacheReusesIdenticalInputs proves that candidates that
// differ only in identity fields the evaluation never reads share one computed
// result, while the source-tools preflight is also computed once per input.
func TestRequestEvaluationCacheReusesIdenticalInputs(t *testing.T) {
	req := reuseEvaluationRequest(t, `{"model":"router","messages":[{"role":"user","content":"x"}]}`)
	budget := RequestBudget{Output: 1024}
	firstRoute := reuseEvaluationRoute("shared-wire")
	secondRoute := firstRoute
	secondRoute.ProviderID = "account-b"
	secondRoute.EndpointID = "endpoint-b"
	secondRoute.Credential = credentials.Ref{Kind: credentials.KindEnv, Env: "REUSE_B"}
	secondRoute.Headers = map[string]string{"X-Static": "different"}
	cache := NewRequestEvaluationCache()
	first, err := EvaluateCandidateReuse(cache, req, firstRoute, budget)
	if err != nil {
		t.Fatal(err)
	}
	second, err := EvaluateCandidateReuse(cache, req, secondRoute, budget)
	if err != nil {
		t.Fatal(err)
	}
	if len(first.Body) == 0 || &first.Body[0] != &second.Body[0] {
		t.Fatal("identical evaluation inputs did not reuse the selected body")
	}
	if needsTools, err := CandidateSourceNeedsToolsReuse(cache, req, firstRoute); err != nil || needsTools {
		t.Fatalf("first source preflight = %v/%v", needsTools, err)
	}
	if needsTools, err := CandidateSourceNeedsToolsReuse(cache, req, secondRoute); err != nil || needsTools {
		t.Fatalf("second source preflight = %v/%v", needsTools, err)
	}
	if cache.analysis(req) != cache.analysis(req) {
		t.Fatal("source analysis was rebuilt")
	}
}

// TestRequestEvaluationCacheSeparatesRouteInputs proves that two routes sharing
// only a wire model do not share a transformation result when their overlay,
// protocol or limit inputs differ.
func TestRequestEvaluationCacheSeparatesRouteInputs(t *testing.T) {
	req := reuseEvaluationRequest(t, `{"model":"router","messages":[{"role":"user","content":"x"}]}`)
	budget := RequestBudget{Output: 1024}
	first := reuseEvaluationRoute("same-wire")
	second := first
	second.API = "anthropic-messages"
	second.ProviderBody = map[string]json.RawMessage{"top_k": json.RawMessage("1")}
	limitRoute := first
	limitRoute.Limit = configured.Limit{Context: 1 << 20, Output: 100}
	limitCaps := configured.InstanceSpec{Limit: limitRoute.Limit, Tools: true, Images: true}
	limitRoute.Capabilities = &limitCaps
	cache := NewRequestEvaluationCache()
	firstEval, firstErr := EvaluateCandidateReuse(cache, req, first, budget)
	limitEval, limitErr := EvaluateCandidateReuse(cache, req, limitRoute, budget)
	legacyLimit, legacyLimitErr := legacyEvaluateCandidate(req, limitRoute, budget)
	assertSameCandidateEvaluation(t, limitRoute, legacyLimit, legacyLimitErr, limitEval, limitErr)
	if limitErr == nil && limitEval.Fit.Mismatch != MismatchOutputBudget {
		t.Fatalf("a target with a different output limit reused a fitting result: %+v", limitEval.Fit)
	}
	secondEval, secondErr := EvaluateCandidateReuse(cache, req, second, budget)
	legacySecond, legacySecondErr := legacyEvaluateCandidate(req, second, budget)
	assertSameCandidateEvaluation(t, second, legacySecond, legacySecondErr, secondEval, secondErr)
	if firstErr == nil && secondErr == nil && string(firstEval.Body) == string(secondEval.Body) {
		t.Fatal("routes with different protocol/overlay inputs reused one transformation")
	}
}

// TestEvaluateCandidateReuseChatFastPathShapes compares the source-object fast
// path with the untouched reference for output-limit spelling, single choice,
// source token conflicts and official targets.
func TestEvaluateCandidateReuseChatFastPathShapes(t *testing.T) {
	official := reuseEvaluationRoute("gpt-5.2")
	official.BaseURL = "https://api.openai.com/v1"
	official.Limit = configured.Limit{Context: 1 << 20, Output: 8192}
	caps := configured.InstanceSpec{Limit: official.Limit, Tools: true, Images: true}
	official.Capabilities = &caps
	plain := reuseEvaluationRoute("plain-wire")
	plain.Limit = official.Limit
	plain.Capabilities = &caps
	budget := RequestBudget{Output: 1024}
	for _, tc := range []struct {
		name  string
		req   ValidatedRequest
		route configured.Route
	}{
		{"official legacy output key", reuseEvaluationRequest(t, `{"model":"router","messages":[{"role":"user","content":"x"}],"max_tokens":512}`), official},
		{"official current output key", reuseEvaluationRequest(t, `{"model":"router","messages":[{"role":"user","content":"x"}],"max_completion_tokens":512}`), official},
		{"plain legacy output key", reuseEvaluationRequest(t, `{"model":"router","messages":[{"role":"user","content":"x"}],"max_tokens":512}`), plain},
		{"conflicting output keys", reuseEvaluationRequest(t, `{"model":"router","messages":[{"role":"user","content":"x"}],"max_tokens":512,"max_completion_tokens":512}`), plain},
		{"stream policy overlay", reuseEvaluationRequest(t, `{"model":"router","messages":[{"role":"user","content":"x"}],"stream":true}`), func() configured.Route {
			route := plain
			route.ProviderBody = map[string]json.RawMessage{"stream_options": json.RawMessage(`{"include_usage":false}`)}
			return route
		}()},
		{"reasoning rename estimate", reuseEvaluationRequest(t, `{"model":"router","messages":[{"role":"user","content":"u"},{"role":"assistant","content":"a","reasoning_content":"visible reasoning text"}],"max_tokens":512}`), func() configured.Route {
			route := plain
			route.ReasoningField = "reasoning"
			return route
		}()},
		{"messages overlay falls back", reuseEvaluationRequest(t, `{"model":"router","messages":[{"role":"user","content":"x"}]}`), func() configured.Route {
			route := plain
			route.ProviderBody = map[string]json.RawMessage{"messages": json.RawMessage(`[{"role":"user","content":"overlay"}]`)}
			return route
		}()},
		{"tools overlay falls back", reuseEvaluationRequest(t, `{"model":"router","messages":[{"role":"user","content":"x"}]}`), func() configured.Route {
			route := plain
			route.ProviderBody = map[string]json.RawMessage{"tools": json.RawMessage(`[{"type":"function","function":{"name":"x","parameters":{"type":"object"}}}]`)}
			return route
		}()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			legacy, legacyErr := legacyEvaluateCandidate(tc.req, tc.route, budget)
			cached, cachedErr := EvaluateCandidateReuse(NewRequestEvaluationCache(), tc.req, tc.route, budget)
			assertSameCandidateEvaluation(t, tc.route, legacy, legacyErr, cached, cachedErr)
		})
	}
}

// TestEvaluateCandidateReuseBoundedRetention pins that the cache keeps only one
// body. A repeated input that is not the immediately preceding candidate is
// rebuilt from the shared source analysis instead of retaining another body.
func TestEvaluateCandidateReuseBoundedRetention(t *testing.T) {
	req := reuseEvaluationRequest(t, `{"model":"router","messages":[{"role":"user","content":"x"}]}`)
	budget := RequestBudget{Output: 1024}
	routes := []configured.Route{reuseEvaluationRoute("m1"), reuseEvaluationRoute("m2"), reuseEvaluationRoute("m1")}
	cache := NewRequestEvaluationCache()
	var first, third CandidateEvaluation
	for i, route := range routes {
		evaluation, err := EvaluateCandidateReuse(cache, req, route, budget)
		if err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			first = evaluation
		}
		if i == 2 {
			third = evaluation
		}
	}
	if string(first.Body) != string(third.Body) {
		t.Fatal("recomputed candidate changed its selected body")
	}
	if len(third.Body) > 0 && &first.Body[0] == &third.Body[0] {
		t.Fatal("bounded cache retained the first body")
	}
	if !cache.hasBody || !bodyKeyEqual(cache.bodyKey, makeBodyKey(req, routes[2], budget)) {
		t.Fatal("cache did not retain the most recent body")
	}
	if cache.analysis(req) != cache.analysis(req) {
		t.Fatal("source analysis was rebuilt")
	}
}

// TestEvaluateCandidateReuseSlotIdentityNotSharedForTypedRefusal pins that a
// route-specific typed refusal is rebuilt, not reused, when only header or
// credential identity differs between two Chat candidates.
func TestEvaluateCandidateReuseSlotIdentityNotSharedForTypedRefusal(t *testing.T) {
	store := testCarryStore(t)
	issuer := configured.Route{EndpointID: "issuer-link", ProviderID: "issuer", API: "openai-responses", BaseURL: "https://api.openai.com/v1", ModelID: "gpt-5.2", UpstreamModel: "gpt-5.2", Limit: configured.Limit{Output: 16, Context: 100}}
	id, err := reasoningcarry.NewID()
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Save(reasoningcarry.Record{Version: 1, Replacement: id, Original: "call_original", Chain: "case:issuer-link", Endpoint: "issuer-link", Model: "issuer-link", Round: "r", Issuer: carryIssuer(issuer), Items: []reasoningcarry.Item{{ID: "rs_origin", Ciphertext: strings.Repeat("s", 4096)}}}); err != nil {
		t.Fatal(err)
	}
	raw := fmt.Sprintf(`{"model":"issuer-link","messages":[{"role":"user","content":"u"},{"role":"assistant","content":null,"tool_calls":[{"id":%q,"type":"function","function":{"name":"look","arguments":"{}"}}]},{"role":"tool","tool_call_id":%q,"content":"ok"}]}`, id, id)
	req, err := ValidateRequest([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	if err := AdmitReasoningCarry(&req, store, issuer.EndpointID, func(string) (string, error) { return "case:issuer-link", nil }); err != nil {
		t.Fatal(err)
	}
	caps := configured.InstanceSpec{Limit: configured.Limit{Context: 1 << 20, Output: 1024}, Tools: true, Images: true}
	first := configured.Route{EndpointID: "endpoint-a", ProviderID: "provider-a", API: "openai-compatible", BaseURL: "https://first.example.invalid/v1", ModelID: "public", UpstreamModel: "wire", Limit: caps.Limit, Capabilities: &caps, Headers: map[string]string{"X-Slot": "a"}, Credential: credentials.Ref{Kind: credentials.KindEnv, Env: "SLOT_A"}}
	second := first
	second.Headers = map[string]string{"X-Slot": "b"}
	second.Credential = credentials.Ref{Kind: credentials.KindEnv, Env: "SLOT_B"}
	budget := RequestBudget{Output: 1024}
	cache := NewRequestEvaluationCache()
	firstEval, firstErr := EvaluateCandidateReuse(cache, req, first, budget)
	legacyFirst, legacyFirstErr := evaluateCandidate(req, first, budget)
	assertSameCandidateEvaluation(t, first, legacyFirst, legacyFirstErr, firstEval, firstErr)
	if firstErr != nil {
		t.Fatalf("first slot refused the replay: %v", firstErr)
	}
	if bytes.Contains(firstEval.Body, []byte("rs_origin")) || !slices.Contains(firstEval.Lossy, protocol.LossThinkingSignature) {
		t.Fatalf("first slot kept sealed history or lost its record: %s %v", firstEval.Body, firstEval.Lossy)
	}
	secondEval, secondErr := EvaluateCandidateReuse(cache, req, second, budget)
	legacySecond, legacySecondErr := evaluateCandidate(req, second, budget)
	assertSameCandidateEvaluation(t, second, legacySecond, legacySecondErr, secondEval, secondErr)
	if secondErr != nil {
		t.Fatalf("second slot refused the replay: %v", secondErr)
	}
	if bytes.Contains(secondEval.Body, []byte("rs_origin")) || !slices.Contains(secondEval.Lossy, protocol.LossThinkingSignature) {
		t.Fatalf("second slot kept sealed history or lost its record: %s %v", secondEval.Body, secondEval.Lossy)
	}
}

// reasoning carry never reuses a target checked for another issuer: the target
// identity check belongs to the source, not to the body transformation key.
func TestEvaluateCandidateReuseSkipsReplayCache(t *testing.T) {
	store := testCarryStore(t)
	route := configured.Route{EndpointID: "issuer-link", ProviderID: "issuer", API: "openai-responses", BaseURL: "https://api.openai.com/v1", ModelID: "gpt-5.2", UpstreamModel: "gpt-5.2", Limit: configured.Limit{Output: 16, Context: 100000}}
	id, err := reasoningcarry.NewID()
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Save(reasoningcarry.Record{Version: 1, Replacement: id, Original: "call_original", Chain: "case:issuer-link", Endpoint: "issuer-link", Model: "issuer-link", Round: "r", Issuer: carryIssuer(route), Items: []reasoningcarry.Item{{ID: "rs_origin", Ciphertext: strings.Repeat("s", 4096)}}}); err != nil {
		t.Fatal(err)
	}
	raw := fmt.Sprintf(`{"model":"issuer-link","messages":[{"role":"user","content":"u"},{"role":"assistant","content":null,"tool_calls":[{"id":%q,"type":"function","function":{"name":"look","arguments":"{}"}}]},{"role":"tool","tool_call_id":%q,"content":"ok"}]}`, id, id)
	replayReq, err := ValidateRequest([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	if err := AdmitReasoningCarry(&replayReq, store, route.EndpointID, func(string) (string, error) { return "case:issuer-link", nil }); err != nil {
		t.Fatal(err)
	}
	if !replayReq.Carry.Replaying() {
		t.Fatal("carry fixture did not replay")
	}
	other := route
	other.ProviderID, other.EndpointID = "other", "other-link"
	other.Credential = credentials.Ref{Kind: credentials.KindEnv, Env: "REUSE_OTHER"}
	budget := RequestBudget{Output: 16}
	cache := NewRequestEvaluationCache()
	legacy, legacyErr := legacyEvaluateCandidate(replayReq, route, budget)
	cached, cachedErr := EvaluateCandidateReuse(cache, replayReq, route, budget)
	assertSameCandidateEvaluation(t, route, legacy, legacyErr, cached, cachedErr)
	legacyOther, legacyOtherErr := legacyEvaluateCandidate(replayReq, other, budget)
	cachedOther, cachedOtherErr := EvaluateCandidateReuse(cache, replayReq, other, budget)
	assertSameCandidateEvaluation(t, other, legacyOther, legacyOtherErr, cachedOther, cachedOtherErr)
	if legacyOtherErr != nil || cachedOtherErr != nil {
		t.Fatalf("alternate issuer refused the replay: legacy=%v cached=%v", legacyOtherErr, cachedOtherErr)
	}
	for _, evaluation := range []CandidateEvaluation{legacyOther, cachedOther} {
		if bytes.Contains(evaluation.Body, []byte("rs_origin")) || bytes.Contains(evaluation.Body, []byte(strings.Repeat("s", 4096))) {
			t.Fatalf("alternate issuer received sealed history: %s", evaluation.Body)
		}
	}
	if !slices.Contains(cachedOther.Lossy, protocol.LossThinkingSignature) {
		t.Fatalf("alternate issuer did not record the sealed loss: %v", cachedOther.Lossy)
	}
}

// TestEvaluateCandidateReuseRoutePolicyRoutes keeps the policy-only route shape
// (nil capabilities) exact under reuse.
func TestEvaluateCandidateReuseRoutePolicyRoutes(t *testing.T) {
	req := reuseEvaluationRequest(t, `{"model":"router","messages":[{"role":"user","content":"x"}]}`)
	route := configured.Route{API: "openai-compatible", ModelID: "public-model", UpstreamModel: "wire", Limit: configured.Limit{Context: 1000, Output: 100}}
	legacy, legacyErr := legacyEvaluateCandidate(req, route, RequestBudget{Output: 100})
	cached, cachedErr := EvaluateCandidateReuse(NewRequestEvaluationCache(), req, route, RequestBudget{Output: 100})
	assertSameCandidateEvaluation(t, route, legacy, legacyErr, cached, cachedErr)
}
