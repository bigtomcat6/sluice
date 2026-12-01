package verify

import (
	"crypto/sha256"
	"hard-audit-v3-go/internal/contract"
)

func countPrefix(a, b []uint64) bool  { return len(a) <= len(b) && equalCounts(a, b[:len(a)]) }
func stringPrefix(a, b []string) bool { return len(a) <= len(b) && equalStrings(a, b[:len(a)]) }
func countSum(a []uint64) uint64 {
	n := uint64(0)
	for _, x := range a {
		n += x
	}
	return n
}
func checkLedger(d documents, goBytes []byte, s registrySnapshot) contract.Code {
	bad := contract.EProvenance
	l, g := d.ledger, d.goDoc
	p, a := s.LedgerPredecessor, s.LedgerHistoryAnchor
	if l.Run != g.Run || l.LatestPairPayloadSHA256 != digestString(sha256.Sum256(goBytes)) || l.CumulativeGo != g.CumulativeGo || l.Attempts != g.PairAttempt || len(l.PairPostCounts) == 0 || l.PairPostCounts[len(l.PairPostCounts)-1] != g.ProviderPostCount || s.LedgerNineIndexSHA256 == nil || l.NineIndexSHA256 != *s.LedgerNineIndexSHA256 || l.NineIndexSHA256 != d.identity.PriorIndexSHA256 {
		return bad
	}
	if p == nil || a == nil || l.PriorLedgerSHA256 != p.LedgerSHA256 || d.history.PriorLedgerSHA256 != a.LedgerSHA256 {
		return bad
	}
	for _, x := range []*contract.LedgerPredecessor{a, p} {
		if x.AuditID != l.AuditID || x.Candidate != l.Candidate || x.PackageSHA256 != l.PackageSHA256 || x.RunID != l.RunID || x.CumulativeOR != 7 || uint64(len(x.PairPostCounts)) != x.Attempts || x.CumulativeGo != 5+countSum(x.PairPostCounts) || x.KnownCount > x.CumulativeGo-5 || (x.KnownCount == 0) != (x.KnownNano == nil) {
			return bad
		}
	}
	if a.Attempts > p.Attempts || a.CumulativeGo > p.CumulativeGo || a.KnownCount > p.KnownCount || p.Attempts > l.Attempts || p.CumulativeGo > l.CumulativeGo || !countPrefix(a.PairPostCounts, p.PairPostCounts) || !stringPrefix(a.PhaseChain, p.PhaseChain) || !countPrefix(p.PairPostCounts, l.PairPostCounts) || !stringPrefix(a.PhaseChain, l.PhaseChain) {
		return bad
	}
	if a.KnownNano != nil && (p.KnownNano == nil || *a.KnownNano > *p.KnownNano) {
		return bad
	}
	chain := append([]string(nil), p.PhaseChain...)
	counts := append([]uint64(nil), p.PairPostCounts...)
	deltaGo, deltaAttempts := uint64(0), uint64(0)
	seen := map[string]bool{}
	for _, h := range chain {
		if seen[h] {
			return bad
		}
		seen[h] = true
	}
	for _, r := range s.LedgerPhaseRecords {
		if r.Phase != "PAIR_ATTEMPT" || r.AuditID != l.AuditID || r.Candidate != l.Candidate || r.PackageSHA256 != l.PackageSHA256 || r.NewOR != 0 || r.Attempts == 0 || r.NewGo == 0 || r.Attempts != uint64(len(r.PairPostCounts)) || countSum(r.PairPostCounts) != r.NewGo || seen[r.RecordSHA256] {
			return bad
		}
		seen[r.RecordSHA256] = true
		chain = append(chain, r.RecordSHA256)
		counts = append(counts, r.PairPostCounts...)
		deltaGo += r.NewGo
		deltaAttempts += r.Attempts
	}
	if !equalStrings(chain, l.PhaseChain) || !equalCounts(counts, l.PairPostCounts) || l.CumulativeGo-p.CumulativeGo != deltaGo || l.Attempts-p.Attempts != deltaAttempts {
		return bad
	}
	knownCount := p.KnownCount
	knownNano := uint64(0)
	if p.KnownNano != nil {
		knownNano = *p.KnownNano
	}
	for _, r := range g.Requests {
		if r.Cost.Observed {
			if r.Cost.CostNano == nil {
				return bad
			}
			knownCount++
			knownNano += *r.Cost.CostNano
		}
	}
	if l.GoKnownCount != knownCount || knownCount == 0 && l.GoKnownNano != nil || knownCount != 0 && (l.GoKnownNano == nil || *l.GoKnownNano != knownNano) {
		return bad
	}
	return ""
}
