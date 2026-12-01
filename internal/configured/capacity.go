package configured

import (
	"slices"

	"sluice/internal/capacity"
	"sluice/internal/credentials"
)

// DefaultMaxConcurrentRequests is the fixed global request concurrency used
// when router.json omits max_concurrent_requests.
const DefaultMaxConcurrentRequests = credentials.DefaultMaxConcurrentRequests

// MaxConcurrentRequests returns the effective global request concurrency. The
// configured value is already validated at the private document boundary.
func (g *Graph) MaxConcurrentRequests() int {
	if g == nil || g.maxConcurrentRequests <= 0 {
		return DefaultMaxConcurrentRequests
	}
	return g.maxConcurrentRequests
}

// CapacityConfig projects the limited scopes of the compiled graph. Provider
// scopes are keyed by provider ID; model scopes use the public model ID from
// the model map, never an upstream wire name. Scopes without limits are absent.
// Every rates slice is copied: the returned config is a caller-owned snapshot,
// not a graph alias.
func (g *Graph) CapacityConfig() capacity.Config {
	config := capacity.Config{}
	for _, p := range g.providers {
		if !p.Capacity.IsZero() {
			config[capacity.ScopeKey{Provider: p.ID}] = cloneLimits(p.Capacity)
		}
		for id, m := range p.Models {
			if m.Capacity.IsZero() {
				continue
			}
			config[capacity.ScopeKey{Provider: p.ID, Model: id}] = cloneLimits(m.Capacity)
		}
	}
	return config
}

// cloneLimits copies the one mutable member of Limits so a graph value and its
// callers never share rate backing storage.
func cloneLimits(limits capacity.Limits) capacity.Limits {
	limits.Rates = slices.Clone(limits.Rates)
	return limits
}
