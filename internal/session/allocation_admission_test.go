package session

import (
	"context"
	"database/sql"
	"errors"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"sluice/internal/capacity"
	"sluice/internal/configured"
	"sluice/internal/credentials"
	"sluice/internal/routepolicy"
	"sluice/internal/store"
	"sluice/internal/targetgroup"
)

// admissionHarness uses the real graph compiler, SQLite store, capacity engine
// and session router. The only synthetic parts are the env credential resolver
// and the test clock.
type admissionHarness struct {
	r    *Router
	st   *store.Store
	db   *sql.DB
	now  time.Time
	view *configured.View
}

func admissionProvider(id string, concurrency int) configured.ProviderSpec {
	return configured.ProviderSpec{
		ID: id, Name: id, API: "openai-compatible",
		BaseURL: "https://" + id + ".example.invalid/v1", ReasoningField: "reasoning_content",
		Credential:       credentials.Ref{Kind: credentials.KindEnv, Env: "ADMISSION_" + strings.ToUpper(id)},
		CredentialDigest: "digest-" + id, CacheTTLSeconds: 300,
		Capacity: capacity.Limits{Concurrency: concurrency},
		Models: map[string]configured.ModelSpec{
			"m1": {WireModel: "wire-" + id, Limit: configured.Limit{Context: 8192, Output: 4096}},
		},
	}
}

func admissionGraphInput(concurrency map[string]int) configured.GraphInput {
	in := configured.GraphInput{
		Schema4: true, DataAddr: "127.0.0.1:8787", ControlAddr: "127.0.0.1:8788",
		DefaultLimit: configured.Limit{Context: 8192, Output: 4096},
	}
	for _, id := range []string{"a", "b", "c"} {
		in.Providers = append(in.Providers, admissionProvider(id, concurrency[id]))
	}
	in.Policy = routepolicy.Policy{
		Schedules: []routepolicy.Schedule{{
			ID: "day", Name: "Day", Timezone: "UTC",
			When: targetgroupTimeCondition(),
		}},
		Groups: []routepolicy.Group{
			{ID: "chooser", Name: "Chooser", Kind: routepolicy.KindRules,
				Rules: []routepolicy.Rule{{ID: "work", If: "day", Then: routepolicy.Card{Provider: "a"}}},
				Else:  &routepolicy.Card{Provider: "b"}},
			{ID: "inner", Name: "Inner", Kind: routepolicy.KindAllocation, Mode: "sequential",
				Members: []routepolicy.Card{{Provider: "a"}, {Provider: "b"}}},
			{ID: "outer", Name: "Outer", Kind: routepolicy.KindAllocation, Mode: "balanced",
				Members: []routepolicy.Card{{Group: "chooser"}, {Group: "inner"}, {Provider: "c"}}},
			{ID: "other", Name: "Other", Kind: routepolicy.KindAllocation, Mode: "sequential",
				Members: []routepolicy.Card{{Provider: "b"}, {Provider: "c"}}},
			{ID: "gate", Name: "Gate", Kind: routepolicy.KindAllocation, Mode: "sequential",
				Members: []routepolicy.Card{{Group: "inner"}, {Provider: "c"}}},
			{ID: "slot", Name: "Slot", Kind: routepolicy.KindAllocation, Mode: "sequential",
				Members: []routepolicy.Card{{Provider: "a"}, {Group: "inner"}}},
		},
	}
	for _, ep := range []configured.EndpointSpec{
		{ID: "alpha", Model: "m1", Models: []string{"m1"}, Route: []routepolicy.Card{{Group: "outer"}}, Attempts: 2},
		{ID: "slotep", Model: "m1", Models: []string{"m1"}, Route: []routepolicy.Card{{Group: "slot"}}, Attempts: 2},
		{ID: "seq", Model: "m1", Models: []string{"m1"}, Route: []routepolicy.Card{{Group: "other"}}, Attempts: 2},
		{ID: "mixed", Model: "m1", Models: []string{"m1"}, Route: []routepolicy.Card{{Group: "outer"}, {Provider: "c"}}, Attempts: 2},
		{ID: "late", Model: "m1", Models: []string{"m1"}, Route: []routepolicy.Card{{Provider: "c"}, {Group: "outer"}}, Attempts: 2},
		{ID: "legacya", Model: "m1", Models: []string{"m1"}, Route: []routepolicy.Card{{Provider: "a"}, {Group: "slot"}}, Attempts: 2},
		{ID: "legacy", Model: "m1", Models: []string{"m1"}, Route: []routepolicy.Card{{Provider: "a"}}, Attempts: 2},
	} {
		ep.Limit = configured.Limit{Context: 8192, Output: 4096}
		in.Endpoints = append(in.Endpoints, ep)
	}
	return in
}

func targetgroupTimeCondition() targetgroup.Condition {
	return targetgroup.Condition{Time: &targetgroup.TimeCondition{Start: "09:00", End: "18:00"}}
}

func newAdmissionHarness(t *testing.T, concurrency map[string]int) *admissionHarness {
	t.Helper()
	h := &admissionHarness{now: hotTime}
	g, err := configured.CompileGraph(admissionGraphInput(concurrency))
	if err != nil {
		t.Fatal(err)
	}
	h.view, err = configured.NewView(g, nil, strings.Repeat("8", 64))
	if err != nil {
		t.Fatal(err)
	}
	h.st, h.db = hotStore(t)
	h.r = h.newRouter(t)
	// This replaces only how the already-managed store learned the epoch set;
	// the value shape and writer are the production T09/T13 contracts.
	rules := h.view.Graph().AllocationRules()
	epochs, err := h.st.ResolveAllocationRules(context.Background(), strings.Repeat("d", 64), rules)
	if err != nil {
		t.Fatal(err)
	}
	h.r.storeAllocationPublication(AllocationPublicationReady, strings.Repeat("d", 64), epochs)
	return h
}

