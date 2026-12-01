package verify

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"hard-audit-v3-go/internal/contract"
	"hard-audit-v3-go/internal/testfixture"
	"strings"
	"testing"
)

// Every edited document is still canonical and fully schema-valid. Re-signing
// uses only RFC8032 TEST3's published seed, not a generated or operational key.
func resignTest(t *testing.T, c testfixture.Case) testfixture.Case {
	t.Helper()
	b, code := contract.ParseBundle(c.Bundle)
	if code != "" {
		t.Fatal(code)
	}
	var goDoc contract.GoBoundary
	var sig contract.Ed25519Signatures
	for _, m := range b.Members {
		switch m.LogicalName {
		case "go-boundary.json":
			decodeTest(t, m.Data, &goDoc)
		case "signatures.json":
			decodeTest(t, m.Data, &sig)
		}
	}
	for _, name := range []string{"cumulative-ledger.json", "go-boundary.json"} {
		for _, m := range b.Members {
			if m.LogicalName == name {
				for i := range sig.Proofs {
					if sig.Proofs[i].PayloadName == name {
						sig.Proofs[i].PayloadSHA256 = digestString(sha256.Sum256(m.Data))
						sig.Proofs[i].Signature = base64.StdEncoding.EncodeToString(ed25519.Sign(ed25519.NewKeyFromSeed(unhex(vectors[2].seed)), append([]byte("T18_GO_SIGNED_PAYLOAD_V2\x00"), m.Data...)))
					}
				}
			}
		}
	}
	raw, err := json.Marshal(sig)
	if err != nil {
		t.Fatal(err)
	}
	var v any
	decodeTest(t, raw, &v)
	raw, err = json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	c = repack(t, c, "signatures.json", nil, registryValue(t, raw))
	return c
}

func TestFullRunReplay(t *testing.T) {
	for key, value := range map[string]string{"audit_id": "AUDIT-" + strings.Repeat("98", 16), "authorization_ref": "SYNTHETIC_AUTH_V2", "candidate": strings.Repeat("97", 20), "package_sha256": strings.Repeat("96", 32), "run_id": strings.Repeat("99", 16), "recorded_at_utc": "2020-01-01T00:00:00Z"} {
		t.Run(key, func(t *testing.T) {
			c := testfixture.GoBoundary(1)
			original := trusted(t, c)
			// Mutate the full submitted context, not just an external receipt.
			for _, name := range []string{"go-boundary.json", "cumulative-ledger.json"} {
				c = repack(t, c, name, []string{key}, contract.StringValue(value))
			}
			if key == "audit_id" || key == "candidate" || key == "package_sha256" || key == "run_id" {
				c = repack(t, c, "signatures.json", []string{key}, contract.StringValue(value))
				c = repack(t, c, "signatures.json", []string{"proofs", "#", key}, contract.StringValue(value))
				c = repack(t, c, "signatures.json", []string{"proofs", "##", key}, contract.StringValue(value))
			}
			b, _ := contract.ParseBundle(c.Bundle)
			for _, m := range b.Members {
				if m.LogicalName == "go-boundary.json" {
					h := sha256.Sum256(m.Data)
					c = repack(t, c, "cumulative-ledger.json", []string{"latest_pair_payload_sha256"}, contract.StringValue(hex.EncodeToString(h[:])))
				}
			}
			c = resignTest(t, c)
			r := trusted(t, c)
			// Even if other independent authorities approve the relabelled
			// context, the old complete RUN/request receipts cannot be replayed.
			g, _ := goTest(t, c)
			r.snapshot.RequestReceipts = original.snapshot.RequestReceipts
			if code := checkComplete(g, r.snapshot); code != contract.EProvenance {
				t.Fatal("RUN replay", code)
			}
			if !hasCode(VerifyBundle(c.Bundle, r), contract.EProvenance) {
				t.Fatal("full-profile RUN replay accepted")
			}
		})
	}
}

