package verify

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"hard-audit-v3-go/internal/contract"
	"hard-audit-v3-go/internal/testfixture"
	"reflect"
	"testing"
)

func reportValue(t *testing.T, p Report) contract.Value {
	t.Helper()
	raw, code := EncodeReport(p)
	if code != "" {
		t.Fatal(code)
	}
	v, code := contract.ParseCJ2(raw, contract.Limits{Bytes: 65536, Depth: 32, StringBytes: 262144})
	if code != "" {
		t.Fatal(code)
	}
	return v
}

// Independent hash: operate on the serialized object, not reportBody/finalize.
func reportHash(t *testing.T, v contract.Value) contract.Value {
	t.Helper()
	o, _ := v.Object()
	delete(o, "report_sha256")
	raw, code := contract.EncodeCJ2(contract.ObjectValue(o), contract.Limits{Bytes: 65536, Depth: 32, StringBytes: 262144})
	if code != "" {
		t.Fatal(code)
	}
	d := sha256.Sum256(append([]byte("HARD_AUDIT_VERIFIER_REPORT_V2\x00"), raw...))
	return contract.StringValue(hex.EncodeToString(d[:]))
}

func TestReportIdentity(t *testing.T) {
	c := testfixture.Synthetic()
	good := VerifyBundle(c.Bundle, trusted(t, c))
	t.Run("closed_v3", func(t *testing.T) {
		v := reportValue(t, good)
		o, _ := v.Object()
		if len(o) != 25 || contract.ValidateDocument("HAI_GO_VERIFIER_REPORT_V3", v) != "" {
			t.Fatal("closed V3 report unavailable")
		}
		if !reflect.DeepEqual(o["report_sha256"], reportHash(t, v)) {
			t.Fatal("independent report hash")
		}
		if !o["script_sha256"].IsNull() || !o["interpreter_sha256"].IsNull() {
			t.Fatal("false script identity")
		}
		a, _ := EncodeReport(good)
		b, _ := EncodeReport(VerifyBundle(c.Bundle, trusted(t, c)))
		if !bytes.Equal(a, b) || bytes.HasSuffix(a, []byte("\n")) || len(a) > 65536 {
			t.Fatal("non deterministic report")
		}
	})
	t.Run("field_mutations", func(t *testing.T) {
		v := reportValue(t, good)
		o, _ := v.Object()
		for key := range o {
			t.Run(key, func(t *testing.T) {
				m, _ := v.Object()
				m[key] = contract.BoolValue(true)
				if key != "report_sha256" && reflect.DeepEqual(reportHash(t, contract.ObjectValue(m)), o["report_sha256"]) {
					t.Fatal("field excluded from hash", key)
				}
				if contract.ValidateDocument("HAI_GO_VERIFIER_REPORT_V3", contract.ObjectValue(m)) == "" {
					t.Fatal("type mutation admitted")
				}
				delete(m, key)
				if contract.ValidateDocument("HAI_GO_VERIFIER_REPORT_V3", contract.ObjectValue(m)) == "" {
					t.Fatal("missing key admitted")
				}
			})
		}
		o["version"] = contract.StringValue("PRIVATE_SENTINEL")
		if contract.ValidateDocument("HAI_GO_VERIFIER_REPORT_V3", contract.ObjectValue(o)) == "" {
			t.Fatal("unknown key")
		}
	})
	t.Run("hash_and_contradictions", func(t *testing.T) {
		v := reportValue(t, good)
		for _, key := range []string{"verifier_source_sha256", "registry_sha256", "input_digest", "manifest_sha256", "report_sha256"} {
			m, _ := v.Object()
			m[key] = contract.StringValue(hex.EncodeToString(make([]byte, 32)))
			if contract.ValidateDocument("HAI_GO_VERIFIER_REPORT_V3", contract.ObjectValue(m)) == "" {
				t.Fatal("stale hash accepted", key)
			}
		}
		for _, pair := range []struct {
			k string
			v contract.Value
		}{
			{"identity_state", contract.StringValue("MISSING")}, {"runtime_version", contract.StringValue("go1.24.6")},
			{"registry_sha256", contract.NullValue()}, {"result", contract.StringValue("REJECT")},
			{"error_codes", contract.ArrayValue([]contract.Value{contract.StringValue("E_ENGINE_ERROR")})},
			{"manifest_state", contract.StringValue("INVALID")}, {"exit_code", contract.UintValue(3)},
		} {
			m, _ := v.Object()
			m[pair.k] = pair.v
			changed := contract.ObjectValue(m)
			m["report_sha256"] = reportHash(t, changed)
			if contract.ValidateDocument("HAI_GO_VERIFIER_REPORT_V3", contract.ObjectValue(m)) == "" {
				t.Fatal("contradiction", pair.k)
			}
		}
	})
	t.Run("projection_identity_invariant", func(t *testing.T) {
		for _, raw := range [][]byte{c.Bundle, append(append([]byte{}, c.Bundle...), '\n')} {
			matched := VerifyBundle(raw, trusted(t, c))
			for _, obs := range []Observation{{}, {GoVersion: "go1.24.6"}} {
				r, code := NewRegistry(c.Registry, sha256.Sum256(c.Registry), obs)
				p := VerifyBundle(raw, r)
				if code != contract.EVerifierIdentity || p.RegistrySHA256 == nil || !reflect.DeepEqual(Project(p), Project(matched)) || p.ExitCode != 2 {
					t.Fatal("discarded trusted semantics")
				}
				if contract.ValidateDocument("HAI_GO_VERIFIER_REPORT_V3", reportValue(t, p)) != "" {
					t.Fatal("honest rejection invalid")
				}
			}
		}
	})
	t.Run("zero_registry", func(t *testing.T) {
		p := VerifyBundle(c.Bundle, Registry{})
		if p.ManifestState != "MISSING" || p.IdentityState != "MISSING" || p.RegistrySHA256 != nil || contract.ValidateDocument("HAI_GO_VERIFIER_REPORT_V3", reportValue(t, p)) != "" {
			t.Fatal("zero registry diagnostic")
		}
	})
	t.Run("missing_honest_nulls", func(t *testing.T) {
		r, _ := NewRegistry(c.Registry, sha256.Sum256(c.Registry), Observation{})
		p := VerifyBundle(c.Bundle, r)
		o, _ := reportValue(t, p).Object()
		for _, key := range []string{"verifier_source_sha256", "verifier_executable_sha256", "toolchain_manifest_sha256", "dependencies_manifest_sha256", "build_input_sha256", "runtime_version", "platform_os", "platform_arch", "script_sha256", "interpreter_sha256"} {
			if !o[key].IsNull() {
				t.Fatal("expected filled absent measurement", key)
			}
		}
		if p.IdentityState != "MISSING" || p.ExitCode != 2 || !hasCode(p, contract.EVerifierIdentity) {
			t.Fatal("missing identity accepted")
		}
	})
	t.Run("observed_mismatch_honest", func(t *testing.T) {
		obs := observed(t, c)
		obs.VerifierSourceSHA256 = hex.EncodeToString(make([]byte, 32))
		obs.GoVersion = "go1.24.6"
		r, code := NewRegistry(c.Registry, sha256.Sum256(c.Registry), obs)
		p := VerifyBundle(c.Bundle, r)
		if code != contract.EVerifierIdentity || p.IdentityState != "MISMATCHED" || p.VerifierSourceSHA256 == nil || *p.VerifierSourceSHA256 != (contract.Digest{}) || p.RuntimeVersion == nil || *p.RuntimeVersion != "go1.24.6" || p.RegistrySHA256 == nil {
			t.Fatal("false expected measurement")
		}
	})
	t.Run("marker_and_content_free", func(t *testing.T) {
		raw, _ := EncodeReport(good)
		for _, marker := range []string{"DECOY_SECRET_MARKER_2f8c", "fixture", "approved-a", "PRIVATE_SENTINEL"} {
			if bytes.Contains(raw, []byte(marker)) || marker == "DECOY_SECRET_MARKER_2f8c" && bytes.Contains(c.Bundle, []byte(marker)) {
				t.Fatal("content leaked")
			}
		}
	})
	t.Run("raw_invalid_marker_restrictive", func(t *testing.T) {
		for _, obs := range []Observation{InvalidObservation(observed(t, c)), InvalidObservation(Observation{})} {
			r, code := NewRegistry(c.Registry, sha256.Sum256(c.Registry), obs)
			p := VerifyBundle(c.Bundle, r)
			if code != contract.EVerifierIdentity || p.IdentityState != "MISMATCHED" || !reflect.DeepEqual(Project(p), Project(good)) {
				t.Fatal("marker granted authority")
			}
			if contract.ValidateDocument("HAI_GO_VERIFIER_REPORT_V3", reportValue(t, p)) != "" {
				t.Fatal("invalid-present report")
			}
		}
	})
	t.Run("oversize_byte_stream_projection", func(t *testing.T) {
		raw := bytes.Repeat([]byte("x"), contract.WireMax+5000)
		for _, obs := range []Observation{observed(t, c), {}, InvalidObservation(Observation{})} {
			r, _ := NewRegistry(c.Registry, sha256.Sum256(c.Registry), obs)
			a, b := VerifyBundle(raw, r), RejectOversize(contract.RejectedDigest(raw), r)
			aa, _ := EncodeReport(a)
			bb, _ := EncodeReport(b)
			if !bytes.Equal(aa, bb) || !reflect.DeepEqual(Project(a), Project(b)) || a.ReportSHA256 != b.ReportSHA256 {
				t.Fatal("oversize API semantics")
			}
		}
	})
	t.Run("panic_fixed_engine_report", func(t *testing.T) {
		r := trusted(t, c)
		p := baseReport(c.Bundle, r)
		func() { defer recoverReport(&p, r); panic("PRIVATE_PANIC_SENTINEL") }()
		raw, code := EncodeReport(p)
		if code != "" || p.ExitCode != 3 || p.Result != "ENGINE_ERROR" || !reflect.DeepEqual(p.ErrorCodes, []contract.Code{contract.EEngineError}) || bytes.Contains(raw, []byte("PRIVATE_PANIC")) {
			t.Fatal("panic leak")
		}
		if contract.ValidateDocument("HAI_GO_VERIFIER_REPORT_V3", reportValue(t, p)) != "" {
			t.Fatal("engine report schema")
		}
	})
}
