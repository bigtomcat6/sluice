package verify

import (
	"crypto/sha256"
	"encoding/hex"
	"hard-audit-v3-go/internal/contract"
	"sort"
	"strings"
)

var checkNames = [8]string{"CANONICAL_WIRE", "EXACT_MEMBERS", "SCHEMAS", "ARTIFACT_PINS", "NEW_GO_ED25519", "PRIOR_RECEIPTS", "PROVIDER_GO_GATE", "TIME_BOUNDARY"}

func digestString(d contract.Digest) string { return hex.EncodeToString(d[:]) }
func observedDigest(s string) *contract.Digest {
	if len(s) != 64 {
		return nil
	}
	for i := range s {
		if !(s[i] >= '0' && s[i] <= '9' || s[i] >= 'a' && s[i] <= 'f') {
			return nil
		}
	}
	b, err := hex.DecodeString(s)
	if err != nil {
		return nil
	}
	var d contract.Digest
	copy(d[:], b)
	return &d
}
func stringPtr(s string) *string { return &s }
func goVersion(s string) bool {
	if len(s) > 32 || !strings.HasPrefix(s, "go") {
		return false
	}
	p := strings.Split(s[2:], ".")
	if len(p) != 3 {
		return false
	}
	for _, n := range p {
		if n == "" {
			return false
		}
		for i := range n {
			if n[i] < '0' || n[i] > '9' {
				return false
			}
		}
	}
	return true
}
func baseReport(raw []byte, r Registry) Report {
	p := Report{SchemaID: "HAI_GO_VERIFIER_REPORT_V3", VerifierVersion: "HAIV-3.0.0", ExecutionKind: "GO_NATIVE_BINARY", IdentityOrigin: "EXTERNAL_LAUNCHER_ATTESTATION", IdentityState: "MISSING", AdmissionScope: "SEMANTIC_ONLY", ManifestState: "MISSING", InputDigest: contract.RejectedDigest(raw)}
	for i, n := range checkNames {
		p.Checks[i] = Check{n, "NOT_APPLICABLE"}
	}
	if r.valid {
		d := r.digest
		p.RegistrySHA256 = &d
		p.comparable = true
	}
	o := r.observation
	if o != (Observation{}) {
		p.IdentityState = "MISMATCHED"
		if r.valid && r.identityCode == "" {
			p.IdentityState = "MATCHED"
		}
		p.VerifierSourceSHA256 = observedDigest(o.VerifierSourceSHA256)
		p.VerifierExecutableSHA256 = observedDigest(o.VerifierExecutableSHA256)
		p.DependenciesManifestSHA256 = observedDigest(o.DependenciesManifestSHA256)
		p.ToolchainManifestSHA256 = observedDigest(o.ToolchainManifestSHA256)
		p.BuildInputSHA256 = observedDigest(o.BuildInputSHA256)
		if goVersion(o.GoVersion) {
			p.RuntimeVersion = stringPtr(o.GoVersion)
		}
		if o.PlatformOS == "darwin" || o.PlatformOS == "linux" {
			p.PlatformOS = stringPtr(o.PlatformOS)
		}
		if o.PlatformArch == "arm64" || o.PlatformArch == "amd64" {
			p.PlatformArch = stringPtr(o.PlatformArch)
		}
	}
	return p
}
func uniqueCodes(codes []contract.Code) []contract.Code {
	out := append([]contract.Code{}, codes...)
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	n := 0
	for _, c := range out {
		if c != "" && (n == 0 || out[n-1] != c) {
			out[n] = c
			n++
		}
	}
	return out[:n]
}
func finalize(p Report, r Registry) Report {
	p.semanticCodes = uniqueCodes(p.semanticCodes)
	p.ErrorCodes = uniqueCodes(append(append([]contract.Code(nil), p.semanticCodes...), r.identityCode))
	p.Result = "PASS"
	p.ExitCode = 0
	if len(p.ErrorCodes) > 0 {
		p.Result = "REJECT"
		p.ExitCode = 2
	}
	for _, c := range p.ErrorCodes {
		if c == contract.EEngineError {
			p.Result = "ENGINE_ERROR"
			p.ExitCode = 3
		}
	}
	body, _ := contract.EncodeCJ2(reportBody(p), reportLimits())
	h := sha256.New()
	h.Write([]byte("HARD_AUDIT_VERIFIER_REPORT_V2\x00"))
	h.Write(body)
	copy(p.ReportSHA256[:], h.Sum(nil))
	return p
}
func nullableDigest(d *contract.Digest) contract.Value {
	if d == nil {
		return contract.NullValue()
	}
	return contract.StringValue(digestString(*d))
}
func nullableString(s *string) contract.Value {
	if s == nil {
		return contract.NullValue()
	}
	return contract.StringValue(*s)
}
func reportBody(p Report) contract.Value {
	s := contract.StringValue
	checks := make([]contract.Value, 8)
	for i, c := range p.Checks {
		checks[i] = contract.ObjectValue(map[string]contract.Value{"check": s(c.Check), "result": s(c.Result)})
	}
	codes := make([]contract.Value, len(p.ErrorCodes))
	for i, c := range p.ErrorCodes {
		codes[i] = s(string(c))
	}
	return contract.ObjectValue(map[string]contract.Value{
		"schema_id": s(p.SchemaID), "verifier_source_sha256": nullableDigest(p.VerifierSourceSHA256), "script_sha256": nullableDigest(p.ScriptSHA256), "verifier_executable_sha256": nullableDigest(p.VerifierExecutableSHA256), "interpreter_sha256": nullableDigest(p.InterpreterSHA256), "dependencies_manifest_sha256": nullableDigest(p.DependenciesManifestSHA256), "toolchain_manifest_sha256": nullableDigest(p.ToolchainManifestSHA256), "build_input_sha256": nullableDigest(p.BuildInputSHA256), "registry_sha256": nullableDigest(p.RegistrySHA256), "verifier_version": s(p.VerifierVersion), "execution_kind": s(p.ExecutionKind), "runtime_version": nullableString(p.RuntimeVersion), "platform_os": nullableString(p.PlatformOS), "platform_arch": nullableString(p.PlatformArch), "identity_origin": s(p.IdentityOrigin), "identity_state": s(p.IdentityState), "admission_scope": s(p.AdmissionScope), "manifest_sha256": nullableDigest(p.ManifestSHA256), "manifest_state": s(p.ManifestState), "input_digest": s(digestString(p.InputDigest)), "exit_code": contract.UintValue(uint64(p.ExitCode)), "result": s(p.Result), "checks": contract.ArrayValue(checks), "error_codes": contract.ArrayValue(codes),
	})
}
func EncodeReport(p Report) ([]byte, contract.Code) {
	o, _ := reportBody(p).Object()
	o["report_sha256"] = contract.StringValue(digestString(p.ReportSHA256))
	v := contract.ObjectValue(o)
	if contract.ValidateDocument("HAI_GO_VERIFIER_REPORT_V3", v) != "" {
		return nil, contract.ESchema
	}
	return contract.EncodeCJ2(v, reportLimits())
}

