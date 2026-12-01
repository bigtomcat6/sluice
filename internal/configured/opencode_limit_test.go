package configured

import (
	"testing"

	"sluice/internal/credentials"
	"sluice/internal/routepolicy"
	"sluice/internal/targetgroup"
)

func int64Ptr(v int64) *int64 { return &v }

func openCodeLimitFixture() GraphInput {
	allWeek := []int{1, 2, 3, 4, 5, 6, 7}
	return GraphInput{Schema4: true, DataAddr: "127.0.0.1:8787", ControlAddr: "127.0.0.1:8788",
		Policy: routepolicy.Policy{
			Schedules: []routepolicy.Schedule{{ID: "always", Name: "always", Timezone: "UTC", When: targetgroup.Condition{Weekday: allWeek}}},
			Groups: []routepolicy.Group{{
				ID: "branches", Kind: routepolicy.KindRules, SpecMode: routepolicy.SpecModeMin,
				Rules: []routepolicy.Rule{
					{ID: "big", If: "always", Then: routepolicy.Card{Provider: "a", Model: "big"}},
				},
				Else: &routepolicy.Card{Provider: "a", Model: "small"},
			}},
		},
		Providers: []ProviderSpec{
			{ID: "a", Name: "a", API: "openai-compatible", BaseURL: "https://a.invalid/v1", Credential: credentials.Ref{Kind: credentials.KindEnv, Env: "BUDGET_A"},
				Models: map[string]ModelSpec{
					"big":           {WireModel: "big-wire", Limit: Limit{128000, 8192}, Spec: &InstanceSpec{Limit: Limit{128000, 8192}, Input: int64Ptr(100000), Tools: true}},
					"small":         {WireModel: "small-wire", Limit: Limit{64000, 4096}, Spec: &InstanceSpec{Limit: Limit{64000, 4096}, Input: int64Ptr(48000), Tools: true}},
					"alias":         {WireModel: "big-wire", Limit: Limit{96000, 6144}, Spec: &InstanceSpec{Limit: Limit{96000, 6144}, Input: int64Ptr(80000), Tools: true}},
					"budget-known":  {WireModel: "budget-known-wire", Limit: Limit{100000, 6000}, Spec: &InstanceSpec{Limit: Limit{100000, 6000}, Input: int64Ptr(90000), Tools: true}},
					"budget-shared": {WireModel: "budget-shared-wire", Limit: Limit{120000, 8000}, Spec: &InstanceSpec{Limit: Limit{120000, 8000}, Input: int64Ptr(100000), Tools: true}},
				}},
			{ID: "b", Name: "b", API: "openai-compatible", BaseURL: "https://b.invalid/v1", Credential: credentials.Ref{Kind: credentials.KindEnv, Env: "BUDGET_B"},
				Models: map[string]ModelSpec{
					"b-big":         {WireModel: "b-big-wire", Limit: Limit{200000, 32000}, Spec: &InstanceSpec{Limit: Limit{200000, 32000}, Tools: true}},
					"budget-known":  {WireModel: "budget-known-wire", Limit: Limit{110000, 7000}, Spec: &InstanceSpec{Limit: Limit{110000, 7000}, Input: int64Ptr(85000), Tools: true}},
					"budget-other":  {WireModel: "budget-other-wire", Limit: Limit{40000, 3000}, Spec: &InstanceSpec{Limit: Limit{40000, 3000}, Tools: true}},
					"budget-shared": {WireModel: "budget-shared-wire", Limit: Limit{70000, 5000}, Spec: &InstanceSpec{Limit: Limit{70000, 5000}, Tools: true}},
				}},
		},
		Endpoints: []EndpointSpec{
			{ID: "min-route", Model: "small", Models: []string{"big", "small"}, Attempts: 2, SpecMode: routepolicy.SpecModeMin, Limit: Limit{1, 1},
				Route: []routepolicy.Card{{Provider: "a", Model: "big"}, {Provider: "a", Model: "small"}}},
			{ID: "max-route", Model: "big", Models: []string{"big"}, Attempts: 2, SpecMode: routepolicy.SpecModeMax, Limit: Limit{1, 1},
				Route: []routepolicy.Card{{Provider: "a", Model: "big"}, {Provider: "b", Model: "b-big"}}},
			{ID: "branches", Model: "small", Models: []string{"big", "small"}, Attempts: 2, SpecMode: routepolicy.SpecModeMin, Limit: Limit{1, 1},
				Route: []routepolicy.Card{{Group: "branches"}}},
			{ID: "aliases", Model: "big", Models: []string{"big", "alias"}, Attempts: 2, SpecMode: routepolicy.SpecModeMin, Limit: Limit{1, 1},
				Route: []routepolicy.Card{{Provider: "a", Model: "big"}, {Provider: "a", Model: "alias"}}},
			{ID: "legacy", Model: "big", Models: []string{"big"}, Attempts: 2, Limit: Limit{50000, 4000},
				Upstreams: []Upstream{{Provider: "a", Model: "big"}}},
			// The route names only a, but b publishes the same current model, so
			// pin/current selection reaches it through the derived upstreams.
			{ID: "legacy-pin", Model: "budget-shared", Models: []string{"budget-shared"}, Attempts: 2, Limit: Limit{1000000, 100000},
				Route: []routepolicy.Card{{Provider: "a"}}},
			// Every upstream declares input, so the budget keeps the minimum.
			{ID: "legacy-known", Model: "budget-known", Models: []string{"budget-known"}, Attempts: 2, Limit: Limit{1000000, 100000},
				Route: []routepolicy.Card{{Provider: "a"}}},
			// budget-other exists only on b and is not the current model, so only
			// a continuation or managed target can select it.
			{ID: "legacy-bound", Model: "budget-shared", Models: []string{"budget-shared", "budget-other"}, Attempts: 2, Limit: Limit{1000000, 100000},
				Route: []routepolicy.Card{{Provider: "a"}}},
			{ID: "empty", Limit: Limit{5, 1}},
		}}
}

