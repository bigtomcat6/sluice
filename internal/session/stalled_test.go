package session

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"sluice/internal/credentials"
	"sluice/internal/gateway"
)

func TestStalledPrecisionAndAuthDoNotMoveTimeline(t *testing.T) {
	clock := &stallClock{at: hotTime}
	h := newMutHarness(t, credentials.AccountFile{Version: 1, Accounts: []credentials.Account{
		{ID: "a", Provider: "openrouter", Auth: mutAPI("sentinel-a"), OpenRouterQuantizations: []string{"fp8"}},
		{ID: "b", Provider: "openrouter", Auth: mutAPI("sentinel-b")},
	}, Retired: []string{}}, mutOptions{now: clock.now})
	r := h.router
	r.afterFunc = clock.after
	sel, _, err := r.Begin(context.Background(), "e1", strings.Repeat("a", 64), hotRequest(t, "user"), clock.now())
	if err != nil {
		t.Fatal(err)
	}
	defer r.End(sel, clock.now(), nil, false)
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	gate := gateway.NewCommitGate()
	release := r.WatchStalled(ctx, sel, gate, cancel)
	defer release()
	frozen := append([]byte(nil), sel.Body...)
	revision := sel.ViewRevision
	mutate := func(q string) {
		t.Helper()
		before, _ := r.CurrentSelection("e1")
		bindingBefore, err := h.st.LoadTurnBinding(context.Background(), sel.SessionHMAC, "e1")
		if err != nil {
			t.Fatal(err)
		}
		// Exercise the retained publication locks directly, not retired account CRUD.
		rev := strings.Repeat("1", 64)
		if q == "bf16" {
			rev = strings.Repeat("2", 64)
		}
		view, err := mutCompile(h.path)([]credentials.Account{{ID: "a", Provider: "openrouter", Auth: mutAPI("sentinel-replacement"), OpenRouterQuantizations: []string{q}}, {ID: "b", Provider: "openrouter", Auth: mutAPI("sentinel-b")}}, rev)
		if err != nil {
			t.Fatal(err)
		}
		r.runtime.MutationMu.Lock()
		r.runtime.DecisionRW.Lock()
		r.runtime.publishCandidateLocked(view)
		warnings := r.alignLocked(context.Background(), view)
		r.runtime.DecisionRW.Unlock()
		r.runtime.MutationMu.Unlock()
		if len(warnings) != 0 {
			t.Fatal(warnings)
		}
		after, _ := r.CurrentSelection("e1")
		bindingAfter, err := h.st.LoadTurnBinding(context.Background(), sel.SessionHMAC, "e1")
		if err != nil || after != before || bindingAfter != bindingBefore || sel.ViewRevision != revision || !bytes.Equal(sel.Body, frozen) || sel.Route.OpenRouterQuantizations[0] != "fp8" {
			t.Fatal("mutation changed selection/binding/frozen decision")
		}
		if r.runtime.Load().Revision() == revision {
			t.Fatal("not an actual publication")
		}
	}
	clock.advance(10 * time.Second)
	mutate("fp16")
	if clock.active() != 0 || ctx.Err() != nil {
		t.Fatal("mutation started a stall timer")
	}
	if _, err := r.Pin(context.Background(), "e1", "b", ""); err != nil {
		t.Fatal(err)
	}
	clock.advance(20 * time.Second)
	clock.mu.Lock()
	timerCount := len(clock.timers)
	clock.mu.Unlock()
	mutate("bf16")
	clock.mu.Lock()
	afterCount := len(clock.timers)
	clock.mu.Unlock()
	if timerCount != afterCount || clock.active() != 1 {
		t.Fatal("publication reset/started timer")
	}
	clock.advance(9999 * time.Millisecond)
	if ctx.Err() != nil {
		t.Fatal("early abort")
	}
	clock.advance(time.Millisecond)
	if !errors.Is(context.Cause(ctx), ErrStalledAfterSwitch) {
		t.Fatal("mutation shifted original non-current deadline")
	}
	r.End(sel, clock.now(), nil, true)
	copySel := *sel
	r.End(&copySel, clock.now(), nil, false)
	if r.runtime.accountCounter("a").Load() != 0 || r.Observations()[0].Inflight != 0 || !r.Observations()[0].Failed {
		t.Fatal("completion token/counter ownership changed")
	}
}

