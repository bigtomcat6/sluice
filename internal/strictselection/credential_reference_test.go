package strictselection

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"sluice/internal/configured"
	"sluice/internal/credentials"
)

// referenceFreezer proves the claim freezes the configured credential REFERENCE,
// never a resolved value: claim and resolve stay separate operations.
type referenceFreezer struct {
	mu       sync.Mutex
	prepares int
	resolves int
	fail     error
	value    string
}

func (f *referenceFreezer) Freeze(_ context.Context, endpoint, provider string) (Frozen, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.prepares++
	if f.fail != nil {
		return Frozen{}, f.fail
	}
	return Frozen{
		EndpointID: endpoint, ProviderID: provider, PublicModel: endpoint, ConfigRevision: "revision",
		Route: configured.Route{
			EndpointID: endpoint, ProviderID: provider, ModelID: endpoint,
			UpstreamModel: provider + "-upstream", API: "openai-compatible", BaseURL: "https://" + provider + ".invalid/v1",
			Credential: credentials.Ref{Kind: credentials.KindEnv, Env: "SYNTHETIC_" + provider},
		},
	}, nil
}

func (f *referenceFreezer) ResolveCredential(_ context.Context, frozen Frozen) (Frozen, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.resolves++
	if f.fail != nil {
		return Frozen{}, f.fail
	}
	frozen.Credential = f.value
	return frozen, nil
}

func (f *referenceFreezer) counts() (int, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.prepares, f.resolves
}

func referenceAuthority(t *testing.T) (*Authority, Frozen) {
	t.Helper()
	a := NewAuthority()
	view := testView(t)
	pair, err := a.Register("opencode-instance", "/workspace/project")
	if err != nil {
		t.Fatal(err)
	}
	setSelection(t, a, view, pair.Scope.ID, 0, "account-a")
	claimed, err := a.Claim(context.Background(), pair.Capability, testClaim, &referenceFreezer{value: "synthetic-value"})
	if err != nil {
		t.Fatal(err)
	}
	frozen, err := a.ResolveHandle(claimed.Handle)
	if err != nil {
		t.Fatal(err)
	}
	return a, frozen
}

// Claim must not resolve a credential value: the binding freezes only the
// configured reference, even though the target is otherwise fully frozen.
func TestClaimFreezesCredentialReferenceOnly(t *testing.T) {
	a := NewAuthority()
	view := testView(t)
	pair, err := a.Register("opencode-instance", "/workspace/project")
	if err != nil {
		t.Fatal(err)
	}
	setSelection(t, a, view, pair.Scope.ID, 0, "account-a")
	freezer := &referenceFreezer{value: "synthetic-value"}
	claimed, err := a.Claim(context.Background(), pair.Capability, testClaim, freezer)
	if err != nil {
		t.Fatal(err)
	}
	if prepares, resolves := freezer.counts(); prepares != 1 || resolves != 0 {
		t.Fatalf("claim prepares=%d resolves=%d, want the reference only", prepares, resolves)
	}
	frozen, err := a.ResolveHandle(claimed.Handle)
	if err != nil {
		t.Fatal(err)
	}
	if frozen.Credential != "" {
		t.Fatalf("claim captured a credential value: %q", frozen.Credential)
	}
	if frozen.Route.Credential != (credentials.Ref{Kind: credentials.KindEnv, Env: "SYNTHETIC_account-a"}) {
		t.Fatalf("claim lost the configured credential reference: %+v", frozen.Route.Credential)
	}
}

