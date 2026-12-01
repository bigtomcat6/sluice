package guard

import (
	"runtime"
	"sync"
	"time"
)

// scratch is one window's working memory. A window reads its layers in order
// on one goroutine, so logits takes a scratch from scratchFree and returns it
// when that window is encoded; concurrent windows, whether in one Find or
// several, never share one. Each buffer grows to the largest window read and is
// reused after that, so a warm scan allocates only the logits it keeps.
type scratch struct {
	quant []uint8
	s     []int8
	xsum  []int32

	// x0 is the embeddings and then the layer input; x1 holds the attention
	// output, whose buffer becomes the skip for the down projection. The down
	// projection writes back over x0, which is dead once that skip is formed.
	x0, x1 []float32
	qkv    []float32
	ctx    []float32
	up     []float32

	// attention's per-head q, transposed k and v, and one softmax row per
	// worker of its parallel loop.
	q, kt, v []float32
	probs    [][]float32

	// matmul and attention run their parts on workers kept for the life of the
	// scratch, so a layer does not allocate a goroutine per part. Their task
	// fields below are written just before a parallel call; one window runs one
	// matmul or attention at a time.
	mm     *qmat
	mmS    []int8
	mmRows int
	mmOut  []float32
	mmXSum []int32
	mmXS   float32
	mmXZ   int32
	accs   []accBuf

	atN, atNP int
	atWS      []attnWorker

	// mode is the QoS snapshot of the window currently using this scratch. The
	// window's workers read the same snapshot, so a mode toggle mid-window
	// cannot move part of it to a different QoS.
	mode coreMode

	workers []chan parallelTask
	wg      sync.WaitGroup
	c       carried
}

// attnWorker pads each worker's q/c vectors to a cache line boundary pair,
// so neighbouring workers do not write the same line in the attention loop.
type attnWorker struct {
	qs [hidden / heads]float32
	c  [hidden / heads]float32
	_  [hidden / heads]float32
}

// accBuf pads one worker's four dot accumulators to a full cache line: the
// workers update them every group, and adjacent 16-byte entries would otherwise
// share a line.
type accBuf struct {
	v [4]int32
	_ [12]int32
}

// scratchIdle is how long an idle pool keeps a scratch before dropping it and
// stopping its workers. It is a fixed span, not a GC signal, so a warm scan
// still allocates nothing after a collection, and it is well under the privacy
// helper's ten-minute model idle unload, so an idle Guard gives these buffers
// and goroutines back too, with no signal from outside this package.
const scratchIdle = time.Minute

// scratchFree keeps up to Cores() scratches for the next window, one per core
// the model reads on; concurrency above that allocates a scratch and drops it
// on return.
var scratchFree scratchPool

// scratchPool holds the idle scratches. It is not a sync.Pool: one cleared by
// a collection would make every scan after a GC allocate its whole working
// memory again. The idle timer bounds it in time instead, and it only ever
// touches scratches still in free: one checked out by a window is not the
// pool's to drop or to stop.
type scratchPool struct {
	mu    sync.Mutex
	free  []*scratch
	timer *time.Timer
	gen   uint64    // the timer whose callback still owns the pool
	last  time.Time // when a window last took or returned a scratch
}

func newScratch() *scratch { return new(scratch) }

func getScratch() *scratch {
	scratchFree.mu.Lock()
	n := len(scratchFree.free)
	if n == 0 {
		scratchFree.mu.Unlock()
		return newScratch()
	}
	sc := scratchFree.free[n-1]
	scratchFree.free[n-1] = nil // do not retain the checked-out scratch in the idle backing array
	scratchFree.free = scratchFree.free[:n-1]
	scratchFree.last = time.Now()
	scratchFree.mu.Unlock()
	sc.mode = coreModeAll
	return sc
}

