package store

import (
	"errors"
	"testing"
	"time"
)

func usageQueryForTest(kind, timezone, from, to, bucket string) UsageQuery {
	all := UsageSelector{Mode: "all"}
	return UsageQuery{
		Time:     UsageTimeSelection{Kind: kind, Timezone: timezone, From: from, To: to},
		Endpoint: all,
		Provider: all,
		Model:    all,
		Bucket:   bucket,
		Sort:     "tokens",
	}
}

func mustResolveUsageTime(t *testing.T, q UsageQuery, now time.Time) UsageScope {
	t.Helper()
	scope, err := ResolveUsageQuery(q, now)
	if err != nil {
		t.Fatalf("ResolveUsageQuery(%s): %v", q.Time.Kind, err)
	}
	return scope
}

func TestUsageTimeDST(t *testing.T) {
	ny, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 11, 2, 12, 0, 0, 0, time.UTC)

	first := mustResolveUsageTime(t, usageQueryForTest("custom", "America/New_York", "2026-11-01T01:30:00-04:00", "2026-11-01T01:45:00-04:00", "hour"), now)
	second := mustResolveUsageTime(t, usageQueryForTest("custom", "America/New_York", "2026-11-01T01:30:00-05:00", "2026-11-01T01:45:00-05:00", "hour"), now)
	if first.FromMS != time.Date(2026, 11, 1, 5, 30, 0, 0, time.UTC).UnixMilli() || first.ToMS != time.Date(2026, 11, 1, 5, 45, 0, 0, time.UTC).UnixMilli() {
		t.Fatalf("first 01:30 resolved to %d..%d", first.FromMS, first.ToMS)
	}
	if second.FromMS != time.Date(2026, 11, 1, 6, 30, 0, 0, time.UTC).UnixMilli() || second.ToMS != time.Date(2026, 11, 1, 6, 45, 0, 0, time.UTC).UnixMilli() {
		t.Fatalf("second 01:30 resolved to %d..%d", second.FromMS, second.ToMS)
	}
	if first.FromMS == second.FromMS || first.ToMS == second.ToMS {
		t.Fatal("repeated local time with different offsets produced the same instant")
	}
	if first.Query.Time.Kind != "custom" || first.Query.Time.Timezone != "America/New_York" || first.Query.Time.From != "2026-11-01T01:30:00-04:00" || first.Query.Time.To != "2026-11-01T01:45:00-04:00" {
		t.Fatalf("resolved custom time not preserved: %+v", first.Query.Time)
	}

	repeated := mustResolveUsageTime(t, usageQueryForTest("custom", "America/New_York", "2026-11-01T01:00:00-04:00", "2026-11-01T02:00:00-05:00", "hour"), now)
	if len(repeated.Buckets) != 2 {
		t.Fatalf("fall-back hour buckets = %d, want 2", len(repeated.Buckets))
	}
	if repeated.Buckets[0].Label != "2026-11-01T01:00:00-04:00" || repeated.Buckets[1].Label != "2026-11-01T01:00:00-05:00" {
		t.Fatalf("repeated-hour labels = %q, %q", repeated.Buckets[0].Label, repeated.Buckets[1].Label)
	}
	if repeated.Buckets[0].FromMS != time.Date(2026, 11, 1, 5, 0, 0, 0, time.UTC).UnixMilli() || repeated.Buckets[1].FromMS != time.Date(2026, 11, 1, 6, 0, 0, 0, time.UTC).UnixMilli() {
		t.Fatalf("repeated-hour instant keys = %d, %d", repeated.Buckets[0].FromMS, repeated.Buckets[1].FromMS)
	}

	missing := usageQueryForTest("custom", "America/New_York", "2026-03-08T02:30:00-05:00", "2026-03-08T03:00:00-04:00", "hour")
	if _, err := ResolveUsageQuery(missing, now); err == nil {
		t.Fatal("nonexistent local 02:30 was accepted")
	}
	wrongOffset := usageQueryForTest("custom", "America/New_York", "2026-11-01T01:30:00-07:00", "2026-11-01T01:45:00-07:00", "hour")
	if _, err := ResolveUsageQuery(wrongOffset, now); err == nil {
		t.Fatal("offset that does not match the IANA zone was accepted")
	}

	if _, off := time.UnixMilli(second.FromMS).In(ny).Zone(); off != -5*3600 {
		t.Fatalf("second repeated instant offset = %d, want EST", off)
	}
}

