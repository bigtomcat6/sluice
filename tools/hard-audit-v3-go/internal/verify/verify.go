package verify

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"hard-audit-v3-go/internal/contract"
)

// Recovery is local and content-free. No injectable engine/reader/callback is
// reachable here; unfinished checks retain NOT_APPLICABLE on unexpected panic.
func VerifyBundle(raw []byte, r Registry) (p Report) {
	p = baseReport(raw, r)
	defer recoverReport(&p, r)
	if !r.valid {
		p.semanticCodes = []contract.Code{contract.ESchema}
		return
	}
	b, code := decodeEnvelope(raw)
	if code != "" {
		p.ManifestState = "INVALID"
		for i := range p.Checks {
			p.Checks[i].Result = "REJECT"
		}
		p.semanticCodes = []contract.Code{code}
		return
	}
	d := contract.ManifestDigest(b.Manifest)
	p.ManifestSHA256 = &d
	p.ManifestState = "VALID"
	p.InputDigest = contract.InputDigest(raw)
	p.Checks[0].Result = "PASS"
	p.Checks[1].Result = "PASS"
	if contract.ValidateDocument("HAI_MANIFEST_V2", b.Manifest) != "" {
		p.Checks[2].Result = "REJECT"
		p.semanticCodes = []contract.Code{contract.ESchema}
		return
	}
	var m contract.ManifestDocument
	mr, _ := contract.EncodeCJ2(b.Manifest, manifestLimits())
	if json.Unmarshal(mr, &m) != nil {
		panic(contract.EEngineError)
	}
	docs := documents{}
	schemaOK := true
	roles := contract.RoleTable()
	for _, member := range b.Members {
		v, c := contract.ParseCJ2(member.Data, contract.Limits{Bytes: contract.TotalMax, Depth: 32, StringBytes: contract.MemberMax})
		if c != "" || contract.ValidateDocument(roles[member.LogicalName][0], v) != "" {
			schemaOK = false
			continue
		}
		if docs.decode(member) != nil {
			panic(contract.EEngineError)
		}
	}
	if schemaOK {
		p.Checks[2].Result = "PASS"
	} else {
		p.Checks[2].Result = "REJECT"
		p.semanticCodes = append(p.semanticCodes, contract.ESchema)
	}
	code = checkPins(b, m, p, r.snapshot)
	p.record(3, code, "PASS")
	if !schemaOK {
		return
	}
	if c := commonContext(docs, m); c != "" {
		p.semanticCodes = append(p.semanticCodes, c)
	}
	if m.Profile == "SYNTHETIC" {
		return
	}
	if m.Profile == "GO_BOUNDARY" {
		p.record(4, checkSignatures(docs, b.Members, m, r.snapshot), "PASS")
	}
	p.record(5, checkHistory(docs.history, m, r.snapshot), "PASS")
	state, c := checkProvider(docs.provider, r.snapshot, m.Profile)
	if c == "" {
		c = checkIncident(docs.incident, docs.provider, m, r.snapshot)
	}
	p.record(6, c, state)
	if m.Profile == "GO_BOUNDARY" {
		for _, member := range b.Members {
			if member.LogicalName == "go-boundary.json" {
				c = checkBoundary(docs, m, member.Data, r.snapshot)
			}
		}
		p.record(7, c, "PASS")
	}
	return
}

func recoverReport(p *Report, r Registry) {
	if recover() != nil {
		p.semanticCodes = append(p.semanticCodes, contract.EEngineError)
	}
	*p = finalize(*p, r)
}

func (p *Report) record(index int, c contract.Code, state string) {
	if c != "" {
		state = "REJECT"
		p.semanticCodes = append(p.semanticCodes, c)
	}
	p.Checks[index].Result = state
}

type documents struct {
	identity   contract.CandidateIdentity
	history    contract.HistoricalIndex
	clock      contract.SourceClockProvenance
	incident   contract.IncidentClosure
	provider   contract.ProviderProvenance
	goDoc      contract.GoBoundary
	ledger     contract.CumulativeLedger
	signatures contract.Ed25519Signatures
}

