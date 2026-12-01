package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"sluice/internal/capacity"
	"sluice/internal/configured"
	"sluice/internal/credentials"
	"sluice/internal/health"
	"sluice/internal/protocol"
	"sluice/internal/routepolicy"
	"sluice/internal/session"
	"sluice/internal/store"
)

// allocationAppFixture composes the real dispatcher, private SQLite store,
// router publication and capacity engine. Only the clock, credential resolver
// and upstream transport are synthetic.
type allocationAppFixture struct {
	t         *testing.T
	d         *Dispatcher
	runtime   *session.Runtime
	st        *store.Store
	db        *sql.DB
	clock     *capacityClock
	transport *capacityTransport
	path      string
	producer  *SnapshotProducer
}

func allocationAppProviders() []credentials.RouterProvider {
	providers := make([]credentials.RouterProvider, 0, 4)
	for _, id := range []string{"a", "b", "c", "d"} {
		providers = append(providers, credentials.RouterProvider{
			ID: id, BaseURL: "https://" + id + ".invalid/v1", Protocol: protocol.OpenAIChat,
			Auth:   credentials.RouterAuth{Type: credentials.AuthTypeAPI, Key: "KEY_" + id},
			Models: []credentials.RouterProviderModel{{Model: "m1", Upstream: id + "-up"}},
		})
	}
	return providers
}

func allocationAppDocument(route []routepolicy.Card, groups []routepolicy.Group, attempts int) credentials.RouterDocument {
	doc := credentials.EmptyRouter()
	doc.Version = credentials.RouterVersionCurrent
	doc.Models = []credentials.RouterModel{{ID: "m1", ContextLimit: 1000, OutputLimit: 100}}
	doc.Providers = allocationAppProviders()
	doc.Links = []credentials.RouterLink{{ID: "build", Model: "m1", Models: []string{"m1"}, Attempts: attempts, Route: route}}
	doc.Groups = groups
	return doc
}

