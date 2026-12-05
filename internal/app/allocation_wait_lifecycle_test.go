package app

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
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

// allocationWaitLive reads this request's current live allocation observation.
// Before the first send it may be the only copy of the open wait.
func (f *allocationAppFixture) allocationWaitLive(sessionID string) (session.RuntimeObservation, bool) {
	f.t.Helper()
	hash := f.sessionHash(sessionID)
	for _, observation := range f.d.router.Observations() {
		if observation.SessionHMAC == hash && observation.EndpointID == "build" {
			return observation, observation.Allocation != nil
		}
	}
	return session.RuntimeObservation{}, false
}

func (f *allocationAppFixture) waitAllocationLiveState(sessionID, state string) session.RuntimeObservation {
	f.t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if observation, ok := f.allocationWaitLive(sessionID); ok && observation.Allocation.State == state {
			return observation
		}
		time.Sleep(time.Millisecond)
	}
	f.t.Fatalf("live allocation did not reach %s", state)
	return session.RuntimeObservation{}
}

func (f *allocationAppFixture) publishAllocationDocument(ctx context.Context, mutate func(*credentials.RouterDocument)) error {
	f.t.Helper()
	doc, err := credentials.ReadRouter(f.path)
	if err != nil {
		return err
	}
	mutate(&doc)
	if _, err := f.d.router.PutConfig(ctx, session.ConfigUpdate{
		BaseRevision: f.runtime.Load().Revision(), Models: doc.Models, Providers: doc.Providers,
		Links: doc.Links, Schedules: &doc.Schedules, Groups: &doc.Groups,
	}); err != nil {
		return err
	}
	f.d.syncHealthConfig()
	return nil
}

// requireNoCapacityLeak settles the completion queue and proves that no ticket,
// rate reservation or queued waiter survives the request.
func (f *allocationAppFixture) requireNoCapacityLeak() {
	f.t.Helper()
	waitCompletionIdle(f.t, f.d.queue)
	for _, scope := range f.d.runtime.Capacity().Snapshot(0).Scopes {
		if scope.InFlight != 0 || scope.Waiting != 0 {
			f.t.Fatalf("capacity leaked: %+v", scope)
		}
		for _, rate := range scope.Rates {
			if rate.Used != 0 || rate.UsedUnknown {
				f.t.Fatalf("rate reservation leaked: %+v", scope)
			}
		}
	}
}

// TestAllocationWaitExitRaces covers the three T21 ownership states around the
// capacity and HTTP 429 waits: not yet granted, granted but unsent, and a real
// send that keeps its original response lifecycle. A drain or cancellation
// closes the real interval once and never adds an upstream send.
func TestAllocationWaitExitRaces(t *testing.T) {
	t.Run("capacity wait publishes then drain refunds once", func(t *testing.T) {
		f := newAllocationAppFixture(t, allocationAppDocument([]routepolicy.Card{{Group: "pool"}}, allocationSequentialAB(), 2), 400*time.Millisecond)
		f.limitConcurrency("a", 1)
		f.seedBinding("drain", "pool", "provider", "a")
		occupant := f.occupy("other", "a", 1)
		released := false
		defer func() {
			if !released {
				occupant.Finish(capacity.Finish{})
			}
		}()
		drain := make(chan struct{})
		f.d.drainWake = drain
		done := f.dispatchAsync(context.Background(), "drain")
		f.waitCapacityWaiter()
		live := f.waitAllocationLiveState("drain", "waiting_capacity")
		if live.AllocationRequestID == "" || len(live.Allocation.Attempts) != 0 || live.Allocation.Path != nil {
			t.Fatalf("open capacity wait facts = %+v", live.Allocation)
		}
		close(drain)
		res := <-done
		var appErr *Error
		if res.err == nil || !errors.As(res.err, &appErr) || appErr.Code != "router_draining" ||
			res.w.Code != http.StatusServiceUnavailable {
			t.Fatalf("capacity drain: status=%d err=%v hosts=%v", res.w.Code, res.err, f.transport.hosts)
		}
		occupant.Finish(capacity.Finish{})
		released = true
		f.requireNoCapacityLeak()
		if f.transport.count("a.invalid") != 0 || f.transport.count("b.invalid") != 0 {
			t.Fatalf("capacity drain sent: %v", f.transport.hosts)
		}
		row := f.requestRow("drain")
		if row.Status != "cancelled" || row.AttemptCount != 0 || row.DispatchStarted == nil || *row.DispatchStarted {
			t.Fatalf("capacity drain row = %+v", row)
		}
		record, _, ok := f.allocationRecord("drain")
		if !ok || record.State != "invalidated" || len(record.Attempts) != 0 {
			t.Fatalf("capacity drain facts = %+v", record)
		}
		id := fakeHealthIdentity(t, f.d, "a", "m1", "KEY_a")
		ticket, gate := f.d.health.Reserve(id, f.d.health.NextIdentityObservation())
		if ticket == nil || gate.State != health.GateAllowed {
			if ticket != nil {
				abandonHealth(ticket)
			}
			t.Fatalf("capacity drain leaked a recovery owner: %+v", gate)
		}
		abandonHealth(ticket)
	})

	t.Run("429 drain closes its own interval without a resend", func(t *testing.T) {
		f := newAllocationAppFixture(t, allocationAppDocument([]routepolicy.Card{{Group: "pool"}}, allocationSequentialAB(), 2), time.Second, allocationRealClock)
		f.transport.set(func(*http.Request) (*http.Response, error) { return allocation429Response("1", ""), nil })
		drain := make(chan struct{})
		f.d.drainWake = drain
		done := f.dispatchAsync(context.Background(), "drain429")
		f.waitAllocationState("drain429", "waiting_429")
		close(drain)
		res := <-done
		var appErr *Error
		if res.err == nil || !errors.As(res.err, &appErr) || appErr.Code != "router_draining" ||
			res.w.Code != http.StatusServiceUnavailable {
			t.Fatalf("429 drain: status=%d err=%v hosts=%v", res.w.Code, res.err, f.transport.hosts)
		}
		f.requireNoCapacityLeak()
		if f.transport.count("a.invalid") != 1 || f.transport.count("b.invalid") != 0 {
			t.Fatalf("429 drain sent: %v", f.transport.hosts)
		}
		record, _, ok := f.allocationRecord("drain429")
		if !ok || len(record.Attempts) != 1 || allocation429Count(record) != 1 {
			t.Fatalf("429 drain facts = %+v", record)
		}
		if record.State == "waiting_429" || record.State == "waiting_capacity" {
			t.Fatalf("429 drain left an open wait: %+v", record)
		}
	})

	t.Run("429 publication removes the target without a member send", func(t *testing.T) {
		f := newAllocationAppFixture(t, allocationAppDocument([]routepolicy.Card{{Group: "pool"}}, allocationSequentialAB(), 2), time.Second, allocationRealClock)
		f.transport.set(func(*http.Request) (*http.Response, error) { return allocation429Response("1", ""), nil })
		done := f.dispatchAsync(context.Background(), "removed429")
		f.waitAllocationState("removed429", "waiting_429")
		if err := f.publishAllocationDocument(context.Background(), func(doc *credentials.RouterDocument) {
			doc.Groups[0].Members = []routepolicy.Card{{Provider: "b"}}
		}); err != nil {
			t.Fatalf("429 publication: %v", err)
		}
		res := <-done
		var appErr *Error
		if res.err == nil || !errors.As(res.err, &appErr) || appErr.Code != "config_changed" ||
			res.w.Code != http.StatusServiceUnavailable {
			t.Fatalf("429 publication: status=%d err=%v hosts=%v", res.w.Code, res.err, f.transport.hosts)
		}
		f.requireNoCapacityLeak()
		if f.transport.count("a.invalid") != 1 || f.transport.count("b.invalid") != 0 {
			t.Fatalf("429 publication moved the target: %v", f.transport.hosts)
		}
		record, _, ok := f.allocationRecord("removed429")
		if !ok || len(record.Attempts) != 1 || allocation429Count(record) != 1 {
			t.Fatalf("429 publication facts = %+v", record)
		}
		if record.State == "waiting_429" || record.State == "waiting_capacity" {
			t.Fatalf("429 publication left an open wait: %+v", record)
		}
	})

	t.Run("N1 capacity full is not health bypassed", func(t *testing.T) {
		groups := []routepolicy.Group{{ID: "pool", Name: "Pool", Kind: routepolicy.KindAllocation, Mode: "sequential",
			Members: []routepolicy.Card{{Provider: "a"}}}}
		f := newAllocationAppFixture(t, allocationAppDocument([]routepolicy.Card{{Group: "pool"}}, groups, 1), 200*time.Millisecond)
		f.limitConcurrency("a", 1)
		occupant := f.occupy("other", "a", 1)
		done := f.dispatchAsync(context.Background(), "n1-full")
		f.waitCapacityWaiter()
		f.clock.advance(250 * time.Millisecond)
		res := <-done
		occupant.Finish(capacity.Finish{})
		if res.err == nil || res.w.Code != http.StatusTooManyRequests || res.w.Header().Get("Retry-After") == "" {
			t.Fatalf("N1 capacity full: status=%d retry=%q err=%v hosts=%v", res.w.Code, res.w.Header().Get("Retry-After"), res.err, f.transport.hosts)
		}
		f.requireNoCapacityLeak()
		row := f.requestRow("n1-full")
		if row.AttemptCount != 0 {
			t.Fatalf("N1 capacity full wrote an attempt: %+v", row)
		}
	})
}

