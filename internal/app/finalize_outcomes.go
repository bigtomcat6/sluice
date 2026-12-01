package app

import (
	"sync"
	"sync/atomic"
)

// finalizeOutcomeCounts holds the same-target terminal-write outcomes consumed
// by storeOperationLogger.finalize. Counters are reset by the logger's drain so
// each minute reports exactly the events observed in that window.
type finalizeOutcomeCounts struct {
	timeout      atomic.Int64
	retrySuccess atomic.Int64
	abandoned    atomic.Int64
}

// finalizeOutcomeRegistry keeps the counters per Dispatcher. The app normally
// owns one dispatcher for the process lifetime; tests build many isolated
// dispatchers, so a package-global counter would bleed outcomes between cases.
var finalizeOutcomeRegistry sync.Map // map[*Dispatcher]*finalizeOutcomeCounts

func (d *Dispatcher) finalizeOutcomeCounters() *finalizeOutcomeCounts {
	if d == nil {
		return nil
	}
	if value, ok := finalizeOutcomeRegistry.Load(d); ok {
		return value.(*finalizeOutcomeCounts)
	}
	value, _ := finalizeOutcomeRegistry.LoadOrStore(d, &finalizeOutcomeCounts{})
	return value.(*finalizeOutcomeCounts)
}

// Compile-time contract for storeOperationLogger.finalize.
var _ func() (timeout, retrySuccess, abandoned int64) = (*Dispatcher)(nil).TakeFinalizeOutcomes

// TakeFinalizeOutcomes returns the same-target terminal-write outcomes since
// the previous call and starts a new window. It is the exact seam for
// storeOperationLogger.finalize:
//
//	storeOperations.finalize = dispatcher.TakeFinalizeOutcomes
func (d *Dispatcher) TakeFinalizeOutcomes() (timeout, retrySuccess, abandoned int64) {
	counters := d.finalizeOutcomeCounters()
	if counters == nil {
		return 0, 0, 0
	}
	return counters.timeout.Swap(0), counters.retrySuccess.Swap(0), counters.abandoned.Swap(0)
}
