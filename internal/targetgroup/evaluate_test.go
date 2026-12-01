package targetgroup

import (
	"fmt"
	"testing"
	"time"
)

func mustCompile(t *testing.T, group Group) *Compiled {
	t.Helper()
	compiled, err := Compile(group)
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	return compiled
}

func mustAt(t *testing.T, value string) time.Time {
	t.Helper()
	at, err := time.Parse(time.RFC3339, value)
	if err != nil {
		t.Fatal(err)
	}
	return at
}

func assertTarget(t *testing.T, compiled *Compiled, at, want string) Decision {
	t.Helper()
	got := compiled.Decide(mustAt(t, at))
	if got.Target != want {
		t.Fatalf("%s: target = %q, want %q (%#v)", at, got.Target, want, got)
	}
	if !got.EvaluatedAt.Equal(mustAt(t, at)) {
		t.Fatalf("%s: evaluated_at = %s, want the same instant", at, got.EvaluatedAt)
	}
	return got
}

func weekdayRule(id, target string, days ...int) Rule {
	return Rule{ID: id, When: Condition{Weekday: days}, Target: target}
}

func baseGroup(rules []Rule) Group {
	return Group{
		ID:            "group",
		Timezone:      "UTC",
		Members:       []string{"target-a", "target-b"},
		Rules:         rules,
		DefaultTarget: "target-b",
	}
}

func targetNames(count int) []string {
	names := make([]string, count)
	for i := range names {
		names[i] = fmt.Sprintf("target-%d", i)
	}
	return names
}

func TestGroupLimits(t *testing.T) {
	t.Run("members", func(t *testing.T) {
		for _, count := range []int{64, 65} {
			members := targetNames(count)
			group := Group{ID: "group", Timezone: "UTC", Members: members, Rules: []Rule{}, DefaultTarget: members[0]}
			_, err := Compile(group)
			if count == 64 && err != nil {
				t.Fatalf("64 members rejected: %v", err)
			}
			if count == 65 && err == nil {
				t.Fatal("65 members accepted")
			}
		}
	})

	t.Run("rules", func(t *testing.T) {
		for _, count := range []int{32, 33} {
			rules := make([]Rule, count)
			for i := range rules {
				rules[i] = weekdayRule(fmt.Sprintf("rule-%d", i), "target-a", 1)
			}
			_, err := Compile(baseGroup(rules))
			if count == 32 && err != nil {
				t.Fatalf("32 rules rejected: %v", err)
			}
			if count == 33 && err == nil {
				t.Fatal("33 rules accepted")
			}
		}
	})

	t.Run("condition-nodes", func(t *testing.T) {
		for _, count := range []int{128, 129} {
			children := make([]Condition, count-1)
			for i := range children {
				children[i] = Condition{Weekday: []int{1}}
			}
			rules := []Rule{{
				ID:     "rule",
				When:   Condition{All: children},
				Target: "target-a",
			}}
			_, err := Compile(baseGroup(rules))
			if count == 128 && err != nil {
				t.Fatalf("128 nodes rejected: %v", err)
			}
			if count == 129 && err == nil {
				t.Fatal("129 nodes accepted")
			}
		}
	})

	t.Run("depth", func(t *testing.T) {
		for _, depth := range []int{8, 9} {
			rules := []Rule{{ID: "rule", When: nestedCondition(depth), Target: "target-a"}}
			_, err := Compile(baseGroup(rules))
			if depth == 8 && err != nil {
				t.Fatalf("depth 8 rejected: %v", err)
			}
			if depth == 9 && err == nil {
				t.Fatal("depth 9 accepted")
			}
		}
	})

	t.Run("date-values", func(t *testing.T) {
		for _, count := range []int{512, 513} {
			rules := []Rule{{
				ID:     "rule",
				When:   Condition{Date: &DateCondition{Op: "in", Values: dateValues(0, count)}},
				Target: "target-a",
			}}
			_, err := Compile(baseGroup(rules))
			if count == 512 && err != nil {
				t.Fatalf("512 dates rejected: %v", err)
			}
			if count == 513 && err == nil {
				t.Fatal("513 dates accepted")
			}
		}
	})

	t.Run("date-values-across-leaves-and-rules", func(t *testing.T) {
		for _, count := range []int{512, 513} {
			first := count / 2
			second := count - first
			rules := []Rule{
				{
					ID:     "first",
					When:   Condition{Date: &DateCondition{Op: "in", Values: dateValues(0, first)}},
					Target: "target-a",
				},
				{
					ID:     "second",
					When:   Condition{Date: &DateCondition{Op: "in", Values: dateValues(first, second)}},
					Target: "target-b",
				},
			}
			_, err := Compile(baseGroup(rules))
			if count == 512 && err != nil {
				t.Fatalf("512 dates across leaves rejected: %v", err)
			}
			if count == 513 && err == nil {
				t.Fatal("513 dates across leaves accepted")
			}
		}
	})
}