func newAllocationAppFixture(t *testing.T, doc credentials.RouterDocument, capacityWait time.Duration, options ...func(*seams)) *allocationAppFixture {
	t.Helper()
	clock := newCapacityClock(time.Unix(700000, 0))
	transport := &capacityTransport{hosts: map[string]int{}}
	d, runtime, _, path, producer := c2MutationCompositionFull(t, func(s *seams) {
		s.now = clock.now
		s.afterFunc = clock.after
		s.capacityWaitBudget = capacityWait
		s.roundTrip = transport
		for _, option := range options {
			option(s)
		}
	})
	if _, err := d.router.PutConfig(context.Background(), session.ConfigUpdate{
		BaseRevision: runtime.Load().Revision(), Models: doc.Models, Providers: doc.Providers,
		Links: doc.Links, Schedules: &doc.Schedules, Groups: &doc.Groups,
	}); err != nil {
		t.Fatalf("publish allocation fixture: %v", err)
	}
	d.syncHealthConfig()
	if phase := d.router.AllocationPublication().Phase; phase != session.AllocationPublicationReady {
		t.Fatalf("allocation publication phase = %s", phase)
	}
	db, err := sql.Open("sqlite", filepath.Join(filepath.Dir(path), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("PRAGMA busy_timeout=5000"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return &allocationAppFixture{t: t, d: d, runtime: runtime, st: producer.store, db: db, clock: clock, transport: transport, path: path, producer: producer}
}

func (f *allocationAppFixture) dispatch(sessionID string) (*httptest.ResponseRecorder, error) {
	f.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	return f.dispatchContext(ctx, sessionID)
}

func (f *allocationAppFixture) dispatchContext(ctx context.Context, sessionID string) (*httptest.ResponseRecorder, error) {
	f.t.Helper()
	w := httptest.NewRecorder()
	raw := json.RawMessage(`{"model":"build","messages":[{"role":"user","content":"allocation"}],"stream":false}`)
	err := f.d.DispatchRequest(ctx, w, configured.RequestContext{Resource: "chat"}, http.Header{"X-Session-Id": []string{sessionID}}, raw)
	return w, err
}

func (f *allocationAppFixture) dispatchAsync(ctx context.Context, sessionID string) <-chan allocationDispatchResult {
	ch := make(chan allocationDispatchResult, 1)
	go func() {
		w := httptest.NewRecorder()
		raw := json.RawMessage(`{"model":"build","messages":[{"role":"user","content":"allocation"}],"stream":false}`)
		err := f.d.DispatchRequest(ctx, w, configured.RequestContext{Resource: "chat"}, http.Header{"X-Session-Id": []string{sessionID}}, raw)
		ch <- allocationDispatchResult{w: w, err: err}
	}()
	return ch
}

type allocationDispatchResult struct {
	w   *httptest.ResponseRecorder
	err error
}

func (f *allocationAppFixture) sessionHash(sessionID string) string {
	f.t.Helper()
	hash, err := session.IdentifyEndpoint(http.Header{"X-Session-Id": []string{sessionID}}, "build", f.d.secret)
	if err != nil {
		f.t.Fatal(err)
	}
	return hash
}

func (f *allocationAppFixture) occupy(sessionID, provider string, tokens int64) *capacity.Ticket {
	f.t.Helper()
	ticket, err := f.d.runtime.Capacity().TryAcquire(
		capacity.Holder{Session: sessionID, Route: "build"},
		capacity.Want{Provider: provider, Model: "m1", Tokens: tokens},
	)
	if err != nil || ticket == nil {
		f.t.Fatalf("occupy %s: %v %v", provider, ticket, err)
	}
	return ticket
}

func (f *allocationAppFixture) limitConcurrency(provider string, concurrency int) {
	f.t.Helper()
	doc, err := credentials.ReadRouter(f.path)
	if err != nil {
		f.t.Fatal(err)
	}
	for i := range doc.Providers {
		if doc.Providers[i].ID == provider {
			doc.Providers[i].Limits = &credentials.RouterLimits{Concurrency: &concurrency}
		}
	}
	if _, err := f.d.router.PutConfig(context.Background(), session.ConfigUpdate{
		BaseRevision: f.runtime.Load().Revision(), Models: doc.Models, Providers: doc.Providers,
		Links: doc.Links, Schedules: &doc.Schedules, Groups: &doc.Groups,
	}); err != nil {
		f.t.Fatal(err)
	}
	f.d.syncHealthConfig()
}

func (f *allocationAppFixture) seedBinding(sessionID, group, kind, member string) {
	f.t.Helper()
	var epoch int64
	for _, row := range f.d.router.AllocationPublication().Epochs {
		if row.EndpointID == "build" && row.GroupID == group {
			epoch = row.Epoch
		}
	}
	if epoch < 1 {
		f.t.Fatalf("no allocation epoch for %s", group)
	}
	if _, err := f.db.Exec(`INSERT INTO allocation_bindings(session_hash,endpoint_id,group_id,member_kind,member_id,rule_epoch,revision) VALUES(?,?,?,?,?,?,1)`,
		f.sessionHash(sessionID), "build", group, kind, member, epoch); err != nil {
		f.t.Fatal(err)
	}
}

func (f *allocationAppFixture) waitCapacityWaiter() {
	f.t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		snapshot := f.d.runtime.Capacity().Snapshot(0)
		for _, scope := range snapshot.Scopes {
			if scope.Waiting > 0 {
				return
			}
		}
		time.Sleep(time.Millisecond)
	}
	f.t.Fatal("no capacity waiter registered")
}

func (f *allocationAppFixture) requestRow(sessionID string) store.TurnRequestRecord {
	f.t.Helper()
	hash := f.sessionHash(sessionID)
	rows, err := f.db.Query(`SELECT request_id FROM request_records WHERE session_hash=? AND endpoint_id='build' ORDER BY started_at_ms DESC LIMIT 1`, hash)
	if err != nil {
		f.t.Fatal(err)
	}
	defer rows.Close()
	if !rows.Next() {
		f.t.Fatal("no request row")
	}
	var id string
	if err := rows.Scan(&id); err != nil {
		f.t.Fatal(err)
	}
	rows.Close()
	row, err := f.st.LoadTurnRequest(context.Background(), id)
	if err != nil {
		f.t.Fatal(err)
	}
	return row
}

func (f *allocationAppFixture) requestCount(sessionID string) int {
	f.t.Helper()
	var n int
	if err := f.db.QueryRow(`SELECT COUNT(*) FROM request_records WHERE session_hash=? AND endpoint_id='build'`, f.sessionHash(sessionID)).Scan(&n); err != nil {
		f.t.Fatal(err)
	}
	return n
}

func (f *allocationAppFixture) cooling(provider, retryAfter string) {
	f.t.Helper()
	id := fakeHealthIdentity(f.t, f.d, provider, "m1", "KEY_"+provider)
	f.d.health.Begin(id).Finish(testRateLimitResult(retryAfter))
}

func (f *allocationAppFixture) history(sessionID string) store.HistoryDetail {
	f.t.Helper()
	row := f.requestRow(sessionID)
	detail, err := f.st.ReadHistoryDetail(context.Background(), row.RequestID)
	if err != nil {
		f.t.Fatal(err)
	}
	return detail
}

func allocationSequentialAB() []routepolicy.Group {
	return []routepolicy.Group{
		{ID: "pool", Name: "Pool", Kind: routepolicy.KindAllocation, Mode: "sequential",
			Members: []routepolicy.Card{{Provider: "a"}, {Provider: "b"}}},
	}
}

// TestAllocationNewVersusBoundCapacity covers T17's capacity decision:
// a fresh sequential group prefers A while A is sendable, then considers B
// only when A's configured concurrency is full; an existing binding waits on
// its target instead of moving to B.
func TestAllocationNewVersusBoundCapacity(t *testing.T) {
	f := newAllocationAppFixture(t, allocationAppDocument([]routepolicy.Card{{Group: "pool"}}, allocationSequentialAB(), 2), 150*time.Millisecond)
	f.limitConcurrency("a", 1)
	occupant := f.occupy("other", "a", 1)
	defer occupant.Finish(capacity.Finish{})

	f.transport.set(func(r *http.Request) (*http.Response, error) { return hotResponse(200, hotOK), nil })
	w, err := f.dispatch("fresh")
	if err != nil || w.Code != http.StatusOK {
		t.Fatalf("fresh allocation: status=%d err=%v hosts=%v", w.Code, err, f.transport.hosts)
	}
	if f.transport.count("a.invalid") != 0 || f.transport.count("b.invalid") != 1 {
		t.Fatalf("fresh allocation sends = %v", f.transport.hosts)
	}
	waitCompletionIdle(t, f.d.queue)

	// A prior direct-member binding on A makes the full target the only
	// candidate. The capacity wait expires into a local 429 and never sends B.
	f.transport.resetHosts()
	f.seedBinding("bound", "pool", "provider", "a")
	done := f.dispatchAsync(context.Background(), "bound")
	f.waitCapacityWaiter()
	f.clock.advance(200 * time.Millisecond)
	res := <-done
	if res.err == nil || res.w.Code != http.StatusTooManyRequests || res.w.Header().Get("Retry-After") == "" {
		t.Fatalf("bound full: status=%d retry=%q err=%v", res.w.Code, res.w.Header().Get("Retry-After"), res.err)
	}
	if f.transport.count("a.invalid") != 0 || f.transport.count("b.invalid") != 0 {
		t.Fatalf("bound full sent: %v", f.transport.hosts)
	}
	row := f.requestRow("bound")
	if row.Status != "failed" || row.AttemptCount != 0 || row.DispatchStarted == nil || *row.DispatchStarted {
		t.Fatalf("bound full row = %+v", row)
	}
	state, err := f.st.LoadAllocationState(context.Background(), f.sessionHash("bound"), "build")
	if err != nil || len(state.Bindings) != 1 || state.Bindings[0].Member != (store.AllocationMember{Kind: "provider", ID: "a"}) {
		t.Fatalf("bound target changed: %+v %v", state, err)
	}
}

// TestAllocationActualScopeLegacyControl keeps a pure legacy route on the old
// flat path and proves a mixed route enters allocation only after one durable
// finite rejection, reusing the same request and its legacy attempt prefix.
func TestAllocationActualScopeLegacyControl(t *testing.T) {
	legacy := newAllocationAppFixture(t, allocationAppDocument([]routepolicy.Card{{Provider: "a"}}, nil, 2), 50*time.Millisecond)
	legacy.transport.set(func(*http.Request) (*http.Response, error) { return hotResponse(200, hotOK), nil })
	w, err := legacy.dispatch("plain")
	if err != nil || w.Code != http.StatusOK {
		t.Fatalf("legacy: status=%d err=%v", w.Code, err)
	}
	waitCompletionIdle(t, legacy.d.queue)
	legacyRow := legacy.requestRow("plain")
	if record, _ := legacy.st.LoadAllocationRecord(context.Background(), legacyRow.RequestID); record != nil {
		t.Fatalf("pure legacy route gained allocation facts: %+v", record)
	}

	mixed := newAllocationAppFixture(t, allocationAppDocument([]routepolicy.Card{{Provider: "d"}, {Group: "pool"}}, allocationSequentialAB(), 2), 150*time.Millisecond)
	mixed.transport.set(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "d.invalid" {
			return hotResponse(http.StatusServiceUnavailable, `{}`), nil
		}
		return hotResponse(200, hotOK), nil
	})
	w, err = mixed.dispatch("mixed")
	if err != nil || w.Code != http.StatusOK {
		t.Fatalf("mixed: status=%d err=%v hosts=%v", w.Code, err, mixed.transport.hosts)
	}
	waitCompletionIdle(t, mixed.d.queue)
	if mixed.requestCount("mixed") != 1 {
		t.Fatalf("mixed route created a second request: %d", mixed.requestCount("mixed"))
	}
	if mixed.transport.count("d.invalid") != 1 || mixed.transport.count("a.invalid") != 1 || mixed.transport.count("b.invalid") != 0 {
		t.Fatalf("mixed sends = %v", mixed.transport.hosts)
	}
	detail := mixed.history("mixed")
	if len(detail.Attempts) != 2 || detail.Attempts[0].Provider != "d" || detail.Attempts[1].Provider != "a" {
		t.Fatalf("mixed attempts = %+v", detail.Attempts)
	}
	record, err := mixed.st.LoadAllocationRecord(context.Background(), detail.Request.RequestID)
	if err != nil || record == nil || record.Scope != "allocation" || record.Path == nil || len(record.Path.Nodes) != 1 {
		t.Fatalf("mixed allocation record = %+v %v", record, err)
	}
	if len(record.Attempts) != 2 || record.Attempts[0].Scope != "legacy" || record.Attempts[1].Scope != "allocation" || record.Attempts[1].Path == nil {
		t.Fatalf("mixed attempt scopes = %+v", record.Attempts)
	}

	// The same scope boundary applies in the other direction: after an
	// allocation attempt fails, a later route item is a legacy send and keeps
	// nil path/legacy scope even though the request owns allocation facts.
	leave := newAllocationAppFixture(t, allocationAppDocument([]routepolicy.Card{{Group: "pool"}, {Provider: "d"}},
		[]routepolicy.Group{{ID: "pool", Kind: routepolicy.KindAllocation, Mode: "sequential", Members: []routepolicy.Card{{Provider: "a"}}}}, 2), 150*time.Millisecond)
	leave.transport.set(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "a.invalid" {
			return hotResponse(http.StatusServiceUnavailable, `{}`), nil
		}
		return hotResponse(200, hotOK), nil
	})
	w, err = leave.dispatch("leave")
	if err != nil || w.Code != http.StatusOK {
		t.Fatalf("leave allocation: status=%d err=%v hosts=%v", w.Code, err, leave.transport.hosts)
	}
	waitCompletionIdle(t, leave.d.queue)
	leaveDetail := leave.history("leave")
	leaveRecord, err := leave.st.LoadAllocationRecord(context.Background(), leaveDetail.Request.RequestID)
	if err != nil || leaveRecord == nil || len(leaveRecord.Attempts) != 2 {
		t.Fatalf("leave record = %+v %v", leaveRecord, err)
	}
	if leaveRecord.Attempts[0].Scope != "allocation" || leaveRecord.Attempts[0].Path == nil ||
		leaveRecord.Attempts[1].Scope != "legacy" || leaveRecord.Attempts[1].Path != nil {
		t.Fatalf("leave attempt scopes = %+v", leaveRecord.Attempts)
	}
	if leave.transport.count("a.invalid") != 1 || leave.transport.count("d.invalid") != 1 {
		t.Fatalf("leave sends = %v", leave.transport.hosts)
	}
}

