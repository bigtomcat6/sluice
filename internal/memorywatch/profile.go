package memorywatch

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime/pprof"
	"sort"
	"strings"
	"sync"
	"time"

	"sluice/internal/platform"
)

const (
	heapProfileMinGap    = 10 * time.Minute
	heapProfileMinGrowth = 64 << 20
	heapProfileKeep      = 3
	heapProfilePrefix    = "heap-"
	heapProfileSuffix    = ".pb.gz"
	heapProfileTempGlob  = ".heap-*"
	heapFileNameLayout   = "20060102T150405.000000000Z"
)

// heapProfiler is the serialized trigger and writer of the bounded heap
// profiles. It records the sampled process high-water mark and the last
// successfully written profile total; neither is a promise about peaks between
// samples.
type heapProfiler struct {
	mu sync.Mutex

	now func() time.Time
	dir string

	minGap time.Duration
	growth uint64
	keep   int
	write  func(dir string, now time.Time) (int64, error)

	maxTotal  uint64
	lastTotal uint64
	lastAt    time.Time
}

func newHeapProfiler(now func() time.Time, dir string) *heapProfiler {
	p := &heapProfiler{
		now:      now,
		dir:      dir,
		minGap:   heapProfileMinGap,
		growth:   heapProfileMinGrowth,
		keep:     heapProfileKeep,
		maxTotal: 0,
	}
	p.write = writeHeapProfile
	return p
}

// consider writes at most one profile when the sampled total is a new process
// high and has grown by growth since the last written profile, or when force is
// true (the pre-reclaim attempt) and the interval allows it. It performs no I/O
// while holding its state lock.
func (p *heapProfiler) consider(total uint64, now time.Time, force bool, warn func(string)) bool {
	if p == nil || p.dir == "" || p.write == nil {
		return false
	}
	p.mu.Lock()
	newHigh := total > p.maxTotal
	if newHigh {
		p.maxTotal = total
	}
	if !force {
		if !newHigh || total < p.lastTotal+p.growth {
			p.mu.Unlock()
			return false
		}
	}
	if !p.lastAt.IsZero() && now.Sub(p.lastAt) < p.minGap {
		p.mu.Unlock()
		return false
	}
	// Reserve the interval before the write so a slow or failing write cannot
	// be retried on every tick.
	p.lastAt = now
	dir := p.dir
	p.mu.Unlock()

	if _, err := p.write(dir, now); err != nil {
		if warn != nil {
			warn("heap_profile")
		}
		return false
	}
	p.mu.Lock()
	p.lastTotal = total
	p.mu.Unlock()
	return true
}

// writeHeapProfile creates one private, atomically published heap profile and
// prunes the directory to the newest keep profiles. The profile uses the
// runtime's existing sampling rate; this package never changes MemProfileRate.
func writeHeapProfile(dir string, now time.Time) (int64, error) {
	if err := platform.EnsurePrivateDir(dir); err != nil {
		return 0, err
	}
	profile := pprof.Lookup("heap")
	if profile == nil {
		return 0, fmt.Errorf("heap profile unavailable")
	}
	file, err := platform.CreatePrivateTemp(dir, heapProfileTempGlob)
	if err != nil {
		return 0, err
	}
	temp := file.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = file.Close()
			_ = os.Remove(temp)
		}
	}()
	if err := profile.WriteTo(file, 0); err != nil {
		return 0, err
	}
	if err := file.Sync(); err != nil {
		return 0, err
	}
	if err := file.Close(); err != nil {
		return 0, err
	}
	if err := platform.VerifyPrivateFile(temp); err != nil {
		return 0, err
	}
	name := heapFileName(now)
	final := filepath.Join(dir, name)
	if err := os.Rename(temp, final); err != nil {
		return 0, err
	}
	cleanup = false
	if err := pruneHeapProfiles(dir, heapProfileKeep); err != nil {
		return 0, err
	}
	info, err := os.Stat(final)
	if err != nil {
		return 0, err
	}
	return info.Size(), nil
}

func heapFileName(now time.Time) string {
	return heapProfilePrefix + now.UTC().Format(heapFileNameLayout) + heapProfileSuffix
}

// pruneHeapProfiles keeps the newest keep heap-profile files and removes stale
// private staging files. Sorting the fixed-width UTC names is chronological.
func pruneHeapProfiles(dir string, keep int) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	var profiles []string
	for _, entry := range entries {
		name := entry.Name()
		switch {
		case strings.HasPrefix(name, heapProfilePrefix) && strings.HasSuffix(name, heapProfileSuffix):
			if entry.Type().IsRegular() {
				profiles = append(profiles, name)
			}
		case strings.HasPrefix(name, ".heap-"):
			_ = os.Remove(filepath.Join(dir, name))
		}
	}
	sort.Strings(profiles)
	if len(profiles) <= keep {
		return nil
	}
	for _, name := range profiles[:len(profiles)-keep] {
		if err := os.Remove(filepath.Join(dir, name)); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}
