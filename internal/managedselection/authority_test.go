package managedselection

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"sluice/internal/configured"
)

type testFreezer struct {
	mu     sync.Mutex
	calls  int
	frozen Frozen
	err    error
	before func()
}

func (f *testFreezer) Freeze(_ context.Context, target Target) (Frozen, error) {
	f.mu.Lock()
	f.calls++
	before := f.before
	frozen := f.frozen
	err := f.err
	f.mu.Unlock()
	if before != nil {
		before()
	}
	if err != nil {
		return Frozen{}, err
	}
	if frozen.ConfigRevision == "" {
		frozen.ConfigRevision = target.ConfigRevision
	}
	frozen.Target = target
	frozen.Route = configured.Route{EndpointID: target.Endpoint, ProviderID: target.Provider, ModelID: target.Model}
	if frozen.DataPath == "" {
		frozen.DataPath = "/v1/responses"
	}
	return frozen, nil
}

func (f *testFreezer) Calls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func digest(letter string) string { return strings.Repeat(letter, 64) }

func apiTarget() Target {
	return Target{Kind: TargetAPI, Endpoint: "chat", Provider: "sluice", Model: "chat", ConfigRevision: digest("a")}
}

func subscriptionTarget(ref, model string) Target {
	return Target{Kind: TargetSubscription, ConnectionRef: ref, Model: model}
}

func availableCatalog() []Catalog {
	return []Catalog{{
		ConnectionRef: "conn_opaque", Label: "ChatGPT", Method: MethodBrowser, Status: CatalogStatusAvailable,
		Models: []Model{{ID: "gpt-5.6-luna", Capabilities: []string{"chat"}}},
	}}
}

func mustPair(t *testing.T, a *Authority, epoch string) PairResult {
	t.Helper()
	pair, err := a.Pair("opencode-1", "/workspace/project", epoch)
	if err != nil {
		t.Fatalf("pair: %v", err)
	}
	return pair
}

func mustPublish(t *testing.T, a *Authority, capability, epoch, revision string, catalog []Catalog) string {
	t.Helper()
	next, err := a.PublishCatalog(capability, epoch, revision, catalog)
	if err != nil {
		t.Fatalf("publish catalog: %v", err)
	}
	return next
}

func mustSelect(t *testing.T, a *Authority, scopeID, expected string, target Target) ScopeProjection {
	t.Helper()
	projection, err := a.SetSelection(scopeID, expected, target, func(Target) error { return nil })
	if err != nil {
		t.Fatalf("set selection: %v", err)
	}
	return projection
}

func mustClaim(t *testing.T, a *Authority, capability string, req ClaimRequest, freezer Freezer) ClaimResponse {
	t.Helper()
	claimed, err := a.Claim(context.Background(), capability, req, freezer)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	return claimed
}

func claimRequest(revision, session, root string) ClaimRequest {
	return ClaimRequest{SelectionRevision: revision, Session: session, Affinity: "affinity", HumanRoot: root}
}

func codeOf(err error) string {
	var managed *Error
	if errors.As(err, &managed) {
		return managed.Code
	}
	return ""
}