// TestAllocationInitialGrantOwnsHealth proves the initial admission hands a
// single-use capacity/health pair to the send owner and never returns health
// without its ticket.
func TestAllocationInitialGrantOwnsHealth(t *testing.T) {
	f := newAllocationAppFixture(t, allocationAppDocument([]routepolicy.Card{{Group: "pool"}}, allocationSequentialAB(), 2), 50*time.Millisecond)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	sel, key, grant, err := f.d.beginAllocation(ctx, "build", f.sessionHash("grant"), mustFailoverValidated(t), f.d.now())
	if err != nil || sel == nil || grant == nil || key == "" {
		t.Fatalf("begin allocation: sel=%v key=%q grant=%v err=%v", sel, key, grant, err)
	}
	if grant.provider != sel.Route.ProviderID || grant.nodeKey == "" || !grant.issued || !grant.hasHealth {
		t.Fatalf("grant identity = %+v", grant)
	}
	capTicket, healthTicket := grant.take()
	if healthTicket == nil {
		t.Fatal("grant lost its health owner")
	}
	if capTicket, again := grant.take(); capTicket != nil || again != nil {
		t.Fatal("grant was handed out twice")
	}
	finishCapacity(capTicket, capacity.Finish{})
	abandonHealth(healthTicket)
	f.d.router.End(sel, f.d.now(), nil, false)
}

// TestAllocationCapacityCASCleanup forces a real initial CAS loss. The losing
// dispatcher must refund the selected capacity and health resources, refresh
// the winning binding, and retry without a second request send or leak.
func TestAllocationCapacityCASCleanup(t *testing.T) {
	reached := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	f := newAllocationAppFixture(t, allocationAppDocument([]routepolicy.Card{{Group: "pool"}}, allocationSequentialAB(), 2), 50*time.Millisecond, func(s *seams) {
		real := s.resolveCredential
		s.resolveCredential = func(ctx context.Context, ref credentials.Ref) (string, error) {
			if calls.Add(1) == 1 {
				close(reached)
				<-release
			}
			if real != nil {
				return real(ctx, ref)
			}
			return credentials.Resolve(ctx, ref)
		}
	})
	hash := f.sessionHash("race")
	type result struct {
		sel   *session.RequestSelection
		key   string
		grant *allocationSendGrant
		err   error
	}
	done := make(chan result, 1)
	go func() {
		sel, key, grant, err := f.d.beginAllocation(context.Background(), "build", hash, mustFailoverValidated(t), f.d.now())
		done <- result{sel: sel, key: key, grant: grant, err: err}
	}()
	<-reached

	winnerAdmission, err := f.d.router.PrepareAllocation(context.Background(), "build", hash, mustFailoverValidated(t), f.d.now())
	if err != nil {
		t.Fatal(err)
	}
	winnerPick, winnerTicket, err := f.d.runtime.Capacity().SelectAcquire(capacity.Holder{Session: hash, Route: "build"}, winnerAdmission.CapacityTree(nil))
	if err != nil {
		t.Fatal(err)
	}
	winner, _, err := f.d.router.CommitAllocation(context.Background(), winnerAdmission, winnerPick)
	if err != nil {
		t.Fatal(err)
	}
	close(release)
	got := <-done
	if got.err != nil || got.sel == nil || got.grant == nil || got.key == "" {
		t.Fatalf("CAS loser retry: sel=%v key=%q grant=%v err=%v", got.sel, got.key, got.grant, got.err)
	}
	capTicket, healthTicket := got.grant.take()
	finishCapacity(capTicket, capacity.Finish{})
	abandonHealth(healthTicket)
	finishCapacity(winnerTicket, capacity.Finish{})
	f.d.router.End(winner, f.d.now(), nil, false)
	f.d.router.End(got.sel, f.d.now(), nil, false)
	for _, scope := range f.d.runtime.Capacity().Snapshot(0).Scopes {
		if scope.InFlight != 0 || scope.Waiting != 0 {
			t.Fatalf("CAS loser leaked capacity: %+v", scope)
		}
	}
	if f.transport.count("a.invalid") != 0 {
		t.Fatalf("CAS cleanup sent upstream: %v", f.transport.hosts)
	}
}

