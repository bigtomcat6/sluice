package routepolicy

import (
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"

	"sluice/internal/targetgroup"
)

func instanceProviders() ProviderModels {
	return ProviderModels{
		"glm":      {"glm-5": true},
		"deepseek": {"ds-chat": true, "ds-reason": true},
		"p":        {"m1": true, "m2": true},
	}
}

func instancePolicy() Policy {
	return Policy{
		Schedules: []Schedule{{
			ID:       "always",
			Timezone: "UTC",
			When:     targetgroup.Condition{Weekday: []int{1, 2, 3, 4, 5, 6, 7}},
		}},
		Groups: []Group{
			{ID: "mixed", Kind: KindFailover, SpecMode: SpecModeMin, Members: []Card{
				{Provider: "glm", Model: "glm-5"},
				{Provider: "deepseek", Model: "ds-chat"},
				{Group: "pair"},
			}},
			{ID: "pair", Kind: KindFailover, SpecMode: SpecModeMax, Members: []Card{
				{Provider: "p", Model: "m1"},
				{Provider: "p", Model: "m2"},
			}},
			{ID: "branches", Kind: KindRules, SpecMode: SpecModeMin,
				Rules: []Rule{
					{ID: "r1", If: "always", Then: Card{Provider: "deepseek", Model: "ds-reason"}},
					{ID: "r2", If: "always", Then: Card{Provider: "p", Model: "m2"}},
				},
				Else: &Card{Provider: "p", Model: "m1"}},
		},
	}
}

func TestDecodeInstanceCardUnion(t *testing.T) {
	cards, err := DecodeCards(json.RawMessage(`[{"provider":"p","model":"m"},{"group":"g"}]`), "route")
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if cards[0] != (Card{Provider: "p", Model: "m"}) || cards[1] != (Card{Group: "g"}) {
		t.Fatalf("cards: %+v", cards)
	}
	for raw, wantPath := range map[string]string{
		`[{"model":"m"}]`:                      "route[0]",
		`[{"provider":"p","model":""}]`:        "route[0].model",
		`[{"provider":"p","model":null}]`:      "route[0].model",
		`[{"group":"g","model":"m"}]`:          "route[0].model",
		`[{"provider":"p","model":"m","x":1}]`: "route[0].x",
	} {
		_, err := DecodeCards(json.RawMessage(raw), "route")
		var ve *ValidationError
		if !errors.As(err, &ve) || ve.Path != wantPath {
			t.Fatalf("%s: %v", raw, err)
		}
	}
}

func TestDecodeGroupMode(t *testing.T) {
	groups, err := DecodeGroups(json.RawMessage(`[
		{"id":"min","kind":"failover","spec_mode":"min","members":[{"provider":"p","model":"m1"}]},
		{"id":"legacy","kind":"failover","members":[{"provider":"p"}]}
	]`), "groups")
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if groups[0].SpecMode != SpecModeMin || groups[1].SpecMode != SpecModeLegacy {
		t.Fatalf("modes: %+v", groups)
	}
	for raw, wantPath := range map[string]string{
		`[{"id":"g","kind":"failover","spec_mode":"legacy","members":[{"provider":"p"}]}]`: "groups[0].spec_mode",
		`[{"id":"g","kind":"failover","spec_mode":null,"members":[{"provider":"p"}]}]`:     "groups[0].spec_mode",
		`[{"id":"g","kind":"failover","spec_mode":"","members":[{"provider":"p"}]}]`:       "groups[0].spec_mode",
	} {
		_, err := DecodeGroups(json.RawMessage(raw), "groups")
		var ve *ValidationError
		if !errors.As(err, &ve) || ve.Path != wantPath {
			t.Fatalf("%s: %v", raw, err)
		}
	}
}

