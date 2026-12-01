package memorywatch

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"sluice/internal/platform"
)

func testLogger() (*slog.Logger, *bytes.Buffer) {
	buf := &bytes.Buffer{}
	return slog.New(slog.NewJSONHandler(buf, &slog.HandlerOptions{ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
		if a.Key == slog.TimeKey {
			a.Key = "ts"
		}
		return a
	}})), buf
}

func memoryStatsLines(t *testing.T, buf *bytes.Buffer) []map[string]any {
	t.Helper()
	var lines []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		if line == "" {
			continue
		}
		var object map[string]any
		if err := json.Unmarshal([]byte(line), &object); err != nil {
			t.Fatalf("non-JSON log line: %v", err)
		}
		if object["msg"] == "memory_stats" {
			lines = append(lines, object)
		}
	}
	return lines
}

func TestIdleReclaimOncePerStreakAndRestartsAfterRequest(t *testing.T) {
	now := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)
	logger, buf := testLogger()
	var mu sync.Mutex
	state := IdleState{Ready: true, Active: 1, Epoch: 1}
	var order []string
	reclaims := 0
	w := New(Deps{
		Logger: logger,
		Now:    func() time.Time { return now },
		Sample: func() Stats {
			order = append(order, "sample")
			return Stats{Go: GoMemory{Total: 1 << 20}}
		},
		Idle: func() IdleState {
			mu.Lock()
			defer mu.Unlock()
			return state
		},
		Reclaim: func(context.Context, func() bool) error {
			mu.Lock()
			defer mu.Unlock()
			order = append(order, "reclaim")
			reclaims++
			return nil
		},
	})
	w.profiler.dir = ""
	w.freeOS = func() { order = append(order, "free_os") }
	w.ctx = context.Background()
	w.lastSample = now // the periodic 5-minute sample must not decide this test

	set := func(at time.Time, s IdleState) {
		now = at
		mu.Lock()
		state = s
		mu.Unlock()
		w.maybeReclaim(at)
	}

	// One active data request never triggers, however long it lasts.
	set(now.Add(3*time.Minute), IdleState{Ready: true, Active: 1, Epoch: 1})
	// The request exits at its own instant; two minutes are required.
	start := now.Add(time.Minute)
	set(start.Add(119*time.Second), IdleState{Ready: true, Active: 0, Epoch: 1, Since: start})
	set(start.Add(120*time.Second), IdleState{Ready: true, Active: 0, Epoch: 1, Since: start})
	// A later tick of the same streak must not reclaim again.
	set(start.Add(180*time.Second), IdleState{Ready: true, Active: 0, Epoch: 1, Since: start})

	// A brief data request raises the epoch and starts a fresh window.
	brief := start.Add(200 * time.Second)
	set(brief, IdleState{Ready: true, Active: 1, Epoch: 2})
	restart := brief.Add(time.Second)
	set(restart.Add(119*time.Second), IdleState{Ready: true, Active: 0, Epoch: 2, Since: restart})
	set(restart.Add(120*time.Second), IdleState{Ready: true, Active: 0, Epoch: 2, Since: restart})

	// A draining or unavailable lifecycle never reclaims.
	set(restart.Add(4*time.Minute), IdleState{Ready: false, Active: 0, Epoch: 2, Since: restart})

	if reclaims != 2 {
		t.Fatalf("reclaims = %d, want 2", reclaims)
	}
	// Each accepted reclaim owns exactly one before sample, reclaim, one
	// FreeOSMemory and one after sample, in that order.
	wantOrder := []string{"sample", "reclaim", "free_os", "sample", "sample", "reclaim", "free_os", "sample"}
	if strings.Join(order, ",") != strings.Join(wantOrder, ",") {
		t.Fatalf("order = %v, want %v", order, wantOrder)
	}
	lines := memoryStatsLines(t, buf)
	if len(lines) != 4 {
		t.Fatalf("memory_stats lines = %d, want 4", len(lines))
	}
	for _, line := range lines {
		if _, ok := line["go_total_bytes"]; !ok {
			t.Fatalf("sample line missing go_total_bytes: %v", line)
		}
	}
}

