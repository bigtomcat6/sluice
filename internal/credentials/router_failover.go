package credentials

import (
	"fmt"
	"slices"
)

type RouterFailover struct {
	Enabled   bool     `json:"enabled"`
	Providers []string `json:"providers"`
}

// ValidFailoverPolicy checks declaration membership only. It never resolves a
// credential or probes a candidate while accepting configuration.
func ValidFailoverPolicy(f RouterFailover, saved []string, model string, supports func(string, string) bool) bool {
	if f.Providers == nil || len(f.Providers) > 3 {
		return false
	}
	seen := map[string]bool{}
	for _, id := range f.Providers {
		if seen[id] || !slices.Contains(saved, id) {
			return false
		}
		seen[id] = true
		if f.Enabled && !supports(id, model) {
			return false
		}
	}
	if f.Enabled && len(f.Providers) < 2 {
		return false
	}

	return true
}
func validateRouterFailovers(doc RouterDocument, providers map[string]RouterProvider) error {
	for i, link := range doc.Links {
		if link.Failover == nil {
			continue
		}
		path := fmt.Sprintf("links[%d].failover", i)
		if doc.Version < 3 {
			return routerError(path, "requires version 3")
		}
		ids := make([]string, 0, len(doc.Providers))
		for _, p := range doc.Providers {
			ids = append(ids, p.ID)
		}
		if !ValidFailoverPolicy(*link.Failover, ids, link.Model, func(pid, m string) bool {
			return slices.ContainsFunc(providers[pid].Models, func(row RouterProviderModel) bool { return row.Model == m })
		}) {
			return routerError(path, "requires unique saved backups supporting the current model; enabling requires at least two")
		}
	}
	return nil
}
