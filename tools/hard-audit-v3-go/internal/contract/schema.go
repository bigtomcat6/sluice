package contract

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"strings"
)

// Fixed tables transcribed from schemas_v2.py/schema.py at 818b01d. They are
// private data, not a caller-supplied validation language or callback registry.
type schemaField struct {
	name, kind string
	lo, hi     uint64
	values     []string
	nullable   bool
}

func f(name, kind string) schemaField { return schemaField{name: name, kind: kind} }
func n(name string, lo, hi uint64) schemaField {
	return schemaField{name: name, kind: "uint", lo: lo, hi: hi}
}
func e(name string, values ...string) schemaField {
	return schemaField{name: name, kind: "enum", values: values}
}
func optional(x schemaField) schemaField { x.nullable = true; return x }

var runFields = []schemaField{f("audit_id", "audit"), f("authorization_ref", "auth"), f("candidate", "c40"), f("package_sha256", "hash"), f("run_id", "hex32"), f("recorded_at_utc", "utc"), e("case_id", "SAME_SESSION_BOUNDARY")}
var bindingFields = []schemaField{f("signer_id", "signer"), e("scope", "Go"), f("audit_id", "audit"), f("run_id", "hex32"), e("case_id", "SAME_SESSION_BOUNDARY"), f("candidate", "c40"), f("package_sha256", "hash"), f("boundary_utc", "utc20"), f("created_utc", "utc"), f("public_key", "pk"), f("public_key_sha256", "hash")}
var providerStates = []string{"PROVIDER_CREDENTIALS_NOT_IN_POTENTIAL_FILE_SCOPE", "PROVIDER_CREDENTIAL_ROTATION_REQUIRED", "PROVIDER_CREDENTIAL_PROVENANCE_INCONCLUSIVE", "PROVIDER_CREDENTIAL_REPLACED_POST_INCIDENT"}
var providerEvents = []string{"GO_KEY_REVOKED", "GO_KEY_CREATED", "FRESH_GO_PROCESS_CREATED", "NATIVE_EPHEMERAL_INJECTION", "OLD_AUDIT_TREE_TERMINATED", "NO_FILE_CREDENTIAL_STORAGE", "NO_PROCESS_ENV_READ", "OR_ENV_UNSET", "OR_INACTIVE"}
var providerFactFields = []schemaField{f("receipt_sha256", "hash"), e("provider", "OPENCODE_GO", "OPENROUTER"), e("event", providerEvents...), f("event_utc", "utc"), e("authenticator", "AUTH_PROVIDER_ADMIN_V2", "AUTH_NATIVE_LAUNCHER_V2", "AUTH_PROCESS_SUPERVISOR_V2", "AUTH_OWNER_INVENTORY_V2"), e("read_scope", "REVOCATION_STATUS_ONLY", "NATIVE_ENV_METADATA_ONLY", "PROCESS_TREE_METADATA_ONLY", "FILE_PROVENANCE_METADATA_ONLY"), f("incident_sha256", "hash"), optional(f("process_ref", "hex32"))}
var requestFields = []schemaField{
	n("post_index", 1, 2), f("request_id", "reqid"), optional(f("core_uuid", "uuid")), optional(f("session_pseudo", "hash")), optional(n("generation", 0, 2147483647)), e("target", "OPENCODE_GO", "UNKNOWN"), optional(f("session_existed", "bool")), e("decision", "NEW_SESSION", "BINDING_REUSE", "UNKNOWN"), e("receipt_state", "COMPLETE", "PARTIAL", "MISSING", "INVALID", "UNKNOWN"), f("missing_flags", "flags"), optional(f("router_admission_utc", "utc20")), e("precision", "RFC3339_SECONDS"), f("router_interval", "interval"), f("dispatch_interval", "interval"), e("source", "CONTROL_RFC3339_SECONDS", "DISPATCH_RECEIPT"), e("kind", "DERIVED_SECOND_INTERVAL"), e("state", "VALID", "MISSING", "INVALID"), optional(f("dispatch_utc", "utc20")), e("current_band", "PEAK", "OFF_PEAK", "UNKNOWN"), optional(f("source_receipt_sha256", "hash")), e("status", "COMPLETED", "FAILED", "CANCELLED", "UNKNOWN"), e("commit", "YES", "NO", "UNKNOWN"), optional(f("error", "code")), optional(f("completion_utc", "utc")), n("actual_post", 0, 1), optional(n("retry_count", 0, 1)), optional(n("fallback_count", 0, 1)), optional(n("app_dispatch_count", 0, 1)), optional(n("source_upper", 0, 1)), optional(n("semantic_lower", 0, 1)), f("usage", "usage"), f("cost", "cost"), f("quota", "quota"), f("wire_ack", "null"), f("independent_wire_count", "null"),
}
var historyCases = [][2]string{{"GO_NEW_SESSION", "OPENCODE_GO"}, {"OR_NEW_SESSION", "OPENROUTER"}, {"OR_BOUNDARY", "OPENROUTER"}, {"GO_TOOL", "OPENCODE_GO"}, {"OR_TOOL", "OPENROUTER"}, {"GO_CANCEL", "OPENCODE_GO"}, {"OR_CANCEL", "OPENROUTER"}, {"GO_TUI", "OPENCODE_GO"}, {"OR_TUI", "OPENROUTER"}}
var symbolClasses = [][2]string{{"DISPATCH_RECEIPT", "DISPATCH_EVENT_TIME"}, {"SESSION_BAND_AT_RECEIPT", "SESSION_BAND_FROM_RECEIPT"}, {"STORE_STARTED_AT_MS", "STORE_EPOCH_MILLISECONDS"}, {"CONTROL_RFC3339_SECONDS", "CONTROL_SECOND_INTERVAL"}}
var reportChecks = []string{"CANONICAL_WIRE", "EXACT_MEMBERS", "SCHEMAS", "ARTIFACT_PINS", "NEW_GO_ED25519", "PRIOR_RECEIPTS", "PROVIDER_GO_GATE", "TIME_BOUNDARY"}