func TestAuthorityPairProjectionAndEpochReplacement(t *testing.T) {
	a := NewAuthority()
	first := mustPair(t, a, "1")
	if len(first.Scope.ScopeID) != 32 || first.Capability == "" {
		t.Fatalf("pair result = %+v", first)
	}
	if first.Scope.Catalog == nil || len(first.Scope.Catalog) != 0 {
		t.Fatalf("catalog must be an empty array: %+v", first.Scope.Catalog)
	}
	raw, err := json.Marshal(first.Scope)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), first.Capability) || strings.Contains(string(raw), "capability") {
		t.Fatalf("scope projection leaked a capability: %s", raw)
	}
	list := a.List()
	if len(list.Scopes) != 1 || list.Scopes[0].ScopeID != first.Scope.ScopeID {
		t.Fatalf("list = %+v", list)
	}
	if _, err := a.Lookup(first.Scope.ScopeID); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Lookup(strings.Repeat("f", 32)); codeOf(err) != CodeScopeNotFound {
		t.Fatalf("lookup missing code = %v", err)
	}

	// Same or older epoch never reissues a capability.
	if _, err := a.Pair("opencode-1", "/workspace/project", "1"); codeOf(err) != CodeScopeConflict {
		t.Fatalf("same epoch = %v", err)
	}
	if _, err := a.Pair("opencode-1", "/workspace/project", "0"); codeOf(err) != CodeScopeConflict {
		t.Fatalf("older epoch = %v", err)
	}
	second := mustPair(t, a, "2")
	if second.Scope.ScopeID == first.Scope.ScopeID {
		t.Fatal("a newer epoch must replace the old scope")
	}
	if _, err := a.PublishCatalog(first.Capability, "1", "0", []Catalog{}); codeOf(err) != CodeCapabilityInvalid {
		t.Fatalf("old capability after replacement = %v", err)
	}
	// A different location is a separate scope and survives.
	other, err := a.Pair("opencode-1", "/workspace/other", "1")
	if err != nil {
		t.Fatal(err)
	}
	if len(a.List().Scopes) != 2 || other.Scope.ScopeID == second.Scope.ScopeID {
		t.Fatalf("locations must be independent scopes: %+v", a.List())
	}
}

func TestAuthorityCatalogMultiAccountAndCAS(t *testing.T) {
	a := NewAuthority()
	pair := mustPair(t, a, "1")
	if _, err := a.PublishCatalog(pair.Capability, "1", "0", nil); codeOf(err) != CodeCatalogInvalid {
		t.Fatalf("null catalog = %v", err)
	}
	tooMany := make([]Catalog, 65)
	for i := range tooMany {
		tooMany[i] = Catalog{ConnectionRef: "conn", Label: "x", Method: MethodUnknown, Status: CatalogStatusUnknown, Models: []Model{}}
	}
	if _, err := a.PublishCatalog(pair.Capability, "1", "0", tooMany); codeOf(err) != CodeCatalogInvalid {
		t.Fatalf("oversized catalog = %v", err)
	}
	catalog := append(availableCatalog(), Catalog{
		ConnectionRef: "conn_two", Label: "Other", Method: MethodHeadless, Status: CatalogStatusNeedsAuth,
		Models: []Model{{ID: "gpt-5.6-luna", Capabilities: []string{}}},
	})
	revision := mustPublish(t, a, pair.Capability, "1", "0", catalog)
	if revision != "1" {
		t.Fatalf("catalog revision = %q", revision)
	}
	projection, err := a.Lookup(pair.Scope.ScopeID)
	if err != nil {
		t.Fatal(err)
	}
	if projection.CatalogRevision != "1" || len(projection.Catalog) != 2 {
		t.Fatalf("projection catalog = %+v", projection)
	}
	// Stale revision and stale epoch never write.
	if _, err := a.PublishCatalog(pair.Capability, "1", "0", catalog); codeOf(err) != CodeCatalogConflict {
		t.Fatalf("stale revision = %v", err)
	}
	if _, err := a.PublishCatalog(pair.Capability, "2", "1", catalog); codeOf(err) != CodeCatalogConflict {
		t.Fatalf("stale epoch = %v", err)
	}
	// Unknown/needs_auth entries can be listed but never selected or claimed.
	if _, err := a.SetSelection(pair.Scope.ScopeID, "0", subscriptionTarget("conn_two", "gpt-5.6-luna"), nil); codeOf(err) != CodeTargetUnavailable {
		t.Fatalf("needs_auth selection = %v", err)
	}
	if _, err := a.SetSelection(pair.Scope.ScopeID, "0", subscriptionTarget("missing", "gpt-5.6-luna"), nil); codeOf(err) != CodeTargetUnavailable {
		t.Fatalf("missing catalog selection = %v", err)
	}
	if _, err := a.SetSelection(pair.Scope.ScopeID, "0", subscriptionTarget("conn_opaque", "unknown-model"), nil); codeOf(err) != CodeTargetUnavailable {
		t.Fatalf("unknown model selection = %v", err)
	}
	selected := mustSelect(t, a, pair.Scope.ScopeID, "0", subscriptionTarget("conn_opaque", "gpt-5.6-luna"))
	if selected.SelectionRevision != "1" || selected.Pending == nil || selected.Pending.SelectionRevision != "1" {
		t.Fatalf("selection projection = %+v", selected)
	}
	// CAS: the old revision can no longer write.
	if _, err := a.SetSelection(pair.Scope.ScopeID, "0", subscriptionTarget("conn_opaque", "gpt-5.6-luna"), nil); codeOf(err) != CodeSelectionConflict {
		t.Fatalf("stale selection CAS = %v", err)
	}
}

