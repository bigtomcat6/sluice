// Package seal owns trusted filesystem custody, never verifier authority.
package seal

import (
	"hard-audit-v3-go/internal/contract"
	"os"
	"strings"
	"sync"
	"syscall"
)

type Code = contract.Code
type ManifestTemplate = contract.ManifestTemplate
type Identity struct {
	Device, Inode uint64
	Size, MtimeNs int64
	UID, Mode     uint32
	Nlink         uint64
}
type AncestorApproval struct {
	Path     string
	Identity Identity
}
type SourceApproval struct {
	LogicalName, SchemaID string
	Identity              Identity
	SourceRecordSHA256    contract.Digest
}
type heldAncestor struct {
	path     string
	file     *os.File
	identity Identity
}
type HeldRoot struct {
	owner     *HeldRoot
	root      *os.Root
	chain     []heldAncestor
	identity  Identity
	closeCode Code
}

// Keep only lost-custody wrappers reachable for the process lifetime. Merely
// skipping Close is unsafe: Go's private File/Root finalizer could later close
// a reused foreign FD. Each release invalidates its pointer exactly once, so
// repeat Close cannot grow quarantine. No private os internals are accessed.
var quarantine struct {
	sync.Mutex
	wrappers []any
}

func retainLost(wrapper any) {
	quarantine.Lock()
	quarantine.wrappers = append(quarantine.wrappers, wrapper)
	quarantine.Unlock()
}
func releaseFile(held **os.File, identity Identity) Code {
	f := *held
	*held = nil
	if f == nil {
		return ""
	}
	live, c := fileIdentity(f)
	if c != "" || !sameObject(live, identity) {
		retainLost(f)
		return contract.ECleanupCustody
	}
	if f.Close() != nil {
		return contract.ECleanupCustody
	}
	return ""
}
func releaseRoot(held **os.Root, identity Identity) Code {
	r := *held
	*held = nil
	if r == nil {
		return ""
	}
	live, c := rootIdentity(r, ".")
	if c != "" || !sameObject(live, identity) {
		retainLost(r)
		return contract.ECleanupCustody
	}
	if r.Close() != nil {
		return contract.ECleanupCustody
	}
	return ""
}

// Exact explicit prefixes only; os.Root confinement is NOT a symlink policy.
// Pins come from Main. Root compromise and a malicious same-UID controller
// restoring metadata/held memory are outside this custody threat model.
func OpenApprovedRoot(path string, ancestors []AncestorApproval) (*HeldRoot, Code) {
	if path == "" || path[0] != '/' || strings.Contains(path, "\\") || strings.ContainsRune(path, 0) {
		return nil, contract.ELink
	}
	prefixes := []string{"/"}
	if path != "/" {
		p := ""
		for _, part := range strings.Split(path[1:], "/") {
			if part == "" || part == "." || part == ".." {
				return nil, contract.ELink
			}
			p += "/" + part
			prefixes = append(prefixes, p)
		}
	}
	if len(prefixes) != len(ancestors) {
		return nil, contract.EProvenance
	}
	r := &HeldRoot{}
	fail := func(c Code) (*HeldRoot, Code) {
		if r.Close() != "" {
			c = contract.ECleanupCustody
		}
		return nil, c
	}
	for i, p := range prefixes {
		a := ancestors[i]
		if a.Path != p {
			return fail(contract.EProvenance)
		}
		before, c := pathIdentity(p)
		if c != "" || before != a.Identity || !directory(before, false) {
			return fail(contract.ELink)
		}
		f, e := os.OpenFile(p, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_DIRECTORY|syscall.O_NONBLOCK, 0)
		if e != nil {
			return fail(contract.EArchitectureFailure)
		}
		r.chain = append(r.chain, heldAncestor{p, f, before})
		after, c := fileIdentity(f)
		if c != "" || after != before {
			return fail(contract.ESourceChanged)
		}
	}
	var e error
	r.root, e = os.OpenRoot(path)
	if e != nil {
		return fail(contract.EArchitectureFailure)
	}
	r.identity = ancestors[len(ancestors)-1].Identity
	if r.identity.UID != uint32(os.Getuid()) {
		return fail(contract.ELink)
	}
	r.owner = r
	if c := r.valid(); c != "" {
		return fail(c)
	}
	return r, ""
}
func (r *HeldRoot) valid() Code {
	if r == nil || r.owner != r || r.root == nil || len(r.chain) == 0 {
		return contract.ELink
	}
	for _, a := range r.chain {
		live, c := fileIdentity(a.file)
		if c != "" || !sameObject(live, a.identity) || !directory(live, false) {
			return contract.ELink
		}
		path, c := pathIdentity(a.path)
		if c != "" || !sameObject(path, live) {
			return contract.ELink
		}
	}
	s, e := r.root.Stat(".")
	if e != nil {
		return contract.ELink
	}
	id, c := statIdentity(s)
	if c != "" || !sameObject(id, r.identity) {
		return contract.ELink
	}
	return ""
}
func (r *HeldRoot) Close() Code {
	if r == nil {
		return ""
	}
	if r.owner != nil && r.owner != r {
		return contract.ELink
	}
	r.owner = nil
	if c := releaseRoot(&r.root, r.identity); c != "" {
		r.closeCode = c
	}
	for i := range r.chain {
		a := &r.chain[i]
		if c := releaseFile(&a.file, a.identity); c != "" {
			r.closeCode = c
		}
	}
	r.chain = nil
	return r.closeCode
}
