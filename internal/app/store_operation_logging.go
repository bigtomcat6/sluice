package app

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"sluice/internal/store"
)

const (
	// storeOperationLogInterval matches the approved per-minute aggregation
	// window. Only one drain runs per tick.
	storeOperationLogInterval = time.Minute
	// storeOperationSlowThreshold is the exclusive budget above which one
	// completed store operation makes the window loggable. Exactly one second
	// is not slow.
	storeOperationSlowThreshold = time.Second
)

// storeOperationLogger drains the store's bounded in-memory operation timings
// once per minute and emits at most one fixed-shape summary when an operation
// exceeded the slow threshold or the window observed a finalization outcome.
// Finalization outcomes ride on that same record so every field comes from one
// window. The counter providers are narrow seams for the failover and
// completion owners; nil providers read as zero until their instrumentation is
// wired. The record never carries request identifiers, routes, bodies or any
// other content.
type storeOperationLogger struct {
	logger *slog.Logger
	take   func() []store.OperationTiming
	// gateWaits returns the window's finalization entrance wait outcomes:
	// gate opened, five-second budget exhausted, or cancelled while waiting.
	gateWaits func() (ready, timeout, cancelled int64)
	// finalize returns the window's terminal-write outcomes: the one-second
	// write timeout, a successful non-gating retry, and a retry abandoned at
	// its bound.
	finalize func() (timeout, retrySuccess, abandoned int64)
	// flushMu keeps one drain/emit window atomic. The ticker and the explicit
	// final flush never overlap, but the lock also makes an accidental second
	// caller harmless.
	flushMu sync.Mutex
}

func newStoreOperationLogger(logger *slog.Logger, take func() []store.OperationTiming) *storeOperationLogger {
	return &storeOperationLogger{logger: logger, take: take}
}

// start runs the periodic drain until the returned stop function is called.
// stop joins the ticker and flushes the last window once; it does not share
// the lifetime of the background workers stopped at the start of drain.
func (l *storeOperationLogger) start() (stop func()) {
	if l == nil {
		return func() {}
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		l.run(ctx)
	}()
	var once sync.Once
	return func() {
		once.Do(func() {
			cancel()
			<-done
			l.flush()
		})
	}
}

// run drains once per interval until its own context is cancelled. It owns
// no durable state and takes no shutdown grace of its own.
func (l *storeOperationLogger) run(ctx context.Context) {
	if l == nil {
		return
	}
	ticker := time.NewTicker(storeOperationLogInterval)
	defer ticker.Stop()
	l.runTicks(ctx, ticker.C)
}

// runTicks is the bounded tick loop used by tests with a fake tick channel.
func (l *storeOperationLogger) runTicks(ctx context.Context, ticks <-chan time.Time) {
	if l == nil {
		return
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticks:
			l.flush()
		}
	}
}

// flush drains exactly one window. Every provider is read even when the
// window stays silent, so an outcome-only minute is reported in its own record
// instead of surfacing later in a slow minute. The slowest operation represents
// a slow minute; an outcome-only minute keeps op and operation statistics at
// zero so the counters are not lost. Every emitted record has the same fields.
func (l *storeOperationLogger) flush() {
	if l == nil {
		return
	}
	l.flushMu.Lock()
	defer l.flushMu.Unlock()
	var slowest store.OperationTiming
	slow := false
	if l.take != nil {
		for _, timing := range l.take() {
			if timing.Max > storeOperationSlowThreshold && (!slow || timing.Max > slowest.Max) {
				slowest, slow = timing, true
			}
		}
	}
	var ready, timeout, cancelled int64
	if l.gateWaits != nil {
		ready, timeout, cancelled = l.gateWaits()
	}
	var finalizeTimeout, retrySuccess, abandoned int64
	if l.finalize != nil {
		finalizeTimeout, retrySuccess, abandoned = l.finalize()
	}
	if !slow && ready+timeout+cancelled+finalizeTimeout+retrySuccess+abandoned == 0 {
		return
	}
	if l.logger == nil {
		return
	}
	l.logger.Warn("store_slow",
		"op", string(slowest.Name),
		"count", slowest.Count,
		"p50_ms", slowest.P50.Milliseconds(),
		"p99_ms", slowest.P99.Milliseconds(),
		"max_ms", slowest.Max.Milliseconds(),
		"ready", ready,
		"timeout", timeout,
		"cancel", cancelled,
		"finalize_timeout", finalizeTimeout,
		"finalize_retry_success", retrySuccess,
		"finalize_retry_abandoned", abandoned,
	)
}
