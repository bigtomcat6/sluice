// Package journal owns one Core instance's bounded masking record: a durable,
// private UTC-day summary log, the bounded in-memory details that back the
// optional payload/reveal views, and the strict queries over both.
//
// It is a child of the privacy package so it can use the frozen request types,
// but privacy deliberately does not import it. The business path (Begin,
// Prepared, Dispatched, Finish) only copies bounded values and never waits for
// disk; durability happens on one writer goroutine. A record summary contains
// only allowlisted, already-safe fields: never an original value, request or
// response body, URL, arbitrary header, raw error or file path.
package journal

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
	"time"

	"sluice/internal/privacy"
)

// Approved production bounds. The queue and the day budget are the design's
// fixed numbers; the detail budgets are the request-scoped memory caps.
const (
	productionQueueCapacity = 256
	productionRetainDays    = 30
	productionDiskBytes     = int64(100 << 20)
	productionMemoryRecords = 512

	maxRecordValues     = 256
	productionSnips     = 400
	productionBodies    = 100
	productionBodyBytes = int64(4 << 20)
	// productionDetailBytes bounds completed entries by their compressed body
	// storage. productionInflightBytes separately bounds the uncompressed copy an
	// open ticket owns, so a busy request period cannot evict finished records and
	// a full completed store cannot deny a live request its transient copy.
	productionDetailBytes   = int64(16 << 20)
	productionInflightBytes = int64(64 << 20)

	// maxCloseJoin bounds the shutdown join when the caller supplies no
	// deadline of its own.
	maxCloseJoin = 10 * time.Second

	defaultPageLimit = 50
	maxPageLimit     = 200
	maxPageBytes     = 256 << 10

	maxRecordIDBytes = 128
	maxCursorBytes   = 256
	maxFilterBytes   = 128
	maxSessionBytes  = 16
	maxSnipBytes     = 512
	maxErrorCode     = 64

	dayFilePrefix   = "masking-"
	dayFileSuffix   = ".jsonl"
	runMarkerName   = "run.open"
	diskLineVersion = 1
	cursorPrefix    = "v1"
)

// Fixed action names. They are the privacy package's wire actions, repeated
// here so a record can be read without importing the masking engine.
const (
	actionMask  = "mask"
	actionWarn  = "warn"
	actionBlock = "block"

	agentUnknown = "unknown"
	errorUnknown = "unknown"
)

// knownAgents is the complete recognized agent classification. A value outside
// this fixed set is stored as agentUnknown: the journal never persists an
// arbitrary caller string, header or user agent, however harmless it looks.
// Task 12 is the producer and may only pass one of these names.
var knownAgents = map[string]struct{}{
	agentUnknown:  {},
	"claude-code": {},
	"codex":       {},
	"cursor":      {},
	"cline":       {},
	"continue":    {},
	"opencode":    {},
	"aider":       {},
	"gemini-cli":  {},
}

// knownErrorCodes is the complete set of error codes the data path may report:
// the privacy service codes, the gateway relay/validation codes and the four
// app dispatch codes. A lowercase token that is not one of these is stored as
// errorUnknown. An allowlist (not a "safe grammar" check) keeps a lowercase
// secret from being persisted just because it happens to be valid syntax.
var knownErrorCodes = map[string]struct{}{
	// internal/privacy/errors.go
	"privacy_invalid_request":           {},
	"privacy_revision_conflict":         {},
	"privacy_configuration_unavailable": {},
	"privacy_repair_key_not_allowed":    {},
	"privacy_repair_key_required":       {},
	"privacy_canceled":                  {},
	"privacy_invalid_key_purpose":       {},
	"privacy_invalid_assembly":          {},
	"privacy_blocked":                   {},
	"privacy_payload_too_large":         {},
	"privacy_timeout":                   {},
	"privacy_cleanup_pending":           {},
	// internal/gateway/relay.go and validate.go
	"invalid_request_id":           {},
	"sse_event_too_large":          {},
	"nonstream_response_too_large": {},
	"stream_truncated":             {},
	"stream_failed":                {},
	"upstream_auth_failed":         {},
	"upstream_rate_limited":        {},
	"upstream_rejected":            {},
	"context_length_exceeded":      {},
	"upstream_unavailable":         {},
	"upstream_read_failed":         {},
	"upstream_timeout":             {},
	"downstream_write_failed":      {},
	"cancelled":                    {},
	"transform_failed":             {},
	"upstream_protocol_mismatch":   {},
	"unsupported_feature":          {},
	"unsupported_content":          {},
	"invalid_tool_history":         {},
	// internal/app dispatch facts
	"link_not_found":         {},
	"inbound_rejected":       {},
	"provider_capacity_full": {},
	"quota_account_frozen":   {},
}

