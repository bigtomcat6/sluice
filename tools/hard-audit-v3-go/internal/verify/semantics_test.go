package verify

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"hard-audit-v3-go/internal/contract"
	"hard-audit-v3-go/internal/testfixture"
	"reflect"
	"sync"
	"testing"
)

func trusted(t *testing.T, c testfixture.Case) Registry {
	t.Helper()
	r, code := NewRegistry(c.Registry, sha256.Sum256(c.Registry), observed(t, c))
	if code != "" {
		t.Fatal(code)
	}
	return r
}
func projectionJSON(t *testing.T, p Projection) []byte {
	t.Helper()
	checks := map[string]string{}
	for _, c := range p.Checks {
		checks[c.Check] = c.Result
	}
	codes := []contract.Code{}
	codes = append(codes, p.ErrorCodes...)
	var manifest any
	if p.ManifestSHA256 != nil {
		manifest = hex.EncodeToString(p.ManifestSHA256[:])
	}
	raw, err := json.Marshal(map[string]any{"checks": checks, "error_codes": codes, "manifest_state": p.ManifestState, "manifest_sha256": manifest, "input_digest": hex.EncodeToString(p.InputDigest[:])})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}
func TestFullProfiles(t *testing.T) {
	for i, c := range []testfixture.Case{testfixture.Synthetic(), testfixture.Incident(), testfixture.GoBoundary(1), testfixture.GoBoundary(2), testfixture.GoBoundary(3)} {
		t.Run([]string{"synthetic", "incident", "go1", "go2", "go3"}[i], func(t *testing.T) {
			r := VerifyBundle(c.Bundle, trusted(t, c))
			if r.Result != "PASS" || r.ExitCode != 0 || len(r.ErrorCodes) != 0 {
				t.Fatalf("%s %v", r.Result, r.ErrorCodes)
			}
			if got := projectionJSON(t, Project(r)); !bytes.Equal(got, c.ExpectedProjection) {
				t.Fatalf("projection\ngot %s\nwant %s", got, c.ExpectedProjection)
			}
			for n, check := range r.Checks {
				want := "NOT_APPLICABLE"
				if i >= 2 || n < 4 || i == 1 && n == 5 {
					want = "PASS"
				}
				if check.Result != want {
					t.Fatal(check)
				}
			}
		})
	}
	t.Run("zero_registry", func(t *testing.T) {
		r := VerifyBundle(testfixture.Synthetic().Bundle, Registry{})
		if r.Result != "REJECT" || r.RegistrySHA256 != nil || r.ManifestState != "MISSING" || !reflect.DeepEqual(r.ErrorCodes, []contract.Code{contract.ESchema}) {
			t.Fatal(r)
		}
	})
}

