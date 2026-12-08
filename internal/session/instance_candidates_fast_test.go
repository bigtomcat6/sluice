package session

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"

	"sluice/internal/configured"
	"sluice/internal/credentials"
	"sluice/internal/gateway"
	"sluice/internal/protocol"
	"sluice/internal/requestbudget"
	"sluice/internal/routepolicy"
	"sluice/internal/store"
	"sluice/internal/upstream"
)

// fastAdmissionFixture builds an instance endpoint with n providers in the
// supplied rewrite-group order. A group shares its wire model, base URL and
// model body, so it has one complete rewrite identity; different accounts in
// the same group differ only in identity fields the admission decision never
// reads.
func fastAdmissionFixture(t testing.TB, groups []int, bodyBytes int) (*configured.Graph, routepolicy.Plan, gateway.ValidatedRequest) {
	t.Helper()
	const groupCount = 10
	providers := make([]configured.ProviderSpec, 0, len(groups))
	var routeGroups []routepolicy.Group
	var route []routepolicy.Card
	for i, group := range groups {
		wire := fmt.Sprintf("wire-%02d", group)
		body := map[string]json.RawMessage{
			"temperature": json.RawMessage(fmt.Sprintf("0.%d", group+1)),
		}
		if group == groupCount-1 {
			body["reasoning_effort"] = json.RawMessage(`"low"`)
		}
		providers = append(providers, configured.ProviderSpec{
			ID: fmt.Sprintf("account-%02d", i), Name: fmt.Sprintf("account-%02d", i),
			API: "openai-compatible", BaseURL: "https://shared.example.invalid/v1",
			Credential: credentials.Ref{Kind: credentials.KindEnv, Env: fmt.Sprintf("FAST_KEY_%02d", i)},
			Models: map[string]configured.ModelSpec{
				"m1": {WireModel: wire, Body: body, Limit: configured.Limit{Context: 1 << 20, Output: 8192}, Spec: &configured.InstanceSpec{Limit: configured.Limit{Context: 1 << 20, Output: 8192}, Tools: true, Images: true}},
			},
		})
		groupIdx := i / routepolicy.MaxMembers
		if groupIdx == len(routeGroups) {
			routeGroups = append(routeGroups, routepolicy.Group{ID: fmt.Sprintf("group-%02d", groupIdx), Name: fmt.Sprintf("Group %02d", groupIdx), Kind: routepolicy.KindFailover, SpecMode: routepolicy.SpecModeMin})
			route = append(route, routepolicy.Card{Group: routeGroups[groupIdx].ID})
		}
		routeGroups[groupIdx].Members = append(routeGroups[groupIdx].Members, routepolicy.Card{Provider: fmt.Sprintf("account-%02d", i), Model: "m1"})
	}
	in := configured.GraphInput{
		DataAddr: "127.0.0.1:8787", ControlAddr: "127.0.0.1:8788",
		Providers: providers,
		Policy:    routepolicy.Policy{Groups: routeGroups},
		Endpoints: []configured.EndpointSpec{{ID: "route", SpecMode: routepolicy.SpecModeMin, Route: route, Attempts: 4}},
	}
	graph, err := configured.CompileGraph(in)
	if err != nil {
		t.Fatalf("CompileGraph: %v", err)
	}
	plan, err := graph.Plan("route", hotTime)
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	raw := `{"model":"router","messages":[{"role":"user","content":"` + strings.Repeat("x", bodyBytes) + `"}],"max_tokens":1024}`
	req, err := gateway.ValidateRequest([]byte(raw))
	if err != nil {
		t.Fatalf("ValidateRequest: %v", err)
	}
	return graph, plan, req
}

var fastProductionGroups = []int{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 0, 1, 2, 3, 4, 5, 6, 7, 8}