func TestAuthorityClaimFreezesTargetAndKeepsTombstone(t *testing.T) {
	a := NewAuthority()
	pair := mustPair(t, a, "1")
	mustSelect(t, a, pair.Scope.ScopeID, "0", apiTarget())
	freezer := &testFreezer{}
	first := mustClaim(t, a, pair.Capability, claimRequest("1", "session", "root"), freezer)
	if first.Kind != KindAPIReceipt || first.Target != apiTarget() || first.SelectionRevision != "1" {
		t.Fatalf("claim = %+v", first)
	}
	if freezer.Calls() != 1 {
		t.Fatalf("freeze calls = %d", freezer.Calls())
	}
	// A selection change after the claim must not retarget a same-turn retry.
	mustPublish(t, a, pair.Capability, "1", "0", availableCatalog())
	mustSelect(t, a, pair.Scope.ScopeID, "1", subscriptionTarget("conn_opaque", "gpt-5.6-luna"))
	reused := mustClaim(t, a, pair.Capability, claimRequest("1", "session", "root"), freezer)
	if reused.BindingID != first.BindingID || reused.Target != first.Target {
		t.Fatalf("same-turn retry retargeted: %+v", reused)
	}
	if freezer.Calls() != 1 {
		t.Fatalf("same-turn retry must not freeze again: %d", freezer.Calls())
	}
	// The tombstone is human-root + affinity: a different transport session
	// still reuses the same turn rather than claiming a second one.
	reusedOtherSession := mustClaim(t, a, pair.Capability, ClaimRequest{SelectionRevision: "1", Session: "other-session", Affinity: "affinity", HumanRoot: "root"}, freezer)
	if reusedOtherSession.BindingID != first.BindingID {
		t.Fatalf("a different session created a second turn: %+v", reusedOtherSession)
	}
	projection, err := a.Lookup(pair.Scope.ScopeID)
	if err != nil {
		t.Fatal(err)
	}
	if projection.Current == nil || projection.Current.BindingID != first.BindingID {
		t.Fatalf("current binding = %+v", projection.Current)
	}
	if len(projection.Current.SessionHash) != 64 || len(projection.Current.HumanRootHash) != 64 {
		t.Fatalf("binding hashes = %+v", projection.Current)
	}
	raw, _ := json.Marshal(projection)
	if strings.Contains(string(raw), "session\"") || strings.Contains(string(raw), "\"root\"") {
		t.Fatalf("projection leaked raw identities: %s", raw)
	}
	if err := a.Release(pair.Capability, ReleaseRequest{BindingID: first.BindingID, Reason: ReleaseCompleted}); err != nil {
		t.Fatal(err)
	}
	if err := a.Release(pair.Capability, ReleaseRequest{BindingID: first.BindingID, Reason: ReleaseCompleted}); codeOf(err) != CodeBindingTerminal {
		t.Fatalf("second release = %v", err)
	}
	if _, err := a.Claim(context.Background(), pair.Capability, claimRequest("2", "session", "root"), freezer); codeOf(err) != CodeBindingTerminal {
		t.Fatalf("terminal re-claim = %v", err)
	}
	// A different turn with the current pending selection is fine.
	second := mustClaim(t, a, pair.Capability, claimRequest("2", "session", "root-2"), freezer)
	if second.Kind != KindSubscriptionLease || second.BindingID == first.BindingID {
		t.Fatalf("second claim = %+v", second)
	}
}