// Repack changes only submitted bytes and artifact pins. All proof authorities
// remain frozen unless a test explicitly supplies a different external fact.
func repack(t *testing.T, c testfixture.Case, name string, path []string, value contract.Value) testfixture.Case {
	t.Helper()
	env := registryValue(t, c.Bundle)
	o, _ := env.Object()
	mm, _ := o["members"].Array()
	b, code := contract.ParseBundle(c.Bundle)
	if code != "" {
		t.Fatal(code)
	}
	for i := range b.Members {
		if b.Members[i].LogicalName != name {
			continue
		}
		v := registryValue(t, b.Members[i].Data)
		b.Members[i].Data = registryBytes(t, registrySet(v, path, value))
	}
	manifest, _ := b.Manifest.Object()
	ff, _ := manifest["files"].Array()
	total := uint64(0)
	for i, f := range ff {
		entry, _ := f.Object()
		n, _ := entry["logical_name"].String()
		for _, m := range b.Members {
			if m.LogicalName == n {
				h := sha256.Sum256(m.Data)
				entry["sha256"] = contract.StringValue(hex.EncodeToString(h[:]))
				entry["byte_size"] = contract.UintValue(uint64(len(m.Data)))
				total += uint64(len(m.Data))
			}
		}
		ff[i] = contract.ObjectValue(entry)
	}
	manifest["files"] = contract.ArrayValue(ff)
	manifest["total_bytes"] = contract.UintValue(total)
	b.Manifest = contract.ObjectValue(manifest)
	// Encoder checks byte bindings, not document schemas.
	c.Bundle, code = contract.EncodeBundle(b)
	if code != "" {
		t.Fatal(code)
	}
	_ = mm
	v := registryValue(t, c.Registry)
	h := contract.ManifestDigest(b.Manifest)
	v = registrySet(v, []string{"manifest_sha256"}, contract.StringValue(hex.EncodeToString(h[:])))
	h = contract.InputDigest(c.Bundle)
	v = registrySet(v, []string{"input_sha256"}, contract.StringValue(hex.EncodeToString(h[:])))
	c.Registry = registryBytes(t, v)
	return c
}
func hasCode(r Report, code contract.Code) bool {
	for _, c := range r.ErrorCodes {
		if c == code {
			return true
		}
	}
	return false
}
func decodeTest(t *testing.T, raw []byte, out any) {
	t.Helper()
	if err := json.Unmarshal(raw, out); err != nil {
		t.Fatal(err)
	}
}
func goTest(t *testing.T, c testfixture.Case) (contract.GoBoundary, Registry) {
	t.Helper()
	b, code := contract.ParseBundle(c.Bundle)
	if code != "" {
		t.Fatal(code)
	}
	var g contract.GoBoundary
	for _, m := range b.Members {
		if m.LogicalName == "go-boundary.json" {
			decodeTest(t, m.Data, &g)
		}
	}
	return g, trusted(t, c)
}
func receiptGo(r *Registry, g contract.GoBoundary) {
	r.snapshot.RequestReceipts = nil
	for _, q := range g.Requests {
		r.snapshot.RequestReceipts = append(r.snapshot.RequestReceipts, contract.RequestReceipt{Run: g.Run, RequestFacts: q.RequestFacts})
	}
}

func TestSemanticReport(t *testing.T) {
	c := testfixture.GoBoundary(1)
	base := VerifyBundle(c.Bundle, trusted(t, c))
	for _, raw := range [][]byte{c.Bundle, append(append([]byte(nil), c.Bundle...), '\n')} {
		matched := VerifyBundle(raw, trusted(t, c))
		for _, o := range []Observation{{}, {GoVersion: "go9.8.7", PlatformOS: "linux", PlatformArch: "amd64"}, {GoVersion: "RAW_PRIVATE_VALUE", PlatformOS: "path", VerifierSourceSHA256: "bad"}} {
			r, code := NewRegistry(c.Registry, sha256.Sum256(c.Registry), o)
			if code != contract.EVerifierIdentity {
				t.Fatal(code)
			}
			got := VerifyBundle(raw, r)
			if !reflect.DeepEqual(Project(got), Project(matched)) || got.RegistrySHA256 == nil || got.ExitCode != 2 || !hasCode(got, contract.EVerifierIdentity) {
				t.Fatal("identity discarded semantics")
			}
			encoded, code := EncodeReport(got)
			if code != "" || bytes.Contains(encoded, []byte("RAW_PRIVATE_VALUE")) || bytes.Contains(encoded, []byte("path")) {
				t.Fatal("reflected invalid observation", code)
			}
		}
	}
	raw, code := EncodeReport(base)
	if code != "" || len(raw) > 65536 || bytes.HasSuffix(raw, []byte("\n")) {
		t.Fatal(code)
	}
	var body map[string]json.RawMessage
	json.Unmarshal(raw, &body)
	keys := []string{"schema_id", "verifier_source_sha256", "script_sha256", "verifier_executable_sha256", "interpreter_sha256", "dependencies_manifest_sha256", "toolchain_manifest_sha256", "build_input_sha256", "registry_sha256", "verifier_version", "execution_kind", "runtime_version", "platform_os", "platform_arch", "identity_origin", "identity_state", "admission_scope", "manifest_sha256", "manifest_state", "input_digest", "report_sha256", "exit_code", "result", "checks", "error_codes"}
	if len(body) != len(keys) {
		t.Fatal("report key count", len(body))
	}
	for _, k := range keys {
		if _, ok := body[k]; !ok {
			t.Fatal(k)
		}
	}
	if string(body["script_sha256"]) != "null" || string(body["interpreter_sha256"]) != "null" {
		t.Fatal("fake script identity")
	}
	delete(body, "report_sha256")
	pre, _ := json.Marshal(body)
	h := sha256.Sum256(append([]byte("HARD_AUDIT_VERIFIER_REPORT_V2\x00"), pre...))
	if base.ReportSHA256 != h {
		t.Fatal("report domain/body")
	}
	p := Project(base)
	p.ErrorCodes = append(p.ErrorCodes, contract.EUnknown)
	*p.ManifestSHA256 = contract.Digest{}
	if bytes.Equal(projectionJSON(t, p), projectionJSON(t, Project(base))) {
		t.Fatal("projection borrowed report")
	}
}

