package session

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"sluice/internal/configured"
	"sluice/internal/gateway"
	"sluice/internal/protocol"
	"sluice/internal/routepolicy"
	"sluice/internal/store"
	"sluice/internal/upstream"
)

func TestThinkingVerificationSharesWireAliasesAcrossPublication(t *testing.T) {
	in := hotInput()
	in.Endpoints[0].Model, in.Endpoints[0].Models = "deepseek", []string{"deepseek"}
	m := in.Providers[0].Models["deepseek"]
	m.WireModel = "same-wire"
	in.Providers[0].Models["deepseek"], in.Providers[0].Models["alias"] = m, m
	peer := configured.EndpointSpec{ID: "peer", Model: "alias", Models: []string{"alias"}, Default: "a", Upstreams: []configured.Upstream{{Provider: "a", Model: "alias"}}}
	in.Endpoints = append(in.Endpoints, peer)
	r := &Router{runtime: NewRuntime(capacityView(t, in, strings.Repeat("a", 64)))}
	get := func(endpoint, model string) configured.Route {
		t.Helper()
		route, err := r.runtime.Load().Graph().RouteTarget(endpoint, "a", model)
		if err != nil {
			t.Fatal(err)
		}
		return route
	}
	const required = upstream.ThinkingSendRequired
	first, alias := get("deepseek", "deepseek"), get("peer", "alias")
	if r.VerifyThinking(r.CaptureThinkingAttempt(first, required), gateway.ThinkingZero, true) || r.VerifyThinking(r.CaptureThinkingAttempt(alias, required), gateway.ThinkingZero, true) {
		t.Fatal("blocked before the third zero")
	}
	in.Endpoints = []configured.EndpointSpec{peer}
	r.runtime.publishCandidate(capacityView(t, in, strings.Repeat("b", 64)))
	if !r.VerifyThinking(r.CaptureThinkingAttempt(alias, required), gateway.ThinkingZero, true) || r.ThinkingRefusal(alias, required) == nil {
		t.Fatal("equivalent wire alias did not inherit the existing streak")
	}
}

// A proof observed on one declared wire does not confirm another wire of the
// same provider and upstream model. The second wire must build its own zero
// streak, while the first wire stays confirmed.
func TestThinkingVerificationScopesProofToEffectiveWire(t *testing.T) {
	in := hotInput()
	in.Endpoints[0].Model, in.Endpoints[0].Models = "deepseek", []string{"deepseek"}
	in.Providers[0].AdditionalProtocols = []protocol.ID{protocol.OpenAIResponses}
	view := capacityView(t, in, strings.Repeat("a", 64))
	r := &Router{runtime: NewRuntime(view)}
	route, err := view.Graph().RouteTarget("deepseek", "a", "deepseek")
	if err != nil {
		t.Fatal(err)
	}
	chat, ok := route.WithWireProtocol(protocol.OpenAIChat)
	if !ok {
		t.Fatal("chat wire not declared")
	}
	responses, ok := route.WithWireProtocol(protocol.OpenAIResponses)
	if !ok {
		t.Fatal("responses wire not declared")
	}
	const required = upstream.ThinkingSendRequired
	r.VerifyThinking(r.CaptureThinkingAttempt(chat, required), gateway.ThinkingObserved, false)
	if r.ThinkingRefusal(chat, required) != nil {
		t.Fatal("chat wire was not confirmed")
	}
	for n := 1; n <= 3; n++ {
		reject := r.VerifyThinking(r.CaptureThinkingAttempt(responses, required), gateway.ThinkingZero, true)
		if n < 3 && reject {
			t.Fatalf("responses wire blocked at zero turn %d", n)
		}
		if n == 3 && !reject {
			t.Fatal("chat proof wrongly confirmed the responses wire")
		}
	}
	if r.ThinkingRefusal(responses, required) == nil || r.ThinkingRefusal(chat, required) != nil {
		t.Fatal("thinking evidence did not stay on its selected wire")
	}
	// An unrelated publication keeps both declared wire policies; visiting only
	// the preferred spelling would silently drop the Responses block.
	in.Providers[0].Name = "renamed"
	r.runtime.publishCandidate(capacityView(t, in, strings.Repeat("b", 64)))
	if r.ThinkingRefusal(responses, required) == nil || r.ThinkingRefusal(chat, required) != nil {
		t.Fatal("publication retired the selected wire's thinking evidence")
	}
}