func TestAllocationWaitFreezesEffectiveWireAcrossPublication(t *testing.T) {
	for _, tc := range []struct {
		name   string
		keep   protocol.ID
		rotate bool
		wantOK bool
	}{
		{name: "preferred Chat removed", keep: protocol.OpenAIResponses, wantOK: true},
		{name: "effective Responses removed", keep: protocol.OpenAIChat},
		{name: "credential rotated", keep: protocol.OpenAIResponses, rotate: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			groups := []routepolicy.Group{{ID: "pool", Name: "Pool", Kind: routepolicy.KindAllocation, Mode: "sequential", Members: []routepolicy.Card{{Provider: "a"}}}}
			doc := allocationAppDocument([]routepolicy.Card{{Group: "pool"}}, groups, 1)
			doc.Providers[0].AdditionalProtocols = []protocol.ID{protocol.OpenAIResponses}
			limit := 1
			doc.Providers[0].Limits = &credentials.RouterLimits{Concurrency: &limit}
			f := newAllocationAppFixture(t, doc, 30*time.Second)
			chatEntered, releaseChat := make(chan struct{}), make(chan struct{})
			var entered sync.Once
			f.transport.set(func(req *http.Request) (*http.Response, error) {
				switch req.URL.Path {
				case "/v1/chat/completions":
					entered.Do(func() { close(chatEntered) })
					select {
					case <-releaseChat:
						return hotResponse(http.StatusOK, hotOK), nil
					case <-req.Context().Done():
						return nil, req.Context().Err()
					}
				case "/v1/responses":
					return selectedResponsesFixture(true, false, ""), nil
				default:
					return nil, errors.New("unexpected fake upstream path")
				}
			})
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			var dispatched sync.WaitGroup
			defer func() { cancel(); dispatched.Wait() }()
			dispatch := func(id string, source configured.RequestContext, body string) <-chan allocationDispatchResult {
				done := make(chan allocationDispatchResult, 1)
				dispatched.Go(func() {
					w := httptest.NewRecorder()
					err := f.d.DispatchRequest(ctx, w, source, http.Header{"X-Session-Id": {id}}, json.RawMessage(body))
					done <- allocationDispatchResult{w: w, err: err}
				})
				return done
			}
			chat := dispatch("held-chat", configured.RequestContext{Resource: "chat", Protocol: protocol.OpenAIChat}, `{"model":"build","messages":[{"role":"user","content":"hold Chat"}]}`)
			select {
			case <-chatEntered:
			case result := <-chat:
				t.Fatalf("Chat did not reach the upstream: %v", result.err)
			case <-ctx.Done():
				t.Fatal("Chat did not acquire capacity")
			}
			responses := dispatch("queued-responses", configured.RequestContext{Resource: "responses", Protocol: protocol.OpenAIResponses}, `{"model":"build","input":"wait for Chat"}`)
			f.waitCapacityWaiter()
			f.waitAllocationLiveState("queued-responses", "waiting_capacity")
			before := f.d.router.AllocationPublication()
			if err := f.publishAllocationDocument(ctx, func(doc *credentials.RouterDocument) {
				p := &doc.Providers[0]
				p.Protocol, p.AdditionalProtocols = tc.keep, []protocol.ID{}
				if tc.rotate {
					p.Auth = credentials.RouterAuth{Type: credentials.AuthTypeAPI, Key: "ROTATED_SYNTHETIC_KEY"}
				}
			}); err != nil {
				t.Fatal(err)
			}
			if after := f.d.router.AllocationPublication(); !slices.Equal(before.Epochs, after.Epochs) {
				t.Fatalf("wire/credential edit changed allocation epochs: %v -> %v", before.Epochs, after.Epochs)
			}
			if tc.wantOK {
				close(releaseChat)
			}
			result := <-responses
			if tc.wantOK {
				if result.err != nil || result.w.Code != http.StatusOK || !strings.Contains(result.w.Body.String(), "resp_fake") || f.transport.count("a.invalid") != 2 {
					t.Fatalf("retained Responses wire: status=%d err=%v sends=%d", result.w.Code, result.err, f.transport.count("a.invalid"))
				}
			} else {
				var appErr *Error
				if !errors.As(result.err, &appErr) || appErr.Code != "config_changed" || result.w.Code != http.StatusServiceUnavailable || f.transport.count("a.invalid") != 1 {
					t.Fatalf("invalidated Responses wire: status=%d err=%v sends=%d", result.w.Code, result.err, f.transport.count("a.invalid"))
				}
				close(releaseChat)
			}
			if result := <-chat; result.err != nil || result.w.Code != http.StatusOK {
				t.Fatalf("held Chat: status=%d err=%v", result.w.Code, result.err)
			}
			f.requireNoCapacityLeak()
		})
	}
}

