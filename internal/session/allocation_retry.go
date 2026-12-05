package session

import (
	"context"
	"sync/atomic"

	"sluice/internal/configured"
	"sluice/internal/gateway"
	"sluice/internal/routepolicy"
	"sluice/internal/store"
	"sluice/internal/upstream"
)

const (
	allocationRetryIneligible = "allocation_retry_ineligible"
	allocationRetryExhausted  = "allocation_retry_exhausted"
	allocationRetryConsumed   = "allocation_retry_consumed"
	allocationRetryStale      = "allocation_retry_stale"
)

// AllocationRetryEvidence is the caller's finite, content-free proof of one
// complete uncommitted HTTP 429. Outcome must already be durable through
// FinishAttempt; the session validates it against the latest persisted attempt
// but never reparses a body or synthesizes a classification.
type AllocationRetryEvidence struct {
	Attempt     int64
	Outcome     store.AttemptOutcome
	Failure     upstream.Failure
	Complete    bool
	Uncommitted bool
}

// AllocationRetryPermit is the one-time permission to resend the same actual
// allocation target after that durable 429. It is opaque, belongs to exactly
// one RequestSelection and attempt number, and is consumed even when the resend
// is blocked before a transport call.
type AllocationRetryPermit struct {
	router       *Router
	selection    *RequestSelection
	requestID    string
	endpoint     string
	attempt      int64
	provider     string
	path         store.AllocationPath
	viewRevision string
	used         atomic.Bool
}

// PrepareAllocationRetry issues at most one permit for the latest durable real
// send of this request. It does not write an attempt, consume the attempt
// budget, take health/capacity resources or send anything.
func (r *Router) PrepareAllocationRetry(sel *RequestSelection, evidence AllocationRetryEvidence) (*AllocationRetryPermit, error) {
	if r == nil || sel == nil || !sel.FailoverEnabled() {
		return nil, sessionErr(CodeInternal, "no frozen attempt plan")
	}
	if sel.allocationFacts == nil || sel.frozenView == nil || sel.state == nil || sel.completed == nil {
		return nil, sessionErr(allocationRetryIneligible, "the request has no allocation send")
	}
	p := sel.failover
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.unlimited {
		return nil, sessionErr(allocationRetryIneligible, "unlimited attempts only send to distinct targets")
	}
	if sel.completed.Load() {
		return nil, sessionErr(allocationRetryIneligible, "the request is already complete")
	}
	if err := sel.allocationFacts.attemptOpen(); err != nil {
		return nil, err
	}
	provider, path, err := sel.allocationRetryTarget()
	if err != nil {
		return nil, err
	}
	if err := r.checkAllocationRetryEpochs(sel, path); err != nil {
		return nil, err
	}
	if !r.AttemptAllowed(sel) || !r.AttemptTargetAllowed(sel, provider) {
		return nil, sessionErr(CodeConfigConflict, "the frozen allocation target changed")
	}
	if !validAllocationRetryEvidence(evidence) {
		return nil, sessionErr(allocationRetryIneligible, "the 429 evidence is not retryable")
	}
	if evidence.Attempt < 1 || evidence.Attempt > store.MaxAttempts ||
		evidence.Outcome.Number != evidence.Attempt || evidence.Outcome.RequestID != sel.RequestID {
		return nil, sessionErr(allocationRetryIneligible, "the 429 evidence does not match this attempt")
	}
	if p.next != evidence.Attempt {
		return nil, sessionErr(allocationRetryStale, "the 429 evidence is not the latest real send")
	}
	if p.next >= p.limit {
		return nil, sessionErr(allocationRetryExhausted, "the frozen attempt budget is exhausted")
	}
	if p.retryPermits[evidence.Attempt] != nil {
		return nil, sessionErr(allocationRetryConsumed, "this 429 was already consumed")
	}
	record := sel.allocationFacts.Snapshot()
	latest, ok := latestAllocationAttempt(record)
	if !ok || latest.Number != evidence.Attempt || latest.Scope != allocationScope ||
		latest.Path == nil || !equalAllocationPath(latest.Path, &path) {
		return nil, sessionErr(allocationRetryStale, "the durable attempt does not match the current target")
	}
	if unsent := sel.allocationFacts.unsentFinalAttempt(); unsent != nil && unsent.Number > evidence.Attempt {
		return nil, sessionErr(allocationRetryStale, "a newer attempt is already durable")
	}
	sel.state.mu.Lock()
	pending := len(sel.state.pending) > 0
	sel.state.mu.Unlock()
	if pending {
		return nil, sessionErr(CodeFinalizePending, "session terminal metadata is pending")
	}
	if err := sel.allocationFacts.attemptOpen(); err != nil {
		return nil, err
	}
	permit := &AllocationRetryPermit{
		router: r, selection: sel, requestID: sel.RequestID, endpoint: sel.Route.EndpointID,
		attempt: evidence.Attempt, provider: provider, path: path, viewRevision: sel.ViewRevision,
	}
	if p.retryPermits == nil {
		p.retryPermits = make(map[int64]*AllocationRetryPermit)
	}
	p.retryPermits[evidence.Attempt] = permit
	return permit, nil
}

