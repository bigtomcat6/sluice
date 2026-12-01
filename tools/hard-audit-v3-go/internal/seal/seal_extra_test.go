package seal

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"hard-audit-v3-go/internal/contract"
	"hard-audit-v3-go/internal/testfixture"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"
)

type sealScope struct { parent,source *HeldRoot; parentPath,sourcePath string; approved []SourceApproval; template ManifestTemplate }
func fixture(t *testing.T,c testfixture.Case) sealScope {
	t.Helper();p,s:=t.TempDir(),t.TempDir()
	if os.Chmod(p,0700)!=nil || os.Chmod(s,0700)!=nil { t.Fatal("private scope") }
	b,code:=contract.ParseBundle(c.Bundle);if code!="" { t.Fatal(code) }
	for _,m:=range b.Members { if os.WriteFile(filepath.Join(s,m.LogicalName),m.Data,0600)!=nil { t.Fatal("source") } }
	x:=sealScope{parentPath:p,sourcePath:s};x.approved,x.template=fixtureInputs(t,b,s)
	x.parent,code=OpenApprovedRoot(p,approvals(t,p));if code!="" { t.Fatal(code) }
	x.source,code=OpenApprovedRoot(s,approvals(t,s));if code!="" { t.Fatal(code) }
	t.Cleanup(func(){x.source.Close();x.parent.Close()});return x
}
func noOutput(t *testing.T,path string) { t.Helper();entries,e:=os.ReadDir(path);if e!=nil || len(entries)!=0 { t.Fatalf("owned leftovers %v %v",entries,e) } }
func txt(v contract.Value,k string)string { x,_:=v.Get(k);s,_:=x.String();return s }