func TestAuthorityClaimRechecksSelectionAfterFreeze(t *testing.T) {
	a := NewAuthority()
	pair := mustPair(t, a, "1")
	mustSelect(t, a, pair.Scope.ScopeID, "0", apiTarget())
	mustPublish(t, a, pair.Capability, "1", "0", availableCatalog())
	freezer := &testFreezer{}
	freezer.before = func() {
		// The control boundary writes a new pending selection while the claim is
		// outside the authority lock. The late claim must not publish.
		projection, err := a.SetSelection(pair.Scope.ScopeID, "1", subscriptionTarget("conn_opaque", "gpt-5.6-luna"), nil)
		if err != nil {
			t.Errorf("concurrent selection: %v", err)
		}
		_ = projection
	}
	_, err := a.Claim(context.Background(), pair.Capability, claimRequest("1", "session", "root"), freezer)
	if codeOf(err) != CodeSelectionConflict {
		t.Fatalf("late claim = %v", err)
	}
	projection, err := a.Lookup(pair.Scope.ScopeID)
	if err != nil {
		t.Fatal(err)
	}
	if projection.Current != nil {
		t.Fatalf("late claim left a current binding: %+v", projection.Current)
	}
	// The failed claim removed its reservation, so the new selection can claim.
	claimed := mustClaim(t, a, pair.Capability, claimRequest("2", "session", "root"), freezer)
	if claimed.Target.Kind != TargetSubscription {
		t.Fatalf("claim after retry = %+v", claimed)
	}
}

func TestAuthorityLateClaimCannotReviveRevokedScope(t *testing.T) {
	a := NewAuthority()
	pair := mustPair(t, a, "1")
	mustSelect(t, a, pair.Scope.ScopeID, "0", apiTarget())
	freezer := &testFreezer{}
	freezer.before = func() {
		if err := a.Revoke(pair.Scope.ScopeID); err != nil {
			t.Errorf("revoke: %v", err)
		}
	}
	if _, err := a.Claim(context.Background(), pair.Capability, claimRequest("1", "session", "root"), freezer); codeOf(err) != CodeScopeRevoked {
		t.Fatalf("late claim after revoke = %v", err)
	}
	if len(a.List().Scopes) != 0 {
		t.Fatal("revoked scope is still listed")
	}
	if _, err := a.Permit(pair.Capability, SendPermitRequest{BindingID: "x", RequestID: "y"}, "http://127.0.0.1:1"); codeOf(err) != CodeCapabilityInvalid {
		t.Fatalf("permit after revoke = %v", err)
	}
}

func TestAuthorityPermitExactlyOnceAndReceiptConsume(t *testing.T) {
	a := NewAuthority()
	pair := mustPair(t, a, "1")
	mustSelect(t, a, pair.Scope.ScopeID, "0", apiTarget())
	claimed := mustClaim(t, a, pair.Capability, claimRequest("1", "session", "root"), &testFreezer{})

	const workers = 8
	var wg sync.WaitGroup
	var mu sync.Mutex
	var granted []SendPermitResponse
	var codes []string
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			response, err := a.Permit(pair.Capability, SendPermitRequest{BindingID: claimed.BindingID, RequestID: "request-1"}, "http://127.0.0.1:9999")
			mu.Lock()
			defer mu.Unlock()
			if err == nil {
				granted = append(granted, response)
				return
			}
			codes = append(codes, codeOf(err))
		}()
	}
	wg.Wait()
	if len(granted) != 1 || len(codes) != workers-1 {
		t.Fatalf("permits granted=%d codes=%v", len(granted), codes)
	}
	for _, code := range codes {
		if code != CodePermitConsumed {
			t.Fatalf("duplicate permit code = %q", code)
		}
	}
	permit := granted[0]
	if permit.Kind != KindAPIReceipt || permit.Receipt == "" || permit.DataEndpoint != "http://127.0.0.1:9999/v1/responses" || permit.ExpiresAt == "" {
		t.Fatalf("api permit = %+v", permit)
	}
	frozen, err := a.ConsumeReceipt(permit.Receipt)
	if err != nil {
		t.Fatal(err)
	}
	if frozen.BindingID != claimed.BindingID || frozen.Route.ProviderID != "sluice" || frozen.Target != apiTarget() {
		t.Fatalf("consumed frozen = %+v", frozen)
	}
	if _, err := a.ConsumeReceipt(permit.Receipt); codeOf(err) != CodePermitConsumed {
		t.Fatalf("second consume = %v", err)
	}
	// The data edge is concurrent: exactly one caller may consume a fresh
	// receipt even when all callers arrive together.
	fresh, err := a.Permit(pair.Capability, SendPermitRequest{BindingID: claimed.BindingID, RequestID: "request-concurrent"}, "http://127.0.0.1:9999")
	if err != nil {
		t.Fatal(err)
	}
	var consumeWG sync.WaitGroup
	var consumeMu sync.Mutex
	consumed := 0
	for range workers {
		consumeWG.Add(1)
		go func() {
			defer consumeWG.Done()
			if _, err := a.ConsumeReceipt(fresh.Receipt); err == nil {
				consumeMu.Lock()
				consumed++
				consumeMu.Unlock()
			}
		}()
	}
	consumeWG.Wait()
	if consumed != 1 {
		t.Fatalf("concurrent receipt consumptions = %d", consumed)
	}
	// A different request id is a new single-use grant.
	second, err := a.Permit(pair.Capability, SendPermitRequest{BindingID: claimed.BindingID, RequestID: "request-2"}, "http://127.0.0.1:9999")
	if err != nil {
		t.Fatal(err)
	}
	if second.Receipt == permit.Receipt {
		t.Fatal("each permit must carry a fresh receipt")
	}
}

