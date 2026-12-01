package control

import (
	"sluice/internal/capacity"
)

// maxCapacityInteger is the largest JSON integer both the shared wire contract
// and a JavaScript client can represent exactly.
const maxCapacityInteger = 9007199254740991

// ValidSnapshotCapacity reports whether an optional snapshot capacity block
// obeys the bounded wire contract for this snapshot's provider list. A nil
// block is valid: older producers omit it.
func ValidSnapshotCapacity(s Snapshot) bool { return validCapacityMetadata(s) }

func validCapacityMetadata(s Snapshot) bool {
	block := s.Capacity
	if block == nil {
		return true
	}
	modelsByProvider := make(map[string]map[string]bool, len(s.Providers))
	maxScopes := len(s.Providers)
	for _, provider := range s.Providers {
		models := make(map[string]bool, len(provider.Models))
		for _, model := range provider.Models {
			models[model.ID] = true
		}
		modelsByProvider[provider.ID] = models
		maxScopes += len(provider.Models)
	}
	if block.Scopes == nil || block.Holds == nil || !capacityCount(block.HoldsTotal) || len(block.Scopes) > maxScopes || len(block.Holds) > capacity.MaxSnapshotHolds || block.HoldsTotal < len(block.Holds) || block.HoldsTotal > len(block.Holds) && len(block.Holds) != capacity.MaxSnapshotHolds {
		return false
	}

	seenScopes := make(map[[2]string]bool, len(block.Scopes))
	for _, scope := range block.Scopes {
		if !slugPattern.MatchString(scope.Provider) {
			return false
		}
		models, ok := modelsByProvider[scope.Provider]
		if !ok {
			return false
		}
		model := ""
		if scope.Model != nil {
			model = *scope.Model
			if !slugPattern.MatchString(model) || !models[model] {
				return false
			}
		}
		key := [2]string{scope.Provider, model}
		if seenScopes[key] {
			return false
		}
		seenScopes[key] = true

		if concurrency := scope.Concurrency; concurrency != nil {
			if concurrency.Limit < 1 || concurrency.Limit > capacity.MaxConcurrency ||
				!capacityCount(concurrency.InFlight) || !capacityCount(concurrency.StrongHolds) || !capacityCount(concurrency.WeakHolds) {
				return false
			}
		}
		if scope.Rates == nil || len(scope.Rates) > capacity.MaxRates {
			return false
		}
		seenRates := make(map[[2]string]bool, len(scope.Rates))
		for _, rate := range scope.Rates {
			unit, per := capacity.Unit(rate.Unit), capacity.Window(rate.Per)
			if unit != capacity.UnitRequests && unit != capacity.UnitTokens || per != capacity.PerSecond && per != capacity.PerMinute {
				return false
			}
			rateKey := [2]string{rate.Unit, rate.Per}
			if seenRates[rateKey] || rate.Limit < 1 || rate.Limit > capacity.MaxTokenRate || rate.Used != nil && !capacityCount64(*rate.Used) {
				return false
			}
			// An estimate accompanies only an unresolved token reservation; it
			// never replaces or accompanies exact usage.
			if rate.EstimatedUsed != nil {
				if rate.Used != nil || unit != capacity.UnitTokens || !capacityCount64(*rate.EstimatedUsed) {
					return false
				}
			}
			seenRates[rateKey] = true
		}
		if !capacityCount(scope.Waiting) || scope.RetryAt != nil && !utcTimestamp(*scope.RetryAt) {
			return false
		}
	}

	seenHolds := make(map[[2]string]bool, len(block.Holds))
	for _, hold := range block.Holds {
		if !hash64Pattern.MatchString(hold.SessionHash) || !slugPattern.MatchString(hold.Endpoint) || !slugPattern.MatchString(hold.Provider) || !slugPattern.MatchString(hold.Model) || !oneOf(hold.Strength, "strong", "weak") || !utcTimestamp(hold.ExpiresAt) {
			return false
		}
		models, ok := modelsByProvider[hold.Provider]
		if !ok || len(models) == 0 {
			return false
		}
		key := [2]string{hold.SessionHash, hold.Endpoint}
		if seenHolds[key] {
			return false
		}
		seenHolds[key] = true
	}
	return true
}

func capacityCount(value int) bool {
	return value >= 0 && int64(value) <= maxCapacityInteger
}

func capacityCount64(value int64) bool { return value >= 0 && value <= maxCapacityInteger }