func reportLimits() contract.Limits {
	return contract.Limits{Bytes: 65536, Depth: 32, StringBytes: contract.MemberMax}
}

func Project(p Report) Projection {
	var d *contract.Digest
	if p.ManifestSHA256 != nil {
		x := *p.ManifestSHA256
		d = &x
	}
	return Projection{Checks: p.Checks, ErrorCodes: append([]contract.Code{}, p.semanticCodes...), ManifestState: p.ManifestState, ManifestSHA256: d, InputDigest: p.InputDigest}
}

// RejectOversize consumes a completed full-stream rejected-domain digest. Its
// semantic projection is identical to VerifyBundle on the complete oversized
// bytes; transport must never call it for a partial stream.
func RejectOversize(d contract.Digest, r Registry) Report {
	if !r.valid {
		return RejectTransportFailure(d, contract.ESchema)
	}
	p := baseReport(nil, r)
	p.InputDigest = d
	p.ManifestState = "INVALID"
	for i := range p.Checks {
		p.Checks[i].Result = "REJECT"
	}
	p.semanticCodes = []contract.Code{contract.EBounds}
	return finalize(p, r)
}

// Only completed input without a valid trusted Registry takes this route.
// Observation-only identity rejection must retain its Registry instead.
func RejectTransportFailure(d contract.Digest, code contract.Code) Report {
	switch code {
	case contract.ESchema, contract.EDigest, contract.EBounds:
	default:
		code = contract.ESchema
	}
	p := baseReport(nil, Registry{})
	p.InputDigest = d
	p.semanticCodes = []contract.Code{code}
	return finalize(p, Registry{})
}
