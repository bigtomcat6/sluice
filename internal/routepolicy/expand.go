package routepolicy

import (
	"errors"
	"time"

	"sluice/internal/targetgroup"
)

// Step kinds of a plan item's source path.
const (
	StepRoute  = "route"
	StepGroup  = "group"
	StepMember = "member"
	StepRule   = "rule"
	StepElse   = "else"
)

// ScheduleErrorReason is the fixed reason recorded for a schedule that cannot
// be evaluated. A broken schedule behaves as "not in window".
const ScheduleErrorReason = "schedule_unavailable"

const (
	// scheduleActiveTarget and scheduleInactiveTarget are the targets of the
	// synthetic single-rule group every schedule compiles into.
	scheduleActiveTarget   = "active"
	scheduleInactiveTarget = "inactive"

	scheduleElseRuleID = "active"
)

// Step is one hop of a plan item's source path. Kind is one of route, group,
// member, rule or else; ID carries the group or rule ID, Index the position
// within its list.
type Step struct {
	Kind  string `json:"kind"`
	ID    string `json:"id,omitempty"`
	Index int    `json:"index"`
}

// PlanItem is one provider of an expanded plan together with the path that
// selected it.
type PlanItem struct {
	Provider string `json:"provider"`
	Model    string `json:"model,omitempty"`
	Source   []Step `json:"source"`
}

func (it PlanItem) TargetKey() string {
	if it.Model == "" {
		return it.Provider
	}
	return it.Provider + "\x00" + it.Model
}

func (p Plan) TargetKeys() []string {
	out := make([]string, len(p.Items))
	for i, item := range p.Items {
		out[i] = item.TargetKey()
	}
	return out
}

// ScheduleError records one schedule that could not be evaluated during an
// expansion. Reason is always ScheduleErrorReason and never echoes input.
type ScheduleError struct {
	Schedule string `json:"schedule"`
	Group    string `json:"group"`
	Reason   string `json:"reason"`
}

// Plan is the result of one expansion: the deduplicated provider order and
// the schedule evaluation errors encountered on the way.
type Plan struct {
	Items  []PlanItem      `json:"items,omitempty"`
	Errors []ScheduleError `json:"errors,omitempty"`
}

// Providers lists the provider order of the plan.
func (p Plan) Providers() []string {
	out := make([]string, len(p.Items))
	for i, item := range p.Items {
		out[i] = item.Provider
	}
	return out
}

// DecidingRule returns the rules group nearest to the provider together with
// the rule that matched; rule is nil when the else branch decided. ok is false
// when no rules group took part in selecting the provider.
func (it PlanItem) DecidingRule() (group string, rule *string, ok bool) {
	for i := len(it.Source) - 1; i >= 0; i-- {
		switch it.Source[i].Kind {
		case StepRule:
			g := it.groupBefore(i)
			if g == "" {
				return "", nil, false
			}
			id := it.Source[i].ID
			return g, &id, true
		case StepElse:
			g := it.groupBefore(i)
			if g == "" {
				return "", nil, false
			}
			return g, nil, true
		}
	}
	return "", nil, false
}

func (it PlanItem) groupBefore(index int) string {
	for i := index - 1; i >= 0; i-- {
		if it.Source[i].Kind == StepGroup {
			return it.Source[i].ID
		}
	}
	return ""
}

// Expand turns the route list into the provider order at the given instant.
// It is a pure computation: no credentials, no state, no upstream access.
func (c *Compiled) Expand(items []Card, at time.Time) Plan {
	w := newExpandWalker(c, at)
	for i, card := range items {
		w.card(card, []Step{{Kind: StepRoute, Index: i}})
	}
	return w.plan
}

// ExpandGroup expands one group on its own, without a route prefix.
func (c *Compiled) ExpandGroup(id string, at time.Time) (Plan, error) {
	if _, ok := c.groupIndex[id]; !ok {
		return Plan{}, validationError("group", "unknown group")
	}
	w := newExpandWalker(c, at)
	w.group(id, nil)
	return w.plan, nil
}

// ScheduleActive reports whether the schedule is in window at the instant. A
// broken or unknown schedule is an error, never silently false.
func (c *Compiled) ScheduleActive(id string, at time.Time) (bool, error) {
	compiled, ok := c.compiled[id]
	if !ok {
		return false, errScheduleUnavailable
	}
	return compiled.Decide(at).Target == scheduleActiveTarget, nil
}

