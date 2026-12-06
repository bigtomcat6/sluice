package guard

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"
	"unicode/utf8"
)

// Ported from magpie commit ef997d186c679d33bad487a29aceae96fc874c31,
// internal/pii/guard/guard_test.go and tokenizer_test.go (MIT; see
// THIRD_PARTY_NOTICES.md), reduced to the cases that need no model file.
func tag(s string) int {
	for i, l := range labels {
		if l == s {
			return i
		}
	}
	panic(s)
}

func TestDecodeBIO(t *testing.T) {
	// "Mail bob@example.com or ring 138 0013 8000, Bob" in tokens.
	toks := []token{{0, 0, 4}, {0, 5, 6}, {0, 6, 7}, {0, 7, 11}, {0, 12, 14},
		{0, 15, 19}, {0, 19, 19}, {0, 20, 23}, {0, 24, 28}, {0, 29, 33}, {0, 35, 38}}
	lab := []int{tag("O"), tag("B-email"), tag("I-email"), tag("I-email"), tag("O"),
		tag("O"), tag("B-phone"), tag("I-phone"), tag("I-phone"), tag("I-phone"),
		tag("I-private_person")}
	prob := []float64{1, .99, .9, .95, 1, 1, .2, .97, .85, .9, .7}
	got := decode(toks, lab, prob)
	want := []Span{{5, 11, "email", .9}, {20, 33, "phone", .85}, {35, 38, "private_person", .7}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("decode = %v, want %v", got, want)
	}
	// One under Floor is dropped.
	prob[10] = Floor - .01
	if got := decode(toks, lab, prob); !reflect.DeepEqual(got, want[:2]) {
		t.Fatalf("under Floor: %v", got)
	}
	// A B tag right after a span of its kind starts another.
	lab[3] = tag("B-email")
	if got := decode(toks, lab, prob); len(got) != 3 || got[0].End != 7 || got[1].Start != 7 {
		t.Fatalf("B after a span: %v", got)
	}
}

func TestDecodeSkipsEmptyTokens(t *testing.T) {
	// A token with no text of its own neither starts nor ends a span.
	toks := []token{{0, 0, 0}, {0, 0, 3}, {0, 3, 3}, {0, 3, 7}}
	lab := []int{tag("B-email"), tag("I-email"), tag("O"), tag("B-phone")}
	prob := []float64{.99, .99, .99, .99}
	got := decode(toks, lab, prob)
	want := []Span{{0, 3, "email", .99}, {3, 7, "phone", .99}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("decode = %v, want %v", got, want)
	}
}

// A malformed byte decodes to RuneError but consumes one byte, not
// utf8.RuneLen(RuneError)'s three: normalize must step by the decoded
// width, or it both misreports what the text came from and slices past
// the end of a short grapheme.
func TestNormalizeMalformedBytes(t *testing.T) {
	tk := &tokenizer{}
	for _, c := range []struct {
		text string
		want []nchar
	}{
		{"\xff", []nchar{{utf8.RuneError, 0, 1}}},
		{"\xc3", []nchar{{utf8.RuneError, 0, 1}}},
		{"\xed\xa0\x80", []nchar{
			{utf8.RuneError, 0, 1}, {utf8.RuneError, 1, 2}, {utf8.RuneError, 2, 3},
		}},
		{"hi\xffthere", []nchar{
			{'h', 0, 1}, {'i', 1, 2}, {utf8.RuneError, 2, 3},
			{'t', 3, 4}, {'h', 4, 5}, {'e', 5, 6}, {'r', 6, 7}, {'e', 7, 8},
		}},
		{"\xf0\x9f", []nchar{{utf8.RuneError, 0, 1}, {utf8.RuneError, 1, 2}}},
		{"hello \xff", []nchar{
			{'h', 0, 1}, {'e', 1, 2}, {'l', 2, 3}, {'l', 3, 4}, {'o', 4, 5},
			{' ', 5, 6}, {utf8.RuneError, 6, 7},
		}},
		// a properly encoded U+FFFD keeps its three bytes
		{"\uFFFD", []nchar{{utf8.RuneError, 0, 3}}},
		// valid text is unchanged
		{"aéb", []nchar{{'a', 0, 1}, {'é', 1, 3}, {'b', 3, 4}}},
	} {
		got, err := tk.normalize(context.Background(), c.text, 0, &tokenBudget{chars: maxNormalized})
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("normalize(%q) = %v, want %v", c.text, got, c.want)
		}
		for _, nc := range got {
			if nc.s < 0 || nc.e > len(c.text) || nc.s >= nc.e {
				t.Errorf("normalize(%q): offset [%d, %d) is out of the text", c.text, nc.s, nc.e)
			}
		}
	}
	if got := tk.encode("\xff"); !reflect.DeepEqual(got, []token{{0, 0, 1}}) {
		t.Errorf("encode(\"\\xff\") = %v, want [{0 0 1}]", got)
	}
	for _, tok := range tk.encode("hello \xff") {
		if tok.start < 0 || tok.end > len("hello \xff") {
			t.Errorf("encode(\"hello \\xff\"): token [%d, %d) is out of the text", tok.start, tok.end)
		}
	}
}

