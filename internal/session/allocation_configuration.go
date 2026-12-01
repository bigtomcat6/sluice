package session

import (
	"context"
	"math"
	"sort"
	"time"

	"sluice/internal/configured"
	"sluice/internal/credentials"
	"sluice/internal/routepolicy"
	"sluice/internal/store"
)

// Allocation publication is a process-memory view of the durable journal and
// epoch set. It is intentionally not a second durable store and adds no wire
// fields. The phase is the send/capture fence owned by T13; the durable rows
// remain owned by store.AllocationPublication / AllocationEpoch.
const (
	CodeAllocationPublicationPending     = "allocation_publication_pending"
	CodeAllocationPublicationUnavailable = "allocation_publication_unavailable"
)

type AllocationPublicationPhase string

const (
	// AllocationPublicationUnavailable means startup could not prove which
	// disk bytes produced the runtime view. New allocation work must fail
	// closed; legacy routes keep their existing plan.
	AllocationPublicationUnavailable AllocationPublicationPhase = "unavailable"
	// AllocationPublicationPending means a durable journal exists, or a save
	// outcome is not yet reconciled with the same-source disk read.
	AllocationPublicationPending AllocationPublicationPhase = "pending"
	// AllocationPublicationReady means the epoch set matches the active disk
	// revision and may be frozen into new allocation admissions.
	AllocationPublicationReady AllocationPublicationPhase = "ready"
)

// AllocationPublicationView is an immutable, private projection of the
// allocation journal. Epochs are sorted by endpoint/group.
type AllocationPublicationView struct {
	Phase        AllocationPublicationPhase
	DiskRevision string
	Epochs       []store.AllocationEpoch
}

type allocationEpochKey struct{ endpointID, groupID string }

type allocationPublicationState struct {
	phase        AllocationPublicationPhase
	diskRevision string
	epochs       map[allocationEpochKey]store.AllocationEpoch
}

func (r *Router) allocationPublicationState() *allocationPublicationState {
	if r == nil {
		return nil
	}
	return r.allocation.Load()
}

// AllocationPublication returns a copy of the current private publication
// view. It is lock-free: callers may use it while holding DecisionRW.
func (r *Router) AllocationPublication() AllocationPublicationView {
	state := r.allocationPublicationState()
	if state == nil {
		return AllocationPublicationView{Phase: AllocationPublicationUnavailable}
	}
	out := AllocationPublicationView{Phase: state.phase, DiskRevision: state.diskRevision}
	out.Epochs = make([]store.AllocationEpoch, 0, len(state.epochs))
	for _, epoch := range state.epochs {
		out.Epochs = append(out.Epochs, epoch)
	}
	sort.Slice(out.Epochs, func(i, j int) bool {
		if out.Epochs[i].EndpointID != out.Epochs[j].EndpointID {
			return out.Epochs[i].EndpointID < out.Epochs[j].EndpointID
		}
		return out.Epochs[i].GroupID < out.Epochs[j].GroupID
	})
	return out
}

// AllocationEpoch freezes one durable rule epoch for an admission. It returns
// false while the publication is pending or unavailable, so a caller cannot
// CAS a binding against a journal it has not settled.
func (r *Router) AllocationEpoch(endpointID, groupID string) (store.AllocationEpoch, bool) {
	state := r.allocationPublicationState()
	if state == nil || state.phase != AllocationPublicationReady {
		return store.AllocationEpoch{}, false
	}
	epoch, ok := state.epochs[allocationEpochKey{endpointID: endpointID, groupID: groupID}]
	return epoch, ok
}

// AllocationFence is the pre-capture and pre-send configuration guard. It is
// memory-only and deliberately never waits for a database, credential or file
// operation: a pending publication rejects, and the publication wake later
// makes the new epoch visible.
func (r *Router) AllocationFence() error {
	state := r.allocationPublicationState()
	if state == nil {
		return sessionErr(CodeAllocationPublicationUnavailable, "allocation publication is unavailable")
	}
	switch state.phase {
	case AllocationPublicationReady:
		return nil
	case AllocationPublicationPending:
		return sessionErr(CodeAllocationPublicationPending, "allocation publication is pending")
	default:
		return sessionErr(CodeAllocationPublicationUnavailable, "allocation publication is unavailable")
	}
}

func (r *Router) installAllocationPublicationState(state *allocationPublicationState) {
	r.allocation.Store(state)
	r.notifyAllocationPublicationChanged()
}

