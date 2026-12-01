package guard

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// pinCores gives a test an exact all-core count and a matching pool, restoring
// both afterwards. Production fixes the all-core limit and starts the pool once
// when the package starts; only tests replace them.
func pinCores(t *testing.T, n int) {
	t.Helper()
	oldCores, oldStart := corePool, coresAtStart
	coresAtStart = n
	corePool = newCoreBudget(n)
	t.Cleanup(func() {
		corePool, coresAtStart = oldCores, oldStart
	})
}

func (p *coreBudget) setLimit(limit int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.setLimitLocked(limit)
}

func take(want int) int {
	held, _ := corePool.reserve(nil, func(int) int { return max(1, want) })
	return held
}

// TestReadsOnFewCores runs a child test binary at a real GOMAXPROCS of 1, 10
// and 32. In each child Cores() reports the rule for the value the process
// actually started with, and changing GOMAXPROCS afterwards does not move it.
func TestReadsOnFewCores(t *testing.T) {
	if raw := os.Getenv("GUARD_CORES_PROBE"); raw != "" {
		probeStartupCores(t, raw)
		return
	}
	for _, procs := range []int{1, 10, 32} {
		t.Run(strconv.Itoa(procs), func(t *testing.T) {
			cmd := exec.Command(os.Args[0], "-test.run=^TestReadsOnFewCores$")
			cmd.Env = append(coresProbeEnv(os.Environ()),
				"GOMAXPROCS="+strconv.Itoa(procs),
				"GUARD_CORES_PROBE="+strconv.Itoa(procs),
			)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("GOMAXPROCS=%d: %v\n%s", procs, err, out)
			}
		})
	}
}

// probeStartupCores checks Cores() against the GOMAXPROCS the child process
// started with, then moves GOMAXPROCS and checks Cores() stays put.
func probeStartupCores(t *testing.T, raw string) {
	t.Helper()
	procs, err := strconv.Atoi(raw)
	if err != nil {
		t.Fatalf("probe GOMAXPROCS=%q: %v", raw, err)
	}
	if got := runtime.GOMAXPROCS(0); got != procs {
		t.Fatalf("child started with GOMAXPROCS=%d, want %d", got, procs)
	}
	want := clampCores(procs)
	if got := Cores(); got != want {
		t.Fatalf("startup GOMAXPROCS=%d: Cores()=%d, want %d", procs, got, want)
	}
	if got := corePool.currentLimit(); got != want {
		t.Fatalf("startup GOMAXPROCS=%d: core pool limit=%d, want %d", procs, got, want)
	}
	runtime.GOMAXPROCS(procs + 3)
	if got := runtime.GOMAXPROCS(0); got != procs+3 {
		t.Fatalf("GOMAXPROCS change did not take: got %d, want %d", got, procs+3)
	}
	if got := Cores(); got != want {
		t.Fatalf("after GOMAXPROCS=%d: Cores()=%d, want startup value %d", procs+3, got, want)
	}
}

// coresProbeEnv drops inherited probe settings so the child starts with the
// GOMAXPROCS this run chose.
func coresProbeEnv(environ []string) []string {
	out := make([]string, 0, len(environ)+2)
	for _, kv := range environ {
		if strings.HasPrefix(kv, "GOMAXPROCS=") || strings.HasPrefix(kv, "GUARD_CORES_PROBE=") {
			continue
		}
		out = append(out, kv)
	}
	return out
}

// pinEfficiency fakes the detected Efficiency-perflevel CPU count for one
// test. It is hardware input, not a setting, so every test that needs the mode
// to become effective replaces it explicitly.
func pinEfficiency(t *testing.T, cpus int) {
	t.Helper()
	old := efficiencyCores
	efficiencyCores = cpus
	t.Cleanup(func() { efficiencyCores = old })
}

// pinMode sets a core mode and restores all at the end. pinCores also restores
// the pool/mode; this keeps each test's own effect visible until its cleanup.
func pinMode(t *testing.T, mode string) {
	t.Helper()
	SetCoreMode(mode)
	t.Cleanup(func() { SetCoreMode("all") })
}

type qosTrace struct {
	mu        sync.Mutex
	writes    []qosClass
	readValue qosClass
	readErr   error
	writeErr  func(qosClass) error
}