// Reuse only an owned test descriptor; the replacement is a public fixture.
func reuseFD(t *testing.T, f *os.File) int {
	t.Helper()
	foreign, e := os.Open(t.TempDir())
	if e != nil { t.Fatal(e) }
	defer foreign.Close()
	fd := int(f.Fd())
	if syscall.Dup2(int(foreign.Fd()), fd) != nil { t.Fatal("replace owned descriptor") }
	t.Cleanup(func(){ syscall.Close(fd) })
	return fd
}
func remainsOpen(t *testing.T, fd int) {
	t.Helper()
	var s syscall.Stat_t
	if e := syscall.Fstat(fd, &s); e != nil { t.Fatalf("foreign descriptor was closed: %v", e) }
}
func TestSealCloseout(t *testing.T) {
	t.Run("held_foreign_fd_survives_close_and_gc",func(t *testing.T){
		p:=t.TempDir();r,c:=OpenApprovedRoot(p,approvals(t,p));if c!="" { t.Fatal(c) }
		fd:=reuseFD(t,r.chain[len(r.chain)-1].file)
		first:=r.Close()
		remainsOpen(t,fd)
		if first!=contract.ECleanupCustody || r.Close()!=first || r.valid()!=contract.ELink { t.Fatal("lost custody/repeated close",first) }
		r=nil
		for i:=0;i<3;i++ { runtime.GC();runtime.Gosched() }
		remainsOpen(t,fd)
	})
	t.Run("owned_handles_released",func(t *testing.T){
		p:=t.TempDir();r,c:=OpenApprovedRoot(p,approvals(t,p));if c!="" { t.Fatal(c) }
		var fds []int;for _,a:=range r.chain { fds=append(fds,int(a.file.Fd())) };root:=r.root
		if r.Close()!="" || r.Close()!="" { t.Fatal("normal release") }
		for _,fd:=range fds { var s syscall.Stat_t;if syscall.Fstat(fd,&s)!=syscall.EBADF { t.Fatal("owned descriptor leaked") } }
		if _,e:=root.Stat(".");e==nil { t.Fatal("owned Root leaked") }
	})
	t.Run("publication_foreign_fd_survives_release",func(t *testing.T){
		f,e:=os.Open(t.TempDir());if e!=nil { t.Fatal(e) };id,c:=fileIdentity(f);if c!="" { t.Fatal(c) }
		p:=publication{dir:f,identity:id};fd:=reuseFD(t,f)
		first:=p.release();remainsOpen(t,fd)
		if first!=contract.ECleanupCustody || p.release()!=first { t.Fatal("publication release",first) }
		p=publication{};f=nil;runtime.GC();runtime.Gosched();remainsOpen(t,fd)
	})
	t.Run("publication_owned_handles_released",func(t *testing.T){
		x:=fixture(t,testfixture.Synthetic());old:=operations;defer func(){operations=old}();var fds []int;var root *os.Root
		operations.open=func(f *os.File,id Identity,n string,k openKind)(*os.File,error){out,e:=old.open(f,id,n,k);if e==nil && k!=openSource { fds=append(fds,int(out.Fd())) };return out,e}
		operations.openRoot=func(r *os.Root,n string)(*os.Root,error){out,e:=old.openRoot(r,n);root=out;return out,e}
		if _,c:=Seal(x.parent,x.source,x.approved,x.template);c!="" { t.Fatal(c) }
		if len(fds)!=5 || root==nil { t.Fatal("publication handles not observed") }
		for _,fd:=range fds { var s syscall.Stat_t;if syscall.Fstat(fd,&s)!=syscall.EBADF { t.Fatal("publication descriptor leaked") } }
		if _,e:=root.Stat(".");e==nil { t.Fatal("publication Root leaked") }
	})
	t.Run("foreign_root_quarantined",func(t *testing.T){
		p:=t.TempDir();r,c:=OpenApprovedRoot(p,approvals(t,p));if c!="" { t.Fatal(c) }
		if r.root.Close()!=nil { t.Fatal("release owned root") }
		foreign,e:=os.OpenRoot(t.TempDir());if e!=nil { t.Fatal(e) };defer foreign.Close();r.root=foreign
		if r.Close()!=contract.ECleanupCustody { t.Fatal("foreign Root release accepted") }
		if _,e:=foreign.Stat(".");e!=nil { t.Fatal("foreign Root closed",e) }
	})
	t.Run("cleanup_release_error_propagated",func(t *testing.T){
		x:=fixture(t,testfixture.Synthetic());old:=operations;defer func(){operations=old}()
		var dir *os.File;fd:=-1
		operations.open=func(f *os.File,id Identity,n string,k openKind)(*os.File,error){out,e:=old.open(f,id,n,k);if k==openCreatedDirectory { dir=out };return out,e}
		operations.write=func(*os.File,[]byte)(int,error){return 0,syscall.EIO}
		operations.remove=func(r *os.Root,n string)error{e:=old.remove(r,n);if e==nil && strings.HasPrefix(n,"root-") { fd=reuseFD(t,dir) };return e}
		_,c:=Seal(x.parent,x.source,x.approved,x.template)
		if fd<0 { t.Fatal("cleanup release boundary not reached") };remainsOpen(t,fd)
		if c!=contract.ECleanupCustody { t.Fatal("cleanup discarded release failure",c) };noOutput(t,x.parentPath)
	})
	t.Run("cleanup_closed_fd_error_propagated",func(t *testing.T){
		x:=fixture(t,testfixture.Synthetic());old:=operations;defer func(){operations=old}();var dir *os.File
		operations.open=func(f *os.File,id Identity,n string,k openKind)(*os.File,error){out,e:=old.open(f,id,n,k);if k==openCreatedDirectory { dir=out };return out,e}
		operations.write=func(*os.File,[]byte)(int,error){return 0,syscall.EIO}
		operations.remove=func(r *os.Root,n string)error{e:=old.remove(r,n);if e==nil && strings.HasPrefix(n,"root-") { if dir.Close()!=nil { t.Fatal("force release error") } };return e}
		_,c:=Seal(x.parent,x.source,x.approved,x.template)
		if c!=contract.ECleanupCustody { t.Fatal("cleanup discarded release failure",c) };noOutput(t,x.parentPath)
	})
}

