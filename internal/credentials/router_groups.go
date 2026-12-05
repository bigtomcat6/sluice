package credentials

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"sluice/internal/protocol"
	"sluice/internal/routepolicy"
	"sluice/internal/targetgroup"
)

const maxRouterTargetGroups = 64

// routerLinkJSON preserves legacy private documents. Version 4 omits the route
// provider list entirely, while v1-v3 retain its original wire spelling. The
// route list and attempts count exist only in version 5 documents.
type routerLinkJSON struct {
	Failover          *RouterFailover              `json:"failover,omitempty"`
	ID                string                       `json:"id"`
	Models            []string                     `json:"models"`
	Model             string                       `json:"model"`
	Providers         *[]string                    `json:"providers,omitempty"`
	TargetGroup       *string                      `json:"target_group,omitempty"`
	Route             []routepolicy.Card           `json:"route,omitempty"`
	SpecMode          routepolicy.SpecMode         `json:"spec_mode,omitempty"`
	Attempts          int                          `json:"attempts,omitempty"`
	Body              map[string]json.RawMessage   `json:"body,omitempty"`
	Thinking          map[string]string            `json:"thinking,omitempty"`
	FirstTokenTimeout *RouterLinkFirstTokenTimeout `json:"first_token_timeout,omitempty"`
}

type routerProviderJSON struct {
	ID                      string                `json:"id"`
	Name                    string                `json:"name,omitempty"`
	Preset                  *string               `json:"preset"`
	BaseURL                 string                `json:"base_url,omitempty"`
	CacheTTLSeconds         *int                  `json:"cache_ttl_seconds,omitempty"`
	Protocol                *protocol.ID          `json:"protocol,omitempty"`
	Auth                    RouterAuth            `json:"auth"`
	Models                  []RouterProviderModel `json:"models"`
	Limits                  *RouterLimits         `json:"limits,omitempty"`
	OpenRouterQuantizations []string              `json:"openrouter_quantizations,omitempty"`
	AmdDailyPtsLimit        *int                  `json:"amd_daily_pts_limit,omitempty"`
	ThinkingStyle           string                `json:"thinking_style,omitempty"`
	FirstTokenTimeoutExempt *bool                 `json:"first_token_timeout_exempt,omitempty"`
	UpstreamStream          string                `json:"upstream_stream,omitempty"`
	Billing                 *RouterBilling        `json:"billing,omitempty"`
	SystemOneUpstreamFormat string                `json:"system_one_upstream_format,omitempty"`
	AdditionalProtocols     []protocol.ID         `json:"additional_protocols,omitempty"`
}

type routerDocumentJSON struct {
	Version                  int                      `json:"version"`
	Models                   []RouterModel            `json:"models"`
	Providers                []routerProviderJSON     `json:"providers"`
	Links                    []routerLinkJSON         `json:"links"`
	MaxConcurrentRequests    *int                     `json:"max_concurrent_requests,omitempty"`
	UpstreamAccountExclusive *bool                    `json:"upstream_account_exclusive,omitempty"`
	FirstTokenTimeout        *RouterFirstTokenTimeout `json:"first_token_timeout,omitempty"`
	FailoverPatienceSeconds  *int                     `json:"failover_patience_seconds,omitempty"`
	ImageFallback            *RouterImageFallback     `json:"image_fallback,omitempty"`
	Pricing                  *RouterPricing           `json:"pricing,omitempty"`
	TargetGroups             *[]targetgroup.Group     `json:"target_groups,omitempty"`
	Schedules                []routepolicy.Schedule   `json:"schedules,omitempty"`
	Groups                   []routepolicy.Group      `json:"groups,omitempty"`
	Retired                  RouterRetired            `json:"retired"`
	KeyProtection            *RouterKeyProtection     `json:"key_protection,omitempty"`
}

