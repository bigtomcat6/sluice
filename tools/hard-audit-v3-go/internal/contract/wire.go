package contract

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"sort"
	"strconv"
	"strings"
)

type Member struct {
	LogicalName string
	Data        []byte
}
type Bundle struct {
	Manifest Value
	Members  []Member
}
type ManifestTemplate struct {
	AuditID, CreatedAtUTC, Candidate, AuthorizationRef, Profile string
	PackageSHA256                                               Digest
}

const (
	MemberMax      = 262144
	MemberCountMax = 32
	TotalMax       = 2097152
	BodyMax        = 349528
	WireMax        = 3145728
)

func exact(v Value, keys ...string) bool {
	if v.tag != 6 || len(v.o) != len(keys) {
		return false
	}
	for _, k := range keys {
		if _, ok := v.o[k]; !ok {
			return false
		}
	}
	return true
}
func text(v Value) string {
	if v.tag != 4 {
		return ""
	}
	return v.s
}
func isUint(v Value, n uint64) bool { return v.tag == 3 && v.u == n }
func lowerHex(s string, n int) bool {
	if len(s) != n {
		return false
	}
	for i := range s {
		if hexNibble(s[i]) < 0 {
			return false
		}
	}
	return true
}
func digestText(d Digest) string { return hex.EncodeToString(d[:]) }
func auth(s string) bool {
	return s == "SYNTHETIC_AUTH_V2" || s == "user-message-2026-09-30-LIVE-T18-VALIDATION-C171"
}
func utc(s string) bool {
	if len(s) < 20 || len(s) > 30 || s[4] != '-' || s[7] != '-' || s[10] != 'T' || s[13] != ':' || s[16] != ':' || s[len(s)-1] != 'Z' {
		return false
	}
	if len(s) > 20 {
		if len(s) < 22 || s[19] != '.' {
			return false
		}
		for i := 20; i < len(s)-1; i++ {
			if s[i] < '0' || s[i] > '9' {
				return false
			}
		}
	}
	positions := [][2]int{{0, 4}, {5, 7}, {8, 10}, {11, 13}, {14, 16}, {17, 19}}
	n := [6]int{}
	for i, p := range positions {
		for j := p[0]; j < p[1]; j++ {
			if s[j] < '0' || s[j] > '9' {
				return false
			}
		}
		n[i], _ = strconv.Atoi(s[p[0]:p[1]])
	}
	y, m, d := n[0], n[1], n[2]
	if y < 1 || m < 1 || m > 12 || n[3] > 23 || n[4] > 59 || n[5] > 59 {
		return false
	}
	days := [12]int{31, 28, 31, 30, 31, 30, 31, 31, 30, 31, 30, 31}
	if y%4 == 0 && (y%100 != 0 || y%400 == 0) {
		days[1] = 29
	}
	return d >= 1 && d <= days[m-1]
}
func role(name string) (schema, purpose string) {
	switch name {
	case "approved-a.json":
		return "SYNTHETIC_A_V2", "SYNTHETIC_FIXTURE"
	case "approved-b.json":
		return "SYNTHETIC_B_V2", "SYNTHETIC_FIXTURE"
	case "candidate-identity.json":
		return "CANDIDATE_IDENTITY_V2", "CANDIDATE_IDENTITY"
	case "provider-provenance.json":
		return "PROVIDER_PROVENANCE_V2", "PROVIDER_PROVENANCE"
	case "historical-index.json":
		return "HISTORICAL_INDEX_V2", "PRIOR_SIGNATURE_INDEX"
	case "cumulative-ledger.json":
		return "CUMULATIVE_LEDGER_V2", "CUMULATIVE_LEDGER"
	case "go-boundary.json":
		return "GO_BOUNDARY_V2", "GO_BOUNDARY_OBSERVATION"
	case "incident-closure.json":
		return "INCIDENT_CLOSURE_V2", "INCIDENT_CLOSURE"
	case "signatures.json":
		return "ED25519_SIGNATURES_V2", "SIGNATURE_PROOFS"
	case "source-clock-provenance.json":
		return "SOURCE_CLOCK_PROVENANCE_V2", "SOURCE_CLOCK_PROVENANCE"
	}
	return "", ""
}
func profileNames(profile string) []string {
	if profile == "SYNTHETIC" {
		return []string{"approved-a.json", "approved-b.json"}
	}
	a := []string{"candidate-identity.json", "provider-provenance.json", "historical-index.json", "incident-closure.json", "source-clock-provenance.json"}
	if profile == "INCIDENT" {
		return a
	}
	if profile == "GO_BOUNDARY" {
		return append(a, "cumulative-ledger.json", "go-boundary.json", "signatures.json")
	}
	return nil
}