// BeginAllocationRetry writes the new same-provider attempt and returns its real
// send lease. It repeats every ordinary send fence (authority, target, epoch,
// credential, caller guards, terminal barrier, attempt transaction) and only
// bypasses the ordinary per-provider deduplication for this one permit.
func (r *Router) BeginAllocationRetry(ctx context.Context, sel *RequestSelection, permit *AllocationRetryPermit, guards ...func(configured.Route, string, uint64) error) (*AttemptLease, string, error) {
	if r == nil || sel == nil || !sel.FailoverEnabled() {
		return nil, "", sessionErr(CodeInternal, "no frozen attempt plan")
	}
	if permit == nil || permit.router != r || permit.selection != sel || permit.requestID != sel.RequestID || permit.endpoint != sel.Route.EndpointID {
		return nil, "", sessionErr(allocationRetryIneligible, "the retry permit does not belong to this request")
	}
	if !permit.used.CompareAndSwap(false, true) {
		return nil, "", sessionErr(allocationRetryConsumed, "the retry permit was already used")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	p := sel.failover
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, "", err
	}
	if sel.completed == nil || sel.completed.Load() {
		return nil, "", sessionErr(allocationRetryIneligible, "the request is already complete")
	}
	if p.next != permit.attempt || p.next >= p.limit {
		return nil, "", sessionErr(allocationRetryStale, "the permit is no longer the latest real send")
	}
	provider, path, err := sel.allocationRetryTarget()
	if err != nil {
		return nil, "", err
	}
	if provider != permit.provider || sel.ViewRevision != permit.viewRevision || !equalAllocationPath(&path, &permit.path) {
		return nil, "", sessionErr(allocationRetryStale, "the frozen allocation target changed")
	}
	if err := sel.allocationFacts.attemptOpen(); err != nil {
		return nil, "", err
	}
	record := sel.allocationFacts.Snapshot()
	latest, ok := latestAllocationAttempt(record)
	if !ok || latest.Number != permit.attempt || latest.Scope != allocationScope ||
		latest.Path == nil || !equalAllocationPath(latest.Path, &path) {
		return nil, "", sessionErr(allocationRetryStale, "the durable attempt changed before resend")
	}
	if unsent := sel.allocationFacts.unsentFinalAttempt(); unsent != nil && unsent.Number > permit.attempt {
		return nil, "", sessionErr(allocationRetryStale, "a newer attempt is already durable")
	}
	if !r.AttemptAllowed(sel) || !r.AttemptTargetAllowed(sel, provider) {
		return nil, "", sessionErr(CodeConfigConflict, "the frozen allocation target changed")
	}
	if err := r.checkAllocationRetryEpochs(sel, path); err != nil {
		return nil, "", err
	}
	route, err := sel.frozenView.Graph().RouteModel(sel.Route.EndpointID, provider, sel.Route.ModelID)
	if err != nil {
		return nil, "", sessionErr("provider_not_in_endpoint", "the frozen target is unavailable")
	}
	route = p.imageCapabilities.apply(route)
	// Reapply the same admission-frozen wire the first send used. The target
	// fence above already proved the live provider still declares it; a
	// target reached only through a later allocation path has no entry yet and
	// selects once here, before any credential, capacity or attempt work.
	if wire, recorded := p.frozenWire(wireKey(provider, route.ModelID)); recorded {
		wired, ok := route.WithWireProtocol(wire)
		if !ok {
			return nil, "", sessionErr(CodeConfigConflict, "the frozen target protocol changed")
		}
		route = wired
	} else {
		route, err = selectRouteWire(p.wires, p.original, route)
		if err != nil {
			return nil, "", err
		}
	}
	selected, err := gateway.ValidateSelectedRequestResult(p.original, route)
	if err != nil {
		return nil, "", err
	}
	selected, learnedRefusal := r.SelectEligibleSend(route, selected, sel.Eligibility())
	if learnedRefusal != nil {
		return nil, "", learnedRefusal
	}
	key, order, err := r.resolveOutsideAuthority(ctx, route)
	r.runtime.DecisionRW.RLock()
	allowed := r.attemptAllowedLocked(sel) && r.attemptTargetAllowedLocked(sel, provider)
	if allowed {
		r.recordAttemptCredential(route, err, order)
	}
	r.runtime.DecisionRW.RUnlock()
	if ctx.Err() != nil {
		return nil, "", ctx.Err()
	}
	if !allowed {
		return nil, "", sessionErr(CodeConfigConflict, "the frozen attempt changed")
	}
	if err != nil {
		return nil, "", err
	}
	for _, guard := range guards {
		if guard != nil {
			if err := guard(route, key, order); err != nil {
				return nil, "", err
			}
		}
	}
	if ctx.Err() != nil {
		return nil, "", ctx.Err()
	}
	if err := r.revalidateAllocationRetry(sel, permit); err != nil {
		return nil, "", err
	}
	sel.state.mu.Lock()
	pending := len(sel.state.pending) > 0
	sel.state.mu.Unlock()
	if pending {
		return nil, "", sessionErr(CodeFinalizePending, "session terminal metadata is pending")
	}
	if err := sel.allocationFacts.attemptOpen(); err != nil {
		return nil, "", err
	}
	if !r.attemptSendAllowed(sel, provider) {
		return nil, "", sessionErr(CodeConfigConflict, "the frozen attempt changed")
	}
	number := p.next + 1
	if number != permit.attempt+1 || number > store.MaxAttempts {
		return nil, "", sessionErr(allocationRetryStale, "the retry attempt number is no longer valid")
	}
	candidate := sel.allocationFacts.ForAttempt(number, allocationScope, &path)
	start := store.AttemptStart{
		RequestID: sel.RequestID, Number: number, ProviderID: provider, ModelID: route.ModelID,
		UpstreamModel: route.UpstreamModel, ConfigRevision: sel.ViewRevision, StartedAtMS: r.now().UTC().UnixMilli(),
		Reason: "retryable_http", Allocation: &candidate,
	}
	start.QuotaSequenceID = r.quotaSequenceFor(ctx, route, key, order)
	if ctx.Err() != nil {
		return nil, "", ctx.Err()
	}
	if err := r.store.StartAttempt(ctx, start); err != nil {
		return nil, "", sessionErr("store_unavailable", "attempt persistence is unavailable")
	}
	p.next = number
	abandon := func(err error) (*AttemptLease, string, error) {
		if e := r.abandonAllocationAttempt(sel, candidate, number, ctx); e != nil {
			return nil, "", sessionErr("store_unavailable", "attempt persistence is unavailable")
		}
		return nil, "", err
	}
	if !r.attemptSendAllowed(sel, provider) {
		return abandon(sessionErr(CodeConfigConflict, "the frozen attempt changed"))
	}
	// The pre-store fence can only inspect the memory publication before the
	// transaction. Re-read the frozen target and its epoch set after the durable
	// attempt commits; a publication that won during the writer must abandon
	// this provably unsent row instead of returning its lease.
	if err := r.revalidateAllocationRetry(sel, permit); err != nil {
		return abandon(err)
	}
	sel.state.mu.Lock()
	pending = len(sel.state.pending) > 0
	sel.state.mu.Unlock()
	if pending {
		return abandon(sessionErr(CodeFinalizePending, "session terminal metadata is pending"))
	}
	if err := sel.allocationFacts.attemptOpen(); err != nil {
		return abandon(err)
	}
	accepted, version, ok := sel.allocationFacts.acceptAttempt(candidate)
	if !ok {
		return abandon(sessionErr("allocation_facts_closed", "allocation facts are closed"))
	}
	stateRef, stateSeq, stateDone, owner := sel.allocationFacts.ownerReference()
	publishAllocationLive(stateRef, sel.Route.EndpointID, sel.SessionHMAC, owner, accepted, false, version, stateSeq, stateDone)
	r.runtime.DecisionRW.RLock()
	sel.state.mu.Lock()
	if !r.attemptAllowedLocked(sel) || !r.attemptTargetAllowedLocked(sel, provider) || len(sel.state.pending) > 0 {
		sel.state.mu.Unlock()
		r.runtime.DecisionRW.RUnlock()
		return abandon(sessionErr(CodeConfigConflict, "the frozen attempt changed"))
	}
	// Publication transitions take the write lock for their pending mark and
	// ready epoch set, so this read lock makes the final epoch check the same
	// short fence that issues the lease. The atomic epoch read takes no other
	// lock; pending and unknown publication states fail closed.
	if err := r.checkAllocationRetryEpochs(sel, path); err != nil {
		sel.state.mu.Unlock()
		r.runtime.DecisionRW.RUnlock()
		return abandon(err)
	}
	lease := r.acceptAttemptLeaseLocked(sel, p, provider, route, selected, number, "retryable_http", order)
	sel.state.mu.Unlock()
	r.runtime.DecisionRW.RUnlock()
	return lease, key, nil
}

