package control

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"

	"sluice/internal/quota"
)

type QuotaReader func(context.Context, string, bool) (quota.Report, error)

// WithQuota attaches the separate, bounded quota read path. Snapshot production
// and data-plane admission never wait for a vendor's billing service.
func WithQuota(handler http.Handler, read QuotaReader) http.Handler {
	handler.(*Handler).quota = read
	return handler
}

var quotaPath = regexp.MustCompile(`^/api/v3/providers/([a-z0-9][a-z0-9._-]{0,63})/quota(/refresh)?$`)

func quotaEndpoint(raw string) (string, bool) {
	match := quotaPath.FindStringSubmatch(raw)
	if match == nil {
		return "", false
	}
	return match[1], match[2] != ""
}

func (h *Handler) serveQuota(w http.ResponseWriter, r *http.Request, provider string, refresh bool) {
	w.Header().Set("Cache-Control", "no-store")
	if h.quota == nil {
		h.writeError(w, 404, "quota_unsupported")
		return
	}
	if r.ContentLength != 0 {
		h.writeError(w, 400, "invalid_request")
		return
	}
	report, err := h.quota(r.Context(), provider, refresh)
	if err != nil {
		var e *ConfigError
		if errors.As(err, &e) {
			switch e.Code {
			case "provider_not_found":
				h.writeError(w, 404, e.Code)
				return
			case "config_changed":
				h.writeError(w, 409, e.Code)
				return
			case "quota_unavailable":
				h.writeError(w, 503, e.Code)
				return
			}
		}
		h.writeError(w, 500, "quota_unavailable")
		return
	}
	body, err := json.Marshal(projectQuotaResponse(report))
	if err != nil || len(body) > 64<<10 {
		h.writeError(w, 500, "quota_unavailable")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(body)
}

// projectQuotaResponse keeps both windows internally but exposes the older GUI
// wire shape: `windows` carries only primary windows, and the single optional
// informational window is moved once to `informational_window`. The copy is
// shallow by value and builds a new window slice, so the cached report and its
// element values are never mutated.
func projectQuotaResponse(report quota.Report) quota.Report {
	report.InformationalWindow = nil
	if len(report.Windows) == 0 {
		return report
	}
	windows := make([]quota.Window, 0, len(report.Windows))
	var informational *quota.Window
	for i := range report.Windows {
		window := report.Windows[i]
		if window.Informational {
			if informational == nil {
				informational = &window
			}
			continue
		}
		windows = append(windows, window)
	}
	report.Windows = windows
	report.InformationalWindow = informational
	return report
}
