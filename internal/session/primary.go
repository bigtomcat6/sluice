package session

import (
	"context"
	"errors"
	"slices"
	"time"

	"sluice/internal/configured"
	"sluice/internal/routepolicy"
	"sluice/internal/targetgroup"
)

// UnavailableProvider records one plan candidate that failed the local check,
// with the fixed reason category of the failing credential or route check.
type UnavailableProvider struct {
	Provider string
	Reason   string
}

// RoutingObservation is the projection-safe view of one route's primary. It is
// rebuilt from the cell record plus the immutable view at read time.
type RoutingObservation struct {
	Plan        routepolicy.Plan
	Tree        *routepolicy.ExecutionTree
	Attempts    int
	Pin         *Pin
	Primary     string
	PrimaryBy   string
	Unavailable []UnavailableProvider
	NextChange  *routepolicy.PlanChange
	EvaluatedAt time.Time
	CommitError string
}

// primaryRecord is the coordinator's per-route state, keyed like the durable
// facts it was computed from: revision, model and desired provider.
type primaryRecord struct {
	configRevision string
	model          string
	desired        string
	// plan is the evaluated order this expectation was computed from. A ready
	// record whose plan has since crossed a schedule boundary is not reusable:
	// the first plan item may have changed without a configuration revision.
	plan        []string
	state       string // ready, pending or error
	errorCode   string
	evaluatedAt time.Time
	// checkedAt is when the last full local check (provider, model and
	// credential resolvability) actually ran. The periodic recheck must not be
	// satisfied by bookkeeping refreshes, or a newly unusable credential would
	// keep the ready record alive forever.
	checkedAt   time.Time
	unavailable []UnavailableProvider
	pin         *Pin
	// recordedAt is the instant this state became observable, in UTC. A slow
	// preflight cannot make a just-recorded failure look older than five seconds.
	recordedAt time.Time
}

func planProviderIDs(plan routepolicy.Plan) []string {
	ids := make([]string, len(plan.Items))
	for i, item := range plan.Items {
		ids[i] = item.Provider
	}
	return ids
}

type primaryNextChangeCache struct {
	revision string
	model    string
	desired  string
	at       time.Time
	value    *routepolicy.PlanChange
}

// deepPlanCopy returns an independent plan, so a published observation never
// aliases the walker's slices.
func deepPlanCopy(in routepolicy.Plan) routepolicy.Plan {
	out := routepolicy.Plan{Items: make([]routepolicy.PlanItem, len(in.Items))}
	for i, item := range in.Items {
		out.Items[i] = item
		out.Items[i].Source = append([]routepolicy.Step(nil), item.Source...)
	}
	if in.Errors != nil {
		out.Errors = append([]routepolicy.ScheduleError(nil), in.Errors...)
	}
	return out
}

func copyExecutionTree(in routepolicy.ExecutionTree) routepolicy.ExecutionTree {
	out := routepolicy.ExecutionTree{
		EvaluatedAt: in.EvaluatedAt, HasAllocation: in.HasAllocation,
		Errors: append([]routepolicy.ScheduleError(nil), in.Errors...),
		Items:  make([]routepolicy.ExecutionNode, len(in.Items)),
	}
	for i := range in.Items {
		out.Items[i] = copyExecutionNode(in.Items[i])
	}
	return out
}

func copyExecutionNode(in routepolicy.ExecutionNode) routepolicy.ExecutionNode {
	out := routepolicy.ExecutionNode{
		Key: in.Key, Kind: in.Kind, GroupID: in.GroupID, Mode: in.Mode, Card: in.Card,
		Source: append([]routepolicy.Step(nil), in.Source...),
	}
	if in.Conditions != nil {
		out.Conditions = make([]routepolicy.ExecutionCondition, len(in.Conditions))
		for i, condition := range in.Conditions {
			out.Conditions[i] = condition
			if condition.Trace != nil {
				trace := copyConditionTrace(*condition.Trace)
				out.Conditions[i].Trace = &trace
			}
		}
	}
	if in.Children != nil {
		out.Children = make([]routepolicy.ExecutionNode, len(in.Children))
		for i := range in.Children {
			out.Children[i] = copyExecutionNode(in.Children[i])
		}
	}
	return out
}

