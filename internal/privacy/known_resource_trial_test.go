package privacy

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"runtime"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// This worker is dormant in ordinary tests. Only the separate actual-RSS
// orchestrator starts it, with a start handshake and exclusively synthetic data.
type resourceEvent struct {
	Stage           string `json:"stage"`
	AtMS            int64  `json:"at_ms"`
	IdleBytes       int64  `json:"idle_bytes,omitempty"`
	ActiveBytes     int64  `json:"active_bytes"`
	Values          int    `json:"values,omitempty"`
	Accepted        int    `json:"accepted,omitempty"`
	Finished        int    `json:"finished,omitempty"`
	Canceled        int    `json:"canceled,omitempty"`
	States          int    `json:"states,omitempty"`
	StateCapacity   int    `json:"state_capacity,omitempty"`
	CumulativeBytes int64  `json:"cumulative_array_bytes,omitempty"`
	RetainedBytes   int64  `json:"retained_array_bytes,omitempty"`
	DurationMS      int64  `json:"duration_ms,omitempty"`
	HeapAlloc       uint64 `json:"heap_alloc,omitempty"`
	HeapSys         uint64 `json:"heap_sys,omitempty"`
	HeapReleased    uint64 `json:"heap_released,omitempty"`
}

func resourceEmit(e resourceEvent) {
	e.AtMS = time.Now().UnixMilli()
	raw, _ := json.Marshal(e)
	fmt.Println("RESOURCE_EVENT " + string(raw))
}
func resourceStage(stage string) {
	resourceEmit(resourceEvent{Stage: stage})
	time.Sleep(220 * time.Millisecond)
}
func resourceMemory(stage string) {
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	resourceEmit(resourceEvent{Stage: stage, HeapAlloc: m.HeapAlloc, HeapSys: m.HeapSys, HeapReleased: m.HeapReleased})
	time.Sleep(220 * time.Millisecond)
}

type resourceObserveContext struct {
	context.Context
	check   func()
	waiting chan struct{}
	once    sync.Once
}

func (c *resourceObserveContext) Err() error {
	if c.check != nil {
		c.check()
	}
	return c.Context.Err()
}
func (c *resourceObserveContext) Done() <-chan struct{} {
	if c.waiting != nil {
		c.once.Do(func() { close(c.waiting) })
	}
	return c.Context.Done()
}
func resourceCanceled(err error) bool {
	var pe *Error
	return errors.As(err, &pe) && pe.Code == CodeCanceled
}