func (q *qosTrace) read() (qosClass, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.readValue, q.readErr
}

func (q *qosTrace) write(class qosClass) error {
	q.mu.Lock()
	q.writes = append(q.writes, class)
	errHook := q.writeErr
	q.mu.Unlock()
	if errHook != nil {
		return errHook(class)
	}
	return nil
}

func (q *qosTrace) snapshot() []qosClass {
	q.mu.Lock()
	defer q.mu.Unlock()
	return append([]qosClass(nil), q.writes...)
}

func pinQoS(t *testing.T, trace *qosTrace) {
	t.Helper()
	oldRead, oldWrite := readThreadQoS, writeThreadQoS
	readThreadQoS, writeThreadQoS = trace.read, trace.write
	t.Cleanup(func() {
		readThreadQoS, writeThreadQoS = oldRead, oldWrite
	})
}

func TestCoreModeResizeGovernsNewWindows(t *testing.T) {
	pinCores(t, 4)
	pinEfficiency(t, 2)
	pinMode(t, "all")
	trace := &qosTrace{readValue: qosClass(0x15)} // QOS_CLASS_DEFAULT
	pinQoS(t, trace)

	var inputs [][]token
	for i := 0; i < 8; i++ {
		inputs = append(inputs, patternTokens(1))
	}
	firstGate := make(chan struct{})
	secondGate := make(chan struct{})
	firstStarted := make(chan struct{}, 8)
	secondStarted := make(chan struct{}, 8)
	var calls, inFirst, inSecond atomic.Int32
	var maxFirst, maxSecond atomic.Int32
	var third atomic.Bool
	updateMax := func(dst *atomic.Int32, n int32) {
		for {
			old := dst.Load()
			if n <= old || dst.CompareAndSwap(old, n) {
				return
			}
		}
	}
	spans, done, err := func() ([][]Span, []bool, error) {
		var spans [][]Span
		var done []bool
		var err error
		finished := make(chan struct{})
		go func() {
			defer close(finished)
			spans, done, err = findCallUsing(context.Background(), inputs, nil, goForward(func(ids []int, procs int) []float32 {
				switch call := calls.Add(1); {
				case call <= 4:
					n := inFirst.Add(1)
					updateMax(&maxFirst, n)
					firstStarted <- struct{}{}
					<-firstGate
					inFirst.Add(-1)
				default:
					n := inSecond.Add(1)
					updateMax(&maxSecond, n)
					if n > 2 {
						third.Store(true)
					}
					secondStarted <- struct{}{}
					<-secondGate
					inSecond.Add(-1)
				}
				return quietLogits(ids, procs)
			}), Cores())
		}()
		for range 4 {
			<-firstStarted
		}
		// Existing windows keep reading; later ones see the smaller limit.
		pinMode(t, "efficiency")
		if got := Cores(); got != 2 {
			t.Fatalf("case=resize-shrink cores=%d want=2", got)
		}
		close(firstGate)
		for range 2 {
			<-secondStarted
		}
		// No third window may start while the new limit is two.
		time.Sleep(100 * time.Millisecond)
		if third.Load() {
			t.Fatal("case=resize-shrink: third window started over the new limit")
		}
		// Growing the limit lets the remaining windows start at once.
		pinMode(t, "all")
		if got := Cores(); got != 4 {
			t.Fatalf("case=resize-grow cores=%d want=4", got)
		}
		for range 2 {
			<-secondStarted
		}
		close(secondGate)
		<-finished
		return spans, done, err
	}()
	if err != nil {
		t.Fatalf("case=resize-find code=%s", err)
	}
	if got := maxFirst.Load(); got != 4 {
		t.Fatalf("case=resize-existing max=%d want=4", got)
	}
	if got := maxSecond.Load(); got != 4 {
		t.Fatalf("case=resize-new max=%d want=4", got)
	}
	for i, ok := range done {
		if !ok {
			t.Fatalf("case=resize-done done=%t input=%d", ok, i)
		}
	}
	for i, span := range spans {
		if span != nil {
			t.Fatalf("case=resize-spans input=%d spans=%v", i, span)
		}
	}
}