func TestSignatureSubmissions(t *testing.T) {
	c := testfixture.GoBoundary(1)
	for _, field := range []string{"signer_id", "created_utc", "public_key"} {
		t.Run("consistent_"+field, func(t *testing.T) {
			value := "audit-run-" + strings.Repeat("44", 16)
			if field == "created_utc" {
				value = "2026-10-06T00:00:00Z"
			}
			if field == "public_key" {
				value = base64.StdEncoding.EncodeToString(unhex(vectors[0].pub))
			}
			m := repack(t, c, "signatures.json", []string{field}, contract.StringValue(value))
			for _, p := range []string{"#", "##"} {
				m = repack(t, m, "signatures.json", []string{"proofs", p, field}, contract.StringValue(value))
			}
			if !hasCode(VerifyBundle(m.Bundle, trusted(t, m)), contract.ESignature) {
				t.Fatal(field)
			}
		})
	}
	t.Run("domain", func(t *testing.T) {
		b, _ := contract.ParseBundle(c.Bundle)
		for _, m := range b.Members {
			if m.LogicalName == "go-boundary.json" {
				key := ed25519.NewKeyFromSeed(unhex(vectors[2].seed))
				sig := base64.StdEncoding.EncodeToString(ed25519.Sign(key, m.Data))
				bad := repack(t, c, "signatures.json", []string{"proofs", "##", "signature"}, contract.StringValue(sig))
				if !hasCode(VerifyBundle(bad.Bundle, trusted(t, bad)), contract.ESignature) {
					t.Fatal("domain missing accepted")
				}
			}
		}
	})
	t.Run("signature_mutation", func(t *testing.T) {
		bad := repack(t, c, "signatures.json", []string{"proofs", "##", "signature"}, contract.StringValue(base64.StdEncoding.EncodeToString(make([]byte, 64))))
		if !hasCode(VerifyBundle(bad.Bundle, trusted(t, bad)), contract.ESignature) {
			t.Fatal("zero signature")
		}
	})
	t.Run("source_producer_custody", func(t *testing.T) {
		for _, key := range []string{"producer_source_sha256", "source_evidence_sha256", "production_receipt_sha256"} {
			raw := registryBytes(t, registrySet(registryValue(t, c.Registry), []string{"signer_provenance", key}, contract.StringValue(strings.Repeat("0", 64))))
			r, code := NewRegistry(raw, sha256.Sum256(c.Registry), observed(t, c))
			if code != contract.EDigest || r.valid {
				t.Fatal("changed producer custody", key, code)
			}
		}
	})
	t.Run("provenance_binding", func(t *testing.T) {
		r := trusted(t, c)
		r.snapshot.SignerProvenance.PublicBinding.CreatedUTC = "2026-10-06T00:00:00Z"
		if !hasCode(VerifyBundle(c.Bundle, r), contract.ESignature) {
			t.Fatal("source producer context")
		}
	})
	t.Run("noncanonical_base64", func(t *testing.T) {
		for _, field := range []string{"public_key", "signature"} {
			b, _ := contract.ParseBundle(c.Bundle)
			for _, m := range b.Members {
				if m.LogicalName == "signatures.json" {
					v := registryValue(t, m.Data)
					path := []string{field}
					value := valueString(v, field)
					if field == "signature" {
						p, _ := v.Get("proofs")
						a, _ := p.Array()
						value = valueString(a[0], field)
						path = []string{"proofs", "#", field}
					}
					bad := repack(t, c, "signatures.json", path, contract.StringValue(strings.TrimRight(value, "=")))
					if !hasCode(VerifyBundle(bad.Bundle, trusted(t, bad)), contract.ESchema) {
						t.Fatal("unpadded base64")
					}
				}
			}
		}
	})
}

