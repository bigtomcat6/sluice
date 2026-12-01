package session

import (
	"context"
	"errors"
	"time"

	"sluice/internal/configured"
	"sluice/internal/store"
)

// Pin is one route's durable manual override. It changes no configuration and
// survives restarts; ExpiresAt is the next instant the plan order actually
// changes, when the coordinator cancels it.
type Pin struct {
	Provider  string
	PinnedAt  time.Time
	ExpiresAt *time.Time
}

const CodePinUnsupported = "pin_unsupported"

func copyPin(in *Pin) *Pin {
	if in == nil {
		return nil
	}
	out := &Pin{Provider: in.Provider, PinnedAt: in.PinnedAt}
	if in.ExpiresAt != nil {
		at := *in.ExpiresAt
		out.ExpiresAt = &at
	}
	return out
}

func pinFromRow(row store.RoutePin) Pin {
	pin := Pin{Provider: row.ProviderID, PinnedAt: time.UnixMilli(row.PinnedAtMS).UTC()}
	if row.ExpiresAtMS != nil {
		at := time.UnixMilli(*row.ExpiresAtMS).UTC()
		pin.ExpiresAt = &at
	}
	return pin
}

func pinToRow(endpointID string, pin Pin) store.RoutePin {
	row := store.RoutePin{EndpointID: endpointID, ProviderID: pin.Provider, PinnedAtMS: pin.PinnedAt.UnixMilli()}
	if pin.ExpiresAt != nil {
		at := *pin.ExpiresAt
		ms := at.UnixMilli()
		row.ExpiresAtMS = &ms
	}
	return row
}

// loadCellPin copies the cell's cached pin. The caller holds DecisionRW, the
// cell gate or MutationMu; this never acquires authority.
func loadCellPin(cell *selectionCell) (Pin, bool) {
	if cell == nil {
		return Pin{}, false
	}
	cell.pinMu.Lock()
	defer cell.pinMu.Unlock()
	if cell.pin == nil {
		return Pin{}, false
	}
	return *copyPin(cell.pin), true
}

func (r *Router) cellPinLocked(endpointID string) (Pin, bool) {
	r.mapMu.Lock()
	cell := r.selections[endpointID]
	r.mapMu.Unlock()
	return loadCellPin(cell)
}

func (r *Router) storeCellPin(cell *selectionCell, pin *Pin) {
	if cell == nil {
		return
	}
	cell.pinMu.Lock()
	if pin == nil {
		cell.pin = nil
	} else {
		copy := copyPin(pin)
		cell.pin = copy
	}
	cell.pinMu.Unlock()
}

// pinExpired reports whether the wall clock passed the pin's expiry. Only the
// coordinator cancels on expiry, so a sleep across the boundary is caught by
// the next wall-clock sweep instead of during admission.
func pinExpired(pin Pin, now time.Time) bool {
	return pin.ExpiresAt != nil && !now.Before(*pin.ExpiresAt)
}

// clearExpiredPin cancels an expired pin durably and on the cell. It reports
// whether a pin was removed.
func (r *Router) clearExpiredPin(ctx context.Context, endpointID string, cell *selectionCell, pin Pin, now time.Time) bool {
	if !pinExpired(pin, now) {
		return false
	}
	// EnsurePrimary owns switchMu first. Publication never waits on that gate;
	// MutationMu serializes the complete durable/cache change with pin prepare.
	r.runtime.MutationMu.Lock()
	defer r.runtime.MutationMu.Unlock()
	r.runtime.DecisionRW.RLock()
	active := r.selections[endpointID] == cell
	r.runtime.DecisionRW.RUnlock()
	if !active {
		return false
	}
	// Publication may have recomputed the expiry while we waited for its owner.
	current, pinned := loadCellPin(cell)
	if !pinned {
		return true
	}
	if !pinExpired(current, now) {
		return false
	}
	if err := r.store.DeleteRoutePin(ctx, endpointID); err != nil && !storeMissing(err) {
		return false
	}
	r.storeCellPin(cell, nil)
	return true
}

