package credentials

import (
	"fmt"

	"sluice/internal/capacity"
)

// RouterLimits is the optional limits object of a provider or one of its
// models. Concurrency is absent when unlimited; Rates is absent when no rate
// rule is declared.
type RouterLimits struct {
	Concurrency *int         `json:"concurrency,omitempty"`
	Rates       []RouterRate `json:"rates,omitempty"`
}

// RouterRate is one sliding-window rule. All three fields are required on disk,
// so an omitted field cannot silently mean a different unit or window.
type RouterRate struct {
	Unit  string `json:"unit"`
	Per   string `json:"per"`
	Limit int64  `json:"limit"`
}

// validateRouterScopeLimits applies the version-owned presence contract and the
// exact bounds to one provider or model scope. The path is the scope path, for
// example providers[2] or providers[2].models[0].
func validateRouterScopeLimits(version int, path string, limits *RouterLimits) error {
	if limits == nil {
		return nil
	}
	if version < 5 {
		return routerError(path+".limits", "requires router version 5")
	}
	return validateRouterLimits(path+".limits", limits)
}

// validateRouterLimits applies the exact field bounds to one limits object. The
// path is the limits object path, for example providers[2].models[0].limits.
func validateRouterLimits(path string, limits *RouterLimits) error {
	if limits.Concurrency != nil && (*limits.Concurrency < 1 || *limits.Concurrency > capacity.MaxConcurrency) {
		return routerError(path+".concurrency", "must be an integer from 1 through 1024")
	}
	if len(limits.Rates) > capacity.MaxRates {
		return routerError(fmt.Sprintf("%s.rates[%d]", path, capacity.MaxRates), "too many rates")
	}
	seen := map[[2]string]bool{}
	for i, rate := range limits.Rates {
		rulePath := fmt.Sprintf("%s.rates[%d]", path, i)
		if rate.Unit != "requests" && rate.Unit != "tokens" {
			return routerError(rulePath+".unit", "must be requests or tokens")
		}
		if rate.Per != "second" && rate.Per != "minute" {
			return routerError(rulePath+".per", "must be second or minute")
		}
		key := [2]string{rate.Unit, rate.Per}
		if seen[key] {
			return routerError(rulePath, "duplicate rate rule")
		}
		seen[key] = true
		switch rate.Unit {
		case "requests":
			if rate.Limit < 1 || rate.Limit > capacity.MaxRequestRate {
				return routerError(rulePath+".limit", "must be an integer from 1 through 1000000")
			}
		case "tokens":
			if rate.Limit < 1 || rate.Limit > capacity.MaxTokenRate {
				return routerError(rulePath+".limit", "must be an integer from 1 through 1000000000")
			}
		}
	}
	return nil
}

// normalizeRouterLimits removes the spellings that mean "no limit": a nil
// object, an object with neither concurrency nor rates, and an empty rates
// array. The returned value is what memory and the saved file keep.
func normalizeRouterLimits(limits *RouterLimits) *RouterLimits {
	if limits == nil || (limits.Concurrency == nil && len(limits.Rates) == 0) {
		return nil
	}
	if len(limits.Rates) == 0 {
		limits.Rates = nil
	}
	return limits
}

// Global request concurrency bounds. The queued-request count and the wait
// duration stay fixed; only the running limit is configurable.
const (
	DefaultMaxConcurrentRequests = 32
	MaxConcurrentRequestsLimit   = 128
)

// EffectiveMaxConcurrentRequests returns the resolved global concurrency: the
// declared value, or the fixed default when the document omits it.
func (d RouterDocument) EffectiveMaxConcurrentRequests() int {
	if d.MaxConcurrentRequests == nil {
		return DefaultMaxConcurrentRequests
	}
	return *d.MaxConcurrentRequests
}

// validateRouterMaxConcurrentRequests applies the version-owned presence
// contract and the exact global bound. The field stays optional in version 5
// and newer documents.
func validateRouterMaxConcurrentRequests(version int, value *int) error {
	if value == nil {
		return nil
	}
	if version < 5 {
		return routerError("max_concurrent_requests", "requires router version 5")
	}
	if *value < 1 || *value > MaxConcurrentRequestsLimit {
		return routerError("max_concurrent_requests", "must be an integer from 1 through 128")
	}
	return nil
}

// ValidateRouterLimits exposes the single limits validator to the control
// boundary so an untrusted PUT names the exact schema field before mutation.
func ValidateRouterLimits(path string, limits *RouterLimits) error {
	if limits == nil {
		return nil
	}
	return validateRouterLimits(path, limits)
}
