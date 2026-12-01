package control

import (
	"encoding/json"
	"testing"

	"sluice/internal/routepolicy"
)

func TestSnapshotRoutingDecode(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*SelectionRouting)
		valid  bool
	}{
		{"fixed", func(*SelectionRouting) {}, true},
		{"known", func(r *SelectionRouting) {
			r.NextChange = &NextChangeWire{State: "known", At: ptr("2026-11-02T10:00:00Z")}
		}, true},
		{"none until", func(r *SelectionRouting) {
			r.NextChange = &NextChangeWire{State: "none_until", CheckedUntil: ptr("2027-11-02T10:00:00Z")}
		}, true},
		{"unavailable", func(r *SelectionRouting) {
			r.NextChange = &NextChangeWire{State: "unavailable", Reason: "search_limit"}
		}, true},
		{"missing known instant", func(r *SelectionRouting) { r.NextChange = &NextChangeWire{State: "known"} }, false},
		{"attempt range", func(r *SelectionRouting) { r.Attempts = 5 }, false},
		{"unlimited attempts", func(r *SelectionRouting) { r.Attempts = routepolicy.UnlimitedAttempts }, true},
		{"negative attempts", func(r *SelectionRouting) { r.Attempts = -2 }, false},
		{"zero attempts", func(r *SelectionRouting) { r.Attempts = 0 }, false},
		{"null errors", func(r *SelectionRouting) { r.ScheduleErrors = nil }, false},
		{"pin authority", func(r *SelectionRouting) { r.Primary.By = "pin" }, false},
		{"source required", func(r *SelectionRouting) { r.Plan[0].Source = nil }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := staticSnapshot()
			provider := s.Selections[0].Current
			r := &SelectionRouting{Plan: []routepolicy.PlanItem{{Provider: provider, Source: []routepolicy.Step{{Kind: "route", Index: 0}}}}, Attempts: 4, Primary: RoutingPrimary{Provider: provider, By: "plan"}, Unavailable: []RoutingUnavailable{}, ScheduleErrors: []routepolicy.ScheduleError{}}
			tc.mutate(r)
			s.Selections[0].Routing = r
			raw, err := json.Marshal(s)
			if err != nil {
				t.Fatal(err)
			}
			got, err := DecodeSnapshot(raw, s.CoreBuild)
			if (err == nil) != tc.valid || tc.valid && got.Selections[0].Routing == nil {
				t.Fatalf("routing decode valid=%v, error=%v", tc.valid, err)
			}
		})
	}
}
