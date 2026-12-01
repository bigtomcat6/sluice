package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"sluice/internal/capacity"
	"sluice/internal/control"
	"sluice/internal/credentials"
	"sluice/internal/routepolicy"
	"sluice/internal/session"
	"sluice/internal/store"
	"sluice/internal/targetgroup"
)

func allocationObservationSession(t *testing.T, snapshot control.Snapshot, hash string) control.RoutingSession {
	t.Helper()
	for _, row := range snapshot.Sessions {
		if row.SessionHash == hash {
			return row
		}
	}
	t.Fatalf("session %s missing from snapshot", hash)
	return control.RoutingSession{}
}

func allocationObservationRequest(t *testing.T, snapshot control.Snapshot, id string) control.RoutingRequest {
	t.Helper()
	for _, row := range snapshot.RecentRequests {
		if row.RequestID == id {
			return row
		}
	}
	t.Fatalf("request %s missing from snapshot", id)
	return control.RoutingRequest{}
}

func allocationObservationWait(t *testing.T, record *control.AllocationObservation, kind string) *control.AllocationWaitWire {
	t.Helper()
	if record == nil {
		t.Fatal("allocation observation missing")
	}
	for i := range record.Waits {
		if record.Waits[i].Kind == kind {
			return &record.Waits[i]
		}
	}
	return nil
}

func allocationObservationAttemptMembers(t *testing.T, observation *control.AllocationObservation) []string {
	t.Helper()
	if observation == nil {
		t.Fatal("allocation observation missing")
	}
	out := []string{}
	for _, attempt := range observation.Attempts {
		if attempt.Path == nil || len(attempt.Path.Nodes) == 0 {
			out = append(out, "")
			continue
		}
		out = append(out, attempt.Path.Nodes[0].Member.ID)
	}
	return out
}

func allocationObservationDurableBound(t *testing.T, f *allocationAppFixture, sessionID string) (store.AllocationRecord, string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		record, id, ok := f.allocationRecord(sessionID)
		if ok && record.State == "bound" && record.Path != nil {
			return record, id
		}
		time.Sleep(2 * time.Millisecond)
	}
	record, id, ok := f.allocationRecord(sessionID)
	t.Fatalf("allocation did not reach durable bound: %+v id=%s ok=%v", record, id, ok)
	return store.AllocationRecord{}, ""
}

