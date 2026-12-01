package quotavalue

import (
	"math"
	"sort"
	"strconv"
	"strings"
)

// cycleState is the internal cycle. Only reader-proven time boundaries are
// guessed; all usage and value comes from observed reads.
type cycleState struct {
	reads []int
	// intervals are read indexes whose deltas belong to this cycle. The first
	// read is a baseline, and an interval that crosses a reset is excluded.
	intervals []int

	reset  *int64
	flags  map[string]bool
	unit   string
	limit  *float64
	used   *float64
	usedPc *float64

	firstLevel   *float64
	lastLevel    *float64
	scale        float64
	percentScale bool
	resolution   float64
	advance      float64
	advanceKnown bool

	observedStart int64
	observedEnd   int64
	start         int64
	end           int64
	inProgress    bool

	tokens   TokenSplit
	deepSeek MoneySplit
	provider MoneySplit
	estimate *CycleEstimate
	ownMoney *Band
	ownToken *TokenBand

	providerComplete     bool
	deepseekLowComplete  bool
	deepseekHighComplete bool
	actualComplete       bool
	tokensKnown          bool
}

func (c *cycleState) flag(name string) {
	if c.flags == nil {
		c.flags = map[string]bool{}
	}
	c.flags[name] = true
}

func (c *cycleState) hasFlag(name string) bool { return c.flags[name] }

func (c *cycleState) flagList() []string {
	out := make([]string, 0, len(c.flags))
	for name := range c.flags {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

type orderedRead struct {
	Read
	original int
}

// orderReads is stable: two reads with the same checked_at_ms retain the store's
// read order, which is the only evidence available for their sequence.
func orderReads(reads []Read) []orderedRead {
	out := make([]orderedRead, len(reads))
	for i, read := range reads {
		out[i] = orderedRead{Read: read, original: i}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].AtMS < out[j].AtMS })
	return out
}

func splitLevel(obs *Observation, usePercent bool) *float64 {
	if obs == nil {
		return nil
	}
	if usePercent {
		if obs.UsedPercent != nil {
			return obs.UsedPercent
		}
		return nil
	}
	if obs.Used != nil {
		return obs.Used
	}
	return obs.UsedPercent
}

// level places one observation on the cycle's chosen scale. A cycle whose
// readings all carry used_percent measures in points even when another read of
// the same sequence does not.
func (c *cycleState) level(obs *Observation) *float64 {
	if c == nil {
		return nil
	}
	return splitLevel(obs, c.percentScale)
}

func preferredSplitPercent(reads []orderedRead) bool {
	seen := false
	for _, read := range reads {
		if read.Observation == nil {
			continue
		}
		if read.Observation.UsedPercent == nil {
			return false
		}
		seen = true
	}
	return seen
}

// inferResolution returns the finest observed decimal place, capped at six
// places. Whole-number readings therefore have a one-unit resolution.
func inferResolution(values []float64) float64 {
	places := 0
	for _, value := range values {
		rounded := math.Round(value*1e6) / 1e6
		text := strconv.FormatFloat(rounded, 'f', -1, 64)
		if dot := strings.IndexByte(text, '.'); dot >= 0 {
			count := len(text) - dot - 1
			if count > places {
				places = count
			}
		}
	}
	if places > 6 {
		places = 6
	}
	return math.Pow10(-places)
}

func splitValues(reads []orderedRead, usePercent bool) []float64 {
	var out []float64
	for _, read := range reads {
		if level := splitLevel(read.Observation, usePercent); level != nil && finite(*level) {
			out = append(out, *level)
		}
	}
	return out
}

// buildCycles segments one sequence and measures each cycle. A reset
// postponement of at least half a known window, a confirmed reset boundary
// between two reads, or a drop to the observed zero band starts a new cycle.
// The interval ending at the new cycle's first read spans the boundary and is
// excluded from both cycles. Any other observed drop keeps the cycle but marks
// it sliding/unknown, which suppresses estimation.
func buildCycles(reads []orderedRead, info WindowInfo) []*cycleState {
	if len(reads) == 0 {
		return nil
	}
	usePercent := preferredSplitPercent(reads)
	splitDelta := inferResolution(splitValues(reads, usePercent))
	half := info.DurationMS / 2

	var cycles []*cycleState
	var current *cycleState
	startCycle := func(index int) {
		current = &cycleState{reads: []int{index}, flags: map[string]bool{}}
		cycles = append(cycles, current)
	}
	startCycle(0)
	for i := 1; i < len(reads); i++ {
		prev, cur := reads[i-1], reads[i]
		if startsCycle(prev, cur, usePercent, half, splitDelta) || crossesKnownBoundary(prev, cur) {
			// The interval ending at this read spans the reset; the new cycle
			// starts from this read's own level as its baseline.
			startCycle(i)
			continue
		}
		if previous, level := splitLevel(prev.Observation, usePercent), splitLevel(cur.Observation, usePercent); previous != nil && level != nil &&
			*level < *previous-splitDelta {
			current.flag(FlagSliding)
		}
		if intervalCrossesResetAt(prev.Observation, prev.AtMS, cur.AtMS) {
			current.flag(FlagGap)
		}
		current.reads = append(current.reads, i)
	}

	for _, cycle := range cycles {
		measureCycle(cycle, reads, info)
	}
	return cycles
}

