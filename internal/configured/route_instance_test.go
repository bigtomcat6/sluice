package configured

import (
	"testing"
	"time"

	"sluice/internal/credentials"
	"sluice/internal/routepolicy"
	"sluice/internal/targetgroup"
)

func instanceFixture() GraphInput {
	allWeek := []int{1, 2, 3, 4, 5, 6, 7}
	policy := routepolicy.Policy{
		Schedules: []routepolicy.Schedule{
			{ID: "always", Name: "always", Timezone: "UTC", When: targetgroup.Condition{Weekday: allWeek}},
		},
		Groups: []routepolicy.Group{
			{ID: "child-max", Kind: routepolicy.KindFailover, SpecMode: routepolicy.SpecModeMax, Members: []routepolicy.Card{
				{Provider: "a", Model: "a-big"},
				{Provider: "b", Model: "b-model"},
			}},
			{ID: "rules", Kind: routepolicy.KindRules, SpecMode: routepolicy.SpecModeMin,
				Rules: []routepolicy.Rule{
					{ID: "r1", If: "always", Then: routepolicy.Card{Provider: "a", Model: "a-small"}},
					{ID: "r2", If: "always", Then: routepolicy.Card{Provider: "a", Model: "a-big"}},
				},
				Else: &routepolicy.Card{Provider: "b", Model: "b-model"},
			},
		},
	}
	return GraphInput{Schema4: true, DataAddr: "127.0.0.1:8787", ControlAddr: "127.0.0.1:8788", Policy: policy,
		Providers: []ProviderSpec{
			{ID: "a", Name: "a", API: "openai-compatible", BaseURL: "https://a.example.invalid/v1", Credential: credentials.Ref{Kind: credentials.KindEnv, Env: "INSTANCE_A"},
				Models: map[string]ModelSpec{
					"a-small": {WireModel: "shared-wire", Limit: Limit{64000, 4096}, Spec: &InstanceSpec{Limit: Limit{64000, 4096}}},
					"a-alias": {WireModel: "shared-wire", Limit: Limit{128000, 8192}, Spec: &InstanceSpec{Limit: Limit{128000, 8192}, Tools: true}},
					"a-big":   {WireModel: "big-wire", Limit: Limit{128000, 8192}, Spec: &InstanceSpec{Limit: Limit{128000, 8192}, Tools: true}},
				}},
			{ID: "b", Name: "b", API: "openai-compatible", BaseURL: "https://b.example.invalid/v1", Credential: credentials.Ref{Kind: credentials.KindEnv, Env: "INSTANCE_B"},
				Models: map[string]ModelSpec{
					"b-model": {WireModel: "b-wire", Limit: Limit{200000, 32000}, ImageSetting: credentials.ImageSetting(nil, &credentials.RouterInstanceSpec{Images: specBool(true)}), Spec: &InstanceSpec{Limit: Limit{200000, 32000}, Tools: true, Images: true}},
				}},
		},
		Endpoints: []EndpointSpec{
			{ID: "min-route", Model: "a-small", Models: []string{"a-small", "b-model"}, Attempts: 2, SpecMode: routepolicy.SpecModeMin,
				Route: []routepolicy.Card{{Group: "rules"}}, Limit: Limit{1, 1}},
			{ID: "max-route", Model: "a-small", Models: []string{"a-small", "b-model"}, Attempts: 2, SpecMode: routepolicy.SpecModeMax,
				Route: []routepolicy.Card{{Group: "child-max"}}, Limit: Limit{1, 1}},
			{ID: "parent-min", Model: "a-small", Models: []string{"a-small", "b-model"}, Attempts: 2, SpecMode: routepolicy.SpecModeMin,
				Route: []routepolicy.Card{{Group: "child-max"}}, Limit: Limit{1, 1}},
			{ID: "aliases", Model: "a-small", Models: []string{"a-small", "a-alias", "b-model"}, Attempts: 2, SpecMode: routepolicy.SpecModeMin,
				Route: []routepolicy.Card{{Provider: "a", Model: "a-small"}, {Provider: "a", Model: "a-alias"}, {Provider: "b", Model: "b-model"}}, Limit: Limit{1, 1}},
			{ID: "legacy", Default: "a", Model: "a-small", Models: []string{"a-small"}, Attempts: 2,
				Route: []routepolicy.Card{{Provider: "a"}}, Limit: Limit{500, 100}},
		}}
}

func compileInstanceFixture(t *testing.T) *Graph {
	t.Helper()
	g, err := CompileGraph(instanceFixture())
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	return g
}