// The value is resolved once, after the validated body is eligible and before
// capacity, and installed only while the identical active binding is unchanged.
func TestStrictCredentialResolvesOnceAfterBodyValidation(t *testing.T) {
	a, frozen := referenceAuthority(t)
	freezer := &referenceFreezer{value: "synthetic-value"}
	frozen.Credential = ""
	resolved, err := a.ResolveCredential(context.Background(), frozen, freezer)
	if err != nil {
		t.Fatal(err)
	}
	if prepares, resolves := freezer.counts(); prepares != 0 || resolves != 1 {
		t.Fatalf("resolve prepares=%d resolves=%d", prepares, resolves)
	}
	if resolved.Credential != "synthetic-value" {
		t.Fatalf("resolved value = %q", resolved.Credential)
	}
	// The installed value survives a fresh handle read while the binding lives.
	current, err := a.ResolveHandle(frozen.bindingHandle())
	if err != nil {
		t.Fatal(err)
	}
	if current.Credential != "synthetic-value" {
		t.Fatalf("installed credential missing: %q", current.Credential)
	}
	// A second resolve on the same binding never reads again.
	if _, err := a.ResolveCredential(context.Background(), current, freezer); err != nil {
		t.Fatal(err)
	}
	if _, resolves := freezer.counts(); resolves != 1 {
		t.Fatalf("second resolve read the source again: %d", resolves)
	}
}

// A failed resolution leaves no installed value and the binding stays active,
// so lookup failures move to dispatch without weakening the claim fence.
func TestStrictCredentialResolutionFailureLeavesBindingActive(t *testing.T) {
	a, frozen := referenceAuthority(t)
	freezer := &referenceFreezer{fail: errors.New("synthetic lookup failure")}
	frozen.Credential = ""
	if _, err := a.ResolveCredential(context.Background(), frozen, freezer); err == nil {
		t.Fatal("failed resolution reported success")
	}
	current, err := a.ResolveHandle(frozen.bindingHandle())
	if err != nil {
		t.Fatalf("binding became terminal: %v", err)
	}
	if current.Credential != "" {
		t.Fatalf("failed resolution installed a value: %q", current.Credential)
	}
}

// A binding that became terminal before resolution is refused without any
// credential lookup at all.
func TestStrictCredentialInstallRequiresActiveIdenticalBinding(t *testing.T) {
	a, frozen := referenceAuthority(t)
	a.Fail(frozen.bindingHandle(), "synthetic")
	freezer := &referenceFreezer{value: "synthetic-value"}
	frozen.Credential = ""
	if _, err := a.ResolveCredential(context.Background(), frozen, freezer); err == nil {
		t.Fatal("terminal binding accepted a credential value")
	}
	if prepares, resolves := freezer.counts(); prepares != 0 || resolves != 0 {
		t.Fatalf("terminal binding still looked up a credential: prepares=%d resolves=%d", prepares, resolves)
	}
	if current, err := a.ResolveHandle(frozen.bindingHandle()); err == nil && current.Credential != "" {
		t.Fatalf("terminal binding received a value: %q", current.Credential)
	}
}

// Concurrent resolution for the same binding shares one resolver call, so two
// first requests cannot race into two lookups.
func TestStrictCredentialConcurrentResolveIsShared(t *testing.T) {
	a, frozen := referenceAuthority(t)
	freezer := &referenceFreezer{value: "synthetic-value"}
	frozen.Credential = ""
	var group sync.WaitGroup
	results := make([]string, 8)
	for i := range results {
		group.Add(1)
		go func(i int) {
			defer group.Done()
			resolved, err := a.ResolveCredential(context.Background(), frozen, freezer)
			if err != nil {
				return
			}
			results[i] = resolved.Credential
		}(i)
	}
	group.Wait()
	for i, value := range results {
		if value != "synthetic-value" {
			t.Fatalf("result %d = %q", i, value)
		}
	}
	if _, resolves := freezer.counts(); resolves != 1 {
		t.Fatalf("concurrent resolution read the source %d times", resolves)
	}
}

// An unbounded wait must not leave a value installed after the binding expired.
func TestStrictCredentialInstallHonoursExpiry(t *testing.T) {
	a, frozen := referenceAuthority(t)
	a.now = func() time.Time { return time.Now().Add(2 * bindingLifetime) }
	freezer := &referenceFreezer{value: "synthetic-value"}
	frozen.Credential = ""
	if _, err := a.ResolveCredential(context.Background(), frozen, freezer); err == nil {
		t.Fatal("expired binding accepted a credential value")
	}
}
