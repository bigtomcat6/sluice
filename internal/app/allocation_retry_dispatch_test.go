package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"sluice/internal/capacity"
	"sluice/internal/health"
	"sluice/internal/routepolicy"
	"sluice/internal/store"
)

// allocationRealClock keeps the dispatcher, health tracker and capacity timer
// on the same wall clock for T20. The waits in these tests are at least the
// health policy's one-second floor; no test sleeps out the shared 60 s budget.
func allocationRealClock(s *seams) {
	s.now = time.Now
	s.afterFunc = func(d time.Duration, fn func()) func() {
		timer := time.AfterFunc(d, fn)
		return func() { timer.Stop() }
	}
}

func allocation429Response(retryAfter, reset string) *http.Response {
	resp := hotResponse(http.StatusTooManyRequests, `{}`)
	if retryAfter != "" {
		resp.Header.Set("Retry-After", retryAfter)
	}
	if reset != "" {
		resp.Header.Set("x-ratelimit-reset-tokens", reset)
	}
	return resp
}

type allocationErrorReader struct{}

func (allocationErrorReader) Read([]byte) (int, error) {
	return 0, errors.New("synthetic read failure")
}

func (f *allocationAppFixture) allocationRecord(sessionID string) (store.AllocationRecord, string, bool) {
	f.t.Helper()
	var id string
	err := f.db.QueryRow(`SELECT request_id FROM request_records WHERE session_hash=? AND endpoint_id='build' ORDER BY started_at_ms DESC LIMIT 1`, f.sessionHash(sessionID)).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return store.AllocationRecord{}, "", false
	}
	if err != nil {
		f.t.Fatal(err)
	}
	record, err := f.st.LoadAllocationRecord(context.Background(), id)
	if err != nil {
		f.t.Fatal(err)
	}
	if record == nil {
		return store.AllocationRecord{}, id, false
	}
	return *record, id, true
}

func (f *allocationAppFixture) waitAllocationState(sessionID, state string) store.AllocationRecord {
	f.t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if record, _, ok := f.allocationRecord(sessionID); ok && record.State == state {
			return record
		}
		time.Sleep(2 * time.Millisecond)
	}
	f.t.Fatalf("allocation record did not reach %s", state)
	return store.AllocationRecord{}
}

func (f *allocationAppFixture) waitAllocationWaiter() {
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
	f.t.Fatal("no allocation retry capacity waiter registered")
}

func allocation429Count(record store.AllocationRecord) int {
	n := 0
	for _, wait := range record.Waits {
		if wait.Kind == "upstream_429" {
			n++
		}
	}
	return n
}

func allocationWaitTotal(record store.AllocationRecord, kind string) int64 {
	var total int64
	for _, wait := range record.Waits {
		if wait.Kind == kind {
			total += wait.ElapsedMS
		}
	}
	return total
}

func TestUnlimitedAllocationAttemptsDoNotResendShort429(t *testing.T) {
	f := newAllocationAppFixture(t, allocationAppDocument([]routepolicy.Card{{Group: "pool"}}, allocationSequentialAB(), routepolicy.UnlimitedAttempts), time.Second, allocationRealClock)
	f.transport.set(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "a.invalid" {
			return allocation429Response("1", ""), nil
		}
		return hotResponse(http.StatusOK, hotOK), nil
	})
	w, err := f.dispatch("unlimited")
	if err != nil || w.Code != http.StatusOK || f.transport.count("a.invalid") != 1 || f.transport.count("b.invalid") != 1 {
		t.Fatalf("status=%d sends=%v err=%v", w.Code, f.transport.hosts, err)
	}
	waitCompletionIdle(t, f.d.queue)
	record, _, ok := f.allocationRecord("unlimited")
	if !ok || len(record.Attempts) != 2 || allocation429Count(record) != 0 {
		t.Fatalf("allocation record: %+v", record)
	}
}