func TestWindowModeSnapshotsAtAdmission(t *testing.T) {
	pinCores(t, 2)
	pinEfficiency(t, 2)
	pinMode(t, "all")
	trace := &qosTrace{readValue: qosClass(0x15)}
	pinQoS(t, trace)

	var inputs [][]token
	for i := 0; i < 4; i++ {
		inputs = append(inputs, patternTokens(1))
	}
	gate := make(chan struct{})
	started := make(chan struct{}, 4)
	var mu sync.Mutex
	var modes []coreMode
	finished := make(chan struct{})
	var done []bool
	var err error
	go func() {
		defer close(finished)
		_, done, err = findCallUsing(context.Background(), inputs, nil, func(ctx context.Context, ids []int, procs int) ([]float32, error) {
			mu.Lock()
			modes = append(modes, windowMode(ctx))
			mu.Unlock()
			started <- struct{}{}
			<-gate
			return quietLogits(ids, procs), nil
		}, Cores())
	}()
	for range 2 {
		<-started
	}
	// The first two windows were admitted under all; a toggle now applies to
	// the two waiting for a permit.
	pinMode(t, "efficiency")
	close(gate)
	for range 2 {
		<-started
	}
	<-finished
	if err != nil {
		t.Fatalf("case=mode-snapshot code=%s", err)
	}
	for i, ok := range done {
		if !ok {
			t.Fatalf("case=mode-snapshot-done done=%t input=%d", ok, i)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if want := []coreMode{coreModeAll, coreModeAll, coreModeEfficiency, coreModeEfficiency}; !reflect.DeepEqual(modes, want) {
		t.Fatalf("case=mode-snapshot modes=%v want=%v", modes, want)
	}
}

// A permit can be taken before the serialized stop check, while the mode is
// still "all". If the stop callback downsizes to efficiency, the window admitted
// after it must not run with the old, larger reservation: the admission binds
// the new mode and limit before the forward sees it.
func TestWindowAdmissionBindsModeAndLimitAfterResize(t *testing.T) {
	pinCores(t, 4)
	pinEfficiency(t, 2)
	pinMode(t, "all")
	trace := &qosTrace{readValue: qosClass(0x15)}
	pinQoS(t, trace)

	var mode coreMode
	var threads, heldDuring int
	stopCalls := 0
	_, done, err := findCallUsing(context.Background(), [][]token{patternTokens(1)}, func() error {
		stopCalls++
		SetCoreMode("efficiency")
		return nil
	}, func(ctx context.Context, ids []int, procs int) ([]float32, error) {
		mode, threads = windowMode(ctx), procs
		heldDuring = corePool.heldCount()
		return quietLogits(ids, procs), nil
	}, Cores())
	if err != nil {
		t.Fatalf("case=admission-resize code=%s", err)
	}
	if stopCalls != 1 {
		t.Fatalf("case=admission-resize-stop calls=%d want=1", stopCalls)
	}
	if !done[0] {
		t.Fatal("case=admission-resize-not-done")
	}
	if mode != coreModeEfficiency {
		t.Fatalf("case=admission-resize-mode mode=%d want=efficiency", mode)
	}
	if got := Cores(); got != 2 {
		t.Fatalf("case=admission-resize-cores cores=%d want=2", got)
	}
	if threads != 2 || heldDuring != 2 {
		t.Fatalf("case=admission-resize-grant threads=%d held=%d want=2", threads, heldDuring)
	}
	if got := corePool.heldCount(); got != 0 {
		t.Fatalf("case=admission-resize-release held=%d", got)
	}
}

func TestWindowAdmissionRetriesOvercommittedReservationsAfterShrink(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pinCores(t, 8)
		pinEfficiency(t, 6)
		pinQoS(t, &qosTrace{readValue: qosClass(0x15)})
		inputs := make([][]token, 8)
		for i := range inputs {
			inputs[i] = []token{{id: i, end: 1}}
		}
		checking, shrink, drain := make(chan struct{}), make(chan struct{}), make(chan struct{})
		started := make(chan int, len(inputs))
		finished := make(chan struct{})
		var checks int
		var done []bool
		var err error
		go func() {
			defer close(finished)
			_, done, err = findCallUsing(context.Background(), inputs, func() error {
				checks++
				if checks == 1 {
					close(checking)
					<-shrink
					SetCoreMode("efficiency") // must not need the admission lock
				}
				return nil
			}, func(ctx context.Context, ids []int, procs int) ([]float32, error) {
				if windowMode(ctx) != coreModeEfficiency || procs != 1 {
					t.Errorf("window %d: mode=%v threads=%d", ids[1], windowMode(ctx), procs)
				}
				started <- ids[1]
				<-drain
				return quietLogits(ids, procs), nil
			}, Cores())
		}()
		<-checking
		// Mutex waits behind stop aren't durable to synctest.Wait.
		for corePool.heldCount() != 8 {
			runtime.Gosched()
		}
		close(shrink)
		synctest.Wait()
		seen := [8]int{}
		if n := len(started); n != 6 {
			t.Errorf("after shrink: started %d windows concurrently, want 6", n)
		} else {
			for range n {
				seen[<-started]++
			}
			if seen != [8]int{1, 1, 1, 1, 1, 1} {
				t.Errorf("first admissions did not take the queue prefix: %v", seen)
			}
		}
		close(drain)
		<-finished
		for len(started) > 0 {
			seen[<-started]++
		}
		if err != nil || !reflect.DeepEqual(done, []bool{true, true, true, true, true, true, true, true}) ||
			seen != [8]int{1, 1, 1, 1, 1, 1, 1, 1} || checks != 8 || corePool.heldCount() != 0 {
			t.Fatalf("completion: done=%v err=%v reads=%v stop checks=%d held=%d", done, err, seen, checks, corePool.heldCount())
		}
	})
}

