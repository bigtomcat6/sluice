// Package quotavalue turns durable quota samples into per-cycle value
// estimates. It is pure: the caller resolves provider credentials and prices,
// and the store preloads enough history for cycle comparison. Reads must come
// from one quota sequence; the store never mixes incarnations when building
// Evidence.
package quotavalue

// Evidence is one window's ordered sampling history for one provider account.
// Reads may be supplied in any order; Equal-timestamp reads keep their input
// order. Extra reads outside the requested display range are expected: they are
// what make a historical reference possible. Active reports whether the store
// selected the provider's still-current incarnation; a retired sequence keeps
// all readings but must not drive a live forecast or current catalog prices.
type Evidence struct {
	SequenceID int64  `json:"-"` // Internal SQLite incarnation, never a control API field.
	Provider   string `json:"provider"`
	Vendor     string `json:"vendor"`
	Window     string `json:"window"`
	Active     bool   `json:"active"`
	Reads      []Read `json:"reads"`
}

// Choice names one selectable provider window. The control layer uses it for
// discovery; it carries no observation.
type Choice struct {
	Provider string `json:"provider"`
	Vendor   string `json:"vendor"`
	Window   string `json:"window"`
}

// Read is one successful quota sample. FromMS is the previous sample's
// checked_at_ms and is nil for the first read of a sequence. Deltas contain
// only terminal attempts that finished inside (FromMS, AtMS].
type Read struct {
	AtMS        int64        `json:"at_ms"`
	FromMS      *int64       `json:"from_ms"`
	Incomplete  bool         `json:"incomplete"`
	Observation *Observation `json:"observation"`
	Deltas      []Delta      `json:"deltas"`
}

// Observation is this window's level at one read. Nil stays unknown; Used and
// UsedPercent are never invented from one another.
type Observation struct {
	Unit        string   `json:"unit"`
	Currency    string   `json:"currency"`
	Used        *float64 `json:"used"`
	Limit       *float64 `json:"limit"`
	UsedPercent *float64 `json:"used_percent"`
	ResetMS     *int64   `json:"reset_ms"`
}

// Delta is one deduped endpoint/model/UTC-half-hour usage group. Prompt
// includes cached tokens. Cached is nil when every request in the group has an
// unknown cache split; CachedUnknown says how many requests that was.
type Delta struct {
	ModelID         string `json:"model_id"`
	Upstream        string `json:"upstream"`
	BucketMS        int64  `json:"bucket_ms"`
	Requests        int64  `json:"requests"`
	CachedUnknown   int64  `json:"cached_unknown"`
	IncompleteUsage int64  `json:"incomplete_usage"`
	Failed          int64  `json:"failed"`
	Prompt          *int64 `json:"prompt"`
	Cached          *int64 `json:"cached"`
	Output          *int64 `json:"output"`
}

// PriceLookup resolves the price that was effective for one model, upstream
// spelling and UTC half-hour bucket. It returns zero Quotes when nothing is
// known. The lookup owns model mapping and effective-date selection.
type PriceLookup func(modelID, upstream string, bucketMS int64) Quotes

// Quotes carries three independent bases in price per million tokens. Provider
// is the provider's own USD list price; Low and High are the mapped DeepSeek
// CNY low-peak and high-peak official prices. Any nil field means unknown.
type Quotes struct {
	Provider *Rate `json:"provider"`
	Low      *Rate `json:"low"`
	High     *Rate `json:"high"`
}

// Rate is one dated price basis. Input is uncached prompt input, Hit is cached
// prompt input, and Output is completion output, all per million tokens.
// EffectiveMS is the date from which this rate applies.
type Rate struct {
	Input       *float64 `json:"input"`
	Hit         *float64 `json:"hit"`
	Output      *float64 `json:"output"`
	EffectiveMS int64    `json:"effective_ms"`
	Source      string   `json:"source"`
}

