package routepolicy

import (
	"fmt"
	"slices"
	"testing"

	"sluice/internal/targetgroup"
)

// allocationTestProviders returns provider IDs p00.. with the route model "m".
func allocationTestProviders(count int) ProviderModels {
	providers := make(ProviderModels, count)
	for i := 0; i < count; i++ {
		providers[fmt.Sprintf("p%02d", i)] = map[string]bool{"m": true}
	}
	return providers
}

func allocationMembers(providers ...string) []Card {
	members := make([]Card, len(providers))
	for i, provider := range providers {
		members[i] = Card{Provider: provider}
	}
	return members
}

func allocationGroup(id, mode string, members ...Card) Group {
	return Group{ID: id, Kind: KindAllocation, Mode: mode, Members: members}
}

// allocationDepthChain returns an allocation chain whose last group points at
// provider p00.
func allocationDepthChain(n int) []Group {
	groups := make([]Group, n)
	for i := range groups {
		var member Card
		if i == n-1 {
			member = Card{Provider: "p00"}
		} else {
			member = Card{Group: fmt.Sprintf("g%d", i+2)}
		}
		groups[i] = allocationGroup(fmt.Sprintf("g%d", i+1), "sequential", member)
	}
	return groups
}

// TestAllocationStructureBounds pins the allocation member, count, depth,
// cycle, duplicate and mode bounds shared with the existing group walkers.
func TestAllocationStructureBounds(t *testing.T) {
	providers := allocationTestProviders(65)

	t.Run("direct members", func(t *testing.T) {
		for _, count := range []int{1, MaxMembers} {
			members := make([]Card, count)
			for i := range members {
				members[i] = Card{Provider: fmt.Sprintf("p%02d", i)}
			}
			c := mustCompile(t, Policy{Groups: []Group{
				allocationGroup("a", "balanced", members...),
			}}, providers)
			if err := c.ValidateRoute("links[0].route",
				[]Card{{Group: "a"}}, 2, "m"); err != nil {
				t.Fatalf("%d members must pass: %v", count, err)
			}
		}

		_, err := Compile(Policy{Groups: []Group{
			allocationGroup("empty", "sequential"),
		}}, providers, ModeSave)
		assertValidationError(t, err, "groups[0].members", "must not be empty")

		_, err = Compile(Policy{Groups: []Group{
			allocationGroup("wide", "sequential",
				allocationMembers(
					"p00", "p01", "p02", "p03", "p04", "p05", "p06", "p07",
					"p08", "p09", "p10", "p11", "p12", "p13", "p14", "p15", "p16")...),
		}}, providers, ModeSave)
		assertValidationError(t, err, "groups[0].members[16]", "too many items")
	})

	t.Run("mode is required and closed", func(t *testing.T) {
		_, err := Compile(Policy{Groups: []Group{
			allocationGroup("missing", "", Card{Provider: "p00"}),
		}}, providers, ModeSave)
		assertValidationError(t, err, "groups[0].mode", "required field")

		_, err = Compile(Policy{Groups: []Group{
			allocationGroup("unknown", "mystery", Card{Provider: "p00"}),
		}}, providers, ModeSave)
		assertValidationError(t, err, "groups[0].mode", "unknown mode")
	})

	t.Run("route list size", func(t *testing.T) {
		c := mustCompile(t, Policy{}, providers)
		items := make([]Card, MaxRouteItems)
		for i := range items {
			items[i] = Card{Provider: fmt.Sprintf("p%02d", i)}
		}
		if err := c.ValidateRoute("links[0].route", items, 2, "m"); err != nil {
			t.Fatalf("%d route items must pass: %v", MaxRouteItems, err)
		}
		items = append(items, Card{Provider: fmt.Sprintf("p%02d", MaxRouteItems)})
		err := c.ValidateRoute("links[0].route", items, 2, "m")
		assertValidationError(t, err, "links[0].route[16]", "too many items")
	})

	t.Run("group and schedule counts", func(t *testing.T) {
		groups := make([]Group, MaxGroups)
		for i := range groups {
			groups[i] = allocationGroup(fmt.Sprintf("g%02d", i), "sequential", Card{Provider: "p00"})
		}
		if _, err := Compile(Policy{Groups: groups}, providers, ModeSave); err != nil {
			t.Fatalf("%d groups must pass: %v", MaxGroups, err)
		}
		groups = append(groups, allocationGroup("g64", "sequential", Card{Provider: "p00"}))
		_, err := Compile(Policy{Groups: groups}, providers, ModeSave)
		assertValidationError(t, err, "groups[64]", "too many items")

		schedules := make([]Schedule, MaxSchedules)
		for i := range schedules {
			schedules[i] = Schedule{ID: fmt.Sprintf("s%02d", i), Timezone: "UTC",
				When: targetgroup.Condition{Weekday: []int{1}}}
		}
		if _, err := Compile(Policy{Schedules: schedules}, providers, ModeSave); err != nil {
			t.Fatalf("%d schedules must pass: %v", MaxSchedules, err)
		}
		schedules = append(schedules, Schedule{ID: "s64", Timezone: "UTC",
			When: targetgroup.Condition{Weekday: []int{1}}})
		_, err = Compile(Policy{Schedules: schedules}, providers, ModeSave)
		assertValidationError(t, err, "schedules[64]", "too many items")
	})

	t.Run("depth", func(t *testing.T) {
		c := mustCompile(t, Policy{Groups: allocationDepthChain(4)}, providers)
		if err := c.ValidateRoute("links[0].route",
			[]Card{{Group: "g1"}}, 2, "m"); err != nil {
			t.Fatalf("depth 4 must pass: %v", err)
		}

		c = mustCompile(t, Policy{Groups: allocationDepthChain(5)}, providers)
		err := c.ValidateRoute("links[0].route", []Card{{Group: "g1"}}, 2, "m")
		assertValidationError(t, err, "groups[3].members[0]", "too deep")
	})

	t.Run("cycle", func(t *testing.T) {
		_, err := Compile(Policy{Groups: []Group{
			allocationGroup("a", "sequential", Card{Group: "b"}),
			allocationGroup("b", "balanced", Card{Group: "a"}),
		}}, providers, ModeSave)
		assertValidationError(t, err, "", "cycle")
	})

	t.Run("duplicate card in one list", func(t *testing.T) {
		_, err := Compile(Policy{Groups: []Group{
			allocationGroup("dup", "sequential",
				Card{Provider: "p00"}, Card{Provider: "p00"}),
		}}, providers, ModeSave)
		assertValidationError(t, err, "groups[0].members[1]", "duplicate card")
	})

	t.Run("mixed direct members nest both ways", func(t *testing.T) {
		policy := Policy{Groups: []Group{
			{ID: "fail", Kind: KindFailover,
				Members: []Card{{Provider: "p00"}, {Provider: "p01"}}},
			{ID: "rules", Kind: KindRules, Rules: []Rule{},
				Else: &Card{Provider: "p02"}},
			{ID: "leaf", Kind: KindAllocation, Mode: "balanced",
				Members: []Card{{Provider: "p03"}}},
			{ID: "outer", Kind: KindAllocation, Mode: "sequential",
				Members: []Card{{Group: "fail"}, {Group: "rules"}, {Group: "leaf"}}},
		}}
		c := mustCompile(t, policy, providers)
		if err := c.ValidateRoute("links[0].route",
			[]Card{{Group: "outer"}}, 2, "m"); err != nil {
			t.Fatalf("mixed nesting must pass: %v", err)
		}
	})
}

