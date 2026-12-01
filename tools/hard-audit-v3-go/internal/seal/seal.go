package seal

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"hard-audit-v3-go/internal/contract"
	"io"
	"os"
	"regexp"
	"syscall"
)

type Sealed struct {
	Wire, Manifest, Receipt []byte
	LogicalRoot             string
}

// Private primitive interposition for controlled tests, NOT an OS sandbox.
// No operational caller can supply callbacks, descriptors or open flags.
var operations = struct {
	open     func(*os.File, Identity, string, openKind) (*os.File, error)
	openRoot func(*os.Root, string) (*os.Root, error)
	read     func(*os.File, []byte) (int, error)
	write    func(*os.File, []byte) (int, error)
	sync     func(*os.File) error
	mkdir    func(*os.Root, string, os.FileMode) error
	remove   func(*os.Root, string) error
	random   func([]byte) (int, error)
}{openDescriptor, (*os.Root).OpenRoot, (*os.File).Read, (*os.File).Write, (*os.File).Sync, (*os.Root).Mkdir, (*os.Root).Remove, rand.Read}

var credentialPatterns = []*regexp.Regexp{
	regexp.MustCompile(`-----BEGIN [A-Z ]*PRIVATE KEY-----`),
	regexp.MustCompile(`sk-[A-Za-z0-9]{20,}`),
	regexp.MustCompile(`(?i)(api[_-]?key|secret|password|bearer|authorization)["'\s:=]{1,4}[A-Za-z0-9_\-]{16,}`),
	regexp.MustCompile(`DECOY_SECRET_MARKER`),
}

func scan(data []byte) Code {
	for _, p := range credentialPatterns {
		if p.Match(data) {
			return contract.ECredentialPattern
		}
	}
	return ""
}
func rootIdentity(r *os.Root, name string) (Identity, Code) {
	s, e := r.Lstat(name)
	if e != nil {
		return Identity{}, contract.ELink
	}
	return statIdentity(s)
}
func boundedRead(f *os.File, max int) ([]byte, Code) {
	data := make([]byte, 0, 4096)
	chunk := make([]byte, 65536)
	for {
		limit := max + 1 - len(data)
		if limit < len(chunk) {
			chunk = chunk[:limit]
		}
		n, e := operations.read(f, chunk)
		if n < 0 || n > len(chunk) {
			return nil, contract.EHarness
		}
		data = append(data, chunk[:n]...)
		if len(data) > max {
			return nil, contract.EBounds
		}
		if e == io.EOF {
			return data, ""
		}
		if e != nil || n == 0 {
			return nil, contract.EHarness
		}
	}
}
func openCode(e error) Code {
	if errors.Is(e, syscall.ENOSYS) || errors.Is(e, syscall.ENOTSUP) {
		return contract.EArchitectureFailure
	}
	return contract.ELink
}
func readSource(r *HeldRoot, a SourceApproval) ([]byte, Code) {
	if c := r.valid(); c != "" {
		return nil, c
	}
	pre, c := rootIdentity(r.root, a.LogicalName)
	if c != "" || !sourceFile(pre) || pre.Device != r.identity.Device {
		return nil, contract.ELink
	}
	if pre != a.Identity {
		return nil, contract.ESourceChanged
	}
	f, e := operations.open(r.chain[len(r.chain)-1].file, r.identity, a.LogicalName, openSource)
	if e != nil {
		return nil, openCode(e)
	}
	defer f.Close()
	before, c := fileIdentity(f)
	if c != "" || before != pre || !sourceFile(before) {
		return nil, contract.ESourceChanged
	}
	first, c := boundedRead(f, contract.MemberMax)
	if c != "" {
		return nil, c
	}
	if _, e = f.Seek(0, 0); e != nil {
		return nil, contract.EArchitectureFailure
	}
	second, c := boundedRead(f, contract.MemberMax)
	if c != "" {
		return nil, c
	}
	after, c := fileIdentity(f)
	path, pc := rootIdentity(r.root, a.LogicalName)
	if c != "" || pc != "" || before != after || path != after || int64(len(second)) != pre.Size || sha256.Sum256(first) != sha256.Sum256(second) {
		return nil, contract.ESourceChanged
	}
	if c := r.valid(); c != "" {
		return nil, c
	}
	v, c := contract.ParseCJ2(second, contract.DocumentLimits)
	if c != "" {
		return nil, c
	}
	if c = contract.ValidateDocument(a.SchemaID, v); c != "" {
		return nil, c
	}
	if c = scan(second); c != "" {
		return nil, c
	}
	return second, ""
}

