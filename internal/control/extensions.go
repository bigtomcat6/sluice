package control

import (
	"encoding/json"
	"net/http"
)

// RoutingExtensionsPath reports which routing-extension features are active in
// this Core. It is additive and never changes the frozen failover-capability
// contract older GUIs decode exactly.
const RoutingExtensionsPath = "/api/v3/routing/extensions"

// RoutingExtensions is the version-1 feature declaration. A boolean is true
// only after its owning feature is active; allocation_modes lists only the modes
// actually implemented by the scheduler, not merely accepted by the decoder.
type RoutingExtensions struct {
	Version                  int      `json:"version"`
	AllocationModes          []string `json:"allocation_modes"`
	InstanceAllocationGroups bool     `json:"instance_allocation_groups"`
	FirstTokenTimeout        bool     `json:"first_token_timeout"`
	Patience                 bool     `json:"patience"`
	ImageDescriber           bool     `json:"image_describer"`
	WholeUpstream            bool     `json:"whole_upstream"`
	ContextBreakdown         bool     `json:"context_breakdown"`
	Cost                     bool     `json:"cost"`
	QuotaExpiring            bool     `json:"quota_expiring"`
	SessionTitles            bool     `json:"session_titles"`
}

func routingExtensions() RoutingExtensions {
	return RoutingExtensions{
		Version:                  1,
		AllocationModes:          []string{},
		InstanceAllocationGroups: true,
		QuotaExpiring:            true,
	}
}

func (h *Handler) serveRoutingExtensions(w http.ResponseWriter, r *http.Request) {
	if r.RequestURI != RoutingExtensionsPath || r.URL.RawQuery != "" {
		h.writeError(w, 404, "not_found")
		return
	}
	raw, err := json.Marshal(routingExtensions())
	if err != nil || len(raw) > 4096 {
		h.writeError(w, 503, "extensions_unavailable")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(raw)
}