// TestAllocationWaitCapacityHelper pins the C4 helper boundary directly: a
// queued tree wait returns exactly one ticket, or one terminal error with no
// ticket. The caller's deadline is passed through rather than reopened.
func TestAllocationWaitCapacityHelper(t *testing.T) {
	f := newAllocationAppFixture(t, allocationAppDocument([]routepolicy.Card{{Group: "pool"}}, allocationSequentialAB(), 2), time.Second)
	f.limitConcurrency("a", 1)
	spec := capacity.SelectWaitSpec{
		Holder: capacity.Holder{Session: "helper", Route: "build"},
		Root: capacity.SelectNode{Key: "a", Kind: "leaf",
			Want: &capacity.Want{Provider: "a", Model: "m1", Tokens: 1}},
	}
	deadline := f.d.now().Add(500 * time.Millisecond)

	t.Run("drain", func(t *testing.T) {
		occupant := f.occupy("other", "a", 1)
		defer occupant.Finish(capacity.Finish{})
		drain := make(chan struct{})
		f.d.drainWake = drain
		defer func() { f.d.drainWake = nil }()
		type result struct {
			pick   capacity.Selection
			ticket *capacity.Ticket
			err    error
		}
		done := make(chan result, 1)
		go func() {
			pick, ticket, err := f.d.waitAllocationCapacity(context.Background(), spec, deadline)
			done <- result{pick: pick, ticket: ticket, err: err}
		}()
		f.waitCapacityWaiter()
		close(drain)
		res := <-done
		if !errors.Is(res.err, errCapacityDraining) || res.ticket != nil || res.pick.Want.Provider != "" {
			t.Fatalf("drain result = %+v", res)
		}
	})

	t.Run("deadline", func(t *testing.T) {
		occupant := f.occupy("other", "a", 1)
		defer occupant.Finish(capacity.Finish{})
		done := make(chan error, 1)
		go func() {
			_, ticket, err := f.d.waitAllocationCapacity(context.Background(), spec, deadline)
			if ticket != nil {
				finishCapacity(ticket, capacity.Finish{})
				done <- errors.New("expired wait returned a ticket")
				return
			}
			done <- err
		}()
		f.waitCapacityWaiter()
		f.clock.advance(600 * time.Millisecond)
		if err := <-done; !errors.Is(err, capacity.ErrWaitExpired) {
			t.Fatalf("deadline result = %v", err)
		}
	})

	t.Run("grant or cancellation delivers once", func(t *testing.T) {
		for i := 0; i < 8; i++ {
			occupant := f.occupy("other", "a", 1)
			ctx, cancel := context.WithCancel(context.Background())
			type result struct {
				ticket *capacity.Ticket
				err    error
			}
			done := make(chan result, 1)
			go func() {
				_, ticket, err := f.d.waitAllocationCapacity(ctx, spec, f.d.now().Add(500*time.Millisecond))
				done <- result{ticket: ticket, err: err}
			}()
			f.waitCapacityWaiter()
			var wg sync.WaitGroup
			start := make(chan struct{})
			wg.Add(2)
			go func() {
				defer wg.Done()
				<-start
				occupant.Finish(capacity.Finish{})
			}()
			go func() {
				defer wg.Done()
				<-start
				cancel()
			}()
			close(start)
			res := <-done
			wg.Wait()
			cancel()
			switch {
			case res.ticket != nil && res.err != nil:
				finishCapacity(res.ticket, capacity.Finish{})
				t.Fatalf("iteration %d delivered a ticket and an error", i)
			case res.ticket != nil:
				finishCapacity(res.ticket, capacity.Finish{})
			case res.err == nil:
				t.Fatalf("iteration %d returned neither a ticket nor an error", i)
			}
			deadline := time.Now().Add(2 * time.Second)
			for {
				clean := true
				for _, scope := range f.d.runtime.Capacity().Snapshot(0).Scopes {
					if scope.InFlight != 0 || scope.Waiting != 0 {
						clean = false
						break
					}
				}
				if clean {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("iteration %d leaked capacity: %+v", i, f.d.runtime.Capacity().Snapshot(0).Scopes)
				}
				time.Sleep(time.Millisecond)
			}
		}
	})
}