// TestAllocationHealthAndFailurePrecedence keeps health-only, capacity-only
// and real-upstream terminals distinct. A later local full never replaces an
// earlier real 503, and the N=1 bypass does not skip the allocation capacity
// gate.
func TestAllocationHealthAndFailurePrecedence(t *testing.T) {
	health := newAllocationAppFixture(t, allocationAppDocument([]routepolicy.Card{{Group: "pool"}}, []routepolicy.Group{{ID: "pool", Kind: routepolicy.KindAllocation, Mode: "sequential", Members: []routepolicy.Card{{Provider: "a"}}}}, 1), 100*time.Millisecond)
	health.cooling("a", "60")
	health.transport.set(func(*http.Request) (*http.Response, error) { return hotResponse(200, hotOK), nil })
	w, err := health.dispatch("cool")
	if err != nil || w.Code != http.StatusOK {
		t.Fatalf("health-only N=1: status=%d err=%v hosts=%v", w.Code, err, health.transport.hosts)
	}
	waitCompletionIdle(t, health.d.queue)
	healthRow := health.requestRow("cool")
	detail, detailErr := health.st.ReadHistoryDetail(context.Background(), healthRow.RequestID)
	if health.transport.count("a.invalid") != 1 || healthRow.AttemptCount != 1 || detailErr != nil ||
		len(detail.Attempts) != 1 || detail.Attempts[0].DispatchStarted == nil || !*detail.Attempts[0].DispatchStarted {
		t.Fatalf("health-only N=1 send/attempt: hosts=%v row=%+v attempts=%+v %v", health.transport.hosts, healthRow, detail.Attempts, detailErr)
	}
	for _, scope := range health.d.runtime.Capacity().Snapshot(0).Scopes {
		if scope.InFlight != 0 || scope.Waiting != 0 {
			t.Fatalf("health-only N=1 leaked capacity: %+v", scope)
		}
	}

	full := newAllocationAppFixture(t, allocationAppDocument([]routepolicy.Card{{Group: "pool"}}, []routepolicy.Group{{ID: "pool", Kind: routepolicy.KindAllocation, Mode: "sequential", Members: []routepolicy.Card{{Provider: "a"}}}}, 1), 100*time.Millisecond)
	full.limitConcurrency("a", 1)
	occupant := full.occupy("other", "a", 1)
	defer occupant.Finish(capacity.Finish{})
	done := full.dispatchAsync(context.Background(), "full")
	full.waitCapacityWaiter()
	full.clock.advance(200 * time.Millisecond)
	res := <-done
	if res.err == nil || res.w.Code != http.StatusTooManyRequests || full.transport.count("a.invalid") != 0 {
		t.Fatalf("capacity-only: status=%d err=%v hosts=%v", res.w.Code, res.err, full.transport.hosts)
	}
	if row := full.requestRow("full"); row.AttemptCount != 0 || row.ErrorCode == nil || *row.ErrorCode != "provider_capacity_full" {
		t.Fatalf("capacity-only row = %+v", row)
	}

	real := newAllocationAppFixture(t, allocationAppDocument([]routepolicy.Card{{Provider: "d"}, {Group: "pool"}}, []routepolicy.Group{{ID: "pool", Kind: routepolicy.KindAllocation, Mode: "sequential", Members: []routepolicy.Card{{Provider: "a"}}}}, 2), 100*time.Millisecond)
	real.limitConcurrency("a", 1)
	realOccupant := real.occupy("other", "a", 1)
	defer realOccupant.Finish(capacity.Finish{})
	real.transport.set(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "d.invalid" {
			return hotResponse(http.StatusServiceUnavailable, `{}`), nil
		}
		return hotResponse(200, hotOK), nil
	})
	realDone := real.dispatchAsync(context.Background(), "real")
	real.waitCapacityWaiter()
	real.clock.advance(200 * time.Millisecond)
	realRes := <-realDone
	if realRes.w.Code != http.StatusBadGateway || real.transport.count("a.invalid") != 0 {
		t.Fatalf("real failure overridden: status=%d hosts=%v err=%v", realRes.w.Code, real.transport.hosts, realRes.err)
	}
}

// TestAllocationInitialWaitSharesDeadline starts the one request deadline
// before the initial capacity wait and never grants a new budget later.
func TestAllocationInitialWaitSharesDeadline(t *testing.T) {
	f := newAllocationAppFixture(t, allocationAppDocument([]routepolicy.Card{{Group: "pool"}}, []routepolicy.Group{{ID: "pool", Kind: routepolicy.KindAllocation, Mode: "sequential", Members: []routepolicy.Card{{Provider: "a"}}}}, 1), 500*time.Millisecond)
	f.limitConcurrency("a", 1)
	occupant := f.occupy("other", "a", 1)
	defer occupant.Finish(capacity.Finish{})
	ctx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
	defer cancel()
	started := time.Now()
	w, err := f.dispatchContext(ctx, "deadline")
	elapsed := time.Since(started)
	if err == nil || w.Code != http.StatusGatewayTimeout {
		t.Fatalf("deadline terminal: status=%d err=%v", w.Code, err)
	}
	if elapsed > 400*time.Millisecond {
		t.Fatalf("deadline was restarted: %v", elapsed)
	}
	if f.transport.count("a.invalid") != 0 {
		t.Fatalf("deadline sent upstream: %v", f.transport.hosts)
	}
	row := f.requestRow("deadline")
	if row.AttemptCount != 0 || row.DispatchStarted == nil || *row.DispatchStarted {
		t.Fatalf("deadline row = %+v", row)
	}
	state, err := f.st.LoadAllocationState(context.Background(), f.sessionHash("deadline"), "build")
	if err != nil || len(state.Bindings) != 0 || state.HeadRequestID != nil {
		t.Fatalf("deadline created a binding/head: %+v %v", state, err)
	}
	record, err := f.st.LoadAllocationRecord(context.Background(), row.RequestID)
	if err != nil || record == nil || len(record.Waits) != 1 || record.Waits[0].Kind != "capacity" || record.Waits[0].Attempt != 1 || record.Waits[0].ElapsedMS <= 0 {
		t.Fatalf("deadline wait facts = %+v %v", record, err)
	}
}

// TestAllocationActualEntryRespectsExplicitPin keeps a pin outside the
// allocation subtree on the legacy flat path even when an allocation group is
// the route's first structural item.
func TestAllocationActualEntryRespectsExplicitPin(t *testing.T) {
	f := newAllocationAppFixture(t, allocationAppDocument([]routepolicy.Card{{Group: "pool"}, {Provider: "d"}}, allocationSequentialAB(), 2), 50*time.Millisecond)
	if _, err := f.d.router.Pin(context.Background(), "build", "d", ""); err != nil {
		t.Fatal(err)
	}
	f.transport.set(func(*http.Request) (*http.Response, error) { return hotResponse(200, hotOK), nil })
	w, err := f.dispatch("pin")
	if err != nil || w.Code != http.StatusOK {
		t.Fatalf("pin outside allocation: status=%d err=%v hosts=%v", w.Code, err, f.transport.hosts)
	}
	waitCompletionIdle(t, f.d.queue)
	if f.transport.count("d.invalid") != 1 || f.transport.count("a.invalid") != 0 || f.transport.count("b.invalid") != 0 {
		t.Fatalf("pin sends = %v", f.transport.hosts)
	}
	row := f.requestRow("pin")
	if record, _ := f.st.LoadAllocationRecord(context.Background(), row.RequestID); record != nil {
		t.Fatalf("pin outside allocation gained allocation facts: %+v", record)
	}
	state, err := f.st.LoadAllocationState(context.Background(), f.sessionHash("pin"), "build")
	if err != nil || len(state.Bindings) != 0 {
		t.Fatalf("pin pre-bound an allocation node: %+v %v", state, err)
	}
}

