package app

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"sync"
	"time"

	"sluice/internal/capacity"
	"sluice/internal/configured"
	"sluice/internal/credentials"
	"sluice/internal/gateway"
	"sluice/internal/health"
	"sluice/internal/routepolicy"
	"sluice/internal/session"
	"sluice/internal/store"
	"sluice/internal/upstream"
)

// allocationStartsAtExecution reports whether this request's actual first
// entry is under an allocation node. A legacy-first route keeps the old flat
// admission even when its persisted primary happens to be an allocation
// member. An explicit pin outside the allocation subtree overrides an
// allocation-first structure; a provider that also occurs outside allocation is
// never used to infer that its inside occurrence ran.
func (d *Dispatcher) allocationStartsAtExecution(graph *configured.Graph, endpoint string, request gateway.ValidatedRequest, at time.Time) bool {
	return d.router.AllocationStartsAtExecutionForRequest(graph, endpoint, request, at)
}

// allocationSendGrant is the single-owner handoff for one chosen allocation
// target. It carries the already-reserved capacity and health tickets plus the
// exact provider/model, resolved credential and health identity/order. The
// caller that builds it owns every unused resource until take transfers both
// tickets to the original send path.
type allocationSendGrant struct {
	mu        sync.Mutex
	capacity  *capacity.Ticket
	health    *health.Ticket
	identity  health.Identity
	order     uint64
	provider  string
	model     string
	key       string
	nodeKey   string
	first     bool
	issued    bool
	hasHealth bool
	// deferHealth marks an already-bound target whose health gate moves to
	// BeginAttempt so a real cooling/busy skip can advance the frozen cursor.
	// The queued ticket is only capacity; the send path must Reserve again.
	deferHealth bool
	// healthBypass is the original N=1 first-send exception after every
	// candidate was health-skipped. It never bypasses the capacity gate.
	healthBypass bool
}

