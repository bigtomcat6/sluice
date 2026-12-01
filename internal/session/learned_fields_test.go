package session

import (
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"

	"sluice/internal/configured"
	"sluice/internal/gateway"

	"sluice/internal/upstream"
)

// learnedTarget is one exact target identity in these tests: provider, address,
// wire model, protocol spelling and writing form.
type learnedTarget struct {
	provider, base, wire, api, style string
}

func (t learnedTarget) route() configured.Route {
	return configured.Route{ProviderID: t.provider, BaseURL: t.base, UpstreamModel: t.wire, API: t.api, ThinkingStyle: t.style}
}

func learnedTestRouter(t *testing.T) *Router {
	t.Helper()
	return hotNew(t, NewRuntime(capacityView(t, thinkingRouteInput(1), strings.Repeat("f", 64))), hotStoreReturn(t))
}

func learningRoute() configured.Route {
	return learnedTarget{"bad", "https://api.mistral.ai/v1", "deepseek-v4-1-flash-1017", "openai-compatible", ""}.route()
}

// learnedBody builds one effective Chat body carrying each requested allowlisted
// field at its real wire location.
func learnedBody(t *testing.T, fields ...upstream.UnknownField) gateway.SelectedRequest {
	t.Helper()
	var extras strings.Builder
	messages := `{"role":"user","content":"x"}`
	for _, field := range fields {
		switch field {
		case upstream.UnknownFieldStore:
			extras.WriteString(`,"store":false`)
		case upstream.UnknownFieldPromptCacheKey:
			extras.WriteString(`,"prompt_cache_key":"synthetic-cache"`)
		case upstream.UnknownFieldPromptCacheRetention:
			extras.WriteString(`,"prompt_cache_retention":"24h"`)
		case upstream.UnknownFieldStreamOptions:
			extras.WriteString(`,"stream_options":{"include_usage":true}`)
		case upstream.UnknownFieldThinking:
			extras.WriteString(`,"thinking":{"type":"enabled"}`)
		case upstream.UnknownFieldReasoningEffort:
			extras.WriteString(`,"reasoning_effort":"high"`)
		case upstream.UnknownFieldChatTemplateKwargs:
			extras.WriteString(`,"chat_template_kwargs":{"thinking":true}`)
		case upstream.UnknownFieldEnableThinking:
			extras.WriteString(`,"enable_thinking":true`)
		case upstream.UnknownFieldReasoning:
			messages += `,{"role":"assistant","content":"a","reasoning":"r"}`
		case upstream.UnknownFieldReasoningContent:
			messages += `,{"role":"assistant","content":"a","reasoning_content":"r"}`
		case upstream.UnknownFieldReasoningDetails:
			messages += `,{"role":"assistant","content":"a","reasoning_details":[{"text":"r"}]}`
		default:
			t.Fatalf("unexpected field %v", field)
		}
	}
	body := []byte(`{"model":"m"` + extras.String() + `,"messages":[` + messages + `]}`)
	return gateway.SelectedRequest{Body: body, Thinking: upstream.ThinkingSendNotRequired}
}

// learnedSignal resolves the location this test body actually carries the field
// at, so every test proves the real wire location rather than assuming it.
func learnedSignal(t *testing.T, selected gateway.SelectedRequest, field upstream.UnknownField) upstream.UnknownFieldSignal {
	t.Helper()
	top, assistant := upstream.SentFieldLocations(selected.Body)
	if top.Has(field) {
		return upstream.UnknownFieldSignal{Field: field, Location: upstream.UnknownFieldLocationTopLevel, MessageIndex: -1}
	}
	if assistant.Has(field) {
		for index := range assistantMessageCount(t, selected.Body) {
			if upstream.AssistantMessageCarriesField(selected.Body, index, field) {
				return upstream.UnknownFieldSignal{Field: field, Location: upstream.UnknownFieldLocationAssistantMessage, MessageIndex: index}
			}
		}
	}
	t.Fatalf("body does not carry %v", field)
	return upstream.UnknownFieldSignal{}
}