// TestUnlimitedOutsidePinHealthSkipEntersFrozenTree covers the admission-frozen
// pin that has no occurrence in the allocation tree. An unlimited route must
// route its verified no-send health skip into the frozen tree instead of
// ending the flat plan, without inventing an attempt or path for the pin.
func TestUnlimitedOutsidePinHealthSkipEntersFrozenTree(t *testing.T) {
	f := newAllocationAppFixture(t, allocationAppDocument([]routepolicy.Card{{Group: "pool"}}, allocationSequentialAB(), routepolicy.UnlimitedAttempts), 50*time.Millisecond)
	if _, err := f.d.router.Pin(context.Background(), "build", "d", ""); err != nil {
		t.Fatal(err)
	}
	f.cooling("d", "60")
	f.transport.set(func(*http.Request) (*http.Response, error) { return hotResponse(200, hotOK), nil })
	w, err := f.dispatch("outside-pin")
	if err != nil || w.Code != http.StatusOK {
		t.Fatalf("outside pin health skip: status=%d err=%v hosts=%v", w.Code, err, f.transport.hosts)
	}
	waitCompletionIdle(t, f.d.queue)
	if f.transport.count("d.invalid") != 0 || f.transport.count("a.invalid") != 1 || f.transport.count("b.invalid") != 0 {
		t.Fatalf("outside pin sends = %v", f.transport.hosts)
	}
	record, _, ok := f.allocationRecord("outside-pin")
	if !ok || record.Path == nil || len(record.Attempts) != 1 ||
		record.Attempts[0].Scope != "allocation" || record.Attempts[0].Path == nil ||
		record.Attempts[0].Path.Nodes[0].Member != (store.AllocationMember{Kind: "provider", ID: "a"}) {
		t.Fatalf("outside pin allocation record = %+v (found %v)", record, ok)
	}
	row := f.requestRow("outside-pin")
	detail, err := f.st.ReadHistoryDetail(context.Background(), row.RequestID)
	if err != nil || len(detail.Attempts) != 1 || detail.Attempts[0].Provider != "a" ||
		detail.Attempts[0].DispatchStarted == nil || !*detail.Attempts[0].DispatchStarted {
		t.Fatalf("outside pin attempts = %+v %v", detail.Attempts, err)
	}
	state, err := f.st.LoadAllocationState(context.Background(), f.sessionHash("outside-pin"), "build")
	if err != nil || len(state.Bindings) != 1 || state.Bindings[0].Member != (store.AllocationMember{Kind: "provider", ID: "a"}) {
		t.Fatalf("outside pin state = %+v %v", state, err)
	}
}

// TestUnlimitedOutsidePinCapacitySkipEntersFrozenTree covers the same
// admission-frozen outside pin when its configured concurrency is full. The
// verified no-send capacity skip enters the frozen tree without counting an
// attempt or publishing a path for the pin.
func TestUnlimitedOutsidePinCapacitySkipEntersFrozenTree(t *testing.T) {
	f := newAllocationAppFixture(t, allocationAppDocument([]routepolicy.Card{{Group: "pool"}}, allocationSequentialAB(), routepolicy.UnlimitedAttempts), 50*time.Millisecond)
	if _, err := f.d.router.Pin(context.Background(), "build", "d", ""); err != nil {
		t.Fatal(err)
	}
	f.limitConcurrency("d", 1)
	ticket := f.occupy("holder", "d", 1)
	defer ticket.Finish(capacity.Finish{})
	f.transport.set(func(*http.Request) (*http.Response, error) { return hotResponse(200, hotOK), nil })
	w, err := f.dispatch("outside-pin-capacity")
	if err != nil || w.Code != http.StatusOK {
		t.Fatalf("outside pin capacity skip: status=%d err=%v hosts=%v", w.Code, err, f.transport.hosts)
	}
	waitCompletionIdle(t, f.d.queue)
	if f.transport.count("d.invalid") != 0 || f.transport.count("a.invalid") != 1 || f.transport.count("b.invalid") != 0 {
		t.Fatalf("outside pin capacity sends = %v", f.transport.hosts)
	}
	record, _, ok := f.allocationRecord("outside-pin-capacity")
	if !ok || record.Path == nil || len(record.Attempts) != 1 ||
		record.Attempts[0].Scope != "allocation" || record.Attempts[0].Path == nil ||
		record.Attempts[0].Path.Nodes[0].Member != (store.AllocationMember{Kind: "provider", ID: "a"}) {
		t.Fatalf("outside pin capacity record = %+v (found %v)", record, ok)
	}
}

// TestAllocationBoundHealthSkipUsesCursor proves a cooling directly bound
// member advances through the frozen health_skip cursor instead of deleting
// the bound child and turning the selector structural error into store failure.
func TestUnlimitedOutsidePinConcurrencyExhaustion(t *testing.T) {
	for _, tc := range []struct {
		name     string
		cooling  bool
		status   int
		attempts int64
	}{
		{"no real send", true, http.StatusTooManyRequests, 0},
		{"keep real rejection", false, http.StatusBadGateway, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newAllocationAppFixture(t, allocationAppDocument([]routepolicy.Card{{Group: "pool"}}, allocationSequentialAB(), routepolicy.UnlimitedAttempts), 50*time.Millisecond)
			if _, err := f.d.router.Pin(context.Background(), "build", "d", ""); err != nil {
				t.Fatal(err)
			}
			for _, provider := range []string{"a", "b"} {
				f.limitConcurrency(provider, 1)
				ticket := f.occupy("holder", provider, 1)
				defer ticket.Finish(capacity.Finish{})
			}
			if tc.cooling {
				f.cooling("d", "60")
			}
			f.transport.set(func(*http.Request) (*http.Response, error) { return hotResponse(http.StatusBadGateway, `{}`), nil })
			done := f.dispatchAsync(context.Background(), "exhausted")
			f.waitCapacityWaiter()
			f.clock.advance(100 * time.Millisecond)
			res := <-done
			if res.w.Code != tc.status || tc.cooling && res.w.Header().Get("Retry-After") != "5" {
				t.Fatalf("status=%d retry=%q err=%v", res.w.Code, res.w.Header().Get("Retry-After"), res.err)
			}
			waitCompletionIdle(t, f.d.queue)
			if row := f.requestRow("exhausted"); row.AttemptCount != tc.attempts || tc.cooling && (row.ErrorCode == nil || *row.ErrorCode != "provider_capacity_full") {
				t.Fatalf("unexpected terminal row: %+v", row)
			}
			if record, _, ok := f.allocationRecord("exhausted"); !ok || len(record.Waits) != 1 || record.Waits[0].Attempt != tc.attempts+1 || record.Waits[0].Kind != "capacity" {
				t.Fatalf("capacity wait not preserved: %+v (found %v)", record, ok)
			}
		})
	}
}

func TestAllocationBoundHealthSkipUsesCursor(t *testing.T) {
	f := newAllocationAppFixture(t, allocationAppDocument([]routepolicy.Card{{Group: "pool"}}, allocationSequentialAB(), 2), 50*time.Millisecond)
	f.seedBinding("bound-cool", "pool", "provider", "a")
	f.cooling("a", "60")
	f.transport.set(func(*http.Request) (*http.Response, error) { return hotResponse(200, hotOK), nil })
	w, err := f.dispatch("bound-cool")
	if err != nil || w.Code != http.StatusOK {
		t.Fatalf("bound health skip: status=%d err=%v hosts=%v", w.Code, err, f.transport.hosts)
	}
	waitCompletionIdle(t, f.d.queue)
	if f.transport.count("a.invalid") != 0 || f.transport.count("b.invalid") != 1 {
		t.Fatalf("bound health sends = %v", f.transport.hosts)
	}
	row := f.requestRow("bound-cool")
	detail, err := f.st.ReadHistoryDetail(context.Background(), row.RequestID)
	if err != nil || len(detail.Attempts) != 1 || detail.Attempts[0].Provider != "b" || detail.Attempts[0].DispatchStarted == nil || !*detail.Attempts[0].DispatchStarted {
		t.Fatalf("bound health attempts = %+v %v", detail.Attempts, err)
	}
	state, err := f.st.LoadAllocationState(context.Background(), f.sessionHash("bound-cool"), "build")
	if err != nil || len(state.Bindings) != 1 || state.Bindings[0].Member != (store.AllocationMember{Kind: "provider", ID: "b"}) {
		t.Fatalf("bound health success barrier = %+v %v", state, err)
	}
}