// A charsmap can map the malformed byte itself: add must then give its
// output the byte's one-byte span as where it came from.
func TestNormalizeMappedMalformedByte(t *testing.T) {
	tk := &tokenizer{trie: make([]uint32, 0x100), norm: []byte{'X', 0}}
	// the double-array cell for the byte 0xff: its check byte, a value,
	// and the offset landing the walk on the value at norm[0]
	tk.trie[0xff] = 0x3F800 | 0x100 | 0xFF
	for _, c := range []struct {
		text string
		want []nchar
	}{
		{"\xff", []nchar{{'X', 0, 1}}},
		{"\xff\xff a", []nchar{{'X', 0, 1}, {'X', 1, 2}, {' ', 2, 3}, {'a', 3, 4}}},
	} {
		got, err := tk.normalize(context.Background(), c.text, 0, &tokenBudget{chars: maxNormalized})
		if err != nil || !reflect.DeepEqual(got, c.want) {
			t.Errorf("normalize(%q) = %v, %v; want %v", c.text, got, err, c.want)
		}
	}
}

// A text over the fixed bound is refused before the scan: the byte count is
// checked first, so no work and no partial tokens are produced for it. A
// canceled caller still gets the bound, which proves the decision is made
// before the scan's own cancellation check can run.
func TestEncodeContextBoundsText(t *testing.T) {
	tk := &tokenizer{}
	oversized := strings.Repeat("a", MaxTextBytes+1)
	out, err := tk.encodeContext(context.Background(), oversized)
	if !errors.Is(err, ErrTextTooLarge) {
		t.Fatalf("over the bound: code=%s", err)
	}
	if out != nil {
		t.Fatalf("over the bound: tokens=%d", len(out))
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	out, err = tk.encodeContext(ctx, oversized)
	if !errors.Is(err, ErrTextTooLarge) || out != nil {
		t.Fatalf("bound before work: tokens=%d code=%s", len(out), err)
	}
}

func TestEncodeContextRejectsOversizedPlainWork(t *testing.T) {
	tk := &tokenizer{}
	// Even a single <unk> can require a large unigram lattice. The former
	// byte cutoff admitted this text.
	out, err := tk.encodeContext(context.Background(), strings.Repeat("a", (8<<20)-1))
	if !errors.Is(err, ErrTextTooLarge) || out != nil {
		t.Fatalf("oversized plain text: tokens=%d err=%v", len(out), err)
	}
}

func TestEncodeContextCancelsPlainPass(t *testing.T) {
	tk := &tokenizer{}
	out, err := tk.encodeContext(&callsContext{live: 4}, strings.Repeat("a", 8<<10))
	if !errors.Is(err, context.Canceled) || out != nil {
		t.Fatalf("canceled plain text: tokens=%d err=%v", len(out), err)
	}
}

// syntheticExpansionTokenizer maps every x to one copy of expansion and gives
// a single token for every expansion unit.
func syntheticExpansionTokenizer(t *testing.T, expansion, piece string) *tokenizer {
	t.Helper()
	if piece == "" || !strings.Contains(expansion, piece) {
		t.Fatalf("case=synthetic-piece-invalid expansion_len=%d piece_len=%d", len(expansion), len(piece))
	}
	tk := &tokenizer{
		pieces:  map[string]int{piece: 1},
		scores:  make([]float64, 2),
		maxLen:  len(piece),
		unkCost: -10,
		trie:    make([]uint32, 256),
		norm:    []byte(expansion + "\x00"),
	}
	tk.trie['x'] = 'x'<<10 | 0x100 | 'x'
	return tk
}

// Two texts that each fit the real tokenizer bounds alone but together exceed
// the actual token budget must be sealed into two calls, not refused. The old
// path shared one token budget over the whole batch and failed before any
// inference.
func TestEncodeBatchCallsSplitsByActualTokenBudget(t *testing.T) {
	// 2731 x's expand to 8193 a's; one `a` token each plus one metaspace token:
	// 8194 tokens per text. Two texts are 16388, over the 16 Ki budget, while
	// neither text alone is.
	tk := syntheticExpansionTokenizer(t, "aaa", "a")
	m := &Model{tok: tk}
	inputs := []string{strings.Repeat("x", 2731), strings.Repeat("x", 2731)}
	for index, text := range inputs {
		toks, err := tk.encodeContext(context.Background(), text)
		if err != nil || len(toks) != 8194 || len(toks) > maxBatchTokens {
			t.Fatalf("case=synthetic-token-alone text=%d tokens=%d code=%s", index, len(toks), err)
		}
	}
	calls := collectCalls(t, m, inputs)
	if len(calls) != 2 {
		t.Fatalf("case=token-batch-split calls=%d", len(calls))
	}
	total := 0
	for index, call := range calls {
		if len(call.indexes) != 1 {
			t.Fatalf("case=token-batch-split-shape call=%d texts=%d", index, len(call.indexes))
		}
		total += len(call.tokens[0])
	}
	if total != 16388 {
		t.Fatalf("case=token-batch-split-total tokens=%d", total)
	}
}

// Two texts are each under the byte bound but together over it. Their
// normalized characters and tokens stay under their own budgets, so this
// isolates the byte bound from the two encoder budgets and from the call's
// input count.
func TestEncodeBatchCallsSplitsByActualByteBudget(t *testing.T) {
	// No matching pieces keeps the lattice O(n): each text is one merged
	// unknown token. Three-byte runes keep 2 x 180 KiB of raw bytes under the
	// 128 Ki normalized-character budget.
	tk := &tokenizer{pieces: map[string]int{}, scores: make([]float64, 1), maxLen: 1, unkCost: -10}
	m := &Model{tok: tk}
	inputs := []string{strings.Repeat("界", 60<<10), strings.Repeat("界", 60<<10)}
	chars, tokens := 0, 0
	for index, text := range inputs {
		toks, err := tk.encodeContext(context.Background(), text)
		if err != nil || len(toks) != 1 || len(text) >= MaxTextBytes {
			t.Fatalf("case=synthetic-byte-alone text=%d bytes=%d tokens=%d code=%s", index, len(text), len(toks), err)
		}
		norm, err := tk.normalize(context.Background(), text, 0, &tokenBudget{chars: maxNormalized})
		if err != nil {
			t.Fatalf("case=synthetic-byte-alone-chars text=%d code=%s", index, err)
		}
		chars += len(norm)
		tokens += len(toks)
	}
	if chars >= maxNormalized || tokens >= maxBatchTokens || len(inputs) >= MaxBatchTexts {
		t.Fatalf("case=byte-bound-not-isolated chars=%d tokens=%d texts=%d", chars, tokens, len(inputs))
	}
	calls := collectCalls(t, m, inputs)
	if len(calls) != 2 {
		t.Fatalf("case=byte-batch-split calls=%d", len(calls))
	}
	for index, call := range calls {
		if len(call.indexes) != 1 {
			t.Fatalf("case=byte-batch-split-shape call=%d texts=%d", index, len(call.indexes))
		}
	}
}

// Normalized characters are an independent bound: 8000 x's expand to 128000
// a's each, one 16-a piece is one token, so two texts have 16002 tokens
// together (under the token budget) but 256000 normalized characters (over
// the 128 Ki character budget).
func TestEncodeBatchCallsSplitsByActualCharacterBudget(t *testing.T) {
	tk := syntheticExpansionTokenizer(t, strings.Repeat("a", 16), strings.Repeat("a", 16))
	m := &Model{tok: tk}
	inputs := []string{strings.Repeat("x", 8000), strings.Repeat("x", 8000)}
	for index, text := range inputs {
		toks, err := tk.encodeContext(context.Background(), text)
		if err != nil || len(toks) != 8001 || len(toks) >= maxBatchTokens {
			t.Fatalf("case=synthetic-char-alone text=%d tokens=%d code=%s", index, len(toks), err)
		}
		norm, err := tk.normalize(context.Background(), text, 0, &tokenBudget{chars: maxNormalized})
		if err != nil || len(norm) != 128000 {
			t.Fatalf("case=synthetic-char-alone chars=%d code=%s", len(norm), err)
		}
	}
	calls := collectCalls(t, m, inputs)
	if len(calls) != 2 {
		t.Fatalf("case=char-batch-split calls=%d", len(calls))
	}
	for index, call := range calls {
		if len(call.indexes) != 1 || len(call.tokens[0]) >= maxBatchTokens {
			t.Fatalf("case=char-batch-split-shape call=%d texts=%d tokens=%d", index, len(call.indexes), len(call.tokens[0]))
		}
	}
}

// The input count bounds one call beside its bytes: empty texts cost inputs
// without costing bytes, so many of them must be spread over calls instead of
// reaching one call and its inference together.
func TestEncodeBatchCallsSplitsByInputCount(t *testing.T) {
	tk := &tokenizer{pieces: map[string]int{}, scores: make([]float64, 1), maxLen: 1, unkCost: -10}
	m := &Model{tok: tk}
	inputs := make([]string, 2*MaxBatchTexts+1)
	calls := collectCalls(t, m, inputs)
	want := []int{MaxBatchTexts, MaxBatchTexts, 1}
	if len(calls) != len(want) {
		t.Fatalf("case=input-count-split calls=%d want=%d", len(calls), len(want))
	}
	for index, call := range calls {
		if len(call.indexes) != want[index] || len(call.tokens) != want[index] {
			t.Fatalf("case=input-count-split-shape call=%d texts=%d tokens=%d want=%d",
				index, len(call.indexes), len(call.tokens), want[index])
		}
	}
}

// A sealed call is handed to its inference callback before the texts after it
// are encoded: one call's tokens are live at a time, never the whole request's.
// A callback error also ends the request before any later text is encoded.
func TestEncodeBatchCallsRunsEachCallAsItSeals(t *testing.T) {
	tk := &tokenizer{pieces: map[string]int{}, scores: make([]float64, 1), maxLen: 1, unkCost: -10}
	m := &Model{tok: tk}
	inputs := make([]string, 2*MaxBatchTexts+1)
	checks, sizes := 0, []int{}
	err := m.encodeBatchCalls(context.Background(), inputs, func() error {
		checks++
		return nil
	}, func(call encodedCall) error {
		if len(sizes) == 0 && checks != MaxBatchTexts+1 {
			t.Fatalf("case=input-count-call-awaits-later texts_checked=%d", checks)
		}
		sizes = append(sizes, len(call.indexes))
		return nil
	})
	if err != nil {
		t.Fatalf("case=input-count-incremental-refused code=%s", err)
	}
	if want := []int{MaxBatchTexts, MaxBatchTexts, 1}; !reflect.DeepEqual(sizes, want) {
		t.Fatalf("case=input-count-incremental-calls sizes=%v want=%v", sizes, want)
	}

	stopRun := errors.New("synthetic run stop")
	checks = 0
	err = m.encodeBatchCalls(context.Background(), inputs, func() error {
		checks++
		return nil
	}, func(encodedCall) error {
		return stopRun
	})
	if !errors.Is(err, stopRun) {
		t.Fatalf("case=input-count-run-error code=%s", err)
	}
	if checks != MaxBatchTexts+1 {
		t.Fatalf("case=input-count-run-error-checks checks=%d", checks)
	}
}

// collectCalls records the calls encodeBatchCalls seals for a test.
func collectCalls(t *testing.T, m *Model, texts []string) []encodedCall {
	t.Helper()
	var calls []encodedCall
	err := m.encodeBatchCalls(context.Background(), texts, nil, func(call encodedCall) error {
		calls = append(calls, call)
		return nil
	})
	if err != nil {
		t.Fatalf("case=encode-calls-refused code=%s", err)
	}
	return calls
}

// The stop check runs before the inference call, not after it. The synthetic
// model has no network, so reaching findTokens would panic; the sentinel error
// proves the check wins.
func TestFindBatchContextStopStopsBeforeInference(t *testing.T) {
	tk := syntheticExpansionTokenizer(t, "aaa", "a")
	m := &Model{tok: tk}
	stop := errors.New("synthetic stop")
	checks := 0
	spans, done, err := m.FindBatchContextStop(context.Background(), []string{"x"}, func() error {
		checks++
		if checks == 2 {
			return stop
		}
		return nil
	})
	if !errors.Is(err, stop) || len(spans) != 1 || spans[0] != nil {
		t.Fatalf("case=find-batch-stop spans=%d code=%s", len(spans), err)
	}
	if len(done) != 1 || done[0] {
		t.Fatalf("case=find-batch-stop-done done=%v want=[false]", done)
	}
	if checks != 2 {
		t.Fatalf("case=find-batch-stop-checks checks=%d", checks)
	}
}

func TestFindBatchContextStopKeepsCompletedEmptyInput(t *testing.T) {
	m := &Model{tok: syntheticExpansionTokenizer(t, "aaa", "a")}
	checks := 0
	spans, done, err := m.FindBatchContextStop(context.Background(), []string{"", "x"}, func() error {
		checks++
		if checks == 3 { // Both inputs encoded; the non-empty input's window has not started.
			return context.Canceled
		}
		return nil
	})
	if !errors.Is(err, context.Canceled) || len(spans) != 2 || len(spans[0]) != 0 || len(done) != 2 || !done[0] || done[1] {
		t.Fatalf("case=find-batch-partial spans=%d done=%v err=%v", len(spans), done, err)
	}
}

// windowTokens builds n tokens with their own byte spans. window+1 tokens span
// exactly two windows, and each has a byte span for decode to consider.
func windowTokens(n int) []token {
	toks := make([]token, n)
	for i := range toks {
		toks[i] = token{start: i, end: i + 1}
	}
	return toks
}

// quietLogits labels every position as outside, so only the scheduling and
// completion decision is observable in the returned spans.
func quietLogits(ids []int, _ int) []float32 {
	out := make([]float32, len(ids)*len(labels))
	for row := 0; row < len(ids); row++ {
		out[row*len(labels)] = 1
	}
	return out
}

// The context ending inside the last already-running window does not throw away
// the complete scan: every window was read, so decode still runs and the caller
// keeps the result. No later window starts after the context ends.
func TestFindTokensKeepsCompleteWindowsWhenContextEndsInLastWindow(t *testing.T) {
	pinCores(t, 1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	calls := 0
	spans, err := findTokensUsing(ctx, windowTokens(window+1), func(_ context.Context, ids []int, _ int) ([]float32, error) {
		calls++
		if calls == 2 {
			cancel()
		}
		return quietLogits(ids, 1), nil
	}, 1)
	if err != nil {
		t.Fatalf("case=find-tokens-complete code=%s", err)
	}
	if calls != 2 {
		t.Fatalf("case=find-tokens-complete-calls calls=%d want=2", calls)
	}
	if len(spans) != 0 {
		t.Fatalf("case=find-tokens-complete-spans spans=%d", len(spans))
	}
}

// When any planned window was not read, the cancellation is returned and the
// partial logits are never decoded.
func TestFindTokensDropsWindowsWhenContextEndsBeforeAllRead(t *testing.T) {
	pinCores(t, 1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	calls := 0
	spans, err := findTokensUsing(ctx, windowTokens(window+1), func(_ context.Context, ids []int, _ int) ([]float32, error) {
		calls++
		cancel()
		return quietLogits(ids, 1), nil
	}, 1)
	if !errors.Is(err, context.Canceled) || spans != nil {
		t.Fatalf("case=find-tokens-incomplete spans=%d code=%s", len(spans), err)
	}
	if calls != 1 {
		t.Fatalf("case=find-tokens-incomplete-calls calls=%d want=1", calls)
	}
}

// The deadline is observable before the context timer delivers it via Err.
type windowDeadlineContext struct {
	context.Context
	deadline time.Time
}

func (c windowDeadlineContext) Deadline() (time.Time, bool) { return c.deadline, true }

func TestFindTokensDoesNotStartWindowAfterPermitWait(t *testing.T) {
	for _, want := range []error{context.Canceled, context.DeadlineExceeded} {
		t.Run(want.Error(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				// Use a bubble-local pool so Wait observes the blocked take.
				saved := corePool
				corePool = newCoreBudget(saved.currentLimit())
				defer func() { corePool = saved }()
				held := take(corePool.currentLimit())
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				var work context.Context = ctx
				if want == context.DeadlineExceeded {
					work = windowDeadlineContext{ctx, time.Now().Add(time.Second)}
				}
				var spans []Span
				var err error
				calls := 0
				finished := make(chan struct{})
				go func() {
					defer close(finished)
					spans, err = findTokensUsing(work, windowTokens(1), func(_ context.Context, ids []int, procs int) ([]float32, error) {
						calls++
						out := quietLogits(ids, procs)
						out[len(labels)+tag("B-email")] = 20
						return out, nil
					}, 1)
				}()
				synctest.Wait()
				if want == context.Canceled {
					cancel()
				} else {
					time.Sleep(time.Second) // Advance the bubble clock, not the context's Err.
				}
				give(held)
				<-finished
				if calls != 0 || spans != nil || !errors.Is(err, want) || corePool.heldCount() != 0 {
					t.Fatalf("case=find-tokens-permit-wait calls=%d spans=%d correct_error=%t held=%d", calls, len(spans), errors.Is(err, want), corePool.heldCount())
				}
			})
		})
	}
}

// A model panic is still a failure, never a complete scan that could be kept.
func TestFindTokensDoesNotTreatModelPanicAsSuccess(t *testing.T) {
	pinCores(t, 1)
	defer func() {
		if recover() == nil {
			t.Fatal("case=find-tokens-panic swallowed")
		}
	}()
	findTokensUsing(context.Background(), windowTokens(window+1), func(context.Context, []int, int) ([]float32, error) {
		panic("synthetic model panic")
	}, 1)
}

// A single text that alone exceeds the tokenizer budget is still the fixed
// input refusal, not an empty call or a retry.
func TestEncodeBatchCallsRefusesSingleTextOverBudget(t *testing.T) {
	tk := syntheticExpansionTokenizer(t, "aaa", "a")
	m := &Model{tok: tk}
	called := false
	err := m.encodeBatchCalls(context.Background(), []string{strings.Repeat("x", 6000)}, nil, func(encodedCall) error {
		called = true
		return nil
	})
	if !errors.Is(err, ErrTextTooLarge) || called {
		t.Fatalf("case=single-over-budget called=%t code=%s", called, err)
	}
}

func TestEncodeContextRejectsNormalizationExpansion(t *testing.T) {
	tk := &tokenizer{trie: make([]uint32, 256), norm: []byte(strings.Repeat("a", 20) + "\x00")}
	tk.trie['x'] = 'x'<<10 | 0x100 | 'x' // x expands to twenty normalized runes
	out, err := tk.encodeContext(context.Background(), strings.Repeat("x", 7000))
	if !errors.Is(err, ErrTextTooLarge) || out != nil {
		t.Fatalf("excessive expansion: tokens=%d err=%v", len(out), err)
	}
}

func TestEncodeContextPreservesUTF8OffsetsOverAWindow(t *testing.T) {
	tk := &tokenizer{pieces: map[string]int{"▁é": 1, "é": 2}, scores: make([]float64, 3), maxLen: len("▁é"), unkCost: -10}
	tokens, err := tk.encodeContext(context.Background(), "界 "+strings.Repeat("é", window+1))
	if err != nil || len(tokens) != window+2 {
		t.Fatalf("multi-window input: tokens=%d err=%v", len(tokens), err)
	}
	// The prefix stays an unknown span of three bytes. A synthesized
	// metaspace inherits the first é's two-byte original span.
	if tokens[0] != (token{0, 0, 3}) || tokens[1] != (token{1, 4, 6}) {
		t.Fatalf("prefix offsets: %v", tokens[:2])
	}
	for i, got := range tokens[2:] {
		if want := (token{2, 6 + 2*i, 8 + 2*i}); got != want {
			t.Fatalf("token %d = %v, want %v", i+2, got, want)
		}
	}
}

func TestUnigramCancelsDynamicProgram(t *testing.T) {
	tk := &tokenizer{}
	word := make([]nchar, 3<<10)
	for i := range word {
		word[i] = nchar{'x', i, i + 1}
	}
	// Three checks while building the word, then cancel inside the lattice pass.
	out, err := tk.unigram(&callsContext{live: 4}, nil, word, &tokenBudget{tokens: maxBatchTokens})
	if !errors.Is(err, context.Canceled) || out != nil {
		t.Fatalf("canceled unigram: tokens=%d err=%v", len(out), err)
	}
}

// callsContext counts Err calls and starts failing after a fixed number, so a
// test can cancel a scan at a chosen check without a timer or a race.
type callsContext struct {
	calls int
	live  int
}

func (c *callsContext) Deadline() (time.Time, bool) { return time.Time{}, false }
func (c *callsContext) Done() <-chan struct{}       { return nil }
func (c *callsContext) Value(any) any               { return nil }
func (c *callsContext) Err() error {
	c.calls++
	if c.calls > c.live {
		return context.Canceled
	}
	return nil
}

// A canceled context stops the special-token scan and returns no tokens: the
// scan used to search every special over the whole text with no cancellation,
// so a text of special tokens could not be interrupted at all. The text is
// nothing but adjacent specials, so no plain pass runs between them and the
// scan is the only work left to stop.
func TestEncodeContextStopsOnCanceledScan(t *testing.T) {
	tk := &tokenizer{}
	sp := special{text: "<spx>", id: 1}
	tk.special = []special{sp}
	tk.byFirst['<'] = []special{sp}
	// 13,108 five-byte specials are 65,540 bytes: past the scan's first check
	// interval, and under the batch token bound so only cancellation can end
	// this text.
	text := strings.Repeat("<spx>", 13108)
	ctx := &callsContext{live: 2}
	out, err := tk.encodeContext(ctx, text)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled scan: code=%s", err)
	}
	if out != nil {
		t.Fatalf("canceled scan: tokens=%d", len(out))
	}
	if ctx.calls < 3 {
		t.Fatalf("canceled scan: checks=%d", ctx.calls)
	}
}

