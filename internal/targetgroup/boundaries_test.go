package targetgroup

import (
	"testing"
	"time"
)

func TestNextBoundaryDST(t *testing.T) {
	t.Run("fallback-repeats-window", func(t *testing.T) {
		compiled := mustCompile(t, dstWindowGroup())

		assertTarget(t, compiled, "2026-04-04T14:30:00Z", "target-b")
		assertTarget(t, compiled, "2026-04-04T15:00:00Z", "target-a")
		assertTarget(t, compiled, "2026-04-04T15:29:59Z", "target-a")
		assertTarget(t, compiled, "2026-04-04T15:30:00Z", "target-b")
		assertTarget(t, compiled, "2026-04-04T16:00:00Z", "target-a")
		assertTarget(t, compiled, "2026-04-04T16:29:59Z", "target-a")
		assertTarget(t, compiled, "2026-04-04T16:30:00Z", "target-b")

		assertNextBoundary(t, compiled, "2026-04-04T14:30:00Z", "2026-04-04T15:00:00Z")
		assertNextBoundary(t, compiled, "2026-04-04T15:00:00Z", "2026-04-04T15:30:00Z")
		assertNextBoundary(t, compiled, "2026-04-04T15:30:00Z", "2026-04-04T16:00:00Z")
		assertNextBoundary(t, compiled, "2026-04-04T16:00:00Z", "2026-04-04T16:30:00Z")

		assertNextChange(t, compiled, "2026-04-04T15:00:00Z", "2026-04-04T15:30:00Z", "target-b")
		assertNextChange(t, compiled, "2026-04-04T15:30:00Z", "2026-04-04T16:00:00Z", "target-a")
		assertNextChange(t, compiled, "2026-04-04T16:00:00Z", "2026-04-04T16:30:00Z", "target-b")
	})

	t.Run("gap-ends-window-at-transition", func(t *testing.T) {
		compiled := mustCompile(t, springGapGroup())

		assertTarget(t, compiled, "2026-10-03T15:00:00Z", "target-b")
		assertTarget(t, compiled, "2026-10-03T15:30:00Z", "target-a")
		assertTarget(t, compiled, "2026-10-03T15:59:59Z", "target-a")
		assertTarget(t, compiled, "2026-10-03T16:00:00Z", "target-b")

		assertNextBoundary(t, compiled, "2026-10-03T15:00:00Z", "2026-10-03T15:30:00Z")
		assertNextBoundary(t, compiled, "2026-10-03T15:30:00Z", "2026-10-03T16:00:00Z")
		assertNextBoundary(t, compiled, "2026-10-03T15:59:59Z", "2026-10-03T16:00:00Z")
		assertNextChange(t, compiled, "2026-10-03T15:00:00Z", "2026-10-03T15:30:00Z", "target-a")
		assertNextChange(t, compiled, "2026-10-03T15:30:00Z", "2026-10-03T16:00:00Z", "target-b")
	})

	t.Run("cross-midnight-weekday-uses-current-local-date", func(t *testing.T) {
		compiled := mustCompile(t, weekdayNightGroup())

		// Core evaluates both half-open intervals against the current local
		// date: Monday 00:00–02:00 and Monday 23:00–24:00 match; Tuesday has
		// neither Monday's early nor late interval.
		assertTarget(t, compiled, "2026-10-26T00:30:00+08:00", "target-a")
		assertTarget(t, compiled, "2026-10-26T22:59:59+08:00", "target-b")
		assertTarget(t, compiled, "2026-10-26T23:30:00+08:00", "target-a")
		assertTarget(t, compiled, "2026-10-27T00:00:00+08:00", "target-b")
		assertTarget(t, compiled, "2026-10-27T00:30:00+08:00", "target-b")
		assertTarget(t, compiled, "2026-10-27T23:30:00+08:00", "target-b")

		assertNextBoundary(t, compiled, "2026-10-26T23:30:00+08:00", "2026-10-27T00:00:00+08:00")
		assertNextChange(t, compiled, "2026-10-26T23:30:00+08:00", "2026-10-27T00:00:00+08:00", "target-b")
	})
}