func TestWindowThreadUsesSnapshotMode(t *testing.T) {
	pinCores(t, 2)
	pinEfficiency(t, 2)
	pinMode(t, "efficiency")
	trace := &qosTrace{readValue: qosClass(0x15)}
	pinQoS(t, trace)
	var got coreMode
	clean := windowThread(coreModeEfficiency, func() {
		got = windowMode(withWindowMode(context.Background(), coreModeAll))
	})
	if !clean {
		t.Fatal("case=window-mode-carrier: clean=false")
	}
	if got != coreModeAll {
		t.Fatalf("case=window-mode-carrier mode=%d want=all", got)
	}
}

func TestWindowQoSRestoresAfterErrorAndPanic(t *testing.T) {
	pinCores(t, 1)
	pinEfficiency(t, 2)
	pinMode(t, "efficiency")

	trace := &qosTrace{readValue: qosClass(0x15)}
	pinQoS(t, trace)
	wantErr := errors.New("synthetic window error")
	_, err := findTokensUsing(context.Background(), patternTokens(1), func(context.Context, []int, int) ([]float32, error) {
		return nil, wantErr
	}, 1)
	if !errors.Is(err, wantErr) {
		t.Fatalf("case=window-qos-error code=%v", err)
	}
	if got := trace.snapshot(); !reflect.DeepEqual(got, []qosClass{qosBackground, 0x15}) {
		t.Fatalf("case=window-qos-error classes=%v", got)
	}

	trace.mu.Lock()
	trace.writes = nil
	trace.mu.Unlock()
	func() {
		defer func() {
			if r := recover(); r != "synthetic window panic" {
				t.Fatalf("case=window-qos-panic recovered=%v", r)
			}
		}()
		_, _ = findTokensUsing(context.Background(), patternTokens(1), func(context.Context, []int, int) ([]float32, error) {
			panic("synthetic window panic")
		}, 1)
	}()
	if got := trace.snapshot(); !reflect.DeepEqual(got, []qosClass{qosBackground, 0x15}) {
		t.Fatalf("case=window-qos-panic classes=%v", got)
	}
}