func validAllocationRetryEvidence(evidence AllocationRetryEvidence) bool {
	if !evidence.Complete || !evidence.Uncommitted {
		return false
	}
	out := evidence.Outcome
	if out.Status != "failed" || out.CommitState != "no" || out.FinishedAtMS < 0 {
		return false
	}
	if out.UpstreamStatus == nil || *out.UpstreamStatus != 429 {
		return false
	}
	// A real non-2xx relay response always records that RoundTrip returned.
	if out.DispatchStarted == nil || !*out.DispatchStarted {
		return false
	}
	failure := evidence.Failure
	if failure.Class == upstream.FailureNone || failure.Evidence == upstream.EvidenceNone || !failure.CanFallback {
		return false
	}
	switch failure.Class {
	case upstream.FailureRequest, upstream.FailureContext, upstream.FailureContent:
		return false
	}
	return true
}

// allocationRetryTarget reads the one current frozen allocation target. It
// proves the actual cursor occurrence, the confirmed source/path pair, the
// frozen rule epochs and the leaf provider; a legacy or unconfirmed cursor has
// no retry target.
func (sel *RequestSelection) allocationRetryTarget() (string, store.AllocationPath, error) {
	if sel == nil || sel.allocation == nil || sel.allocationFacts == nil || sel.frozenView == nil || sel.frozenView.Graph() == nil {
		return "", store.AllocationPath{}, sessionErr(allocationRetryIneligible, "the request has no frozen allocation target")
	}
	run := sel.allocation
	run.mu.Lock()
	defer run.mu.Unlock()
	if run.actual == nil || len(run.cursor) == 0 {
		return "", store.AllocationPath{}, sessionErr(allocationRetryStale, "the allocation target is unconfirmed")
	}
	allocation := false
	for _, key := range run.cursor {
		if node, ok := run.index[key]; ok && node.Kind == routepolicy.KindAllocation {
			allocation = true
			break
		}
	}
	if !allocation {
		return "", store.AllocationPath{}, sessionErr(allocationRetryIneligible, "the current send is outside allocation scope")
	}
	path := run.currentPathLocked()
	if path == nil || !allocationPathSourceMatchesNodes(*path) {
		return "", store.AllocationPath{}, sessionErr(allocationRetryStale, "the allocation source and path disagree")
	}
	provider := run.providerLocked(run.cursor[len(run.cursor)-1])
	if provider == "" {
		return "", store.AllocationPath{}, sessionErr(allocationRetryStale, "the allocation leaf is unavailable")
	}
	resolved, complete := allocationPathProvider(sel.frozenView.Graph(), sel.Route.EndpointID, *path)
	if !complete || resolved != provider {
		return "", store.AllocationPath{}, sessionErr(allocationRetryStale, "the allocation path does not resolve to its leaf")
	}
	for _, node := range path.Nodes {
		occurrence, ok := run.index[node.NodeKey]
		if !ok || occurrence.Kind != routepolicy.KindAllocation || occurrence.GroupID != node.GroupID {
			return "", store.AllocationPath{}, sessionErr(allocationRetryStale, "the allocation path occurrence changed")
		}
		epoch, ok := run.epochs[node.GroupID]
		if !ok || epoch != node.RuleEpoch || node.BindingRevision < 1 {
			return "", store.AllocationPath{}, sessionErr(allocationRetryStale, "the allocation rule epoch changed")
		}
	}
	return provider, cloneAllocationPath(*path), nil
}