func copyConditionTrace(in targetgroup.ConditionTrace) targetgroup.ConditionTrace {
	out := in
	if in.Children != nil {
		out.Children = make([]targetgroup.ConditionTrace, len(in.Children))
		for i := range in.Children {
			out.Children[i] = copyConditionTrace(in.Children[i])
		}
	}
	return out
}

func copyPlanChange(in *routepolicy.PlanChange) *routepolicy.PlanChange {
	if in == nil {
		return nil
	}
	out := &routepolicy.PlanChange{Change: in.Change, Next: deepPlanCopy(in.Next)}
	if in.Change.At != nil {
		at := *in.Change.At
		out.Change.At = &at
	}
	if in.Change.CheckedUntil != nil {
		until := *in.Change.CheckedUntil
		out.Change.CheckedUntil = &until
	}
	return out
}

func copyUnavailable(in []UnavailableProvider) []UnavailableProvider {
	if in == nil {
		return nil
	}
	return append([]UnavailableProvider(nil), in...)
}

func primaryErrorCode(err error) string {
	var sessionError *Error
	if errors.As(err, &sessionError) && sessionError.Code != "" {
		return sessionError.Code
	}
	return "primary_unavailable"
}

func primaryFailureFresh(record primaryRecord, now time.Time) bool {
	at := record.recordedAt
	if at.IsZero() {
		at = record.evaluatedAt
	}
	return !now.Before(at) && now.Sub(at) < 5*time.Second
}

// loadPrimaryRecord copies the cell record. The caller either holds DecisionRW
// or owns the cell gate; this never acquires authority.
func loadPrimaryRecord(cell *selectionCell) (primaryRecord, bool) {
	if cell == nil {
		return primaryRecord{}, false
	}
	cell.primaryMu.Lock()
	defer cell.primaryMu.Unlock()
	if cell.primary == nil {
		return primaryRecord{}, false
	}
	record := *cell.primary
	record.plan = slices.Clone(record.plan)
	record.unavailable = copyUnavailable(record.unavailable)
	record.pin = copyPin(record.pin)
	return record, true
}

func (r *Router) storePrimaryRecord(cell *selectionCell, record primaryRecord) {
	if cell == nil {
		return
	}
	cell.primaryMu.Lock()
	record.plan = slices.Clone(record.plan)
	record.unavailable = copyUnavailable(record.unavailable)
	record.pin = copyPin(record.pin)
	cell.primary = &record
	cell.primaryMu.Unlock()
}

// nextPlanChangeCached reuses the bounded search only for the same revision,
// model and desired provider, and only while the wall clock is inside the
// already searched window.
func (c *selectionCell) nextPlanChangeCached(view *configured.View, endpointID string, revision, model, desired string, at time.Time) *routepolicy.PlanChange {
	c.nextChangeMu.Lock()
	defer c.nextChangeMu.Unlock()
	cached := c.planChange
	if cached.revision == revision && cached.model == model && cached.desired == desired &&
		!at.Before(cached.at) && planChangeStillCovers(cached.value, at) {
		return copyPlanChange(cached.value)
	}
	value, err := view.Graph().NextPlanChange(endpointID, at)
	if err != nil {
		return nil
	}
	c.planChange = primaryNextChangeCache{revision: revision, model: model, desired: desired, at: at, value: copyPlanChange(value)}
	return copyPlanChange(value)
}

// cellCachedPlanChange copies the cell's cached plan change without running
// the bounded search.
func cellCachedPlanChange(cell *selectionCell) *routepolicy.PlanChange {
	if cell == nil {
		return nil
	}
	cell.nextChangeMu.Lock()
	defer cell.nextChangeMu.Unlock()
	return copyPlanChange(cell.planChange.value)
}

