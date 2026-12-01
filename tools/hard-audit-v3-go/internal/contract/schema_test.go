package contract

import (
	"bytes"
	"encoding/json"
	"hard-audit-v3-go/internal/testfixture"
	"strings"
	"testing"
)

func schemaFixtures(t *testing.T) map[string]Value {
	t.Helper()
	docs := map[string]Value{}
	for _, c := range []testfixture.Case{testfixture.Synthetic(), testfixture.Incident(), testfixture.GoBoundary(1), testfixture.GoBoundary(2), testfixture.GoBoundary(3)} {
		b, code := ParseBundle(c.Bundle)
		if code != "" {
			t.Fatal(code)
		}
		docs["HAI_MANIFEST_V2"] = b.Manifest
		for _, m := range b.Members {
			v, code := ParseCJ2(m.Data, DocumentLimits)
			if code != "" {
				t.Fatal(code)
			}
			s, _ := role(m.LogicalName)
			docs[s] = v
		}
	}
	r, code := ParseCJ2(testfixture.GoBoundary(1).Registry, DocumentLimits)
	if code != "" {
		t.Fatal(code)
	}
	for key, id := range map[string]string{"replacement_authority": "HAI_PROVIDER_REPLACEMENT_AUTHORITY_V2", "ledger_predecessor": "HAI_LEDGER_PREDECESSOR_V2"} {
		docs[id] = r.o[key]
	}
	docs["HAI_LEDGER_PHASE_RECORD_V2"] = r.o["ledger_phase_records"].a[0]
	docs["HAI_SOURCE_CLOCK_AUTHORITY_V2"] = r.o["clock_authority"].o["source_clock"]
	ia := r.o["incident_approval"]
	docs["HAI_GATE_APPROVAL_V2"] = ia.o["gate_records"].a[0]
	docs["HAI_INVENTORY_APPROVAL_V2"] = ia.o["inventory_records"].a[0]
	docs["HAI_HUMAN_RECEIPT_V2"] = ia.o["human_receipt"]
	h := StringValue(strings.Repeat("a", 64))
	docs["HAI_PROVIDER_REPLACEMENT_AUTHORITY_V2"] = ObjectValue(map[string]Value{"audit_id": StringValue("AUDIT-" + strings.Repeat("a", 32)), "incident_utc": StringValue("2026-10-03T00:00:00Z"), "incident_sha256": h, "process_ref": StringValue(strings.Repeat("a", 32)), "old_auditor_tree_ref": StringValue(strings.Repeat("b", 32)), "key_revoked_receipt_sha256": h, "key_created_receipt_sha256": h, "subject_relationship": StringValue("SUCCESSOR_FRESH_PROCESS_OF_CREATED_KEY"), "persistence_assessment": StringValue("NO_FILE_CREDENTIAL_PERSISTENCE"), "swap_assessed": BoolValue(true), "native_policy_persisted": BoolValue(false)})
	checks := []Value{}
	for _, name := range []string{"CANONICAL_WIRE", "EXACT_MEMBERS", "SCHEMAS", "ARTIFACT_PINS", "NEW_GO_ED25519", "PRIOR_RECEIPTS", "PROVIDER_GO_GATE", "TIME_BOUNDARY"} {
		checks = append(checks, ObjectValue(map[string]Value{"check": StringValue(name), "result": StringValue("PASS")}))
	}
	docs["HAI_VERIFIER_REPORT_V2"] = ObjectValue(map[string]Value{"schema_id": StringValue("HAI_VERIFIER_REPORT_V2"), "verifier_source_sha256": h, "script_sha256": h, "verifier_executable_sha256": h, "interpreter_sha256": h, "dependencies_manifest_sha256": h, "verifier_version": StringValue("HAIV-2.0.0"), "execution_kind": StringValue("CPYTHON_SCRIPT"), "runtime_version": StringValue("cpython-3.14.3"), "platform_os": StringValue("darwin"), "platform_arch": StringValue("arm64"), "manifest_sha256": h, "manifest_state": StringValue("VALID"), "input_digest": h, "report_sha256": h, "exit_code": UintValue(0), "result": StringValue("PASS"), "checks": ArrayValue(checks), "error_codes": ArrayValue(nil)})
	return docs
}