func TestAuthoritySubscriptionPermitNeverEntersDataEdge(t *testing.T) {
	a := NewAuthority()
	pair := mustPair(t, a, "1")
	mustPublish(t, a, pair.Capability, "1", "0", availableCatalog())
	mustSelect(t, a, pair.Scope.ScopeID, "0", subscriptionTarget("conn_opaque", "gpt-5.6-luna"))
	claimed := mustClaim(t, a, pair.Capability, claimRequest("1", "session", "root"), &testFreezer{})
	if claimed.Kind != KindSubscriptionLease {
		t.Fatalf("subscription claim kind = %q", claimed.Kind)
	}
	permit, err := a.Permit(pair.Capability, SendPermitRequest{BindingID: claimed.BindingID, RequestID: "request-1"}, "http://127.0.0.1:9999")
	if err != nil {
		t.Fatal(err)
	}
	if permit.Kind != KindSubscriptionLease || permit.PermissionValidUntil == "" || permit.Receipt != "" || permit.DataEndpoint != "" {
		t.Fatalf("subscription permit = %+v", permit)
	}
	for _, value := range []string{permit.PermissionValidUntil, claimed.BindingID, "subscription_lease"} {
		if _, err := a.ConsumeReceipt(value); err == nil {
			t.Fatalf("data edge accepted subscription value %q", value)
		}
	}
	// The same request id is never granted twice.
	if _, err := a.Permit(pair.Capability, SendPermitRequest{BindingID: claimed.BindingID, RequestID: "request-1"}, "http://127.0.0.1:9999"); codeOf(err) != CodePermitConsumed {
		t.Fatalf("duplicate subscription permit = %v", err)
	}
}

func TestAuthorityReleaseInvalidatesReceiptsAndExpiry(t *testing.T) {
	a := NewAuthority()
	base := time.Date(2026, 11, 16, 12, 0, 0, 0, time.UTC)
	a.now = func() time.Time { return base }
	pair := mustPair(t, a, "1")
	mustSelect(t, a, pair.Scope.ScopeID, "0", apiTarget())
	claimed := mustClaim(t, a, pair.Capability, claimRequest("1", "session", "root"), &testFreezer{})
	permit, err := a.Permit(pair.Capability, SendPermitRequest{BindingID: claimed.BindingID, RequestID: "request-1"}, "http://127.0.0.1:9999")
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Release(pair.Capability, ReleaseRequest{BindingID: claimed.BindingID, Reason: ReleaseCancelled}); err != nil {
		t.Fatal(err)
	}
	if _, err := a.ConsumeReceipt(permit.Receipt); codeOf(err) != CodePermitExpired {
		t.Fatalf("receipt after release = %v", err)
	}
	if err := a.Release(pair.Capability, ReleaseRequest{BindingID: claimed.BindingID, Reason: ReleaseCancelled}); codeOf(err) != CodeBindingTerminal {
		t.Fatalf("release is not terminal = %v", err)
	}

	// Permit expiry is independent of a release: the same short window applies.
	other := mustPair(t, a, "2")
	mustSelect(t, a, other.Scope.ScopeID, "0", apiTarget())
	second := mustClaim(t, a, other.Capability, claimRequest("1", "session-2", "root-2"), &testFreezer{})
	secondPermit, err := a.Permit(other.Capability, SendPermitRequest{BindingID: second.BindingID, RequestID: "request-2"}, "http://127.0.0.1:9999")
	if err != nil {
		t.Fatal(err)
	}
	a.now = func() time.Time { return base.Add(permitLifetime + time.Second) }
	if _, err := a.ConsumeReceipt(secondPermit.Receipt); codeOf(err) != CodePermitExpired {
		t.Fatalf("expired receipt = %v", err)
	}
	// The binding itself outlives the permit and remains claimable for release.
	if err := a.Release(other.Capability, ReleaseRequest{BindingID: second.BindingID, Reason: ReleaseExpired}); err != nil {
		t.Fatal(err)
	}
}

