package routepolicy

import (
	"slices"
	"testing"
	"time"

	"sluice/internal/targetgroup"
)

func executionProviders() ProviderModels {
	return ProviderModels{
		"a": {"m": true},
		"b": {"m": true},
		"c": {"m": true},
	}
}

func executionTime(hour int) time.Time {
	return time.Date(2026, 11, 12, hour, 0, 0, 0, time.UTC)
}

// TestAllocationExecutionKeepsDirectMembers pins the allocation boundary: a
// balanced group has exactly its two direct members, while the failover
// member's second provider stays an internal backup instead of becoming a
// third scored entry.
func TestAllocationExecutionKeepsDirectMembers(t *testing.T) {
	c := mustCompile(t, Policy{Groups: []Group{
		{ID: "ab", Name: "A then B", Kind: KindFailover,
			Members: []Card{{Provider: "a"}, {Provider: "b"}}},
		allocationGroup("bal", "balanced", Card{Group: "ab"}, Card{Provider: "c"}),
	}}, executionProviders())

	at := executionTime(10)
	tree := c.Execution([]Card{{Group: "bal"}}, at)
	if !tree.HasAllocation {
		t.Fatal("allocation must be reported from the static route structure")
	}
	if !tree.EvaluatedAt.Equal(at) {
		t.Fatalf("evaluated at: got %v, want %v", tree.EvaluatedAt, at)
	}
	if len(tree.Items) != 1 {
		t.Fatalf("route items: got %d, want 1", len(tree.Items))
	}

	root := tree.Items[0]
	if root.Kind != KindAllocation || root.GroupID != "bal" || root.Mode != "balanced" {
		t.Fatalf("root: %+v", root)
	}
	if !slices.Equal(root.Source, []Step{{Kind: StepRoute, Index: 0}, {Kind: StepGroup, ID: "bal"}}) {
		t.Fatalf("root source: %+v", root.Source)
	}
	if len(root.Children) != 2 {
		t.Fatalf("direct members: got %d, want 2", len(root.Children))
	}
	backup := root.Children[0]
	if backup.Kind != KindFailover || backup.GroupID != "ab" {
		t.Fatalf("first direct member: %+v", backup)
	}
	if len(backup.Children) != 2 {
		t.Fatalf("internal backups: got %d, want 2", len(backup.Children))
	}
	for i, provider := range []string{"a", "b"} {
		node := backup.Children[i]
		if node.Kind != ExecutionKindProvider || node.GroupID != "" ||
			node.Card.Provider != provider {
			t.Fatalf("backup %d: %+v", i, node)
		}
		if node.Source[len(node.Source)-1] != (Step{Kind: StepMember, Index: i}) {
			t.Fatalf("backup %d source: %+v", i, node.Source)
		}
	}
	direct := root.Children[1]
	if direct.Kind != ExecutionKindProvider || direct.Card.Provider != "c" {
		t.Fatalf("second direct member: %+v", direct)
	}
	if direct.Source[len(direct.Source)-1] != (Step{Kind: StepMember, Index: 1}) {
		t.Fatalf("second direct member source: %+v", direct.Source)
	}

	keys := map[string]struct{}{}
	var visit func(ExecutionNode)
	visit = func(node ExecutionNode) {
		if node.Key == "" {
			t.Fatal("node key must not be empty")
		}
		if _, duplicate := keys[node.Key]; duplicate {
			t.Fatalf("duplicate node key %q", node.Key)
		}
		keys[node.Key] = struct{}{}
		for _, child := range node.Children {
			visit(child)
		}
	}
	visit(root)
}

