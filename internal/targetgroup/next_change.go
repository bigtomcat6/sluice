package targetgroup

import "time"

// NextChange state values.
const (
	NextChangeKnown       = "known"
	NextChangeNoneUntil   = "none_until"
	NextChangeUnavailable = "unavailable"
)

// NextChange unavailable reasons.
const (
	NextChangeSearchLimit     = "search_limit"
	NextChangeTimeUnavailable = "time_calculation_unavailable"
)

// NextChange describes the next instant at which the desired target actually
// changes. Known carries At and Target; none_until carries CheckedUntil;
// unavailable carries only a fixed Reason.
type NextChange struct {
	State        string     `json:"state"`
	At           *time.Time `json:"at,omitempty"`
	Target       *string    `json:"target,omitempty"`
	CheckedUntil *time.Time `json:"checked_until,omitempty"`
	Reason       string     `json:"reason,omitempty"`
}

// NextChange reports the next actual target change after after. Boundaries
// where the matching rule changes but the target does not are skipped.
func (c *Compiled) NextChange(after time.Time) NextChange {
	return c.nextChange(after, c.boundaryCursor)
}

func (c *Compiled) nextChange(after time.Time, source boundarySource) NextChange {
	until, err := c.searchHorizon(after)
	if err != nil {
		return unavailableNextChange(NextChangeTimeUnavailable)
	}
	cursor, err := source(after, until)
	if err != nil {
		return unavailableNextChange(NextChangeTimeUnavailable)
	}

	current := c.Decide(after).Target
	checked := 0
	for {
		at, ok, err := cursor.Next()
		if err != nil {
			return unavailableNextChange(NextChangeTimeUnavailable)
		}
		if !ok {
			break
		}
		if !at.After(after) {
			continue
		}
		if at.After(until) {
			break
		}
		checked++
		if checked > MaxCandidates {
			return unavailableNextChange(NextChangeSearchLimit)
		}

		decision := c.Decide(at)
		if decision.Target == current {
			continue
		}
		at = c.local(at)
		target := decision.Target
		return NextChange{
			State:  NextChangeKnown,
			At:     &at,
			Target: &target,
		}
	}

	checkedUntil := c.local(until)
	return NextChange{
		State:        NextChangeNoneUntil,
		CheckedUntil: &checkedUntil,
	}
}

func unavailableNextChange(reason string) NextChange {
	return NextChange{State: NextChangeUnavailable, Reason: reason}
}