func TestNextBoundaryGooseBayRollbackRevisitsPreviousDate(t *testing.T) {
	t.Run("wall-window", func(t *testing.T) {
		compiled := mustCompile(t, gooseBayRollbackGroup())
		after := "1988-10-30T02:00:30Z"

		assertTarget(t, compiled, "1988-10-30T03:29:59Z", "target-b")
		assertTarget(t, compiled, "1988-10-30T03:30:00Z", "target-a")
		assertTarget(t, compiled, "1988-10-30T03:44:59Z", "target-a")
		assertTarget(t, compiled, "1988-10-30T03:45:00Z", "target-b")

		// The offset transition is the first boundary, then the repeated
		// previous-day 23:30 wall time is the next actual target change.
		assertNextBoundary(t, compiled, after, "1988-10-30T02:01:00Z")
		assertNextBoundary(t, compiled, "1988-10-30T03:29:59Z", "1988-10-30T03:30:00Z")
		assertNextChange(t, compiled, after, "1988-10-30T03:30:00Z", "target-a")
		assertNextChange(t, compiled, "1988-10-30T03:30:00Z", "1988-10-30T03:45:00Z", "target-b")
	})

	t.Run("previous-local-date-proof", func(t *testing.T) {
		compiled := mustCompile(t, gooseBayPreviousSaturdayGroup())
		after := mustAt(t, "1988-10-30T02:00:30Z")

		// After the rollback the local date is Saturday 1988-10-29, and the
		// weekday/date leaves only match on that previous date.
		assertTarget(t, compiled, "1988-10-30T03:30:00Z", "target-a")
		assertTarget(t, compiled, "1988-10-30T03:45:00Z", "target-b")
		assertNextChange(t, compiled, after.Format(time.RFC3339), "1988-10-30T03:30:00Z", "target-a")
	})
}

func TestBoundaryCursorCoversRollbackDateAtHorizon(t *testing.T) {
	compiled := mustCompile(t, gooseBayRollbackGroup())
	after := mustAt(t, "1988-10-30T00:30:00Z")
	until := mustAt(t, "1988-10-30T02:01:30Z")
	cursor, err := compiled.boundaryCursor(after, until)
	if err != nil {
		t.Fatal(err)
	}
	var got []time.Time
	for {
		at, ok, err := cursor.Next()
		if err != nil {
			t.Fatal(err)
		}
		if !ok {
			break
		}
		got = append(got, at.UTC())
	}
	want := []time.Time{
		mustAt(t, "1988-10-30T01:30:00Z"),
		mustAt(t, "1988-10-30T01:45:00Z"),
		mustAt(t, "1988-10-30T02:00:00Z"),
		mustAt(t, "1988-10-30T02:01:00Z"),
	}
	if len(got) != len(want) {
		t.Fatalf("boundaries = %v, want %v", got, want)
	}
	for i := range want {
		if !got[i].Equal(want[i]) {
			t.Fatalf("boundary %d = %s, want %s", i, got[i], want[i])
		}
	}
}

