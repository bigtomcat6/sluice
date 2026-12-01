package control

import (
	"time"

	"sluice/internal/routepolicy"
	"sluice/internal/targetgroup"
)

type NextChangeWire struct {
	State        string  `json:"state"`
	At           *string `json:"at,omitempty"`
	CheckedUntil *string `json:"checked_until,omitempty"`
	Reason       string  `json:"reason,omitempty"`
}

func RoutingNextChange(next targetgroup.NextChange) *NextChangeWire {
	out := &NextChangeWire{State: next.State, Reason: next.Reason}
	if next.At != nil {
		s := next.At.Format(time.RFC3339Nano)
		out.At = &s
	}
	if next.CheckedUntil != nil {
		s := next.CheckedUntil.Format(time.RFC3339Nano)
		out.CheckedUntil = &s
	}
	return out
}

type RoutingPin struct {
	Provider  string  `json:"provider"`
	PinnedAt  string  `json:"pinned_at"`
	ExpiresAt *string `json:"expires_at"`
}
type RoutingPrimary struct {
	Provider string `json:"provider"`
	By       string `json:"by"`
}
type RoutingUnavailable struct {
	Provider string `json:"provider"`
	Reason   string `json:"reason"`
}
type SelectionRouting struct {
	Plan           []routepolicy.PlanItem      `json:"plan"`
	Attempts       int                         `json:"attempts"`
	Pin            *RoutingPin                 `json:"pin"`
	Primary        RoutingPrimary              `json:"primary"`
	Unavailable    []RoutingUnavailable        `json:"unavailable"`
	NextChange     *NextChangeWire             `json:"next_change"`
	ScheduleErrors []routepolicy.ScheduleError `json:"schedule_errors"`
}