func (r *Router) storeAllocationPublication(phase AllocationPublicationPhase, diskRevision string, epochs []store.AllocationEpoch) {
	state := &allocationPublicationState{phase: phase, diskRevision: diskRevision, epochs: make(map[allocationEpochKey]store.AllocationEpoch, len(epochs))}
	for _, epoch := range epochs {
		state.epochs[allocationEpochKey{endpointID: epoch.EndpointID, groupID: epoch.GroupID}] = epoch
	}
	r.installAllocationPublicationState(state)
}

func documentHasAllocationGroups(doc credentials.RouterDocument) bool {
	for _, group := range doc.Groups {
		if group.Kind == routepolicy.KindAllocation && !group.SpecMode.Instance() {
			return true
		}
	}
	return false
}

// restoreAllocationPublication reconciles the durable epoch set with the one
// private snapshot that also produced the startup runtime view. It never
// reads a second document to invent a disk revision. A failure leaves the
// allocation fence closed without disturbing the legacy view.
func (r *Router) restoreAllocationPublication(ctx context.Context, view *configured.View) {
	if r.routerPath == "" || r.compileCandidate == nil {
		return
	}
	doc, diskRevision, err := r.readRouterSnapshot(r.routerPath)
	if err != nil {
		r.storeAllocationPublication(AllocationPublicationUnavailable, "", nil)
		return
	}
	revision, err := randomViewRevision()
	if err != nil {
		r.storeAllocationPublication(AllocationPublicationUnavailable, "", nil)
		return
	}
	compiled, err := r.compileCandidate(doc, revision)
	if err != nil || compiled == nil || view == nil || compiled.Graph().PrivateRevision() != view.Graph().PrivateRevision() {
		r.storeAllocationPublication(AllocationPublicationUnavailable, "", nil)
		return
	}
	epochs, err := r.resolveAllocationRules(ctx, diskRevision, compiled.Graph().AllocationRules())
	if err != nil {
		r.storeAllocationPublication(AllocationPublicationPending, diskRevision, nil)
		return
	}
	r.storeAllocationPublication(AllocationPublicationReady, diskRevision, epochs)
}