func startsCycle(prev, cur orderedRead, usePercent bool, halfMS int64, resolution float64) bool {
	if prev.Observation == nil || cur.Observation == nil {
		return false
	}
	previous, level := splitLevel(prev.Observation, usePercent), splitLevel(cur.Observation, usePercent)
	prevReset := prev.Observation.ResetMS
	curReset := cur.Observation.ResetMS
	if prevReset != nil && curReset != nil && halfMS > 0 && *curReset-*prevReset >= halfMS {
		return true
	}
	return previous != nil && level != nil && *previous > resolution && *level <= resolution
}

// crossesKnownBoundary reports a reset between two reads when the later read no
// longer carries that crossed reset stamp. The later read then belongs to the
// next cycle. An unchanged stamp proves nothing new about the boundary (the
// observation may simply be stale), so the caller keeps the old cycle and
// excludes the ambiguous interval with a gap instead of splitting.
func crossesKnownBoundary(prev, cur orderedRead) bool {
	if cur.Observation == nil || !intervalCrossesResetAt(prev.Observation, prev.AtMS, cur.AtMS) {
		return false
	}
	if curReset := cur.Observation.ResetMS; curReset != nil && *curReset == *prev.Observation.ResetMS {
		return false
	}
	return true
}

func intervalCrossesResetAt(prev *Observation, prevAtMS, atMS int64) bool {
	if prev == nil || prev.ResetMS == nil {
		return false
	}
	return *prev.ResetMS > prevAtMS && *prev.ResetMS <= atMS
}

func measureCycle(c *cycleState, reads []orderedRead, info WindowInfo) {
	first := reads[c.reads[0]]
	c.observedStart = first.AtMS
	c.observedEnd = first.AtMS
	c.reset = first.Observation.ResetMS
	c.unit = observationUnit(first.Observation)
	if first.Observation != nil {
		c.limit = first.Observation.Limit
	}
	for _, index := range c.reads {
		read := reads[index]
		c.observedEnd = read.AtMS
		if read.Observation != nil {
			c.unit = read.Observation.Unit
			c.limit = read.Observation.Limit
			c.used = read.Observation.Used
			c.usedPc = read.Observation.UsedPercent
			if read.Observation.ResetMS != nil {
				c.reset = read.Observation.ResetMS
			}
		}
	}
	for _, index := range c.reads[1:] {
		read := reads[index]
		previous := reads[index-1]
		if intervalCrossesResetAt(previous.Observation, previous.AtMS, read.AtMS) {
			c.flag(FlagGap)
			continue
		}
		c.intervals = append(c.intervals, index)
		if read.Observation == nil {
			c.flag(FlagGap)
			continue
		}
		if read.FromMS == nil {
			// A baseline read has no owned interval, so its deltas cannot be
			// assigned to this cycle even if a producer supplied them.
			c.flag(FlagGap)
			continue
		}
		if read.Incomplete {
			c.flag(FlagGap)
		}
	}

	observations := make([]*Observation, 0, len(c.reads))
	for _, index := range c.reads {
		observations = append(observations, reads[index].Observation)
	}
	if !finiteScale(c, observations) {
		c.flag(FlagGap)
		return
	}
	c.advanceKnown = true
	c.advance = (*c.lastLevel - *c.firstLevel) / c.scale
	if c.scale == 100 {
		c.resolution = inferResolution(observationValues(observations, true))
	} else {
		c.resolution = inferResolution(observationValues(observations, false))
	}
	if c.resolution <= 0 {
		c.resolution = 1
	}
	if c.advance < 0 {
		c.flag(FlagSliding)
	}
	if c.advance < 0.10 {
		c.flag(FlagLowUsage)
	}
	if info.DurationMS <= 0 {
		c.flag(FlagGap)
	}
}

// finiteScale chooses one consistent scale for the whole cycle: reported
// percent when every read has it, otherwise absolute usage with one stable
// positive limit. Mixed or missing scales cannot be converted into an advance.
func finiteScale(c *cycleState, observations []*Observation) bool {
	if len(observations) == 0 {
		return false
	}
	percentOK := true
	usedOK := true
	var limit *float64
	for _, obs := range observations {
		if obs == nil || obs.UsedPercent == nil || !finite(*obs.UsedPercent) {
			percentOK = false
		}
		if obs == nil || obs.Used == nil || !finite(*obs.Used) {
			usedOK = false
		}
		if obs != nil && obs.Limit != nil && finite(*obs.Limit) && *obs.Limit > 0 {
			if limit == nil {
				value := *obs.Limit
				limit = &value
			} else if *limit != *obs.Limit {
				usedOK = false
			}
		} else {
			usedOK = false
		}
	}
	switch {
	case percentOK:
		c.scale = 100
		c.percentScale = true
		c.firstLevel = observations[0].UsedPercent
		c.lastLevel = observations[len(observations)-1].UsedPercent
		return true
	case usedOK && limit != nil:
		c.scale = *limit
		c.firstLevel = observations[0].Used
		c.lastLevel = observations[len(observations)-1].Used
		return true
	}
	return false
}

func observationValues(observations []*Observation, percent bool) []float64 {
	var out []float64
	for _, obs := range observations {
		if obs == nil {
			continue
		}
		value := obs.Used
		if percent {
			value = obs.UsedPercent
		}
		if value != nil && finite(*value) {
			out = append(out, *value)
		}
	}
	return out
}

func observationUnit(obs *Observation) string {
	if obs == nil {
		return ""
	}
	return obs.Unit
}

func finite(value float64) bool { return !math.IsNaN(value) && !math.IsInf(value, 0) }