func TestThinkingVerificationMultiWireIgnoresUntaggedHistory(t *testing.T) {
	ctx := context.Background()
	in := hotInput()
	in.Endpoints[0].Model, in.Endpoints[0].Models = "deepseek", []string{"deepseek"}
	st, _ := hotStore(t)
	singleView := capacityView(t, in, strings.Repeat("a", 64))
	r := hotNew(t, NewRuntime(singleView), st)
	get := func(r *Router) configured.Route {
		t.Helper()
		route, err := r.runtime.Load().Graph().RouteTarget("deepseek", "a", "deepseek")
		if err != nil {
			t.Fatal(err)
		}
		return route
	}
	// Seed a legacy request-only positive, with no indication of the wire.
	hotSeed(t, r, strings.Repeat("e", 64), "deepseek", "a", hotTime)
	stamp, positive := hotTime.UnixMilli(), int64(2)
	if err := st.Complete(ctx, store.Completion{
		RequestID: strings.Repeat("f", 32), FinishedAtMS: &stamp, Status: "completed", CommitState: "yes",
		Usage: store.CompletionUsage{ReasoningTokens: &positive},
	}); err != nil {
		t.Fatal(err)
	}
	const required = upstream.ThinkingSendRequired
	singleChat := get(r)
	if !r.ThinkingConfirmed(ctx, singleChat, required) {
		t.Fatal("single-wire Chat lost its legacy confirmation")
	}

	in.Providers[0].AdditionalProtocols = []protocol.ID{protocol.OpenAIResponses}
	view := capacityView(t, in, strings.Repeat("b", 64))
	r.runtime.publishCandidate(view)
	t.Run("cached history", func(t *testing.T) {
		if r.ThinkingConfirmed(ctx, get(r), required) {
			t.Fatal("cached untagged history confirmed Chat after Responses was added")
		}
	})
	t.Run("durable history", func(t *testing.T) {
		r := &Router{runtime: NewRuntime(view), store: st}
		chat := get(r)
		responses, ok := chat.WithWireProtocol(protocol.OpenAIResponses)
		if !ok {
			t.Fatal("Responses wire not declared")
		}
		r.VerifyThinking(r.CaptureThinkingAttempt(responses, required), gateway.ThinkingObserved, true)
		if !r.ThinkingConfirmed(ctx, responses, required) {
			t.Fatal("Responses lost its in-memory proof")
		}
		if r.ThinkingConfirmed(ctx, chat, required) {
			t.Fatal("Responses proof or untagged durable history confirmed Chat")
		}
		if r.ThinkingConfirmed(ctx, singleChat, required) {
			t.Fatal("a stale single-wire route reused untagged history on a now multi-wire account")
		}
	})
	t.Run("observed proof survives", func(t *testing.T) {
		r := &Router{runtime: NewRuntime(singleView), store: st}
		if !r.ThinkingConfirmed(ctx, singleChat, required) {
			t.Fatal("single-wire Chat lost its legacy confirmation")
		}
		r.VerifyThinking(r.CaptureThinkingAttempt(singleChat, required), gateway.ThinkingObserved, true)
		r.runtime.publishCandidate(view)
		if !r.ThinkingConfirmed(ctx, get(r), required) {
			t.Fatal("in-memory Chat proof was discarded with the untagged history")
		}
	})
}