func ascii(s string) bool {
	for i := range s {
		if s[i] > 127 {
			return false
		}
	}
	return true
}
func uuid(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i := range s {
		if i == 8 || i == 13 || i == 18 || i == 23 {
			if s[i] != '-' {
				return false
			}
		} else if hexNibble(s[i]) < 0 {
			return false
		}
	}
	return true
}
func runtimeVersion(s, prefix string, max int) bool {
	if len(s) > max || !strings.HasPrefix(s, prefix) {
		return false
	}
	parts := strings.Split(strings.TrimPrefix(s, prefix), ".")
	if len(parts) != 3 {
		return false
	}
	for _, p := range parts {
		if p == "" {
			return false
		}
		for i := range p {
			if p[i] < '0' || p[i] > '9' {
				return false
			}
		}
	}
	return true
}
func fixedB64(s string, size int) bool {
	if len(s) != 4*((size+2)/3) {
		return false
	}
	for i := range s {
		if s[i] == '\r' || s[i] == '\n' {
			return false
		}
	}
	raw, err := base64.StdEncoding.Strict().DecodeString(s)
	return err == nil && len(raw) == size && base64.StdEncoding.EncodeToString(raw) == s
}
func primitive(x schemaField, v Value) bool {
	if x.nullable && v.IsNull() {
		return true
	}
	s := text(v)
	switch x.kind {
	case "null":
		return v.IsNull()
	case "bool":
		return v.tag == 2
	case "uint":
		return v.tag == 3 && v.u >= x.lo && v.u <= x.hi
	case "enum":
		if v.tag != 4 || !ascii(s) {
			return false
		}
		for _, a := range x.values {
			if s == a {
				return true
			}
		}
		return false
	case "hash":
		return v.tag == 4 && lowerHex(s, 64)
	case "c40":
		return v.tag == 4 && lowerHex(s, 40)
	case "hex32":
		return v.tag == 4 && lowerHex(s, 32)
	case "uuid":
		return v.tag == 4 && uuid(s)
	case "reqid":
		return v.tag == 4 && (lowerHex(s, 32) || uuid(s))
	case "audit":
		return v.tag == 4 && strings.HasPrefix(s, "AUDIT-") && lowerHex(strings.TrimPrefix(s, "AUDIT-"), 32)
	case "signer":
		return v.tag == 4 && strings.HasPrefix(s, "audit-run-") && lowerHex(strings.TrimPrefix(s, "audit-run-"), 32)
	case "auth":
		return v.tag == 4 && auth(s)
	case "utc":
		return v.tag == 4 && utc(s)
	case "utc20":
		return v.tag == 4 && len(s) == 20 && utc(s)
	case "pk":
		return v.tag == 4 && fixedB64(s, 32)
	case "sig":
		return v.tag == 4 && fixedB64(s, 64)
	case "code":
		return v.tag == 4 && validCode(Code(s))
	case "python":
		return v.tag == 4 && runtimeVersion(s, "cpython-", 40)
	case "go":
		return v.tag == 4 && runtimeVersion(s, "go", 32)
	case "ascii":
		return v.tag == 4 && ascii(s) && uint64(len(s)) >= x.lo && uint64(len(s)) <= x.hi
	case "version":
		return v.tag == 4 && version(s)
	default:
		return block(x.kind, v)
	}
}
func fields(v Value, ff []schemaField) bool {
	if v.tag != 6 || len(v.o) != len(ff) {
		return false
	}
	for _, x := range ff {
		w, ok := v.o[x.name]
		if !ok || !primitive(x, w) {
			return false
		}
	}
	return true
}
func items(v Value, kind string, lo, hi int) bool {
	if v.tag != 5 || len(v.a) < lo || len(v.a) > hi {
		return false
	}
	for _, x := range v.a {
		if !primitive(f("", kind), x) {
			return false
		}
	}
	return true
}
func sortedUnique(v Value) bool {
	if v.tag != 5 {
		return false
	}
	last := ""
	for _, x := range v.a {
		if x.tag != 4 || x.s <= last {
			return false
		}
		last = x.s
	}
	return true
}
func unique(v Value, key string) bool {
	seen := map[string]bool{}
	for _, x := range v.a {
		s := text(x)
		if key != "" {
			s = text(x.o[key])
		}
		if seen[s] {
			return false
		}
		seen[s] = true
	}
	return true
}
func sum(v Value) uint64 {
	s := uint64(0)
	for _, x := range v.a {
		s += x.u
	}
	return s
}
func same(a, b Value) bool {
	// Used only on validated scalar fields; no JSON/reflection equality shortcut.
	return a.tag == b.tag && a.u == b.u && a.b == b.b && a.s == b.s
}

