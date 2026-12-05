package credentials

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"sluice/internal/routepolicy"
)

// BuildRouterCandidate expands the PUT-only keep union from the private document
// read under the mutation locks. Nil optional precision/body means omitted;
// non-nil values replace it. Retirement is Core-owned, never client supplied.
// A nil schedules or groups pointer keeps the current policy part; non-nil
// replaces it. A nil maxConcurrent pointer keeps the current global
// concurrency; non-nil replaces it. New saves are always version 6 with the
// caller's explicit protocols: legacy failover, target group and route
// provider lists are dropped, and route lists and attempts survive unless the
// caller replaced them. The returned document is validated with save-time
// schedule semantics and owns all its collections.
type RouterCandidateExtras struct {
	FirstTokenTimeout       *RouterFirstTokenTimeout
	FailoverPatienceSeconds *int
	ImageFallback           *RouterImageFallback
	Pricing                 *RouterPricing
	// ClearModelPrices removes these models' custom prices after omitted PUT
	// fields are preserved. It is the only explicit price-clear action.
	ClearModelPrices []string
}

func cloneRouterFirstTokenTimeout(value *RouterFirstTokenTimeout) *RouterFirstTokenTimeout {
	if value == nil {
		return nil
	}
	cloned := *value
	return &cloned
}

func cloneRouterImageFallback(value *RouterImageFallback) *RouterImageFallback {
	if value == nil {
		return nil
	}
	cloned := *value
	if value.Describer != nil {
		ref := *value.Describer
		cloned.Describer = &ref
	}
	return &cloned
}

func cloneRouterPricing(value *RouterPricing) *RouterPricing {
	if value == nil {
		return nil
	}
	cloned := *value
	return &cloned
}

func cloneRouterBilling(value *RouterBilling) *RouterBilling {
	if value == nil {
		return nil
	}
	cloned := *value
	if value.PriceMultiplier != nil {
		multiplier := *value.PriceMultiplier
		cloned.PriceMultiplier = &multiplier
	}
	return &cloned
}

func cloneRouterPrice(value *RouterPrice) *RouterPrice {
	if value == nil {
		return nil
	}
	cloned := *value
	return &cloned
}

func cloneRouterBool(value *bool) *bool {
	if value == nil {
		return nil
	}
	cloned := *value
	return &cloned
}

func BuildRouterCandidate(current RouterDocument, models []RouterModel, providers []RouterProvider, links []RouterLink, schedules *[]routepolicy.Schedule, groups *[]routepolicy.Group, maxConcurrent *int, exclusive ...*bool) (RouterDocument, error) {
	return BuildRouterCandidateExt(current, models, providers, links, schedules, groups, maxConcurrent, RouterCandidateExtras{}, exclusive...)
}

