package session

import (
	"encoding/json"
	"errors"
	"reflect"
	"sync/atomic"
	"testing"

	"sluice/internal/configured"
	"sluice/internal/credentials"
	"sluice/internal/gateway"
	"sluice/internal/protocol"
	"sluice/internal/routepolicy"
	"sluice/internal/store"
	"sluice/internal/upstream"
)

// legacyFreezeInstanceAttempts is a frozen reference copy of
// freezeInstanceAttempts from before request-scoped candidate reuse. It calls
// the uncached gateway preflights so a test can compare the exact frozen
// candidates, skip reasons, selected bytes and errors. Do not change it.
func legacyFreezeInstanceAttempts(request gateway.ValidatedRequest, id string, plan routepolicy.Plan, graph *configured.Graph, budget gateway.RequestBudget, attempts int, r *Router) (*failoverRequest, configured.Route, error) {
	var eligibility *EligibilityFence
	if r != nil {
		eligibility = r.NewEligibilityFence(request.Protocol)
	}
	request.Body = append(json.RawMessage(nil), request.Body...)
	order, err := graph.ResolveInstanceOrder(id, plan.Items)
	if err != nil {
		return nil, configured.Route{}, err
	}
	hasImages, err := gateway.RequestHasImages(request)
	if err != nil {
		return nil, configured.Route{}, err
	}
	source := request.Protocol
	if source == "" {
		source = protocol.OpenAIChat
	}
	descriptor, ok := protocol.Lookup(source)
	if !ok {
		return nil, configured.Route{}, &gateway.Error{Code: gateway.CodeInvalidRequest, Detail: "the request protocol is not supported"}
	}
	for _, item := range order {
		target, ok := configured.ProtocolForAPI(item.Route.API)
		if !ok {
			return nil, configured.Route{}, sessionErr(CodeInternal, "the frozen target protocol is unavailable")
		}
		d, ok := protocol.Lookup(target)
		if !ok || d.Family != descriptor.Family {
			return nil, configured.Route{}, &gateway.Error{Code: gateway.CodeUnsupportedFeature, Detail: "the frozen plan mixes conversation and decision protocols"}
		}
	}
	var targets, estimatedSmall []configured.Upstream
	imageCapabilities := make(map[configured.Upstream]bool, len(order))
	var preSkips []ImagePreSkip
	var initial configured.Route
	var selected gateway.SelectedRequest
	var thinkingBlocked *upstream.ThinkingUnsupportedError
	outputBlocked, capabilityBlocked := false, false
	imageEligible := false
	for _, item := range order {
		if item.Route.Capabilities != nil {
			imageCapabilities[item.Upstream] = item.Route.Capabilities.Images
		}
		if hasImages {
			if item.Route.Capabilities == nil || !item.Route.Capabilities.Images {
				preSkips = append(preSkips, ImagePreSkip{Provider: item.Upstream.Provider, Model: item.Upstream.Model, Reason: store.SkipReasonImageUnsupported})
				continue
			}
			if r != nil && r.ImageRefused(item.Route, eligibility) {
				preSkips = append(preSkips, ImagePreSkip{Provider: item.Upstream.Provider, Model: item.Upstream.Model, Reason: store.SkipReasonImageRefused})
				continue
			}
			imageEligible = true
		}
		needsTools, err := gateway.CandidateSourceNeedsTools(request, item.Route)
		if err != nil {
			return nil, configured.Route{}, err
		}
		if needsTools && !item.Spec.Tools {
			capabilityBlocked = true
			continue
		}
		e, err := gateway.EvaluateCandidate(request, item.Route, budget)
		if err == nil {
			if _, refusal := r.SelectEligibleSend(item.Route, gateway.SelectedRequest{Body: e.Body, Thinking: e.Thinking}, eligibility); refusal != nil {
				err = refusal
			}
		}
		if err != nil {
			if refusal := thinkingRefusal(err); refusal != nil {
				if thinkingBlocked == nil {
					thinkingBlocked = refusal
				}
				continue
			}
			if errors.Is(err, gateway.ErrCandidateImages) {
				preSkips = append(preSkips, ImagePreSkip{Provider: item.Upstream.Provider, Model: item.Upstream.Model, Reason: store.SkipReasonImageUnsupported})
				continue
			}
			return nil, configured.Route{}, err
		}
		if e.NeedsTools && !item.Spec.Tools {
			capabilityBlocked = true
			continue
		}
		switch e.Fit.Mismatch {
		case gateway.MismatchOutputBudget:
			outputBlocked = true
		case gateway.MismatchContextEstimate:
			if len(targets) == 0 {
				if len(estimatedSmall) == 0 {
					initial, selected = item.Route, gateway.SelectedRequest{Body: e.Body, Thinking: e.Thinking}
				}
				estimatedSmall = append(estimatedSmall, item.Upstream)
			}
		default:
			if len(targets) == 0 {
				initial, selected = item.Route, gateway.SelectedRequest{Body: e.Body, Thinking: e.Thinking}
			}
			targets = append(targets, item.Upstream)
		}
	}
	if len(targets) == 0 {
		targets = estimatedSmall
	}
	if len(targets) == 0 {
		if hasImages && !imageEligible {
			refusal := gateway.NoImageCandidateError()
			if len(preSkips) != 0 {
				return nil, order[0].Route, &ImageAdmissionRefusal{skips: preSkips[:min(len(preSkips), store.MaxFailoverSkips)], cause: refusal}
			}
			return nil, configured.Route{}, refusal
		}
		if thinkingBlocked != nil && !outputBlocked && !capabilityBlocked {
			return nil, configured.Route{}, thinkingBlocked
		}
		if capabilityBlocked && !outputBlocked {
			return nil, configured.Route{}, &gateway.Error{Code: gateway.CodeUnsupportedFeature, Detail: "no declared instance supports the complete request"}
		}
		return nil, configured.Route{}, gateway.OutputBudgetExceeded()
	}
	p := &failoverRequest{original: request, instance: true, targets: targets, budget: budget, initialSelected: selected, limit: attemptBudget(attempts), unlimited: attempts == routepolicy.UnlimitedAttempts, initialProvider: initial.ProviderID, started: map[string]bool{}, startedTargets: map[configured.Upstream]bool{}, outcome: new(atomic.Pointer[effectiveOutcome]), eligibility: eligibility, imagePreSkips: preSkips, imageCapabilities: imageCapabilities}
	return p, initial, nil
}