func TestBoundaryCandidatesAreIncremental(t *testing.T) {
	compiled := mustCompile(t, manyEndpointGroup())
	after := mustAt(t, "2026-01-01T00:00:00Z")
	until, err := compiled.searchHorizon(after)
	if err != nil {
		t.Fatal(err)
	}
	cursor, err := compiled.boundaryCursor(after, until)
	if err != nil {
		t.Fatal(err)
	}
	lazy, ok := cursor.(*lazyBoundaryCursor)
	if !ok {
		t.Fatalf("cursor type = %T, want *lazyBoundaryCursor", cursor)
	}

	first, ok, err := lazy.Next()
	if err != nil || !ok {
		t.Fatalf("first = %s, %t, %v", first, ok, err)
	}
	if want := mustAt(t, "2026-01-01T00:01:00Z"); !first.Equal(want) {
		t.Fatalf("first boundary = %s, want %s", first, want)
	}
	perDay := len(lazy.minutes) + 1
	if lazy.generated > perDay*2 {
		t.Fatalf("first result generated %d candidates, want <= %d", lazy.generated, perDay*2)
	}
	if lazy.datesDone || !lazy.nextDate.Before(after.AddDate(0, 0, 10)) {
		t.Fatalf("first result eagerly consumed dates: next=%s done=%t", lazy.nextDate, lazy.datesDone)
	}

	consumed := 1
	for consumed <= MaxCandidates {
		if _, ok, err := lazy.Next(); err != nil || !ok {
			t.Fatalf("candidate %d: ok=%t err=%v", consumed+1, ok, err)
		}
		consumed++
	}
	if lazy.generated >= perDay*90 {
		t.Fatalf("4096 exhaustion generated %d candidates, want < %d", lazy.generated, perDay*90)
	}
	if lazy.datesDone || !lazy.nextDate.Before(after.AddDate(0, 0, 90)) {
		t.Fatalf("4096 exhaustion consumed the year: next=%s done=%t", lazy.nextDate, lazy.datesDone)
	}
}

func TestNextBoundaryNearYearLimit(t *testing.T) {
	compiled := mustCompile(t, candidateRulesGroup("UTC", nil))
	after := time.Date(9999, 1, 1, 12, 0, 0, 0, time.UTC)
	at, ok := compiled.NextBoundary(after)
	if !ok {
		t.Fatal("NextBoundary returned no boundary")
	}
	if want := time.Date(9999, 1, 2, 0, 0, 0, 0, time.UTC); !at.Equal(want) {
		t.Fatalf("NextBoundary = %s, want %s", at, want)
	}
}

func TestNextBoundaryCallerLocationDoesNotDoubleApplyZone(t *testing.T) {
	compiled := mustCompile(t, candidateRulesGroup("Asia/Shanghai", []Rule{
		candidateTimeRule("late-window", "target-a", "23:30", "23:45"),
	}))
	shanghai, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Skipf("Asia/Shanghai unavailable: %v", err)
	}
	// 2026-10-26T15:00:00Z is 23:00 in the group zone. The caller's
	// representation of that instant must not move the first local date.
	instants := map[string]time.Time{
		"utc":          time.Date(2026, 10, 26, 15, 0, 0, 0, time.UTC),
		"numeric-zone": time.Date(2026, 10, 26, 23, 0, 0, 0, time.FixedZone("+08", 8*60*60)),
		"named-zone":   time.Date(2026, 10, 26, 23, 0, 0, 0, shanghai),
	}
	want := time.Date(2026, 10, 26, 15, 30, 0, 0, time.UTC)
	for name, after := range instants {
		t.Run(name, func(t *testing.T) {
			at, ok := compiled.NextBoundary(after)
			if !ok {
				t.Fatalf("NextBoundary(%s) = no boundary", after)
			}
			if !at.Equal(want) {
				t.Fatalf("NextBoundary(%s) = %s, want %s", after, at, want)
			}
			next := compiled.NextChange(after)
			if next.State != NextChangeKnown || next.At == nil || next.Target == nil {
				t.Fatalf("NextChange(%s) = %#v", after, next)
			}
			if !next.At.Equal(want) || *next.Target != "target-a" {
				t.Fatalf("NextChange(%s) = %#v, want %s target-a", after, next, want)
			}
			assertTarget(t, compiled, "2026-10-26T15:29:59Z", "target-b")
			assertTarget(t, compiled, "2026-10-26T15:30:00Z", "target-a")
			assertTarget(t, compiled, "2026-10-26T15:44:59Z", "target-a")
			assertTarget(t, compiled, "2026-10-26T15:45:00Z", "target-b")
			assertNextChange(t, compiled, "2026-10-26T15:30:00Z", "2026-10-26T15:45:00Z", "target-b")
		})
	}
}