func TestUsageTimeBounds(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

	fallBack := usageQueryForTest("custom", "America/New_York", "2026-10-25T00:00:00-04:00", "2026-11-08T00:00:00-05:00", "hour")
	if _, err := ResolveUsageQuery(fallBack, now); err == nil {
		t.Fatal("hour range spanning fall-back (337h) was accepted")
	}
	withinLimit := usageQueryForTest("custom", "America/New_York", "2026-10-25T00:00:00-04:00", "2026-11-07T23:00:00-05:00", "day")
	if scope := mustResolveUsageTime(t, withinLimit, now); len(scope.Buckets) != 14 {
		t.Fatalf("14 clipped day buckets = %d, want 14", len(scope.Buckets))
	}

	threeHundredThirtySeven := usageQueryForTest("custom", "UTC", "2026-01-01T00:30:00+00:00", "2026-01-15T00:30:00+00:00", "hour")
	if scope := mustResolveUsageTime(t, threeHundredThirtySeven, now); len(scope.Buckets) != 337 {
		t.Fatalf("boundary hour buckets = %d, want 337", len(scope.Buckets))
	}

	dayDST := usageQueryForTest("custom", "America/New_York", "2026-10-31T00:00:00-04:00", "2026-11-02T00:00:00-05:00", "day")
	dayScope := mustResolveUsageTime(t, dayDST, now)
	if len(dayScope.Buckets) != 2 {
		t.Fatalf("DST day buckets = %d, want 2", len(dayScope.Buckets))
	}
	if got := dayScope.Buckets[1].ToMS - dayScope.Buckets[1].FromMS; got != 25*int64(time.Hour/time.Millisecond) {
		t.Fatalf("fall-back day length = %d ms, want 25h", got)
	}
	if dayScope.Buckets[1].Label != "2026-11-01T00:00:00-04:00" {
		t.Fatalf("DST day label = %q", dayScope.Buckets[1].Label)
	}
	springDay := usageQueryForTest("custom", "America/New_York", "2026-03-08T00:00:00-05:00", "2026-03-09T00:00:00-04:00", "day")
	springScope := mustResolveUsageTime(t, springDay, now)
	if len(springScope.Buckets) != 1 {
		t.Fatalf("spring-forward day buckets = %d, want 1", len(springScope.Buckets))
	}
	if got := springScope.Buckets[0].ToMS - springScope.Buckets[0].FromMS; got != 23*int64(time.Hour/time.Millisecond) {
		t.Fatalf("spring-forward day length = %d ms, want 23h", got)
	}

	equal := usageQueryForTest("custom", "UTC", "2026-11-01T00:00:00Z", "2026-11-01T00:00:00Z", "hour")
	if _, err := ResolveUsageQuery(equal, now); err == nil {
		t.Fatal("from == to was accepted")
	}
	subMilli := usageQueryForTest("custom", "UTC", "2026-11-01T00:00:00.0001Z", "2026-11-01T01:00:00Z", "hour")
	if _, err := ResolveUsageQuery(subMilli, now); err == nil {
		t.Fatal("sub-millisecond boundary was accepted")
	}
	badOffset := usageQueryForTest("custom", "UTC", "2026-11-01T00:00:00+25:00", "2026-11-01T01:00:00+25:00", "hour")
	if _, err := ResolveUsageQuery(badOffset, now); err == nil {
		t.Fatal("invalid offset was accepted")
	}
	future := usageQueryForTest("custom", "UTC", "2026-12-02T00:00:00Z", "2026-12-02T01:00:00Z", "hour")
	if _, err := ResolveUsageQuery(future, now); err == nil {
		t.Fatal("future range was accepted")
	}
	badZone := usageQueryForTest("custom", "Not/A_Zone", "2026-11-01T00:00:00Z", "2026-11-01T01:00:00Z", "hour")
	if _, err := ResolveUsageQuery(badZone, now); err == nil {
		t.Fatal("invalid IANA zone was accepted")
	}
	todayWithBounds := usageQueryForTest("today", "UTC", "2026-11-01T00:00:00Z", "", "hour")
	if _, err := ResolveUsageQuery(todayWithBounds, now); err == nil {
		t.Fatal("today accepted explicit bounds")
	}
	customWithoutTo := usageQueryForTest("custom", "UTC", "2026-11-01T00:00:00Z", "", "hour")
	if _, err := ResolveUsageQuery(customWithoutTo, now); err == nil {
		t.Fatal("custom accepted a missing bound")
	}
	badBucket := usageQueryForTest("today", "UTC", "", "", "week")
	if _, err := ResolveUsageQuery(badBucket, now); err == nil {
		t.Fatal("invalid bucket was accepted")
	}
	badSort := usageQueryForTest("today", "UTC", "", "", "hour")
	badSort.Sort = "name"
	if _, err := ResolveUsageQuery(badSort, now); err == nil {
		t.Fatal("invalid sort was accepted")
	}

	ny, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	clock := time.Date(2026, 3, 9, 12, 34, 56, 789*int(time.Millisecond), time.UTC)
	seven := mustResolveUsageTime(t, usageQueryForTest("7d", "America/New_York", "", "", "day"), clock)
	wantSevenStart := time.Date(2026, 3, 3, 0, 0, 0, 0, ny).UnixMilli()
	if seven.FromMS != wantSevenStart {
		t.Fatalf("7d start = %d, want local calendar %d", seven.FromMS, wantSevenStart)
	}
	if naive := clock.Add(-7 * 24 * time.Hour).UnixMilli(); seven.FromMS == naive {
		t.Fatal("7d used a fixed 168h subtraction")
	}
	if seven.ToMS != clock.UnixMilli() {
		t.Fatalf("7d end = %d, want now %d", seven.ToMS, clock.UnixMilli())
	}
	fourteen := mustResolveUsageTime(t, usageQueryForTest("14d", "America/New_York", "", "", "day"), clock)
	if want := time.Date(2026, 2, 24, 0, 0, 0, 0, ny).UnixMilli(); fourteen.FromMS != want || fourteen.ToMS != clock.UnixMilli() {
		t.Fatalf("14d range = %d..%d, want local calendar start %d and now %d", fourteen.FromMS, fourteen.ToMS, want, clock.UnixMilli())
	}
	if fourteen.Query.Time.Kind != "custom" {
		t.Fatalf("14d resolved kind = %q, want custom", fourteen.Query.Time.Kind)
	}
	// Thirteen calendar days back from just before local midnight, across the
	// 25-hour fall-back day, exceed 14*24h and must clip rather than fail.
	lateAfterFallBack := time.Date(2026, 11, 8, 23, 30, 0, 0, ny)
	clipped := mustResolveUsageTime(t, usageQueryForTest("14d", "America/New_York", "", "", "hour"), lateAfterFallBack)
	if got := time.Duration(clipped.ToMS-clipped.FromMS) * time.Millisecond; got != usageMaxSpan {
		t.Fatalf("14d across fall-back spans %s, want clipped %s", got, usageMaxSpan)
	}
	if len(clipped.Buckets) > usageMaxBuckets {
		t.Fatalf("14d across fall-back built %d buckets", len(clipped.Buckets))
	}
	// Just after midnight the same range keeps its calendar start.
	early := time.Date(2026, 3, 9, 0, 0, 1, 0, ny)
	calendar := mustResolveUsageTime(t, usageQueryForTest("14d", "America/New_York", "", "", "day"), early)
	if want := time.Date(2026, 2, 24, 0, 0, 0, 0, ny).UnixMilli(); calendar.FromMS != want {
		t.Fatalf("14d after midnight start = %d, want %d", calendar.FromMS, want)
	}
	if _, err := ResolveUsageQuery(usageQueryForTest("14d", "America/New_York", "2026-03-01T00:00:00-05:00", "2026-03-02T00:00:00-05:00", "day"), clock); err == nil {
		t.Fatal("14d accepted explicit bounds")
	}
	today := mustResolveUsageTime(t, usageQueryForTest("today", "America/New_York", "", "", "hour"), clock)
	wantTodayStart := time.Date(2026, 3, 9, 0, 0, 0, 0, ny).UnixMilli()
	if today.FromMS != wantTodayStart || today.Query.Time.From != "2026-03-09T00:00:00-04:00" {
		t.Fatalf("today start = %d (%q), want %d", today.FromMS, today.Query.Time.From, wantTodayStart)
	}

	apia, err := time.LoadLocation("Pacific/Apia")
	if err != nil {
		t.Fatal(err)
	}
	apiaNow := time.Date(2012, 1, 5, 12, 0, 0, 0, apia)
	if _, err := ResolveUsageQuery(usageQueryForTest("7d", "Pacific/Apia", "", "", "day"), apiaNow); err == nil {
		t.Fatal("7d start on the skipped 2011-12-30 was silently shifted")
	}
	skippedDay := usageQueryForTest("custom", "Pacific/Apia", "2011-12-29T00:00:00-10:00", "2011-12-31T00:00:00+14:00", "day")
	if _, err := ResolveUsageQuery(skippedDay, apiaNow); err == nil {
		t.Fatal("daily bucket silently crossed the skipped 2011-12-30")
	}
	skippedHours := usageQueryForTest("custom", "Pacific/Apia", "2011-12-29T23:00:00-10:00", "2011-12-31T01:00:00+14:00", "hour")
	hourScope := mustResolveUsageTime(t, skippedHours, apiaNow)
	if len(hourScope.Buckets) != 2 {
		t.Fatalf("hours across skipped day = %d, want 2", len(hourScope.Buckets))
	}
	if hourScope.Buckets[0].Label != "2011-12-29T23:00:00-10:00" || hourScope.Buckets[1].Label != "2011-12-31T00:00:00+14:00" {
		t.Fatalf("hours across skipped day labels = %q, %q", hourScope.Buckets[0].Label, hourScope.Buckets[1].Label)
	}

	selectorQuery := usageQueryForTest("custom", "UTC", "2026-11-01T00:00:00Z", "2026-11-01T01:00:00Z", "hour")
	selectorQuery.Provider = UsageSelector{Mode: "other", Excluded: []string{"c", "a", "b"}}
	selectorScope := mustResolveUsageTime(t, selectorQuery, now)
	if got := selectorScope.Query.Provider.Excluded; len(got) != 3 || got[0] != "a" || got[1] != "b" || got[2] != "c" {
		t.Fatalf("Other excluded keys not canonical: %v", got)
	}
	if selectorQuery.Provider.Excluded[0] != "c" {
		t.Fatal("canonicalization mutated the caller's excluded slice")
	}
	literalKey := usageQueryForTest("custom", "UTC", "2026-11-01T00:00:00Z", "2026-11-01T01:00:00Z", "hour")
	literalKey.Provider = UsageSelector{Mode: "key", Key: "unknown"}
	literalKeyScope := mustResolveUsageTime(t, literalKey, now)
	if literalKeyScope.Query.Provider.Mode != "key" || literalKeyScope.Query.Provider.Key != "unknown" {
		t.Fatalf("literal unknown key = %+v", literalKeyScope.Query.Provider)
	}
	literalOther := usageQueryForTest("custom", "UTC", "2026-11-01T00:00:00Z", "2026-11-01T01:00:00Z", "hour")
	literalOther.Provider = UsageSelector{Mode: "other", Excluded: []string{"unknown", "b"}}
	literalOtherScope := mustResolveUsageTime(t, literalOther, now)
	if got := literalOtherScope.Query.Provider.Excluded; len(got) != 2 || got[0] != "b" || got[1] != "unknown" {
		t.Fatalf("literal unknown exclusion not canonical: %v", got)
	}
	for name, selector := range map[string]UsageSelector{
		"duplicate":         {Mode: "other", Excluded: []string{"a", "a"}},
		"duplicate unknown": {Mode: "other", Excluded: []string{"unknown", "unknown"}},
		"empty":             {Mode: "other"},
		"key with set":      {Mode: "key", Key: "a", Excluded: []string{"b"}},
		"all with key":      {Mode: "all", Key: "a"},
		"unknown with key":  {Mode: "unknown", Key: "a"},
		"unknown with set":  {Mode: "unknown", Excluded: []string{"a"}},
		"bad mode":          {Mode: "some"},
	} {
		q := usageQueryForTest("custom", "UTC", "2026-11-01T00:00:00Z", "2026-11-01T01:00:00Z", "hour")
		q.Provider = selector
		if _, err := ResolveUsageQuery(q, now); err == nil {
			t.Fatalf("%s selector was accepted", name)
		}
	}
	tooMany := make([]string, 21)
	for i := range tooMany {
		tooMany[i] = "key" + string(rune('a'+i))
	}
	q := usageQueryForTest("custom", "UTC", "2026-11-01T00:00:00Z", "2026-11-01T01:00:00Z", "hour")
	q.Model = UsageSelector{Mode: "other", Excluded: tooMany}
	if _, err := ResolveUsageQuery(q, now); err == nil {
		t.Fatal("21 Other excluded keys were accepted")
	}
	twenty := tooMany[:20]
	q.Model = UsageSelector{Mode: "other", Excluded: twenty}
	if scope := mustResolveUsageTime(t, q, now); len(scope.Query.Model.Excluded) != 20 {
		t.Fatalf("20 Other excluded keys = %d", len(scope.Query.Model.Excluded))
	}
}