func assistantMessageCount(t *testing.T, body []byte) []struct{} {
	t.Helper()
	var top struct {
		Messages []struct {
			Role string `json:"role"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(body, &top); err != nil {
		t.Fatalf("messages: %v", err)
	}
	return make([]struct{}, len(top.Messages))
}

func learnFrom(t *testing.T, r *Router, route configured.Route, selected gateway.SelectedRequest, field upstream.UnknownField) {
	t.Helper()
	signal := learnedSignal(t, selected, field)
	if !r.LearnUnknownField(route, signal, selected.Body, r.NewEligibilityFence("").For(route)) {
		t.Fatalf("learn %+v for %+v was not accepted", signal, route)
	}
}

func TestLearnedFieldsAreScopedToExactTarget(t *testing.T) {
	r := learnedTestRouter(t)
	route := learningRoute()
	learnFrom(t, r, route, learnedBody(t, upstream.UnknownFieldStore), upstream.UnknownFieldStore)
	if _, refusal := r.PrepareSelectedSend(route, learnedBody(t, upstream.UnknownFieldStore)); refusal == nil || refusal.Field != "store" {
		t.Fatalf("exact target refusal = %v", refusal)
	}
	for _, other := range []configured.Route{
		learnedTarget{"peer", "https://api.mistral.ai/v1", "deepseek-v4-1-flash-1017", "openai-compatible", ""}.route(),
		learnedTarget{"bad", "https://api.mistral.ai/v2", "deepseek-v4-1-flash-1017", "openai-compatible", ""}.route(),
		learnedTarget{"bad", "https://api.mistral.ai/v1", "other-wire", "openai-compatible", ""}.route(),
		learnedTarget{"bad", "https://api.mistral.ai/v1", "deepseek-v4-1-flash-1017", "openai-compatible", "deepseek"}.route(),
		learnedTarget{"bad", "https://api.mistral.ai/v1", "deepseek-v4-1-flash-1017", "openai-responses", ""}.route(),
	} {
		if _, refusal := r.PrepareSelectedSend(other, learnedBody(t, upstream.UnknownFieldStore)); refusal != nil {
			t.Fatalf("learned evidence leaked to %+v: %v", other, refusal)
		}
	}
}

// The canonical full address is the key: a differently-spelled but equivalent
// base URL shares the same evidence.
func TestLearnedFieldsShareCanonicalAddress(t *testing.T) {
	r := learnedTestRouter(t)
	learnFrom(t, r, learningRoute(), learnedBody(t, upstream.UnknownFieldStore), upstream.UnknownFieldStore)
	equivalent := learnedTarget{"bad", "https://API.Mistral.AI:443/v1", "deepseek-v4-1-flash-1017", "openai-compatible", ""}.route()
	if _, refusal := r.PrepareSelectedSend(equivalent, learnedBody(t, upstream.UnknownFieldStore)); refusal == nil {
		t.Fatal("canonical address did not share learned evidence")
	}
}

func TestLearnedPromptCacheKeyIsRemovedForFutureRequests(t *testing.T) {
	r := learnedTestRouter(t)
	route := learningRoute()
	source := learnedBody(t, upstream.UnknownFieldStore, upstream.UnknownFieldPromptCacheKey)
	learnFrom(t, r, route, source, upstream.UnknownFieldPromptCacheKey)
	selected, refusal := r.PrepareSelectedSend(route, source)
	if refusal != nil {
		t.Fatalf("prompt_cache_key refusal = %v", refusal)
	}
	if upstream.BodyCarriesField(selected.Body, upstream.UnknownFieldPromptCacheKey) {
		t.Fatalf("prompt_cache_key survived: %s", selected.Body)
	}
	if !upstream.BodyCarriesField(selected.Body, upstream.UnknownFieldStore) {
		t.Fatalf("unrelated field removed: %s", selected.Body)
	}
	if !upstream.BodyCarriesField(source.Body, upstream.UnknownFieldPromptCacheKey) {
		t.Fatal("source body was mutated")
	}
}

// Only prompt_cache_key may be omitted. Every other learnable field is a future
// pre-send skip and the body is returned byte-for-byte.
func TestLearnedNonRemovableFieldsRefuseWithoutRewriting(t *testing.T) {
	for _, field := range []upstream.UnknownField{
		upstream.UnknownFieldStore, upstream.UnknownFieldPromptCacheRetention,
		upstream.UnknownFieldStreamOptions, upstream.UnknownFieldThinking,
		upstream.UnknownFieldReasoning, upstream.UnknownFieldReasoningEffort,
		upstream.UnknownFieldChatTemplateKwargs, upstream.UnknownFieldEnableThinking,
		upstream.UnknownFieldReasoningContent, upstream.UnknownFieldReasoningDetails,
	} {
		t.Run(field.String(), func(t *testing.T) {
			r := learnedTestRouter(t)
			route := learningRoute()
			source := learnedBody(t, field)
			learnFrom(t, r, route, source, field)
			selected, refusal := r.PrepareSelectedSend(route, source)
			if refusal == nil || refusal.Field != field.String() || refusal.Kind != upstream.RefusalTargetField {
				t.Fatalf("refusal = %v, want the %s target-field refusal", refusal, field)
			}
			if string(selected.Body) != string(source.Body) {
				t.Fatalf("refused body was rewritten: %s", selected.Body)
			}
		})
	}
}

func TestLearnedSafetyIdentifierIsNeverLearnedOrChanged(t *testing.T) {
	r := learnedTestRouter(t)
	route := learningRoute()
	body := []byte(`{"model":"m","safety_identifier":"synthetic-id","messages":[{"role":"user","content":"x"}]}`)
	signal := upstream.UnknownFieldSignal{Field: upstream.UnknownFieldSafetyIdentifier, Location: upstream.UnknownFieldLocationTopLevel, MessageIndex: -1}
	if r.LearnUnknownField(route, signal, body, r.NewEligibilityFence("").For(route)) {
		t.Fatal("safety_identifier was learned")
	}
	selected, refusal := r.PrepareSelectedSend(route, gateway.SelectedRequest{Body: body})
	if refusal != nil || string(selected.Body) != string(body) {
		t.Fatalf("safety_identifier changed: refusal=%v body=%s", refusal, selected.Body)
	}
}

// A configured overlay re-adds its own value after any learned removal, so the
// overlay owner blocks learning entirely instead of silently rewriting it.
func TestLearnedFieldsSkipOverlayOwnedValues(t *testing.T) {
	r := learnedTestRouter(t)
	route := learningRoute()
	route.ProviderBody = map[string]json.RawMessage{
		"prompt_cache_key": json.RawMessage(`"configured"`),
		"store":            json.RawMessage(`false`),
	}
	body := learnedBody(t, upstream.UnknownFieldPromptCacheKey, upstream.UnknownFieldStore)
	for _, field := range []upstream.UnknownField{upstream.UnknownFieldPromptCacheKey, upstream.UnknownFieldStore} {
		if r.LearnUnknownField(route, learnedSignal(t, body, field), body.Body, r.NewEligibilityFence("").For(route)) {
			t.Fatalf("overlay-owned %v was learned", field)
		}
	}
	selected, refusal := r.PrepareSelectedSend(route, body)
	if refusal != nil || string(selected.Body) != string(body.Body) {
		t.Fatalf("overlay body changed: refusal=%v body=%s", refusal, selected.Body)
	}
}

// Finding 3: evidence learned from a shared exact target on one link must never
// remove or skip a value that another link's own overlay configures. The apply
// path rechecks overlay provenance, not only the learn path.
func TestLearnedEvidenceDoesNotOverrideAnotherLinkOverlay(t *testing.T) {
	r := learnedTestRouter(t)
	learned := learningRoute()
	learnFrom(t, r, learned, learnedBody(t, upstream.UnknownFieldStore, upstream.UnknownFieldPromptCacheKey), upstream.UnknownFieldStore)
	// Same exact target identity, but this link's endpoint overlay owns store.
	overlaid := learned
	overlaid.EndpointBody = map[string]json.RawMessage{"store": json.RawMessage(`false`)}
	body := learnedBody(t, upstream.UnknownFieldStore)
	if _, refusal := r.PrepareSelectedSend(overlaid, body); refusal != nil {
		t.Fatalf("shared evidence skipped an overlay-owned store on another link: %v", refusal)
	}
	// Removing a configured prompt_cache_key would be wrong for the same reason.
	learnFrom(t, r, learned, learnedBody(t, upstream.UnknownFieldPromptCacheKey), upstream.UnknownFieldPromptCacheKey)
	overlaidCache := learned
	overlaidCache.EndpointBody = map[string]json.RawMessage{"prompt_cache_key": json.RawMessage(`"configured"`)}
	cacheBody := learnedBody(t, upstream.UnknownFieldPromptCacheKey)
	selected, refusal := r.PrepareSelectedSend(overlaidCache, cacheBody)
	if refusal != nil || string(selected.Body) != string(cacheBody.Body) {
		t.Fatalf("shared evidence rewrote another link's overlay value: refusal=%v body=%s", refusal, selected.Body)
	}
}

func TestLearnedFieldOnlyAppliesWhenTheBodyCarriesIt(t *testing.T) {
	r := learnedTestRouter(t)
	route := learningRoute()
	learnFrom(t, r, route, learnedBody(t, upstream.UnknownFieldStore), upstream.UnknownFieldStore)
	if _, refusal := r.PrepareSelectedSend(route, learnedBody(t)); refusal != nil {
		t.Fatalf("absent field refused: %v", refusal)
	}
	nested := gateway.SelectedRequest{Body: []byte(`{"model":"m","messages":[{"role":"user","content":"x"}],"metadata":{"store":false}}`)}
	if _, refusal := r.PrepareSelectedSend(route, nested); refusal != nil {
		t.Fatalf("nested lookalike refused: %v", refusal)
	}
}

// A history field is proven only at one exact assistant message. A top-level
// lookalike can never satisfy assistant history evidence and vice versa.
func TestLearnedFieldHistoryRequiresTheExactAssistantMember(t *testing.T) {
	r := learnedTestRouter(t)
	route := learningRoute()
	learnFrom(t, r, route, learnedBody(t, upstream.UnknownFieldReasoningContent), upstream.UnknownFieldReasoningContent)
	if _, refusal := r.PrepareSelectedSend(route, learnedBody(t, upstream.UnknownFieldReasoningContent)); refusal == nil {
		t.Fatal("assistant reasoning history was not refused")
	}
	user := gateway.SelectedRequest{Body: []byte(`{"model":"m","messages":[{"role":"user","content":"x","reasoning_content":"r"}]}`)}
	if _, refusal := r.PrepareSelectedSend(route, user); refusal != nil {
		t.Fatalf("non-assistant reasoning field refused: %v", refusal)
	}
	topLookalike := gateway.SelectedRequest{Body: []byte(`{"model":"m","reasoning_content":"r","messages":[{"role":"user","content":"x"}]}`)}
	if _, refusal := r.PrepareSelectedSend(route, topLookalike); refusal != nil {
		t.Fatalf("top-level lookalike satisfied assistant history: %v", refusal)
	}
	// Conversely, evidence learned at the top level for reasoning must not
	// match an assistant-history member only.
	r2 := learnedTestRouter(t)
	topReasoning := gateway.SelectedRequest{Body: []byte(`{"model":"m","reasoning":{"effort":"high"},"messages":[{"role":"user","content":"x"}]}`)}
	if !r2.LearnUnknownField(route, upstream.UnknownFieldSignal{Field: upstream.UnknownFieldReasoning, Location: upstream.UnknownFieldLocationTopLevel, MessageIndex: -1}, topReasoning.Body, r2.NewEligibilityFence("").For(route)) {
		t.Fatal("top-level reasoning control was not learned")
	}
	assistantOnly := gateway.SelectedRequest{Body: []byte(`{"model":"m","messages":[{"role":"assistant","content":"a","reasoning":"r"},{"role":"user","content":"x"}]}`)}
	if _, refusal := r2.PrepareSelectedSend(route, assistantOnly); refusal != nil {
		t.Fatalf("top-level evidence matched assistant history: %v", refusal)
	}
}

// Evidence for one assistant index never skips a body that carries the member at
// a different index, because the exact index is part of the proof.
func TestLearnedFieldHistoryIsNotIndexBound(t *testing.T) {
	r := learnedTestRouter(t)
	route := learningRoute()
	first := gateway.SelectedRequest{Body: []byte(`{"model":"m","messages":[{"role":"assistant","content":"a","reasoning_details":[]},{"role":"user","content":"x"}]}`)}
	if !r.LearnUnknownField(route, upstream.UnknownFieldSignal{Field: upstream.UnknownFieldReasoningDetails, Location: upstream.UnknownFieldLocationAssistantMessage, MessageIndex: 0}, first.Body, r.NewEligibilityFence("").For(route)) {
		t.Fatal("assistant reasoning_details was not learned")
	}
	second := gateway.SelectedRequest{Body: []byte(`{"model":"m","messages":[{"role":"user","content":"x"},{"role":"assistant","content":"b","reasoning_details":[]}]}`)}
	if _, refusal := r.PrepareSelectedSend(route, second); refusal == nil {
		t.Fatal("the same history class at another index was not refused")
	}
}

func TestLearnedFieldsAreBoundedAndThreadSafe(t *testing.T) {
	r := learnedTestRouter(t)
	var group sync.WaitGroup
	for i := 0; i < 4*maxLearnedTargets; i++ {
		group.Add(1)
		go func(i int) {
			defer group.Done()
			route := learnedTarget{fmt.Sprintf("p%d", i), fmt.Sprintf("https://h%d.invalid/v1", i), "wire", "openai-compatible", ""}.route()
			body := learnedBody(t, upstream.UnknownFieldStore)
			r.LearnUnknownField(route, learnedSignal(t, body, upstream.UnknownFieldStore), body.Body, r.NewEligibilityFence("").For(route))
			r.PrepareSelectedSend(route, body)
		}(i)
	}
	group.Wait()
	e := &r.runtime.learned
	e.mu.Lock()
	size := len(e.byKey)
	e.mu.Unlock()
	if size > maxLearnedTargets {
		t.Fatalf("learned set grew past its bound: %d", size)
	}
}

// A new Router over the same store starts with no learned state: the evidence
// is memory-only and a Core restart forgets it.
func TestLearnedFieldsNeverPersistAcrossRouterReplacement(t *testing.T) {
	st := hotStoreReturn(t)
	view := capacityView(t, thinkingRouteInput(1), strings.Repeat("f", 64))
	r := hotNew(t, NewRuntime(view), st)
	route := learningRoute()
	learnFrom(t, r, route, learnedBody(t, upstream.UnknownFieldStore), upstream.UnknownFieldStore)
	replacement := hotNew(t, NewRuntime(view), st)
	if _, refusal := replacement.PrepareSelectedSend(route, learnedBody(t, upstream.UnknownFieldStore)); refusal != nil {
		t.Fatalf("learned state survived a Router replacement: %v", refusal)
	}
}

// An unrelated publication keeps an unchanged target's incarnation, so a
// request admitted before it can still teach that target when it completes.
func TestLearnedFieldsSurviveUnrelatedPublication(t *testing.T) {
	in := thinkingRouteInput(1)
	r := hotNew(t, NewRuntime(capacityView(t, in, strings.Repeat("f", 64))), hotStoreReturn(t))
	route := learningRoute()
	body := learnedBody(t, upstream.UnknownFieldStore)
	snapshot := r.NewEligibilityFence("").For(route)
	next := thinkingRouteInput(1)
	next.Providers[1].BaseURL = "https://good.example.invalid/v2"
	r.runtime.publishCandidate(capacityView(t, next, strings.Repeat("e", 64)))
	if !r.LearnUnknownField(route, learnedSignal(t, body, upstream.UnknownFieldStore), body.Body, snapshot) {
		t.Fatal("unchanged target lost its incarnation across an unrelated publication")
	}
	if _, refusal := r.PrepareSelectedSend(route, body); refusal == nil {
		t.Fatal("learned evidence was not retained")
	}
}

// A changed target retires its evidence and never lets a late completion create
// or revive a generation.
func TestLearnedFieldsRetireOnPublication(t *testing.T) {
	in := thinkingRouteInput(1)
	r := hotNew(t, NewRuntime(capacityView(t, in, strings.Repeat("f", 64))), hotStoreReturn(t))
	route := learningRoute()
	body := learnedBody(t, upstream.UnknownFieldStore)
	snapshot := r.NewEligibilityFence("").For(route)
	learnFrom(t, r, route, body, upstream.UnknownFieldStore)
	next := thinkingRouteInput(1)
	next.Providers[0].BaseURL = "https://api.mistral.ai/v2"
	r.runtime.publishCandidate(capacityView(t, next, strings.Repeat("e", 64)))
	e := &r.runtime.learned
	e.mu.Lock()
	size := len(e.byKey)
	e.mu.Unlock()
	if size != 0 {
		t.Fatalf("changed target kept %d learned entries", size)
	}
	if _, refusal := r.PrepareSelectedSend(route, body); refusal != nil {
		t.Fatalf("retired evidence still refused: %v", refusal)
	}
	changed := learnedTarget{"bad", "https://api.mistral.ai/v2", "deepseek-v4-1-flash-1017", "openai-compatible", ""}.route()
	if _, refusal := r.PrepareSelectedSend(changed, body); refusal != nil {
		t.Fatalf("retired evidence applied to the new target: %v", refusal)
	}
	// A completion admitted on the old incarnation must not teach the new one.
	if r.LearnUnknownField(changed, learnedSignal(t, body, upstream.UnknownFieldStore), body.Body, snapshot) {
		t.Fatal("late completion created a generation for the changed target")
	}
	if _, refusal := r.PrepareSelectedSend(changed, body); refusal != nil {
		t.Fatalf("late completion taught the new target: %v", refusal)
	}
}

// A target removed by a publication keeps no generation, so a late completion
// can neither teach it nor resurrect it.
func TestLearnedFieldsRemovedTargetNeverLearnsLate(t *testing.T) {
	in := thinkingRouteInput(1)
	r := hotNew(t, NewRuntime(capacityView(t, in, strings.Repeat("f", 64))), hotStoreReturn(t))
	route := learningRoute()
	body := learnedBody(t, upstream.UnknownFieldStore)
	snapshot := r.NewEligibilityFence("").For(route)
	next := thinkingRouteInput(1)
	next.Providers = next.Providers[1:]
	next.Endpoints[0].Upstreams = []configured.Upstream{{Provider: "good", Model: "m1"}}
	next.Endpoints[0].Providers = []string{"good"}
	next.Endpoints[0].Default = "good"
	r.runtime.publishCandidate(capacityView(t, next, strings.Repeat("e", 64)))
	if r.LearnUnknownField(route, learnedSignal(t, body, upstream.UnknownFieldStore), body.Body, snapshot) {
		t.Fatal("a removed target was taught by a late completion")
	}
	if _, refusal := r.PrepareSelectedSend(route, body); refusal != nil {
		t.Fatalf("removed target still refuses from retired evidence: %v", refusal)
	}
}

// A→B→A: an old held response from incarnation A must not update the new A-like
// target after the identity was retired and re-created.
func TestLearnedFieldsHoldOldResponseAcrossABAChange(t *testing.T) {
	in := thinkingRouteInput(1)
	r := hotNew(t, NewRuntime(capacityView(t, in, strings.Repeat("f", 64))), hotStoreReturn(t))
	route := learningRoute()
	body := learnedBody(t, upstream.UnknownFieldStore)
	held := r.NewEligibilityFence("").For(route)
	// B: the exact target address changes, retiring A.
	b := thinkingRouteInput(1)
	b.Providers[0].BaseURL = "https://api.mistral.ai/v2"
	r.runtime.publishCandidate(capacityView(t, b, strings.Repeat("e", 64)))
	// A again: same address string returns as a new incarnation.
	r.runtime.publishCandidate(capacityView(t, in, strings.Repeat("d", 64)))
	if r.LearnUnknownField(route, learnedSignal(t, body, upstream.UnknownFieldStore), body.Body, held) {
		t.Fatal("held response from the previous incarnation taught the re-created target")
	}
	if _, refusal := r.PrepareSelectedSend(route, body); refusal != nil {
		t.Fatalf("held response applied to the re-created target: %v", refusal)
	}
	// A fresh request on the current incarnation learns normally.
	if r.LearnUnknownField(route, learnedSignal(t, body, upstream.UnknownFieldStore), body.Body, nil) {
		t.Fatal("response without an incarnation fence taught the recreated target")
	}
	if !r.LearnUnknownField(route, learnedSignal(t, body, upstream.UnknownFieldStore), body.Body, r.NewEligibilityFence("").For(route)) {
		t.Fatal("current incarnation could not learn")
	}
	if _, refusal := r.PrepareSelectedSend(route, body); refusal == nil {
		t.Fatal("current incarnation evidence missing")
	}
}

// Finding 4: a request evaluates candidates once at admission. Evidence learned
// while its capacity wait is in flight must not change that request; the next
// request captures a fresh snapshot and skips.
func TestLearnedEligibilitySnapshotIsFrozenPerRequest(t *testing.T) {
	r := learnedTestRouter(t)
	route := learningRoute()
	body := learnedBody(t, upstream.UnknownFieldStore)
	early := r.NewEligibilityFence("")
	if _, refusal := r.SelectEligibleSend(route, body, early); refusal != nil {
		t.Fatalf("unexpected early refusal: %v", refusal)
	}
	learnFrom(t, r, route, body, upstream.UnknownFieldStore)
	// The already-admitted request keeps its snapshot through every later phase.
	if _, refusal := r.PrepareSelectedSend(route, body, early); refusal != nil {
		t.Fatalf("late evidence changed an in-flight request: %v", refusal)
	}
	// A later request observes fresh evidence.
	if _, refusal := r.PrepareSelectedSend(route, body, r.NewEligibilityFence("")); refusal == nil {
		t.Fatal("a later request did not capture fresh evidence")
	}
}

// A frozen snapshot also pins the target incarnation it observed: evidence for
// a newer incarnation never reaches it.
func TestLearnedEligibilitySnapshotPinsIncarnation(t *testing.T) {
	in := thinkingRouteInput(1)
	r := hotNew(t, NewRuntime(capacityView(t, in, strings.Repeat("f", 64))), hotStoreReturn(t))
	route := learningRoute()
	body := learnedBody(t, upstream.UnknownFieldStore)
	held := r.NewEligibilityFence("").For(route)
	learnFrom(t, r, route, body, upstream.UnknownFieldStore)
	if _, refusal := r.PrepareSelectedSend(route, body, &EligibilityFence{router: r, byKey: map[learnedTargetKey]*LearnedTargetEvidence{mustLearnedKey(t, route): held}}); refusal != nil {
		t.Fatalf("frozen snapshot observed newer evidence: %v", refusal)
	}
}

func mustLearnedKey(t *testing.T, route configured.Route) learnedTargetKey {
	t.Helper()
	key, ok := learnedKeyFor(route)
	if !ok {
		t.Fatal("route has no learned key")
	}
	return key
}