// TestAllocationInitialN1KeepsSingleSend preserves the original N=1
// first-send exception for an allocation whose only member is cooling: one
// real attempt to the frozen start point, no recovery owner or resend.
func TestAllocationInitialN1KeepsSingleSend(t *testing.T) {
	f := newAllocationAppFixture(t, allocationAppDocument([]routepolicy.Card{{Group: "pool"}}, []routepolicy.Group{{ID: "pool", Kind: routepolicy.KindAllocation, Mode: "sequential", Members: []routepolicy.Card{{Provider: "a"}}}}, 1), 50*time.Millisecond)
	f.cooling("a", "60")
	f.transport.set(func(*http.Request) (*http.Response, error) { return hotResponse(200, hotOK), nil })
	w, err := f.dispatch("n1")
	if err != nil || w.Code != http.StatusOK {
		t.Fatalf("N1 allocation: status=%d err=%v hosts=%v", w.Code, err, f.transport.hosts)
	}
	waitCompletionIdle(t, f.d.queue)
	if f.transport.count("a.invalid") != 1 {
		t.Fatalf("N1 sends = %v", f.transport.hosts)
	}
	row := f.requestRow("n1")
	detail, err := f.st.ReadHistoryDetail(context.Background(), row.RequestID)
	if err != nil || len(detail.Attempts) != 1 || detail.Attempts[0].Provider != "a" || detail.Attempts[0].Reason != "initial" || detail.Attempts[0].DispatchStarted == nil || !*detail.Attempts[0].DispatchStarted {
		t.Fatalf("N1 attempts = %+v %v", detail.Attempts, err)
	}
	for _, scope := range f.d.runtime.Capacity().Snapshot(0).Scopes {
		if scope.InFlight != 0 || scope.Waiting != 0 {
			t.Fatalf("N1 leaked capacity: %+v", scope)
		}
	}
}

func TestAllocationBoundN1HealthExhaustion(t *testing.T) {
	for _, name := range []string{"capacity free", "capacity full", "capacity fills after health skip"} {
		t.Run(name, func(t *testing.T) {
			full := name != "capacity free"
			groups := []routepolicy.Group{{ID: "pool", Kind: routepolicy.KindAllocation, Mode: "sequential", Members: []routepolicy.Card{{Provider: "a"}}}}
			doc := allocationAppDocument([]routepolicy.Card{{Group: "pool"}}, groups, 1)
			concurrency := 1
			doc.Providers[0].Limits = &credentials.RouterLimits{Concurrency: &concurrency,
				Rates: []credentials.RouterRate{{Unit: "requests", Per: "minute", Limit: 10}}}
			var f *allocationAppFixture
			var occupant *capacity.Ticket
			var armed atomic.Bool
			var reads atomic.Int32
			f = newAllocationAppFixture(t, doc, 50*time.Millisecond, func(s *seams) {
				real := s.resolveCredential
				s.resolveCredential = func(ctx context.Context, ref credentials.Ref) (string, error) {
					resolve := real
					if resolve == nil {
						resolve = credentials.Resolve
					}
					key, err := resolve(ctx, ref)
					// Preparation now resolves before SelectAcquire; Commit verifies
					// that snapshot with a second read before the original health skip.
					if name == "capacity fills after health skip" && armed.Load() && key == "KEY_a" && reads.Add(1) == 3 {
						// The bypass must not reuse the capacity ticket refunded
						// by the failed send-path health guard.
						occupant = f.occupy("other", "a", 1)
					}
					return key, err
				}
			})
			armed.Store(true)
			defer func() {
				if occupant != nil {
					occupant.Finish(capacity.Finish{})
				}
			}()
			f.seedBinding("bound-n1", "pool", "provider", "a")
			f.cooling("a", "60")
			f.transport.set(func(*http.Request) (*http.Response, error) { return hotResponse(200, hotOK), nil })
			wantStatus, wantSends := http.StatusOK, 1
			var result allocationDispatchResult
			if name == "capacity full" {
				occupant = f.occupy("other", "a", 1)
				done := f.dispatchAsync(context.Background(), "bound-n1")
				f.waitCapacityWaiter()
				f.clock.advance(100 * time.Millisecond)
				result = <-done
				occupant.Finish(capacity.Finish{})
			} else {
				result.w, result.err = f.dispatch("bound-n1")
			}
			if full {
				wantStatus, wantSends = http.StatusTooManyRequests, 0
				occupant.Finish(capacity.Finish{})
			}
			if result.w.Code != wantStatus || f.transport.count("a.invalid") != wantSends || !full && result.err != nil {
				t.Fatalf("bound N1: status=%d err=%v hosts=%v", result.w.Code, result.err, f.transport.hosts)
			}
			waitCompletionIdle(t, f.d.queue)
			row := f.requestRow("bound-n1")
			if row.AttemptCount != int64(wantSends) {
				t.Fatalf("bound N1 attempt count = %d, want %d", row.AttemptCount, wantSends)
			}
			for _, scope := range f.runtime.Capacity().Snapshot(0).Scopes {
				if scope.InFlight != 0 || scope.Waiting != 0 {
					t.Fatalf("bound N1 leaked capacity: %+v", scope)
				}
				for _, rate := range scope.Rates {
					if rate.UsedUnknown || rate.Used != int64(wantSends) {
						t.Fatalf("bound N1 leaked/refunded a rate reservation: %+v", rate)
					}
				}
			}
			f.clock.advance(61 * time.Second)
			id := fakeHealthIdentity(t, f.d, "a", "m1", "KEY_a")
			for i := 0; i < 2; i++ {
				ticket, gate := f.d.health.Reserve(id, f.d.health.NextIdentityObservation())
				if gate.State != health.GateAllowed || ticket == nil {
					t.Fatalf("bound N1 leaked a health recovery owner: %+v", gate)
				}
				abandonHealth(ticket)
			}
		})
	}
}

func TestAllocationBoundHealthExhaustionKeepsBudgetAndFailure(t *testing.T) {
	for _, status := range []int{http.StatusTooManyRequests, http.StatusServiceUnavailable, 0} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			groups := []routepolicy.Group{{ID: "pool", Kind: routepolicy.KindAllocation, Mode: "sequential", Members: []routepolicy.Card{{Provider: "a"}}}}
			limit := 1
			if status == 0 {
				limit = 2
			}
			f := newAllocationAppFixture(t, allocationAppDocument([]routepolicy.Card{{Group: "pool"}}, groups, limit), 50*time.Millisecond)
			f.seedBinding("bound-budget", "pool", "provider", "a")
			f.cooling("a", "60")
			f.transport.set(func(*http.Request) (*http.Response, error) { return hotResponse(status, `{}`), nil })
			w, err := f.dispatch("bound-budget")
			wantStatus, wantSends := http.StatusBadGateway, 1
			if status == http.StatusTooManyRequests {
				wantStatus = http.StatusTooManyRequests
			} else if status == 0 {
				wantStatus, wantSends = http.StatusServiceUnavailable, 0
			}
			if err == nil || w.Code != wantStatus || f.transport.count("a.invalid") != wantSends {
				t.Fatalf("health exhaustion revived the send budget or replaced a real failure: status=%d err=%v sends=%v", w.Code, err, f.transport.hosts)
			}
			if row := f.requestRow("bound-budget"); row.AttemptCount != int64(wantSends) {
				t.Fatalf("health exhaustion invented an attempt: %+v", row)
			}
		})
	}
}