func block(kind string, v Value) bool {
	o := v.o
	switch kind {
	case "interval":
		return fields(v, []schemaField{optional(f("lower", "utc20")), optional(f("upper", "utc20"))})
	case "usage":
		if !fields(v, []schemaField{e("state", "COMPLETE", "PARTIAL", "MISSING", "INVALID", "UNKNOWN"), optional(n("prompt_tokens", 0, 262144)), optional(n("completion_tokens", 0, 32768)), optional(n("total_tokens", 0, 294912)), optional(n("cache_tokens", 0, 262144))}) {
			return false
		}
		s := text(o["state"])
		if s == "COMPLETE" {
			return !o["prompt_tokens"].IsNull() && !o["completion_tokens"].IsNull() && !o["total_tokens"].IsNull() && !o["cache_tokens"].IsNull() && o["total_tokens"].u == o["prompt_tokens"].u+o["completion_tokens"].u && o["cache_tokens"].u <= o["prompt_tokens"].u
		}
		if s != "PARTIAL" {
			for _, k := range []string{"prompt_tokens", "completion_tokens", "total_tokens", "cache_tokens"} {
				if !o[k].IsNull() {
					return false
				}
			}
		}
		return true
	case "cost":
		if !fields(v, []schemaField{e("state", "COMPLETE", "PARTIAL", "MISSING", "INVALID", "UNKNOWN"), optional(n("cost_nano", 0, 1000000000)), f("observed", "bool")}) {
			return false
		}
		present := !o["cost_nano"].IsNull()
		state := text(o["state"])
		return o["observed"].b == present && present == (state == "COMPLETE" || state == "PARTIAL")
	case "quota":
		if !fields(v, []schemaField{e("state", "COMPLETE", "PARTIAL", "MISSING", "INVALID", "UNKNOWN"), optional(n("quota_units", 0, 294912)), e("units", "TOKEN_COUNTS", "UNKNOWN"), f("observed", "bool")}) {
			return false
		}
		present := !o["quota_units"].IsNull()
		state := text(o["state"])
		units := "UNKNOWN"
		if present {
			units = "TOKEN_COUNTS"
		}
		return o["observed"].b == present && present == (state == "COMPLETE" || state == "PARTIAL") && text(o["units"]) == units
	case "flags":
		if !items(v, "flag", 0, 16) {
			return false
		}
		return sortedUnique(v)
	case "flag":
		return primitive(e("", "CORE_EPOCH", "SESSION_HMAC", "GENERATION", "SESSION_EXISTED", "TARGET", "DECISION_REASON", "ROUTER_ADMISSION", "DISPATCH_UTC", "CURRENT_BAND", "SOURCE_RECEIPT", "UTC_COMPLETE", "RETRY_COUNT", "FALLBACK_COUNT", "APP_DISPATCH_COUNT"), v)
	case "request":
		return fields(v, requestFields) && (text(o["receipt_state"]) != "COMPLETE" || len(o["missing_flags"].a) == 0)
	case "request_receipt":
		ff := append(append([]schemaField(nil), runFields...), requestFields[:len(requestFields)-2]...)
		return fields(v, ff) && (text(o["receipt_state"]) != "COMPLETE" || len(o["missing_flags"].a) == 0)
	case "requests":
		return items(v, "request", 1, 2)
	case "counts":
		return v.tag == 5 && len(v.a) <= 3 && countItems(v)
	case "hashes":
		return items(v, "hash", 0, 32)
	case "inventory":
		return items(v, "hash", 1, 16)
	case "source_proof":
		return fields(v, []schemaField{e("symbol", "DISPATCH_RECEIPT", "SESSION_BAND_AT_RECEIPT", "STORE_STARTED_AT_MS", "CONTROL_RFC3339_SECONDS"), f("blob_sha256", "hash"), n("line_start", 1, 1000000), n("line_end", 1, 1000000), e("class", "DISPATCH_EVENT_TIME", "SESSION_BAND_FROM_RECEIPT", "STORE_EPOCH_MILLISECONDS", "CONTROL_SECOND_INTERVAL")}) && o["line_start"].u <= o["line_end"].u
	case "source_proofs":
		if !items(v, "source_proof", 4, 4) {
			return false
		}
		for i, p := range v.a {
			if text(p.o["symbol"]) != symbolClasses[i][0] || text(p.o["class"]) != symbolClasses[i][1] {
				return false
			}
		}
		return true
	case "history_entry":
		return fields(v, []schemaField{n("ordinal", 1, 9), e("case", "GO_NEW_SESSION", "OR_NEW_SESSION", "OR_BOUNDARY", "GO_TOOL", "OR_TOOL", "GO_CANCEL", "OR_CANCEL", "GO_TUI", "OR_TUI"), e("target", "OPENCODE_GO", "OPENROUTER"), f("record_sha256", "hash"), f("original_signature_receipt_sha256", "hash"), f("verification_receipt_sha256", "hash"), f("time_utc", "utc"), e("result", "PASS"), e("scheme", "LEGACY_HMAC_RECEIPT_ONLY")})
	case "history_entries":
		if !items(v, "history_entry", 9, 9) {
			return false
		}
		return historyOrder(v)
	case "legacy_anchor":
		return fields(v, []schemaField{n("ordinal", 1, 9), e("case", "GO_NEW_SESSION", "OR_NEW_SESSION", "OR_BOUNDARY", "GO_TOOL", "OR_TOOL", "GO_CANCEL", "OR_CANCEL", "GO_TUI", "OR_TUI"), e("target", "OPENCODE_GO", "OPENROUTER"), f("record_sha256", "hash"), f("original_signature_receipt_sha256", "hash"), f("verification_receipt_sha256", "hash"), f("time_utc", "utc"), f("candidate", "c40"), f("package_sha256", "hash")})
	case "gate":
		return fields(v, []schemaField{n("gate", 1, 8), e("state", "PASS", "PENDING", "REJECT"), f("proof", "hash")})
	case "gates":
		if !items(v, "gate", 8, 8) {
			return false
		}
		for i, x := range v.a {
			if x.o["gate"].u != uint64(i+1) {
				return false
			}
		}
		return true
	case "provider_binding":
		return fields(v, providerFactFields) && processRef(v)
	case "provider_proof":
		return fields(v, append(append([]schemaField(nil), providerFactFields...), f("proof_id", "hex32"))) && processRef(v)
	case "provider_proofs":
		return items(v, "provider_proof", 0, 32)
	case "provider_state":
		return fields(v, []schemaField{e("provider", "OPENCODE_GO", "OPENROUTER"), e("state", providerStates...), e("source_type", "ENV_ONLY", "FILE", "MIXED", "UNKNOWN"), f("proof_refs", "hashes"), e("evidence_scope", "GO_FILE_ENV_PROCESS", "GO_REPLACEMENT_CHAIN", "OR_INACTIVE_ONLY", "UNKNOWN")}) && unique(o["proof_refs"], "")
	case "provider_states":
		return items(v, "provider_state", 2, 2) && text(v.a[0].o["provider"]) == "OPENCODE_GO" && text(v.a[1].o["provider"]) == "OPENROUTER"
	case "binding":
		return fields(v, bindingFields)
	case "signature_proof":
		ff := append([]schemaField(nil), bindingFields[:len(bindingFields)-1]...)
		ff = append(ff, e("payload_name", "cumulative-ledger.json", "go-boundary.json"), e("algorithm", "ED25519_PURE"), f("payload_sha256", "hash"), f("signature", "sig"))
		return fields(v, ff)
	case "signature_proofs":
		return items(v, "signature_proof", 2, 2) && text(v.a[0].o["payload_name"]) == "cumulative-ledger.json" && text(v.a[1].o["payload_name"]) == "go-boundary.json"
	case "report_check":
		return fields(v, []schemaField{e("check", reportChecks...), e("result", "PASS", "REJECT", "NOT_APPLICABLE")})
	case "report_checks":
		if !items(v, "report_check", 8, 8) {
			return false
		}
		for i, x := range v.a {
			if text(x.o["check"]) != reportChecks[i] {
				return false
			}
		}
		return true
	case "codes":
		return items(v, "code", 0, 32)
	case "manifest_entry":
		return fields(v, []schemaField{f("logical_name", "role"), f("relative_path", "role"), f("sha256", "hash"), n("byte_size", 2, 262144), e("media_type", "application/json"), f("schema_id", "role_schema"), f("purpose", "role_purpose"), e("sensitivity", "sanitized"), f("source_record_sha256", "hash"), f("candidate", "c40"), f("package_sha256", "hash"), f("authorization_ref", "auth")})
	case "manifest_entries":
		return items(v, "manifest_entry", 1, 32)
	case "role":
		s, p := role(text(v))
		return v.tag == 4 && s != "" && p != ""
	case "role_schema", "role_purpose":
		if v.tag != 4 {
			return false
		}
		for _, name := range append(profileNames("SYNTHETIC"), profileNames("GO_BOUNDARY")...) {
			s, p := role(name)
			if kind == "role_schema" && v.s == s || kind == "role_purpose" && v.s == p {
				return true
			}
		}
		return false
	case "expected_build", "observation":
		ff := []schemaField{f("verifier_source_sha256", "hash"), f("verifier_executable_sha256", "hash"), f("toolchain_manifest_sha256", "hash"), f("dependencies_manifest_sha256", "hash"), f("build_input_sha256", "hash"), f("go_version", "go"), e("platform_os", "darwin", "linux"), e("platform_arch", "arm64", "amd64"), e("build_mode", "exe"), n("cgo_enabled", 0, 0)}
		if kind == "expected_build" {
			ff[5] = e("go_version", "go1.24.5")
		}
		return fields(v, ff)
	case "signer_provenance":
		return ValidateDocument("HAI_ED25519_SIGNER_PROVENANCE_V3", v) == ""
	case "replacement":
		return ValidateDocument("HAI_PROVIDER_REPLACEMENT_AUTHORITY_V2", v) == ""
	case "predecessor":
		return ValidateDocument("HAI_LEDGER_PREDECESSOR_V2", v) == ""
	case "phase_record":
		return ValidateDocument("HAI_LEDGER_PHASE_RECORD_V2", v) == ""
	case "phase_records":
		return items(v, "phase_record", 0, 32) && unique(v, "record_sha256")
	case "provider_bindings":
		return items(v, "provider_binding", 0, 32) && unique(v, "receipt_sha256")
	case "request_receipts":
		if !items(v, "request_receipt", 0, 2) || !unique(v, "request_id") {
			return false
		}
		seen := [3]bool{}
		for _, r := range v.a {
			i := r.o["post_index"].u
			if seen[i] {
				return false
			}
			seen[i] = true
		}
		return true
	case "legacy_anchors":
		return v.tag == 5 && (len(v.a) == 0 || (items(v, "legacy_anchor", 9, 9) && historyOrder(v)))
	case "incident_approval":
		return fields(v, []schemaField{f("gate_records", "gate_records"), f("inventory_records", "inventory_records"), f("human_receipt", "human_receipt")})
	case "gate_record":
		return ValidateDocument("HAI_GATE_APPROVAL_V2", v) == ""
	case "gate_records":
		if !items(v, "gate_record", 8, 8) || !unique(v, "proof") {
			return false
		}
		for i, g := range v.a {
			if g.o["gate"].u != uint64(i+1) {
				return false
			}
		}
		return true
	case "inventory_record":
		return ValidateDocument("HAI_INVENTORY_APPROVAL_V2", v) == ""
	case "inventory_records":
		return items(v, "inventory_record", 1, 16) && unique(v, "inventory_ref")
	case "human_receipt":
		return ValidateDocument("HAI_HUMAN_RECEIPT_V2", v) == ""
	case "source_clock":
		return ValidateDocument("HAI_SOURCE_CLOCK_AUTHORITY_V2", v) == ""
	case "clock_authority":
		return fields(v, []schemaField{f("boundary_utc", "utc20"), n("weekday", 0, 6), e("band", "PEAK", "OFF_PEAK"), f("source_clock", "source_clock")})
	}
	return false
}
func countItems(v Value) bool {
	for _, x := range v.a {
		if !primitive(n("", 1, 2), x) {
			return false
		}
	}
	return true
}
func version(s string) bool {
	if len(s) < 3 || len(s) > 32 {
		return false
	}
	i := 0
	groups := 0
	for {
		start := i
		for i < len(s) && s[i] >= '0' && s[i] <= '9' {
			i++
		}
		if i-start < 1 || i-start > 3 {
			return false
		}
		groups++
		if i >= len(s) || s[i] != '.' {
			break
		}
		i++
		if groups >= 4 {
			return false
		}
	}
	if groups < 2 {
		return false
	}
	if i == len(s) {
		return true
	}
	start := i
	for i < len(s) && s[i] >= 'a' && s[i] <= 'z' {
		i++
	}
	if i-start < 1 || i-start > 4 {
		return false
	}
	start = i
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		i++
	}
	return i == len(s) && i-start >= 1 && i-start <= 3
}
func validCode(c Code) bool {
	switch c {
	case ESchema, ECanonical, EDigest, EBounds, ELink, ESourceChanged, ECredentialPattern, ESignature, EVerifierIdentity, EProvenance, ETimePrecision, EReviewPending, EArchitectureFailure, EProduct, EWindowMissed, EEngineError, ECandidateInvalidated, ECleanupCustody, EUpstreamTransient, EUpstreamAuth, EHarness, ECancelled, EUnknown:
		return true
	}
	return false
}
func historyOrder(v Value) bool {
	for i, x := range v.a {
		if x.o["ordinal"].u != uint64(i+1) || text(x.o["case"]) != historyCases[i][0] || text(x.o["target"]) != historyCases[i][1] {
			return false
		}
	}
	return true
}
func processRef(v Value) bool {
	event := text(v.o["event"])
	required := event == "GO_KEY_REVOKED" || event == "GO_KEY_CREATED" || event == "FRESH_GO_PROCESS_CREATED" || event == "NATIVE_EPHEMERAL_INJECTION" || event == "OLD_AUDIT_TREE_TERMINATED"
	return required != v.o["process_ref"].IsNull()
}

