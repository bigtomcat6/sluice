package capacity

import (
	"sync"
	"time"
)

// fakeClock is the shared clock for the capacity engine tests. Advance runs
// due callbacks without holding the clock lock so callbacks may inspect or
// schedule timers. The clock is safe for concurrent callers.
type fakeClock struct {
	mu     sync.Mutex
	now    time.Time
	seq    uint64
	timers []*fakeTimer
}

type fakeTimer struct {
	at      time.Time
	seq     uint64
	fn      func()
	stopped bool
	fired   bool
}

func newFakeClock(now time.Time) *fakeClock {
	return &fakeClock{now: now}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) AfterFunc(d time.Duration, fn func()) func() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.seq++
	timer := &fakeTimer{at: c.now.Add(d), seq: c.seq, fn: fn}
	c.timers = append(c.timers, timer)
	return func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		if timer.fired || timer.stopped {
			return
		}
		timer.stopped = true
	}
}

// Advance moves the clock forward and runs every callback that becomes due,
// including callbacks scheduled by other callbacks for the new instant. Ties
// run in registration order.
func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
	for {
		c.mu.Lock()
		due := c.nextDueLocked()
		if due == nil {
			c.mu.Unlock()
			return
		}
		due.fired = true
		c.mu.Unlock()
		due.fn()
	}
}

func (c *fakeClock) nextDueLocked() *fakeTimer {
	var due *fakeTimer
	for _, timer := range c.timers {
		if timer.stopped || timer.fired || timer.at.After(c.now) {
			continue
		}
		if due == nil || timer.at.Before(due.at) || (timer.at.Equal(due.at) && timer.seq < due.seq) {
			due = timer
		}
	}
	return due
}

// set moves the clock without running timers, matching the plan's clock-jump
// cases.
func (c *fakeClock) set(now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = now
}

// lastTimerForTest returns the most recently registered timer, including one
// already stopped, so a test can model a callback that was delivered just
// before its stop took effect.
func (c *fakeClock) lastTimerForTest() *fakeTimer {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.timers) == 0 {
		return nil
	}
	return c.timers[len(c.timers)-1]
}

// fireForTest runs a timer's callback regardless of stopped/fired state. Only
// the engine's own generation guard decides whether it has an effect.
func (c *fakeClock) fireForTest(timer *fakeTimer) {
	timer.fn()
}

func (c *fakeClock) timerCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	count := 0
	for _, timer := range c.timers {
		if !timer.stopped && !timer.fired {
			count++
		}
	}
	return count
}
