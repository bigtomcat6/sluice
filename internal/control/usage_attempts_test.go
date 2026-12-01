package control

import (
	"bytes"
	"encoding/json"
	"math"
	"strings"
	"testing"
	"time"

	"sluice/internal/store"
)

// A route may dispatch up to four candidates, so one usage row may expose four
// matching units. The wire contract must allow that real maximum and no more.
const usageMatchingUnitsBound = 4

func TestUsageOpenAPIAllowsFourMatchingUnits(t *testing.T) {
	schemas, err := parseOpenAPISchemas(readOpenAPI(t))
	if err != nil {
		t.Fatal(err)
	}
	row, ok := schemas["UsageRequestRow"]
	if !ok {
		t.Fatal("UsageRequestRow schema missing")
	}
	units, ok := row["properties"].(map[string]any)["matching_units"].(map[string]any)
	if !ok {
		t.Fatal("matching_units property missing")
	}
	if units["maxItems"] != float64(usageMatchingUnitsBound) {
		t.Fatalf("matching_units maxItems = %v, want %d", units["maxItems"], usageMatchingUnitsBound)
	}
	if units["items"].(map[string]any)["$ref"] != "#/components/schemas/UsageUnitView" {
		t.Fatalf("matching_units item schema changed")
	}

	// These contract maxima are what usageWorstPage bounds: 100 page items, a
	// 2,048-byte cursor, three selectors of twenty 64-byte exclusions, and a
	// 255-byte timezone. Nothing here changes them.
	page := schemas["UsageRequestPage"]["properties"].(map[string]any)
	if page["items"].(map[string]any)["maxItems"] != float64(100) {
		t.Fatal("page item count changed")
	}
	if got := page["next_cursor"].(map[string]any)["anyOf"].([]any)[0].(map[string]any)["maxLength"]; got != float64(2048) {
		t.Fatalf("cursor maxLength = %v, want 2048", got)
	}
	selector := schemas["UsageSelector"]["properties"].(map[string]any)
	if selector["excluded"].(map[string]any)["maxItems"] != float64(20) {
		t.Fatal("selector exclusion count changed")
	}
	if selector["excluded"].(map[string]any)["items"].(map[string]any)["maxLength"] != float64(64) {
		t.Fatal("selector exclusion length changed")
	}
	if got := schemas["UsageTimeSelection"]["properties"].(map[string]any)["timezone"].(map[string]any)["maxLength"]; got != float64(255) {
		t.Fatalf("timezone maxLength = %v, want 255", got)
	}
}

