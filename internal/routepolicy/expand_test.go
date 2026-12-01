package routepolicy

import (
	"slices"
	"testing"
	"time"
)

func mustTime(t *testing.T, value string) time.Time {
	t.Helper()
	parsed, err := time.Parse(time.RFC3339, value)
	if err != nil {
		t.Fatalf("parse %q: %v", value, err)
	}
	return parsed
}

func TestExpandImplementerPeakAndOffPeak(t *testing.T) {
	p, pm := implementerPolicy()
	c := mustCompile(t, p, pm)
	route := []Card{{Group: "group-1"}, {Provider: "commandcode"}, {Provider: "opencode-go"}, {Provider: "opendesign"}}
	peak := c.Expand(route, mustTime(t, "2026-11-05T10:00:00+08:00")).Providers()
	off := c.Expand(route, mustTime(t, "2026-11-05T20:00:00+08:00")).Providers()
	if !slices.Equal(peak, []string{"opendesign2", "commandcode", "opencode-go", "opendesign"}) {
		t.Fatal(peak)
	}
	if !slices.Equal(off, []string{"commandcode", "opencode-go", "opendesign"}) {
		t.Fatal(off)
	}
}

func TestExpandSourcePaths(t *testing.T) {
	p, pm := implementerPolicy()
	c := mustCompile(t, p, pm)
	plan := c.Expand([]Card{{Group: "group-1"}, {Provider: "commandcode"},
		{Provider: "opencode-go"}, {Provider: "opendesign"}},
		mustTime(t, "2026-11-05T10:00:00+08:00"))
	want := [][]Step{
		{{Kind: "route", Index: 0}, {Kind: "group", ID: "group-1", Index: 0}, {Kind: "rule", ID: "r1", Index: 0}},
		{{Kind: "route", Index: 1}},
		{{Kind: "route", Index: 2}},
		{{Kind: "route", Index: 3}},
	}
	for i, item := range plan.Items {
		if !slices.Equal(item.Source, want[i]) {
			t.Fatalf("item %d source: got %v, want %v", i, item.Source, want[i])
		}
	}
}

func TestExpandGroupOnce(t *testing.T) {
	p, pm := implementerPolicy()
	c := mustCompile(t, p, pm)
	plan := c.Expand([]Card{{Group: "od-pair"}, {Group: "od-pair"}},
		mustTime(t, "2026-11-05T10:00:00+08:00"))
	want := []string{"opendesign", "opendesign2"}
	if !slices.Equal(plan.Providers(), want) {
		t.Fatalf("providers: got %v, want %v", plan.Providers(), want)
	}
	nested, err := c.ExpandGroup("od-pair", mustTime(t, "2026-11-05T10:00:00+08:00"))
	if err != nil {
		t.Fatalf("group expansion: %v", err)
	}
	if !slices.Equal(nested.Providers(), want) {
		t.Fatalf("group expansion: got %v, want %v", nested.Providers(), want)
	}
	if _, err := c.ExpandGroup("ghost", mustTime(t, "2026-11-05T10:00:00+08:00")); err == nil {
		t.Fatal("unknown group must fail")
	}
}

func TestExpandBrokenScheduleFallsToElse(t *testing.T) {
	p, pm := implementerPolicy()
	p.Schedules[0].Timezone = "Mars/Phobos"
	c, err := Compile(p, pm, ModeLoad)
	if err != nil {
		t.Fatalf("load mode: %v", err)
	}
	plan := c.Expand([]Card{{Group: "group-1"}}, mustTime(t, "2026-11-05T10:00:00+08:00"))
	if !slices.Equal(plan.Providers(), []string{"commandcode"}) {
		t.Fatalf("broken schedule must fall to else: %v", plan.Providers())
	}
	if len(plan.Errors) != 1 {
		t.Fatalf("errors: got %d, want 1: %v", len(plan.Errors), plan.Errors)
	}
	e := plan.Errors[0]
	if e.Schedule != "dp-peak" || e.Group != "group-1" || e.Reason != "schedule_unavailable" {
		t.Fatalf("error: %+v", e)
	}
}

