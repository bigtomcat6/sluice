// Package capacity owns provider and model capacity limits and the in-memory
// capacity engine. This file holds the shared vocabulary and frozen bounds; it
// has no engine state.
package capacity

import "time"

// Unit selects what a rate rule counts.
type Unit string

const (
	UnitRequests Unit = "requests"
	UnitTokens   Unit = "tokens"
)

// Window selects the sliding rate window length.
type Window string

const (
	PerSecond Window = "second"
	PerMinute Window = "minute"
)

// Duration returns 1s for PerSecond and 1m for PerMinute. Unknown values map to
// zero so a value that never passed configuration validation cannot silently
// become a real window.
func (w Window) Duration() time.Duration {
	switch w {
	case PerSecond:
		return time.Second
	case PerMinute:
		return time.Minute
	}
	return 0
}

// Rate is one sliding-window rule.
type Rate struct {
	Unit  Unit
	Per   Window
	Limit int64
}

// Limits is the capacity declared for one scope. Concurrency 0 means unlimited;
// an empty Rates slice means no rate rules.
type Limits struct {
	Concurrency int
	Rates       []Rate
}

// IsZero reports whether the scope declares no limit at all.
func (l Limits) IsZero() bool { return l.Concurrency == 0 && len(l.Rates) == 0 }

// ScopeKey identifies a limited scope. An empty Model is the provider scope;
// otherwise Model is the public model ID.
type ScopeKey struct {
	Provider, Model string
}

// Config holds only the scopes that declare limits.
type Config map[ScopeKey]Limits

// UpstreamConfig is the current origin projection, including disabled traffic.
// Existing tickets retain their original group across publications.
type UpstreamConfig struct {
	AccountExclusive  bool
	ProviderUpstreams map[string]string
}

const (
	MaxConcurrency   = 1024
	MaxRates         = 4
	MaxRequestRate   = 1_000_000
	MaxTokenRate     = 1_000_000_000
	StrongHoldMax    = 60 * time.Second
	BucketsPerWindow = 100
)
