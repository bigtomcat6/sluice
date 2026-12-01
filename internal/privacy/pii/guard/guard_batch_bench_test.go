package guard

import (
	"context"
	"fmt"
	"strings"
	"testing"
)

// benchCallTexts builds nTexts deterministic texts of about nTokens tokens each
// with the model's own tokenizer, so the benchmark measures the work the
// detector really sees. Each text is cut on a whole token boundary, so no span
// offset can land inside a token.
func benchCallTexts(b *testing.B, m *Model, nTexts, nTokens int) ([]string, int) {
	b.Helper()
	text := func(i int) string {
		return fmt.Sprintf("第%d位联系人：张三，电话 138%08d，邮箱 user%d@example.com。\n", i, i*7919, i)
	}
	var bld strings.Builder
	for i := 0; ; i++ {
		bld.WriteString(text(i))
		if len(m.tok.encode(bld.String())) >= nTokens {
			break
		}
	}
	tokens := m.tok.encode(bld.String())
	if len(tokens) < nTokens {
		b.Fatalf("case=bench-text-short tokens=%d want>=%d", len(tokens), nTokens)
	}
	cut := bld.String()[:tokens[nTokens-1].end]
	got := len(m.tok.encode(cut))
	if got < nTokens-8 || got > nTokens+8 {
		b.Fatalf("case=bench-text-token-count tokens=%d want~%d", got, nTokens)
	}
	texts := make([]string, nTexts)
	for i := range texts {
		texts[i] = cut
	}
	return texts, got
}

// benchLongText builds one deterministic text of about size bytes, cut on a
// whole token boundary.
func benchLongText(b *testing.B, m *Model, size int) string {
	b.Helper()
	var bld strings.Builder
	for i := 0; bld.Len() < size; i++ {
		fmt.Fprintf(&bld, "第%d位联系人：张三，电话 138%08d，邮箱 user%d@example.com。\n", i, i*7919, i)
	}
	tokens := m.tok.encode(bld.String())
	n := 0
	for n < len(tokens) && tokens[n].end <= size {
		n++
	}
	if n == 0 {
		b.Fatalf("case=bench-long-empty size=%d", size)
	}
	return bld.String()[:tokens[n-1].end]
}

// benchFindCall times whole sealed detector calls through the public batch
// entry, the one path both the old one-input-at-a-time loop and the batched
// reader share. The same binary therefore measures both implementations
// without a code change.
func benchFindCall(b *testing.B, m *Model, texts []string) {
	b.Helper()
	tokens, bytes := 0, 0
	for _, text := range texts {
		tokens += len(m.tok.encode(text))
		bytes += len(text)
	}
	ctx := context.Background()
	// One untimed call so the model's scratch buffers exist before the timer.
	spans, done, err := m.FindBatchContextStop(ctx, texts, nil)
	if err != nil {
		b.Fatalf("case=bench-warmup code=%s", err)
	}
	if len(spans) != len(texts) || len(done) != len(texts) {
		b.Fatalf("case=bench-warmup-shape spans=%d done=%d texts=%d", len(spans), len(done), len(texts))
	}
	b.Logf("case=bench-call texts=%d tokens=%d bytes=%d", len(texts), tokens, bytes)
	b.ReportAllocs()
	b.SetBytes(int64(bytes))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		spans, done, err = m.FindBatchContextStop(ctx, texts, nil)
		if err != nil {
			b.StopTimer()
			b.Fatalf("case=bench-call code=%s", err)
		}
		if len(spans) != len(texts) || len(done) != len(texts) {
			b.StopTimer()
			b.Fatalf("case=bench-call-shape spans=%d done=%d texts=%d", len(spans), len(done), len(texts))
		}
	}
	b.StopTimer()
	b.ReportMetric(float64(tokens)*float64(b.N)/b.Elapsed().Seconds(), "tokens/s")
	b.ReportMetric(float64(bytes)*float64(b.N)/b.Elapsed().Seconds(), "B/s")
}

// BenchmarkGuardBatchCall is the task K before/after measurement. It is opt-in:
// without the pinned model bytes in MODELROUTER_ASTRLINK_GUARD it skips, like
// the other model benchmarks. Run it with a fixed -benchtime on the same
// machine, with the same Cores(), on the baseline and on the batched build.
func BenchmarkGuardBatchCall(b *testing.B) {
	m := benchAssetModel(b)
	b.Run("short-24x300", func(b *testing.B) {
		texts, _ := benchCallTexts(b, m, 24, 300)
		benchFindCall(b, m, texts)
	})
	b.Run("long-8KiB", func(b *testing.B) {
		benchFindCall(b, m, []string{benchLongText(b, m, 8<<10)})
	})
}