func (d *documents) decode(m contract.Member) error {
	switch m.LogicalName {
	case "candidate-identity.json":
		return json.Unmarshal(m.Data, &d.identity)
	case "historical-index.json":
		return json.Unmarshal(m.Data, &d.history)
	case "source-clock-provenance.json":
		return json.Unmarshal(m.Data, &d.clock)
	case "incident-closure.json":
		return json.Unmarshal(m.Data, &d.incident)
	case "provider-provenance.json":
		return json.Unmarshal(m.Data, &d.provider)
	case "go-boundary.json":
		return json.Unmarshal(m.Data, &d.goDoc)
	case "cumulative-ledger.json":
		return json.Unmarshal(m.Data, &d.ledger)
	case "signatures.json":
		return json.Unmarshal(m.Data, &d.signatures)
	}
	return nil
}
func valueString(v contract.Value, key string) string {
	x, _ := v.Get(key)
	s, _ := x.String()
	return s
}
func exactObject(v contract.Value, keys ...string) bool {
	o, ok := v.Object()
	if !ok || len(o) != len(keys) {
		return false
	}
	for _, k := range keys {
		if _, ok := o[k]; !ok {
			return false
		}
	}
	return true
}
func ascii(s string) bool {
	for i := range s {
		if s[i] > 127 {
			return false
		}
	}
	return true
}
func cyclic(v contract.Value) bool {
	if o, ok := v.Object(); ok {
		for k, x := range o {
			if k == "manifest_sha256" || k == "input_sha256" || k == "root_sha256" || cyclic(x) {
				return true
			}
		}
	}
	if a, ok := v.Array(); ok {
		for _, x := range a {
			if cyclic(x) {
				return true
			}
		}
	}
	return false
}

// The byte-contract parser also seals byte bindings. Evaluation must preserve
// V2's earlier envelope stage, so schema-invalid manifests retain their digest
// and member-binding failures are ARTIFACT_PINS, not malformed wire. This is the
// same wire, not an alternate operational schema or a normalize-and-accept path.
func decodeEnvelope(raw []byte) (contract.Bundle, contract.Code) {
	v, c := contract.ParseCJ2(raw, contract.Limits{Bytes: contract.WireMax, Depth: 32, StringBytes: contract.BodyMax})
	if c != "" {
		return contract.Bundle{}, c
	}
	bad := contract.ESchema
	version, _ := v.Get("version")
	n, ok := version.Uint()
	if !exactObject(v, "format", "version", "manifest", "members") || valueString(v, "format") != "HARD_AUDIT_BYTE_BUNDLE" || !ok || n != 2 {
		return contract.Bundle{}, bad
	}
	m, _ := v.Get("manifest")
	if _, ok := m.Object(); !ok || cyclic(m) {
		return contract.Bundle{}, bad
	}
	if _, c := contract.EncodeCJ2(m, manifestLimits()); c != "" {
		return contract.Bundle{}, c
	}
	f, _ := m.Get("files")
	ff, ok := f.Array()
	if !ok || len(ff) == 0 {
		return contract.Bundle{}, bad
	}
	names := map[string]bool{}
	for _, e := range ff {
		if _, ok := e.Object(); !ok {
			return contract.Bundle{}, bad
		}
		name, _ := e.Get("logical_name")
		s, ok := name.String()
		if !ok || !ascii(s) || names[s] {
			return contract.Bundle{}, bad
		}
		names[s] = true
	}
	x, _ := v.Get("members")
	mm, ok := x.Array()
	if !ok || len(mm) < 1 || len(mm) > contract.MemberCountMax || len(mm) != len(names) {
		return contract.Bundle{}, bad
	}
	b := contract.Bundle{Manifest: m}
	last := ""
	total := 0
	// Preflight cumulative allocations before decoding any member.
	for i, entry := range mm {
		if !exactObject(entry, "logical_name", "data_base64") {
			return contract.Bundle{}, bad
		}
		name, _ := entry.Get("logical_name")
		s, ok := name.String()
		if !ok || !ascii(s) || i > 0 && s <= last || !names[s] {
			return contract.Bundle{}, bad
		}
		last = s
		value, _ := entry.Get("data_base64")
		body, ok := value.String()
		if !ok {
			return contract.Bundle{}, contract.ECanonical
		}
		if len(body) > contract.BodyMax {
			return contract.Bundle{}, contract.EBounds
		}
		if len(body)%4 != 0 {
			return contract.Bundle{}, contract.ECanonical
		}
		for i := range body {
			ch := body[i]
			if !(ch >= 'A' && ch <= 'Z' || ch >= 'a' && ch <= 'z' || ch >= '0' && ch <= '9' || ch == '+' || ch == '/' || ch == '=') {
				return contract.Bundle{}, contract.ECanonical
			}
		}
		size := len(body) / 4 * 3
		if len(body) > 0 && body[len(body)-1] == '=' {
			size--
		}
		if len(body) > 1 && body[len(body)-2] == '=' {
			size--
		}
		if size > contract.MemberMax || size > contract.TotalMax-total {
			return contract.Bundle{}, contract.EBounds
		}
		total += size
	}
	for _, entry := range mm {
		body := valueString(entry, "data_base64")
		data, err := base64.StdEncoding.Strict().DecodeString(body)
		if err != nil || base64.StdEncoding.EncodeToString(data) != body {
			return contract.Bundle{}, contract.ECanonical
		}
		if _, c := contract.ParseCJ2(data, contract.Limits{Bytes: contract.MemberMax, Depth: 32, StringBytes: contract.MemberMax}); c != "" {
			return contract.Bundle{}, c
		}
		b.Members = append(b.Members, contract.Member{LogicalName: valueString(entry, "logical_name"), Data: data})
	}
	return b, ""
}