// reuseSessionModel declares one instance model. A positive output is the
// declared output limit; image capability needs an explicit user setting so
// the compiled effective spec does not overwrite it with the following default.
func reuseSessionModel(wire string, output int64, tools, images bool) configured.ModelSpec {
	limit := configured.Limit{Context: 1 << 20, Output: output}
	spec := &configured.InstanceSpec{Limit: limit, Tools: tools, Images: images}
	model := configured.ModelSpec{WireModel: wire, Limit: limit, Spec: spec}
	if images {
		model.ImageSetting = explicitImageSetting(true)
	}
	return model
}

func reuseSessionProvider(id, api, base, key string, models map[string]configured.ModelSpec) configured.ProviderSpec {
	return configured.ProviderSpec{
		ID: id, Name: id, API: api, BaseURL: base,
		Credential: credentials.Ref{Kind: credentials.KindEnv, Env: key},
		Models:     models,
	}
}

// reuseSessionGraph compiles one instance endpoint in card order. Every case
// uses a real graph and plan, so route resolution and candidate filtering are
// the production ones.
func reuseSessionGraph(t *testing.T, cards []routepolicy.Card, providers ...configured.ProviderSpec) *configured.Graph {
	t.Helper()
	in := configured.GraphInput{
		DataAddr: "127.0.0.1:8787", ControlAddr: "127.0.0.1:8788",
		Providers: providers,
		Endpoints: []configured.EndpointSpec{{ID: "route", SpecMode: routepolicy.SpecModeMin, Route: cards, Attempts: 4}},
	}
	graph, err := configured.CompileGraph(in)
	if err != nil {
		t.Fatalf("CompileGraph: %v", err)
	}
	return graph
}

func reuseSessionPlan(t testing.TB, graph *configured.Graph) routepolicy.Plan {
	t.Helper()
	plan, err := graph.Plan("route", hotTime)
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	return plan
}

func reuseSessionRequest(t *testing.T, raw string) gateway.ValidatedRequest {
	t.Helper()
	return hotRaw(t, raw)
}