// marshalRouterProviders writes the explicit protocol only for version 6.
// A loaded legacy provider carries openai-chat internally; writing it back to a
// v1-v5 document would bypass the version gate.
func marshalRouterProviders(version int, providers []RouterProvider) []routerProviderJSON {
	if providers == nil {
		return nil
	}
	out := make([]routerProviderJSON, len(providers))
	for i, p := range providers {
		out[i] = routerProviderJSON{
			ID:                      p.ID,
			Name:                    p.Name,
			Preset:                  p.Preset,
			BaseURL:                 p.BaseURL,
			CacheTTLSeconds:         p.CacheTTLSeconds,
			Auth:                    p.Auth,
			Models:                  p.Models,
			Limits:                  p.Limits,
			OpenRouterQuantizations: p.OpenRouterQuantizations,
			AmdDailyPtsLimit:        p.AmdDailyPtsLimit,
			ThinkingStyle:           p.ThinkingStyle,
			FirstTokenTimeoutExempt: p.FirstTokenTimeoutExempt,
			UpstreamStream:          p.UpstreamStream,
			Billing:                 p.Billing,
			SystemOneUpstreamFormat: p.SystemOneUpstreamFormat,
		}
		if version >= RouterVersionCurrent && len(p.AdditionalProtocols) > 0 {
			out[i].AdditionalProtocols = slices.Clone(p.AdditionalProtocols)
		}
		if version >= RouterVersionCurrent && p.Protocol != "" {
			id := p.Protocol
			out[i].Protocol = &id
		}
	}
	return out
}

func (d RouterDocument) MarshalJSON() ([]byte, error) {
	wire := routerDocumentJSON{
		Version:                  d.Version,
		Models:                   d.Models,
		Providers:                marshalRouterProviders(d.Version, d.Providers),
		MaxConcurrentRequests:    d.MaxConcurrentRequests,
		UpstreamAccountExclusive: d.UpstreamAccountExclusive,
		FirstTokenTimeout:        d.FirstTokenTimeout,
		FailoverPatienceSeconds:  d.FailoverPatienceSeconds,
		ImageFallback:            d.ImageFallback,
		Pricing:                  d.Pricing,
		TargetGroups:             d.TargetGroups,
		Schedules:                d.Schedules,
		Groups:                   d.Groups,
		Retired:                  d.Retired,
		KeyProtection:            d.KeyProtection,
	}
	if d.Links != nil {
		wire.Links = make([]routerLinkJSON, len(d.Links))
		for i, link := range d.Links {
			wire.Links[i] = routerLinkJSON{
				ID:                link.ID,
				Failover:          link.Failover,
				Models:            link.Models,
				Model:             link.Model,
				TargetGroup:       link.TargetGroup,
				Route:             link.Route,
				SpecMode:          link.SpecMode,
				Attempts:          link.Attempts,
				Body:              link.Body,
				Thinking:          link.Thinking,
				FirstTokenTimeout: link.FirstTokenTimeout,
			}
			if d.Version < 4 {
				ids := append([]string{}, link.Providers...)
				wire.Links[i].Providers = &ids
			}
		}
	}
	return json.Marshal(wire)
}

func (d *RouterDocument) UnmarshalJSON(raw []byte) error {
	var wire routerDocumentJSON
	if err := json.Unmarshal(raw, &wire); err != nil {
		return err
	}
	*d = RouterDocument{
		Version:                  wire.Version,
		Models:                   wire.Models,
		MaxConcurrentRequests:    wire.MaxConcurrentRequests,
		UpstreamAccountExclusive: wire.UpstreamAccountExclusive,
		FirstTokenTimeout:        wire.FirstTokenTimeout,
		FailoverPatienceSeconds:  wire.FailoverPatienceSeconds,
		ImageFallback:            wire.ImageFallback,
		Pricing:                  wire.Pricing,
		TargetGroups:             wire.TargetGroups,
		Schedules:                wire.Schedules,
		Groups:                   wire.Groups,
		Retired:                  wire.Retired,
		KeyProtection:            wire.KeyProtection,
	}
	if wire.Providers != nil {
		d.Providers = make([]RouterProvider, len(wire.Providers))
		for i, p := range wire.Providers {
			var id protocol.ID
			if p.Protocol != nil {
				id = *p.Protocol
			}
			if wire.Version < RouterVersionCurrent && id == "" {
				id = protocol.OpenAIChat
			}
			d.Providers[i] = RouterProvider{
				ID:                      p.ID,
				Name:                    p.Name,
				Preset:                  p.Preset,
				BaseURL:                 p.BaseURL,
				CacheTTLSeconds:         p.CacheTTLSeconds,
				Protocol:                id,
				Auth:                    p.Auth,
				Models:                  p.Models,
				Limits:                  p.Limits,
				OpenRouterQuantizations: p.OpenRouterQuantizations,
				AmdDailyPtsLimit:        p.AmdDailyPtsLimit,
				ThinkingStyle:           p.ThinkingStyle,
				FirstTokenTimeoutExempt: p.FirstTokenTimeoutExempt,
				UpstreamStream:          p.UpstreamStream,
				Billing:                 p.Billing,
				SystemOneUpstreamFormat: p.SystemOneUpstreamFormat,
				AdditionalProtocols:     p.AdditionalProtocols,
			}
		}
	}
	if wire.Links != nil {
		d.Links = make([]RouterLink, len(wire.Links))
		for i, link := range wire.Links {
			d.Links[i] = RouterLink{
				ID:                link.ID,
				Failover:          link.Failover,
				Models:            link.Models,
				Model:             link.Model,
				TargetGroup:       link.TargetGroup,
				Route:             link.Route,
				SpecMode:          link.SpecMode,
				Attempts:          link.Attempts,
				Body:              link.Body,
				Thinking:          link.Thinking,
				FirstTokenTimeout: link.FirstTokenTimeout,
			}
			if link.Providers != nil {
				d.Links[i].Providers = *link.Providers
			}
		}
	}
	return nil
}

