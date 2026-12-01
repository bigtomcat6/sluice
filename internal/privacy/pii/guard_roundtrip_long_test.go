package pii

import (
	"context"
	"strings"
	"testing"

	"sluice/internal/privacy"
)

// TestGuardRoundtripLongTextIsRead is the real-model counterpart of
// TestGuardBackendReadsTextsOverOneCallBound: the pinned bytes are used, and a
// synthetic realistic long tool output that one whole-call tokenizer budget
// refused offline is read in pieces and its embedded address found on the
// caller's own offsets. The live incident's exact input and its backoff cause are
// not proven by this test.
func TestGuardRoundtripLongTextIsRead(t *testing.T) {
	backend := guardRoundtripBackend(t)
	if backend == nil {
		return
	}
	var text strings.Builder
	for i := 0; text.Len() < 64<<10; i++ {
		// Dense code and log output: an offline shape that exceeded one whole
		// call's tokenizer budget before piece-wise reading existed.
		text.WriteString("func handler(w http.ResponseWriter, r *http.Request) error { return nil }\n")
		if i%16 == 0 {
			text.WriteString("2026-11-23T12:00:00Z INFO step completed: 中文输出 ok\n")
		}
	}
	text.WriteString("联系人：张三，邮箱 synthetic.user@example.com。\n")
	long := text.String()

	result, err := backend.Find(context.Background(), []string{"short", long}, privacy.RequestPriority, backend.ArtifactIdentity())
	if err != nil {
		t.Fatalf("case=guard-long-text-refused code=%s", findCode(err))
	}
	if len(result.Matches) != 2 || len(result.Matches[0]) != 0 {
		t.Fatalf("case=guard-long-text-shape matches=%d", len(result.Matches))
	}
	labels := map[string]string{}
	for _, span := range result.Matches[1] {
		if span.Start < 0 || span.End > len(long) || span.Start >= span.End {
			t.Fatalf("case=guard-long-span-out-of-range start=%d end=%d", span.Start, span.End)
		}
		labels[long[span.Start:span.End]] = span.Label
	}
	if labels["synthetic.user@example.com"] != "private_email" {
		t.Fatalf("case=guard-long-email-missing spans=%d", len(result.Matches[1]))
	}
	if labels["张三"] != "private_person" {
		t.Fatalf("case=guard-long-person-missing spans=%d", len(result.Matches[1]))
	}
	// The request was read with the same model instance and no backoff.
	if status := backend.Status(); !status.Running || status.ErrorCode != "" || status.FailureCount != 0 {
		t.Fatalf("case=guard-long-status running=%t code=%s failures=%d", status.Running, status.ErrorCode, status.FailureCount)
	}
}
