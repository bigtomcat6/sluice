package memorywatch

import (
	"runtime/debug"
	"runtime/metrics"
)

// Go metric keys from the runtime/metrics contract. Total is deliberately
// /memory/classes/total:bytes, the sampled process-wide Go total, not heap
// objects alone.
var goMetricKeys = [...]string{
	"/memory/classes/heap/objects:bytes",
	"/memory/classes/heap/free:bytes",
	"/memory/classes/heap/released:bytes",
	"/memory/classes/heap/stacks:bytes",
	"/memory/classes/total:bytes",
	"/gc/heap/goal:bytes",
	"/gc/cycles/total:gc-cycles",
}

// ReadGoMemory samples the fixed runtime/metrics projection. A metric missing
// from this Go runtime stays zero rather than being fabricated from another
// class; the listed keys are stable in the supported toolchain.
func ReadGoMemory() GoMemory {
	samples := make([]metrics.Sample, len(goMetricKeys))
	for i, key := range goMetricKeys {
		samples[i].Name = key
	}
	metrics.Read(samples)
	var out GoMemory
	for i := range samples {
		if samples[i].Value.Kind() != metrics.KindUint64 {
			continue
		}
		value := samples[i].Value.Uint64()
		switch samples[i].Name {
		case "/memory/classes/heap/objects:bytes":
			out.HeapObjects = value
		case "/memory/classes/heap/free:bytes":
			out.HeapFree = value
		case "/memory/classes/heap/released:bytes":
			out.HeapReleased = value
		case "/memory/classes/heap/stacks:bytes":
			out.Stacks = value
		case "/memory/classes/total:bytes":
			out.Total = value
		case "/gc/heap/goal:bytes":
			out.GCGoal = value
		case "/gc/cycles/total:gc-cycles":
			out.GCCycles = value
		}
	}
	return out
}

func defaultFreeOS() { debug.FreeOSMemory() }
