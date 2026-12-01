package session

import (
	"context"
	"math"
	"time"

	"sluice/internal/configured"
	"sluice/internal/store"
)

const selectionNotPersistedWarning = "selection_not_persisted"

// alignLocked uses the current wall clock for callers that do not own a
// configuration candidate.
func (r *Router) alignLocked(ctx context.Context, view *configured.View, requested ...map[string]string) []string {
	return r.alignLockedAt(ctx, view, r.now().UTC(), requested...)
}

// alignLockedAt reconciles existing selection cells with an immutable view at
// one captured acceptance instant. The caller holds MutationMu then DecisionRW
// for writing. Persistence precedes publication; a failed write leaves no usable
// selection and a fixed warning.
func (r *Router) alignLockedAt(ctx context.Context, view *configured.View, at time.Time, requested ...map[string]string) []string {
	var warnings []string
	graph := view.Graph()
	// Cell membership changes only in the decision write section. mapMu also
	// protects standalone CurrentSelection lookups, including snapshot callers
	// which already hold DecisionRW and must not recursively acquire it.
	r.mapMu.Lock()
	for endpointID := range r.selections {
		if _, ok := graph.Endpoint(endpointID); !ok {
			delete(r.selections, endpointID)
			r.pendingCleanup[endpointID] = true
			for key := range r.states {
				if key.EndpointID == endpointID {
					delete(r.states, key)
				}
			}
		}
	}
	for _, ep := range graph.Endpoints() {
		if r.selections[ep.ID] == nil {
			r.selections[ep.ID] = &selectionCell{}
			// The mutation cleared any orphaned state before committing this name.
		}
	}
	r.mapMu.Unlock()
	for endpointID := range r.pendingCleanup {
		if err := r.store.DeleteEndpointRoutingState(ctx, endpointID); err != nil {
			warnings = append(warnings, selectionNotPersistedWarning)
			continue
		}
		delete(r.pendingCleanup, endpointID)
	}
	for endpointID, cell := range r.selections {
		if r.pendingCleanup[endpointID] {
			r.publishSelection(cell, nil)
			continue
		}
		ep, ok := graph.Endpoint(endpointID)
		if !ok {
			continue
		}
		if ep.SpecMode.Instance() {
			r.clearPrimaryRecord(cell)
			continue
		}
		r.clearPrimaryRecord(cell)
		current, err := r.selectionAuthority(ctx, cell, endpointID)
		if err != nil {
			r.publishSelection(cell, nil)
			warnings = append(warnings, selectionNotPersistedWarning)
			continue
		}
		desired, explicit := "", false
		if len(requested) != 0 {
			desired, explicit = requested[0][endpointID]
		}
		if current != nil && (!explicit || current.ProviderID == desired) {
			if _, err := graph.Route(endpointID, current.ProviderID); err == nil {
				if cell.current.Load() == nil {
					r.publishSelection(cell, current)
				}
				continue
			} else if !routeMissing(err) {
				r.publishSelection(cell, nil)
				warnings = append(warnings, selectionNotPersistedWarning)
				continue
			}
		}
		if ctx.Err() != nil {
			r.publishSelection(cell, nil)
			warnings = append(warnings, selectionNotPersistedWarning)
			continue
		}
		if len(ep.Upstreams) == 0 {
			if err := r.store.DeleteEndpointSelection(ctx, endpointID); err != nil {
				r.publishSelection(cell, nil)
				warnings = append(warnings, selectionNotPersistedWarning)
				continue
			}
			r.publishSelection(cell, nil)
			continue
		}
		if !explicit {
			desired = ep.Upstreams[0].Provider
		}
		generation := int64(1)
		if current != nil {
			if current.Generation == math.MaxInt64 {
				r.publishSelection(cell, nil)
				warnings = append(warnings, selectionNotPersistedWarning)
				continue
			}
			generation = current.Generation + 1
		}
		row := store.EndpointSelection{EndpointID: endpointID, ProviderID: desired, Generation: generation, SelectedAtMS: r.now().UTC().UnixMilli()}
		if err := r.saveSelection(ctx, row); err != nil || ctx.Err() != nil {
			r.publishSelection(cell, nil)
			warnings = append(warnings, selectionNotPersistedWarning)
			continue
		}
		r.publishSelection(cell, &row)
	}
	return warnings
}
