// Package control owns the bounded authenticated control API. Snapshot reads
// serialize only the producer cache; mutations delegate to the session owner.
package control

import "encoding/json"

const APIVersion = 3
const (
	DataStateReady       = "ready"
	DataStateUnavailable = "unavailable"
)

// Snapshot is the complete redacted wire projection. Unknown counters stay null.
type Snapshot struct {
	Core                    *CoreIdentity      `json:"core,omitempty"`
	CoreBuild               CoreBuild          `json:"core_build"`
	APIVersion              int                `json:"api_version"`
	ServerEpoch             string             `json:"server_epoch"`
	Sequence                string             `json:"sequence"`
	GeneratedAt             string             `json:"generated_at"`
	ConfigRevision          string             `json:"config_revision"`
	DataState               string             `json:"data_state"`
	Status                  Status             `json:"status"`
	Settings                Settings           `json:"settings"`
	Providers               []ProviderConfig   `json:"providers"`
	Endpoints               []EndpointConfig   `json:"endpoints"`
	Selections              []SelectionSummary `json:"selections"`
	Sessions                []RoutingSession   `json:"sessions"`
	RecentRequests          []RoutingRequest   `json:"recent_requests"`
	RouteStats              []RouteStats       `json:"route_stats"`
	RouteStatsWindowSeconds int64              `json:"route_stats_window_seconds"`
	Counts                  Counts             `json:"counts"`
	UsageTodayUTC           *UsageToday        `json:"usage_today_utc"`
	Truncated               Truncated          `json:"truncated"`
	// Capacity is the additive provider/model limit observation. It is absent
	// from older producers; a current producer always sends the object, whose
	// holds list is bounded at 256 rows.
	Capacity *Capacity `json:"capacity,omitempty"`
	// AllocationWaiting is the pre-admission capacity wait collection. It is
	// omitted (never null) when observation is unavailable or the route does
	// not reach allocation; a present object with empty items is the known
	// "no wait" state. It carries no durable row and does not enter counts.
	AllocationWaiting *AllocationWaiting `json:"allocation_waiting,omitempty"`
}

type CoreIdentity struct {
	PID       int    `json:"pid"`
	StartedAt int64  `json:"started_at"`
	Version   string `json:"version"`
	Commit    string `json:"commit"`
	Test      bool   `json:"test"`
	State     string `json:"state"`
}

type SelectionSummary struct {
	Endpoint          string            `json:"endpoint"`
	Current           string            `json:"current"`
	Generation        string            `json:"generation"`
	SelectedAt        string            `json:"selected_at"`
	Default           string            `json:"default"`
	ResetFrom         *string           `json:"reset_from"`
	FinishingSessions map[string]int64  `json:"finishing_sessions"`
	Routing           *SelectionRouting `json:"routing,omitempty"`
	// Allocation replaces Routing for allocation routes. It is omitted on old
	// producers and on legacy selections.
	Allocation *AllocationPreview `json:"allocation,omitempty"`
}

// Internal selection cells use the empty ID for absence; v3 exposes JSON null.
func (s SelectionSummary) MarshalJSON() ([]byte, error) {
	type fields SelectionSummary
	var current, fallback *string
	if s.Current != "" {
		current = &s.Current
	}
	if s.Default != "" {
		fallback = &s.Default
	}
	return json.Marshal(struct {
		fields
		Current *string `json:"current"`
		Default *string `json:"default"`
	}{fields(s), current, fallback})
}

type ProviderStats struct {
	Provider              string   `json:"provider"`
	Requests              int64    `json:"requests"`
	Errors                int64    `json:"errors"`
	CompleteUsageRequests int64    `json:"complete_usage_requests"`
	UnknownUsageRequests  int64    `json:"unknown_usage_requests"`
	PromptTokens          *int64   `json:"prompt_tokens"`
	CachedTokens          *int64   `json:"cached_tokens"`
	OutputTokens          *int64   `json:"output_tokens"`
	CacheHitRate          *float64 `json:"cache_hit_rate"`
}
type ProviderConfig struct {
	Preset           *string `json:"preset"`
	BaseURL          string  `json:"base_url"`
	CacheTTLSeconds  int     `json:"cache_ttl_seconds"`
	ID               string  `json:"id"`
	Name             string  `json:"name"`
	API              string  `json:"api"`
	CredentialSource string  `json:"credential_source"`
	// AdditionalProtocols is the additive multi-protocol declaration. It is
	// omitted for every single-protocol provider so older consumers and
	// snapshots keep their exact shape.
	AdditionalProtocols []string `json:"additional_protocols,omitempty"`
	CredentialState     string   `json:"credential_state,omitempty"`
	// QuotaFrozenUntil is the additive account-wide quota freeze horizon for
	// this provider's current provider/origin/credential identity. It is
	// present only while one confirmed runtime freeze actively blocks the
	// account, and is omitted otherwise (including after a recovery probe).
	// It never changes the quota report, its window percentages or routing.
	QuotaFrozenUntil string        `json:"quota_frozen_until,omitempty"`
	Models           []ModelConfig `json:"models"`
}
type ModelConfig struct {
	Upstream     string `json:"upstream"`
	ID           string `json:"id"`
	ContextLimit int64  `json:"context_limit"`
	OutputLimit  int64  `json:"output_limit"`
	// Capabilities is the additive provider-model projection of the actually
	// effective capability plus refreshed upstream evidence. An older producer
	// omits it entirely.
	Capabilities *ModelCapabilities `json:"capabilities,omitempty"`
	// ResponsesOnly is the saved model-scope routing requirement. It is omitted
	// when false so a single-protocol snapshot keeps its previous shape.
	ResponsesOnly bool `json:"responses_only,omitempty"`
}

