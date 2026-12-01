package guardort

import (
	"context"
	"math"
	"os"
	"testing"
	"time"
)

// TestRealHelperSmoke is the opt-in end-to-end smoke against the pinned
// artifacts. It is skipped unless all three paths are supplied; normal package
// tests use only the synthetic helper.
func TestRealHelperSmoke(t *testing.T) {
	helper := os.Getenv("GUARDORT_SMOKE_HELPER")
	dylib := os.Getenv("GUARDORT_SMOKE_DYLIB")
	modelDir := os.Getenv("GUARDORT_SMOKE_MODEL_DIR")
	if helper == "" || dylib == "" || modelDir == "" {
		t.Skip("GUARDORT_SMOKE_HELPER, GUARDORT_SMOKE_DYLIB and GUARDORT_SMOKE_MODEL_DIR are not set")
	}
	startCtx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	p, err := Start(startCtx, helper, dylib, modelDir, 2)
	cancel()
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	inferCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	ids := []int{0, 101, 102, 103, 2}
	logits, err := p.Infer(inferCtx, ids)
	if err != nil {
		t.Fatal(err)
	}
	if len(logits) != len(ids)*LabelCount {
		t.Fatalf("logits=%d", len(logits))
	}
	for index, value := range logits {
		if math.IsNaN(float64(value)) || math.IsInf(float64(value), 0) {
			t.Fatalf("logits[%d]=%v", index, value)
		}
	}
}