func ValidateDocument(schemaID string, v Value) Code {
	var ff []schemaField
	switch schemaID {
	case "SYNTHETIC_A_V2":
		ff = []schemaField{e("fixture", "a")}
	case "SYNTHETIC_B_V2":
		ff = []schemaField{e("fixture", "b")}
	case "HAI_MANIFEST_V2":
		if !fields(v, []schemaField{n("manifest_version", 2, 2), f("audit_id", "audit"), f("created_at_utc", "utc"), f("candidate", "c40"), f("package_sha256", "hash"), f("authorization_ref", "auth"), e("profile", "SYNTHETIC", "INCIDENT", "GO_BOUNDARY"), e("schema_id", "HAI_MANIFEST_V2"), e("closure_scheme", "EXTERNAL_CJ_BASE64_V2"), f("files", "manifest_entries"), n("total_files", 1, 32), n("total_bytes", 2, 2097152)}) {
			return ESchema
		}
		return validateManifest(v)
	case "CANDIDATE_IDENTITY_V2":
		ff = []schemaField{f("candidate", "c40"), f("package_sha256", "hash"), f("authorization_ref", "auth"), e("status", "C_UNCHANGED"), n("baseline_go", 5, 5), n("baseline_or", 7, 7), n("reserve_micro", 630784, 630784), f("prior_index_sha256", "hash")}
	case "HISTORICAL_INDEX_V2":
		ff = []schemaField{f("candidate", "c40"), f("package_sha256", "hash"), f("prior_ledger_sha256", "hash"), n("prior_pass_count", 9, 9), f("entries", "history_entries")}
	case "SOURCE_CLOCK_PROVENANCE_V2", "HAI_SOURCE_CLOCK_AUTHORITY_V2":
		ff = []schemaField{f("candidate", "c40"), f("package_sha256", "hash"), f("human_source_review_binding", "hash"), f("proofs", "source_proofs")}
	case "INCIDENT_CLOSURE_V2":
		ff = []schemaField{f("audit_id", "audit"), f("incident_anchor", "hash"), e("state", "PENDING_HARD_AUDIT_ISOLATION", "AUDIT_SCOPE_INCIDENT_CONTAINED"), f("gates", "gates"), f("local_inventory_complete", "bool"), f("historical_scope_classified", "bool"), f("inventory", "inventory"), e("go_state", providerStates...), e("or_state", providerStates...), e("or_policy", "INACTIVE_NATIVE_UNSET_ONLY")}
	case "PROVIDER_PROVENANCE_V2":
		ff = []schemaField{f("audit_id", "audit"), f("incident_utc", "utc"), f("states", "provider_states"), f("proofs", "provider_proofs")}
	case "GO_BOUNDARY_V2":
		ff = append(append([]schemaField(nil), runFields...), e("target", "OPENCODE_GO"), f("boundary_utc", "utc20"), optional(f("core_epoch", "uuid")), optional(f("session_hmac", "hash")), optional(f("session_created_utc", "utc")), n("ttl_seconds", 86400, 86400), n("pair_attempt", 1, 3), n("provider_post_count", 1, 2), n("cumulative_go", 6, 11), f("requests", "requests"), e("observation", "COMPLETE", "INCOMPLETE", "PRODUCT_FAILURE"))
	case "CUMULATIVE_LEDGER_V2":
		ff = append(append([]schemaField(nil), runFields...), f("prior_ledger_sha256", "hash"), f("nine_index_sha256", "hash"), f("latest_pair_payload_sha256", "hash"), n("baseline_go", 5, 5), n("baseline_or", 7, 7), n("new_go", 0, 6), n("new_or", 0, 0), n("cumulative_go", 5, 11), n("cumulative_or", 7, 7), n("attempts", 0, 3), f("pair_post_counts", "counts"), f("phase_chain", "hashes"), n("prior_pass_count", 9, 9), n("reserve_micro", 630784, 630784), n("or_known_nano", 1922480, 1922480), n("or_known_count", 6, 6), n("or_unknown_count", 1, 1), f("actual_or", "null"), n("go_known_count", 0, 6), n("go_unknown_count", 5, 11), optional(n("go_known_nano", 0, 1000000000)), e("go_cost_state", "NO_KNOWN_COST", "KNOWN_SUBTOTAL"), f("actual_go", "null"), e("quota_units", "TOKEN_COUNTS", "UNKNOWN"))
	case "ED25519_SIGNATURES_V2":
		ff = append(append([]schemaField(nil), bindingFields...), f("proofs", "signature_proofs"))
	case "HAI_GATE_APPROVAL_V2":
		ff = []schemaField{n("gate", 1, 8), e("state", "PASS", "PENDING", "REJECT"), f("proof", "hash"), e("purpose", "INCIDENT_CONTAINMENT_GATE"), f("audit_id", "audit"), f("incident_anchor", "hash")}
	case "HAI_INVENTORY_APPROVAL_V2":
		ff = []schemaField{f("inventory_ref", "hash"), e("purpose", "INCIDENT_CONTAINMENT_INVENTORY"), f("audit_id", "audit"), f("incident_anchor", "hash")}
	case "HAI_HUMAN_RECEIPT_V2":
		ff = []schemaField{f("reviewer_id", "hex32"), f("input_sha256", "hash"), e("approval_scope", "ARCHITECTURE", "TOOL_SOURCE", "INCIDENT_EVIDENCE", "GO_EVIDENCE"), e("independence", "AUTHOR_INDEPENDENT"), e("verdict", "APPROVE", "REQUEST_CHANGES", "PASS", "INCONCLUSIVE", "FAIL"), n("critical", 0, 32), n("important", 0, 32), f("decision_utc", "utc"), f("findings", "codes")}
	case "HAI_LEDGER_PREDECESSOR_V2":
		ff = []schemaField{f("ledger_sha256", "hash"), f("audit_id", "audit"), f("candidate", "c40"), f("package_sha256", "hash"), f("run_id", "hex32"), n("cumulative_go", 5, 11), n("cumulative_or", 7, 7), n("attempts", 0, 3), n("known_count", 0, 11), optional(n("known_nano", 0, 1000000000)), f("pair_post_counts", "counts"), f("phase_chain", "hashes")}
	case "HAI_LEDGER_PHASE_RECORD_V2":
		ff = []schemaField{f("record_sha256", "hash"), e("phase", "PAIR_ATTEMPT"), f("audit_id", "audit"), f("candidate", "c40"), f("package_sha256", "hash"), n("new_go", 0, 6), n("new_or", 0, 0), n("attempts", 0, 3), f("pair_post_counts", "counts")}
	case "HAI_PROVIDER_REPLACEMENT_AUTHORITY_V2":
		ff = []schemaField{f("audit_id", "audit"), f("incident_utc", "utc"), f("incident_sha256", "hash"), f("process_ref", "hex32"), f("old_auditor_tree_ref", "hex32"), f("key_revoked_receipt_sha256", "hash"), f("key_created_receipt_sha256", "hash"), e("subject_relationship", "SUCCESSOR_FRESH_PROCESS_OF_CREATED_KEY"), e("persistence_assessment", "NO_FILE_CREDENTIAL_PERSISTENCE"), f("swap_assessed", "bool"), f("native_policy_persisted", "bool")}
	case "HAI_VERIFIER_REPORT_V2":
		ff = []schemaField{e("schema_id", "HAI_VERIFIER_REPORT_V2"), f("verifier_source_sha256", "hash"), f("script_sha256", "hash"), f("verifier_executable_sha256", "hash"), f("interpreter_sha256", "hash"), f("dependencies_manifest_sha256", "hash"), e("verifier_version", "HAIV-2.0.0"), e("execution_kind", "CPYTHON_SCRIPT"), f("runtime_version", "python"), e("platform_os", "darwin", "linux", "windows"), e("platform_arch", "arm64", "amd64"), optional(f("manifest_sha256", "hash")), e("manifest_state", "VALID", "MISSING", "INVALID"), f("input_digest", "hash"), f("report_sha256", "hash"), n("exit_code", 0, 3), e("result", "PASS", "REJECT", "ENGINE_ERROR"), f("checks", "report_checks"), f("error_codes", "codes")}
	case "HAI_GO_VERIFIER_REPORT_V3":
		ff = []schemaField{e("schema_id", "HAI_GO_VERIFIER_REPORT_V3"), optional(f("verifier_source_sha256", "hash")), f("script_sha256", "null"), optional(f("verifier_executable_sha256", "hash")), f("interpreter_sha256", "null"), optional(f("dependencies_manifest_sha256", "hash")), optional(f("toolchain_manifest_sha256", "hash")), optional(f("build_input_sha256", "hash")), optional(f("registry_sha256", "hash")), e("verifier_version", "HAIV-3.0.0"), e("execution_kind", "GO_NATIVE_BINARY"), optional(f("runtime_version", "go")), optional(e("platform_os", "darwin", "linux")), optional(e("platform_arch", "arm64", "amd64")), e("identity_origin", "EXTERNAL_LAUNCHER_ATTESTATION"), e("identity_state", "MATCHED", "MISSING", "MISMATCHED"), e("admission_scope", "SEMANTIC_ONLY"), optional(f("manifest_sha256", "hash")), e("manifest_state", "VALID", "MISSING", "INVALID"), f("input_digest", "hash"), f("report_sha256", "hash"), n("exit_code", 0, 3), e("result", "PASS", "REJECT", "ENGINE_ERROR"), f("checks", "report_checks"), f("error_codes", "codes")}
	case "HAI_GO_REGISTRY_V3":
		ff = []schemaField{e("schema_id", "HAI_GO_REGISTRY_V3"), f("expected_build", "expected_build"), optional(f("manifest_sha256", "hash")), optional(f("input_sha256", "hash")), optional(f("signature_binding", "binding")), optional(f("signer_provenance", "signer_provenance")), f("provider_bindings", "provider_bindings"), optional(f("replacement_authority", "replacement")), optional(f("incident_utc", "utc")), optional(f("incident_sha256", "hash")), f("legacy_anchors", "legacy_anchors"), optional(f("incident_approval", "incident_approval")), optional(f("clock_authority", "clock_authority")), f("request_receipts", "request_receipts"), optional(f("ledger_history_anchor", "predecessor")), optional(f("ledger_predecessor", "predecessor")), f("ledger_phase_records", "phase_records"), optional(f("ledger_nine_index_sha256", "hash"))}
	case "HAI_ED25519_SIGNER_PROVENANCE_V3":
		ff = []schemaField{e("schema_id", "HAI_ED25519_SIGNER_PROVENANCE_V3"), f("public_binding", "binding"), f("producer_source_sha256", "hash"), f("source_evidence_sha256", "hash"), f("production_receipt_sha256", "hash"), e("generation_api", "crypto/ed25519.GenerateKey"), e("key_lifecycle", "EXTERNAL_EPHEMERAL_RUN_SIGNER")}
	case "HAI_GO_LAUNCH_CONTROL_V3":
		ff = []schemaField{e("schema_id", "HAI_GO_LAUNCH_CONTROL_V3"), f("registry_sha256", "hash"), optional(f("observation", "observation"))}
	default:
		return ESchema
	}
	if !fields(v, ff) {
		return ESchema
	}
	o := v.o
	switch schemaID {
	case "HAI_GO_VERIFIER_REPORT_V3":
		return validateGoReport(v)
	case "INCIDENT_CLOSURE_V2":
		if text(o["state"]) == "AUDIT_SCOPE_INCIDENT_CONTAINED" {
			if !o["local_inventory_complete"].b || !o["historical_scope_classified"].b {
				return ESchema
			}
			for _, g := range o["gates"].a {
				if text(g.o["state"]) != "PASS" {
					return ESchema
				}
			}
		}
	case "CUMULATIVE_LEDGER_V2":
		if uint64(len(o["pair_post_counts"].a)) != o["attempts"].u || sum(o["pair_post_counts"]) != o["new_go"].u+o["new_or"].u || o["cumulative_go"].u != 5+o["new_go"].u || o["go_known_count"].u+o["go_unknown_count"].u != o["cumulative_go"].u {
			return ESchema
		}
		known := o["go_known_count"].u != 0
		state := "NO_KNOWN_COST"
		if known {
			state = "KNOWN_SUBTOTAL"
		}
		if known == o["go_known_nano"].IsNull() || text(o["go_cost_state"]) != state {
			return ESchema
		}
	case "HAI_LEDGER_PREDECESSOR_V2":
		if uint64(len(o["pair_post_counts"].a)) != o["attempts"].u || (o["known_count"].u == 0) != o["known_nano"].IsNull() {
			return ESchema
		}
	case "HAI_LEDGER_PHASE_RECORD_V2":
		if uint64(len(o["pair_post_counts"].a)) != o["attempts"].u || sum(o["pair_post_counts"]) != o["new_go"].u+o["new_or"].u {
			return ESchema
		}
	case "ED25519_SIGNATURES_V2":
		for _, p := range o["proofs"].a {
			for _, x := range bindingFields[:len(bindingFields)-1] {
				if !same(o[x.name], p.o[x.name]) {
					return ESchema
				}
			}
		}
	case "HAI_VERIFIER_REPORT_V2":
		expected := uint64(0)
		if text(o["result"]) == "REJECT" {
			expected = 2
		}
		if text(o["result"]) == "ENGINE_ERROR" {
			expected = 3
		}
		if o["exit_code"].u != expected || !sortedUnique(o["error_codes"]) {
			return ESchema
		}
		if _, c := EncodeCJ2(v, ReportLimits); c != "" {
			return ESchema
		}
	}
	return ""
}