// A window that cannot enter BACKGROUND must fail explicitly, not compute at
// normal priority as if the efficiency mode had been applied.
func TestWindowQoSTransitionFailureRunsNoWindow(t *testing.T) {
	pinCores(t, 2)
	pinEfficiency(t, 2)
	pinMode(t, "efficiency")

	for _, tc := range []struct {
		name  string
		setup func(*qosTrace)
	}{
		{name: "read", setup: func(q *qosTrace) { q.readErr = errors.New("synthetic QoS read failure") }},
		{name: "downgrade", setup: func(q *qosTrace) {
			q.writeErr = func(class qosClass) error {
				if class == qosBackground {
					return errors.New("synthetic QoS downgrade failure")
				}
				return nil
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			trace := &qosTrace{readValue: qosClass(0x15)}
			tc.setup(trace)
			pinQoS(t, trace)
			var calls atomic.Int32
			_, err := findTokensUsing(context.Background(), patternTokens(1), func(ctx context.Context, ids []int, procs int) ([]float32, error) {
				calls.Add(1)
				return quietLogits(ids, procs), nil
			}, 1)
			if !errors.Is(err, errWindowQoS) {
				t.Fatalf("case=window-qos-transition err=%v", err)
			}
			if got := calls.Load(); got != 0 {
				t.Fatalf("case=window-qos-transition-ran calls=%d want=0", got)
			}
			if got := corePool.heldCount(); got != 0 {
				t.Fatalf("case=window-qos-transition-held held=%d", got)
			}
		})
	}
}

func TestWindowQoSFailedRestoreStopsWorker(t *testing.T) {
	pinCores(t, 1)
	pinEfficiency(t, 1)
	pinMode(t, "efficiency")
	trace := &qosTrace{readValue: qosClass(0x15)}
	trace.writeErr = func(class qosClass) error {
		if class == qosBackground {
			return nil
		}
		return errors.New("synthetic restore failure")
	}
	pinQoS(t, trace)

	var calls atomic.Int32
	_, err := findTokensUsing(context.Background(), patternTokens(window+1), func(ctx context.Context, ids []int, procs int) ([]float32, error) {
		calls.Add(1)
		if mode := windowMode(ctx); mode != coreModeEfficiency {
			t.Errorf("case=window-qos-restore-mode mode=%d", mode)
		}
		return quietLogits(ids, procs), nil
	}, 1)
	if !errors.Is(err, errWindowQoS) {
		t.Fatalf("case=window-qos-restore code=%v", err)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("case=window-qos-restore windows=%d want=1", got)
	}
	if got := trace.snapshot(); !reflect.DeepEqual(got, []qosClass{qosBackground, 0x15}) {
		t.Fatalf("case=window-qos-restore classes=%v", got)
	}
}

func TestScratchWorkerQoSFollowsWindowMode(t *testing.T) {
	resetScratchPool(t)
	trace := &qosTrace{readValue: qosClass(0x15)}
	pinQoS(t, trace)
	m := tinyQmat()
	in := tinyInput()
	want := m.matmul(in, 2, 1, newScratch(), nil)

	sc := newScratch()
	sc.startWorkers(2)
	sc.mode = coreModeEfficiency
	out := m.matmul(in, 2, 2, sc, nil)
	for i := range want {
		if want[i] != out[i] {
			t.Fatalf("case=scratch-qos-bg out[%d]=%v want=%v", i, out[i], want[i])
		}
	}
	if got := trace.snapshot(); !reflect.DeepEqual(got, []qosClass{qosBackground, qosBackground}) {
		t.Fatalf("case=scratch-qos-bg classes=%v", got)
	}

	sc.mode = coreModeAll
	out = m.matmul(in, 2, 2, sc, nil)
	for i := range want {
		if want[i] != out[i] {
			t.Fatalf("case=scratch-qos-restore out[%d]=%v want=%v", i, out[i], want[i])
		}
	}
	if got := trace.snapshot(); !reflect.DeepEqual(got, []qosClass{qosBackground, qosBackground, 0x15, 0x15}) {
		t.Fatalf("case=scratch-qos-restore classes=%v", got)
	}
	putScratch(sc)
}

func TestScratchWorkerQoSRestoreFailureReplacesThread(t *testing.T) {
	resetScratchPool(t)
	trace := &qosTrace{readValue: qosClass(0x15)}
	pinQoS(t, trace)
	m := tinyQmat()
	in := tinyInput()
	want := m.matmul(in, 2, 1, newScratch(), nil)

	sc := newScratch()
	sc.startWorkers(2)
	sc.mode = coreModeEfficiency
	m.matmul(in, 2, 2, sc, nil)
	trace.mu.Lock()
	trace.writeErr = func(class qosClass) error {
		if class == qosBackground {
			return nil
		}
		return errors.New("synthetic worker restore failure")
	}
	trace.mu.Unlock()

	sc.mode = coreModeAll
	done := make(chan struct{})
	var out []float32
	go func() {
		defer close(done)
		out = m.matmul(in, 2, 2, sc, nil)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("case=scratch-qos-replace: replacement worker deadlocked")
	}
	for i := range want {
		if want[i] != out[i] {
			t.Fatalf("case=scratch-qos-replace out[%d]=%v want=%v", i, out[i], want[i])
		}
	}
	putScratch(sc)
}

func TestCoreBudgetResizeAndLease(t *testing.T) {
	pool := newCoreBudget(3)
	if !pool.tryTake() || !pool.tryTake() {
		t.Fatal("case=pool-take")
	}
	pool.setLimit(1)
	if pool.tryTake() {
		t.Fatal("case=pool-shrink: permit taken over the new limit")
	}
	pool.release(2)
	if got := pool.heldCount(); got != 0 {
		t.Fatalf("case=pool-release held=%d", got)
	}
	if !pool.tryTake() {
		t.Fatal("case=pool-grow: permit not available at limit 1")
	}
	pool.release(1)
	pool.setLimit(4)
	if !pool.tryTake() || !pool.tryTake() || !pool.tryTake() || !pool.tryTake() {
		t.Fatal("case=pool-regrow: permits not available")
	}
	pool.release(4)

	saved := corePool
	corePool = newCoreBudget(3)
	defer func() { corePool = saved }()
	lease, err := AcquireCores(context.Background(), 3)
	if err != nil {
		t.Fatalf("case=lease-acquire: %v", err)
	}
	if got := lease.Held(); got != 3 {
		t.Fatalf("case=lease-held held=%d", got)
	}
	// The running engine keeps its whole launch grant when the budget shrinks;
	// only the reaped session releases it. Releasing early would account less
	// CPU than the engine still uses.
	corePool.setLimit(1)
	if got := lease.Held(); got != 3 {
		t.Fatalf("case=lease-shrink-held held=%d want=3", got)
	}
	if got := corePool.heldCount(); got != 3 {
		t.Fatalf("case=lease-shrink-pool held=%d want=3", got)
	}
	lease.Release()
	lease.Release()
	if got := corePool.heldCount(); got != 0 {
		t.Fatalf("case=lease-release held=%d", got)
	}

	// A request larger than the current limit gets an exact, smaller grant and
	// never waits forever for permits the limit can never provide.
	corePool.setLimit(2)
	upTo, err := AcquireCoresUpTo(context.Background(), 4)
	if err != nil {
		t.Fatalf("case=lease-up-to: %v", err)
	}
	if got := upTo.Held(); got != 2 {
		t.Fatalf("case=lease-up-to-held held=%d want=2", got)
	}
	corePool.setLimit(1)
	if got := upTo.Held(); got != 2 {
		t.Fatalf("case=lease-up-to-shrink held=%d want=2", got)
	}
	upTo.Release()
	if got := corePool.heldCount(); got != 0 {
		t.Fatalf("case=lease-up-to-release held=%d", got)
	}
}

func TestEfficiencyCoresFrom(t *testing.T) {
	uints := func(values map[string]uint32) func(string) (uint32, error) {
		return func(name string) (uint32, error) {
			v, ok := values[name]
			if !ok {
				return 0, fmt.Errorf("missing %s", name)
			}
			return v, nil
		}
	}
	names := func(values map[string]string) func(string) (string, error) {
		return func(name string) (string, error) {
			v, ok := values[name]
			if !ok {
				return "", fmt.Errorf("missing %s", name)
			}
			return v, nil
		}
	}
	cases := []struct {
		name   string
		nperf  func(string) (uint32, error)
		perf   func(string) (string, error)
		expect int
	}{
		{
			name: "efficiency-second",
			nperf: uints(map[string]uint32{
				"hw.nperflevels": 2, "hw.perflevel0.logicalcpu": 4, "hw.perflevel1.logicalcpu": 6,
			}),
			perf: names(map[string]string{
				"hw.perflevel0.name": "Performance", "hw.perflevel1.name": "Efficiency",
			}),
			expect: 6,
		},
		{
			name: "efficiency-first",
			nperf: uints(map[string]uint32{
				"hw.nperflevels": 2, "hw.perflevel0.logicalcpu": 6, "hw.perflevel1.logicalcpu": 12,
			}),
			perf: names(map[string]string{
				"hw.perflevel0.name": "Efficiency", "hw.perflevel1.name": "Performance",
			}),
			expect: 6,
		},
		{
			name: "no-efficiency",
			nperf: uints(map[string]uint32{
				"hw.nperflevels": 2, "hw.perflevel0.logicalcpu": 6, "hw.perflevel1.logicalcpu": 12,
			}),
			perf: names(map[string]string{
				"hw.perflevel0.name": "Super", "hw.perflevel1.name": "Performance",
			}),
			expect: 0,
		},
		{
			name:  "missing-levels",
			nperf: func(string) (uint32, error) { return 0, errors.New("missing") },
			perf:  names(nil),
		},
		{
			name: "zero-cpus",
			nperf: uints(map[string]uint32{
				"hw.nperflevels": 1, "hw.perflevel0.logicalcpu": 0,
			}),
			perf: names(map[string]string{"hw.perflevel0.name": "Efficiency"}),
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := efficiencyCoresFrom(c.nperf, c.perf); got != c.expect {
				t.Fatalf("efficiencyCoresFrom=%d want=%d", got, c.expect)
			}
		})
	}
}