func TestExternalAnchors(t *testing.T) {
	c := testfixture.GoBoundary(1)
	for _, key := range []string{"manifest_sha256", "input_sha256"} {
		t.Run("wrong_"+key, func(t *testing.T) {
			m := c
			m.Registry = registryBytes(t, registrySet(registryValue(t, c.Registry), []string{key}, contract.StringValue(hex.EncodeToString(make([]byte, 32)))))
			r := VerifyBundle(m.Bundle, trusted(t, m))
			if r.Checks[3].Result != "REJECT" || !reflect.DeepEqual(r.ErrorCodes, []contract.Code{contract.EDigest}) || r.ManifestState != "VALID" || r.InputDigest != contract.InputDigest(m.Bundle) {
				t.Fatal("present wrong pin", r.Checks, r.ErrorCodes)
			}
		})
	}
	for key, code := range map[string]contract.Code{"manifest_sha256": contract.EDigest, "input_sha256": contract.EDigest, "signature_binding": contract.ESignature, "signer_provenance": contract.ESignature, "incident_approval": contract.EReviewPending, "incident_sha256": contract.EReviewPending, "clock_authority": contract.ETimePrecision, "ledger_history_anchor": contract.EProvenance, "ledger_predecessor": contract.EProvenance, "ledger_nine_index_sha256": contract.EProvenance} {
		t.Run("missing_"+key, func(t *testing.T) {
			m := c
			m.Registry = registryBytes(t, registrySet(registryValue(t, c.Registry), []string{key}, contract.NullValue()))
			r := VerifyBundle(m.Bundle, trusted(t, m))
			if !hasCode(r, code) {
				t.Fatal(r.ErrorCodes)
			}
		})
	}
	for _, key := range []string{"request_receipts", "legacy_anchors", "provider_bindings", "ledger_phase_records"} {
		t.Run("missing_"+key, func(t *testing.T) {
			m := c
			m.Registry = registryBytes(t, registrySet(registryValue(t, c.Registry), []string{key}, contract.ArrayValue(nil)))
			if !hasCode(VerifyBundle(m.Bundle, trusted(t, m)), contract.EProvenance) {
				t.Fatal(key)
			}
		})
	}
	for _, verdict := range []string{"FAIL", "INCONCLUSIVE", "REQUEST_CHANGES"} {
		t.Run("human_"+verdict, func(t *testing.T) {
			m := c
			m.Registry = registryBytes(t, registrySet(registryValue(t, c.Registry), []string{"incident_approval", "human_receipt", "verdict"}, contract.StringValue(verdict)))
			if !hasCode(VerifyBundle(m.Bundle, trusted(t, m)), contract.EReviewPending) {
				t.Fatal(verdict)
			}
		})
	}
	for _, key := range []string{"critical", "important"} {
		t.Run("human_"+key, func(t *testing.T) {
			m := c
			m.Registry = registryBytes(t, registrySet(registryValue(t, c.Registry), []string{"incident_approval", "human_receipt", key}, contract.UintValue(1)))
			if !hasCode(VerifyBundle(m.Bundle, trusted(t, m)), contract.EReviewPending) {
				t.Fatal(key)
			}
		})
	}
	t.Run("human_findings", func(t *testing.T) {
		m := c
		m.Registry = registryBytes(t, registrySet(registryValue(t, c.Registry), []string{"incident_approval", "human_receipt", "findings"}, contract.ArrayValue([]contract.Value{contract.StringValue("E_SCHEMA")})))
		if !hasCode(VerifyBundle(m.Bundle, trusted(t, m)), contract.EReviewPending) {
			t.Fatal("findings")
		}
	})
	t.Run("human_scope", func(t *testing.T) {
		m := c
		m.Registry = registryBytes(t, registrySet(registryValue(t, c.Registry), []string{"incident_approval", "human_receipt", "approval_scope"}, contract.StringValue("TOOL_SOURCE")))
		if !hasCode(VerifyBundle(m.Bundle, trusted(t, m)), contract.EReviewPending) {
			t.Fatal("scope")
		}
	})
	t.Run("human_input", func(t *testing.T) {
		m := c
		m.Registry = registryBytes(t, registrySet(registryValue(t, c.Registry), []string{"incident_approval", "human_receipt", "input_sha256"}, contract.StringValue(hex.EncodeToString(make([]byte, 32)))))
		if !hasCode(VerifyBundle(m.Bundle, trusted(t, m)), contract.EProvenance) {
			t.Fatal("input")
		}
	})
	t.Run("gate_state", func(t *testing.T) {
		m := c
		m.Registry = registryBytes(t, registrySet(registryValue(t, c.Registry), []string{"incident_approval", "gate_records", "#", "state"}, contract.StringValue("REJECT")))
		if !hasCode(VerifyBundle(m.Bundle, trusted(t, m)), contract.EProvenance) {
			t.Fatal("gate")
		}
	})
	t.Run("inventory_exact_set", func(t *testing.T) {
		r := trusted(t, c)
		r.snapshot.IncidentApproval.InventoryRecords = append(r.snapshot.IncidentApproval.InventoryRecords, contract.InventoryApproval{InventoryRef: hex.EncodeToString(make([]byte, 32)), Purpose: "INCIDENT_CONTAINMENT_INVENTORY", AuditID: r.snapshot.IncidentApproval.InventoryRecords[0].AuditID, IncidentAnchor: r.snapshot.IncidentApproval.InventoryRecords[0].IncidentAnchor})
		if !hasCode(VerifyBundle(c.Bundle, r), contract.EProvenance) {
			t.Fatal("inventory surplus")
		}
	})
	for _, name := range []string{"candidate-identity.json", "historical-index.json", "source-clock-provenance.json", "provider-provenance.json", "incident-closure.json"} {
		t.Run("incident_context_"+name, func(t *testing.T) {
			key := "candidate"
			value := "ff"
			if name == "provider-provenance.json" || name == "incident-closure.json" {
				key = "audit_id"
				value = "AUDIT-" + hex.EncodeToString(make([]byte, 16))
			} else {
				value = hex.EncodeToString(make([]byte, 20))
			}
			m := repack(t, testfixture.Incident(), name, []string{key}, contract.StringValue(value))
			if !hasCode(VerifyBundle(m.Bundle, trusted(t, m)), contract.EProvenance) {
				t.Fatal(name)
			}
		})
	}
	for _, key := range []string{"blob_sha256", "line_start", "line_end"} {
		t.Run("source_"+key, func(t *testing.T) {
			r := trusted(t, c)
			p := &r.snapshot.ClockAuthority.SourceClock.Proofs[0]
			switch key {
			case "blob_sha256":
				p.BlobSHA256 = hex.EncodeToString(make([]byte, 32))
			case "line_start":
				p.LineStart++
			case "line_end":
				p.LineEnd++
			}
			if !hasCode(VerifyBundle(c.Bundle, r), contract.EProvenance) {
				t.Fatal(key)
			}
		})
	}
	// Every RUN field is checked at the actual boundary consumer, independently
	// of whether the closed wire admits the changed vocabulary (case_id does not).
	for _, key := range []string{"audit_id", "authorization_ref", "candidate", "package_sha256", "run_id", "recorded_at_utc", "case_id"} {
		t.Run("receipt_RUN_"+key, func(t *testing.T) {
			r := trusted(t, c)
			for i := range r.snapshot.RequestReceipts {
				p := &r.snapshot.RequestReceipts[i].Run
				switch key {
				case "audit_id":
					p.AuditID = "AUDIT-" + hex.EncodeToString(make([]byte, 16))
				case "authorization_ref":
					p.AuthorizationRef = "SYNTHETIC_AUTH_V2"
				case "candidate":
					p.Candidate = hex.EncodeToString(make([]byte, 20))
				case "package_sha256":
					p.PackageSHA256 = hex.EncodeToString(make([]byte, 32))
				case "run_id":
					p.RunID = hex.EncodeToString(make([]byte, 16))
				case "recorded_at_utc":
					p.RecordedAtUTC = "2020-01-01T00:00:00Z"
				case "case_id":
					p.CaseID = "RELABELLED_CASE"
				}
			}
			if !hasCode(VerifyBundle(c.Bundle, r), contract.EProvenance) {
				t.Fatal(key)
			}
		})
	}
	for _, name := range []string{"go-boundary.json", "provider-provenance.json", "historical-index.json", "signatures.json"} {
		t.Run("malformed_"+name, func(t *testing.T) {
			m := repack(t, c, name, nil, contract.ArrayValue([]contract.Value{contract.UintValue(1)}))
			r := VerifyBundle(m.Bundle, trusted(t, m))
			if !reflect.DeepEqual(r.ErrorCodes, []contract.Code{contract.ESchema}) || r.Checks[2].Result != "REJECT" || r.Checks[4].Result != "NOT_APPLICABLE" {
				t.Fatal(r.ErrorCodes, r.Checks)
			}
		})
	}
}