func planChangeStillCovers(value *routepolicy.PlanChange, at time.Time) bool {
	if value == nil {
		return false
	}
	switch value.Change.State {
	case "known":
		return value.Change.At != nil && at.Before(*value.Change.At)
	case "none_until":
		return value.Change.CheckedUntil != nil && at.Before(*value.Change.CheckedUntil)
	default:
		return false
	}
}

// RoutingPinAtLocked is the tree-free pin reader for snapshot projections that
// already hold DecisionRW. A route whose frozen execution tree exceeds the
// projection bound is reported as truncated, and this read must not expand that
// tree merely to recover pin metadata. It never takes authority or I/O.
func (r *Router) RoutingPinAtLocked(endpointID string) (*Pin, bool) {
	r.mapMu.Lock()
	cell := r.selections[endpointID]
	r.mapMu.Unlock()
	if cell == nil {
		return nil, false
	}
	pin, ok := loadCellPin(cell)
	if !ok {
		return nil, false
	}
	return copyPin(&pin), true
}

// RoutingObservationLocked is for snapshot projections that already hold
// DecisionRW for reading. It returns a deep copy and never takes authority.
func (r *Router) RoutingObservationLocked(endpointID string) (RoutingObservation, bool) {
	return r.RoutingObservationAtLocked(endpointID, r.now().UTC())
}

// RoutingObservationAtLocked shares the snapshot's captured instant as well as
// its decision lock. A stale coordinator record never describes a newer view.
func (r *Router) RoutingObservationAtLocked(endpointID string, at time.Time) (RoutingObservation, bool) {
	r.mapMu.Lock()
	cell := r.selections[endpointID]
	r.mapMu.Unlock()
	if cell == nil {
		return RoutingObservation{}, false
	}
	record, observed := loadPrimaryRecord(cell)
	view := r.runtime.Load()
	ep, ok := view.Graph().Endpoint(endpointID)
	if !ok {
		return RoutingObservation{}, false
	}
	if !observed || record.configRevision != view.Revision() || record.model != ep.Model {
		// Publication clears the coordinator record, not the durable pin or
		// last confirmed selection. Those facts remain observable meanwhile.
		record = primaryRecord{configRevision: view.Revision(), model: ep.Model}
		if current := cell.current.Load(); current != nil {
			record.desired = current.ProviderID
		}
	}
	var pin *Pin
	if current, ok := loadCellPin(cell); ok {
		pin = copyPin(&current)
	}
	plan, err := view.Graph().Plan(endpointID, at)
	if err != nil {
		plan = routepolicy.Plan{}
	}
	if r.BeforeTreeExpand != nil {
		r.BeforeTreeExpand()
	}
	tree, treeErr := view.Graph().ExecutionTree(endpointID, at)
	observation := RoutingObservation{
		Plan:        plan,
		Attempts:    ep.Attempts,
		Pin:         pin,
		Primary:     record.desired,
		Unavailable: copyUnavailable(record.unavailable),
		NextChange:  copyPlanChange(cell.nextPlanChangeCached(view, endpointID, record.configRevision, record.model, record.desired, at)),
		EvaluatedAt: record.evaluatedAt,
	}
	if treeErr == nil && tree.HasAllocation {
		copied := copyExecutionTree(tree)
		observation.Tree = &copied
		// A tree is the allocation authority; there is no single balanced
		// global primary to publish. Legacy routes keep the old fields.
		observation.Primary = ""
		observation.PrimaryBy = ""
	}
	if record.state == "error" {
		observation.CommitError = record.errorCode
	}
	if observation.Tree == nil {
		if pin != nil && pin.Provider == record.desired {
			observation.PrimaryBy = "pin"
		} else {
			observation.PrimaryBy = "plan"
		}
	}
	return observation, true
}