// TestAllocationRuntimeObservationStates drives the real dispatcher through a
// bound capacity wait, an eligible 429 resend and a committed terminal whose
// first metadata write is rejected by SQLite. The control snapshot must expose
// the live waiting/finalize_pending facts; after the durable retry succeeds,
// history must read the same confirmed member, both wait kinds and both
// per-attempt paths without any manual RecordAllocation fixture.
func TestAllocationRuntimeObservationStates(t *testing.T) {
	f := newAllocationAppFixture(t, allocationAppDocument([]routepolicy.Card{{Group: "pool"}}, allocationSequentialAB(), 2), time.Second, allocationRealClock)
	f.limitConcurrency("a", 1)
	f.seedBinding("states", "pool", "provider", "a")
	occupant := f.occupy("other", "a", 1)
	released := false
	defer func() {
		if !released {
			occupant.Finish(capacity.Finish{})
		}
	}()

	var aCalls atomic.Int32
	f.transport.set(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "a.invalid" && aCalls.Add(1) == 1 {
			return allocation429Response("1", ""), nil
		}
		return hotResponse(http.StatusOK, hotOK), nil
	})
	const trigger = `CREATE TRIGGER t26_fail_finalize BEFORE UPDATE OF finalization_hash ON request_records BEGIN SELECT RAISE(ABORT,'t26'); END`
	if _, err := f.db.Exec(trigger); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = f.db.Exec(`DROP TRIGGER IF EXISTS t26_fail_finalize`) })

	done := f.dispatchAsync(context.Background(), "states")
	f.waitCapacityWaiter()
	capacityLive := f.waitAllocationLiveState("states", "waiting_capacity")
	if capacityLive.AllocationRequestID == "" || capacityLive.Allocation.Path != nil || len(capacityLive.Allocation.Attempts) != 0 {
		t.Fatalf("open capacity wait facts = %+v", capacityLive.Allocation)
	}
	// Keep the interval measurable without extending the request deadline.
	time.Sleep(20 * time.Millisecond)
	occupant.Finish(capacity.Finish{})
	released = true

	waiting429 := f.waitAllocationLiveState("states", "waiting_429")
	if waiting429.AllocationRequestID == "" || waiting429.Allocation.Path == nil || len(waiting429.Allocation.Attempts) != 1 ||
		waiting429.Allocation.Attempts[0].Scope != "allocation" || waiting429.Allocation.Attempts[0].Path == nil {
		t.Fatalf("open 429 wait facts = %+v", waiting429.Allocation)
	}
	if allocationWaitTotal(*waiting429.Allocation, "capacity") <= 0 || allocationWaitTotal(*waiting429.Allocation, "upstream_429") != 0 {
		t.Fatalf("capacity/429 intervals mixed before settlement: %+v", waiting429.Allocation.Waits)
	}

	res := <-done
	if res.err != nil || res.w.Code != http.StatusOK {
		t.Fatalf("states dispatch: status=%d err=%v hosts=%v", res.w.Code, res.err, f.transport.hosts)
	}
	pending := f.waitAllocationLiveState("states", "finalize_pending")
	if pending.Allocation.Path == nil || len(pending.Allocation.Attempts) != 2 {
		t.Fatalf("pending facts = %+v", pending.Allocation)
	}
	if allocationWaitTotal(*pending.Allocation, "capacity") <= 0 || allocationWaitTotal(*pending.Allocation, "upstream_429") <= 0 {
		t.Fatalf("pending wait facts = %+v", pending.Allocation.Waits)
	}

	f.producer.generate(context.Background())
	snapshot, err := f.producer.Latest(context.Background())
	if err != nil || snapshot.DataState != control.DataStateReady {
		t.Fatalf("snapshot pending read: %+v %v", snapshot.DataState, err)
	}
	requestID := f.requestRow("states").RequestID
	session := allocationObservationSession(t, snapshot, f.sessionHash("states"))
	if session.Allocation == nil || session.Allocation.State != "finalize_pending" || session.Allocation.Path == nil {
		t.Fatalf("session pending observation = %+v", session.Allocation)
	}
	recent := allocationObservationRequest(t, snapshot, requestID)
	if recent.Allocation == nil || recent.Allocation.State != "finalize_pending" || recent.Allocation.Path == nil {
		t.Fatalf("request pending observation = %+v", recent.Allocation)
	}
	if got := allocationObservationAttemptMembers(t, recent.Allocation); len(got) != 2 || got[0] != "a" || got[1] != "a" {
		t.Fatalf("pending attempt paths = %v", got)
	}
	if wait := allocationObservationWait(t, recent.Allocation, "capacity"); wait == nil || wait.ElapsedMS == nil {
		t.Fatalf("pending capacity wait = %+v", wait)
	}
	if wait := allocationObservationWait(t, recent.Allocation, "upstream_429"); wait == nil || wait.ElapsedMS == nil || *wait.ElapsedMS == "0" {
		t.Fatalf("pending 429 wait = %+v", wait)
	}
	if recent.Allocation.Revision == "0" || recent.Allocation.Generation == "0" || recent.Allocation.Generation != recent.SelectionGeneration {
		t.Fatalf("pending revision/generation = %+v request generation %s", recent.Allocation, recent.SelectionGeneration)
	}
	if len(snapshot.Selections) != 1 || snapshot.Selections[0].Allocation == nil || snapshot.Selections[0].Routing != nil {
		t.Fatalf("selection branch changed with request observation: %+v", snapshot.Selections)
	}

	raw, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := control.DecodeSnapshot(raw, control.CoreBuild{Version: Version, Commit: Commit})
	if err != nil {
		t.Fatalf("strict snapshot decoder rejected allocation observations: %v", err)
	}
	decodedSession := allocationObservationSession(t, decoded, f.sessionHash("states"))
	if decodedSession.Allocation == nil || decodedSession.Allocation.State != "finalize_pending" ||
		len(decodedSession.Allocation.Attempts) != 2 || decodedSession.Allocation.Path == nil {
		t.Fatalf("decoder lost session observation: %+v", decodedSession.Allocation)
	}
	decodedRequest := allocationObservationRequest(t, decoded, requestID)
	if decodedRequest.Allocation == nil || decodedRequest.Allocation.State != "finalize_pending" ||
		len(decodedRequest.Allocation.Waits) != 2 || decodedRequest.Allocation.Path == nil {
		t.Fatalf("decoder lost request observation: %+v", decodedRequest.Allocation)
	}

	if _, err := f.db.Exec(`DROP TRIGGER IF EXISTS t26_fail_finalize`); err != nil {
		t.Fatal(err)
	}
	waitCompletionIdle(t, f.d.queue)
	record, id := allocationObservationDurableBound(t, f, "states")
	if id != requestID || len(record.Attempts) != 2 || record.Path == nil {
		t.Fatalf("confirmed durable record = %+v", record)
	}
	if got := allocationObservationAttemptMembers(t, allocationObservationFromRecord(&record, 1)); len(got) != 2 || got[0] != "a" || got[1] != "a" {
		t.Fatalf("confirmed attempt paths = %v", got)
	}
	if allocationWaitTotal(record, "capacity") <= 0 || allocationWaitTotal(record, "upstream_429") <= 0 {
		t.Fatalf("confirmed waits = %+v", record.Waits)
	}
	historyAPI, err := historyForControl(f.st, "t26", time.Now)
	if err != nil {
		t.Fatal(err)
	}
	detail, err := historyAPI.Detail(context.Background(), requestID)
	if err != nil {
		t.Fatal(err)
	}
	if detail.Request.Allocation == nil || detail.Request.Allocation.State != "bound" || detail.Request.Allocation.Path == nil ||
		len(detail.Request.Allocation.Attempts) != 2 || len(detail.Request.Allocation.Waits) != 2 {
		t.Fatalf("history confirmed observation = %+v", detail.Request.Allocation)
	}
	if detail.Request.Allocation.Revision != strconv.FormatInt(record.Sequence, 10) {
		t.Fatalf("history revision = %s, record sequence %d", detail.Request.Allocation.Revision, record.Sequence)
	}
	page, err := historyAPI.Query(context.Background(), control.HistoryQuery{Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, item := range page.Items {
		if item.RequestID == requestID {
			found = item.Allocation != nil && item.Allocation.State == "bound"
			break
		}
	}
	if !found {
		t.Fatal("history page lost the confirmed allocation observation")
	}
	f.producer.generate(context.Background())
	confirmedSnapshot, err := f.producer.Latest(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	confirmedSession := allocationObservationSession(t, confirmedSnapshot, f.sessionHash("states"))
	if confirmedSession.Allocation == nil || confirmedSession.Allocation.State != "bound" || confirmedSession.Allocation.Path == nil {
		t.Fatalf("session did not confirm after the durable retry: %+v", confirmedSession.Allocation)
	}
	confirmedRequest := allocationObservationRequest(t, confirmedSnapshot, requestID)
	if confirmedRequest.Allocation == nil || confirmedRequest.Allocation.State != "bound" ||
		confirmedRequest.Allocation.Revision != detail.Request.Allocation.Revision {
		t.Fatalf("request did not confirm after the durable retry: %+v", confirmedRequest.Allocation)
	}

	t.Run("confirmed path waits for the success barrier", func(t *testing.T) {
		f := newAllocationAppFixture(t, allocationAppDocument([]routepolicy.Card{{Group: "pool"}}, allocationSequentialAB(), 2), time.Second)
		f.transport.set(func(r *http.Request) (*http.Response, error) {
			if r.URL.Host == "a.invalid" {
				return hotResponse(http.StatusServiceUnavailable, `{}`), nil
			}
			return hotResponse(http.StatusOK, hotOK), nil
		})
		const trigger = `CREATE TRIGGER t26_barrier_fail BEFORE UPDATE OF finalization_hash ON request_records BEGIN SELECT RAISE(ABORT,'t26'); END`
		if _, err := f.db.Exec(trigger); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _, _ = f.db.Exec(`DROP TRIGGER IF EXISTS t26_barrier_fail`) })
		w, err := f.dispatch("barrier")
		if err != nil || w.Code != http.StatusOK {
			t.Fatalf("barrier dispatch: status=%d err=%v hosts=%v", w.Code, err, f.transport.hosts)
		}
		pending := f.waitAllocationLiveState("barrier", "finalize_pending")
		if pending.Allocation.Path == nil || len(pending.Allocation.Path.Nodes) != 1 || pending.Allocation.Path.Nodes[0].Member.ID != "a" {
			t.Fatalf("pending published a proposed member as confirmed: %+v", pending.Allocation)
		}
		if got := allocationObservationAttemptMembers(t, allocationObservationFromRecord(pending.Allocation, 1)); len(got) != 2 || got[0] != "a" || got[1] != "b" {
			t.Fatalf("pending attempt paths = %v", got)
		}
		if _, err := f.db.Exec(`DROP TRIGGER IF EXISTS t26_barrier_fail`); err != nil {
			t.Fatal(err)
		}
		waitCompletionIdle(t, f.d.queue)
		record, _ := allocationObservationDurableBound(t, f, "barrier")
		if record.Path == nil || record.Path.Nodes[0].Member.ID != "b" {
			t.Fatalf("confirmed member after success barrier = %+v", record.Path)
		}
	})
}