// TestAllocationWaitFrozenTree keeps the admitted tree and binding frozen across
// a publication. A limits-only change only wakes and re-guards the same target;
// removing the target fails closed before any transport call.
func TestAllocationWaitFrozenTree(t *testing.T) {
	t.Run("limits publication keeps the bound target", func(t *testing.T) {
		f := newAllocationAppFixture(t, allocationAppDocument([]routepolicy.Card{{Group: "pool"}}, allocationSequentialAB(), 2), 2*time.Second)
		f.limitConcurrency("a", 1)
		f.seedBinding("frozen", "pool", "provider", "a")
		occupant := f.occupy("other", "a", 1)
		released := false
		defer func() {
			if !released {
				occupant.Finish(capacity.Finish{})
			}
		}()
		f.transport.set(func(*http.Request) (*http.Response, error) { return hotResponse(200, hotOK), nil })
		done := f.dispatchAsync(context.Background(), "frozen")
		f.waitCapacityWaiter()
		f.waitAllocationLiveState("frozen", "waiting_capacity")
		if err := f.publishAllocationDocument(context.Background(), func(doc *credentials.RouterDocument) {
			for i := range doc.Providers {
				if doc.Providers[i].ID == "b" {
					limit := 5
					doc.Providers[i].Limits = &credentials.RouterLimits{Concurrency: &limit}
				}
			}
		}); err != nil {
			t.Fatalf("limits publication: %v", err)
		}
		occupant.Finish(capacity.Finish{})
		released = true
		res := <-done
		if res.err != nil || res.w.Code != http.StatusOK {
			t.Fatalf("frozen limits: status=%d err=%v hosts=%v", res.w.Code, res.err, f.transport.hosts)
		}
		f.requireNoCapacityLeak()
		if f.transport.count("a.invalid") != 1 || f.transport.count("b.invalid") != 0 {
			t.Fatalf("limits publication moved the bound target: %v", f.transport.hosts)
		}
		record, _, ok := f.allocationRecord("frozen")
		if !ok || len(record.Attempts) != 1 || record.Attempts[0].Path == nil {
			t.Fatalf("frozen record = %+v", record)
		}
		state, err := f.st.LoadAllocationState(context.Background(), f.sessionHash("frozen"), "build")
		if err != nil || len(state.Bindings) != 1 || state.Bindings[0].Member != (store.AllocationMember{Kind: "provider", ID: "a"}) {
			t.Fatalf("frozen binding = %+v %v", state, err)
		}
	})

	t.Run("target removal wakes and fails closed", func(t *testing.T) {
		f := newAllocationAppFixture(t, allocationAppDocument([]routepolicy.Card{{Group: "pool"}}, allocationSequentialAB(), 2), 2*time.Second)
		f.limitConcurrency("a", 1)
		f.seedBinding("removed", "pool", "provider", "a")
		occupant := f.occupy("other", "a", 1)
		released := false
		defer func() {
			if !released {
				occupant.Finish(capacity.Finish{})
			}
		}()
		done := f.dispatchAsync(context.Background(), "removed")
		f.waitCapacityWaiter()
		f.waitAllocationLiveState("removed", "waiting_capacity")
		if err := f.publishAllocationDocument(context.Background(), func(doc *credentials.RouterDocument) {
			doc.Groups[0].Members = []routepolicy.Card{{Provider: "b"}}
		}); err != nil {
			t.Fatalf("target removal publication: %v", err)
		}
		// The publication only wakes the frozen waiter. The same bound target
		// must be re-guarded and rejected by the target/epoch fence before any
		// transport call once its capacity is free.
		occupant.Finish(capacity.Finish{})
		released = true
		res := <-done
		var appErr *Error
		if res.err == nil || !errors.As(res.err, &appErr) || appErr.Code != "config_changed" ||
			res.w.Code != http.StatusServiceUnavailable {
			t.Fatalf("target removal: status=%d err=%v hosts=%v", res.w.Code, res.err, f.transport.hosts)
		}
		f.requireNoCapacityLeak()
		if f.transport.count("a.invalid") != 0 || f.transport.count("b.invalid") != 0 || f.transport.count("c.invalid") != 0 {
			t.Fatalf("target removal sent: %v", f.transport.hosts)
		}
		row := f.requestRow("removed")
		if row.AttemptCount != 0 || row.DispatchStarted == nil || *row.DispatchStarted {
			t.Fatalf("target removal row = %+v", row)
		}
	})

	t.Run("target removal exits before the full occupant releases", func(t *testing.T) {
		// T21 review 2P2 probe: a ready publication removes the bound member
		// while that member is still full. The frozen owner must reject the
		// old tree immediately; it must not wait for the capacity deadline or
		// migrate to the surviving member.
		f := newAllocationAppFixture(t, allocationAppDocument([]routepolicy.Card{{Group: "pool"}}, allocationSequentialAB(), 2), time.Second)
		f.limitConcurrency("a", 1)
		f.seedBinding("removed-full", "pool", "provider", "a")
		occupant := f.occupy("other", "a", 1)
		released := false
		defer func() {
			if !released {
				occupant.Finish(capacity.Finish{})
			}
		}()
		done := f.dispatchAsync(context.Background(), "removed-full")
		f.waitCapacityWaiter()
		f.waitAllocationLiveState("removed-full", "waiting_capacity")
		if err := f.publishAllocationDocument(context.Background(), func(doc *credentials.RouterDocument) {
			doc.Groups[0].Members = []routepolicy.Card{{Provider: "b"}}
		}); err != nil {
			t.Fatalf("target removal publication: %v", err)
		}
		select {
		case res := <-done:
			var appErr *Error
			if res.err == nil || !errors.As(res.err, &appErr) || appErr.Code != "config_changed" ||
				res.w.Code != http.StatusServiceUnavailable {
				t.Fatalf("target removal while full: status=%d err=%v hosts=%v", res.w.Code, res.err, f.transport.hosts)
			}
			if f.transport.count("a.invalid") != 0 || f.transport.count("b.invalid") != 0 {
				t.Fatalf("target removal while full sent: %v", f.transport.hosts)
			}
			occupant.Finish(capacity.Finish{})
			released = true
			f.requireNoCapacityLeak()
			row := f.requestRow("removed-full")
			record, _, ok := f.allocationRecord("removed-full")
			if !ok || row.AttemptCount != 0 || row.DispatchStarted == nil || *row.DispatchStarted ||
				record.State != "invalidated" || record.Path != nil {
				t.Fatalf("target removal while full row=%+v record=%+v", row, record)
			}
		case <-time.After(250 * time.Millisecond):
			// Let the old waiter reach its deadline so the failure reports the
			// real refused-to-wake behavior instead of hanging the suite.
			f.clock.advance(2 * time.Second)
			res := <-done
			record, _, _ := f.allocationRecord("removed-full")
			t.Fatalf("invalidated request waited for capacity: status=%d err=%v sends a=%d b=%d state=%s reason=%s waits=%+v",
				res.w.Code, res.err, f.transport.count("a.invalid"), f.transport.count("b.invalid"),
				record.State, record.Reason, record.Waits)
		}
	})

	t.Run("new admission target removal exits before the full occupant releases", func(t *testing.T) {
		f := newAllocationAppFixture(t, allocationAppDocument([]routepolicy.Card{{Group: "pool"}}, allocationSequentialAB(), 2), time.Second)
		f.limitConcurrency("a", 1)
		f.limitConcurrency("b", 1)
		occupantA := f.occupy("other", "a", 1)
		occupantB := f.occupy("other2", "b", 1)
		released := false
		defer func() {
			if !released {
				occupantA.Finish(capacity.Finish{})
				occupantB.Finish(capacity.Finish{})
			}
		}()
		done := f.dispatchAsync(context.Background(), "new-removed-full")
		f.waitCapacityWaiter()
		f.waitAllocationLiveState("new-removed-full", "waiting_capacity")
		if err := f.publishAllocationDocument(context.Background(), func(doc *credentials.RouterDocument) {
			doc.Groups[0].Members = []routepolicy.Card{{Provider: "b"}}
		}); err != nil {
			t.Fatalf("new admission removal publication: %v", err)
		}
		select {
		case res := <-done:
			var appErr *Error
			if res.err == nil || !errors.As(res.err, &appErr) || appErr.Code != "config_changed" ||
				res.w.Code != http.StatusServiceUnavailable || f.transport.count("a.invalid") != 0 || f.transport.count("b.invalid") != 0 {
				t.Fatalf("new admission removal: status=%d err=%v hosts=%v", res.w.Code, res.err, f.transport.hosts)
			}
		case <-time.After(250 * time.Millisecond):
			f.clock.advance(2 * time.Second)
			<-done
			t.Fatalf("new admission removal waited for capacity deadline: hosts=%v", f.transport.hosts)
		}
		occupantA.Finish(capacity.Finish{})
		occupantB.Finish(capacity.Finish{})
		released = true
		f.requireNoCapacityLeak()
		record, _, ok := f.allocationRecord("new-removed-full")
		if !ok || record.State != "invalidated" || len(record.Attempts) != 0 {
			t.Fatalf("new admission removal record = %+v", record)
		}
	})

	t.Run("same-epoch limit release grants the bound target", func(t *testing.T) {
		// A rename/limit publication must not fail the wait closed: the same
		// bound member receives the freed slot under the original deadline.
		f := newAllocationAppFixture(t, allocationAppDocument([]routepolicy.Card{{Group: "pool"}}, allocationSequentialAB(), 2), 2*time.Second)
		f.limitConcurrency("a", 1)
		f.seedBinding("limit-release", "pool", "provider", "a")
		occupant := f.occupy("other", "a", 1)
		released := false
		defer func() {
			if !released {
				occupant.Finish(capacity.Finish{})
			}
		}()
		before := f.d.router.AllocationPublication()
		done := f.dispatchAsync(context.Background(), "limit-release")
		f.waitCapacityWaiter()
		f.waitAllocationLiveState("limit-release", "waiting_capacity")
		if err := f.publishAllocationDocument(context.Background(), func(doc *credentials.RouterDocument) {
			doc.Models[0].Name = "renamed model"
			for i := range doc.Providers {
				if doc.Providers[i].ID == "a" {
					limit := 2
					doc.Providers[i].Limits = &credentials.RouterLimits{Concurrency: &limit}
				}
			}
		}); err != nil {
			t.Fatalf("limit release publication: %v", err)
		}
		res := <-done
		if res.err != nil || res.w.Code != http.StatusOK {
			t.Fatalf("limit release: status=%d err=%v hosts=%v", res.w.Code, res.err, f.transport.hosts)
		}
		occupant.Finish(capacity.Finish{})
		released = true
		f.requireNoCapacityLeak()
		if f.transport.count("a.invalid") != 1 || f.transport.count("b.invalid") != 0 {
			t.Fatalf("limit release changed member: %v", f.transport.hosts)
		}
		after := f.d.router.AllocationPublication()
		if len(before.Epochs) != len(after.Epochs) {
			t.Fatalf("limit release changed epochs: before=%+v after=%+v", before.Epochs, after.Epochs)
		}
		for i := range before.Epochs {
			if before.Epochs[i] != after.Epochs[i] {
				t.Fatalf("limit release changed epoch %d: %+v -> %+v", i, before.Epochs[i], after.Epochs[i])
			}
		}
		state, err := f.st.LoadAllocationState(context.Background(), f.sessionHash("limit-release"), "build")
		if err != nil || len(state.Bindings) != 1 || state.Bindings[0].Member != (store.AllocationMember{Kind: "provider", ID: "a"}) {
			t.Fatalf("limit release binding = %+v %v", state, err)
		}
		record, _, ok := f.allocationRecord("limit-release")
		if !ok || len(record.Attempts) != 1 || record.Attempts[0].Path == nil {
			t.Fatalf("limit release record = %+v", record)
		}
	})
}

