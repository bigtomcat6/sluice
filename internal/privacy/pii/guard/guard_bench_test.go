package guard

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// benchAssetModel loads the opt-in pinned model for benchmarks. The default
// test run has no weights and skips everything that needs them.
func benchAssetModel(b *testing.B) *Model {
	b.Helper()
	dir := os.Getenv("MODELROUTER_ASTRLINK_GUARD")
	if dir == "" {
		b.Skip("MODELROUTER_ASTRLINK_GUARD is not set")
	}
	var assets [3][]byte
	for i, name := range [3]string{"model_int8.onnx", ONNXExternalData, "tokenizer.json"} {
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			b.Fatalf("case=guard-asset-read-failed name=%s: %v", name, err)
		}
		assets[i] = data
	}
	m, err := LoadBytes(assets[0], assets[1], assets[2])
	if err != nil {
		b.Fatalf("case=guard-model-load-failed: %v", err)
	}
	return m
}

var benchmarkLogits []float32

// BenchmarkLogitsWindow measures one full 512-token window: embeddings, twelve
// layers and the classifier, through the same path a window of Find reads.
func BenchmarkLogitsWindow(b *testing.B) {
	m := benchAssetModel(b)
	var text strings.Builder
	for i := 0; i < 40; i++ {
		fmt.Fprintf(&text, "第%d位联系人：张%d，电话 138%08d，邮箱 user%d@example.com。\n", i, i, i*7919, i)
	}
	toks := m.tok.encode(text.String())
	const start = 50
	if len(toks) < start+window {
		b.Fatalf("benchmark text has %d tokens, want at least %d", len(toks), start+window)
	}
	ids := make([]int, 0, window+2)
	ids = append(ids, 0)
	for _, tok := range toks[start : start+window] {
		ids = append(ids, tok.id)
	}
	ids = append(ids, 2)

	seen := map[int]bool{}
	for _, procs := range []int{1, Cores()} {
		if seen[procs] {
			continue
		}
		seen[procs] = true
		b.Run(fmt.Sprintf("procs=%d", procs), func(b *testing.B) {
			b.ReportAllocs()
			b.ResetTimer()
			var out []float32
			for i := 0; i < b.N; i++ {
				out = m.net.logits(ids, procs)
			}
			benchmarkLogits = out
		})
	}
}
