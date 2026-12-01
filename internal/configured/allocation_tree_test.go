package configured

import (
	"encoding/hex"
	"slices"
	"testing"

	"sluice/internal/credentials"
	"sluice/internal/routepolicy"
	"sluice/internal/targetgroup"
)

func allocationTreeInput() GraphInput {
	policy := routepolicy.Policy{
		Schedules: []routepolicy.Schedule{{
			ID: "day", Name: "Day", Timezone: "UTC",
			When: targetgroup.Condition{Time: &targetgroup.TimeCondition{Start: "09:00", End: "18:00"}},
		}},
		Groups: []routepolicy.Group{
			{ID: "ab", Name: "A then B", Kind: routepolicy.KindFailover,
				Members: []routepolicy.Card{{Provider: "a"}, {Provider: "b"}}},
			{ID: "day-ab", Name: "Day A else B", Kind: routepolicy.KindRules,
				Rules: []routepolicy.Rule{{ID: "r-day", If: "day", Then: routepolicy.Card{Provider: "a"}}},
				Else:  &routepolicy.Card{Provider: "b"}},
			{ID: "share", Name: "Share", Kind: routepolicy.KindAllocation, Mode: "balanced",
				Members: []routepolicy.Card{{Group: "day-ab"}, {Group: "ab"}, {Provider: "c"}}},
			{ID: "fill", Name: "Fill", Kind: routepolicy.KindAllocation, Mode: "sequential",
				Members: []routepolicy.Card{{Group: "ab"}, {Group: "share"}}},
		},
	}
	providers := []ProviderSpec{
		{ID: "a", Name: "A", API: "openai-compatible", BaseURL: "https://fake.invalid/a/v1",
			Credential: credentials.Ref{Kind: "env", Env: "ALLOCATION_FAKE_A"},
			Models:     map[string]ModelSpec{"chat-test": {Limit: Limit{Context: 128000, Output: 8192}}}},
		{ID: "b", Name: "B", API: "openai-compatible", BaseURL: "https://fake.invalid/b/v1",
			Credential: credentials.Ref{Kind: "env", Env: "ALLOCATION_FAKE_B"},
			Models:     map[string]ModelSpec{"chat-test": {Limit: Limit{Context: 128000, Output: 8192}}}},
		{ID: "c", Name: "C", API: "openai-compatible", BaseURL: "https://fake.invalid/c/v1",
			Credential: credentials.Ref{Kind: "env", Env: "ALLOCATION_FAKE_C"},
			Models:     map[string]ModelSpec{"chat-test": {Limit: Limit{Context: 128000, Output: 8192}}}},
		{ID: "d", Name: "D", API: "openai-compatible", BaseURL: "https://fake.invalid/d/v1",
			Credential: credentials.Ref{Kind: "env", Env: "ALLOCATION_FAKE_D"},
			Models:     map[string]ModelSpec{"chat-test": {Limit: Limit{Context: 128000, Output: 8192}}}},
	}
	endpoint := func(id string, route []routepolicy.Card) EndpointSpec {
		return EndpointSpec{
			ID: id, Models: []string{"chat-test"}, Model: "chat-test", Attempts: 2,
			Route: route, Limit: Limit{Context: 128000, Output: 8192},
		}
	}
	return GraphInput{
		Schema4: true, DataAddr: "127.0.0.1:8787", ControlAddr: "127.0.0.1:8788",
		Policy:    policy,
		Providers: providers,
		Endpoints: []EndpointSpec{
			endpoint("work", []routepolicy.Card{{Group: "share"}}),
			endpoint("legacy", []routepolicy.Card{{Group: "ab"}, {Provider: "c"}}),
		},
	}
}

func inputPolicyGroup(t *testing.T, policy *routepolicy.Policy, id string) *routepolicy.Group {
	t.Helper()
	for i := range policy.Groups {
		if policy.Groups[i].ID == id {
			return &policy.Groups[i]
		}
	}
	t.Fatalf("group %q missing", id)
	return nil
}

func inputProvider(t *testing.T, in *GraphInput, id string) *ProviderSpec {
	t.Helper()
	for i := range in.Providers {
		if in.Providers[i].ID == id {
			return &in.Providers[i]
		}
	}
	t.Fatalf("provider %q missing", id)
	return nil
}