// TestAllocationHistoryAndSnapshotBounds keeps the projection additive and
// bounded: four same-provider attempts keep their order, a genuine zero wait is
// distinct from an absent bucket, invalid/unknown evidence stays absent instead
// of becoming an invalid wire value, and legacy rows keep no allocation field.
// TestAllocationColdWaitingVisibleWithoutRows is the primary F2 review case:
// a real dispatcher blocked on full local capacity for a cold session has no
// durable session, request, attempt or binding row, yet its frozen identity,
// public model and receipt are visible in the snapshot wait collection. Counts
// do not grow and no provider/upstream model/TTL/activity/usage fake is added.
func TestAllocationColdWaitingVisibleWithoutRows(t *testing.T) {
	f := newAllocationAppFixture(t, allocationAppDocument([]routepolicy.Card{{Group: "pool"}}, allocationSequentialAB(), 2), 500*time.Millisecond)
	f.producer.graceNow = f.clock.now
	f.limitConcurrency("a", 1)
	f.limitConcurrency("b", 1)
	occupantA := f.occupy("other-a", "a", 1)
	occupantB := f.occupy("other-b", "b", 1)
	released := false
	defer func() {
		if !released {
			occupantA.Finish(capacity.Finish{})
			occupantB.Finish(capacity.Finish{})
		}
	}()

	f.transport.set(func(*http.Request) (*http.Response, error) {
		return hotResponse(http.StatusOK, hotOK), nil
	})
	done := f.dispatchAsync(context.Background(), "cold")
	f.waitCapacityWaiter()
	live, ok := f.allocationWaitLive("cold")
	if !ok || !live.AllocationPreAdmission || live.AllocationModel != "m1" || live.AllocationGeneration < 1 ||
		live.AllocationReceivedAt.IsZero() {
		t.Fatalf("cold live metadata = %+v", live)
	}

	f.producer.generate(context.Background())
	snapshot, err := f.producer.Latest(context.Background())
	if err != nil || snapshot.DataState != control.DataStateReady {
		t.Fatalf("cold snapshot = %s, %v", snapshot.DataState, err)
	}
	if snapshot.AllocationWaiting == nil {
		t.Fatal("cold capacity wait was omitted from an available allocation snapshot")
	}
	if len(snapshot.AllocationWaiting.Items) != 1 {
		t.Fatalf("cold waiting items = %+v", snapshot.AllocationWaiting)
	}
	item := snapshot.AllocationWaiting.Items[0]
	hash := f.sessionHash("cold")
	if item.RequestID != live.AllocationRequestID || item.SessionHash != hash || item.Endpoint != "build" ||
		item.Model != "m1" || item.ReceivedAt != live.AllocationReceivedAt.UTC().Format(time.RFC3339Nano) {
		t.Fatalf("cold waiting identity = %+v", item)
	}
	if item.Allocation.State != "waiting_capacity" || item.Allocation.Scope != "allocation" ||
		item.Allocation.Path != nil || len(item.Allocation.Attempts) != 0 ||
		item.Allocation.Generation != strconv.FormatInt(live.AllocationGeneration, 10) ||
		item.Allocation.Revision != strconv.FormatInt(live.Allocation.Sequence, 10) {
		t.Fatalf("cold waiting allocation = %+v", item.Allocation)
	}
	if snapshot.AllocationWaiting.Truncated {
		t.Fatal("single cold wait was reported truncated")
	}
	var sessions, requests int64
	if err := f.db.QueryRow(`SELECT (SELECT COUNT(*) FROM session_bindings), (SELECT COUNT(*) FROM request_records)`).Scan(&sessions, &requests); err != nil {
		t.Fatal(err)
	}
	if sessions != 0 || requests != 0 {
		t.Fatalf("cold wait created durable rows: sessions=%d requests=%d", sessions, requests)
	}
	if snapshot.Counts.SessionsTotal == nil || *snapshot.Counts.SessionsTotal != 0 ||
		snapshot.Counts.RequestsRetainedTotal == nil || *snapshot.Counts.RequestsRetainedTotal != 0 ||
		len(snapshot.Sessions) != 0 || len(snapshot.RecentRequests) != 0 {
		t.Fatalf("cold wait entered existing counts/rows: %+v", snapshot.Counts)
	}
	raw, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), `"upstream_model":""`) || strings.Contains(string(raw), `"activity`) {
		t.Fatalf("cold wait invented request/provider fields: %s", raw)
	}
	if _, err := control.DecodeSnapshot(raw, control.CoreBuild{Version: Version, Commit: Commit}); err != nil {
		t.Fatalf("strict decoder rejected a cold waiting snapshot: %v", err)
	}

	occupantA.Finish(capacity.Finish{})
	occupantB.Finish(capacity.Finish{})
	released = true
	res := <-done
	if res.err != nil || res.w.Code != http.StatusOK {
		t.Fatalf("cold dispatch after release: status=%d err=%v hosts=%v", res.w.Code, res.err, f.transport.hosts)
	}
	waitCompletionIdle(t, f.d.queue)
	// The admitted request must not reappear as a waiter during read grace.
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if err := f.producer.generateRoutingSnapshot(canceled, f.clock.now()); !errors.Is(err, context.Canceled) {
		t.Fatalf("failed snapshot read cause = %v", err)
	}
	grace, err := f.producer.Latest(context.Background())
	if err != nil || grace.DataState != control.DataStateReady || grace.AllocationWaiting != nil {
		t.Fatalf("grace snapshot = %s, %v; want ready without stale wait, got %+v", grace.DataState, err, grace.AllocationWaiting)
	}

	f.producer.generate(context.Background())
	after, err := f.producer.Latest(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if after.AllocationWaiting == nil || len(after.AllocationWaiting.Items) != 0 {
		t.Fatalf("cold wait survived its handoff: %+v", after.AllocationWaiting)
	}
	row := f.requestRow("cold")
	if afterSession := allocationObservationSession(t, after, hash); afterSession.Allocation == nil || afterSession.Allocation.Path == nil {
		t.Fatalf("handoff did not lead to the durable projection: %+v", afterSession)
	}
	request := allocationObservationRequest(t, after, row.RequestID)
	if request.Allocation == nil || request.Allocation.State != "bound" || request.Allocation.Path == nil ||
		request.Allocation.Generation != strconv.FormatInt(row.SelectionGeneration, 10) {
		t.Fatalf("handoff request observation = %+v, generation %d", request.Allocation, row.SelectionGeneration)
	}
}