func putScratch(sc *scratch) {
	// Do not keep the finished window's classifier weights, logits or panic
	// value reachable from an idle scratch.
	sc.mm, sc.mmOut = nil, nil
	sc.c.p.Store(nil)
	sc.mode = coreModeAll
	scratchFree.mu.Lock()
	if len(scratchFree.free) < Cores() {
		scratchFree.free = append(scratchFree.free, sc)
		scratchFree.last = time.Now()
		if scratchFree.timer == nil {
			scratchFree.arm()
		}
		scratchFree.mu.Unlock()
		return
	}
	scratchFree.mu.Unlock()
	sc.stopWorkers()
}

// trim drops idle scratches above the current budget after a mode shrinks it.
// A checked-out scratch is never in free, so trimming cannot stop one in use.
func (p *scratchPool) trim(limit int) {
	limit = max(0, limit)
	p.mu.Lock()
	if len(p.free) <= limit {
		p.mu.Unlock()
		return
	}
	drop := append([]*scratch(nil), p.free[limit:]...)
	clear(p.free[limit:]) // do not retain discarded scratches behind the new length
	p.free = p.free[:limit]
	p.mu.Unlock()
	for _, sc := range drop {
		sc.stopWorkers()
	}
}

// arm starts the pool's idle timer. The caller holds p.mu, and only the
// callback of the current timer clears it again.
func (p *scratchPool) arm() {
	p.gen++
	gen := p.gen
	p.timer = time.AfterFunc(scratchIdle, func() { p.evict(gen) })
}

// evict drops every idle scratch and stops its workers once no window has
// touched the pool for scratchIdle. A window that is still arriving resets the
// wait, so steady use keeps the pool hot; a checked-out scratch is never in
// free, so eviction cannot reach one.
func (p *scratchPool) evict(gen uint64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if gen != p.gen {
		return // a later timer owns the pool
	}
	if idle := time.Since(p.last); idle < scratchIdle {
		// Re-arming from inside this callback never races its own timer.
		p.timer.Reset(scratchIdle - idle)
		return
	}
	p.dropLocked()
}

// dropLocked discards every idle scratch and stops its workers, so an evicted
// scratch cannot be handed out again. The caller holds p.mu.
func (p *scratchPool) dropLocked() {
	free := p.free
	p.free, p.timer = nil, nil
	p.gen++
	for _, sc := range free {
		sc.stopWorkers()
	}
}

// fit resizes buf to n, allocating only when its capacity is too small. It
// never clears: callers write every element they read.
func fit[T any](buf []T, n int) []T {
	if cap(buf) < n {
		return make([]T, n)
	}
	return buf[:n]
}

// parallelKind selects which of the scratch's part loops a worker runs.
type parallelKind uint8

const (
	parallelMatmul parallelKind = iota
	parallelAttention
)

type parallelTask struct {
	kind         parallelKind
	worker, a, b int
	mode         coreMode
}

// parallel runs one stage over t parts on the scratch's workers. It keeps its
// partition (step) and worker indices the same as a fresh goroutine per part
// would have, so the arithmetic does not depend on who runs a part.
func (sc *scratch) parallel(kind parallelKind, t, n int) {
	t = min(t, n)
	if t <= 1 {
		sc.runPart(kind, 0, 0, n)
		return
	}
	step := (n + t - 1) / t
	parts := (n + step - 1) / step
	if parts <= 1 {
		sc.runPart(kind, 0, 0, n)
		return
	}
	sc.startWorkers(parts)
	sc.c.p.Store(nil)
	sc.wg.Add(parts)
	for i := 0; i < parts; i++ {
		a := i * step
		sc.workers[i] <- parallelTask{kind: kind, worker: i, a: a, b: min(n, a+step), mode: sc.mode}
	}
	sc.wg.Wait()
	if sc.c.p.Load() != nil {
		// A worker that failed before or during its task may have left its
		// channel without a receiver. The window is failing anyway; stop and
		// forget every worker so a later window starts fresh slots instead of
		// sending into a dead one. The carried value is rethrown unchanged.
		sc.stopWorkers()
	}
	sc.c.rethrow()
}

func (sc *scratch) startWorkers(n int) {
	for len(sc.workers) < n {
		tasks := make(chan parallelTask, 1)
		sc.workers = append(sc.workers, tasks)
		go sc.work(tasks)
	}
}