func (g *allocationSendGrant) take() (*capacity.Ticket, *health.Ticket) {
	if g == nil {
		return nil, nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	capacityTicket, healthTicket := g.capacity, g.health
	g.capacity, g.health = nil, nil
	return capacityTicket, healthTicket
}

func (g *allocationSendGrant) releaseUnsent() {
	if g == nil {
		return
	}
	g.mu.Lock()
	capacityTicket, healthTicket := g.capacity, g.health
	g.capacity, g.health = nil, nil
	g.mu.Unlock()
	finishCapacity(capacityTicket, capacity.Finish{})
	abandonHealth(healthTicket)
}

// needsHealthGate reports that this grant carries capacity only. The send path
// must take the normal health owner exactly once before BeginAttempt; an N=1
// bypass deliberately has none.
func (g *allocationSendGrant) needsHealthGate() bool {
	if g == nil {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return !g.hasHealth && !g.healthBypass
}

func (g *allocationSendGrant) bypassesHealth() bool {
	if g == nil {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.healthBypass
}

func (g *allocationSendGrant) verify(d *Dispatcher, route configured.Route, key string, order uint64) error {
	if g == nil {
		return &Error{Code: "config_changed", Status: http.StatusServiceUnavailable}
	}
	g.mu.Lock()
	provider, model, identity, grantOrder, first := g.provider, g.model, g.identity, g.order, g.first
	issued, hasHealth := g.issued, g.hasHealth
	g.mu.Unlock()
	if !issued || route.ProviderID != provider || route.ModelID != model {
		return &Error{Code: "config_changed", Status: http.StatusServiceUnavailable}
	}
	if hasHealth {
		id, ok := d.allocationHealthIdentity(route, key)
		// The entry path reserves health before its CAS and then BeginAttempt
		// performs its own credential read. Only an identical credential
		// identity may reuse the existing owner; the first send also proves the
		// exact captured order that admission used.
		if !ok || first && order != grantOrder {
			return &Error{Code: "config_changed", Status: http.StatusServiceUnavailable}
		}
		if id != identity {
			return errCapacitySnapshotChanged
		}
	}
	return nil
}

func (d *Dispatcher) allocationHealthIdentity(route configured.Route, key string) (health.Identity, bool) {
	if d.health == nil {
		return health.Identity{}, false
	}
	currentView := d.runtime.Load()
	if currentView == nil || currentView.Graph() == nil {
		return health.Identity{}, false
	}
	current, exists := currentView.Graph().Provider(route.ProviderID)
	currentRoute, err := currentView.Graph().RouteTarget(route.EndpointID, route.ProviderID, route.ModelID)
	if !exists || err != nil || !configured.SameTarget(route, currentRoute) {
		return health.Identity{}, false
	}
	return d.health.Identity(providerHealthConfig(current), current.ID, route.ModelID, key), true
}

// beginAllocation performs the initial tree admission. It freezes the tree,
// chooses a capacity leaf outside every lock, captures the selected health
// owner in the CAS guard, and only then asks the session router to persist the
// initial binding. A CAS loser or a health/credential change refunds the whole
// grant and retries from the refreshed binding.
func (d *Dispatcher) beginAllocation(ctx context.Context, endpoint, hash string, request gateway.ValidatedRequest, receipt time.Time) (*session.RequestSelection, string, *allocationSendGrant, error) {
	admission, err := d.router.PrepareAllocationRequest(ctx, endpoint, hash, request, receipt)
	if err != nil {
		return nil, "", nil, err
	}
	if refusal := admission.ContinuationThinkingRefusal(); refusal != nil {
		// A live recorded allocation continuation is fixed to its exact bound
		// provider. Its typed refusal is terminal before health or capacity can
		// skip the target or another member can be selected.
		return d.endAllocationFailure(ctx, admission, upstream.CodeThinkingUnsupported, refusal)
	}
	if admission.AllTargetsThinkingBlocked() {
		// No frozen target can express the request. Fail before the first
		// capacity selection with the safe target/field refusal; no credential,
		// binding, attempt row or health state was created.
		return d.endAllocationFailure(ctx, admission, upstream.CodeThinkingUnsupported, admission.ThinkingRefusal())
	}
	facts := admission.Facts()
	view := d.runtime.Load()
	if view == nil || view.Graph() == nil {
		return d.endAllocationFailure(ctx, admission, "config_changed", nil)
	}
	ep, ok := view.Graph().Endpoint(endpoint)
	if !ok {
		return d.endAllocationFailure(ctx, admission, "config_changed", nil)
	}
	publicModel := ep.Model
	// This initial pre-grant tree wait keeps the ordinary request deadline.
	// The cache-shrink extension is applied only by the ordinary frozen
	// failover path once the exact cache-affine target is selected; legacy
	// allocation tree admission does not widen it.
	capacityDeadline := receipt.Add(d.waitBudget())
	healthSkipped := map[string]bool{}
	var capacityRetry *time.Time
	providerKeys, keyErr := allocationProviderKeys(view.Graph(), endpoint, receipt)
	if keyErr != nil {
		return d.endAllocationFailure(ctx, admission, "config_changed", keyErr)
	}
	for {
		if err := ctx.Err(); err != nil {
			return d.endAllocationFailure(ctx, admission, allocationContextCode(ctx), err)
		}
		if d.isDraining() {
			return d.endAllocationFailure(ctx, admission, "router_draining", errCapacityDraining)
		}
		cooling := d.allocationCoolingExclusions(publicModel)
		excluded := allocationExcludedSourceKeys(providerKeys, cooling, healthSkipped)
		// A valid binding is one capacity-only entry until the send path's
		// health gate proves it. Excluding a bound leaf here would leave the
		// bound node with no child and turn a legal health skip into a
		// structural store failure.
		unfiltered := admission.CapacityTree(nil)
		deferred := allocationBoundLeafKeys(unfiltered)
		excluded = allocationDropExcludedKeys(excluded, deferred)
		pick, capacityTicket, full, err := d.selectAllocationCapacity(ctx, admission.CapacityTree(excluded), endpoint, hash, capacityDeadline, 1, facts, d.allocationWaitGuard(admission, nil))
		n1Bypass := false
		if err != nil && errors.Is(err, errAllocationNoCandidate) && ep.Attempts == 1 && len(excluded) > 0 {
			// The original N=1 exception: every candidate was health-skipped.
			// Only a deterministic frozen first entry may take it, and the
			// capacity gate below still decides whether a send is possible.
			if startTree, ok := allocationFirstEntryTree(unfiltered); ok {
				pick, capacityTicket, full, err = d.selectAllocationCapacity(ctx, startTree, endpoint, hash, capacityDeadline, 1, facts, d.allocationWaitGuard(admission, nil))
				n1Bypass = err == nil && full == nil
			}
		}
		if err != nil {
			return d.endAllocationFailure(ctx, admission, allocationCode(err), err)
		}
		if full != nil {
			capacityRetry = earliestTime(capacityRetry, full.RetryAt)
			return d.endAllocationFailure(ctx, admission, "provider_capacity_full", &allocationCapacityFull{RetryAt: capacityRetry})
		}
		grant := &allocationSendGrant{
			capacity: capacityTicket, provider: pick.Want.Provider, model: pick.Want.Model,
			nodeKey: allocationPathLeaf(pick.Path), first: true, issued: true,
			deferHealth: deferred[allocationPathLeaf(pick.Path)], healthBypass: n1Bypass,
		}
		selection, key, commitErr := d.router.CommitAllocation(ctx, admission, pick, d.allocationInitialGuard(grant))
		if commitErr != nil {
			grant.releaseUnsent()
			if errors.Is(commitErr, errCapacitySnapshotChanged) {
				if !capacityDeadline.After(d.now()) {
					return d.endAllocationFailure(ctx, admission, "provider_capacity_full", &capacity.Full{})
				}
				continue
			}
			var coolingErr *coolingCandidate
			if errors.As(commitErr, &coolingErr) {
				healthSkipped[pick.Want.Provider] = true
				continue
			}
			if errors.Is(commitErr, store.ErrAllocationConflict) {
				if refreshErr := d.router.RefreshAllocation(ctx, admission); refreshErr != nil {
					return d.endAllocationFailure(ctx, admission, allocationCode(refreshErr), refreshErr)
				}
				continue
			}
			if ctx.Err() != nil {
				return d.endAllocationFailure(ctx, admission, allocationContextCode(ctx), ctx.Err())
			}
			if commitErr == errHealthCapacity {
				return d.endAllocationFailure(ctx, admission, "internal_error", commitErr)
			}
			return d.endAllocationFailure(ctx, admission, allocationCode(commitErr), commitErr)
		}
		grant.key = key
		return selection, key, grant, nil
	}
}

// allocationInitialGuard reserves the selected health owner inside the
// CommitAllocation guard, after credential resolution and before the DB CAS.
// It runs with no capacity, session or DecisionRW lock held.
func (d *Dispatcher) allocationInitialGuard(grant *allocationSendGrant) func(configured.Route, string, uint64) error {
	return func(route configured.Route, key string, order uint64) error {
		if grant.provider != route.ProviderID || grant.model != route.ModelID {
			return &Error{Code: "config_changed", Status: http.StatusServiceUnavailable}
		}
		view := d.runtime.Load()
		if view == nil || view.Graph() == nil {
			return allocationConfigChangedError()
		}
		current, currentErr := view.Graph().RouteModel(route.EndpointID, route.ProviderID, route.ModelID)
		if currentErr != nil || !configured.SameTarget(route, current) {
			return allocationConfigChangedError()
		}
		if grant.capacity != nil && !grant.capacity.Authorizes(route.ProviderID, route.ModelID, configured.UpstreamOrigin(route.BaseURL), credentials.CredentialDigest(key)) {
			return errCapacitySnapshotChanged
		}
		if grant.healthBypass {
			// The N=1 exception sends once without a recovery owner. Capacity
			// is already held and is never bypassed. The account-wide quota gate
			// still runs at the last pre-send instant, so this exception cannot
			// force a send while frozen.
			return nil
		}
		if cooling := d.quotaFreezeCandidateGate(route, key); cooling != nil {
			if grant.deferHealth {
				// A bound target's gate belongs to the send path so a real skip
				// can advance the frozen cursor instead of deleting its child.
				return nil
			}
			return cooling
		}
		if d.health == nil {
			return nil
		}
		d.syncHealthConfig()
		id, ok := d.allocationHealthIdentity(route, key)
		if !ok {
			return &Error{Code: "config_changed", Status: http.StatusServiceUnavailable}
		}
		reserved, gate := d.health.Reserve(id, order)
		switch gate.State {
		case health.GateAllowed:
			grant.identity, grant.order, grant.health, grant.hasHealth = id, order, reserved, true
			return nil
		case health.GateCooling:
			if grant.deferHealth {
				return nil
			}
			return &coolingCandidate{until: gate.RetryAt}
		case health.GateBusy:
			if grant.deferHealth {
				return nil
			}
			return &coolingCandidate{}
		case health.GateCapacity:
			return errHealthCapacity
		default:
			return &Error{Code: "config_changed", Status: http.StatusServiceUnavailable}
		}
	}
}

// allocationBoundLeafKeys returns every provider leaf under a bound capacity
// node. Those targets are an already committed member: their local health is
// decided by the send-path owner so a real skip can advance the cursor, never
// by deleting the bound child from the selector.
func allocationBoundLeafKeys(tree capacity.SelectNode) map[string]bool {
	out := map[string]bool{}
	var walk func(capacity.SelectNode, bool)
	walk = func(node capacity.SelectNode, bound bool) {
		if node.Kind == "bound" {
			bound = true
		}
		if node.Kind == "leaf" {
			if bound {
				out[node.Key] = true
			}
			return
		}
		for _, child := range node.Children {
			walk(child, bound)
		}
	}
	walk(tree, false)
	return out
}

func allocationDropExcludedKeys(excluded []string, keep map[string]bool) []string {
	if len(keep) == 0 {
		return excluded
	}
	out := excluded[:0]
	for _, key := range excluded {
		if !keep[key] {
			out = append(out, key)
		}
	}
	return out
}

// allocationFirstEntryTree keeps only the frozen first entry at every node
// (leaf/first/sequential/bound/rules) while preserving the ancestor chain the
// allocation commit needs. A balanced node has no deterministic start point,
// so it never authorizes the N=1 bypass or a new ranking.
func allocationFirstEntryTree(node capacity.SelectNode) (capacity.SelectNode, bool) {
	switch node.Kind {
	case "leaf":
		if node.Want == nil {
			return capacity.SelectNode{}, false
		}
		return node, true
	case "first", "bound", "rules":
		if len(node.Children) != 1 {
			return capacity.SelectNode{}, false
		}
		child, ok := allocationFirstEntryTree(node.Children[0])
		if !ok {
			return capacity.SelectNode{}, false
		}
		return capacity.SelectNode{Key: node.Key, Kind: node.Kind, Children: []capacity.SelectNode{child}}, true
	case "sequential":
		if len(node.Children) == 0 {
			return capacity.SelectNode{}, false
		}
		child, ok := allocationFirstEntryTree(node.Children[0])
		if !ok {
			return capacity.SelectNode{}, false
		}
		return capacity.SelectNode{Key: node.Key, Kind: node.Kind, Children: []capacity.SelectNode{child}}, true
	default:
		return capacity.SelectNode{}, false
	}
}

// errAllocationPublicationWake is the one in-process publication wake for a
// queued allocation wait. It is not a terminal result: the waiter re-reads the
// publication and its frozen authority before deciding whether to requeue.
var errAllocationPublicationWake = errors.New("allocation publication changed")

// waitAllocationCapacity is the frozen C4 shape. It is the unguarded form used
// by direct callers and tests; T21 production waits use the guarded form below.
func (d *Dispatcher) waitAllocationCapacity(ctx context.Context, spec capacity.SelectWaitSpec, deadline time.Time) (capacity.Selection, *capacity.Ticket, error) {
	return d.waitAllocationCapacityGuarded(ctx, spec, deadline, nil)
}

// waitAllocationCapacityGuarded is the one blocking capacity entry for a frozen
// tree. Client cancellation and Core drain share the existing bounded context;
// a grant that arrives while the wait is ending is refunded exactly once before
// this call returns. An allocation publication also wakes the wait: the guarded
// owner rechecks the frozen admission/selection on the same request deadline and
// never reopens the capacity budget or promotes another member.
func (d *Dispatcher) waitAllocationCapacityGuarded(ctx context.Context, spec capacity.SelectWaitSpec, deadline time.Time, guard func() error) (capacity.Selection, *capacity.Ticket, error) {
	waitCtx, cancel := withDrain(ctx, d.drainWake)
	defer cancel()
	for {
		// Acquire the publication generation before reading its phase. A
		// transition that lands after the phase check closes this channel and
		// wakes the wait; one that landed before is visible to the phase check.
		// This is the no-lost-wake hand-off between the owner and the waiter.
		var publication <-chan struct{}
		if guard != nil && d.router != nil {
			publication = d.router.AllocationPublicationChanged()
			pending, guardErr := d.allocationPublicationDisposition(waitCtx, deadline, guard)
			if guardErr != nil {
				return capacity.Selection{}, nil, guardErr
			}
			if pending {
				if err := d.waitAllocationPublicationSettled(waitCtx, deadline); err != nil {
					return capacity.Selection{}, nil, err
				}
				continue
			}
		}
		pubCtx, pubCancel := context.WithCancelCause(waitCtx)
		if publication != nil {
			go watchAllocationPublication(pubCtx, publication, pubCancel)
		}
		pick, ticket, err := d.runtime.Capacity().WaitSelect(pubCtx, spec, deadline)
		cause := context.Cause(pubCtx)
		pubCancel(nil)
		if errors.Is(cause, errAllocationPublicationWake) {
			if waitCtx.Err() != nil {
				finishCapacity(ticket, capacity.Finish{})
				return capacity.Selection{}, nil, context.Cause(waitCtx)
			}
			pending, guardErr := d.allocationPublicationDisposition(waitCtx, deadline, guard)
			if guardErr == nil && !pending && ticket != nil && err == nil {
				// A legal publication landed with the grant; the bound target
				// is still authorized, so keep the ticket rather than requeue.
				return pick, ticket, nil
			}
			finishCapacity(ticket, capacity.Finish{})
			if guardErr != nil {
				return capacity.Selection{}, nil, guardErr
			}
			continue
		}
		if cause := context.Cause(waitCtx); errors.Is(cause, errCapacityDraining) {
			finishCapacity(ticket, capacity.Finish{})
			return capacity.Selection{}, nil, errCapacityDraining
		}
		if ticket != nil && err == nil && waitCtx.Err() != nil {
			// Cancellation and the grant may land in either order. An unused
			// ticket must be returned once; the waiter that queued after this
			// request then receives it inside the engine.
			finishCapacity(ticket, capacity.Finish{})
			return capacity.Selection{}, nil, waitCtx.Err()
		}
		if err == nil {
			pending, guardErr := d.allocationPublicationDisposition(waitCtx, deadline, guard)
			if guardErr != nil {
				finishCapacity(ticket, capacity.Finish{})
				return capacity.Selection{}, nil, guardErr
			}
			if pending {
				finishCapacity(ticket, capacity.Finish{})
				if waitErr := d.waitAllocationPublicationSettled(waitCtx, deadline); waitErr != nil {
					return capacity.Selection{}, nil, waitErr
				}
				continue
			}
			return pick, ticket, nil
		}
		if errors.Is(err, capacity.ErrRepublished) {
			pending, guardErr := d.allocationPublicationDisposition(waitCtx, deadline, guard)
			if guardErr != nil {
				return capacity.Selection{}, nil, guardErr
			}
			if pending {
				if waitErr := d.waitAllocationPublicationSettled(waitCtx, deadline); waitErr != nil {
					return capacity.Selection{}, nil, waitErr
				}
			}
			continue
		}
		return pick, ticket, err
	}
}

// watchAllocationPublication turns the Router's read-only publication bridge
// into a cancellation of one queued capacity wait. The watcher is owned by the
// wait context and exits with it; it never polls and never reads session state.
func watchAllocationPublication(ctx context.Context, changed <-chan struct{}, cancel context.CancelCauseFunc) {
	if changed == nil {
		return
	}
	select {
	case <-changed:
		cancel(errAllocationPublicationWake)
	case <-ctx.Done():
	}
}

// allocationPublicationDisposition accepts a guard result only within one
// settled publication generation. Pending stays a wait, not an invalid target;
// a ready->pending->ready race must re-guard even when its final phase matches.
func (d *Dispatcher) allocationPublicationDisposition(ctx context.Context, deadline time.Time, guard func() error) (pending bool, err error) {
	if d.router == nil {
		return false, nil
	}
	expiredRetry := false
	for {
		if ctx.Err() != nil {
			return false, context.Cause(ctx)
		}
		// Release wakeMu before reading authority: writers may take DecisionRW
		// then wakeMu. The postcheck also catches Store before its notification.
		publication := d.router.AllocationPublicationChanged()
		phase := d.router.AllocationPublication().Phase
		var guardErr error
		switch phase {
		case session.AllocationPublicationReady:
			if guard != nil {
				guardErr = guard()
			}
		case session.AllocationPublicationUnavailable:
			guardErr = allocationConfigChangedError()
		default:
			return true, nil
		}
		if ctx.Err() != nil {
			return false, context.Cause(ctx)
		}
		after := d.router.AllocationPublication().Phase
		changed := after != phase
		select {
		case <-publication:
			changed = true
		default:
		}
		if !changed {
			return false, guardErr
		}
		if after == session.AllocationPublicationPending {
			return true, nil
		}
		// Only actual transitions retry. Stable invalid authority exits above;
		// publication churn cannot reopen the caller's deadline or block cancel.
		if !deadline.After(d.now()) {
			// A ready transition racing expiry gets one final settled check.
			if expiredRetry {
				return false, allocationConfigChangedError()
			}
			expiredRetry = true
		}
	}
}

// waitAllocationPublicationSettled blocks a guarded capacity wait while the
// publication is pending. It subscribes before every phase read, so a transition
// cannot be lost between the two, and it stops at the caller's original
// deadline or context. A publication that stays pending to the deadline is a
// configuration outcome, never a grant: no ticket is taken while it is pending.
func (d *Dispatcher) waitAllocationPublicationSettled(ctx context.Context, deadline time.Time) error {
	if d.router == nil {
		return nil
	}
	var timer *time.Timer
	for {
		publication := d.router.AllocationPublicationChanged()
		pending, err := d.allocationPublicationDisposition(ctx, deadline, nil)
		if err != nil {
			return err
		}
		if !pending {
			return nil
		}
		if !deadline.After(d.now()) {
			return allocationConfigChangedError()
		}
		if timer == nil {
			timer = time.NewTimer(deadline.Sub(d.now()))
			defer timer.Stop()
		}
		select {
		case <-publication:
		case <-timer.C:
			// A ready transition that races the timer wins over reporting a
			// pending deadline.
			pending, err := d.allocationPublicationDisposition(ctx, deadline, nil)
			if err != nil {
				return err
			}
			if pending {
				return allocationConfigChangedError()
			}
			return nil
		case <-ctx.Done():
			return context.Cause(ctx)
		}
	}
}

// allocationWaitGuard binds one frozen owner to the memory-only authority
// recheck. The framework error code is always the explicit config_changed; the
// session helper owns epoch/target/lifecycle truth and performs no I/O.
func (d *Dispatcher) allocationWaitGuard(admission *session.AllocationAdmission, sel *session.RequestSelection) func() error {
	if d.router == nil {
		return nil
	}
	return func() error {
		if err := d.router.AllocationWaitAuthorityCurrent(admission, sel); err != nil {
			return allocationConfigChangedError()
		}
		return nil
	}
}

// runAllocationCapacityWait owns the one C4a interval around the real tree
// wait. The open waiting_capacity state is flushed before blocking, and the
// measured interval starts after that observable flush; database time is never
// counted as capacity waiting. EndWaitInterval restores the prior bound state on
// every exit, including cancellation and republish. An unsettled interval is
// reported as a telemetry failure rather than being replaced by a zero wait.
func (d *Dispatcher) runAllocationCapacityWait(ctx context.Context, spec capacity.SelectWaitSpec, deadline time.Time, attempt int64, facts *session.AllocationFacts, guard func() error) (capacity.Selection, *capacity.Ticket, error) {
	if facts == nil {
		return d.waitAllocationCapacityGuarded(ctx, spec, deadline, guard)
	}
	opened := time.Now()
	if err := facts.BeginWait("capacity", attempt, opened); err != nil {
		return capacity.Selection{}, nil, err
	}
	if err := d.router.FlushAllocationFacts(context.WithoutCancel(ctx), facts); err != nil {
		d.queue.MarkTelemetryDegraded()
	}
	waitStart := time.Now()
	pick, ticket, waitErr := d.waitAllocationCapacityGuarded(ctx, spec, deadline, guard)
	waitEnd := time.Now()
	if err := facts.EndWaitInterval("capacity", attempt, waitStart, waitEnd); err != nil {
		d.queue.MarkTelemetryDegraded()
		if waitErr == nil {
			waitErr = err
		}
	}
	if err := d.router.FlushAllocationFacts(context.WithoutCancel(ctx), facts); err != nil {
		d.queue.MarkTelemetryDegraded()
	}
	return pick, ticket, waitErr
}

// selectAllocationCapacity runs the frozen tree selector and, on a full leaf,
// the engine's own tree wait. The request-level capacity deadline is supplied
// once by the caller and never extended by a later grant or CAS retry.
func (d *Dispatcher) selectAllocationCapacity(ctx context.Context, tree capacity.SelectNode, endpoint, hash string, deadline time.Time, attempt int64, facts *session.AllocationFacts, guard func() error) (capacity.Selection, *capacity.Ticket, *capacity.Full, error) {
	engine := d.runtime.Capacity()
	if engine == nil {
		return capacity.Selection{}, nil, nil, errHealthCapacity
	}
	holder := capacity.Holder{Session: hash, Route: endpoint}
	for {
		if err := ctx.Err(); err != nil {
			return capacity.Selection{}, nil, nil, err
		}
		if guard != nil && d.router != nil {
			pending, guardErr := d.allocationPublicationDisposition(ctx, deadline, nil)
			if guardErr != nil {
				return capacity.Selection{}, nil, nil, guardErr
			}
			if pending {
				waitCtx, cancelWait := withDrain(ctx, d.drainWake)
				err := d.waitAllocationPublicationSettled(waitCtx, deadline)
				cancelWait()
				if err != nil {
					return capacity.Selection{}, nil, nil, err
				}
				continue
			}
		}
		if tree.Key == "" && len(tree.Children) == 0 && tree.Want == nil {
			return capacity.Selection{}, nil, nil, errAllocationNoCandidate
		}
		preparedTree, prepareErr := d.prepareAllocationCapacity(ctx, endpoint, tree)
		if prepareErr != nil {
			return capacity.Selection{}, nil, nil, prepareErr
		}
		pick, ticket, err := engine.SelectAcquire(holder, preparedTree)
		if err == nil {
			if guard != nil && d.router != nil {
				pending, guardErr := d.allocationPublicationDisposition(ctx, deadline, nil)
				if guardErr != nil {
					finishCapacity(ticket, capacity.Finish{})
					return capacity.Selection{}, nil, nil, guardErr
				}
				if pending {
					finishCapacity(ticket, capacity.Finish{})
					waitCtx, cancelWait := withDrain(ctx, d.drainWake)
					err := d.waitAllocationPublicationSettled(waitCtx, deadline)
					cancelWait()
					if err != nil {
						return capacity.Selection{}, nil, nil, err
					}
					continue
				}
			}
			return pick, ticket, nil, nil
		}
		var full *capacity.Full
		if !errors.As(err, &full) {
			return capacity.Selection{}, nil, nil, err
		}
		if !deadline.After(d.now()) || ctx.Err() != nil {
			return capacity.Selection{}, nil, full, nil
		}
		pick, ticket, waitErr := d.runAllocationCapacityWait(ctx, capacity.SelectWaitSpec{Holder: holder, Root: preparedTree}, deadline, attempt, facts, guard)
		switch {
		case waitErr == nil:
			return pick, ticket, nil, nil
		case errors.Is(waitErr, capacity.ErrRepublished):
			// The guarded path normally consumes this wake itself. A direct
			// unguarded C4 caller keeps the historical phase-only fallback;
			// T21 callers always pass a frozen owner guard.
			if _, guardErr := d.allocationPublicationDisposition(ctx, deadline, guard); guardErr != nil {
				return capacity.Selection{}, nil, nil, guardErr
			}
			continue
		case errors.Is(waitErr, capacity.ErrWaitExpired):
			return capacity.Selection{}, nil, full, nil
		case errors.Is(waitErr, errCapacityDraining):
			return capacity.Selection{}, nil, nil, errCapacityDraining
		default:
			return capacity.Selection{}, nil, nil, waitErr
		}
	}
}

// allocationCursorTarget is one advanced allocation candidate. A pre-reserved
// grant is present when the target entered a new allocation boundary (initial
// admission or T14 late entry); a direct frozen leaf only needs the capacity
// ticket, and BeginAttempt's normal health guard owns the reservation.
type allocationCursorTarget struct {
	provider string
	key      string
	capacity *capacity.Ticket
	grant    *allocationSendGrant
	// capacityReady reports that capacity was already acquired for this exact
	// target (possibly as a nil ticket for an unlimited scope). An intermediate
	// legacy target keeps false so its original capacity guard still runs.
	capacityReady bool
}

type allocationCursorStep struct {
	target       *allocationCursorTarget
	exhausted    bool
	healthOnly   bool
	capacityFull *capacity.Full
	err          error
}

// advanceAllocationCursor advances exactly one frozen cursor step. A new
// allocation boundary is committed through PrepareAllocationEntry and
// CommitAllocation so the actual proposal path becomes durable before the
// send; a provider leaf already inside the cursor is handed to BeginAttempt.
func (d *Dispatcher) advanceAllocationCursor(ctx context.Context, sel *session.RequestSelection, endpoint, hash string, deadline time.Time, attempt int64, stepKey, cause string) allocationCursorStep {
	if sel == nil || stepKey == "" {
		return allocationCursorStep{err: &Error{Code: "config_changed", Status: http.StatusServiceUnavailable}}
	}
	if err := d.allocationWaitTargetCurrent(sel); err != nil {
		return allocationCursorStep{err: err}
	}
	if skipAllocationEntry(sel) {
		if _, err := d.router.PrepareAllocationEntry(ctx, sel); err != nil {
			return allocationCursorStep{err: err}
		}
	}
	facts := sel.AllocationFacts()
	view := d.runtime.Load()
	if view == nil || view.Graph() == nil {
		return allocationCursorStep{err: errAllocationNoCandidate}
	}
	keys, err := allocationProviderKeys(view.Graph(), endpoint, sel.StartedAt)
	if err != nil {
		return allocationCursorStep{err: err}
	}
	cooling := d.allocationCoolingExclusions(sel.Route.ModelID)
	healthSkipped := map[string]bool{}
	// thinkingFailure remembers a typed refusal that consumed one cursor
	// occurrence. If no later member remains, the request reports that refusal
	// instead of an unrelated cooling terminal.
	var thinkingFailure *upstream.ThinkingUnsupportedError
	exhaustedStep := func(healthOnly bool) allocationCursorStep {
		if thinkingFailure != nil {
			return allocationCursorStep{err: thinkingFailure}
		}
		return allocationCursorStep{exhausted: true, healthOnly: healthOnly}
	}
cursor:
	for {
		node, err := sel.NextAllocation(session.AllocationAdvance{Key: stepKey, Cause: cause})
		if err != nil {
			var se *session.Error
			if errors.As(err, &se) && se.Code == "allocation_candidates_exhausted" {
				return exhaustedStep(cause == "health_skip" || len(healthSkipped) > 0)
			}
			return allocationCursorStep{err: err}
		}
		// A legacy entry outside every allocation ancestor keeps the original
		// send guard: do not pre-prune its health or pre-acquire its capacity.
		// A real cooling/full failure is then the one no-send skip EntryAt may
		// consume. Allocation entries keep the frozen selector below.
		if sel.ActualScope() == "legacy" {
			key, provider, ok := allocationSoleLeaf(node)
			if !ok || key == "" || provider == "" {
				return allocationCursorStep{err: &Error{Code: "config_changed", Status: http.StatusServiceUnavailable}}
			}
			return allocationCursorStep{target: &allocationCursorTarget{provider: provider, key: key}}
		}
		for {
			excluded := allocationExcludedSourceKeys(keys, cooling, healthSkipped)
			// The node returned by the cursor already names its bound member.
			// Never delete that child here: the send-path health gate owns a
			// real skip and keeps the structural bound node valid.
			excluded = allocationDropExcludedKeys(excluded, allocationBoundLeafKeys(node))
			if _, sendable := allocationPruneSelect(node, excluded); !sendable {
				return exhaustedStep(true)
			}
			if sel.ActualScope() == "allocation" && sel.AllocationPath() == nil {
				admission, entryErr := d.router.PrepareAllocationEntry(ctx, sel)
				if entryErr != nil {
					return allocationCursorStep{err: entryErr}
				}
				for {
					excluded := allocationExcludedSourceKeys(keys, cooling, healthSkipped)
					unfiltered := admission.CapacityTree(nil)
					deferred := allocationBoundLeafKeys(unfiltered)
					excluded = allocationDropExcludedKeys(excluded, deferred)
					root, sendable := allocationPruneSelect(node, excluded)
					if !sendable {
						return exhaustedStep(true)
					}
					pick, capacityTicket, fullErr, selectErr := d.selectAllocationCapacity(ctx, root, endpoint, hash, deadline, attempt, facts, d.allocationWaitGuard(admission, nil))
					if selectErr != nil {
						return allocationCursorStep{err: selectErr}
					}
					if fullErr != nil {
						return allocationCursorStep{capacityFull: fullErr}
					}
					grant := &allocationSendGrant{
						capacity: capacityTicket, provider: pick.Want.Provider, model: pick.Want.Model, issued: true,
						deferHealth: deferred[allocationPathLeaf(pick.Path)],
					}
					_, key, commitErr := d.router.CommitAllocation(ctx, admission, pick, d.allocationInitialGuard(grant))
					if commitErr == nil {
						grant.key = key
						return allocationCursorStep{target: &allocationCursorTarget{provider: pick.Want.Provider, key: allocationPathLeaf(pick.Path), grant: grant}}
					}
					grant.releaseUnsent()
					if errors.Is(commitErr, errCapacitySnapshotChanged) && deadline.After(d.now()) {
						continue
					}
					var thinking *upstream.ThinkingUnsupportedError
					if errors.As(commitErr, &thinking) {
						// This occurrence refused its thinking intent before any
						// commit, credential or send. Consume the cursor occurrence
						// and expose the next frozen member; no health or skip row
						// is written. The next iteration must re-enter the cursor,
						// not retry this same node.
						stepKey = allocationPathLeaf(pick.Path)
						cause = "thinking_skip"
						thinkingFailure = thinking
						continue cursor
					}
					var coolingErr *coolingCandidate
					if errors.As(commitErr, &coolingErr) {
						healthSkipped[pick.Want.Provider] = true
						stepKey = allocationPathLeaf(pick.Path)
						cause = "health_skip"
						break
					}
					if errors.Is(commitErr, store.ErrAllocationConflict) {
						if err := d.router.RefreshAllocationEntry(ctx, admission, commitErr); err != nil {
							return allocationCursorStep{err: err}
						}
						// A concurrent writer won this entry. Rebuild the
						// current entry from the refreshed binding and retry
						// under the same selection, facts, N and deadline.
						refreshed, ok := allocationSelectSubtree(admission.CapacityTree(excluded), allocationCursorOccurrenceKey(node))
						if !ok {
							return allocationCursorStep{err: &Error{Code: "config_changed", Status: http.StatusServiceUnavailable}}
						}
						node = refreshed
						continue
					}
					return allocationCursorStep{err: commitErr}
				}
				continue
			}
			pick, capacityTicket, fullErr, selectErr := d.selectAllocationCapacity(ctx, node, endpoint, hash, deadline, attempt, facts, d.allocationWaitGuard(nil, sel))
			if selectErr != nil {
				return allocationCursorStep{err: selectErr}
			}
			if fullErr != nil {
				return allocationCursorStep{capacityFull: fullErr}
			}
			if err := d.allocationWaitTargetCurrent(sel); err != nil {
				finishCapacity(capacityTicket, capacity.Finish{})
				return allocationCursorStep{err: err}
			}
			return allocationCursorStep{target: &allocationCursorTarget{provider: pick.Want.Provider, key: allocationPathLeaf(pick.Path), capacity: capacityTicket, capacityReady: true}}
		}
	}
}

// allocationCursorOccurrenceKey names the exact occurrence a cursor node
// exposes. A multi-item root is synthetic (empty key), so its sole wrapped
// child carries the real route occurrence.
func allocationCursorOccurrenceKey(node capacity.SelectNode) string {
	if node.Key != "" {
		return node.Key
	}
	if len(node.Children) == 1 {
		return node.Children[0].Key
	}
	return ""
}

// allocationSelectSubtree rebuilds exactly the current cursor occurrence from
// a freshly admitted tree. It never selects a sibling the cursor did not expose.
func allocationSelectSubtree(node capacity.SelectNode, key string) (capacity.SelectNode, bool) {
	if node.Key == key {
		return node, true
	}
	for _, child := range node.Children {
		if found, ok := allocationSelectSubtree(child, key); ok {
			return found, true
		}
	}
	return capacity.SelectNode{}, false
}

// allocationPrefixSkip is one real no-send local skip of the current legacy
// provider leaf. Its source key comes from the session cursor, never from a
// provider ID.
type allocationPrefixSkip struct {
	key, provider, cause string
	retryAt              *time.Time
}

// allocationPrefixKey accepts a hook only for the exact current legacy leaf.
// A no-cursor request may only skip its admission-frozen start point; a
// cursor-driven request may only skip the occurrence the cursor exposes. An
// unlimited route whose frozen start is a pin outside the execution tree has
// no source occurrence, so its verified no-send skip enters the frozen tree
// through the same bridge instead of ending the flat plan.
func allocationPrefixKey(sel *session.RequestSelection, provider string, cursorDriven bool, currentKey string) (string, bool) {
	if sel == nil {
		return "", false
	}
	if !cursorDriven && sel.UnlimitedAttempts() {
		if key := sel.AllocationOutsidePinKey(provider); key != "" {
			return key, true
		}
	}
	key, err := sel.AllocationSourceKey()
	if err != nil || key == "" {
		return "", false
	}
	if cursorDriven {
		if currentKey == "" || key != currentKey {
			return "", false
		}
		return key, true
	}
	if provider != sel.Route.ProviderID {
		return "", false
	}
	return key, true
}

// advanceAllocationPrefix consumes one real no-send legacy skip through the
// frozen EntryAt bridge, selects only the next entry, and performs the same
// admission/Entry/commit sequence as a normal allocation boundary. It never
// re-selects the old route prefix or resets the request facts/deadline.
func (d *Dispatcher) advanceAllocationPrefix(ctx context.Context, sel *session.RequestSelection, endpoint, hash string, deadline time.Time, attempt int64, skip allocationPrefixSkip) allocationCursorStep {
	if err := d.allocationWaitTargetCurrent(sel); err != nil {
		return allocationCursorStep{err: err}
	}
	admission, node, err := d.router.PrepareAllocationEntryAt(ctx, sel, session.AllocationAdvance{Key: skip.key, Cause: skip.cause})
	if err != nil {
		var se *session.Error
		if errors.As(err, &se) && se.Code == "allocation_candidates_exhausted" {
			if skip.cause == "capacity_skip" {
				return allocationCursorStep{capacityFull: &capacity.Full{RetryAt: skip.retryAt}}
			}
			return allocationCursorStep{exhausted: true, healthOnly: true}
		}
		return allocationCursorStep{err: err}
	}
	if admission == nil {
		// The next entry stays a legacy provider. The original send path owns
		// its health/capacity guards; this hook only advances the frozen cursor.
		key, provider, ok := allocationSoleLeaf(node)
		if !ok || key == "" || provider == "" {
			return allocationCursorStep{err: &Error{Code: "config_changed", Status: http.StatusServiceUnavailable}}
		}
		return allocationCursorStep{target: &allocationCursorTarget{provider: provider, key: key}}
	}
	view := d.runtime.Load()
	if view == nil || view.Graph() == nil {
		return allocationCursorStep{err: &Error{Code: "config_changed", Status: http.StatusServiceUnavailable}}
	}
	keys, err := allocationProviderKeys(view.Graph(), endpoint, sel.StartedAt)
	if err != nil {
		return allocationCursorStep{err: err}
	}
	cooling := d.allocationCoolingExclusions(sel.Route.ModelID)
	healthSkipped := map[string]bool{}
	unfiltered := admission.CapacityTree(nil)
	deferred := allocationBoundLeafKeys(unfiltered)
	excluded := allocationDropExcludedKeys(allocationExcludedSourceKeys(keys, cooling, healthSkipped), deferred)
	root, sendable := allocationPruneSelect(node, excluded)
	if !sendable {
		return allocationCursorStep{exhausted: true, healthOnly: true}
	}
	for {
		pick, capacityTicket, full, selectErr := d.selectAllocationCapacity(ctx, root, endpoint, hash, deadline, attempt, sel.AllocationFacts(), d.allocationWaitGuard(admission, nil))
		if selectErr != nil {
			return allocationCursorStep{err: selectErr}
		}
		if full != nil {
			return allocationCursorStep{capacityFull: full}
		}
		if err := d.allocationWaitTargetCurrent(sel); err != nil {
			finishCapacity(capacityTicket, capacity.Finish{})
			return allocationCursorStep{err: err}
		}
		grant := &allocationSendGrant{
			capacity: capacityTicket, provider: pick.Want.Provider, model: pick.Want.Model, issued: true,
			deferHealth: deferred[allocationPathLeaf(pick.Path)],
		}
		_, key, commitErr := d.router.CommitAllocation(ctx, admission, pick, d.allocationInitialGuard(grant))
		if commitErr == nil {
			grant.key = key
			return allocationCursorStep{target: &allocationCursorTarget{provider: pick.Want.Provider, key: allocationPathLeaf(pick.Path), grant: grant}}
		}
		grant.releaseUnsent()
		if errors.Is(commitErr, errCapacitySnapshotChanged) && deadline.After(d.now()) {
			continue
		}
		var thinking *upstream.ThinkingUnsupportedError
		if errors.As(commitErr, &thinking) {
			// The candidate refused before any commit or send. Advance the
			// frozen cursor to the next member without a health signal.
			return d.advanceAllocationCursor(ctx, sel, endpoint, hash, deadline, attempt, allocationPathLeaf(pick.Path), "thinking_skip")
		}
		var coolingErr *coolingCandidate
		if errors.As(commitErr, &coolingErr) {
			// The first selected member was health-skipped before entry. The
			// occurrence is already consumed; reuse the existing cursor advance
			// to adopt that leaf and move to the next frozen entry.
			return d.advanceAllocationCursor(ctx, sel, endpoint, hash, deadline, attempt, allocationPathLeaf(pick.Path), "health_skip")
		}
		if errors.Is(commitErr, store.ErrAllocationConflict) {
			if err := d.router.RefreshAllocationEntry(ctx, admission, commitErr); err != nil {
				return allocationCursorStep{err: err}
			}
			unfiltered = admission.CapacityTree(nil)
			deferred = allocationBoundLeafKeys(unfiltered)
			excluded = allocationDropExcludedKeys(allocationExcludedSourceKeys(keys, cooling, healthSkipped), deferred)
			refreshed, ok := allocationSelectSubtree(admission.CapacityTree(excluded), allocationCursorOccurrenceKey(node))
			if !ok {
				return allocationCursorStep{err: &Error{Code: "config_changed", Status: http.StatusServiceUnavailable}}
			}
			node = refreshed
			root, sendable = allocationPruneSelect(node, excluded)
			if !sendable {
				return allocationCursorStep{exhausted: true, healthOnly: true}
			}
			continue
		}
		return allocationCursorStep{err: commitErr}
	}
}

// allocationSoleLeaf returns the one deterministic provider leaf of an
// intermediate legacy entry. Allocation entries are identified by a non-nil
// admission and never reach here.
func allocationSoleLeaf(node capacity.SelectNode) (string, string, bool) {
	switch node.Kind {
	case "leaf":
		if node.Want == nil || node.Want.Provider == "" || node.Key == "" {
			return "", "", false
		}
		return node.Key, node.Want.Provider, true
	case "first", "sequential":
		if len(node.Children) != 1 {
			return "", "", false
		}
		return allocationSoleLeaf(node.Children[0])
	default:
		return "", "", false
	}
}

// allocationPruneSelect removes health-excluded source keys from the exact
// cursor node returned by NextAllocation or EntryAt. It never promotes a
// sibling that the cursor did not expose; a node whose every child is excluded
// is not sendable.
func allocationPruneSelect(node capacity.SelectNode, excluded []string) (capacity.SelectNode, bool) {
	blocked := make(map[string]bool, len(excluded))
	for _, key := range excluded {
		blocked[key] = true
	}
	var prune func(capacity.SelectNode) (capacity.SelectNode, bool)
	prune = func(node capacity.SelectNode) (capacity.SelectNode, bool) {
		if blocked[node.Key] {
			return capacity.SelectNode{}, false
		}
		if node.Kind == "leaf" {
			return node, true
		}
		children := make([]capacity.SelectNode, 0, len(node.Children))
		for _, child := range node.Children {
			if kept, ok := prune(child); ok {
				children = append(children, kept)
			}
		}
		if len(children) == 0 {
			return capacity.SelectNode{}, false
		}
		node.Children = children
		return node, true
	}
	return prune(node)
}

// skipAllocationEntry reports whether this selection needs the one-time Entry
// bridge. A selection that already owns allocation facts has entered the
// request's allocation tracking and only needs cursor advances.
func skipAllocationEntry(sel *session.RequestSelection) bool {
	return sel != nil && sel.AllocationFacts() == nil
}

// allocationPlanNodeKey resolves the frozen tree key of one plan occurrence by
// matching the full source path. It never infers a member from a provider ID.
func allocationPlanNodeKey(graph *configured.Graph, endpoint string, at time.Time, provider string) (string, bool) {
	plan, err := graph.Plan(endpoint, at)
	if err != nil {
		return "", false
	}
	for _, item := range plan.Items {
		if item.Provider == provider {
			return allocationSourceNodeKey(graph, endpoint, at, item.Source)
		}
	}
	return "", false
}

func allocationSourceNodeKey(graph *configured.Graph, endpoint string, at time.Time, source []routepolicy.Step) (string, bool) {
	if len(source) == 0 {
		return "", false
	}
	tree, err := graph.ExecutionTree(endpoint, at)
	if err != nil {
		return "", false
	}
	var found string
	var walk func(routepolicy.ExecutionNode)
	walk = func(node routepolicy.ExecutionNode) {
		if found != "" {
			return
		}
		if node.Kind == routepolicy.ExecutionKindProvider && slices.Equal(node.Source, source) {
			found = node.Key
			return
		}
		for _, child := range node.Children {
			walk(child)
		}
	}
	for _, item := range tree.Items {
		walk(item)
	}
	return found, found != ""
}

// allocationProviderKeys maps each provider to every source-key occurrence in
// the frozen execution tree. CapacityTree excludes keys, never provider IDs, so
// a repeated provider inside and outside allocation keeps its exact positions.
func allocationProviderKeys(graph *configured.Graph, endpoint string, at time.Time) (map[string][]string, error) {
	tree, err := graph.ExecutionTree(endpoint, at)
	if err != nil {
		return nil, err
	}
	keys := map[string][]string{}
	var walk func(routepolicy.ExecutionNode)
	walk = func(node routepolicy.ExecutionNode) {
		if node.Kind == routepolicy.ExecutionKindProvider && node.Card.Provider != "" {
			keys[node.Card.Provider] = append(keys[node.Card.Provider], node.Key)
			return
		}
		for _, child := range node.Children {
			walk(child)
		}
	}
	for _, item := range tree.Items {
		walk(item)
	}
	return keys, nil
}

func allocationExcludedSourceKeys(providerKeys map[string][]string, excluded, skipped map[string]bool) []string {
	out := make([]string, 0, len(excluded)+len(skipped))
	for provider := range excluded {
		out = append(out, providerKeys[provider]...)
	}
	for provider := range skipped {
		out = append(out, providerKeys[provider]...)
	}
	return out
}

// allocationCoolingExclusions observes the existing health projection without
// resolving credentials, claiming a recovery owner or changing any clock/LRU.
// The final Reserve remains the authoritative gate. The parallel account quota
// freeze is deliberately absent here: it is keyed by the resolved credential, so
// a provider-ID-only projection would skip a healthy replacement key after a
// rotation. Its own guard runs once the credential is known.
func (d *Dispatcher) allocationCoolingExclusions(model string) map[string]bool {
	excluded := map[string]bool{}
	if d.health == nil {
		return excluded
	}
	view := d.runtime.Load()
	if view == nil || view.Graph() == nil {
		return excluded
	}
	for _, provider := range view.Graph().Providers() {
		if d.health.CoolingReadOnly(providerHealthConfig(provider), provider.ID, model) != nil {
			excluded[provider.ID] = true
		}
	}
	return excluded
}

func (d *Dispatcher) endAllocationFailure(ctx context.Context, admission *session.AllocationAdmission, code string, cause error) (*session.RequestSelection, string, *allocationSendGrant, error) {
	if admission == nil {
		return nil, "", nil, cause
	}
	var validation *gateway.Error
	typedValidation := cause != nil && errors.As(cause, &validation)
	var thinking *upstream.ThinkingUnsupportedError
	typedThinking := cause != nil && errors.As(cause, &thinking)
	if typedValidation || typedThinking {
		// The chosen target failed local request validation before any
		// allocation transaction. Release the in-memory admission without
		// manufacturing an invalidated request row or a fake local terminal. A
		// typed thinking skip never wrote a binding or an attempt row.
		d.router.AbandonAllocationAdmission(admission)
	} else if err := d.router.EndAllocationAdmission(context.WithoutCancel(ctx), admission, code); err != nil {
		d.queue.MarkTelemetryDegraded()
	}
	status, appCode, retryAfter := allocationFailureTerminal(code, cause)
	message := safeMessage(appCode)
	if typedValidation || typedThinking {
		message = beginErrorMessage(cause, appCode)
	}
	appErr := &Error{Code: appCode, Status: status, Message: message}
	if retryAfter != "" {
		appErr.cause = &retryAfterCause{value: retryAfter}
	}
	if cause != nil && appErr.cause == nil {
		appErr.cause = cause
	}
	return nil, "", nil, appErr
}

// allocationFailureTerminal classifies a typed gateway validation error at the
// local pre-send boundary while preserving the allocation lifecycle terminal
// mapping for cancellation, capacity, draining, store and configuration exits.
func allocationFailureTerminal(code string, cause error) (int, string, string) {
	var validation *gateway.Error
	if cause != nil && errors.As(cause, &validation) {
		status, appCode := classifyBeginError(cause)
		return status, appCode, ""
	}
	var thinking *upstream.ThinkingUnsupportedError
	if cause != nil && errors.As(cause, &thinking) {
		status, appCode := classifyBeginError(cause)
		return status, appCode, ""
	}
	return allocationTerminal(code)
}

func allocationTerminal(code string) (int, string, string) {
	switch code {
	case "provider_capacity_full":
		return http.StatusTooManyRequests, "provider_capacity_full", capacityRetryAfter(nil, time.Now())
	case "failover_all_cooling":
		return http.StatusServiceUnavailable, "failover_all_cooling", "30"
	case "cancelled":
		return 499, "cancelled", ""
	case "router_draining":
		return http.StatusServiceUnavailable, "router_draining", ""
	case "upstream_timeout":
		return http.StatusGatewayTimeout, "upstream_timeout", ""
	case "credential_unavailable":
		return http.StatusServiceUnavailable, "credential_unavailable", ""
	case "session_finalize_pending":
		return http.StatusServiceUnavailable, "session_finalize_pending", ""
	case "store_unavailable":
		return http.StatusServiceUnavailable, "store_unavailable", ""
	case "internal_error":
		return http.StatusServiceUnavailable, "internal_error", ""
	default:
		return http.StatusServiceUnavailable, "config_changed", ""
	}
}

// retryAfterCause carries a local Retry-After suggestion through the existing
// *Error boundary without exposing it to the client body.
type retryAfterCause struct{ value string }

func (c *retryAfterCause) Error() string { return c.value }

func localRetryAfter(err *Error) string {
	var cause *retryAfterCause
	if err != nil && errors.As(err, &cause) {
		return cause.value
	}
	return ""
}

func allocationContextCode(ctx context.Context) string {
	if errors.Is(ctx.Err(), context.Canceled) {
		return "cancelled"
	}
	return "upstream_timeout"
}

func allocationCode(err error) string {
	if err == nil {
		return "internal_error"
	}
	var appErr *Error
	if errors.As(err, &appErr) && appErr.Code != "" {
		return appErr.Code
	}
	var validation *gateway.Error
	if errors.As(err, &validation) {
		_, code := classifyBeginError(err)
		return code
	}
	var thinking *upstream.ThinkingUnsupportedError
	if errors.As(err, &thinking) {
		_, code := classifyBeginError(err)
		return code
	}
	var se *session.Error
	if errors.As(err, &se) {
		switch se.Code {
		case session.CodeCredentialUnavailable:
			return "credential_unavailable"
		case session.CodeFinalizePending:
			return "session_finalize_pending"
		case session.CodeAllocationPublicationPending, session.CodeAllocationPublicationUnavailable:
			return "config_changed"
		case session.CodeConfigConflict, "allocation_not_entered", "allocation_unavailable", "allocation_provenance_unavailable":
			return "config_changed"
		case "store_unavailable":
			return "store_unavailable"
		}
	}
	switch {
	case errors.Is(err, context.Canceled):
		return "cancelled"
	case errors.Is(err, context.DeadlineExceeded):
		return "upstream_timeout"
	case errors.Is(err, errCapacityDraining):
		return "router_draining"
	case errors.Is(err, errAllocationNoCandidate):
		return "failover_all_cooling"
	case errors.Is(err, store.ErrAllocationConflict):
		return "config_changed"
	}
	return "store_unavailable"
}

var errAllocationNoCandidate = errors.New("allocation has no sendable candidate")

type allocationCapacityFull struct{ RetryAt *time.Time }

func (e *allocationCapacityFull) Error() string { return "provider_capacity_full" }

func earliestTime(current *time.Time, next *time.Time) *time.Time {
	if next == nil {
		return current
	}
	if current == nil || next.Before(*current) {
		value := *next
		return &value
	}
	return current
}

func allocationPathLeaf(path []string) string {
	if len(path) == 0 {
		return ""
	}
	return path[len(path)-1]
}
