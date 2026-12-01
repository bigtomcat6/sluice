package store

import (
	"math/bits"
	"sync"
	"time"
)

// OperationName is a closed identifier for one measured store operation. New
// measurements must add a constant here; ObserveOperation ignores any other
// value so the tracked set and its memory stay bounded.
type OperationName string

const (
	OperationStartAttempt  OperationName = "start_attempt"
	OperationFinishAttempt OperationName = "finish_attempt"
	OperationComplete      OperationName = "complete"
	// OperationFinalizeFailover is observed by the outer caller only. The
	// store's FinalizeFailover does not self-time, so a call that includes the
	// caller's committedFinalizeWriteTimeout is recorded exactly once.
	OperationFinalizeFailover    OperationName = "finalize_failover"
	OperationUsageDayCacheBuild  OperationName = "usage_day_cache_build"
	OperationUsageDayCacheWrite  OperationName = "usage_day_cache_write"
	OperationRoutingSnapshotRead OperationName = "routing_snapshot_read"
)

// The duration window is a fixed histogram, never a sample ring: a burst of
// fast calls cannot evict the minute's earlier slow samples. Count and Max are
// exact; P50/P99 are the upper bounds of their histogram bins, clamped to Max.
// The bins are 1us wide through 1024us and then 64 logarithmic sub-bins per
// octave, about 8ms wide around one second.
const (
	operationHistogramLinearUS = 1024
	operationHistogramSubBins  = 64
	operationHistogramBins     = 4096
)

const (
	operationStartAttemptIndex = iota
	operationFinishAttemptIndex
	operationCompleteIndex
	operationFinalizeFailoverIndex
	operationUsageDayCacheBuildIndex
	operationUsageDayCacheWriteIndex
	operationRoutingSnapshotReadIndex
	operationNameCount
)

var operationNames = [operationNameCount]OperationName{
	operationStartAttemptIndex:        OperationStartAttempt,
	operationFinishAttemptIndex:       OperationFinishAttempt,
	operationCompleteIndex:            OperationComplete,
	operationFinalizeFailoverIndex:    OperationFinalizeFailover,
	operationUsageDayCacheBuildIndex:  OperationUsageDayCacheBuild,
	operationUsageDayCacheWriteIndex:  OperationUsageDayCacheWrite,
	operationRoutingSnapshotReadIndex: OperationRoutingSnapshotRead,
}

// OperationTiming is one operation's summary for the current collection window.
// Count and Max are exact. P50 and P99 are upper bounds of a fixed logarithmic
// histogram bin, never above Max.
type OperationTiming struct {
	Name  OperationName
	Count int64
	P50   time.Duration
	P99   time.Duration
	Max   time.Duration
}

type operationTimingBucket struct {
	count     int64
	max       time.Duration
	histogram []uint64
}

func operationHistogramIndex(elapsed time.Duration) int {
	us := int64(elapsed) / int64(time.Microsecond)
	if us < operationHistogramLinearUS {
		return int(us)
	}
	octave := bits.Len64(uint64(us)) - 1
	base := int64(1) << octave
	sub := (us - base) * operationHistogramSubBins / base
	if sub >= operationHistogramSubBins {
		sub = operationHistogramSubBins - 1
	}
	index := operationHistogramLinearUS + (octave-10)*operationHistogramSubBins + int(sub)
	if index >= operationHistogramBins {
		return operationHistogramBins - 1
	}
	return index
}

func operationHistogramBinUpper(index int) time.Duration {
	if index < operationHistogramLinearUS {
		return time.Duration(index+1) * time.Microsecond
	}
	relative := index - operationHistogramLinearUS
	octave := 10 + relative/operationHistogramSubBins
	sub := relative % operationHistogramSubBins
	base := int64(1) << octave
	width := base / operationHistogramSubBins
	upperUS := base + int64(sub+1)*width
	const maxDurationUS = int64((1<<63 - 1) / int64(time.Microsecond))
	if upperUS > maxDurationUS {
		return time.Duration(1<<63 - 1)
	}
	return time.Duration(upperUS) * time.Microsecond
}

func (b *operationTimingBucket) observe(elapsed time.Duration) {
	b.count++
	if elapsed > b.max {
		b.max = elapsed
	}
	if b.histogram == nil {
		b.histogram = make([]uint64, operationHistogramBins)
	}
	b.histogram[operationHistogramIndex(elapsed)]++
}

// percentile returns the nearest-rank percentile's bin upper bound. Clamping
// to the exact max keeps an estimate from exceeding a single real observation.
func (b *operationTimingBucket) percentile(percent int) time.Duration {
	rank := (int64(percent)*b.count + 99) / 100
	var seen int64
	for i, count := range b.histogram {
		seen += int64(count)
		if seen < rank {
			continue
		}
		upper := operationHistogramBinUpper(i)
		if upper > b.max {
			return b.max
		}
		return upper
	}
	return b.max
}

type operationTimingSet struct {
	mu      sync.Mutex
	buckets [operationNameCount]operationTimingBucket
}

func operationIndex(name OperationName) (int, bool) {
	switch name {
	case OperationStartAttempt:
		return operationStartAttemptIndex, true
	case OperationFinishAttempt:
		return operationFinishAttemptIndex, true
	case OperationComplete:
		return operationCompleteIndex, true
	case OperationFinalizeFailover:
		return operationFinalizeFailoverIndex, true
	case OperationUsageDayCacheBuild:
		return operationUsageDayCacheBuildIndex, true
	case OperationUsageDayCacheWrite:
		return operationUsageDayCacheWriteIndex, true
	case OperationRoutingSnapshotRead:
		return operationRoutingSnapshotReadIndex, true
	}
	return 0, false
}

// ObserveOperation records one actual duration for a named store operation. It
// is a leaf, memory-only seam: it never writes SQLite, changes a caller context
// or returns an error. Unknown names and negative elapsed values are ignored.
func (s *Store) ObserveOperation(name OperationName, elapsed time.Duration) {
	index, ok := operationIndex(name)
	if !ok || elapsed < 0 {
		return
	}
	s.operations.mu.Lock()
	s.operations.buckets[index].observe(elapsed)
	s.operations.mu.Unlock()
}

// observeOperationSince is the one-call defer used by instrumented methods
// after observing the monotonic start instant.
func (s *Store) observeOperationSince(name OperationName, started time.Time) {
	s.ObserveOperation(name, time.Since(started))
}

// TakeOperationTimings returns the current window and resets it. Entries are in
// the fixed closed-name order and only observed operations are returned.
func (s *Store) TakeOperationTimings() []OperationTiming {
	var timings []OperationTiming
	s.operations.mu.Lock()
	for i := range s.operations.buckets {
		b := &s.operations.buckets[i]
		if b.count == 0 {
			continue
		}
		timings = append(timings, OperationTiming{
			Name:  operationNames[i],
			Count: b.count,
			P50:   b.percentile(50),
			P99:   b.percentile(99),
			Max:   b.max,
		})
		b.count, b.max = 0, 0
		clear(b.histogram)
	}
	s.operations.mu.Unlock()
	return timings
}