func testExactCustody(t *testing.T) {
	t.Run("unsupported_primitive_fails_closed",func(t *testing.T){
		x:=fixture(t,testfixture.Synthetic());old:=operations;defer func(){operations=old}();reads:=0
		operations.open=func(*os.File,Identity,string,openKind)(*os.File,error){return nil,syscall.ENOSYS}
		operations.read=func(f *os.File,b []byte)(int,error){reads++;return old.read(f,b)}
		_,c:=Seal(x.parent,x.source,x.approved,x.template);if c!=contract.EArchitectureFailure || reads!=0 { t.Fatal("unsupported native fallback",c,reads) };noOutput(t,x.parentPath)
	})
	t.Run("zero_and_foreign_capabilities",func(t *testing.T){
		x:=fixture(t,testfixture.Synthetic());zero:=&HeldRoot{}
		for _,r:=range []*HeldRoot{nil,zero} { if _,c:=Seal(r,x.source,x.approved,x.template);c!=contract.ELink { t.Fatal("unauthenticated capability",c) } }
		foreign,e:=os.Open(x.parentPath);if e!=nil { t.Fatal(e) };defer foreign.Close()
		if f,e:=openDescriptor(foreign,x.source.identity,"approved-a.json",openSource);e==nil { f.Close();t.Fatal("foreign FD borrowed identity") }
		f:=x.source.chain[len(x.source.chain)-1].file;fd:=int(f.Fd());if syscall.Close(fd)!=nil { t.Fatal("close own descriptor") };if syscall.Dup2(int(foreign.Fd()),fd)!=nil { t.Fatal("reuse own descriptor") }
		if _,c:=Seal(x.parent,x.source,x.approved,x.template);c!=contract.ELink { t.Fatal("reused descriptor admitted",c) };noOutput(t,x.parentPath)
	})
	t.Run("prefix_lookalikes_are_not_inputs",func(t *testing.T){
		x:=fixture(t,testfixture.Synthetic())
		for _,n:=range []string{"m-deadbeef","wire-"+strings.Repeat("42",32),"root-"+strings.Repeat("42",32)} {
			p:=filepath.Join(x.sourcePath,n);if os.WriteFile(p,[]byte("PUBLIC_UNREAD_DECOY"),0600)!=nil { t.Fatal("lookalike") };x.approved[0].LogicalName=n;x.approved[0].Identity=pin(t,p)
			_,c:=Seal(x.parent,x.source,x.approved,x.template);if c!=contract.ESchema { t.Fatal("lookalike promoted",c) };noOutput(t,x.parentPath)
		}
	})
	t.Run("native_symlink_fifo_and_closed_names",func(t *testing.T){
		x:=fixture(t,testfixture.Synthetic());file:=x.source.chain[len(x.source.chain)-1].file
		for _,kind:=range []string{"confined","outside","same_inode","fifo"} {
			t.Run(kind,func(t *testing.T){
				p:=filepath.Join(x.sourcePath,"approved-a.json");if os.Remove(p)!=nil { t.Fatal("remove owned source") }
				switch kind {
				case "confined": if os.Symlink("approved-b.json",p)!=nil { t.Fatal("alias") }
				case "outside": out:=filepath.Join(t.TempDir(),"decoy.json");if os.WriteFile(out,[]byte("DECOY_SECRET_MARKER_PUBLIC_UNREAD"),0600)!=nil || os.Symlink(out,p)!=nil { t.Fatal("outside alias") }
				case "same_inode": q:=filepath.Join(x.sourcePath,"hidden.json");if os.WriteFile(q,[]byte(`{"fixture":"a"}`),0600)!=nil || os.Symlink("hidden.json",p)!=nil { t.Fatal("same inode alias") }
				case "fifo": if syscall.Mkfifo(p,0600)!=nil { t.Fatal("fifo") }
				}
				f,e:=openDescriptor(file,x.source.identity,"approved-a.json",openSource)
				if kind=="fifo" { if e!=nil { t.Fatal("nonblock FIFO open",e) };defer f.Close();id,c:=fileIdentity(f);if c!="" || id.Mode&syscall.S_IFMT!=syscall.S_IFIFO { t.Fatal("FIFO identity") } } else { if e==nil { f.Close();t.Fatal("native opener followed alias") };if e!=syscall.ELOOP { t.Fatal("native nofollow errno",e) } }
				// No target content read in any primitive branch.
			})
		}
		for _,name:=range []string{"",".","..","../approved-a.json","/approved-a.json",`x\approved-a.json`,"approved-a.json\x00","*.json","unknown.json"} { if f,e:=openDescriptor(file,x.source.identity,name,openSource);e==nil { f.Close();t.Fatal("unapproved native basename") } }
		if f,e:=openDescriptor(file,x.source.identity,"approved-b.json",openKind(255));e==nil { f.Close();t.Fatal("unknown flags route") }
	})
	t.Run("actual_ab_decoy_trace",func(t *testing.T){
		x:=fixture(t,testfixture.Synthetic());foreign:=t.TempDir();marker:=[]byte("DECOY_SECRET_MARKER_PUBLIC_UNREAD")
		for _,p:=range []string{filepath.Join(foreign,"approved-a.json"),filepath.Join(x.sourcePath,"unapproved.json")} { if os.WriteFile(p,marker,0600)!=nil { t.Fatal("decoy") } }
		old:=operations;defer func(){operations=old}();var trace []string;names:=map[*os.File]string{}
		operations.open=func(dir *os.File,id Identity,n string,k openKind)(*os.File,error){f,e:=old.open(dir,id,n,k);if dir==x.source.chain[len(x.source.chain)-1].file { if k!=openSource || id!=x.source.identity { t.Fatal("source custody operation") };trace=append(trace,"open:"+n);if f!=nil { names[f]=n } };return f,e}
		operations.read=func(f *os.File,b []byte)(int,error){n,e:=old.read(f,b);if name,ok:=names[f];ok { trace=append(trace,"read:"+name) };return n,e}
		s,c:=Seal(x.parent,x.source,x.approved,x.template);if c!="" { t.Fatal(c) }
		want:="open:approved-a.json|read:approved-a.json|read:approved-a.json|read:approved-a.json|read:approved-a.json|open:approved-b.json|read:approved-b.json|read:approved-b.json|read:approved-b.json|read:approved-b.json"
		if strings.Join(trace,"|")!=want { t.Fatal(trace) };d:=sha256.Sum256(marker)
		if bytes.Contains(s.Wire,marker) || bytes.Contains(s.Receipt,marker) || bytes.Contains(s.Receipt,[]byte(hex.EncodeToString(d[:]))) { t.Fatal("decoy content/digest disclosed") }
	})
	for _,kind:=range []string{"relative","absolute","traversal","backslash","nul","glob","alias","schema","duplicate","wrong_inode","wrong_size","wrong_mtime","wrong_uid","wrong_mode","wrong_nlink","foreign_basename","leaf_symlink","hardlink","fifo","directory","source_group","parent_group","closed","borrowed","root_fd_closed","stale_root"} {
		t.Run(kind,func(t *testing.T){
			x:=fixture(t,testfixture.Synthetic());p:=filepath.Join(x.sourcePath,"approved-a.json")
			switch kind {
			case "relative":x.approved[0].LogicalName="a.json"
			case "absolute":x.approved[0].LogicalName=p
			case "traversal":x.approved[0].LogicalName="../approved-a.json"
			case "backslash":x.approved[0].LogicalName=`x\approved-a.json`
			case "nul":x.approved[0].LogicalName="approved-a.json\x00"
			case "glob":x.approved[0].LogicalName="*.json"
			case "alias":x.approved[0].LogicalName="$ROOT/approved-a.json"
			case "schema":x.approved[0].SchemaID="SYNTHETIC_B_V2"
			case "duplicate":x.approved[1]=x.approved[0]
			case "wrong_inode":x.approved[0].Identity.Inode++
			case "wrong_size":x.approved[0].Identity.Size++
			case "wrong_mtime":x.approved[0].Identity.MtimeNs++
			case "wrong_uid":x.approved[0].Identity.UID++
			case "wrong_mode":x.approved[0].Identity.Mode^=0400
			case "wrong_nlink":x.approved[0].Identity.Nlink++
			case "foreign_basename":q:=filepath.Join(t.TempDir(),"approved-a.json");if os.WriteFile(q,[]byte(`{"fixture":"a"}`),0600)!=nil { t.Fatal("foreign") };x.approved[0].Identity=pin(t,q)
			case "leaf_symlink":os.Remove(p);os.Symlink(filepath.Join(x.sourcePath,"approved-b.json"),p)
			case "hardlink":os.Link(p,p+"-link")
			case "fifo":os.Remove(p);if syscall.Mkfifo(p,0600)!=nil { t.Fatal("fifo") }
			case "directory":os.Remove(p);os.Mkdir(p,0700)
			case "source_group":os.Chmod(p,0620)
			case "parent_group":os.Chmod(x.parentPath,0720)
			case "closed":x.source.Close()
			case "borrowed":copy:=*x.source;x.source=&copy
			case "root_fd_closed":x.source.root.Close()
			case "stale_root":os.Chmod(x.sourcePath,0740)
			}
			old:=operations;defer func(){operations=old}();reads,output:=0,0
			operations.read=func(f *os.File,b []byte)(int,error){reads++;return old.read(f,b)}
			operations.mkdir=func(r *os.Root,n string,m os.FileMode)error{output++;return old.mkdir(r,n,m)}
			_,c:=Seal(x.parent,x.source,x.approved,x.template);if c=="" || reads!=0 || output!=0 { t.Fatal("unapproved access",c,reads,output) };noOutput(t,x.parentPath)
		})
	}
	t.Run("full_schema_and_bounds",func(t *testing.T){
		for _,b:=range [][]byte{[]byte(`{"fixture":"c"}`),[]byte(`{"extra":true,"fixture":"a"}`),[]byte(`{"fixture":"a"}`+"\n"),[]byte(`{"fixture":"a","fixture":"b"}`),bytes.Repeat([]byte("x"),contract.MemberMax+1)} { x:=fixture(t,testfixture.Synthetic());p:=filepath.Join(x.sourcePath,"approved-a.json");if os.WriteFile(p,b,0600)!=nil { t.Fatal("mutation") };x.approved[0].Identity=pin(t,p);_,c:=Seal(x.parent,x.source,x.approved,x.template);if c=="" { t.Fatal("invalid schema") };noOutput(t,x.parentPath) }
	})
	t.Run("exact_credential_patterns",func(t *testing.T){
		fakeSecret := "fake-secret-000000"
		for _, s := range []string{
			"API_key='" + fakeSecret,
			"secret:" + fakeSecret,
			"password " + fakeSecret,
			"bearer=" + fakeSecret,
			"Authorization:" + fakeSecret,
			"sk-" + strings.Repeat("0", 24),
			"DECOY_SECRET_MARKER",
			"-----BEGIN RSA PRIVATE KEY-----",
		} {
			if scan([]byte(s)) != contract.ECredentialPattern {
				t.Fatal("fixed credential pattern missed")
			}
		}
		if scan([]byte("sk-0123456789012345678"))!="" { t.Fatal("pattern false positive") }
	})
}