// TestAllocationFrozenRuleBranch pins that a tree freezes the rule branch it
// evaluated: advancing the clock leaves the returned tree on A, a new
// execution follows the night branch to B, and an unavailable schedule keeps
// its reason and falls through to the else branch.
func TestAllocationFrozenRuleBranch(t *testing.T) {
	schedule := Schedule{ID: "day", Name: "Day", Timezone: "UTC",
		When: targetgroup.Condition{Time: &targetgroup.TimeCondition{Start: "09:00", End: "18:00"}}}
	policy := Policy{
		Schedules: []Schedule{schedule},
		Groups: []Group{
			{ID: "branch", Name: "Day A else B", Kind: KindRules,
				Rules: []Rule{{ID: "day-a", If: "day", Then: Card{Provider: "a"}}},
				Else:  &Card{Provider: "b"}},
			allocationGroup("share", "balanced", Card{Group: "branch"}, Card{Provider: "c"}),
		},
	}
	c := mustCompile(t, policy, executionProviders())

	day := executionTime(10)
	tree := c.Execution([]Card{{Group: "share"}}, day)
	rules := tree.Items[0].Children[0]
	if rules.Kind != KindRules || rules.GroupID != "branch" {
		t.Fatalf("rules node: %+v", rules)
	}
	if len(rules.Conditions) != 1 {
		t.Fatalf("conditions: got %d, want 1", len(rules.Conditions))
	}
	condition := rules.Conditions[0]
	if condition.RuleID != "day-a" || condition.ScheduleID != "day" || condition.State != ExecutionStateMatched {
		t.Fatalf("condition: %+v", condition)
	}
	if condition.Trace == nil || !condition.Trace.Matched {
		t.Fatalf("condition trace: %+v", condition.Trace)
	}
	if len(rules.Children) != 1 || rules.Children[0].Card.Provider != "a" {
		t.Fatalf("matched child: %+v", rules.Children)
	}
	if rules.Children[0].Source[len(rules.Children[0].Source)-1] != (Step{Kind: StepRule, ID: "day-a", Index: 0}) {
		t.Fatalf("matched source: %+v", rules.Children[0].Source)
	}

	night := executionTime(20)
	before := tree.Items[0].Children[0]
	if len(before.Conditions) != 1 || before.Conditions[0].State != ExecutionStateMatched ||
		len(before.Children) != 1 || before.Children[0].Card.Provider != "a" {
		t.Fatalf("returned tree changed after the clock advanced: %+v", before)
	}

	tree = c.Execution([]Card{{Group: "share"}}, night)
	rules = tree.Items[0].Children[0]
	if len(rules.Conditions) != 1 {
		t.Fatalf("night conditions: got %d, want 1", len(rules.Conditions))
	}
	condition = rules.Conditions[0]
	if condition.State != ExecutionStateNotMatched || condition.Trace == nil || condition.Trace.Matched {
		t.Fatalf("night condition: %+v", condition)
	}
	if len(rules.Children) != 1 || rules.Children[0].Card.Provider != "b" {
		t.Fatalf("night child: %+v", rules.Children)
	}
	if rules.Children[0].Source[len(rules.Children[0].Source)-1] != (Step{Kind: StepElse}) {
		t.Fatalf("night source: %+v", rules.Children[0].Source)
	}

	broken := Policy{
		Schedules: []Schedule{{ID: "broken", Name: "Broken", Timezone: "UTC"}},
		Groups: []Group{
			{ID: "branch", Name: "Broken A else B", Kind: KindRules,
				Rules: []Rule{{ID: "broken-a", If: "broken", Then: Card{Provider: "a"}}},
				Else:  &Card{Provider: "b"}},
			allocationGroup("share", "sequential", Card{Group: "branch"}, Card{Provider: "c"}),
		},
	}
	c, err := Compile(broken, executionProviders(), ModeLoad)
	if err != nil {
		t.Fatalf("compile broken schedule: %v", err)
	}
	tree = c.Execution([]Card{{Group: "share"}}, day)
	rules = tree.Items[0].Children[0]
	if len(rules.Conditions) != 1 {
		t.Fatalf("broken conditions: got %d, want 1", len(rules.Conditions))
	}
	condition = rules.Conditions[0]
	if condition.State != ExecutionStateUnavailable || condition.Trace != nil {
		t.Fatalf("broken condition: %+v", condition)
	}
	if len(rules.Children) != 1 || rules.Children[0].Card.Provider != "b" {
		t.Fatalf("broken child: %+v", rules.Children)
	}
	if rules.Children[0].Source[len(rules.Children[0].Source)-1] != (Step{Kind: StepElse}) {
		t.Fatalf("broken source: %+v", rules.Children[0].Source)
	}
	if len(tree.Errors) != 1 || tree.Errors[0] != (ScheduleError{
		Schedule: "broken", Group: "branch", Reason: ScheduleErrorReason,
	}) {
		t.Fatalf("errors: %+v", tree.Errors)
	}

	hidden := Policy{
		Schedules: []Schedule{schedule},
		Groups: []Group{
			{ID: "branch", Name: "Day A else late", Kind: KindRules,
				Rules: []Rule{{ID: "day-a", If: "day", Then: Card{Provider: "a"}}},
				Else:  &Card{Group: "late"}},
			allocationGroup("late", "balanced", Card{Provider: "b"}, Card{Provider: "c"}),
		},
	}
	c = mustCompile(t, hidden, executionProviders())
	tree = c.Execution([]Card{{Group: "branch"}}, day)
	if !tree.HasAllocation {
		t.Fatal("allocation in an unmatched branch is still statically reachable")
	}
	var containsAllocation func(ExecutionNode) bool
	containsAllocation = func(node ExecutionNode) bool {
		if node.Kind == KindAllocation {
			return true
		}
		for _, child := range node.Children {
			if containsAllocation(child) {
				return true
			}
		}
		return false
	}
	if containsAllocation(tree.Items[0]) {
		t.Fatal("an unmatched allocation branch must not enter the frozen tree")
	}
	if tree.Items[0].Kind != KindRules || len(tree.Items[0].Children) != 1 ||
		tree.Items[0].Children[0].Card.Provider != "a" {
		t.Fatalf("selected branch: %+v", tree.Items[0])
	}
}
