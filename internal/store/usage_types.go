package store

// UsageTimeSelection is the caller's time choice. From and To are present only
// for custom ranges and are RFC3339 boundaries with the zone's real offset.
type UsageTimeSelection struct {
	Kind     string `json:"kind"`
	Timezone string `json:"timezone"`
	From     string `json:"from,omitempty"`
	To       string `json:"to,omitempty"`
}

// UsageSelector selects one identity value, the Unknown bucket, or all known
// values except a bounded explicit exclusion set.
type UsageSelector struct {
	Mode     string   `json:"mode"`
	Key      string   `json:"key,omitempty"`
	Excluded []string `json:"excluded,omitempty"`
}

// UsageQuery is the shared strict query shape. ResolveUsageQuery validates and
// canonicalizes it before any store read.
type UsageQuery struct {
	Time        UsageTimeSelection `json:"time"`
	Endpoint    UsageSelector      `json:"endpoint"`
	Provider    UsageSelector      `json:"provider"`
	Model       UsageSelector      `json:"model"`
	Status      string             `json:"status,omitempty"`
	ErrorCode   string             `json:"error_code,omitempty"`
	SessionHash string             `json:"session_hash,omitempty"`
	Bucket      string             `json:"bucket"`
	Sort        string             `json:"sort"`
}

// UsageBucket is one displayed bucket. Time keys are UTC milliseconds; Label is
// rendered in the query zone with the actual offset, which keeps a repeated
// local hour distinguishable.
type UsageBucket struct {
	FromMS int64  `json:"from_ms"`
	ToMS   int64  `json:"to_ms"`
	Label  string `json:"label"`
}

// UsageScope is a successfully resolved absolute query. Query.Time is always a
// custom selection so later pages and exports can reuse the frozen boundary.
type UsageScope struct {
	Query   UsageQuery    `json:"query"`
	FromMS  int64         `json:"from_ms"`
	ToMS    int64         `json:"to_ms"`
	Buckets []UsageBucket `json:"buckets"`
	// NowMS is the single resolved read time. Retention, detail bounds and
	// cache readiness are judged against it rather than a second wall clock.
	NowMS int64 `json:"now_ms"`
}

// UsagePageInput binds a page to one resolved scope and stable key.
type UsagePageInput struct {
	Scope       UsageScope `json:"scope"`
	Limit       int        `json:"limit"`
	AfterTimeMS *int64     `json:"after_time_ms,omitempty"`
	AfterID     string     `json:"after_id,omitempty"`
}

// UsageAvailability separates real zeroes and empty candidate sets from
// unknown evidence and values that cannot be represented as a JS safe integer.
type UsageAvailability string

const (
	usageAvailable          UsageAvailability = "available"
	usagePartial            UsageAvailability = "partial"
	usageEmpty              UsageAvailability = "empty"
	usageUnknown            UsageAvailability = "unknown"
	usageNumericUnavailable UsageAvailability = "numeric_unavailable"
)

// UsageMetric is one value plus its evidence counts. Samples and Value are
// nullable independently: a missing Value never erases a safe sample count.
type UsageMetric struct {
	Value            *float64          `json:"value"`
	KnownSamples     *float64          `json:"known_samples"`
	CandidateSamples *float64          `json:"candidate_samples"`
	UnknownSamples   *float64          `json:"unknown_samples"`
	Availability     UsageAvailability `json:"availability"`
}

// UsageMetrics is the complete aggregate and per-request metric projection.
type UsageMetrics struct {
	LogicalRequests     UsageMetric `json:"logical_requests"`
	Completed           UsageMetric `json:"completed"`
	Failed              UsageMetric `json:"failed"`
	Cancelled           UsageMetric `json:"cancelled"`
	Interrupted         UsageMetric `json:"interrupted"`
	Inflight            UsageMetric `json:"inflight"`
	RetrySucceeded      UsageMetric `json:"retry_succeeded"`
	RetryUnknown        UsageMetric `json:"retry_unknown"`
	DispatchConfirmed   UsageMetric `json:"dispatch_confirmed"`
	DispatchFalse       UsageMetric `json:"dispatch_false"`
	DispatchUnknown     UsageMetric `json:"dispatch_unknown"`
	DispatchCoverage    UsageMetric `json:"dispatch_coverage"`
	AttemptFailed       UsageMetric `json:"attempt_failed"`
	AttemptCancelled    UsageMetric `json:"attempt_cancelled"`
	AttemptInterrupted  UsageMetric `json:"attempt_interrupted"`
	Input               UsageMetric `json:"input"`
	Output              UsageMetric `json:"output"`
	Cached              UsageMetric `json:"cached"`
	KnownTokens         UsageMetric `json:"known_tokens"`
	InputOutputCoverage UsageMetric `json:"input_output_coverage"`
	CacheRate           UsageMetric `json:"cache_rate"`
	LogicalElapsed      UsageMetric `json:"logical_elapsed"`
	AttemptTTFT         UsageMetric `json:"attempt_ttft"`
	Throughput          UsageMetric `json:"throughput"`
	// AnswerThroughput is the trial answer-text rate. Its samples require one
	// authenticated text stream, a same-observation reasoning token pair and a
	// frozen answer window; an unknown value never becomes zero.
	AnswerThroughput UsageMetric `json:"answer_throughput"`
}

