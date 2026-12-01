package control

// The snapshot capacity wire contract shared by the control document and the
// snapshot producer task. These types only describe the JSON shape; the
// engine projection and snapshot attachment are owned by that task and are
// deliberately absent here. Lists are bounded by the producer: holds at 256,
// rates at the four private-document rules.
type Capacity struct {
	Scopes     []CapacityScope `json:"scopes"`
	Holds      []CapacityHold  `json:"holds"`
	HoldsTotal int             `json:"holds_total"`
}

// CapacityScope is one provider or model scope that declares a limit. Model is
// null for a provider-only scope. Concurrency is null when only rate rules are
// configured; rates is always an array (possibly empty).
type CapacityScope struct {
	Provider    string               `json:"provider"`
	Model       *string              `json:"model"`
	Concurrency *CapacityConcurrency `json:"concurrency"`
	Rates       []CapacityRate       `json:"rates"`
	Waiting     int                  `json:"waiting"`
	RetryAt     *string              `json:"retry_at"`
}

type CapacityConcurrency struct {
	Limit       int `json:"limit"`
	InFlight    int `json:"in_flight"`
	StrongHolds int `json:"strong_holds"`
	WeakHolds   int `json:"weak_holds"`
}

// CapacityRate is one declared rate rule and its current window usage. Used is
// null when the total is an unresolved token estimate; a request reservation is
// exact and stays a number. EstimatedUsed is the current meter while that token
// reservation is pending and is absent once usage is exact. Snapshot responses
// emit it only for clients that opt in with CapacityEstimateHeader.
type CapacityRate struct {
	Unit          string `json:"unit"`
	Per           string `json:"per"`
	Limit         int64  `json:"limit"`
	Used          *int64 `json:"used"`
	EstimatedUsed *int64 `json:"estimated_used,omitempty"`
}

// CapacityHold is one session+route cache hold. ExpiresAt is the natural cache
// expiry that ends the hold.
type CapacityHold struct {
	SessionHash string `json:"session_hash"`
	Endpoint    string `json:"endpoint"`
	Provider    string `json:"provider"`
	Model       string `json:"model"`
	Strength    string `json:"strength"`
	ExpiresAt   string `json:"expires_at"`
}
