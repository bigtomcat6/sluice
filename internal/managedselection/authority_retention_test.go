package managedselection

import (
	"fmt"
	"sync"
	"testing"
	"time"
)

func fixedClockAuthority(base time.Time) *Authority {
	a := NewAuthority()
	a.now = func() time.Time { return base }
	return a
}

func activeAPIBinding(t *testing.T, a *Authority) (PairResult, ClaimResponse) {
	t.Helper()
	pair := mustPair(t, a, "1")
	mustSelect(t, a, pair.Scope.ScopeID, "0", apiTarget())
	claimed := mustClaim(t, a, pair.Capability, claimRequest("1", "session", "root"), &testFreezer{})
	return pair, claimed
}

func activeSubscriptionBinding(t *testing.T, a *Authority) (PairResult, ClaimResponse) {
	t.Helper()
	pair := mustPair(t, a, "1")
	mustPublish(t, a, pair.Capability, "1", "0", availableCatalog())
	mustSelect(t, a, pair.Scope.ScopeID, "0", subscriptionTarget("conn_opaque", "gpt-5.6-luna"))
	claimed := mustClaim(t, a, pair.Capability, claimRequest("1", "session", "root"), &testFreezer{})
	return pair, claimed
}

func afterReceiptRetention(base time.Time) time.Time {
	return base.Add(permitLifetime + receiptRetention + time.Second)
}

// A consumed API receipt may be dropped from the lookup index, but the
// binding's logical request must stay consumed until the binding is terminal.
func TestAuthorityConsumedPermitSurvivesReceiptCleanup(t *testing.T) {
	base := time.Date(2026, 11, 16, 12, 0, 0, 0, time.UTC)
	a := fixedClockAuthority(base)
	pair, claimed := activeAPIBinding(t, a)

	permit, err := a.Permit(pair.Capability, SendPermitRequest{BindingID: claimed.BindingID, RequestID: "request-1"}, "http://127.0.0.1:9999")
	if err != nil {
		t.Fatalf("permit: %v", err)
	}
	if _, err := a.ConsumeReceipt(permit.Receipt); err != nil {
		t.Fatalf("consume: %v", err)
	}

	a.now = func() time.Time { return afterReceiptRetention(base) }
	if _, err := a.Lookup(pair.Scope.ScopeID); err != nil {
		t.Fatalf("lookup after retention: %v", err)
	}
	// The receipt lookup was reclaimed by the sweep.
	if _, err := a.ConsumeReceipt(permit.Receipt); codeOf(err) != CodePermitExpired {
		t.Fatalf("cleaned receipt = %v", err)
	}
	// The logical request is still consumed on the same active binding.
	if _, err := a.Permit(pair.Capability, SendPermitRequest{BindingID: claimed.BindingID, RequestID: "request-1"}, "http://127.0.0.1:9999"); codeOf(err) != CodePermitConsumed {
		t.Fatalf("same logical request after cleanup = %v", err)
	}

	// An unrelated request id still grants and consumes on the same binding.
	next, err := a.Permit(pair.Capability, SendPermitRequest{BindingID: claimed.BindingID, RequestID: "request-2"}, "http://127.0.0.1:9999")
	if err != nil {
		t.Fatalf("unrelated permit: %v", err)
	}
	if next.Receipt == "" || next.Receipt == permit.Receipt {
		t.Fatalf("unrelated permit receipt = %+v", next)
	}
	if _, err := a.ConsumeReceipt(next.Receipt); err != nil {
		t.Fatalf("consume unrelated: %v", err)
	}
}

// An expired permit that was never consumed still reserves its logical request
// for the rest of the binding's life.
func TestAuthorityExpiredUnconsumedPermitIsNotRegranted(t *testing.T) {
	base := time.Date(2026, 11, 16, 12, 0, 0, 0, time.UTC)
	a := fixedClockAuthority(base)
	pair, claimed := activeAPIBinding(t, a)

	permit, err := a.Permit(pair.Capability, SendPermitRequest{BindingID: claimed.BindingID, RequestID: "request-1"}, "http://127.0.0.1:9999")
	if err != nil {
		t.Fatalf("permit: %v", err)
	}
	// Deliberately do not consume it.

	a.now = func() time.Time { return afterReceiptRetention(base) }
	if _, err := a.Lookup(pair.Scope.ScopeID); err != nil {
		t.Fatalf("lookup after retention: %v", err)
	}
	if _, err := a.Permit(pair.Capability, SendPermitRequest{BindingID: claimed.BindingID, RequestID: "request-1"}, "http://127.0.0.1:9999"); codeOf(err) != CodePermitConsumed {
		t.Fatalf("expired unconsumed request was regranted: %v", err)
	}
	if _, err := a.ConsumeReceipt(permit.Receipt); codeOf(err) != CodePermitExpired {
		t.Fatalf("expired receipt = %v", err)
	}
}