func TestOpenCodeLimitUsesConservativeMinimaForEverySelectableInstance(t *testing.T) {
	g, err := CompileGraph(openCodeLimitFixture())
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	cases := []struct {
		endpoint string
		limit    OpenCodeLimit
	}{
		// The inactive else/small branch participates even though the first rule
		// would win at runtime.
		{"branches", OpenCodeLimit{Context: 64000, Input: int64Ptr(48000), Output: 4096}},
		// Max mode keeps its published max range, but the client budget is still
		// the minimum across every selectable instance. The unknown input on b
		// makes the whole declaration unknown.
		{"max-route", OpenCodeLimit{Context: 128000, Input: nil, Output: 8192}},
		// Aliases share a wire model but are distinct selectable instances.
		{"aliases", OpenCodeLimit{Context: 96000, Input: int64Ptr(80000), Output: 6144}},
		// The endpoint limit bounds the leaf declaration, including input.
		{"legacy", OpenCodeLimit{Context: 50000, Input: int64Ptr(50000), Output: 4000}},
		// No candidate leaves fall back to the declared endpoint limits and
		// never invent an input limit.
		{"empty", OpenCodeLimit{Context: 5, Input: nil, Output: 1}},
	}
	for _, tc := range cases {
		got, ok := g.OpenCodeLimit(tc.endpoint)
		if !ok {
			t.Fatalf("endpoint %s missing", tc.endpoint)
		}
		if got.Context != tc.limit.Context || got.Output != tc.limit.Output || !equalInput(got.Input, tc.limit.Input) {
			t.Fatalf("%s: got %+v input=%v, want %+v input=%v", tc.endpoint, got, got.Input, tc.limit, tc.limit.Input)
		}
	}
	if _, ok := g.OpenCodeLimit("missing"); ok {
		t.Fatal("unknown endpoint must not project")
	}
}