func TestExactRequestFacts(t *testing.T) {
	c := testfixture.GoBoundary(1)
	g, r := goTest(t, c)
	raw, err := json.Marshal(r.snapshot.RequestReceipts[0])
	if err != nil {
		t.Fatal(err)
	}
	var base map[string]json.RawMessage
	decodeTest(t, raw, &base)
	for field, value := range base {
		if field == "case_id" {
			continue
		} // Exact closed vocabulary; covered directly in RUN test.
		t.Run(field, func(t *testing.T) {
			var m map[string]json.RawMessage
			decodeTest(t, raw, &m)
			var replacement []byte
			switch field {
			case "usage":
				replacement = []byte(`{"state":"COMPLETE","prompt_tokens":2,"completion_tokens":1,"total_tokens":3,"cache_tokens":0}`)
			case "cost":
				replacement = []byte(`{"state":"COMPLETE","observed":true,"cost_nano":1}`)
			case "quota":
				replacement = []byte(`{"state":"COMPLETE","observed":true,"quota_units":1,"units":"TOKEN_COUNTS"}`)
			case "router_interval", "dispatch_interval":
				replacement = []byte(`{"lower":"2020-01-01T00:00:00Z","upper":"2020-01-01T00:00:01Z"}`)
			case "missing_flags":
				replacement = []byte(`["CORE_EPOCH"]`)
			default:
				if bytesEqualJSON(value, []byte("null")) {
					replacement = []byte(`"E_UNKNOWN"`)
				} else if value[0] == '"' {
					replacement = []byte(`"different"`)
				} else if bytesEqualJSON(value, []byte("false")) {
					replacement = []byte("true")
				} else if bytesEqualJSON(value, []byte("true")) {
					replacement = []byte("false")
				} else {
					replacement = []byte("9")
				}
			}
			m[field] = replacement
			changed, err := json.Marshal(m)
			if err != nil {
				t.Fatal(err)
			}
			var receipt contract.RequestReceipt
			if json.Unmarshal(changed, &receipt) != nil {
				// A typed-incompatible scalar must fail constructor schema validation,
				// not disappear into a silently skipped dimension or Go zero value.
				v := registrySet(registryValue(t, c.Registry), []string{"request_receipts", "#", field}, registryValue(t, replacement))
				bad := registryBytes(t, v)
				rr, code := NewRegistry(bad, sha256.Sum256(bad), observed(t, c))
				if code != contract.ESchema || rr.valid {
					t.Fatal("typed fact was defaulted", field, code)
				}
				return
			}
			rr := r
			rr.snapshot.RequestReceipts = append([]contract.RequestReceipt(nil), r.snapshot.RequestReceipts...)
			rr.snapshot.RequestReceipts[0] = receipt
			if checkComplete(g, rr.snapshot) != contract.EProvenance {
				t.Fatal("unmatched request fact", field)
			}
		})
	}
}
func bytesEqualJSON(a, b []byte) bool { return string(a) == string(b) }

func TestLegacyTuples(t *testing.T) {
	c := testfixture.Incident()
	for _, field := range []string{"ordinal", "case", "target", "record", "original", "verification", "time", "candidate", "package"} {
		t.Run(field, func(t *testing.T) {
			r := trusted(t, c)
			p := &r.snapshot.LegacyAnchors[0]
			switch field {
			case "ordinal":
				p.Ordinal = 2
			case "case":
				p.Case = "GO_TOOL"
			case "target":
				p.Target = "OPENROUTER"
			case "record":
				p.RecordSHA256 = strings.Repeat("0", 64)
			case "original":
				p.OriginalSignatureReceiptSHA256 = strings.Repeat("0", 64)
			case "verification":
				p.VerificationReceiptSHA256 = strings.Repeat("0", 64)
			case "time":
				p.TimeUTC = "2020-01-01T00:00:00Z"
			case "candidate":
				p.Candidate = strings.Repeat("0", 40)
			case "package":
				p.PackageSHA256 = strings.Repeat("0", 64)
			}
			if !hasCode(VerifyBundle(c.Bundle, r), contract.EProvenance) {
				t.Fatal(field)
			}
		})
	}
}

