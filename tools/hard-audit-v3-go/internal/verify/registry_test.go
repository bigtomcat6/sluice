package verify

import (
	"crypto/sha256"
	"encoding/json"
	"hard-audit-v3-go/internal/contract"
	"hard-audit-v3-go/internal/testfixture"
	"strings"
	"testing"
)

func registryValue(t *testing.T, raw []byte) contract.Value {
	t.Helper()
	v, c := contract.ParseCJ2(raw, contract.Limits{Bytes: 1048576, Depth: 32, StringBytes: 349528})
	if c != "" {
		t.Fatal(c)
	}
	return v
}
func registryBytes(t *testing.T, v contract.Value) []byte {
	t.Helper()
	raw, c := contract.EncodeCJ2(v, contract.Limits{Bytes: 1048576, Depth: 32, StringBytes: 349528})
	if c != "" {
		t.Fatal(c)
	}
	return raw
}
func observed(t *testing.T, c testfixture.Case) Observation {
	t.Helper()
	var o Observation
	if err := json.Unmarshal(c.Observation, &o); err != nil {
		t.Fatal(err)
	}
	return o
}
func registrySet(v contract.Value, path []string, x contract.Value) contract.Value {
	if len(path) == 0 {
		return x
	}
	if a, ok := v.Array(); ok {
		i := len(path[0]) - 1
		a[i] = registrySet(a[i], path[1:], x)
		return contract.ArrayValue(a)
	}
	o, _ := v.Object()
	o[path[0]] = registrySet(o[path[0]], path[1:], x)
	return contract.ObjectValue(o)
}
func registryClosure(t *testing.T, root, node contract.Value, path []string, o Observation) {
	t.Helper()
	if fields, ok := node.Object(); ok {
		for k := range fields {
			bad, _ := node.Object()
			delete(bad, k)
			raw := registryBytes(t, registrySet(root, path, contract.ObjectValue(bad)))
			r, c := NewRegistry(raw, sha256.Sum256(raw), o)
			if c != contract.ESchema || r.valid {
				t.Fatalf("missing %v/%s %s", path, k, c)
			}
		}
		for _, key := range []string{"extra", "description"} {
			bad, _ := node.Object()
			bad[key] = contract.StringValue("x")
			raw := registryBytes(t, registrySet(root, path, contract.ObjectValue(bad)))
			r, c := NewRegistry(raw, sha256.Sum256(raw), o)
			if c != contract.ESchema || r.valid {
				t.Fatalf("extra %v/%s %s", path, key, c)
			}
		}
		for k, x := range fields {
			registryClosure(t, root, x, append(append([]string(nil), path...), k), o)
		}
	} else if a, ok := node.Array(); ok {
		for i, x := range a {
			registryClosure(t, root, x, append(append([]string(nil), path...), strings.Repeat("#", i+1)), o)
		}
	}
}
func TestRegistryTrust(t *testing.T) {
	for i, c := range []testfixture.Case{testfixture.Synthetic(), testfixture.Incident(), testfixture.GoBoundary(1), testfixture.GoBoundary(2), testfixture.GoBoundary(3)} {
		t.Run(strings.Repeat("#", i+1), func(t *testing.T) {
			o := observed(t, c)
			original := append([]byte(nil), c.Registry...)
			pin := sha256.Sum256(original)
			r, code := NewRegistry(c.Registry, pin, o)
			if code != "" || !r.valid || r.Digest() != pin {
				t.Fatal("valid snapshot", code)
			}
			encoded, err := json.Marshal(r.snapshot)
			if err != nil {
				t.Fatal(err)
			}
			// Test-only sorted serialization of this all-ASCII closed fixture
			// checks every typed field against independently source-bound bytes.
			var document any
			if json.Unmarshal(encoded, &document) != nil {
				t.Fatal("snapshot conversion")
			}
			encoded, err = json.Marshal(document)
			if err != nil || string(encoded) != string(original) {
				t.Fatal("snapshot lost/null-defaulted facts")
			}
			c.Registry[0] = 'x'
			o.GoVersion = "go0.0.0"
			if r.Digest() != pin || r.observation.GoVersion != "go1.24.5" {
				t.Fatal("borrowed input")
			}
			for _, obs := range []Observation{{}, o} {
				rr, code := NewRegistry(original, pin, obs)
				if code != contract.EVerifierIdentity || !rr.valid || rr.Digest() != pin || rr.identityCode != contract.EVerifierIdentity || rr.snapshot.ExpectedBuild != r.snapshot.ExpectedBuild {
					t.Fatal("identity failure discarded authority", code)
				}
			}
			v := registryValue(t, original)
			registryClosure(t, v, v, nil, observed(t, c))
			r, code = NewRegistry(original, contract.Digest{}, observed(t, c))
			if code != contract.EDigest || r.valid || r.Digest() != (contract.Digest{}) {
				t.Fatal("digest fail", code)
			}
		})
	}
	c := testfixture.GoBoundary(1)
	o := observed(t, c)
	v := registryValue(t, c.Registry)
	t.Run("authority_mutations", func(t *testing.T) {
		mutations := []struct {
			path []string
			x    contract.Value
		}{
			{[]string{"provider_bindings"}, contract.ArrayValue([]contract.Value{contract.StringValue(strings.Repeat("a", 64))})},
			{[]string{"clock_authority", "source_clock", "proofs", "#", "line_start"}, contract.UintValue(5)},
			{[]string{"signature_binding", "public_key"}, contract.StringValue("AAAA")},
			{[]string{"expected_build", "cgo_enabled"}, contract.BoolValue(false)},
		}
		for _, m := range mutations {
			raw := registryBytes(t, registrySet(v, m.path, m.x))
			r, code := NewRegistry(raw, sha256.Sum256(raw), o)
			if code != contract.ESchema || r.valid {
				t.Fatal(m.path, code)
			}
		}
		for _, key := range []string{"provider_bindings", "request_receipts", "legacy_anchors", "ledger_phase_records"} {
			x, _ := v.Get(key)
			a, _ := x.Array()
			a = append(a, a[0])
			raw := registryBytes(t, registrySet(v, []string{key}, contract.ArrayValue(a)))
			r, code := NewRegistry(raw, sha256.Sum256(raw), o)
			if code != contract.ESchema || r.valid {
				t.Fatal("duplicate", key, code)
			}
		}
		for _, key := range []string{"gate", "proof"} {
			x, _ := v.Get("incident_approval")
			g, _ := x.Get("gate_records")
			a, _ := g.Array()
			value, _ := a[0].Get(key)
			raw := registryBytes(t, registrySet(v, []string{"incident_approval", "gate_records", "##", key}, value))
			r, code := NewRegistry(raw, sha256.Sum256(raw), o)
			if code != contract.ESchema || r.valid {
				t.Fatal("duplicate gate/proof", key, code)
			}
		}
		for _, key := range []string{"request_id", "post_index"} {
			x, _ := v.Get("request_receipts")
			a, _ := x.Array()
			value, _ := a[0].Get(key)
			raw := registryBytes(t, registrySet(v, []string{"request_receipts", "##", key}, value))
			r, code := NewRegistry(raw, sha256.Sum256(raw), o)
			if code != contract.ESchema || r.valid {
				t.Fatal("duplicate request", key, code)
			}
		}
	})
	t.Run("transport_shape", func(t *testing.T) {
		for _, raw := range [][]byte{[]byte(`{"schema_id":"HAI_GO_REGISTRY_V3","schema_id":"HAI_GO_REGISTRY_V3"}`), []byte("{}\n"), []byte("[]"), nil} {
			r, code := NewRegistry(raw, sha256.Sum256(raw), o)
			if code != contract.ESchema || r.valid {
				t.Fatal(code)
			}
		}
		r, code := NewRegistry(make([]byte, 1048577), contract.Digest{}, o)
		if code != contract.EBounds || r.valid {
			t.Fatal(code)
		}
		if (Registry{}).valid || (Registry{}).Digest() != (contract.Digest{}) {
			t.Fatal("zero registry")
		}
	})
	t.Run("owned_nested", func(t *testing.T) {
		r1, code := NewRegistry(c.Registry, sha256.Sum256(c.Registry), o)
		if code != "" {
			t.Fatal(code)
		}
		r2, code := NewRegistry(c.Registry, sha256.Sum256(c.Registry), o)
		if code != "" {
			t.Fatal(code)
		}
		r1.snapshot.RequestReceipts[0].Usage.PromptTokens = nil
		r1.snapshot.IncidentApproval.GateRecords[0].Proof = "x"
		r1.snapshot.ClockAuthority.SourceClock.Proofs[0].Symbol = "x"
		if r2.snapshot.RequestReceipts[0].Usage.PromptTokens == nil || r2.snapshot.IncidentApproval.GateRecords[0].Proof == "x" || r2.snapshot.ClockAuthority.SourceClock.Proofs[0].Symbol == "x" {
			t.Fatal("shared nested snapshot")
		}
	})
	t.Run("identity_dimensions_preserve_snapshot", func(t *testing.T) {
		matched, code := NewRegistry(c.Registry, sha256.Sum256(c.Registry), o)
		if code != "" {
			t.Fatal(code)
		}
		want, _ := json.Marshal(matched.snapshot)
		for _, name := range []string{"verifier_source_sha256", "verifier_executable_sha256", "toolchain_manifest_sha256", "dependencies_manifest_sha256", "build_input_sha256", "go_version", "platform_os", "platform_arch", "build_mode", "cgo_enabled"} {
			var m map[string]json.RawMessage
			json.Unmarshal(c.Observation, &m)
			if name == "cgo_enabled" {
				m[name] = json.RawMessage(`1`)
			} else {
				m[name] = json.RawMessage(`"mismatch"`)
			}
			raw, _ := json.Marshal(m)
			var obs Observation
			json.Unmarshal(raw, &obs)
			r, code := NewRegistry(c.Registry, sha256.Sum256(c.Registry), obs)
			got, _ := json.Marshal(r.snapshot)
			if code != contract.EVerifierIdentity || !r.valid || r.Digest() != matched.Digest() || string(got) != string(want) || r.observation != obs {
				t.Fatal("identity lost facts", name, code)
			}
		}
		r, code := NewRegistry(c.Registry, sha256.Sum256(c.Registry), Observation{})
		got, _ := json.Marshal(r.snapshot)
		if code != contract.EVerifierIdentity || !r.valid || string(got) != string(want) {
			t.Fatal("missing identity lost facts")
		}
	})
	t.Run("v3_shapes", func(t *testing.T) {
		obs := registryValue(t, c.Observation)
		control := contract.ObjectValue(map[string]contract.Value{"schema_id": contract.StringValue("HAI_GO_LAUNCH_CONTROL_V3"), "registry_sha256": contract.StringValue(strings.Repeat("a", 64)), "observation": obs})
		if contract.ValidateDocument("HAI_GO_LAUNCH_CONTROL_V3", control) != "" {
			t.Fatal("control")
		}
		control = registrySet(control, []string{"observation"}, contract.NullValue())
		if contract.ValidateDocument("HAI_GO_LAUNCH_CONTROL_V3", control) != "" {
			t.Fatal("null observation")
		}
		control = registrySet(control, []string{"observation"}, registrySet(obs, []string{"go_version"}, contract.StringValue("go9.8.7")))
		if contract.ValidateDocument("HAI_GO_LAUNCH_CONTROL_V3", control) != "" {
			t.Fatal("honest mismatched version")
		}
		control = registrySet(control, []string{"observation"}, registrySet(obs, []string{"go_version"}, contract.StringValue("go1.24")))
		if contract.ValidateDocument("HAI_GO_LAUNCH_CONTROL_V3", control) != contract.ESchema {
			t.Fatal("invalid observed version")
		}
		for _, key := range []string{"generation_api", "key_lifecycle", "producer_source_sha256", "source_evidence_sha256", "production_receipt_sha256"} {
			raw := registryBytes(t, registrySet(v, []string{"signer_provenance", key}, contract.StringValue("x")))
			r, code := NewRegistry(raw, sha256.Sum256(raw), o)
			if code != contract.ESchema || r.valid {
				t.Fatal("signer closed shape", key, code)
			}
		}
	})
}
