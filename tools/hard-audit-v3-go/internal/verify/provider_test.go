package verify

import (
	"encoding/json"
	"fmt"
	"hard-audit-v3-go/internal/contract"
	"hard-audit-v3-go/internal/testfixture"
	"strings"
	"testing"
)

func providerTest(t *testing.T) (contract.ProviderProvenance, Registry) {
	t.Helper()
	c := testfixture.GoBoundary(1)
	b, _ := contract.ParseBundle(c.Bundle)
	var p contract.ProviderProvenance
	for _, m := range b.Members {
		if m.LogicalName == "provider-provenance.json" {
			decodeTest(t, m.Data, &p)
		}
	}
	return p, trusted(t, c)
}
func replacementTest(t *testing.T) (contract.ProviderProvenance, Registry) {
	p, r := providerTest(t)
	p.IncidentUTC = "2026-10-02T00:00:00Z"
	r.snapshot.IncidentUTC = stringPtr(p.IncidentUTC)
	p.Proofs = nil
	p.States[0].ProofRefs = nil
	p.States[0].State = "PROVIDER_CREDENTIAL_REPLACED_POST_INCIDENT"
	p.States[0].SourceType = "ENV_ONLY"
	p.States[0].EvidenceScope = "GO_REPLACEMENT_CHAIN"
	for i, event := range []string{"GO_KEY_REVOKED", "GO_KEY_CREATED", "FRESH_GO_PROCESS_CREATED", "NATIVE_EPHEMERAL_INJECTION", "OLD_AUDIT_TREE_TERMINATED", "NO_FILE_CREDENTIAL_STORAGE", "NO_PROCESS_ENV_READ"} {
		var ref *string
		if i < 5 {
			ref = stringPtr(strings.Repeat("d1", 16))
			if i == 0 || i == 4 {
				ref = stringPtr(strings.Repeat("d2", 16))
			}
		}
		h := strings.Repeat(fmt.Sprintf("%02x", i+1), 32)
		p.Proofs = append(p.Proofs, contract.ProviderProof{ProofID: strings.Repeat(fmt.Sprintf("%02x", i+1), 16), ProviderBinding: contract.ProviderBinding{ReceiptSHA256: h, Provider: "OPENCODE_GO", Event: event, EventUTC: fmt.Sprintf("2026-10-03T00:00:%02dZ", i), Authenticator: "AUTH_NATIVE_LAUNCHER_V2", ReadScope: "NATIVE_ENV_METADATA_ONLY", IncidentSHA256: *r.snapshot.IncidentSHA256, ProcessRef: ref}})
		p.States[0].ProofRefs = append(p.States[0].ProofRefs, h)
	}
	or := contract.ProviderProof{ProofID: strings.Repeat("f1", 16), ProviderBinding: contract.ProviderBinding{ReceiptSHA256: strings.Repeat("f1", 32), Provider: "OPENROUTER", Event: "OR_INACTIVE", EventUTC: "2026-10-03T00:00:06Z", Authenticator: "AUTH_PROVIDER_ADMIN_V2", ReadScope: "NATIVE_ENV_METADATA_ONLY", IncidentSHA256: *r.snapshot.IncidentSHA256}}
	p.Proofs = append(p.Proofs, or)
	p.States[1].ProofRefs = []string{or.ReceiptSHA256}
	r.snapshot.ProviderBindings = nil
	for _, q := range p.Proofs {
		r.snapshot.ProviderBindings = append(r.snapshot.ProviderBindings, q.ProviderBinding)
	}
	r.snapshot.ReplacementAuthority = &contract.ProviderReplacementAuthority{AuditID: p.AuditID, IncidentUTC: p.IncidentUTC, IncidentSHA256: *r.snapshot.IncidentSHA256, ProcessRef: strings.Repeat("d1", 16), OldAuditorTreeRef: strings.Repeat("d2", 16), KeyRevokedReceiptSHA256: p.Proofs[0].ReceiptSHA256, KeyCreatedReceiptSHA256: p.Proofs[1].ReceiptSHA256, SubjectRelationship: "SUCCESSOR_FRESH_PROCESS_OF_CREATED_KEY", PersistenceAssessment: "NO_FILE_CREDENTIAL_PERSISTENCE", SwapAssessed: true, NativePolicyPersisted: false}
	return p, r
}
func TestProviderAuthority(t *testing.T) {
	for _, event := range []string{"GO_KEY_REVOKED", "GO_KEY_CREATED", "FRESH_GO_PROCESS_CREATED", "NATIVE_EPHEMERAL_INJECTION", "OLD_AUDIT_TREE_TERMINATED"} {
		t.Run("replacement_duplicate_"+event, func(t *testing.T) {
			p, r := replacementTest(t)
			for _, q := range p.Proofs {
				if q.Event != event {
					continue
				}
				q.ProofID = strings.Repeat("e1", 16)
				q.ReceiptSHA256 = strings.Repeat("e1", 32)
				// An authenticated earlier duplicate must not mask the pinned
				// revoked receipt occurring after the pinned creation.
				if event == "GO_KEY_REVOKED" {
					p.Proofs[0].EventUTC = "2026-10-03T00:00:02Z"
					r.snapshot.ProviderBindings[0].EventUTC = p.Proofs[0].EventUTC
				}
				p.Proofs = append(p.Proofs, q)
				p.States[0].ProofRefs = append(p.States[0].ProofRefs, q.ReceiptSHA256)
				r.snapshot.ProviderBindings = append(r.snapshot.ProviderBindings, q.ProviderBinding)
				break
			}
			c := testfixture.GoBoundary(1)
			raw, err := json.Marshal(p)
			if err != nil {
				t.Fatal(err)
			}
			var object any
			decodeTest(t, raw, &object)
			raw, _ = json.Marshal(object)
			c = repack(t, c, "provider-provenance.json", nil, registryValue(t, raw))
			c = repack(t, c, "incident-closure.json", []string{"go_state"}, contract.StringValue(p.States[0].State))
			v := registryValue(t, c.Registry)
			for key, value := range map[string]any{"provider_bindings": r.snapshot.ProviderBindings, "replacement_authority": r.snapshot.ReplacementAuthority, "incident_utc": p.IncidentUTC} {
				data, _ := json.Marshal(value)
				var x any
				decodeTest(t, data, &x)
				data, _ = json.Marshal(x)
				v = registrySet(v, []string{key}, registryValue(t, data))
			}
			c.Registry = registryBytes(t, v)
			got := VerifyBundle(c.Bundle, trusted(t, c))
			if got.Checks[2].Result != "PASS" || got.Checks[4].Result != "PASS" || got.Checks[6].Result != "REJECT" || !hasCode(got, contract.EProvenance) {
				t.Fatal("authenticated duplicate lifecycle accepted", got.Checks, got.ErrorCodes)
			}
		})
	}
	t.Run("affirmative", func(t *testing.T) {
		p, r := providerTest(t)
		state, c := checkProvider(p, r.snapshot, "GO_BOUNDARY")
		if c != "" || state != "PASS" {
			t.Fatal(state, c)
		}
	})
	for _, key := range []string{"empty", "OR_for_Go", "wrong_tuple", "missing_binding", "incident_time", "unresolved_go", "OR_scope", "OR_proof"} {
		t.Run(key, func(t *testing.T) {
			p, r := providerTest(t)
			switch key {
			case "empty":
				p.States[0].ProofRefs = nil
			case "OR_for_Go":
				p.States[0].ProofRefs = p.States[1].ProofRefs
			case "wrong_tuple":
				r.snapshot.ProviderBindings[0].Event = "OR_INACTIVE"
			case "missing_binding":
				r.snapshot.ProviderBindings = nil
			case "incident_time":
				r.snapshot.IncidentUTC = stringPtr("2020-01-01T00:00:00Z")
			case "unresolved_go":
				p.States[0].State = "PROVIDER_CREDENTIAL_PROVENANCE_INCONCLUSIVE"
			case "OR_scope":
				p.States[1].State = "PROVIDER_CREDENTIAL_ROTATION_REQUIRED"
				p.States[1].EvidenceScope = "GO_FILE_ENV_PROCESS"
			case "OR_proof":
				p.States[1].State = "PROVIDER_CREDENTIAL_ROTATION_REQUIRED"
				p.States[1].ProofRefs = nil
			}
			if _, c := checkProvider(p, r.snapshot, "GO_BOUNDARY"); c != contract.EProvenance {
				t.Fatal(c)
			}
		})
	}
	t.Run("replacement", func(t *testing.T) {
		p, r := replacementTest(t)
		state, c := checkProvider(p, r.snapshot, "GO_BOUNDARY")
		if c != "" || state != "PASS" {
			t.Fatal(state, c)
		}
	})
	for _, key := range []string{"missing_authority", "missing_time", "same_refs", "role_swap", "created_missing", "fresh_missing", "terminated_missing", "file_missing", "env_missing", "source_FILE", "chronology", "swap", "persisted", "relationship", "receipt", "incident"} {
		t.Run("replacement_"+key, func(t *testing.T) {
			p, r := replacementTest(t)
			a := r.snapshot.ReplacementAuthority
			switch key {
			case "missing_authority":
				r.snapshot.ReplacementAuthority = nil
			case "missing_time":
				r.snapshot.IncidentUTC = nil
			case "same_refs":
				a.OldAuditorTreeRef = a.ProcessRef
			case "role_swap":
				p.Proofs[1].ProcessRef = stringPtr(a.OldAuditorTreeRef)
				r.snapshot.ProviderBindings[1].ProcessRef = p.Proofs[1].ProcessRef
			case "created_missing":
				p.States[0].ProofRefs = append(p.States[0].ProofRefs[:1], p.States[0].ProofRefs[2:]...)
			case "fresh_missing":
				p.States[0].ProofRefs = append(p.States[0].ProofRefs[:2], p.States[0].ProofRefs[3:]...)
			case "terminated_missing":
				p.States[0].ProofRefs = append(p.States[0].ProofRefs[:4], p.States[0].ProofRefs[5:]...)
			case "file_missing":
				p.States[0].ProofRefs = append(p.States[0].ProofRefs[:5], p.States[0].ProofRefs[6:]...)
			case "env_missing":
				p.States[0].ProofRefs = p.States[0].ProofRefs[:6]
			case "source_FILE":
				p.States[0].SourceType = "FILE"
			case "chronology":
				p.Proofs[1].EventUTC = p.Proofs[0].EventUTC
				r.snapshot.ProviderBindings[1].EventUTC = p.Proofs[1].EventUTC
			case "swap":
				a.SwapAssessed = false
			case "persisted":
				a.NativePolicyPersisted = true
			case "relationship":
				a.SubjectRelationship = "OTHER"
			case "receipt":
				a.KeyCreatedReceiptSHA256 = strings.Repeat("0", 64)
			case "incident":
				a.IncidentSHA256 = strings.Repeat("0", 64)
			}
			if _, c := checkProvider(p, r.snapshot, "GO_BOUNDARY"); c != contract.EProvenance {
				t.Fatal(c)
			}
		})
	}
	t.Run("pending_replacement_authenticates_present", func(t *testing.T) {
		p, r := replacementTest(t)
		r.snapshot.ReplacementAuthority = nil
		state, c := checkProvider(p, r.snapshot, "INCIDENT")
		if c != "" || state != "NOT_APPLICABLE" {
			t.Fatal(state, c)
		}
		r.snapshot.ProviderBindings[0].Event = "OR_INACTIVE"
		if _, c = checkProvider(p, r.snapshot, "INCIDENT"); c != contract.EProvenance {
			t.Fatal("unauthenticated pending replacement")
		}
	})
}