func TestLedgerContinuity(t *testing.T) {
	for attempt := uint8(1); attempt <= 3; attempt++ {
		c := testfixture.GoBoundary(attempt)
		t.Run(string(rune('0'+attempt)), func(t *testing.T) {
			r := VerifyBundle(c.Bundle, trusted(t, c))
			if len(r.ErrorCodes) != 0 {
				t.Fatal(r.ErrorCodes)
			}
		})
		for _, key := range []string{"predecessor_digest", "history_digest", "prefix_counts", "phase_prefix", "free_chain", "suffix_count", "suffix_context", "known_zero", "latest_payload", "nine_index"} {
			t.Run(string(rune('0'+attempt))+"_"+key, func(t *testing.T) {
				r := trusted(t, c)
				s := &r.snapshot
				switch key {
				case "predecessor_digest":
					s.LedgerPredecessor.LedgerSHA256 = hex.EncodeToString(make([]byte, 32))
				case "history_digest":
					s.LedgerHistoryAnchor.LedgerSHA256 = hex.EncodeToString(make([]byte, 32))
				case "prefix_counts":
					s.LedgerPredecessor.PairPostCounts = append(s.LedgerPredecessor.PairPostCounts, 1)
				case "phase_prefix":
					s.LedgerHistoryAnchor.PhaseChain = []string{hex.EncodeToString(make([]byte, 32))}
				case "free_chain":
					s.LedgerPhaseRecords = nil
				case "suffix_count":
					s.LedgerPhaseRecords[0].NewGo++
				case "suffix_context":
					s.LedgerPhaseRecords[0].AuditID = "AUDIT-" + hex.EncodeToString(make([]byte, 16))
				case "known_zero":
					s.LedgerPredecessor.KnownCount++
				case "latest_payload":
					c = repack(t, c, "cumulative-ledger.json", []string{"latest_pair_payload_sha256"}, contract.StringValue(hex.EncodeToString(make([]byte, 32))))
					r = trusted(t, c)
				case "nine_index":
					s.LedgerNineIndexSHA256 = stringPtr(hex.EncodeToString(make([]byte, 32)))
				}
				if !hasCode(VerifyBundle(c.Bundle, r), contract.EProvenance) {
					t.Fatal(key)
				}
			})
		}
	}
	t.Run("immutable_history", func(t *testing.T) {
		a, b := testfixture.GoBoundary(2), testfixture.GoBoundary(3)
		ba, _ := contract.ParseBundle(a.Bundle)
		bb, _ := contract.ParseBundle(b.Bundle)
		var ha, hb []byte
		for _, m := range ba.Members {
			if m.LogicalName == "historical-index.json" {
				ha = m.Data
			}
		}
		for _, m := range bb.Members {
			if m.LogicalName == "historical-index.json" {
				hb = m.Data
			}
		}
		ra, rb := trusted(t, a), trusted(t, b)
		if !bytes.Equal(ha, hb) || ra.snapshot.LedgerHistoryAnchor.LedgerSHA256 != rb.snapshot.LedgerHistoryAnchor.LedgerSHA256 || ra.snapshot.LedgerPredecessor.LedgerSHA256 == rb.snapshot.LedgerPredecessor.LedgerSHA256 || ra.snapshot.LedgerHistoryAnchor.LedgerSHA256 == ra.snapshot.LedgerPredecessor.LedgerSHA256 {
			t.Fatal("baseline conflated")
		}
	})
}