// Coverage is the explicit completeness of a requested range. It is never
// inferred from an empty result: unavailable means the journal cannot prove
// anything durable, partial means at least one known gap or eviction boundary.
type Coverage string

const (
	CoverageComplete    Coverage = "complete"
	CoveragePartial     Coverage = "partial"
	CoverageUnavailable Coverage = "unavailable"
)

// Fixed error codes. They carry no path, OS detail, input value or record
// content and are the only failures this package returns.
const (
	CodeInvalidAssembly = "privacy_invalid_assembly"
	CodeInvalid         = "privacy_journal_invalid_request"
	CodeCanceled        = "privacy_canceled"
	CodeTimeout         = "privacy_timeout"
	CodeUnavailable     = "privacy_journal_unavailable"
	CodeNotFound        = "privacy_journal_not_found"
	CodeTooLarge        = "privacy_journal_payload_too_large"
)

// Error is a fixed-code journal failure.
type Error struct {
	Code string
}

func (e *Error) Error() string {
	if e == nil || e.Code == "" {
		return "privacy journal error"
	}
	return e.Code
}

func (e *Error) String() string { return e.Error() }

func (e *Error) GoString() string {
	if e == nil {
		return "journal.Error<nil>"
	}
	return "journal.Error{Code:" + e.Code + "}"
}

// Sentinels returned by the query and lifecycle surface. Callers compare them
// with errors.Is; a mapped HTTP status is owned by the control layer.
var (
	ErrInvalid     = &Error{Code: CodeInvalid}
	ErrCanceled    = &Error{Code: CodeCanceled}
	ErrTimeout     = &Error{Code: CodeTimeout}
	ErrUnavailable = &Error{Code: CodeUnavailable}
	ErrNotFound    = &Error{Code: CodeNotFound}
	ErrTooLarge    = &Error{Code: CodeTooLarge}
)

// Counts are the independent request totals. Masked, Warned and Blocked sum the
// hit occurrences of each action (a hit's Count is how many times that
// observation happened), so a value observed by two different sources, or the
// same placeholder seen more than once, is never erased; only Restored is a
// canonical map sum, i.e. once per placeholder.
type Counts struct {
	Masked   uint64 `json:"masked"`
	Warned   uint64 `json:"warned"`
	Blocked  uint64 `json:"blocked"`
	Restored uint64 `json:"restored"`
}

func (c Counts) add(other Counts) Counts {
	return Counts{
		Masked:   c.Masked + other.Masked,
		Warned:   c.Warned + other.Warned,
		Blocked:  c.Blocked + other.Blocked,
		Restored: c.Restored + other.Restored,
	}
}