// A granted cold request remains a valid pre-owner while credentials are read,
// but is no longer a capacity waiter. It must not hide another cold waiter or
// turn a known-empty collection into unavailable before the durable handoff.
func TestAllocationColdWaitingTransitionKeepsOtherWait(t *testing.T) {
	credentialsEntered := make(chan struct{}, 2)
	upstreamEntered := make(chan struct{}, 2)
	releaseCredentials, releaseUpstream := make(chan struct{}), make(chan struct{})
	var credentialsOnce, upstreamOnce sync.Once
	openCredentials := func() { credentialsOnce.Do(func() { close(releaseCredentials) }) }
	openUpstream := func() { upstreamOnce.Do(func() { close(releaseUpstream) }) }
	var blockCredentials atomic.Bool
	var sends atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sends.Add(1)
		upstreamEntered <- struct{}{}
		select {
		case <-releaseUpstream:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(hotOK))
		case <-r.Context().Done():
		}
	}))
	defer upstream.Close()
	doc := allocationAppDocument([]routepolicy.Card{{Group: "pool"}}, allocationSequentialAB(), 2)
	for i := range doc.Providers {
		doc.Providers[i].BaseURL = upstream.URL + "/v1"
	}
	f := newAllocationAppFixture(t, doc, 5*time.Second, func(s *seams) {
		s.roundTrip = http.DefaultTransport
		s.resolveCredential = func(ctx context.Context, ref credentials.Ref) (string, error) {
			if blockCredentials.Load() {
				select {
				case credentialsEntered <- struct{}{}:
				default:
				}
				select {
				case <-releaseCredentials:
				case <-ctx.Done():
					return "", ctx.Err()
				}
			}
			return credentials.Resolve(ctx, ref)
		}
	})
	f.limitConcurrency("a", 1)
	f.limitConcurrency("b", 1)
	a, b := f.occupy("occupant-a", "a", 1), f.occupy("occupant-b", "b", 1)
	defer a.Finish(capacity.Finish{})
	defer b.Finish(capacity.Finish{})
	ctx, cancel := context.WithCancel(context.Background())
	done1, done2 := f.dispatchAsync(ctx, "transition-a"), f.dispatchAsync(ctx, "transition-b")
	defer func() {
		cancel()
		openCredentials()
		openUpstream()
		for _, done := range []<-chan allocationDispatchResult{done1, done2} {
			if done != nil {
				select {
				case <-done:
				case <-time.After(3 * time.Second):
					t.Error("transition dispatcher did not stop")
				}
			}
		}
	}()
	waitSignal := func(ch <-chan struct{}) {
		t.Helper()
		select {
		case <-ch:
		case <-time.After(3 * time.Second):
			t.Fatal("transition barrier was not reached")
		}
	}
	snapshotAt := func(stage string, count int) control.Snapshot {
		t.Helper()
		f.producer.generate(context.Background())
		snapshot, err := f.producer.Latest(context.Background())
		if err != nil || snapshot.DataState != control.DataStateReady {
			t.Fatalf("%s snapshot: state=%s err=%v", stage, snapshot.DataState, err)
		}
		if snapshot.AllocationWaiting == nil || len(snapshot.AllocationWaiting.Items) != count || snapshot.AllocationWaiting.Truncated {
			t.Fatalf("%s waiting collection = %+v, want %d", stage, snapshot.AllocationWaiting, count)
		}
		raw, err := json.Marshal(snapshot)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := control.DecodeSnapshot(raw, control.CoreBuild{Version: Version, Commit: Commit}); err != nil {
			t.Fatalf("%s strict snapshot decode: %v", stage, err)
		}
		t.Logf("T26_TRANSITION_SNAPSHOT %s %s", stage, raw)
		return snapshot
	}
	live1 := f.waitAllocationLiveState("transition-a", "waiting_capacity")
	live2 := f.waitAllocationLiveState("transition-b", "waiting_capacity")
	initial := snapshotAt("both-waiting", 2)
	for _, live := range []session.RuntimeObservation{live1, live2} {
		found := false
		for _, item := range initial.AllocationWaiting.Items {
			if item.RequestID == live.AllocationRequestID {
				found = item.SessionHash == live.SessionHMAC && item.Endpoint == "build" && item.Model == "m1" &&
					item.ReceivedAt == allocationInstant(live.AllocationReceivedAt) &&
					item.Allocation.Generation == strconv.FormatInt(live.AllocationGeneration, 10)
			}
		}
		if !found {
			t.Fatalf("frozen wait identity missing: %+v", live)
		}
	}
	blockCredentials.Store(true)
	a.Finish(capacity.Finish{})
	waitSignal(credentialsEntered)
	var remaining session.RuntimeObservation
	for _, id := range []string{"transition-a", "transition-b"} {
		live, ok := f.allocationWaitLive(id)
		if !ok || !live.AllocationPreAdmission || live.Allocation.Path != nil || len(live.Allocation.Attempts) != 0 {
			t.Fatalf("invalid transition pre-owner: %+v", live)
		}
		switch live.Allocation.State {
		case "waiting_capacity":
			remaining = live
		case "unassigned":
		default:
			t.Fatalf("unexpected transition state: %s", live.Allocation.State)
		}
	}
	if remaining.AllocationRequestID == "" {
		t.Fatal("no remaining capacity waiter")
	}
	one := snapshotAt("one-granted", 1)
	item := one.AllocationWaiting.Items[0]
	if item.RequestID != remaining.AllocationRequestID || item.SessionHash != remaining.SessionHMAC ||
		item.ReceivedAt != allocationInstant(remaining.AllocationReceivedAt) || item.Endpoint != "build" || item.Model != "m1" ||
		item.Allocation.Generation != strconv.FormatInt(remaining.AllocationGeneration, 10) ||
		item.Allocation.Revision != strconv.FormatInt(remaining.Allocation.Sequence, 10) {
		t.Fatalf("remaining wait was replaced: %+v", item)
	}
	b.Finish(capacity.Finish{})
	waitSignal(credentialsEntered)
	for _, id := range []string{"transition-a", "transition-b"} {
		f.waitAllocationLiveState(id, "unassigned")
	}
	empty := snapshotAt("both-granted", 0)
	if empty.Counts.SessionsTotal == nil || *empty.Counts.SessionsTotal != 0 ||
		empty.Counts.RequestsRetainedTotal == nil || *empty.Counts.RequestsRetainedTotal != 0 ||
		len(empty.Sessions) != 0 || len(empty.RecentRequests) != 0 {
		t.Fatalf("pre-owner transitions changed durable counts: %+v", empty.Counts)
	}
	var rows int
	if err := f.db.QueryRow(`SELECT (SELECT COUNT(*) FROM session_bindings) + (SELECT COUNT(*) FROM request_records) + (SELECT COUNT(*) FROM allocation_bindings)`).Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("pre-owner transitions created rows: %d, %v", rows, err)
	}
	openCredentials()
	waitSignal(upstreamEntered)
	waitSignal(upstreamEntered)
	committed := snapshotAt("committed", 0)
	for _, live := range []session.RuntimeObservation{live1, live2} {
		request := allocationObservationRequest(t, committed, live.AllocationRequestID)
		if request.Allocation == nil || request.Allocation.Path == nil || len(request.Allocation.Attempts) != 1 ||
			request.Allocation.Generation != strconv.FormatInt(live.AllocationGeneration, 10) {
			t.Fatalf("same-id durable handoff missing: %+v", request)
		}
	}
	if len(committed.RecentRequests) != 2 || len(committed.Sessions) != 2 ||
		*committed.Counts.RequestsRetainedTotal != 2 || *committed.Counts.SessionsTotal != 2 {
		t.Fatalf("handoff duplicated requests or mixed wait counts: %+v", committed.Counts)
	}
	openUpstream()
	for _, done := range []<-chan allocationDispatchResult{done1, done2} {
		result := <-done
		if result.err != nil || result.w.Code != http.StatusOK {
			t.Errorf("transition dispatch: status=%d err=%v", result.w.Code, result.err)
		}
	}
	done1, done2 = nil, nil
	waitCompletionIdle(t, f.d.queue)
	snapshotAt("completed", 0)
	if sends.Load() != 2 {
		t.Fatalf("transition made %d upstream sends, want 2", sends.Load())
	}
}