func TestMemoryStatsCadenceAndNumericFields(t *testing.T) {
	now := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)
	logger, buf := testLogger()
	samples := 0
	w := New(Deps{
		Logger: logger,
		Now:    func() time.Time { return now },
		Sample: func() Stats {
			samples++
			return Stats{
				Go:      GoMemory{HeapObjects: 1, HeapFree: 2, HeapReleased: 3, Stacks: 4, Total: 5, GCGoal: 6, GCCycles: 7},
				Process: ProcessMemory{RSS: 8, RSSAvailable: true, Footprint: 9, FootprintAvailable: true},
				Privacy: PrivacyMemory{
					DetailRecords: 10, DetailSnips: 11, DetailBodies: 12, DetailBytes: 13, DetailAvailable: true,
					SessionIdleBytes: 14, SessionActiveBytes: 15, SessionAvailable: true,
					DetectionCacheEntries: 16, DetectionCacheBytes: 17, DetectionCacheAvailable: true,
					DetectionCacheHits: 18, DetectionCacheMisses: 19, DetectionCacheEvictions: 20,
					GuardAvailable: true, GuardModelLoaded: true,
				},
			}
		},
	})
	w.profiler.dir = ""
	w.lastSample = now

	now = now.Add(4*time.Minute + 59*time.Second)
	w.tick(now)
	if samples != 0 {
		t.Fatalf("sampled before five minutes: %d", samples)
	}
	now = now.Add(time.Second) // 5m: first due tick
	w.tick(now)
	if samples != 1 {
		t.Fatalf("samples at 5m = %d, want 1", samples)
	}
	now = now.Add(time.Second) // 5m1s: not due again
	w.tick(now)
	if samples != 1 {
		t.Fatalf("sampled one second after the previous sample: %d", samples)
	}
	now = now.Add(4*time.Minute + 58*time.Second) // 9m59s
	w.tick(now)
	if samples != 1 {
		t.Fatalf("sampled 4m59s after the previous sample: %d", samples)
	}
	now = now.Add(time.Second) // 10m
	w.tick(now)
	if samples != 2 {
		t.Fatalf("samples at 10m = %d, want 2", samples)
	}
	lines := memoryStatsLines(t, buf)
	if len(lines) != 2 {
		t.Fatalf("memory_stats lines = %d, want 2", len(lines))
	}
	required := []string{
		"go_heap_objects_bytes", "go_heap_free_bytes", "go_heap_released_bytes", "go_stack_bytes",
		"go_total_bytes", "go_gc_goal_bytes", "go_gc_cycles",
		"process_rss_bytes", "process_footprint_bytes",
		"privacy_detail_records", "privacy_detail_snips", "privacy_detail_bodies", "privacy_detail_bytes",
		"privacy_session_idle_bytes", "privacy_session_active_bytes",
		"privacy_detection_cache_entries", "privacy_detection_cache_bytes", "guard_model_loaded",
		"privacy_detection_cache_hits", "privacy_detection_cache_misses", "privacy_detection_cache_evictions",
	}
	for _, line := range lines {
		for _, key := range required {
			value, ok := line[key]
			if !ok {
				t.Fatalf("missing %s: %v", key, line)
			}
			if _, ok := value.(float64); !ok {
				t.Fatalf("%s is not numeric: %T", key, value)
			}
		}
		if guard, _ := line["guard_model_loaded"].(float64); guard != 1 {
			t.Fatalf("guard_model_loaded = %v, want 1", line["guard_model_loaded"])
		}
	}
}