func TestReportClosed(t *testing.T) {
	c := testfixture.Synthetic()
	good := VerifyBundle(c.Bundle, trusted(t, c))
	for _, name := range []string{"free_result", "free_error", "free_check", "script", "runtime", "OS", "order", "exit"} {
		t.Run(name, func(t *testing.T) {
			p := good
			p.ErrorCodes = append([]contract.Code{}, p.ErrorCodes...)
			switch name {
			case "free_result":
				p.Result = "PRIVATE_VALUE"
			case "free_error":
				p.ErrorCodes = []contract.Code{"PRIVATE_VALUE"}
			case "free_check":
				p.Checks[0].Result = "PRIVATE_VALUE"
			case "script":
				d := contract.Digest{}
				p.ScriptSHA256 = &d
			case "runtime":
				p.RuntimeVersion = stringPtr("PRIVATE_VALUE")
			case "OS":
				p.PlatformOS = stringPtr("PRIVATE_VALUE")
			case "order":
				p.Checks[0], p.Checks[1] = p.Checks[1], p.Checks[0]
			case "exit":
				p.ExitCode = 3
			}
			if raw, c := EncodeReport(p); c != contract.ESchema || raw != nil {
				t.Fatal("open report", name, c)
			}
		})
	}
}
func TestConcurrentVerify(t *testing.T) {
	c := testfixture.GoBoundary(3)
	r := trusted(t, c)
	want, code := EncodeReport(VerifyBundle(c.Bundle, r))
	if code != "" {
		t.Fatal(code)
	}
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 10; j++ {
				p := VerifyBundle(append([]byte(nil), c.Bundle...), r)
				got, code := EncodeReport(p)
				if code != "" || !bytes.Equal(got, want) {
					t.Error("nondeterministic/shared report")
				}
				if p.ManifestSHA256 != nil {
					*p.ManifestSHA256 = contract.Digest{}
				}
				p.ErrorCodes = append(p.ErrorCodes, contract.EUnknown)
			}
		}()
	}
	wg.Wait()
}
func TestPanicFixedCode(t *testing.T) {
	c := testfixture.GoBoundary(1)
	r := trusted(t, c)
	// Exercise the exact deferred recovery primitive with a deliberate panic;
	// production has no callback/global injection seam to trigger it.
	p := baseReport(c.Bundle, r)
	func() { defer recoverReport(&p, r); panic("PRIVATE_PANIC_PAYLOAD") }()
	raw, code := EncodeReport(p)
	if code != "" || p.Result != "ENGINE_ERROR" || p.ExitCode != 3 || !hasCode(p, contract.EEngineError) || bytes.Contains(raw, []byte("PRIVATE_PANIC_PAYLOAD")) {
		t.Fatal(code, p.Result)
	}
}