// TestFreezeInstanceAttemptsAdmissionFastPathMatchesLegacy is the old-v-new
// differential matrix for the production-shaped 19-candidate, 10-rewrite-group
// order. It compares target order, initial route/provider, exact selected body,
// thinking requirement, image skips and every terminal error.
func TestFreezeInstanceAttemptsAdmissionFastPathMatchesLegacy(t *testing.T) {
	for _, tc := range []struct {
		name   string
		groups []int
		size   int
	}{
		{"production-19-10", fastProductionGroups, 64 << 10},
		{"aba", []int{0, 1, 0}, 16 << 10},
		{"abcab", []int{0, 1, 2, 0, 1}, 16 << 10},
	} {
		t.Run(tc.name, func(t *testing.T) {
			graph, plan, request := fastAdmissionFixture(t, tc.groups, tc.size)
			legacy, legacyRoute, legacyErr := legacyFreezeInstanceAttempts(request, "route", plan, graph, gateway.RequestBudget{Output: 1024}, 4, nil)
			cached, cachedRoute, cachedErr := freezeInstanceAttempts(request, "route", plan, graph, gateway.RequestBudget{Output: 1024}, 4, nil)
			assertSameFrozenAttempts(t, tc.name, legacy, legacyRoute, legacyErr, cached, cachedRoute, cachedErr)
			if cachedErr != nil {
				t.Fatal(cachedErr)
			}
			if len(cached.targets) != len(tc.groups) || len(cached.initialSelected.Body) == 0 {
				t.Fatalf("targets=%d body=%d", len(cached.targets), len(cached.initialSelected.Body))
			}
		})
	}
}

// TestFreezeInstanceAttemptsAdmissionLaterSizeVeto pins that a later candidate's
// overlay can still fail the whole admission at the same stage and with the
// same error as the complete path.
func TestFreezeInstanceAttemptsAdmissionLaterSizeVeto(t *testing.T) {
	huge := strings.Repeat("x", 2<<20)
	providers := []configured.ProviderSpec{
		{
			ID: "account-00", Name: "account-00", API: "openai-compatible", BaseURL: "https://shared.example.invalid/v1",
			Credential: credentials.Ref{Kind: credentials.KindEnv, Env: "VETO_A"},
			Models:     map[string]configured.ModelSpec{"m1": {WireModel: "wire-00", Limit: configured.Limit{Context: 1 << 20, Output: 8192}, Spec: &configured.InstanceSpec{Limit: configured.Limit{Context: 1 << 20, Output: 8192}, Tools: true, Images: true}}},
		},
		{
			ID: "account-01", Name: "account-01", API: "openai-compatible", BaseURL: "https://shared.example.invalid/v1",
			Credential: credentials.Ref{Kind: credentials.KindEnv, Env: "VETO_B"},
			Models:     map[string]configured.ModelSpec{"m1": {WireModel: "wire-01", Body: map[string]json.RawMessage{"temperature": json.RawMessage(`"` + huge + `"`)}, Limit: configured.Limit{Context: 1 << 20, Output: 8192}, Spec: &configured.InstanceSpec{Limit: configured.Limit{Context: 1 << 20, Output: 8192}, Tools: true, Images: true}}},
		},
	}
	in := configured.GraphInput{
		DataAddr: "127.0.0.1:8787", ControlAddr: "127.0.0.1:8788", Providers: providers,
		Policy:    routepolicy.Policy{Groups: []routepolicy.Group{{ID: "g", Name: "g", Kind: routepolicy.KindFailover, SpecMode: routepolicy.SpecModeMin, Members: []routepolicy.Card{{Provider: "account-00", Model: "m1"}, {Provider: "account-01", Model: "m1"}}}}},
		Endpoints: []configured.EndpointSpec{{ID: "route", SpecMode: routepolicy.SpecModeMin, Route: []routepolicy.Card{{Group: "g"}}, Attempts: 4}},
	}
	compiled, err := configured.CompileGraph(in)
	if err != nil {
		t.Fatalf("CompileGraph: %v", err)
	}
	plan, err := compiled.Plan("route", hotTime)
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	raw := `{"model":"router","messages":[{"role":"user","content":"` + strings.Repeat("x", 64<<10) + `"}],"max_tokens":1024}`
	limited, err := gateway.ValidateRequestWithin([]byte(raw), requestbudget.Limits{HardCap: (64 << 10) + (512 << 10)})
	if err != nil {
		t.Fatalf("ValidateRequestWithin: %v", err)
	}
	legacy, legacyRoute, legacyErr := legacyFreezeInstanceAttempts(limited, "route", plan, compiled, gateway.RequestBudget{Output: 1024}, 4, nil)
	cached, cachedRoute, cachedErr := freezeInstanceAttempts(limited, "route", plan, compiled, gateway.RequestBudget{Output: 1024}, 4, nil)
	assertSameFrozenAttempts(t, "later-size-veto", legacy, legacyRoute, legacyErr, cached, cachedRoute, cachedErr)
	if cachedErr == nil {
		t.Fatal("expected the later overlay to fail admission")
	}
}