func TestThinkingVerificationSeparatesWireAliasesWithDifferentContracts(t *testing.T) {
	in := hotInput()
	in.Endpoints[0].Model, in.Endpoints[0].Models = "deepseek", []string{"deepseek"}
	m := in.Providers[0].Models["deepseek"]
	m.WireModel, m.Thinking = "same-wire", "high"
	in.Providers[0].Models["deepseek"], in.Providers[0].Models["gpt-oss-120b"] = m, m
	in.Endpoints = append(in.Endpoints, configured.EndpointSpec{ID: "peer", Model: "gpt-oss-120b", Models: []string{"gpt-oss-120b"}, Default: "a", Upstreams: []configured.Upstream{{Provider: "a", Model: "gpt-oss-120b"}}})
	view := capacityView(t, in, strings.Repeat("a", 64))
	r := &Router{runtime: NewRuntime(view)}
	first, err := view.Graph().RouteTarget("deepseek", "a", "deepseek")
	if err != nil {
		t.Fatal(err)
	}
	alias, err := view.Graph().RouteTarget("peer", "a", "gpt-oss-120b")
	if err != nil {
		t.Fatal(err)
	}
	const required = upstream.ThinkingSendRequired
	for range 2 {
		r.VerifyThinking(r.CaptureThinkingAttempt(first, required), gateway.ThinkingZero, true)
	}
	// The generic DeepSeek spelling adds a thinking switch; gpt-oss does not.
	if r.VerifyThinking(r.CaptureThinkingAttempt(alias, required), gateway.ThinkingZero, true) {
		t.Fatal("different Chat spellings shared a zero streak")
	}
	if !r.VerifyThinking(r.CaptureThinkingAttempt(first, required), gateway.ThinkingZero, true) || r.ThinkingRefusal(alias, required) != nil {
		t.Fatal("refusal was not fenced to the established Chat spelling")
	}
}

func TestThinkingVerificationKeepsAllActivePolicies(t *testing.T) {
	in := hotInput()
	ep := in.Endpoints[0]
	ep.Model, ep.Models = "deepseek", []string{"deepseek"}
	in.Endpoints = nil
	for i := range 4097 {
		ep.ID = fmt.Sprintf("link-%d", i)
		ep.Body = map[string]json.RawMessage{"temperature": json.RawMessage(fmt.Sprintf("0.%04d", i))}
		in.Endpoints = append(in.Endpoints, ep)
	}
	view := capacityView(t, in, strings.Repeat("a", 64))
	r := &Router{runtime: NewRuntime(view)}
	var routes []configured.Route
	for _, ep := range in.Endpoints {
		route, err := view.Graph().Route(ep.ID, "a")
		if err != nil {
			t.Fatal(err)
		}
		routes = append(routes, route)
		attempt := r.CaptureThinkingAttempt(route, upstream.ThinkingSendRequired)
		for range 3 {
			r.VerifyThinking(attempt, gateway.ThinkingZero, true)
		}
	}
	in.Providers[0].Name = "Unrelated display name"
	r.runtime.publishCandidate(capacityView(t, in, strings.Repeat("b", 64)))
	for _, route := range routes {
		if r.ThinkingRefusal(route, upstream.ThinkingSendRequired) == nil {
			t.Fatalf("discarded the learned block for active %s", route.EndpointID)
		}
	}
}