func TestUnavailableProcessAndPrivacyFieldsAreOmitted(t *testing.T) {
	logger, buf := testLogger()
	w := New(Deps{
		Logger: logger,
		Now:    func() time.Time { return time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC) },
		Sample: func() Stats { return Stats{Go: GoMemory{Total: 42}} },
	})
	w.sample(time.Now(), false)
	line := memoryStatsLines(t, buf)[0]
	for _, key := range []string{"process_rss_bytes", "process_footprint_bytes", "privacy_detail_records", "privacy_session_idle_bytes", "privacy_detection_cache_entries", "privacy_detection_cache_hits", "privacy_detection_cache_misses", "privacy_detection_cache_evictions", "guard_model_loaded"} {
		if _, ok := line[key]; ok {
			t.Fatalf("unavailable %s was reported: %v", key, line)
		}
	}
	if total, _ := line["go_total_bytes"].(float64); total != 42 {
		t.Fatalf("go_total_bytes = %v", line["go_total_bytes"])
	}
}

func TestHeapProfilerNewHighGrowthAndInterval(t *testing.T) {
	base := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)
	now := base
	writes := 0
	p := newHeapProfiler(func() time.Time { return now }, "synthetic")
	p.write = func(string, time.Time) (int64, error) {
		writes++
		return 1, nil
	}

	cases := []struct {
		at    time.Duration
		total uint64
		force bool
		want  bool
	}{
		{0, 100 << 20, false, true},                // first new high above 64 MiB
		{5 * time.Minute, 120 << 20, false, false}, // growth < 64 MiB
		{10 * time.Minute, 130 << 20, false, false},
		{15 * time.Minute, 170 << 20, false, true},  // new high and >= 64 MiB growth
		{20 * time.Minute, 200 << 20, false, false}, // growth < 64 MiB
		{25 * time.Minute, 300 << 20, false, true},  // interval satisfied
		{30 * time.Minute, 100 << 20, false, false}, // not a new high
		{30 * time.Minute, 300 << 20, true, false},  // force still interval-limited (5 min)
		{36 * time.Minute, 300 << 20, true, true},   // force allowed after 11 minutes
	}
	for _, c := range cases {
		now = base.Add(c.at)
		if got := p.consider(c.total, now, c.force, nil); got != c.want {
			t.Fatalf("consider at +%s total=%d force=%t = %t, want %t", c.at, c.total, c.force, got, c.want)
		}
	}
	if writes != 4 {
		t.Fatalf("profile writes = %d, want 4", writes)
	}
}

func TestHeapProfileFilesArePrivateAndRetainedThree(t *testing.T) {
	root := t.TempDir()
	logs := root + "/logs"
	base := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)
	files := make([]string, 0, 4)
	for i := 0; i < 4; i++ {
		at := base.Add(time.Duration(i) * 15 * time.Minute)
		if _, err := writeHeapProfile(logs, at); err != nil {
			t.Fatalf("profile %d: %v", i, err)
		}
		files = append(files, heapFileName(at))
	}
	for _, name := range files[:1] {
		if _, err := os.Stat(logs + "/" + name); err == nil {
			t.Fatalf("oldest profile %s was not pruned", name)
		}
	}
	for _, name := range files[1:] {
		path := logs + "/" + name
		info, err := os.Stat(path)
		if err != nil {
			t.Fatalf("retained profile %s: %v", name, err)
		}
		if info.Size() <= 0 {
			t.Fatalf("profile %s is empty", name)
		}
		if err := platform.VerifyPrivateFile(path); err != nil {
			t.Fatalf("profile %s is not private: %v", name, err)
		}
	}
	entries, err := os.ReadDir(logs)
	if err != nil {
		t.Fatal(err)
	}
	profiles := 0
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), heapProfilePrefix) && strings.HasSuffix(entry.Name(), heapProfileSuffix) {
			profiles++
		}
	}
	if profiles != 3 {
		t.Fatalf("retained heap profiles = %d, want 3", profiles)
	}
}