// UsageUnitView is one matched dispatch unit in list/detail output. Number is
// nil for a legacy single-dispatch parent compatibility unit.
type UsageUnitView struct {
	Number          *int64  `json:"number"`
	Provider        *string `json:"provider"`
	Model           *string `json:"model"`
	UpstreamModel   *string `json:"upstream_model"`
	DispatchStarted *bool   `json:"dispatch_started"`
	EvidenceSource  string  `json:"evidence_source"`
}

// UsageRow is one logical request plus its matching-unit projection.
type UsageRow struct {
	Request                    TurnRequestRecord `json:"request"`
	MatchingUnits              []UsageUnitView   `json:"matching_units"`
	Metrics                    UsageMetrics      `json:"metrics"`
	LogicalElapsedMS           *int64            `json:"logical_elapsed_ms"`
	LogicalElapsedAvailability UsageAvailability `json:"logical_elapsed_availability"`
}

// UsageTrendMetrics is the compact projection a series point needs.
type UsageTrendMetrics struct {
	LogicalRequests    *float64          `json:"logical_requests"`
	DispatchConfirmed  *float64          `json:"dispatch_confirmed"`
	DispatchUnknown    *float64          `json:"dispatch_unknown"`
	CountsAvailability UsageAvailability `json:"counts_availability"`
	Input              UsageMetric       `json:"input"`
	Output             UsageMetric       `json:"output"`
	KnownTokens        UsageMetric       `json:"known_tokens"`
}

// UsageRankMetrics is the compact projection one ranking row needs.
type UsageRankMetrics struct {
	LogicalRequests    *float64          `json:"logical_requests"`
	DispatchConfirmed  *float64          `json:"dispatch_confirmed"`
	DispatchFalse      *float64          `json:"dispatch_false"`
	DispatchUnknown    *float64          `json:"dispatch_unknown"`
	CountsAvailability UsageAvailability `json:"counts_availability"`
	Input              UsageMetric       `json:"input"`
	Output             UsageMetric       `json:"output"`
	Cached             UsageMetric       `json:"cached"`
	KnownTokens        UsageMetric       `json:"known_tokens"`
}

// UsageSeries is one bucket's compact counters.
type UsageSeries struct {
	Bucket  UsageBucket       `json:"bucket"`
	Metrics UsageTrendMetrics `json:"metrics"`
	Approx  bool              `json:"approx"`
}

// UsageRank is one provider, model or endpoint ranking row.
type UsageRank struct {
	Selector UsageSelector    `json:"selector"`
	Metrics  UsageRankMetrics `json:"metrics"`
}

// UsageRanking is a bounded top-20 plus Other and Unknown list.
type UsageRanking struct {
	Items        []UsageRank       `json:"items"`
	Availability UsageAvailability `json:"availability"`
}

// UsageAggregate is a consistent summary read.
type UsageAggregate struct {
	Metrics   UsageMetrics  `json:"metrics"`
	Series    []UsageSeries `json:"series"`
	Providers UsageRanking  `json:"providers"`
	Models    UsageRanking  `json:"models"`
	Endpoints UsageRanking  `json:"endpoints"`
	// Approx is true when the aggregate includes an archived half-hour bucket
	// split by a query boundary. It never marks unknown evidence as known.
	Approx bool `json:"approx"`
	// DataVersion identifies the exact source revisions read. It is wire
	// metadata, not a filter or an approximation claim.
	DataVersion string `json:"-"`
}

// UsagePage is one logical request page. Cursor signing and epoch ownership stay
// in the control layer.
type UsagePage struct {
	Items []UsageRow `json:"items"`
	More  bool       `json:"more"`
}
