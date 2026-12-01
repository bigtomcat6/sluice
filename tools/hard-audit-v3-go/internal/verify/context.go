package verify

import "hard-audit-v3-go/internal/contract"

func equalString(a, b *string) bool { return a == nil && b == nil || a != nil && b != nil && *a == *b }
func equalUint(a, b *uint64) bool   { return a == nil && b == nil || a != nil && b != nil && *a == *b }
func equalBool(a, b *bool) bool     { return a == nil && b == nil || a != nil && b != nil && *a == *b }
func equalCode(a, b *contract.Code) bool {
	return a == nil && b == nil || a != nil && b != nil && *a == *b
}
func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
func equalCounts(a, b []uint64) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
func equalInterval(a, b contract.Interval) bool {
	return equalString(a.Lower, b.Lower) && equalString(a.Upper, b.Upper)
}
func equalFacts(a, b contract.RequestFacts) bool {
	return a.PostIndex == b.PostIndex && a.RequestID == b.RequestID && equalString(a.CoreUUID, b.CoreUUID) && equalString(a.SessionPseudo, b.SessionPseudo) && equalUint(a.Generation, b.Generation) && a.Target == b.Target && equalBool(a.SessionExisted, b.SessionExisted) && a.Decision == b.Decision && a.ReceiptState == b.ReceiptState && equalStrings(a.MissingFlags, b.MissingFlags) && equalString(a.RouterAdmissionUTC, b.RouterAdmissionUTC) && a.Precision == b.Precision && equalInterval(a.RouterInterval, b.RouterInterval) && equalInterval(a.DispatchInterval, b.DispatchInterval) && a.Source == b.Source && a.Kind == b.Kind && a.State == b.State && equalString(a.DispatchUTC, b.DispatchUTC) && a.CurrentBand == b.CurrentBand && equalString(a.SourceReceiptSHA256, b.SourceReceiptSHA256) && a.Status == b.Status && a.Commit == b.Commit && equalCode(a.Error, b.Error) && equalString(a.CompletionUTC, b.CompletionUTC) && a.ActualPost == b.ActualPost && equalUint(a.RetryCount, b.RetryCount) && equalUint(a.FallbackCount, b.FallbackCount) && equalUint(a.AppDispatchCount, b.AppDispatchCount) && equalUint(a.SourceUpper, b.SourceUpper) && equalUint(a.SemanticLower, b.SemanticLower) && a.Usage.State == b.Usage.State && equalUint(a.Usage.PromptTokens, b.Usage.PromptTokens) && equalUint(a.Usage.CompletionTokens, b.Usage.CompletionTokens) && equalUint(a.Usage.TotalTokens, b.Usage.TotalTokens) && equalUint(a.Usage.CacheTokens, b.Usage.CacheTokens) && a.Cost.State == b.Cost.State && a.Cost.Observed == b.Cost.Observed && equalUint(a.Cost.CostNano, b.Cost.CostNano) && a.Quota.State == b.Quota.State && a.Quota.Observed == b.Quota.Observed && a.Quota.Units == b.Quota.Units && equalUint(a.Quota.QuotaUnits, b.Quota.QuotaUnits)
}
func equalSource(a, b contract.SourceClockProvenance) bool {
	if a.Candidate != b.Candidate || a.PackageSHA256 != b.PackageSHA256 || a.HumanSourceReviewBinding != b.HumanSourceReviewBinding || len(a.Proofs) != len(b.Proofs) {
		return false
	}
	for i := range a.Proofs {
		if a.Proofs[i] != b.Proofs[i] {
			return false
		}
	}
	return true
}
func checkHistory(h contract.HistoricalIndex, m contract.ManifestDocument, s registrySnapshot) contract.Code {
	bad := contract.EProvenance
	if h.Candidate != m.Candidate || h.PackageSHA256 != m.PackageSHA256 || len(s.LegacyAnchors) != 9 || len(h.Entries) != 9 {
		return bad
	}
	for i, e := range h.Entries {
		a := s.LegacyAnchors[i]
		if a.Ordinal != e.Ordinal || a.Case != e.Case || a.Target != e.Target || a.RecordSHA256 != e.RecordSHA256 || a.OriginalSignatureReceiptSHA256 != e.OriginalSignatureReceiptSHA256 || a.VerificationReceiptSHA256 != e.VerificationReceiptSHA256 || a.TimeUTC != e.TimeUTC || a.Candidate != h.Candidate || a.PackageSHA256 != h.PackageSHA256 {
			return bad
		}
	}
	return ""
}
func checkIncident(d contract.IncidentClosure, p contract.ProviderProvenance, m contract.ManifestDocument, s registrySnapshot) contract.Code {
	bad := contract.EProvenance
	if d.AuditID != m.AuditID || d.GoState != p.States[0].State || d.ORState != p.States[1].State {
		return bad
	}
	if d.State != "AUDIT_SCOPE_INCIDENT_CONTAINED" {
		if m.Profile == "GO_BOUNDARY" {
			return contract.EReviewPending
		}
		return ""
	}
	a := s.IncidentApproval
	if a == nil || s.IncidentSHA256 == nil {
		return contract.EReviewPending
	}
	if d.IncidentAnchor != *s.IncidentSHA256 || len(a.GateRecords) != 8 {
		return bad
	}
	seen := map[string]bool{}
	for i, g := range d.Gates {
		r := a.GateRecords[i]
		if r.Gate != g.Gate || g.State != "PASS" || r.State != "PASS" || r.Purpose != "INCIDENT_CONTAINMENT_GATE" || g.Proof != r.Proof || r.AuditID != d.AuditID || r.IncidentAnchor != d.IncidentAnchor || seen[g.Proof] {
			return bad
		}
		seen[g.Proof] = true
	}
	if len(d.Inventory) != len(a.InventoryRecords) {
		return bad
	}
	seen = map[string]bool{}
	for _, ref := range d.Inventory {
		if seen[ref] {
			return bad
		}
		seen[ref] = true
		found := false
		for _, r := range a.InventoryRecords {
			if r.InventoryRef == ref {
				if r.Purpose != "INCIDENT_CONTAINMENT_INVENTORY" || r.AuditID != d.AuditID || r.IncidentAnchor != d.IncidentAnchor {
					return bad
				}
				found = true
			}
		}
		if !found {
			return bad
		}
	}
	h := a.HumanReceipt
	if h.ApprovalScope != "INCIDENT_EVIDENCE" || h.Independence != "AUTHOR_INDEPENDENT" || !(h.Verdict == "APPROVE" || h.Verdict == "PASS") || h.Critical != 0 || h.Important != 0 || len(h.Findings) != 0 {
		return contract.EReviewPending
	}
	if h.InputSHA256 != d.IncidentAnchor {
		return bad
	}
	return ""
}