// Record is one request's durable summary. ModelArtifact is null when no model
// was selected; a model failure still keeps the frozen expected identity. The
// two durations are null when Prepare was never called and 0 when it measured
// zero. The two statuses are the actual upstream/downstream states, null when
// there was none; never an internal 499 or an expected status.
type Record struct {
	ID             string                 `json:"id"`
	Time           time.Time              `json:"time"`
	Link           string                 `json:"link"`
	Provider       string                 `json:"provider"`
	Model          string                 `json:"model"`
	Session        string                 `json:"session"`
	Agent          string                 `json:"agent"`
	PolicyRevision string                 `json:"policy_revision"`
	ModelArtifact  *privacy.ModelIdentity `json:"model_artifact"`
	// ActualModelArtifact is the optional engine that produced this request's
	// final attempt when it differs from the frozen policy ModelArtifact. It is
	// omitted on the unchanged Go path.
	ActualModelArtifact *privacy.ModelIdentity `json:"actual_model_artifact,omitempty"`
	Counts              Counts                 `json:"counts"`
	Values              []privacy.Hit          `json:"values"`
	ExtraValues         int                    `json:"extra_values"`
	Truncated           bool                   `json:"truncated"`
	MaskingUS           *int64                 `json:"masking_us"`
	ModelWaitUS         *int64                 `json:"model_wait_us"`
	DispatchAttempted   bool                   `json:"dispatch_attempted"`
	ErrorCode           string                 `json:"error_code"`
	UpstreamStatus      *int                   `json:"upstream_status"`
	DownstreamStatus    *int                   `json:"downstream_status"`
	PayloadAvailable    bool                   `json:"payload_available"`
	// ReusedTexts is how many texts took their model detection from
	// ReusedModelArtifact's cache instead of the final prepared attempt's
	// current detector. Both fields are omitted when nothing was reused; they
	// never contain request text, values or positions.
	ReusedTexts         int                    `json:"reused_texts,omitempty"`
	ReusedModelArtifact *privacy.ModelIdentity `json:"reused_model_artifact,omitempty"`

	// agg is the bounded per-record aggregation of every hit occurrence. It is
	// not part of the record wire: it is persisted next to the record line and
	// carried by the in-memory overlay so the summary distributions stay exact
	// after the 256-row detail cut and after a reopen.
	agg recordAgg
}

// WithoutReuseDetails returns the legacy record wire shape used by an older
// strict GUI: the additive reuse facts are omitted exactly as when nothing was
// reused. It copies only the bounded record value.
func (r Record) WithoutReuseDetails() Record {
	r.ReusedTexts = 0
	r.ReusedModelArtifact = nil
	return r
}

// WithoutModelEngineDetails returns the baseline record shape for a client that
// did not send the versioned privacy-wire opt-in: the actual engine identity and
// the engine marker inside any bound identity are omitted. A frozen policy
// identity normally has no engine, but this copy makes the legacy shape explicit.
func (r Record) WithoutModelEngineDetails() Record {
	r.ActualModelArtifact = nil
	if r.ModelArtifact != nil {
		identity := *r.ModelArtifact
		identity.Engine = ""
		r.ModelArtifact = &identity
	}
	if r.ReusedModelArtifact != nil {
		identity := *r.ReusedModelArtifact
		identity.Engine = ""
		r.ReusedModelArtifact = &identity
	}
	return r
}

// Outcome is the app's final observation for one ticket. It intentionally has
// no body field: the payload detail is cloned from Prepared before Close.
type Outcome struct {
	FinishedAt        time.Time
	ErrorCode         string
	DispatchAttempted bool
	UpstreamStatus    *int
	DownstreamStatus  *int
	Restored          map[string]uint64
}

// Snip is one bounded masked context fragment. HitID names the record-local
// hit the fragment contains; the text is the already-masked outgoing text.
type Snip struct {
	HitID string `json:"hit_id"`
	Text  string `json:"text"`
}

// Payload is the sensitive in-memory detail of one record. It never formats
// its body: String and GoString report lengths only.
type Payload struct {
	Body  string `json:"body"`
	Snips []Snip `json:"snips"`
}

func (p Payload) String() string {
	return fmt.Sprintf("journal.Payload{body_len:%d snips:%d}", len(p.Body), len(p.Snips))
}

func (p Payload) GoString() string { return p.String() }

