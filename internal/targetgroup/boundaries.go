package targetgroup

import (
	"container/heap"
	"errors"
	"sort"
	"time"
)

const (
	// SearchDays bounds any look-ahead performed for scheduling and preview.
	SearchDays = 366
	// MaxCandidates bounds the number of distinct boundaries NextChange checks.
	MaxCandidates = 4096
)

// maxRepresentableYear is the largest year a four-digit RFC3339 timestamp can
// carry. The public control surface cannot represent a result beyond it.
const maxRepresentableYear = 9999

// nextBoundaryLookahead is deliberately much shorter than the prediction
// horizon. A local midnight or offset transition is always within a few elapsed
// days, including 24-hour date-line shifts, so scheduling does not need the
// full prediction horizon to be representable.
const nextBoundaryLookahead = 4 * 24 * time.Hour

var errTimeCalculationUnavailable = errors.New("time calculation unavailable")

// boundaryCursor yields distinct UTC boundaries in ascending order. It is an
// interface so tests can inject a bounded candidate sequence without creating
// hundreds of rules or scanning a year second by second.
type boundaryCursor interface {
	Next() (time.Time, bool, error)
}

type boundarySource func(after, until time.Time) (boundaryCursor, error)

type sliceBoundaryCursor struct {
	times []time.Time
	index int
}

func (c *sliceBoundaryCursor) Next() (time.Time, bool, error) {
	if c.index >= len(c.times) {
		return time.Time{}, false, nil
	}
	at := c.times[c.index]
	c.index++
	return at, true, nil
}

// NextBoundary returns the first local date/weekday, wall-clock or timezone
// offset boundary strictly after after. It only needs one candidate, so a
// later full NextChange search failure cannot stop scheduling.
func (c *Compiled) NextBoundary(after time.Time) (time.Time, bool) {
	if !c.localRepresentable(after) {
		return time.Time{}, false
	}
	cursor, err := c.boundaryCursor(after, after.Add(nextBoundaryLookahead))
	if err != nil {
		return time.Time{}, false
	}
	at, ok, err := cursor.Next()
	if err != nil || !ok {
		return time.Time{}, false
	}
	local := c.local(at)
	if !representable(local) {
		return time.Time{}, false
	}
	return local, true
}

func (c *Compiled) searchHorizon(after time.Time) (time.Time, error) {
	until, err := nextSearchHorizon(after)
	if err != nil {
		return time.Time{}, err
	}
	if !c.localRepresentable(after) || !c.localRepresentable(until) {
		return time.Time{}, errTimeCalculationUnavailable
	}
	return until, nil
}

func nextSearchHorizon(after time.Time) (time.Time, error) {
	if !representable(after.UTC()) {
		return time.Time{}, errTimeCalculationUnavailable
	}
	until := after.Add(SearchDays * 24 * time.Hour)
	if !until.After(after) || !representable(until.UTC()) {
		return time.Time{}, errTimeCalculationUnavailable
	}
	return until, nil
}

func (c *Compiled) localRepresentable(at time.Time) bool {
	location := *c.location
	return representable(at.In(&location))
}

func representable(at time.Time) bool {
	return at.Year() >= 0 && at.Year() <= maxRepresentableYear
}

type zoneSegment struct {
	start  time.Time
	end    time.Time
	offset int
}

// boundaryCursor generates candidates one group-local date at a time and only
// emits a UTC time once no future date can produce an earlier value. The buffer
// is therefore bounded by the widest zone offset plus one local day of
// endpoints, not by the full 366-day search range. The date range is derived
// from every offset segment in the window so a rollback that revisits an
// earlier local date is not skipped.
func (c *Compiled) boundaryCursor(after, until time.Time) (boundaryCursor, error) {
	if !until.After(after) {
		return &sliceBoundaryCursor{}, nil
	}

	location := *c.location
	localAfter := after.In(&location)
	segments, transitions, err := zoneSegments(localAfter, until)
	if err != nil {
		return nil, err
	}

	endpoints := make(map[int]struct{})
	for i := range c.rules {
		collectTimeEndpoints(&c.rules[i].when, endpoints)
	}
	minutes := make([]int, 0, len(endpoints))
	for minute := range endpoints {
		minutes = append(minutes, minute)
	}
	sort.Ints(minutes)

	maxOffset := 0
	if len(segments) > 0 {
		maxOffset = segments[0].offset
		for i := 1; i < len(segments); i++ {
			if segments[i].offset > maxOffset {
				maxOffset = segments[i].offset
			}
		}
	}

	startDate, endDate := localDateRange(after, until, segments)
	cursor := &lazyBoundaryCursor{
		location:   location,
		segments:   segments,
		minutes:    minutes,
		after:      after,
		until:      until,
		endDate:    endDate,
		nextDate:   startDate,
		datesDone:  startDate.After(endDate),
		maxOffset:  time.Duration(maxOffset) * time.Second,
		candidates: make(timeHeap, 0, len(transitions)),
	}
	for _, transition := range transitions {
		if transition.After(after) && !transition.After(until) {
			cursor.candidates = append(cursor.candidates, transition)
		}
	}
	heap.Init(&cursor.candidates)
	return cursor, nil
}

type lazyBoundaryCursor struct {
	location   time.Location
	segments   []zoneSegment
	minutes    []int
	after      time.Time
	until      time.Time
	endDate    time.Time
	nextDate   time.Time
	datesDone  bool
	maxOffset  time.Duration
	candidates timeHeap
	last       time.Time
	emitted    bool
	generated  int
	failed     error
}

