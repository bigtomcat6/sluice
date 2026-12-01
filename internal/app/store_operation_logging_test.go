package app

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"sluice/internal/store"
)

func storeSlowEvents(t *testing.T, logs *bytes.Buffer) []map[string]any {
	t.Helper()
	var events []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(logs.String()), "\n") {
		if line == "" {
			continue
		}
		var event map[string]any
		if err := json.Unmarshal([]byte(line), &event); err != nil {
			t.Fatalf("decode log line %q: %v", line, err)
		}
		events = append(events, event)
	}
	return events
}

func TestStoreOperationLoggerReportsSlowestOperationWithFixedFields(t *testing.T) {
	var logs bytes.Buffer
	timings := []store.OperationTiming{
		{Name: store.OperationStartAttempt, Count: 3, P50: 10 * time.Millisecond, P99: 20 * time.Millisecond, Max: 30 * time.Millisecond},
		{Name: store.OperationComplete, Count: 2, P50: 500 * time.Millisecond, P99: 1500 * time.Millisecond, Max: 1600 * time.Millisecond},
	}
	l := newStoreOperationLogger(newRequestLogger(&logs), func() []store.OperationTiming { return timings })
	l.gateWaits = func() (int64, int64, int64) { return 2, 1, 3 }
	l.finalize = func() (int64, int64, int64) { return 4, 5, 6 }
	l.flush()

	events := storeSlowEvents(t, &logs)
	if len(events) != 1 {
		t.Fatalf("events = %d, want 1: %s", len(events), logs.String())
	}
	event := events[0]
	if event["msg"] != "store_slow" || event["level"] != "WARN" {
		t.Fatalf("event = %v", event)
	}
	want := map[string]any{
		"op": "complete", "count": float64(2),
		"p50_ms": float64(500), "p99_ms": float64(1500), "max_ms": float64(1600),
		"ready": float64(2), "timeout": float64(1), "cancel": float64(3),
		"finalize_timeout": float64(4), "finalize_retry_success": float64(5), "finalize_retry_abandoned": float64(6),
	}
	for key, value := range want {
		if event[key] != value {
			t.Fatalf("%s = %#v, want %#v in %v", key, event[key], value, event)
		}
	}
	// Fixed numbers only: no request id, route, body or other content.
	if len(event) != 14 {
		t.Fatalf("unexpected fields: %v", event)
	}
	for _, key := range []string{"request_id", "session", "route", "body", "error"} {
		if _, ok := event[key]; ok {
			t.Fatalf("content field %q leaked: %v", key, event)
		}
	}
}

func TestStoreOperationLoggerReportsWaitOnlyWindow(t *testing.T) {
	var logs bytes.Buffer
	l := newStoreOperationLogger(newRequestLogger(&logs), func() []store.OperationTiming {
		return []store.OperationTiming{{Name: store.OperationComplete, Count: 9, P50: time.Millisecond, P99: 2 * time.Millisecond, Max: 3 * time.Millisecond}}
	})
	l.gateWaits = func() (int64, int64, int64) { return 0, 1, 0 }
	l.finalize = func() (int64, int64, int64) { return 7, 8, 9 }
	l.flush()

	events := storeSlowEvents(t, &logs)
	if len(events) != 1 {
		t.Fatalf("events = %d, want 1: %s", len(events), logs.String())
	}
	event := events[0]
	if event["op"] != "" || event["count"] != float64(0) || event["p50_ms"] != float64(0) || event["p99_ms"] != float64(0) || event["max_ms"] != float64(0) {
		t.Fatalf("wait-only window reported an operation: %v", event)
	}
	if event["timeout"] != float64(1) || event["ready"] != float64(0) || event["cancel"] != float64(0) {
		t.Fatalf("gate counts = %v", event)
	}
	if event["finalize_timeout"] != float64(7) || event["finalize_retry_success"] != float64(8) || event["finalize_retry_abandoned"] != float64(9) {
		t.Fatalf("finalize counts = %v", event)
	}
}

func TestStoreOperationLoggerOneSecondIsNotSlow(t *testing.T) {
	for _, tc := range []struct {
		name  string
		max   time.Duration
		gates func() (int64, int64, int64)
		want  int
	}{
		{name: "exactly one second", max: time.Second, want: 0},
		{name: "over one second", max: time.Second + time.Millisecond, want: 1},
		{name: "no operation or wait", max: 0, want: 0},
		{name: "wait without slow operation", max: 0, gates: func() (int64, int64, int64) { return 1, 0, 0 }, want: 1},
		{name: "cancelled wait without slow operation", max: 0, gates: func() (int64, int64, int64) { return 0, 0, 1 }, want: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer
			var drains atomic.Int64
			l := newStoreOperationLogger(newRequestLogger(&logs), func() []store.OperationTiming {
				drains.Add(1)
				if tc.max == 0 {
					return nil
				}
				return []store.OperationTiming{{Name: store.OperationComplete, Count: 1, Max: tc.max}}
			})
			l.gateWaits = tc.gates
			l.flush()
			if got := len(storeSlowEvents(t, &logs)); got != tc.want {
				t.Fatalf("events = %d, want %d: %s", got, tc.want, logs.String())
			}
			if got := drains.Load(); got != 1 {
				t.Fatalf("drains = %d, want one per flush", got)
			}
		})
	}
}