func TestNextBoundaryGooseBayCallerOffsetRepresentations(t *testing.T) {
	compiled := mustCompile(t, gooseBayRollbackGroup())
	// All values are the same instant as 1988-10-30T02:00:30Z. The pre-rollback
	// caller offset and the post-rollback caller offset must both retain the
	// repeated 1988-10-29 local date.
	instants := map[string]time.Time{
		"utc":           time.Date(1988, 10, 30, 2, 0, 30, 0, time.UTC),
		"pre-rollback":  time.Date(1988, 10, 30, 0, 0, 30, 0, time.FixedZone("-02", -2*60*60)),
		"post-rollback": time.Date(1988, 10, 29, 22, 0, 30, 0, time.FixedZone("-04", -4*60*60)),
	}
	for name, after := range instants {
		t.Run(name, func(t *testing.T) {
			at, ok := compiled.NextBoundary(after)
			if !ok {
				t.Fatalf("NextBoundary(%s) = no boundary", after)
			}
			if want := mustAt(t, "1988-10-30T02:01:00Z"); !at.Equal(want) {
				t.Fatalf("NextBoundary(%s) = %s, want %s", after, at, want)
			}
			next := compiled.NextChange(after)
			if next.State != NextChangeKnown || next.At == nil || next.Target == nil {
				t.Fatalf("NextChange(%s) = %#v", after, next)
			}
			if want := mustAt(t, "1988-10-30T03:30:00Z"); !next.At.Equal(want) || *next.Target != "target-a" {
				t.Fatalf("NextChange(%s) = %#v, want %s target-a", after, next, want)
			}
			assertTarget(t, compiled, "1988-10-30T03:29:59Z", "target-b")
			assertTarget(t, compiled, "1988-10-30T03:30:00Z", "target-a")
			assertTarget(t, compiled, "1988-10-30T03:44:59Z", "target-a")
			assertTarget(t, compiled, "1988-10-30T03:45:00Z", "target-b")
			assertNextChange(t, compiled, "1988-10-30T03:30:00Z", "1988-10-30T03:45:00Z", "target-b")
		})
	}
}

func TestNextBoundaryYearZeroUnboundedSegmentStart(t *testing.T) {
	compiled := mustCompile(t, candidateRulesGroup("UTC", []Rule{
		candidateTimeRule("morning", "target-a", "09:00", "10:00"),
	}))
	after := time.Date(0, 1, 2, 8, 0, 0, 0, time.UTC)
	want := time.Date(0, 1, 2, 9, 0, 0, 0, time.UTC)

	at, ok := compiled.NextBoundary(after)
	if !ok {
		t.Fatalf("NextBoundary(%s) = no boundary", after)
	}
	if !at.Equal(want) {
		t.Fatalf("NextBoundary(%s) = %s, want %s", after, at, want)
	}
	next := compiled.NextChange(after)
	if next.State != NextChangeKnown || next.At == nil || next.Target == nil {
		t.Fatalf("NextChange(%s) = %#v", after, next)
	}
	if !next.At.Equal(want) || *next.Target != "target-a" {
		t.Fatalf("NextChange(%s) = %#v, want %s target-a", after, next, want)
	}
}

func assertNextBoundary(t *testing.T, compiled *Compiled, after, want string) {
	t.Helper()
	at, ok := compiled.NextBoundary(mustAt(t, after))
	if !ok {
		t.Fatalf("NextBoundary(%s) = no boundary", after)
	}
	if !at.Equal(mustAt(t, want)) {
		t.Fatalf("NextBoundary(%s) = %s, want %s", after, at, want)
	}
}

func assertNextChange(t *testing.T, compiled *Compiled, after, wantAt, wantTarget string) {
	t.Helper()
	next := compiled.NextChange(mustAt(t, after))
	if next.State != "known" || next.At == nil || next.Target == nil {
		t.Fatalf("NextChange(%s) = %#v", after, next)
	}
	if !next.At.Equal(mustAt(t, wantAt)) || *next.Target != wantTarget {
		t.Fatalf("NextChange(%s) = %#v, want %s %s", after, next, wantAt, wantTarget)
	}
}