func dateValues(offset, count int) []string {
	values := make([]string, count)
	start := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	for i := range values {
		values[i] = start.AddDate(0, 0, offset+i).Format("2006-01-02")
	}
	return values
}

func nestedCondition(depth int) Condition {
	condition := Condition{Weekday: []int{1}}
	for i := 1; i < depth; i++ {
		condition = Condition{All: []Condition{condition}}
	}
	return condition
}

func TestGroupFirstMatchAndDefault(t *testing.T) {
	compiled := mustCompile(t, baseGroup([]Rule{
		weekdayRule("first", "target-a", 1),
		weekdayRule("second", "target-b", 1),
	}))

	got := assertTarget(t, compiled, "2026-10-26T12:00:00+08:00", "target-a")
	if got.MatchedRule == nil || *got.MatchedRule != "first" {
		t.Fatalf("matched rule = %#v, want first", got.MatchedRule)
	}

	got = assertTarget(t, compiled, "2026-10-27T12:00:00+08:00", "target-b")
	if got.MatchedRule != nil {
		t.Fatalf("default matched rule = %q, want nil", *got.MatchedRule)
	}

	traces := compiled.Trace(mustAt(t, "2026-10-26T12:00:00+08:00"))
	if len(traces) != 2 || !traces[0].Matched || !traces[1].Matched {
		t.Fatalf("trace did not describe every rule: %#v", traces)
	}

	ruleHitsDefault := mustCompile(t, baseGroup([]Rule{
		weekdayRule("explicit-default", "target-b", 2),
	}))
	got = assertTarget(t, ruleHitsDefault, "2026-10-27T12:00:00+08:00", "target-b")
	if got.MatchedRule == nil || *got.MatchedRule != "explicit-default" {
		t.Fatalf("rule targeting the default target lost its reason: %#v", got.MatchedRule)
	}
}

func TestGroupWallClockAndDates(t *testing.T) {
	shanghai := func(rules []Rule) Group {
		group := baseGroup(rules)
		group.Timezone = "Asia/Shanghai"
		return group
	}

	window := mustCompile(t, shanghai([]Rule{{
		ID:     "window",
		When:   Condition{Time: &TimeCondition{Start: "09:00", End: "12:00"}},
		Target: "target-a",
	}}))
	assertTarget(t, window, "2026-10-26T09:00:00+08:00", "target-a")
	assertTarget(t, window, "2026-10-26T11:59:59+08:00", "target-a")
	assertTarget(t, window, "2026-10-26T12:00:00+08:00", "target-b")
	assertTarget(t, window, "2026-10-26T01:00:00Z", "target-a")
	assertTarget(t, window, "2026-10-26T00:59:59Z", "target-b")

	crossMidnight := mustCompile(t, shanghai([]Rule{{
		ID:     "night",
		When:   Condition{Time: &TimeCondition{Start: "23:00", End: "02:00"}},
		Target: "target-a",
	}}))
	assertTarget(t, crossMidnight, "2026-10-26T23:30:00+08:00", "target-a")
	assertTarget(t, crossMidnight, "2026-10-27T00:00:00+08:00", "target-a")
	assertTarget(t, crossMidnight, "2026-10-27T01:59:59+08:00", "target-a")
	assertTarget(t, crossMidnight, "2026-10-27T02:00:00+08:00", "target-b")
	assertTarget(t, crossMidnight, "2026-10-26T22:59:59+08:00", "target-b")

	allDay := mustCompile(t, shanghai([]Rule{{
		ID:     "all-day",
		When:   Condition{Time: &TimeCondition{Start: "00:00", End: "24:00"}},
		Target: "target-a",
	}}))
	assertTarget(t, allDay, "2026-10-26T00:00:00+08:00", "target-a")
	assertTarget(t, allDay, "2026-10-26T23:59:59+08:00", "target-a")

	sunday := mustCompile(t, shanghai([]Rule{weekdayRule("sunday", "target-a", 7)}))
	assertTarget(t, sunday, "2026-10-25T12:00:00+08:00", "target-a")
	assertTarget(t, sunday, "2026-10-25T16:30:00Z", "target-b")
	assertTarget(t, sunday, "2026-10-26T00:30:00+08:00", "target-b")

	mondayByLocalDate := mustCompile(t, shanghai([]Rule{weekdayRule("monday", "target-a", 1)}))
	assertTarget(t, mondayByLocalDate, "2026-10-25T16:30:00Z", "target-a")

	dateIn := mustCompile(t, shanghai([]Rule{{
		ID:     "date-in",
		When:   Condition{Date: &DateCondition{Op: "in", Values: []string{"2026-10-26"}}},
		Target: "target-a",
	}}))
	assertTarget(t, dateIn, "2026-10-25T16:30:00Z", "target-a")
	assertTarget(t, dateIn, "2026-10-26T16:30:00Z", "target-b")

	dateNotIn := mustCompile(t, shanghai([]Rule{{
		ID:     "date-not-in",
		When:   Condition{Date: &DateCondition{Op: "not_in", Values: []string{"2026-10-26"}}},
		Target: "target-a",
	}}))
	assertTarget(t, dateNotIn, "2026-10-26T12:00:00+08:00", "target-b")
	assertTarget(t, dateNotIn, "2026-10-27T12:00:00+08:00", "target-a")

	emptyNotIn := mustCompile(t, shanghai([]Rule{{
		ID:     "empty-not-in",
		When:   Condition{Date: &DateCondition{Op: "not_in", Values: []string{}}},
		Target: "target-a",
	}}))
	assertTarget(t, emptyNotIn, "2026-10-26T12:00:00+08:00", "target-a")

	emptyIn := mustCompile(t, shanghai([]Rule{{
		ID:     "empty-in",
		When:   Condition{Date: &DateCondition{Op: "in", Values: []string{}}},
		Target: "target-a",
	}}))
	assertTarget(t, emptyIn, "2026-10-26T12:00:00+08:00", "target-b")
}

