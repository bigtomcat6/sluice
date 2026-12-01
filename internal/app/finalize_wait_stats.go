package app

import (
	"sync/atomic"

	"sluice/internal/session"
)

// finalizeGateCounters owns the current per-minute finalization entrance wait
// outcomes. Request paths only add; storeOperationLogger drains the whole
// window once per flush through Dispatcher.TakeFinalizeGateWaits.
type finalizeGateCounters struct {
	ready     atomic.Int64
	timeout   atomic.Int64
	cancelled atomic.Int64
}

func (c *finalizeGateCounters) record(outcome session.FinalizeWaitOutcome) {
	switch outcome {
	case session.FinalizeWaitReady:
		c.ready.Add(1)
	case session.FinalizeWaitTimeout:
		c.timeout.Add(1)
	case session.FinalizeWaitCancelled:
		c.cancelled.Add(1)
	}
}

func (c *finalizeGateCounters) take() (ready, timeout, cancelled int64) {
	return c.ready.Swap(0), c.timeout.Swap(0), c.cancelled.Swap(0)
}

// Compile-time contract for storeOperationLogger.gateWaits.
var _ func() (ready, timeout, cancelled int64) = (*Dispatcher)(nil).TakeFinalizeGateWaits

// TakeFinalizeGateWaits returns the finalize-gate outcomes accumulated since
// the previous call and starts a new window. It is the exact seam for
// storeOperationLogger.gateWaits (same (ready, timeout, cancelled) signature):
//
//	storeOperations.gateWaits = dispatcher.TakeFinalizeGateWaits
//
// Only real entrance waits are counted, once per request: a direct/session
// caller, an immediate original-check refusal and a later entrance re-check
// after the one budget was consumed are not waits.
func (d *Dispatcher) TakeFinalizeGateWaits() (ready, timeout, cancelled int64) {
	if d == nil {
		return 0, 0, 0
	}
	return d.finalizeGate.take()
}