// EnsurePrimary commits the route's current primary through the existing
// selection authority: the pin when it passes the local check, otherwise the
// first plan item that does. Credential preflight stays outside the global
// mutation lock; the guard revalidates the cell, revision, model and provider
// at the captured commit instant.
func (r *Router) EnsurePrimary(ctx context.Context, endpointID string) error {
	if r.instanceEndpoint(endpointID) {
		return nil
	}
	r.runtime.DecisionRW.RLock()
	cell := r.selections[endpointID]
	view := r.runtime.Load()
	_, ok := view.Graph().Endpoint(endpointID)
	r.runtime.DecisionRW.RUnlock()
	if cell == nil || !ok {
		return sessionErr("endpoint_not_found", "endpoint is not configured")
	}

	cell.switchMu.Lock()
	defer cell.switchMu.Unlock()

	// Re-read after the per-route gate. Concurrent admissions may have queued
	// behind a predecessor that already produced a ready or failed record; they
	// must reuse it instead of repeating the local preflight.
	r.runtime.DecisionRW.RLock()
	view = r.runtime.Load()
	ep, ok := view.Graph().Endpoint(endpointID)
	if !ok || r.selections[endpointID] != cell {
		r.runtime.DecisionRW.RUnlock()
		return sessionErr("endpoint_not_found", "endpoint was removed or replaced")
	}
	if ep.SpecMode.Instance() {
		r.runtime.DecisionRW.RUnlock()
		return nil
	}
	revision, model := view.Revision(), ep.Model
	at := r.now().UTC()
	record, observed := loadPrimaryRecord(cell)
	current := cell.current.Load()
	pin, pinned := loadCellPin(cell)
	r.runtime.DecisionRW.RUnlock()

	// A pin whose wall-clock expiry passed is cancelled first: the expiry is
	// the next actual order change, so reaching it means plan order moved on.
	// The stored record described the pinned expectation and must not serve the
	// same-provider fast path anymore.
	if pinned && r.clearExpiredPin(ctx, endpointID, cell, pin, at) {
		pinned = false
		pin = Pin{}
		observed = false
		record = primaryRecord{}
	}

	plan, planErr := view.Graph().Plan(endpointID, at)
	if planErr != nil {
		plan = routepolicy.Plan{}
	}
	planIDs := planProviderIDs(plan)

	if observed && record.configRevision == revision && record.model == model {
		if record.state == "ready" && current != nil && current.ProviderID == record.desired &&
			slices.Equal(record.plan, planIDs) &&
			!at.Before(record.checkedAt) && at.Sub(record.checkedAt) < primaryWallClockInterval &&
			((record.pin == nil && !pinned) || (record.pin != nil && pinned && record.pin.Provider == pin.Provider)) {
			// Same provider and same pin state inside the recheck window:
			// refresh the instant and the bounded next-change window without any
			// write or preflight. checkedAt stays put so the 30-second sweep
			// still runs the local check.
			refreshed := record
			refreshed.evaluatedAt = at
			refreshed.recordedAt = at
			r.storePrimaryRecord(cell, refreshed)
			return nil
		}
		if record.state == "error" && primaryFailureFresh(record, at) {
			code := record.errorCode
			if code == "" {
				code = "primary_unavailable"
			}
			return sessionErr(code, "primary coordination is backing off after a local failure")
		}
	}

	if r.acquirePrimaryMutation != nil {
		end, err := r.acquirePrimaryMutation()
		if err != nil {
			return sessionErr("store_unavailable", "primary coordination is unavailable")
		}
		defer end()
	}

	// Local candidate resolution: the pin wins when it still passes the check,
	// otherwise the first plan item that does. Both checks run outside the
	// authority locks.
	var desired string
	var unavailable []UnavailableProvider
	if pinned {
		route, routeErr := view.Graph().Route(endpointID, pin.Provider)
		if routeErr == nil {
			if _, err := r.ResolveSelected(ctx, route); err == nil {
				desired = pin.Provider
			} else {
				unavailable = append(unavailable, UnavailableProvider{Provider: pin.Provider, Reason: primaryErrorCode(err)})
			}
		} else {
			// The pinned provider no longer supports the route model or was
			// removed; the publication path normally cleared it already.
			unavailable = append(unavailable, UnavailableProvider{Provider: pin.Provider, Reason: "provider_not_in_endpoint"})
		}
	}
	if desired == "" {
		for _, item := range plan.Items {
			route, routeErr := view.Graph().Route(endpointID, item.Provider)
			if routeErr != nil {
				unavailable = append(unavailable, UnavailableProvider{Provider: item.Provider, Reason: "provider_not_in_endpoint"})
				continue
			}
			if _, err := r.ResolveSelected(ctx, route); err != nil {
				unavailable = append(unavailable, UnavailableProvider{Provider: item.Provider, Reason: primaryErrorCode(err)})
				continue
			}
			desired = item.Provider
			break
		}
	}

	if desired == "" {
		// Keep the last confirmed selection and surface the reason; the next
		// wall-clock sweep retries after the failure backoff.
		record := primaryRecord{
			configRevision: revision, model: model, desired: "", plan: planIDs,
			state: "error", errorCode: "no_available_provider",
			evaluatedAt: at, checkedAt: at, unavailable: unavailable, recordedAt: r.now().UTC(),
		}
		if pinned {
			record.pin = copyPin(&pin)
		}
		r.storePrimaryRecord(cell, record)
		return sessionErr("no_available_provider", "no plan candidate passed the local check")
	}

	// Same provider: refresh the observation without a selection write or a
	// credential preflight; the provider pair and generation are reused.
	if current != nil && current.ProviderID == desired {
		record := primaryRecord{
			configRevision: revision, model: model, desired: desired, plan: planIDs,
			state: "ready", evaluatedAt: at, checkedAt: at, unavailable: unavailable, recordedAt: r.now().UTC(),
		}
		if pinned {
			record.pin = copyPin(&pin)
		}
		r.storePrimaryRecord(cell, record)
		return nil
	}

	preflightRevision := revision
	guard := func(currentView *configured.View, commitTime time.Time) error {
		if r.selections[endpointID] != cell {
			return sessionErr("endpoint_not_found", "endpoint was removed or replaced")
		}
		if currentView.Revision() != preflightRevision {
			return sessionErr(CodeRouteDecisionChanged, "configuration changed during primary preflight")
		}
		currentEndpoint, ok := currentView.Graph().Endpoint(endpointID)
		if !ok || currentEndpoint.Model != model {
			return sessionErr(CodeRouteDecisionChanged, "route changed during primary preflight")
		}
		return nil
	}
	result, err := r.commitSelectionGuarded(ctx, cell, endpointID, desired, preflightRevision, guard)
	if err != nil {
		var sessionError *Error
		if errors.As(err, &sessionError) && sessionError.Code == CodeRouteDecisionChanged {
			// Internal recompute only: leave the pending record so admission
			// retries instead of reusing a stale expectation.
			return err
		}
		record := primaryRecord{
			configRevision: revision, model: model, desired: desired, plan: planIDs,
			state: "error", errorCode: primaryErrorCode(err),
			evaluatedAt: at, checkedAt: at, unavailable: unavailable, recordedAt: r.now().UTC(),
		}
		if pinned {
			record.pin = copyPin(&pin)
		}
		r.storePrimaryRecord(cell, record)
		return err
	}
	record = primaryRecord{
		configRevision: result.ConfigRevision, model: model, desired: desired, plan: planIDs,
		state: "ready", evaluatedAt: at, checkedAt: at, unavailable: unavailable, recordedAt: r.now().UTC(),
	}
	if pinned {
		record.pin = copyPin(&pin)
	}
	r.storePrimaryRecord(cell, record)
	return nil
}

