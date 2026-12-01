package app

import (
	"testing"

	"sluice/internal/session"
)

func TestFinalizeGateCountersDrainExactlyOneWindow(t *testing.T) {
	var counters finalizeGateCounters
	counters.record(session.FinalizeWaitReady)
	counters.record(session.FinalizeWaitReady)
	counters.record(session.FinalizeWaitTimeout)
	counters.record(session.FinalizeWaitCancelled)
	counters.record(session.FinalizeWaitNotRequested)

	ready, timeout, cancelled := counters.take()
	if ready != 2 || timeout != 1 || cancelled != 1 {
		t.Fatalf("first window = ready %d timeout %d cancelled %d", ready, timeout, cancelled)
	}
	ready, timeout, cancelled = counters.take()
	if ready != 0 || timeout != 0 || cancelled != 0 {
		t.Fatalf("second window retained counts: ready %d timeout %d cancelled %d", ready, timeout, cancelled)
	}
}

func TestTakeFinalizeGateWaitsNilReceiverIsSafe(t *testing.T) {
	var d *Dispatcher
	ready, timeout, cancelled := d.TakeFinalizeGateWaits()
	if ready != 0 || timeout != 0 || cancelled != 0 {
		t.Fatalf("nil dispatcher = ready %d timeout %d cancelled %d", ready, timeout, cancelled)
	}
}