// parseRouterTargetGroups preserves the version-owned presence contract. A v1
// document has no target_groups key at all; v2 always carries the array,
// including an explicit empty array. The raw declaration is decoded by the
// targetgroup package so the strict condition grammar is checked once, while
// errors are projected into the router document's paths.
func parseRouterTargetGroups(raw []byte, version int) (*[]targetgroup.Group, error) {
	var top map[string]json.RawMessage
	if json.Unmarshal(raw, &top) != nil || top == nil {
		return nil, routerError("router", "invalid JSON")
	}
	groupsRaw, present := top["target_groups"]
	if version == 1 {
		if present {
			return nil, routerError("target_groups", "must be absent for version 1")
		}
		return nil, nil
	}
	if !present {
		return nil, routerError("target_groups", "required field")
	}
	var items []json.RawMessage
	if json.Unmarshal(groupsRaw, &items) != nil {
		return nil, routerError("target_groups", "must be an array")
	}
	if len(items) > maxRouterTargetGroups {
		return nil, routerError("target_groups", "too many groups")
	}
	groups := make([]targetgroup.Group, len(items))
	for i, item := range items {
		group, err := targetgroup.ParseGroup(item)
		if err != nil {
			return nil, routerTargetGroupError(i, err)
		}
		groups[i] = group
	}
	return &groups, nil
}

func routerTargetGroupError(index int, err error) error {
	path := fmt.Sprintf("target_groups[%d]", index)
	var field *targetgroup.ValidationError
	if errors.As(err, &field) {
		suffix := field.Path
		if suffix == "group" {
			suffix = ""
		} else if strings.HasPrefix(suffix, "group.") {
			suffix = strings.TrimPrefix(suffix, "group.")
		}
		if suffix != "" {
			path += "." + suffix
		}
		return routerError(path, field.Reason)
	}
	return routerError(path, "invalid target group")
}

// validateRouterTargetGroupReferences checks every cross-document reference.
// Groups own their membership independently of the deprecated route list.
func validateRouterTargetGroupReferences(doc RouterDocument, providers map[string]RouterProvider) error {
	if doc.Version == 1 {
		for i, link := range doc.Links {
			if link.TargetGroup != nil {
				return routerError(fmt.Sprintf("links[%d].target_group", i), "must be absent for version 1")
			}
		}
		return nil
	}
	groups := *doc.TargetGroups
	index := make(map[string]int, len(groups))
	for i, group := range groups {
		if _, duplicate := index[group.ID]; duplicate {
			return routerError(fmt.Sprintf("target_groups[%d].id", i), "duplicate id")
		}
		index[group.ID] = i
		for j, member := range group.Members {
			if _, ok := providers[member]; !ok {
				return routerError(fmt.Sprintf("target_groups[%d].members[%d]", i, j), "unknown provider")
			}
		}
	}
	for i, link := range doc.Links {
		if link.TargetGroup == nil {
			continue
		}
		path := fmt.Sprintf("links[%d].target_group", i)
		id := *link.TargetGroup
		groupIndex, ok := index[id]
		if id == "" || !ok {
			return routerError(path, "unknown target group")
		}
		for _, member := range groups[groupIndex].Members {
			provider := providers[member]
			if !slices.ContainsFunc(provider.Models, func(model RouterProviderModel) bool {
				return model.Model == link.Model
			}) {
				return routerError(path, "every group member must support the current model")
			}
		}
	}
	return nil
}