func TestInstancePublishedLimitAggregatesAllRealLeaves(t *testing.T) {
	g := compileInstanceFixture(t)
	minRoute, ok := g.Endpoint("min-route")
	if !ok {
		t.Fatal("min-route missing")
	}
	// Static leaves include both rule branches and the else leaf. The minimum is
	// the a-small leaf, not the first evaluated branch and not a child summary.
	if minRoute.Limit != (Limit{64000, 4096}) {
		t.Fatalf("min published limit = %+v", minRoute.Limit)
	}
	maxRoute, _ := g.Endpoint("max-route")
	if maxRoute.Limit != (Limit{200000, 32000}) {
		t.Fatalf("max published limit = %+v", maxRoute.Limit)
	}
	// A min parent aggregates the max child's real leaves: the smaller leaf wins
	// even though the child summary says 200000.
	parent, _ := g.Endpoint("parent-min")
	if parent.Limit != (Limit{128000, 8192}) {
		t.Fatalf("parent min aggregate = %+v", parent.Limit)
	}
	legacy, _ := g.Endpoint("legacy")
	if legacy.Limit != (Limit{500, 100}) || legacy.SpecMode != routepolicy.SpecModeLegacy {
		t.Fatalf("legacy endpoint declaration changed: %+v", legacy)
	}
}

func TestInstanceLeavesKeepCapabilitiesSeparate(t *testing.T) {
	g := compileInstanceFixture(t)
	minLeaves, err := g.InstanceLeaves("min-route")
	if err != nil || len(minLeaves) != 3 {
		t.Fatalf("min leaves = %+v err=%v", minLeaves, err)
	}
	if minLeaves[0].Upstream != (Upstream{"a", "a-small"}) || minLeaves[0].Spec.Tools {
		t.Fatalf("first min leaf = %+v", minLeaves[0])
	}
	maxLeaves, _ := g.InstanceLeaves("max-route")
	if len(maxLeaves) != 2 || !maxLeaves[1].Spec.Images {
		t.Fatalf("max leaves = %+v", maxLeaves)
	}
	spec, ok := g.InstanceSpecFor("max-route", "b", "b-model")
	if !ok || !spec.Tools || !spec.Images || spec.Limit != (Limit{200000, 32000}) {
		t.Fatalf("instance spec = %+v ok=%v", spec, ok)
	}
	if _, ok := g.InstanceSpecFor("legacy", "a", "a-small"); ok {
		t.Fatal("legacy endpoint exposed instance resolution")
	}
}

func TestInstanceOrderDeduplicatesRealAliases(t *testing.T) {
	g := compileInstanceFixture(t)
	plan, err := g.Plan("aliases", time.Date(2026, 11, 15, 12, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	resolved, err := g.ResolveInstanceOrder("aliases", plan.Items)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if len(resolved) != 2 {
		t.Fatalf("resolved = %+v", resolved)
	}
	if resolved[0].Upstream != (Upstream{"a", "a-small"}) || resolved[0].WireModel != "shared-wire" {
		t.Fatalf("first representative = %+v", resolved[0])
	}
	if resolved[1].Upstream != (Upstream{"b", "b-model"}) || resolved[1].WireModel != "b-wire" {
		t.Fatalf("second target = %+v", resolved[1])
	}
	// The alias remains individually resolvable, but the frozen order keeps its
	// first representative so one real target cannot be sent twice.
	if route, err := g.RouteInstance("aliases", "a", "a-alias"); err != nil || route.UpstreamModel != "shared-wire" || route.Limit.Context != 128000 {
		t.Fatalf("alias route = %+v err=%v", route, err)
	}
	if _, err := g.RouteInstance("aliases", "a", "undeclared"); err == nil {
		t.Fatal("undeclared instance accepted")
	}
	if _, err := g.RouteInstance("legacy", "a", "a-small"); err == nil {
		t.Fatal("legacy endpoint accepted instance resolution")
	}
}

func TestInstancePlanKeepsFirstMatchingBranch(t *testing.T) {
	g := compileInstanceFixture(t)
	plan, err := g.Plan("min-route", time.Date(2026, 11, 15, 12, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	if len(plan.Items) != 1 || plan.Items[0].Provider != "a" || plan.Items[0].Model != "a-small" {
		t.Fatalf("expanded plan = %+v", plan.Items)
	}
	// The static declaration still aggregates leaves from branches a request
	// cannot use at this instant.
	if ep, _ := g.Endpoint("min-route"); ep.Limit.Context != 64000 {
		t.Fatalf("static aggregate moved with expansion: %+v", ep.Limit)
	}
}

func TestInstanceEndpointRejectsLegacyCard(t *testing.T) {
	in := instanceFixture()
	in.Endpoints[0].Route = []routepolicy.Card{{Provider: "a"}}
	_, err := CompileGraph(in)
	if err == nil {
		t.Fatal("legacy card accepted in an instance route")
	}
	graphErr, ok := err.(*Error)
	if !ok || graphErr.Code != "config_invalid_schema" {
		t.Fatalf("error = %v", err)
	}
}