func TestAuthorityTargetFrozenConfigChange(t *testing.T) {
	a := NewAuthority()
	pair := mustPair(t, a, "1")
	mustSelect(t, a, pair.Scope.ScopeID, "0", apiTarget())
	freezer := &testFreezer{frozen: Frozen{ConfigRevision: digest("b")}}
	if _, err := a.Claim(context.Background(), pair.Capability, claimRequest("1", "session", "root"), freezer); codeOf(err) != CodeTargetUnavailable {
		t.Fatalf("config digest mismatch = %v", err)
	}
	projection, err := a.Lookup(pair.Scope.ScopeID)
	if err != nil {
		t.Fatal(err)
	}
	if projection.Current != nil {
		t.Fatalf("failed freeze left a current binding: %+v", projection.Current)
	}
	// The failed reservation is retryable with a matching frozen digest.
	freezer = &testFreezer{}
	claimed := mustClaim(t, a, pair.Capability, claimRequest("1", "session", "root"), freezer)
	if claimed.Kind != KindAPIReceipt {
		t.Fatalf("retry claim = %+v", claimed)
	}
}

func TestAuthorityFreezerErrorCodePreserved(t *testing.T) {
	a := NewAuthority()
	pair := mustPair(t, a, "1")
	mustSelect(t, a, pair.Scope.ScopeID, "0", apiTarget())
	freezer := &testFreezer{err: errf(CodeManagedAllocationUnsupported)}
	if _, err := a.Claim(context.Background(), pair.Capability, claimRequest("1", "session", "root"), freezer); codeOf(err) != CodeManagedAllocationUnsupported {
		t.Fatalf("freezer error = %v", err)
	}
}

func TestAuthoritySelectionRejectsDecimalConfigRevision(t *testing.T) {
	a := NewAuthority()
	pair := mustPair(t, a, "1")
	decimal := apiTarget()
	decimal.ConfigRevision = "12"
	if _, err := a.SetSelection(pair.Scope.ScopeID, "0", decimal, func(Target) error { return nil }); codeOf(err) != CodeSelectionInvalid {
		t.Fatalf("decimal config revision = %v", err)
	}
	upper := apiTarget()
	upper.ConfigRevision = strings.Repeat("A", 64)
	if _, err := a.SetSelection(pair.Scope.ScopeID, "0", upper, func(Target) error { return nil }); codeOf(err) != CodeSelectionInvalid {
		t.Fatalf("uppercase config revision = %v", err)
	}
}

func TestAuthorityEpochIsDecimalNotNumericTruncation(t *testing.T) {
	a := NewAuthority()
	first := mustPair(t, a, "9")
	second := mustPair(t, a, "10")
	if first.Scope.ScopeID == second.Scope.ScopeID {
		t.Fatal("10 must replace 9 by decimal value, not lexical order")
	}
	if _, err := a.Pair("opencode-1", "/workspace/project", "9"); codeOf(err) != CodeScopeConflict {
		t.Fatalf("older epoch after 10 = %v", err)
	}
}
