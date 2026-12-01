package main

import (
	"encoding/hex"
	"hard-audit-v3-go/internal/contract"
	"hard-audit-v3-go/internal/seal"
	"io"
	"os"
	"strconv"
)

func exact(v contract.Value, keys ...string) bool {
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
func text(v contract.Value, k string) string { x, _ := v.Get(k); s, _ := x.String(); return s }
func digest(s string) (contract.Digest, bool) {
	var d contract.Digest
	b, e := hex.DecodeString(s)
	if e != nil || len(b) != 32 || hex.EncodeToString(b) != s {
		return d, false
	}
	copy(d[:], b)
	return d, true
}
func parseIdentity(v contract.Value) (seal.Identity, bool) {
	if !exact(v, "device", "inode", "size", "mtime_ns", "uid", "mode", "nlink") {
		return seal.Identity{}, false
	}
	u := map[string]uint64{}
	for _, k := range []string{"device", "inode", "size", "uid", "mode", "nlink"} {
		x, _ := v.Get(k)
		n, ok := x.Uint()
		if !ok {
			return seal.Identity{}, false
		}
		u[k] = n
	}
	s := text(v, "mtime_ns")
	mtime, e := strconv.ParseInt(s, 10, 64)
	if e != nil || strconv.FormatInt(mtime, 10) != s || u["uid"] > 4294967295 || u["mode"] > 4294967295 {
		return seal.Identity{}, false
	}
	return seal.Identity{Device: u["device"], Inode: u["inode"], Size: int64(u["size"]), MtimeNs: mtime, UID: uint32(u["uid"]), Mode: uint32(u["mode"]), Nlink: u["nlink"]}, true
}

type approvedRoot struct {
	path      string
	ancestors []seal.AncestorApproval
}

func parseRoot(v contract.Value) (approvedRoot, bool) {
	var r approvedRoot
	if !exact(v, "path", "ancestors") {
		return r, false
	}
	r.path = text(v, "path")
	if len(r.path) == 0 || len(r.path) > 4096 {
		return r, false
	}
	x, _ := v.Get("ancestors")
	a, ok := x.Array()
	if !ok || len(a) == 0 || len(a) > 64 {
		return r, false
	}
	for _, entry := range a {
		if !exact(entry, "path", "identity") {
			return r, false
		}
		p := text(entry, "path")
		x, _ := entry.Get("identity")
		id, ok := parseIdentity(x)
		if !ok || len(p) == 0 || len(p) > 4096 {
			return r, false
		}
		r.ancestors = append(r.ancestors, seal.AncestorApproval{Path: p, Identity: id})
	}
	return r, true
}

type controlSnapshot struct {
	parent, source approvedRoot
	approved       []seal.SourceApproval
	template       contract.ManifestTemplate
}

func parseControl(raw []byte) (controlSnapshot, contract.Code) {
	var c controlSnapshot
	v, code := contract.ParseCJ2(raw, contract.ReportLimits)
	if code != "" {
		return c, code
	}
	if !exact(v, "schema_id", "parent", "source", "approved", "template") || text(v, "schema_id") != "HAI_GO_SEAL_CONTROL_V3" {
		return c, contract.ESchema
	}
	p, _ := v.Get("parent")
	s, _ := v.Get("source")
	var ok bool
	c.parent, ok = parseRoot(p)
	if !ok {
		return c, contract.ESchema
	}
	c.source, ok = parseRoot(s)
	if !ok {
		return c, contract.ESchema
	}
	x, _ := v.Get("template")
	if !exact(x, "audit_id", "created_at_utc", "candidate", "package_sha256", "authorization_ref", "profile") {
		return c, contract.ESchema
	}
	d, ok := digest(text(x, "package_sha256"))
	if !ok {
		return c, contract.ESchema
	}
	c.template = contract.ManifestTemplate{AuditID: text(x, "audit_id"), CreatedAtUTC: text(x, "created_at_utc"), Candidate: text(x, "candidate"), PackageSHA256: d, AuthorizationRef: text(x, "authorization_ref"), Profile: text(x, "profile")}
	if code = contract.ValidateTemplate(c.template); code != "" {
		return c, code
	}
	x, _ = v.Get("approved")
	aa, ok := x.Array()
	if !ok || len(aa) == 0 || len(aa) > contract.MemberCountMax {
		return c, contract.ESchema
	}
	for _, a := range aa {
		if !exact(a, "logical_name", "schema_id", "identity", "source_record_sha256") {
			return c, contract.ESchema
		}
		x, _ := a.Get("identity")
		id, ok := parseIdentity(x)
		if !ok {
			return c, contract.ESchema
		}
		d, ok := digest(text(a, "source_record_sha256"))
		if !ok {
			return c, contract.ESchema
		}
		c.approved = append(c.approved, seal.SourceApproval{LogicalName: text(a, "logical_name"), SchemaID: text(a, "schema_id"), Identity: id, SourceRecordSHA256: d})
	}
	return c, ""
}
func failure(errOut io.Writer, c contract.Code) int {
	exit := 2
	if c == contract.EHarness || c == contract.EArchitectureFailure || c == contract.ECleanupCustody {
		exit = 3
	}
	if _, e := errOut.Write([]byte(c)); e != nil {
		return 3
	}
	return exit
}

// Private release interposition for controlled tests; not controller authority.
var closeRoot = (*seal.HeldRoot).Close

func run(control io.Reader, out, errOut io.Writer) int {
	if control == nil {
		return failure(errOut, contract.EHarness)
	}
	raw, e := io.ReadAll(io.LimitReader(control, 65537))
	if e != nil {
		return failure(errOut, contract.EHarness)
	}
	if len(raw) > 65536 {
		return failure(errOut, contract.EBounds)
	}
	c, code := parseControl(raw)
	if code != "" {
		return failure(errOut, code)
	}
	p, code := seal.OpenApprovedRoot(c.parent.path, c.parent.ancestors)
	if code != "" {
		return failure(errOut, code)
	}
	s, code := seal.OpenApprovedRoot(c.source.path, c.source.ancestors)
	if code != "" {
		if closeRoot(p) != "" {
			code = contract.ECleanupCustody
		}
		return failure(errOut, code)
	}
	sealed, code := seal.Seal(p, s, c.approved, c.template)
	// Both releases are checked before any receipt, also on Seal failure. A
	// release/receipt failure does not authorize deletion of durable publication.
	sc, pc := closeRoot(s), closeRoot(p)
	if sc != "" || pc != "" {
		code = contract.ECleanupCustody
	}
	if code != "" {
		return failure(errOut, code)
	}
	if n, e := out.Write(sealed.Receipt); e != nil || n != len(sealed.Receipt) {
		return failure(errOut, contract.EHarness)
	}
	return 0
}
func main() {
	if len(os.Args) != 1 {
		os.Exit(failure(os.Stderr, contract.EHarness))
	}
	// Main supplies one finite approved snapshot on fixed fd4, never argv/env.
	// Bootstrap pins are external authority, not self-captured metadata.
	f := os.NewFile(4, "main-control")
	if f == nil {
		os.Exit(failure(os.Stderr, contract.EHarness))
	}
	exit := run(f, os.Stdout, os.Stderr)
	f.Close()
	os.Exit(exit)
}
