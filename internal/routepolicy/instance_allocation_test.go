package routepolicy

import (
	"encoding/json"
	"testing"
	"time"
)

func instanceAllocationProviders() ProviderModels {
	return ProviderModels{
		"p": {"large": true, "small": true},
		"q": {"large": true, "small": true},
	}
}

func instanceAllocationGroup() Group {
	return Group{
		ID: "alloc", Name: "Instances", Kind: KindAllocation, Mode: ModeBalanced, SpecMode: SpecModeMax,
		Members: []Card{{Provider: "p", Model: "large"}, {Provider: "q", Model: "small"}},
	}
}

// TestInstanceAllocationGroupDecodeAndCompile pins the additive form: an
// allocation group with explicit spec_mode is an instance group with direct
// provider/model leaves. Absence of spec_mode keeps the exact legacy form.
func TestInstanceAllocationGroupDecodeAndCompile(t *testing.T) {
	raw := `[{"id":"alloc","name":"Instances","kind":"allocation","mode":"balanced","spec_mode":"max","members":[{"provider":"p","model":"large"},{"provider":"q","model":"small"}]}]`
	groups, err := DecodeGroups(json.RawMessage(raw), "groups")
	if err != nil {
		t.Fatalf("decode instance allocation: %v", err)
	}
	if len(groups) != 1 || groups[0].SpecMode != SpecModeMax || groups[0].Mode != ModeBalanced {
		t.Fatalf("decoded groups = %+v", groups)
	}
	c, err := Compile(Policy{Groups: groups}, instanceAllocationProviders(), ModeSave)
	if err != nil {
		t.Fatalf("compile instance allocation: %v", err)
	}
	if err := c.ValidateRouteMode("links[0].route", []Card{{Group: "alloc"}}, 2, SpecModeMin, "alias"); err != nil {
		t.Fatalf("instance route must accept allocation group: %v", err)
	}
	leaves := c.ReachableInstances([]Card{{Group: "alloc"}})
	if len(leaves) != 2 || leaves[0].Provider != "p" || leaves[0].Model != "large" || leaves[1].Provider != "q" || leaves[1].Model != "small" {
		t.Fatalf("reachable instances = %+v", leaves)
	}
	plan := c.Expand([]Card{{Group: "alloc"}}, instanceAllocationTestTime())
	if len(plan.Items) != 2 || plan.Items[0].Model != "large" || plan.Items[1].Model != "small" {
		t.Fatalf("instance allocation plan = %+v", plan)
	}
	tree := c.Execution([]Card{{Group: "alloc"}}, instanceAllocationTestTime())
	if len(tree.Items) != 1 || tree.Items[0].Kind != KindAllocation || len(tree.Items[0].Children) != 2 {
		t.Fatalf("instance allocation tree = %+v", tree)
	}
}

func instanceAllocationTestTime() time.Time {
	return time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
}

func TestInstanceAllocationRejectsGroupedAndLegacyCrossing(t *testing.T) {
	providers := instanceAllocationProviders()
	for _, tc := range []struct {
		name   string
		raw    string
		path   string
		reason string
	}{
		{"grouped member", `[{"id":"alloc","kind":"allocation","mode":"sequential","spec_mode":"min","members":[{"group":"inner"}]}]`, "groups[0].members[0]", "not allowed for this kind"},
		{"provider without model", `[{"id":"alloc","kind":"allocation","mode":"sequential","spec_mode":"min","members":[{"provider":"p"}]}]`, "groups[0].members[0]", "instance card requires a model"},
		{"literal legacy", `[{"id":"alloc","kind":"allocation","mode":"sequential","spec_mode":"legacy","members":[{"provider":"p","model":"large"}]}]`, "groups[0].spec_mode", "must be min or max"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := DecodeGroups(json.RawMessage(tc.raw), "groups")
			assertValidationError(t, err, tc.path, tc.reason)
		})
	}

	legacy := Group{ID: "legacy", Kind: KindAllocation, Mode: ModeSequential, Members: []Card{{Provider: "p"}, {Group: "inner"}}}
	inner := Group{ID: "inner", Kind: KindFailover, Members: []Card{{Provider: "p"}}}
	instance := instanceAllocationGroup()
	c, err := Compile(Policy{Groups: []Group{legacy, inner, instance}}, providers, ModeSave)
	if err != nil {
		t.Fatalf("legacy and instance allocation must coexist: %v", err)
	}
	// A legacy route cannot reference an instance allocation group.
	assertValidationError(t, c.ValidateRouteStructureMode("links[0].route", []Card{{Group: "alloc"}}, 1, SpecModeLegacy),
		"links[0].route[0]", "group and parent spec modes must share the same plane")
	// An instance route cannot reference a legacy allocation group.
	assertValidationError(t, c.ValidateRouteStructureMode("links[0].route", []Card{{Group: "legacy"}}, 1, SpecModeMin),
		"links[0].route[0]", "group and parent spec modes must share the same plane")
	// Nor may both planes appear in one static list.
	assertValidationError(t, c.ValidateRouteStructureMode("links[0].route", []Card{{Group: "legacy"}, {Group: "alloc"}}, 1, SpecModeLegacy),
		"links[0].route", "allocation and instance modes cannot share a route")

	// An instance failover/rules group may reference the instance allocation
	// group regardless of min versus max.
	outer := Group{ID: "outer", Kind: KindFailover, SpecMode: SpecModeMin, Members: []Card{{Group: "alloc"}}}
	c, err = Compile(Policy{Groups: []Group{instance, outer}}, providers, ModeSave)
	if err != nil {
		t.Fatalf("instance failover reference: %v", err)
	}
	if err := c.ValidateRouteMode("links[0].route", []Card{{Group: "outer"}}, 1, SpecModeMax, "alias"); err != nil {
		t.Fatalf("cross-mode instance reference must pass: %v", err)
	}
}