// Pin pins one provider for a route. The selection moves to the pinned
// provider through the same guarded commit the coordinator uses; the pin row
// persists only after that commit succeeded. A non-empty revision that no
// longer matches the current view is refused without any write. A publication
// racing the preflight re-runs the bounded attempts, mirroring the old manual
// switch revalidation.
func (r *Router) Pin(ctx context.Context, endpointID, providerID, revision string) (SwitchResult, error) {
	r.runtime.DecisionRW.RLock()
	cell, ok := r.selections[endpointID]
	r.runtime.DecisionRW.RUnlock()
	if !ok {
		return SwitchResult{}, sessionErr("endpoint_not_found", "endpoint is not configured")
	}
	cell.switchMu.Lock()
	defer cell.switchMu.Unlock()

	for attempt := 0; attempt < 3; attempt++ {
		r.runtime.DecisionRW.RLock()
		view := r.runtime.Load()
		ep, ok := view.Graph().Endpoint(endpointID)
		currentCell := r.selections[endpointID]
		r.runtime.DecisionRW.RUnlock()
		if !ok || currentCell != cell {
			return SwitchResult{}, sessionErr("endpoint_not_found", "endpoint was removed or replaced")
		}
		if ep.SpecMode.Instance() {
			return SwitchResult{}, sessionErr(CodePinUnsupported, "instance routes do not support pins; adjust the member order")
		}
		if revision != "" && revision != view.Revision() {
			return SwitchResult{}, sessionErr(CodeConfigConflict, "configuration revision has changed")
		}
		route, err := view.Graph().Route(endpointID, providerID)
		if err != nil {
			return SwitchResult{}, sessionErr("provider_not_in_endpoint", "provider does not support the route model")
		}
		preflightRevision := view.Revision()
		if _, err := r.ResolveSelected(ctx, route); err != nil {
			return SwitchResult{}, err
		}
		at := r.now().UTC()
		model := ep.Model
		guard := func(current *configured.View, commitTime time.Time) error {
			if r.selections[endpointID] != cell {
				return sessionErr("endpoint_not_found", "endpoint was removed or replaced")
			}
			if current.Revision() != preflightRevision {
				return sessionErr(CodeRouteDecisionChanged, "configuration changed during pin preflight")
			}
			currentEndpoint, ok := current.Graph().Endpoint(endpointID)
			if !ok || currentEndpoint.Model != model {
				return sessionErr(CodeRouteDecisionChanged, "route changed during pin preflight")
			}
			if _, err := current.Graph().Route(endpointID, providerID); err != nil {
				return sessionErr("provider_not_in_endpoint", "provider does not support the route model")
			}
			return nil
		}
		result, err := r.commitSelectionGuarded(ctx, cell, endpointID, providerID, preflightRevision, guard)
		if err != nil {
			var sessionError *Error
			if errors.As(err, &sessionError) && sessionError.Code == CodeRouteDecisionChanged {
				continue
			}
			return SwitchResult{}, err
		}
		// The selection commit releases MutationMu. Reacquire it for the whole
		// pin write, retrying preflight if publication won that intervening gap.
		r.runtime.MutationMu.Lock()
		r.runtime.DecisionRW.RLock()
		unchanged := r.runtime.Load() == view && r.selections[endpointID] == cell
		r.runtime.DecisionRW.RUnlock()
		if !unchanged {
			r.runtime.MutationMu.Unlock()
			continue
		}
		pin := Pin{Provider: providerID, PinnedAt: at, ExpiresAt: pinExpiryForView(view, endpointID, at)}
		if err := r.savePin(ctx, endpointID, pin); err != nil {
			r.runtime.MutationMu.Unlock()
			return SwitchResult{}, err
		}
		r.storeCellPin(cell, &pin)
		r.storePrimaryRecord(cell, primaryRecord{
			configRevision: result.ConfigRevision, model: model, desired: providerID,
			state: "ready", evaluatedAt: at, checkedAt: at, pin: copyPin(&pin), recordedAt: r.now().UTC(),
		})
		r.runtime.MutationMu.Unlock()
		r.WakePrimaries()
		result.Pin = copyPin(&pin)
		return result, nil
	}
	return SwitchResult{}, sessionErr(CodeRouteUnstable, "the route kept changing before the pin committed")
}

// Unpin restores plan order. The coordinator reconciles the primary inline so
// the receipt reports the actually effective provider; unpinning a route
// without a pin is idempotent.
func (r *Router) Unpin(ctx context.Context, endpointID string) (SwitchResult, error) {
	r.runtime.DecisionRW.RLock()
	cell, ok := r.selections[endpointID]
	r.runtime.DecisionRW.RUnlock()
	if !ok {
		return SwitchResult{}, sessionErr("endpoint_not_found", "endpoint is not configured")
	}
	// The cell gate must be released before reconciling: EnsurePrimary takes
	// the same per-route gate, so holding it here would self-deadlock. Two
	// concurrent unpins stay idempotent through the durable delete.
	cell.switchMu.Lock()
	r.runtime.MutationMu.Lock()
	r.runtime.DecisionRW.RLock()
	active := r.selections[endpointID] == cell
	r.runtime.DecisionRW.RUnlock()
	if !active {
		r.runtime.MutationMu.Unlock()
		cell.switchMu.Unlock()
		return SwitchResult{}, sessionErr("endpoint_not_found", "endpoint was removed or replaced")
	}
	current := cell.current.Load()
	if r.instanceEndpoint(endpointID) {
		if err := r.store.DeleteRoutePin(ctx, endpointID); err != nil && !storeMissing(err) {
			r.runtime.MutationMu.Unlock()
			cell.switchMu.Unlock()
			return SwitchResult{}, sessionErr("store_unavailable", "pin persistence is unavailable")
		}
		r.storeCellPin(cell, nil)
		r.runtime.MutationMu.Unlock()
		cell.switchMu.Unlock()
		if current == nil {
			return SwitchResult{Endpoint: endpointID}, nil
		}
		return r.switchResult(*current, *current, false), nil
	}
	if _, pinned := loadCellPin(cell); !pinned {
		// Already in plan order: report the authoritative selection without
		// reconciling, resolving credentials, or writing anything. A DELETE
		// here must not turn a pending plan change into a reported switch.
		r.runtime.MutationMu.Unlock()
		cell.switchMu.Unlock()
		if current == nil {
			return SwitchResult{}, sessionErr("store_unavailable", "selection persistence is unavailable")
		}
		previous := *current
		return r.switchResult(previous, previous, false), nil
	}
	previous := store.EndpointSelection{}
	if current != nil {
		previous = *current
	}
	if err := r.store.DeleteRoutePin(ctx, endpointID); err != nil && !storeMissing(err) {
		r.runtime.MutationMu.Unlock()
		cell.switchMu.Unlock()
		return SwitchResult{}, sessionErr("store_unavailable", "pin persistence is unavailable")
	}
	r.storeCellPin(cell, nil)
	r.runtime.MutationMu.Unlock()
	cell.switchMu.Unlock()
	if err := r.EnsurePrimary(ctx, endpointID); err != nil {
		return SwitchResult{}, err
	}
	after, ok := r.CurrentSelection(endpointID)
	if !ok {
		return SwitchResult{Endpoint: endpointID, Previous: previous.ProviderID}, nil
	}
	result := r.switchResult(previous, after, previous.ProviderID != after.ProviderID)
	return result, nil
}