// Closed value/hash consistency only. Independent expected pins, OS exit and
// evidence custody are checked by the launcher, never inferred from this hash.
func validateGoReport(v Value) Code {
	o := v.o
	codes := o["error_codes"]
	if !sortedUnique(codes) || (text(o["manifest_state"]) == "VALID") == o["manifest_sha256"].IsNull() {
		return ESchema
	}
	identityError, engineError := false, false
	for _, c := range codes.a {
		identityError = identityError || c.s == string(EVerifierIdentity)
		engineError = engineError || c.s == string(EEngineError)
	}
	observed := []string{"verifier_source_sha256", "verifier_executable_sha256", "dependencies_manifest_sha256", "toolchain_manifest_sha256", "build_input_sha256", "runtime_version", "platform_os", "platform_arch"}
	switch text(o["identity_state"]) {
	case "MATCHED":
		if identityError || o["registry_sha256"].IsNull() || text(o["runtime_version"]) != "go1.24.5" {
			return ESchema
		}
		for _, k := range observed {
			if o[k].IsNull() {
				return ESchema
			}
		}
	case "MISSING":
		for _, k := range observed {
			if !o[k].IsNull() {
				return ESchema
			}
		}
		if !o["registry_sha256"].IsNull() && !identityError {
			return ESchema
		}
	case "MISMATCHED":
		if o["registry_sha256"].IsNull() || !identityError {
			return ESchema
		}
	}
	if o["registry_sha256"].IsNull() {
		if text(o["identity_state"]) != "MISSING" || text(o["manifest_state"]) != "MISSING" || len(codes.a) != 1 {
			return ESchema
		}
		switch Code(codes.a[0].s) {
		case ESchema, EDigest, EBounds, EEngineError:
		default:
			return ESchema
		}
		for _, c := range o["checks"].a {
			if text(c.o["result"]) != "NOT_APPLICABLE" {
				return ESchema
			}
		}
	}
	result, exit := text(o["result"]), o["exit_code"].u
	switch result {
	case "PASS":
		if exit != 0 || len(codes.a) != 0 || text(o["identity_state"]) != "MATCHED" || text(o["manifest_state"]) != "VALID" {
			return ESchema
		}
		for i, c := range o["checks"].a {
			if text(c.o["result"]) == "REJECT" || i < 4 && text(c.o["result"]) != "PASS" {
				return ESchema
			}
		}
	case "REJECT":
		if exit != 2 || len(codes.a) == 0 || engineError {
			return ESchema
		}
	case "ENGINE_ERROR":
		if exit != 3 || !engineError {
			return ESchema
		}
	}
	body := v.clone().o
	delete(body, "report_sha256")
	raw, code := EncodeCJ2(ObjectValue(body), Limits{65536, 32, 262144})
	if code != "" {
		return EBounds
	}
	// Including the digest field must also remain inside the normative cap.
	if _, code = EncodeCJ2(v, Limits{65536, 32, 262144}); code != "" {
		return EBounds
	}
	d := sha256.Sum256(append([]byte("HARD_AUDIT_VERIFIER_REPORT_V2\x00"), raw...))
	if hex.EncodeToString(d[:]) != text(o["report_sha256"]) {
		return EDigest
	}
	return ""
}
func ValidateTemplate(t ManifestTemplate) Code {
	if !primitive(f("", "audit"), StringValue(t.AuditID)) || !utc(t.CreatedAtUTC) || !lowerHex(t.Candidate, 40) || !auth(t.AuthorizationRef) || len(profileNames(t.Profile)) == 0 {
		return ESchema
	}
	return ""
}