// TestAllocation429SharedBudgets pins the send-count contract: N=1 never waits
// or resends, N=2 spends its two sends on A then A, and N=4 spends at most four
// real sends with only three real 429 waits. No reliable hint and an unaffordable
// hint both fall back without sleeping for the shared budget.
func TestAllocation429SharedBudgets(t *testing.T) {
	t.Run("N1 does not wait or resend", func(t *testing.T) {
		f := newAllocationAppFixture(t, allocationAppDocument([]routepolicy.Card{{Group: "pool"}}, allocationSequentialAB(), 1), 500*time.Millisecond, allocationRealClock)
		f.transport.set(func(*http.Request) (*http.Response, error) { return allocation429Response("1", ""), nil })
		started := time.Now()
		w, err := f.dispatch("n1")
		if err == nil || w.Code != http.StatusTooManyRequests {
			t.Fatalf("N1 429: status=%d err=%v hosts=%v", w.Code, err, f.transport.hosts)
		}
		if elapsed := time.Since(started); elapsed > 500*time.Millisecond {
			t.Fatalf("N1 waited for a retry: %v", elapsed)
		}
		waitCompletionIdle(t, f.d.queue)
		if f.transport.count("a.invalid") != 1 || f.transport.count("b.invalid") != 0 {
			t.Fatalf("N1 sends = %v", f.transport.hosts)
		}
		record, _, ok := f.allocationRecord("n1")
		if !ok || allocation429Count(record) != 0 || len(record.Attempts) != 1 {
			t.Fatalf("N1 record = %+v", record)
		}
	})

	t.Run("N2 resends the same provider", func(t *testing.T) {
		f := newAllocationAppFixture(t, allocationAppDocument([]routepolicy.Card{{Group: "pool"}}, allocationSequentialAB(), 2), time.Second, allocationRealClock)
		var aCalls atomic.Int32
		f.transport.set(func(r *http.Request) (*http.Response, error) {
			if r.URL.Host == "a.invalid" {
				if aCalls.Add(1) == 1 {
					return allocation429Response("1", ""), nil
				}
				return hotResponse(200, hotOK), nil
			}
			return hotResponse(200, hotOK), nil
		})
		started := time.Now()
		w, err := f.dispatch("n2")
		if err != nil || w.Code != http.StatusOK {
			t.Fatalf("N2 429->A: status=%d err=%v hosts=%v", w.Code, err, f.transport.hosts)
		}
		if elapsed := time.Since(started); elapsed < 900*time.Millisecond {
			t.Fatalf("N2 retried before the health/hint gate: %v", elapsed)
		}
		waitCompletionIdle(t, f.d.queue)
		if f.transport.count("a.invalid") != 2 || f.transport.count("b.invalid") != 0 {
			t.Fatalf("N2 sends = %v", f.transport.hosts)
		}
		record, id, ok := f.allocationRecord("n2")
		if !ok || len(record.Attempts) != 2 || allocation429Count(record) != 1 || allocationWaitTotal(record, "upstream_429") < 900 {
			t.Fatalf("N2 record = %+v (id %s)", record, id)
		}
		for _, attempt := range record.Attempts {
			if attempt.Scope != "allocation" || attempt.Path == nil {
				t.Fatalf("N2 attempt evidence = %+v", record.Attempts)
			}
		}
		detail, err := f.st.ReadHistoryDetail(context.Background(), id)
		if err != nil || len(detail.Attempts) != 2 || detail.Attempts[0].Provider != "a" || detail.Attempts[1].Provider != "a" {
			t.Fatalf("N2 history = %+v %v", detail.Attempts, err)
		}
		for _, attempt := range detail.Attempts {
			if attempt.DispatchStarted == nil || !*attempt.DispatchStarted {
				t.Fatalf("N2 attempt lost its send evidence: %+v", detail.Attempts)
			}
		}
	})

	t.Run("N4 caps sends and waits", func(t *testing.T) {
		f := newAllocationAppFixture(t, allocationAppDocument([]routepolicy.Card{{Group: "pool"}}, allocationSequentialAB(), 4), 2*time.Second, allocationRealClock)
		f.transport.set(func(*http.Request) (*http.Response, error) { return allocation429Response("1", ""), nil })
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		w, err := f.dispatchContext(ctx, "n4")
		if err == nil || w.Code != http.StatusTooManyRequests {
			t.Fatalf("N4 429s: status=%d err=%v hosts=%v", w.Code, err, f.transport.hosts)
		}
		waitCompletionIdle(t, f.d.queue)
		if f.transport.count("a.invalid") != 4 || f.transport.count("b.invalid") != 0 {
			t.Fatalf("N4 sends = %v", f.transport.hosts)
		}
		record, _, ok := f.allocationRecord("n4")
		if !ok || len(record.Attempts) != 4 || allocation429Count(record) != 3 {
			t.Fatalf("N4 record = %+v", record)
		}
		if total := allocationWaitTotal(record, "upstream_429"); total < 2700 || total > 60000 {
			t.Fatalf("N4 429 wait total = %d", total)
		}
	})

	t.Run("no reliable hint falls back immediately", func(t *testing.T) {
		f := newAllocationAppFixture(t, allocationAppDocument([]routepolicy.Card{{Group: "pool"}}, allocationSequentialAB(), 2), time.Second, allocationRealClock)
		f.transport.set(func(r *http.Request) (*http.Response, error) {
			if r.URL.Host == "a.invalid" {
				return allocation429Response("", ""), nil
			}
			return hotResponse(200, hotOK), nil
		})
		started := time.Now()
		w, err := f.dispatch("nohint")
		if err != nil || w.Code != http.StatusOK {
			t.Fatalf("no hint: status=%d err=%v hosts=%v", w.Code, err, f.transport.hosts)
		}
		if elapsed := time.Since(started); elapsed > 900*time.Millisecond {
			t.Fatalf("no hint waited: %v", elapsed)
		}
		waitCompletionIdle(t, f.d.queue)
		if f.transport.count("a.invalid") != 1 || f.transport.count("b.invalid") != 1 {
			t.Fatalf("no hint sends = %v", f.transport.hosts)
		}
		if record, _, _ := f.allocationRecord("nohint"); allocation429Count(record) != 0 {
			t.Fatalf("no hint invented a wait: %+v", record.Waits)
		}
	})

	t.Run("unaffordable hint falls back without sleeping", func(t *testing.T) {
		f := newAllocationAppFixture(t, allocationAppDocument([]routepolicy.Card{{Group: "pool"}}, allocationSequentialAB(), 2), time.Second, allocationRealClock)
		f.transport.set(func(r *http.Request) (*http.Response, error) {
			if r.URL.Host == "a.invalid" {
				return allocation429Response("61", ""), nil
			}
			return hotResponse(200, hotOK), nil
		})
		started := time.Now()
		w, err := f.dispatch("overbudget")
		if err != nil || w.Code != http.StatusOK {
			t.Fatalf("over budget: status=%d err=%v hosts=%v", w.Code, err, f.transport.hosts)
		}
		if elapsed := time.Since(started); elapsed > 900*time.Millisecond {
			t.Fatalf("over-budget hint slept: %v", elapsed)
		}
		waitCompletionIdle(t, f.d.queue)
		if f.transport.count("a.invalid") != 1 || f.transport.count("b.invalid") != 1 {
			t.Fatalf("over-budget sends = %v", f.transport.hosts)
		}
		if record, _, _ := f.allocationRecord("overbudget"); allocation429Count(record) != 0 {
			t.Fatalf("over-budget wait was charged: %+v", record.Waits)
		}
	})
}