func TestDecidingRule(t *testing.T) {
	p, pm := implementerPolicy()
	p.Groups = append(p.Groups,
		Group{ID: "outer", Name: "outer", Kind: KindRules,
			Rules: []Rule{{ID: "o1", If: "dp-peak", Then: Card{Group: "inner"}}},
			Else:  &Card{Provider: "commandcode"}},
		Group{ID: "inner", Name: "inner", Kind: KindRules,
			Rules: []Rule{{ID: "i1", If: "dp-peak", Then: Card{Provider: "opendesign2"}}},
			Else:  &Card{Provider: "opencode-go"}},
	)
	c := mustCompile(t, p, pm)

	plan := c.Expand([]Card{{Group: "outer"}}, mustTime(t, "2026-11-05T10:00:00+08:00"))
	if !slices.Equal(plan.Providers(), []string{"opendesign2"}) {
		t.Fatalf("nested peak: %v", plan.Providers())
	}
	group, rule, ok := plan.Items[0].DecidingRule()
	if !ok || group != "inner" || rule == nil || *rule != "i1" {
		t.Fatalf("peak deciding rule: %q %v %v", group, rule, ok)
	}

	off := c.Expand([]Card{{Group: "outer"}}, mustTime(t, "2026-11-05T20:00:00+08:00"))
	if !slices.Equal(off.Providers(), []string{"commandcode"}) {
		t.Fatalf("nested off-peak: %v", off.Providers())
	}
	group, rule, ok = off.Items[0].DecidingRule()
	if !ok || group != "outer" || rule != nil {
		t.Fatalf("off-peak deciding rule: %q %v %v", group, rule, ok)
	}

	plain := c.Expand([]Card{{Provider: "commandcode"}}, mustTime(t, "2026-11-05T10:00:00+08:00"))
	if _, _, ok = plain.Items[0].DecidingRule(); ok {
		t.Fatal("plain route item has no deciding rule")
	}
}

func TestScheduleTraceAndActive(t *testing.T) {
	p, pm := implementerPolicy()
	c := mustCompile(t, p, pm)

	active, err := c.ScheduleActive("dp-peak", mustTime(t, "2026-11-05T10:00:00+08:00"))
	if err != nil || !active {
		t.Fatalf("peak active: %v %v", active, err)
	}
	active, err = c.ScheduleActive("dp-peak", mustTime(t, "2026-11-05T20:00:00+08:00"))
	if err != nil || active {
		t.Fatalf("off-peak active: %v %v", active, err)
	}
	if _, err := c.ScheduleActive("ghost", mustTime(t, "2026-11-05T10:00:00+08:00")); err == nil {
		t.Fatal("unknown schedule must fail")
	}

	trace, err := c.ScheduleTrace("dp-peak", mustTime(t, "2026-11-05T10:00:00+08:00"))
	if err != nil {
		t.Fatalf("trace: %v", err)
	}
	if trace.Path != "rules[0].when" || !trace.Matched {
		t.Fatalf("peak trace: path=%q matched=%v", trace.Path, trace.Matched)
	}
	trace, err = c.ScheduleTrace("dp-peak", mustTime(t, "2026-11-05T20:00:00+08:00"))
	if err != nil {
		t.Fatalf("trace: %v", err)
	}
	if trace.Path != "rules[0].when" || trace.Matched {
		t.Fatalf("off-peak trace: path=%q matched=%v", trace.Path, trace.Matched)
	}

	change := c.ScheduleNextChange("dp-peak", mustTime(t, "2026-11-05T08:00:00+08:00"))
	if change.State != "known" || change.Target == nil || *change.Target != "active" {
		t.Fatalf("next change at 08:00: %+v", change)
	}
	if change.At == nil || !change.At.Equal(mustTime(t, "2026-11-05T09:00:00+08:00")) {
		t.Fatalf("next change at 08:00: at=%v", change.At)
	}
	change = c.ScheduleNextChange("dp-peak", mustTime(t, "2026-11-05T10:00:00+08:00"))
	if change.State != "known" || change.Target == nil || *change.Target != "inactive" {
		t.Fatalf("next change at 10:00: %+v", change)
	}
	if change.At == nil || !change.At.Equal(mustTime(t, "2026-11-05T12:00:00+08:00")) {
		t.Fatalf("next change at 10:00: at=%v", change.At)
	}
}