// TestAllocationWait429PublicationWake covers the HTTP 429 timer's publication
// exit. An invalid ready publication ends the wait at the actual elapsed
// interval, while a cosmetic publication keeps the original single timer and
// budget.
func TestAllocationWait429PublicationWake(t *testing.T) {
	t.Run("target removal exits far before a long hint", func(t *testing.T) {
		f := newAllocationAppFixture(t, allocationAppDocument([]routepolicy.Card{{Group: "pool"}}, allocationSequentialAB(), 2), 3*time.Second, allocationRealClock)
		f.transport.set(func(*http.Request) (*http.Response, error) { return allocation429Response("2", ""), nil })
		done := f.dispatchAsync(context.Background(), "429-wake")
		f.waitAllocationState("429-wake", "waiting_429")
		if err := f.publishAllocationDocument(context.Background(), func(doc *credentials.RouterDocument) {
			doc.Groups[0].Members = []routepolicy.Card{{Provider: "b"}}
		}); err != nil {
			t.Fatalf("429 publication: %v", err)
		}
		select {
		case res := <-done:
			var appErr *Error
			if res.err == nil || !errors.As(res.err, &appErr) || appErr.Code != "config_changed" ||
				res.w.Code != http.StatusServiceUnavailable {
				t.Fatalf("429 wake: status=%d err=%v hosts=%v", res.w.Code, res.err, f.transport.hosts)
			}
			f.requireNoCapacityLeak()
			if f.transport.count("a.invalid") != 1 || f.transport.count("b.invalid") != 0 {
				t.Fatalf("429 wake moved target: %v", f.transport.hosts)
			}
			record, _, ok := f.allocationRecord("429-wake")
			if !ok || len(record.Attempts) != 1 || allocation429Count(record) != 1 ||
				record.State == "waiting_429" || record.State == "waiting_capacity" {
				t.Fatalf("429 wake record = %+v", record)
			}
			if total := allocationWaitTotal(record, "upstream_429"); total >= 1500 {
				t.Fatalf("429 wake recorded the whole hint instead of the actual interval: %+v", record.Waits)
			}
		case <-time.After(500 * time.Millisecond):
			res := <-done
			record, _, _ := f.allocationRecord("429-wake")
			t.Fatalf("publication did not wake the 429 timer: status=%d err=%v sends a=%d b=%d state=%s waits=%+v",
				res.w.Code, res.err, f.transport.count("a.invalid"), f.transport.count("b.invalid"), record.State, record.Waits)
		}
	})

	t.Run("same-epoch publication keeps the original timer and budget", func(t *testing.T) {
		f := newAllocationAppFixture(t, allocationAppDocument([]routepolicy.Card{{Group: "pool"}}, allocationSequentialAB(), 2), 3*time.Second, allocationRealClock)
		var aCalls atomic.Int32
		f.transport.set(func(r *http.Request) (*http.Response, error) {
			if r.URL.Host == "a.invalid" && aCalls.Add(1) == 1 {
				return allocation429Response("1", ""), nil
			}
			return hotResponse(http.StatusOK, hotOK), nil
		})
		before := f.d.router.AllocationPublication()
		started := time.Now()
		done := f.dispatchAsync(context.Background(), "429-valid")
		f.waitAllocationState("429-valid", "waiting_429")
		if err := f.publishAllocationDocument(context.Background(), func(doc *credentials.RouterDocument) {
			doc.Models[0].Name = "renamed while waiting"
			for i := range doc.Providers {
				if doc.Providers[i].ID == "a" {
					limit := 2
					doc.Providers[i].Limits = &credentials.RouterLimits{Concurrency: &limit}
				}
			}
		}); err != nil {
			t.Fatalf("429 valid publication: %v", err)
		}
		res := <-done
		elapsed := time.Since(started)
		if res.err != nil || res.w.Code != http.StatusOK {
			t.Fatalf("429 valid publication: status=%d err=%v hosts=%v", res.w.Code, res.err, f.transport.hosts)
		}
		if elapsed < 900*time.Millisecond || elapsed > 1800*time.Millisecond {
			t.Fatalf("429 valid publication restarted or dropped the timer: %v", elapsed)
		}
		f.requireNoCapacityLeak()
		if f.transport.count("a.invalid") != 2 || f.transport.count("b.invalid") != 0 {
			t.Fatalf("429 valid publication sends = %v", f.transport.hosts)
		}
		record, _, ok := f.allocationRecord("429-valid")
		if !ok || len(record.Attempts) != 2 || allocation429Count(record) != 1 {
			t.Fatalf("429 valid publication record = %+v", record)
		}
		if total := allocationWaitTotal(record, "upstream_429"); total < 900 || total >= 1800 {
			t.Fatalf("429 valid publication wait = %+v", record.Waits)
		}
		for _, attempt := range record.Attempts {
			if attempt.Scope != "allocation" || attempt.Path == nil {
				t.Fatalf("429 valid publication attempt = %+v", record.Attempts)
			}
		}
		after := f.d.router.AllocationPublication()
		if len(before.Epochs) != len(after.Epochs) {
			t.Fatalf("429 valid publication changed epochs: before=%+v after=%+v", before.Epochs, after.Epochs)
		}
		for i := range before.Epochs {
			if before.Epochs[i] != after.Epochs[i] {
				t.Fatalf("429 valid publication changed epoch %d: %+v -> %+v", i, before.Epochs[i], after.Epochs[i])
			}
		}
	})
}