func testPublicationChecks(t *testing.T) {
	t.Run("late_foreign_member_swap_quarantine",func(t *testing.T){
		x:=fixture(t,testfixture.Synthetic());old:=operations;defer func(){operations=old}();var root,foreign string
		operations.mkdir=func(r *os.Root,n string,m os.FileMode)error{root=filepath.Join(x.parentPath,n);return old.mkdir(r,n,m)}
		operations.sync=func(f *os.File)error{e:=old.sync(f);if e==nil && f==x.parent.chain[len(x.parent.chain)-1].file { foreign=filepath.Join(root,"approved-a.json");if os.Rename(foreign,foreign+"-owned-quarantine")!=nil || os.WriteFile(foreign,[]byte("PUBLIC_FOREIGN_LATE_INODE"),0600)!=nil { t.Fatal("late foreign swap") } };return e}
		_,c:=Seal(x.parent,x.source,x.approved,x.template);if c!=contract.ECleanupCustody { t.Fatal("late foreign member swap not quarantined",c) };b,e:=os.ReadFile(foreign);if e!=nil || string(b)!="PUBLIC_FOREIGN_LATE_INODE" { t.Fatal("late foreign inode deleted") }
	})
	t.Run("created_private_mode_failure_cleanup",func(t *testing.T){
		x:=fixture(t,testfixture.Synthetic());old:=operations;defer func(){operations=old}()
		operations.mkdir=func(r *os.Root,n string,m os.FileMode)error{if e:=old.mkdir(r,n,m);e!=nil { return e };return os.Chmod(filepath.Join(x.parentPath,n),0500)}
		_,c:=Seal(x.parent,x.source,x.approved,x.template);if c=="" || c==contract.ECleanupCustody { t.Fatal("registered own private-mode failure falsely quarantined",c) };noOutput(t,x.parentPath)
	})
	t.Run("double_read_digest_with_restored_mtime",func(t *testing.T){
		x:=fixture(t,testfixture.Synthetic());old:=operations;defer func(){operations=old}();changed:=false;path:=filepath.Join(x.sourcePath,"approved-a.json");before:=x.approved[0].Identity
		operations.read=func(f *os.File,b []byte)(int,error){n,e:=old.read(f,b);if f.Name()=="approved-a.json" && e==io.EOF && !changed { changed=true;if os.WriteFile(path,[]byte(`{"fixture":"b"}`),0600)!=nil { t.Fatal("public mutation") };stamp:=time.Unix(0,before.MtimeNs);if os.Chtimes(path,stamp,stamp)!=nil { t.Fatal("restore controlled mtime") };if pin(t,path)!=before { t.Fatal("metadata not restored for digest-only race") } };return n,e}
		_,c:=Seal(x.parent,x.source,x.approved,x.template);if c!=contract.ESourceChanged { t.Fatal("double read digest mismatch not detected",c) };noOutput(t,x.parentPath)
		// This detects this controlled between-read race, not an excluded actor
		// restoring both bytes and all metadata across every observation.
	})
	t.Run("exclusive_object_and_symlink_collision",func(t *testing.T){
		for _,name:=range []string{"approved-a.json","manifest.json","bundle.cj2"} { t.Run(name,func(t *testing.T){
		for _,kind:=range []string{"file","symlink"} { t.Run(kind,func(t *testing.T){
			x:=fixture(t,testfixture.Synthetic());old:=operations;defer func(){operations=old}();var created,foreign string
			operations.mkdir=func(r *os.Root,n string,m os.FileMode)error{created=filepath.Join(x.parentPath,n);return old.mkdir(r,n,m)}
			operations.open=func(dir *os.File,id Identity,n string,k openKind)(*os.File,error){
				if k==openCreatedFile && n==name { foreign=filepath.Join(created,n);if kind=="file" { if os.WriteFile(foreign,[]byte("PUBLIC_FOREIGN_INODE"),0600)!=nil { t.Fatal("foreign file") } } else if os.Symlink(filepath.Join(x.sourcePath,"approved-a.json"),foreign)!=nil { t.Fatal("foreign alias") } }
				return old.open(dir,id,n,k)
			}
			_,c:=Seal(x.parent,x.source,x.approved,x.template);if c!=contract.ECleanupCustody { t.Fatal("unregistered object was removed",c) };if _,e:=os.Lstat(foreign);e!=nil { t.Fatal("foreign object deleted") }
		}) }
		}) }
	})
	t.Run("source_records_independent_and_inputs_frozen",func(t *testing.T){
		x:=fixture(t,testfixture.Synthetic());want:=sha256.Sum256([]byte("PUBLIC_INDEPENDENT_SOURCE_RECORD"));x.approved[0].SourceRecordSHA256=want
		old:=operations;defer func(){operations=old}();operations.random=func(b []byte)(int,error){x.approved[0].LogicalName="unknown.json";x.approved[0].SourceRecordSHA256=contract.Digest{};x.template.Candidate="bad";return old.random(b)}
		s,c:=Seal(x.parent,x.source,x.approved,x.template);if c!="" { t.Fatal(c) };b,c:=contract.ParseBundle(s.Wire);if c!="" { t.Fatal(c) };ff,_:=b.Manifest.Get("files");entries,_:=ff.Array()
		if txt(entries[0],"source_record_sha256")!=hex.EncodeToString(want[:]) || txt(entries[0],"sha256")==txt(entries[0],"source_record_sha256") { t.Fatal("frozen independent record overwritten") }
	})
	t.Run("actual_durability_order",func(t *testing.T){
		x:=fixture(t,testfixture.Synthetic());old:=operations;defer func(){operations=old}();var trace []string
		operations.write=func(f *os.File,b []byte)(int,error){trace=append(trace,"write:"+f.Name());return old.write(f,b)}
		operations.sync=func(f *os.File)error{n:=f.Name();if f==x.parent.chain[len(x.parent.chain)-1].file { n="parent" } else if strings.HasPrefix(n,"root-") { n="directory" };trace=append(trace,"fsync:"+n);return old.sync(f)}
		if _,c:=Seal(x.parent,x.source,x.approved,x.template);c!="" { t.Fatal(c) }
		if strings.Join(trace,"|")!="write:approved-a.json|fsync:approved-a.json|write:approved-b.json|fsync:approved-b.json|write:manifest.json|fsync:manifest.json|write:bundle.cj2|fsync:bundle.cj2|fsync:directory|fsync:parent" { t.Fatal(trace) }
	})
	t.Run("invalid_template_zero_output",func(t *testing.T){
		for _,k:=range []string{"audit","created","candidate","authorization","profile"} { x:=fixture(t,testfixture.Synthetic());switch k { case "audit":x.template.AuditID="bad";case "created":x.template.CreatedAtUTC="2026-02-30T00:00:00Z";case "candidate":x.template.Candidate="bad";case "authorization":x.template.AuthorizationRef="bad";case "profile":x.template.Profile="bad" };_,c:=Seal(x.parent,x.source,x.approved,x.template);if c!=contract.ESchema { t.Fatal(c) };noOutput(t,x.parentPath) }
	})
	t.Run("all_durable_operation_failures",func(t *testing.T){
		base:=operations;defer func(){operations=base}();var stages []string
		wrap:=func(failAt int){operations=base;index:=0;hit:=func(stage string)bool{index++;if failAt==0 { stages=append(stages,stage) };return index==failAt}
			operations.open=func(dir *os.File,id Identity,n string,k openKind)(*os.File,error){stage:=n;if strings.HasPrefix(n,"root-") { stage="created-root" };if hit("open:"+stage) { return nil,syscall.EIO };return base.open(dir,id,n,k)}
			operations.openRoot=func(r *os.Root,n string)(*os.Root,error){if hit("root-open") { return nil,syscall.EIO };return base.openRoot(r,n)}
			operations.read=func(f *os.File,b []byte)(int,error){if hit("read") { return 0,syscall.EIO };return base.read(f,b)}
			operations.write=func(f *os.File,b []byte)(int,error){if hit("write:"+f.Name()) { return 0,syscall.EIO };return base.write(f,b)}
			operations.sync=func(f *os.File)error{stage:=f.Name();s,e:=f.Stat();if e!=nil { t.Fatal(e) };if s.IsDir() { stage="parent";if strings.HasPrefix(f.Name(),"root-") { stage="directory" } };if hit("fsync:"+stage) { return syscall.EIO };return base.sync(f)}
			operations.mkdir=func(r *os.Root,n string,m os.FileMode)error{if hit("mkdir") { return syscall.EIO };return base.mkdir(r,n,m)}
			operations.random=func(b []byte)(int,error){if hit("random") { return 0,syscall.EIO };return base.random(b)}
		}
		x:=fixture(t,testfixture.Synthetic());wrap(0);if _,c:=Seal(x.parent,x.source,x.approved,x.template);c!="" { t.Fatal(c) }
		for i,stage:=range stages { t.Run(stage,func(t *testing.T){operations=base;x:=fixture(t,testfixture.Synthetic());wrap(i+1);_,c:=Seal(x.parent,x.source,x.approved,x.template);operations=base;if c=="" || c==contract.ECleanupCustody { t.Fatal("failure cleanup false quarantine",c) };noOutput(t,x.parentPath)}) }
		t.Logf("actual fail-once operation stages=%d",len(stages))
	})
	t.Run("foreign_inode_quarantine",func(t *testing.T){
		x:=fixture(t,testfixture.Synthetic());old:=operations;defer func(){operations=old}();var foreign,root string
		operations.mkdir=func(r *os.Root,n string,m os.FileMode)error{root=filepath.Join(x.parentPath,n);return old.mkdir(r,n,m)}
		operations.write=func(f *os.File,b []byte)(int,error){if f.Name()=="bundle.cj2" { foreign=filepath.Join(root,"bundle.cj2");if os.Rename(foreign,foreign+"-owned-quarantine")!=nil || os.WriteFile(foreign,[]byte("PUBLIC_FOREIGN_INODE"),0600)!=nil { t.Fatal("swap") };return 0,syscall.EIO };return old.write(f,b)}
		_,c:=Seal(x.parent,x.source,x.approved,x.template);if c!=contract.ECleanupCustody { t.Fatal(c) };b,e:=os.ReadFile(foreign);if e!=nil || string(b)!="PUBLIC_FOREIGN_INODE" { t.Fatal("foreign object unlinked") }
	})
	t.Run("exclusive_collision",func(t *testing.T){
		x:=fixture(t,testfixture.Synthetic());old:=operations;defer func(){operations=old}();operations.random=func(b []byte)(int,error){for i:=range b { b[i]=0x42 };return len(b),nil}
		p:=filepath.Join(x.parentPath,"root-"+strings.Repeat("42",32));if os.Mkdir(p,0700)!=nil { t.Fatal("collision") };_,c:=Seal(x.parent,x.source,x.approved,x.template);if c!=contract.ELink { t.Fatal(c) };if _,e:=os.Stat(p);e!=nil { t.Fatal("foreign root removed") }
	})
}

