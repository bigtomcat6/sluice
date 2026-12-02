package credentials

import (
	"fmt"

	"sluice/internal/protocol"
)

// Routing-extension defaults are the confirmed product defaults. They are read
// only through the Effective methods until the owning feature enables them.
const (
	DefaultFirstTokenTimeoutSeconds     = 45
	DefaultFirstTokenTimeoutLargeTokens = 200000
	DefaultFailoverPatienceSeconds      = 60
	DefaultPricingCNYPerUSD             = 7.2
)

// RouterFirstTokenTimeout is the global first-token timeout declaration. All
// three members are required on the wire; the whole object is optional.
type RouterFirstTokenTimeout struct {
	Enabled            bool `json:"enabled"`
	Seconds            int  `json:"seconds"`
	LargeRequestTokens int  `json:"large_request_tokens"`
}

// RouterImageFallback selects what happens when no candidate can see images.
// Describer is allowed only when Mode is describe and is one configured
// provider/model instance.
type RouterImageFallback struct {
	Mode      string                   `json:"mode"`
	Describer *RouterImageDescriberRef `json:"describer,omitempty"`
}

type RouterImageDescriberRef struct {
	Provider string `json:"provider"`
	Model    string `json:"model"`
}

// RouterPricing holds the informational USD conversion used by cost views.
type RouterPricing struct {
	CNYPerUSD float64 `json:"cny_per_usd"`
}

// RouterBilling is the provider-level metering declaration. Kind is required
// when the object is present; the multiplier defaults to 1.
type RouterBilling struct {
	Kind            string   `json:"kind"`
	PriceMultiplier *float64 `json:"price_multiplier,omitempty"`
}

// RouterPrice is one global model's custom price in USD per million tokens.
type RouterPrice struct {
	Input      float64  `json:"input"`
	Output     float64  `json:"output"`
	CacheRead  *float64 `json:"cache_read,omitempty"`
	CacheWrite *float64 `json:"cache_write,omitempty"`
}

// RouterLinkFirstTokenTimeout is the per-route override. Inherit is the
// canonical absence on disk; custom requires seconds.
type RouterLinkFirstTokenTimeout struct {
	Mode    string `json:"mode"`
	Seconds int    `json:"seconds,omitempty"`
}

func (d RouterDocument) EffectiveFirstTokenTimeout() RouterFirstTokenTimeout {
	if d.FirstTokenTimeout == nil {
		return RouterFirstTokenTimeout{Seconds: DefaultFirstTokenTimeoutSeconds, LargeRequestTokens: DefaultFirstTokenTimeoutLargeTokens}
	}
	return *d.FirstTokenTimeout
}

func (d RouterDocument) EffectiveFailoverPatienceSeconds() int {
	if d.FailoverPatienceSeconds == nil {
		return DefaultFailoverPatienceSeconds
	}
	return *d.FailoverPatienceSeconds
}

func (d RouterDocument) EffectivePricing() RouterPricing {
	if d.Pricing == nil {
		return RouterPricing{CNYPerUSD: DefaultPricingCNYPerUSD}
	}
	return *d.Pricing
}

// EffectiveImageFallback applies the confirmed fallback. Both an absent
// declaration and a describe mode without an explicit describer resolve to
// note at runtime; neither case persists a new field or mutates the saved
// document. Task 5 will enable the describe path once the scheduler owns it.
func (d RouterDocument) EffectiveImageFallback() RouterImageFallback {
	if d.ImageFallback == nil {
		return RouterImageFallback{Mode: "note"}
	}
	out := *d.ImageFallback
	if out.Mode == "describe" && out.Describer == nil {
		out.Mode = "note"
	}
	return out
}

func (p RouterProvider) EffectiveFirstTokenTimeoutExempt() bool {
	return p.FirstTokenTimeoutExempt != nil && *p.FirstTokenTimeoutExempt
}

func (p RouterProvider) EffectiveUpstreamStream() string {
	if p.UpstreamStream == "" {
		return "follow"
	}
	return p.UpstreamStream
}

func (p RouterProvider) EffectiveBilling() RouterBilling {
	if p.Billing == nil {
		return RouterBilling{Kind: "auto"}
	}
	out := *p.Billing
	if out.PriceMultiplier == nil {
		multiplier := 1.0
		out.PriceMultiplier = &multiplier
	}
	return out
}

// EffectivePrice returns the custom price and whether one is declared. The
// boolean distinguishes an absent declaration (use catalog pricing) from an
// explicit all-zero price, which is a real user choice. Task 7 must read both.
func (m RouterModel) EffectivePrice() (RouterPrice, bool) {
	if m.Price == nil {
		return RouterPrice{}, false
	}
	return *m.Price, true
}

func (l RouterLink) EffectiveFirstTokenTimeout() RouterLinkFirstTokenTimeout {
	if l.FirstTokenTimeout == nil {
		return RouterLinkFirstTokenTimeout{Mode: "inherit"}
	}
	return *l.FirstTokenTimeout
}

func validFloatInRange(value float64, min, max float64) bool {
	return value >= min && value <= max
}