// Summary is the bounded aggregate of a requested day window. From/To describe
// the retained range actually observed, never a fabricated full-coverage
// window; distributions are capped independently and Truncated reports a cap.
type Summary struct {
	From             time.Time         `json:"from"`
	To               time.Time         `json:"to"`
	Coverage         Coverage          `json:"coverage"`
	Dropped          uint64            `json:"dropped"`
	RecordedRequests uint64            `json:"recorded_requests"`
	Counts           Counts            `json:"counts"`
	ByKind           map[string]uint64 `json:"by_kind"`
	BySource         map[string]uint64 `json:"by_source"`
	ByProvider       map[string]uint64 `json:"by_provider"`
	ByLink           map[string]uint64 `json:"by_link"`
	Truncated        bool              `json:"truncated"`
}

// Page is one strictly bounded record page. NextCursor is empty on the last
// page and Truncated also reports a page cut by the response budget.
type Page struct {
	Records    []Record `json:"records"`
	NextCursor string   `json:"next_cursor"`
	Truncated  bool     `json:"truncated"`
	Coverage   Coverage `json:"coverage"`
}

// WithoutReuseDetails returns the same page with the additive reuse facts
// removed from every record. The page bounds and order stay unchanged.
func (p Page) WithoutReuseDetails() Page {
	out := p
	if len(p.Records) == 0 {
		return out
	}
	out.Records = make([]Record, len(p.Records))
	for index, record := range p.Records {
		out.Records[index] = record.WithoutReuseDetails()
	}
	return out
}

// WithoutModelEngineDetails returns the same page without actual-engine facts.
func (p Page) WithoutModelEngineDetails() Page {
	out := p
	if len(p.Records) == 0 {
		return out
	}
	out.Records = make([]Record, len(p.Records))
	for index, record := range p.Records {
		out.Records[index] = record.WithoutModelEngineDetails()
	}
	return out
}

// Query is the complete strict record filter. Zero Limit selects the default
// page size, zero Days the full retention window.
type Query struct {
	Cursor   string
	Limit    int
	Days     int
	Provider string
	Model    string
	Link     string
	Kind     string
	By       string
	Action   string
}

// Options overrides production budgets for one instance. Zero values select
// the approved production numbers; only tests pass other values.
type Options struct {
	Now           func() time.Time
	QueueCapacity int
	RetainDays    int
	DiskBytes     int64
	Snips         int
	Bodies        int
	MaxBodyBytes  int64
	// DetailBytes bounds the completed detail store by compressed body storage.
	// It is independent of InflightBytes so a busy request period cannot evict
	// finished records.
	DetailBytes int64
	// InflightBytes bounds the uncompressed body, fragments and capture an open
	// ticket owns. A full completed store never reduces this transient allowance.
	InflightBytes int64
	MemoryRecords int

	// fs is the deterministic file seam for the ENOSPC/permission tests.
	// Production leaves it nil; it is not a general filesystem abstraction.
	fs *fileSystem
	// compress is the deterministic packer seam for tests that must hold one
	// compression. Production leaves it nil, which selects compressBody.
	compress func([]byte) []byte
}

type options struct {
	now           func() time.Time
	queueCapacity int
	retainDays    int
	diskBytes     int64
	snips         int
	bodies        int
	maxBodyBytes  int64
	detailBytes   int64
	inflightBytes int64
	memoryRecords int
	fs            *fileSystem
	compress      func([]byte) []byte
}