func TestCompileInstanceModeCoherence(t *testing.T) {
	cases := []struct {
		name   string
		group  Group
		path   string
		reason string
	}{
		{"legacy card in instance group", Group{ID: "g", Kind: KindFailover, SpecMode: SpecModeMin,
			Members: []Card{{Provider: "p"}}}, "groups[0].members[0]", "instance card requires a model"},
		{"instance card in legacy group", Group{ID: "g", Kind: KindFailover,
			Members: []Card{{Provider: "p", Model: "m1"}}}, "groups[0].members[0]", "instance card requires min or max mode"},
		{"legacy child in instance group", Group{ID: "g", Kind: KindFailover, SpecMode: SpecModeMin,
			Members: []Card{{Group: "child"}}}, "groups[0].members[0]", "group and parent spec modes must share the same plane"},
		{"instance child in legacy group", Group{ID: "g", Kind: KindFailover,
			Members: []Card{{Group: "child"}}}, "groups[0].members[0]", "group and parent spec modes must share the same plane"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			policy := Policy{Groups: []Group{
				tc.group,
				{ID: "child", Kind: KindFailover, Members: []Card{{Provider: "p"}}},
			}}
			if tc.name == "legacy child in instance group" {
				policy.Groups[1].SpecMode = SpecModeLegacy
			}
			if tc.name == "instance child in legacy group" {
				policy.Groups[1].SpecMode = SpecModeMin
				policy.Groups[1].Members = []Card{{Provider: "p", Model: "m1"}}
			}
			_, err := Compile(policy, instanceProviders(), ModeSave)
			assertValidationError(t, err, tc.path, tc.reason)
		})
	}

	// A min parent may aggregate a max child: only the plane must match.
	policy := instancePolicy()
	if _, err := Compile(policy, instanceProviders(), ModeSave); err != nil {
		t.Fatalf("mixed min/max nesting: %v", err)
	}
}

func TestCompileInstanceUnknownModel(t *testing.T) {
	_, err := Compile(Policy{Groups: []Group{
		{ID: "g", Kind: KindFailover, SpecMode: SpecModeMin,
			Members: []Card{{Provider: "p", Model: "missing"}}},
	}}, instanceProviders(), ModeSave)
	assertValidationError(t, err, "groups[0].members[0]", "unknown model")

	c, err := Compile(Policy{Groups: []Group{
		{ID: "g", Kind: KindFailover, SpecMode: SpecModeMin,
			Members: []Card{{Provider: "removed", Model: "m1"}}},
	}}, instanceProviders(), ModeLoad)
	if err != nil {
		t.Fatalf("load must tolerate a removed instance: %v", err)
	}
	if err := c.ValidateRouteStructureMode("links[0].route",
		[]Card{{Provider: "removed", Model: "m1"}}, 2, SpecModeMin); err != nil {
		t.Fatalf("load structure must tolerate a removed instance: %v", err)
	}
}

func TestExpandInstanceOrderAndDedupe(t *testing.T) {
	c := mustCompile(t, instancePolicy(), instanceProviders())
	at := time.Date(2026, 11, 5, 10, 0, 0, 0, time.UTC)
	route := []Card{
		{Group: "mixed"},
		{Provider: "p", Model: "m1"},
		{Provider: "p", Model: "m2"},
		{Provider: "glm", Model: "glm-5"},
	}
	plan := c.Expand(route, at)
	want := []PlanItem{
		{Provider: "glm", Model: "glm-5"},
		{Provider: "deepseek", Model: "ds-chat"},
		{Provider: "p", Model: "m1"},
		{Provider: "p", Model: "m2"},
	}
	if len(plan.Items) != len(want) {
		t.Fatalf("items: %+v", plan.Items)
	}
	for i, item := range plan.Items {
		if item.Provider != want[i].Provider || item.Model != want[i].Model {
			t.Fatalf("item %d: %+v, want %+v", i, item, want[i])
		}
	}
	if !slices.Equal(plan.Providers(), []string{"glm", "deepseek", "p", "p"}) {
		t.Fatalf("providers: %v", plan.Providers())
	}
	if !slices.Equal(plan.TargetKeys(), []string{"glm\x00glm-5", "deepseek\x00ds-chat", "p\x00m1", "p\x00m2"}) {
		t.Fatalf("target keys: %q", plan.TargetKeys())
	}

	nested, err := c.ExpandGroup("pair", at)
	if err != nil {
		t.Fatalf("expand group: %v", err)
	}
	if len(nested.Items) != 2 || nested.Items[0].Model != "m1" || nested.Items[1].Model != "m2" {
		t.Fatalf("nested: %+v", nested.Items)
	}
}