// TestAllocationLateCASRecoversWinnerBinding makes one late entry lose its CAS
// to a concurrent binding. The loser refreshes, rebuilds its current entry as
// the winner's bound target, and still sends once inside the same request.
func TestAllocationLateCASRecoversWinnerBinding(t *testing.T) {
	reached, release := make(chan struct{}), make(chan struct{})
	var armed atomic.Bool
	var stopped atomic.Bool
	f := newAllocationAppFixture(t, allocationAppDocument([]routepolicy.Card{{Provider: "d"}, {Group: "pool"}}, allocationSequentialAB(), 2), 50*time.Millisecond, func(s *seams) {
		real := s.resolveCredential
		s.resolveCredential = func(ctx context.Context, ref credentials.Ref) (string, error) {
			var key string
			var err error
			if real != nil {
				key, err = real(ctx, ref)
			} else {
				key, err = credentials.Resolve(ctx, ref)
			}
			if armed.Load() && key == "KEY_a" && stopped.CompareAndSwap(false, true) {
				close(reached)
				<-release
			}
			return key, err
		}
	})
	armed.Store(true)
	f.transport.set(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "d.invalid" {
			return hotResponse(http.StatusServiceUnavailable, `{}`), nil
		}
		return hotResponse(200, hotOK), nil
	})
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	done := f.dispatchAsync(ctx, "late")
	select {
	case <-reached:
	case res := <-done:
		t.Fatalf("late CAS finished before the credential window: status=%d err=%v hosts=%v", res.w.Code, res.err, f.transport.hosts)
	}
	f.seedBinding("late", "pool", "provider", "b")
	close(release)
	res := <-done
	if res.err != nil || res.w.Code != http.StatusOK {
		t.Fatalf("late CAS: status=%d err=%v hosts=%v", res.w.Code, res.err, f.transport.hosts)
	}
	waitCompletionIdle(t, f.d.queue)
	if f.requestCount("late") != 1 || f.transport.count("d.invalid") != 1 ||
		f.transport.count("a.invalid") != 0 || f.transport.count("b.invalid") != 1 {
		t.Fatalf("late CAS evidence: requests=%d hosts=%v", f.requestCount("late"), f.transport.hosts)
	}
}

// TestAllocationNestedFallbackCapacity covers G[A,H[B,C]]: after A's real 503,
// the unentered inner allocation H picks C because B is capacity-full, and the
// outer binding changes only through the production success barrier.
func TestAllocationNestedFallbackCapacity(t *testing.T) {
	groups := []routepolicy.Group{
		{ID: "inner", Kind: routepolicy.KindAllocation, Mode: "sequential", Members: []routepolicy.Card{{Provider: "b"}, {Provider: "c"}}},
		{ID: "outer", Kind: routepolicy.KindAllocation, Mode: "sequential", Members: []routepolicy.Card{{Provider: "a"}, {Group: "inner"}}},
	}
	f := newAllocationAppFixture(t, allocationAppDocument([]routepolicy.Card{{Group: "outer"}}, groups, 3), 150*time.Millisecond)
	f.limitConcurrency("b", 1)
	occupant := f.occupy("other", "b", 1)
	defer occupant.Finish(capacity.Finish{})
	f.transport.set(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "a.invalid" {
			return hotResponse(http.StatusServiceUnavailable, `{}`), nil
		}
		return hotResponse(200, hotOK), nil
	})
	w, err := f.dispatch("nested")
	if err != nil || w.Code != http.StatusOK {
		t.Fatalf("nested: status=%d err=%v hosts=%v", w.Code, err, f.transport.hosts)
	}
	waitCompletionIdle(t, f.d.queue)
	if f.transport.count("a.invalid") != 1 || f.transport.count("b.invalid") != 0 || f.transport.count("c.invalid") != 1 {
		t.Fatalf("nested sends = %v", f.transport.hosts)
	}
	row := f.requestRow("nested")
	record, err := f.st.LoadAllocationRecord(context.Background(), row.RequestID)
	if err != nil || record == nil || len(record.Attempts) != 2 || record.Path == nil || len(record.Path.Nodes) != 2 {
		t.Fatalf("nested record = %+v %v", record, err)
	}
	state, err := f.st.LoadAllocationState(context.Background(), f.sessionHash("nested"), "build")
	if err != nil || len(state.Bindings) != 2 {
		t.Fatalf("nested bindings = %+v %v", state, err)
	}
	for _, binding := range state.Bindings {
		if binding.GroupID == "outer" && binding.Member != (store.AllocationMember{Kind: "group", ID: "inner"}) {
			t.Fatalf("outer binding did not wait for the success barrier: %+v", binding)
		}
		if binding.GroupID == "inner" && binding.Member != (store.AllocationMember{Kind: "provider", ID: "c"}) {
			t.Fatalf("inner binding = %+v", binding)
		}
	}
}

func allocationBalancedAB() []routepolicy.Group {
	groups := allocationSequentialAB()
	groups[0].Mode = "balanced"
	return groups
}