func (o Options) normalize() options {
	out := options{
		now:           o.Now,
		queueCapacity: o.QueueCapacity,
		retainDays:    o.RetainDays,
		diskBytes:     o.DiskBytes,
		snips:         o.Snips,
		bodies:        o.Bodies,
		maxBodyBytes:  o.MaxBodyBytes,
		detailBytes:   o.DetailBytes,
		inflightBytes: o.InflightBytes,
		memoryRecords: o.MemoryRecords,
		fs:            o.fs,
		compress:      o.compress,
	}
	if out.now == nil {
		out.now = time.Now
	}
	if out.queueCapacity <= 0 {
		out.queueCapacity = productionQueueCapacity
	}
	if out.retainDays <= 0 || out.retainDays > productionRetainDays {
		out.retainDays = productionRetainDays
	}
	if out.diskBytes <= 0 {
		out.diskBytes = productionDiskBytes
	}
	if out.snips <= 0 {
		out.snips = productionSnips
	}
	if out.bodies <= 0 {
		out.bodies = productionBodies
	}
	if out.maxBodyBytes <= 0 || out.maxBodyBytes > productionBodyBytes {
		out.maxBodyBytes = productionBodyBytes
	}
	if out.detailBytes <= 0 {
		out.detailBytes = productionDetailBytes
	}
	if out.inflightBytes <= 0 {
		out.inflightBytes = productionInflightBytes
	}
	if out.memoryRecords <= 0 {
		out.memoryRecords = productionMemoryRecords
	}
	return out
}

// startOfDayUTC is the UTC day bucket the storage and queries share.
func startOfDayUTC(t time.Time) time.Time {
	t = t.UTC()
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
}

// safeRecordID keeps a caller-provided request ID only when it is already a
// short, fixed, path-free token. Anything else is replaced by a derived stable
// token so an ID can never become a filename, URL segment or path.
func safeRecordID(raw string, unique func() uint64) string {
	if raw != "" && len(raw) <= maxRecordIDBytes && safeToken(raw) {
		return raw
	}
	sum := sha256.Sum256([]byte(raw))
	return "req-" + strconv.FormatUint(unique(), 36) + "-" + hex.EncodeToString(sum[:4])
}

// safeToken accepts only the fixed ID/cursor grammar: ASCII letters, digits,
// underscore, dash and dot, without a path separator or "..".
func safeToken(s string) bool {
	if s == "" || strings.Contains(s, "..") {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		case c == '_', c == '-', c == '.':
		default:
			return false
		}
	}
	return true
}

// safeSession is the short session identifier kept in a summary. Only a hex
// HMAC projection is stored; an unexpected value is dropped rather than
// persisted as arbitrary text.
func safeSession(raw string) string {
	if raw == "" {
		return ""
	}
	limit := len(raw)
	if limit > maxSessionBytes {
		limit = maxSessionBytes
	}
	out := make([]byte, 0, limit)
	for i := 0; i < limit; i++ {
		c := raw[i]
		if c >= 'A' && c <= 'F' {
			c += 'a' - 'A'
		}
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return ""
		}
		out = append(out, c)
	}
	return string(out)
}

// safeAgent maps a caller value onto the fixed recognized agent set or reports
// unknown. It never copies a header, user agent or arbitrary caller text, even
// when that text would be a perfectly safe-looking lowercase token.
func safeAgent(raw string) string {
	if _, ok := knownAgents[raw]; !ok {
		return agentUnknown
	}
	return raw
}

// safeErrorCode keeps only a recognized fixed error code and never a raw error
// string. Unknown values collapse to a fixed code instead of being persisted as
// arbitrary text.
func safeErrorCode(raw string) string {
	if raw == "" {
		return ""
	}
	if _, ok := knownErrorCodes[raw]; !ok {
		return errorUnknown
	}
	return raw
}

// safeStatus copies an actual HTTP status only when it is a plausible one. A
// nil or implausible value stays null instead of inventing a status.
func safeStatus(in *int) *int {
	if in == nil {
		return nil
	}
	value := *in
	if value < 100 || value > 599 {
		return nil
	}
	return &value
}

// countFromHits derives the independent totals and the bounded detail rows.
// Every hit occurrence is counted: a hit's Count is how many times that exact
// observation happened, and two rows sharing one placeholder but coming from
// different sources are two observations. Only the detail rows are cut at 256;
// the totals are computed from every hit and are never reduced by the cut.
func countFromHits(hits []privacy.Hit) (Counts, []privacy.Hit) {
	var counts Counts
	entries := make([]privacy.Hit, 0, len(hits))
	for _, hit := range hits {
		occurrences := hitOccurrences(hit)
		switch hit.Action {
		case actionMask:
			counts.Masked += occurrences
		case actionWarn:
			counts.Warned += occurrences
		case actionBlock:
			counts.Blocked += occurrences
		default:
			continue
		}
		entries = append(entries, hit)
	}
	return counts, entries
}