// BuildRouterCandidateExt is BuildRouterCandidate with the optional root
// routing-extension declarations. A nil extra keeps the saved value; a
// non-nil value replaces it before the candidate is validated and encoded.
func BuildRouterCandidateExt(current RouterDocument, models []RouterModel, providers []RouterProvider, links []RouterLink, schedules *[]routepolicy.Schedule, groups *[]routepolicy.Group, maxConcurrent *int, extras RouterCandidateExtras, exclusive ...*bool) (RouterDocument, error) {
	policy := routepolicy.Policy{Schedules: current.Schedules, Groups: current.Groups}
	if schedules != nil {
		policy.Schedules = *schedules
	}
	if groups != nil {
		policy.Groups = *groups
	}
	if policy.Schedules == nil {
		policy.Schedules = []routepolicy.Schedule{}
	}
	if policy.Groups == nil {
		policy.Groups = []routepolicy.Group{}
	}
	policy.Groups = mergeRouterGroupModes(current.Groups, policy.Groups)
	groupIndex := routerGroupIndex(policy.Groups)
	links = slices.Clone(links)
	for i := range links {
		links[i].Providers = nil
		links[i].Failover = nil
		links[i].TargetGroup = nil
		var old *RouterLink
		for j := range current.Links {
			if current.Links[j].ID == links[i].ID {
				old = &current.Links[j]
				break
			}
		}
		if links[i].Route == nil {
			if old == nil {
				return RouterDocument{}, routerError(fmt.Sprintf("links[%d].route", i), "required field")
			}
			links[i].Route = old.Route
		}
		if links[i].Attempts == 0 {
			// A kept 0 can never pass v5 validation: absent attempts on a legacy
			// link default like a new route.
			links[i].Attempts = routepolicy.DefaultAttempts
			if old != nil && old.Attempts != 0 {
				links[i].Attempts = old.Attempts
			}
		}
		if links[i].SpecMode == "" {
			if old != nil {
				links[i].SpecMode = old.SpecMode
			} else if cardsUseInstances(links[i].Route, policy.Groups, groupIndex) {
				links[i].SpecMode = routepolicy.SpecModeMin
			}
		}
	}
	// A nil maxConcurrent keeps the private document's value; an explicit
	// non-nil value (including 32) replaces it.
	if maxConcurrent == nil {
		maxConcurrent = current.MaxConcurrentRequests
	}
	// A control PUT may omit a whole capability object. Keep the saved value by
	// model identity; a provided object always replaces the saved one. The
	// caller's slice is never mutated.
	models = slices.Clone(models)
	for i := range models {
		if models[i].Capabilities != nil && models[i].Price != nil {
			continue
		}
		for j := range current.Models {
			if current.Models[j].ID == models[i].ID {
				if models[i].Capabilities == nil {
					models[i].Capabilities = current.Models[j].Capabilities
				}
				if models[i].Price == nil {
					models[i].Price = cloneRouterPrice(current.Models[j].Price)
				}
				break
			}
		}
	}
	for i := range models {
		if slices.Contains(extras.ClearModelPrices, models[i].ID) {
			models[i].Price = nil
		}
	}
	next := RouterDocument{Version: RouterVersionCurrent, Models: models, Providers: slices.Clone(providers), Links: links,
		MaxConcurrentRequests:    maxConcurrent,
		UpstreamAccountExclusive: current.UpstreamAccountExclusive,
		FirstTokenTimeout:        cloneRouterFirstTokenTimeout(current.FirstTokenTimeout),
		FailoverPatienceSeconds:  current.FailoverPatienceSeconds,
		ImageFallback:            cloneRouterImageFallback(current.ImageFallback),
		Pricing:                  cloneRouterPricing(current.Pricing),
		Schedules:                policy.Schedules, Groups: policy.Groups,
		Retired:       RouterRetired{Providers: slices.Clone(current.Retired.Providers)},
		KeyProtection: cloneRouterKeyProtection(current.KeyProtection)}
	if extras.FirstTokenTimeout != nil {
		next.FirstTokenTimeout = cloneRouterFirstTokenTimeout(extras.FirstTokenTimeout)
	}
	if extras.FailoverPatienceSeconds != nil {
		next.FailoverPatienceSeconds = extras.FailoverPatienceSeconds
	}
	if extras.ImageFallback != nil {
		next.ImageFallback = cloneRouterImageFallback(extras.ImageFallback)
	}
	if extras.Pricing != nil {
		next.Pricing = cloneRouterPricing(extras.Pricing)
	}
	if len(exclusive) > 0 && exclusive[0] != nil {
		next.UpstreamAccountExclusive = exclusive[0]
	}
	for i := range next.Providers {
		p := &next.Providers[i]
		path := fmt.Sprintf("providers[%d]", i)
		if slices.Contains(current.Retired.Providers, p.ID) {
			return RouterDocument{}, routerError(path+".id", "provider id is retired")
		}
		var old *RouterProvider
		for j := range current.Providers {
			if current.Providers[j].ID == p.ID {
				old = &current.Providers[j]
				break
			}
		}
		if p.Auth.Type == "keep" {
			if old == nil || p.Auth.Key != "" || p.Auth.Ref != "" || p.Auth.Env != "" || p.Auth.KeyEnc != "" {
				return RouterDocument{}, routerError(path+".auth", "keep requires an existing provider and no credential fields")
			}
			p.Auth = old.Auth
		} else {
			// The control wire never carries ciphertext. Only the saved document
			// may contribute a token, through keep or the same-plaintext rule
			// below.
			p.Auth.KeyEnc = ""
		}
		if p.Auth.Type == AuthTypeAPI {
			p.Auth.Key = strings.TrimSpace(p.Auth.Key)
			// An explicit replace with the same plaintext is a no-op for the
			// credential: preserve the existing ciphertext exactly, even when
			// another non-key field changes. A new or changed key is sealed
			// later by SealRouterCandidateKeys.
			if old != nil && old.Auth.Type == AuthTypeAPI && old.Auth.Key == p.Auth.Key && old.Auth.KeyEnc != "" {
				p.Auth.KeyEnc = old.Auth.KeyEnc
			}
		}
		if old != nil && p.OpenRouterQuantizations == nil {
			p.OpenRouterQuantizations = old.OpenRouterQuantizations
		}
		if old != nil {
			if p.FirstTokenTimeoutExempt == nil {
				p.FirstTokenTimeoutExempt = old.FirstTokenTimeoutExempt
			}
			if p.UpstreamStream == "" {
				p.UpstreamStream = old.UpstreamStream
			}
			if p.Billing == nil {
				p.Billing = cloneRouterBilling(old.Billing)
			}
		}
		// The AMD display cap uses an explicit zero as the clear spelling on the
		// control wire; the private document only stores 1..1000000. Nil keeps
		// the saved cap by provider identity, and a cleared cap stays omitted.
		if p.AmdDailyPtsLimit == nil {
			if old != nil {
				p.AmdDailyPtsLimit = old.AmdDailyPtsLimit
			}
		} else if *p.AmdDailyPtsLimit == 0 {
			p.AmdDailyPtsLimit = nil
		}
		// Additional protocols preserve presence: nil keeps the saved list,
		// an explicit empty slice clears it, and a non-empty slice replaces it.
		if p.AdditionalProtocols == nil && old != nil {
			p.AdditionalProtocols = slices.Clone(old.AdditionalProtocols)
		}
		// The control wire does not carry capacity limits. Preserve the private
		// document's limits by identity only: the same provider ID, and within it
		// the same public model ID. Limits never follow array position, an
		// upstream wire name, a deleted scope, or a different provider. An
		// explicit non-nil value from an internal caller still wins.
		if old != nil {
			// The caller's provider structs share their Models backing arrays with
			// next. Clone before filling any limit so a candidate build never
			// mutates the caller's slices.
			p.Models = slices.Clone(p.Models)
			if p.Limits == nil {
				p.Limits = old.Limits
			}
			for j := range p.Models {
				for _, oldModel := range old.Models {
					if oldModel.Model == p.Models[j].Model {
						if p.Models[j].Limits == nil {
							p.Models[j].Limits = oldModel.Limits
						}
						if p.Models[j].Spec == nil {
							p.Models[j].Spec = oldModel.Spec
						}
						// responses_only preserves presence: omission keeps
						// the saved requirement, and explicit false clears
						// it so a failed requirement never persists.
						if p.Models[j].ResponsesOnly == nil {
							p.Models[j].ResponsesOnly = cloneRouterBool(oldModel.ResponsesOnly)
						} else if !*p.Models[j].ResponsesOnly {
							p.Models[j].ResponsesOnly = nil
						}
						// The same presence rule applies to the imported
						// catalog snapshot: an omitted object keeps the saved
						// value, while a provided object replaces it whole.
						if p.Models[j].DeclaredCapabilities == nil {
							p.Models[j].DeclaredCapabilities = oldModel.DeclaredCapabilities
						}
						break
					}
				}
			}
		}
	}
	for _, old := range current.Providers {
		if !slices.ContainsFunc(next.Providers, func(p RouterProvider) bool { return p.ID == old.ID }) {
			next.Retired.Providers = append(next.Retired.Providers, old.ID)
		}
	}
	for i := range next.Links {
		if next.Links[i].Body != nil {
			continue
		}
		for _, old := range current.Links {
			if old.ID == next.Links[i].ID {
				next.Links[i].Body = old.Body
				break
			}
		}
	}
	if current.Version >= RouterVersionInstances || next.UsesInstanceSemantics() {
		next.Version = RouterVersionInstances
	}
	compiled, err := CompileRouterPolicy(next, routepolicy.ModeSave)
	if err != nil {
		return RouterDocument{}, routePolicyError(err)
	}
	// Only an explicit selection freezes a real leaf spec: a first conversion,
	// a new instance scope or an added instance card. An ordinary save of an
	// already-converted scope must not auto-fill specs for unrelated models.
	materializeInstanceSpecs(&next, selectedInstanceRefs(current, next, compiled))
	plain := plaintextRouterDocument(next)
	raw, err := json.Marshal(plain)
	if err != nil {
		return RouterDocument{}, routerError("router", "could not encode candidate")
	}
	parsed, err := ParseRouter(raw)
	if err != nil {
		return RouterDocument{}, err
	}
	if err := validateSavedThinking(parsed, compiled); err != nil {
		return RouterDocument{}, err
	}
	// Keep the saved marker and exact ciphertext on every non-key save,
	// including normalization rewrites. New/changed keys remain unsealed until
	// the caller's candidate-preparation seam seals them.
	return restoreRouterKeyProtection(parsed, next), nil
}

// cloneRouterKeyProtection copies the small marker so a candidate never shares
// mutable state with the document it was built from.
func cloneRouterKeyProtection(marker *RouterKeyProtection) *RouterKeyProtection {
	if marker == nil {
		return nil
	}
	cloned := *marker
	return &cloned
}