// A subscription lease has no receipt index, so only the permit tombstone can
// prevent the same logical request from being granted twice.
func TestAuthoritySubscriptionPermitSurvivesCleanup(t *testing.T) {
	base := time.Date(2026, 11, 16, 12, 0, 0, 0, time.UTC)
	a := fixedClockAuthority(base)
	pair, claimed := activeSubscriptionBinding(t, a)

	permit, err := a.Permit(pair.Capability, SendPermitRequest{BindingID: claimed.BindingID, RequestID: "request-1"}, "http://127.0.0.1:9999")
	if err != nil {
		t.Fatalf("permit: %v", err)
	}
	if permit.Kind != KindSubscriptionLease || permit.PermissionValidUntil == "" {
		t.Fatalf("subscription permit = %+v", permit)
	}

	a.now = func() time.Time { return afterReceiptRetention(base) }
	if _, err := a.Lookup(pair.Scope.ScopeID); err != nil {
		t.Fatalf("lookup after retention: %v", err)
	}
	if _, err := a.Permit(pair.Capability, SendPermitRequest{BindingID: claimed.BindingID, RequestID: "request-1"}, "http://127.0.0.1:9999"); codeOf(err) != CodePermitConsumed {
		t.Fatalf("subscription request after cleanup = %v", err)
	}

	// An unrelated request id still grants a fresh permission window.
	next, err := a.Permit(pair.Capability, SendPermitRequest{BindingID: claimed.BindingID, RequestID: "request-2"}, "http://127.0.0.1:9999")
	if err != nil {
		t.Fatalf("unrelated subscription permit: %v", err)
	}
	if next.PermissionValidUntil == "" || next.PermissionValidUntil == permit.PermissionValidUntil {
		t.Fatalf("unrelated subscription permit = %+v", next)
	}
}

// The existing per-binding cap counts retained tombstones, so cleanup cannot
// free capacity for an unbounded stream of new logical requests.
func TestAuthorityPermitCapacityCountsRetainedTombstones(t *testing.T) {
	base := time.Date(2026, 11, 16, 12, 0, 0, 0, time.UTC)
	a := fixedClockAuthority(base)
	pair, claimed := activeAPIBinding(t, a)

	for i := 0; i < maxPermitsPerBind; i++ {
		requestID := fmt.Sprintf("request-%d", i)
		if _, err := a.Permit(pair.Capability, SendPermitRequest{BindingID: claimed.BindingID, RequestID: requestID}, "http://127.0.0.1:9999"); err != nil {
			t.Fatalf("permit %d: %v", i, err)
		}
	}
	if _, err := a.Permit(pair.Capability, SendPermitRequest{BindingID: claimed.BindingID, RequestID: "request-overflow"}, "http://127.0.0.1:9999"); codeOf(err) != CodePermitConflict {
		t.Fatalf("over capacity = %v", err)
	}
	if _, err := a.Permit(pair.Capability, SendPermitRequest{BindingID: claimed.BindingID, RequestID: "request-0"}, "http://127.0.0.1:9999"); codeOf(err) != CodePermitConsumed {
		t.Fatalf("used request at capacity = %v", err)
	}

	a.now = func() time.Time { return afterReceiptRetention(base) }
	if _, err := a.Lookup(pair.Scope.ScopeID); err != nil {
		t.Fatalf("lookup after retention: %v", err)
	}
	if _, err := a.Permit(pair.Capability, SendPermitRequest{BindingID: claimed.BindingID, RequestID: "request-overflow"}, "http://127.0.0.1:9999"); codeOf(err) != CodePermitConflict {
		t.Fatalf("over capacity after cleanup = %v", err)
	}
	if _, err := a.Permit(pair.Capability, SendPermitRequest{BindingID: claimed.BindingID, RequestID: "request-0"}, "http://127.0.0.1:9999"); codeOf(err) != CodePermitConsumed {
		t.Fatalf("used request after cleanup = %v", err)
	}
}