// usageWorstRow applies a conservative independent upper bound to every field
// that the wire accepts. It deliberately does not claim that one stored row can
// reach all of these values at once:
//
//   - upstream_model and effective_upstream are 256 printable ASCII bytes
//     (validUpstreamModel); "<" is the worst JSON escape (6 wire bytes each),
//     so each such field is at most 1,536 escaped bytes. Request-level fields
//     and every unit's upstream_model all use it.
//   - started_at is RFC3339Nano output of any stored non-negative int64
//     millisecond value, at most 29 bytes; dispatch_at, finished_at and
//     first_byte_at use RFC3339 at most 25 bytes. Store accepts these values
//     even though the v3 decoders only accept four-digit years, so this bounds
//     Core output (the object the 256 KiB check measures), not accepted input.
//   - error_code, request_id and session_hash are ASCII-constrained and cannot
//     grow under escaping; provider/model/endpoint ids are 64 ASCII bytes.
//   - selection_generation is strconv.FormatInt of a positive int64, so its
//     real maximum is 19 digits (9223372036854775807).
//   - each sample counter is either a JS-safe integer (16 digits) or null
//     (omitted as unknown). known and unknown are independent 16-digit maxima;
//     their sum is not JS-safe, so candidate is null. Both wire validators only
//     compare the trio when all three are non-null. A producible row has at
//     most four candidate samples, so this is an independent wire bound.
//   - integer metric values are JS-safe (16 bytes). The six ratio/average
//     values are bounded only by the client's finite non-negative check, whose
//     longest rendering is MaxFloat64 (23 bytes); a stored ratio or average is
//     always shorter, so this too is an independent wire bound.
//   - availability uses the longest enum spelling "numeric_unavailable" (19
//     bytes) with a present value. Core couples that availability to a null
//     value, but neither wire validator does, so this is an independent wire
//     bound; numeric_unavailable+value is 10 bytes longer than available+value.
//   - enum and boolean spellings use their longest accepted value. In particular
//     dispatch_started=false is one byte longer than true: at most one of the
//     four units can be the real final try, so an independent bound may set all
//     four false. A four-attempt request also cannot simultaneously be a zero-
//     attempt "all_cooling" parent and carry positive usage, but the fixture
//     mixes field maxima deliberately and is not a producible row.
//
// The single producible row is smaller: sample counts are bounded by its four
// units, and one row cannot carry all integer maxima plus the largest float in
// every metric at once. Four units are the real ceiling for a route with
// attempts=4; the fixture is a conservative independent upper bound.
func usageWorstRow(units int) UsageRequestRow {
	const safe = int64(9007199254740991)
	optional := func(value string) *string { return &value }
	available := store.UsageAvailability("numeric_unavailable")
	// candidate_samples stays nil because known+unknown already exceeds the
	// JS-safe maximum; each of those two counters is at its 16-digit bound.
	metric := func(value float64) store.UsageMetric {
		return store.UsageMetric{Value: &value, KnownSamples: ptr(float64(safe)), CandidateSamples: nil, UnknownSamples: ptr(float64(safe)), Availability: available}
	}
	integer := func() store.UsageMetric { return metric(float64(safe)) }
	rational := func() store.UsageMetric { return metric(math.MaxFloat64) }
	usage := Usage{PromptTokens: ptr(safe), CachedTokens: ptr(safe), OutputTokens: ptr(safe), State: ptr("complete")}
	row := UsageRequestRow{
		Request: RoutingRequest{
			ActiveProvider: ptr(strings.Repeat("a", 64)), EffectiveProvider: ptr(strings.Repeat("b", 64)),
			EffectiveUpstream: ptr(strings.Repeat("<", 256)), AttemptCount: 4, FailoverState: "all_cooling",
			Model: strings.Repeat("m", 64), Endpoint: strings.Repeat("e", 64), Provider: strings.Repeat("p", 64),
			Turn: "continuation", Decision: "follow_after_failure", SelectionGeneration: "9223372036854775807",
			UpstreamStatus: ptr(safe), RequestID: strings.Repeat("c", 32), SessionHash: strings.Repeat("d", 64),
			UpstreamModel: strings.Repeat("<", 256), StartedAt: usageWorstMillisecondInstant,
			DispatchAt: optional(usageWorstMillisecondRFC3339), FinishedAt: optional(usageWorstMillisecondRFC3339),
			FirstByteAt: optional(usageWorstMillisecondRFC3339), DurationMS: ptr(safe), TTFTMS: ptr(safe),
			Status: "interrupted", ErrorCode: ptr(strings.Repeat("x", 64)),
			CommitState: "unknown", Usage: usage,
		},
		Metrics: store.UsageMetrics{
			LogicalRequests: integer(), Completed: integer(), Failed: integer(), Cancelled: integer(), Interrupted: integer(),
			Inflight: integer(), RetrySucceeded: integer(), RetryUnknown: integer(), DispatchConfirmed: integer(), DispatchFalse: integer(),
			DispatchUnknown: integer(), DispatchCoverage: rational(), AttemptFailed: integer(), AttemptCancelled: integer(), AttemptInterrupted: integer(),
			Input: integer(), Output: integer(), Cached: integer(), KnownTokens: integer(), InputOutputCoverage: rational(),
			CacheRate: rational(), LogicalElapsed: rational(), AttemptTTFT: rational(), Throughput: rational(),
		},
		LogicalElapsedMS: ptr(safe), LogicalElapsedAvailability: available,
	}
	for i := 0; i < units; i++ {
		number := int64(i + 1)
		row.MatchingUnits = append(row.MatchingUnits, store.UsageUnitView{
			Number: &number, Provider: ptr(strings.Repeat("p", 63) + string(rune('a'+i))),
			Model: ptr(strings.Repeat("m", 64)), UpstreamModel: ptr(strings.Repeat("<", 256)),
			DispatchStarted: ptr(false), EvidenceSource: "observed",
		})
	}
	return row
}

// usageLongestResolvableTimezone is the longest IANA name the embedded tzdata
// accepts (32 bytes), so it is the longest timezone a real resolved query can
// carry. usageWorstWireTimezone is the 255-byte non-control string the
// decode/OpenAPI boundary would accept; it is only an independent wire bound,
// and "<" is the worst JSON escape (6 wire bytes per input byte); other
// multibyte characters are at most 2 wire bytes per input byte. The test
// measures the envelope with both.
const usageLongestResolvableTimezone = "America/Argentina/ComodRivadavia"

var usageWorstWireTimezone = strings.Repeat("<", 255)