// TestFreezeInstanceAttemptsAdmissionLearnedFieldPerTarget pins that two
// candidates with the same rewrite identity can still differ: learned evidence
// refuses only the exact target that proved it.
func TestFreezeInstanceAttemptsAdmissionLearnedFieldPerTarget(t *testing.T) {
	in := configured.GraphInput{
		DataAddr: "127.0.0.1:8787", ControlAddr: "127.0.0.1:8788",
		Providers: []configured.ProviderSpec{
			{ID: "a", Name: "a", API: "openai-compatible", BaseURL: "https://shared.example.invalid/v1", Credential: credentials.Ref{Kind: credentials.KindEnv, Env: "LEARN_A"}, Models: map[string]configured.ModelSpec{"m1": {WireModel: "shared-wire", Limit: configured.Limit{Context: 1 << 20, Output: 8192}, Spec: &configured.InstanceSpec{Limit: configured.Limit{Context: 1 << 20, Output: 8192}, Tools: true, Images: true}}}},
			{ID: "b", Name: "b", API: "openai-compatible", BaseURL: "https://shared.example.invalid/v1", Credential: credentials.Ref{Kind: credentials.KindEnv, Env: "LEARN_B"}, Models: map[string]configured.ModelSpec{"m1": {WireModel: "shared-wire", Limit: configured.Limit{Context: 1 << 20, Output: 8192}, Spec: &configured.InstanceSpec{Limit: configured.Limit{Context: 1 << 20, Output: 8192}, Tools: true, Images: true}}}},
		},
		Endpoints: []configured.EndpointSpec{{ID: "route", SpecMode: routepolicy.SpecModeMin, Route: []routepolicy.Card{{Provider: "a", Model: "m1"}, {Provider: "b", Model: "m1"}}, Attempts: 4}},
	}
	graph, err := configured.CompileGraph(in)
	if err != nil {
		t.Fatalf("CompileGraph: %v", err)
	}
	plan, err := graph.Plan("route", hotTime)
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	r := instanceRouter(t, in)
	routeA, err := graph.RouteInstance("route", "a", "m1")
	if err != nil {
		t.Fatal(err)
	}
	request := reuseSessionRequest(t, `{"model":"router","messages":[{"role":"user","content":"x"}],"store":false,"max_tokens":1024}`)
	signal := upstream.UnknownFieldSignal{Field: upstream.UnknownFieldStore, Location: upstream.UnknownFieldLocationTopLevel, MessageIndex: -1}
	if !r.LearnUnknownField(routeA, signal, request.Body, r.NewEligibilityFence("").For(routeA)) {
		t.Fatal("learned field was not accepted")
	}
	legacy, legacyRoute, legacyErr := legacyFreezeInstanceAttempts(request, "route", plan, graph, gateway.RequestBudget{Output: 1024}, 4, r)
	cached, cachedRoute, cachedErr := freezeInstanceAttempts(request, "route", plan, graph, gateway.RequestBudget{Output: 1024}, 4, r)
	assertSameFrozenAttempts(t, "learned-per-target", legacy, legacyRoute, legacyErr, cached, cachedRoute, cachedErr)
	if cachedErr != nil {
		t.Fatal(cachedErr)
	}
	if len(cached.targets) != 1 || cached.targets[0].Provider != "b" {
		t.Fatalf("learned refusal did not remove only target a: %v", cached.targets)
	}
}