func testSourceRaces(t *testing.T) {
	for _,stage:=range []string{"before_open","after_open","during_read","after_read_mode","after_read_link","after_read_content","symlink_after_lstat","fifo_after_lstat"} {
		t.Run(stage,func(t *testing.T){
			x:=fixture(t,testfixture.Synthetic());old:=operations;defer func(){operations=old}();p:=filepath.Join(x.sourcePath,"approved-a.json");done:=false
			change:=func(){if done { return };done=true;switch stage {case "after_read_mode":os.Chmod(p,0400);case "after_read_link":os.Link(p,p+"-link");case "symlink_after_lstat":os.Rename(p,p+"-held");os.Symlink("approved-a.json-held",p);case "fifo_after_lstat":os.Remove(p);syscall.Mkfifo(p,0600);default:os.WriteFile(p,[]byte(`{"fixture":"b"}`),0600)} }
			operations.open=func(dir *os.File,id Identity,n string,k openKind)(*os.File,error){source:=dir==x.source.chain[len(x.source.chain)-1].file && n=="approved-a.json";if source && (stage=="before_open" || strings.HasSuffix(stage,"after_lstat")) { change() };f,e:=old.open(dir,id,n,k);if source && stage=="after_open" { change() };return f,e}
			reads:=0;operations.read=func(f *os.File,b []byte)(int,error){reads++;n,e:=old.read(f,b);if f.Name()=="approved-a.json" && (stage=="during_read" || e==io.EOF) { change() };return n,e}
			_,c:=Seal(x.parent,x.source,x.approved,x.template);if strings.HasSuffix(stage,"after_lstat") { if c=="" || reads!=0 { t.Fatal("alias/FIFO content read",c,reads) } } else if c!=contract.ESourceChanged { t.Fatal("source race",c) };noOutput(t,x.parentPath)
		})
	}
}