// Result is the complete fixed-price/token view for one window. All unknown
// values are explicit nulls, and every slice is non-nil in a returned Result.
type Result struct {
	Provider    string          `json:"provider"`
	Vendor      string          `json:"vendor"`
	Window      string          `json:"window"`
	WindowInfo  WindowInfo      `json:"window_info"`
	FromMS      int64           `json:"from_ms"`
	ToMS        int64           `json:"to_ms"`
	AsOfMS      int64           `json:"as_of_ms"`
	Currency    string          `json:"currency"`
	PriceBasis  string          `json:"price_basis"`
	Current     *Current        `json:"current"`
	Cycles      []Cycle         `json:"cycles"`
	Estimate    EstimateSummary `json:"estimate"`
	Limitations []string        `json:"limitations"`
	// Trial is optional feature-gate metadata. Estimate leaves it nil; the
	// control root may set it while the value view itself is still a trial.
	Trial *bool `json:"trial"`
}

// WindowInfo describes the reader-proven window rather than a guessed vendor
// convention. An unknown duration keeps observations available but suppresses
// value estimation.
type WindowInfo struct {
	Mechanism  string `json:"mechanism"`
	Period     string `json:"period"`
	DurationMS int64  `json:"duration_ms"`
}

// Cycle is one observed quota period. Money and Tokens are the cycle's own
// usage totals. Estimate is the full-window projection for this cycle, if its
// own measurements are usable.
type Cycle struct {
	StartMS        int64          `json:"start_ms"`
	EndMS          int64          `json:"end_ms"`
	ResetMS        *int64         `json:"reset_ms"`
	InProgress     bool           `json:"in_progress"`
	Unit           string         `json:"unit"`
	Limit          *float64       `json:"limit"`
	Used           *float64       `json:"used"`
	UsedPercent    *float64       `json:"used_percent"`
	AdvancePercent *float64       `json:"advance_percent"`
	Resolution     *float64       `json:"resolution"`
	Flags          []string       `json:"flags"`
	Tokens         TokenSplit     `json:"tokens"`
	DeepSeek       MoneySplit     `json:"deepseek"`
	Provider       MoneySplit     `json:"provider"`
	Estimate       *CycleEstimate `json:"estimate"`
}

// TokenSplit separates the three token classes the chart must show. Input is
// uncached prompt input; Cached and Output are as reported. Total is prompt
// plus output. Missing means some usage group had no token fact at all.
type TokenSplit struct {
	Input           *int64 `json:"input"`
	Cached          *int64 `json:"cached"`
	Output          *int64 `json:"output"`
	Total           *int64 `json:"total"`
	Unpriced        *int64 `json:"unpriced"`
	Missing         bool   `json:"missing"`
	Requests        int64  `json:"requests"`
	Failed          int64  `json:"failed"`
	IncompleteUsage int64  `json:"incomplete_usage"`
	CachedUnknown   int64  `json:"cached_unknown"`
}

// MoneySplit is one price basis's used amount. For DeepSeek, Value applies the
// bucket's peak state, Low is all-low, and High is all-high. Provider has only
// Value. Unused is filled from the applicable full-window estimate.
type MoneySplit struct {
	Currency       string   `json:"currency"`
	Value          *float64 `json:"value"`
	Low            *float64 `json:"low"`
	High           *float64 `json:"high"`
	Unused         *float64 `json:"unused"`
	Complete       bool     `json:"complete"`
	UnpricedTokens *int64   `json:"unpriced_tokens"`
}

// CycleEstimate is this cycle's own full-window projection in both units.
type CycleEstimate struct {
	Money  *Band      `json:"money"`
	Tokens *TokenBand `json:"tokens"`
}

// Band is a money estimate with its uncertainty interval. Low is the lower
// denominator bound; High is null when the subtractive denominator is not
// positive.
type Band struct {
	Value float64  `json:"value"`
	Low   *float64 `json:"low"`
	High  *float64 `json:"high"`
}

// TokenBand is the token projection. Values are rounded to whole tokens.
type TokenBand struct {
	Value int64  `json:"value"`
	Low   *int64 `json:"low"`
	High  *int64 `json:"high"`
}

// Current is the in-progress cycle plus its forecast and chart.
type Current struct {
	Cycle    Cycle        `json:"cycle"`
	Forecast Forecast     `json:"forecast"`
	Chart    []ChartPoint `json:"chart"`
}