// publishAllocationConfiguration is the durable publication path. MutationMu
// remains the serial owner, but DecisionRW is taken only to mark pending and
// to install the settled memory view. The snapshot read, candidate encoding,
// stage, atomic save, same-source disk read and resolve all run without an
// authority/session/capacity lock. On any failure after the journal exists,
// the actual disk bytes decide between restoring the base state or staying
// pending; an unknown digest is never guessed.
func (r *Router) publishAllocationConfiguration(ctx context.Context, current *configured.View, doc credentials.RouterDocument, baseDigest string, next credentials.RouterDocument, at time.Time, selections map[string]string, markPublished func(), capture ...func()) (*configured.View, []string, error) {
	previousState := r.allocation.Load()
	previousView := r.AllocationPublication()
	r.runtime.DecisionRW.Lock()
	r.storeAllocationPublication(AllocationPublicationPending, baseDigest, previousView.Epochs)
	r.runtime.DecisionRW.Unlock()
	restorePrevious := func() {
		if previousState != nil {
			r.installAllocationPublicationState(previousState)
			return
		}
		r.storeAllocationPublication(AllocationPublicationUnavailable, "", nil)
	}

	// Compile the base snapshot from the same bytes whose digest is about to be
	// staged. The running view must be that document; otherwise an external
	// edit already made the runtime authority stale and no epoch may be guessed.
	baseRevision, err := randomViewRevision()
	if err != nil {
		r.storeAllocationPublication(AllocationPublicationUnavailable, "", nil)
		return nil, nil, sessionErr(CodeInternal, "a view revision could not be generated")
	}
	baseView, err := r.compileCandidate(doc, baseRevision)
	if err != nil || baseView == nil || baseView.Graph().PrivateRevision() != current.Graph().PrivateRevision() {
		r.storeAllocationPublication(AllocationPublicationUnavailable, baseDigest, nil)
		return nil, nil, sessionErr(CodeConfigMutationUnavailable, "the router document does not match the running view")
	}
	baseRules := baseView.Graph().AllocationRules()
	// Recovery after a pre-rename failure owns a bounded context independent of
	// the request. A canceled request must still be able to withdraw the staged
	// journal and restore the base bytes; an expired request context would
	// otherwise leave the journal pending until restart.
	recoverBase := func() {
		recoveryCtx, cancel := context.WithTimeout(context.Background(), selectionFinalizeTimeout)
		defer cancel()
		r.recoverAllocationDisk(recoveryCtx, baseDigest, baseRules)
	}

	nextDoc, candidate, err := r.prepareConfigurationCandidate(ctx, doc, current, next)
	if err != nil {
		restorePrevious()
		return nil, nil, err
	}
	reclaimed := make([]string, 0)
	for _, ep := range candidate.Graph().Endpoints() {
		if _, exists := current.Graph().Endpoint(ep.ID); exists {
			continue
		}
		if err := r.store.DeleteEndpointRoutingState(ctx, ep.ID); err != nil {
			restorePrevious()
			return nil, nil, sessionErr(CodeConfigMutationUnavailable, "previous link routing state could not be cleared")
		}
		reclaimed = append(reclaimed, ep.ID)
	}

	baseEpochs, err := r.resolveAllocationRules(ctx, baseDigest, baseRules)
	if err != nil {
		// The durable state does not truthfully describe the active bytes.
		// Keep the fence closed rather than publishing against a guess; the
		// bounded recovery context can still prove the base bytes.
		recoverBase()
		return nil, nil, sessionErr(CodeConfigMutationUnavailable, "allocation publication could not be reconciled")
	}
	candidateDigest, err := r.routerWriteDigest(nextDoc)
	if err != nil {
		r.storeAllocationPublication(AllocationPublicationReady, baseDigest, baseEpochs)
		return nil, nil, err
	}

	var warnings []string
	var epochs []store.AllocationEpoch
	var finalizeCtx context.Context
	var cancelFinalize context.CancelFunc
	committedAt := r.now().UTC()
	if candidateDigest == baseDigest {
		// The writer would produce the active bytes again. No journal or rename
		// is needed; the candidate rules still have to match this exact disk.
		epochs, err = r.resolveAllocationRules(ctx, baseDigest, candidate.Graph().AllocationRules())
		if err != nil {
			recoverBase()
			return nil, nil, sessionErr(CodeConfigMutationUnavailable, "allocation publication could not be reconciled")
		}
	} else {
		if err := r.stageAllocationRules(ctx, store.AllocationPublication{
			BaseDiskRevision: baseDigest, CandidateDiskRevision: candidateDigest,
			Rules: candidate.Graph().AllocationRules(),
		}); err != nil {
			recoverBase()
			return nil, nil, sessionErr(CodeConfigMutationUnavailable, "the allocation publication could not be prepared")
		}
		result, err := r.writeRouter(ctx, r.routerPath, nextDoc)
		if err != nil || !result.Committed {
			recoverBase()
			return nil, nil, sessionErr(CodeConfigMutationUnavailable, "the router document could not be committed")
		}
		warnings = orderWarnings(result.Warnings)
		committedAt = result.CommittedAt

		// The rename is the commit point. Everything after it belongs to the
		// Core's shared finalization deadline, not the request: a canceled
		// client must not leave candidate bytes with the old memory view.
		finalizeCtx, cancelFinalize = context.WithDeadline(context.WithoutCancel(ctx), committedAt.Add(selectionFinalizeTimeout))
		defer cancelFinalize()

		// Re-read the exact bytes that are now active. This second snapshot is
		// the same source used for Resolve; the candidate memory view is not
		// trusted for the durable read.
		diskDoc, diskDigest, err := r.readRouterSnapshot(r.routerPath)
		if err != nil {
			r.storeAllocationPublication(AllocationPublicationPending, baseDigest, nil)
			return nil, nil, sessionErr(CodeConfigMutationUnavailable, "the committed router document could not be read")
		}
		if diskDigest != candidateDigest {
			recoverBase()
			return nil, nil, sessionErr(CodeConfigMutationUnavailable, "the committed router document does not match the candidate")
		}
		diskView, err := r.compileCandidate(diskDoc, candidate.Revision())
		if err != nil || diskView == nil || diskView.Graph().PrivateRevision() != candidate.Graph().PrivateRevision() {
			r.storeAllocationPublication(AllocationPublicationPending, baseDigest, nil)
			return nil, nil, sessionErr(CodeConfigMutationUnavailable, "the committed router document could not be compiled")
		}
		epochs, err = r.resolveAllocationRules(finalizeCtx, diskDigest, diskView.Graph().AllocationRules())
		if err != nil {
			r.storeAllocationPublication(AllocationPublicationPending, baseDigest, nil)
			return nil, nil, sessionErr(CodeConfigMutationUnavailable, "the allocation publication could not be resolved")
		}
	}

	if r.beforeAllocationPublish != nil {
		r.beforeAllocationPublish()
	}
	if finalizeCtx == nil {
		finalizeCtx, cancelFinalize = context.WithDeadline(context.WithoutCancel(ctx), committedAt.Add(selectionFinalizeTimeout))
		defer cancelFinalize()
	}

	// Persist pins and reconcile selections outside DecisionRW. MutationMu is
	// still the serial owner of pin add/delete/expiry/restore as well as selection
	// commits. None can interleave between pin preparation and installation;
	// admissions keep using the old view until the short memory publish below.
	snapshot := r.snapshotAllocationCells()
	for _, endpointID := range reclaimed {
		delete(snapshot.pending, endpointID)
	}
	alignment := r.planAllocationMembershipFor(candidate, snapshot)
	pins := r.prepareAllocationPins(finalizeCtx, candidate, at, alignment.cells)
	r.prepareAllocationSelections(finalizeCtx, candidate, selections, snapshot.pending, &alignment)

	r.runtime.DecisionRW.Lock()
	previous := make(map[string]store.EndpointSelection, len(r.selections))
	for id, cell := range r.selections {
		if row := cell.current.Load(); row != nil {
			previous[id] = *row
		}
	}
	r.runtime.publishCandidateLocked(candidate)
	r.storeAllocationPublication(AllocationPublicationReady, candidateDigest, epochs)
	for _, endpointID := range reclaimed {
		delete(r.pendingCleanup, endpointID)
	}
	markPublished()
	r.applyAllocationPinsLocked(pins)
	warnings = append(warnings, r.applyAllocationAlignmentLocked(alignment)...)
	for _, ep := range candidate.Graph().Endpoints() {
		if old, ok := previous[ep.ID]; ok {
			row := r.selections[ep.ID].current.Load()
			if row != nil && old.ProviderID != row.ProviderID {
				warnings = append(warnings, "selection_changed:"+ep.ID)
			}
		}
		if old, ok := current.Graph().Endpoint(ep.ID); ok && old.Limit != ep.Limit {
			warnings = append(warnings, "declaration_limits_changed:"+ep.ID)
		}
	}
	for _, fn := range capture {
		fn()
	}
	cleanup := make([]string, 0, len(r.pendingCleanup))
	for endpointID := range r.pendingCleanup {
		cleanup = append(cleanup, endpointID)
	}
	r.runtime.DecisionRW.Unlock()

	// Endpoint routing-state cleanup runs after the new view is visible, so a
	// concurrent admission on the old view cannot race its delete. Failures
	// keep the pending marker and the fixed warning; a later publication or
	// restart retries without inventing success.
	warnings = append(warnings, r.cleanupAllocationEndpoints(finalizeCtx, cleanup)...)
	return candidate, orderWarnings(warnings), nil
}