func TestSetCoreModeFallbackAndLimit(t *testing.T) {
	pinCores(t, 8)
	pinEfficiency(t, 0)
	SetCoreMode("efficiency")
	if got := Cores(); got != 8 {
		t.Fatalf("case=mode-unsupported cores=%d want=8", got)
	}
	if got := effectiveCoreMode(); got != coreModeAll {
		t.Fatalf("case=mode-unsupported mode=%d want=all", got)
	}
	pinEfficiency(t, 6)
	SetCoreMode("efficiency")
	if got := Cores(); got != 6 {
		t.Fatalf("case=mode-efficiency cores=%d want=6", got)
	}
	if got := effectiveCoreMode(); got != coreModeEfficiency {
		t.Fatalf("case=mode-efficiency mode=%d", got)
	}
	SetCoreMode("all")
	if got := Cores(); got != 8 {
		t.Fatalf("case=mode-all cores=%d want=8", got)
	}
	SetCoreMode("unknown")
	if got := Cores(); got != 8 {
		t.Fatalf("case=mode-unknown cores=%d want=8", got)
	}
}

func TestEfficiencyLimitUsesPerflevelCount(t *testing.T) {
	pinCores(t, 2)
	pinEfficiency(t, 6)
	pinMode(t, "efficiency")
	if got := Cores(); got != 6 {
		t.Fatalf("case=mode-efficiency-perflevel cores=%d want=6", got)
	}
}