// clearPrimaryRecord drops the cell's coordination record. The next-change
// entry stays keyed by immutable revision/model/desired; a config change
// cannot reuse it, and authority never waits on the potentially long bounded
// search just to erase it.
func (r *Router) clearPrimaryRecord(cell *selectionCell) {
	if cell == nil {
		return
	}
	cell.primaryMu.Lock()
	cell.primary = nil
	cell.primaryMu.Unlock()
}

// admitPrimary is the cheap admission fast path for every route. A matching
// ready record whose durable selection already equals the desired primary
// needs no preflight; a fresh matching local failure is reused for five
// seconds. Every other case attempts one guarded coordination.
func (r *Router) admitPrimary(ctx context.Context, endpointID string) {
	if r.instanceEndpoint(endpointID) {
		return
	}
	r.runtime.DecisionRW.RLock()
	cell := r.selections[endpointID]
	view := r.runtime.Load()
	_, ok := view.Graph().Endpoint(endpointID)
	if cell == nil || !ok {
		r.runtime.DecisionRW.RUnlock()
		return
	}
	revision := view.Revision()
	at := r.now().UTC()
	record, observed := loadPrimaryRecord(cell)
	current := cell.current.Load()
	pin, pinned := loadCellPin(cell)
	r.runtime.DecisionRW.RUnlock()

	plan, planErr := view.Graph().Plan(endpointID, at)
	if planErr != nil {
		plan = routepolicy.Plan{}
	}
	planIDs := planProviderIDs(plan)
	if observed && record.configRevision == revision && record.state == "ready" &&
		current != nil && current.ProviderID == record.desired && slices.Equal(record.plan, planIDs) &&
		!at.Before(record.checkedAt) && at.Sub(record.checkedAt) < primaryWallClockInterval &&
		((record.pin == nil && !pinned) || (record.pin != nil && pinned && record.pin.Provider == pin.Provider)) {
		return
	}
	if observed && record.state == "error" && primaryFailureFresh(record, at) && record.configRevision == revision {
		return
	}
	// A contended cell gate means an in-flight coordination holds it (its
	// commit blocks inside saveSelection in tests, or resolves credentials in
	// production). Never queue admission behind it: the commit publishes and
	// the Begin capture below revalidates under the decision read lock.
	if !cell.switchMu.TryLock() {
		return
	}
	cell.switchMu.Unlock()
	_ = r.EnsurePrimary(ctx, endpointID)
}