func (c *lazyBoundaryCursor) Next() (time.Time, bool, error) {
	if c.failed != nil {
		return time.Time{}, false, c.failed
	}
	for {
		if len(c.candidates) == 0 && c.datesDone {
			return time.Time{}, false, nil
		}
		if !c.datesDone {
			lowerBound := c.nextDate.Add(-c.maxOffset)
			if len(c.candidates) == 0 || !c.candidates[0].Before(lowerBound) {
				if err := c.generateDate(); err != nil {
					c.failed = err
					return time.Time{}, false, err
				}
				continue
			}
		}
		at := heap.Pop(&c.candidates).(time.Time)
		if c.emitted && at.Equal(c.last) {
			continue
		}
		c.last = at
		c.emitted = true
		return at, true, nil
	}
}

func (c *lazyBoundaryCursor) generateDate() error {
	if c.datesDone {
		return nil
	}
	date := c.nextDate
	c.addWall(date)
	for _, minute := range c.minutes {
		c.addWall(date.Add(time.Duration(minute) * time.Minute))
	}
	next := date.AddDate(0, 0, 1)
	if !next.After(date) {
		return errTimeCalculationUnavailable
	}
	c.nextDate = next
	if next.After(c.endDate) {
		c.datesDone = true
	}
	return nil
}

func (c *lazyBoundaryCursor) addWall(wall time.Time) {
	for i := range c.segments {
		utc, ok := c.segments[i].utcForWall(wall)
		if !ok || !wallMatches(&c.location, utc, wall) {
			continue
		}
		if utc.After(c.after) && !utc.After(c.until) {
			heap.Push(&c.candidates, utc)
			c.generated++
		}
	}
}

type timeHeap []time.Time

func (h timeHeap) Len() int           { return len(h) }
func (h timeHeap) Less(i, j int) bool { return h[i].Before(h[j]) }
func (h timeHeap) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *timeHeap) Push(value any)    { *h = append(*h, value.(time.Time)) }
func (h *timeHeap) Pop() any {
	old := *h
	last := len(old) - 1
	value := old[last]
	*h = old[:last]
	return value
}

func localDate(at time.Time) time.Time {
	return time.Date(at.Year(), at.Month(), at.Day(), 0, 0, 0, 0, time.UTC)
}

// localDateRange returns the earliest and latest local dates that any instant
// in [after, until] can display. A backward offset transition can revisit an
// earlier local date even though wall time advances, and a forward transition
// can skip dates. Within one fixed-offset segment the local clock is monotonic,
// so the segment endpoints bound every date it can produce.
func localDateRange(after, until time.Time, segments []zoneSegment) (time.Time, time.Time) {
	var start, end time.Time
	have := false
	for i := range segments {
		segment := &segments[i]
		from := after
		if !segment.start.IsZero() && segment.start.After(from) {
			from = segment.start
		}
		to := until
		if !segment.end.IsZero() && segment.end.Before(to) {
			to = segment.end
		}
		if from.After(to) {
			continue
		}
		// segment offsets are relative to UTC. Normalize the caller's
		// representation before applying the offset so a caller-supplied
		// Location cannot double-apply the group zone, and a zero segment
		// start cannot act as a year-1 clamp.
		offset := time.Duration(segment.offset) * time.Second
		fromDate := localDate(from.UTC().Add(offset))
		toDate := localDate(to.UTC().Add(offset))
		if !have {
			start, end, have = fromDate, toDate, true
			continue
		}
		if fromDate.Before(start) {
			start = fromDate
		}
		if toDate.After(end) {
			end = toDate
		}
	}
	return start, end
}

func collectTimeEndpoints(condition *compiledCondition, endpoints map[int]struct{}) {
	switch condition.kind {
	case "time":
		endpoints[condition.start] = struct{}{}
		endpoints[condition.end] = struct{}{}
	case "all", "any":
		for i := range condition.children {
			collectTimeEndpoints(&condition.children[i], endpoints)
		}
	}
}

// zoneSegments returns the offset intervals needed to map local wall times up
// to until, plus every actual offset transition in that range.
func zoneSegments(localAfter, until time.Time) ([]zoneSegment, []time.Time, error) {
	location := *localAfter.Location()
	cursor := localAfter
	segments := make([]zoneSegment, 0, 4)
	var transitions []time.Time
	for {
		start, end := cursor.ZoneBounds()
		_, offset := cursor.Zone()
		segment := zoneSegment{offset: offset}
		if !start.IsZero() {
			segment.start = start.UTC()
		}
		if !end.IsZero() {
			segment.end = end.UTC()
		}
		segments = append(segments, segment)
		if end.IsZero() {
			break
		}

		endUTC := end.UTC()
		if !endUTC.After(cursor.UTC()) {
			return nil, nil, errTimeCalculationUnavailable
		}
		if endUTC.After(until) {
			break
		}
		transitions = append(transitions, endUTC)
		if !endUTC.Before(until) {
			break
		}
		cursor = end.In(&location)
	}
	return segments, transitions, nil
}

func (s zoneSegment) utcForWall(wall time.Time) (time.Time, bool) {
	offset := time.Duration(s.offset) * time.Second
	if !s.start.IsZero() && wall.Before(s.start.Add(offset)) {
		return time.Time{}, false
	}
	if !s.end.IsZero() && !wall.Before(s.end.Add(offset)) {
		return time.Time{}, false
	}
	return wall.Add(-offset), true
}

func wallMatches(location *time.Location, utc, wall time.Time) bool {
	local := utc.In(location)
	return local.Year() == wall.Year() &&
		local.Month() == wall.Month() &&
		local.Day() == wall.Day() &&
		local.Hour() == wall.Hour() &&
		local.Minute() == wall.Minute() &&
		local.Second() == wall.Second() &&
		local.Nanosecond() == wall.Nanosecond()
}
