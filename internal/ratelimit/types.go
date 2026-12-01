package ratelimit

import "time"

const (
	maxEntries = 4096
	maxAge     = 60 * time.Second
)

// Target is the complete observation scope. Revision isolates one published
// routing view; provider and wire model never merge across versions or families.
type Target struct {
	Revision, ProviderID, UpstreamModel string
}

// Number distinguishes an observed zero from an absent or invalid value.
type Number struct {
	Value int64
	Known bool
}

// Window is one rate-limit bucket. A zero ResetAt means the reset time is
// unknown, so the window can never be used.
type Window struct {
	Limit, Remaining Number
	ResetAt          time.Time
}

// Observation is one response's parsed headers. ObservedAt is the local receipt
// time, not proof of server-side ordering.
type Observation struct {
	ObservedAt                      time.Time
	Requests, Tokens, ProjectTokens Window
}