// Each mutation changes the production admission predicate, not a mock or a
// re-encoding assertion. Walk every object, including every array element.
func closureMutations(t *testing.T, id string, root, node Value, path []string) {
	t.Helper()
	if node.tag == 6 {
		for k := range node.o {
			bad := node.clone()
			delete(bad.o, k)
			if ValidateDocument(id, replaceNode(root, path, bad)) != ESchema {
				t.Fatalf("%s missing %v/%s", id, path, k)
			}
		}
		for _, k := range []string{"extra", "notes", "note", "details", "detail", "description", "raw_message", "error_message", "message", "comment", "comments", "free_text", "freetext", "text", "reason"} {
			bad := node.clone()
			bad.o[k] = StringValue("x")
			if ValidateDocument(id, replaceNode(root, path, bad)) != ESchema {
				t.Fatalf("%s extra %v/%s", id, path, k)
			}
		}
		for k, v := range node.o {
			closureMutations(t, id, root, v, append(append([]string(nil), path...), k))
		}
	} else if node.tag == 5 {
		for i, v := range node.a {
			closureMutations(t, id, root, v, append(append([]string(nil), path...), strings.Repeat("#", i+1)))
		}
	} else {
		bad := ObjectValue(map[string]Value{})
		if ValidateDocument(id, replaceNode(root, path, bad)) != ESchema {
			t.Fatalf("%s scalar type %v", id, path)
		}
		var mutations []Value
		switch node.tag {
		case 1:
			mutations = []Value{UintValue(0), BoolValue(false)}
		case 2:
			mutations = []Value{UintValue(0)}
			if len(path) == 0 || path[len(path)-1] != "session_existed" {
				mutations = append(mutations, NullValue())
			}
		case 3:
			mutations = []Value{BoolValue(true), BoolValue(false), UintValue(MaxUint)}
		case 4:
			mutations = []Value{UintValue(0), StringValue("é"), StringValue(strings.Repeat("a", 349529))}
		}
		for _, x := range mutations {
			if ValidateDocument(id, replaceNode(root, path, x)) != ESchema {
				t.Fatalf("%s scalar range/ASCII/null/bool %v", id, path)
			}
		}
	}
}
func replaceNode(v Value, path []string, x Value) Value {
	if len(path) == 0 {
		return x.clone()
	}
	v = v.clone()
	if v.tag == 5 {
		i := len(path[0]) - 1
		v.a[i] = replaceNode(v.a[i], path[1:], x)
	} else {
		v.o[path[0]] = replaceNode(v.o[path[0]], path[1:], x)
	}
	return v
}

