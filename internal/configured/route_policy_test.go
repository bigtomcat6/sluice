package configured

import (
	"slices"
	"testing"
	"time"

	"sluice/internal/credentials"
	"sluice/internal/routepolicy"
	"sluice/internal/targetgroup"
)

func routePolicyGraphInput() (GraphInput, routepolicy.Policy) {
	policy := routepolicy.Policy{
		Schedules: []routepolicy.Schedule{{
			ID: "dp-peak", Name: "DeepSeek 高峰", Timezone: "Asia/Shanghai",
			When: targetgroup.Condition{All: []targetgroup.Condition{
				{Weekday: []int{1, 2, 3, 4, 5}},
				{Any: []targetgroup.Condition{
					{Time: &targetgroup.TimeCondition{Start: "09:00", End: "12:00"}},
					{Time: &targetgroup.TimeCondition{Start: "14:00", End: "18:00"}},
				}},
			}},
		}},
		Groups: []routepolicy.Group{
			{ID: "group-1", Name: "dp高峰 - Cmd", Kind: routepolicy.KindRules,
				Rules: []routepolicy.Rule{{ID: "r1", If: "dp-peak", Then: routepolicy.Card{Provider: "opendesign2"}}},
				Else:  &routepolicy.Card{Provider: "commandcode"}},
		},
	}
	in := GraphInput{Schema4: true, DataAddr: "127.0.0.1:8787", ControlAddr: "127.0.0.1:8788",
		Policy: policy,
		Providers: []ProviderSpec{
			{ID: "opendesign2", Name: "od2", API: "openai-compatible", BaseURL: "https://fake.invalid/od2/v1", Credential: credentials.Ref{Kind: "env", Env: "ROUTE_POLICY_FAKE_1"},
				Models: map[string]ModelSpec{"deepseek-v4.1-flash": {Limit: Limit{Context: 128000, Output: 8192}}}},
			{ID: "commandcode", Name: "cmd", API: "openai-compatible", BaseURL: "https://fake.invalid/cmd/v1", Credential: credentials.Ref{Kind: "env", Env: "ROUTE_POLICY_FAKE_2"},
				Models: map[string]ModelSpec{"deepseek-v4.1-flash": {Limit: Limit{Context: 128000, Output: 8192}}}},
		},
		Endpoints: []EndpointSpec{{
			ID: "implementer", Models: []string{"deepseek-v4.1-flash"}, Model: "deepseek-v4.1-flash",
			Attempts: 2,
			Route:    []routepolicy.Card{{Group: "group-1"}, {Provider: "commandcode"}},
			Limit:    Limit{Context: 128000, Output: 8192},
		}},
	}
	return in, policy
}

func mustTimeAt(value string) time.Time {
	parsed, err := time.Parse(time.RFC3339, value)
	if err != nil {
		panic(err)
	}
	return parsed
}

func TestGraphPlanImplementer(t *testing.T) {
	in, _ := routePolicyGraphInput()
	g, err := CompileGraph(in)
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	if g.RoutePolicy() == nil {
		t.Fatal("route policy missing")
	}
	peak, err := g.Plan("implementer", mustTimeAt("2026-11-05T10:00:00+08:00"))
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	if !slices.Equal(peak.Providers(), []string{"opendesign2", "commandcode"}) {
		t.Fatalf("peak: %v", peak.Providers())
	}
	off, err := g.Plan("implementer", mustTimeAt("2026-11-05T20:00:00+08:00"))
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	if !slices.Equal(off.Providers(), []string{"commandcode"}) {
		t.Fatalf("off-peak: %v", off.Providers())
	}
	if _, err := g.Plan("ghost", mustTimeAt("2026-11-05T10:00:00+08:00")); err == nil {
		t.Fatal("unknown endpoint must fail")
	}

	change, err := g.NextPlanChange("implementer", mustTimeAt("2026-11-05T08:00:00+08:00"))
	if err != nil || change == nil || change.Change.State != "known" || change.Change.At == nil {
		t.Fatalf("next change: %+v err=%v", change, err)
	}
	if !change.Change.At.Equal(mustTimeAt("2026-11-05T09:00:00+08:00")) {
		t.Fatalf("next change at: %v", change.Change.At)
	}
}

func TestRevisionCoversRoutePolicy(t *testing.T) {
	base, _ := routePolicyGraphInput()
	g1, err := CompileGraph(base)
	if err != nil {
		t.Fatalf("compile: %v", err)
	}

	// Changing the route list changes the private revision.
	reroute, _ := routePolicyGraphInput()
	reroute.Endpoints[0].Route = []routepolicy.Card{{Provider: "commandcode"}, {Group: "group-1"}}
	g2, err := CompileGraph(reroute)
	if err != nil {
		t.Fatalf("compile reroute: %v", err)
	}
	if g1.PrivateRevision() == g2.PrivateRevision() || g1.PublicRevision() == g2.PublicRevision() {
		t.Fatal("route change did not move revisions")
	}

	// Changing the attempts value changes the private revision.
	attempts, _ := routePolicyGraphInput()
	attempts.Endpoints[0].Attempts = 4
	g3, err := CompileGraph(attempts)
	if err != nil {
		t.Fatalf("compile attempts: %v", err)
	}
	if g1.PrivateRevision() == g3.PrivateRevision() {
		t.Fatal("attempts change did not move the private revision")
	}

	// Changing the policy changes both revisions.
	policy, _ := routePolicyGraphInput()
	policy.Policy.Schedules[0].Name = "DeepSeek 高峰改名"
	g4, err := CompileGraph(policy)
	if err != nil {
		t.Fatalf("compile policy: %v", err)
	}
	if g1.PrivateRevision() == g4.PrivateRevision() || g1.PublicRevision() == g4.PublicRevision() {
		t.Fatal("policy change did not move revisions")
	}
}