// Specials found after plain text keep the text's tokens and offsets, and the
// scan keeps the old leftmost/longest/earliest-added choice.
func TestEncodeContextSpecialChoice(t *testing.T) {
	tk := &tokenizer{}
	add := func(text string, id int, lstrip bool) {
		sp := special{text: text, id: id, lstrip: lstrip, order: len(tk.special)}
		tk.special = append(tk.special, sp)
		tk.byFirst[text[0]] = append(tk.byFirst[text[0]], sp)
	}
	add("<x>", 1, false)
	add("<xy>", 2, false)
	add("<q>", 3, false)
	add("<q>", 4, false) // same text: the earlier added token wins
	add("<a>", 5, true)
	for _, c := range []struct {
		text string
		want []token
	}{
		// the longest special at one position wins
		{"<xy>", []token{{2, 0, 4}}},
		// plain text before a special is still tokenized, with its own offsets
		{"hi<q>", []token{{0, 0, 2}, {3, 2, 5}}},
		// adjacent specials stay distinct
		{"<x><q>", []token{{1, 0, 3}, {3, 3, 6}}},
		// a stripping special owns the whitespace before it
		{" <a>", []token{{5, 0, 4}}},
		{"a <a>", []token{{0, 0, 1}, {5, 1, 5}}},
	} {
		got, err := tk.encodeContext(context.Background(), c.text)
		if err != nil {
			t.Fatalf("special choice text_len=%d: code=%s", len(c.text), err)
		}
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("special choice text=%q: got %v want %v", c.text, got, c.want)
		}
	}
}