func TestBundleProperties(t *testing.T) {
	for i, c := range []testfixture.Case{testfixture.Synthetic(), testfixture.Incident(), testfixture.GoBoundary(1), testfixture.GoBoundary(2), testfixture.GoBoundary(3)} {
		t.Run(string(rune('0'+i)), func(t *testing.T) {
			r := trusted(t, c)
			for n := 0; n < 128; n++ {
				raw := append([]byte(nil), c.Bundle...)
				index := (n * 7919) % len(raw)
				raw[index] ^= byte(n%255 + 1)
				p := VerifyBundle(raw, r)
				if p.Result != "REJECT" {
					t.Fatal("mutation passed or panicked", n, p.ErrorCodes)
				}
				encoded, code := EncodeReport(p)
				if code != "" {
					t.Fatal(code)
				}
				again, code := EncodeReport(VerifyBundle(raw, r))
				if code != "" || !bytes.Equal(encoded, again) {
					t.Fatal("non-deterministic mutation")
				}
				absent, _ := NewRegistry(c.Registry, sha256.Sum256(c.Registry), Observation{})
				if !reflect.DeepEqual(Project(p), Project(VerifyBundle(raw, absent))) {
					t.Fatal("mutation projection depends on identity")
				}
			}
		})
	}
	t.Run("full_oversize_digest", func(t *testing.T) {
		raw := bytes.Repeat([]byte("x"), contract.WireMax+5000)
		c := testfixture.Synthetic()
		r := VerifyBundle(raw, trusted(t, c))
		want := sha256.Sum256(append([]byte("HARD_AUDIT_REJECTED_INPUT_V2\x00"), raw...))
		if !hasCode(r, contract.EBounds) || r.InputDigest != want || r.ManifestSHA256 != nil || r.ManifestState != "INVALID" {
			t.Fatal("prefix disguised as complete digest")
		}
	})
}

