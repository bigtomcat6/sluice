package guard

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

// The optional forward must be the whole difference: with a fake that returns
// exactly the in-process logits, spans, scores, thresholds, window merging and
// chunk semantics are identical, including a text that needs more than one
// window.
func TestLoadTokenizerForwardMatchesGoSpans(t *testing.T) {
	base := loadAssetModel(t)
	dir := guardAssetDir(t)
	tokenizerJSON, err := os.ReadFile(filepath.Join(dir, "tokenizer.json"))
	if err != nil {
		t.Fatalf("case=forward-tokenizer-read: %v", err)
	}
	forward, err := LoadTokenizerForward(tokenizerJSON, func(_ context.Context, ids []int) ([]float32, error) {
		return base.net.logits(ids, 1), nil
	})
	if err != nil {
		t.Fatalf("case=forward-load: %v", err)
	}
	texts := []string{
		"Mail bob@example.com or ring 13800138000.",
		"{{PERSON_myk55kkljhi4732uad4i3zsab}} lives at {{ADDRESS_2m4rvqxb7qcgwj5m3s7h2n6fpa}}.",
		"short",
		"",
	}
	long := ""
	for len(long) < window*6 {
		long += "联系人：{{PERSON_myk55kkljhi4732uad4i3zsab}}，电话 13800138000，邮箱 zhangsan@example.com。"
	}
	texts = append(texts, long)
	for _, text := range texts {
		want := base.Find(text)
		got := forward.Find(text)
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("case=forward-spans-differ len=%d got=%v want=%v", len(text), got, want)
		}
	}
}

// A forward receives the cores this window actually holds. A partial
// reservation must not be reported as the configured maximum: an
// out-of-process helper would then use cores the shared budget never granted.
func TestFindTokensForwardReceivesHeldCoresOnPartialReservation(t *testing.T) {
	pinCores(t, 4)
	if got := Cores(); got != 4 {
		t.Fatalf("case=held-cores-budget cores=%d", got)
	}
	// Leave exactly one free core so both planned windows can only take one.
	held := take(3)
	defer give(held)

	var mu sync.Mutex
	var seen []int
	spans, err := findTokensUsing(context.Background(), windowTokens(window+1), func(_ context.Context, ids []int, procs int) ([]float32, error) {
		mu.Lock()
		seen = append(seen, procs)
		mu.Unlock()
		return quietLogits(ids, 1), nil
	}, 2)
	if err != nil {
		t.Fatalf("case=held-cores-find code=%v", err)
	}
	if len(spans) != 0 {
		t.Fatalf("case=held-cores-spans spans=%d", len(spans))
	}
	mu.Lock()
	defer mu.Unlock()
	if len(seen) != 2 {
		t.Fatalf("case=held-cores-calls calls=%d", len(seen))
	}
	for _, procs := range seen {
		if procs != 1 {
			t.Fatalf("case=held-cores-forward procs=%d want=1", procs)
		}
	}
}

func TestAcquireCoresCancellationReleasesPartial(t *testing.T) {
	saved := corePool
	corePool = newCoreBudget(2)
	defer func() { corePool = saved }()

	if held := take(1); held != 1 {
		t.Fatalf("case=core-hold held=%d", held)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	lease, err := AcquireCores(ctx, 2)
	if lease != nil || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("case=core-partial lease=%v err=%v", lease != nil, err)
	}
	if got := corePool.heldCount(); got != 1 {
		t.Fatalf("case=core-partial-leak held=%d", got)
	}
	give(1)
	lease, err = AcquireCores(context.Background(), 2)
	if err != nil {
		t.Fatalf("case=core-acquire: %v", err)
	}
	if got := corePool.heldCount(); got != 2 {
		t.Fatalf("case=core-acquire-held held=%d", got)
	}
	lease.Release()
	lease.Release()
	if got := corePool.heldCount(); got != 0 {
		t.Fatalf("case=core-release held=%d", got)
	}
}

func TestClampThreads(t *testing.T) {
	if got := ClampThreads(0); got != min(2, Cores()) {
		t.Fatalf("case=clamp-default got=%d", got)
	}
	if got := ClampThreads(4); got != min(4, Cores()) {
		t.Fatalf("case=clamp-4 got=%d", got)
	}
	if got := ClampThreads(99); got != min(4, Cores()) {
		t.Fatalf("case=clamp-99 got=%d", got)
	}
}

// Same-batch forward must produce the same spans as sequential Go reads when
// the forward returns the same logits, and it must share the Cores() pool with
// the Go path: an opt-in ORT-style forward runs through the same parallel-
// window scheduler as the default Go path, so mixed scheduling or separate
// budgets cannot silently diverge. This is the regression for the merge of
// #339 (parallel windows) with the opt-in injected forward. It uses the
// synthetic expansion tokenizer so it runs without the real model asset env
// var; patternLogits is deterministic over ids, so spans depend only on the
// scheduler and decoding, not on the network weights.
func TestFindBatchContextStopForwardMatchesGoWithSharedCores(t *testing.T) {
	tk := syntheticExpansionTokenizer(t, "aaa", "a")
	forwardModel := &Model{
		tok: tk,
		forward: func(_ context.Context, ids []int) ([]float32, error) {
			return patternLogits(ids, 1), nil
		},
	}
	// net is intentionally nil: if the batch path ever bypasses the injected
	// forward and falls back to Go logits, this test panics instead of
	// silently mixing engines.
	lengths := []int{0, 1, window - 1, window, window + 1, 2 * window, 3*window + 7}
	texts := make([]string, len(lengths))
	encoded := make([][]token, len(lengths))
	for i, n := range lengths {
		texts[i] = strings.Repeat("x", n)
		var err error
		encoded[i], err = tk.encodeContext(context.Background(), texts[i])
		if err != nil {
			t.Fatalf("case=batch-forward-encode input=%d: %v", i, err)
		}
	}
	want, wantDone, err := findCallUsing(context.Background(), encoded, nil, goForward(patternLogits), Cores())
	if err != nil {
		t.Fatalf("case=batch-forward-reference code=%v", err)
	}

	got, done, err := forwardModel.FindBatchContextStop(context.Background(), texts, nil)
	if err != nil {
		t.Fatalf("case=batch-forward-find code=%v", err)
	}
	if len(got) != len(texts) || len(done) != len(texts) {
		t.Fatalf("case=batch-forward-shape spans=%d done=%d texts=%d", len(got), len(done), len(texts))
	}
	for i := range texts {
		if done[i] != wantDone[i] {
			t.Fatalf("case=batch-forward-done input=%d got=%t want=%t", i, done[i], wantDone[i])
		}
		if !reflect.DeepEqual(got[i], want[i]) {
			t.Fatalf("case=batch-forward-spans input=%d got=%v want=%v", i, got[i], want[i])
		}
	}
}