// TestAllocation429ReliableHintAndHealth covers the two hint classes, the
// zero-immediate case that still needs the health owner, and a recovery owner
// that is busy when the wait ends. It never busy-waits that owner.
func TestAllocation429ReliableHintAndHealth(t *testing.T) {
	t.Run("later reliable hint wins", func(t *testing.T) {
		f := newAllocationAppFixture(t, allocationAppDocument([]routepolicy.Card{{Group: "pool"}}, allocationSequentialAB(), 2), time.Second, allocationRealClock)
		var aCalls atomic.Int32
		f.transport.set(func(r *http.Request) (*http.Response, error) {
			if r.URL.Host == "a.invalid" && aCalls.Add(1) == 1 {
				return allocation429Response("1", "500ms"), nil
			}
			return hotResponse(200, hotOK), nil
		})
		started := time.Now()
		w, err := f.dispatch("later")
		if err != nil || w.Code != http.StatusOK {
			t.Fatalf("later hint: status=%d err=%v hosts=%v", w.Code, err, f.transport.hosts)
		}
		if elapsed := time.Since(started); elapsed < 900*time.Millisecond {
			t.Fatalf("later hint woke early: %v", elapsed)
		}
		waitCompletionIdle(t, f.d.queue)
		if f.transport.count("a.invalid") != 2 || f.transport.count("b.invalid") != 0 {
			t.Fatalf("later hint sends = %v", f.transport.hosts)
		}
	})

	t.Run("zero hint still passes health", func(t *testing.T) {
		f := newAllocationAppFixture(t, allocationAppDocument([]routepolicy.Card{{Group: "pool"}}, allocationSequentialAB(), 2), time.Second, allocationRealClock)
		var aCalls atomic.Int32
		f.transport.set(func(r *http.Request) (*http.Response, error) {
			if r.URL.Host == "a.invalid" && aCalls.Add(1) == 1 {
				return allocation429Response("0", ""), nil
			}
			return hotResponse(200, hotOK), nil
		})
		started := time.Now()
		w, err := f.dispatch("zero")
		if err != nil || w.Code != http.StatusOK {
			t.Fatalf("zero hint: status=%d err=%v hosts=%v", w.Code, err, f.transport.hosts)
		}
		if elapsed := time.Since(started); elapsed < 900*time.Millisecond {
			t.Fatalf("zero hint bypassed the health owner: %v", elapsed)
		}
		waitCompletionIdle(t, f.d.queue)
		if f.transport.count("a.invalid") != 2 || f.transport.count("b.invalid") != 0 {
			t.Fatalf("zero hint sends = %v", f.transport.hosts)
		}
	})

	t.Run("busy recovery owner is not busy-waited", func(t *testing.T) {
		f := newAllocationAppFixture(t, allocationAppDocument([]routepolicy.Card{{Group: "pool"}}, allocationSequentialAB(), 2), time.Second, allocationRealClock)
		var aCalls atomic.Int32
		f.transport.set(func(r *http.Request) (*http.Response, error) {
			if r.URL.Host == "a.invalid" && aCalls.Add(1) == 1 {
				return allocation429Response("1", "2s"), nil
			}
			return hotResponse(200, hotOK), nil
		})
		done := f.dispatchAsync(context.Background(), "busy")
		f.waitAllocationState("busy", "waiting_429")
		time.Sleep(1200 * time.Millisecond)
		id := fakeHealthIdentity(t, f.d, "a", "m1", "KEY_a")
		ticket, gate := f.d.health.Reserve(id, f.d.health.NextIdentityObservation())
		if ticket == nil || gate.State != health.GateAllowed {
			// A still-cooling owner cannot be moved; retry only when the
			// synthetic clock shows the health floor is behind us.
			if ticket != nil {
				abandonHealth(ticket)
			}
			t.Fatalf("could not occupy the recovery owner: %+v", gate)
		}
		defer abandonHealth(ticket)
		res := <-done
		if res.err != nil || res.w.Code != http.StatusOK {
			t.Fatalf("busy owner: status=%d err=%v hosts=%v", res.w.Code, res.err, f.transport.hosts)
		}
		waitCompletionIdle(t, f.d.queue)
		if f.transport.count("a.invalid") != 1 || f.transport.count("b.invalid") != 1 {
			t.Fatalf("busy owner sends = %v", f.transport.hosts)
		}
		record, _, ok := f.allocationRecord("busy")
		if !ok || len(record.Attempts) != 2 || record.Attempts[1].Scope != "allocation" {
			t.Fatalf("busy owner record = %+v", record)
		}
	})

	t.Run("busy owner with a full target falls back to the next member", func(t *testing.T) {
		f := newAllocationAppFixture(t, allocationAppDocument([]routepolicy.Card{{Group: "pool"}}, allocationSequentialAB(), 2), 3*time.Second, allocationRealClock)
		f.limitConcurrency("a", 1)
		var aCalls atomic.Int32
		f.transport.set(func(r *http.Request) (*http.Response, error) {
			if r.URL.Host == "a.invalid" && aCalls.Add(1) == 1 {
				return allocation429Response("1", "2s"), nil
			}
			return hotResponse(200, hotOK), nil
		})
		done := f.dispatchAsync(context.Background(), "busy-full")
		f.waitAllocationState("busy-full", "waiting_429")
		time.Sleep(1200 * time.Millisecond)
		id := fakeHealthIdentity(t, f.d, "a", "m1", "KEY_a")
		owner, gate := f.d.health.Reserve(id, f.d.health.NextIdentityObservation())
		if owner == nil || gate.State != health.GateAllowed {
			if owner != nil {
				abandonHealth(owner)
			}
			t.Fatalf("could not occupy the recovery owner: %+v", gate)
		}
		defer abandonHealth(owner)
		occupant := f.occupy("other", "a", 1)
		defer occupant.Finish(capacity.Finish{})
		res := <-done
		if res.err != nil || res.w.Code != http.StatusOK {
			t.Fatalf("busy full target: status=%d err=%v hosts=%v", res.w.Code, res.err, f.transport.hosts)
		}
		waitCompletionIdle(t, f.d.queue)
		if f.transport.count("a.invalid") != 1 || f.transport.count("b.invalid") != 1 {
			t.Fatalf("busy full target sends = %v", f.transport.hosts)
		}
		record, _, ok := f.allocationRecord("busy-full")
		if !ok || len(record.Attempts) != 2 || record.Attempts[1].Path == nil ||
			record.Attempts[1].Path.Nodes[0].Member != (store.AllocationMember{Kind: "provider", ID: "b"}) {
			t.Fatalf("busy full target record = %+v", record)
		}
		if total := allocationWaitTotal(record, "capacity"); total != 0 {
			t.Fatalf("busy health owner entered a capacity wait: %+v", record.Waits)
		}
	})

	t.Run("new pin during the wait does not move the frozen request", func(t *testing.T) {
		f := newAllocationAppFixture(t, allocationAppDocument([]routepolicy.Card{{Group: "pool"}}, allocationSequentialAB(), 2), time.Second, allocationRealClock)
		var aCalls atomic.Int32
		f.transport.set(func(r *http.Request) (*http.Response, error) {
			if r.URL.Host == "a.invalid" && aCalls.Add(1) == 1 {
				return allocation429Response("1", ""), nil
			}
			return hotResponse(200, hotOK), nil
		})
		done := f.dispatchAsync(context.Background(), "pinned-while-waiting")
		f.waitAllocationState("pinned-while-waiting", "waiting_429")
		if _, err := f.d.router.Pin(context.Background(), "build", "b", ""); err != nil {
			t.Fatalf("pin during wait: %v", err)
		}
		res := <-done
		if res.err != nil || res.w.Code != http.StatusOK {
			t.Fatalf("pin during wait: status=%d err=%v hosts=%v", res.w.Code, res.err, f.transport.hosts)
		}
		waitCompletionIdle(t, f.d.queue)
		if f.transport.count("a.invalid") != 2 || f.transport.count("b.invalid") != 0 {
			t.Fatalf("pin moved the frozen retry: %v", f.transport.hosts)
		}
	})
}