// This closes manifest/envelope shapes and byte bindings, not role payload
// semantics. Task3 ValidateDocument must independently validate each payload.
func validateManifest(m Value) Code {
	if _, c := EncodeCJ2(m, Limits{65536, 32, 262144}); c != "" {
		return c
	}
	if !exact(m, "manifest_version", "audit_id", "created_at_utc", "candidate", "package_sha256", "authorization_ref", "profile", "schema_id", "closure_scheme", "files", "total_files", "total_bytes") {
		return ESchema
	}
	o := m.o
	candidate, pkg, authorization := text(o["candidate"]), text(o["package_sha256"]), text(o["authorization_ref"])
	audit := text(o["audit_id"])
	names := profileNames(text(o["profile"]))
	if !isUint(o["manifest_version"], 2) || text(o["schema_id"]) != "HAI_MANIFEST_V2" || text(o["closure_scheme"]) != "EXTERNAL_CJ_BASE64_V2" || !strings.HasPrefix(audit, "AUDIT-") || !lowerHex(strings.TrimPrefix(audit, "AUDIT-"), 32) || !utc(text(o["created_at_utc"])) || !lowerHex(candidate, 40) || !lowerHex(pkg, 64) || !auth(authorization) || len(names) == 0 {
		return ESchema
	}
	ff := o["files"]
	if ff.tag != 5 || len(ff.a) < 1 || len(ff.a) > MemberCountMax || len(ff.a) != len(names) || !isUint(o["total_files"], uint64(len(ff.a))) {
		return ESchema
	}
	seen := map[string]bool{}
	total := uint64(0)
	for _, entry := range ff.a {
		if !exact(entry, "logical_name", "relative_path", "sha256", "byte_size", "media_type", "schema_id", "purpose", "sensitivity", "source_record_sha256", "candidate", "package_sha256", "authorization_ref") {
			return ESchema
		}
		e := entry.o
		name := text(e["logical_name"])
		schema, purpose := role(name)
		if schema == "" || seen[name] || text(e["relative_path"]) != name || text(e["schema_id"]) != schema || text(e["purpose"]) != purpose || text(e["media_type"]) != "application/json" || text(e["sensitivity"]) != "sanitized" || !lowerHex(text(e["sha256"]), 64) || !lowerHex(text(e["source_record_sha256"]), 64) || text(e["candidate"]) != candidate || text(e["package_sha256"]) != pkg || text(e["authorization_ref"]) != authorization {
			return ESchema
		}
		size := e["byte_size"]
		if size.tag != 3 || size.u < 2 || size.u > MemberMax {
			return ESchema
		}
		if size.u > uint64(TotalMax)-total {
			return EBounds
		}
		total += size.u
		seen[name] = true
	}
	for _, name := range names {
		if !seen[name] {
			return ESchema
		}
	}
	if !isUint(o["total_bytes"], total) {
		return ESchema
	}
	return ""
}
func bodySize(s string) (int, Code) {
	if len(s) > BodyMax {
		return 0, EBounds
	}
	if len(s)%4 != 0 {
		return 0, ECanonical
	}
	for i := range s {
		c := s[i]
		if !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '+' || c == '/' || c == '=') {
			return 0, ECanonical
		}
	}
	n := len(s) / 4 * 3
	if strings.HasSuffix(s, "=") {
		n--
	}
	if strings.HasSuffix(s, "==") {
		n--
	}
	if n > MemberMax {
		return 0, EBounds
	}
	return n, ""
}
func decodeBody(s string) ([]byte, Code) {
	if _, c := bodySize(s); c != "" {
		return nil, c
	}
	raw, err := base64.StdEncoding.Strict().DecodeString(s)
	if err != nil || base64.StdEncoding.EncodeToString(raw) != s {
		return nil, ECanonical
	}
	return raw, ""
}
func ParseBundle(raw []byte) (Bundle, Code) {
	v, c := ParseCJ2(raw, Limits{WireMax, 32, BodyMax})
	if c != "" {
		return Bundle{}, c
	}
	if !exact(v, "format", "version", "manifest", "members") || text(v.o["format"]) != "HARD_AUDIT_BYTE_BUNDLE" || !isUint(v.o["version"], 2) {
		return Bundle{}, ESchema
	}
	mm := v.o["members"]
	if mm.tag != 5 || len(mm.a) < 1 || len(mm.a) > MemberCountMax {
		return Bundle{}, ESchema
	}
	// Preflight *all* cumulative decoded allocations before decoding any body.
	total := 0
	last := ""
	for _, member := range mm.a {
		if !exact(member, "logical_name", "data_base64") || member.o["data_base64"].tag != 4 {
			return Bundle{}, ESchema
		}
		name := text(member.o["logical_name"])
		schema, _ := role(name)
		if schema == "" || name <= last {
			return Bundle{}, ESchema
		}
		last = name
		n, c := bodySize(member.o["data_base64"].s)
		if c != "" {
			return Bundle{}, c
		}
		if n > TotalMax-total {
			return Bundle{}, EBounds
		}
		total += n
	}
	members := make([]Member, 0, len(mm.a))
	for _, member := range mm.a {
		data, c := decodeBody(member.o["data_base64"].s)
		if c != "" {
			return Bundle{}, c
		}
		if _, c := ParseCJ2(data, Limits{MemberMax, 32, MemberMax}); c != "" {
			return Bundle{}, c
		}
		members = append(members, Member{text(member.o["logical_name"]), data})
	}
	m := v.o["manifest"]
	if c := validateManifest(m); c != "" {
		return Bundle{}, c
	}
	if c := bindings(m, members); c != "" {
		return Bundle{}, c
	}
	return Bundle{m, members}, ""
}
func bindings(m Value, members []Member) Code {
	if len(m.o["files"].a) != len(members) {
		return ESchema
	}
	byName := map[string][]byte{}
	for _, member := range members {
		if _, ok := byName[member.LogicalName]; ok {
			return ESchema
		}
		byName[member.LogicalName] = member.Data
	}
	for _, entry := range m.o["files"].a {
		data, ok := byName[text(entry.o["logical_name"])]
		if !ok {
			return ESchema
		}
		if entry.o["byte_size"].u != uint64(len(data)) || text(entry.o["sha256"]) != digestText(Digest(sha256.Sum256(data))) {
			return EDigest
		}
	}
	return ""
}
func EncodeBundle(b Bundle) ([]byte, Code) {
	if len(b.Members) < 1 || len(b.Members) > MemberCountMax {
		return nil, ESchema
	}
	total := 0
	seen := map[string]bool{}
	for _, m := range b.Members {
		if len(m.Data) > MemberMax || len(m.Data) > TotalMax-total {
			return nil, EBounds
		}
		total += len(m.Data)
		schema, _ := role(m.LogicalName)
		if schema == "" || seen[m.LogicalName] {
			return nil, ESchema
		}
		seen[m.LogicalName] = true
		if _, c := ParseCJ2(m.Data, Limits{MemberMax, 32, MemberMax}); c != "" {
			return nil, c
		}
	}
	if c := validateManifest(b.Manifest); c != "" {
		return nil, c
	}
	if c := bindings(b.Manifest, b.Members); c != "" {
		return nil, c
	}
	// Sort a private slice; never reorder a caller's members or manifest files.
	members := append([]Member(nil), b.Members...)
	sort.Slice(members, func(i, j int) bool { return members[i].LogicalName < members[j].LogicalName })
	mm := make([]Value, len(members))
	for i, m := range members {
		mm[i] = ObjectValue(map[string]Value{"logical_name": StringValue(m.LogicalName), "data_base64": StringValue(base64.StdEncoding.EncodeToString(m.Data))})
	}
	v := ObjectValue(map[string]Value{"format": StringValue("HARD_AUDIT_BYTE_BUNDLE"), "version": UintValue(2), "manifest": b.Manifest, "members": ArrayValue(mm)})
	return EncodeCJ2(v, Limits{WireMax, 32, BodyMax})
}

// ManifestDigest hashes any encodable Value in the manifest byte context;
// hashing is not schema admission. Unencodable values return zero, so callers
// must retain the ParseBundle/validation result separately.
func ManifestDigest(m Value) Digest {
	raw, c := EncodeCJ2(m, Limits{65536, 32, 262144})
	if c != "" {
		return Digest{}
	}
	return Digest(sha256.Sum256(raw))
}
func domainDigest(domain string, raw []byte) Digest {
	h := sha256.New()
	h.Write([]byte(domain))
	h.Write([]byte{0})
	h.Write(raw)
	var d Digest
	copy(d[:], h.Sum(nil))
	return d
}

// InputDigest requires exact canonical wire, never normalizes arbitrary input.
func InputDigest(rawCanonical []byte) Digest {
	return domainDigest("HARD_AUDIT_BYTE_BUNDLE_V2", rawCanonical)
}
func RejectedDigest(raw []byte) Digest { return domainDigest("HARD_AUDIT_REJECTED_INPUT_V2", raw) }