func assertSameFrozenAttempts(t *testing.T, name string, legacy *failoverRequest, legacyRoute configured.Route, legacyErr error, cached *failoverRequest, cachedRoute configured.Route, cachedErr error) {
	t.Helper()
	assertSameFrozenError(t, name, legacyErr, cachedErr)
	if legacyErr != nil {
		return
	}
	if !reflect.DeepEqual(legacy.targets, cached.targets) {
		t.Fatalf("%s targets differ: legacy=%v cached=%v", name, legacy.targets, cached.targets)
	}
	if legacyRoute.ProviderID != cachedRoute.ProviderID || legacyRoute.ModelID != cachedRoute.ModelID || legacyRoute.UpstreamModel != cachedRoute.UpstreamModel {
		t.Fatalf("%s initial route differs: legacy=%+v cached=%+v", name, legacyRoute, cachedRoute)
	}
	if legacy.initialProvider != cached.initialProvider {
		t.Fatalf("%s initial provider differs: legacy=%q cached=%q", name, legacy.initialProvider, cached.initialProvider)
	}
	if string(legacy.initialSelected.Body) != string(cached.initialSelected.Body) {
		t.Fatalf("%s selected body differs:\n legacy=%s\n cached=%s", name, legacy.initialSelected.Body, cached.initialSelected.Body)
	}
	if legacy.initialSelected.Thinking != cached.initialSelected.Thinking {
		t.Fatalf("%s thinking requirement differs: legacy=%v cached=%v", name, legacy.initialSelected.Thinking, cached.initialSelected.Thinking)
	}
	if !reflect.DeepEqual(legacy.imagePreSkips, cached.imagePreSkips) {
		t.Fatalf("%s image pre-skips differ: legacy=%+v cached=%+v", name, legacy.imagePreSkips, cached.imagePreSkips)
	}
	if !reflect.DeepEqual(legacy.imageCapabilities, cached.imageCapabilities) {
		t.Fatalf("%s image capabilities differ: legacy=%+v cached=%+v", name, legacy.imageCapabilities, cached.imageCapabilities)
	}
	if legacy.budget != cached.budget || legacy.limit != cached.limit || legacy.unlimited != cached.unlimited {
		t.Fatalf("%s attempt budget differs: legacy=%+v cached=%+v", name, legacy, cached)
	}
}

func assertSameFrozenError(t *testing.T, name string, legacy, cached error) {
	t.Helper()
	if (legacy == nil) != (cached == nil) {
		t.Fatalf("%s error presence differs: legacy=%v cached=%v", name, legacy, cached)
	}
	if legacy == nil {
		return
	}
	var legacyRefusal, cachedRefusal *ImageAdmissionRefusal
	if errors.As(legacy, &legacyRefusal) && errors.As(cached, &cachedRefusal) {
		if !reflect.DeepEqual(legacyRefusal.skips, cachedRefusal.skips) || legacyRefusal.Error() != cachedRefusal.Error() {
			t.Fatalf("%s image refusal differs: legacy=%+v cached=%+v", name, legacyRefusal, cachedRefusal)
		}
		return
	}
	var legacyGateway, cachedGateway *gateway.Error
	if errors.As(legacy, &legacyGateway) && errors.As(cached, &cachedGateway) {
		if legacyGateway.Code != cachedGateway.Code || legacyGateway.Detail != cachedGateway.Detail {
			t.Fatalf("%s gateway error differs: legacy=%+v cached=%+v", name, legacyGateway, cachedGateway)
		}
		return
	}
	var legacyThinking, cachedThinking *upstream.ThinkingUnsupportedError
	if errors.As(legacy, &legacyThinking) && errors.As(cached, &cachedThinking) {
		if !reflect.DeepEqual(legacyThinking, cachedThinking) {
			t.Fatalf("%s thinking refusal differs: legacy=%+v cached=%+v", name, legacyThinking, cachedThinking)
		}
		return
	}
	if reflect.TypeOf(legacy) != reflect.TypeOf(cached) || legacy.Error() != cached.Error() {
		t.Fatalf("%s error differs: legacy=%T %v cached=%T %v", name, legacy, legacy, cached, cached)
	}
}