// RestorePins drops expired pins and every pin the current configuration can
// no longer honor: the pinned provider was deleted or stopped supporting the
// route's current model. serve runs it before the coordinator loop starts.
func (r *Router) RestorePins(ctx context.Context, now time.Time) error {
	r.runtime.MutationMu.Lock()
	defer r.runtime.MutationMu.Unlock()
	if _, err := r.store.DeleteExpiredRoutePins(ctx, now.UnixMilli()); err != nil {
		return err
	}
	rows, err := r.store.LoadRoutePins(ctx)
	if err != nil {
		return err
	}
	view := r.runtime.Load()
	// Rebuild every cell's pin from the surviving rows, so pins that vanished
	// (expired or invalidated) cannot linger on a cell.
	r.mapMu.Lock()
	cells := make(map[string]*selectionCell, len(r.selections))
	for id, cell := range r.selections {
		cells[id] = cell
		r.storeCellPin(cell, nil)
	}
	r.mapMu.Unlock()
	for _, row := range rows {
		ep, ok := view.Graph().Endpoint(row.EndpointID)
		if ok && ep.SpecMode.Instance() {
			continue
		}
		compatible := false
		if ok {
			providers := view.Graph().Providers()
			for _, p := range providers {
				if p.ID != row.ProviderID {
					continue
				}
				_, compatible = p.Models[ep.Model]
				break
			}
		}
		if !compatible {
			if err := r.store.DeleteRoutePin(ctx, row.EndpointID); err != nil && !storeMissing(err) {
				return err
			}
			continue
		}
		pin := pinFromRow(row)
		r.storeCellPin(cells[row.EndpointID], &pin)
	}
	return nil
}

// savePin upserts the durable pin row.
func (r *Router) savePin(ctx context.Context, endpointID string, pin Pin) error {
	if err := r.store.PutRoutePin(ctx, pinToRow(endpointID, pin)); err != nil {
		return sessionErr("store_unavailable", "pin persistence is unavailable")
	}
	return nil
}

// pinExpiryForView derives the pin expiry from the route's next actual plan
// change. none_until and unavailable results leave the pin open-ended.
func pinExpiryForView(view *configured.View, endpointID string, at time.Time) *time.Time {
	change, err := view.Graph().NextPlanChange(endpointID, at)
	if err != nil || change == nil || change.Change.State != "known" || change.Change.At == nil {
		return nil
	}
	value := *change.Change.At
	return &value
}

// reconcilePinsAfterPublishLocked runs inside the configuration mutation
// section after the candidate published: a pin whose provider was deleted or
// stopped supporting the route's current model is cancelled in the same
// publication; every surviving pin's expiry is recomputed from the new
// configuration and written back.
func (r *Router) reconcilePinsAfterPublishLocked(ctx context.Context, view *configured.View, at time.Time) {
	graph := view.Graph()
	for _, ep := range graph.Endpoints() {
		if ep.SpecMode.Instance() {
			continue
		}
		pin, pinned := loadCellPin(r.selections[ep.ID])
		if !pinned {
			continue
		}
		compatible := false
		for _, p := range graph.Providers() {
			if p.ID != pin.Provider {
				continue
			}
			_, compatible = p.Models[ep.Model]
			break
		}
		if !compatible {
			if err := r.store.DeleteRoutePin(ctx, ep.ID); err != nil && !storeMissing(err) {
				continue
			}
			r.storeCellPin(r.selections[ep.ID], nil)
			continue
		}
		updated := pin
		updated.ExpiresAt = pinExpiryForView(view, ep.ID, at)
		if err := r.store.PutRoutePin(ctx, pinToRow(ep.ID, updated)); err != nil {
			continue
		}
		r.storeCellPin(r.selections[ep.ID], &updated)
	}
}