func TestPrivacyKnownResourceTrialWorker(t *testing.T) {
	if os.Getenv("MODELROUTER_RESOURCE_WORKER") != "actual-v1" {
		t.Skip("explicit resource worker only")
	}
	mode := os.Getenv("MODELROUTER_RESOURCE_CASE")
	if mode != "representative" && mode != "shared8" && mode != "shared64" && mode != "disjoint8" && mode != "disjoint64" && mode != "guard_probe" {
		t.Fatal("case=worker_mode")
	}
	resourceEmit(resourceEvent{Stage: "ready"})
	input := bufio.NewReader(os.Stdin)
	if line, err := input.ReadString('\n'); err != nil || line != "START\n" {
		t.Fatal("case=worker_handshake")
	}
	workerCtx, stopWorker := context.WithCancel(context.Background())
	ack, controlDone := make(chan struct{}), make(chan struct{})
	var cancelReceived atomic.Bool
	go func() {
		defer close(controlDone)
		for {
			line, err := input.ReadString('\n')
			if err != nil {
				stopWorker()
				return
			}
			switch line {
			case "CANCEL\n":
				cancelReceived.Store(true)
				stopWorker()
				return
			case "ACK\n":
				close(ack)
				return
			}
		}
	}()
	var store *TokenStore
	defer func() {
		caught := recover()
		stopWorker()
		_ = os.Stdin.Close()
		<-controlDone
		active := int64(0)
		if store != nil {
			store.mu.Lock()
			active = store.activeBytes
			store.mu.Unlock()
			store.destroy()
		}
		if _, ok := caught.(resourceWorkCanceled); ok && cancelReceived.Load() {
			resourceEmit(resourceEvent{Stage: "guard_cancel_joined", ActiveBytes: active})
			return
		}
		if caught != nil {
			panic(caught)
		}
	}()
	resourceStageContext(workerCtx, "seed")
	p := privacyTestPolicy(t, func(s *Settings) { s.Secrets = true; s.ModelEnabled = false; s.PreserveFormat = false })
	store = mustTokenStore(t, testTokenKey, DefaultMemoryLimits())
	scope := Scope{SessionHMAC: "synthetic-resource"}
	if mode == "guard_probe" {
		resourceGuardProbe(t, workerCtx, store, p, scope)
		return
	}
	count, length := 4096, 128
	if mode != "representative" {
		count = 8
		if strings.HasSuffix(mode, "64") {
			count = 64
		}
		length = (1 << 20) - 256
	}
	sentinel := ""
	for i := 0; i < count; i++ {
		resourceCheckContext(workerCtx)
		var value string
		switch {
		case mode == "representative":
			value = fmt.Sprintf("%08d", i) + strings.Repeat("a", length-8)
		case strings.HasPrefix(mode, "shared"):
			value = strings.Repeat("a", length-16) + fmt.Sprintf("%016d", i)
		default:
			value = fmt.Sprintf("%03d", i) + strings.Repeat("a", length-3)
		}
		if i == 0 {
			sentinel = value
		}
		lease, err := store.Begin(scope, p)
		if err != nil {
			t.Fatal("case=seed_begin")
		}
		_, err = lease.Replace("API_KEY", value)
		if err == nil {
			err = lease.PublishKnown()
		}
		lease.Close()
		if err != nil {
			t.Fatal("case=seed_publish")
		}
	}
	store.mu.Lock()
	idle, values, active := store.idleBytes, store.idleValues, store.activeBytes
	store.mu.Unlock()
	if values != count || active != 0 || idle > 64<<20 {
		t.Fatal("case=seed_accounting")
	}
	if strings.HasSuffix(mode, "64") && idle < 63<<20 {
		t.Fatal("case=near64_missing")
	}
	resourceEmit(resourceEvent{Stage: "seeded", IdleBytes: idle, Values: values, ActiveBytes: active})
	// A positive known sentinel and a compatible miss ensure history is selected
	// and the real Engine request-local index also participates.
	body, _ := json.Marshal(map[string]any{"content": []string{sentinel, strings.Repeat("z", length)}})
	if len(body) > 8<<20 {
		t.Fatal("case=body_admission")
	}
	index := store.partitions[scope.SessionHMAC].known
	var builds atomic.Int64
	index.onBuild = func(s knownBuildStats) {
		builds.Add(1)
		resourceEmit(resourceEvent{Stage: "built", States: s.States, StateCapacity: s.StateCapacity, CumulativeBytes: s.AllocatedBytes, RetainedBytes: s.RetainedBytes})
	}
	engine := NewEngine(store, nil)
	for _, concurrency := range []int{1, 2, 8} {
		stage := fmt.Sprintf("concurrency_%d", concurrency)
		resourceStageContext(workerCtx, stage)
		start := make(chan struct{})
		type outcome struct {
			prep *Prepared
			err  error
		}
		results := make(chan outcome, concurrency)
		for n := 0; n < concurrency; n++ {
			go func() {
				<-start
				prep, err := engine.MaskJSON(workerCtx, p, scope, body, RequestPriority)
				results <- outcome{prep, err}
			}()
		}
		close(start)
		var prepared []*Prepared
		failed := false
		for n := 0; n < concurrency; n++ {
			result := <-results
			prep, err := result.prep, result.err
			if prep != nil {
				prepared = append(prepared, prep)
			}
			if err != nil || prep == nil || len(prep.Hits()) == 0 || len(prep.Body()) == 0 {
				failed = true
			}
		}
		// Deliberately retain all successful Prepared values until every result was
		// drained, then close/join before the next workload.
		for _, prep := range prepared {
			prep.Close()
		}
		resourceCheckContext(workerCtx)
		if failed {
			t.Fatal("case=concurrent_outcome")
		}
		store.mu.Lock()
		active = store.activeBytes
		store.mu.Unlock()
		if active != 0 {
			t.Fatal("case=concurrent_active_release")
		}
		resourceEmit(resourceEvent{Stage: stage + "_joined", Accepted: concurrency, Finished: concurrency, ActiveBytes: active})
	}
	// Actual waiters reach Done evaluation at the held store gate. The holder
	// owns a completely built machine; cancellation never creates waiter machines.
	resourceStageContext(workerCtx, "queued_cancel")
	resourceQueuedCancel(t, workerCtx, store, p, scope, index, &builds, length)

	// These cancel real contexts after metered work has started, separately in
	// construction and scan. No pre-canceled context is used as a proxy.
	for _, phase := range []string{"build_cancel", "scan_cancel"} {
		resourceStageContext(workerCtx, phase)
		lease := mustBegin(t, store, scope, p)
		base, cancel := context.WithCancel(workerCtx)
		checks := 0
		scan := false
		ctx := &resourceObserveContext{Context: base, check: func() {
			if phase == "build_cancel" || scan {
				checks++
				if checks == 32 {
					cancel()
				}
			}
		}}
		if phase == "scan_cancel" {
			index.onScan = func(int) { scan = true }
		}
		started := time.Now()
		out, err := lease.KnownContext(ctx, strings.Repeat("z", max(length, 64<<10)))
		cancel()
		lease.Close()
		index.onScan = nil
		resourceCheckContext(workerCtx)
		if !resourceCanceled(err) || len(out) != 0 || checks < 32 {
			t.Fatal("case=metered_cancel")
		}
		resourceEmit(resourceEvent{Stage: phase + "_joined", Canceled: 1, Finished: 1, DurationMS: time.Since(started).Milliseconds()})
	}
	index.onBuild = nil
	// Same-store operation succeeds after cancellations; history is not lost.
	resourceStageContext(workerCtx, "recovery")
	lease := mustBegin(t, store, scope, p)
	out, err := lease.KnownContext(workerCtx, sentinel)
	lease.Close()
	resourceCheckContext(workerCtx)
	if err != nil || len(out) != 1 {
		t.Fatal("case=recovery_history")
	}
	store.mu.Lock()
	active = store.activeBytes
	afterIdle, afterValues := store.idleBytes, store.idleValues
	store.mu.Unlock()
	if active != 0 || afterIdle != idle || afterValues != values {
		t.Fatal("case=final_accounting")
	}
	store.destroy()
	store = nil
	index = nil
	body = nil
	sentinel = ""
	resourceMemory("natural_final")
	runtime.GC()
	debug.FreeOSMemory()
	resourceMemory("forced_gc_diagnostic")
	resourceEmit(resourceEvent{Stage: "complete", ActiveBytes: active, Accepted: 11, Finished: 11, Canceled: 10})
	select {
	case <-ack:
	case <-workerCtx.Done():
		resourceCheckContext(workerCtx)
	}
}

