package store

import (
	"sort"
	"time"
	_ "time/tzdata"
	"unicode/utf8"
)

const (
	// Hour series stay at the original fourteen-day/337-bucket contract. Day
	// series may query the full 1000-day UTC fact window; DST transitions can
	// make a 1000*24h span touch slightly more than 1000 local dates, so the
	// bucket cap is independent from the span cap.
	usageMaxSpan        = 14 * 24 * time.Hour
	usageMaxHistorySpan = UsageHistoryRetentionDays * 24 * time.Hour
	usageMaxBuckets     = 337
	usageMaxDayBuckets  = 1002
)

func usageSpanLimit(kind string) time.Duration {
	if kind == "day" {
		return usageMaxHistorySpan
	}
	return usageMaxSpan
}

func usageBucketLimit(kind string) int {
	if kind == "day" {
		return usageMaxDayBuckets
	}
	return usageMaxBuckets
}

// ResolveUsageQuery validates the shared query shape, resolves its local
// calendar boundary once, and builds the clipped display buckets. Callers pass
// their bucket choice explicitly; this function never depends on the host zone
// beyond the supplied IANA name.
func ResolveUsageQuery(in UsageQuery, now time.Time) (UsageScope, error) {
	invalid := func(detail string) (UsageScope, error) {
		return UsageScope{}, storeErr(CodeInvalidInput, "%s", detail)
	}
	now = time.UnixMilli(now.UnixMilli())
	if in.Time.Kind != "today" && in.Time.Kind != "7d" && in.Time.Kind != "14d" && in.Time.Kind != "custom" {
		return invalid("usage time selection invalid")
	}
	if in.Time.Timezone == "" || in.Time.Timezone == "Local" || len(in.Time.Timezone) > 255 || !utf8.ValidString(in.Time.Timezone) {
		return invalid("usage timezone invalid")
	}
	loc, err := time.LoadLocation(in.Time.Timezone)
	if err != nil {
		return invalid("usage timezone invalid")
	}
	if in.Bucket != "hour" && in.Bucket != "day" {
		return invalid("usage bucket invalid")
	}
	if in.Sort != "tokens" && in.Sort != "dispatch" {
		return invalid("usage sort invalid")
	}
	if in.Status != "" && !validHotField("status", in.Status) {
		return invalid("usage status filter invalid")
	}
	if in.ErrorCode != "" && !validErrorCode(in.ErrorCode) {
		return invalid("usage error filter invalid")
	}
	if in.SessionHash != "" && !validHex(in.SessionHash, 64) {
		return invalid("usage session filter invalid")
	}
	resolved := in
	var canonical UsageSelector
	if canonical, err = canonicalUsageSelector(resolved.Endpoint); err != nil {
		return invalid("usage endpoint selector invalid")
	}
	resolved.Endpoint = canonical
	if canonical, err = canonicalUsageSelector(resolved.Provider); err != nil {
		return invalid("usage provider selector invalid")
	}
	resolved.Provider = canonical
	if canonical, err = canonicalUsageSelector(resolved.Model); err != nil {
		return invalid("usage model selector invalid")
	}
	resolved.Model = canonical

	var from, to time.Time
	switch in.Time.Kind {
	case "custom":
		if in.Time.From == "" || in.Time.To == "" {
			return invalid("custom usage range requires both bounds")
		}
		from, err = parseUsageBoundary(in.Time.From, loc)
		if err != nil {
			return invalid("usage from boundary invalid")
		}
		to, err = parseUsageBoundary(in.Time.To, loc)
		if err != nil {
			return invalid("usage to boundary invalid")
		}
	case "today", "7d", "14d":
		if in.Time.From != "" || in.Time.To != "" {
			return invalid("relative usage range does not accept bounds")
		}
		localNow := now.In(loc)
		year, month, day := localNow.Date()
		switch in.Time.Kind {
		case "7d":
			year, month, day = usageCalendarDate(year, month, day, -6)
		case "14d":
			year, month, day = usageCalendarDate(year, month, day, -13)
		}
		from, err = usageLocalMidnight(loc, year, month, day)
		if err != nil {
			return invalid("usage local day start unavailable")
		}
		to = now
		// A fall-back DST day makes fourteen calendar days longer than the span
		// limit, so the relative range clips its start instead of failing.
		if in.Time.Kind == "14d" && to.Sub(from) > usageMaxSpan {
			from = to.Add(-usageMaxSpan)
		}
	}
	if !from.Before(to) {
		return invalid("usage range must be a positive interval")
	}
	if in.Time.Kind == "custom" {
		// The durable history window rolls with this request's single now. An
		// explicit start may include the local day that contains the cutoff,
		// because a partial local day cannot be clipped to the cutoff without
		// changing the caller's requested boundaries; the remaining evidence in
		// that day is retained and coverage stays unknown.
		historyCutoff := now.Add(-usageMaxHistorySpan)
		cutoffYear, cutoffMonth, cutoffDay := historyCutoff.In(loc).Date()
		cutoffStart, err := usageLocalMidnight(loc, cutoffYear, cutoffMonth, cutoffDay)
		if err != nil {
			return invalid("usage history boundary unavailable")
		}
		if from.Before(cutoffStart) || !to.After(historyCutoff) {
			return invalid("usage range exceeds the retained history")
		}
	}
	if to.After(now) {
		return invalid("usage range cannot start in the future")
	}
	if to.Sub(from) > usageSpanLimit(in.Bucket) {
		return invalid("usage range exceeds the bucket limit")
	}
	buckets, err := buildUsageBuckets(from, to, loc, in.Bucket)
	if err != nil {
		return invalid("usage buckets unavailable")
	}
	resolved.Time = UsageTimeSelection{
		Kind:     "custom",
		Timezone: in.Time.Timezone,
		From:     usageBoundaryString(from, loc),
		To:       usageBoundaryString(to, loc),
	}
	return UsageScope{Query: resolved, FromMS: from.UnixMilli(), ToMS: to.UnixMilli(), Buckets: buckets, NowMS: now.UnixMilli()}, nil
}

