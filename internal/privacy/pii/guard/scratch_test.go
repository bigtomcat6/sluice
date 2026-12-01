package guard

import (
	"errors"
	"math"
	"runtime"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// resetScratchPool empties the package pool for one test, and clears it again
// when the test ends, so no test sees or leaves a warm scratch or an armed
// timer. Inside a synctest bubble both calls run in the bubble, whose timers
// must not outlive it.
func resetScratchPool(t *testing.T) {
	t.Helper()
	clearScratchPool()
	t.Cleanup(clearScratchPool)
}

func clearScratchPool() {
	scratchFree.mu.Lock()
	if scratchFree.timer != nil {
		scratchFree.timer.Stop()
		scratchFree.timer = nil
	}
	scratchFree.gen++ // a callback already running must find the pool changed
	free := scratchFree.free
	scratchFree.free = nil
	scratchFree.mu.Unlock()
	for _, sc := range free {
		sc.stopWorkers()
	}
}

// poolLen and scratchWorkerCount take the lock eviction writes these under, so
// a count that is wrong is also a race report rather than just a number.
func poolLen() int {
	scratchFree.mu.Lock()
	defer scratchFree.mu.Unlock()
	return len(scratchFree.free)
}

func scratchWorkerCount(sc *scratch) int {
	scratchFree.mu.Lock()
	defer scratchFree.mu.Unlock()
	return len(sc.workers)
}

// dropScratchPoolNow evicts idle scratches at once, as the timer does after
// scratchIdle with no window, without waiting out the span.
func dropScratchPoolNow() {
	scratchFree.mu.Lock()
	defer scratchFree.mu.Unlock()
	scratchFree.dropLocked()
}

// The pool is not a sync.Pool: a collection must not make the next window
// allocate its whole working memory again.
func TestScratchPoolSurvivesGC(t *testing.T) {
	resetScratchPool(t)
	sc := newScratch()
	sc.x0 = make([]float32, 4)
	putScratch(sc)
	runtime.GC()
	if got := getScratch(); got != sc {
		t.Fatalf("case=scratch-pool-gc: a collection dropped the idle scratch")
	}
	putScratch(sc)
}

// Only the callback of the pool's current timer may evict: one from a timer
// that a later arm replaced must find the pool changed and do nothing.
func TestScratchPoolForeignTimerInert(t *testing.T) {
	resetScratchPool(t)
	sc := newScratch()
	putScratch(sc)
	scratchFree.mu.Lock()
	foreign := scratchFree.gen + 1
	scratchFree.mu.Unlock()
	scratchFree.evict(foreign)
	if free := poolLen(); free != 1 {
		t.Fatalf("case=scratch-pool-foreign-timer free=%d, want the armed pool kept", free)
	}
}

// Discarded entries must not stay reachable behind the pool slice's length: a
// checked-out or trimmed scratch is cleared from the backing array before the
// reslice, so the pool never holds a stale pointer.
func TestScratchPoolClearsDiscardedSlots(t *testing.T) {
	pinCores(t, 4)
	resetScratchPool(t)
	for range 4 {
		putScratch(newScratch())
	}
	if got := getScratch(); got == nil {
		t.Fatal("case=scratch-slot-take")
	}
	scratchFree.mu.Lock()
	free := scratchFree.free
	full := free[:cap(free)]
	for i := len(free); i < len(full); i++ {
		if full[i] != nil {
			scratchFree.mu.Unlock()
			t.Fatalf("case=scratch-slot-take tail=%d retained", i)
		}
	}
	scratchFree.mu.Unlock()

	scratchFree.trim(1)
	scratchFree.mu.Lock()
	defer scratchFree.mu.Unlock()
	free = scratchFree.free
	if len(free) != 1 {
		t.Fatalf("case=scratch-slot-trim len=%d want=1", len(free))
	}
	full = free[:cap(free)]
	for i := len(free); i < len(full); i++ {
		if full[i] != nil {
			t.Fatalf("case=scratch-slot-trim tail=%d retained", i)
		}
	}
}

// An idle scratch is dropped after scratchIdle: its workers are stopped and
// the next window gets a new scratch instead of the evicted one.
func TestScratchPoolEvictsAfterIdle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		resetScratchPool(t)
		sc := newScratch()
		sc.startWorkers(2)
		sc.x0 = make([]float32, 4)
		putScratch(sc)
		synctest.Wait()
		if got := getScratch(); got != sc {
			t.Fatalf("case=scratch-pool-warm: the returned scratch was not reused")
		}
		putScratch(sc)
		time.Sleep(scratchIdle + time.Second)
		synctest.Wait()
		if free, workers := poolLen(), scratchWorkerCount(sc); free != 0 || workers != 0 {
			t.Fatalf("case=scratch-pool-idle free=%d workers=%d", free, workers)
		}
		if got := getScratch(); got == sc {
			t.Fatalf("case=scratch-pool-idle-reused: an evicted scratch came back")
		}
	})
}

