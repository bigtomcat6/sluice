package routepolicy

import (
	"errors"
	"fmt"
	"testing"

	"sluice/internal/targetgroup"
)

// implementerPolicy returns the schedules and groups of the design spec §3.1.
// Every provider supports deepseek-v4.1-flash; glm-only supports only glm-5.
func implementerPolicy() (Policy, ProviderModels) {
	policy := Policy{
		Schedules: []Schedule{{
			ID:       "dp-peak",
			Name:     "DeepSeek 高峰",
			Timezone: "Asia/Shanghai",
			When: targetgroup.Condition{All: []targetgroup.Condition{
				{Weekday: []int{1, 2, 3, 4, 5}},
				{Any: []targetgroup.Condition{
					{Time: &targetgroup.TimeCondition{Start: "09:00", End: "12:00"}},
					{Time: &targetgroup.TimeCondition{Start: "14:00", End: "18:00"}},
				}},
			}},
		}},
		Groups: []Group{
			{ID: "group-1", Name: "dp高峰 - Cmd", Kind: KindRules,
				Rules: []Rule{{ID: "r1", If: "dp-peak", Then: Card{Provider: "opendesign2"}}},
				Else:  &Card{Provider: "commandcode"}},
			{ID: "od-pair", Name: "两个 Open Design", Kind: KindFailover,
				Members: []Card{{Provider: "opendesign"}, {Provider: "opendesign2"}}},
		},
	}
	providers := ProviderModels{
		"opendesign":  {"deepseek-v4.1-flash": true},
		"opendesign2": {"deepseek-v4.1-flash": true},
		"commandcode": {"deepseek-v4.1-flash": true},
		"opencode-go": {"deepseek-v4.1-flash": true},
		"glm-only":    {"glm-5": true},
	}
	return policy, providers
}

func mustCompile(t *testing.T, p Policy, providers ProviderModels) *Compiled {
	t.Helper()
	c, err := Compile(p, providers, ModeSave)
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	return c
}

func assertValidationError(t *testing.T, err error, wantPath, wantReason string) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected error with path %q reason %q, got nil", wantPath, wantReason)
	}
	var ve *ValidationError
	if !errors.As(err, &ve) {
		t.Fatalf("expected *ValidationError, got %T: %v", err, err)
	}
	if wantPath != "" && ve.Path != wantPath {
		t.Fatalf("path: got %q, want %q", ve.Path, wantPath)
	}
	if wantReason != "" && ve.Reason != wantReason {
		t.Fatalf("reason: got %q, want %q", ve.Reason, wantReason)
	}
}

func TestCompileLimits(t *testing.T) {
	policy, providers := implementerPolicy()

	groups := make([]Group, MaxGroups+1)
	for i := range groups {
		groups[i] = Group{ID: fmt.Sprintf("g%d", i), Kind: KindFailover,
			Members: []Card{{Provider: "commandcode"}}}
	}
	_, err := Compile(Policy{Groups: groups}, providers, ModeSave)
	assertValidationError(t, err, "groups[64]", "too many items")

	schedules := make([]Schedule, MaxSchedules+1)
	for i := range schedules {
		schedules[i] = Schedule{ID: fmt.Sprintf("s%d", i), Timezone: "Asia/Shanghai",
			When: targetgroup.Condition{Weekday: []int{1}}}
	}
	_, err = Compile(Policy{Schedules: schedules}, providers, ModeSave)
	assertValidationError(t, err, "schedules[64]", "too many items")

	members := make([]Card, MaxMembers+1)
	for i := range members {
		members[i] = Card{Provider: "commandcode"}
	}
	_, err = Compile(Policy{Groups: []Group{
		{ID: "wide", Kind: KindFailover, Members: members},
	}}, providers, ModeSave)
	assertValidationError(t, err, "groups[0].members[16]", "too many items")

	rules := make([]Rule, MaxRules+1)
	for i := range rules {
		rules[i] = Rule{ID: fmt.Sprintf("r%d", i), If: "dp-peak", Then: Card{Provider: "opendesign2"}}
	}
	_, err = Compile(Policy{
		Schedules: policy.Schedules,
		Groups: []Group{{ID: "branchy", Kind: KindRules, Rules: rules,
			Else: &Card{Provider: "commandcode"}}},
	}, providers, ModeSave)
	assertValidationError(t, err, "groups[0].rules[32]", "too many items")
}

func TestCompileRejectsCycle(t *testing.T) {
	_, providers := implementerPolicy()
	_, err := Compile(Policy{Groups: []Group{
		{ID: "a", Kind: KindFailover, Members: []Card{{Group: "b"}}},
		{ID: "b", Kind: KindFailover, Members: []Card{{Group: "a"}}},
	}}, providers, ModeSave)
	assertValidationError(t, err, "", "cycle")
}