// Copies prevent callers from mutating the frozen role/profile inventories.
func RoleTable() map[string][2]string {
	r := map[string][2]string{}
	for _, p := range []string{"SYNTHETIC", "GO_BOUNDARY"} {
		for _, name := range profileNames(p) {
			s, u := role(name)
			r[name] = [2]string{s, u}
		}
	}
	return r
}
func ProfileMembers(profile string) []string { return profileNames(profile) }
func SchemaIDs() []string {
	return []string{"SYNTHETIC_A_V2", "SYNTHETIC_B_V2", "HAI_MANIFEST_V2", "CANDIDATE_IDENTITY_V2", "HISTORICAL_INDEX_V2", "SOURCE_CLOCK_PROVENANCE_V2", "INCIDENT_CLOSURE_V2", "CUMULATIVE_LEDGER_V2", "GO_BOUNDARY_V2", "ED25519_SIGNATURES_V2", "PROVIDER_PROVENANCE_V2", "HAI_VERIFIER_REPORT_V2", "HAI_HUMAN_RECEIPT_V2", "HAI_GATE_APPROVAL_V2", "HAI_INVENTORY_APPROVAL_V2", "HAI_SOURCE_CLOCK_AUTHORITY_V2", "HAI_LEDGER_PREDECESSOR_V2", "HAI_LEDGER_PHASE_RECORD_V2", "HAI_PROVIDER_REPLACEMENT_AUTHORITY_V2"}
}