func TestScratchPoolTrimOnModeShrink(t *testing.T) {
	pinCores(t, 4)
	pinEfficiency(t, 2)
	resetScratchPool(t)
	scratchFree.mu.Lock()
	scratchFree.free = nil
	scratchFree.mu.Unlock()
	var scratches []*scratch
	for range 4 {
		sc := newScratch()
		sc.startWorkers(1)
		putScratch(sc)
		scratches = append(scratches, sc)
	}
	if got := poolLen(); got != 4 {
		t.Fatalf("case=scratch-trim-start free=%d", got)
	}
	SetCoreMode("efficiency")
	if got := poolLen(); got != 2 {
		t.Fatalf("case=scratch-trim-shrink free=%d want=2", got)
	}
	for i := 2; i < 4; i++ {
		if got := scratchWorkerCount(scratches[i]); got != 0 {
			t.Fatalf("case=scratch-trim-workers scratch=%d workers=%d", i, got)
		}
	}
	extra := newScratch()
	extra.startWorkers(1)
	putScratch(extra)
	if got := poolLen(); got != 2 {
		t.Fatalf("case=scratch-trim-return free=%d want=2", got)
	}
	if got := scratchWorkerCount(extra); got != 0 {
		t.Fatalf("case=scratch-trim-return-workers workers=%d", got)
	}
}
