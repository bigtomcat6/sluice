package control

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"

	"sluice/internal/credentials"
	"sluice/internal/routepolicy"
	"sluice/internal/targetgroup"
)

const routingPreviewPath = "/api/v3/routing/preview"
const MaxRoutingPreviewBytes = 64 << 10

type RoutingPreviewRequest struct {
	At      string         `json:"at"`
	Draft   RoutingDraft   `json:"draft"`
	Subject PreviewSubject `json:"subject"`
}
type RoutingDraft struct {
	Schedules *[]routepolicy.Schedule  `json:"schedules,omitempty"`
	Groups    *[]routepolicy.Group     `json:"groups,omitempty"`
	Links     []credentials.RouterLink `json:"links,omitempty"`
}

// The request overlay deliberately excludes legacy link fields and requires
// only its identity. The public callback uses the existing RouterLink type.
type routingPreviewLink struct {
	ID       string                     `json:"id"`
	Models   []string                   `json:"models,omitempty"`
	Model    string                     `json:"model,omitempty"`
	Route    []routepolicy.Card         `json:"route,omitempty"`
	SpecMode routepolicy.SpecMode       `json:"spec_mode,omitempty"`
	Attempts int                        `json:"attempts,omitempty"`
	Body     map[string]json.RawMessage `json:"body,omitempty"`
	Thinking map[string]string          `json:"thinking,omitempty"`
}
type PreviewSubject struct {
	Route    *string `json:"route,omitempty"`
	Pin      *string `json:"pin,omitempty"`
	Group    *string `json:"group,omitempty"`
	Schedule *string `json:"schedule,omitempty"`
}
type RoutingPreviewResult struct {
	Route    *RoutePreview    `json:"route,omitempty"`
	Group    *GroupPreview    `json:"group,omitempty"`
	Schedule *SchedulePreview `json:"schedule,omitempty"`
}
type RoutePreview struct {
	SpecMode     routepolicy.SpecMode   `json:"spec_mode,omitempty"`
	Order        []routepolicy.PlanItem `json:"order"`
	Cut          int                    `json:"cut"`
	Incompatible []string               `json:"incompatible"`
	Reasons      []PreviewReason        `json:"reasons"`
	NextChange   *NextChangeWire        `json:"next_change"`
	NextOrder    []routepolicy.PlanItem `json:"next_order"`
	PinExpiresAt *string                `json:"pin_expires_at"`
	CoolingNow   []CoolingWire          `json:"cooling_now"`
	// Allocation is the read-only tree and load branch. It is omitted for
	// legacy routes and never replaces the legacy planar order guarantee.
	Allocation *AllocationPreview `json:"allocation,omitempty"`
}
type PreviewReason struct {
	Code string `json:"code"`
	Path string `json:"path"`
}
type CoolingWire struct {
	Provider string  `json:"provider"`
	RetryAt  *string `json:"retry_at"`
}
type GroupPreview struct {
	SpecMode   routepolicy.SpecMode   `json:"spec_mode,omitempty"`
	Order      []routepolicy.PlanItem `json:"order"`
	NextChange *NextChangeWire        `json:"next_change"`
	// Allocation is the read-only tree and load branch for allocation groups.
	Allocation *AllocationPreview `json:"allocation,omitempty"`
}
type SchedulePreview struct {
	Active     bool                       `json:"active"`
	Trace      targetgroup.ConditionTrace `json:"trace"`
	NextChange *NextChangeWire            `json:"next_change"`
}

func previewDecodeError(err error) error {
	var field *routepolicy.ValidationError
	if errors.As(err, &field) {
		// Card decoders can append an unknown input key to their path. That
		// key is private input, not a schema-owned diagnostic field.
		if field.Reason == "unknown field" {
			return invalidConfig("draft", field.Reason)
		}
		return invalidConfig(field.Path, field.Reason)
	}
	var condition *targetgroup.ValidationError
	if errors.As(err, &condition) {
		return invalidConfig(condition.Path, condition.Reason)
	}
	return invalidConfig("draft", "invalid routing draft")
}