// usageWorstQuery fills the resolved query to the wire maxima: three "other"
// selectors with the full twenty 64-byte exclusions (their charset cannot
// escape), all fixed filter fields and boundary strings at millisecond precision
// (canonical RFC3339Nano with a real offset is at most 29 bytes).
func usageWorstQuery(timezone string) store.UsageQuery {
	other := func() store.UsageSelector {
		excluded := make([]string, 20)
		for i := range excluded {
			excluded[i] = strings.Repeat("q", 63) + string(rune('a'+i))
		}
		return store.UsageSelector{Mode: "other", Excluded: excluded}
	}
	return store.UsageQuery{
		Time: store.UsageTimeSelection{
			Kind: "custom", Timezone: timezone,
			From: "2025-11-01T23:59:58.999-03:00", To: "2025-11-01T23:59:59.999-03:00",
		},
		Endpoint: other(), Provider: other(), Model: other(),
		Status: "interrupted", ErrorCode: strings.Repeat("x", 64), SessionHash: strings.Repeat("d", 64),
		Bucket: "hour", Sort: "dispatch",
	}
}

// usageWorstMillisecondInstant and usageWorstMillisecondRFC3339 bound what Core
// can emit for any stored non-negative int64 millisecond value: Format with
// time.RFC3339Nano yields at most 29 bytes (nine-digit year plus
// milliseconds) and Format(time.RFC3339) at most 25. The v3 response decoders
// accept only four-digit years (24/20 bytes), so these values are an
// independent upper bound on Core output rather than a page they would accept.
var (
	usageWorstMillisecondInstant = time.UnixMilli(math.MaxInt64).UTC().Format(time.RFC3339Nano)
	usageWorstMillisecondRFC3339 = time.UnixMilli(math.MaxInt64).UTC().Format(time.RFC3339)
)

// usageWorstNanosecondInstant bounds the two read timestamps, which are
// time.Now values rather than stored milliseconds: four-digit year, full
// nine-digit fraction, 30 bytes. resolved_from/resolved_to start from stored
// milliseconds and use usageWorstMillisecondInstant.
const usageWorstNanosecondInstant = "9999-12-31T23:59:59.999999999Z"

// usageWorstPage bounds the metadata, filter/query and cursor envelope with an
// empty item array. ServerEpoch and timezone use independent wire bounds from
// OpenAPI rather than their usual runtime values (server_epoch is a 36-byte UUID
// at runtime, bounded here by its 64-byte schema maximum and worst escaping);
// the cursor is the 2,048-byte maximum the Core can encode; and the response is
// a bare json.Marshal blob (http.ResponseWriter adds no newline).
func usageWorstPage(items []UsageRequestRow, timezone string) UsageRequestPage {
	return UsageRequestPage{
		ServerEpoch: strings.Repeat("<", 64), QueryIdentity: strings.Repeat("a", 64),
		ResolvedFrom: usageWorstMillisecondInstant, ResolvedTo: usageWorstMillisecondInstant,
		Timezone: timezone, ReadStarted: usageWorstNanosecondInstant,
		ReadFinished: usageWorstNanosecondInstant, ResolvedQuery: usageWorstQuery(timezone),
		Coverage: UsageCoverage{DetailRetentionHours: 72, TerminalCap: nil, HistoryRetentionDays: 1000, Live: true, Completeness: "unknown", Evidence: "utc_72h_detail_plus_1000d_facts"},
		Items:    items, NextCursor: ptr(strings.Repeat("z", 2048)),
	}
}