// ScheduleTrace returns the condition trace of the schedule's synthetic rule
// at the instant.
func (c *Compiled) ScheduleTrace(id string, at time.Time) (targetgroup.ConditionTrace, error) {
	compiled, ok := c.compiled[id]
	if !ok {
		return targetgroup.ConditionTrace{}, errScheduleUnavailable
	}
	traces := compiled.Trace(at)
	if len(traces) == 0 {
		return targetgroup.ConditionTrace{}, errScheduleUnavailable
	}
	return traces[0].Condition, nil
}

// ScheduleNextChange reports the next instant the schedule's active state
// actually flips. Target is scheduleActiveTarget or scheduleInactiveTarget.
func (c *Compiled) ScheduleNextChange(id string, after time.Time) targetgroup.NextChange {
	compiled, ok := c.compiled[id]
	if !ok {
		return unavailableNextChange(targetgroup.NextChangeTimeUnavailable)
	}
	return compiled.NextChange(after)
}

func unavailableNextChange(reason string) targetgroup.NextChange {
	return targetgroup.NextChange{State: targetgroup.NextChangeUnavailable, Reason: reason}
}

var errScheduleUnavailable = errors.New("schedule unavailable")

type expandWalker struct {
	c            *Compiled
	at           time.Time
	seenGroup    map[string]struct{}
	seenProvider map[string]struct{}
	seenErrors   map[string]struct{}
	plan         Plan
}

func newExpandWalker(c *Compiled, at time.Time) *expandWalker {
	return &expandWalker{
		c:            c,
		at:           at,
		seenGroup:    make(map[string]struct{}),
		seenProvider: make(map[string]struct{}),
		seenErrors:   make(map[string]struct{}),
	}
}

func (w *expandWalker) card(card Card, source []Step) {
	if card.Provider != "" {
		w.provider(card.Provider, card.Model, source)
		return
	}
	w.group(card.Group, source)
}

func (w *expandWalker) provider(id, model string, source []Step) {
	item := PlanItem{Provider: id, Model: model, Source: source}
	key := item.TargetKey()
	if _, ok := w.seenProvider[key]; ok {
		return
	}
	w.seenProvider[key] = struct{}{}
	w.plan.Items = append(w.plan.Items, item)
}

func (w *expandWalker) group(id string, source []Step) {
	if _, ok := w.seenGroup[id]; ok {
		return
	}
	w.seenGroup[id] = struct{}{}
	idx, ok := w.c.groupIndex[id]
	if !ok {
		return
	}
	g := &w.c.groups[idx]
	groupSource := withStep(source, Step{Kind: StepGroup, ID: id})
	switch g.Kind {
	case KindFailover:
		for j, member := range g.Members {
			w.card(member, withStep(groupSource, Step{Kind: StepMember, Index: j}))
		}
	case KindAllocation:
		// A legacy allocation group intentionally stays out of this flat plan;
		// the allocation executor owns it. An instance allocation group is a
		// min/max group whose concrete leaves must appear in the frozen instance
		// candidate order, so expand its direct members here.
		if g.SpecMode.Instance() {
			for j, member := range g.Members {
				w.card(member, withStep(groupSource, Step{Kind: StepMember, Index: j}))
			}
		}
	case KindRules:
		for j := range g.Rules {
			rule := &g.Rules[j]
			active, err := w.c.ScheduleActive(rule.If, w.at)
			if err != nil {
				w.recordError(rule.If, g.ID)
				continue
			}
			if active {
				w.card(rule.Then, withStep(groupSource, Step{Kind: StepRule, ID: rule.ID, Index: j}))
				return
			}
		}
		if g.Else != nil {
			w.card(*g.Else, withStep(groupSource, Step{Kind: StepElse}))
		}
	}
}

func (w *expandWalker) recordError(schedule, group string) {
	key := schedule + "\x00" + group
	if _, ok := w.seenErrors[key]; ok {
		return
	}
	w.seenErrors[key] = struct{}{}
	w.plan.Errors = append(w.plan.Errors, ScheduleError{
		Schedule: schedule,
		Group:    group,
		Reason:   ScheduleErrorReason,
	})
}

// withStep returns an independent copy of source extended by step, so items
// that branch off the same prefix never share backing arrays.
func withStep(source []Step, step Step) []Step {
	out := make([]Step, len(source), len(source)+1)
	copy(out, source)
	return append(out, step)
}