func TestSchemaClosure(t *testing.T) {
	docs := schemaFixtures(t)
	if len(docs) != 19 {
		t.Fatal("schema inventory", len(docs))
	}
	for id, v := range docs {
		t.Run(id, func(t *testing.T) {
			if c := ValidateDocument(id, v); c != "" {
				t.Fatal("positive", c)
			}
			closureMutations(t, id, v, v, nil)
		})
	}
	for _, c := range []testfixture.Case{testfixture.Synthetic(), testfixture.Incident(), testfixture.GoBoundary(1), testfixture.GoBoundary(2), testfixture.GoBoundary(3)} {
		b, code := ParseBundle(c.Bundle)
		if code != "" {
			t.Fatal(code)
		}
		if code = ValidateDocument("HAI_MANIFEST_V2", b.Manifest); code != "" {
			t.Fatal(code)
		}
		for _, m := range b.Members {
			v, _ := ParseCJ2(m.Data, DocumentLimits)
			id, _ := role(m.LogicalName)
			if code = ValidateDocument(id, v); code != "" {
				t.Fatalf("full fixture %s: %s", id, code)
			}
		}
	}
	t.Run("cross_fields", func(t *testing.T) {
		cases := []struct {
			id    string
			path  []string
			value Value
		}{
			{"HAI_MANIFEST_V2", []string{"total_files"}, UintValue(9)}, {"HAI_MANIFEST_V2", []string{"total_bytes"}, UintValue(99999)},
			{"HISTORICAL_INDEX_V2", []string{"entries", "#", "target"}, StringValue("OPENROUTER")}, {"HISTORICAL_INDEX_V2", []string{"entries", "####", "ordinal"}, UintValue(8)},
			{"SOURCE_CLOCK_PROVENANCE_V2", []string{"proofs", "#", "class"}, StringValue("STORE_EPOCH_MILLISECONDS")}, {"SOURCE_CLOCK_PROVENANCE_V2", []string{"proofs", "#", "line_start"}, UintValue(5)},
			{"INCIDENT_CLOSURE_V2", []string{"local_inventory_complete"}, BoolValue(false)},
			{"CUMULATIVE_LEDGER_V2", []string{"cumulative_go"}, UintValue(6)}, {"CUMULATIVE_LEDGER_V2", []string{"go_known_count"}, UintValue(1)}, {"CUMULATIVE_LEDGER_V2", []string{"attempts"}, UintValue(0)},
			{"ED25519_SIGNATURES_V2", []string{"proofs", "##", "candidate"}, StringValue(strings.Repeat("f", 40))},
			{"PROVIDER_PROVENANCE_V2", []string{"states", "#", "proof_refs"}, ArrayValue([]Value{StringValue(strings.Repeat("a", 64)), StringValue(strings.Repeat("a", 64))})},
			{"GO_BOUNDARY_V2", []string{"requests", "#", "missing_flags"}, ArrayValue([]Value{StringValue("CORE_EPOCH")})},
			{"GO_BOUNDARY_V2", []string{"requests", "#", "usage", "total_tokens"}, UintValue(1)}, {"GO_BOUNDARY_V2", []string{"requests", "#", "usage", "cache_tokens"}, UintValue(262144)}, {"GO_BOUNDARY_V2", []string{"requests", "#", "usage", "prompt_tokens"}, NullValue()},
			{"GO_BOUNDARY_V2", []string{"requests", "#", "cost", "observed"}, NullValue()}, {"GO_BOUNDARY_V2", []string{"requests", "#", "quota", "observed"}, UintValue(0)},
			{"HAI_VERIFIER_REPORT_V2", []string{"exit_code"}, UintValue(2)}, {"HAI_VERIFIER_REPORT_V2", []string{"error_codes"}, ArrayValue([]Value{StringValue("E_SCHEMA"), StringValue("E_SCHEMA")})},
		}
		for _, c := range cases {
			if ValidateDocument(c.id, replaceNode(docs[c.id], c.path, c.value)) != ESchema {
				t.Fatalf("accepted %s/%v", c.id, c.path)
			}
		}
	})
	t.Run("primitives", func(t *testing.T) {
		for _, x := range []Value{BoolValue(true), BoolValue(false), NullValue(), StringValue("5"), UintValue(4), UintValue(6)} {
			if ValidateDocument("CANDIDATE_IDENTITY_V2", replaceNode(docs["CANDIDATE_IDENTITY_V2"], []string{"baseline_go"}, x)) != ESchema {
				t.Fatal("integer", x)
			}
		}
		for _, s := range []string{strings.Repeat("A", 40), strings.Repeat("a", 41), "é", "rawsession"} {
			if ValidateDocument("CANDIDATE_IDENTITY_V2", replaceNode(docs["CANDIDATE_IDENTITY_V2"], []string{"candidate"}, StringValue(s))) != ESchema {
				t.Fatal("ascii hex", s)
			}
		}
		for _, s := range []string{"2026-02-30T00:00:00Z", "2026-10-03T23:59:60Z", "2026-10-03T00:00:00+00:00", "2026-10-03T00:00:00", "2026-10-03 00:00:00Z", "0000-01-01T00:00:00Z", "1900-02-29T00:00:00Z"} {
			if ValidateDocument("HAI_HUMAN_RECEIPT_V2", replaceNode(docs["HAI_HUMAN_RECEIPT_V2"], []string{"decision_utc"}, StringValue(s))) != ESchema {
				t.Fatal("calendar", s)
			}
		}
		for _, s := range []string{"0001-01-01T00:00:00Z", "9999-12-31T23:59:59.123456789Z", "2000-02-29T00:00:00Z"} {
			if ValidateDocument("HAI_HUMAN_RECEIPT_V2", replaceNode(docs["HAI_HUMAN_RECEIPT_V2"], []string{"decision_utc"}, StringValue(s))) != "" {
				t.Fatal("valid calendar", s)
			}
		}
		for _, s := range []string{"INCONCLUSIVE", "CONTAINED", "REPLACED", "NOT_RUN", "INACTIVE", "REQUIRED"} {
			for _, key := range []string{"go_state", "or_state"} {
				if ValidateDocument("INCIDENT_CLOSURE_V2", replaceNode(docs["INCIDENT_CLOSURE_V2"], []string{key}, StringValue(s))) != ESchema {
					t.Fatal(s)
				}
			}
		}
		if ValidateDocument("NOPE", ObjectValue(nil)) != ESchema {
			t.Fatal("unknown schema")
		}
	})
	t.Run("template", func(t *testing.T) {
		x := ManifestTemplate{AuditID: "AUDIT-" + strings.Repeat("a", 32), CreatedAtUTC: "2026-10-03T00:00:00Z", Candidate: strings.Repeat("a", 40), AuthorizationRef: "SYNTHETIC_AUTH_V2", Profile: "SYNTHETIC"}
		if ValidateTemplate(x) != "" {
			t.Fatal("positive template")
		}
		x.CreatedAtUTC = "2026-02-30T00:00:00Z"
		if ValidateTemplate(x) != ESchema {
			t.Fatal("invalid template")
		}
	})
	// Fixed Python schema-node predicates, including all internal loop dimensions.
	referenceSchemaPredicates(t, docs)
	t.Run("typed_document_conversion", func(t *testing.T) {
		for id, v := range docs {
			var out any
			switch id {
			case "SYNTHETIC_A_V2", "SYNTHETIC_B_V2":
				out = &SyntheticDocument{}
			case "HAI_MANIFEST_V2":
				out = &ManifestDocument{}
			case "CANDIDATE_IDENTITY_V2":
				out = &CandidateIdentity{}
			case "HISTORICAL_INDEX_V2":
				out = &HistoricalIndex{}
			case "SOURCE_CLOCK_PROVENANCE_V2", "HAI_SOURCE_CLOCK_AUTHORITY_V2":
				out = &SourceClockProvenance{}
			case "INCIDENT_CLOSURE_V2":
				out = &IncidentClosure{}
			case "CUMULATIVE_LEDGER_V2":
				out = &CumulativeLedger{}
			case "GO_BOUNDARY_V2":
				out = &GoBoundary{}
			case "ED25519_SIGNATURES_V2":
				out = &Ed25519Signatures{}
			case "PROVIDER_PROVENANCE_V2":
				out = &ProviderProvenance{}
			case "HAI_VERIFIER_REPORT_V2":
				out = &V2Report{}
			case "HAI_HUMAN_RECEIPT_V2":
				out = &HumanReceipt{}
			case "HAI_GATE_APPROVAL_V2":
				out = &GateApproval{}
			case "HAI_INVENTORY_APPROVAL_V2":
				out = &InventoryApproval{}
			case "HAI_LEDGER_PREDECESSOR_V2":
				out = &LedgerPredecessor{}
			case "HAI_LEDGER_PHASE_RECORD_V2":
				out = &LedgerPhaseRecord{}
			case "HAI_PROVIDER_REPLACEMENT_AUTHORITY_V2":
				out = &ProviderReplacementAuthority{}
			default:
				t.Fatal(id)
			}
			if ValidateDocument(id, v) != "" {
				t.Fatal(id)
			}
			raw, _ := EncodeCJ2(v, DocumentLimits)
			if err := json.Unmarshal(raw, out); err != nil {
				t.Fatal(id, err)
			}
			encoded, err := json.Marshal(out)
			if err != nil {
				t.Fatal(id, err)
			}
			// Test-only parse of stdlib's representation, then compare canonical
			// values. This catches every omitted/renamed/defaulted typed field.
			decoder := json.NewDecoder(bytes.NewReader(encoded))
			decoder.UseNumber()
			got, code := readValue(decoder, 0, DocumentLimits)
			if code != "" {
				t.Fatal(id, code)
			}
			a, _ := EncodeCJ2(got, DocumentLimits)
			if string(a) != string(raw) {
				t.Fatal("typed lost field", id)
			}
		}
	})
	t.Run("nested_values", func(t *testing.T) {
		for _, state := range []string{"COMPLETE", "PARTIAL", "MISSING", "INVALID", "UNKNOWN"} {
			for _, present := range []bool{false, true} {
				want := present == (state == "COMPLETE" || state == "PARTIAL")
				value := NullValue()
				if present {
					value = UintValue(0)
				}
				cost := ObjectValue(map[string]Value{"state": StringValue(state), "cost_nano": value, "observed": BoolValue(present)})
				units := "UNKNOWN"
				if present {
					units = "TOKEN_COUNTS"
				}
				quota := ObjectValue(map[string]Value{"state": StringValue(state), "quota_units": value, "units": StringValue(units), "observed": BoolValue(present)})
				for _, x := range []struct {
					kind string
					v    Value
				}{{"cost", cost}, {"quota", quota}} {
					if block(x.kind, x.v) != want {
						t.Fatal(x.kind, state, present)
					}
					x.v.o["observed"] = BoolValue(!present)
					if block(x.kind, x.v) {
						t.Fatal("observed iff present", x.kind, state)
					}
				}
			}
		}
		for _, state := range []string{"COMPLETE", "PARTIAL", "MISSING", "INVALID", "UNKNOWN"} {
			v := ObjectValue(map[string]Value{"state": StringValue(state), "prompt_tokens": NullValue(), "completion_tokens": NullValue(), "total_tokens": NullValue(), "cache_tokens": NullValue()})
			if block("usage", v) != (state != "COMPLETE") {
				t.Fatal("usage null", state)
			}
			for _, k := range []string{"prompt_tokens", "completion_tokens", "total_tokens", "cache_tokens"} {
				v.o[k] = UintValue(0)
			}
			if block("usage", v) != (state == "COMPLETE" || state == "PARTIAL") {
				t.Fatal("usage zero", state)
			}
		}
		for _, event := range []string{"GO_KEY_REVOKED", "GO_KEY_CREATED", "FRESH_GO_PROCESS_CREATED", "NATIVE_EPHEMERAL_INJECTION", "OLD_AUDIT_TREE_TERMINATED", "NO_FILE_CREDENTIAL_STORAGE", "NO_PROCESS_ENV_READ", "OR_ENV_UNSET", "OR_INACTIVE"} {
			p := docs["PROVIDER_PROVENANCE_V2"].o["proofs"].a[0].clone()
			p.o["event"] = StringValue(event)
			needs := event == "GO_KEY_REVOKED" || event == "GO_KEY_CREATED" || event == "FRESH_GO_PROCESS_CREATED" || event == "NATIVE_EPHEMERAL_INJECTION" || event == "OLD_AUDIT_TREE_TERMINATED"
			p.o["process_ref"] = NullValue()
			if needs {
				p.o["process_ref"] = StringValue(strings.Repeat("a", 32))
			}
			if !block("provider_proof", p) {
				t.Fatal("provider positive", event)
			}
			if needs {
				p.o["process_ref"] = NullValue()
			} else {
				p.o["process_ref"] = StringValue(strings.Repeat("a", 32))
			}
			if block("provider_proof", p) {
				t.Fatal("provider process", event)
			}
		}
		for _, v := range []Value{ObjectValue(map[string]Value{"lower": NullValue(), "upper": NullValue()}), ObjectValue(map[string]Value{"lower": StringValue("0001-01-01T00:00:00Z"), "upper": StringValue("9999-12-31T23:59:59Z")})} {
			if !block("interval", v) {
				t.Fatal("interval positive")
			}
		}
		g := docs["GO_BOUNDARY_V2"].clone()
		g.o["observation"] = StringValue("INCOMPLETE")
		r := g.o["requests"].a[0].clone()
		r.o["receipt_state"] = StringValue("PARTIAL")
		r.o["missing_flags"] = ArrayValue([]Value{StringValue("CORE_EPOCH"), StringValue("SESSION_HMAC")})
		g.o["requests"] = ArrayValue([]Value{r})
		if ValidateDocument("GO_BOUNDARY_V2", g) != "" {
			t.Fatal("incomplete observation unrepresentable")
		}
		for _, flags := range [][]Value{{StringValue("SESSION_HMAC"), StringValue("CORE_EPOCH")}, {StringValue("CORE_EPOCH"), StringValue("CORE_EPOCH")}} {
			r.o["missing_flags"] = ArrayValue(flags)
			g.o["requests"] = ArrayValue([]Value{r})
			if ValidateDocument("GO_BOUNDARY_V2", g) != ESchema {
				t.Fatal("flags order/duplicates")
			}
		}
	})
	t.Run("test_ledger_predecessor_is_mandatory", func(t *testing.T) {
		for _, key := range []string{"prior_ledger_sha256", "nine_index_sha256"} {
			if ValidateDocument("CUMULATIVE_LEDGER_V2", replaceNode(docs["CUMULATIVE_LEDGER_V2"], []string{key}, NullValue())) != ESchema {
				t.Fatal(key)
			}
		}
	})
	t.Run("test_bool_as_integer_rejected_in_schema", func(t *testing.T) {
		if ValidateDocument("CUMULATIVE_LEDGER_V2", replaceNode(docs["CUMULATIVE_LEDGER_V2"], []string{"baseline_go"}, BoolValue(true))) != ESchema {
			t.Fatal("bool")
		}
	})
	t.Run("test_ledger_discontinuity_rejected", func(t *testing.T) {
		v := replaceNode(docs["CUMULATIVE_LEDGER_V2"], []string{"new_go"}, UintValue(3))
		v = replaceNode(v, []string{"cumulative_go"}, UintValue(6))
		if ValidateDocument("CUMULATIVE_LEDGER_V2", v) != ESchema {
			t.Fatal("sum")
		}
	})
	t.Run("test_ledger_zero_attempt_sum_is_unconditional", func(t *testing.T) {
		v := docs["CUMULATIVE_LEDGER_V2"].clone()
		for key, x := range map[string]Value{"new_go": UintValue(0), "new_or": UintValue(0), "cumulative_go": UintValue(5), "attempts": UintValue(0), "pair_post_counts": ArrayValue(nil), "go_known_count": UintValue(0), "go_unknown_count": UintValue(5), "go_known_nano": NullValue(), "go_cost_state": StringValue("NO_KNOWN_COST")} {
			v.o[key] = x
		}
		if ValidateDocument("CUMULATIVE_LEDGER_V2", v) != "" {
			t.Fatal("zero sum positive")
		}
		v.o["pair_post_counts"] = ArrayValue([]Value{UintValue(1)})
		if ValidateDocument("CUMULATIVE_LEDGER_V2", v) != ESchema {
			t.Fatal("zero attempt counts")
		}
		v.o["pair_post_counts"] = ArrayValue(nil)
		v.o["new_go"] = UintValue(1)
		v.o["cumulative_go"] = UintValue(6)
		v.o["go_unknown_count"] = UintValue(6)
		if ValidateDocument("CUMULATIVE_LEDGER_V2", v) != ESchema {
			t.Fatal("zero attempt sum bypass")
		}
	})
	t.Run("test_request_usage_cost_quota_contradictions", func(t *testing.T) {
		for _, x := range []struct {
			path []string
			v    Value
		}{{[]string{"requests", "#", "usage", "total_tokens"}, NullValue()}, {[]string{"requests", "#", "cost"}, ObjectValue(map[string]Value{"state": StringValue("UNKNOWN"), "cost_nano": NullValue(), "observed": BoolValue(true)})}} {
			if ValidateDocument("GO_BOUNDARY_V2", replaceNode(docs["GO_BOUNDARY_V2"], x.path, x.v)) != ESchema {
				t.Fatal(x.path)
			}
		}
	})
}