// TestAllocation429ReleaseReacquire proves the first attempt's health and
// capacity are settled before the wait, and the resend takes a fresh capacity
// ticket. A bound full target stays on A; its capacity wait is accounted apart
// from the 429 wait and never moves to B.
func TestAllocation429ReleaseReacquire(t *testing.T) {
	f := newAllocationAppFixture(t, allocationAppDocument([]routepolicy.Card{{Group: "pool"}}, allocationSequentialAB(), 2), 2*time.Second, allocationRealClock)
	f.limitConcurrency("a", 1)
	var aCalls atomic.Int32
	f.transport.set(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "a.invalid" && aCalls.Add(1) == 1 {
			return allocation429Response("1", ""), nil
		}
		return hotResponse(200, hotOK), nil
	})
	done := f.dispatchAsync(context.Background(), "reacquire")
	f.waitAllocationState("reacquire", "waiting_429")
	for _, scope := range f.d.runtime.Capacity().Snapshot(0).Scopes {
		if scope.InFlight != 0 {
			t.Fatalf("429 wait kept the first capacity ticket: %+v", scope)
		}
	}
	occupant := f.occupy("other", "a", 1)
	defer occupant.Finish(capacity.Finish{})
	f.waitAllocationWaiter()
	time.Sleep(10 * time.Millisecond)
	occupant.Finish(capacity.Finish{})
	res := <-done
	if res.err != nil || res.w.Code != http.StatusOK {
		t.Fatalf("reacquire: status=%d err=%v hosts=%v", res.w.Code, res.err, f.transport.hosts)
	}
	waitCompletionIdle(t, f.d.queue)
	if f.transport.count("a.invalid") != 2 || f.transport.count("b.invalid") != 0 {
		t.Fatalf("reacquire sends = %v", f.transport.hosts)
	}
	record, _, ok := f.allocationRecord("reacquire")
	if !ok || len(record.Attempts) != 2 || allocation429Count(record) != 1 {
		t.Fatalf("reacquire record = %+v", record)
	}
	if total := allocationWaitTotal(record, "capacity"); total <= 0 {
		t.Fatalf("capacity wait was not accounted separately: %+v", record.Waits)
	}
	if allocationWaitTotal(record, "upstream_429") < 900 {
		t.Fatalf("429 wait did not record the real duration: %+v", record.Waits)
	}
	state, err := f.st.LoadAllocationState(context.Background(), f.sessionHash("reacquire"), "build")
	if err != nil || len(state.Bindings) != 1 || state.Bindings[0].Member != (store.AllocationMember{Kind: "provider", ID: "a"}) {
		t.Fatalf("reacquire binding moved: %+v %v", state, err)
	}
	for _, scope := range f.d.runtime.Capacity().Snapshot(0).Scopes {
		if scope.InFlight != 0 || scope.Waiting != 0 {
			t.Fatalf("reacquire leaked capacity: %+v", scope)
		}
	}
}