// TestClampCores pins the bounds of the rule itself; TestReadsOnFewCores
// checks the same rule through real startup GOMAXPROCS values.
func TestClampCores(t *testing.T) {
	for _, c := range []struct {
		gomaxprocs, want int
	}{
		{1, 1},   // max(1, min(12, -1)) = 1
		{3, 1},   // max(1, min(12, 1)) = 1
		{4, 2},   // max(1, min(12, 2)) = 2
		{10, 8},  // base M4: max(1, min(12, 8)) = 8
		{14, 12}, // M5 Max-style: capped at 12
		{32, 12}, // large box: still 12
	} {
		got := clampCores(c.gomaxprocs)
		if got != c.want {
			t.Fatalf("clampCores(%d)=%d, want %d", c.gomaxprocs, got, c.want)
		}
	}
}

// LoadBytes fails closed on bytes that are not the pinned model. It never
// opens a path and never returns a partial Model.
func TestLoadRejectsMalformedBytes(t *testing.T) {
	for _, c := range []struct {
		name      string
		onnx      []byte
		external  []byte
		tokenJSON []byte
	}{
		{"empty", nil, nil, nil},
		{"tokenizer only", nil, nil, []byte(`{}`)},
	} {
		if _, err := LoadBytes(c.onnx, c.external, c.tokenJSON); err == nil {
			t.Fatalf("%s: malformed bytes loaded", c.name)
		}
	}
}

