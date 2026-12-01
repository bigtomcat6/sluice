package verify

import "hard-audit-v3-go/internal/contract"

func unresolved(s string) bool {
	return s == "PROVIDER_CREDENTIAL_PROVENANCE_INCONCLUSIVE" || s == "PROVIDER_CREDENTIAL_ROTATION_REQUIRED"
}
func equalProvider(a, b contract.ProviderBinding) bool {
	return a.ReceiptSHA256 == b.ReceiptSHA256 && a.Provider == b.Provider && a.Event == b.Event && a.EventUTC == b.EventUTC && a.Authenticator == b.Authenticator && a.ReadScope == b.ReadScope && a.IncidentSHA256 == b.IncidentSHA256 && equalString(a.ProcessRef, b.ProcessRef)
}
func checkProvider(p contract.ProviderProvenance, s registrySnapshot, profile string) (string, contract.Code) {
	bad := contract.EProvenance
	if s.IncidentUTC != nil && p.IncidentUTC != *s.IncidentUTC {
		return "REJECT", bad
	}
	for _, proof := range p.Proofs {
		if s.IncidentSHA256 != nil && proof.IncidentSHA256 != *s.IncidentSHA256 {
			return "REJECT", bad
		}
		found := false
		for _, binding := range s.ProviderBindings {
			if equalProvider(binding, proof.ProviderBinding) {
				found = true
				break
			}
		}
		if !found {
			return "REJECT", bad
		}
	}
	stateResult := "PASS"
	for _, state := range p.States {
		proofs := []contract.ProviderProof{}
		for _, ref := range state.ProofRefs {
			found := false
			for _, proof := range p.Proofs {
				if proof.ReceiptSHA256 == ref && proof.Provider == state.Provider {
					found = true
					proofs = append(proofs, proof)
				}
			}
			if !found {
				return "REJECT", bad
			}
		}
		if unresolved(state.State) {
			if state.Provider == "OPENROUTER" {
				if state.EvidenceScope != "OR_INACTIVE_ONLY" {
					return "REJECT", bad
				}
				if profile == "GO_BOUNDARY" && !hasEvent(proofs, "OR_INACTIVE", "OR_ENV_UNSET") {
					return "REJECT", bad
				}
			} else {
				if state.EvidenceScope != "GO_FILE_ENV_PROCESS" && state.EvidenceScope != "GO_REPLACEMENT_CHAIN" || profile == "GO_BOUNDARY" {
					return "REJECT", bad
				}
			}
			if profile != "GO_BOUNDARY" {
				stateResult = "NOT_APPLICABLE"
			}
		} else if state.State == "PROVIDER_CREDENTIALS_NOT_IN_POTENTIAL_FILE_SCOPE" {
			if !hasEvent(proofs, "NO_FILE_CREDENTIAL_STORAGE", "NO_PROCESS_ENV_READ", "OR_INACTIVE", "OR_ENV_UNSET") {
				return "REJECT", bad
			}
			if state.Provider == "OPENCODE_GO" {
				scope := false
				for _, proof := range proofs {
					if proof.ReadScope == "FILE_PROVENANCE_METADATA_ONLY" || proof.ReadScope == "PROCESS_TREE_METADATA_ONLY" {
						scope = true
					}
				}
				if !scope {
					return "REJECT", bad
				}
			}
		} else if state.State == "PROVIDER_CREDENTIAL_REPLACED_POST_INCIDENT" {
			if s.ReplacementAuthority == nil && profile == "INCIDENT" {
				stateResult = "NOT_APPLICABLE"
				continue
			}
			if c := checkReplacement(state, proofs, p, s); c != "" {
				return "REJECT", c
			}
		} else {
			return "REJECT", bad
		}
	}
	return stateResult, ""
}
func hasEvent(proofs []contract.ProviderProof, events ...string) bool {
	for _, p := range proofs {
		for _, e := range events {
			if p.Event == e {
				return true
			}
		}
	}
	return false
}
func checkReplacement(state contract.ProviderState, proofs []contract.ProviderProof, p contract.ProviderProvenance, s registrySnapshot) contract.Code {
	bad := contract.EProvenance
	a := s.ReplacementAuthority
	if state.SourceType != "ENV_ONLY" || s.IncidentUTC == nil || a == nil || a.AuditID != p.AuditID || a.IncidentUTC != *s.IncidentUTC || a.SubjectRelationship != "SUCCESSOR_FRESH_PROCESS_OF_CREATED_KEY" || a.PersistenceAssessment != "NO_FILE_CREDENTIAL_PERSISTENCE" || !a.SwapAssessed || a.NativePolicyPersisted || a.ProcessRef == a.OldAuditorTreeRef {
		return bad
	}
	if s.IncidentSHA256 != nil && a.IncidentSHA256 != *s.IncidentSHA256 {
		return bad
	}
	times := map[string]Instant{}
	for _, q := range proofs {
		if q.IncidentSHA256 != a.IncidentSHA256 {
			return bad
		}
		t, c := ParseUTC(q.EventUTC)
		if c != "" {
			return bad
		}
		// A lifecycle event must select one authenticated fact, not the
		// earliest of several conflicting receipts. Pins select the actual
		// revoked/created records used by the chronology below.
		if _, ok := times[q.Event]; ok {
			return bad
		}
		times[q.Event] = t
		switch q.Event {
		case "GO_KEY_CREATED", "FRESH_GO_PROCESS_CREATED", "NATIVE_EPHEMERAL_INJECTION":
			if q.ProcessRef == nil || *q.ProcessRef != a.ProcessRef {
				return bad
			}
		case "GO_KEY_REVOKED", "OLD_AUDIT_TREE_TERMINATED":
			if q.ProcessRef == nil || *q.ProcessRef != a.OldAuditorTreeRef {
				return bad
			}
		}
		if q.Event == "GO_KEY_REVOKED" && q.ReceiptSHA256 != a.KeyRevokedReceiptSHA256 {
			return bad
		}
		if q.Event == "GO_KEY_CREATED" && q.ReceiptSHA256 != a.KeyCreatedReceiptSHA256 {
			return bad
		}
	}
	for _, e := range []string{"GO_KEY_REVOKED", "GO_KEY_CREATED", "FRESH_GO_PROCESS_CREATED", "NATIVE_EPHEMERAL_INJECTION", "OLD_AUDIT_TREE_TERMINATED", "NO_FILE_CREDENTIAL_STORAGE", "NO_PROCESS_ENV_READ"} {
		if _, ok := times[e]; !ok {
			return bad
		}
	}
	incident, c := ParseUTC(*s.IncidentUTC)
	if c != "" {
		return bad
	}
	if CompareInstant(incident, times["GO_KEY_REVOKED"]) >= 0 || CompareInstant(times["GO_KEY_REVOKED"], times["GO_KEY_CREATED"]) >= 0 || CompareInstant(times["GO_KEY_CREATED"], times["FRESH_GO_PROCESS_CREATED"]) >= 0 || CompareInstant(times["FRESH_GO_PROCESS_CREATED"], times["NATIVE_EPHEMERAL_INJECTION"]) > 0 || CompareInstant(times["NATIVE_EPHEMERAL_INJECTION"], times["OLD_AUDIT_TREE_TERMINATED"]) > 0 {
		return bad
	}
	return ""
}