// Concrete wire values for consumers AFTER ValidateDocument. These structs are
// not decoders/validators: direct stdlib Unmarshal alone is never admission.
// Nullable slots use pointers so unknown/null is not silently a known zero.
type SyntheticDocument struct {
	Fixture string `json:"fixture"`
}
type ManifestEntry struct {
	LogicalName        string `json:"logical_name"`
	RelativePath       string `json:"relative_path"`
	SHA256             string `json:"sha256"`
	ByteSize           uint64 `json:"byte_size"`
	MediaType          string `json:"media_type"`
	SchemaID           string `json:"schema_id"`
	Purpose            string `json:"purpose"`
	Sensitivity        string `json:"sensitivity"`
	SourceRecordSHA256 string `json:"source_record_sha256"`
	Candidate          string `json:"candidate"`
	PackageSHA256      string `json:"package_sha256"`
	AuthorizationRef   string `json:"authorization_ref"`
}
type ManifestDocument struct {
	ManifestVersion  uint64          `json:"manifest_version"`
	AuditID          string          `json:"audit_id"`
	CreatedAtUTC     string          `json:"created_at_utc"`
	Candidate        string          `json:"candidate"`
	PackageSHA256    string          `json:"package_sha256"`
	AuthorizationRef string          `json:"authorization_ref"`
	Profile          string          `json:"profile"`
	SchemaID         string          `json:"schema_id"`
	ClosureScheme    string          `json:"closure_scheme"`
	Files            []ManifestEntry `json:"files"`
	TotalFiles       uint64          `json:"total_files"`
	TotalBytes       uint64          `json:"total_bytes"`
}
type CandidateIdentity struct {
	Candidate        string `json:"candidate"`
	PackageSHA256    string `json:"package_sha256"`
	AuthorizationRef string `json:"authorization_ref"`
	Status           string `json:"status"`
	BaselineGo       uint64 `json:"baseline_go"`
	BaselineOR       uint64 `json:"baseline_or"`
	ReserveMicro     uint64 `json:"reserve_micro"`
	PriorIndexSHA256 string `json:"prior_index_sha256"`
}
type HistoryEntry struct {
	Ordinal                        uint64 `json:"ordinal"`
	Case                           string `json:"case"`
	Target                         string `json:"target"`
	RecordSHA256                   string `json:"record_sha256"`
	OriginalSignatureReceiptSHA256 string `json:"original_signature_receipt_sha256"`
	VerificationReceiptSHA256      string `json:"verification_receipt_sha256"`
	TimeUTC                        string `json:"time_utc"`
	Result                         string `json:"result"`
	Scheme                         string `json:"scheme"`
}
type HistoricalIndex struct {
	Candidate         string         `json:"candidate"`
	PackageSHA256     string         `json:"package_sha256"`
	PriorLedgerSHA256 string         `json:"prior_ledger_sha256"`
	PriorPassCount    uint64         `json:"prior_pass_count"`
	Entries           []HistoryEntry `json:"entries"`
}
type SourceProof struct {
	Symbol     string `json:"symbol"`
	BlobSHA256 string `json:"blob_sha256"`
	LineStart  uint64 `json:"line_start"`
	LineEnd    uint64 `json:"line_end"`
	Class      string `json:"class"`
}
type SourceClockProvenance struct {
	Candidate                string        `json:"candidate"`
	PackageSHA256            string        `json:"package_sha256"`
	HumanSourceReviewBinding string        `json:"human_source_review_binding"`
	Proofs                   []SourceProof `json:"proofs"`
}
type Gate struct {
	Gate  uint64 `json:"gate"`
	State string `json:"state"`
	Proof string `json:"proof"`
}
type IncidentClosure struct {
	AuditID                   string   `json:"audit_id"`
	IncidentAnchor            string   `json:"incident_anchor"`
	State                     string   `json:"state"`
	Gates                     []Gate   `json:"gates"`
	LocalInventoryComplete    bool     `json:"local_inventory_complete"`
	HistoricalScopeClassified bool     `json:"historical_scope_classified"`
	Inventory                 []string `json:"inventory"`
	GoState                   string   `json:"go_state"`
	ORState                   string   `json:"or_state"`
	ORPolicy                  string   `json:"or_policy"`
}
type ProviderBinding struct {
	ReceiptSHA256  string  `json:"receipt_sha256"`
	Provider       string  `json:"provider"`
	Event          string  `json:"event"`
	EventUTC       string  `json:"event_utc"`
	Authenticator  string  `json:"authenticator"`
	ReadScope      string  `json:"read_scope"`
	IncidentSHA256 string  `json:"incident_sha256"`
	ProcessRef     *string `json:"process_ref"`
}
type ProviderProof struct {
	ProviderBinding
	ProofID string `json:"proof_id"`
}
type ProviderState struct {
	Provider      string   `json:"provider"`
	State         string   `json:"state"`
	SourceType    string   `json:"source_type"`
	ProofRefs     []string `json:"proof_refs"`
	EvidenceScope string   `json:"evidence_scope"`
}
type ProviderProvenance struct {
	AuditID     string          `json:"audit_id"`
	IncidentUTC string          `json:"incident_utc"`
	States      []ProviderState `json:"states"`
	Proofs      []ProviderProof `json:"proofs"`
}
type Run struct {
	AuditID          string `json:"audit_id"`
	AuthorizationRef string `json:"authorization_ref"`
	Candidate        string `json:"candidate"`
	PackageSHA256    string `json:"package_sha256"`
	RunID            string `json:"run_id"`
	RecordedAtUTC    string `json:"recorded_at_utc"`
	CaseID           string `json:"case_id"`
}
type Interval struct {
	Lower *string `json:"lower"`
	Upper *string `json:"upper"`
}
type Usage struct {
	State            string  `json:"state"`
	PromptTokens     *uint64 `json:"prompt_tokens"`
	CompletionTokens *uint64 `json:"completion_tokens"`
	TotalTokens      *uint64 `json:"total_tokens"`
	CacheTokens      *uint64 `json:"cache_tokens"`
}
type Cost struct {
	State    string  `json:"state"`
	CostNano *uint64 `json:"cost_nano"`
	Observed bool    `json:"observed"`
}
type Quota struct {
	State      string  `json:"state"`
	QuotaUnits *uint64 `json:"quota_units"`
	Units      string  `json:"units"`
	Observed   bool    `json:"observed"`
}