func TestStalledClockGuardAndClosingRegistration(t *testing.T) {
	r, _ := hotRouter(t)
	clock := &stallClock{at: hotTime}
	r.now = clock.now
	r.afterFunc = clock.after
	sel, _, err := r.Begin(context.Background(), "deepseek", strings.Repeat("a", 64), hotRequest(t, "user"), clock.now())
	if err != nil {
		t.Fatal(err)
	}
	defer r.End(sel, clock.now(), nil, false)
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	release := r.WatchStalled(ctx, sel, gateway.NewCommitGate(), cancel)
	defer release()
	if _, err := r.Pin(context.Background(), "deepseek", "b", ""); err != nil {
		t.Fatal(err)
	}
	clock.mu.Lock()
	stale := clock.timers[0].fn
	clock.mu.Unlock()
	clock.advance(29999 * time.Millisecond)
	stale()
	if ctx.Err() != nil {
		t.Fatal("early callback ignored authoritative clock")
	}
	if _, err := r.Pin(context.Background(), "deepseek", "a", ""); err != nil {
		t.Fatal(err)
	}
	stale()
	clock.advance(time.Minute)
	if ctx.Err() != nil || clock.active() != 0 {
		t.Fatal("stopped callback resurrected current-account timer")
	}
	for i := 0; i < 40; i++ {
		closing, closeRequest := context.WithCancelCause(context.Background())
		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(2)
		var stop func()
		go func() {
			defer wg.Done()
			<-start
			stop = r.WatchStalled(closing, sel, gateway.NewCommitGate(), closeRequest)
		}()
		go func() { defer wg.Done(); <-start; closeRequest(context.Canceled) }()
		close(start)
		wg.Wait()
		stop()
		clock.advance(time.Minute)
	}
	release()
	cell := r.selections["deepseek"]
	cell.stallMu.Lock()
	n := len(cell.watches)
	cell.stallMu.Unlock()
	if n != 0 || clock.active() != 0 {
		t.Fatal("closing/registration race retained watch/timer")
	}
}

type stallTimer struct {
	at      time.Time
	fn      func()
	stopped bool
}
type stallClock struct {
	mu     sync.Mutex
	at     time.Time
	timers []*stallTimer
}

func (c *stallClock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.at }
func (c *stallClock) after(d time.Duration, fn func()) func() {
	c.mu.Lock()
	timer := &stallTimer{at: c.at.Add(d), fn: fn}
	c.timers = append(c.timers, timer)
	c.mu.Unlock()
	return func() { c.mu.Lock(); timer.stopped = true; c.mu.Unlock() }
}
func (c *stallClock) advance(d time.Duration) {
	c.mu.Lock()
	c.at = c.at.Add(d)
	var due []func()
	for _, timer := range c.timers {
		if !timer.stopped && !timer.at.After(c.at) {
			timer.stopped = true
			due = append(due, timer.fn)
		}
	}
	c.mu.Unlock()
	for _, fn := range due {
		fn()
	}
}
func (c *stallClock) active() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, timer := range c.timers {
		if !timer.stopped {
			n++
		}
	}
	return n
}