func TestUsageTimeRetainedHistoryBoundary(t *testing.T) {
	now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	utcCutoff := now.Add(-usageMaxHistorySpan)

	// The explicit start may include the zone-local day containing the rolling
	// cutoff, while the exclusive end must still be after the cutoff instant.
	mustResolveUsageTime(t, usageQueryForTest("custom", "UTC", "2024-02-24T00:00:00Z", "2024-03-01T00:00:00Z", "day"), now)
	for name, q := range map[string]UsageQuery{
		"before cutoff day":     usageQueryForTest("custom", "UTC", "2024-02-23T23:59:59.999Z", "2024-03-01T00:00:00Z", "day"),
		"ends at cutoff":        usageQueryForTest("custom", "UTC", "2024-02-24T00:00:00Z", utcCutoff.Format(time.RFC3339Nano), "day"),
		"before retained facts": usageQueryForTest("custom", "UTC", "2024-02-24T00:00:00Z", "2024-02-24T11:59:59.999Z", "day"),
	} {
		_, err := ResolveUsageQuery(q, now)
		if err == nil {
			t.Fatalf("%s was accepted", name)
		}
		var se *Error
		if !errors.As(err, &se) || se.Code != CodeInvalidInput {
			t.Fatalf("%s error = %v, want invalid input", name, err)
		}
	}
	mustResolveUsageTime(t, usageQueryForTest("custom", "UTC", "2024-02-24T00:00:00Z", utcCutoff.Add(time.Millisecond).Format(time.RFC3339Nano), "day"), now)

	// The same instant resolves to the previous UTC date in Tokyo, so the
	// accepted first local date shifts by one day.
	mustResolveUsageTime(t, usageQueryForTest("custom", "Asia/Tokyo", "2024-02-24T00:00:00+09:00", "2024-03-01T00:00:00+09:00", "day"), now)
	before := usageQueryForTest("custom", "Asia/Tokyo", "2024-02-23T23:59:59.999+09:00", "2024-03-01T00:00:00+09:00", "day")
	if _, err := ResolveUsageQuery(before, now); err == nil {
		t.Fatal("Tokyo start before the cutoff local day was accepted")
	}
	// Relative ranges remain anchored to their own local calendar and are not
	// affected by the custom-range history check.
	mustResolveUsageTime(t, usageQueryForTest("today", "UTC", "", "", "hour"), now)
}

func TestUsageTimeDayStartsAtMidnightDSTJump(t *testing.T) {
	now := time.Date(2026, 9, 15, 12, 0, 0, 0, time.UTC)
	q := usageQueryForTest("custom", "America/Santiago", "2026-09-05T23:30:00-04:00", "2026-09-07T00:30:00-03:00", "day")
	scope := mustResolveUsageTime(t, q, now)
	if len(scope.Buckets) != 3 {
		t.Fatalf("DST span touches %d dates, want 3", len(scope.Buckets))
	}
	day := scope.Buckets[1]
	if day.Label != "2026-09-06T01:00:00-03:00" || time.Duration(day.ToMS-day.FromMS)*time.Millisecond != 23*time.Hour {
		t.Fatalf("day with skipped midnight: %+v", day)
	}
	from, to, err := UsageDayBounds("2026-09-06", q.Time.Timezone)
	if err != nil || from != day.FromMS || to != day.ToMS {
		t.Fatalf("cache interval %d..%d, %v; want %d..%d", from, to, err, day.FromMS, day.ToMS)
	}
}