type allocationCellSnapshot struct {
	cells   map[string]*selectionCell
	pending map[string]bool
}

func (r *Router) snapshotAllocationCells() allocationCellSnapshot {
	r.runtime.DecisionRW.RLock()
	defer r.runtime.DecisionRW.RUnlock()
	snapshot := allocationCellSnapshot{cells: make(map[string]*selectionCell, len(r.selections)), pending: make(map[string]bool, len(r.pendingCleanup))}
	for id, cell := range r.selections {
		snapshot.cells[id] = cell
	}
	for id, pending := range r.pendingCleanup {
		snapshot.pending[id] = pending
	}
	return snapshot
}

type allocationAddedCell struct {
	id   string
	cell *selectionCell
}

type allocationAlignmentPlan struct {
	cells      map[string]*selectionCell
	removed    []string
	added      []allocationAddedCell
	selections map[*selectionCell]*store.EndpointSelection
	warnings   []string
}

// planAllocationMembershipFor computes cell membership against the candidate
// view without mutating the live map.
func (r *Router) planAllocationMembershipFor(view *configured.View, snapshot allocationCellSnapshot) allocationAlignmentPlan {
	plan := allocationAlignmentPlan{cells: snapshot.cells, selections: make(map[*selectionCell]*store.EndpointSelection)}
	graph := view.Graph()
	for id := range snapshot.cells {
		if _, ok := graph.Endpoint(id); !ok {
			plan.removed = append(plan.removed, id)
		}
	}
	for _, ep := range graph.Endpoints() {
		if plan.cells[ep.ID] == nil {
			cell := &selectionCell{}
			plan.cells[ep.ID] = cell
			plan.added = append(plan.added, allocationAddedCell{id: ep.ID, cell: cell})
		}
	}
	return plan
}