// Forecast projects measured usage to the reset deadline. Measured is true
// only when at least two observations provide a real elapsed interval; a
// measured zero is therefore distinct from unknown.
type Forecast struct {
	State              string   `json:"state"`
	Measured           bool     `json:"measured"`
	ExhaustsAtMS       *int64   `json:"exhausts_at_ms"`
	AtResetUsed        *float64 `json:"at_reset_used"`
	AtResetUsedPercent *float64 `json:"at_reset_used_percent"`
	AtResetValue       *float64 `json:"at_reset_value"`
	RemainingPercent   *float64 `json:"remaining_percent"`
	RemainingValue     *float64 `json:"remaining_value"`
	RemainingTokens    *int64   `json:"remaining_tokens"`
	Speed              Speed    `json:"speed"`
}

// Speed is the measured rate in the window's natural unit.
type Speed struct {
	Unit     string   `json:"unit"`
	Percent  *float64 `json:"percent"`
	Value    *float64 `json:"value"`
	Currency string   `json:"currency"`
	Tokens   *float64 `json:"tokens"`
}

// ChartPoint is one current-cycle observation. Value and Tokens are cumulative
// from the cycle's first observation, never extrapolated backwards.
type ChartPoint struct {
	AtMS        int64    `json:"at_ms"`
	UsedPercent *float64 `json:"used_percent"`
	Value       *float64 `json:"value"`
	Currency    string   `json:"currency"`
	Tokens      *int64   `json:"tokens"`
}

// EstimateSummary is the combined and selected full-window conclusion. The selected
// Full is the one and only number used for the graph's "full" line and the
// conclusion; it is never recomputed by the client.
type EstimateSummary struct {
	Combined    *Combined  `json:"combined"`
	Full        *Full      `json:"full"`
	Reference   *Reference `json:"reference"`
	DiffPercent *float64   `json:"diff_percent"`
	Conclusion  string     `json:"conclusion"`
}

// Combined is the pooled eligible-cycle estimate: sum of value over sum of
// normalized advance.
type Combined struct {
	Money           *Band      `json:"money"`
	Tokens          *TokenBand `json:"tokens"`
	Cycles          int        `json:"cycles"`
	CurrentIncluded bool       `json:"current_included"`
	StartMS         *int64     `json:"start_ms"`
	EndMS           *int64     `json:"end_ms"`
}

// Full is the selected full-window estimate and the cycles that produced it.
type Full struct {
	Money  *Band      `json:"money"`
	Tokens *TokenBand `json:"tokens"`
	Source string     `json:"source"`
}

// Reference is the comparison value: a published vendor figure or a median of
// eligible prior same-length cycles. Tokens is filled only when the official
// money value can be converted through the current provider token composition.
type Reference struct {
	Type       string  `json:"type"`
	Value      float64 `json:"value"`
	Currency   string  `json:"currency"`
	Source     string  `json:"source"`
	SourceDate string  `json:"source_date"`
	Tokens     *int64  `json:"tokens"`
	Cycles     int     `json:"cycles"`
}

const (
	ConclusionNormal       = "normal"
	ConclusionReduced      = "reduced"
	ConclusionInsufficient = "insufficient"

	FlagLowUsage     = "low_usage"
	FlagExternal     = "external"
	FlagUnknownUsage = "unknown_usage"
	FlagGap          = "gap"
	FlagSliding      = "sliding"

	PriceBasisProvider       = "provider"
	PriceBasisDeepSeek       = "deepseek_low"
	PriceBasisNone           = "none"
	ReferenceOfficial        = "official"
	ReferenceHistory         = "history"
	ForecastExhausts         = "exhausts"
	ForecastRemains          = "remains"
	ForecastUnknown          = "unknown"
	SpeedHour                = "hour"
	SpeedDay                 = "day"
	MechanismRolling         = "rolling"
	MechanismAnchored        = "anchored"
	MechanismUnknown         = "unknown"
	PeriodFiveHour           = "five_hour"
	PeriodDaily              = "daily"
	PeriodWeekly             = "weekly"
	PeriodMonthly            = "monthly"
	PeriodUnknown            = "unknown"
	CurrencyUSD              = "USD"
	CurrencyCNY              = "CNY"
	maxSafeInteger     int64 = 1<<53 - 1
)
