"""Fixed inspection owner tests; no codesign/posix_spawn/native payload runs."""
import hashlib
import os
from pathlib import Path
import struct
import tempfile
import unittest
from unittest import mock
from scripts.release import live_core_upgrade as live
from scripts.release import build_macos
from scripts.release.tests.test_live_core_upgrade import Observer, Handle, synthetic_inputs
from scripts.release.tests.fixed_descriptor_fakes import FixedFixture


def signed_bytes(raw):
    head=bytearray(raw[:184]);struct.pack_into('<II',head,16,2,168)
    struct.pack_into('<I',head,152,200)
    return bytes(head)+struct.pack('<IIII',0x1d,16,len(raw)+16,8)+raw[184:]+b'SIGNDATA'


class Boundary:
    """Only the fixed tool OS boundary is replaced; real owned files are used."""
    def __init__(self, observer, output, *, status=0, extra=False, reused=False):
        self.observer=observer;self.output=output;self.status=status;self.extra=extra;self.reused=reused
        self.resumed=False;self.waited=False;self.argv=None
        self.tool_raw=b'fixed synthetic codesign bytes'
    def tool_bytes(self): return self.tool_raw
    def start_suspended(self, payload, stdin, stdout, stderr, env):
        self.stdin=stdin
        if live.fixed.local_fact(stdin)['kind']!='null':raise AssertionError('explicit retained null missing')
        self.argv=['/usr/bin/codesign','--remove-signature',str(payload)]
        self.payload=payload
        self.observer.rows[42]={'pid':42,'birth':[10,20],'uid':os.getuid(),'ppid':os.getpid(),'pgid':42,
            'executable':'/usr/bin/codesign','raw_sha256':live.digest(self.tool_raw),'zombie':False,'complete':True,'process_state':4}
        return Handle(status=self.status)
    def resume(self, handle):
        if self.reused: self.observer.rows[42]['birth']=[11,20]
        self.resumed=True
        self.payload.write_bytes(self.output)
        if self.extra: (self.payload.parent/'unexpected').write_bytes(b'foreign')
    def join(self, handle):
        self.waited=True
        return handle.wait(timeout=0)


