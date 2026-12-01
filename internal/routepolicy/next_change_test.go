package routepolicy

import (
	"testing"

	"sluice/internal/targetgroup"
)

// nextChangePolicy returns a rules group whose two branches select different
// providers, keyed by one schedule.
func peakElsePolicy(schedule Schedule) (Policy, ProviderModels) {
	policy := Policy{
		Schedules: []Schedule{schedule},
		Groups: []Group{
			{ID: "peak", Name: "peak", Kind: KindRules,
				Rules: []Rule{{ID: "r1", If: schedule.ID, Then: Card{Provider: "opendesign2"}}},
				Else:  &Card{Provider: "commandcode"}},
		},
	}
	_, providers := implementerPolicy()
	return policy, providers
}

func peakWindowCondition() targetgroup.Condition {
	p, _ := implementerPolicy()
	return p.Schedules[0].When
}

func TestNextPlanChangeKnown(t *testing.T) {
	p, pm := implementerPolicy()
	c := mustCompile(t, p, pm)
	route := []Card{{Group: "group-1"}, {Provider: "commandcode"},
		{Provider: "opencode-go"}, {Provider: "opendesign"}}

	change := c.NextPlanChange(route, mustTime(t, "2026-11-05T08:00:00+08:00"))
	if change == nil || change.Change.State != "known" || change.Change.At == nil {
		t.Fatalf("from 08:00: %+v", change)
	}
	if !change.Change.At.Equal(mustTime(t, "2026-11-05T09:00:00+08:00")) {
		t.Fatalf("from 08:00: at=%v", change.Change.At)
	}
	next := change.Next.Providers()
	if len(next) == 0 || next[0] != "opendesign2" {
		t.Fatalf("from 08:00: next=%v", next)
	}

	change = c.NextPlanChange(route, mustTime(t, "2026-11-05T10:00:00+08:00"))
	if change == nil || change.Change.State != "known" || change.Change.At == nil {
		t.Fatalf("from 10:00: %+v", change)
	}
	if !change.Change.At.Equal(mustTime(t, "2026-11-05T12:00:00+08:00")) {
		t.Fatalf("from 10:00: at=%v", change.Change.At)
	}
}

func TestNextPlanChangeSkipsNoOpBoundary(t *testing.T) {
	// Branch and else may not be the same card inside one rules group, so both
	// branches point at two identical failover groups instead.
	policy := Policy{
		Schedules: []Schedule{{ID: "same-peak", Name: "Same", Timezone: "Asia/Shanghai",
			When: peakWindowCondition()}},
		Groups: []Group{
			{ID: "peak", Name: "peak", Kind: KindRules,
				Rules: []Rule{{ID: "r1", If: "same-peak", Then: Card{Group: "via-a"}}},
				Else:  &Card{Group: "via-b"}},
			{ID: "via-a", Kind: KindFailover, Members: []Card{{Provider: "commandcode"}}},
			{ID: "via-b", Kind: KindFailover, Members: []Card{{Provider: "commandcode"}}},
		},
	}
	_, providers := implementerPolicy()
	c := mustCompile(t, policy, providers)

	change := c.NextPlanChange([]Card{{Group: "peak"}}, mustTime(t, "2026-11-05T08:00:00+08:00"))
	if change == nil || change.Change.State != targetgroup.NextChangeNoneUntil {
		t.Fatalf("no-op boundaries must yield none_until: %+v", change)
	}
	if change.Change.At != nil || change.Change.CheckedUntil == nil {
		t.Fatalf("no-op boundaries: %+v", change.Change)
	}
}

func TestNextPlanChangeFixedIsNil(t *testing.T) {
	p, pm := implementerPolicy()
	c := mustCompile(t, p, pm)
	if change := c.NextPlanChange([]Card{{Provider: "commandcode"}},
		mustTime(t, "2026-11-05T08:00:00+08:00")); change != nil {
		t.Fatalf("fixed order must return nil: %+v", change)
	}

	// A reachable but broken schedule cannot promise a change either.
	broken, _ := implementerPolicy()
	broken.Schedules[0].Timezone = "Mars/Phobos"
	cb, err := Compile(broken, pm, ModeLoad)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if change := cb.NextPlanChange([]Card{{Group: "group-1"}},
		mustTime(t, "2026-11-05T08:00:00+08:00")); change != nil {
		t.Fatalf("broken schedule only must return nil: %+v", change)
	}
}

func TestNextPlanChangeDST(t *testing.T) {
	schedule := Schedule{ID: "ny-hours", Name: "NY", Timezone: "America/New_York",
		When: targetgroup.Condition{Time: &targetgroup.TimeCondition{Start: "09:00", End: "17:00"}}}
	p, pm := peakElsePolicy(schedule)
	c := mustCompile(t, p, pm)

	change := c.NextPlanChange([]Card{{Group: "peak"}}, mustTime(t, "2026-03-08T18:00:00-04:00"))
	if change == nil || change.Change.State != "known" || change.Change.At == nil {
		t.Fatalf("dst: %+v", change)
	}
	if !change.Change.At.Equal(mustTime(t, "2026-03-09T09:00:00-04:00")) {
		t.Fatalf("dst: at=%v", change.Change.At)
	}
}
