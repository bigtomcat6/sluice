package routepolicy

import (
	"slices"
	"time"

	"sluice/internal/targetgroup"
)

// PlanChange is the next predicted plan change: the change descriptor and the
// plan that takes effect at that instant.
type PlanChange struct {
	Change targetgroup.NextChange `json:"change"`
	Next   Plan                   `json:"next"`
}

// NextPlanChange predicts the next instant the expanded provider order of the
// route actually changes because of a schedule. It returns nil when no
// schedulable, working schedule is reachable, i.e. the order is fixed.
func (c *Compiled) NextPlanChange(items []Card, after time.Time) *PlanChange {
	_, reachable := c.Reachable(items)
	schedules := make([]string, 0, len(reachable))
	for _, id := range reachable {
		if _, broken := c.broken[id]; broken {
			continue
		}
		schedules = append(schedules, id)
	}
	if len(schedules) == 0 {
		return nil
	}

	current := c.Expand(items, after).TargetKeys()
	until := after.Add(targetgroup.SearchDays * 24 * time.Hour)
	t := after
	checked := 0
	for {
		next, ok := c.earliestBoundary(schedules, t)
		if !ok {
			return &PlanChange{Change: unavailableNextChange(targetgroup.NextChangeTimeUnavailable)}
		}
		if next.After(until) {
			return &PlanChange{Change: targetgroup.NextChange{
				State:        targetgroup.NextChangeNoneUntil,
				CheckedUntil: &until,
			}}
		}
		checked++
		if checked > targetgroup.MaxCandidates {
			return &PlanChange{Change: unavailableNextChange(targetgroup.NextChangeSearchLimit)}
		}
		plan := c.Expand(items, next)
		if !slices.Equal(plan.TargetKeys(), current) {
			return &PlanChange{
				Change: targetgroup.NextChange{
					State:  targetgroup.NextChangeKnown,
					At:     &next,
					Target: nil,
				},
				Next: plan,
			}
		}
		t = next
	}
}

// earliestBoundary returns the earliest schedule boundary strictly after t.
// One unreadable boundary makes the whole prediction unavailable.
func (c *Compiled) earliestBoundary(schedules []string, t time.Time) (time.Time, bool) {
	var best time.Time
	for _, id := range schedules {
		compiled, ok := c.compiled[id]
		if !ok {
			return time.Time{}, false
		}
		at, ok := compiled.NextBoundary(t)
		if !ok {
			return time.Time{}, false
		}
		if best.IsZero() || at.Before(best) {
			best = at
		}
	}
	return best, true
}
