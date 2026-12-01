package quota

import (
	"encoding/hex"

	"sluice/internal/credentials"
)

// CacheScope is the non-secret identity of one quota account. A cached report
// may be returned only when every available field matches exactly; a lookup by
// provider id alone would silently reuse another account's observation after a
// key rotation, binding change or configuration revision bump.
//
// ResolvedIdentity is required. It is the SHA-256 fingerprint of the credential
// value for a binding that the caller can prove is currently active. A
// reference and the last observed fingerprint alone are not proof: env, file
// and OpenCode sources may rotate in place. Cached matches the supplied scope;
// it does not establish current identity. Callers without current published
// or immutable proof must treat the lookup as a miss, not resolve a credential.
type CacheScope struct {
	Provider            string
	BaseURL             string
	Vendor              string
	ConfigRevision      string
	Credential          credentials.Ref
	CredentialDigest    string
	BindingRevision     string
	ResolvedIdentity    [32]byte
	HasResolvedIdentity bool
}

// Cached returns the most recent completed report for the exact account
// identity without triggering an upstream read, a cache miss fallback or a
// credential resolution. ok is false when no completed observation exists for
// that identity, including while a read is still in flight and when the caller
// supplied no resolved identity. Callers must treat a miss as "no data" rather
// than falling back to another account. The returned report is a deep copy safe
// to read outside the cache lock.
func (s *Service) Cached(scope CacheScope) (Report, bool) {
	if s == nil || scope.Provider == "" || scope.Vendor == "" || scope.ConfigRevision == "" ||
		scope.Credential.Kind == "" || !scope.HasResolvedIdentity {
		return Report{}, false
	}
	var (
		found  bool
		best   entry
		bestAt int64
	)
	s.mu.Lock()
	for k, e := range s.entries {
		if e.done != nil || e.credential != scope.Credential ||
			e.resolvedIdentity != scope.ResolvedIdentity ||
			k.provider != scope.Provider || k.base != scope.BaseURL ||
			k.vendor != scope.Vendor || k.binding != scope.BindingRevision ||
			e.report.Provider != scope.Provider || e.report.Vendor != scope.Vendor ||
			e.report.ConfigRevision != scope.ConfigRevision ||
			e.report.BindingRevision != scope.BindingRevision {
			continue
		}
		// The published managed-key digest is a second, independently available
		// check. Callers still own proof that the supplied scope is current.
		if scope.CredentialDigest != "" && hex.EncodeToString(e.resolvedIdentity[:]) != scope.CredentialDigest {
			continue
		}
		if !found || e.at.UnixNano() > bestAt {
			found, best, bestAt = true, *e, e.at.UnixNano()
		}
	}
	s.mu.Unlock()
	if !found {
		return Report{}, false
	}
	return clone(best.report), true
}