// hitOccurrences is the number of times one hit observation happened. A row
// always represents at least one occurrence, so a zero/absent engine count can
// never erase it.
func hitOccurrences(hit privacy.Hit) uint64 {
	if hit.Count <= 0 {
		return 1
	}
	return uint64(hit.Count)
}

// hitAgg is one bounded aggregate row: every occurrence of one (kind, source,
// action) triple. It is what keeps summary distributions exact when the visible
// detail rows were cut at 256.
type hitAgg struct {
	Kind   string `json:"kind"`
	By     string `json:"by"`
	Action string `json:"action"`
	Count  uint64 `json:"count"`
}

// recordAgg is the per-record bounded aggregation of every hit occurrence. The
// Entries list is capped like a summary distribution; any occurrence beyond the
// cap is still counted in the per-action remainder so a total stays exact while
// only the distribution reports truncation.
type recordAgg struct {
	Entries []hitAgg `json:"entries,omitempty"`
	Masked  uint64   `json:"masked,omitempty"`
	Warned  uint64   `json:"warned,omitempty"`
	Blocked uint64   `json:"blocked,omitempty"`
}

func (a recordAgg) empty() bool {
	return len(a.Entries) == 0 && a.Masked == 0 && a.Warned == 0 && a.Blocked == 0
}

func (a recordAgg) actionTotal(action string) uint64 {
	var total uint64
	for _, entry := range a.Entries {
		if entry.Action == action {
			total += entry.Count
		}
	}
	switch action {
	case actionMask:
		total += a.Masked
	case actionWarn:
		total += a.Warned
	case actionBlock:
		total += a.Blocked
	}
	return total
}

// aggregateHits folds every hit occurrence into the bounded per-record
// aggregation used by the durable summary and the live overlay.
func aggregateHits(hits []privacy.Hit) recordAgg {
	var agg recordAgg
	index := make(map[hitAgg]int, len(hits))
	for _, hit := range hits {
		if !actionNameOK(hit.Action) {
			continue
		}
		occurrences := hitOccurrences(hit)
		key := hitAgg{Kind: hit.Kind, By: hit.By, Action: hit.Action}
		if at, ok := index[key]; ok {
			agg.Entries[at].Count += occurrences
			continue
		}
		if len(agg.Entries) >= maxDistributionEntries {
			switch hit.Action {
			case actionMask:
				agg.Masked += occurrences
			case actionWarn:
				agg.Warned += occurrences
			case actionBlock:
				agg.Blocked += occurrences
			}
			continue
		}
		agg.Entries = append(agg.Entries, hitAgg{Kind: hit.Kind, By: hit.By, Action: hit.Action, Count: occurrences})
		index[key] = len(agg.Entries) - 1
	}
	return agg
}

// countFromAgg derives the totals from the persisted aggregation, so a record
// read back after a restart keeps the totals that were computed before the
// 256-row detail cut.
func countFromAgg(agg recordAgg) Counts {
	return Counts{
		Masked:  agg.actionTotal(actionMask),
		Warned:  agg.actionTotal(actionWarn),
		Blocked: agg.actionTotal(actionBlock),
	}
}

// recordCounts is the complete stored total of one record: the aggregation
// carries every hit occurrence and the restored total is the canonical map sum
// kept on the record itself.
func recordCounts(record Record) Counts {
	counts := countFromAgg(record.agg)
	counts.Restored = record.Counts.Restored
	return counts
}

// restoredTotal sums the canonical replacement acknowledgements exactly once
// per placeholder. A map cannot repeat a key, so this never multiplies rows.
func restoredTotal(restored map[string]uint64) uint64 {
	var total uint64
	for _, n := range restored {
		total += n
	}
	return total
}
