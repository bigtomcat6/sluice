// Package guard runs AstrLink Guard (QuantumNous/astrlink-guard,
// Apache-2.0), a token classifier for secrets and personal data in Chinese
// and English text: its int8 ONNX model (37 MB) is read by onnx.go and run
// by bert.go on the CPU in Go, and its tokenizer by tokenizer.go. An optional
// caller-supplied forward can replace only the network's logits computation
// with an out-of-process engine; tokenization, windowing, thresholds and span
// decoding stay here. It starts nothing and uses no cgo.
//
// Ported from magpie commit ef997d186c679d33bad487a29aceae96fc874c31,
// internal/pii/guard, with CoreML and the embedding network removed. The
// source is MIT; see THIRD_PARTY_NOTICES.md.
package guard

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sync"
	"sync/atomic"
	"time"
)

// labels are the model's BIO tags, by output index (its labels.json).
var labels = []string{"O",
	"B-email", "I-email", "B-phone", "I-phone", "B-account", "I-account",
	"B-payment_card", "I-payment_card", "B-ip_address", "I-ip_address",
	"B-url", "I-url", "B-common_secret", "I-common_secret",
	"B-private_address", "I-private_address", "B-private_date", "I-private_date",
	"B-private_person", "I-private_person"}

// ONNXExternalData is the only external-data sidecar the pinned ONNX file may
// reference. A model naming any other sidecar is refused, so a valid ONNX
// digest can never redirect the loader to another file.
const ONNXExternalData = "model_int8.onnx_data"

// Model is the model, loaded. It is safe for concurrent Find calls; the
// package's core budget bounds how many windows run at once. A Model with a
// forward uses it instead of net for logits; its tokenizer and every
// postprocessing rule are the same.
type Model struct {
	tok     *tokenizer
	net     *net
	forward func(ctx context.Context, ids []int) ([]float32, error)
}

// Span is what the model found: text[Start:End], a Label of its (email,
// phone, account, payment_card, ip_address, url, common_secret,
// private_address, private_date, private_person), and the least of its
// tokens' probabilities.
type Span struct {
	Start, End int
	Label      string
	Score      float64
}

// MinScore is the publisher's default threshold, under which this package's
// caller drops a span.
const MinScore = 0.8

// Floor is the probability under which Find drops a span: the lowest
// threshold a user can set.
const Floor = 0.5

// window is how many tokens the model reads at once, besides <s> and
// </s>; a longer text is read in windows overlapping by overlap, each
// token labelled by the window it is furthest inside.
const (
	window  = maxPos - 2
	overlap = 128
)

// LoadBytes parses the exact model bytes a caller already verified. The
// external data must be supplied separately and match the ONNX file's fixed
// sidecar reference.
func LoadBytes(onnx, external, tokenizerJSON []byte) (*Model, error) {
	tok, err := loadTokenizerBytes(tokenizerJSON, vocabSize)
	if err != nil {
		return nil, fmt.Errorf("tokenizer: %w", err)
	}
	nt, err := loadNetBytes(onnx, external)
	if err != nil {
		return nil, fmt.Errorf("model: %w", err)
	}
	if nt.labels != len(labels) {
		return nil, fmt.Errorf("model: %d labels, not %d", nt.labels, len(labels))
	}
	return &Model{tok: tok, net: nt}, nil
}

// LoadTokenizerForward loads only the tokenizer and uses forward for every
// window's logits. The caller has already verified the ONNX bytes and runs them
// in its own engine; this Model therefore never parses the weights. It is
// otherwise the same detector: the same token budget, windows, overlap,
// thresholds, label set and span decoding. forward must return len(ids) rows of
// len(labels) scores.
func LoadTokenizerForward(tokenizerJSON []byte, forward func(ctx context.Context, ids []int) ([]float32, error)) (*Model, error) {
	if forward == nil {
		return nil, fmt.Errorf("model: no forward")
	}
	tok, err := loadTokenizerBytes(tokenizerJSON, vocabSize)
	if err != nil {
		return nil, fmt.Errorf("tokenizer: %w", err)
	}
	return &Model{tok: tok, forward: forward}, nil
}