func TestExpandRulesFirstMatchOnly(t *testing.T) {
	c := mustCompile(t, instancePolicy(), instanceProviders())
	at := time.Date(2026, 11, 5, 10, 0, 0, 0, time.UTC)
	plan := c.Expand([]Card{{Group: "branches"}}, at)
	if len(plan.Items) != 1 || plan.Items[0].Provider != "deepseek" || plan.Items[0].Model != "ds-reason" {
		t.Fatalf("first matching branch must decide: %+v", plan.Items)
	}

	static := c.ReachableInstances([]Card{{Group: "branches"}})
	want := []string{"deepseek\x00ds-reason", "p\x00m2", "p\x00m1"}
	var keys []string
	for _, item := range static {
		keys = append(keys, item.TargetKey())
	}
	if !slices.Equal(keys, want) {
		t.Fatalf("static declaration: %q", keys)
	}
}

func TestExpandRulesElseBranch(t *testing.T) {
	policy := Policy{
		Schedules: []Schedule{{
			ID:       "day",
			Timezone: "UTC",
			When:     targetgroup.Condition{Time: &targetgroup.TimeCondition{Start: "09:00", End: "17:00"}},
		}},
		Groups: []Group{
			{ID: "pick", Kind: KindRules, SpecMode: SpecModeMin,
				Rules: []Rule{{ID: "r1", If: "day", Then: Card{Provider: "p", Model: "m1"}}},
				Else:  &Card{Provider: "p", Model: "m2"}},
		},
	}
	c := mustCompile(t, policy, instanceProviders())
	night := c.Expand([]Card{{Group: "pick"}}, time.Date(2026, 11, 5, 20, 0, 0, 0, time.UTC))
	if len(night.Items) != 1 || night.Items[0].Model != "m2" {
		t.Fatalf("else branch: %+v", night.Items)
	}
	day := c.Expand([]Card{{Group: "pick"}}, time.Date(2026, 11, 5, 10, 0, 0, 0, time.UTC))
	if len(day.Items) != 1 || day.Items[0].Model != "m1" {
		t.Fatalf("matching branch: %+v", day.Items)
	}
}

func TestCompileInstanceMemberLimit(t *testing.T) {
	members := make([]Card, MaxMembers+1)
	for i := range members {
		members[i] = Card{Provider: "p", Model: "m1"}
	}
	_, err := Compile(Policy{Groups: []Group{
		{ID: "wide", Kind: KindFailover, SpecMode: SpecModeMin, Members: members},
	}}, instanceProviders(), ModeSave)
	assertValidationError(t, err, "groups[0].members[16]", "too many items")
}

func TestExpandLegacyItemsKeepProviderOnly(t *testing.T) {
	p, providers := implementerPolicy()
	c := mustCompile(t, p, providers)
	plan := c.Expand([]Card{{Provider: "commandcode"}, {Provider: "commandcode"}},
		mustTime(t, "2026-11-05T10:00:00+08:00"))
	if len(plan.Items) != 1 || plan.Items[0].Model != "" || plan.Items[0].TargetKey() != "commandcode" {
		t.Fatalf("legacy item: %+v", plan.Items)
	}
}