// TestAllocationWaitNoLockedIO proves a blocking wait holds no decision,
// session or database transaction: another writer, a publication and an
// unrelated SQLite writer all proceed until the request is woken.
func TestAllocationWaitNoLockedIO(t *testing.T) {
	f := newAllocationAppFixture(t, allocationAppDocument([]routepolicy.Card{{Group: "pool"}}, allocationSequentialAB(), 2), 2*time.Second)
	f.limitConcurrency("a", 1)
	f.seedBinding("unlocked", "pool", "provider", "a")
	occupant := f.occupy("other", "a", 1)
	released := false
	defer func() {
		if !released {
			occupant.Finish(capacity.Finish{})
		}
	}()
	drain := make(chan struct{})
	f.d.drainWake = drain
	done := f.dispatchAsync(context.Background(), "unlocked")
	f.waitCapacityWaiter()
	f.waitAllocationLiveState("unlocked", "waiting_capacity")

	if !f.d.runtime.DecisionRW.TryLock() {
		t.Fatal("decision lock was held across the capacity wait")
	}
	f.d.runtime.DecisionRW.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	conn, err := f.db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		t.Fatalf("database writer was blocked across the wait: %v", err)
	}
	if _, err := conn.ExecContext(ctx, "ROLLBACK"); err != nil {
		t.Fatal(err)
	}

	published := make(chan error, 1)
	go func() {
		published <- f.publishAllocationDocument(ctx, func(doc *credentials.RouterDocument) {
			for i := range doc.Providers {
				if doc.Providers[i].ID == "b" {
					limit := 7
					doc.Providers[i].Limits = &credentials.RouterLimits{Concurrency: &limit}
				}
			}
		})
	}()
	select {
	case err := <-published:
		if err != nil {
			t.Fatalf("publication during wait: %v", err)
		}
	case <-ctx.Done():
		t.Fatal("publication was blocked across the capacity wait")
	}
	if phase := f.d.router.AllocationPublication().Phase; phase != session.AllocationPublicationReady {
		t.Fatalf("publication phase after wait = %s", phase)
	}

	close(drain)
	res := <-done
	occupant.Finish(capacity.Finish{})
	released = true
	if res.err == nil || res.w.Code != http.StatusServiceUnavailable {
		t.Fatalf("unlocked drain: status=%d err=%v hosts=%v", res.w.Code, res.err, f.transport.hosts)
	}
	f.requireNoCapacityLeak()
}

// TestAllocationWaitPendingPublicationEntry proves an admitted request does
// not treat a pending publication as a grantable capacity state. The old
// helper took and refunded a free ticket around the pending check, so the
// request could spin until a publication settled; it must wait for the
// publication bridge or the original capacity deadline instead.
func TestAllocationWaitPendingPublicationEntry(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	var block atomic.Bool
	var once sync.Once
	f := newAllocationAppFixture(t, allocationAppDocument([]routepolicy.Card{{Group: "pool"}}, allocationSequentialAB(), 2), time.Second, func(s *seams) {
		realValidate := s.validateCandidate
		s.validateCandidate = func(view *configured.View) error {
			if block.Load() {
				once.Do(func() { close(entered) })
				<-release
			}
			if realValidate != nil {
				return realValidate(view)
			}
			return nil
		}
	})
	hash := f.sessionHash("pending")
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	sel, _, grant, err := f.d.beginAllocation(ctx, "build", hash, mustFailoverValidated(t), f.d.now())
	if err != nil || sel == nil || grant == nil {
		t.Fatalf("begin allocation: sel=%v grant=%v err=%v", sel, grant, err)
	}
	capacityTicket, healthTicket := grant.take()
	finishCapacity(capacityTicket, capacity.Finish{})
	abandonHealth(healthTicket)
	defer func() { f.d.router.End(sel, f.d.now(), nil, false) }()

	block.Store(true)
	published := make(chan error, 1)
	go func() {
		published <- f.publishAllocationDocument(context.Background(), func(doc *credentials.RouterDocument) {
			doc.Models[0].Name = "pending hold"
		})
	}()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("publication did not reach the pending barrier")
	}
	if phase := f.d.router.AllocationPublication().Phase; phase != session.AllocationPublicationPending {
		t.Fatalf("publication phase at the barrier = %s", phase)
	}
	released := false
	defer func() {
		if !released {
			close(release)
		}
	}()

	type result struct {
		pick   capacity.Selection
		ticket *capacity.Ticket
		full   *capacity.Full
		err    error
	}
	done := make(chan result, 1)
	deadline := f.d.now().Add(100 * time.Millisecond)
	go func() {
		pick, ticket, full, err := f.d.selectAllocationCapacity(context.Background(),
			capacity.SelectNode{Key: "a", Kind: "leaf", Want: &capacity.Want{Provider: "a", Model: "m1", Tokens: 1}},
			"build", hash, deadline, 1, sel.AllocationFacts(), f.d.allocationWaitGuard(nil, sel))
		done <- result{pick: pick, ticket: ticket, full: full, err: err}
	}()
	select {
	case res := <-done:
		if res.ticket != nil {
			finishCapacity(res.ticket, capacity.Finish{})
			close(release)
			released = true
			<-published
			t.Fatalf("pending publication returned a capacity ticket before settling")
		}
		var appErr *Error
		if res.err == nil || res.full != nil || !errors.As(res.err, &appErr) || appErr.Code != "config_changed" {
			close(release)
			released = true
			<-published
			t.Fatalf("pending publication result = %+v", res)
		}
	case <-time.After(time.Second):
		close(release)
		released = true
		<-published
		res := <-done
		if res.ticket != nil {
			finishCapacity(res.ticket, capacity.Finish{})
		}
		t.Fatalf("pending publication was not bounded by the original deadline: %+v", res)
	}
	close(release)
	released = true
	if err := <-published; err != nil {
		t.Fatalf("publication after the pending wait: %v", err)
	}
	if phase := f.d.router.AllocationPublication().Phase; phase != session.AllocationPublicationReady {
		t.Fatalf("publication phase after the pending wait = %s", phase)
	}
	f.requireNoCapacityLeak()
}