func TestThinkingVerificationPublicationRetiresOnlyChangedOverlay(t *testing.T) {
	in := hotInput()
	in.Endpoints[0].Model, in.Endpoints[0].Models = "deepseek", []string{"deepseek"}
	control := in.Endpoints[0]
	control.ID = "control"
	control.Body = map[string]json.RawMessage{"temperature": json.RawMessage(`0.8`)}
	in.Endpoints = append(in.Endpoints, control)
	view := capacityView(t, in, strings.Repeat("a", 64))
	r := &Router{runtime: NewRuntime(view)}
	route := func(endpoint, provider string) configured.Route {
		t.Helper()
		target, err := r.runtime.Load().Graph().RouteTarget(endpoint, provider, "deepseek")
		if err != nil {
			t.Fatal(err)
		}
		return target
	}
	const required = upstream.ThinkingSendRequired
	learn := func(attempt ThinkingAttempt) {
		for range 3 {
			r.VerifyThinking(attempt, gateway.ThinkingZero, true)
		}
	}
	older := r.CaptureThinkingAttempt(route("deepseek", "a"), required)
	learn(older)
	learn(r.CaptureThinkingAttempt(route("control", "a"), required))
	if r.ThinkingRefusal(route("deepseek", "a"), required) == nil || r.ThinkingRefusal(route("control", "a"), required) == nil {
		t.Fatal("both exact policies should start blocked")
	}
	in.Endpoints[0].Body = map[string]json.RawMessage{"temperature": json.RawMessage(`0.4`)}
	r.runtime.publishCandidate(capacityView(t, in, strings.Repeat("b", 64))) // No traffic on B.
	in.Endpoints[0].Body = nil
	r.runtime.publishCandidate(capacityView(t, in, strings.Repeat("c", 64)))
	current := r.CaptureThinkingAttempt(route("deepseek", "a"), required)
	learn(older)
	if r.ThinkingRefusal(route("deepseek", "a"), required) != nil || r.ThinkingRefusal(route("control", "a"), required) == nil {
		t.Fatal("restored policy must reopen; independent unchanged overlay must stay blocked")
	}
	learn(current)
	if r.ThinkingRefusal(route("deepseek", "a"), required) == nil {
		t.Fatal("new generation must learn its own failure")
	}
	// Positive evidence is intentionally shared across policies, not providers.
	learn(r.CaptureThinkingAttempt(route("control", "b"), required))
	r.VerifyThinking(older, gateway.ThinkingObserved, false)
	if r.ThinkingRefusal(route("deepseek", "a"), required) != nil || r.ThinkingRefusal(route("control", "a"), required) != nil || r.ThinkingRefusal(route("control", "b"), required) == nil {
		t.Fatal("positive confirmation was not scoped to provider and wire model")
	}
}

func TestThinkingVerificationHeldGenerationSurvivesEquivalentLink(t *testing.T) {
	t.Run("legacy_peer", func(t *testing.T) { checkThinkingGenerationSurvivesEquivalentLink(t, false) })
	t.Run("instance_peer", func(t *testing.T) { checkThinkingGenerationSurvivesEquivalentLink(t, true) })
}

func checkThinkingGenerationSurvivesEquivalentLink(t *testing.T, instancePeer bool) {
	t.Helper()
	in := hotInput()
	in.Endpoints[0].Model, in.Endpoints[0].Models = "deepseek", []string{"deepseek"}
	peer := in.Endpoints[0]
	peer.ID = "peer"
	if instancePeer {
		peer.SpecMode = routepolicy.SpecModeMin
		peer.Attempts = 1
		peer.Route = []routepolicy.Card{{Provider: "a", Model: "deepseek"}}
	}
	in.Endpoints = append(in.Endpoints, peer)
	view := capacityView(t, in, strings.Repeat("a", 64))
	r := &Router{runtime: NewRuntime(view)}
	route := func(endpoint string) configured.Route {
		t.Helper()
		target, err := r.runtime.Load().Graph().RouteTarget(endpoint, "a", "deepseek")
		if err != nil {
			t.Fatal(err)
		}
		return target
	}
	const required = upstream.ThinkingSendRequired
	held := r.CaptureThinkingAttempt(route("deepseek"), required)
	for range 2 {
		r.VerifyThinking(held, gateway.ThinkingZero, true)
	}
	in.Endpoints[0].Body = map[string]json.RawMessage{"temperature": json.RawMessage(`0.4`)}
	r.runtime.publishCandidate(capacityView(t, in, strings.Repeat("b", 64))) // No send from peer yet.
	r.VerifyThinking(held, gateway.ThinkingZero, true)
	if r.ThinkingRefusal(route("peer"), required) == nil {
		t.Error("equivalent link did not preserve the held generation")
	}
	if r.ThinkingRefusal(route("deepseek"), required) != nil {
		t.Error("a distinct overlay inherited the block")
	}
}