// TestReadTensorRefusesOtherSidecar checks the external-data hardening: a
// tensor naming any location but ONNXExternalData is refused, whatever external
// bytes the caller supplied. No filesystem path is ever opened.
func TestReadTensorRefusesOtherSidecar(t *testing.T) {
	build := func(location string) []byte {
		var out []byte
		out = append(out, 0x0A, 0x01, 0x01) // dims: packed [1]
		out = append(out, 0x10, 0x03)       // data_type: int8
		out = append(out, 0x42, 0x01, 'w')  // name: "w"
		var entry []byte
		entry = append(entry, 0x0A, 0x08)
		entry = append(entry, []byte("location")...)
		entry = append(entry, 0x12, byte(len(location)))
		entry = append(entry, []byte(location)...)
		out = append(out, 0x6A, byte(len(entry))) // external_data
		out = append(out, entry...)
		out = append(out, 0x70, 0x01) // data_location: external
		return out
	}
	for _, location := range []string{ONNXExternalData, "other.bin", "", "../escape"} {
		_, _, err := readTensor(build(location), []byte{1})
		if location == ONNXExternalData {
			if err != nil {
				t.Fatalf("pinned sidecar refused: %v", err)
			}
			continue
		}
		if err == nil {
			t.Fatalf("location %q accepted", location)
		}
	}
}