// TestFreezeInstanceAttemptsReuseKeepsRuntimeImageRefusalPerTarget proves the
// per-target image refusal stays outside the shared evaluation cache.
func TestFreezeInstanceAttemptsReuseKeepsRuntimeImageRefusalPerTarget(t *testing.T) {
	in := imageCapabilityInput([]routepolicy.Card{{Provider: "a", Model: "m1"}, {Provider: "b", Model: "m1"}}, map[configured.Upstream]bool{
		instanceTarget("a", "m1"): true,
		instanceTarget("b", "m1"): true,
	})
	r := imageRouterFor(t, in)
	graph := r.runtime.Load().Graph()
	plan := reuseSessionPlan(t, graph)
	routeA := imageInstanceRoute(t, in, "a", "m1")
	if !r.RecordImageRefusal(instanceTarget("a", "m1"), routeA, "a-one", r.NewEligibilityFence("").For(routeA)) {
		t.Fatal("image refusal was not recorded")
	}
	request := imageRequest(t)
	budget := gateway.RequestBudget{Output: 1024}
	legacy, legacyRoute, legacyErr := legacyFreezeInstanceAttempts(request, "route", plan, graph, budget, 4, r)
	cached, cachedRoute, cachedErr := freezeInstanceAttempts(request, "route", plan, graph, budget, 4, r)
	assertSameFrozenAttempts(t, "runtime-image-refusal", legacy, legacyRoute, legacyErr, cached, cachedRoute, cachedErr)
	if cachedErr != nil {
		t.Fatal(cachedErr)
	}
	if len(cached.targets) != 1 || cached.targets[0] != instanceTarget("b", "m1") {
		t.Fatalf("runtime-refused target stayed frozen: %v", cached.targets)
	}
	if len(cached.imagePreSkips) != 1 || cached.imagePreSkips[0].Provider != "a" || cached.imagePreSkips[0].Reason != store.SkipReasonImageRefused {
		t.Fatalf("runtime image skip differs: %+v", cached.imagePreSkips)
	}
}

// TestFreezeInstanceAttemptsReuseAllRejectedPrecedence pins the established
// terminal precedence when every candidate is rejected: an output-budget block
// outranks a thinking refusal, a capability block outranks a thinking refusal,
// and an image-only request keeps the no-image terminal.
func TestFreezeInstanceAttemptsReuseAllRejectedPrecedence(t *testing.T) {
	mistralA := reuseSessionProvider("mistral-a", "openai-compatible", "https://api.mistral.ai/v1", "REUSE_MISTRAL_A", map[string]configured.ModelSpec{
		"m1": func() configured.ModelSpec {
			model := reuseSessionModel("deepseek-v4-1-flash-1017", 8192, true, true)
			model.Thinking = "low"
			return model
		}(),
	})
	mistralB := reuseSessionProvider("mistral-b", "openai-compatible", "https://api.mistral.ai/v1", "REUSE_MISTRAL_B", map[string]configured.ModelSpec{
		"m1": func() configured.ModelSpec {
			model := reuseSessionModel("deepseek-v4-1-flash-1017", 8192, true, true)
			model.Thinking = "low"
			return model
		}(),
	})
	small := reuseSessionProvider("small", "openai-compatible", "https://small.example.invalid/v1", "REUSE_SMALL", map[string]configured.ModelSpec{
		"m1": reuseSessionModel("small-wire", 100, true, true),
	})
	noTools := reuseSessionProvider("no-tools", "openai-compatible", "https://shared.example.invalid/v1", "REUSE_NO_TOOLS", map[string]configured.ModelSpec{
		"m1": reuseSessionModel("shared-wire", 8192, false, true),
	})
	noImages := reuseSessionProvider("no-images", "openai-compatible", "https://shared.example.invalid/v1", "REUSE_NO_IMAGES", map[string]configured.ModelSpec{
		"m1": reuseSessionModel("shared-wire", 8192, true, false),
	})
	noImagesB := noImages
	noImagesB.ID, noImagesB.Name, noImagesB.Credential.Env = "no-images-b", "no-images-b", "REUSE_NO_IMAGES_B"
	thinkingRequest := `{"model":"router","messages":[{"role":"user","content":"x"}],"reasoning_effort":"high","max_tokens":1024}`
	toolsRequest := `{"model":"router","messages":[{"role":"user","content":"x"}],"tools":[{"type":"function","function":{"name":"x","parameters":{"type":"object"}}}],"reasoning_effort":"high","max_tokens":1024}`
	imageRequestRaw := `{"model":"router","messages":[{"role":"user","content":[{"type":"text","text":"look"},{"type":"image_url","image_url":{"url":"https://media.example.test/a.png"}}]}],"max_tokens":1024}`
	for _, tc := range []struct {
		name  string
		cards []routepolicy.Card
		raw   string
	}{
		{"output outranks thinking", []routepolicy.Card{{Provider: "mistral-a", Model: "m1"}, {Provider: "small", Model: "m1"}}, thinkingRequest},
		{"capability outranks thinking", []routepolicy.Card{{Provider: "mistral-a", Model: "m1"}, {Provider: "no-tools", Model: "m1"}}, toolsRequest},
		{"all thinking refused", []routepolicy.Card{{Provider: "mistral-a", Model: "m1"}, {Provider: "mistral-b", Model: "m1"}}, thinkingRequest},
		{"all tools incapable", []routepolicy.Card{{Provider: "no-tools", Model: "m1"}, {Provider: "small", Model: "m1"}}, `{"model":"router","messages":[{"role":"user","content":"x"}],"tools":[{"type":"function","function":{"name":"x","parameters":{"type":"object"}}}],"max_tokens":1024}`},
		{"all images incapable", []routepolicy.Card{{Provider: "no-images", Model: "m1"}, {Provider: "no-images-b", Model: "m1"}}, imageRequestRaw},
	} {
		t.Run(tc.name, func(t *testing.T) {
			graph := reuseSessionGraph(t, tc.cards, mistralA, mistralB, small, noTools, noImages, noImagesB)
			plan := reuseSessionPlan(t, graph)
			request := reuseSessionRequest(t, tc.raw)
			legacy, legacyRoute, legacyErr := legacyFreezeInstanceAttempts(request, "route", plan, graph, gateway.RequestBudget{Output: 1024}, 4, nil)
			cached, cachedRoute, cachedErr := freezeInstanceAttempts(request, "route", plan, graph, gateway.RequestBudget{Output: 1024}, 4, nil)
			assertSameFrozenAttempts(t, tc.name, legacy, legacyRoute, legacyErr, cached, cachedRoute, cachedErr)
			if legacyErr == nil {
				t.Fatal("expected every-candidate rejection terminal")
			}
		})
	}
}