func canonicalUsageSelector(sel UsageSelector) (UsageSelector, error) {
	invalid := func() (UsageSelector, error) {
		return UsageSelector{}, storeErr(CodeInvalidInput, "usage selector invalid")
	}
	switch sel.Mode {
	case "all", "unknown":
		if sel.Key != "" || len(sel.Excluded) != 0 {
			return invalid()
		}
		return UsageSelector{Mode: sel.Mode}, nil
	case "key":
		if sel.Key == "" || !configuredIDRE.MatchString(sel.Key) || len(sel.Excluded) != 0 {
			return invalid()
		}
		return UsageSelector{Mode: "key", Key: sel.Key}, nil
	case "other":
		if sel.Key != "" || len(sel.Excluded) < 1 || len(sel.Excluded) > 20 {
			return invalid()
		}
		seen := make(map[string]bool, len(sel.Excluded))
		excluded := make([]string, 0, len(sel.Excluded))
		for _, key := range sel.Excluded {
			if !configuredIDRE.MatchString(key) || seen[key] {
				return invalid()
			}
			seen[key] = true
			excluded = append(excluded, key)
		}
		sort.Strings(excluded)
		return UsageSelector{Mode: "other", Excluded: excluded}, nil
	default:
		return invalid()
	}
}

func parseUsageBoundary(raw string, loc *time.Location) (time.Time, error) {
	invalid := func() (time.Time, error) {
		return time.Time{}, storeErr(CodeInvalidInput, "usage boundary invalid")
	}
	if len(raw) > 64 {
		return invalid()
	}
	parsed, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil || parsed.Nanosecond()%int(time.Millisecond) != 0 {
		return invalid()
	}
	local := parsed.In(loc)
	py, pm, pd := parsed.Date()
	ly, lm, ld := local.Date()
	if py != ly || pm != lm || pd != ld || parsed.Hour() != local.Hour() || parsed.Minute() != local.Minute() || parsed.Second() != local.Second() || parsed.Nanosecond() != local.Nanosecond() {
		return invalid()
	}
	_, parsedOffset := parsed.Zone()
	_, localOffset := local.Zone()
	if parsedOffset != localOffset {
		return invalid()
	}
	return time.UnixMilli(parsed.UnixMilli()), nil
}

func usageLocalMidnight(loc *time.Location, year int, month time.Month, day int) (time.Time, error) {
	// time.Date may normalize a skipped midnight into the previous date or
	// choose the later of two repeated midnights. Walk adjacent offset spans
	// to find the first instant on the requested local date instead.
	wall := time.Date(year, month, day, 0, 0, 0, 0, time.UTC)
	const maxOffset = 24 * time.Hour
	for at := wall.Add(-maxOffset).In(loc); !at.After(wall.Add(maxOffset)); {
		_, offset := at.Zone()
		_, end := at.ZoneBounds()
		first := wall.Add(-time.Duration(offset) * time.Second).In(loc)
		if first.Before(at) {
			first = at
		}
		if end.IsZero() || first.Before(end) {
			if y, m, d := first.Date(); y == year && m == month && d == day {
				return first, nil
			}
		}
		if end.IsZero() || !end.After(at) {
			break
		}
		at = end
	}
	return time.Time{}, storeErr(CodeInvalidInput, "usage local day unavailable")
}

// usageCalendarDate shifts an intended calendar date in UTC. Using the target
// zone would let time.Date repair a skipped local date before validation and
// silently move the requested boundary.
func usageCalendarDate(year int, month time.Month, day, delta int) (int, time.Month, int) {
	return time.Date(year, month, day, 12, 0, 0, 0, time.UTC).AddDate(0, 0, delta).Date()
}

func usageBoundaryString(at time.Time, loc *time.Location) string {
	return at.In(loc).Format(time.RFC3339Nano)
}

func buildUsageBuckets(from, to time.Time, loc *time.Location, kind string) ([]UsageBucket, error) {
	buckets := make([]UsageBucket, 0, 24)
	appendBucket := func(start, end time.Time) error {
		if start.Before(from) {
			start = from
		}
		if end.After(to) {
			end = to
		}
		if !start.Before(end) {
			return storeErr(CodeInvalidInput, "usage bucket boundary invalid")
		}
		buckets = append(buckets, UsageBucket{FromMS: start.UnixMilli(), ToMS: end.UnixMilli(), Label: usageBoundaryString(start, loc)})
		if len(buckets) > usageBucketLimit(kind) {
			return storeErr(CodeInvalidInput, "usage bucket limit exceeded")
		}
		return nil
	}

	if kind == "hour" {
		for cursor := from.UTC().Truncate(time.Hour); cursor.Before(to); cursor = cursor.Add(time.Hour) {
			if err := appendBucket(cursor, cursor.Add(time.Hour)); err != nil {
				return nil, err
			}
		}
		return buckets, nil
	}

	year, month, day := from.In(loc).Date()
	dayStart, err := usageLocalMidnight(loc, year, month, day)
	if err != nil {
		return nil, err
	}
	for dayStart.Before(to) {
		year, month, day = usageCalendarDate(year, month, day, 1)
		next, err := usageLocalMidnight(loc, year, month, day)
		if err != nil || !next.After(dayStart) {
			return nil, storeErr(CodeInvalidInput, "usage local day boundary invalid")
		}
		if err := appendBucket(dayStart, next); err != nil {
			return nil, err
		}
		dayStart = next
	}
	return buckets, nil
}