func TestVerifierBoundsNotCallerPresets(t *testing.T) {
	c := testfixture.Synthetic()
	r := trusted(t, c)
	want, _ := EncodeReport(VerifyBundle(c.Bundle, r))
	wire, manifest, document, report := contract.WireLimits, contract.ManifestLimits, contract.DocumentLimits, contract.ReportLimits
	defer func() {
		contract.WireLimits = wire
		contract.ManifestLimits = manifest
		contract.DocumentLimits = document
		contract.ReportLimits = report
	}()
	contract.WireLimits = contract.Limits{Bytes: 1, Depth: 1, StringBytes: 1}
	contract.ManifestLimits = contract.WireLimits
	contract.DocumentLimits = contract.WireLimits
	contract.ReportLimits = contract.WireLimits
	got, code := EncodeReport(VerifyBundle(c.Bundle, r))
	if code != "" || !bytes.Equal(got, want) {
		t.Fatal("caller changed verifier bounds/report", code)
	}
	contract.WireLimits = contract.Limits{Bytes: contract.WireMax + 10000, Depth: 32, StringBytes: contract.BodyMax}
	p := VerifyBundle(bytes.Repeat([]byte("x"), contract.WireMax+5000), r)
	if !hasCode(p, contract.EBounds) {
		t.Fatal("caller enlarged wire bound", p.ErrorCodes)
	}
}

func TestParseableManifestStage(t *testing.T) {
	c := testfixture.Synthetic()
	v := registryValue(t, c.Bundle)
	v = patchValue(t, v, []string{"manifest", "files", "0", "logical_name"}, contract.StringValue(""))
	v = patchValue(t, v, []string{"members", "0", "logical_name"}, contract.StringValue(""))
	raw := registryBytes(t, v)
	p := VerifyBundle(raw, trusted(t, c))
	if p.ManifestState != "VALID" || p.ManifestSHA256 == nil || p.InputDigest != contract.InputDigest(raw) || p.Checks[0].Result != "PASS" || p.Checks[1].Result != "PASS" || p.Checks[2].Result != "REJECT" || !reflect.DeepEqual(p.ErrorCodes, []contract.Code{contract.ESchema}) {
		t.Fatal("schema-invalid manifest lost parse state", p.ManifestState, p.ErrorCodes)
	}
}