func TestIncidentApprovals(t *testing.T) {
	c := testfixture.GoBoundary(1)
	t.Run("repeated_gate_hash", func(t *testing.T) {
		m := c
		for i := 1; i <= 8; i++ {
			m = repack(t, m, "incident-closure.json", []string{"gates", strings.Repeat("#", i), "proof"}, contract.StringValue(strings.Repeat("a", 64)))
		}
		if !hasCode(VerifyBundle(m.Bundle, trusted(t, m)), contract.EProvenance) {
			t.Fatal("eight gates accepted one hash")
		}
	})
	for _, key := range []string{"gate_purpose", "inventory_purpose", "gate_context", "inventory_context", "source_class"} {
		t.Run(key, func(t *testing.T) {
			r := trusted(t, c)
			switch key {
			case "gate_purpose":
				r.snapshot.IncidentApproval.GateRecords[0].Purpose = "OTHER"
			case "inventory_purpose":
				r.snapshot.IncidentApproval.InventoryRecords[0].Purpose = "OTHER"
			case "gate_context":
				r.snapshot.IncidentApproval.GateRecords[0].AuditID = "AUDIT-" + strings.Repeat("0", 32)
			case "inventory_context":
				r.snapshot.IncidentApproval.InventoryRecords[0].IncidentAnchor = strings.Repeat("0", 64)
			case "source_class":
				r.snapshot.ClockAuthority.SourceClock.Proofs[0].Class = "STORE_EPOCH_MILLISECONDS"
			}
			if !hasCode(VerifyBundle(c.Bundle, r), contract.EProvenance) {
				t.Fatal(key)
			}
		})
	}
}

func TestLedgerAuthorityAccounting(t *testing.T) {
	t.Run("predecessor_RUN", func(t *testing.T) {
		c := testfixture.GoBoundary(2)
		r := trusted(t, c)
		r.snapshot.LedgerPredecessor.RunID = strings.Repeat("99", 16)
		if !hasCode(VerifyBundle(c.Bundle, r), contract.EProvenance) {
			t.Fatal("wrong predecessor RUN")
		}
	})
	t.Run("observed_cost_reconciliation", func(t *testing.T) {
		c := testfixture.GoBoundary(1)
		c = repack(t, c, "cumulative-ledger.json", []string{"go_known_count"}, contract.UintValue(0))
		c = repack(t, c, "cumulative-ledger.json", []string{"go_unknown_count"}, contract.UintValue(7))
		c = repack(t, c, "cumulative-ledger.json", []string{"go_known_nano"}, contract.NullValue())
		c = repack(t, c, "cumulative-ledger.json", []string{"go_cost_state"}, contract.StringValue("NO_KNOWN_COST"))
		c = resignTest(t, c)
		if !hasCode(VerifyBundle(c.Bundle, trusted(t, c)), contract.EProvenance) {
			t.Fatal("observed zero incorrectly treated as missing")
		}
	})
	t.Run("old_unknowns_never_known_zero", func(t *testing.T) {
		c := testfixture.GoBoundary(2)
		r := trusted(t, c)
		r.snapshot.LedgerHistoryAnchor.KnownCount = 1
		v := uint64(0)
		r.snapshot.LedgerHistoryAnchor.KnownNano = &v
		if !hasCode(VerifyBundle(c.Bundle, r), contract.EProvenance) {
			t.Fatal("historical unknown promoted to known zero")
		}
	})
	t.Run("free_approved_phase", func(t *testing.T) {
		c := testfixture.GoBoundary(1)
		r := trusted(t, c)
		record := r.snapshot.LedgerPhaseRecords[0]
		record.RecordSHA256 = strings.Repeat("fe", 32)
		record.NewGo = 0
		record.Attempts = 0
		record.PairPostCounts = nil
		r.snapshot.LedgerPhaseRecords = append(r.snapshot.LedgerPhaseRecords, record)
		b, _ := contract.ParseBundle(c.Bundle)
		for _, m := range b.Members {
			if m.LogicalName == "cumulative-ledger.json" {
				v := registryValue(t, m.Data)
				a, _ := v.Get("phase_chain")
				chain, _ := a.Array()
				chain = append(chain, contract.StringValue(record.RecordSHA256))
				c = repack(t, c, "cumulative-ledger.json", []string{"phase_chain"}, contract.ArrayValue(chain))
			}
		}
		c = resignTest(t, c)
		updated := trusted(t, c)
		updated.snapshot.LedgerPhaseRecords = r.snapshot.LedgerPhaseRecords
		if !hasCode(VerifyBundle(c.Bundle, updated), contract.EProvenance) {
			t.Fatal("free phase")
		}
	})
}
