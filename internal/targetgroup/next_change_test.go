package targetgroup

import (
	"testing"
	"time"
)

func TestNextChangePeakEnd(t *testing.T) {
	compiled, err := Compile(peakGroup())
	if err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 10, 26, 7, 20, 0, 0, time.UTC)
	next := compiled.NextChange(at)
	if next.State != "known" || next.At == nil || next.Target == nil {
		t.Fatalf("%#v", next)
	}
	if !next.At.Equal(time.Date(2026, 10, 26, 10, 0, 0, 0, time.UTC)) || *next.Target != "target-b" {
		t.Fatalf("%#v", next)
	}
}

func TestNextChangeSkipsSameTarget(t *testing.T) {
	compiled := mustCompile(t, candidateRulesGroup("UTC", []Rule{
		candidateTimeRule("first", "target-a", "09:00", "12:00"),
		candidateTimeRule("second", "target-a", "12:00", "15:00"),
	}))

	next := compiled.NextChange(mustAt(t, "2026-10-26T08:00:00Z"))
	if next.State != "known" || next.At == nil || next.Target == nil {
		t.Fatalf("first change: %#v", next)
	}
	if !next.At.Equal(mustAt(t, "2026-10-26T09:00:00Z")) || *next.Target != "target-a" {
		t.Fatalf("first change: %#v", next)
	}

	// The rule changes at 12:00 but the target does not, so the next actual
	// target change is the second rule's end at 15:00.
	next = compiled.NextChange(mustAt(t, "2026-10-26T09:30:00Z"))
	if next.State != "known" || next.At == nil || next.Target == nil {
		t.Fatalf("skipped change: %#v", next)
	}
	if !next.At.Equal(mustAt(t, "2026-10-26T15:00:00Z")) || *next.Target != "target-b" {
		t.Fatalf("same-target boundary was reported: %#v", next)
	}
}

func TestNextChangeDefaultAndDates(t *testing.T) {
	t.Run("bounded-none", func(t *testing.T) {
		compiled := mustCompile(t, candidateRulesGroup("Asia/Shanghai", nil))
		after := mustAt(t, "2026-10-26T07:20:00Z")
		next := compiled.NextChange(after)
		if next.State != "none_until" || next.CheckedUntil == nil {
			t.Fatalf("%#v", next)
		}
		if next.At != nil || next.Target != nil || next.Reason != "" {
			t.Fatalf("none_until carried a change: %#v", next)
		}
		if want := after.AddDate(0, 0, SearchDays); !next.CheckedUntil.Equal(want) {
			t.Fatalf("checked_until = %s, want %s", next.CheckedUntil, want)
		}
	})

	compiled := mustCompile(t, candidateRulesGroup("Asia/Shanghai", []Rule{{
		ID:     "date-exception",
		When:   Condition{Date: &DateCondition{Op: "in", Values: []string{"2026-10-26"}}},
		Target: "target-a",
	}}))

	next := compiled.NextChange(mustAt(t, "2026-10-25T15:00:00Z"))
	if next.State != "known" || next.At == nil || next.Target == nil {
		t.Fatalf("date start: %#v", next)
	}
	if !next.At.Equal(mustAt(t, "2026-10-25T16:00:00Z")) || *next.Target != "target-a" {
		t.Fatalf("date start: %#v", next)
	}

	next = compiled.NextChange(mustAt(t, "2026-10-26T15:00:00Z"))
	if next.State != "known" || next.At == nil || next.Target == nil {
		t.Fatalf("date end: %#v", next)
	}
	if !next.At.Equal(mustAt(t, "2026-10-26T16:00:00Z")) || *next.Target != "target-b" {
		t.Fatalf("date end: %#v", next)
	}
}