// ValidateRouterExtensions is the single save/load validator for the four root
// objects. It is exported so the control boundary can name the same request
// field before mutation.
func ValidateRouterExtensions(version int, first *RouterFirstTokenTimeout, patience *int, image *RouterImageFallback, pricing *RouterPricing) error {
	if version < RouterVersionCurrent {
		for path, present := range map[string]bool{
			"first_token_timeout":       first != nil,
			"failover_patience_seconds": patience != nil,
			"image_fallback":            image != nil,
			"pricing":                   pricing != nil,
		} {
			if present {
				return routerError(path, "requires router version 6")
			}
		}
		return nil
	}
	if first != nil {
		if first.Seconds < 5 || first.Seconds > 600 {
			return routerError("first_token_timeout.seconds", "must be an integer from 5 through 600")
		}
		if first.LargeRequestTokens < 1000 || first.LargeRequestTokens > 10_000_000 {
			return routerError("first_token_timeout.large_request_tokens", "must be an integer from 1000 through 10000000")
		}
	}
	if patience != nil && (*patience < 0 || *patience > 240) {
		return routerError("failover_patience_seconds", "must be an integer from 0 through 240")
	}
	if pricing != nil && !validFloatInRange(pricing.CNYPerUSD, 0.1, 100) {
		return routerError("pricing.cny_per_usd", "must be a number from 0.1 through 100")
	}
	if image != nil {
		if image.Mode != "error" && image.Mode != "note" && image.Mode != "describe" {
			return routerError("image_fallback.mode", "must be error, note or describe")
		}
		if image.Describer != nil && image.Mode != "describe" {
			return routerError("image_fallback.describer", "only allowed for describe")
		}
		if image.Describer != nil && (image.Describer.Provider == "" || image.Describer.Model == "") {
			return routerError("image_fallback.describer", "must contain provider and model")
		}
	}
	return nil
}

func validateRouterProviderRoutingExtensions(version int, path string, p RouterProvider) error {
	if version < RouterVersionCurrent {
		switch {
		case p.FirstTokenTimeoutExempt != nil:
			return routerError(path+".first_token_timeout_exempt", "requires router version 6")
		case p.UpstreamStream != "":
			return routerError(path+".upstream_stream", "requires router version 6")
		case p.Billing != nil:
			return routerError(path+".billing", "requires router version 6")
		case p.SystemOneUpstreamFormat != "":
			return routerError(path+".system_one_upstream_format", "requires router version 6")
		}
		return nil
	}
	if p.UpstreamStream != "" && p.UpstreamStream != "follow" && p.UpstreamStream != "whole" {
		return routerError(path+".upstream_stream", "must be follow or whole")
	}
	if p.SystemOneUpstreamFormat != "" {
		if p.Protocol != protocol.SystemOne {
			return routerError(path+".system_one_upstream_format", "only system-one providers may set a System One upstream format")
		}
		if p.SystemOneUpstreamFormat != protocol.SystemOneUpstreamCloudflare {
			return routerError(path+".system_one_upstream_format", "must be "+protocol.SystemOneUpstreamCloudflare)
		}
	}
	if p.Billing != nil {
		if p.Billing.Kind != "auto" && p.Billing.Kind != "metered" && p.Billing.Kind != "subscription" {
			return routerError(path+".billing.kind", "must be auto, metered or subscription")
		}
		if p.Billing.PriceMultiplier != nil && !validFloatInRange(*p.Billing.PriceMultiplier, 0.01, 10) {
			return routerError(path+".billing.price_multiplier", "must be a number from 0.01 through 10")
		}
	}
	return nil
}

func validateRouterModelRoutingExtensions(version int, path string, m RouterModel) error {
	if m.Price == nil {
		return nil
	}
	if version < RouterVersionCurrent {
		return routerError(path+".price", "requires router version 6")
	}
	for _, member := range []struct {
		name  string
		value float64
	}{
		{"input", m.Price.Input}, {"output", m.Price.Output},
		{"cache_read", floatOrZero(m.Price.CacheRead)}, {"cache_write", floatOrZero(m.Price.CacheWrite)},
	} {
		if !validFloatInRange(member.value, 0, 10_000) {
			return routerError(fmt.Sprintf("%s.price.%s", path, member.name), "must be a number from 0 through 10000")
		}
	}
	return nil
}

func floatOrZero(v *float64) float64 {
	if v == nil {
		return 0
	}
	return *v
}

func validateRouterLinkRoutingExtensions(version int, path string, l RouterLink) error {
	if l.FirstTokenTimeout == nil {
		return nil
	}
	if version < RouterVersionCurrent {
		return routerError(path+".first_token_timeout", "requires router version 6")
	}
	switch l.FirstTokenTimeout.Mode {
	case "inherit":
		return nil
	case "off":
		if l.FirstTokenTimeout.Seconds != 0 && (l.FirstTokenTimeout.Seconds < 5 || l.FirstTokenTimeout.Seconds > 600) {
			return routerError(path+".first_token_timeout.seconds", "must be an integer from 5 through 600")
		}
	case "custom":
		if l.FirstTokenTimeout.Seconds < 5 || l.FirstTokenTimeout.Seconds > 600 {
			return routerError(path+".first_token_timeout.seconds", "must be an integer from 5 through 600")
		}
	default:
		return routerError(path+".first_token_timeout.mode", "must be inherit, custom or off")
	}
	return nil
}

// normalizeRouterLinkTimeout removes the canonical inherit spelling from memory
// and the saved file.
func normalizeRouterLinkTimeout(link *RouterLink) {
	if link.FirstTokenTimeout != nil && link.FirstTokenTimeout.Mode == "inherit" {
		link.FirstTokenTimeout = nil
	}
	if link.FirstTokenTimeout != nil && link.FirstTokenTimeout.Mode != "custom" {
		link.FirstTokenTimeout.Seconds = 0
	}
}