// TestFreezeInstanceAttemptsReuseMatchesLegacy is the required frozen-plan
// equivalence matrix: several candidates, same and distinct upstream models,
// mixed protocols, images, tools, over-budget targets and thinking controls.
func TestFreezeInstanceAttemptsReuseMatchesLegacy(t *testing.T) {
	sharedA := reuseSessionProvider("account-a", "openai-compatible", "https://shared.example.invalid/v1", "REUSE_A", map[string]configured.ModelSpec{
		"m1": reuseSessionModel("shared-wire", 8192, true, true),
	})
	sharedB := reuseSessionProvider("account-b", "openai-compatible", "https://shared.example.invalid/v1", "REUSE_B", map[string]configured.ModelSpec{
		"m1": reuseSessionModel("shared-wire", 8192, true, true),
	})
	distinct := reuseSessionProvider("distinct", "openai-compatible", "https://distinct.example.invalid/v1", "REUSE_D", map[string]configured.ModelSpec{
		"m1": reuseSessionModel("distinct-wire", 8192, true, true),
	})
	anthropic := reuseSessionProvider("anthropic", "anthropic-messages", "https://anthropic.example.invalid/v1", "REUSE_ANTHROPIC", map[string]configured.ModelSpec{
		"m1": reuseSessionModel("anthropic-wire", 8192, true, true),
	})
	noImages := reuseSessionProvider("no-images", "openai-compatible", "https://shared.example.invalid/v1", "REUSE_NO_IMAGES", map[string]configured.ModelSpec{
		"m1": reuseSessionModel("shared-wire", 8192, true, false),
	})
	noTools := reuseSessionProvider("no-tools", "openai-compatible", "https://shared.example.invalid/v1", "REUSE_NO_TOOLS", map[string]configured.ModelSpec{
		"m1": reuseSessionModel("shared-wire", 8192, false, true),
	})
	smallOutput := reuseSessionProvider("small-output", "openai-compatible", "https://small.example.invalid/v1", "REUSE_SMALL", map[string]configured.ModelSpec{
		"m1": reuseSessionModel("small-wire", 100, true, true),
	})
	mistral := reuseSessionProvider("mistral", "openai-compatible", "https://api.mistral.ai/v1", "REUSE_MISTRAL", map[string]configured.ModelSpec{
		"m1": func() configured.ModelSpec {
			model := reuseSessionModel("deepseek-v4-1-flash-1017", 8192, true, true)
			model.Thinking = "low"
			return model
		}(),
	})
	alias := reuseSessionProvider("alias", "openai-compatible", "https://shared.example.invalid/v1", "REUSE_ALIAS", map[string]configured.ModelSpec{
		"m1": reuseSessionModel("shared-wire", 8192, true, true),
	})

	plain := `{"model":"router","messages":[{"role":"user","content":"hello"}],"max_tokens":1024}`
	image := `{"model":"router","messages":[{"role":"user","content":[{"type":"text","text":"look"},{"type":"image_url","image_url":{"url":"https://media.example.test/a.png"}}]}],"max_tokens":1024}`
	tools := `{"model":"router","messages":[{"role":"user","content":"x"}],"tools":[{"type":"function","function":{"name":"x","parameters":{"type":"object"}}}],"max_tokens":1024}`
	thinking := `{"model":"router","messages":[{"role":"user","content":"x"}],"reasoning_effort":"high","max_tokens":1024}`

	for _, tc := range []struct {
		name     string
		cards    func() []routepolicy.Card
		raw      string
		budget   gateway.RequestBudget
		attempts int
	}{
		{
			name: "same-model-multiple-accounts",
			cards: func() []routepolicy.Card {
				return []routepolicy.Card{{Provider: "account-a", Model: "m1"}, {Provider: "account-b", Model: "m1"}, {Provider: "alias", Model: "m1"}}
			},
			raw: plain, budget: gateway.RequestBudget{Output: 1024}, attempts: 4,
		},
		{
			name: "distinct-models-and-protocols",
			cards: func() []routepolicy.Card {
				return []routepolicy.Card{{Provider: "account-a", Model: "m1"}, {Provider: "distinct", Model: "m1"}, {Provider: "anthropic", Model: "m1"}}
			},
			raw: plain, budget: gateway.RequestBudget{Output: 1024}, attempts: 4,
		},
		{
			name: "images-filtered",
			cards: func() []routepolicy.Card {
				return []routepolicy.Card{{Provider: "no-images", Model: "m1"}, {Provider: "account-a", Model: "m1"}, {Provider: "account-b", Model: "m1"}}
			},
			raw: image, budget: gateway.RequestBudget{Output: 1024}, attempts: 4,
		},
		{
			name: "tools-filtered",
			cards: func() []routepolicy.Card {
				return []routepolicy.Card{{Provider: "no-tools", Model: "m1"}, {Provider: "account-a", Model: "m1"}, {Provider: "account-b", Model: "m1"}}
			},
			raw: tools, budget: gateway.RequestBudget{Output: 1024}, attempts: 4,
		},
		{
			name: "thinking-filtered",
			cards: func() []routepolicy.Card {
				return []routepolicy.Card{{Provider: "mistral", Model: "m1"}, {Provider: "account-a", Model: "m1"}}
			},
			raw: thinking, budget: gateway.RequestBudget{Output: 1024}, attempts: 4,
		},
		{
			name: "over-budget-target",
			cards: func() []routepolicy.Card {
				return []routepolicy.Card{{Provider: "small-output", Model: "m1"}, {Provider: "account-a", Model: "m1"}}
			},
			raw: plain, budget: gateway.RequestBudget{Output: 1024}, attempts: 4,
		},
		{
			name: "one-attempt-limits-sends-not-candidates",
			cards: func() []routepolicy.Card {
				return []routepolicy.Card{{Provider: "account-a", Model: "m1"}, {Provider: "distinct", Model: "m1"}}
			},
			raw: plain, budget: gateway.RequestBudget{Output: 1024}, attempts: 1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cards := tc.cards()
			graph := reuseSessionGraph(t, cards, sharedA, sharedB, distinct, anthropic, noImages, noTools, smallOutput, mistral, alias)
			plan := reuseSessionPlan(t, graph)
			request := reuseSessionRequest(t, tc.raw)
			legacy, legacyRoute, legacyErr := legacyFreezeInstanceAttempts(request, "route", plan, graph, tc.budget, tc.attempts, nil)
			cached, cachedRoute, cachedErr := freezeInstanceAttempts(request, "route", plan, graph, tc.budget, tc.attempts, nil)
			assertSameFrozenAttempts(t, tc.name, legacy, legacyRoute, legacyErr, cached, cachedRoute, cachedErr)
			if legacyErr == nil {
				// A second identical freeze must not change the cached result.
				again, againRoute, againErr := freezeInstanceAttempts(request, "route", plan, graph, tc.budget, tc.attempts, nil)
				assertSameFrozenAttempts(t, tc.name+" repeated", legacy, legacyRoute, legacyErr, again, againRoute, againErr)
			}
		})
	}
}