// RequestFacts omits the two fixed nulls; external receipts add all seven RUN
// fields, while wire requests add wire_ack/independent_wire_count as null.
type RequestFacts struct {
	PostIndex           uint64   `json:"post_index"`
	RequestID           string   `json:"request_id"`
	CoreUUID            *string  `json:"core_uuid"`
	SessionPseudo       *string  `json:"session_pseudo"`
	Generation          *uint64  `json:"generation"`
	Target              string   `json:"target"`
	SessionExisted      *bool    `json:"session_existed"`
	Decision            string   `json:"decision"`
	ReceiptState        string   `json:"receipt_state"`
	MissingFlags        []string `json:"missing_flags"`
	RouterAdmissionUTC  *string  `json:"router_admission_utc"`
	Precision           string   `json:"precision"`
	RouterInterval      Interval `json:"router_interval"`
	DispatchInterval    Interval `json:"dispatch_interval"`
	Source              string   `json:"source"`
	Kind                string   `json:"kind"`
	State               string   `json:"state"`
	DispatchUTC         *string  `json:"dispatch_utc"`
	CurrentBand         string   `json:"current_band"`
	SourceReceiptSHA256 *string  `json:"source_receipt_sha256"`
	Status              string   `json:"status"`
	Commit              string   `json:"commit"`
	Error               *Code    `json:"error"`
	CompletionUTC       *string  `json:"completion_utc"`
	ActualPost          uint64   `json:"actual_post"`
	RetryCount          *uint64  `json:"retry_count"`
	FallbackCount       *uint64  `json:"fallback_count"`
	AppDispatchCount    *uint64  `json:"app_dispatch_count"`
	SourceUpper         *uint64  `json:"source_upper"`
	SemanticLower       *uint64  `json:"semantic_lower"`
	Usage               Usage    `json:"usage"`
	Cost                Cost     `json:"cost"`
	Quota               Quota    `json:"quota"`
}
type Request struct {
	RequestFacts
	WireAck              *struct{} `json:"wire_ack"`
	IndependentWireCount *struct{} `json:"independent_wire_count"`
}
type RequestReceipt struct {
	Run
	RequestFacts
}
type GoBoundary struct {
	Run
	Target            string    `json:"target"`
	BoundaryUTC       string    `json:"boundary_utc"`
	CoreEpoch         *string   `json:"core_epoch"`
	SessionHMAC       *string   `json:"session_hmac"`
	SessionCreatedUTC *string   `json:"session_created_utc"`
	TTLSeconds        uint64    `json:"ttl_seconds"`
	PairAttempt       uint64    `json:"pair_attempt"`
	ProviderPostCount uint64    `json:"provider_post_count"`
	CumulativeGo      uint64    `json:"cumulative_go"`
	Requests          []Request `json:"requests"`
	Observation       string    `json:"observation"`
}
type CumulativeLedger struct {
	Run
	PriorLedgerSHA256       string    `json:"prior_ledger_sha256"`
	NineIndexSHA256         string    `json:"nine_index_sha256"`
	LatestPairPayloadSHA256 string    `json:"latest_pair_payload_sha256"`
	BaselineGo              uint64    `json:"baseline_go"`
	BaselineOR              uint64    `json:"baseline_or"`
	NewGo                   uint64    `json:"new_go"`
	NewOR                   uint64    `json:"new_or"`
	CumulativeGo            uint64    `json:"cumulative_go"`
	CumulativeOR            uint64    `json:"cumulative_or"`
	Attempts                uint64    `json:"attempts"`
	PairPostCounts          []uint64  `json:"pair_post_counts"`
	PhaseChain              []string  `json:"phase_chain"`
	PriorPassCount          uint64    `json:"prior_pass_count"`
	ReserveMicro            uint64    `json:"reserve_micro"`
	ORKnownNano             uint64    `json:"or_known_nano"`
	ORKnownCount            uint64    `json:"or_known_count"`
	ORUnknownCount          uint64    `json:"or_unknown_count"`
	ActualOR                *struct{} `json:"actual_or"`
	GoKnownCount            uint64    `json:"go_known_count"`
	GoUnknownCount          uint64    `json:"go_unknown_count"`
	GoKnownNano             *uint64   `json:"go_known_nano"`
	GoCostState             string    `json:"go_cost_state"`
	ActualGo                *struct{} `json:"actual_go"`
	QuotaUnits              string    `json:"quota_units"`
}
type SignatureHeader struct {
	SignerID      string `json:"signer_id"`
	Scope         string `json:"scope"`
	AuditID       string `json:"audit_id"`
	RunID         string `json:"run_id"`
	CaseID        string `json:"case_id"`
	Candidate     string `json:"candidate"`
	PackageSHA256 string `json:"package_sha256"`
	BoundaryUTC   string `json:"boundary_utc"`
	CreatedUTC    string `json:"created_utc"`
	PublicKey     string `json:"public_key"`
}
type PublicBinding struct {
	SignatureHeader
	PublicKeySHA256 string `json:"public_key_sha256"`
}
type SignatureProof struct {
	SignatureHeader
	PayloadName   string `json:"payload_name"`
	Algorithm     string `json:"algorithm"`
	PayloadSHA256 string `json:"payload_sha256"`
	Signature     string `json:"signature"`
}
type Ed25519Signatures struct {
	PublicBinding
	Proofs []SignatureProof `json:"proofs"`
}
type ReportCheck struct {
	Check  string `json:"check"`
	Result string `json:"result"`
}
type V2Report struct {
	SchemaID                   string        `json:"schema_id"`
	VerifierSourceSHA256       string        `json:"verifier_source_sha256"`
	ScriptSHA256               string        `json:"script_sha256"`
	VerifierExecutableSHA256   string        `json:"verifier_executable_sha256"`
	InterpreterSHA256          string        `json:"interpreter_sha256"`
	DependenciesManifestSHA256 string        `json:"dependencies_manifest_sha256"`
	VerifierVersion            string        `json:"verifier_version"`
	ExecutionKind              string        `json:"execution_kind"`
	RuntimeVersion             string        `json:"runtime_version"`
	PlatformOS                 string        `json:"platform_os"`
	PlatformArch               string        `json:"platform_arch"`
	ManifestSHA256             *string       `json:"manifest_sha256"`
	ManifestState              string        `json:"manifest_state"`
	InputDigest                string        `json:"input_digest"`
	ReportSHA256               string        `json:"report_sha256"`
	ExitCode                   uint64        `json:"exit_code"`
	Result                     string        `json:"result"`
	Checks                     []ReportCheck `json:"checks"`
	ErrorCodes                 []Code        `json:"error_codes"`
}
type GateApproval struct {
	Gate           uint64 `json:"gate"`
	State          string `json:"state"`
	Proof          string `json:"proof"`
	Purpose        string `json:"purpose"`
	AuditID        string `json:"audit_id"`
	IncidentAnchor string `json:"incident_anchor"`
}
type InventoryApproval struct {
	InventoryRef   string `json:"inventory_ref"`
	Purpose        string `json:"purpose"`
	AuditID        string `json:"audit_id"`
	IncidentAnchor string `json:"incident_anchor"`
}
type HumanReceipt struct {
	ReviewerID    string `json:"reviewer_id"`
	InputSHA256   string `json:"input_sha256"`
	ApprovalScope string `json:"approval_scope"`
	Independence  string `json:"independence"`
	Verdict       string `json:"verdict"`
	Critical      uint64 `json:"critical"`
	Important     uint64 `json:"important"`
	DecisionUTC   string `json:"decision_utc"`
	Findings      []Code `json:"findings"`
}
type LedgerPredecessor struct {
	LedgerSHA256   string   `json:"ledger_sha256"`
	AuditID        string   `json:"audit_id"`
	Candidate      string   `json:"candidate"`
	PackageSHA256  string   `json:"package_sha256"`
	RunID          string   `json:"run_id"`
	CumulativeGo   uint64   `json:"cumulative_go"`
	CumulativeOR   uint64   `json:"cumulative_or"`
	Attempts       uint64   `json:"attempts"`
	KnownCount     uint64   `json:"known_count"`
	KnownNano      *uint64  `json:"known_nano"`
	PairPostCounts []uint64 `json:"pair_post_counts"`
	PhaseChain     []string `json:"phase_chain"`
}
type LedgerPhaseRecord struct {
	RecordSHA256   string   `json:"record_sha256"`
	Phase          string   `json:"phase"`
	AuditID        string   `json:"audit_id"`
	Candidate      string   `json:"candidate"`
	PackageSHA256  string   `json:"package_sha256"`
	NewGo          uint64   `json:"new_go"`
	NewOR          uint64   `json:"new_or"`
	Attempts       uint64   `json:"attempts"`
	PairPostCounts []uint64 `json:"pair_post_counts"`
}
type ProviderReplacementAuthority struct {
	AuditID                 string `json:"audit_id"`
	IncidentUTC             string `json:"incident_utc"`
	IncidentSHA256          string `json:"incident_sha256"`
	ProcessRef              string `json:"process_ref"`
	OldAuditorTreeRef       string `json:"old_auditor_tree_ref"`
	KeyRevokedReceiptSHA256 string `json:"key_revoked_receipt_sha256"`
	KeyCreatedReceiptSHA256 string `json:"key_created_receipt_sha256"`
	SubjectRelationship     string `json:"subject_relationship"`
	PersistenceAssessment   string `json:"persistence_assessment"`
	SwapAssessed            bool   `json:"swap_assessed"`
	NativePolicyPersisted   bool   `json:"native_policy_persisted"`
}
