// Package quota reads vendor subscription allowance independently of routing.
package quota

import "time"

type Report struct {
	Provider        string     `json:"provider"`
	Vendor          string     `json:"vendor"`
	ConfigRevision  string     `json:"config_revision"`
	Status          string     `json:"status"`
	CheckedAt       time.Time  `json:"checked_at"`
	UpdatedAt       *time.Time `json:"updated_at"`
	ErrorCode       string     `json:"error_code,omitempty"`
	BindingRevision string     `json:"binding_revision,omitempty"`
	Plan            *Plan      `json:"plan"`
	Windows         []Window   `json:"windows"`
	Balances        []Balance  `json:"balances"`
	// Exhaustion is derived by the control response, not stored in a reader's
	// cached observation. It is explicitly null when no badge is warranted.
	Exhaustion *Exhaustion `json:"exhaustion"`
	// InformationalWindow is a control-response projection, not part of a
	// cached observation: the single display-only window moved out of Windows
	// so an older GUI that caps Mistral at one window still decodes the report.
	// Omitted when the report has no informational window.
	InformationalWindow *Window `json:"informational_window,omitempty"`
	// ReadStart is process-local ordering evidence: the fence stamped when the
	// shared read actually reached the vendor, after its queue and pre-send
	// checks. It lets the account freeze reject a report older than the newest
	// denial without confusing a read merely admitted earlier. Zero means the
	// producer modelled no send; it never crosses the wire.
	ReadStart ReadFence `json:"-"`
	// ReadDiscarded marks a start retained for spacing only: this caller
	// could not validate or await the corresponding vendor observation.
	ReadDiscarded bool `json:"-"`
}
type Plan struct {
	ID       string     `json:"id"`
	ResetsAt *time.Time `json:"resets_at"`
	// AutoRenew is the subscription renewal state at ResetsAt. Omitted means
	// the vendor gave no clear evidence; it is never inferred from routing or
	// balance data.
	AutoRenew *bool `json:"auto_renew,omitempty"`
}
type Window struct {
	ID              string        `json:"id"`
	Unit            string        `json:"unit"`
	Used            *float64      `json:"used"`
	Limit           *float64      `json:"limit"`
	Remaining       *float64      `json:"remaining"`
	UsedPercent     *float64      `json:"used_percent"`
	Limited         *bool         `json:"limited"`
	ResetsAt        *time.Time    `json:"resets_at"`
	LimitSource     string        `json:"limit_source,omitempty"`
	ByModel         *[]ModelUsage `json:"by_model,omitempty"`
	DurationSeconds *int64        `json:"duration_seconds,omitempty"`
	ResetMode       string        `json:"reset_mode,omitempty"`
	UsedExact       string        `json:"used_exact,omitempty"`
	LimitExact      string        `json:"limit_exact,omitempty"`
	RemainingExact  string        `json:"remaining_exact,omitempty"`
	UpdatedAt       *time.Time    `json:"updated_at,omitempty"`
	// Currency is the vendor's uppercase three-letter billing currency for a
	// unit:"currency" window. Omitted means the vendor did not name one.
	Currency string `json:"currency,omitempty"`
	// PaygEnabled is the effective pay-as-you-go state. Omitted means unknown;
	// an explicit false is the only state in which numeric exhaustion proves a
	// hard stop.
	PaygEnabled *bool `json:"payg_enabled,omitempty"`
	// Informational marks a display-only window the saved credential does not
	// spend, such as the other Mistral monthly budget. It never sets Limited,
	// drives exhaustion, freezes an account or enters quota sampling.
	Informational bool `json:"informational,omitempty"`
	// usedSource and limitSource keep a reader's exact JSON decimals for the
	// opt-in 429 margin comparison when the vendor report otherwise exposes
	// only rounded float projections. They never cross the wire and the strict
	// badge never consults them.
	usedSource  string
	limitSource string
	// vendorExhausted records the vendor's own exhaustion evidence for an AMD
	// window whose numeric limit and remainder were replaced by a manual display
	// cap. It is process-local only: the local cap must neither raise an
	// exhaustion badge nor erase the vendor's stop. It is never serialized.
	vendorExhausted bool
}

// ModelUsage is one vendor-reported per-model row of a quota window. It is a
// bounded observation, never a routing input.
type ModelUsage struct {
	Model       string  `json:"model"`
	Requests    int64   `json:"requests"`
	TotalTokens int64   `json:"total_tokens"`
	Cost        float64 `json:"cost"`
}
type Balance struct {
	ID           string     `json:"id"`
	Unit         string     `json:"unit"`
	Remaining    *float64   `json:"remaining"`
	ExactDecimal string     `json:"exact_decimal,omitempty"`
	UpdatedAt    *time.Time `json:"updated_at,omitempty"`
}