// The page response keeps its fixed 256 KiB budget with four matching units.
// The retired fixture used unescaped "u" upstream models and a 64-digit
// generation, so it measured 7,697 bytes and its assertion passed without ever
// exercising JSON escaping; no RED can be manufactured for that gap. Re-escaping
// only its six upstream strings reproduces the reviewer's 15,377 bytes. This
// corrected fixture applies an independent field bound to everything and
// measures 15,742 bytes. One such row plus the full 2,048-byte cursor envelope
// fits, the exact floor count fits and N+1 overflows, and 100 such rows do not
// fit. The existing reduce-rows-and-continue mechanism remains the correct
// bound; no limit is raised here.
func TestUsageFourUnitRowFitsPageBudget(t *testing.T) {
	if MaxUsageResponseBytes != 256<<10 {
		t.Fatalf("usage page budget = %d, want the unchanged 256 KiB", MaxUsageResponseBytes)
	}
	rows := usageWorstRow(4)
	two := usageWorstRow(2)
	rowsRaw, err := json.Marshal(rows)
	if err != nil {
		t.Fatal(err)
	}
	twoRaw, err := json.Marshal(two)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("conservative worst row bytes: 2 units=%d 4 units=%d delta=%d", len(twoRaw), len(rowsRaw), len(rowsRaw)-len(twoRaw))
	if !bytes.Contains(rowsRaw, []byte(`\u003c\u003c`)) {
		t.Fatal("worst fixture does not exercise JSON escaping")
	}
	if got, want := bytes.Count(rowsRaw, []byte(`\u003c`)), 6*256; got != want {
		t.Fatalf("escaped upstream characters = %d, want %d", got, want)
	}
	if !bytes.Contains(rowsRaw, []byte(`"selection_generation":"9223372036854775807"`)) {
		t.Fatal("worst fixture does not carry the 19-digit generation maximum")
	}
	if len(rowsRaw) < 15000 {
		t.Fatalf("escaped four-unit row = %d bytes, want >= 15000", len(rowsRaw))
	}
	if delta := len(rowsRaw) - len(twoRaw); delta < 3500 {
		t.Fatalf("two added escaped units add %d bytes, want at least 3500", delta)
	}

	// EnvelopeA uses the longest resolvable zone; EnvelopeB uses the full
	// 255-byte non-control wire bound, which no Core-resolved query can reach.
	envelopeA := usageWorstPage([]UsageRequestRow{}, usageLongestResolvableTimezone)
	envelopeB := usageWorstPage([]UsageRequestRow{}, usageWorstWireTimezone)
	envelopeARaw, err := json.Marshal(envelopeA)
	if err != nil {
		t.Fatal(err)
	}
	envelopeBRaw, err := json.Marshal(envelopeB)
	if err != nil {
		t.Fatal(err)
	}
	envelopeRaw := envelopeARaw
	if len(envelopeBRaw) > len(envelopeRaw) {
		envelopeRaw = envelopeBRaw
	}
	t.Logf("empty-page envelope: resolvable zone=%d bytes, wire-bound zone=%d bytes, cursor=2048", len(envelopeARaw), len(envelopeBRaw))
	if got, want := len(envelopeRaw), len(envelopeBRaw); got != want {
		t.Fatalf("wire-bound envelope %d is not the measured maximum %d", want, got)
	}
	if len(envelopeRaw)+len(rowsRaw) > MaxUsageResponseBytes {
		t.Fatalf("one worst row + envelope = %d + %d exceeds the %d page budget", len(rowsRaw), len(envelopeRaw), MaxUsageResponseBytes)
	}
	if !bytes.Contains(envelopeRaw, []byte(`"next_cursor":"`+strings.Repeat("z", 2048)+`"`)) || bytes.HasSuffix(envelopeRaw, []byte("\n")) {
		t.Fatal("envelope does not carry the 2,048-byte cursor or has an unexpected trailing newline")
	}

	// N identical conservative rows add N row blobs and N-1 array separators to
	// the empty-item envelope, which already counts the array brackets. The
	// calculated N fits; N+1 appends one row+separator and overflows.
	rowsFit := (MaxUsageResponseBytes - len(envelopeRaw) + 1) / (len(rowsRaw) + 1)
	fitting := usageWorstPage(make([]UsageRequestRow, rowsFit), usageWorstWireTimezone)
	for i := range fitting.Items {
		fitting.Items[i] = rows
	}
	fittingRaw, err := json.Marshal(fitting)
	if err != nil {
		t.Fatal(err)
	}
	overflow := usageWorstPage(make([]UsageRequestRow, rowsFit+1), usageWorstWireTimezone)
	for i := range overflow.Items {
		overflow.Items[i] = rows
	}
	overflowRaw, err := json.Marshal(overflow)
	if err != nil {
		t.Fatal(err)
	}
	if rowsFit < 1 || len(fittingRaw) > MaxUsageResponseBytes || len(overflowRaw) <= MaxUsageResponseBytes {
		t.Fatalf("rowsFit=%d fitting=%d overflow=%d budget=%d", rowsFit, len(fittingRaw), len(overflowRaw), MaxUsageResponseBytes)
	}
	t.Logf("conservative rows per 256 KiB page = %d (%d bytes); %d rows = %d bytes", rowsFit, len(fittingRaw), rowsFit+1, len(overflowRaw))

	page := usageWorstPage(make([]UsageRequestRow, 0, 100), usageWorstWireTimezone)
	for i := 0; i < 100; i++ {
		page.Items = append(page.Items, rows)
	}
	pageRaw, err := json.Marshal(page)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("100 worst rows = %d bytes; budget = %d", len(pageRaw), MaxUsageResponseBytes)
	if len(pageRaw) <= MaxUsageResponseBytes {
		t.Fatal("worst-case 100-row page unexpectedly fits; the shrink proof no longer covers four units")
	}
}

// Core emits terminal_cap as null and both consumers require it; an integer
// alternative in the schema would advertise a value no producer can send.
func TestUsageCoverageTerminalCapIsNullOnly(t *testing.T) {
	schemas, err := parseOpenAPISchemas(readOpenAPI(t))
	if err != nil {
		t.Fatal(err)
	}
	coverage, ok := schemas["UsageCoverage"]
	if !ok {
		t.Fatal("UsageCoverage schema missing")
	}
	properties := coverage["properties"].(map[string]any)
	terminal, ok := properties["terminal_cap"].(map[string]any)
	if !ok || len(terminal) != 1 || terminal["type"] != "null" {
		t.Fatalf("terminal_cap schema = %+v", terminal)
	}
}