// stopWorkers ends the idle workers of a scratch the pool does not keep, so
// neither a burst above Cores nor an idle eviction leaves goroutines behind.
func (sc *scratch) stopWorkers() {
	for _, tasks := range sc.workers {
		close(tasks)
	}
	sc.workers = nil
}

// work runs one scratch's persistent worker. The OS thread is locked for the
// worker's life so its QoS class cannot leak to unrelated goroutines. The mode
// comes from the window that dispatched the task, not the live setting, so a
// toggle mid-window leaves that window's arithmetic on one class.
func (sc *scratch) work(tasks chan parallelTask) {
	runtime.LockOSThread()
	var saved qosClass
	downgraded := false
	for task := range tasks {
		switch sc.applyQoS(task.mode, &saved, &downgraded) {
		case qosRestoreFailed:
			// The thread could not leave BACKGROUND. Hand the unstarted task
			// to a replacement on a fresh thread and leave this one locked;
			// returning terminates it so Go can never reuse the downgraded
			// thread. The shared channel keeps the same worker slot.
			tasks <- task
			go sc.work(tasks)
			return
		case qosApplyFailed:
			// Never compute this window at the inherited class. Account for
			// the unrun task and carry an explicit error through the same
			// panic carrier a failed task uses; parallel stops these workers
			// after the wait, so no later send can reach this dead slot. The
			// locked thread is left for Go to terminate, never reused.
			sc.failTask()
			return
		}
		sc.runTask(task)
	}
	if downgraded && writeThreadQoS(saved) != nil {
		return // keep the downgraded thread locked so it is terminated
	}
	runtime.UnlockOSThread()
}

// qosResult is a scratch worker's transition to its task's window class.
type qosResult uint8

const (
	qosReady qosResult = iota
	qosRestoreFailed
	qosApplyFailed
)

// applyQoS moves one worker between the window's mode and its saved class.
// qosApplyFailed means the requested class was not applied, so the window must
// not run on this thread. qosRestoreFailed means an applied BACKGROUND class
// cannot be undone and this thread must be abandoned locked.
func (sc *scratch) applyQoS(mode coreMode, saved *qosClass, downgraded *bool) qosResult {
	if mode == coreModeEfficiency {
		if *downgraded {
			return qosReady
		}
		prev, err := readThreadQoS()
		if err != nil {
			return qosApplyFailed
		}
		if err := writeThreadQoS(qosBackground); err != nil {
			return qosApplyFailed
		}
		*saved, *downgraded = prev, true
		return qosReady
	}
	if !*downgraded {
		return qosReady
	}
	if err := writeThreadQoS(*saved); err != nil {
		return qosRestoreFailed
	}
	*downgraded = false
	return qosReady
}

// failTask completes one unrun task and records errWindowQoS as this window's
// first failure. It runs the same carrier a task panic uses, so parallel
// observes it after its wait and rethrows it on the caller's goroutine.
func (sc *scratch) failTask() {
	// catch runs before workerDone, so the wait cannot observe completion
	// before the failure is stored.
	defer workerDone(&sc.wg)
	defer catch(&sc.c)
	panic(errWindowQoS)
}

func (sc *scratch) runTask(task parallelTask) {
	defer workerDone(&sc.wg)
	defer catch(&sc.c)
	sc.runPart(task.kind, task.worker, task.a, task.b)
}

func (sc *scratch) runPart(kind parallelKind, worker, a, b int) {
	switch kind {
	case parallelMatmul:
		sc.matmulPart(worker, a, b)
	case parallelAttention:
		sc.attentionPart(worker, a, b)
	}
}

func workerDone(wg *sync.WaitGroup) { wg.Done() }

// catch is deferred directly by runTask; recover must run there, not in a
// nested call, or it would not stop the panic. The value is stored through a
// separate method so the normal path does not heap-allocate the recovered any.
func catch(c *carried) {
	if r := recover(); r != nil {
		c.store(r)
	}
}