// TestAllocation429ReleaseReacquireCapacityFullPreserves429 drives the bound
// target's separate capacity wait to its deadline. The retry must not move to B
// and the terminal remains the last real 429, not a local capacity error.
func TestAllocation429ReleaseReacquireCapacityFullPreserves429(t *testing.T) {
	f := newAllocationAppFixture(t, allocationAppDocument([]routepolicy.Card{{Group: "pool"}}, allocationSequentialAB(), 2), 2*time.Second, allocationRealClock)
	f.limitConcurrency("a", 1)
	var aCalls atomic.Int32
	f.transport.set(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "a.invalid" && aCalls.Add(1) == 1 {
			return allocation429Response("1", ""), nil
		}
		return hotResponse(200, hotOK), nil
	})
	done := f.dispatchAsync(context.Background(), "capacity-expiry")
	f.waitAllocationState("capacity-expiry", "waiting_429")
	occupant := f.occupy("other", "a", 1)
	defer occupant.Finish(capacity.Finish{})
	f.waitAllocationWaiter()
	res := <-done
	if res.err == nil || res.w.Code != http.StatusTooManyRequests {
		t.Fatalf("capacity expiry terminal: status=%d err=%v hosts=%v", res.w.Code, res.err, f.transport.hosts)
	}
	waitCompletionIdle(t, f.d.queue)
	if f.transport.count("a.invalid") != 1 || f.transport.count("b.invalid") != 0 {
		t.Fatalf("capacity expiry moved the bound target: %v", f.transport.hosts)
	}
	record, _, ok := f.allocationRecord("capacity-expiry")
	if !ok || len(record.Attempts) != 1 || allocationWaitTotal(record, "capacity") <= 0 {
		t.Fatalf("capacity expiry facts = %+v", record)
	}
	if record.State == "waiting_429" || record.State == "waiting_capacity" {
		t.Fatalf("capacity expiry left an open wait: %+v", record)
	}
}