// ModelCapabilities is the provider-detail capability projection. Images is
// the resolved startup image declaration, not a route admission decision.
// ImageUpstream and modalities are the provider model-list
// declaration; nil means unknown. Timestamps describe the last successful and
// failed startup refresh, never a credential or request.
type ModelCapabilities struct {
	Tools            bool      `json:"tools"`
	Images           bool      `json:"images"`
	Reasoning        bool      `json:"reasoning"`
	ImageUpstream    *bool     `json:"image_upstream"`
	InputModalities  *[]string `json:"input_modalities"`
	OutputModalities *[]string `json:"output_modalities"`
	RefreshedAt      *string   `json:"refreshed_at,omitempty"`
	FailedAt         *string   `json:"failed_at,omitempty"`
	RefreshError     string    `json:"refresh_error,omitempty"`
}
type EndpointConfig struct {
	Models       []string              `json:"models"`
	Model        string                `json:"model"`
	ID           string                `json:"id"`
	Default      string                `json:"default"`
	Upstreams    []UpstreamConfig      `json:"upstreams"`
	ContextLimit int64                 `json:"context_limit"`
	OutputLimit  int64                 `json:"output_limit"`
	Capabilities *EndpointCapabilities `json:"capabilities,omitempty"`
	// OpenCodeLimit is the conservative client budget an OpenCode writer may
	// publish. Older v3 producers omit it; input is absent when any selectable
	// instance leaves the prompt budget undeclared.
	OpenCodeLimit *OpenCodeLimit `json:"open_code_limit,omitempty"`
}

// OpenCodeLimit carries the same shape in the control snapshot and in the
// OpenCode model fragment. Context and output are conservative minima across
// every statically selectable instance; input is present only when all of them
// declare one.
type OpenCodeLimit struct {
	Context int64  `json:"context"`
	Input   *int64 `json:"input,omitempty"`
	Output  int64  `json:"output"`
}