func (r *Router) prepareAllocationPins(ctx context.Context, view *configured.View, at time.Time, cells map[string]*selectionCell) []allocationPinUpdate {
	graph := view.Graph()
	out := make([]allocationPinUpdate, 0)
	for _, ep := range graph.Endpoints() {
		cell := cells[ep.ID]
		pin, pinned := loadCellPin(cell)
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
			out = append(out, allocationPinUpdate{cell: cell})
			continue
		}
		updated := pin
		updated.ExpiresAt = pinExpiryForView(view, ep.ID, at)
		if err := r.store.PutRoutePin(ctx, pinToRow(ep.ID, updated)); err != nil {
			continue
		}
		out = append(out, allocationPinUpdate{cell: cell, pin: copyPin(&updated)})
	}
	return out
}

type allocationPinUpdate struct {
	cell *selectionCell
	pin  *Pin
}

func (r *Router) applyAllocationPinsLocked(updates []allocationPinUpdate) {
	for _, update := range updates {
		r.storeCellPin(update.cell, update.pin)
	}
}

func (r *Router) prepareAllocationSelections(ctx context.Context, view *configured.View, requested map[string]string, pending map[string]bool, plan *allocationAlignmentPlan) {
	graph := view.Graph()
	for endpointID, cell := range plan.cells {
		if _, ok := graph.Endpoint(endpointID); !ok {
			continue
		}
		if pending[endpointID] {
			plan.selections[cell] = nil
			continue
		}
		current, err := r.selectionAuthority(ctx, cell, endpointID)
		if err != nil {
			plan.selections[cell] = nil
			plan.warnings = append(plan.warnings, selectionNotPersistedWarning)
			continue
		}
		desired, explicit := "", false
		if requested != nil {
			desired, explicit = requested[endpointID]
		}
		if current != nil && (!explicit || current.ProviderID == desired) {
			if _, err := graph.Route(endpointID, current.ProviderID); err == nil {
				if cell.current.Load() == nil {
					plan.selections[cell] = current
				}
				continue
			} else if !routeMissing(err) {
				plan.selections[cell] = nil
				plan.warnings = append(plan.warnings, selectionNotPersistedWarning)
				continue
			}
		}
		if ctx.Err() != nil {
			plan.selections[cell] = nil
			plan.warnings = append(plan.warnings, selectionNotPersistedWarning)
			continue
		}
		ep, ok := graph.Endpoint(endpointID)
		if !ok {
			continue
		}
		if len(ep.Upstreams) == 0 {
			if err := r.store.DeleteEndpointSelection(ctx, endpointID); err != nil {
				plan.selections[cell] = nil
				plan.warnings = append(plan.warnings, selectionNotPersistedWarning)
				continue
			}
			plan.selections[cell] = nil
			continue
		}
		if !explicit {
			desired = ep.Upstreams[0].Provider
		}
		generation := int64(1)
		if current != nil {
			if current.Generation == math.MaxInt64 {
				plan.selections[cell] = nil
				plan.warnings = append(plan.warnings, selectionNotPersistedWarning)
				continue
			}
			generation = current.Generation + 1
		}
		row := store.EndpointSelection{EndpointID: endpointID, ProviderID: desired, Generation: generation, SelectedAtMS: r.now().UTC().UnixMilli()}
		if err := r.saveSelection(ctx, row); err != nil || ctx.Err() != nil {
			plan.selections[cell] = nil
			plan.warnings = append(plan.warnings, selectionNotPersistedWarning)
			continue
		}
		plan.selections[cell] = &row
	}
}

func (r *Router) applyAllocationAlignmentLocked(plan allocationAlignmentPlan) []string {
	r.mapMu.Lock()
	for _, endpointID := range plan.removed {
		delete(r.selections, endpointID)
		for key := range r.states {
			if key.EndpointID == endpointID {
				delete(r.states, key)
			}
		}
	}
	for _, added := range plan.added {
		r.selections[added.id] = added.cell
	}
	r.mapMu.Unlock()
	for _, endpointID := range plan.removed {
		r.pendingCleanup[endpointID] = true
	}
	for cell, row := range plan.selections {
		r.clearPrimaryRecord(cell)
		r.publishSelection(cell, row)
	}
	return plan.warnings
}