func workAllocationFingerprint(t *testing.T, g *Graph, endpoint, group string) string {
	t.Helper()
	for _, identity := range g.AllocationRules() {
		if identity.EndpointID == endpoint && identity.GroupID == group {
			return identity.Fingerprint
		}
	}
	t.Fatalf("allocation identity %s/%s missing", endpoint, group)
	return ""
}

func assertFingerprint(t *testing.T, fingerprint string) {
	t.Helper()
	if len(fingerprint) != 64 {
		t.Fatalf("fingerprint length: got %d, want 64 (%q)", len(fingerprint), fingerprint)
	}
	if _, err := hex.DecodeString(fingerprint); err != nil {
		t.Fatalf("fingerprint is not hexadecimal: %v", err)
	}
}

// TestAllocationRuleIdentityIgnoresCosmetics pins the stable allocation rule
// identity: display names, provider limits and cache TTL do not change the
// fingerprint, while mode, member order, conditions, nested selection and
// model reachability do. Unrelated routes do not join the identity set.
func TestAllocationRuleIdentityIgnoresCosmetics(t *testing.T) {
	base, err := CompileGraph(allocationTreeInput())
	if err != nil {
		t.Fatalf("compile base: %v", err)
	}
	identities := base.AllocationRules()
	if len(identities) != 1 {
		t.Fatalf("identity set: %+v", identities)
	}
	if identities[0].EndpointID != "work" || identities[0].GroupID != "share" {
		t.Fatalf("identity: %+v", identities[0])
	}
	assertFingerprint(t, identities[0].Fingerprint)
	baseline := identities[0].Fingerprint

	cosmetic := allocationTreeInput()
	inputPolicyGroup(t, &cosmetic.Policy, "ab").Name = "A then B renamed"
	inputPolicyGroup(t, &cosmetic.Policy, "share").Name = "Share renamed"
	cosmetic.Policy.Schedules[0].Name = "Day renamed"
	inputProvider(t, &cosmetic, "a").Name = "A renamed"
	inputProvider(t, &cosmetic, "a").CacheTTLSeconds = 7200
	inputProvider(t, &cosmetic, "a").Models["chat-test"] = ModelSpec{Limit: Limit{Context: 64000, Output: 4096}}
	g, err := CompileGraph(cosmetic)
	if err != nil {
		t.Fatalf("compile cosmetic: %v", err)
	}
	if got := workAllocationFingerprint(t, g, "work", "share"); got != baseline {
		t.Fatalf("cosmetic change moved fingerprint: %q != %q", got, baseline)
	}

	unrelated := allocationTreeInput()
	unrelated.Endpoints = append(unrelated.Endpoints, EndpointSpec{
		ID: "other", Models: []string{"chat-test"}, Model: "chat-test", Attempts: 2,
		Route: []routepolicy.Card{{Provider: "d"}},
		Limit: Limit{Context: 128000, Output: 8192},
	})
	g, err = CompileGraph(unrelated)
	if err != nil {
		t.Fatalf("compile unrelated route: %v", err)
	}
	if got := workAllocationFingerprint(t, g, "work", "share"); got != baseline {
		t.Fatalf("unrelated route moved fingerprint: %q != %q", got, baseline)
	}

	for _, tc := range []struct {
		name   string
		mutate func(*testing.T, *GraphInput)
	}{
		{"mode", func(t *testing.T, in *GraphInput) {
			inputPolicyGroup(t, &in.Policy, "share").Mode = "sequential"
		}},
		{"member order", func(t *testing.T, in *GraphInput) {
			group := inputPolicyGroup(t, &in.Policy, "share")
			group.Members[0], group.Members[1] = group.Members[1], group.Members[0]
		}},
		{"schedule condition", func(t *testing.T, in *GraphInput) {
			in.Policy.Schedules[0].When.Time.Start = "08:00"
		}},
		{"nested rule target", func(t *testing.T, in *GraphInput) {
			inputPolicyGroup(t, &in.Policy, "day-ab").Rules[0].Then = routepolicy.Card{Provider: "d"}
		}},
		{"nested else target", func(t *testing.T, in *GraphInput) {
			inputPolicyGroup(t, &in.Policy, "day-ab").Else = &routepolicy.Card{Provider: "c"}
		}},
		{"nested failover order", func(t *testing.T, in *GraphInput) {
			group := inputPolicyGroup(t, &in.Policy, "ab")
			group.Members[0], group.Members[1] = group.Members[1], group.Members[0]
		}},
		{"model reachability", func(t *testing.T, in *GraphInput) {
			inputProvider(t, in, "c").Models = map[string]ModelSpec{
				"other": {Limit: Limit{Context: 128000, Output: 8192}},
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := allocationTreeInput()
			tc.mutate(t, &in)
			g, err := CompileGraph(in)
			if err != nil {
				t.Fatalf("compile %s: %v", tc.name, err)
			}
			got := workAllocationFingerprint(t, g, "work", "share")
			assertFingerprint(t, got)
			if got == baseline {
				t.Fatalf("%s did not move the fingerprint %q", tc.name, baseline)
			}
		})
	}
}

// TestLegacyPlanUnchangedWithoutAllocation pins that adding an unreferenced
// allocation group does not change the legacy plan, its sources or the next
// planned schedule change, and that node-outside routes gain no identity.
func TestLegacyPlanUnchangedWithoutAllocation(t *testing.T) {
	in, _ := routePolicyGraphInput()
	in.Policy.Groups = append(in.Policy.Groups, routepolicy.Group{
		ID: "unused-allocation", Name: "Unused", Kind: routepolicy.KindAllocation, Mode: "balanced",
		Members: []routepolicy.Card{{Provider: "opendesign2"}, {Provider: "commandcode"}},
	})
	g, err := CompileGraph(in)
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	if identities := g.AllocationRules(); len(identities) != 0 {
		t.Fatalf("node-outside route gained identities: %+v", identities)
	}

	peakAt := mustTimeAt("2026-11-05T10:00:00+08:00")
	peak, err := g.Plan("implementer", peakAt)
	if err != nil {
		t.Fatalf("peak plan: %v", err)
	}
	if !slices.Equal(peak.Providers(), []string{"opendesign2", "commandcode"}) {
		t.Fatalf("peak providers: %v", peak.Providers())
	}
	wantPeak := [][]routepolicy.Step{
		{
			{Kind: routepolicy.StepRoute, Index: 0},
			{Kind: routepolicy.StepGroup, ID: "group-1"},
			{Kind: routepolicy.StepRule, ID: "r1", Index: 0},
		},
		{{Kind: routepolicy.StepRoute, Index: 1}},
	}
	for i, want := range wantPeak {
		if !slices.Equal(peak.Items[i].Source, want) {
			t.Fatalf("peak source %d: got %+v, want %+v", i, peak.Items[i].Source, want)
		}
	}

	tree, err := g.ExecutionTree("implementer", peakAt)
	if err != nil {
		t.Fatalf("execution tree: %v", err)
	}
	if tree.HasAllocation {
		t.Fatal("node-outside route must not report an allocation scope")
	}

	offAt := mustTimeAt("2026-11-05T20:00:00+08:00")
	off, err := g.Plan("implementer", offAt)
	if err != nil {
		t.Fatalf("off-peak plan: %v", err)
	}
	if !slices.Equal(off.Providers(), []string{"commandcode"}) {
		t.Fatalf("off-peak providers: %v", off.Providers())
	}
	if len(off.Items) != 1 || !slices.Equal(off.Items[0].Source, []routepolicy.Step{
		{Kind: routepolicy.StepRoute, Index: 0},
		{Kind: routepolicy.StepGroup, ID: "group-1"},
		{Kind: routepolicy.StepElse, Index: 0},
	}) {
		t.Fatalf("off-peak source: %+v", off.Items)
	}

	change, err := g.NextPlanChange("implementer", mustTimeAt("2026-11-05T08:00:00+08:00"))
	if err != nil {
		t.Fatalf("next change: %v", err)
	}
	if change == nil || change.Change.State != "known" || change.Change.At == nil ||
		!change.Change.At.Equal(mustTimeAt("2026-11-05T09:00:00+08:00")) {
		t.Fatalf("next change: %+v", change)
	}
	if !slices.Equal(change.Next.Providers(), []string{"opendesign2", "commandcode"}) {
		t.Fatalf("next providers: %v", change.Next.Providers())
	}
	for i, want := range wantPeak {
		if !slices.Equal(change.Next.Items[i].Source, want) {
			t.Fatalf("next source %d: got %+v, want %+v", i, change.Next.Items[i].Source, want)
		}
	}
}