// Terminal bindings, expired bindings and replaced scopes must not revive an
// old logical request through the same binding id.
func TestAuthorityPermitTombstoneCannotReviveTerminalOrReplacedBinding(t *testing.T) {
	base := time.Date(2026, 11, 16, 12, 0, 0, 0, time.UTC)
	a := fixedClockAuthority(base)
	pair, claimed := activeAPIBinding(t, a)
	if _, err := a.Permit(pair.Capability, SendPermitRequest{BindingID: claimed.BindingID, RequestID: "request-1"}, "http://127.0.0.1:9999"); err != nil {
		t.Fatalf("permit: %v", err)
	}
	if err := a.Release(pair.Capability, ReleaseRequest{BindingID: claimed.BindingID, Reason: ReleaseCompleted}); err != nil {
		t.Fatalf("release: %v", err)
	}
	if _, err := a.Permit(pair.Capability, SendPermitRequest{BindingID: claimed.BindingID, RequestID: "request-1"}, "http://127.0.0.1:9999"); codeOf(err) != CodeBindingTerminal {
		t.Fatalf("released binding = %v", err)
	}

	secondPair := mustPair(t, a, "2")
	mustSelect(t, a, secondPair.Scope.ScopeID, "0", apiTarget())
	second := mustClaim(t, a, secondPair.Capability, claimRequest("1", "session-2", "root-2"), &testFreezer{})
	if _, err := a.Permit(secondPair.Capability, SendPermitRequest{BindingID: second.BindingID, RequestID: "request-2"}, "http://127.0.0.1:9999"); err != nil {
		t.Fatalf("second permit: %v", err)
	}
	a.now = func() time.Time { return base.Add(bindingLifetime + time.Second) }
	if _, err := a.Permit(secondPair.Capability, SendPermitRequest{BindingID: second.BindingID, RequestID: "request-2"}, "http://127.0.0.1:9999"); codeOf(err) != CodeBindingExpired {
		t.Fatalf("expired binding = %v", err)
	}

	// A newer epoch replaces the scope; the old capability and binding id are
	// gone, so the old request cannot be replayed through the new scope.
	thirdPair := mustPair(t, a, "3")
	if _, err := a.Permit(secondPair.Capability, SendPermitRequest{BindingID: second.BindingID, RequestID: "request-2"}, "http://127.0.0.1:9999"); codeOf(err) != CodeCapabilityInvalid {
		t.Fatalf("replaced capability = %v", err)
	}
	if _, err := a.Permit(thirdPair.Capability, SendPermitRequest{BindingID: second.BindingID, RequestID: "request-2"}, "http://127.0.0.1:9999"); codeOf(err) != CodeBindingNotFound {
		t.Fatalf("replaced binding = %v", err)
	}
}

// Concurrent duplicates that arrive after the receipt cleanup has become due
// still produce no second grant.
func TestAuthorityConcurrentDuplicateAfterCleanupGrantsNothing(t *testing.T) {
	base := time.Date(2026, 11, 16, 12, 0, 0, 0, time.UTC)
	a := fixedClockAuthority(base)
	pair, claimed := activeAPIBinding(t, a)

	permit, err := a.Permit(pair.Capability, SendPermitRequest{BindingID: claimed.BindingID, RequestID: "request-1"}, "http://127.0.0.1:9999")
	if err != nil {
		t.Fatalf("permit: %v", err)
	}
	if _, err := a.ConsumeReceipt(permit.Receipt); err != nil {
		t.Fatalf("consume: %v", err)
	}

	a.now = func() time.Time { return afterReceiptRetention(base) }
	const workers = 8
	var wg sync.WaitGroup
	var mu sync.Mutex
	granted := 0
	codes := make(map[string]int)
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := a.Permit(pair.Capability, SendPermitRequest{BindingID: claimed.BindingID, RequestID: "request-1"}, "http://127.0.0.1:9999")
			mu.Lock()
			defer mu.Unlock()
			if err == nil {
				granted++
				return
			}
			codes[codeOf(err)]++
		}()
	}
	wg.Wait()
	if granted != 0 {
		t.Fatalf("same logical request granted %d more times after cleanup", granted)
	}
	if codes[CodePermitConsumed] != workers {
		t.Fatalf("duplicate codes = %v", codes)
	}
}
