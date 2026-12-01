package app

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"sluice/internal/protocol"
	"sluice/internal/store"
)

// An unlimited route can expose one distinct credential per frozen candidate.
// Once the aggregate retained-credential budget is crossed, the known set is
// incomplete, so both already-buffered and later failure text must be dropped
// instead of being sanitized against that partial set.
func TestFailureCredentialBudgetDropsBufferedDiagnostics(t *testing.T) {
	ctx := withFailureMessageGuard(context.Background(), protocol.OpenAIChat, []byte(guardTestBody))
	d := &Dispatcher{store: &store.Store{}}
	guard := failureMessageGuardFromContext(ctx)
	requestID := fmt.Sprintf("%032x", 1)
	out := func(number int64) store.AttemptOutcome {
		return store.AttemptOutcome{RequestID: requestID, Number: number, Status: "failed"}
	}
	d.recordUpstreamFailure(ctx, out(1), "sk-budget-first-"+strings.Repeat("a", 100), "upstream temporarily rejected the model")
	if len(guard.pending) != 1 || guard.pendingBytes == 0 {
		t.Fatalf("safe pre-overflow message was not buffered: %d/%d", len(guard.pending), guard.pendingBytes)
	}

	// The budget holds over a thousand ordinary keys, so it is crossed only by
	// a genuinely large retained set, not by a normal failover plan.
	var crossing string
	for i := 0; i <= store.MaxFailoverSkips*100; i++ {
		crossing = fmt.Sprintf("sk-budget-%05d-", i) + strings.Repeat("b", 48)
		if !retainFailureCredential(guard, crossing) {
			break
		}
	}
	if !guard.unsafeCredential {
		t.Fatal("credential budget overflow did not fail the guard closed")
	}
	if len(guard.pending) != 0 || guard.pendingBytes != 0 {
		t.Fatalf("overflow retained buffered diagnostics: %d/%d", len(guard.pending), guard.pendingBytes)
	}
	if guard.secrets[crossing] {
		t.Fatal("credential that crossed the budget stayed retained")
	}
	retained := 0
	for secret := range guard.secrets {
		retained += len(secret)
	}
	if retained > maxRetainedFailureCredentialBytes {
		t.Fatalf("retained credential set = %d bytes, over the %d-byte budget", retained, maxRetainedFailureCredentialBytes)
	}
	if _, ok := guard.sanitize("upstream temporarily rejected the model"); ok {
		t.Fatal("sanitized with an incomplete credential set")
	}

	// The post-response path must not buffer after the overflow either.
	d.recordUpstreamFailure(ctx, out(2), "sk-budget-late-"+strings.Repeat("c", 48), "upstream temporarily rejected the model")
	if len(guard.pending) != 0 {
		t.Fatalf("late failure was buffered after overflow: %d", len(guard.pending))
	}

	// Even a directly queued message must be refused by the flush-time check
	// that gates RecordUpstreamFailure.
	guard.pending = []pendingUpstreamFailure{{requestID: requestID, attempt: 1, message: "upstream temporarily rejected the model"}}
	guard.pendingBytes = len(guard.pending[0].message)
	d.flushUpstreamFailures(ctx)
	if len(guard.pending) != 0 || guard.pendingBytes != 0 {
		t.Fatalf("flush retained buffered diagnostics: %d/%d", len(guard.pending), guard.pendingBytes)
	}
}

func TestFailureCredentialBudgetBoundaryAndDeduplication(t *testing.T) {
	guard := newGuard(guardTestBody)
	const message = "safe upstream text"
	guard.pending = append(guard.pending, pendingUpstreamFailure{requestID: fmt.Sprintf("%032x", 1), attempt: 1, message: message})
	guard.pendingBytes = len(message)

	// Repeating one already-known key never consumes more of the budget.
	maxKey := strings.Repeat("k", 8192)
	for i := 0; i < store.MaxFailoverSkips*100; i++ {
		if !retainFailureCredential(guard, maxKey) {
			t.Fatalf("repeated credential %d consumed the budget", i)
		}
	}
	if len(guard.secrets) != 1 {
		t.Fatalf("repeated credential stored %d values", len(guard.secrets))
	}

	// Exactly eight maximum-size values still fit the aggregate bound.
	for i := 0; i < 7; i++ {
		if !retainFailureCredential(guard, strings.Repeat(string(rune('a'+i)), 8192)) {
			t.Fatalf("credential %d at the exact aggregate bound was dropped", i)
		}
	}
	if len(guard.secrets) != 8 {
		t.Fatalf("retained %d credentials at the exact bound", len(guard.secrets))
	}
	if failure, ok := guard.sanitize(message); !ok || failure.Message != message {
		t.Fatalf("complete credential set stopped sanitizing at the exact bound: %+v/%v", failure, ok)
	}
	if retainFailureCredential(guard, "x") {
		t.Fatal("credential over the aggregate bound was retained")
	}
	if !guard.unsafeCredential || len(guard.pending) != 0 || guard.pendingBytes != 0 {
		t.Fatalf("over-bound credential did not suppress diagnostics: unsafe=%v pending=%d bytes=%d", guard.unsafeCredential, len(guard.pending), guard.pendingBytes)
	}
	if _, ok := guard.sanitize(message); ok {
		t.Fatal("sanitized a buffered message after the guard failed closed")
	}
}