type createdObject struct {
	name            string
	identity        Identity // once-captured creation identity, for cleanup
	writtenIdentity Identity // independent final-write observation, not registration
	file            *os.File
}
type publication struct {
	parent, source *HeldRoot
	name           string
	identity       Identity
	root           *os.Root
	dir            *os.File
	objects        []createdObject
	releaseCode    Code
}

// Custody compares the once-captured created identity, independently of the
// stronger permissions needed to admit a publication. A creation/umask failure
// can still clean its own known inode; a changed or foreign inode cannot.
func (p *publication) custody() Code {
	if p.parent.valid() != "" || p.source.valid() != "" {
		return contract.ELink
	}
	live, c := rootIdentity(p.parent.root, p.name)
	if c != "" || !sameObject(live, p.identity) || live.Mode&syscall.S_IFMT != syscall.S_IFDIR || live.UID != uint32(os.Getuid()) || live.Device != p.parent.identity.Device {
		return contract.ELink
	}
	if p.dir != nil {
		id, c := fileIdentity(p.dir)
		if c != "" || !sameObject(id, live) {
			return contract.ELink
		}
	}
	if p.root != nil {
		id, c := rootIdentity(p.root, ".")
		if c != "" || !sameObject(id, live) {
			return contract.ELink
		}
	}
	return ""
}
func (p *publication) valid() Code {
	if c := p.custody(); c != "" {
		return c
	}
	if !directory(p.identity, true) {
		return contract.ELink
	}
	for _, o := range p.objects {
		held, c := fileIdentity(o.file)
		path, pc := rootIdentity(p.root, o.name)
		if c != "" || pc != "" || !sameObject(held, o.identity) || !sameObject(path, o.identity) || !sourceFile(held) || !sourceFile(path) {
			return contract.ELink
		}
		if o.writtenIdentity.Mode != 0 && (held != o.writtenIdentity || path != o.writtenIdentity) {
			return contract.ESourceChanged
		}
	}
	return ""
}
func (p *publication) release() Code {
	for i := range p.objects {
		o := &p.objects[i]
		if c := releaseFile(&o.file, o.identity); c != "" {
			p.releaseCode = c
		}
	}
	if c := releaseRoot(&p.root, p.identity); c != "" {
		p.releaseCode = c
	}
	if c := releaseFile(&p.dir, p.identity); c != "" {
		p.releaseCode = c
	}
	return p.releaseCode
}
func (p *publication) cleanup() (code Code) {
	defer func() {
		if p.release() != "" {
			code = contract.ECleanupCustody
		}
	}()
	if p.custody() != "" {
		return contract.ECleanupCustody
	}
	for i := len(p.objects) - 1; i >= 0; i-- {
		o := p.objects[i]
		path, c := rootIdentity(p.root, o.name)
		held, hc := fileIdentity(o.file)
		if c != "" || hc != "" || !sameObject(path, o.identity) || !sameObject(held, o.identity) || path.Nlink != 1 || held.Nlink != 1 {
			return contract.ECleanupCustody
		}
		if e := operations.remove(p.root, o.name); e != nil {
			return contract.ECleanupCustody
		}
	}
	if p.custody() != "" || operations.remove(p.parent.root, p.name) != nil {
		return contract.ECleanupCustody
	}
	return ""
}
func (p *publication) write(name string, data []byte, max int) ([]byte, Code) {
	if p.valid() != "" {
		return nil, contract.ELink
	}
	f, e := operations.open(p.dir, p.identity, name, openCreatedFile)
	if e != nil {
		return nil, openCode(e)
	}
	id, c := fileIdentity(f)
	// Register ONCE immediately, before any write or fsync. An unavailable
	// creation identity cannot authorize unlink: quarantine, never path fallback.
	p.objects = append(p.objects, createdObject{name: name, identity: id, file: f})
	if c != "" || !sourceFile(id) || id.Device != p.identity.Device {
		return nil, contract.ELink
	}
	left := data
	for len(left) > 0 {
		n, e := operations.write(f, left)
		if e != nil || n <= 0 || n > len(left) {
			return nil, contract.EHarness
		}
		left = left[n:]
	}
	if operations.sync(f) != nil {
		return nil, contract.EArchitectureFailure
	}
	if _, e = f.Seek(0, 0); e != nil {
		return nil, contract.EArchitectureFailure
	}
	actual, c := boundedRead(f, max)
	if c != "" {
		return nil, c
	}
	post, c := fileIdentity(f)
	path, pc := rootIdentity(p.root, name)
	if c != "" || pc != "" || !sameObject(post, id) || post != path || !sourceFile(post) || !bytes.Equal(actual, data) {
		return nil, contract.ESourceChanged
	}
	p.objects[len(p.objects)-1].writtenIdentity = post
	return actual, ""
}
func hexDigest(d contract.Digest) string { return hex.EncodeToString(d[:]) }
func stringFields(fields map[string]string) map[string]contract.Value {
	o := map[string]contract.Value{}
	for k, v := range fields {
		o[k] = contract.StringValue(v)
	}
	return o
}
func Seal(parent, source *HeldRoot, approved []SourceApproval, template ManifestTemplate) (Sealed, Code) {
	// Value template and value-only approval elements: no borrowed maps/bytes.
	approved = append([]SourceApproval(nil), approved...)
	if c := contract.ValidateTemplate(template); c != "" {
		return Sealed{}, c
	}
	names := contract.ProfileMembers(template.Profile)
	roles := contract.RoleTable()
	if len(approved) != len(names) || len(approved) > contract.MemberCountMax {
		return Sealed{}, contract.ESchema
	}
	seen := map[string]bool{}
	total := int64(0)
	for _, a := range approved {
		if roles[a.LogicalName][0] == "" || roles[a.LogicalName][0] != a.SchemaID || seen[a.LogicalName] {
			return Sealed{}, contract.ESchema
		}
		seen[a.LogicalName] = true
		if !sourceFile(a.Identity) {
			return Sealed{}, contract.ELink
		}
		if a.Identity.Size < 2 || a.Identity.Size > contract.MemberMax || a.Identity.Size > contract.TotalMax-total {
			return Sealed{}, contract.EBounds
		}
		total += a.Identity.Size
	}
	for _, name := range names {
		if !seen[name] {
			return Sealed{}, contract.ESchema
		}
	}
	if parent.valid() != "" || source.valid() != "" || !directory(parent.identity, true) {
		return Sealed{}, contract.ELink
	}
	if parent.identity.Device == source.identity.Device && parent.identity.Inode == source.identity.Inode {
		return Sealed{}, contract.ELink
	}
	members := make([]contract.Member, len(approved))
	for i, a := range approved {
		data, c := readSource(source, a)
		if c != "" {
			return Sealed{}, c
		}
		members[i] = contract.Member{LogicalName: a.LogicalName, Data: data}
	}
	var entropy [32]byte
	if n, e := operations.random(entropy[:]); e != nil || n != len(entropy) {
		return Sealed{}, contract.EArchitectureFailure
	}
	p := publication{parent: parent, source: source, name: "root-" + hex.EncodeToString(entropy[:])}
	if parent.valid() != "" || source.valid() != "" {
		return Sealed{}, contract.ELink
	}
	if operations.mkdir(parent.root, p.name, 0700) != nil {
		return Sealed{}, contract.ELink
	}
	var c Code
	p.identity, c = rootIdentity(parent.root, p.name)
	if c != "" {
		return Sealed{}, contract.ECleanupCustody
	}
	fail := func(c Code) (Sealed, Code) {
		if p.cleanup() != "" {
			c = contract.ECleanupCustody
		}
		return Sealed{}, c
	}
	var e error
	p.dir, e = operations.open(parent.chain[len(parent.chain)-1].file, parent.identity, p.name, openCreatedDirectory)
	if e != nil {
		return fail(openCode(e))
	}
	p.root, e = operations.openRoot(parent.root, p.name)
	if e != nil {
		return fail(contract.EArchitectureFailure)
	}
	if p.valid() != "" {
		return fail(contract.ELink)
	}
	files := make([]contract.Value, len(members))
	for i, m := range members {
		data, c := p.write(m.LogicalName, m.Data, contract.MemberMax)
		if c != "" {
			return fail(c)
		}
		id, _ := fileIdentity(p.objects[len(p.objects)-1].file)
		if id.Device == approved[i].Identity.Device && id.Inode == approved[i].Identity.Inode {
			return fail(contract.ELink)
		}
		members[i].Data = data
		o := stringFields(map[string]string{"logical_name": m.LogicalName, "relative_path": m.LogicalName, "sha256": hexDigest(sha256.Sum256(data)), "media_type": "application/json", "schema_id": approved[i].SchemaID, "purpose": roles[m.LogicalName][1], "sensitivity": "sanitized", "source_record_sha256": hexDigest(approved[i].SourceRecordSHA256), "candidate": template.Candidate, "package_sha256": hexDigest(template.PackageSHA256), "authorization_ref": template.AuthorizationRef})
		o["byte_size"] = contract.UintValue(uint64(len(data)))
		files[i] = contract.ObjectValue(o)
	}
	o := stringFields(map[string]string{"audit_id": template.AuditID, "created_at_utc": template.CreatedAtUTC, "candidate": template.Candidate, "package_sha256": hexDigest(template.PackageSHA256), "authorization_ref": template.AuthorizationRef, "profile": template.Profile, "schema_id": "HAI_MANIFEST_V2", "closure_scheme": "EXTERNAL_CJ_BASE64_V2"})
	o["manifest_version"] = contract.UintValue(2)
	o["files"] = contract.ArrayValue(files)
	o["total_files"] = contract.UintValue(uint64(len(members)))
	o["total_bytes"] = contract.UintValue(uint64(total))
	manifest := contract.ObjectValue(o)
	if c := contract.ValidateDocument("HAI_MANIFEST_V2", manifest); c != "" {
		return fail(c)
	}
	manifestRaw, c := contract.EncodeCJ2(manifest, contract.ManifestLimits)
	if c != "" {
		return fail(c)
	}
	wire, c := contract.EncodeBundle(contract.Bundle{Manifest: manifest, Members: members})
	if c != "" {
		return fail(c)
	}
	if _, c = p.write("manifest.json", manifestRaw, 65536); c != "" {
		return fail(c)
	}
	if _, c = p.write("bundle.cj2", wire, contract.WireMax); c != "" {
		return fail(c)
	}
	if p.valid() != "" {
		return fail(contract.ELink)
	}
	if operations.sync(p.dir) != nil {
		return fail(contract.EArchitectureFailure)
	}
	if p.valid() != "" {
		return fail(contract.ELink)
	}
	if operations.sync(parent.chain[len(parent.chain)-1].file) != nil {
		return fail(contract.EArchitectureFailure)
	}
	if p.valid() != "" {
		return fail(contract.ELink)
	}
	receipt := stringFields(map[string]string{"schema_id": "HAI_GO_SEAL_RECEIPT_V3", "logical_root": p.name, "status": "SEALED", "manifest_sha256": hexDigest(contract.ManifestDigest(manifest)), "input_digest": hexDigest(contract.InputDigest(wire)), "wire_sha256": hexDigest(sha256.Sum256(wire))})
	receipt["wire_bytes"] = contract.UintValue(uint64(len(wire)))
	receiptRaw, c := contract.EncodeCJ2(contract.ObjectValue(receipt), contract.ReportLimits)
	if c != "" {
		return fail(c)
	}
	if c = p.release(); c != "" {
		return Sealed{}, contract.ECleanupCustody
	}
	return Sealed{Wire: wire, Manifest: manifestRaw, Receipt: receiptRaw, LogicalRoot: p.name}, ""
}