// A private unwind signal is used only after owned operations have drained.
// It lets a guard-requested cancellation finish the worker normally while the
// external report retains its original guard failure classification.
type resourceWorkCanceled struct{}

func resourceCheckContext(ctx context.Context) {
	if ctx.Err() != nil {
		panic(resourceWorkCanceled{})
	}
}
func resourceStageContext(ctx context.Context, stage string) {
	resourceCheckContext(ctx)
	resourceStage(stage)
	resourceCheckContext(ctx)
}

func resourceGuardProbe(t *testing.T, ctx context.Context, store *TokenStore, p Policy, scope Scope) {
	lease := mustBegin(t, store, scope, p)
	if _, err := lease.Replace("API_KEY", "synthetic-guard-value"); err != nil {
		lease.Close()
		t.Fatal("case=guard_probe_mapping")
	}
	waitCtx := &resourceObserveContext{Context: ctx, waiting: make(chan struct{})}
	store.mu.Lock()
	done := make(chan error, 1)
	go func() {
		prep, err := NewEngine(store, nil).MaskJSON(waitCtx, p, scope, []byte(`{"content":"synthetic-guard-value"}`), RequestPriority)
		if prep != nil {
			if len(prep.Body()) != 0 {
				err = errors.New("guard_partial_body")
			}
			prep.Close()
		}
		done <- err
	}()
	<-waitCtx.waiting
	resourceEmit(resourceEvent{Stage: "guard_probe_running", ActiveBytes: store.activeBytes})
	<-ctx.Done()
	store.mu.Unlock()
	err := <-done
	lease.Close()
	if !resourceCanceled(err) {
		t.Fatal("case=guard_probe_cancel_code")
	}
	resourceEmit(resourceEvent{Stage: "guard_probe_operations_joined", Accepted: 1, Finished: 1, Canceled: 1})
	resourceCheckContext(ctx)
}