func (h *admissionHarness) newRouter(t *testing.T) *Router {
	t.Helper()
	r, err := NewRouter(RouterDeps{
		Runtime: NewRuntime(h.view), Store: h.st,
		Now: func() time.Time { return h.now },
		ResolveCredential: func(context.Context, credentials.Ref) (string, error) {
			return "synthetic-key", nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func (h *admissionHarness) prepare(t *testing.T, endpoint, hash string) *AllocationAdmission {
	t.Helper()
	a, err := h.r.PrepareAllocation(context.Background(), endpoint, hash, hotRequest(t, "user"), h.now)
	if err != nil {
		t.Fatalf("prepare allocation: %v", err)
	}
	return a
}

func admissionHolder(a *AllocationAdmission) capacity.Holder {
	return capacity.Holder{Session: a.sessionHash, Route: a.endpointID}
}

func admissionPick(t *testing.T, r *Router, a *AllocationAdmission, excluded ...string) (capacity.Selection, *capacity.Ticket) {
	t.Helper()
	pick, ticket, err := r.runtime.Capacity().SelectAcquire(admissionHolder(a), a.CapacityTree(excluded))
	if err != nil {
		t.Fatalf("select admission leaf: %v", err)
	}
	return pick, ticket
}

func finishTicket(t *testing.T, ticket *capacity.Ticket) {
	t.Helper()
	if ticket != nil {
		ticket.Finish(capacity.Finish{})
	}
}

func countAdmissionRows(t *testing.T, h *admissionHarness, query string, args ...any) int64 {
	t.Helper()
	var n int64
	if err := h.db.QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestAllocationAdmissionFreezesAuthorization(t *testing.T) {
	h := newAllocationConfigHarness(t, allocationConfigDocument(), strings.Repeat("3", 64))
	h.r.resolve = func(context.Context, credentials.Ref) (string, error) { return "synthetic-key", nil }
	hash := strings.Repeat("a", 64)
	a, err := h.r.PrepareAllocation(context.Background(), "alpha", hash, hotRequest(t, "user"), h.now)
	if err != nil {
		t.Fatal(err)
	}
	initial, _, err := h.r.runtime.Capacity().InspectSelect(admissionHolder(a), a.CapacityTree(nil))
	if err != nil || initial.Want.Provider != "a" {
		t.Fatalf("day admission picked %+v, %v, want a", initial, err)
	}

	h.now = h.now.Add(8 * time.Hour) // Night: the frozen tree must not be re-evaluated.
	night, inspection, err := h.r.runtime.Capacity().InspectSelect(admissionHolder(a), a.CapacityTree(nil))
	if err != nil || night.Want.Provider != "a" || len(inspection.Entries) == 0 {
		t.Fatalf("frozen tree changed at night: %+v, %+v, %v", night, inspection, err)
	}
	pick, ticket := admissionPick(t, h.r, a)
	defer finishTicket(t, ticket)

	h.mustPut(t, allocationConfigWithoutProviderA())
	_, _, err = h.r.CommitAllocation(context.Background(), a, pick)
	if err == nil {
		t.Fatal("commit accepted a replaced authorization")
	}
	var se *Error
	if !errors.As(err, &se) || se.Code != CodeConfigConflict {
		t.Fatalf("commit error = %v, want %s", err, CodeConfigConflict)
	}
	state, loadErr := h.st.LoadAllocationState(context.Background(), hash, "alpha")
	if loadErr != nil || state.HeadRequestID != nil || len(state.Bindings) != 0 {
		t.Fatalf("failed authorization left durable state: %+v, %v", state, loadErr)
	}
	if _, loadErr := h.st.LoadTurnRequest(context.Background(), a.requestID); loadErr == nil {
		t.Fatal("failed authorization wrote a parent request")
	}
	if err := h.r.EndAllocationAdmission(context.Background(), a, "config_changed"); err != nil {
		t.Fatal(err)
	}
	record, err := h.st.LoadAllocationRecord(context.Background(), a.requestID)
	if err != nil || record == nil || record.State != "invalidated" || record.Reason != "rules_changed" || record.Path != nil {
		t.Fatalf("invalidated facts = %+v, %v", record, err)
	}
}

func TestAllocationAdmissionCASConflictRetries(t *testing.T) {
	h := newAdmissionHarness(t, nil)
	hash := strings.Repeat("a", 64)
	first := h.prepare(t, "seq", hash)
	second := h.prepare(t, "seq", hash)
	firstPick, firstTicket := admissionPick(t, h.r, first)
	secondPick, secondTicket := admissionPick(t, h.r, second)
	defer finishTicket(t, firstTicket)
	defer finishTicket(t, secondTicket)

	type result struct {
		admission *AllocationAdmission
		selection *RequestSelection
		err       error
	}
	start := make(chan struct{})
	results := make(chan result, 2)
	for _, item := range []struct {
		admission *AllocationAdmission
		pick      capacity.Selection
	}{{first, firstPick}, {second, secondPick}} {
		go func(a *AllocationAdmission, pick capacity.Selection) {
			<-start
			sel, _, err := h.r.CommitAllocation(context.Background(), a, pick)
			results <- result{admission: a, selection: sel, err: err}
		}(item.admission, item.pick)
	}
	close(start)

	var winner, loser result
	for i := 0; i < 2; i++ {
		got := <-results
		if got.err == nil {
			winner = got
			continue
		}
		if !errors.Is(got.err, store.ErrAllocationConflict) {
			t.Fatalf("CAS loser error = %v", got.err)
		}
		loser = got
	}
	if winner.selection == nil || loser.admission == nil {
		t.Fatalf("missing CAS winner/loser: winner=%+v loser=%+v", winner, loser)
	}
	if winner.admission == first {
		finishTicket(t, firstTicket)
		finishTicket(t, secondTicket)
	} else {
		finishTicket(t, secondTicket)
		finishTicket(t, firstTicket)
	}
	_, inspection, inspectErr := h.r.runtime.Capacity().InspectSelect(admissionHolder(winner.admission), winner.admission.CapacityTree(nil))
	if inspectErr != nil {
		t.Fatal(inspectErr)
	}
	for _, entry := range inspection.Entries {
		if entry.Provider.Pending != 0 || entry.Model.Pending != 0 {
			t.Fatalf("CAS loser capacity ticket leaked: %+v", inspection)
		}
	}
	facts := loser.admission.Facts()
	if facts == nil || facts.Snapshot().Path != nil || facts.persisted {
		t.Fatalf("loser facts changed before refresh: %+v", facts.Snapshot())
	}
	if err := h.r.RefreshAllocation(context.Background(), loser.admission); err != nil {
		t.Fatal(err)
	}
	bound := loser.admission.CapacityTree(nil)
	if bound.Kind != "bound" || len(bound.Children) != 1 {
		t.Fatalf("refresh did not expose the winning binding: %+v", bound)
	}
	retryPick, retryTicket := admissionPick(t, h.r, loser.admission)
	defer finishTicket(t, retryTicket)
	selection, _, err := h.r.CommitAllocation(context.Background(), loser.admission, retryPick)
	if err != nil {
		t.Fatalf("retry commit: %v", err)
	}
	if selection.AllocationFacts() != facts {
		t.Fatal("retry did not retain the same request facts")
	}
	snapshot := facts.Snapshot()
	if snapshot.Path == nil || snapshot.State != "bound" || !facts.persisted {
		t.Fatalf("retry facts = %+v", snapshot)
	}
	state, err := h.st.LoadAllocationState(context.Background(), hash, "seq")
	if err != nil {
		t.Fatal(err)
	}
	if state.HeadRequestID == nil || *state.HeadRequestID != loser.admission.requestID {
		t.Fatalf("retry head = %+v", state.HeadRequestID)
	}
	if len(state.Bindings) != 1 || state.Bindings[0].Member != (store.AllocationMember{Kind: "provider", ID: "b"}) || state.Bindings[0].BindingRevision != 2 {
		t.Fatalf("retry binding = %+v", state.Bindings)
	}
	if n := countAdmissionRows(t, h, `SELECT COUNT(*) FROM request_attempts WHERE request_id IN (?,?)`, first.requestID, second.requestID); n != 0 {
		t.Fatalf("CAS race created attempts: %d", n)
	}
}

func coldObservations(observations []RuntimeObservation) []RuntimeObservation {
	out := []RuntimeObservation{}
	for _, observation := range observations {
		if observation.AllocationPreAdmission {
			out = append(out, observation)
		}
	}
	return out
}

// TestAllocationAdmissionColdOwnerLifecycle pins the F2 metadata owner: a
// pre-admission capacity wait is visible with its frozen public model, receipt
// and admission generation, and it hands the same request id over to the
// admitted owner without a second observation. Cancel/end, a newer head and a
// terminal barrier retire the pre-owner, so a delayed clone of the old facts
// can never revive a ghost wait.
func TestAllocationAdmissionColdOwnerLifecycle(t *testing.T) {
	h := newAdmissionHarness(t, nil)
	hash := strings.Repeat("1", 64)

	cold := h.prepare(t, "alpha", hash)
	facts := cold.Facts()
	if err := facts.BeginWait(allocationWaitCapacity, 1, h.now); err != nil {
		t.Fatal(err)
	}
	if err := h.r.FlushAllocationFacts(context.Background(), facts); err != nil {
		t.Fatal(err)
	}
	live := h.r.Observations()
	if len(live) != 1 || live[0].AllocationRequestID != cold.requestID || !live[0].AllocationPreAdmission {
		t.Fatalf("cold owner observation = %+v", live)
	}
	if live[0].AllocationModel != "m1" || live[0].AllocationGeneration != 1 || !live[0].AllocationReceivedAt.Equal(h.now) {
		t.Fatalf("cold owner metadata = %+v", live[0])
	}
	if live[0].Allocation == nil || live[0].Allocation.State != "waiting_capacity" ||
		live[0].Allocation.Path != nil || len(live[0].Allocation.Attempts) != 0 {
		t.Fatalf("cold owner facts = %+v", live[0].Allocation)
	}

	// The real wait boundary closes the interval before the commit; the
	// pre-admission observation above is what the snapshot reads while blocked.
	if err := facts.EndWaitInterval(allocationWaitCapacity, 1, h.now, h.now.Add(20*time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	if err := h.r.FlushAllocationFacts(context.Background(), facts); err != nil {
		t.Fatal(err)
	}
	pick, ticket := admissionPick(t, h.r, cold)
	defer finishTicket(t, ticket)
	if _, _, err := h.r.CommitAllocation(context.Background(), cold, pick); err != nil {
		t.Fatalf("cold handoff commit: %v", err)
	}
	handed := h.r.Observations()
	if len(handed) != 1 || handed[0].AllocationRequestID != cold.requestID || handed[0].AllocationPreAdmission ||
		handed[0].Allocation == nil || handed[0].Allocation.State != "bound" || handed[0].Allocation.Path == nil {
		t.Fatalf("handoff observation = %+v", handed)
	}
	if handed[0].AllocationGeneration != 1 || !handed[0].AllocationReceivedAt.Equal(h.now) {
		t.Fatalf("handoff relabelled the request: %+v", handed[0])
	}

	// Cancel/end of a cold owner leaves no ghost and writes one zero-send end.
	ended := h.prepare(t, "alpha", strings.Repeat("2", 64))
	if err := ended.Facts().BeginWait(allocationWaitCapacity, 1, h.now); err != nil {
		t.Fatal(err)
	}
	if err := h.r.FlushAllocationFacts(context.Background(), ended.Facts()); err != nil {
		t.Fatal(err)
	}
	if err := ended.Facts().EndWaitInterval(allocationWaitCapacity, 1, h.now, h.now.Add(5*time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	if len(coldObservations(h.r.Observations())) != 1 {
		t.Fatalf("cold owners overlapped: %+v", coldObservations(h.r.Observations()))
	}
	if err := h.r.EndAllocationAdmission(context.Background(), ended, "cancelled"); err != nil {
		t.Fatal(err)
	}
	if len(coldObservations(h.r.Observations())) != 0 {
		t.Fatalf("cancelled cold owner left a ghost: %+v", coldObservations(h.r.Observations()))
	}

	// A newer admission supersedes the previous cold owner; a delayed Flush of
	// the old facts increments its own version, so only the retired pre-owner
	// token can stop it from republishing the wait.
	staleHash := strings.Repeat("4", 64)
	stale := h.prepare(t, "alpha", staleHash)
	if err := stale.Facts().BeginWait(allocationWaitCapacity, 1, h.now); err != nil {
		t.Fatal(err)
	}
	if err := h.r.FlushAllocationFacts(context.Background(), stale.Facts()); err != nil {
		t.Fatal(err)
	}
	if err := stale.Facts().EndWaitInterval(allocationWaitCapacity, 1, h.now, h.now.Add(5*time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	// A delayed Flush carries a newer local version than the published one, so
	// the version guard alone would admit it. Only the retired pre-owner token
	// (and the changed baseline) can stop this ghost.
	if err := stale.Facts().BeginWait(allocationWaitCapacity, 1, h.now); err != nil {
		t.Fatal(err)
	}
	if err := stale.Facts().EndWaitInterval(allocationWaitCapacity, 1, h.now, h.now.Add(7*time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	next := h.prepare(t, "alpha", staleHash)
	if len(coldObservations(h.r.Observations())) != 0 {
		t.Fatalf("new head kept the old cold owner: %+v", coldObservations(h.r.Observations()))
	}
	if err := h.r.FlushAllocationFacts(context.Background(), stale.Facts()); err != nil {
		t.Fatal(err)
	}
	if len(coldObservations(h.r.Observations())) != 0 {
		t.Fatalf("late Flush revived the retired cold owner: %+v", coldObservations(h.r.Observations()))
	}

	// A terminal barrier blocks any new cold publication regardless of token.
	blocked := h.prepare(t, "alpha", strings.Repeat("3", 64))
	if err := blocked.Facts().BeginWait(allocationWaitCapacity, 1, h.now); err != nil {
		t.Fatal(err)
	}
	if err := blocked.Facts().EndWaitInterval(allocationWaitCapacity, 1, h.now, h.now.Add(5*time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	state := blocked.preparedState
	state.mu.Lock()
	state.pending = map[string]*PendingFinalization{"other": {}}
	state.mu.Unlock()
	if err := h.r.FlushAllocationFacts(context.Background(), blocked.Facts()); err != nil {
		t.Fatal(err)
	}
	if len(coldObservations(h.r.Observations())) != 0 {
		t.Fatalf("pending barrier published a cold wait: %+v", coldObservations(h.r.Observations()))
	}

	// Abandoning the remaining preparations must not leak their registry refs.
	if err := h.r.EndAllocationAdmission(context.Background(), stale, "cancelled"); err != nil {
		t.Fatal(err)
	}
	if err := h.r.EndAllocationAdmission(context.Background(), next, "cancelled"); err != nil {
		t.Fatal(err)
	}
	if err := h.r.EndAllocationAdmission(context.Background(), blocked, "cancelled"); err != nil {
		t.Fatal(err)
	}
}

func TestAllocationAdmissionNoLockedIO(t *testing.T) {
	h := newAdmissionHarness(t, nil)
	a := h.prepare(t, "alpha", strings.Repeat("b", 64))
	pick, ticket := admissionPick(t, h.r, a)
	defer finishTicket(t, ticket)

	started := make(chan struct{})
	release := make(chan struct{})
	h.r.resolve = func(context.Context, credentials.Ref) (string, error) {
		close(started)
		<-release
		return "synthetic-key", nil
	}
	done := make(chan error, 1)
	go func() {
		_, _, err := h.r.CommitAllocation(context.Background(), a, pick)
		done <- err
	}()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("credential read did not start")
	}

	locked := make(chan struct{})
	go func() {
		h.r.runtime.DecisionRW.Lock()
		h.r.runtime.DecisionRW.Unlock()
		close(locked)
	}()
	select {
	case <-locked:
	case <-time.After(2 * time.Second):
		t.Fatal("decision lock was held across credential I/O")
	}
	state, err := h.r.acquire(turnKey{SessionHMAC: a.sessionHash, EndpointID: a.endpointID}, h.now)
	if err != nil {
		t.Fatal(err)
	}
	h.r.release(state)
	if len(h.r.Observations()) != 0 {
		t.Fatal("blocked commit published an observation")
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatalf("commit after blocked credential read: %v", err)
	}
}

func TestAllocationAdmissionEndsWithoutTicket(t *testing.T) {
	h := newAdmissionHarness(t, nil)
	hash := strings.Repeat("c", 64)
	a := h.prepare(t, "alpha", hash)
	facts := a.Facts()
	if err := facts.BeginWait("capacity", 1, h.now); err != nil {
		t.Fatal(err)
	}
	if err := facts.EndWait("capacity", 1, h.now.Add(25*time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	if err := h.r.EndAllocationAdmission(context.Background(), a, "provider_capacity_full"); err != nil {
		t.Fatal(err)
	}
	record, err := h.st.LoadTurnRequest(context.Background(), a.requestID)
	if err != nil {
		t.Fatal(err)
	}
	if record.Status != "failed" || record.AttemptCount != 0 || record.DispatchStarted == nil || *record.DispatchStarted || record.DispatchAtMS != nil || record.FinishedAtMS == nil || record.ErrorCode == nil || *record.ErrorCode != "provider_capacity_full" {
		t.Fatalf("local end request = %+v", record)
	}
	allocation, err := h.st.LoadAllocationRecord(context.Background(), a.requestID)
	if err != nil || allocation == nil || allocation.State != "invalidated" || allocation.Path != nil || len(allocation.Waits) != 1 || allocation.Waits[0].ElapsedMS != 25 {
		t.Fatalf("local end allocation = %+v, %v", allocation, err)
	}
	state, err := h.st.LoadAllocationState(context.Background(), hash, "seq")
	if err != nil || state.HeadRequestID != nil || len(state.Bindings) != 0 {
		t.Fatalf("local end durable state = %+v, %v", state, err)
	}
	if err := h.r.EndAllocationAdmission(context.Background(), a, "provider_capacity_full"); err == nil {
		t.Fatal("duplicate local end was accepted")
	}
	if n := countAdmissionRows(t, h, `SELECT COUNT(*) FROM request_records WHERE request_id=?`, a.requestID); n != 1 {
		t.Fatalf("duplicate local end rows = %d", n)
	}

	committed := h.prepare(t, "alpha", strings.Repeat("d", 64))
	pick, ticket := admissionPick(t, h.r, committed)
	defer finishTicket(t, ticket)
	if _, _, err := h.r.CommitAllocation(context.Background(), committed, pick); err != nil {
		t.Fatal(err)
	}
	if err := h.r.EndAllocationAdmission(context.Background(), committed, "cancelled"); err == nil {
		t.Fatal("local end after commit was accepted")
	}
	inflight, err := h.st.LoadTurnRequest(context.Background(), committed.requestID)
	if err != nil || inflight.Status != "inflight" || inflight.FinishedAtMS != nil {
		t.Fatalf("end after commit wrote a terminal: %+v, %v", inflight, err)
	}
}

func TestAllocationAdmissionFactsTransfer(t *testing.T) {
	h := newAdmissionHarness(t, nil)
	a := h.prepare(t, "alpha", strings.Repeat("e", 64))
	facts := a.Facts()
	if facts == nil {
		t.Fatal("prepare returned no facts")
	}
	if err := facts.BeginWait("capacity", 1, h.now); err != nil {
		t.Fatal(err)
	}
	before := facts.Snapshot()
	if before.State != "waiting_capacity" || before.Path != nil || len(before.Waits) != 0 {
		t.Fatalf("pre-commit live snapshot = %+v", before)
	}
	if err := h.r.FlushAllocationFacts(context.Background(), facts); err != nil {
		t.Fatal(err)
	}
	if _, err := h.st.LoadTurnRequest(context.Background(), a.requestID); err == nil {
		t.Fatal("pre-parent flush created a fabricated parent row")
	}
	live := h.r.Observations()
	if len(live) != 1 || live[0].AllocationRequestID != a.requestID || live[0].Allocation == nil || live[0].Allocation.State != "waiting_capacity" || live[0].Inflight != 0 {
		t.Fatalf("pre-parent live facts = %+v", live)
	}
	if err := facts.EndWait("capacity", 1, h.now.Add(25*time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	pick, ticket := admissionPick(t, h.r, a)
	if _, _, err := h.r.CommitAllocation(context.Background(), a, pick); err != nil {
		t.Fatal(err)
	}
	finishTicket(t, ticket)
	selectionFacts := a.Facts()
	if selectionFacts != facts {
		t.Fatal("commit changed the request facts identity")
	}
	bound := facts.Snapshot()
	if bound.State != "bound" || bound.Path == nil || len(bound.Path.Nodes) != 1 || len(bound.Waits) != 1 || bound.Waits[0].ElapsedMS != 25 {
		t.Fatalf("committed facts = %+v", bound)
	}
	stored, err := h.st.LoadAllocationRecord(context.Background(), a.requestID)
	if err != nil || stored == nil || stored.State != "bound" || stored.Path == nil || !equalAdmissionPath(stored.Path, bound.Path) || len(stored.Waits) != 1 {
		t.Fatalf("stored initial observation = %+v, %v", stored, err)
	}
	observations := h.r.Observations()
	if len(observations) != 1 || observations[0].AllocationRequestID != a.requestID || observations[0].Allocation == nil || observations[0].Allocation.Path == nil {
		t.Fatalf("live observation = %+v", observations)
	}

	if err := facts.BeginWait("upstream_429", 1, h.now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := facts.EndWait("upstream_429", 1, h.now.Add(time.Second+10*time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	if err := h.r.FlushAllocationFacts(context.Background(), facts); err != nil {
		t.Fatal(err)
	}
	stored, err = h.st.LoadAllocationRecord(context.Background(), a.requestID)
	if err != nil || stored == nil || len(stored.Waits) != 2 || stored.Waits[1].Kind != "upstream_429" || stored.Waits[1].ElapsedMS != 10 {
		t.Fatalf("flushed wait facts = %+v, %v", stored, err)
	}
	tampered := facts.Snapshot()
	tampered.Path.Nodes[0].GroupID = "tampered"
	if facts.Snapshot().Path.Nodes[0].GroupID != "outer" {
		t.Fatal("snapshot aliases internal path storage")
	}
}

func TestAllocationAdmissionFactsWaitContract(t *testing.T) {
	h := newAdmissionHarness(t, nil)
	a := h.prepare(t, "alpha", strings.Repeat("f", 64))
	facts := a.Facts()
	if err := facts.BeginWait("unknown", 1, h.now); err == nil {
		t.Fatal("unknown wait kind accepted")
	}
	if err := facts.BeginWait("capacity", 0, h.now); err == nil {
		t.Fatal("invalid attempt accepted")
	}
	if err := facts.BeginWait("capacity", 1, time.Time{}); err == nil {
		t.Fatal("zero wait instant accepted")
	}
	if err := facts.EndWait("capacity", 1, h.now); err == nil {
		t.Fatal("end without begin accepted")
	}
	if err := facts.BeginWait("capacity", 1, h.now); err != nil {
		t.Fatal(err)
	}
	if err := facts.BeginWait("capacity", 1, h.now); err == nil {
		t.Fatal("double begin accepted")
	}
	if err := facts.EndWait("upstream_429", 1, h.now.Add(time.Millisecond)); err == nil {
		t.Fatal("mismatched end accepted")
	}
	if err := facts.EndWait("capacity", 1, h.now.Add(-time.Millisecond)); err == nil {
		t.Fatal("backwards wait accepted")
	}
	if err := facts.EndWait("capacity", 1, h.now.Add(25*time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	first := facts.Snapshot()
	if first.State != "unassigned" || len(first.Waits) != 1 || first.Waits[0].ElapsedMS != 25 {
		t.Fatalf("first wait facts = %+v", first)
	}
	if err := facts.BeginWait("capacity", 1, h.now.Add(40*time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	if err := facts.EndWait("capacity", 1, h.now.Add(50*time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	second := facts.Snapshot()
	if len(second.Waits) != 1 || second.Waits[0].ElapsedMS != 35 {
		t.Fatalf("accumulated wait facts = %+v", second)
	}
	if second.Sequence <= first.Sequence {
		t.Fatalf("sequence did not advance: %d then %d", first.Sequence, second.Sequence)
	}
}

func TestAllocationAdmissionFactsWaitInterval(t *testing.T) {
	h := newAdmissionHarness(t, nil)
	a := h.prepare(t, "alpha", strings.Repeat("f", 64))
	facts := a.Facts()
	opened := h.now.Add(time.Second)
	if err := facts.BeginWait("upstream_429", 1, opened); err != nil {
		t.Fatal(err)
	}
	if err := facts.EndWaitInterval("upstream_429", 1, time.Time{}, h.now.Add(2*time.Second)); err == nil {
		t.Fatal("zero measured start accepted")
	}
	if err := facts.EndWaitInterval("upstream_429", 1, opened.Add(-time.Millisecond), opened.Add(time.Second)); err == nil {
		t.Fatal("measured start before the open interval accepted")
	}
	if err := facts.EndWaitInterval("upstream_429", 1, opened.Add(300*time.Millisecond), opened.Add(290*time.Millisecond)); err == nil {
		t.Fatal("backwards measured interval accepted")
	}
	if err := facts.EndWaitInterval("capacity", 1, opened.Add(300*time.Millisecond), opened.Add(340*time.Millisecond)); err == nil {
		t.Fatal("mismatched interval kind accepted")
	}
	if err := facts.EndWaitInterval("upstream_429", 1, opened.Add(300*time.Millisecond), opened.Add(340*time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	first := facts.Snapshot()
	if first.State != "unassigned" || len(first.Waits) != 1 || first.Waits[0].Attempt != 1 ||
		first.Waits[0].Kind != "upstream_429" || first.Waits[0].ElapsedMS != 40 {
		t.Fatalf("measured interval facts = %+v", first)
	}

	if err := facts.BeginWait("upstream_429", 2, opened.Add(400*time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	if err := facts.EndWaitInterval("upstream_429", 2, opened.Add(500*time.Millisecond), opened.Add(515*time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	second := facts.Snapshot()
	if len(second.Waits) != 2 || second.Waits[1].Attempt != 2 || second.Waits[1].ElapsedMS != 15 {
		t.Fatalf("second measured interval facts = %+v", second)
	}
	if second.Sequence <= first.Sequence {
		t.Fatalf("interval sequence did not advance: %d then %d", first.Sequence, second.Sequence)
	}
}

func TestAllocationAdmissionCapacityTreeFrozen(t *testing.T) {
	h := newAdmissionHarness(t, nil)
	a := h.prepare(t, "alpha", strings.Repeat("1", 64))
	tree := a.CapacityTree(nil)
	pick, inspection, err := h.r.runtime.Capacity().InspectSelect(admissionHolder(a), tree)
	if err != nil || pick.Want.Provider != "a" || pick.Want.Model != "m1" {
		t.Fatalf("cold tree pick = %+v, %+v, %v", pick, inspection, err)
	}
	if len(pick.Path) < 3 || pick.Path[0] != admissionNodeKey(t, a.tree.Items[0], "outer") {
		t.Fatalf("pick path lost allocation keys: %+v", pick.Path)
	}
	if inspection.AsOf.IsZero() || len(inspection.Entries) == 0 {
		t.Fatalf("inspection lost its instant: %+v", inspection)
	}

	excluded := admissionProviderKeys(a.tree.Items[0], "a")
	next, _, err := h.r.runtime.Capacity().InspectSelect(admissionHolder(a), a.CapacityTree(excluded))
	if err != nil || next.Want.Provider != "b" {
		t.Fatalf("excluded cold tree pick = %+v, %v (excluded %v)", next, err, excluded)
	}
}

func TestAllocationAdmissionMixedAndLegacyRoutes(t *testing.T) {
	h := newAdmissionHarness(t, nil)
	mixed := h.prepare(t, "mixed", strings.Repeat("2", 64))
	pick, ticket := admissionPick(t, h.r, mixed)
	defer finishTicket(t, ticket)
	if pick.Want.Provider != "a" {
		t.Fatalf("mixed route entered outside allocation first: %+v", pick)
	}
	selection, _, err := h.r.CommitAllocation(context.Background(), mixed, pick)
	if err != nil {
		t.Fatal(err)
	}
	snapshot := selection.AllocationFacts().Snapshot()
	if snapshot.Scope != "allocation" || snapshot.Path == nil || len(snapshot.Path.Nodes) != 1 || snapshot.Path.Nodes[0].GroupID != "outer" {
		t.Fatalf("mixed initial facts = %+v", snapshot)
	}

	// An admitted legacy candidate may only enter an allocation node with a
	// later durable lazy bind. T10's StartAllocationTurn is the initial-turn
	// transaction, so this admission must fail closed instead of pre-binding
	// the unexecuted allocation branch or creating a second request.
	late := h.prepare(t, "late", strings.Repeat("3", 64))
	latePick, lateTicket := admissionPick(t, h.r, late)
	defer finishTicket(t, lateTicket)
	if latePick.Want.Provider != "c" {
		t.Fatalf("late route did not start on the legacy candidate: %+v", latePick)
	}
	if _, _, err := h.r.CommitAllocation(context.Background(), late, latePick); err == nil {
		t.Fatal("legacy-first mixed route silently created an allocation binding")
	}
	state, err := h.st.LoadAllocationState(context.Background(), strings.Repeat("3", 64), "late")
	if err != nil || state.HeadRequestID != nil || len(state.Bindings) != 0 {
		t.Fatalf("late route left an allocation binding: %+v, %v", state, err)
	}
	if _, err := h.st.LoadTurnRequest(context.Background(), late.requestID); err == nil {
		t.Fatal("late route created a second request before any allocation send")
	}
	if n := countAdmissionRows(t, h, `SELECT COUNT(*) FROM session_bindings WHERE session_hash=? AND endpoint_id=?`, strings.Repeat("3", 64), "late"); n != 0 {
		t.Fatalf("late route changed the successful provider binding: %d", n)
	}

	legacy, err := h.r.PrepareAllocation(context.Background(), "legacy", strings.Repeat("4", 64), hotRequest(t, "user"), h.now)
	if err == nil || legacy != nil {
		t.Fatal("a route without an allocation group was accepted as an allocation admission")
	}
	sel, _, err := h.r.Begin(context.Background(), "legacy", strings.Repeat("4", 64), hotRequest(t, "user"), h.now)
	if err != nil || sel.Route.ProviderID != "a" {
		t.Fatalf("legacy Begin changed: %+v, %v", sel, err)
	}
	h.r.End(sel, h.now, nil, false)
}

// TestAllocationInitialCommitNoSessionLockAcrossWriter reproduces the review's
// blocked-writer interleaving: an initial CommitAllocation may wait in the
// store, but neither its session lock nor its decision read lock may survive
// into that wait. A same-session End and a publication write must both proceed.
func TestAllocationInitialCommitNoSessionLockAcrossWriter(t *testing.T) {
	ctx := context.Background()
	h := newAdmissionHarness(t, nil)
	hash := strings.Repeat("b", 64)
	prior, _, err := h.r.Begin(ctx, "seq", hash, hotRequest(t, "user"), h.now)
	if err != nil {
		t.Fatal(err)
	}
	a := h.prepare(t, "seq", hash)
	pick, ticket := admissionPick(t, h.r, a)
	defer finishTicket(t, ticket)

	conn, err := h.db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		t.Fatal(err)
	}
	defer conn.ExecContext(context.Background(), "ROLLBACK")

	guarded := make(chan struct{})
	commitDone := make(chan error, 1)
	go func() {
		_, _, err := h.r.CommitAllocation(ctx, a, pick, func(configured.Route, string, uint64) error {
			close(guarded)
			return nil
		})
		commitDone <- err
	}()
	<-guarded
	// The guard runs before the session lock and the store transaction. Give the
	// commit enough time to reach the blocked writer before probing the locks.
	time.Sleep(20 * time.Millisecond)
	if !a.preparedState.mu.TryLock() {
		t.Fatal("session lock held while the SQLite writer is blocked")
	}
	a.preparedState.mu.Unlock()

	ended := make(chan struct{})
	go func() {
		h.r.End(prior, h.now, nil, false)
		close(ended)
	}()
	published := make(chan struct{})
	go func() {
		h.r.runtime.DecisionRW.Lock()
		h.r.runtime.DecisionRW.Unlock()
		close(published)
	}()
	for name, done := range map[string]<-chan struct{}{"same-session End": ended, "decision publication": published} {
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatalf("%s blocked behind a blocked SQLite writer", name)
		}
	}

	flushDone := make(chan error, 1)
	go func() { flushDone <- h.r.FlushAllocationFacts(ctx, a.Facts()) }()
	if _, err := conn.ExecContext(ctx, "ROLLBACK"); err != nil {
		t.Fatal(err)
	}
	if err := <-commitDone; err != nil {
		t.Fatalf("commit after writer release: %v", err)
	}
	if err := <-flushDone; err != nil {
		t.Fatalf("flush after writer release: %v", err)
	}
	obs := h.r.Observations()
	if len(obs) != 1 || obs[0].Allocation == nil || obs[0].Allocation.State != "bound" || obs[0].Allocation.Path == nil {
		t.Fatalf("pre-CAS flush overwrote the confirmed live facts: %+v", obs)
	}
}

// TestAllocationFlushStaleSnapshotCannotOverwriteConfirmedLive captures one
// pre-commit unassigned snapshot, lets the initial CAS publish the bound path,
// and only then releases the old snapshot. The old equal-sequence copy must not
// replace the newer confirmed live facts.
func TestAllocationFlushStaleSnapshotCannotOverwriteConfirmedLive(t *testing.T) {
	ctx := context.Background()
	h := newAdmissionHarness(t, nil)
	a := h.prepare(t, "seq", strings.Repeat("e", 64))
	pick, ticket := admissionPick(t, h.r, a)
	defer finishTicket(t, ticket)

	captured, resume := pauseAllocationLivePublish(t, h.r)
	flushDone := make(chan error, 1)
	go func() { flushDone <- h.r.FlushAllocationFacts(ctx, a.Facts()) }()
	<-captured

	if _, _, err := h.r.CommitAllocation(ctx, a, pick); err != nil {
		t.Fatalf("initial commit: %v", err)
	}
	confirmed := a.Facts().Snapshot()
	if confirmed.Path == nil || confirmed.State != "bound" {
		t.Fatalf("confirmed facts = %+v", confirmed)
	}
	resume()
	if err := <-flushDone; err != nil {
		t.Fatalf("stale flush: %v", err)
	}
	obs := h.r.Observations()
	if len(obs) != 1 || obs[0].AllocationRequestID != a.requestID || obs[0].Allocation == nil ||
		obs[0].Allocation.State != "bound" || !equalAdmissionPath(obs[0].Allocation.Path, confirmed.Path) {
		t.Fatalf("stale equal-sequence snapshot replaced confirmed live facts: %+v", obs)
	}
}

// Pause only the first publisher; a newer Flush must be able to pass it.
func pauseAllocationLivePublish(t *testing.T, r *Router) (<-chan struct{}, func()) {
	t.Helper()
	captured, release := make(chan struct{}), make(chan struct{})
	var paused atomic.Bool
	resume := sync.OnceFunc(func() { close(release) })
	t.Cleanup(resume)
	r.beforeAllocationLivePublish = func() {
		if paused.CompareAndSwap(false, true) {
			close(captured)
			<-release
		}
	}
	return captured, resume
}

func assertAllocationLiveWait(t *testing.T, h *admissionHarness, f *AllocationFacts, sequence int64) {
	t.Helper()
	facts := f.Snapshot()
	if facts.Sequence != sequence || facts.State != "bound" || facts.Path == nil ||
		len(facts.Waits) != 1 || facts.Waits[0] != (store.AllocationWait{Attempt: 1, Kind: allocationWaitCapacity, ElapsedMS: 25}) {
		t.Fatalf("facts lost the confirmed path or 25ms wait at sequence %d: %+v", sequence, facts)
	}
	stored, err := h.st.LoadAllocationRecord(context.Background(), f.requestID)
	if err != nil || !reflect.DeepEqual(stored, &facts) {
		t.Fatalf("durable facts differ: stored=%+v facts=%+v err=%v", stored, facts, err)
	}
	live := h.r.Observations()
	if len(live) != 1 {
		t.Fatalf("live observations = %+v, want one request", live)
	}
	if live[0].AllocationRequestID != f.requestID || !reflect.DeepEqual(live[0].Allocation, &facts) {
		t.Errorf("live facts rolled back after the newer Flush: live=%+v (version %d) want=%+v", live[0].Allocation, live[0].allocationVersion, facts)
	}
}

func TestAllocationAdmissionInitialLiveSnapshotVersionPair(t *testing.T) {
	ctx := context.Background()
	h := newAdmissionHarness(t, nil)
	a := h.prepare(t, "seq", strings.Repeat("d", 64))
	pick, ticket := admissionPick(t, h.r, a)
	defer finishTicket(t, ticket)
	if err := h.r.FlushAllocationFacts(ctx, a.Facts()); err != nil {
		t.Fatal(err)
	}
	captured, resume := pauseAllocationLivePublish(t, h.r)
	done := make(chan error, 1)
	go func() {
		_, _, err := h.r.CommitAllocation(ctx, a, pick)
		done <- err
	}()
	select {
	case <-captured:
	case err := <-done:
		t.Fatalf("commit returned before its live snapshot barrier: %v", err)
	case <-time.After(2 * time.Second):
		t.Fatal("commit did not reach its live snapshot barrier")
	}
	facts := a.Facts()
	if err := facts.BeginWait(allocationWaitCapacity, 1, h.now); err != nil {
		t.Fatal(err)
	}
	if err := facts.EndWait(allocationWaitCapacity, 1, h.now.Add(25*time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	if err := h.r.FlushAllocationFacts(ctx, facts); err != nil {
		t.Fatal(err)
	}
	assertAllocationLiveWait(t, h, facts, 3)
	resume()
	if err := <-done; err != nil {
		t.Fatalf("commit after newer Flush: %v", err)
	}
	for i := 0; i < 3; i++ {
		assertAllocationLiveWait(t, h, facts, 3)
		if err := h.r.FlushAllocationFacts(ctx, facts); err != nil {
			t.Fatalf("repeat Flush: %v", err)
		}
	}
}

func admissionNodeKey(t *testing.T, node routepolicy.ExecutionNode, group string) string {
	t.Helper()
	if node.GroupID == group {
		return node.Key
	}
	for _, child := range node.Children {
		if key := admissionNodeKeyOrEmpty(child, group); key != "" {
			return key
		}
	}
	t.Fatalf("group %s not found", group)
	return ""
}

func admissionNodeKeyOrEmpty(node routepolicy.ExecutionNode, group string) string {
	if node.GroupID == group {
		return node.Key
	}
	for _, child := range node.Children {
		if key := admissionNodeKeyOrEmpty(child, group); key != "" {
			return key
		}
	}
	return ""
}

func admissionProviderKeys(node routepolicy.ExecutionNode, provider string) []string {
	var keys []string
	var walk func(routepolicy.ExecutionNode)
	walk = func(n routepolicy.ExecutionNode) {
		if n.Kind == "provider" && n.Card.Provider == provider {
			keys = append(keys, n.Key)
		}
		for _, child := range n.Children {
			walk(child)
		}
	}
	walk(node)
	return keys
}

func equalAdmissionPath(a, b *store.AllocationPath) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	if len(a.Source) != len(b.Source) || len(a.Nodes) != len(b.Nodes) {
		return false
	}
	for i := range a.Source {
		if a.Source[i] != b.Source[i] {
			return false
		}
	}
	for i := range a.Nodes {
		if a.Nodes[i] != b.Nodes[i] {
			return false
		}
	}
	return true
}

func committedWaitSelection(t *testing.T, h *admissionHarness, endpoint, hash string) *RequestSelection {
	t.Helper()
	a := h.prepare(t, endpoint, hash)
	pick, ticket := admissionPick(t, h.r, a)
	sel, _, err := h.r.CommitAllocation(context.Background(), a, pick)
	finishTicket(t, ticket)
	if err != nil || sel == nil {
		t.Fatalf("commit wait selection: sel=%v err=%v", sel, err)
	}
	t.Cleanup(func() { h.r.End(sel, h.now, nil, false) })
	return sel
}

func publishAdmissionTargetChange(t *testing.T, h *admissionHarness, provider, baseURL string) {
	t.Helper()
	in := admissionGraphInput(nil)
	for i := range in.Providers {
		if in.Providers[i].ID == provider {
			in.Providers[i].BaseURL = baseURL
		}
	}
	g, err := configured.CompileGraph(in)
	if err != nil {
		t.Fatal(err)
	}
	view, err := configured.NewView(g, nil, strings.Repeat("e", 64))
	if err != nil {
		t.Fatal(err)
	}
	h.r.runtime.MutationMu.Lock()
	h.r.runtime.DecisionRW.Lock()
	h.r.runtime.publishCandidateLocked(view)
	h.r.runtime.DecisionRW.Unlock()
	h.r.runtime.MutationMu.Unlock()
}

func requireWaitAuthorityConflict(t *testing.T, err error) {
	t.Helper()
	var se *Error
	if !errors.As(err, &se) || se.Code != CodeConfigConflict {
		t.Fatalf("wait authority error = %v, want %s", err, CodeConfigConflict)
	}
}

// TestAllocationWaitAuthorityCurrentSelection covers the selection half of the
// memory-only T21 guard: current/cosmetic publications stay valid, while a
// stale head, closed facts, a replaced live owner or a changed actual target
// must end the wait before a ticket can become a send.
func TestAllocationWaitAuthorityCurrentSelection(t *testing.T) {
	t.Run("current and cosmetic publication stay valid", func(t *testing.T) {
		h := newAdmissionHarness(t, nil)
		sel := committedWaitSelection(t, h, "slotep", strings.Repeat("1", 64))
		if err := h.r.AllocationWaitAuthorityCurrent(nil, sel); err != nil {
			t.Fatalf("current selection rejected: %v", err)
		}
		view := h.r.AllocationPublication()
		h.r.storeAllocationPublication(AllocationPublicationReady, "cosmetic-disk-revision", view.Epochs)
		if err := h.r.AllocationWaitAuthorityCurrent(nil, sel); err != nil {
			t.Fatalf("cosmetic republication rejected: %v", err)
		}
	})

	t.Run("stale head sequence", func(t *testing.T) {
		h := newAdmissionHarness(t, nil)
		sel := committedWaitSelection(t, h, "slotep", strings.Repeat("2", 64))
		sel.Seq++
		requireWaitAuthorityConflict(t, h.r.AllocationWaitAuthorityCurrent(nil, sel))
	})

	t.Run("terminal pending", func(t *testing.T) {
		h := newAdmissionHarness(t, nil)
		sel := committedWaitSelection(t, h, "slotep", strings.Repeat("3", 64))
		sel.state.mu.Lock()
		if sel.state.pending == nil {
			sel.state.pending = map[string]*PendingFinalization{}
		}
		sel.state.pending["guard"] = &PendingFinalization{}
		sel.state.mu.Unlock()
		defer func() {
			sel.state.mu.Lock()
			delete(sel.state.pending, "guard")
			sel.state.mu.Unlock()
		}()
		requireWaitAuthorityConflict(t, h.r.AllocationWaitAuthorityCurrent(nil, sel))
	})

	t.Run("live owner reference changed", func(t *testing.T) {
		h := newAdmissionHarness(t, nil)
		sel := committedWaitSelection(t, h, "slotep", strings.Repeat("4", 64))
		facts := sel.AllocationFacts()
		facts.mu.Lock()
		original := facts.stateRef
		facts.stateRef = &turnState{}
		facts.mu.Unlock()
		defer func() {
			facts.mu.Lock()
			facts.stateRef = original
			facts.mu.Unlock()
		}()
		requireWaitAuthorityConflict(t, h.r.AllocationWaitAuthorityCurrent(nil, sel))
	})

	t.Run("changed actual target", func(t *testing.T) {
		h := newAdmissionHarness(t, nil)
		sel := committedWaitSelection(t, h, "slotep", strings.Repeat("5", 64))
		publishAdmissionTargetChange(t, h, sel.Route.ProviderID, "https://changed-a.example.invalid/v1")
		requireWaitAuthorityConflict(t, h.r.AllocationWaitAuthorityCurrent(nil, sel))
	})
}

// TestAllocationWaitAuthorityCurrentAdmission covers the initial admission
// half: a not-yet-committed reservation is valid without inventing a success
// sequence, while endpoint replacement, session finalization and a changed
// frozen start target reject the wait.
func TestAllocationWaitAuthorityCurrentAdmission(t *testing.T) {
	t.Run("new reservation without selection stays valid", func(t *testing.T) {
		h := newAdmissionHarness(t, nil)
		a := h.prepare(t, "slotep", strings.Repeat("6", 64))
		defer func() { _ = h.r.EndAllocationAdmission(context.Background(), a, "config_changed") }()
		if err := h.r.AllocationWaitAuthorityCurrent(a, nil); err != nil {
			t.Fatalf("new admission rejected: %v", err)
		}
	})

	t.Run("session finalization pending", func(t *testing.T) {
		h := newAdmissionHarness(t, nil)
		a := h.prepare(t, "slotep", strings.Repeat("7", 64))
		defer func() { _ = h.r.EndAllocationAdmission(context.Background(), a, "config_changed") }()
		a.preparedState.mu.Lock()
		if a.preparedState.pending == nil {
			a.preparedState.pending = map[string]*PendingFinalization{}
		}
		a.preparedState.pending["guard"] = &PendingFinalization{}
		a.preparedState.mu.Unlock()
		defer func() {
			a.preparedState.mu.Lock()
			delete(a.preparedState.pending, "guard")
			a.preparedState.mu.Unlock()
		}()
		requireWaitAuthorityConflict(t, h.r.AllocationWaitAuthorityCurrent(a, nil))
	})

	t.Run("endpoint replaced", func(t *testing.T) {
		h := newAdmissionHarness(t, nil)
		a := h.prepare(t, "slotep", strings.Repeat("8", 64))
		defer func() { _ = h.r.EndAllocationAdmission(context.Background(), a, "config_changed") }()
		h.r.runtime.DecisionRW.Lock()
		original := h.r.selections["slotep"]
		h.r.selections["slotep"] = &selectionCell{}
		h.r.runtime.DecisionRW.Unlock()
		defer func() {
			h.r.runtime.DecisionRW.Lock()
			h.r.selections["slotep"] = original
			h.r.runtime.DecisionRW.Unlock()
		}()
		requireWaitAuthorityConflict(t, h.r.AllocationWaitAuthorityCurrent(a, nil))
	})

	t.Run("changed start target", func(t *testing.T) {
		h := newAdmissionHarness(t, nil)
		a := h.prepare(t, "alpha", strings.Repeat("9", 64))
		defer func() { _ = h.r.EndAllocationAdmission(context.Background(), a, "config_changed") }()
		current, ok := h.r.CurrentSelection("alpha")
		if !ok {
			t.Fatal("no current selection for the frozen start target")
		}
		publishAdmissionTargetChange(t, h, current.ProviderID, "https://changed-start.example.invalid/v1")
		requireWaitAuthorityConflict(t, h.r.AllocationWaitAuthorityCurrent(a, nil))
	})
}