// Removing non-current tracking, resetting it on B->C, or using request receipt
// rather than max(receipt,departure) must fail this real Switch/Begin matrix.
func TestStalledSwitchTimeline(t *testing.T) {
	for _, name := range []string{"no switch", "boundary", "start max", "return reset", "third keeps start", "late continuation", "late registration", "closing context"} {
		t.Run(name, func(t *testing.T) {
			st, _ := hotStore(t)
			in := hotInput()
			p := in.Providers[1]
			p.ID = "c"
			in.Providers = append(in.Providers, p)
			clock := &stallClock{at: hotTime}
			r, err := NewRouter(RouterDeps{Runtime: hotRuntime(t, in), Store: st, Now: clock.now, AfterFunc: clock.after, ResolveCredential: func(context.Context, credentials.Ref) (string, error) { return "synthetic-key", nil }})
			if err != nil {
				t.Fatal(err)
			}
			sel, _, err := r.Begin(context.Background(), "deepseek", strings.Repeat("a", 64), hotRequest(t, "user"), clock.now())
			if err != nil {
				t.Fatal(err)
			}
			defer r.End(sel, clock.now(), nil, false)
			ctx, cancel := context.WithCancelCause(context.Background())
			defer cancel(nil)
			gate := gateway.NewCommitGate()
			sw := func(id string) {
				t.Helper()
				if _, err := r.Pin(context.Background(), "deepseek", id, ""); err != nil {
					t.Fatal(err)
				}
			}
			if name == "late registration" {
				clock.advance(10 * time.Second)
				sw("b")
				clock.advance(20 * time.Second)
			}
			release := r.WatchStalled(ctx, sel, gate, cancel)
			defer release()
			if name == "closing context" {
				cancel(context.Canceled)
				clock.advance(time.Minute)
				if clock.active() != 0 {
					t.Fatal("closing request retained timer")
				}
				return
			}
			if name == "no switch" {
				clock.advance(time.Minute)
				if ctx.Err() != nil || clock.active() != 0 {
					t.Fatal("current request armed/aborted")
				}
				return
			}
			if name == "late registration" {
				clock.advance(9999 * time.Millisecond)
			} else {
				clock.advance(10 * time.Second)
				sw("b")
				switch name {
				case "start max":
					clock.advance(29999 * time.Millisecond)
				case "return reset":
					clock.advance(20 * time.Second)
					sw("a")
					clock.advance(time.Minute)
					if ctx.Err() != nil || clock.active() != 0 {
						t.Fatal("return to A did not cancel")
					}
					sw("b")
					clock.advance(29999 * time.Millisecond)
				case "third keeps start":
					clock.advance(20 * time.Second)
					sw("c")
					clock.advance(9999 * time.Millisecond)
				case "late continuation":
					clock.advance(20 * time.Second)
					late, _, err := r.Begin(context.Background(), "deepseek", sel.SessionHMAC, hotRequest(t, "assistant"), clock.now())
					if err != nil {
						t.Fatal(err)
					}
					defer r.End(late, clock.now(), nil, false)
					lateCtx, lateCancel := context.WithCancelCause(context.Background())
					defer lateCancel(nil)
					lateRelease := r.WatchStalled(lateCtx, late, gateway.NewCommitGate(), lateCancel)
					defer lateRelease()
					clock.advance(10 * time.Second)
					if lateCtx.Err() != nil {
						t.Fatal("late continuation inherited old request deadline")
					}
					clock.advance(19999 * time.Millisecond)
					if lateCtx.Err() != nil {
						t.Fatal("late continuation aborted before own 30s")
					}
					clock.advance(time.Millisecond)
					if !errors.Is(context.Cause(lateCtx), ErrStalledAfterSwitch) {
						t.Fatal("late continuation not aborted at own 30s")
					}
					return
				default:
					clock.advance(29999 * time.Millisecond)
				}
			}
			if ctx.Err() != nil {
				t.Fatal("aborted before 30 seconds")
			}
			clock.advance(time.Millisecond)
			if !errors.Is(context.Cause(ctx), ErrStalledAfterSwitch) {
				t.Fatal("missing internal stall cause at 30 seconds")
			}
			if gate.TryCommit() {
				t.Fatal("aborted gate allowed late header")
			}
			release()
			release()
			if clock.active() != 0 {
				t.Fatal("release retained timer")
			}
		})
	}
}

// TestStalledProvisionalHeaderWinsAbortRace pins the boundary: a provisional
// 200 header (no data frame yet) still disables the stalled-request abort for
// this downstream response, including every later failover candidate.
func TestStalledProvisionalHeaderWinsAbortRace(t *testing.T) {
	st, _ := hotStore(t)
	in := hotInput()
	clock := &stallClock{at: hotTime}
	r, err := NewRouter(RouterDeps{Runtime: hotRuntime(t, in), Store: st, Now: clock.now, AfterFunc: clock.after, ResolveCredential: func(context.Context, credentials.Ref) (string, error) { return "synthetic-key", nil }})
	if err != nil {
		t.Fatal(err)
	}
	sel, _, err := r.Begin(context.Background(), "deepseek", strings.Repeat("a", 64), hotRequest(t, "user"), clock.now())
	if err != nil {
		t.Fatal(err)
	}
	defer r.End(sel, clock.now(), nil, false)
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	gate := gateway.NewCommitGate()
	if !gate.StartProvisional() {
		t.Fatal("provisional header did not win")
	}
	release := r.WatchStalled(ctx, sel, gate, cancel)
	defer release()
	if _, err := r.Pin(context.Background(), "deepseek", "b", ""); err != nil {
		t.Fatal(err)
	}
	clock.advance(31 * time.Second)
	if ctx.Err() != nil {
		t.Fatal("stalled watchdog aborted a provisional response")
	}
	if clock.active() != 0 {
		t.Fatal("stalled watchdog retained a timer under provisional")
	}
	if gate.TryAbort() {
		t.Fatal("stalled watchdog won the provisional header race")
	}
}