// EndpointCapabilities is the capability set the published graph actually
// advertises for this endpoint. It is the online counterpart of the OpenCode
// fragment, so a client can reject a disk candidate whose capabilities are not
// active yet. Strict instance endpoints advertise images off even when declared.
type EndpointCapabilities struct {
	Tools     bool `json:"tools"`
	Images    bool `json:"images"`
	Reasoning bool `json:"reasoning"`
}
type UpstreamConfig struct {
	Provider string `json:"provider"`
	Model    string `json:"model"`
}
type CoreBuild struct {
	Version string `json:"version"`
	Commit  string `json:"commit"`
}
type Status struct {
	Ready             bool  `json:"ready"`
	TelemetryDegraded bool  `json:"telemetry_degraded"`
	InflightRequests  int64 `json:"inflight_requests"`
}
type Settings struct {
	ConfigPath  string `json:"config_path"`
	DataAddr    string `json:"data_addr"`
	ControlAddr string `json:"control_addr"`
}
type RoutingSession struct {
	Model            string `json:"model"`
	Endpoint         string `json:"endpoint"`
	Provider         string `json:"provider"`
	SessionHash      string `json:"session_hash"`
	CreatedAt        string `json:"created_at"`
	LastActivityAt   string `json:"last_activity_at"`
	InflightRequests int64  `json:"inflight_requests"`
	// Allocation is a durable observation, not a preview or a promise about
	// the next request. Old rows stay absent.
	Allocation *AllocationObservation `json:"allocation,omitempty"`
}
type RoutingRequest struct {
	ActiveProvider      *string `json:"active_provider,omitempty"`
	EffectiveProvider   *string `json:"effective_provider,omitempty"`
	EffectiveUpstream   *string `json:"effective_upstream,omitempty"`
	AttemptCount        int64   `json:"attempt_count,omitempty"`
	FailoverState       string  `json:"failover_state,omitempty"`
	Model               string  `json:"model"`
	Endpoint            string  `json:"endpoint"`
	Provider            string  `json:"provider"`
	Turn                string  `json:"turn"`
	Decision            string  `json:"decision"`
	SelectionGeneration string  `json:"selection_generation"`
	UpstreamStatus      *int64  `json:"upstream_status"`
	RequestID           string  `json:"request_id"`
	SessionHash         string  `json:"session_hash"`
	UpstreamModel       string  `json:"upstream_model"`
	StartedAt           string  `json:"started_at"`
	DispatchAt          *string `json:"dispatch_at"`
	FinishedAt          *string `json:"finished_at"`
	FirstByteAt         *string `json:"first_byte_at"`
	DurationMS          *int64  `json:"duration_ms"`
	TTFTMS              *int64  `json:"ttft_ms"`
	// FirstTextAtMS and AnswerGenerationMS are the trial answer-window facts.
	// They stay absent for legacy rows and for unknown eligibility; an explicit
	// zero is a real observation, never the same thing as absent.
	FirstTextAtMS      *int64  `json:"first_text_at_ms,omitempty"`
	AnswerGenerationMS *int64  `json:"answer_generation_ms,omitempty"`
	Status             string  `json:"status"`
	ErrorCode          *string `json:"error_code"`
	CommitState        string  `json:"commit_state"`
	Usage              Usage   `json:"usage"`
	// Allocation is the same read-only observation shape as sessions and
	// request detail.
	Allocation *AllocationObservation `json:"allocation,omitempty"`
	// ClientSession is the optional request-scoped logical client session. It is
	// omitted for every legacy/unknown record and never used as identity.
	ClientSession *ClientSession `json:"client_session,omitempty"`
	// Routing-extension facts are additive and omitted when unknown.
	PatienceWaitMS        *int64  `json:"patience_wait_ms,omitempty"`
	ImageFallback         *string `json:"image_fallback,omitempty"`
	ImagesDescribed       *int64  `json:"images_described,omitempty"`
	ImagesDescribedCached *int64  `json:"images_described_cached,omitempty"`
	DescriberProviderID   *string `json:"describer_provider_id,omitempty"`
	DescriberModelID      *string `json:"describer_model_id,omitempty"`
	DescriberPromptTokens *int64  `json:"describer_prompt_tokens,omitempty"`
	DescriberOutputTokens *int64  `json:"describer_output_tokens,omitempty"`
	DescriberMS           *int64  `json:"describer_ms,omitempty"`
	CtxSystemTokens       *int64  `json:"ctx_system_tokens,omitempty"`
	CtxToolsTokens        *int64  `json:"ctx_tools_tokens,omitempty"`
	CtxReadTokens         *int64  `json:"ctx_read_tokens,omitempty"`
	CtxToolResultTokens   *int64  `json:"ctx_tool_result_tokens,omitempty"`
	CtxConversationTokens *int64  `json:"ctx_conversation_tokens,omitempty"`
	CtxImageTokens        *int64  `json:"ctx_image_tokens,omitempty"`
}

// ClientSession is the request-scoped logical client session observation. Both
// members are present together; omission means unknown.
type ClientSession struct {
	Client string `json:"client"`
	ID     string `json:"id"`
}

type Usage struct {
	PromptTokens *int64  `json:"prompt_tokens"`
	CachedTokens *int64  `json:"cached_tokens"`
	OutputTokens *int64  `json:"output_tokens"`
	State        *string `json:"state"`
	// ReasoningTokens is the upstream-reported hidden reasoning count. Absent
	// means not reported, which is unknown and never zero.
	ReasoningTokens *int64 `json:"reasoning_tokens,omitempty"`
}
type Counts struct {
	SessionsTotal         *int64 `json:"sessions_total"`
	RequestsRetainedTotal *int64 `json:"requests_retained_total"`
}
type UsageToday struct {
	Providers []ProviderStats `json:"providers"`
	Day       string          `json:"day"`
	Coverage  string          `json:"coverage"`
}
type Truncated struct {
	RouteStats bool `json:"route_stats"`
	Sessions   bool `json:"sessions"`
	Requests   bool `json:"requests"`
}

type RouteStats struct {
	Endpoint              string `json:"endpoint"`
	Provider              string `json:"provider"`
	Model                 string `json:"model"`
	Requests              int64  `json:"requests"`
	UsageCompleteRequests int64  `json:"usage_complete_requests"`
	PromptTokens          int64  `json:"prompt_tokens"`
	CachedTokens          int64  `json:"cached_tokens"`
	SpeedRequests         int64  `json:"speed_requests"`
	SpeedOutputTokens     int64  `json:"speed_output_tokens"`
	GenerationMS          int64  `json:"generation_ms"`
	// AnswerSpeedRequests, AnswerSpeedOutputTokens and AnswerGenerationMS are
	// the trial additive answer-window totals. They are always present on a
	// current producer; an older producer omits all three together, which the
	// GUI treats as unsupported rather than as a real zero sample.
	AnswerSpeedRequests     int64 `json:"answer_speed_requests"`
	AnswerSpeedOutputTokens int64 `json:"answer_speed_output_tokens"`
	AnswerGenerationMS      int64 `json:"answer_generation_ms"`
}