func resourceQueuedCancel(t *testing.T, ctx context.Context, store *TokenStore, p Policy, scope Scope, index *knownIndex, builds *atomic.Int64, length int) {
	leases := make([]*MappingLease, 8)
	for i := range leases {
		leases[i] = mustBegin(t, store, scope, p)
	}
	holderCtx, cancelHolder := context.WithCancel(ctx)
	ready, release := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	index.onScan = func(int) {
		close(ready)
		select {
		case <-release:
		case <-ctx.Done():
		}
	}
	before := builds.Load()
	holderDone := make(chan error, 1)
	go func() {
		out, err := leases[0].KnownContext(holderCtx, strings.Repeat("z", length))
		if len(out) != 0 {
			err = errors.New("unexpected_output")
		}
		holderDone <- err
	}()
	launched, drained := 0, 0
	holderDrained := false
	cancels := make([]context.CancelFunc, 0, 7)
	done := make(chan error, 7)
	defer func() {
		for _, cancel := range cancels {
			cancel()
		}
		cancelHolder()
		releaseOnce.Do(func() { close(release) })
		for drained < launched {
			<-done
			drained++
		}
		if !holderDrained {
			<-holderDone
		}
		index.onScan = nil
		for _, lease := range leases {
			lease.Close()
		}
	}()
	select {
	case <-ready:
	case <-ctx.Done():
		resourceCheckContext(ctx)
	case <-time.After(45 * time.Second):
		t.Fatal("case=holder_timeout")
	}
	waiters := make([]*resourceObserveContext, 7)
	for i := range waiters {
		base, cancel := context.WithCancel(ctx)
		cancels = append(cancels, cancel)
		waiters[i] = &resourceObserveContext{Context: base, waiting: make(chan struct{})}
		launched++
		go func(n int) {
			out, err := leases[n+1].KnownContext(waiters[n], strings.Repeat("z", length))
			if len(out) != 0 {
				err = errors.New("unexpected_output")
			}
			done <- err
		}(i)
	}
	for _, w := range waiters {
		select {
		case <-w.waiting:
		case <-ctx.Done():
			resourceCheckContext(ctx)
		case <-time.After(5 * time.Second):
			t.Fatal("case=waiter_not_observed")
		}
	}
	start := time.Now()
	for _, cancel := range cancels {
		cancel()
	}
	for drained < launched {
		err := <-done
		drained++
		if !resourceCanceled(err) {
			t.Fatal("case=queued_cancel_code")
		}
	}
	cancelHolder()
	releaseOnce.Do(func() { close(release) })
	err := <-holderDone
	holderDrained = true
	resourceCheckContext(ctx)
	if !resourceCanceled(err) || builds.Load() != before+1 {
		t.Fatal("case=holder_cancel_or_builds")
	}
	resourceEmit(resourceEvent{Stage: "queued_cancel_joined", Accepted: 8, Finished: 8, Canceled: 8, DurationMS: time.Since(start).Milliseconds()})
}
