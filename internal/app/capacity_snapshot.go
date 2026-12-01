package app

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"sluice/internal/capacity"
	"sluice/internal/configured"
	"sluice/internal/control"
)

// snapshotCapacityStamp is the widest timestamp shape a capacity retry or hold
// row can reach in the static budget proof.
const snapshotCapacityStamp = "9999-12-31T23:59:59.99999999999999Z"

// projectCapacitySnapshot converts one engine observation into the shared
// control wire shape. The engine already ordered scopes and hold rows; this
// projection only adds nulls for absent model/concurrency values and applies
// the snapshot-wide JS-safe-number rule to rate usage.
func projectCapacitySnapshot(snapshot capacity.Snapshot) *control.Capacity {
	block := &control.Capacity{
		Scopes:     make([]control.CapacityScope, 0, len(snapshot.Scopes)),
		Holds:      make([]control.CapacityHold, 0, len(snapshot.Holds)),
		HoldsTotal: snapshot.HoldsTotal,
	}
	for _, scope := range snapshot.Scopes {
		wireScope := control.CapacityScope{
			Provider: scope.Key.Provider,
			Rates:    make([]control.CapacityRate, 0, len(scope.Rates)),
			Waiting:  scope.Waiting,
		}
		if scope.Key.Model != "" {
			model := scope.Key.Model
			wireScope.Model = &model
		}
		if scope.Concurrency > 0 {
			wireScope.Concurrency = &control.CapacityConcurrency{
				Limit:       scope.Concurrency,
				InFlight:    scope.InFlight,
				StrongHolds: scope.StrongHolds,
				WeakHolds:   scope.WeakHolds,
			}
		}
		for _, rate := range scope.Rates {
			var used, estimated *int64
			if rate.UsedUnknown {
				estimated = jsSafeInt(rate.Used)
			} else {
				used = jsSafeInt(rate.Used)
			}
			wireScope.Rates = append(wireScope.Rates, control.CapacityRate{
				Unit:          string(rate.Unit),
				Per:           string(rate.Per),
				Limit:         rate.Limit,
				Used:          used,
				EstimatedUsed: estimated,
			})
		}
		if scope.RetryAt != nil {
			wireScope.RetryAt = ptrString(scope.RetryAt.UTC().Format(time.RFC3339Nano))
		}
		block.Scopes = append(block.Scopes, wireScope)
	}
	for _, hold := range snapshot.Holds {
		strength := "weak"
		if hold.Strong {
			strength = "strong"
		}
		block.Holds = append(block.Holds, control.CapacityHold{
			SessionHash: hold.Holder.Session,
			Endpoint:    hold.Holder.Route,
			Provider:    hold.Provider,
			Model:       hold.Model,
			Strength:    strength,
			ExpiresAt:   hold.ExpiresAt.UTC().Format(time.RFC3339Nano),
		})
	}
	return block
}

// cloneCapacitySnapshot deep-copies every pointer, slice and rate row so the
// producer cache and its REST/SSE readers never share mutable capacity state.
func cloneCapacitySnapshot(in *control.Capacity) *control.Capacity {
	if in == nil {
		return nil
	}
	out := *in
	out.Scopes = slices.Clone(in.Scopes)
	for i := range out.Scopes {
		scope := &out.Scopes[i]
		scope.Model = cloneStringPtr(scope.Model)
		scope.RetryAt = cloneStringPtr(scope.RetryAt)
		if scope.Concurrency != nil {
			concurrency := *scope.Concurrency
			scope.Concurrency = &concurrency
		}
		scope.Rates = slices.Clone(scope.Rates)
		for j := range scope.Rates {
			scope.Rates[j].Used = cloneInt64Ptr(scope.Rates[j].Used)
			scope.Rates[j].EstimatedUsed = cloneInt64Ptr(scope.Rates[j].EstimatedUsed)
		}
	}
	out.Holds = slices.Clone(in.Holds)
	return &out
}