// TestAllocation429NoReplayTerminals keeps every non-qualifying finish out of
// the same-provider wait/resend path: ordinary 4xx fallbacks, unread bodies,
// transport failures, protocol/envelope failures and cancellation.
func TestAllocation429NoReplayTerminals(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{"ordinary 400", http.StatusBadRequest, `{}`},
		{"ordinary 422", http.StatusUnprocessableEntity, `{}`},
		{"protocol envelope failure", http.StatusOK, `{"choices":[`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newAllocationAppFixture(t, allocationAppDocument([]routepolicy.Card{{Group: "pool"}}, allocationSequentialAB(), 2), time.Second, allocationRealClock)
			f.transport.set(func(r *http.Request) (*http.Response, error) {
				if r.URL.Host == "a.invalid" {
					return hotResponse(tc.status, tc.body), nil
				}
				return hotResponse(200, hotOK), nil
			})
			started := time.Now()
			_, _ = f.dispatch("no-replay")
			if elapsed := time.Since(started); elapsed > 900*time.Millisecond {
				t.Fatalf("non-429 terminal waited: %v", elapsed)
			}
			waitCompletionIdle(t, f.d.queue)
			if f.transport.count("a.invalid") != 1 {
				t.Fatalf("non-429 terminal resent A: %v", f.transport.hosts)
			}
			if record, _, ok := f.allocationRecord("no-replay"); ok && allocation429Count(record) != 0 {
				t.Fatalf("non-429 terminal recorded a 429 wait: %+v", record.Waits)
			}
		})
	}

	t.Run("legacy first 429 does not wait", func(t *testing.T) {
		f := newAllocationAppFixture(t, allocationAppDocument([]routepolicy.Card{{Provider: "d"}, {Group: "pool"}}, allocationSequentialAB(), 2), time.Second, allocationRealClock)
		f.transport.set(func(r *http.Request) (*http.Response, error) {
			if r.URL.Host == "d.invalid" {
				return allocation429Response("1", ""), nil
			}
			return hotResponse(200, hotOK), nil
		})
		w, err := f.dispatch("legacy-429")
		if err != nil || w.Code != http.StatusOK {
			t.Fatalf("legacy 429: status=%d err=%v hosts=%v", w.Code, err, f.transport.hosts)
		}
		waitCompletionIdle(t, f.d.queue)
		if f.transport.count("d.invalid") != 1 || f.transport.count("a.invalid") != 1 || f.transport.count("b.invalid") != 0 {
			t.Fatalf("legacy 429 sends = %v", f.transport.hosts)
		}
		record, _, ok := f.allocationRecord("legacy-429")
		if !ok || len(record.Attempts) != 2 || record.Attempts[0].Scope != "legacy" || record.Attempts[0].Path != nil ||
			record.Attempts[1].Scope != "allocation" || record.Attempts[1].Path == nil {
			t.Fatalf("legacy 429 scopes = %+v", record)
		}
		if allocation429Count(record) != 0 {
			t.Fatalf("legacy 429 entered the allocation wait: %+v", record.Waits)
		}
	})

	t.Run("unread 429 body", func(t *testing.T) {
		f := newAllocationAppFixture(t, allocationAppDocument([]routepolicy.Card{{Group: "pool"}}, allocationSequentialAB(), 2), time.Second, allocationRealClock)
		f.transport.set(func(*http.Request) (*http.Response, error) {
			resp := allocation429Response("1", "")
			resp.Body = io.NopCloser(allocationErrorReader{})
			return resp, nil
		})
		w, err := f.dispatch("unread")
		if err == nil || w.Code != http.StatusTooManyRequests {
			t.Fatalf("unread 429: status=%d err=%v hosts=%v", w.Code, err, f.transport.hosts)
		}
		waitCompletionIdle(t, f.d.queue)
		if f.transport.count("a.invalid") != 1 || f.transport.count("b.invalid") != 0 {
			t.Fatalf("unread 429 sends = %v", f.transport.hosts)
		}
		if record, _, ok := f.allocationRecord("unread"); ok && allocation429Count(record) != 0 {
			t.Fatalf("unread 429 waited: %+v", record.Waits)
		}
	})

	t.Run("transport failure", func(t *testing.T) {
		f := newAllocationAppFixture(t, allocationAppDocument([]routepolicy.Card{{Group: "pool"}}, allocationSequentialAB(), 2), time.Second, allocationRealClock)
		f.transport.set(func(*http.Request) (*http.Response, error) { return nil, errors.New("synthetic transport failure") })
		_, _ = f.dispatch("transport")
		waitCompletionIdle(t, f.d.queue)
		if f.transport.count("a.invalid") != 1 || f.transport.count("b.invalid") != 0 {
			t.Fatalf("transport failure sends = %v", f.transport.hosts)
		}
		if record, _, ok := f.allocationRecord("transport"); ok && allocation429Count(record) != 0 {
			t.Fatalf("transport failure waited: %+v", record.Waits)
		}
	})

	t.Run("cancel during the 429 wait", func(t *testing.T) {
		f := newAllocationAppFixture(t, allocationAppDocument([]routepolicy.Card{{Group: "pool"}}, allocationSequentialAB(), 2), time.Second, allocationRealClock)
		f.transport.set(func(*http.Request) (*http.Response, error) { return allocation429Response("2", ""), nil })
		ctx, cancel := context.WithCancel(context.Background())
		done := f.dispatchAsync(ctx, "cancel")
		f.waitAllocationState("cancel", "waiting_429")
		cancel()
		res := <-done
		var appErr *Error
		if res.err == nil || !errors.As(res.err, &appErr) || appErr.Code != "cancelled" {
			t.Fatalf("cancelled wait: status=%d err=%v hosts=%v", res.w.Code, res.err, f.transport.hosts)
		}
		waitCompletionIdle(t, f.d.queue)
		if f.transport.count("a.invalid") != 1 || f.transport.count("b.invalid") != 0 {
			t.Fatalf("cancelled wait sent again: %v", f.transport.hosts)
		}
		record, _, ok := f.allocationRecord("cancel")
		if !ok || len(record.Attempts) != 1 || allocation429Count(record) != 1 {
			t.Fatalf("cancelled wait facts = %+v", record)
		}
		if record.State == "waiting_429" {
			t.Fatalf("cancelled wait left an open interval: %+v", record)
		}
	})
}

