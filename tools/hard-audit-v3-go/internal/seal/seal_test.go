package seal

import (
	"bytes"
	"encoding/hex"
	"hard-audit-v3-go/internal/contract"
	"hard-audit-v3-go/internal/testfixture"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// Current metadata is a probe, NOT authority. Tests pin only newly owned roots.
func pin(t *testing.T, path string) Identity {
	t.Helper()
	s, e := os.Lstat(path)
	if e != nil {
		t.Fatal(e)
	}
	u := s.Sys().(*syscall.Stat_t)
	return Identity{uint64(u.Dev), uint64(u.Ino), s.Size(), s.ModTime().UnixNano(), u.Uid, uint32(u.Mode), uint64(u.Nlink)}
}
func approvals(t *testing.T, path string) []AncestorApproval {
	t.Helper()
	var paths []string
	for p := path; ; p = filepath.Dir(p) {
		paths = append(paths, p)
		if p == "/" {
			break
		}
	}
	var a []AncestorApproval
	for i := len(paths) - 1; i >= 0; i-- {
		a = append(a, AncestorApproval{paths[i], pin(t, paths[i])})
	}
	return a
}
func TestSealCustody(t *testing.T) {
	t.Run("exact",testExactCustody)
	t.Run("source_races",testSourceRaces)
	t.Run("authorized_native_regular_success", func(t *testing.T) {
		p := t.TempDir()
		if os.WriteFile(filepath.Join(p,"approved-a.json"),[]byte(`{"fixture":"a"}`),0600)!=nil { t.Fatal("owned source") }
		r,c := OpenApprovedRoot(p,approvals(t,p));if c!="" { t.Fatal(c) };defer r.Close()
		f,e := openDescriptor(r.chain[len(r.chain)-1].file,r.identity,"approved-a.json",openSource)
		if e!=nil { t.Fatalf("authorized descriptor-relative REG opener unavailable: %v",e) };defer f.Close()
		id,c := fileIdentity(f);if c!="" || id!=pin(t,filepath.Join(p,"approved-a.json")) { t.Fatal("opened foreign inode") }
	})
	t.Run("approved_private_root", func(t *testing.T) {
		p := t.TempDir()
		r, c := OpenApprovedRoot(p, approvals(t, p))
		if c != "" || r == nil {
			t.Fatal("held bootstrap", c)
		}
		if r.valid() != "" {
			t.Fatal("live identity")
		}
		borrowed := *r
		if borrowed.valid() != contract.ELink || borrowed.Close() != contract.ELink || r.valid() != "" {
			t.Fatal("borrowed capability")
		}
		if r.Close() != "" || r.valid() != contract.ELink || r.Close() != "" {
			t.Fatal("closed capability")
		}
	})
	t.Run("root_openfile_follows_despite_nofollow", func(t *testing.T) {
		p := t.TempDir()
		if os.WriteFile(filepath.Join(p, "target.json"), []byte(`{"fixture":"a"}`), 0600) != nil || os.Symlink("target.json", filepath.Join(p, "alias.json")) != nil {
			t.Fatal("owned primitive fixture")
		}
		r, c := OpenApprovedRoot(p, approvals(t, p))
		if c != "" {
			t.Fatal(c)
		}
		defer r.Close()
		// The OS path opener rejects the leaf: O_NOFOLLOW itself works here.
		f, e := os.OpenFile(filepath.Join(p, "alias.json"), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
		if e == nil {
			f.Close()
			t.Fatal("native nofollow primitive unexpectedly unavailable")
		}
		// But Root resolves ELOOP by reading the link and reopening its target.
		// This successful open is the blocker, not proof of supported custody.
		f, e = r.root.OpenFile("alias.json", os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
		if e != nil {
			t.Fatal("pinned Root behavior changed: re-review primitive policy")
		}
		defer f.Close()
		actual, c := fileIdentity(f)
		if c != "" || actual != pin(t, filepath.Join(p, "target.json")) {
			t.Fatal("Root did not open the symlink target")
		}
		// No target bytes are read by this primitive characterization.
	})
	for _, kind := range []string{"relative", "traversal", "missing_pin", "wrong_inode", "wrong_uid", "group_write", "root_symlink", "root_closed", "stale_mode", "renamed_root", "reused_fd"} {
		t.Run(kind, func(t *testing.T) {
			p := t.TempDir()
			a := approvals(t, p)
			switch kind {
			case "relative":
				p = "relative"
			case "traversal":
				p += "/../alias"
			case "missing_pin":
				a = a[:len(a)-1]
			case "wrong_inode":
				a[len(a)-1].Identity.Inode++
			case "wrong_uid":
				a[len(a)-1].Identity.UID++
			case "group_write":
				if os.Chmod(p, 0770) != nil {
					t.Fatal("mode")
				}
				a = approvals(t, p)
			case "root_symlink":
				alias := p + "-alias"
				if os.Symlink(p, alias) != nil {
					t.Fatal("alias")
				}
				defer os.Remove(alias)
				p = alias
				a[len(a)-1].Path = alias
			}
			r, c := OpenApprovedRoot(p, a)
			if kind != "root_closed" && kind != "stale_mode" && kind != "renamed_root" && kind != "reused_fd" {
				if r != nil {
					r.Close()
				}
				if c == "" {
					t.Fatal("unapproved root admitted")
				}
				return
			}
			if c != "" {
				t.Fatal(c)
			}
			defer r.Close()
			switch kind {
			case "root_closed":
				r.root.Close()
			case "stale_mode":
				if os.Chmod(p, 0740) != nil {
					t.Fatal("mode")
				}
			case "renamed_root":
				moved := p + "-moved"
				if os.Rename(p, moved) != nil {
					t.Fatal("rename")
				}
				defer os.Remove(moved)
			case "reused_fd":
				f := r.chain[len(r.chain)-1].file
				fd := int(f.Fd())
				if syscall.Close(fd) != nil {
					t.Fatal("close owned fd")
				}
				q := t.TempDir()
				other, e := os.Open(q)
				if e != nil {
					t.Fatal(e)
				}
				defer other.Close()
				if syscall.Dup2(int(other.Fd()), fd) != nil {
					t.Fatal("reuse owned fd")
				}
			}
			if r.valid() != contract.ELink {
				t.Fatal("stale or reused root capability")
			}
		})
	}
}
func TestSealPublication(t *testing.T) {
	t.Run("checks",testPublicationChecks)
	for i, c := range []testfixture.Case{testfixture.Synthetic(), testfixture.Incident(), testfixture.GoBoundary(1), testfixture.GoBoundary(2), testfixture.GoBoundary(3)} {
		t.Run([]string{"synthetic", "incident", "go1", "go2", "go3"}[i], func(t *testing.T) {
			p := t.TempDir()
			source := t.TempDir()
			if os.Chmod(p, 0700) != nil || os.Chmod(source, 0700) != nil {
				t.Fatal("private owned roots")
			}
			b, code := contract.ParseBundle(c.Bundle)
			if code != "" {
				t.Fatal(code)
			}
			for _, m := range b.Members {
				if os.WriteFile(filepath.Join(source, m.LogicalName), m.Data, 0600) != nil {
					t.Fatal("synthetic source")
				}
			}
			parent, code := OpenApprovedRoot(p, approvals(t, p))
			if code != "" {
				t.Fatal(code)
			}
			defer parent.Close()
			src, code := OpenApprovedRoot(source, approvals(t, source))
			if code != "" {
				t.Fatal(code)
			}
			defer src.Close()
			approved, template := fixtureInputs(t, b, source)
			s, code := Seal(parent, src, approved, template)
			if code != "" {
				t.Fatal("required real publication unavailable", code)
			}
			if !bytes.Equal(s.Wire,c.Bundle) {
				t.Fatal("publication differs from independently pinned canonical fixture")
			}
			root:=filepath.Join(p,s.LogicalRoot)
			if id:=pin(t,root);id.Mode&0777!=0700 || id.UID!=uint32(os.Getuid()) { t.Fatal("private publication root") }
			for _,m:=range b.Members {
				original:=pin(t,filepath.Join(source,m.LogicalName));copy:=pin(t,filepath.Join(root,m.LogicalName))
				if original.Inode==copy.Inode || !sourceFile(copy) { t.Fatal("not a private independent inode") }
				raw,e:=os.ReadFile(filepath.Join(root,m.LogicalName));if e!=nil || !bytes.Equal(raw,m.Data) { t.Fatal("real copy bytes") }
				raw,e=os.ReadFile(filepath.Join(source,m.LogicalName));if e!=nil || !bytes.Equal(raw,m.Data) { t.Fatal("source modified") }
				v,c:=contract.ParseCJ2(m.Data,contract.DocumentLimits);if c!="" || contract.ValidateDocument(contract.RoleTable()[m.LogicalName][0],v)!="" { t.Fatal("full member schema") }
			}
			for _,n:=range []string{"manifest.json","bundle.cj2"} { if !sourceFile(pin(t,filepath.Join(root,n))) { t.Fatal("private metadata") } }
		})
	}
}

func fixtureInputs(t *testing.T, b contract.Bundle, source string) ([]SourceApproval, ManifestTemplate) {
	t.Helper()
	text := func(v contract.Value, key string) string {
		x, _ := v.Get(key)
		s, _ := x.String()
		return s
	}
	digest := func(s string) contract.Digest {
		raw, e := hex.DecodeString(s)
		if e != nil || len(raw) != 32 {
			t.Fatal("fixture digest")
		}
		var d contract.Digest
		copy(d[:], raw)
		return d
	}
	ff, _ := b.Manifest.Get("files")
	entries, _ := ff.Array()
	var approved []SourceApproval
	for _, e := range entries {
		name := text(e, "logical_name")
		approved = append(approved, SourceApproval{name, text(e, "schema_id"), pin(t, filepath.Join(source, name)), digest(text(e, "source_record_sha256"))})
	}
	template := ManifestTemplate{AuditID: text(b.Manifest, "audit_id"), CreatedAtUTC: text(b.Manifest, "created_at_utc"), Candidate: text(b.Manifest, "candidate"), AuthorizationRef: text(b.Manifest, "authorization_ref"), Profile: text(b.Manifest, "profile"), PackageSHA256: digest(text(b.Manifest, "package_sha256"))}
	if contract.ValidateTemplate(template) != "" {
		t.Fatal("fixture template")
	}
	return approved, template
}