// TestAllocationWait429FirstAuthorityCheck proves the 429 timer rechecks an
// already-published frozen authority before sleeping. A ready invalid state
// must close the wait immediately with no timer interval or budget charge; a
// ready valid state keeps the original single timer.
func TestAllocationWait429FirstAuthorityCheck(t *testing.T) {
	prepare := func(t *testing.T, sessionID string) (*allocationAppFixture, *session.RequestSelection) {
		t.Helper()
		f := newAllocationAppFixture(t, allocationAppDocument([]routepolicy.Card{{Group: "pool"}}, allocationSequentialAB(), 2), time.Second, allocationRealClock)
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		sel, _, grant, err := f.d.beginAllocation(ctx, "build", f.sessionHash(sessionID), mustFailoverValidated(t), f.d.now())
		if err != nil || sel == nil || grant == nil {
			t.Fatalf("begin allocation: sel=%v grant=%v err=%v", sel, grant, err)
		}
		capacityTicket, healthTicket := grant.take()
		finishCapacity(capacityTicket, capacity.Finish{})
		abandonHealth(healthTicket)
		t.Cleanup(func() { f.d.router.End(sel, f.d.now(), nil, false) })
		return f, sel
	}

	t.Run("ready invalid exits without a timer", func(t *testing.T) {
		f, sel := prepare(t, "429-first-invalid")
		if err := f.publishAllocationDocument(context.Background(), func(doc *credentials.RouterDocument) {
			doc.Groups[0].Members = []routepolicy.Card{{Provider: "b"}}
		}); err != nil {
			t.Fatalf("publication: %v", err)
		}
		budget := retry429Budget{}
		started := time.Now()
		interval, err := f.d.waitAllocation429Measured(context.Background(), sel, 400*time.Millisecond, &budget, f.d.allocationWaitGuard(nil, sel))
		elapsed := time.Since(started)
		var appErr *Error
		if err == nil || !errors.As(err, &appErr) || appErr.Code != "config_changed" {
			t.Fatalf("ready invalid first check = %v", err)
		}
		if interval != (allocation429WaitInterval{}) || !interval.started.IsZero() {
			t.Fatalf("ready invalid first check started a timer: %+v", interval)
		}
		if elapsed >= 200*time.Millisecond {
			t.Fatalf("ready invalid first check slept %v", elapsed)
		}
		if budget.remaining() != retry429BudgetCap {
			t.Fatalf("ready invalid first check charged the budget: %+v", budget)
		}
	})

	t.Run("ready valid keeps the original timer", func(t *testing.T) {
		f, sel := prepare(t, "429-first-valid")
		budget := retry429Budget{}
		started := time.Now()
		interval, err := f.d.waitAllocation429Measured(context.Background(), sel, 80*time.Millisecond, &budget, f.d.allocationWaitGuard(nil, sel))
		elapsed := time.Since(started)
		if err != nil {
			t.Fatalf("ready valid first check = %v", err)
		}
		if interval.started.IsZero() || interval.elapsed < 50*time.Millisecond {
			t.Fatalf("ready valid first check lost the timer: %+v", interval)
		}
		if elapsed < 50*time.Millisecond || elapsed > 400*time.Millisecond {
			t.Fatalf("ready valid first check elapsed = %v", elapsed)
		}
		if budget.remaining() >= retry429BudgetCap {
			t.Fatalf("ready valid first check did not charge the waited interval: %+v", budget)
		}
	})
}