// Find is what the model finds in text, at Floor, each span with its score.
func (m *Model) Find(text string) []Span {
	spans, _ := m.FindContext(context.Background(), text)
	return spans
}

// FindContext tokenizes and classifies one text under the same bounds as a batch.
func (m *Model) FindContext(ctx context.Context, text string) ([]Span, error) {
	toks, err := m.tok.encodeContext(ctx, text)
	if err != nil {
		return nil, err
	}
	return m.findTokens(ctx, toks)
}

// encodedCall is one detector call's texts, with the caller's own indexes so
// the shared tokenizer budget is sealed before that call's inference and each
// result still lands on its input text.
type encodedCall struct {
	indexes []int
	tokens  [][]token
}

// encodeBatchCalls encodes every text against the actual tokenizer budget and
// hands each sealed call to run as soon as it is sealed: only the call in
// flight is held, so a long request cannot accumulate every call's tokens at
// once. stop, when non-nil, is checked before each text is encoded and before
// each sealed call is run; an in-flight text still completes.
func (m *Model) encodeBatchCalls(ctx context.Context, texts []string, stop func() error, run func(encodedCall) error) error {
	if ctx == nil {
		return errNilContext
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	var call encodedCall
	budget := tokenBudget{chars: maxNormalized, tokens: maxBatchTokens}
	bytes := 0
	flush := func() error {
		if len(call.indexes) == 0 {
			return nil
		}
		sealed := call
		call = encodedCall{}
		budget = tokenBudget{chars: maxNormalized, tokens: maxBatchTokens}
		bytes = 0
		return run(sealed)
	}
	for i, text := range texts {
		if stop != nil {
			if err := stop(); err != nil {
				return err
			}
		}
		// A single text over the byte bound cannot fit even an empty call. It
		// is still the request-local refusal, never an unbounded allocation.
		if len(text) > MaxTextBytes {
			return ErrTextTooLarge
		}
		// Bytes and input count are resource bounds of one call, not token
		// estimates; the actual token and character budgets are enforced by
		// encodeBounded below.
		if len(call.indexes) > 0 && (bytes+len(text) > MaxTextBytes || len(call.indexes) >= MaxBatchTexts) {
			if err := flush(); err != nil {
				return err
			}
		}
		toks, err := m.tok.encodeBounded(ctx, text, &budget)
		if err != nil {
			if !errors.Is(err, ErrTextTooLarge) || len(call.indexes) == 0 {
				return err
			}
			// The text did not fit the remaining shared budget. Seal and run
			// this call, then encode the boundary text alone with the full
			// budget; only that one text is encoded twice.
			if err := flush(); err != nil {
				return err
			}
			if stop != nil {
				if err := stop(); err != nil {
					return err
				}
			}
			toks, err = m.tok.encodeBounded(ctx, text, &budget)
			if err != nil {
				return err
			}
		}
		call.indexes = append(call.indexes, i)
		call.tokens = append(call.tokens, toks)
		bytes += len(text)
	}
	return flush()
}

// FindBatchContext seals texts against the real tokenizer's byte, normalized
// character and token budgets before any inference, splitting successive
// calls only when a text does not fit the remaining budget. Each text keeps
// its own windows and original byte offsets. Each sealed call is inferred as
// soon as it is sealed, so the request holds one call's tokens, not all of
// them.
func (m *Model) FindBatchContext(ctx context.Context, texts []string) ([][]Span, error) {
	spans, _, err := m.FindBatchContextStop(ctx, texts, nil)
	if err != nil {
		return nil, err
	}
	return spans, nil
}

// FindBatchContextStop checks stop before starting each window of a sealed
// call. Both slices are aligned to texts even on error. done[i] means input i
// was fully read, including empty inputs and those with no findings.
func (m *Model) FindBatchContextStop(ctx context.Context, texts []string, stop func() error) ([][]Span, []bool, error) {
	spans := make([][]Span, len(texts))
	done := make([]bool, len(texts))
	forward, procs := m.windowForward()
	err := m.encodeBatchCalls(ctx, texts, stop, func(call encodedCall) error {
		found, read, err := findCallUsing(ctx, call.tokens, stop, forward, procs)
		for j, index := range call.indexes {
			spans[index] = found[j]
			done[index] = read[j]
		}
		return err
	})
	return spans, done, err
}

// findTokens classifies tokens with the loaded network's logits. A Model with a
// forward runs only that forward; every other step is identical.
func (m *Model) findTokens(ctx context.Context, toks []token) ([]Span, error) {
	forward, procs := m.windowForward()
	return findTokensUsing(ctx, toks, forward, procs)
}

// windowForward is how one window's logits are read, and the core budget it
// shares: an injected forward owns its own resources, so procs is 0 and
// windows run one at a time; the in-process network reads with a share of the
// shared Go pool, so procs is Cores(). Tokenization, windows, thresholds and
// decoding never differ, so a Model reads with exactly one of them.
func (m *Model) windowForward() (func(context.Context, []int, int) ([]float32, error), int) {
	if m.forward != nil {
		return func(ctx context.Context, ids []int, _ int) ([]float32, error) {
			return m.forward(ctx, ids)
		}, 0
	}
	return func(ctx context.Context, ids []int, procs int) ([]float32, error) {
		return m.net.logitsMode(ctx, ids, procs), nil
	}, Cores()
}

// findTokensUsing classifies tokens with each planned window read by forward. A
// window already running finishes before cancellation is returned, and no next
// window starts after the context ends. If every window was read, their complete
// logits are decoded even when the context ended during the last read: the
// request still fails at its own bound, but the finished scan is not discarded
// after the wait. procs > 0 shares Cores() between the windows, and workers up
// to the largest budget a mode can grant let a later raise admit more at once;
// procs == 0 means forward owns its own resources, so windows run one at a time
// and take none.
func findTokensUsing(ctx context.Context, toks []token, forward func(context.Context, []int, int) ([]float32, error), procs int) ([]Span, error) {
	n := len(toks)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if n == 0 {
		return nil, nil
	}
	starts := windowStarts(n)
	lgs := make([][]float32, len(starts))
	read := make([]bool, len(starts))
	// One worker per possible window (up to the largest budget a mode can
	// grant), not one per current permit: a limit raised while this call runs
	// then lets later windows start immediately. The shared pool still bounds
	// how many actually read at once.
	workers := min(maxCoreLimit, len(starts))
	if procs == 0 {
		workers = 1
	}
	var next atomic.Int32
	var wg sync.WaitGroup
	var c carried
	var stop atomic.Bool
	var ferr atomic.Pointer[error]
	for range workers {
		wg.Go(func() {
			defer c.catch()
			for w := int(next.Add(1)) - 1; w < len(starts); w = int(next.Add(1)) - 1 {
				if stop.Load() || windowContextErr(ctx) != nil {
					stop.Store(true)
					return
				}
				func() {
					// procs > 0 means the caller shares Cores() with the Go path:
					// each window takes its share from the shared pool so Go and
					// an out-of-process forward together never exceed Cores().
					// procs == 0 means forward owns its own resources; no permit
					// is taken and windows run one at a time (workers == 1 above).
					var held int
					var mode coreMode
					var limit int
					defer func() { give(held) }()
					for {
						var generation uint64
						if procs > 0 {
							held, generation = corePool.reserveWindow(ctx.Done(), workers)
						}
						if stop.Load() || windowContextErr(ctx) != nil {
							return
						}
						var valid bool
						mode, limit, valid = corePool.admitWindow(held, generation)
						if valid {
							break
						}
						give(held)
						held = 0
					}
					input := windowIDs(toks, starts[w], min(starts[w]+window, n))
					if windowContextErr(ctx) != nil {
						return
					}
					// The forward receives the cores this window actually holds,
					// not the configured or maximum budget. A partial reservation
					// is the real concurrency available to this call; passing the
					// configured value would let an out-of-process helper overuse
					// cores the Go path never released.
					threads := held
					if threads == 0 {
						threads = max(1, limit/workers)
					}
					var out []float32
					var err error
					run := func() {
						out, err = forward(withWindowMode(ctx, mode), input, threads)
					}
					if procs > 0 {
						if !windowThread(mode, run) {
							storeFirstError(&ferr, errWindowQoS)
							stop.Store(true)
							return
						}
					} else {
						run()
					}
					if err != nil {
						storeFirstError(&ferr, err)
						stop.Store(true)
						return
					}
					if len(out) != len(input)*len(labels) {
						storeFirstError(&ferr, fmt.Errorf("guard: %d logits for %d ids", len(out), len(input)))
						stop.Store(true)
						return
					}
					lgs[w] = out
					read[w] = true
				}()
				if !read[w] || ctx.Err() != nil {
					stop.Store(true)
					return
				}
			}
		})
	}
	wg.Wait()
	c.rethrow()
	if err := loadFirstError(&ferr); err != nil {
		return nil, err
	}
	if err := windowContextErr(ctx); err != nil {
		for _, done := range read {
			if !done {
				return nil, err
			}
		}
	}
	return decodeWindows(toks, starts, lgs), nil
}

// findCallUsing reads every window of one sealed call in one queue, in input
// then window order. Workers up to the largest budget any mode can grant wait
// for permits, so a limit raised while the call runs admits later windows at
// once, while the current Cores() still bounds how many read side by side; each
// window holds its share of the cores. A window starts when admission validates
// its reservation and captures the mode: stop and the context are checked one
// window at a time in queue order, so an unfinished reservation cannot pass either,
// and after the first stop error no further window is admitted while the
// running ones finish.
// An input is decoded and done as soon as its last window is read, releasing
// that input's logits; this holds even if the context ends during that window.
// An input with an unread window stays not done. Both slices are aligned to
// toks even on error, and empty inputs are done even when the context already
// ended. A panic in forward is panicked again on the caller's goroutine.
// procs > 0 means forward shares the Go core pool, as the in-process network
// does; procs == 0 means forward owns its own resources, so windows run one at
// a time and take no permit.
func findCallUsing(ctx context.Context, toks [][]token, stop func() error, forward func(context.Context, []int, int) ([]float32, error), procs int) ([][]Span, []bool, error) {
	spans := make([][]Span, len(toks))
	done := make([]bool, len(toks))
	type callWindow struct{ input, start, end int }
	var queue []callWindow
	starts := make([][]int, len(toks))
	windows := make([][]int, len(toks))
	for i, text := range toks {
		if len(text) == 0 {
			done[i] = true // no window to read: already complete
			continue
		}
		starts[i] = windowStarts(len(text))
		for _, start := range starts[i] {
			windows[i] = append(windows[i], len(queue))
			queue = append(queue, callWindow{i, start, min(start+window, len(text))})
		}
	}
	if err := windowContextErr(ctx); err != nil {
		// The sealed call's empty inputs were still read; no window starts.
		return spans, done, err
	}
	if len(queue) == 0 {
		return spans, done, nil
	}
	lgs := make([][]float32, len(queue))
	remaining := make([]int, len(toks))
	for i := range windows {
		remaining[i] = len(windows[i])
	}
	// One worker per queued window up to the largest budget any mode can
	// grant: a limit raised while the call runs can start later windows at
	// once, while the shared pool still bounds concurrent reading. A
	// procs==0 forward owns its own resources and stays single-window.
	workers := min(maxCoreLimit, len(queue))
	if procs == 0 {
		workers = 1
	}
	var wg sync.WaitGroup
	var c carried
	var mu sync.Mutex
	next := 0
	stopChecked := false
	var stopErr error
	var forwardErr error
	admissionsDone := make(chan struct{})
	closeAdmissions := sync.OnceFunc(func() { close(admissionsDone) })
	catch := func() {
		if p := recover(); p != nil {
			closeAdmissions()
			c.store(p)
		}
	}
	// admission starts the next window in queue order once a core permit is
	// free. stop and the context are part of it: the checks are serialized
	// with admission, so no later window starts after either ended and a
	// window already admitted is the only one that still runs.
	admission := func(held int, generation uint64) (int, coreMode, int, bool) {
		mu.Lock()
		defer mu.Unlock()
		defer catch()
		select {
		case <-admissionsDone:
			return 0, 0, 0, false
		default:
		}
		if stop != nil && !stopChecked {
			// Do not check stop for a grant that's already stale. Never hold
			// the pool lock across stop: the callback can publish a new mode.
			if _, _, valid := corePool.admitWindow(held, generation); !valid {
				return 0, 0, 0, false
			}
			if err := stop(); err != nil {
				stopErr = err
				closeAdmissions()
				return 0, 0, 0, false
			}
			stopChecked = true // belongs to the queue head, not this grant
		}
		if err := windowContextErr(ctx); err != nil {
			stopErr = err
			closeAdmissions()
			return 0, 0, 0, false
		}
		mode, limit, valid := corePool.admitWindow(held, generation)
		if !valid {
			return 0, 0, 0, false
		}
		// A running window can panic while the stop/context checks run.
		select {
		case <-admissionsDone:
			return 0, 0, 0, false
		default:
		}
		w := next
		next++
		stopChecked = false
		if next == len(queue) {
			closeAdmissions()
		}
		return w, mode, limit, true
	}
	for range workers {
		wg.Go(func() {
			held := 0
			defer func() { give(held) }()
			defer catch() // close admission before returning a panicking window's permit
			for {
				select {
				case <-admissionsDone:
					return
				default:
				}
				var generation uint64
				if procs > 0 {
					held, generation = corePool.reserveWindow(admissionsDone, workers)
					if held == 0 {
						return
					}
				}
				w, mode, limit, ok := admission(held, generation)
				if !ok {
					give(held)
					held = 0
					continue // retry the same queue head unless admission closed
				}
				win := queue[w]
				// forward receives the cores this window actually holds; a
				// forward that owns its resources reads with the budget it
				// reserved, never with permits the Go path did not release.
				threads := held
				if threads == 0 {
					threads = max(1, limit/workers)
				}
				input := windowIDs(toks[win.input], win.start, win.end)
				var lg []float32
				var err error
				run := func() {
					lg, err = forward(withWindowMode(ctx, mode), input, threads)
				}
				clean := true
				if procs > 0 {
					clean = windowThread(mode, run)
				} else {
					run()
				}
				give(held)
				held = 0
				if !clean {
					mu.Lock()
					if forwardErr == nil {
						forwardErr = errWindowQoS
					}
					closeAdmissions()
					mu.Unlock()
					return
				}
				if err != nil {
					mu.Lock()
					if forwardErr == nil {
						forwardErr = err
					}
					closeAdmissions()
					mu.Unlock()
					return
				}
				mu.Lock()
				lgs[w] = lg
				remaining[win.input]--
				if remaining[win.input] > 0 {
					mu.Unlock()
					continue
				}
				perInput := make([][]float32, len(windows[win.input]))
				for j, q := range windows[win.input] {
					perInput[j] = lgs[q]
					lgs[q] = nil // decode now, holding no finished input's logits
				}
				mu.Unlock()
				spans[win.input] = decodeWindows(toks[win.input], starts[win.input], perInput)
				done[win.input] = true
			}
		})
	}
	wg.Wait()
	c.rethrow()
	mu.Lock()
	err := stopErr
	if err == nil {
		err = forwardErr
	}
	mu.Unlock()
	if err == nil {
		for i := range done {
			if done[i] {
				continue
			}
			// Only a stop error or an ended context leaves a window unread,
			// and both record their error. Never return a silent partial
			// success if a future change breaks that.
			err = windowContextErr(ctx)
			if err == nil {
				err = context.Canceled
			}
			break
		}
	}
	return spans, done, err
}

// windowStarts is the first token of each window of n tokens: the next one
// overlaps the one before by overlap.
func windowStarts(n int) []int {
	var starts []int
	for start := 0; ; start = start + window - overlap {
		starts = append(starts, start)
		if start+window >= n {
			return starts
		}
	}
}

// windowIDs is one window's model input: <s>, the tokens and </s>.
func windowIDs(toks []token, start, end int) []int {
	ids := make([]int, 0, end-start+2)
	ids = append(ids, 0)
	for _, t := range toks[start:end] {
		ids = append(ids, t.id)
	}
	return append(ids, 2)
}

// decodeWindows labels every token from its window's logits, a token by the
// window it is furthest inside, and decodes the labels into spans.
func decodeWindows(toks []token, starts []int, lgs [][]float32) []Span {
	n := len(toks)
	lab := make([]int, n)
	prob := make([]float64, n)
	margin := make([]int, n)
	for i := range margin {
		margin[i] = -1
	}
	k := len(labels)
	for w, start := range starts {
		end := min(start+window, n)
		lg := lgs[w]
		for i := 0; i < end-start; i++ {
			j := start + i
			mg := min(i, end-start-1-i)
			if mg <= margin[j] {
				continue
			}
			row := lg[(i+1)*k : (i+2)*k]
			best, mx := 0, row[0]
			for c, v := range row {
				if v > mx {
					best, mx = c, v
				}
			}
			var sum float64
			for _, v := range row {
				sum += math.Exp(float64(v - mx))
			}
			margin[j], lab[j], prob[j] = mg, best, 1/sum
		}
	}
	return decode(toks, lab, prob)
}

// The deadline can pass before the context timer makes Err observable.
func windowContextErr(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if deadline, ok := ctx.Deadline(); ok && !time.Now().Before(deadline) {
		return context.DeadlineExceeded
	}
	return nil
}

// carryForwardError is one window forward's failure, read after every window
// stopped. The first failure is kept; later ones are usually its own fallout.
func storeFirstError(dst *atomic.Pointer[error], err error) {
	if err == nil {
		return
	}
	e := err
	dst.CompareAndSwap(nil, &e)
}

func loadFirstError(src *atomic.Pointer[error]) error {
	if e := src.Load(); e != nil {
		return *e
	}
	return nil
}

// carried is the first panic in the goroutines a read starts, panicked
// again by rethrow on the goroutine that waited for them, where Find's
// caller can recover it: a panic left on a goroutine of its own ends the
// whole process.
type carried struct{ p atomic.Pointer[any] }

// catch is deferred by each goroutine.
func (c *carried) catch() {
	if r := recover(); r != nil {
		c.store(r)
	}
}

// store keeps the first panic. It is separate from catch so a normal end does
// not allocate the value kept for rethrow.
func (c *carried) store(v any) { c.p.CompareAndSwap(nil, &v) }

// rethrow is called once they have all ended.
func (c *carried) rethrow() {
	if p := c.p.Load(); p != nil {
		panic(*p)
	}
}

// decode reads the tokens' BIO tags (lab, by index into labels) into
// spans: a B tag, or an I tag of another kind than the span before it,
// starts one; an I tag of the same kind extends it; O ends it. A span's
// score is its least token's, and those under Floor are dropped.
// Tokens of no text (a lone "▁") neither start nor end a span.
func decode(toks []token, lab []int, prob []float64) []Span {
	var spans []Span
	cur := -1
	for j, t := range toks {
		if t.start == t.end {
			continue
		}
		tag := labels[lab[j]]
		if tag == "O" {
			cur = -1
			continue
		}
		kind := tag[2:]
		if tag[0] == 'B' || cur < 0 || spans[cur].Label != kind {
			spans = append(spans, Span{t.start, t.end, kind, prob[j]})
			cur = len(spans) - 1
			continue
		}
		spans[cur].End = t.end
		spans[cur].Score = min(spans[cur].Score, prob[j])
	}
	out := spans[:0]
	for _, s := range spans {
		if s.Score >= Floor {
			out = append(out, s)
		}
	}
	return out
}
