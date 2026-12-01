package strictselection

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"sluice/internal/configured"
	"sluice/internal/credentials"
)

func testView(t *testing.T) *configured.View {
	t.Helper()
	graph, err := configured.CompileGraph(configured.GraphInput{
		DataAddr: "127.0.0.1:8787", ControlAddr: "127.0.0.1:8788", DefaultLimit: configured.Limit{Context: 1000, Output: 100},
		Providers: []configured.ProviderSpec{
			{ID: "account-a", Name: "A", API: "openai-compatible", BaseURL: "https://a.invalid/v1", Credential: credentials.Ref{Kind: credentials.KindEnv, Env: "A"}, Models: map[string]configured.ModelSpec{"chat": {WireModel: "a-chat", Limit: configured.Limit{Context: 1000, Output: 100}}, "other": {WireModel: "a-other", Limit: configured.Limit{Context: 1000, Output: 100}}}},
			{ID: "account-b", Name: "B", API: "openai-compatible", BaseURL: "https://b.invalid/v1", Credential: credentials.Ref{Kind: credentials.KindEnv, Env: "B"}, Models: map[string]configured.ModelSpec{"chat": {WireModel: "b-chat", Limit: configured.Limit{Context: 1000, Output: 100}}, "other": {WireModel: "b-other", Limit: configured.Limit{Context: 1000, Output: 100}}}},
		},
		Endpoints: []configured.EndpointSpec{
			{ID: "chat", Model: "chat", Models: []string{"chat"}, Providers: []string{"account-a", "account-b"}, Upstreams: []configured.Upstream{{Provider: "account-a", Model: "chat"}, {Provider: "account-b", Model: "chat"}}, Default: "account-a"},
			{ID: "other", Model: "other", Models: []string{"other"}, Providers: []string{"account-a", "account-b"}, Upstreams: []configured.Upstream{{Provider: "account-a", Model: "other"}, {Provider: "account-b", Model: "other"}}, Default: "account-a"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	view, err := configured.NewView(graph, nil, strings.Repeat("a", 64))
	if err != nil {
		t.Fatal(err)
	}
	return view
}

type fakeFreezer struct {
	mu     sync.Mutex
	calls  int
	fail   error
	public string
}

func (f *fakeFreezer) Freeze(_ context.Context, endpoint, provider string) (Frozen, error) {
	f.mu.Lock()
	f.calls++
	fail := f.fail
	public := f.public
	f.mu.Unlock()
	if fail != nil {
		return Frozen{}, fail
	}
	if public == "" {
		public = endpoint
	}
	return Frozen{
		EndpointID: endpoint, ProviderID: provider, PublicModel: public, ConfigRevision: strings.Repeat("b", 64),
		Route: configured.Route{
			EndpointID: endpoint, ProviderID: provider, ModelID: public, UpstreamModel: provider + "-upstream",
			API: "openai-compatible", BaseURL: "https://" + provider + ".invalid/v1",
			Credential: credentials.Ref{Kind: credentials.KindEnv, Env: "SYNTHETIC_" + provider},
		},
	}, nil
}

func (f *fakeFreezer) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

var testClaim = ClaimInput{Session: "opencode-session", HumanRoot: "user-message-1", Endpoint: "chat", Model: "chat"}

func newTestAuthority(t *testing.T) (*Authority, *configured.View, *fakeFreezer, ScopeRevision) {
	t.Helper()
	a := NewAuthority()
	view := testView(t)
	pair, err := a.Register("opencode-instance", "/workspace/project")
	if err != nil {
		t.Fatal(err)
	}
	return a, view, &fakeFreezer{}, pair
}

func setSelection(t *testing.T, a *Authority, view *configured.View, scope string, expected int64, provider string) Scope {
	t.Helper()
	got, err := a.SetSelection(scope, expected, "chat", provider, "chat", view)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func TestClaimFreezesExactTargetAndSelectionOrder(t *testing.T) {
	a, view, freezer, pair := newTestAuthority(t)
	setSelection(t, a, view, pair.Scope.ID, 0, "account-a")
	first, err := a.Claim(context.Background(), pair.Capability, testClaim, freezer)
	if err != nil {
		t.Fatal(err)
	}
	if first.ConfigRevision != strings.Repeat("b", 64) {
		t.Fatalf("claimed config revision = %q, want the frozen view generation", first.ConfigRevision)
	}
	repeat, err := a.Claim(context.Background(), pair.Capability, testClaim, freezer)
	if err != nil || repeat.Handle != first.Handle {
		t.Fatalf("same turn did not reuse binding: %+v %v", repeat, err)
	}
	if freezer.count() != 1 {
		t.Fatalf("freeze calls = %d, want 1", freezer.count())
	}
	// A selection change is ordered after this claim and must not retarget it.
	setSelection(t, a, view, pair.Scope.ID, 1, "account-b")
	frozen, err := a.ResolveHandle(first.Handle)
	if err != nil {
		t.Fatal(err)
	}
	if frozen.ProviderID != "account-a" || frozen.Route.UpstreamModel != "account-a-upstream" {
		t.Fatalf("old binding changed: %+v", frozen)
	}
	if frozen.Credential != "" {
		t.Fatalf("claim captured a credential value: %q", frozen.Credential)
	}
	if frozen.Route.Credential != (credentials.Ref{Kind: credentials.KindEnv, Env: "SYNTHETIC_account-a"}) {
		t.Fatalf("old binding lost its credential reference: %+v", frozen.Route.Credential)
	}
	newTurn := testClaim
	newTurn.HumanRoot = "user-message-2"
	second, err := a.Claim(context.Background(), pair.Capability, newTurn, freezer)
	if err != nil {
		t.Fatal(err)
	}
	if second.Provider != "account-b" || second.Handle == first.Handle {
		t.Fatalf("new turn did not use new selection: %+v", second)
	}
}

func TestStaleSelectionRevisionRejected(t *testing.T) {
	a, view, _, pair := newTestAuthority(t)
	setSelection(t, a, view, pair.Scope.ID, 0, "account-a")
	if _, err := a.SetSelection(pair.Scope.ID, 0, "chat", "account-b", "chat", view); !isCode(err, CodeSelectionConflict) {
		t.Fatalf("stale write err = %v", err)
	}
	current, err := a.Lookup(pair.Scope.ID)
	if err != nil || current.Selection == nil || current.Selection.Provider != "account-a" {
		t.Fatalf("stale write changed selection: %+v %v", current, err)
	}
}

func TestScopeCapabilityIsolation(t *testing.T) {
	a, view, _, first := newTestAuthority(t)
	second, err := a.Register("other-instance", "/other")
	if err != nil {
		t.Fatal(err)
	}
	setSelection(t, a, view, first.Scope.ID, 0, "account-a")
	setSelection(t, a, view, second.Scope.ID, 0, "account-b")
	one, err := a.Claim(context.Background(), first.Capability, testClaim, &fakeFreezer{})
	if err != nil {
		t.Fatal(err)
	}
	two, err := a.Claim(context.Background(), second.Capability, testClaim, &fakeFreezer{})
	if err != nil {
		t.Fatal(err)
	}
	if one.Provider != "account-a" || two.Provider != "account-b" {
		t.Fatalf("scope isolation failed: %+v %+v", one, two)
	}
	if _, err := a.ResolveHandle("tampered-handle"); !isCode(err, CodeBindingUnknown) {
		t.Fatalf("tampered handle err = %v", err)
	}
	if err := a.Release(first.Capability, two.Handle); !isCode(err, CodeBindingScopeMismatch) {
		t.Fatalf("cross-scope release err = %v", err)
	}
	if _, err := a.Claim(context.Background(), "not-a-capability", testClaim, &fakeFreezer{}); !isCode(err, CodeCapabilityInvalid) {
		t.Fatalf("capability err = %v", err)
	}
}

func TestTerminalBindingCannotReclaimCurrentSelection(t *testing.T) {
	a, view, freezer, pair := newTestAuthority(t)
	setSelection(t, a, view, pair.Scope.ID, 0, "account-a")
	first, err := a.Claim(context.Background(), pair.Capability, testClaim, freezer)
	if err != nil {
		t.Fatal(err)
	}
	a.Fail(first.Handle, "upstream_rejected")
	if _, err := a.ResolveHandle(first.Handle); !isCode(err, CodeBindingTerminal) && !isCode(err, CodeBindingUnknown) {
		t.Fatalf("failed handle still resolved: %v", err)
	}
	// The pending selection still exists, but the same turn is a tombstone.
	if _, err := a.Claim(context.Background(), pair.Capability, testClaim, freezer); !isCode(err, CodeBindingTerminal) {
		t.Fatalf("re-claim err = %v", err)
	}
	if freezer.count() != 1 {
		t.Fatalf("re-claim re-froze the target: %d", freezer.count())
	}
}

// A human root is the turn identity; endpoint/model are immutable binding
// constraints, not part of the key. Changing them must never create a second
// binding for the same scope/session/root, including after the first binding is
// terminal.
func TestClaimIdentityRejectsTargetChangeWithoutAnotherBinding(t *testing.T) {
	a, view, freezer, pair := newTestAuthority(t)
	setSelection(t, a, view, pair.Scope.ID, 0, "account-a")
	first, err := a.Claim(context.Background(), pair.Capability, testClaim, freezer)
	if err != nil {
		t.Fatal(err)
	}
	// The pending selection may now name another route, but the same root must
	// not claim it.
	if _, err := a.SetSelection(pair.Scope.ID, 1, "other", "account-b", "other", view); err != nil {
		t.Fatal(err)
	}
	changed := testClaim
	changed.Endpoint, changed.Model = "other", "other"
	if _, err := a.Claim(context.Background(), pair.Capability, changed, freezer); !isCode(err, CodeBindingTargetMismatch) {
		t.Fatalf("active target change err = %v", err)
	}
	if freezer.count() != 1 {
		t.Fatalf("target change re-froze the binding: %d", freezer.count())
	}
	scope, err := a.Lookup(pair.Scope.ID)
	if err != nil || len(scope.Bindings) != 1 {
		t.Fatalf("target change created a binding: %+v %v", scope, err)
	}
	frozen, err := a.ResolveHandle(first.Handle)
	if err != nil || frozen.ProviderID != "account-a" || frozen.EndpointID != "chat" || frozen.PublicModel != "chat" {
		t.Fatalf("active binding changed: %+v %v", frozen, err)
	}
	// Once terminal, the original key is a tombstone. A changed endpoint/model
	// cannot revive the root or read the new pending selection.
	a.Fail(first.Handle, "upstream_rejected")
	if _, err := a.Claim(context.Background(), pair.Capability, changed, freezer); !isCode(err, CodeBindingTerminal) {
		t.Fatalf("terminal target change err = %v", err)
	}
	if freezer.count() != 1 {
		t.Fatalf("terminal target change re-froze the binding: %d", freezer.count())
	}
	// Only a distinct human root starts a new turn on the new target.
	fresh := changed
	fresh.HumanRoot = "user-message-2"
	second, err := a.Claim(context.Background(), pair.Capability, fresh, freezer)
	if err != nil || second.Provider != "account-b" || second.Model != "other" {
		t.Fatalf("fresh root claim = %+v %v", second, err)
	}
}

func TestExpiryAndRevocationFailClosed(t *testing.T) {
	a, view, freezer, pair := newTestAuthority(t)
	now := time.Date(2026, 11, 13, 12, 0, 0, 0, time.UTC)
	a.now = func() time.Time { return now }
	setSelection(t, a, view, pair.Scope.ID, 0, "account-a")
	first, err := a.Claim(context.Background(), pair.Capability, testClaim, freezer)
	if err != nil {
		t.Fatal(err)
	}
	now = now.Add(bindingLifetime + time.Second)
	if _, err := a.ResolveHandle(first.Handle); !isCode(err, CodeBindingExpired) {
		t.Fatalf("expired handle err = %v", err)
	}
	if _, err := a.Claim(context.Background(), pair.Capability, testClaim, freezer); !isCode(err, CodeBindingTerminal) {
		t.Fatalf("expired re-claim err = %v", err)
	}
	// A new turn after the old binding expires still reads the current selection.
	newTurn := testClaim
	newTurn.HumanRoot = "user-message-2"
	second, err := a.Claim(context.Background(), pair.Capability, newTurn, freezer)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Revoke(pair.Scope.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := a.ResolveHandle(second.Handle); !isCode(err, CodeScopeRevoked) && !isCode(err, CodeBindingUnknown) {
		t.Fatalf("revoked handle err = %v", err)
	}
	if _, err := a.Claim(context.Background(), pair.Capability, newTurn, freezer); !isCode(err, CodeCapabilityInvalid) {
		t.Fatalf("revoked capability err = %v", err)
	}
	if _, _, err := a.ReadSelection(pair.Capability); !isCode(err, CodeCapabilityInvalid) {
		t.Fatalf("revoked capability read err = %v", err)
	}
}

func TestCatalogBoundsAndNoSecrets(t *testing.T) {
	a, _, _, pair := newTestAuthority(t)
	entries := []CatalogEntry{
		{ID: "api:sluice/chat", Label: "Router chat", Kind: "api", Capabilities: []string{"chat", "tools", "http"}, Status: "available"},
		{ID: "subscription:unsupported", Label: "订阅账号", Kind: "subscription", Status: "unsupported", Reason: "OpenCode runtime binds the connection before per-turn selection."},
	}
	if err := a.PublishCatalog(pair.Capability, entries); err != nil {
		t.Fatal(err)
	}
	scope, err := a.Lookup(pair.Scope.ID)
	if err != nil {
		t.Fatal(err)
	}
	if scope.SelectionRevision != 0 || scope.Revision != 2 || len(scope.Catalog) != 2 {
		t.Fatalf("catalog changed selection revision: %+v", scope)
	}
	raw, err := json.Marshal(scope)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{pair.Capability, "synthetic-credential", "Bearer"} {
		if strings.Contains(string(raw), secret) {
			t.Fatalf("scope projection leaked %q", secret)
		}
	}
	if err := a.PublishCatalog(pair.Capability, []CatalogEntry{{ID: "subscription:fake", Label: "订阅", Kind: "subscription", Capabilities: []string{}, Status: "available"}}); !isCode(err, CodeCatalogInvalid) {
		t.Fatalf("subscription activation err = %v", err)
	}
	bad := []CatalogEntry{{ID: "x", Label: "x", Kind: "api", Status: "available", Capabilities: []string{strings.Repeat("x", maxCatalogCapBytes+1)}}}
	if err := a.PublishCatalog(pair.Capability, bad); !isCode(err, CodeCatalogInvalid) {
		t.Fatalf("oversized capability err = %v", err)
	}
}

func TestConcurrentClaimsFreezeOnce(t *testing.T) {
	a, view, freezer, pair := newTestAuthority(t)
	setSelection(t, a, view, pair.Scope.ID, 0, "account-a")
	const workers = 32
	var wg sync.WaitGroup
	handles := make([]string, workers)
	errs := make([]error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(index int) {
			defer wg.Done()
			got, err := a.Claim(context.Background(), pair.Capability, testClaim, freezer)
			handles[index], errs[index] = got.Handle, err
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("claim %d: %v", i, err)
		}
		if handles[i] != handles[0] {
			t.Fatalf("claim %d returned a different handle", i)
		}
	}
	if freezer.count() != 1 {
		t.Fatalf("freeze calls = %d, want 1", freezer.count())
	}
}

func TestFreezeFailureDoesNotCreateBinding(t *testing.T) {
	a, view, _, pair := newTestAuthority(t)
	setSelection(t, a, view, pair.Scope.ID, 0, "account-a")
	freezer := &fakeFreezer{fail: errors.New("synthetic credential failure")}
	if _, err := a.Claim(context.Background(), pair.Capability, testClaim, freezer); !isCode(err, CodeFreezeFailed) {
		t.Fatalf("freeze failure err = %v", err)
	}
	scope, _ := a.Lookup(pair.Scope.ID)
	if len(scope.Bindings) != 0 {
		t.Fatal("failed freeze published a binding")
	}
}