func manifestLimits() contract.Limits {
	return contract.Limits{Bytes: 65536, Depth: 32, StringBytes: contract.MemberMax}
}
func checkPins(b contract.Bundle, m contract.ManifestDocument, p Report, s registrySnapshot) contract.Code {
	if s.ManifestSHA256 == nil || s.InputSHA256 == nil || *s.ManifestSHA256 != digestString(*p.ManifestSHA256) || *s.InputSHA256 != digestString(p.InputDigest) {
		return contract.EDigest
	}
	for _, e := range m.Files {
		for _, member := range b.Members {
			if e.LogicalName == member.LogicalName && (e.ByteSize != uint64(len(member.Data)) || e.SHA256 != digestString(sha256.Sum256(member.Data))) {
				return contract.EDigest
			}
		}
	}
	return ""
}
func commonContext(d documents, m contract.ManifestDocument) contract.Code {
	if m.Profile == "SYNTHETIC" {
		return ""
	}
	if d.identity.Candidate != m.Candidate || d.identity.PackageSHA256 != m.PackageSHA256 || d.identity.AuthorizationRef != m.AuthorizationRef || d.history.Candidate != m.Candidate || d.history.PackageSHA256 != m.PackageSHA256 || d.clock.Candidate != m.Candidate || d.clock.PackageSHA256 != m.PackageSHA256 || d.provider.AuditID != m.AuditID || d.incident.AuditID != m.AuditID {
		return contract.EProvenance
	}
	if m.Profile == "GO_BOUNDARY" {
		for _, r := range []contract.Run{d.goDoc.Run, d.ledger.Run} {
			if r.AuditID != m.AuditID || r.AuthorizationRef != m.AuthorizationRef || r.Candidate != m.Candidate || r.PackageSHA256 != m.PackageSHA256 {
				return contract.EProvenance
			}
		}
		b := d.signatures.PublicBinding
		if b.AuditID != m.AuditID || b.Candidate != m.Candidate || b.PackageSHA256 != m.PackageSHA256 {
			return contract.EProvenance
		}
	}
	return ""
}