// capacityScopesMatchGraph proves that the observed scope set is exactly the
// graph's limited provider and model scopes. The engine reuses state across
// publications, so the snapshot must not expose a retired or invented scope.
func capacityScopesMatchGraph(block *control.Capacity, graph *configured.Graph) bool {
	if block == nil {
		return true
	}
	config := graph.CapacityConfig()
	if len(block.Scopes) != len(config) {
		return false
	}
	for _, scope := range block.Scopes {
		model := ""
		if scope.Model != nil {
			model = *scope.Model
		}
		limits, ok := config[capacity.ScopeKey{Provider: scope.Provider, Model: model}]
		if !ok || (limits.Concurrency > 0) != (scope.Concurrency != nil) {
			return false
		}
		if scope.Concurrency != nil && scope.Concurrency.Limit != limits.Concurrency {
			return false
		}
		if len(scope.Rates) != len(limits.Rates) {
			return false
		}
		expected := make(map[[2]string]int64, len(limits.Rates))
		for _, rate := range limits.Rates {
			expected[[2]string{string(rate.Unit), string(rate.Per)}] = rate.Limit
		}
		for _, rate := range scope.Rates {
			key := [2]string{rate.Unit, rate.Per}
			limit, ok := expected[key]
			if !ok || limit != rate.Limit {
				return false
			}
			delete(expected, key)
		}
		if len(expected) != 0 {
			return false
		}
	}
	return true
}

// capacityBudgetSnapshot reserves the largest capacity block the current graph
// can publish: one width-maximal row for every limited scope, four rate rules,
// and the full 256-row hold list. Actual IDs are retained because the wire
// validator still requires a real provider/model reference.
func capacityBudgetSnapshot(graph *configured.Graph) *control.Capacity {
	const safe = int64(jsMaxSafeInteger)
	block := &control.Capacity{
		Scopes:     []control.CapacityScope{},
		Holds:      make([]control.CapacityHold, capacity.MaxSnapshotHolds),
		HoldsTotal: capacity.MaxSnapshotHolds,
	}
	provider, model, endpoint := "provider", "model", "endpoint"
	if graph != nil {
		if providers := graph.Providers(); len(providers) > 0 {
			provider = providers[0].ID
			if ids := providers[0].ModelIDs(); len(ids) > 0 {
				model = ids[0]
			}
		}
		if endpoints := graph.Endpoints(); len(endpoints) > 0 {
			endpoint = endpoints[0].ID
		}
	}
	for i := range block.Holds {
		block.Holds[i] = control.CapacityHold{
			SessionHash: fmt.Sprintf("%064x", i),
			Endpoint:    endpoint,
			Provider:    provider,
			Model:       model,
			Strength:    "strong",
			ExpiresAt:   snapshotCapacityStamp,
		}
	}
	if graph == nil {
		return block
	}
	config := graph.CapacityConfig()
	keys := make([]capacity.ScopeKey, 0, len(config))
	for key := range config {
		keys = append(keys, key)
	}
	slices.SortFunc(keys, func(a, b capacity.ScopeKey) int {
		if a.Provider != b.Provider {
			return strings.Compare(a.Provider, b.Provider)
		}
		return strings.Compare(a.Model, b.Model)
	})
	for _, key := range keys {
		limits := config[key]
		scope := control.CapacityScope{
			Provider: key.Provider,
			Waiting:  int(jsMaxSafeInteger),
			RetryAt:  ptrString(snapshotCapacityStamp),
		}
		if key.Model != "" {
			modelID := key.Model
			scope.Model = &modelID
		}
		if limits.Concurrency > 0 {
			scope.Concurrency = &control.CapacityConcurrency{
				Limit:       limits.Concurrency,
				InFlight:    int(jsMaxSafeInteger),
				StrongHolds: int(jsMaxSafeInteger),
				WeakHolds:   int(jsMaxSafeInteger),
			}
		}
		scope.Rates = make([]control.CapacityRate, 0, len(limits.Rates))
		for _, rate := range limits.Rates {
			// A token rule can publish the widest pending-estimate shape;
			// request reservations are always exact.
			row := control.CapacityRate{Unit: string(rate.Unit), Per: string(rate.Per), Limit: rate.Limit}
			if rate.Unit == capacity.UnitTokens {
				estimate := safe
				row.EstimatedUsed = &estimate
			} else {
				used := safe
				row.Used = &used
			}
			scope.Rates = append(scope.Rates, row)
		}
		block.Scopes = append(block.Scopes, scope)
	}
	return block
}