// TestAllocationReachableProtection pins that static reachability, model
// compatibility, reference protection and the existing rules bounds traverse
// allocation members and every nested rule branch.
func TestAllocationReachableProtection(t *testing.T) {
	schedule := Schedule{ID: "day", Timezone: "UTC",
		When: targetgroup.Condition{Weekday: []int{1}}}
	policy := Policy{
		Schedules: []Schedule{schedule},
		Groups: []Group{
			{ID: "branch", Kind: KindRules,
				Rules: []Rule{{ID: "r1", If: "day", Then: Card{Provider: "p01"}}},
				Else:  &Card{Provider: "p02"}},
			{ID: "inner", Kind: KindAllocation, Mode: "balanced",
				Members: []Card{{Provider: "p00"}, {Group: "branch"}}},
			{ID: "wrap", Kind: KindFailover, Members: []Card{{Group: "inner"}}},
			{ID: "outer", Kind: KindAllocation, Mode: "sequential",
				Members: []Card{{Group: "wrap"}, {Provider: "p03"}}},
		},
	}
	providers := ProviderModels{
		"p00": {"m": true},
		"p01": {"m": true},
		"p02": {"m": true},
		"p03": {"m": true},
	}

	t.Run("all nested providers and schedules are reachable", func(t *testing.T) {
		c := mustCompile(t, policy, providers)
		gotProviders, gotSchedules := c.Reachable([]Card{{Group: "outer"}})
		wantProviders := []string{"p00", "p01", "p02", "p03"}
		if !slices.Equal(gotProviders, wantProviders) {
			t.Fatalf("providers: got %v, want %v", gotProviders, wantProviders)
		}
		if len(gotSchedules) != 1 || gotSchedules[0] != "day" {
			t.Fatalf("schedules: %v", gotSchedules)
		}
		if err := c.ValidateRoute("links[0].route",
			[]Card{{Group: "outer"}}, 2, "m"); err != nil {
			t.Fatalf("reachable allocation route must pass: %v", err)
		}
	})

	t.Run("unmatched rule branches still check the model", func(t *testing.T) {
		incompatible := ProviderModels{
			"p00": {"m": true},
			"p01": {"m": true},
			"p02": {"other": true},
			"p03": {"m": true},
		}
		c := mustCompile(t, policy, incompatible)
		err := c.ValidateRoute("links[0].route",
			[]Card{{Group: "outer"}}, 2, "m")
		assertValidationError(t, err, "links[0].route[0]",
			"provider does not support the route model")
	})

	t.Run("references are checked through allocation", func(t *testing.T) {
		_, err := Compile(Policy{Groups: []Group{
			allocationGroup("bad-group", "sequential", Card{Group: "ghost"}),
		}}, providers, ModeSave)
		assertValidationError(t, err, "groups[0].members[0]", "unknown group")

		_, err = Compile(Policy{Groups: []Group{
			allocationGroup("bad-provider", "sequential", Card{Provider: "ghost"}),
		}}, providers, ModeSave)
		assertValidationError(t, err, "groups[0].members[0]", "unknown provider")

		if _, err := Compile(Policy{Groups: []Group{
			allocationGroup("removed-provider", "sequential", Card{Provider: "ghost"}),
		}}, providers, ModeLoad); err != nil {
			t.Fatalf("load must tolerate a removed provider: %v", err)
		}
		_, err = Compile(Policy{Groups: []Group{
			allocationGroup("removed-group", "sequential", Card{Group: "ghost"}),
		}}, providers, ModeLoad)
		assertValidationError(t, err, "groups[0].members[0]", "unknown group")
	})

	t.Run("rules bounds stay unchanged under allocation", func(t *testing.T) {
		rules := make([]Rule, MaxRules)
		for i := range rules {
			rules[i] = Rule{ID: fmt.Sprintf("r%02d", i), If: "day",
				Then: Card{Provider: fmt.Sprintf("p%02d", i)}}
		}
		policy := Policy{
			Schedules: []Schedule{schedule},
			Groups: []Group{
				{ID: "branchy", Kind: KindRules, Rules: rules,
					Else: &Card{Provider: "p32"}},
				allocationGroup("outer", "balanced", Card{Group: "branchy"}),
			},
		}
		wideProviders := allocationTestProviders(64)
		c := mustCompile(t, policy, wideProviders)
		if err := c.ValidateRoute("links[0].route",
			[]Card{{Group: "outer"}}, 2, "m"); err != nil {
			t.Fatalf("%d rules must pass: %v", MaxRules, err)
		}

		rules = append(rules, Rule{ID: "r32", If: "day", Then: Card{Provider: "p32"}})
		policy.Groups[0].Rules = rules
		_, err := Compile(policy, wideProviders, ModeSave)
		assertValidationError(t, err, "groups[0].rules[32]", "too many items")

		policy.Groups[0].Rules = rules[:MaxRules]
		policy.Groups[0].Else = nil
		_, err = Compile(policy, wideProviders, ModeSave)
		assertValidationError(t, err, "groups[0].else", "required field")
	})
}
