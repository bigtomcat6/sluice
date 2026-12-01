package configured

import (
	"testing"
	"time"

	"sluice/internal/credentials"
	"sluice/internal/routepolicy"
	"sluice/internal/targetgroup"
)

func instanceAllocationGraphInput() GraphInput {
	provider := func(id string, limit Limit, spec InstanceSpec) ProviderSpec {
		return ProviderSpec{
			ID: id, Name: id, API: "openai-compatible", BaseURL: "https://" + id + ".example.invalid/v1",
			Credential: credentials.Ref{Kind: credentials.KindEnv, Env: "INSTANCE_ALLOCATION_" + id},
			Models: map[string]ModelSpec{
				"large": {WireModel: id + "-large", Limit: limit, Spec: &spec},
				"small": {WireModel: id + "-small", Limit: limit, Spec: &spec},
			},
		}
	}
	policy := routepolicy.Policy{Groups: []routepolicy.Group{
		{ID: "instances", Name: "Instances", Kind: routepolicy.KindAllocation, Mode: routepolicy.ModeBalanced, SpecMode: routepolicy.SpecModeMax,
			Members: []routepolicy.Card{{Provider: "p", Model: "large"}, {Provider: "q", Model: "small"}}},
		{ID: "legacy", Name: "Legacy", Kind: routepolicy.KindAllocation, Mode: routepolicy.ModeSequential,
			Members: []routepolicy.Card{{Provider: "p"}, {Provider: "q"}}},
	}}
	return GraphInput{
		Schema4: true, DataAddr: "127.0.0.1:8787", ControlAddr: "127.0.0.1:8788",
		Policy: policy,
		Providers: []ProviderSpec{
			provider("p", Limit{1000, 100}, InstanceSpec{Limit: Limit{1000, 100}, Tools: false}),
			provider("q", Limit{2000, 200}, InstanceSpec{Limit: Limit{2000, 200}, Tools: true}),
		},
		Endpoints: []EndpointSpec{
			{ID: "route", Model: "large", Models: []string{"large", "small"}, SpecMode: routepolicy.SpecModeMin, Attempts: 2,
				Route: []routepolicy.Card{{Group: "instances"}}, Limit: Limit{1000, 100}},
			{ID: "legacy-route", Model: "large", Models: []string{"large"}, Attempts: 2,
				Route: []routepolicy.Card{{Group: "legacy"}}, Limit: Limit{1000, 100}},
		},
	}
}

// TestInstanceAllocationGraphKeepsLegacyJournalSeparate proves the min/max
// allocation group is an ordinary instance leaf source: it expands into the
// plan, resolves real models and does not enter the legacy allocation journal.
func TestInstanceAllocationGraphKeepsLegacyJournalSeparate(t *testing.T) {
	g, err := CompileGraph(instanceAllocationGraphInput())
	if err != nil {
		t.Fatalf("compile graph: %v", err)
	}
	at := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	plan, err := g.Plan("route", at)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Items) != 2 || plan.Items[0].Provider != "p" || plan.Items[0].Model != "large" || plan.Items[1].Provider != "q" || plan.Items[1].Model != "small" {
		t.Fatalf("plan = %+v", plan)
	}
	order, err := g.ResolveInstanceOrder("route", plan.Items)
	if err != nil || len(order) != 2 || order[0].Route.ModelID != "large" || order[1].Route.ModelID != "small" {
		t.Fatalf("resolved order = %+v err=%v", order, err)
	}
	leaves, err := g.InstanceLeaves("route")
	if err != nil || len(leaves) != 2 || leaves[0].Upstream != (Upstream{"p", "large"}) || leaves[1].Upstream != (Upstream{"q", "small"}) {
		t.Fatalf("leaves = %+v err=%v", leaves, err)
	}
	ep, _ := g.Endpoint("route")
	if ep.Limit != (Limit{1000, 100}) {
		t.Fatalf("instance min endpoint limit = %+v", ep.Limit)
	}
	tree, err := g.ExecutionTree("route", at)
	if err != nil || len(tree.Items) != 1 || tree.Items[0].Kind != routepolicy.KindAllocation || len(tree.Items[0].Children) != 2 {
		t.Fatalf("tree = %+v err=%v", tree, err)
	}
	identities := g.AllocationRules()
	for _, identity := range identities {
		if identity.EndpointID == "route" {
			t.Fatalf("instance allocation entered the legacy journal: %+v", identities)
		}
	}
	foundLegacy := false
	for _, identity := range identities {
		if identity.EndpointID == "legacy-route" && identity.GroupID == "legacy" {
			foundLegacy = true
		}
	}
	if !foundLegacy {
		t.Fatalf("legacy allocation identity missing: %+v", identities)
	}
}

func TestInstanceAllocationGraphRejectsCrossPlaneReference(t *testing.T) {
	in := instanceAllocationGraphInput()
	in.Endpoints[1].SpecMode = routepolicy.SpecModeLegacy
	in.Endpoints[1].Route = []routepolicy.Card{{Group: "instances"}}
	_, err := CompileGraph(in)
	if err == nil {
		t.Fatal("legacy endpoint accepted an instance allocation group")
	}
	var configErr *Error
	if !asError(err, &configErr) || configErr.Code != "config_invalid_schema" {
		t.Fatalf("error = %T %v", err, err)
	}
}

func asError(err error, target **Error) bool {
	e, ok := err.(*Error)
	if ok {
		*target = e
	}
	return ok
}

func TestEndpointHasLegacyAllocationIsStaticAndInstanceAware(t *testing.T) {
	in := instanceAllocationGraphInput()
	if g, err := CompileGraph(in); err != nil {
		t.Fatal(err)
	} else if g.EndpointHasLegacyAllocation("route") {
		t.Fatal("instance allocation endpoint entered the legacy allocation plane")
	} else if !g.EndpointHasLegacyAllocation("legacy-route") {
		t.Fatal("legacy allocation endpoint was not recognized")
	}

	// A legacy allocation group on an unselected rules branch still keeps the
	// legacy cursor/short-429 boundaries.
	in = instanceAllocationGraphInput()
	schedule := routepolicy.Schedule{ID: "night", Timezone: "UTC", When: targetgroup.Condition{Weekday: []int{1}}}
	in.Policy.Schedules = []routepolicy.Schedule{schedule}
	in.Policy.Groups = []routepolicy.Group{
		{ID: "legacy", Kind: routepolicy.KindAllocation, Mode: routepolicy.ModeSequential, Members: []routepolicy.Card{{Provider: "p"}}},
		{ID: "branch", Kind: routepolicy.KindRules, Rules: []routepolicy.Rule{{ID: "r", If: "night", Then: routepolicy.Card{Group: "legacy"}}}, Else: &routepolicy.Card{Provider: "q"}},
	}
	in.Endpoints = []EndpointSpec{{ID: "branch-route", Model: "large", Models: []string{"large"}, Attempts: 2, Limit: Limit{1000, 100}, Route: []routepolicy.Card{{Group: "branch"}}}}
	g, err := CompileGraph(in)
	if err != nil {
		t.Fatal(err)
	}
	if !g.EndpointHasLegacyAllocation("branch-route") {
		t.Fatal("static inactive legacy allocation branch was missed")
	}
}