// TestFirstSendUsesAdmittedBytesAndFailoverRebuildsSeparately pins the send
// boundary: the first durable send receives the exact admission body as an
// input to preparation, while one failover keeps the ordinary complete rebuild.
func TestFirstSendUsesAdmittedBytesAndFailoverRebuildsSeparately(t *testing.T) {
	graph, plan, request := fastAdmissionFixture(t, []int{0, 1}, 32<<10)
	view, err := configured.NewView(graph, nil, strings.Repeat("a", 64))
	if err != nil {
		t.Fatal(err)
	}
	runtime := NewRuntime(view)
	st, _ := hotStore(t)
	r := hotNew(t, runtime, st)
	const id = "00000000000000000000000000000001"
	hash := strings.Repeat("b", 64)
	if err := st.StartTurn(context.Background(), store.TurnStartInput{
		RequestID: id, Binding: store.TurnBinding{SessionHash: hash, EndpointID: "route", ProviderID: "account-00", ModelID: "m1", CreatedAtMS: hotTime.UnixMilli(), LastActivityAtMS: hotTime.UnixMilli()},
		UpstreamModel: "wire-00", ConfigRevision: view.Revision(), TurnKind: "new_turn", Decision: "new_session",
		SelectionGeneration: 1, StartedAtMS: hotTime.UnixMilli(),
	}); err != nil {
		t.Fatal(err)
	}
	frozen, route, err := freezeInstanceAttempts(request, "route", plan, graph, gateway.RequestBudget{Output: 1024}, 4, r)
	if err != nil {
		t.Fatal(err)
	}
	cell := r.selections[route.EndpointID]
	if cell == nil {
		cell = &selectionCell{}
		r.selections[route.EndpointID] = cell
	}
	frozen.initialKey = "synthetic-key"
	sel := &RequestSelection{
		SessionHMAC: hash, RequestID: id, Route: route, failover: frozen,
		frozenView: view, Body: frozen.initialSelected.Body, ThinkingRequirement: frozen.initialSelected.Thinking,
		completed: new(atomic.Bool), state: &turnState{}, cell: cell, ViewRevision: view.Revision(), StartedAt: hotTime,
	}
	var prepared []byte
	capture := func(_ configured.Route, body json.RawMessage, _ bool, _ string) error {
		prepared = append(prepared[:0], body...)
		return nil
	}
	first, _, err := r.BeginTargetAttempt(context.Background(), sel, frozen.targets[0], capture)
	if err != nil {
		t.Fatal(err)
	}
	first.End()
	if !bytes.Equal(prepared, frozen.initialSelected.Body) {
		t.Fatalf("first send did not receive the admitted body")
	}
	target, ok := configured.Upstream{Provider: "account-01", Model: "m1"}, false
	for _, candidate := range frozen.targets {
		if candidate.Provider == "account-01" {
			target, ok = candidate, true
		}
	}
	if !ok {
		t.Fatalf("failover target missing: %v", frozen.targets)
	}
	route2, err := graph.RouteInstance("route", target.Provider, target.Model)
	if err != nil {
		t.Fatal(err)
	}
	expected, err := gateway.EvaluateCandidate(request, route2, gateway.RequestBudget{Output: 1024})
	if err != nil {
		t.Fatal(err)
	}
	second, _, err := r.BeginTargetAttempt(context.Background(), sel, target, capture)
	if err != nil {
		t.Fatal(err)
	}
	second.End()
	if !bytes.Equal(prepared, expected.Body) {
		t.Fatalf("failover send body differs from the complete rebuild: got len=%d want len=%d\n got=%s\nwant=%s", len(prepared), len(expected.Body), prepared, expected.Body)
	}
}

// TestFreezeInstanceAttemptsAdmissionBooleanNullStaysComplete pins that an
// optional boolean written as JSON null keeps the complete evaluation and
// therefore the old Fit (explicitly unknown) and candidate order.
func TestFreezeInstanceAttemptsAdmissionBooleanNullStaysComplete(t *testing.T) {
	providers := []configured.ProviderSpec{
		{ID: "a", Name: "a", API: "openai-compatible", BaseURL: "https://shared.example.invalid/v1", Credential: credentials.Ref{Kind: credentials.KindEnv, Env: "BOOL_A"}, Models: map[string]configured.ModelSpec{"m1": {WireModel: "wire-00", Body: map[string]json.RawMessage{"parallel_tool_calls": json.RawMessage(`null`)}, Limit: configured.Limit{Context: 1 << 20, Output: 8192}, Spec: &configured.InstanceSpec{Limit: configured.Limit{Context: 1 << 20, Output: 8192}, Tools: true, Images: true}}}},
		{ID: "b", Name: "b", API: "openai-compatible", BaseURL: "https://shared.example.invalid/v1", Credential: credentials.Ref{Kind: credentials.KindEnv, Env: "BOOL_B"}, Models: map[string]configured.ModelSpec{"m1": {WireModel: "wire-01", Limit: configured.Limit{Context: 1 << 20, Output: 8192}, Spec: &configured.InstanceSpec{Limit: configured.Limit{Context: 1 << 20, Output: 8192}, Tools: true, Images: true}}}},
	}
	in := configured.GraphInput{
		DataAddr: "127.0.0.1:8787", ControlAddr: "127.0.0.1:8788", Providers: providers,
		Endpoints: []configured.EndpointSpec{{ID: "route", SpecMode: routepolicy.SpecModeMin, Route: []routepolicy.Card{{Provider: "a", Model: "m1"}, {Provider: "b", Model: "m1"}}, Attempts: 4}},
	}
	graph, err := configured.CompileGraph(in)
	if err != nil {
		t.Fatalf("CompileGraph: %v", err)
	}
	plan, err := graph.Plan("route", hotTime)
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	request := reuseSessionRequest(t, `{"model":"router","messages":[{"role":"user","content":"x"}],"max_tokens":1024}`)
	legacy, legacyRoute, legacyErr := legacyFreezeInstanceAttempts(request, "route", plan, graph, gateway.RequestBudget{Output: 1024}, 4, nil)
	cached, cachedRoute, cachedErr := freezeInstanceAttempts(request, "route", plan, graph, gateway.RequestBudget{Output: 1024}, 4, nil)
	assertSameFrozenAttempts(t, "parallel-null", legacy, legacyRoute, legacyErr, cached, cachedRoute, cachedErr)
	if cachedErr != nil || len(cached.targets) != 2 || cached.targets[0].Provider != "a" || cached.targets[1].Provider != "b" {
		t.Fatalf("order/error changed: targets=%v err=%v", cached.targets, cachedErr)
	}
}