func TestGroupCopiesInput(t *testing.T) {
	group := peakGroup()
	compiled := mustCompile(t, group)

	assertTarget(t, compiled, "2026-10-26T10:00:00+08:00", "target-a")
	assertTarget(t, compiled, "2026-10-26T13:00:00+08:00", "target-b")

	group.Members[0] = "target-x"
	group.DefaultTarget = "target-a"
	group.Rules[0].ID = "mutated"
	group.Rules[0].Target = "target-x"
	group.Rules[0].When.All[0].Weekday[0] = 7
	group.Rules[0].When.All[1].Date.Values = []string{"2026-10-26"}
	group.Rules[0].When.All[2].Any[0].Time.Start = "10:00"
	group.Rules = append(group.Rules, weekdayRule("late", "target-a", 1))

	got := assertTarget(t, compiled, "2026-10-26T10:00:00+08:00", "target-a")
	if got.MatchedRule == nil || *got.MatchedRule != "weekday-peak" {
		t.Fatalf("compiled rule was not copied: %#v", got.MatchedRule)
	}
	assertTarget(t, compiled, "2026-10-26T13:00:00+08:00", "target-b")

	traces := compiled.Trace(mustAt(t, "2026-10-26T10:00:00+08:00"))
	if len(traces) != 1 {
		t.Fatalf("compiled rules were not copied: %#v", traces)
	}
}

func TestGroupDecisionLocationCannotMutateCompiled(t *testing.T) {
	for _, tc := range []struct {
		name     string
		timezone string
		at       string
		wire     string
		offset   int
	}{
		{name: "iana", timezone: "Asia/Shanghai", at: "2026-10-26T09:30:00+08:00", wire: "2026-10-26T09:30:00+08:00", offset: 8 * 60 * 60},
		{name: "utc", timezone: "UTC", at: "2026-10-26T09:30:00Z", wire: "2026-10-26T09:30:00Z", offset: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			group := baseGroup([]Rule{{
				ID:     "window",
				When:   Condition{Time: &TimeCondition{Start: "09:00", End: "12:00"}},
				Target: "target-a",
			}})
			group.Timezone = tc.timezone
			compiled := mustCompile(t, group)
			at := mustAt(t, tc.at)

			first := compiled.Decide(at)
			if first.Target != "target-a" {
				t.Fatalf("first target = %q", first.Target)
			}
			location := first.EvaluatedAt.Location()
			original := *location
			originalName, originalOffset := first.EvaluatedAt.Zone()
			func() {
				defer func() { *location = original }()
				*location = *time.FixedZone("replacement", -10*60*60)

				second := compiled.Decide(at)
				if second.Target != "target-a" {
					t.Fatalf("returned location mutation changed evaluation: %#v", second)
				}
				if traces := compiled.Trace(at); !traces[0].Matched {
					t.Fatalf("returned location mutation changed trace: %#v", traces)
				}
			}()
			if location == compiled.location {
				t.Fatal("Decision exposes the compiled location pointer")
			}
			if !first.EvaluatedAt.Equal(at) {
				t.Fatalf("evaluated_at instant changed: %s", first.EvaluatedAt)
			}
			if got := first.EvaluatedAt.Format(time.RFC3339); got != tc.wire {
				t.Fatalf("evaluated_at wire = %s, want %s", got, tc.wire)
			}
			if name, offset := first.EvaluatedAt.Zone(); name != originalName || offset != tc.offset || offset != originalOffset {
				t.Fatalf("evaluated_at zone changed: %s %d, want %s %d", name, offset, originalName, originalOffset)
			}
		})
	}
}