func TestReclaimRevalidatesAfterPrep(t *testing.T) {
	now := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	state := IdleState{Ready: true, Active: 0, Epoch: 1, Since: now.Add(-3 * time.Minute)}
	samples, reclaims, freed := 0, 0, 0
	w := New(Deps{
		Now: func() time.Time { return now },
		Sample: func() Stats {
			samples++
			mu.Lock()
			// A request is admitted while the pre-reclaim observation is running.
			state = IdleState{Ready: true, Active: 1, Epoch: 2, Since: now}
			mu.Unlock()
			return Stats{Go: GoMemory{Total: 1 << 20}}
		},
		Idle: func() IdleState {
			mu.Lock()
			defer mu.Unlock()
			return state
		},
		Reclaim: func(context.Context, func() bool) error {
			reclaims++
			return nil
		},
	})
	w.profiler.dir = ""
	w.freeOS = func() { freed++ }
	w.ctx = context.Background()
	w.maybeReclaim(now)

	if samples != 1 || reclaims != 0 || freed != 0 {
		t.Fatalf("reclaim after admission: samples=%d reclaims=%d freed=%d", samples, reclaims, freed)
	}
}

func TestScheduledReclaimSkipsStaleEpoch(t *testing.T) {
	now := time.Now()
	called := false
	w := New(Deps{
		Idle: func() IdleState {
			// A short request was admitted and completed since scheduling.
			return IdleState{Ready: true, Epoch: 2, Since: now}
		},
		Reclaim: func(context.Context, func() bool) error {
			called = true
			return nil
		},
	})
	completed, err := w.reclaimWhileIdle(context.Background(), 1)
	if called || completed || err != nil {
		t.Fatalf("scheduled work for a stale epoch: called=%t completed=%t err=%v", called, completed, err)
	}
}

func TestReclaimCancelsPendingDBOnAdmission(t *testing.T) {
	now := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	state := IdleState{Ready: true, Active: 0, Epoch: 1, Since: now.Add(-3 * time.Minute)}
	started := make(chan struct{})
	canceled := make(chan struct{})
	samples, freed := 0, 0
	w := New(Deps{
		Now: func() time.Time { return now },
		Sample: func() Stats {
			samples++
			return Stats{Go: GoMemory{Total: 1 << 20}}
		},
		Idle: func() IdleState {
			mu.Lock()
			defer mu.Unlock()
			return state
		},
		Reclaim: func(ctx context.Context, _ func() bool) error {
			close(started)
			select {
			case <-ctx.Done():
				close(canceled)
				return ctx.Err()
			case <-time.After(800 * time.Millisecond):
				return nil
			}
		},
	})
	w.profiler.dir = ""
	w.freeOS = func() { freed++ }
	w.ctx = context.Background()
	done := make(chan struct{})
	go func() { defer close(done); w.maybeReclaim(now) }()

	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("reclaim did not start")
	}
	mu.Lock()
	state = IdleState{Ready: true, Active: 1, Epoch: 2, Since: now}
	mu.Unlock()

	select {
	case <-done:
	case <-time.After(400 * time.Millisecond):
		t.Fatal("reclaim did not cancel promptly after admission")
	}
	select {
	case <-canceled:
	default:
		t.Fatal("reclaim context was not canceled")
	}
	if freed != 0 || samples != 1 {
		t.Fatalf("reclaim after cancellation: freed=%d samples=%d", freed, samples)
	}
}

func TestWatcherCancelsReclaimAndJoins(t *testing.T) {
	now := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)
	ctx, cancel := context.WithCancel(context.Background())
	entered := make(chan struct{})
	var once sync.Once
	w := New(Deps{
		Now:    func() time.Time { return now },
		Sample: func() Stats { return Stats{Go: GoMemory{Total: 1}} },
		Idle: func() IdleState {
			return IdleState{Ready: true, Active: 0, Epoch: 1, Since: now.Add(-3 * time.Minute)}
		},
		Reclaim: func(ctx context.Context, _ func() bool) error {
			once.Do(func() { close(entered) })
			<-ctx.Done()
			return ctx.Err()
		},
	})
	w.profiler.dir = ""
	w.freeOS = func() {}
	w.Start(ctx)
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		cancel()
		w.StopAndWait()
		t.Fatal("reclaim never started")
	}
	cancel()
	w.StopAndWait()
}