// TestOpenCodeLimitCoversEveryLegacySelectablePairing guards the legacy
// projection: the route list is not the whole selectable set. A provider that
// publishes the current model can still be pinned or selected, and a
// non-current model in the link list can still be bound by a continuation or a
// managed target.
func TestOpenCodeLimitCoversEveryLegacySelectablePairing(t *testing.T) {
	g, err := CompileGraph(openCodeLimitFixture())
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	// The route names only a, but b publishes the current model, so ordinary
	// selection and pinning reach it through the derived upstreams.
	route, err := g.Route("legacy-pin", "b")
	if err != nil || route.ProviderID != "b" || route.ModelID != "budget-shared" {
		t.Fatalf("pin route: %+v err=%v", route, err)
	}
	// budget-other is not the current model and exists only on b. A continuation
	// or a frozen managed target can still bind it.
	bound, err := g.RouteModel("legacy-bound", "b", "budget-other")
	if err != nil || bound.ModelID != "budget-other" {
		t.Fatalf("bound route: %+v err=%v", bound, err)
	}
	target, err := g.RouteTarget("legacy-bound", "b", "budget-other")
	if err != nil || target.ProviderID != "b" || target.ModelID != "budget-other" {
		t.Fatalf("managed target: %+v err=%v", target, err)
	}
	cases := []struct {
		endpoint string
		limit    OpenCodeLimit
	}{
		// The smaller unknown-input declaration on b must lower the budget even
		// though the route never names b.
		{"legacy-pin", OpenCodeLimit{Context: 70000, Input: nil, Output: 5000}},
		// Both providers declare input; the minimum still wins.
		{"legacy-known", OpenCodeLimit{Context: 100000, Input: int64Ptr(85000), Output: 6000}},
		// The non-current model only on b lowers context and makes input unknown.
		{"legacy-bound", OpenCodeLimit{Context: 40000, Input: nil, Output: 3000}},
	}
	for _, tc := range cases {
		got, ok := g.OpenCodeLimit(tc.endpoint)
		if !ok {
			t.Fatalf("endpoint %s missing", tc.endpoint)
		}
		if got.Context != tc.limit.Context || got.Output != tc.limit.Output || !equalInput(got.Input, tc.limit.Input) {
			t.Fatalf("%s: got %+v input=%v, want %+v input=%v", tc.endpoint, got, got.Input, tc.limit, tc.limit.Input)
		}
	}
}

func equalInput(a, b *int64) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

func TestOpenCodeLimitMinRouteDeclaresOnlyKnownInput(t *testing.T) {
	g, err := CompileGraph(openCodeLimitFixture())
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	got, ok := g.OpenCodeLimit("min-route")
	if !ok || got.Context != 64000 || got.Output != 4096 || got.Input == nil || *got.Input != 48000 {
		t.Fatalf("min route: %+v input=%v", got, got.Input)
	}
	// The max decision range itself is untouched.
	advertised, ok := g.AdvertisedSpec("max-route")
	if !ok || advertised.Limit != (Limit{200000, 32000}) {
		t.Fatalf("max advertised range changed: %+v", advertised)
	}
}

func TestAggregateSpecsInputRequiresEveryDeclaration(t *testing.T) {
	declared := []InstanceLeaf{
		{Spec: InstanceSpec{Limit: Limit{100, 10}, Input: int64Ptr(90)}},
		{Spec: InstanceSpec{Limit: Limit{200, 20}, Input: int64Ptr(150)}},
	}
	for _, mode := range []routepolicy.SpecMode{routepolicy.SpecModeMin, routepolicy.SpecModeMax} {
		spec, ok := AggregateSpecs(mode, declared)
		if !ok || spec.Input == nil {
			t.Fatalf("%s declared input missing: %+v", mode, spec)
		}
	}
	minSpec, _ := AggregateSpecs(routepolicy.SpecModeMin, declared)
	if *minSpec.Input != 90 {
		t.Fatalf("min input = %d", *minSpec.Input)
	}
	maxSpec, _ := AggregateSpecs(routepolicy.SpecModeMax, declared)
	if *maxSpec.Input != 150 {
		t.Fatalf("max input = %d", *maxSpec.Input)
	}
	mixed := append(declared, InstanceLeaf{Spec: InstanceSpec{Limit: Limit{300, 30}}})
	if spec, ok := AggregateSpecs(routepolicy.SpecModeMin, mixed); !ok || spec.Input != nil {
		t.Fatalf("mixed min input should stay unknown: %+v", spec)
	}
	if spec, ok := AggregateSpecs(routepolicy.SpecModeMax, mixed); !ok || spec.Input != nil {
		t.Fatalf("mixed max input should stay unknown: %+v", spec)
	}
}