// A target that answers normally with an explicit zero reasoning count must not
// be stopped by one such turn: the model may simply choose not to think. Only
// the configured consecutive limit, with no observed thinking in between,
// blocks the exact policy.
func TestThinkingVerificationZeroTurnsNeedTheConsecutiveLimit(t *testing.T) {
	in := hotInput()
	in.Endpoints[0].Model, in.Endpoints[0].Models = "deepseek", []string{"deepseek"}
	view := capacityView(t, in, strings.Repeat("a", 64))
	r := &Router{runtime: NewRuntime(view)}
	route, err := r.runtime.Load().Graph().RouteTarget("deepseek", "a", "deepseek")
	if err != nil {
		t.Fatal(err)
	}
	const required = upstream.ThinkingSendRequired
	for n := 1; n < 3; n++ {
		if r.VerifyThinking(r.CaptureThinkingAttempt(route, required), gateway.ThinkingZero, true) || r.ThinkingRefusal(route, required) != nil {
			t.Fatalf("zero turn %d blocked the policy before the limit", n)
		}
	}
	if !r.VerifyThinking(r.CaptureThinkingAttempt(route, required), gateway.ThinkingZero, true) || r.ThinkingRefusal(route, required) == nil {
		t.Fatal("three consecutive zero turns did not block the policy")
	}
}

// One observed proof clears the count and even three later zeros don't block.
func TestThinkingVerificationObservedProofClearsZeroTurns(t *testing.T) {
	in := hotInput()
	in.Endpoints[0].Model, in.Endpoints[0].Models = "deepseek", []string{"deepseek"}
	view := capacityView(t, in, strings.Repeat("a", 64))
	r := &Router{runtime: NewRuntime(view)}
	route, err := r.runtime.Load().Graph().RouteTarget("deepseek", "a", "deepseek")
	if err != nil {
		t.Fatal(err)
	}
	const required = upstream.ThinkingSendRequired
	for range 2 {
		r.VerifyThinking(r.CaptureThinkingAttempt(route, required), gateway.ThinkingZero, true)
	}
	r.VerifyThinking(r.CaptureThinkingAttempt(route, required), gateway.ThinkingObserved, false)
	for range 3 {
		if r.VerifyThinking(r.CaptureThinkingAttempt(route, required), gateway.ThinkingZero, true) {
			t.Fatal("confirmed target refused a zero response")
		}
	}
	if r.ThinkingRefusal(route, required) != nil {
		t.Fatal("a proof did not clear the consecutive zero count")
	}
}

// A zero completion that arrives after another attempt proved the target must
// not count: the live proof wins over the stale completion.
func TestThinkingVerificationLateProofOverridesStaleZero(t *testing.T) {
	in := hotInput()
	in.Endpoints[0].Model, in.Endpoints[0].Models = "deepseek", []string{"deepseek"}
	view := capacityView(t, in, strings.Repeat("a", 64))
	r := &Router{runtime: NewRuntime(view)}
	route, err := r.runtime.Load().Graph().RouteTarget("deepseek", "a", "deepseek")
	if err != nil {
		t.Fatal(err)
	}
	const required = upstream.ThinkingSendRequired
	held := r.CaptureThinkingAttempt(route, required)
	for range 3 {
		r.VerifyThinking(r.CaptureThinkingAttempt(route, required), gateway.ThinkingZero, true)
	}
	r.VerifyThinking(r.CaptureThinkingAttempt(route, required), gateway.ThinkingObserved, false)
	// The target is confirmed now; a held stale zero must neither refuse nor
	// re-block the exact policy.
	if r.VerifyThinking(held, gateway.ThinkingZero, true) || r.ThinkingRefusal(route, required) != nil {
		t.Fatal("a stale zero overrode the observed proof")
	}
}