class InspectorTests(unittest.TestCase):
    def setUp(self):
        self.temp=tempfile.TemporaryDirectory();self.addCleanup(self.temp.cleanup)
        self.root=live.OwnedRoot(Path(self.temp.name).resolve()/'owned','a'*32)
        self.observer=Observer();self.guardian=live.Guardian(self.root,self.observer)
        self.fixed=FixedFixture(self.guardian)
        # Explicit per-instance fake admission and kernel snapshot; never native.
        self.guardian._inspection_context=self.fixed.inspection_context
        self.addCleanup(self.close_handles)
    def close_handles(self):
        self.fixed.close()
        if not self.root.deleted:
            for fd in self.root.directories.values(): os.close(fd)
    def test_owned_signed_inspection_preserves_input_and_uses_existing_hash_owner(self):
        _,unsigned,_=synthetic_inputs();raw=signed_bytes(unsigned)
        boundary=Boundary(self.observer,unsigned)
        result=self.guardian.inspect_code(raw,boundary=boundary)
        self.assertEqual(result['code_sha256'],hashlib.sha256(unsigned).hexdigest())
        self.assertEqual(Path(result['input']).read_bytes(),raw)
        self.assertEqual(Path(result['output']).read_bytes(),unsigned)
        self.assertTrue(boundary.resumed);self.assertTrue(boundary.waited)
        self.assertEqual(boundary.argv[:2],['/usr/bin/codesign','--remove-signature'])
        self.assertTrue(Path(result['output']).is_relative_to(self.root.path))
    def test_nonzero_tool_result_and_unexpected_output_preserve_failed_scope(self):
        _,unsigned,_=synthetic_inputs();raw=signed_bytes(unsigned)
        boundary=Boundary(self.observer,unsigned,extra=True)
        with self.assertRaises(live.FixtureError): self.guardian.inspect_code(raw,boundary=boundary)
        self.assertTrue(self.root.path.exists())
        self.assertTrue(boundary.resumed)
        self.assertTrue(self.guardian._failures)
    def test_unsigned_adapter_refuses_signature_bearing_bytes_without_a_tool(self):
        _,unsigned,_=synthetic_inputs();path=self.root.path/'signed'
        path.write_bytes(signed_bytes(unsigned))
        with self.assertRaises(build_macos.ReleaseError): build_macos.unsigned_snapshot_code_sha256(path)
    def test_nonzero_join_is_sticky_and_preserves_raw_input(self):
        _,unsigned,_=synthetic_inputs();raw=signed_bytes(unsigned)
        boundary=Boundary(self.observer,unsigned,status=7)
        with self.assertRaisesRegex(live.FixtureError,'inspection_tool_failed'):
            self.guardian.inspect_code(raw,boundary=boundary)
        self.assertTrue(boundary.waited)
        self.assertEqual(self.guardian.launches[0].exit_status,7)
        self.assertTrue(self.guardian._failures)
        self.assertTrue(self.root.path.exists())
    def test_reused_birth_before_resume_never_resumes_or_joins(self):
        _,unsigned,_=synthetic_inputs();boundary=Boundary(self.observer,unsigned)
        original=self.observer.observe;seen=0
        def observe(pid):
            nonlocal seen
            value=original(pid)
            if pid==42:
                seen+=1
                if seen==2:return dict(value,birth=[11,20])
            return value
        self.observer.observe=observe
        with self.assertRaisesRegex(live.FixtureError,'inspection_resume_identity|fixture_fixed_identity_before_snapshot'):
            self.guardian.inspect_code(signed_bytes(unsigned),boundary=boundary)
        self.assertFalse(boundary.resumed);self.assertFalse(boundary.waited)
        self.assertTrue(self.guardian.launches[0].started)
    def test_still_signed_tool_output_cannot_mint_a_code_hash(self):
        _,unsigned,_=synthetic_inputs();raw=signed_bytes(unsigned)
        with self.assertRaisesRegex(live.FixtureError,'inspection_output_still_signed'):
            self.guardian.inspect_code(raw,boundary=Boundary(self.observer,raw))
        self.assertTrue(self.guardian._failures)

    def acquisition_failure(self,fail_at=None,prearm=False,control=False):
        _,unsigned,_=synthetic_inputs();boundary=Boundary(self.observer,unsigned)
        original_open=os.open;opened=[];count=0
        def acquire(path,flags,*args,**kwargs):
            nonlocal count
            if str(path) in ('input','payload','stdout','stderr') and not flags&os.O_CREAT and 'dir_fd' in kwargs:
                count+=1
                if count==fail_at:raise OSError('injected nth-open')
                fd=original_open(path,flags,*args,**kwargs);opened.append((str(path),fd));return fd
            return original_open(path,flags,*args,**kwargs)
        original_write=self.root.write
        def write(name,raw,*args,**kwargs):
            if prearm and name.startswith('intent-'):raise OSError('injected prearm persistence')
            return original_write(name,raw,*args,**kwargs)
        try:
            with mock.patch.object(live.os,'open',side_effect=acquire),mock.patch.object(self.root,'write',side_effect=write):
                if control:
                    with mock.patch.object(live,'OwnedOutputs',side_effect=live.FixtureError('control setup')):
                        with self.assertRaises(Exception):self.guardian.inspect_code(signed_bytes(unsigned),boundary=boundary)
                else:
                    with self.assertRaises(Exception):self.guardian.inspect_code(signed_bytes(unsigned),boundary=boundary)
            self.assertFalse(boundary.resumed);self.assertFalse(boundary.waited)
            self.assertIsNone(boundary.argv)
            self.assertEqual(self.guardian.launches,[])
            transferred={fd for item in self.guardian.controls for fd in getattr(item,'handles',{}).values()}
            for name,fd in opened:
                if fd not in transferred:
                    with self.assertRaises(OSError,msg='untransferred descriptor leaked: '+name):os.fstat(fd)
        finally:
            # Actual capability tokens only; no stale/double numeric close.
            self.fixed.close()
    def test_inspector_nth_open_failure_closes_all_untransferred_descriptors(self):
        for number in (1,2,3,4):
            with self.subTest(number=number):self.acquisition_failure(fail_at=number)
    def test_inspector_control_construction_failure_closes_owned_descriptors(self):
        self.acquisition_failure(control=True)
    def test_inspector_prearm_write_failure_retains_only_transferred_stdio(self):
        self.acquisition_failure(prearm=True)

    def test_failed_setup_after_joined_inspector_preserves_evidence_root(self):
        _,unsigned,_=synthetic_inputs()
        self.guardian.inspect_code(signed_bytes(unsigned),boundary=Boundary(self.observer,unsigned))
        original=os.open;boundary=Boundary(self.observer,unsigned)
        def first_open(path,flags,*args,**kwargs):
            if str(path)=='input' and not flags&os.O_CREAT and 'dir_fd' in kwargs:raise OSError('first acquisition failed')
            return original(path,flags,*args,**kwargs)
        with mock.patch.object(live.os,'open',side_effect=first_open):
            with self.assertRaises(OSError):self.guardian.inspect_code(signed_bytes(unsigned),boundary=boundary)
        self.assertIsNone(boundary.argv)
        result=self.guardian.cleanup(remove_root=True)
        self.assertFalse(result['pass'],'failed setup was erased after earlier successful join')
        self.assertTrue(self.root.path.exists())
        self.assertFalse(result['root_deleted'])


if __name__=='__main__': unittest.main()