func TestGroupPeakBoundaries(t *testing.T) {
	compiled, err := Compile(peakGroup())
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ at, target string }{
		{"2026-10-26T08:59:59+08:00", "target-b"},
		{"2026-10-26T09:00:00+08:00", "target-a"},
		{"2026-10-26T12:00:00+08:00", "target-b"},
		{"2026-10-26T14:00:00+08:00", "target-a"},
		{"2026-10-26T18:00:00+08:00", "target-b"},
		{"2026-10-31T15:20:00+08:00", "target-b"},
	} {
		assertTarget(t, compiled, tc.at, tc.target)
	}
}

func TestGroupTraceKeepsMixedNestedTruth(t *testing.T) {
	group := baseGroup([]Rule{{
		ID: "mixed",
		When: Condition{Any: []Condition{
			{All: []Condition{
				{Weekday: []int{1, 2, 3, 4, 5}},
				{Any: []Condition{
					{Time: &TimeCondition{Start: "09:00", End: "12:00"}},
					{Time: &TimeCondition{Start: "14:00", End: "18:00"}},
				}},
				{Date: &DateCondition{Op: "not_in", Values: []string{}}},
			}},
			{Date: &DateCondition{Op: "in", Values: []string{"2026-10-31"}}},
		}},
		Target: "target-a",
	}})
	group.Timezone = "Asia/Shanghai"
	compiled := mustCompile(t, group)

	trace := compiled.Trace(mustAt(t, "2026-10-26T10:00:00+08:00"))[0].Condition
	assertTrace(t, trace, "rules[0].when", true)
	assertTrace(t, trace, "rules[0].when.any[0]", true)
	assertTrace(t, trace, "rules[0].when.any[0].all[0]", true)
	assertTrace(t, trace, "rules[0].when.any[0].all[1]", true)
	assertTrace(t, trace, "rules[0].when.any[0].all[1].any[0]", true)
	assertTrace(t, trace, "rules[0].when.any[0].all[1].any[1]", false)
	assertTrace(t, trace, "rules[0].when.any[0].all[2]", true)
	assertTrace(t, trace, "rules[0].when.any[1]", false)

	trace = compiled.Trace(mustAt(t, "2026-10-26T13:00:00+08:00"))[0].Condition
	assertTrace(t, trace, "rules[0].when", false)
	assertTrace(t, trace, "rules[0].when.any[0]", false)
	assertTrace(t, trace, "rules[0].when.any[0].all[0]", true)
	assertTrace(t, trace, "rules[0].when.any[0].all[1]", false)
	assertTrace(t, trace, "rules[0].when.any[0].all[1].any[0]", false)
	assertTrace(t, trace, "rules[0].when.any[0].all[1].any[1]", false)
	assertTrace(t, trace, "rules[0].when.any[0].all[2]", true)

	trace = compiled.Trace(mustAt(t, "2026-10-31T15:20:00+08:00"))[0].Condition
	assertTrace(t, trace, "rules[0].when", true)
	assertTrace(t, trace, "rules[0].when.any[0]", false)
	assertTrace(t, trace, "rules[0].when.any[0].all[0]", false)
	assertTrace(t, trace, "rules[0].when.any[0].all[1]", true)
	assertTrace(t, trace, "rules[0].when.any[0].all[1].any[0]", false)
	assertTrace(t, trace, "rules[0].when.any[0].all[1].any[1]", true)
	assertTrace(t, trace, "rules[0].when.any[1]", true)
}

func assertTrace(t *testing.T, root ConditionTrace, path string, want bool) {
	t.Helper()
	trace, ok := findTrace(root, path)
	if !ok {
		t.Fatalf("trace path %s missing in %#v", path, root)
	}
	if trace.Matched != want {
		t.Fatalf("trace path %s matched = %t, want %t", path, trace.Matched, want)
	}
}

func findTrace(root ConditionTrace, path string) (ConditionTrace, bool) {
	if root.Path == path {
		return root, true
	}
	for _, child := range root.Children {
		if found, ok := findTrace(child, path); ok {
			return found, true
		}
	}
	return ConditionTrace{}, false
}
