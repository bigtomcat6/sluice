package targetgroup

import (
	"fmt"
	"time"
)

// Decide returns the first matching rule target, or the default target when no
// rule matches. It performs no I/O and reads no clock; at is the sole instant.
func (c *Compiled) Decide(at time.Time) Decision {
	local := c.local(at)
	decision := Decision{EvaluatedAt: local}
	for i := range c.rules {
		matched, _ := evaluateCondition(&c.rules[i].when, local, fmt.Sprintf("rules[%d].when", i))
		if matched {
			id := c.rules[i].id
			decision.Target = c.rules[i].target
			decision.MatchedRule = &id
			return decision
		}
	}
	decision.Target = c.defaultTarget
	return decision
}

// Trace explains every rule and every condition node. Unlike Decide it never
// stops at the first matching rule, so callers can explain the complete set.
func (c *Compiled) Trace(at time.Time) []RuleTrace {
	local := c.local(at)
	traces := make([]RuleTrace, len(c.rules))
	for i := range c.rules {
		matched, condition := evaluateCondition(&c.rules[i].when, local, fmt.Sprintf("rules[%d].when", i))
		traces[i] = RuleTrace{RuleID: c.rules[i].id, Matched: matched, Condition: condition}
	}
	return traces
}

// local returns the group-local time with a private Location value. A
// time.Location is mutable by pointer, so returning the Location held by
// Compiled would let a caller rewrite it (or the global UTC location) and
// change later evaluations or race with them.
func (c *Compiled) local(at time.Time) time.Time {
	location := *c.location
	return at.In(&location)
}

func evaluateCondition(condition *compiledCondition, local time.Time, path string) (bool, ConditionTrace) {
	trace := ConditionTrace{Path: path, Kind: condition.kind}
	switch condition.kind {
	case "all":
		trace.Children = make([]ConditionTrace, len(condition.children))
		matched := true
		for i := range condition.children {
			childMatched, childTrace := evaluateCondition(&condition.children[i], local, fmt.Sprintf("%s.all[%d]", path, i))
			trace.Children[i] = childTrace
			if !childMatched {
				matched = false
			}
		}
		trace.Matched = matched
		return matched, trace
	case "any":
		trace.Children = make([]ConditionTrace, len(condition.children))
		matched := false
		for i := range condition.children {
			childMatched, childTrace := evaluateCondition(&condition.children[i], local, fmt.Sprintf("%s.any[%d]", path, i))
			trace.Children[i] = childTrace
			if childMatched {
				matched = true
			}
		}
		trace.Matched = matched
		return matched, trace
	case "weekday":
		matched := condition.weekday[isoWeekday(local.Weekday())]
		trace.Matched = matched
		return matched, trace
	case "time":
		minute := local.Hour()*60 + local.Minute()
		matched := false
		if condition.start < condition.end {
			matched = minute >= condition.start && minute < condition.end
		} else {
			matched = minute >= condition.start || minute < condition.end
		}
		trace.Matched = matched
		return matched, trace
	case "date":
		_, found := condition.dates[local.Format("2006-01-02")]
		matched := found
		if !condition.dateIn {
			matched = !found
		}
		trace.Matched = matched
		return matched, trace
	}
	return false, trace
}

func isoWeekday(day time.Weekday) int {
	if day == time.Sunday {
		return 7
	}
	return int(day)
}