func depthChain(n int) []Group {
	groups := make([]Group, n)
	for i := range groups {
		id := fmt.Sprintf("g%d", i+1)
		var member Card
		if i == n-1 {
			member = Card{Provider: "commandcode"}
		} else {
			member = Card{Group: fmt.Sprintf("g%d", i+2)}
		}
		groups[i] = Group{ID: id, Kind: KindFailover, Members: []Card{member}}
	}
	return groups
}

func TestCompileDepth(t *testing.T) {
	_, providers := implementerPolicy()
	c := mustCompile(t, Policy{Groups: depthChain(4)}, providers)
	if err := c.ValidateRoute("links[0].route", []Card{{Group: "g1"}}, 2, "deepseek-v4.1-flash"); err != nil {
		t.Fatalf("depth 4 must pass: %v", err)
	}

	c = mustCompile(t, Policy{Groups: depthChain(5)}, providers)
	err := c.ValidateRoute("links[0].route", []Card{{Group: "g1"}}, 2, "deepseek-v4.1-flash")
	assertValidationError(t, err, "", "too deep")
}

func TestCompileDuplicateCard(t *testing.T) {
	_, providers := implementerPolicy()

	_, err := Compile(Policy{Groups: []Group{
		{ID: "m1", Kind: KindFailover,
			Members: []Card{{Provider: "commandcode"}, {Provider: "commandcode"}}},
	}}, providers, ModeSave)
	assertValidationError(t, err, "groups[0].members[1]", "duplicate card")

	_, err = Compile(Policy{
		Schedules: []Schedule{{ID: "dp-peak", Timezone: "Asia/Shanghai",
			When: targetgroup.Condition{Weekday: []int{1}}}},
		Groups: []Group{{ID: "m2", Kind: KindRules,
			Rules: []Rule{{ID: "r1", If: "dp-peak", Then: Card{Provider: "commandcode"}}},
			Else:  &Card{Provider: "commandcode"}},
		},
	}, providers, ModeSave)
	assertValidationError(t, err, "groups[0].else", "duplicate card")

	pI, pmI := implementerPolicy()
	c := mustCompile(t, pI, pmI)
	err = c.ValidateRoute("links[0].route",
		[]Card{{Provider: "commandcode"}, {Provider: "commandcode"}}, 2, "deepseek-v4.1-flash")
	assertValidationError(t, err, "links[0].route[1]", "duplicate card")

	// Cross-level duplicates are allowed: group-1's else is commandcode and the
	// list repeats commandcode right after the group.
	if err := c.ValidateRoute("links[0].route",
		[]Card{{Group: "group-1"}, {Provider: "commandcode"}}, 2, "deepseek-v4.1-flash"); err != nil {
		t.Fatalf("cross-level duplicate must pass: %v", err)
	}
}

func TestCompileUnknownRefs(t *testing.T) {
	_, providers := implementerPolicy()

	_, err := Compile(Policy{Groups: []Group{
		{ID: "u1", Kind: KindFailover, Members: []Card{{Provider: "ghost"}}},
	}}, providers, ModeSave)
	assertValidationError(t, err, "groups[0].members[0]", "unknown provider")

	_, err = Compile(Policy{Groups: []Group{
		{ID: "u2", Kind: KindFailover, Members: []Card{{Group: "ghost"}}},
	}}, providers, ModeSave)
	assertValidationError(t, err, "groups[0].members[0]", "unknown group")

	_, err = Compile(Policy{Groups: []Group{
		{ID: "u3", Kind: KindRules,
			Rules: []Rule{{ID: "r1", If: "ghost", Then: Card{Provider: "commandcode"}}},
			Else:  &Card{Provider: "commandcode"}},
	}}, providers, ModeSave)
	assertValidationError(t, err, "groups[0].rules[0].if", "unknown schedule")
}

func TestCompileLoadToleratesMissingProviderInGroups(t *testing.T) {
	_, providers := implementerPolicy()
	policy := Policy{Groups: []Group{
		{ID: "missing-member", Kind: KindFailover,
			Members: []Card{{Provider: "removed"}, {Provider: "commandcode"}}},
		{ID: "missing-branch", Kind: KindRules,
			Rules: []Rule{{ID: "r1", If: "dp-peak", Then: Card{Provider: "removed"}}},
			Else:  &Card{Provider: "commandcode"}},
	}}
	policy.Schedules = []Schedule{{ID: "dp-peak", Timezone: "Asia/Shanghai",
		When: targetgroup.Condition{Weekday: []int{1}}}}

	c, err := Compile(policy, providers, ModeLoad)
	if err != nil {
		t.Fatalf("load mode must tolerate a removed provider: %v", err)
	}
	if err := c.ValidateRouteStructure("links[0].route",
		[]Card{{Group: "missing-member"}, {Provider: "removed"}}, 2); err != nil {
		t.Fatalf("load structure must tolerate removed providers: %v", err)
	}

	// Missing group and schedule references remain structural errors.
	_, err = Compile(Policy{Groups: []Group{
		{ID: "bad-group", Kind: KindFailover, Members: []Card{{Group: "ghost"}}},
	}}, providers, ModeLoad)
	assertValidationError(t, err, "groups[0].members[0]", "unknown group")

	_, err = Compile(Policy{Groups: []Group{
		{ID: "bad-schedule", Kind: KindRules,
			Rules: []Rule{{ID: "r1", If: "ghost", Then: Card{Provider: "removed"}}},
			Else:  &Card{Provider: "commandcode"}},
	}}, providers, ModeLoad)
	assertValidationError(t, err, "groups[0].rules[0].if", "unknown schedule")
}

