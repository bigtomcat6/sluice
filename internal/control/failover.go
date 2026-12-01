package control

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"

	"sluice/internal/capacity"
	"sluice/internal/credentials"
	"sluice/internal/health"
	"sluice/internal/routepolicy"
)

const FailoverCapabilitiesPath = "/api/v3/failover/capabilities"

var providerHealthPath = regexp.MustCompile(`^/api/v3/providers/([a-z0-9][a-z0-9._-]{0,63})/health$`)

type FailoverCapabilities struct {
	Version     int `json:"version"`
	MaxAttempts int `json:"max_attempts"`
	// DefaultAttempts and UnlimitedAttempts are the two policy choices a
	// client may offer directly: newly created routes default to 2 numeric
	// sends, while -1 means every distinct frozen candidate.
	DefaultAttempts   int   `json:"default_attempts,omitempty"`
	UnlimitedAttempts int   `json:"unlimited_attempts,omitempty"`
	RetryableStatuses []int `json:"retryable_statuses"`
	// Limits is the version 4 and newer provider/model capacity declaration.
	// Older feature versions omit it; the contract values are the private
	// document's exact frozen bounds.
	Limits *FailoverCapabilityLimits `json:"limits,omitempty"`
	// Allocation is the version 5 and newer allocation declaration. Version 4
	// and older feature versions omit it.
	Allocation *AllocationCapabilities `json:"allocation,omitempty"`
}

// FailoverCapabilityLimits declares the exact capacity bounds a client may
// offer. It is a feature declaration, not a runtime or quota observation.
type FailoverCapabilityLimits struct {
	Units                []string `json:"units"`
	Windows              []string `json:"windows"`
	MaxRates             int      `json:"max_rates"`
	MaxConcurrency       int      `json:"max_concurrency"`
	MaxGlobalConcurrency int      `json:"max_global_concurrency"`
}
type ProviderHealth struct {
	Provider       string               `json:"provider"`
	ConfigRevision string               `json:"config_revision"`
	ServerEpoch    string               `json:"server_epoch"`
	AsOf           string               `json:"as_of"`
	Observations   []health.Observation `json:"observations"`
	Truncated      bool                 `json:"truncated"`
}

func WithFailover(h http.Handler, read func(context.Context, string) (ProviderHealth, error)) http.Handler {
	h.(*Handler).providerHealth = read
	return h
}
func isFailoverPath(raw string) bool {
	return raw == FailoverCapabilitiesPath || providerHealthPath.MatchString(raw)
}

// failoverV2Statuses is the exact ascending unique v2 capability set. It is a
// declaration of possible switch eligibility, not an unconditional retry list.
func failoverV2Statuses() []int {
	statuses := []int{400, 401, 402, 403, 404, 408, 422, 429}
	for status := 500; status <= 599; status++ {
		statuses = append(statuses, status)
	}
	return statuses
}

func (h *Handler) serveFailover(w http.ResponseWriter, r *http.Request) {
	if h.providerHealth == nil {
		h.writeError(w, 404, "failover_unsupported")
		return
	}
	b, e := io.ReadAll(io.LimitReader(r.Body, 1))
	if e != nil || len(b) != 0 {
		h.writeError(w, 400, "invalid_request")
		return
	}
	var value any
	var err error
	bound := 4 << 10
	if r.RequestURI == FailoverCapabilitiesPath {
		value = FailoverCapabilities{Version: 6, MaxAttempts: 4, DefaultAttempts: 2, UnlimitedAttempts: routepolicy.UnlimitedAttempts, RetryableStatuses: failoverV2Statuses(),
			Limits:     &FailoverCapabilityLimits{Units: []string{string(capacity.UnitRequests), string(capacity.UnitTokens)}, Windows: []string{string(capacity.PerSecond), string(capacity.PerMinute)}, MaxRates: capacity.MaxRates, MaxConcurrency: capacity.MaxConcurrency, MaxGlobalConcurrency: credentials.MaxConcurrentRequestsLimit},
			Allocation: &AllocationCapabilities{Modes: []string{"sequential", "balanced"}, Scope: "actual_path", Retry429: "shared_attempts"}}
	} else {
		bound = 32 << 10
		value, err = h.providerHealth(r.Context(), providerHealthPath.FindStringSubmatch(r.RequestURI)[1])
	}
	if err != nil {
		var ce *ConfigError
		if errors.As(err, &ce) {
			h.writeConfigError(w, ce)
		} else {
			h.writeError(w, 503, "health_unavailable")
		}
		return
	}
	raw, e := json.Marshal(value)
	if e != nil || len(raw) > bound {
		h.writeError(w, 503, "health_unavailable")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(raw)
}
