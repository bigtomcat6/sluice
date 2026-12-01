package session

import (
	"slices"
	"testing"

	"sluice/internal/configured"
	"sluice/internal/credentials"
	"sluice/internal/routepolicy"
)

func instanceAllocationTestGraph(t *testing.T, mode string) *configured.Graph {
	t.Helper()
	policy := routepolicy.Policy{Groups: []routepolicy.Group{{
		ID: "alloc", Name: "Instances", Kind: routepolicy.KindAllocation, Mode: mode, SpecMode: routepolicy.SpecModeMin,
		Members: []routepolicy.Card{{Provider: "a", Model: "m1"}, {Provider: "b", Model: "m1"}},
	}}}
	graph, err := configured.CompileGraph(configured.GraphInput{
		Schema4: true, DataAddr: "127.0.0.1:8787", ControlAddr: "127.0.0.1:8788",
		Policy: policy,
		Providers: []configured.ProviderSpec{
			{ID: "a", Name: "a", API: "openai-compatible", BaseURL: "https://a.example.invalid/v1",
				Credential: credentials.Ref{Kind: credentials.KindEnv, Env: "ALLOCATION_A"},
				Models:     map[string]configured.ModelSpec{"m1": {Limit: configured.Limit{Context: 1000, Output: 100}}}},
			{ID: "b", Name: "b", API: "openai-compatible", BaseURL: "https://b.example.invalid/v1",
				Credential: credentials.Ref{Kind: credentials.KindEnv, Env: "ALLOCATION_B"},
				Models:     map[string]configured.ModelSpec{"m1": {Limit: configured.Limit{Context: 1000, Output: 100}}}},
		},
	})
	if err != nil {
		t.Fatalf("compile graph: %v", err)
	}
	return graph
}

func instanceAllocationTestOrder() []configured.InstanceOrderItem {
	item := func(provider string) configured.InstanceOrderItem {
		return configured.InstanceOrderItem{
			Upstream: configured.Upstream{Provider: provider, Model: "m1"},
			Item: routepolicy.PlanItem{Provider: provider, Model: "m1",
				Source: []routepolicy.Step{{Kind: routepolicy.StepGroup, ID: "alloc"}}},
		}
	}
	return []configured.InstanceOrderItem{item("a"), item("b")}
}

// TestInstanceAllocationGroupsPreserveEligibleFrozenTargets proves admission
// records the exact eligible group members for dispatcher capacity selection
// without reordering or granting capacity itself.
func TestInstanceAllocationGroupsPreserveEligibleFrozenTargets(t *testing.T) {
	graph := instanceAllocationTestGraph(t, routepolicy.ModeBalanced)
	targets := []configured.Upstream{{Provider: "a", Model: "m1"}, {Provider: "b", Model: "m1"}}
	groups := instanceAllocationGroups(graph, instanceAllocationTestOrder(), targets)
	if len(groups) != 1 || groups[0].Key != "alloc" || groups[0].Mode != routepolicy.ModeBalanced {
		t.Fatalf("groups = %+v", groups)
	}
	if !slices.Equal(groups[0].Targets, targets) {
		t.Fatalf("group targets = %+v", groups[0].Targets)
	}
	filtered := instanceAllocationGroups(graph, instanceAllocationTestOrder(), targets[1:])
	if len(filtered) != 1 || !slices.Equal(filtered[0].Targets, targets[1:]) {
		t.Fatalf("filtered groups = %+v", filtered)
	}
	direct := configured.Upstream{Provider: "direct", Model: "m1"}
	order := append(instanceAllocationTestOrder(), configured.InstanceOrderItem{Upstream: direct,
		Item: routepolicy.PlanItem{Provider: direct.Provider, Model: direct.Model,
			Source: []routepolicy.Step{{Kind: routepolicy.StepRoute, Index: 1}}}})
	plain := instanceAllocationGroups(graph, order, []configured.Upstream{direct})
	if len(plain) != 0 {
		t.Fatalf("plain target joined a group: %+v", plain)
	}
}