// Eviction never reaches a scratch a window is still using: its buffers and
// workers survive an idle eviction that drops the scratches beside it, and it
// still computes with them.
func TestScratchPoolKeepsCheckedOut(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		resetScratchPool(t)
		held := getScratch()
		held.startWorkers(2)
		held.x0 = []float32{1, 2, 3}
		idle := newScratch()
		idle.startWorkers(2)
		putScratch(idle)
		time.Sleep(scratchIdle + time.Second)
		synctest.Wait()
		if free, workers := poolLen(), scratchWorkerCount(idle); free != 0 || workers != 0 {
			t.Fatalf("case=scratch-pool-evict-idle free=%d workers=%d", free, workers)
		}
		if workers := scratchWorkerCount(held); workers != 2 {
			t.Fatalf("case=scratch-pool-evict-held-workers workers=%d", workers)
		}
		if x0 := held.x0; len(x0) != 3 || x0[0] != 1 || x0[2] != 3 {
			t.Fatalf("case=scratch-pool-evict-held-buffers x0=%v", x0)
		}
		m := tinyQmat()
		want := m.matmul(tinyInput(), 2, 1, newScratch(), nil)
		out := m.matmul(tinyInput(), 2, 2, held, nil)
		for i := range want {
			if math.Float32bits(out[i]) != math.Float32bits(want[i]) {
				t.Fatalf("case=scratch-pool-evict-held-compute out[%d]=%v want=%v", i, out[i], want[i])
			}
		}
		putScratch(held)
	})
}

// Windows arriving inside the idle span keep the pool: the timer postpones the
// eviction instead of making the next window allocate its working memory.
func TestScratchPoolKeepsWhileUsed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		resetScratchPool(t)
		sc := newScratch()
		sc.startWorkers(2)
		putScratch(sc)
		for range 3 {
			time.Sleep(scratchIdle / 2)
			synctest.Wait()
			if got := getScratch(); got != sc {
				t.Fatalf("case=scratch-pool-used: the pool dropped a scratch in steady use")
			}
			putScratch(sc)
		}
	})
}

// A scratch handed to one window is never handed to a second, and its workers
// are never stopped under it, while checkouts and evictions run together. The
// race detector backs the same invariant.
func TestScratchPoolConcurrentCheckoutEviction(t *testing.T) {
	resetScratchPool(t)
	m := tinyQmat()
	in := tinyInput()
	want := m.matmul(in, 2, 1, newScratch(), nil)
	const (
		windows    = 8
		iterations = 100
	)
	var wg sync.WaitGroup
	var heldMu sync.Mutex
	checkedOut := map[*scratch]bool{}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for range iterations {
			dropScratchPoolNow()
		}
	}()
	for range windows {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range iterations {
				sc := getScratch()
				heldMu.Lock()
				already := checkedOut[sc]
				checkedOut[sc] = true
				heldMu.Unlock()
				if already {
					t.Errorf("case=scratch-pool-double-checkout: one scratch handed to two windows")
					return
				}
				out := m.matmul(in, 2, 2, sc, nil)
				heldMu.Lock()
				delete(checkedOut, sc)
				heldMu.Unlock()
				putScratch(sc)
				for i := range want {
					if math.Float32bits(out[i]) != math.Float32bits(want[i]) {
						t.Errorf("case=scratch-pool-reused-compute out[%d]=%v want=%v", i, out[i], want[i])
						return
					}
				}
			}
		}()
	}
	wg.Wait()
}

// A worker that cannot enter BACKGROUND must not run its part at the inherited
// class. It accounts for the unrun task and carries errWindowQoS, so the wait
// returns, the window fails, and the broken workers are not kept.
func TestScratchWorkerQoSTransitionFailureFailsWindow(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(*qosTrace)
	}{
		{name: "read", setup: func(q *qosTrace) { q.readErr = errors.New("synthetic worker QoS read failure") }},
		{name: "downgrade", setup: func(q *qosTrace) {
			q.writeErr = func(class qosClass) error {
				if class == qosBackground {
					return errors.New("synthetic worker QoS downgrade failure")
				}
				return nil
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resetScratchPool(t)
			trace := &qosTrace{readValue: qosClass(0x15)}
			tc.setup(trace)
			pinQoS(t, trace)
			m := tinyQmat()
			in := tinyInput()
			want := m.matmul(in, 2, 1, newScratch(), nil)

			sc := newScratch()
			sc.startWorkers(2)
			sc.mode = coreModeEfficiency
			failed := make(chan any, 1)
			go func() {
				defer func() { failed <- recover() }()
				m.matmul(in, 2, 2, sc, nil)
			}()
			select {
			case got := <-failed:
				err, ok := got.(error)
				if !ok || !errors.Is(err, errWindowQoS) {
					t.Fatalf("case=scratch-qos-transition recovered=%v", got)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("case=scratch-qos-transition: the wait was stranded")
			}
			if workers := scratchWorkerCount(sc); workers != 0 {
				t.Fatalf("case=scratch-qos-transition-workers workers=%d want=0", workers)
			}

			// The scratch is still usable: the failed slots were replaced by
			// fresh workers for the next window.
			trace.mu.Lock()
			trace.readErr, trace.writeErr = nil, nil
			trace.mu.Unlock()
			sc.mode = coreModeAll
			out := m.matmul(in, 2, 2, sc, nil)
			for i := range want {
				if want[i] != out[i] {
					t.Fatalf("case=scratch-qos-transition-reuse out[%d]=%v want=%v", i, out[i], want[i])
				}
			}
			putScratch(sc)
		})
	}
}

// tinyQmat is a matrix small enough to run on the scratch's workers without a
// model: two rows, eight columns, sixteen values per dot product.
func tinyQmat() *qmat {
	const k, n = 16, 8
	m := &qmat{k: k, n: n, w: make([]int8, k*n), scale: make([]float32, n), zp: make([]int32, n), sum: make([]int32, n)}
	for c := 0; c < n; c++ {
		m.scale[c] = float32(c+1) / 32
		m.zp[c] = int32(c - 3)
		for r := 0; r < k; r++ {
			m.w[c*k+r] = int8((c*5+r*3)%9 - 4)
			m.sum[c] += int32(m.w[c*k+r])
		}
	}
	return m
}

func tinyInput() []float32 {
	in := make([]float32, 2*16)
	for i := range in {
		in[i] = float32(i%7) - 3
	}
	return in
}