func TestValidateRouteStructureKeepsSaveChecks(t *testing.T) {
	pI, pmI := implementerPolicy()
	c := mustCompile(t, pI, pmI)

	_, err := Compile(Policy{Groups: []Group{
		{ID: "u1", Kind: KindFailover, Members: []Card{{Provider: "ghost"}}},
	}}, pmI, ModeSave)
	assertValidationError(t, err, "groups[0].members[0]", "unknown provider")

	err = c.ValidateRouteStructure("links[0].route",
		[]Card{{Provider: "ghost"}}, 2)
	if err != nil {
		t.Fatalf("load structure tolerated a provider reference: %v", err)
	}
	err = c.ValidateRoute("links[0].route",
		[]Card{{Provider: "ghost"}}, 2, "deepseek-v4.1-flash")
	assertValidationError(t, err, "links[0].route[0]", "unknown provider")
}

func TestValidateRouteModelCompatAllBranches(t *testing.T) {
	policy, providers := implementerPolicy()
	policy.Groups[0].Else = &Card{Provider: "glm-only"}
	c := mustCompile(t, policy, providers)
	err := c.ValidateRoute("links[0].route", []Card{{Group: "group-1"}}, 2, "deepseek-v4.1-flash")
	assertValidationError(t, err, "links[0].route[0]", "provider does not support the route model")
}

func TestValidateRouteAttempts(t *testing.T) {
	pI, pmI := implementerPolicy()
	c := mustCompile(t, pI, pmI)
	err := c.ValidateRoute("links[0].route", nil, 0, "deepseek-v4.1-flash")
	assertValidationError(t, err, "links[0].route", "attempts out of range")
	err = c.ValidateRoute("links[0].route", nil, 5, "deepseek-v4.1-flash")
	assertValidationError(t, err, "links[0].route", "attempts out of range")
	err = c.ValidateRoute("links[0].route", nil, -2, "deepseek-v4.1-flash")
	assertValidationError(t, err, "links[0].route", "attempts out of range")
	if err := c.ValidateRoute("links[0].route", nil, 2, "deepseek-v4.1-flash"); err != nil {
		t.Fatalf("empty list with attempts=2 must pass: %v", err)
	}
	if err := c.ValidateRoute("links[0].route", nil, UnlimitedAttempts, "deepseek-v4.1-flash"); err != nil {
		t.Fatalf("empty list with attempts=-1 must pass: %v", err)
	}
	if err := c.ValidateRouteStructureMode("links[0].route", nil, UnlimitedAttempts, SpecModeLegacy); err != nil {
		t.Fatalf("load structure with attempts=-1 must pass: %v", err)
	}
}

func TestValidAttempts(t *testing.T) {
	for _, attempts := range []int{UnlimitedAttempts, MinAttempts, DefaultAttempts, MaxAttempts} {
		if !ValidAttempts(attempts) {
			t.Fatalf("attempts %d must be valid", attempts)
		}
	}
	for _, attempts := range []int{-3, -2, 0, MaxAttempts + 1, 100} {
		if ValidAttempts(attempts) {
			t.Fatalf("attempts %d must be invalid", attempts)
		}
	}
}

func TestCompileLoadModeToleratesBrokenSchedule(t *testing.T) {
	policy, providers := implementerPolicy()
	policy.Schedules[0].Timezone = "Mars/Phobos"

	_, err := Compile(policy, providers, ModeSave)
	assertValidationError(t, err, "schedules[0].timezone", "invalid IANA timezone")

	c, err := Compile(policy, providers, ModeLoad)
	if err != nil {
		t.Fatalf("load mode must tolerate broken schedule: %v", err)
	}
	broken := c.BrokenSchedules()
	if len(broken) != 1 || broken[0] != "dp-peak" {
		t.Fatalf("broken schedules: %v", broken)
	}
}

func TestReachableIncludesAllBranches(t *testing.T) {
	pI, pmI := implementerPolicy()
	c := mustCompile(t, pI, pmI)
	providers, schedules := c.Reachable([]Card{{Group: "group-1"}, {Group: "od-pair"}})
	want := []string{"opendesign2", "commandcode", "opendesign"}
	if len(providers) != len(want) {
		t.Fatalf("providers: got %v, want %v", providers, want)
	}
	for i := range want {
		if providers[i] != want[i] {
			t.Fatalf("providers: got %v, want %v", providers, want)
		}
	}
	if len(schedules) != 1 || schedules[0] != "dp-peak" {
		t.Fatalf("schedules: %v", schedules)
	}
}
