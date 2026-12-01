package app

import (
	"context"
	"log/slog"
	"os"
	"time"

	"sluice/internal/lifecycle"
	"sluice/internal/memorywatch"
	"sluice/internal/processrss"
	"sluice/internal/store"
)

// memoryWatcher is the serve lifecycle boundary for the memory maintenance
// loop. Production uses *memorywatch.Watcher; tests may supply a deterministic
// implementation that records cancel/join ordering.
type memoryWatcher interface {
	Start(context.Context)
	Stop()
	StopAndWait()
}

// privacyMemoryStats builds the fixed numeric privacy projection. It reads
// each provider under its own short lock, in sequence, and never retains a
// value, session or path.
func privacyMemoryStats(privacyCore *privacyRuntime) memorywatch.PrivacyMemory {
	var out memorywatch.PrivacyMemory
	if privacyCore == nil {
		return out
	}
	if privacyCore.journal != nil {
		detail := privacyCore.journal.DetailStats()
		out.DetailRecords, out.DetailSnips, out.DetailBodies = detail.Records, detail.Snips, detail.Bodies
		out.DetailBytes, out.DetailAvailable = detail.Bytes, true
	}
	if privacyCore.service != nil {
		if usage, ok := privacyCore.service.StoreUsage(); ok {
			out.SessionIdleBytes, out.SessionActiveBytes, out.SessionAvailable = usage.IdleBytes, usage.ActiveBytes, true
		}
	}
	// Two installed detectors keep independent in-memory detection caches. The
	// numeric projection sums both, so the line stays complete whichever model
	// is selected.
	if privacyCore.backend != nil {
		cache := privacyCore.backend.DetectionCacheStats()
		out.DetectionCacheEntries += cache.Entries
		out.DetectionCacheBytes += cache.Bytes
		out.DetectionCacheHits += cache.Hits
		out.DetectionCacheMisses += cache.Misses
		out.DetectionCacheEvictions += cache.Evictions
		out.DetectionCacheAvailable = true
	}
	if privacyCore.guard != nil {
		cache := privacyCore.guard.DetectionCacheStats()
		out.DetectionCacheEntries += cache.Entries
		out.DetectionCacheBytes += cache.Bytes
		out.DetectionCacheHits += cache.Hits
		out.DetectionCacheMisses += cache.Misses
		out.DetectionCacheEvictions += cache.Evictions
		out.DetectionCacheAvailable = true
		out.GuardAvailable, out.GuardModelLoaded = true, privacyCore.guard.ModelLoaded()
	}
	return out
}

// coreMemoryStats is the production sampler closure for the watcher.
func coreMemoryStats(privacyCore *privacyRuntime) func() memorywatch.Stats {
	pid := os.Getpid()
	return func() memorywatch.Stats {
		out := memorywatch.Stats{Go: memorywatch.ReadGoMemory(), Privacy: privacyMemoryStats(privacyCore)}
		if rss, ok := processrss.Read(pid); ok {
			out.Process.RSS, out.Process.RSSAvailable = rss, true
		}
		if footprint, ok := processrss.Footprint(pid); ok {
			out.Process.Footprint, out.Process.FootprintAvailable = footprint, true
		}
		return out
	}
}

// coreMemoryWatch builds and wires the idle reclaim watcher. Reclaim order is
// the existing token-store TTL cleanup, then SQLite cache release; the watcher
// itself calls debug.FreeOSMemory after those return.
func coreMemoryWatch(logger *slog.Logger, privacyCore *privacyRuntime, gate *lifecycle.Gate, st *store.Store, stateDir string, now func() time.Time) *memorywatch.Watcher {
	return memorywatch.New(memorywatch.Deps{
		Logger:   logger,
		Now:      now,
		StateDir: stateDir,
		Sample:   coreMemoryStats(privacyCore),
		Idle: func() memorywatch.IdleState {
			since, epoch, active := gate.DataIdle()
			return memorywatch.IdleState{Since: since, Epoch: epoch, Active: active, Ready: gate.Ready()}
		},
		Reclaim: func(ctx context.Context, stillIdle func() bool) error {
			if privacyCore != nil && privacyCore.service != nil {
				privacyCore.service.ExpireIdle(ctx, stillIdle)
			}
			if st != nil && stillIdle() && ctx.Err() == nil {
				return st.Reclaim(ctx)
			}
			return ctx.Err()
		},
	})
}