// TestFreezeInstanceAttemptsKeepsTheFirstCandidateToolNames pins the ordinary
// instance fast path: the first candidate's immutable namespace map travels
// with its selected body, so a winning first attempt can restore the client's
// original tool pair.
func TestFreezeInstanceAttemptsKeepsTheFirstCandidateToolNames(t *testing.T) {
	providers := []configured.ProviderSpec{{
		ID: "account-00", Name: "account-00", API: "openai-compatible", BaseURL: "https://shared.example.invalid/v1",
		Credential: credentials.Ref{Kind: credentials.KindEnv, Env: "SHAPE_KEY"},
		Models: map[string]configured.ModelSpec{
			"m1": {WireModel: "wire-00", Limit: configured.Limit{Context: 1 << 20, Output: 8192}, Spec: &configured.InstanceSpec{Limit: configured.Limit{Context: 1 << 20, Output: 8192}, Tools: true}},
		},
	}}
	in := configured.GraphInput{
		DataAddr: "127.0.0.1:8787", ControlAddr: "127.0.0.1:8788", Providers: providers,
		Policy:    routepolicy.Policy{Groups: []routepolicy.Group{{ID: "g", Name: "g", Kind: routepolicy.KindFailover, SpecMode: routepolicy.SpecModeMin, Members: []routepolicy.Card{{Provider: "account-00", Model: "m1"}}}}},
		Endpoints: []configured.EndpointSpec{{ID: "route", SpecMode: routepolicy.SpecModeMin, Route: []routepolicy.Card{{Group: "g"}}, Attempts: 2}},
	}
	graph, err := configured.CompileGraph(in)
	if err != nil {
		t.Fatalf("CompileGraph: %v", err)
	}
	plan, err := graph.Plan("route", hotTime)
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	body := `{"model":"router","input":[{"type":"function_call","call_id":"call_a","namespace":"synthetic_namespace","name":"lookup","arguments":"{}"},{"type":"function_call_output","call_id":"call_a","output":"ok"}],"tools":[{"type":"namespac\u0065","name":"synthetic_namespace","description":"Synthetic namespace.","tools":[{"type":"function","name":"lookup","description":"Look up a synthetic record.","parameters":{"type":"object","properties":{"id":{"type":"string"}}}}]}]}`
	request, err := gateway.ValidateNativeRequest(configured.RequestContext{Protocol: protocol.OpenAIResponses}, []byte(body))
	if err != nil {
		t.Fatalf("ValidateNativeRequest: %v", err)
	}
	frozen, route, err := freezeInstanceAttempts(request, "route", plan, graph, gateway.RequestBudget{Output: 1024}, 2, nil)
	if err != nil {
		t.Fatalf("freezeInstanceAttempts: %v", err)
	}
	if route.API != "openai-compatible" {
		t.Fatalf("route wire = %q", route.API)
	}
	if frozen.initialSelected.ToolNames == nil || frozen.initialSelected.ToolNames.Len() != 1 {
		t.Fatalf("first candidate tool names = %#v", frozen.initialSelected.ToolNames)
	}
	namespace, name, ok := frozen.initialSelected.ToolNames.Restore("synthetic_namespace__lookup")
	if !ok || namespace != "synthetic_namespace" || name != "lookup" {
		t.Fatalf("restore = %q/%q/%v", namespace, name, ok)
	}
	if !strings.Contains(string(frozen.initialSelected.Body), `"synthetic_namespace__lookup"`) {
		t.Fatalf("selected body = %s", frozen.initialSelected.Body)
	}
}