func TestNextChangeLimits(t *testing.T) {
	t.Run("real-candidate-limit", func(t *testing.T) {
		compiled := mustCompile(t, manyEndpointGroup())
		next := compiled.NextChange(mustAt(t, "2026-01-01T00:00:00Z"))
		if next.State != "unavailable" || next.Reason != "search_limit" {
			t.Fatalf("%#v", next)
		}
		if next.At != nil || next.Target != nil || next.CheckedUntil != nil {
			t.Fatalf("unavailable carried a result: %#v", next)
		}
	})

	after := mustAt(t, "2026-10-26T00:00:00Z")
	noRules := mustCompile(t, candidateRulesGroup("UTC", nil))

	t.Run("exactly-4096", func(t *testing.T) {
		next := noRules.nextChange(after, fixedBoundarySource(secondBoundaries(after, MaxCandidates)))
		if next.State != "none_until" || next.CheckedUntil == nil {
			t.Fatalf("%#v", next)
		}
	})

	t.Run("4097", func(t *testing.T) {
		next := noRules.nextChange(after, fixedBoundarySource(secondBoundaries(after, MaxCandidates+1)))
		if next.State != "unavailable" || next.Reason != "search_limit" {
			t.Fatalf("%#v", next)
		}
	})

	t.Run("4096th-may-change", func(t *testing.T) {
		compiled := mustCompile(t, candidateRulesGroup("UTC", []Rule{weekdayRule("tuesday", "target-a", 2)}))
		times := secondBoundaries(after, MaxCandidates-1)
		times = append(times, after.AddDate(0, 0, 1))
		next := compiled.nextChange(after, fixedBoundarySource(times))
		if next.State != "known" || next.At == nil || next.Target == nil {
			t.Fatalf("%#v", next)
		}
		if !next.At.Equal(after.AddDate(0, 0, 1)) || *next.Target != "target-a" {
			t.Fatalf("%#v", next)
		}
	})

	t.Run("4097th-never-evaluated", func(t *testing.T) {
		compiled := mustCompile(t, candidateRulesGroup("UTC", []Rule{weekdayRule("tuesday", "target-a", 2)}))
		times := secondBoundaries(after, MaxCandidates)
		times = append(times, after.AddDate(0, 0, 1))
		next := compiled.nextChange(after, fixedBoundarySource(times))
		if next.State != "unavailable" || next.Reason != "search_limit" {
			t.Fatalf("%#v", next)
		}
	})

	t.Run("date-representation-overflow", func(t *testing.T) {
		after := time.Date(9999, 12, 31, 23, 59, 59, 0, time.UTC)
		next := noRules.NextChange(after)
		if next.State != "unavailable" || next.Reason != "time_calculation_unavailable" {
			t.Fatalf("%#v", next)
		}
		if at, ok := noRules.NextBoundary(after); ok || !at.IsZero() {
			t.Fatalf("NextBoundary = %s, %t", at, ok)
		}

		// The UTC horizon stays in year 9999 but is already year 10000 in the
		// group zone, so it cannot be represented in a control timestamp.
		localOverflow := mustCompile(t, candidateRulesGroup("Asia/Shanghai", nil))
		after = time.Date(9998, 12, 30, 23, 59, 59, 0, time.UTC)
		next = localOverflow.NextChange(after)
		if next.State != "unavailable" || next.Reason != "time_calculation_unavailable" {
			t.Fatalf("local overflow: %#v", next)
		}
	})
}

func TestPredictionHorizonUsesElapsedUTCDays(t *testing.T) {
	compiled := mustCompile(t, candidateRulesGroup("UTC", nil))
	after := mustAt(t, "2026-04-04T00:00:00Z")
	sydney, err := time.LoadLocation("Australia/Sydney")
	if err != nil {
		t.Fatal(err)
	}

	utcNext := compiled.NextChange(after)
	sydneyNext := compiled.NextChange(after.In(sydney))
	if utcNext.State != "none_until" || sydneyNext.State != "none_until" {
		t.Fatalf("states = %q, %q", utcNext.State, sydneyNext.State)
	}
	want := after.Add(SearchDays * 24 * time.Hour)
	if utcNext.CheckedUntil == nil || !utcNext.CheckedUntil.Equal(want) {
		t.Fatalf("UTC checked_until = %v, want %s", utcNext.CheckedUntil, want)
	}
	if sydneyNext.CheckedUntil == nil || !sydneyNext.CheckedUntil.Equal(want) {
		t.Fatalf("Sydney checked_until = %v, want %s", sydneyNext.CheckedUntil, want)
	}
	if !sydneyNext.CheckedUntil.Equal(*utcNext.CheckedUntil) {
		t.Fatalf("caller location changed horizon: %s vs %s", utcNext.CheckedUntil, sydneyNext.CheckedUntil)
	}
}

func secondBoundaries(after time.Time, count int) []time.Time {
	times := make([]time.Time, count)
	for i := range times {
		times[i] = after.Add(time.Duration(i+1) * time.Second)
	}
	return times
}

func fixedBoundarySource(times []time.Time) boundarySource {
	return func(time.Time, time.Time) (boundaryCursor, error) {
		return &sliceBoundaryCursor{times: times}, nil
	}
}