// TestAllocation429ProducesObservedFacts drives the real dispatcher through one
// A 429 -> wait -> A success. The open wait is observable with the old confirmed
// path, and the completed record carries both independent attempt paths and the
// measured interval without a manual RecordAllocation.
func TestAllocation429ProducesObservedFacts(t *testing.T) {
	f := newAllocationAppFixture(t, allocationAppDocument([]routepolicy.Card{{Group: "pool"}}, allocationSequentialAB(), 2), time.Second, allocationRealClock)
	var aCalls atomic.Int32
	f.transport.set(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "a.invalid" && aCalls.Add(1) == 1 {
			return allocation429Response("1", ""), nil
		}
		return hotResponse(200, hotOK), nil
	})
	done := f.dispatchAsync(context.Background(), "facts")
	waiting := f.waitAllocationState("facts", "waiting_429")
	if waiting.Path == nil || len(waiting.Attempts) != 1 || waiting.Attempts[0].Scope != "allocation" || waiting.Attempts[0].Path == nil {
		t.Fatalf("waiting record = %+v", waiting)
	}
	if allocation429Count(waiting) != 0 {
		t.Fatalf("open wait was already settled: %+v", waiting.Waits)
	}
	res := <-done
	if res.err != nil || res.w.Code != http.StatusOK {
		t.Fatalf("facts dispatch: status=%d err=%v hosts=%v", res.w.Code, res.err, f.transport.hosts)
	}
	waitCompletionIdle(t, f.d.queue)
	if f.transport.count("a.invalid") != 2 || f.transport.count("b.invalid") != 0 {
		t.Fatalf("facts sends = %v", f.transport.hosts)
	}
	record, id, ok := f.allocationRecord("facts")
	if !ok || record.State != "bound" || len(record.Attempts) != 2 || allocation429Count(record) != 1 {
		t.Fatalf("facts record = %+v", record)
	}
	if record.Path == nil || record.Attempts[0].Path == nil || record.Attempts[1].Path == nil {
		t.Fatalf("facts paths = %+v", record)
	}
	if allocationWaitTotal(record, "upstream_429") < 900 {
		t.Fatalf("facts 429 elapsed = %+v", record.Waits)
	}
	detail, err := f.st.ReadHistoryDetail(context.Background(), id)
	if err != nil || len(detail.Attempts) != 2 {
		t.Fatalf("facts history = %+v %v", detail.Attempts, err)
	}
	for _, attempt := range detail.Attempts {
		if attempt.DispatchStarted == nil || !*attempt.DispatchStarted || attempt.UpstreamStatus == nil {
			t.Fatalf("facts send evidence = %+v", detail.Attempts)
		}
	}

	t.Run("fact interval excludes the blocked pre-wait flush", func(t *testing.T) {
		f := newAllocationAppFixture(t, allocationAppDocument([]routepolicy.Card{{Group: "pool"}}, allocationSequentialAB(), 2), 3*time.Second, allocationRealClock)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		raw := json.RawMessage(`{"model":"build","messages":[{"role":"user","content":"allocation"}],"stream":false}`)
		request, err := f.d.validate(raw)
		if err != nil {
			t.Fatal(err)
		}
		sel, _, grant, err := f.d.beginAllocation(ctx, "build", f.sessionHash("interval"), request, f.d.now().UTC())
		if err != nil {
			t.Fatalf("prepare interval request: %v", err)
		}
		grant.releaseUnsent()
		conn, err := f.db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
			t.Fatalf("hold sqlite writer: %v", err)
		}
		defer conn.ExecContext(context.Background(), "ROLLBACK")
		released := make(chan struct{})
		go func() {
			time.Sleep(300 * time.Millisecond)
			_, _ = conn.ExecContext(context.Background(), "ROLLBACK")
			close(released)
		}()
		budget := &retry429Budget{}
		done := make(chan error, 1)
		go func() { done <- f.d.runAllocation429Wait(ctx, sel, 1, 40*time.Millisecond, budget) }()
		select {
		case e := <-done:
			t.Fatalf("wait returned before the blocked flush unblocked: %v", e)
		case <-time.After(50 * time.Millisecond):
		}
		if err := <-done; err != nil {
			t.Fatalf("measured wait: %v", err)
		}
		<-released
		record, err := f.st.LoadAllocationRecord(context.Background(), sel.RequestID)
		if err != nil || record == nil {
			t.Fatalf("measured record = %+v, %v", record, err)
		}
		fact := allocationWaitTotal(*record, "upstream_429")
		if fact < 30 || fact > 100 {
			t.Fatalf("durable 429 interval included the flush: %dms waits=%+v", fact, record.Waits)
		}
		if budget.used < 30*time.Millisecond || budget.used > 100*time.Millisecond {
			t.Fatalf("budget interval = %s", budget.used)
		}
		delta := time.Duration(fact)*time.Millisecond - budget.used
		if delta < -2*time.Millisecond || delta > 2*time.Millisecond {
			t.Fatalf("fact interval %dms and budget %s disagree", fact, budget.used)
		}
		if record.State == "waiting_429" {
			t.Fatalf("measured record left the wait open: %+v", record)
		}
	})
}