func (r *Router) cleanupAllocationEndpoints(ctx context.Context, endpointIDs []string) []string {
	var warnings []string
	cleared := make([]string, 0, len(endpointIDs))
	for _, endpointID := range endpointIDs {
		if err := r.store.DeleteEndpointRoutingState(ctx, endpointID); err != nil {
			warnings = append(warnings, selectionNotPersistedWarning)
			continue
		}
		cleared = append(cleared, endpointID)
	}
	if len(cleared) != 0 {
		r.runtime.DecisionRW.Lock()
		for _, endpointID := range cleared {
			delete(r.pendingCleanup, endpointID)
		}
		r.runtime.DecisionRW.Unlock()
	}
	return warnings
}

// PublishedConfiguration returns the private document that produced the active
// view. MutationMu serializes it with publication, DecisionRW is not held
// across the file read, and allocation documents additionally prove the bytes
// still compile to that exact view. An unsettled allocation publication is a
// defined unavailable result, never a mix of two configurations. Legacy
// documents keep their historical external-edit read because Core owns the
// write path and MutationMu already excludes a Core rename.
func (r *Router) PublishedConfiguration(ctx context.Context) (*configured.View, credentials.RouterDocument, error) {
	unavailable := func() (*configured.View, credentials.RouterDocument, error) {
		return nil, credentials.RouterDocument{}, sessionErr(CodeConfigMutationUnavailable, "configuration is unavailable")
	}
	if r == nil || r.routerPath == "" || r.compileCandidate == nil {
		return unavailable()
	}
	if err := ctx.Err(); err != nil {
		return unavailable()
	}
	r.runtime.MutationMu.Lock()
	defer r.runtime.MutationMu.Unlock()
	if err := ctx.Err(); err != nil {
		return unavailable()
	}
	r.runtime.DecisionRW.RLock()
	view := r.runtime.Load()
	r.runtime.DecisionRW.RUnlock()
	if view == nil || view.Graph() == nil {
		return unavailable()
	}
	doc, _, err := r.readRouterSnapshot(r.routerPath)
	if err != nil {
		return unavailable()
	}
	if err := ctx.Err(); err != nil {
		return unavailable()
	}
	// Allocation publication has a durable same-source contract: an unsettled
	// journal or a disk/view mismatch is unavailable. Legacy documents keep
	// their historical external-edit read (the revision still owns the policy),
	// but MutationMu already prevents observing a Core rename mid-publication.
	state := r.allocation.Load()
	if len(view.Graph().AllocationRules()) != 0 || documentHasAllocationGroups(doc) {
		// Routing identity intentionally ignores cosmetics. A matching graph
		// cannot prove that a renamed document's publication finished.
		if state == nil || state.phase != AllocationPublicationReady {
			return unavailable()
		}
		compiled, err := r.compileCandidate(doc, view.Revision())
		if err != nil || compiled == nil || compiled.Graph().PrivateRevision() != view.Graph().PrivateRevision() {
			return unavailable()
		}
	}
	return view, doc, nil
}

// recoverAllocationDisk is the bounded post-failure reconciliation: it reads
// the actual private bytes once and restores Ready only when they are the
// expected base and Resolve accepts them. Candidate or unknown bytes keep the
// memory fence pending because the running view still describes the base.
func (r *Router) recoverAllocationDisk(ctx context.Context, baseDigest string, baseRules []routepolicy.RuleIdentity) {
	_, diskDigest, err := r.readRouterSnapshot(r.routerPath)
	if err != nil {
		r.storeAllocationPublication(AllocationPublicationPending, baseDigest, nil)
		return
	}
	if diskDigest != baseDigest {
		r.storeAllocationPublication(AllocationPublicationPending, baseDigest, nil)
		return
	}
	epochs, err := r.resolveAllocationRules(ctx, diskDigest, baseRules)
	if err != nil {
		r.storeAllocationPublication(AllocationPublicationPending, baseDigest, nil)
		return
	}
	r.storeAllocationPublication(AllocationPublicationReady, diskDigest, epochs)
}