// revalidateAllocationRetry repeats the target, source, binding revision and
// publication-epoch fences around credential/guard/store I/O. It reads only the
// frozen selection and the lock-free publication pointer, so callers must not
// hold state, facts or DecisionRW locks while it runs. A cosmetic republication
// keeps the same rule epochs and target and remains valid.
func (r *Router) revalidateAllocationRetry(sel *RequestSelection, permit *AllocationRetryPermit) error {
	provider, path, err := sel.allocationRetryTarget()
	if err != nil {
		return err
	}
	if provider != permit.provider || sel.ViewRevision != permit.viewRevision || !equalAllocationPath(&path, &permit.path) {
		return sessionErr(allocationRetryStale, "the frozen allocation target changed")
	}
	return r.checkAllocationRetryEpochs(sel, path)
}

func (r *Router) checkAllocationRetryEpochs(sel *RequestSelection, path store.AllocationPath) error {
	decisions := make([]store.AllocationDecision, 0, len(path.Nodes))
	for _, node := range path.Nodes {
		decisions = append(decisions, store.AllocationDecision{
			GroupID: node.GroupID, Member: node.Member,
			RuleEpoch: node.RuleEpoch, ExpectedRevision: node.BindingRevision,
		})
	}
	return r.checkFrozenEpochs(sel.Route.EndpointID, decisions)
}

func latestAllocationAttempt(record store.AllocationRecord) (store.AllocationAttempt, bool) {
	if len(record.Attempts) == 0 {
		return store.AllocationAttempt{}, false
	}
	return record.Attempts[len(record.Attempts)-1], true
}
