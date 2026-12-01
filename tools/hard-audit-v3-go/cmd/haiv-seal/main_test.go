package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"hard-audit-v3-go/internal/contract"
	"hard-audit-v3-go/internal/seal"
	"hard-audit-v3-go/internal/testfixture"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func enc(t *testing.T,v contract.Value)[]byte { t.Helper();b,c:=contract.EncodeCJ2(v,contract.DocumentLimits);if c!="" { t.Fatal(c) };return b }
func str(v contract.Value,k string)string { x,_:=v.Get(k);s,_:=x.String();return s }
func obj(s map[string]string)map[string]contract.Value { o:=map[string]contract.Value{};for k,v:=range s { o[k]=contract.StringValue(v) };return o }
func identity(t *testing.T,p string)contract.Value {
	t.Helper();s,e:=os.Lstat(p);if e!=nil { t.Fatal(e) };u:=s.Sys().(*syscall.Stat_t)
	return contract.ObjectValue(map[string]contract.Value{"device":contract.UintValue(uint64(u.Dev)),"inode":contract.UintValue(uint64(u.Ino)),"size":contract.UintValue(uint64(s.Size())),"mtime_ns":contract.StringValue(strconv.FormatInt(s.ModTime().UnixNano(),10)),"uid":contract.UintValue(uint64(u.Uid)),"mode":contract.UintValue(uint64(u.Mode)),"nlink":contract.UintValue(uint64(u.Nlink))})
}
func rootControl(t *testing.T,p string)contract.Value {
	var paths []string;for n:=p;;n=filepath.Dir(n) { paths=append(paths,n);if n=="/" { break } }
	var a []contract.Value;for i:=len(paths)-1;i>=0;i-- { a=append(a,contract.ObjectValue(map[string]contract.Value{"path":contract.StringValue(paths[i]),"identity":identity(t,paths[i])})) }
	return contract.ObjectValue(map[string]contract.Value{"path":contract.StringValue(p),"ancestors":contract.ArrayValue(a)})
}
func controlFixture(t *testing.T,c testfixture.Case)(contract.Value,string) {
	t.Helper();p,s:=t.TempDir(),t.TempDir();if os.Chmod(p,0700)!=nil || os.Chmod(s,0700)!=nil { t.Fatal("private") }
	b,code:=contract.ParseBundle(c.Bundle);if code!="" { t.Fatal(code) }
	for _,m:=range b.Members { if os.WriteFile(filepath.Join(s,m.LogicalName),m.Data,0600)!=nil { t.Fatal("member") } }
	ff,_:=b.Manifest.Get("files");entries,_:=ff.Array();var a []contract.Value
	for _,e:=range entries { n:=str(e,"logical_name");o:=obj(map[string]string{"logical_name":n,"schema_id":str(e,"schema_id"),"source_record_sha256":str(e,"source_record_sha256")});o["identity"]=identity(t,filepath.Join(s,n));a=append(a,contract.ObjectValue(o)) }
	template:=obj(map[string]string{});for _,k:=range []string{"audit_id","created_at_utc","candidate","package_sha256","authorization_ref","profile"} { template[k]=contract.StringValue(str(b.Manifest,k)) }
	return contract.ObjectValue(map[string]contract.Value{"schema_id":contract.StringValue("HAI_GO_SEAL_CONTROL_V3"),"parent":rootControl(t,p),"source":rootControl(t,s),"approved":contract.ArrayValue(a),"template":contract.ObjectValue(template)}),p
}
func TestSealCLI(t *testing.T) {
	for i,c:=range []testfixture.Case{testfixture.Synthetic(),testfixture.Incident(),testfixture.GoBoundary(1),testfixture.GoBoundary(2),testfixture.GoBoundary(3)} {
		t.Run([]string{"synthetic","incident","go1","go2","go3"}[i],func(t *testing.T){
			v,p:=controlFixture(t,c);var out,errOut bytes.Buffer
			if exit:=run(bytes.NewReader(enc(t,v)),&out,&errOut);exit!=0 || errOut.Len()!=0 { t.Fatalf("real seal CLI %d %s",exit,errOut.Bytes()) }
			r,code:=contract.ParseCJ2(out.Bytes(),contract.ReportLimits);if code!="" || str(r,"status")!="SEALED" { t.Fatal("receipt",code) }
			wire,e:=os.ReadFile(filepath.Join(p,str(r,"logical_root"),"bundle.cj2"));if e!=nil || !bytes.Equal(wire,c.Bundle) { t.Fatal("actual publication") }
			d:=sha256.Sum256(wire);input:=sha256.Sum256(append([]byte("HARD_AUDIT_BYTE_BUNDLE_V2\x00"),wire...));if str(r,"wire_sha256")!=hex.EncodeToString(d[:]) || str(r,"input_digest")!=hex.EncodeToString(input[:]) { t.Fatal("independent wire hashes") }
			if bytes.Contains(out.Bytes(),[]byte(p)) || bytes.Contains(out.Bytes(),[]byte("fixture")) { t.Fatal("content-free logical receipt") }
		})
	}
	t.Run("closed_control",func(t *testing.T){
		v,p:=controlFixture(t,testfixture.Synthetic())
		for _,level:=range []string{"control","parent","ancestor","ancestor_identity","source","approval","approval_identity","template"} {
			t.Run(level,func(t *testing.T){
				var doc map[string]any;if json.Unmarshal(enc(t,v),&doc)!=nil { t.Fatal("control") };var target map[string]any
				switch level {
				case "control":target=doc
				case "parent","source","template":target=doc[level].(map[string]any)
				case "ancestor":target=doc["parent"].(map[string]any)["ancestors"].([]any)[0].(map[string]any)
				case "ancestor_identity":target=doc["parent"].(map[string]any)["ancestors"].([]any)[0].(map[string]any)["identity"].(map[string]any)
				case "approval":target=doc["approved"].([]any)[0].(map[string]any)
				case "approval_identity":target=doc["approved"].([]any)[0].(map[string]any)["identity"].(map[string]any)
				}
				target["unknown"]=true;b,e:=json.Marshal(doc);if e!=nil { t.Fatal(e) };var out,errOut bytes.Buffer
				if exit:=run(bytes.NewReader(b),&out,&errOut);exit!=2 || out.Len()!=0 || errOut.String()!="E_SCHEMA" { t.Fatal("unclosed control",exit,errOut.String()) };entries,e:=os.ReadDir(p);if e!=nil || len(entries)!=0 { t.Fatal("invalid control output I/O") }
			})
		}
		for _,raw:=range [][]byte{[]byte("null"),[]byte("{}"),append(enc(t,v),'\n'),[]byte(`{"schema_id":true}`),bytes.Repeat([]byte("x"),65537)} { var out,errOut bytes.Buffer;exit:=run(bytes.NewReader(raw),&out,&errOut);if exit!=2 || out.Len()!=0 || strings.Contains(errOut.String(),p) { t.Fatal("bad control disclosure",exit) } }
	})
	t.Run("mtime_lossless_and_pin_mismatch",func(t *testing.T){
		v,p:=controlFixture(t,testfixture.Synthetic());top,_:=v.Object();a,_:=top["approved"].Array();entry,_:=a[0].Object();id,_:=entry["identity"].Object()
		for _,bad:=range []contract.Value{contract.UintValue(0),contract.StringValue("01"),contract.StringValue("+1"),contract.StringValue("9223372036854775808")} { id["mtime_ns"]=bad;entry["identity"]=contract.ObjectValue(id);a[0]=contract.ObjectValue(entry);top["approved"]=contract.ArrayValue(a);var out,errOut bytes.Buffer;if run(bytes.NewReader(enc(t,contract.ObjectValue(top))),&out,&errOut)!=2 || out.Len()!=0 || errOut.String()!="E_SCHEMA" { t.Fatal("nonclosed nanosecond identity") } }
		id["mtime_ns"]=contract.StringValue("0");entry["identity"]=contract.ObjectValue(id);a[0]=contract.ObjectValue(entry);top["approved"]=contract.ArrayValue(a);var out,errOut bytes.Buffer;if run(bytes.NewReader(enc(t,contract.ObjectValue(top))),&out,&errOut)!=2 || errOut.String()!="E_SOURCE_CHANGED" { t.Fatal("source expectation not authenticated") };entries,e:=os.ReadDir(p);if e!=nil || len(entries)!=0 { t.Fatal("mismatched pin creates output") }
	})
	t.Run("transport_error",func(t *testing.T){var out,errOut bytes.Buffer;if run(badReader{},&out,&errOut)!=3 || out.Len()!=0 || errOut.String()!="E_HARNESS" { t.Fatal("incomplete control") }})
	t.Run("compiled_fd_control_and_graph",testCompiled)
}
type badReader struct{}
type releaseObserver struct { t *testing.T; released *int; bytes.Buffer }
func (w *releaseObserver) Write(b []byte)(int,error) {
	if *w.released!=2 { w.t.Error("success receipt before both roots released") }
	return w.Buffer.Write(b)
}
func TestSealCLIRelease(t *testing.T) {
	for _,kind:=range []string{"normal_before_receipt","release_failure_aborts_receipt","stdout_failure_preserves_publication"} { t.Run(kind,func(t *testing.T){
		v,p:=controlFixture(t,testfixture.Synthetic());c,code:=parseControl(enc(t,v));if code!="" { t.Fatal(code) }
		old:=closeRoot;defer func(){closeRoot=old}();released:=0
		closeRoot=func(r *seal.HeldRoot)contract.Code {
			released++
			if kind=="release_failure_aborts_receipt" && released==1 { if os.Chmod(c.source.path,0740)!=nil { t.Fatal("force release custody failure") } }
			return old(r)
		}
		out:=&releaseObserver{t:t,released:&released};var errOut bytes.Buffer
		var writer interface{Write([]byte)(int,error)}=out
		if kind=="stdout_failure_preserves_publication" { writer=badWriter{} }
		exit:=run(bytes.NewReader(enc(t,v)),writer,&errOut)
		switch kind {
		case "normal_before_receipt":if exit!=0 || errOut.Len()!=0 || out.Len()==0 || released!=2 { t.Fatal("normal checked release",exit,errOut.String(),released) }
		case "release_failure_aborts_receipt":if exit!=3 || errOut.String()!="E_CLEANUP_CUSTODY" || out.Len()!=0 || released!=2 { t.Fatal("false success on release failure",exit,errOut.String(),released) }
		case "stdout_failure_preserves_publication":if exit!=3 || errOut.String()!="E_HARNESS" || released!=2 { t.Fatal("receipt delivery failure",exit,errOut.String(),released) }
		}
		entries,e:=os.ReadDir(p);if e!=nil || len(entries)!=1 { t.Fatal("durable publication removed",e) }
		wire,e:=os.ReadFile(filepath.Join(p,entries[0].Name(),"bundle.cj2"));if e!=nil || !bytes.Equal(wire,testfixture.Synthetic().Bundle) { t.Fatal("valid publication changed",e) }
	}) }
}
type badWriter struct{}
func(badWriter)Write([]byte)(int,error){return 0,syscall.EIO}
func(badReader)Read([]byte)(int,error){return 0,syscall.EIO}
func testCompiled(t *testing.T) {
	var pins struct { Go string `json:"go_bin"`; Root string `json:"goroot"`; SHA string `json:"go_sha256"` }
	b,e:=os.ReadFile("../../../../dist/hard-audit-v3-private/task-1-bootstrap.json");if e!=nil || json.Unmarshal(b,&pins)!=nil { t.Fatal("test bootstrap") };b,e=os.ReadFile(pins.Go);d:=sha256.Sum256(b);if e!=nil || hex.EncodeToString(d[:])!=pins.SHA { t.Fatal("tool pin") }
	root:=t.TempDir();for _,n:=range []string{"home","tmp","cache","gopath"} { if os.Mkdir(filepath.Join(root,n),0700)!=nil { t.Fatal("test roots") } }
	env:=[]string{"PATH=/usr/bin:/bin","GOWORK=off","GOTOOLCHAIN=local","GOENV=off","GOPROXY=off","GOSUMDB=off","CGO_ENABLED=0","GOFLAGS=","GOEXPERIMENT=","GOOS=darwin","GOARCH=arm64","GOARM64=v8.0","GOROOT="+pins.Root,"HOME="+filepath.Join(root,"home"),"TMPDIR="+filepath.Join(root,"tmp"),"GOCACHE="+filepath.Join(root,"cache"),"GOPATH="+filepath.Join(root,"gopath"),"GOTRACEBACK=none"}
	binary:=filepath.Join(root,"haiv-seal");cmd:=exec.Command(pins.Go,"build","-trimpath","-buildvcs=false","-buildmode=exe","-ldflags=-buildid=","-o",binary,".");cmd.Env=env;if out,e:=cmd.CombinedOutput();e!=nil { t.Fatalf("separate test binary %v %s",e,out) }
	for _,graph:=range []string{".","../haiv-verify"} { cmd:=exec.Command(pins.Go,"list","-deps","-f","{{.ImportPath}}",graph);cmd.Env=env;out,e:=cmd.CombinedOutput();if e!=nil { t.Fatal("graph metadata",e) };for _,pkg:=range strings.Fields(string(out)) { if graph=="." && pkg=="hard-audit-v3-go/internal/verify" || graph=="../haiv-verify" && pkg=="hard-audit-v3-go/internal/seal" { t.Fatal("binary privilege graph mixed") };if pkg=="hard-audit-v3-go/internal/testfixture" { t.Fatal("test fixture in production graph") } } }
	for i,c:=range []testfixture.Case{testfixture.Synthetic(),testfixture.Incident(),testfixture.GoBoundary(1),testfixture.GoBoundary(2),testfixture.GoBoundary(3)} { t.Run([]string{"synthetic","incident","go1","go2","go3"}[i],func(t *testing.T){ v,p:=controlFixture(t,c);out,errOut,exit:=sealChild(t,binary,enc(t,v),true);if exit!=0 || len(errOut)!=0 { t.Fatal("fd-only seal",exit,string(errOut)) };r,code:=contract.ParseCJ2(out,contract.ReportLimits);if code!="" { t.Fatal(code) };b,e:=os.ReadFile(filepath.Join(p,str(r,"logical_root"),"bundle.cj2"));if e!=nil || !bytes.Equal(b,c.Bundle) { t.Fatal("compiled publication did not run") };if _,code=contract.ParseBundle(b);code!="" { t.Fatal("sealed wire schema") } }) }
	for _,kind:=range []string{"missing_fd4","argv_refused","wrong_fd3_not_authority"} { t.Run(kind,func(t *testing.T){ v,p:=controlFixture(t,testfixture.Synthetic());args:=[]string{};present:=false;if kind=="argv_refused" { args=[]string{"ignored-private-path"};present=true };out,errOut,exit:=sealChild(t,binary,enc(t,v),present,args...);if exit!=3 || len(out)!=0 || string(errOut)!="E_HARNESS" { t.Fatal("fixed descriptor/argv contract",exit,string(errOut)) };entries,e:=os.ReadDir(p);if e!=nil || len(entries)!=0 { t.Fatal("refused CLI wrote output") } }) }
	linuxEnv:=append([]string(nil),env...);for i,e:=range linuxEnv { if e=="GOOS=darwin" { linuxEnv[i]="GOOS=linux" };if e=="GOARCH=arm64" { linuxEnv[i]="GOARCH=amd64" };if e=="GOARM64=v8.0" { linuxEnv[i]="GOAMD64=v1" } };cmd=exec.Command(pins.Go,"build","-trimpath","-buildvcs=false","-o",filepath.Join(root,"haiv-seal-linux"),".");cmd.Env=linuxEnv;if out,e:=cmd.CombinedOutput();e!=nil { t.Fatalf("linux compile-only %v %s",e,out) }
}
func sealChild(t *testing.T,binary string,control []byte,present bool,args ...string)([]byte,[]byte,int) {
	t.Helper();ctx,cancel:=context.WithTimeout(context.Background(),10*time.Second);defer cancel();cmd:=exec.CommandContext(ctx,binary,args...);cmd.Env=[]string{"PATH=/usr/bin:/bin","GOTRACEBACK=none","HAIV_CONTROL_PATH=/PUBLIC_SYNTHETIC_UNREAD","HAIV_CONTROL_SHA256=PUBLIC_SYNTHETIC_NO_AUTHORITY"}
	r3,w3,e:=os.Pipe();if e!=nil { t.Fatal(e) };defer r3.Close();defer w3.Close();r4,w4,e:=os.Pipe();if e!=nil { t.Fatal(e) };defer r4.Close();defer w4.Close();cmd.ExtraFiles=[]*os.File{r3};if present { cmd.ExtraFiles=append(cmd.ExtraFiles,r4) }
	cmd.Stdin=bytes.NewReader([]byte("DECOY_SECRET_MARKER_PUBLIC_STDIN_NOT_CONTROL"));var out,errOut bytes.Buffer;cmd.Stdout=&out;cmd.Stderr=&errOut;if e:=cmd.Start();e!=nil { t.Fatal(e) };r3.Close();r4.Close();done:=make(chan struct{});go func(){defer close(done);if present { w4.Write(control) };w4.Close();w3.Write(control);w3.Close()}();e=cmd.Wait();<-done;if ctx.Err()!=nil { t.Fatal("controlled CLI timed out") };exit:=0;if e!=nil { var ee *exec.ExitError;if !errors.As(e,&ee) { t.Fatal(e) };exit=ee.ExitCode() };return out.Bytes(),errOut.Bytes(),exit
}