// TestAllocationPrefixSkipDispatch proves a real legacy health/capacity skip
// advances through the frozen EntryAt bridge and lets the first allocation
// selector choose from the complete member set. Consecutive legacy targets keep
// their original guards, and an existing legacy attempt prefix is preserved.
func TestAllocationPrefixSkipDispatch(t *testing.T) {
	dispatch := func(t *testing.T, f *allocationAppFixture, session string) (*httptest.ResponseRecorder, error) {
		t.Helper()
		w, err := f.dispatch(session)
		if err != nil || w.Code != http.StatusOK {
			t.Fatalf("%s: status=%d err=%v hosts=%v", session, w.Code, err, f.transport.hosts)
		}
		waitCompletionIdle(t, f.d.queue)
		return w, err
	}

	t.Run("health skip", func(t *testing.T) {
		f := newAllocationAppFixture(t, allocationAppDocument([]routepolicy.Card{{Provider: "d"}, {Group: "pool"}}, allocationBalancedAB(), 2), 50*time.Millisecond)
		f.limitConcurrency("a", 2)
		f.limitConcurrency("b", 2)
		occupant := f.occupy("other", "a", 1)
		defer occupant.Finish(capacity.Finish{})
		f.cooling("d", "60")
		f.transport.set(func(*http.Request) (*http.Response, error) { return hotResponse(200, hotOK), nil })
		dispatch(t, f, "prefix-health")
		if f.transport.count("b.invalid") != 1 || f.transport.count("d.invalid") != 0 || f.transport.count("a.invalid") != 0 {
			t.Fatalf("health prefix sends = %v", f.transport.hosts)
		}
		row := f.requestRow("prefix-health")
		detail, err := f.st.ReadHistoryDetail(context.Background(), row.RequestID)
		if err != nil || len(detail.Attempts) != 1 || detail.Attempts[0].Provider != "b" {
			t.Fatalf("health prefix attempts = %+v, %v", detail.Attempts, err)
		}
		record, err := f.st.LoadAllocationRecord(context.Background(), row.RequestID)
		if err != nil || record == nil || record.Path == nil || len(record.Path.Nodes) != 1 {
			t.Fatalf("health prefix record = %+v, %v", record, err)
		}
	})

	t.Run("capacity skip", func(t *testing.T) {
		f := newAllocationAppFixture(t, allocationAppDocument([]routepolicy.Card{{Provider: "d"}, {Group: "pool"}}, allocationBalancedAB(), 2), 50*time.Millisecond)
		f.limitConcurrency("a", 2)
		f.limitConcurrency("b", 2)
		f.limitConcurrency("d", 1)
		aOccupant := f.occupy("other", "a", 1)
		defer aOccupant.Finish(capacity.Finish{})
		dOccupant := f.occupy("prefix", "d", 1)
		defer dOccupant.Finish(capacity.Finish{})
		f.transport.set(func(*http.Request) (*http.Response, error) { return hotResponse(200, hotOK), nil })
		started := time.Now()
		dispatch(t, f, "prefix-capacity")
		if elapsed := time.Since(started); elapsed > time.Second {
			t.Fatalf("capacity prefix waited on the legacy target: %v", elapsed)
		}
		if f.transport.count("b.invalid") != 1 || f.transport.count("d.invalid") != 0 || f.transport.count("a.invalid") != 0 {
			t.Fatalf("capacity prefix sends = %v", f.transport.hosts)
		}
		if row := f.requestRow("prefix-capacity"); row.AttemptCount != 1 {
			t.Fatalf("capacity prefix row = %+v", row)
		}
	})

	t.Run("consecutive legacy skips keep the original guard", func(t *testing.T) {
		f := newAllocationAppFixture(t, allocationAppDocument([]routepolicy.Card{{Provider: "d"}, {Provider: "c"}, {Group: "pool"}}, allocationBalancedAB(), 2), 50*time.Millisecond)
		f.limitConcurrency("a", 2)
		f.limitConcurrency("b", 2)
		f.limitConcurrency("c", 1)
		aOccupant := f.occupy("other", "a", 1)
		defer aOccupant.Finish(capacity.Finish{})
		cOccupant := f.occupy("other", "c", 1)
		defer cOccupant.Finish(capacity.Finish{})
		f.cooling("d", "60")
		f.transport.set(func(*http.Request) (*http.Response, error) { return hotResponse(200, hotOK), nil })
		dispatch(t, f, "prefix-consecutive")
		if f.transport.count("b.invalid") != 1 || f.transport.count("d.invalid") != 0 || f.transport.count("c.invalid") != 0 || f.transport.count("a.invalid") != 0 {
			t.Fatalf("consecutive prefix sends = %v", f.transport.hosts)
		}
		detail := f.history("prefix-consecutive")
		if len(detail.Attempts) != 1 || detail.Attempts[0].Provider != "b" {
			t.Fatalf("consecutive prefix attempts = %+v", detail.Attempts)
		}
	})

	t.Run("existing legacy attempt prefix survives", func(t *testing.T) {
		f := newAllocationAppFixture(t, allocationAppDocument([]routepolicy.Card{{Provider: "d"}, {Provider: "c"}, {Group: "pool"}}, allocationBalancedAB(), 2), 50*time.Millisecond)
		f.limitConcurrency("a", 2)
		f.limitConcurrency("b", 2)
		aOccupant := f.occupy("other", "a", 1)
		defer aOccupant.Finish(capacity.Finish{})
		f.cooling("c", "60")
		f.transport.set(func(r *http.Request) (*http.Response, error) {
			if r.URL.Host == "d.invalid" {
				return hotResponse(http.StatusServiceUnavailable, `{}`), nil
			}
			return hotResponse(200, hotOK), nil
		})
		dispatch(t, f, "prefix-legacy")
		if f.transport.count("d.invalid") != 1 || f.transport.count("c.invalid") != 0 || f.transport.count("b.invalid") != 1 || f.transport.count("a.invalid") != 0 {
			t.Fatalf("legacy prefix sends = %v", f.transport.hosts)
		}
		detail := f.history("prefix-legacy")
		if len(detail.Attempts) != 2 || detail.Attempts[0].Provider != "d" || detail.Attempts[1].Provider != "b" {
			t.Fatalf("legacy prefix attempts = %+v", detail.Attempts)
		}
		record, err := f.st.LoadAllocationRecord(context.Background(), detail.Request.RequestID)
		if err != nil || record == nil || len(record.Attempts) != 2 || record.Attempts[0].Scope != "legacy" || record.Attempts[1].Scope != "allocation" {
			t.Fatalf("legacy prefix record = %+v, %v", record, err)
		}
	})
}

// TestAllocationPrefixSkipCASRefresh forces the EntryAt admission to lose its
// entry CAS after the first selected member's credential was resolved. The
// loser refunds its pair, refreshes, rebuilds the same entry as the winner's
// bound target, and sends the new leaf through the original request.
func TestAllocationPrefixSkipCASRefresh(t *testing.T) {
	reached, release := make(chan struct{}), make(chan struct{})
	var armed atomic.Bool
	var stopped atomic.Bool
	f := newAllocationAppFixture(t, allocationAppDocument([]routepolicy.Card{{Provider: "d"}, {Group: "pool"}}, allocationBalancedAB(), 2), 50*time.Millisecond, func(s *seams) {
		real := s.resolveCredential
		s.resolveCredential = func(ctx context.Context, ref credentials.Ref) (string, error) {
			var key string
			var err error
			if real != nil {
				key, err = real(ctx, ref)
			} else {
				key, err = credentials.Resolve(ctx, ref)
			}
			if armed.Load() && key == "KEY_a" && stopped.CompareAndSwap(false, true) {
				close(reached)
				<-release
			}
			return key, err
		}
	})
	armed.Store(true)
	f.limitConcurrency("a", 2)
	f.limitConcurrency("b", 2)
	f.cooling("d", "60")
	f.transport.set(func(*http.Request) (*http.Response, error) { return hotResponse(200, hotOK), nil })
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	done := f.dispatchAsync(ctx, "prefix-cas")
	select {
	case <-reached:
	case res := <-done:
		t.Fatalf("prefix CAS finished before the credential window: status=%d err=%v hosts=%v", res.w.Code, res.err, f.transport.hosts)
	}
	f.seedBinding("prefix-cas", "pool", "provider", "b")
	close(release)
	res := <-done
	if res.err != nil || res.w.Code != http.StatusOK {
		t.Fatalf("prefix CAS: status=%d err=%v hosts=%v", res.w.Code, res.err, f.transport.hosts)
	}
	waitCompletionIdle(t, f.d.queue)
	if f.transport.count("a.invalid") != 0 || f.transport.count("b.invalid") != 1 || f.transport.count("d.invalid") != 0 {
		t.Fatalf("prefix CAS sends = %v", f.transport.hosts)
	}
	if f.requestCount("prefix-cas") != 1 {
		t.Fatalf("prefix CAS created another request: %d", f.requestCount("prefix-cas"))
	}
	for _, scope := range f.d.runtime.Capacity().Snapshot(0).Scopes {
		if scope.InFlight != 0 || scope.Waiting != 0 {
			t.Fatalf("prefix CAS leaked capacity: %+v", scope)
		}
	}
}