// TestAllocationObservationGenerationIsTheRequest is the F3 review case: an
// older request keeps its own frozen admission generation after a later pin
// moves the endpoint to a newer selection generation. Neither the session row
// nor the request row may borrow the current selection/pin generation.
func TestAllocationObservationGenerationIsTheRequest(t *testing.T) {
	f := newAllocationAppFixture(t, allocationAppDocument([]routepolicy.Card{{Group: "pool"}}, allocationSequentialAB(), 2), time.Second)
	f.transport.set(func(*http.Request) (*http.Response, error) { return hotResponse(http.StatusOK, hotOK), nil })
	w, err := f.dispatch("gen")
	if err != nil || w.Code != http.StatusOK {
		t.Fatalf("generation dispatch: status=%d err=%v hosts=%v", w.Code, err, f.transport.hosts)
	}
	waitCompletionIdle(t, f.d.queue)
	record, id := allocationObservationDurableBound(t, f, "gen")
	if id == "" || record.State != "bound" {
		t.Fatalf("durable record = %+v", record)
	}
	row := f.requestRow("gen")
	if row.SelectionGeneration < 1 {
		t.Fatalf("request generation = %d", row.SelectionGeneration)
	}

	// A later pin advances the endpoint selection. The finished request did not
	// change owner generation, so its projection must stay at its own value.
	if _, err := f.d.router.Pin(context.Background(), "build", "b", ""); err != nil {
		t.Fatalf("later pin: %v", err)
	}
	f.producer.generate(context.Background())
	snapshot, err := f.producer.Latest(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	selectionGeneration := ""
	for _, selection := range snapshot.Selections {
		if selection.Endpoint == "build" {
			selectionGeneration = selection.Generation
		}
	}
	if generation, _ := strconv.ParseInt(selectionGeneration, 10, 64); generation <= row.SelectionGeneration {
		t.Fatalf("later pin did not advance the selection generation: %s", selectionGeneration)
	}

	want := strconv.FormatInt(row.SelectionGeneration, 10)
	session := allocationObservationSession(t, snapshot, f.sessionHash("gen"))
	if session.Allocation == nil || session.Allocation.Generation != want {
		t.Fatalf("session generation = %+v, want %s", session.Allocation, want)
	}
	request := allocationObservationRequest(t, snapshot, id)
	if request.Allocation == nil || request.Allocation.Generation != want || request.SelectionGeneration != want {
		t.Fatalf("request generation = %+v/%s, want %s", request.Allocation, request.SelectionGeneration, want)
	}
	historyAPI, err := historyForControl(f.st, "gen", time.Now)
	if err != nil {
		t.Fatal(err)
	}
	detail, err := historyAPI.Detail(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if detail.Request.Allocation == nil || detail.Request.Allocation.Generation != want {
		t.Fatalf("history generation = %+v, want %s", detail.Request.Allocation, want)
	}
}

// TestAllocationSnapshotShapeBudgetBeforeTreeExpand is the F1 review case:
// the static shape check must run before any execution-tree expansion. An
// over-bound route reports truncated using only the tree-free pin metadata,
// while a legal small selected branch still projects complete even though an
// inactive sibling branch is far over the bound.
func TestAllocationSnapshotShapeBudgetBeforeTreeExpand(t *testing.T) {
	now := time.Date(2026, 11, 2, 10, 0, 0, 0, time.UTC)
	f := newAllocationAppFixture(t, allocationAppDocument([]routepolicy.Card{{Provider: "a"}}, nil, 2), time.Second, func(s *seams) {
		s.now = func() time.Time { return now }
	})
	doc, err := credentials.ReadRouter(f.path)
	if err != nil {
		t.Fatal(err)
	}
	providers := make([]credentials.RouterProvider, 16)
	leaves := make([]routepolicy.Card, 16)
	for i := range providers {
		id := fmt.Sprintf("p%02d", i)
		providers[i] = allocationPreviewProvider(t, doc, id, nil)
		// putAllocationPreviewConfig pins the link to the "large" public model.
		providers[i].Models = []credentials.RouterProviderModel{{Model: "large", Upstream: "vendor/large"}}
		leaves[i] = routepolicy.Card{Provider: id}
	}
	// Three expansion layers over 16 members each: the frozen tree is far over
	// the 512-node shape bound while the policy stays inside its real limits.
	groups := []routepolicy.Group{{ID: "g0", Kind: routepolicy.KindAllocation, Mode: "balanced", Members: allocationGroupCards("g", 1, 16)}}
	for i := 1; i <= 16; i++ {
		groups = append(groups, routepolicy.Group{ID: fmt.Sprintf("g%d", i), Kind: routepolicy.KindAllocation, Mode: "sequential", Members: allocationGroupCards("h", 1, 16)})
	}
	for i := 1; i <= 16; i++ {
		groups = append(groups, routepolicy.Group{ID: fmt.Sprintf("h%d", i), Kind: routepolicy.KindAllocation, Mode: "balanced", Members: leaves})
	}
	route := []routepolicy.Card{{Group: "g0"}, {Provider: "p00"}}
	doc.Models = []credentials.RouterModel{
		{ID: "large", ContextLimit: 1000, OutputLimit: 200},
		{ID: "small", ContextLimit: 500, OutputLimit: 100},
	}
	putAllocationPreviewConfig(t, f.d, f.runtime, doc, providers, []routepolicy.Schedule{}, groups, route)
	f.d.syncHealthConfig()
	if _, err := f.d.router.Pin(context.Background(), "build", "p00", ""); err != nil {
		t.Fatalf("pin for truncated metadata: %v", err)
	}

	expansions := 0
	f.d.router.BeforeTreeExpand = func() { expansions++ }
	snapshot := f.producer.routingStaticSnapshot(now)
	if expansions != 0 {
		t.Fatalf("over-bound shape expanded the execution tree %d times", expansions)
	}
	if snapshot.Selections[0].Allocation == nil || snapshot.Selections[0].Allocation.State != "truncated" ||
		snapshot.Selections[0].Allocation.Tree != nil {
		t.Fatalf("over-bound selection = %+v", snapshot.Selections[0].Allocation)
	}
	if pin := snapshot.Selections[0].Allocation.Pin; pin == nil || pin.Provider != "p00" {
		t.Fatalf("truncated preview lost the tree-free pin metadata: %+v", snapshot.Selections[0].Allocation.Pin)
	}
	if err := validateRoutingSnapshotMetadata(*f.producer.loaded, f.runtime.Load(), f.producer.configPath, snapshot); err != nil {
		t.Fatalf("truncated snapshot with pin metadata rejected: %v", err)
	}

	// A small legal selected branch must not be truncated just because a
	// sibling branch is over the bound. The rules node keeps only its selected
	// branch, and that branch expands exactly once.
	small := newAllocationAppFixture(t, allocationAppDocument([]routepolicy.Card{{Provider: "a"}}, nil, 2), time.Second, func(s *seams) {
		s.now = func() time.Time { return now }
	})
	doc, err = credentials.ReadRouter(small.path)
	if err != nil {
		t.Fatal(err)
	}
	for i := range providers {
		providers[i] = allocationPreviewProvider(t, doc, fmt.Sprintf("p%02d", i), nil)
		providers[i].Models = []credentials.RouterProviderModel{{Model: "large", Upstream: "vendor/large"}}
	}
	switchGroups := []routepolicy.Group{
		{ID: "switch", Kind: routepolicy.KindRules, Rules: []routepolicy.Rule{{ID: "day", If: "day", Then: routepolicy.Card{Provider: "p00"}}}, Else: &routepolicy.Card{Group: "g0"}},
	}
	switchGroups = append(switchGroups, groups...)
	schedules := []routepolicy.Schedule{{ID: "day", Timezone: "UTC", When: targetgroup.Condition{Time: &targetgroup.TimeCondition{Start: "09:00", End: "18:00"}}}}
	doc.Models = []credentials.RouterModel{
		{ID: "large", ContextLimit: 1000, OutputLimit: 200},
		{ID: "small", ContextLimit: 500, OutputLimit: 100},
	}
	putAllocationPreviewConfig(t, small.d, small.runtime, doc, providers, schedules, switchGroups, []routepolicy.Card{{Group: "switch"}})
	small.d.syncHealthConfig()
	expansions = 0
	small.d.router.BeforeTreeExpand = func() { expansions++ }
	smallSnapshot := small.producer.routingStaticSnapshot(now)
	if expansions == 0 {
		t.Fatal("legal selected branch did not expand its frozen tree")
	}
	if smallSnapshot.Selections[0].Allocation == nil || smallSnapshot.Selections[0].Allocation.State != "complete" ||
		smallSnapshot.Selections[0].Allocation.Tree == nil {
		t.Fatalf("legal selected branch was truncated by an inactive giant branch: %+v", smallSnapshot.Selections[0].Allocation)
	}
	if err := validateRoutingSnapshotMetadata(*small.producer.loaded, small.runtime.Load(), small.producer.configPath, smallSnapshot); err != nil {
		t.Fatalf("complete selected-branch snapshot rejected: %v", err)
	}
}

// TestAllocationColdWaitingBoundsAndPresence pins the collection bounds and
// presence matrix without touching a dispatcher: the projection is pure, so
// synthetic frozen observations are enough to prove 50/51 ordering, real
// truncation, DB de-duplication by request id, exact-4/pure-legacy omission and
// unavailable omission. The strict decoder and snapshot validator reject the
// same malformed shapes.
func TestAllocationColdWaitingBoundsAndPresence(t *testing.T) {
	f := newAllocationAppFixture(t, allocationAppDocument([]routepolicy.Card{{Group: "pool"}}, allocationSequentialAB(), 2), time.Second)
	f.limitConcurrency("a", 1)
	graph := f.runtime.Load().Graph()
	base := time.Date(2026, 11, 2, 10, 0, 0, 0, time.UTC)
	observations := make([]session.RuntimeObservation, 0, 51)
	for i := 0; i < 51; i++ {
		received := base.Add(time.Duration(i) * time.Second)
		observations = append(observations, session.RuntimeObservation{
			SessionHMAC: strings.Repeat("a", 64), EndpointID: "build",
			AllocationRequestID: fmt.Sprintf("%032x", i),
			AllocationModel:     "m1", AllocationReceivedAt: received,
			AllocationGeneration: 2, AllocationPreAdmission: true,
			Allocation: &store.AllocationRecord{
				Version: 1, Sequence: int64(i + 1), Scope: "allocation", State: "waiting_capacity", Reason: "initial",
				Waits: []store.AllocationWait{{Attempt: 1, Kind: "capacity", ElapsedMS: 0}},
			},
		})
	}
	waiting := allocationWaitingProjection(observations, nil, graph)
	if waiting == nil || len(waiting.Items) != allocationWaitingMaxItems || !waiting.Truncated {
		t.Fatalf("51 waits projected as %+v", waiting)
	}
	if waiting.Items[0].RequestID != fmt.Sprintf("%032x", 50) || waiting.Items[49].RequestID != fmt.Sprintf("%032x", 1) {
		t.Fatalf("wait order = %s..%s", waiting.Items[0].RequestID, waiting.Items[49].RequestID)
	}
	if waiting.Items[0].Allocation.Revision != "51" || waiting.Items[0].Allocation.Generation != "2" ||
		waiting.Items[0].Allocation.Waits[0].ElapsedMS == nil || *waiting.Items[0].Allocation.Waits[0].ElapsedMS != "0" {
		t.Fatalf("wait facts = %+v", waiting.Items[0])
	}

	// Same instant sorts request_id ascending.
	sameInputs := []session.RuntimeObservation{observations[0], observations[2], observations[1]}
	for i := range sameInputs {
		sameInputs[i].AllocationReceivedAt = base
	}
	same := allocationWaitingProjection(sameInputs, nil, graph)
	if same == nil || len(same.Items) != 3 || same.Items[0].RequestID != fmt.Sprintf("%032x", 0) ||
		same.Items[1].RequestID != fmt.Sprintf("%032x", 1) || same.Items[2].RequestID != fmt.Sprintf("%032x", 2) {
		t.Fatalf("same-instant order = %+v", same)
	}

	// Exactly 50 is complete, not truncated.
	fifty := allocationWaitingProjection(observations[:50], nil, graph)
	if fifty == nil || len(fifty.Items) != 50 || fifty.Truncated {
		t.Fatalf("50 waits = %+v", fifty)
	}

	// A durable record for the same request id takes over the projection.
	durable := map[string]*store.AllocationRecord{
		observations[0].AllocationRequestID: {Version: 1, Sequence: 1, Scope: "allocation", State: "bound", Reason: "initial"},
	}
	deduped := allocationWaitingProjection(observations[:2], durable, graph)
	if deduped == nil || len(deduped.Items) != 1 || deduped.Items[0].RequestID != observations[1].AllocationRequestID {
		t.Fatalf("durable handoff was not de-duplicated: %+v", deduped)
	}

	// Valid non-waiting records are outside the collection, not unavailable.
	for _, state := range []string{"unassigned", "bound", "waiting_429", "finalize_pending", "invalidated"} {
		one := observations[0]
		record := *one.Allocation
		one.Allocation = &record
		record.State = state
		if got := allocationWaitingProjection([]session.RuntimeObservation{one}, nil, graph); got == nil || len(got.Items) != 0 || got.Truncated {
			t.Fatalf("valid %s record suppressed known-empty collection: %+v", state, got)
		}
		got := allocationWaitingProjection([]session.RuntimeObservation{one, observations[1]}, nil, graph)
		if got == nil || len(got.Items) != 1 || got.Items[0].RequestID != observations[1].AllocationRequestID {
			t.Fatalf("valid %s record hid another wait: %+v", state, got)
		}
	}

	// A bad record or missing metadata makes the whole collection unknown,
	// even when another valid wait could otherwise be projected.
	for _, mutate := range []func(*session.RuntimeObservation){
		func(o *session.RuntimeObservation) { o.Allocation.State = "unknown" },
		func(o *session.RuntimeObservation) { o.Allocation.Scope = "legacy" },
		func(o *session.RuntimeObservation) { o.Allocation.Version = 0 },
		func(o *session.RuntimeObservation) {
			o.Allocation.Path = &store.AllocationPath{
				Source: []routepolicy.Step{{Kind: routepolicy.StepRoute}},
				Nodes:  []store.AllocationStep{{NodeKey: "route[0]", GroupID: "pool", Member: store.AllocationMember{Kind: "provider", ID: "a"}, RuleEpoch: 1, BindingRevision: 1}},
			}
		},
		func(o *session.RuntimeObservation) {
			o.Allocation.Attempts = []store.AllocationAttempt{{Number: 1, Scope: "allocation"}}
		},
		func(o *session.RuntimeObservation) {
			o.Allocation.Attempts = []store.AllocationAttempt{{Number: 1, Scope: "legacy"}}
		},
		func(o *session.RuntimeObservation) { o.EndpointID = "missing" },
		func(o *session.RuntimeObservation) { o.AllocationGeneration = 0 },
		func(o *session.RuntimeObservation) { o.AllocationModel = "" },
		func(o *session.RuntimeObservation) { o.AllocationModel = "other" },
		func(o *session.RuntimeObservation) { o.AllocationReceivedAt = time.Time{} },
		func(o *session.RuntimeObservation) {
			o.Allocation.State = "unassigned"
			o.AllocationGeneration = 0
		},
	} {
		one := observations[0]
		record := *one.Allocation
		one.Allocation = &record
		mutate(&one)
		if got := allocationWaitingProjection([]session.RuntimeObservation{one, observations[1]}, nil, graph); got != nil {
			t.Fatalf("malformed wait was projected: %+v", got)
		}
	}

	// A route that cannot reach allocation omits the collection entirely.
	legacy := newAllocationAppFixture(t, allocationAppDocument([]routepolicy.Card{{Provider: "a"}}, nil, 2), time.Second)
	legacy.d.router.Pin(context.Background(), "build", "a", "")
	legacy.producer.generate(context.Background())
	legacySnapshot, err := legacy.producer.Latest(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if legacySnapshot.AllocationWaiting != nil {
		t.Fatalf("pure legacy snapshot carried allocation_waiting: %+v", legacySnapshot.AllocationWaiting)
	}

	// An exact-5 allocation route with no wait publishes a present empty list,
	// and an unavailable snapshot omits the object instead.
	f.producer.generate(context.Background())
	noWait, err := f.producer.Latest(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if noWait.AllocationWaiting == nil || len(noWait.AllocationWaiting.Items) != 0 || noWait.AllocationWaiting.Truncated {
		t.Fatalf("available allocation snapshot without waits = %+v", noWait.AllocationWaiting)
	}
	empty := allocationWaitingProjection(nil, nil, graph)
	if empty == nil || len(empty.Items) != 0 || empty.Truncated {
		t.Fatalf("known-empty projection = %+v", empty)
	}
	unavailable := control.Snapshot{DataState: control.DataStateUnavailable, AllocationWaiting: empty}
	unavailableRoutingData(&unavailable)
	if unavailable.AllocationWaiting != nil {
		t.Fatal("unavailable snapshot kept a stale waiting collection")
	}

	// Strict wire decoding: the collection must be a present, closed object
	// whose items satisfy the waiting_capacity/path-null/no-attempt contract.
	valid := waitingWireItem(0)
	validRaw, err := json.Marshal(control.Snapshot{
		APIVersion: control.APIVersion, CoreBuild: control.CoreBuild{Version: "dev", Commit: "none"},
		ServerEpoch: "11111111-1111-4111-8111-111111111111",
		Sequence:    "1", GeneratedAt: time.Now().UTC().Format(time.RFC3339Nano),
		ConfigRevision: strings.Repeat("a", 64), DataState: control.DataStateReady,
		Providers: []control.ProviderConfig{}, Endpoints: []control.EndpointConfig{},
		Selections: []control.SelectionSummary{}, Sessions: []control.RoutingSession{},
		RecentRequests: []control.RoutingRequest{}, RouteStats: []control.RouteStats{},
		RouteStatsWindowSeconds: 900, Counts: control.Counts{},
		UsageTodayUTC: nil, Truncated: control.Truncated{},
		Settings:          control.Settings{ConfigPath: "router.json", DataAddr: "127.0.0.1:8787", ControlAddr: "127.0.0.1:8788"},
		AllocationWaiting: &control.AllocationWaiting{Items: []control.WaitingAllocation{valid}},
	})
	if err != nil {
		t.Fatal(err)
	}
	var root map[string]any
	if err := json.Unmarshal(validRaw, &root); err != nil {
		t.Fatal(err)
	}
	for _, mutate := range []func(map[string]any){
		func(r map[string]any) { r["allocation_waiting"] = nil },
		func(r map[string]any) {
			r["allocation_waiting"] = map[string]any{"items": []any{map[string]any{
				"request_id": valid.RequestID, "session_hash": valid.SessionHash, "endpoint": valid.Endpoint,
				"model": valid.Model, "received_at": valid.ReceivedAt,
			}}, "truncated": false}
		},
		func(r map[string]any) {
			r["allocation_waiting"] = map[string]any{"items": []any{map[string]any{
				"request_id": valid.RequestID, "session_hash": valid.SessionHash, "endpoint": valid.Endpoint,
				"model": valid.Model, "received_at": valid.ReceivedAt,
				"allocation": map[string]any{"state": "bound", "scope": "allocation", "reason": "initial", "path": nil, "attempts": []any{}, "waits": []any{}, "revision": "1", "generation": "1"},
			}}, "truncated": false}
		},
		func(r map[string]any) {
			r["allocation_waiting"] = map[string]any{"items": []any{map[string]any{
				"request_id": valid.RequestID, "session_hash": valid.SessionHash, "endpoint": valid.Endpoint,
				"model": valid.Model, "received_at": valid.ReceivedAt,
				"allocation": map[string]any{"state": "waiting_capacity", "scope": "allocation", "reason": "initial", "path": nil, "attempts": []any{}, "waits": []any{}, "revision": "1", "generation": "1"},
				"provider":   "a",
			}}, "truncated": false}
		},
	} {
		blob, err := json.Marshal(mutateRoot(root, mutate))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := control.DecodeSnapshot(blob, control.CoreBuild{Version: "dev", Commit: "none"}); err == nil {
			t.Fatalf("strict decoder accepted malformed allocation_waiting: %s", blob)
		}
	}
	if _, err := control.DecodeSnapshot(validRaw, control.CoreBuild{Version: "dev", Commit: "none"}); err != nil {
		t.Fatalf("strict decoder rejected a legal collection: %v", err)
	}
}

func waitingWireItem(seconds int) control.WaitingAllocation {
	elapsed := "0"
	return control.WaitingAllocation{
		RequestID: fmt.Sprintf("%032x", seconds), SessionHash: strings.Repeat("b", 64),
		Endpoint: "build", Model: "m1",
		ReceivedAt: time.Date(2026, 11, 2, 10, 0, seconds, 0, time.UTC).Format(time.RFC3339Nano),
		Allocation: control.AllocationObservation{
			State: "waiting_capacity", Scope: "allocation", Reason: "initial",
			Path: nil, Attempts: []control.AllocationAttemptWire{},
			Waits:    []control.AllocationWaitWire{{Attempt: 1, Kind: "capacity", ElapsedMS: &elapsed}},
			Revision: "1", Generation: "1",
		},
	}
}

func mutateRoot(root map[string]any, mutate func(map[string]any)) map[string]any {
	copied := make(map[string]any, len(root))
	for key, value := range root {
		copied[key] = value
	}
	mutate(copied)
	return copied
}

func TestAllocationHistoryAndSnapshotBounds(t *testing.T) {
	source := []routepolicy.Step{{Kind: routepolicy.StepRoute, Index: 0}}
	nodes := make([]store.AllocationStep, 0, routepolicy.MaxDepth)
	for i := 0; i < routepolicy.MaxDepth; i++ {
		source = append(source,
			routepolicy.Step{Kind: routepolicy.StepGroup, ID: "g" + strconv.Itoa(i), Index: i},
			routepolicy.Step{Kind: routepolicy.StepMember, Index: i})
		nodes = append(nodes, store.AllocationStep{
			NodeKey: "route[0]/group:g" + strconv.Itoa(i) + "/member[" + strconv.Itoa(i) + "]",
			GroupID: "g" + strconv.Itoa(i), Member: store.AllocationMember{Kind: "provider", ID: "a"},
			RuleEpoch: math.MaxInt64, BindingRevision: math.MaxInt64,
		})
	}
	path := store.AllocationPath{Source: source, Nodes: nodes}
	record := store.AllocationRecord{Version: 1, Sequence: math.MaxInt64, Scope: "allocation", State: "bound", Reason: "initial", Path: &path}
	for number := int64(1); number <= routepolicy.MaxAttempts; number++ {
		attemptPath := path
		record.Attempts = append(record.Attempts, store.AllocationAttempt{Number: number, Scope: "allocation", Path: &attemptPath})
	}
	record.Waits = []store.AllocationWait{
		{Attempt: 1, Kind: "capacity", ElapsedMS: 0},
		{Attempt: 1, Kind: "upstream_429", ElapsedMS: math.MaxInt64},
	}
	observation := allocationObservationFromRecord(&record, math.MaxInt64)
	if observation == nil || len(observation.Attempts) != routepolicy.MaxAttempts || len(observation.Waits) != 2 {
		t.Fatalf("max observation = %+v", observation)
	}
	if observation.Attempts[0].Number != 1 || observation.Attempts[3].Number != 4 ||
		observation.Path.Nodes[0].RuleEpoch != "9223372036854775807" {
		t.Fatalf("max observation lost order/versions: %+v", observation)
	}
	if wait := allocationObservationWait(t, observation, "capacity"); wait == nil || wait.ElapsedMS == nil || *wait.ElapsedMS != "0" {
		t.Fatalf("known zero wait collapsed: %+v", wait)
	}
	if allocationObservationWait(t, observation, "upstream_429") == nil {
		t.Fatal("429 wait missing")
	}
	request := control.RoutingRequest{
		Model: "m1", Endpoint: "build", Provider: "a", Turn: "new_turn", Decision: "new_session",
		SelectionGeneration: "1", RequestID: strings.Repeat("a", 32), SessionHash: strings.Repeat("b", 64),
		UpstreamModel: "m1", StartedAt: time.Now().UTC().Format(time.RFC3339Nano), Status: "inflight", CommitState: "no",
		Allocation: observation,
	}
	raw, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) > control.MaxHistoryDetailBytes {
		t.Fatalf("bounded request observation = %d bytes, over detail budget", len(raw))
	}
	snapshotRaw, err := json.Marshal(control.Snapshot{RecentRequests: []control.RoutingRequest{request}})
	if err != nil {
		t.Fatal(err)
	}
	if len(snapshotRaw) > control.MaxSnapshotBytes {
		t.Fatalf("bounded snapshot observation = %d bytes", len(snapshotRaw))
	}

	if got := routingRequestWithAllocation(store.TurnRequestRecord{SelectionGeneration: 1}, nil); got.Allocation != nil {
		t.Fatalf("legacy request gained an allocation field: %+v", got.Allocation)
	}
	if allocationObservationFromRecord(nil, 1) != nil || allocationObservationFromRecord(&record, 0) != nil {
		t.Fatal("missing evidence produced a fabricated observation")
	}
	invalid := record
	invalidPath := *record.Path
	invalidPath.Nodes = append([]store.AllocationStep(nil), record.Path.Nodes...)
	invalidPath.Nodes[0].BindingRevision = 0
	invalid.Path = &invalidPath
	if allocationObservationFromRecord(&invalid, 1) != nil {
		t.Fatal("invalid path became a wire observation")
	}
	if allocationObservationFromRecord(&store.AllocationRecord{
		Version: 1, Sequence: 1, Scope: "allocation", State: "bound", Reason: "initial",
		Waits: []store.AllocationWait{{Attempt: 1, Kind: "capacity", ElapsedMS: 0}},
	}, 1) == nil {
		t.Fatal("zero wait record missing")
	}
}

// TestAllocationObservationStaleGuards proves the read-only projection keeps
// the newest sequence, never revives a late older record, preserves an
// invalidated target_removed fact without a success path, and reads the same
// durable member from a fresh store handle.
func TestAllocationObservationStaleGuards(t *testing.T) {
	f := newAllocationAppFixture(t, allocationAppDocument([]routepolicy.Card{{Group: "pool"}}, allocationSequentialAB(), 2), time.Second)
	f.transport.set(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "a.invalid" {
			return hotResponse(http.StatusServiceUnavailable, `{}`), nil
		}
		return hotResponse(http.StatusOK, hotOK), nil
	})
	w, err := f.dispatch("stale")
	if err != nil || w.Code != http.StatusOK {
		t.Fatalf("stale dispatch: status=%d err=%v hosts=%v", w.Code, err, f.transport.hosts)
	}
	waitCompletionIdle(t, f.d.queue)
	record, id := allocationObservationDurableBound(t, f, "stale")
	if record.Path == nil || len(record.Path.Nodes) != 1 || record.Path.Nodes[0].Member.ID != "b" || len(record.Attempts) != 2 {
		t.Fatalf("confirmed path/attempts = %+v", record)
	}
	if got := allocationObservationAttemptMembers(t, allocationObservationFromRecord(&record, 1)); len(got) != 2 || got[0] != "a" || got[1] != "b" {
		t.Fatalf("attempt members = %v", got)
	}

	stale := record
	oldPath := record.Path
	for _, attempt := range record.Attempts {
		if attempt.Number == 1 && attempt.Path != nil {
			oldPath = attempt.Path
		}
	}
	stale.Sequence = record.Sequence - 1
	stale.Path = oldPath
	if newestAllocationRecord(&record, &stale) != &record || newestAllocationRecord(&stale, &record) != &record {
		t.Fatal("stale live sequence overrode newer durable record")
	}
	if newestAllocationRecord(nil, &stale) != &stale || newestAllocationRecord(&record, nil) != &record {
		t.Fatal("newestAllocationRecord mishandled one-sided evidence")
	}

	invalidated := record
	invalidated.Sequence++
	invalidated.State, invalidated.Reason = "invalidated", "target_removed"
	observation := allocationObservationFromRecord(&invalidated, 1)
	if observation == nil || observation.State != "invalidated" || observation.Reason != "target_removed" ||
		observation.Path == nil || len(observation.Attempts) != 2 {
		t.Fatalf("invalidated observation = %+v", observation)
	}

	restarted, err := store.Open(filepath.Join(filepath.Dir(f.path), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = restarted.Close() })
	api, err := historyForControl(restarted, "restart", time.Now)
	if err != nil {
		t.Fatal(err)
	}
	detail, err := api.Detail(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if detail.Request.Allocation == nil || detail.Request.Allocation.State != "bound" ||
		detail.Request.Allocation.Path == nil || detail.Request.Allocation.Path.Nodes[0].Member.ID != "b" ||
		len(detail.Request.Allocation.Attempts) != 2 {
		t.Fatalf("restart observation = %+v", detail.Request.Allocation)
	}
	page, err := api.Query(context.Background(), control.HistoryQuery{Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range page.Items {
		if item.RequestID == id && (item.Allocation == nil || item.Allocation.Path == nil || item.Allocation.Path.Nodes[0].Member.ID != "b") {
			t.Fatalf("restart history page = %+v", item.Allocation)
		}
	}
}

func TestOversizedAllocationObservationOmitted(t *testing.T) {
	path := &store.AllocationPath{
		Source: []routepolicy.Step{{Kind: routepolicy.StepRoute}},
		Nodes:  []store.AllocationStep{{NodeKey: strings.Repeat("<", 512), GroupID: "pool", Member: store.AllocationMember{Kind: "provider", ID: "p"}, RuleEpoch: 1, BindingRevision: 1}},
	}
	record := &store.AllocationRecord{Version: 1, Sequence: 1, Scope: "allocation", State: "bound", Reason: "initial", Path: path}
	for i := int64(1); i <= 24; i++ {
		record.Attempts = append(record.Attempts, store.AllocationAttempt{Number: i, Scope: "allocation", Path: path})
	}
	small := *record
	small.Attempts = small.Attempts[:5]
	if got := allocationObservationFromRecord(&small, 1); got == nil || len(got.Attempts) != 5 {
		t.Fatalf("bounded five-attempt projection lost: %+v", got)
	}
	if got := allocationObservationFromRecord(record, 1); got != nil {
		t.Fatal("over-budget observation projected")
	}
	if got := projectAllocationObservation(record, 1, control.MaxHistoryDetailBytes); got == nil || len(got.Attempts) != 24 {
		t.Fatal("full detail lost a trail that exceeds the bulk projection budget")
	}
	if len(record.Attempts) != 24 {
		t.Fatal("projection changed durable evidence")
	}
}