func referenceSchemaPredicates(t *testing.T, d map[string]Value) {
	ok := func(t *testing.T, id string, v Value) {
		t.Helper()
		if c := ValidateDocument(id, v); c != "" {
			t.Fatal("positive", id, c)
		}
	}
	bad := func(t *testing.T, id string, v Value) {
		t.Helper()
		if c := ValidateDocument(id, v); c != ESchema {
			t.Fatal("rejection", id, c)
		}
	}
	mut := func(t *testing.T, id string, path []string, x Value) {
		t.Helper()
		bad(t, id, replaceNode(d[id], path, x))
	}
	prim := func(t *testing.T, x schemaField, good []Value, bad []Value) {
		t.Helper()
		for _, v := range good {
			if !primitive(x, v) {
				t.Fatal("primitive positive", x.kind, v)
			}
		}
		for _, v := range bad {
			if primitive(x, v) {
				t.Fatal("primitive reject", x.kind, v)
			}
		}
	}
	h := StringValue(strings.Repeat("a", 64))
	tests := map[string]func(*testing.T){
		"test_int_rejects_bool": func(t *testing.T) { prim(t, n("", 0, 10), nil, []Value{BoolValue(true), BoolValue(false)}) },
		"test_int_range": func(t *testing.T) {
			prim(t, n("", 0, 10), []Value{UintValue(10)}, []Value{UintValue(11), StringValue("10"), Value{}})
		},
		"test_string_ascii_byte_bound": func(t *testing.T) {
			prim(t, schemaField{kind: "ascii", hi: 3}, []Value{StringValue("abc")}, []Value{StringValue("abcd"), StringValue("é")})
			prim(t, schemaField{kind: "ascii", hi: 2}, nil, []Value{StringValue("abc")})
		},
		"test_regex_and_enum": func(t *testing.T) {
			prim(t, f("", "hash"), []Value{h}, []Value{StringValue(strings.Repeat("A", 64)), StringValue(strings.Repeat("a", 65))})
			prim(t, e("", "A", "B"), []Value{StringValue("A")}, []Value{StringValue("C")})
		},
		"test_null_and_nullable": func(t *testing.T) {
			prim(t, f("", "null"), []Value{NullValue()}, []Value{UintValue(0)})
			prim(t, optional(f("", "hash")), []Value{NullValue(), h}, []Value{UintValue(0)})
		},
		"test_utc_calendar_and_leap_second": func(t *testing.T) {
			prim(t, f("", "utc"), []Value{StringValue("2026-10-03T00:00:00Z"), StringValue("2026-10-03T00:00:00.123456789Z")}, []Value{StringValue("2026-02-30T00:00:00Z"), StringValue("2026-10-03T23:59:60Z"), StringValue("2026-10-03T00:00:00+00:00"), StringValue("2026-10-03T00:00:00"), StringValue("2026-10-03 00:00:00Z")})
			prim(t, f("", "utc20"), []Value{StringValue("2026-10-03T00:00:00Z")}, []Value{StringValue("2026-10-03T00:00:00.1Z")})
		},
		"test_auth_exact_reference": func(t *testing.T) {
			prim(t, f("", "auth"), []Value{StringValue("SYNTHETIC_AUTH_V2"), StringValue("user-message-2026-09-30-LIVE-T18-VALIDATION-C171")}, []Value{StringValue("SYNTHETIC")})
		},
		"test_version_and_cost_and_reqid": func(t *testing.T) {
			prim(t, f("", "version"), []Value{StringValue("2.0.0"), StringValue("1.2.3.4rc1")}, []Value{StringValue("v2")})
			prim(t, n("", 0, 1000000000), []Value{UintValue(0), UintValue(1000000000)}, []Value{UintValue(1000000001)})
			prim(t, f("", "reqid"), []Value{StringValue(strings.Repeat("a", 32)), StringValue("12345678-1234-1234-1234-123456789abc")}, []Value{StringValue("rawsession")})
		},
		"test_b64_fixed_canonical": func(t *testing.T) {
			pub := d["ED25519_SIGNATURES_V2"].o["public_key"]
			sig := d["ED25519_SIGNATURES_V2"].o["proofs"].a[0].o["signature"]
			prim(t, f("", "pk"), []Value{pub}, []Value{StringValue(strings.Repeat("A", 44)), StringValue(pub.s[:43]), StringValue(strings.TrimRight(pub.s, "="))})
			prim(t, f("", "sig"), []Value{sig}, []Value{StringValue(strings.Repeat("A", 88))})
		},
		"test_manifest_valid_all_profiles": func(t *testing.T) {
			for _, c := range []testfixture.Case{testfixture.Synthetic(), testfixture.Incident(), testfixture.GoBoundary(1)} {
				b, _ := ParseBundle(c.Bundle)
				ok(t, "HAI_MANIFEST_V2", b.Manifest)
			}
		},
		"test_manifest_unknown_and_free_text_rejected": func(t *testing.T) {
			mut(t, "HAI_MANIFEST_V2", []string{"extra"}, UintValue(1))
			mut(t, "HAI_MANIFEST_V2", []string{"files", "#", "description"}, StringValue("x"))
		},
		"test_manifest_cross_field": func(t *testing.T) {
			for _, p := range []struct {
				path []string
				x    Value
			}{{[]string{"total_files"}, UintValue(9)}, {[]string{"total_bytes"}, UintValue(99999)}, {[]string{"files", "#", "relative_path"}, StringValue("other.json")}, {[]string{"files", "#", "schema_id"}, StringValue("WRONG")}, {[]string{"profile"}, StringValue("SYNTHETIC")}} {
				mut(t, "HAI_MANIFEST_V2", p.path, p.x)
			}
			v := d["HAI_MANIFEST_V2"]
			ok(t, "HAI_MANIFEST_V2", replaceNode(v, []string{"files", "#", "sha256"}, v.o["files"].a[1].o["sha256"]))
		},
		"test_identity": func(t *testing.T) {
			ok(t, "CANDIDATE_IDENTITY_V2", d["CANDIDATE_IDENTITY_V2"])
			mut(t, "CANDIDATE_IDENTITY_V2", []string{"status"}, StringValue("C_CHANGED"))
			mut(t, "CANDIDATE_IDENTITY_V2", []string{"reserve_micro"}, UintValue(0))
		},
		"test_history": func(t *testing.T) {
			ok(t, "HISTORICAL_INDEX_V2", d["HISTORICAL_INDEX_V2"])
			mut(t, "HISTORICAL_INDEX_V2", []string{"entries", "#", "target"}, StringValue("OPENROUTER"))
			mut(t, "HISTORICAL_INDEX_V2", []string{"entries", "####", "ordinal"}, UintValue(8))
			mut(t, "HISTORICAL_INDEX_V2", []string{"entries"}, ArrayValue(d["HISTORICAL_INDEX_V2"].o["entries"].a[:8]))
		},
		"test_sourceclock": func(t *testing.T) {
			ok(t, "SOURCE_CLOCK_PROVENANCE_V2", d["SOURCE_CLOCK_PROVENANCE_V2"])
			mut(t, "SOURCE_CLOCK_PROVENANCE_V2", []string{"proofs", "#", "class"}, StringValue("STORE_EPOCH_MILLISECONDS"))
			mut(t, "SOURCE_CLOCK_PROVENANCE_V2", []string{"proofs", "#", "line_start"}, UintValue(5))
		},
		"test_incident_containment_consistency": func(t *testing.T) {
			v := d["INCIDENT_CLOSURE_V2"].clone()
			ok(t, "INCIDENT_CLOSURE_V2", v)
			bad(t, "INCIDENT_CLOSURE_V2", replaceNode(v, []string{"gates", "#", "state"}, StringValue("PENDING")))
			v.o["state"] = StringValue("PENDING_HARD_AUDIT_ISOLATION")
			ok(t, "INCIDENT_CLOSURE_V2", v)
		},
		"test_ledger": func(t *testing.T) {
			ok(t, "CUMULATIVE_LEDGER_V2", d["CUMULATIVE_LEDGER_V2"])
			mut(t, "CUMULATIVE_LEDGER_V2", []string{"cumulative_go"}, UintValue(6))
			mut(t, "CUMULATIVE_LEDGER_V2", []string{"go_known_count"}, UintValue(1))
			v := replaceNode(d["CUMULATIVE_LEDGER_V2"], []string{"attempts"}, UintValue(2))
			bad(t, "CUMULATIVE_LEDGER_V2", replaceNode(v, []string{"pair_post_counts"}, ArrayValue([]Value{UintValue(1)})))
		},
		"test_signatures": func(t *testing.T) {
			id := "ED25519_SIGNATURES_V2"
			ok(t, id, d[id])
			a := d[id].o["proofs"].a
			mut(t, id, []string{"proofs"}, ArrayValue([]Value{a[1], a[0]}))
			mut(t, id, []string{"proofs", "##", "candidate"}, StringValue(strings.Repeat("f", 40)))
			mut(t, id, []string{"proofs", "#", "signature"}, StringValue(strings.Repeat("A", 88)))
		},
		"test_provider": func(t *testing.T) {
			id := "PROVIDER_PROVENANCE_V2"
			ok(t, id, d[id])
			a := d[id].o["states"].a
			mut(t, id, []string{"states"}, ArrayValue([]Value{a[1], a[0]}))
			mut(t, id, []string{"states", "#", "proof_refs"}, ArrayValue([]Value{h, h}))
		},
		"test_go": func(t *testing.T) {
			id := "GO_BOUNDARY_V2"
			ok(t, id, d[id])
			mut(t, id, []string{"requests", "#", "actual_post"}, UintValue(2))
			mut(t, id, []string{"requests", "#", "missing_flags"}, ArrayValue([]Value{StringValue("CORE_EPOCH")}))
			mut(t, id, []string{"ttl_seconds"}, UintValue(3600))
		},
		"test_report": func(t *testing.T) {
			id := "HAI_VERIFIER_REPORT_V2"
			ok(t, id, d[id])
			v := d[id].clone()
			v.o["result"] = StringValue("REJECT")
			v.o["exit_code"] = UintValue(2)
			for i := range v.o["checks"].a {
				v.o["checks"].a[i].o["result"] = StringValue("REJECT")
			}
			ok(t, id, v)
			mut(t, id, []string{"exit_code"}, UintValue(1))
			a := d[id].o["checks"].clone()
			for i, j := 0, len(a.a)-1; i < j; i, j = i+1, j-1 {
				a.a[i], a.a[j] = a.a[j], a.a[i]
			}
			mut(t, id, []string{"checks"}, a)
			mut(t, id, []string{"error_codes"}, ArrayValue([]Value{StringValue("E_SCHEMA"), StringValue("E_SCHEMA")}))
		},
		"test_human_receipt": func(t *testing.T) {
			id := "HAI_HUMAN_RECEIPT_V2"
			ok(t, id, d[id])
			mut(t, id, []string{"independence"}, StringValue("SELF"))
			mut(t, id, []string{"verdict"}, StringValue("OK"))
		},
		"test_incident_uses_full_four_provider_states_only": func(t *testing.T) {
			id := "INCIDENT_CLOSURE_V2"
			for _, s := range []string{"INCONCLUSIVE", "CONTAINED", "REPLACED", "NOT_RUN", "INACTIVE", "REQUIRED"} {
				for _, k := range []string{"go_state", "or_state"} {
					mut(t, id, []string{k}, StringValue(s))
				}
			}
			ok(t, id, replaceNode(d[id], []string{"go_state"}, StringValue("PROVIDER_CREDENTIAL_ROTATION_REQUIRED")))
		},
		"test_report_uses_explicit_v2_field_names": func(t *testing.T) {
			for _, k := range []string{"version", "execution", "os", "arch", "state", "input_sha256"} {
				mut(t, "HAI_VERIFIER_REPORT_V2", []string{k}, StringValue("x"))
			}
		},
		"test_human_receipt_findings_are_integer_counts": func(t *testing.T) {
			id := "HAI_HUMAN_RECEIPT_V2"
			v := replaceNode(d[id], []string{"critical"}, UintValue(2))
			ok(t, id, replaceNode(v, []string{"important"}, UintValue(5)))
			mut(t, id, []string{"critical"}, ArrayValue([]Value{StringValue("E_SCHEMA")}))
			mut(t, id, []string{"important"}, UintValue(33))
		},
		"test_cost_and_quota_observed_flags_must_be_exact_bool": func(t *testing.T) {
			mut(t, "GO_BOUNDARY_V2", []string{"requests", "#", "cost", "observed"}, NullValue())
			mut(t, "GO_BOUNDARY_V2", []string{"requests", "#", "quota", "observed"}, NullValue())
		},
		"test_ledger_has_run_fields": func(t *testing.T) {
			for _, k := range []string{"run_id", "recorded_at_utc", "case_id"} {
				v := d["CUMULATIVE_LEDGER_V2"].clone()
				if _, ok := v.o[k]; !ok {
					t.Fatal(k)
				}
				delete(v.o, k)
				bad(t, "CUMULATIVE_LEDGER_V2", v)
			}
		},
		"test_unknown_schema_id": func(t *testing.T) { bad(t, "NOPE", ObjectValue(nil)) },
		"test_no_free_text_anywhere": func(t *testing.T) {
			mut(t, "HAI_MANIFEST_V2", []string{"files", "#", "raw_message"}, StringValue("x"))
			mut(t, "CANDIDATE_IDENTITY_V2", []string{"notes"}, StringValue("x"))
		},
	}
	if len(tests) != 29 {
		t.Fatal("reference schema nodes", len(tests))
	}
	for name, test := range tests {
		t.Run(name, test)
	}
}