func TestProviderFacts(t *testing.T) {
	for _, field := range []string{"receipt_sha256", "provider", "event", "event_utc", "authenticator", "read_scope", "incident_sha256", "process_ref"} {
		t.Run(field, func(t *testing.T) {
			p, r := providerTest(t)
			a := &r.snapshot.ProviderBindings[0]
			switch field {
			case "receipt_sha256":
				a.ReceiptSHA256 = strings.Repeat("0", 64)
			case "provider":
				a.Provider = "OPENROUTER"
			case "event":
				a.Event = "NO_PROCESS_ENV_READ"
			case "event_utc":
				a.EventUTC = "2020-01-01T00:00:00Z"
			case "authenticator":
				a.Authenticator = "AUTH_PROCESS_SUPERVISOR_V2"
			case "read_scope":
				a.ReadScope = "PROCESS_TREE_METADATA_ONLY"
			case "incident_sha256":
				a.IncidentSHA256 = strings.Repeat("0", 64)
			case "process_ref":
				a.ProcessRef = stringPtr(strings.Repeat("0", 32))
			}
			if _, c := checkProvider(p, r.snapshot, "GO_BOUNDARY"); c != contract.EProvenance {
				t.Fatal(field, c)
			}
		})
	}
	t.Run("referential_integrity", func(t *testing.T) {
		p, r := providerTest(t)
		p.States[0].ProofRefs = []string{strings.Repeat("0", 64)}
		if _, c := checkProvider(p, r.snapshot, "INCIDENT"); c != contract.EProvenance {
			t.Fatal(c)
		}
	})
	t.Run("four_states", func(t *testing.T) {
		for _, state := range []string{"PROVIDER_CREDENTIAL_PROVENANCE_INCONCLUSIVE", "PROVIDER_CREDENTIAL_ROTATION_REQUIRED"} {
			p, r := providerTest(t)
			p.States[0].State = state
			p.States[0].EvidenceScope = "GO_FILE_ENV_PROCESS"
			got, c := checkProvider(p, r.snapshot, "INCIDENT")
			if c != "" || got != "NOT_APPLICABLE" {
				t.Fatal(state, c, got)
			}
		}
	})
}