// TestAllocationWaitPhaseGuardRace pauses only scheduling around the real
// authority guard: a cosmetic publication becomes pending after the ready read.
// A stale guard error must not reject that request, even if ready is restored
// before the error returns. Stable invalid authority must still fail closed.
func TestAllocationWaitPhaseGuardRace(t *testing.T) {
	for _, kind := range []string{"capacity", "429"} {
		for _, outcome := range []string{"pending then valid", "pending on running wait", "ready before guard returns", "stable invalid", "invalid after successful guard", "pending cancel", "pending deadline"} {
			// Keep the scenario in one closure so the pending-to-ready 429
			// case below can reuse it inside a synctest bubble.
			run := func(t *testing.T) {
				pubEntered, pubRelease := make(chan struct{}), make(chan struct{})
				var block atomic.Bool
				var enteredOnce, releaseOnce sync.Once
				f := newAllocationAppFixture(t, allocationAppDocument([]routepolicy.Card{{Group: "pool"}}, allocationSequentialAB(), 2), time.Second, allocationRealClock, func(s *seams) {
					realValidate := s.validateCandidate
					s.validateCandidate = func(view *configured.View) error {
						if block.Load() {
							enteredOnce.Do(func() { close(pubEntered) })
							<-pubRelease
						}
						if realValidate != nil {
							return realValidate(view)
						}
						return nil
					}
				})
				f.limitConcurrency("a", 1)
				ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				defer cancel()
				sel, _, grant, err := f.d.beginAllocation(ctx, "build", f.sessionHash("phase-race"), mustFailoverValidated(t), f.d.now())
				if err != nil {
					t.Fatal(err)
				}
				c, h := grant.take()
				finishCapacity(c, capacity.Finish{})
				abandonHealth(h)
				defer f.d.router.End(sel, f.d.now(), nil, false)
				occupant := f.occupy("other", "a", 1)
				defer occupant.Finish(capacity.Finish{})

				guardEntered, guardRelease, guardReturn := make(chan struct{}), make(chan struct{}), make(chan struct{})
				guardResult := make(chan error, 1)
				actual := f.d.allocationWaitGuard(nil, sel)
				var calls atomic.Int32
				initialChecked := make(chan struct{})
				gateCall := int32(1)
				if outcome == "pending on running wait" {
					gateCall = 2
				}
				guard := func() error {
					n := calls.Add(1)
					first := n == gateCall
					if first {
						close(guardEntered)
						<-guardRelease
					}
					err := actual()
					if first {
						guardResult <- err
						<-guardReturn
					} else if n == 1 {
						close(initialChecked)
					}
					return err
				}
				type result struct {
					pick     capacity.Selection
					ticket   *capacity.Ticket
					interval allocation429WaitInterval
					budget   retry429Budget
					err      error
				}
				done := make(chan result, 1)
				delay := 200 * time.Millisecond
				if outcome == "pending on running wait" {
					// Leave room for two real publications under the race detector;
					// staying pending past readyAt is a legitimate deadline exit.
					delay = 750 * time.Millisecond
				}
				if outcome == "stable invalid" || outcome == "invalid after successful guard" {
					delay = time.Second
				}
				deadline := f.d.now().Add(delay)
				waitStarted := time.Now()
				go func() {
					var res result
					if kind == "capacity" {
						res.pick, res.ticket, res.err = f.d.waitAllocationCapacityGuarded(ctx, capacity.SelectWaitSpec{
							Holder: capacity.Holder{Session: sel.SessionHMAC, Route: "build"},
							Root:   capacity.SelectNode{Key: "a", Kind: "leaf", Want: &capacity.Want{Provider: "a", Model: "m1", Tokens: 1}},
						}, deadline, guard)
					} else {
						res.interval, res.err = f.d.waitAllocation429Measured(ctx, sel, delay, &res.budget, guard)
					}
					done <- res
				}()
				if outcome == "pending on running wait" {
					<-initialChecked
					if kind == "capacity" {
						f.waitCapacityWaiter()
					} else {
						<-time.After(400 * time.Millisecond)
					}
					if err := f.publishAllocationDocument(ctx, func(doc *credentials.RouterDocument) { doc.Models[0].Name = "wake running wait" }); err != nil {
						t.Fatal(err)
					}
				}
				<-guardEntered
				phaseGuardAt := time.Now()
				if outcome == "invalid after successful guard" {
					close(guardRelease)
					if err := <-guardResult; err != nil {
						t.Fatalf("original ready guard: %v", err)
					}
				}
				block.Store(true)
				published := make(chan error, 1)
				go func() {
					published <- f.publishAllocationDocument(context.Background(), func(doc *credentials.RouterDocument) {
						doc.Models[0].Name = "cosmetic phase race"
						if outcome == "stable invalid" || outcome == "invalid after successful guard" {
							doc.Groups[0].Members = []routepolicy.Card{{Provider: "b"}}
						}
					})
				}()
				defer releaseOnce.Do(func() { close(pubRelease) })
				<-pubEntered
				if phase := f.d.router.AllocationPublication().Phase; phase != session.AllocationPublicationPending {
					t.Fatalf("barrier phase = %s", phase)
				}
				if outcome != "invalid after successful guard" {
					close(guardRelease)
					if err := <-guardResult; err == nil {
						t.Fatal("real authority guard did not observe pending")
					}
				}
				settle := func() {
					t.Helper()
					releaseOnce.Do(func() { close(pubRelease) })
					if err := <-published; err != nil {
						t.Fatalf("publication: %v", err)
					}
				}
				if outcome == "ready before guard returns" || outcome == "stable invalid" || outcome == "invalid after successful guard" {
					settle()
				}
				close(guardReturn)
				var res result
				if outcome == "pending then valid" || outcome == "pending on running wait" || outcome == "pending cancel" {
					select {
					case res = <-done:
						settle()
						finishCapacity(res.ticket, capacity.Finish{})
						t.Fatalf("temporary ready->pending rejected request before settling: %v", res.err)
					case <-time.After(20 * time.Millisecond):
					}
					if n := calls.Load(); n > gateCall+1 {
						t.Errorf("guard busy-looped while publication stayed pending: %d calls", n)
					}
				}
				switch outcome {
				case "pending then valid", "pending on running wait":
					settle()
				case "pending cancel":
					cancel()
				}
				if outcome == "pending then valid" || outcome == "pending on running wait" || outcome == "ready before guard returns" {
					if err := actual(); err != nil {
						t.Fatalf("settled cosmetic authority: %v", err)
					}
					if kind == "capacity" {
						occupant.Finish(capacity.Finish{})
					}
				}
				completionBound := 400 * time.Millisecond
				if outcome == "pending on running wait" {
					completionBound = delay + 200*time.Millisecond
				}
				select {
				case res = <-done:
				case <-time.After(completionBound):
					cancel()
					if outcome == "pending deadline" || outcome == "pending cancel" {
						settle()
					}
					res = <-done
					finishCapacity(res.ticket, capacity.Finish{})
					t.Fatalf("wait did not finish on original timer/deadline: %v", res.err)
				}
				finishCapacity(res.ticket, capacity.Finish{})
				switch outcome {
				case "pending then valid", "pending on running wait", "ready before guard returns":
					if res.err != nil || kind == "capacity" && (res.ticket == nil || res.pick.Want.Provider != "a") {
						t.Errorf("valid settled wait: err=%v result=%+v", res.err, res)
					}
				case "pending cancel":
					if !errors.Is(res.err, context.Canceled) || res.ticket != nil {
						t.Errorf("pending cancel: %+v", res)
					}
					settle()
				default:
					if allocationCode(res.err) != "config_changed" || res.ticket != nil {
						t.Errorf("invalid/deadline wait: %+v", res)
					}
					if outcome == "pending deadline" {
						if elapsed := time.Since(waitStarted); elapsed < delay {
							t.Errorf("pending wait rejected before original deadline: %v", elapsed)
						}
						settle()
					}
				}
				if kind == "429" && outcome != "stable invalid" && outcome != "invalid after successful guard" {
					if res.interval.started.IsZero() || res.budget.used != res.interval.elapsed {
						t.Errorf("429 interval and budget diverged: %+v", res)
					}
					if outcome != "pending cancel" && res.interval.elapsed < delay {
						t.Errorf("429 wait dropped original timer: %+v", res.interval)
					}
					if outcome == "pending on running wait" && (!res.interval.started.Before(phaseGuardAt) || res.interval.elapsed >= delay+300*time.Millisecond) {
						t.Errorf("publication restarted the running timer: %+v", res.interval)
					}
				}
				occupant.Finish(capacity.Finish{})
				f.requireNoCapacityLeak()
				if f.transport.count("a.invalid") != 0 || f.transport.count("b.invalid") != 0 {
					t.Fatal("wait helper sent an upstream request")
				}
			}
			t.Run(kind+"/"+outcome, func(t *testing.T) {
				if kind == "429" && outcome == "pending then valid" {
					// The stale pending guard error is returned before the
					// publication settles. A fake clock keeps that ordering
					// from losing to real publication I/O on a loaded host
					// before the wait's original 200ms timer fires.
					synctest.Test(t, run)
					return
				}
				run(t)
			})
		}
	}
}