func TestValidateRouteModeInstance(t *testing.T) {
	c := mustCompile(t, instancePolicy(), instanceProviders())
	// Heterogeneous instances need no shared public model.
	if err := c.ValidateRouteMode("links[0].route",
		[]Card{{Provider: "glm", Model: "glm-5"}, {Provider: "deepseek", Model: "ds-reason"}},
		2, SpecModeMax, "glm-5"); err != nil {
		t.Fatalf("instance route: %v", err)
	}
	err := c.ValidateRouteMode("links[0].route",
		[]Card{{Provider: "p"}}, 2, SpecModeMin, "")
	assertValidationError(t, err, "links[0].route[0]", "instance card requires a model")
	err = c.ValidateRouteMode("links[0].route",
		[]Card{{Provider: "p", Model: "m1"}}, 2, SpecModeLegacy, "m1")
	assertValidationError(t, err, "links[0].route[0]", "instance card requires min or max mode")
	err = c.ValidateRouteMode("links[0].route",
		[]Card{{Provider: "p", Model: "missing"}}, 2, SpecModeMin, "")
	assertValidationError(t, err, "links[0].route[0]", "unknown model")
	err = c.ValidateRouteMode("links[0].route",
		[]Card{{Provider: "p", Model: "m1"}}, 2, SpecMode("weighted"), "")
	assertValidationError(t, err, "links[0].route", "spec_mode must be min or max")

	// The legacy route keeps the shared-model check.
	err = c.ValidateRoute("links[0].route",
		[]Card{{Provider: "glm", Model: "glm-5"}}, 2, "glm-5")
	assertValidationError(t, err, "links[0].route[0]", "instance card requires min or max mode")
	err = c.ValidateRoute("links[0].route",
		[]Card{{Provider: "deepseek"}}, 2, "glm-5")
	assertValidationError(t, err, "links[0].route[0]", "provider does not support the route model")
}

func TestCompileDuplicateInstanceCard(t *testing.T) {
	_, err := Compile(Policy{Groups: []Group{
		{ID: "g", Kind: KindFailover, SpecMode: SpecModeMin,
			Members: []Card{{Provider: "p", Model: "m1"}, {Provider: "p", Model: "m1"}}},
	}}, instanceProviders(), ModeSave)
	assertValidationError(t, err, "groups[0].members[1]", "duplicate card")

	c := mustCompile(t, instancePolicy(), instanceProviders())
	err = c.ValidateRouteStructureMode("links[0].route",
		[]Card{{Provider: "p", Model: "m1"}, {Provider: "p", Model: "m1"}}, 2, SpecModeMin)
	assertValidationError(t, err, "links[0].route[1]", "duplicate card")
	if err := c.ValidateRouteStructureMode("links[0].route",
		[]Card{{Provider: "p", Model: "m1"}, {Provider: "p", Model: "m2"}}, 2, SpecModeMin); err != nil {
		t.Fatalf("two models of one provider must be distinct cards: %v", err)
	}
}

func TestNextPlanChangeDetectsInstanceSwap(t *testing.T) {
	policy := Policy{
		Schedules: []Schedule{{
			ID:       "day",
			Timezone: "UTC",
			When:     targetgroup.Condition{Time: &targetgroup.TimeCondition{Start: "09:00", End: "17:00"}},
		}},
		Groups: []Group{
			{ID: "pick", Kind: KindRules, SpecMode: SpecModeMin,
				Rules: []Rule{{ID: "r1", If: "day", Then: Card{Provider: "p", Model: "m1"}}},
				Else:  &Card{Provider: "p", Model: "m2"}},
		},
	}
	c := mustCompile(t, policy, instanceProviders())
	items := []Card{{Group: "pick"}}
	after := time.Date(2026, 11, 5, 8, 0, 0, 0, time.UTC)
	change := c.NextPlanChange(items, after)
	if change == nil || change.Change.State != targetgroup.NextChangeKnown {
		t.Fatalf("change: %+v", change)
	}
	if len(change.Next.Items) != 1 || change.Next.Items[0].Model != "m1" {
		t.Fatalf("next plan: %+v", change.Next.Items)
	}
}