// Use the policy package's strict union decoders rather than a permissive
// encoding/json traversal of conditions and cards. Links are partial overlays.
func decodeRoutingPreview(raw []byte) (RoutingPreviewRequest, error) {
	var top struct {
		At      string          `json:"at"`
		Draft   json.RawMessage `json:"draft"`
		Subject PreviewSubject  `json:"subject"`
	}
	if err := configShape(raw, reflect.TypeOf(top), "request"); err != nil {
		return RoutingPreviewRequest{}, err
	}
	if json.Unmarshal(raw, &top) != nil {
		return RoutingPreviewRequest{}, invalidConfig("request", "invalid JSON")
	}
	if _, err := targetgroup.ParseInstant(top.At); err != nil {
		return RoutingPreviewRequest{}, invalidConfig("at", "must be an RFC3339 instant with an offset")
	}
	count := 0
	for _, id := range []*string{top.Subject.Route, top.Subject.Group, top.Subject.Schedule} {
		if id != nil {
			count++
			if !credentials.ValidAccountID(*id) {
				return RoutingPreviewRequest{}, invalidConfig("subject", "invalid identifier")
			}
		}
	}
	if count != 1 || top.Subject.Pin != nil && (top.Subject.Route == nil || !credentials.ValidAccountID(*top.Subject.Pin)) || top.Subject.Route != nil && !credentials.ValidLinkID(*top.Subject.Route) {
		return RoutingPreviewRequest{}, invalidConfig("subject", "exactly one subject is required; pin is route-only")
	}
	var draft struct {
		Schedules json.RawMessage   `json:"schedules,omitempty"`
		Groups    json.RawMessage   `json:"groups,omitempty"`
		Links     []json.RawMessage `json:"links,omitempty"`
	}
	if err := configShape(top.Draft, reflect.TypeOf(draft), "draft"); err != nil {
		return RoutingPreviewRequest{}, err
	}
	if json.Unmarshal(top.Draft, &draft) != nil {
		return RoutingPreviewRequest{}, invalidConfig("draft", "must be an object")
	}
	out := RoutingPreviewRequest{At: top.At, Subject: top.Subject}
	if draft.Schedules != nil {
		items, err := routepolicy.DecodeSchedules(draft.Schedules, "schedules")
		if err != nil {
			return out, previewDecodeError(err)
		}
		out.Draft.Schedules = &items
	}
	if draft.Groups != nil {
		items, err := routepolicy.DecodeGroups(draft.Groups, "groups")
		if err != nil {
			return out, previewDecodeError(err)
		}
		out.Draft.Groups = &items
	}
	for i, rawLink := range draft.Links {
		var shape routingPreviewLink
		path := fmt.Sprintf("links[%d]", i)
		if err := configShape(rawLink, reflect.TypeOf(shape), path); err != nil {
			return out, err
		}
		if json.Unmarshal(rawLink, &shape) != nil || !credentials.ValidLinkID(shape.ID) {
			return out, invalidConfig(path, "invalid route")
		}
		var link credentials.RouterLink
		_ = json.Unmarshal(rawLink, &link)
		var fields map[string]json.RawMessage
		_ = json.Unmarshal(rawLink, &fields)
		if fields["attempts"] != nil && !routepolicy.ValidAttempts(link.Attempts) {
			return out, &ConfigError{Status: 422, Code: "config_invalid", Message: "routing preview is invalid", Path: path + ".attempts", Reason: "attempts out of range"}
		}
		// Presence matters: the typed app overlay cannot distinguish an omitted
		// model from an explicit empty string, so reject a present-but-invalid
		// model here rather than silently keeping the saved model.
		if fields["model"] != nil && !credentials.ValidAccountID(shape.Model) {
			return out, &ConfigError{Status: 422, Code: "config_invalid", Message: "routing preview is invalid", Path: path + ".model", Reason: "invalid model"}
		}
		if shape.Route != nil {
			cards, err := routepolicy.DecodeCards(fields["route"], path+".route")
			if err != nil {
				return out, previewDecodeError(err)
			}
			link.Route = cards
		}
		out.Draft.Links = append(out.Draft.Links, link)
	}
	return out, nil
}

func (h *Handler) serveRoutingPreview(w http.ResponseWriter, r *http.Request) {
	raw, ok := h.readConfigBody(w, r, MaxConfigRequestBytes)
	if !ok {
		return
	}
	in, err := decodeRoutingPreview(raw)
	if err != nil {
		h.writeConfigFailure(w, err)
		return
	}
	if h.configuration.PreviewRouting == nil {
		h.configUnavailable(w)
		return
	}
	result, err := h.configuration.PreviewRouting(r.Context(), in)
	if err != nil {
		h.writeConfigFailure(w, err)
		return
	}
	blob, err := json.Marshal(result)
	if err != nil || len(blob)+1 > MaxRoutingPreviewBytes {
		h.writeConfigError(w, &ConfigError{Status: 500, Code: "internal_error", Message: "control operation failed"})
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(append(blob, '\n'))
}