// capturePrimarySelectionLocked validates the current primary instant and
// returns the exact immutable view and selection this request must use.
func (r *Router) capturePrimarySelectionLocked(endpointID string) (admissionSelection, bool) {
	cell := r.selections[endpointID]
	view := r.runtime.Load()
	captured := admissionSelection{cell: cell, view: view}
	if cell == nil {
		return captured, true
	}
	if current := cell.current.Load(); current != nil {
		row := *current
		captured.current = &row
	}
	ep, ok := view.Graph().Endpoint(endpointID)
	if !ok {
		return captured, true
	}
	if ep.SpecMode.Instance() {
		return captured, true
	}
	revision := view.Revision()
	at := r.now().UTC()
	record, observed := loadPrimaryRecord(cell)
	if !observed {
		// No coordination record yet: admit the last confirmed selection like
		// the legacy non-group routes did; the coordinator reconciles behind.
		return captured, captured.current != nil
	}
	if record.configRevision != revision || record.model != ep.Model {
		return captured, false
	}
	if pin, pinned := loadCellPin(cell); pinned && record.pin != nil && record.pin.Provider != pin.Provider {
		return captured, false
	}
	captured.primaryRecord = &record
	switch record.state {
	case "ready":
		return captured, captured.current != nil && captured.current.ProviderID == record.desired
	case "error":
		if record.errorCode == "no_available_provider" {
			// The last confirmed selection remains the admitted authority; with
			// no selection the request fails downstream with the empty-route
			// error instead of looping admission.
			return captured, true
		}
		return captured, primaryFailureFresh(record, at)
	default:
		return captured, false
	}
}