func TestStoreOperationLoggerReportsFinalizeOutcomeOnlyWindow(t *testing.T) {
	var logs bytes.Buffer
	var retrySuccess atomic.Int64
	var slow atomic.Bool
	l := newStoreOperationLogger(newRequestLogger(&logs), func() []store.OperationTiming {
		if !slow.Load() {
			return nil
		}
		return []store.OperationTiming{{Name: store.OperationComplete, Count: 1, P50: time.Second, P99: time.Second, Max: time.Second + time.Millisecond}}
	})
	l.finalize = func() (int64, int64, int64) { return 0, retrySuccess.Swap(0), 0 }
	retrySuccess.Store(1)

	// A quiet minute with only a finalize outcome is emitted in that same
	// window and drained, not carried into a later slow minute.
	l.flush()
	first := storeSlowEvents(t, &logs)
	if len(first) != 1 {
		t.Fatalf("outcome-only events = %d, want 1: %s", len(first), logs.String())
	}
	event := first[0]
	if event["op"] != "" || event["count"] != float64(0) || event["p50_ms"] != float64(0) || event["p99_ms"] != float64(0) || event["max_ms"] != float64(0) {
		t.Fatalf("outcome-only window reported an operation: %v", event)
	}
	if event["ready"] != float64(0) || event["timeout"] != float64(0) || event["cancel"] != float64(0) {
		t.Fatalf("gate counts = %v", event)
	}
	if event["finalize_timeout"] != float64(0) || event["finalize_retry_success"] != float64(1) || event["finalize_retry_abandoned"] != float64(0) {
		t.Fatalf("finalize counts = %v", event)
	}

	// The next quiet minute has no stale outcome and stays silent.
	logs.Reset()
	l.flush()
	if events := storeSlowEvents(t, &logs); len(events) != 0 {
		t.Fatalf("adjacent quiet minute repeated an outcome: %v", events)
	}

	// A later slow minute must not inherit the drained retry.
	slow.Store(true)
	logs.Reset()
	l.flush()
	events := storeSlowEvents(t, &logs)
	if len(events) != 1 {
		t.Fatalf("slow events = %d, want 1: %s", len(events), logs.String())
	}
	slowEvent := events[0]
	if slowEvent["op"] != "complete" || slowEvent["max_ms"] != float64(1001) {
		t.Fatalf("slow operation = %v", slowEvent)
	}
	if slowEvent["finalize_retry_success"] != float64(0) {
		t.Fatalf("retry leaked into a later minute: %v", slowEvent)
	}
}

func TestStoreOperationLoggerFinalWindowFlushesAfterStop(t *testing.T) {
	var logs bytes.Buffer
	var retrySuccess atomic.Int64
	l := newStoreOperationLogger(newRequestLogger(&logs), func() []store.OperationTiming { return nil })
	l.finalize = func() (int64, int64, int64) { return 0, retrySuccess.Swap(0), 0 }
	stop := l.start()
	retrySuccess.Store(1)
	stop()

	events := storeSlowEvents(t, &logs)
	if len(events) != 1 {
		t.Fatalf("final window events = %d, want 1: %s", len(events), logs.String())
	}
	event := events[0]
	if event["op"] != "" || event["finalize_retry_success"] != float64(1) {
		t.Fatalf("final window = %v", event)
	}
	// Stopping twice and then draining an empty window must not repeat a record
	// or emit a blank periodic log.
	stop()
	l.flush()
	if got := len(storeSlowEvents(t, &logs)); got != 1 {
		t.Fatalf("events after repeated stop = %d, want 1: %s", got, logs.String())
	}
}

func TestStoreOperationLoggerDrainsOncePerTick(t *testing.T) {
	var logs bytes.Buffer
	var drains atomic.Int64
	drained := make(chan struct{}, 1)
	l := newStoreOperationLogger(newRequestLogger(&logs), func() []store.OperationTiming {
		drains.Add(1)
		drained <- struct{}{}
		return nil
	})
	ticks := make(chan time.Time)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		l.runTicks(ctx, ticks)
	}()
	ticks <- time.Now()
	<-drained
	cancel()
	<-done
	if got := drains.Load(); got != 1 {
		t.Fatalf("drains = %d, want 1", got)
	}
	if logs.Len() != 0 {
		t.Fatalf("idle window logged: %s", logs.String())
	}
}

func TestStoreOperationLoggerNilInputsAreSafe(t *testing.T) {
	var l *storeOperationLogger
	l.flush()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	l.runTicks(ctx, nil)

	silent := newStoreOperationLogger(nil, func() []store.OperationTiming { return nil })
	silent.gateWaits = func() (int64, int64, int64) { return 1, 0, 0 }
	silent.flush()
}
