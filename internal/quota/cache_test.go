package quota

import (
	"context"
	"crypto/sha256"
	"net/http"
	"sync/atomic"
	"testing"

	"sluice/internal/configured"
	"sluice/internal/credentials"
)

// cachedScope is the exact non-secret identity of the account a cached report
// may describe. Tests use it to prove a lookup never falls back to "newest for
// this provider id" when the account behind that id changed.
func cachedScope(p configured.ProviderSpec, revision string, identity [32]byte) CacheScope {
	return CacheScope{
		Provider:            p.ID,
		BaseURL:             p.BaseURL,
		Vendor:              Vendor(p.BaseURL),
		ConfigRevision:      revision,
		Credential:          p.Credential,
		CredentialDigest:    p.CredentialDigest,
		ResolvedIdentity:    identity,
		HasResolvedIdentity: true,
	}
}

func TestCachedReturnsOnlyTheExactAccountIdentity(t *testing.T) {
	var calls atomic.Int32
	s := serviceWith(func(*http.Request) (*http.Response, error) {
		calls.Add(1)
		return reply(200, goUsage), nil
	})
	p := provider(t, "https://opencode.ai/zen/go/v1")
	identity := sha256.Sum256([]byte("synthetic-key"))
	p.CredentialDigest = credentials.CredentialDigest("synthetic-key")
	if r := s.Get(context.Background(), p, "rev-1", false); r.Status != "ready" {
		t.Fatalf("seed status=%s", r.Status)
	}
	if calls.Load() != 1 {
		t.Fatalf("seed calls=%d", calls.Load())
	}

	scope := cachedScope(p, "rev-1", identity)
	report, ok := s.Cached(scope)
	if !ok || report.Status != "ready" || len(report.Windows) != 2 {
		t.Fatalf("exact cache hit ok=%v report=%+v", ok, report)
	}
	if calls.Load() != 1 {
		t.Fatalf("Cached performed an upstream read: calls=%d", calls.Load())
	}

	mismatches := []struct {
		name  string
		scope CacheScope
	}{
		{"provider", func() CacheScope { v := scope; v.Provider = "other"; return v }()},
		{"base", func() CacheScope { v := scope; v.BaseURL = "https://opencode.ai/zen/go/v2"; return v }()},
		{"vendor", func() CacheScope { v := scope; v.Vendor = "clinepass"; return v }()},
		{"revision", func() CacheScope { v := scope; v.ConfigRevision = "rev-2"; return v }()},
		{"credential_ref", func() CacheScope {
			v := scope
			v.Credential = credentials.Ref{Kind: credentials.KindEnv, Env: "OTHER_KEY"}
			return v
		}()},
		{"credential_digest", func() CacheScope {
			v := scope
			v.CredentialDigest = credentials.CredentialDigest("another-key")
			return v
		}()},
		{"binding", func() CacheScope { v := scope; v.BindingRevision = "binding-2"; return v }()},
		{"same_reference_rotated_identity", func() CacheScope {
			v := scope
			v.ResolvedIdentity = sha256.Sum256([]byte("in-place-rotated-key"))
			return v
		}()},
		{"missing_identity", func() CacheScope { v := scope; v.HasResolvedIdentity = false; return v }()},
	}
	for _, mismatch := range mismatches {
		t.Run(mismatch.name, func(t *testing.T) {
			if report, ok := s.Cached(mismatch.scope); ok {
				t.Fatalf("mismatched %s reused report %+v", mismatch.name, report)
			}
		})
	}
	if calls.Load() != 1 {
		t.Fatalf("identity mismatch performed an upstream read: calls=%d", calls.Load())
	}
}

func TestCachedNeverReturnsAnInFlightOrCrossRevisionReport(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	s := serviceWith(func(*http.Request) (*http.Response, error) {
		close(started)
		<-release
		return reply(200, goUsage), nil
	})
	p := provider(t, "https://opencode.ai/zen/go/v1")
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.Get(context.Background(), p, "rev-1", false)
	}()
	<-started
	identity := sha256.Sum256([]byte("synthetic-key"))
	if _, ok := s.Cached(cachedScope(p, "rev-1", identity)); ok {
		t.Fatal("in-flight read was exposed as a cached report")
	}
	close(release)
	<-done
	if _, ok := s.Cached(cachedScope(p, "rev-2", identity)); ok {
		t.Fatal("another revision's report was reused")
	}
	if report, ok := s.Cached(cachedScope(p, "rev-1", identity)); !ok || report.Status != "ready" {
		t.Fatalf("completed exact report missing: ok=%v report=%+v", ok, report)
	}
}
