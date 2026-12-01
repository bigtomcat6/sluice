"""Draft for scripts/release/tests/test_lifecycle_fixed_stdio.py; not run.
Only real private files/null opens and a fake boundary; no spawn or libproc.
"""
import os
import stat
from pathlib import Path
import tempfile
import unittest
from unittest import mock
from scripts.release import live_core_upgrade as live
from scripts.release.tests.test_live_core_upgrade import Observer, synthetic_inputs
from scripts.release.tests.test_lifecycle_inspector import signed_bytes
from scripts.release import lifecycle_fixed_descriptors as fixed


class PlannedPrearmStop(Exception):
    pass


class Increment4AcquisitionTests(unittest.TestCase):
    def test_inspector_retains_explicit_null_before_any_intent(self):
        with tempfile.TemporaryDirectory() as directory:
            root=live.OwnedRoot(Path(directory).resolve()/'owned','a'*32)
            guardian=live.Guardian(root,Observer())
            original_open=os.open
            original_close=os.close
            live_owned={}
            acquired=[]
            null_openings=[]
            def retain(fd,label):
                self.assertNotIn(fd,live_owned,'descriptor reused without observed release')
                token={'fd':fd,'label':label,'closed':False}
                live_owned[fd]=token;acquired.append(token)
                return token
            for fd in root.directories.values(): retain(fd,'retained root directory')
            def acquire(path,flags,*args,**kwargs):
                fd=original_open(path,flags,*args,**kwargs)
                token=retain(fd,os.fspath(path))
                if os.fspath(path)==os.devnull:
                    null_openings.append(token)
                return fd
            def release(fd):
                # Close only an actual currently retained acquisition. The token
                # is consumed after the real close; numeric reuse is a new token.
                self.assertIn(fd,live_owned,'close lacks an owned live acquisition')
                token=live_owned[fd]
                original_close(fd)
                token['closed']=True;del live_owned[fd]
            def intent(role,plan):
                self.assertEqual(role,'code_inspector')
                self.assertEqual(len(null_openings),1,'explicit retained null must precede first intent')
                token=null_openings[0]
                self.assertIs(live_owned.get(token['fd']),token)
                self.assertFalse(token['closed'])
                info=os.fstat(token['fd'])
                self.assertTrue(stat.S_ISCHR(info.st_mode))
                self.assertEqual(info.st_rdev,os.stat(os.devnull).st_rdev)
                raise PlannedPrearmStop()
            boundary=mock.Mock()
            boundary.tool_bytes.return_value=b'fixed synthetic tool bytes'
            # Explicit injected admission boundary only; actual source rejects
            # a Guardian lacking its registered bootstrap/requester context.
            request_context={'kind':'bootstrap_describe','runtime_root':fixed.root_identity(root.path,root.fd),
                'binding_sha256':'b'*64,'source_tree_sha256':'c'*64,'requesting_launch_id':root.nonce}
            try:
                with mock.patch.object(live.os,'open',side_effect=acquire),mock.patch.object(live.os,'close',side_effect=release),mock.patch.object(guardian,'prearm',side_effect=intent),mock.patch.object(guardian,'_inspection_context',return_value=request_context):
                    with self.assertRaises(PlannedPrearmStop):
                        guardian.inspect_code(signed_bytes(synthetic_inputs()[1]),boundary=boundary)
                boundary.start_suspended.assert_not_called()
                boundary.resume.assert_not_called()
                boundary.join.assert_not_called()
                self.assertEqual(guardian.launches,[])
                self.assertTrue(guardian._setup_failures)
            finally:
                # Source finalizers already consumed their exact tokens. Close
                # only still-owned live null/outputs/directories, never stale
                # numbers from controls or historical acquisition lists.
                for token in tuple(live_owned.values()): release(token['fd'])
                self.assertFalse(live_owned)
                self.assertTrue(all(token['closed'] for token in acquired))


class Increment4SchemaTests(unittest.TestCase):
    def test_actual_origins_modes_alias_and_mutable_output(self):
        with tempfile.TemporaryDirectory() as directory:
            root=live.OwnedRoot(Path(directory).resolve()/'owned','b'*32)
            opened=[]
            try:
                root.write('output',b'')
                stdin=fixed.OwnedFD.open_null();opened.append(stdin)
                parent,leaf=root.parts('output')
                output=fixed.OwnedFD.open(leaf,os.O_WRONLY|os.O_APPEND|os.O_NOFOLLOW|os.O_CLOEXEC,dir_fd=parent);opened.append(output)
                bundle=fixed.FixedStdio(stdin,output,output)
                objects,mappings,provenance=bundle.facts()
                self.assertEqual(len(objects),2)
                self.assertEqual([m['object_id'] for m in mappings],['stdin','output','output'])
                self.assertTrue(objects[1]['append'])
                self.assertTrue(all(p['operation']=='direct_same_file' for p in provenance))
                os.write(output.fd,b'mutable growth')
                self.assertEqual(bundle.facts()[0],objects)
                with self.assertRaises(fixed.DescriptorError):fixed.FixedStdio(stdin,output,output.fd)
                output.close()
                with self.assertRaises(fixed.DescriptorError):bundle.facts()
            finally:
                for item in opened:item.close()
                for fd in root.directories.values():os.close(fd)

    def test_strict_descriptor_parser_rejects_absent_duplicate_or_extra(self):
        for raw in (b'{}',b'{"kind":1,"kind":2}',b'{"extra":1}'):
            with self.assertRaises(fixed.DescriptorError):fixed.parse_plan(raw)


class Increment4AttestationTests(unittest.TestCase):
    def setUp(self):
        self.temp=tempfile.TemporaryDirectory();self.addCleanup(self.temp.cleanup)
        self.root=live.OwnedRoot(Path(self.temp.name).resolve()/'owned','a'*32)
        self.root.mkdir('runtime');self.root.write('output',b'')
        self.stdin=fixed.OwnedFD.open_null()
        parent,leaf=self.root.parts('output')
        self.output=fixed.OwnedFD.open(leaf,os.O_WRONLY|os.O_NOFOLLOW|os.O_CLOEXEC,dir_fd=parent)
        self.addCleanup(self.close)
        self.bundle=fixed.FixedStdio(self.stdin,self.output,self.output)
        self.observer=Observer();self.snapshots=[];self.protocol=None;self.damage=None
        def snapshot(request):
            if self.protocol is not None:self.assertFalse(self.protocol.lock._is_owned(),'FD observer holds actor table lock')
            plan=self.plan
            if request.identity['pid']==os.getpid():
                origin=next(o for o in plan['objects'] if o['parent_fd']==request.fd);cloexec=origin['parent_cloexec']
            else:
                mapping=next(m for m in plan['mappings'] if m['target']==request.fd)
                origin=next(o for o in plan['objects'] if o['id']==mapping['object_id']);cloexec=False
            value={k:origin[k] for k in ('device','inode','rdev','mode','uid','nlink')}
            value.update(openflags=17,cloexec=cloexec,file_type=1,guardflags=0)
            self.snapshots.append((request.identity['pid'],request.fd))
            if self.damage and request.identity['pid']==42:value.update(self.damage)
            return value
        self.guardian=live.Guardian(self.root,self.observer,descriptor_snapshot=snapshot)
        scope={'kind':'runtime_actor','outer_root':fixed.root_identity(self.root.path,self.root.fd),
               'runtime_root':fixed.root_identity(self.root.path/'runtime',self.root.directories['runtime'])}
        self.plan=self.bundle.plan(nonce=self.root.nonce,launch_id='b'*32,role='manager',
            source_tree_sha256='c'*64,binding_sha256='d'*64,raw_sha256='e'*64,
            operation_id='',revision=0,ordinal=1,scope=scope)
        self.child={'pid':42,'birth':[10,20],'uid':os.getuid(),'ppid':os.getpid(),'pgid':42,
                    'executable':'/synthetic/router','raw_sha256':'e'*64,'complete':True}
        self.observer.rows[42]=self.child
    def close(self):
        self.stdin.close();self.output.close()
        for fd in self.root.directories.values():os.close(fd)
    def edge(self,local=None):
        return fixed.FixedEdge(self.plan,self.guardian.parent,self.child,
            fixed.expected_local(self.plan) if local is None else local,fixed._ADMITTED)
    def test_public_adapter_is_not_constructed_until_admitted_fixed_edge(self):
        observer=mock.Mock()
        snapshot=mock.Mock()
        attestor=fixed.FixedDescriptorAttestor(observer,snapshot)
        with self.assertRaises(fixed.DescriptorError):attestor.attest(None)
        observer.assert_not_called();snapshot.assert_not_called()
    def test_same_public_field_comparison_and_local_modes_are_distinct(self):
        result=self.guardian._fd_attestor.attest(self.edge())
        self.assertEqual(len(result),3);self.assertEqual(len(self.snapshots),6)
        self.assertTrue(all(r['kernel_openflags_equal'] for r in result))
        self.assertNotIn('openflags',result[0])
        self.damage={'openflags':18}
        with self.assertRaisesRegex(fixed.DescriptorError,'public_flags_mismatch'):
            self.guardian._fd_attestor.attest(self.edge())
    def test_forged_local_mode_refuses_before_any_public_snapshot(self):
        local=fixed.expected_local(self.plan);local[0]['access']='write'
        with self.assertRaisesRegex(fixed.DescriptorError,'child_local_corroboration'):
            self.guardian._fd_attestor.attest(self.edge(local))
        self.assertEqual(self.snapshots,[])
    def test_original_birth_is_revalidated_after_fixed_snapshot(self):
        original=self.observer.observe;calls=0
        def changed(pid):
            nonlocal calls
            calls+=1;value=original(pid)
            if calls==3:return dict(value,birth=[99,20])
            return value
        self.guardian._fd_attestor.observe=changed
        with self.assertRaisesRegex(fixed.DescriptorError,'identity_after_snapshot'):
            self.guardian._fd_attestor.attest(self.edge())
    def test_canonical_ack_attests_outside_table_lock_and_persists_before_ack(self):
        self.protocol=live.GuardianProtocol(self.guardian,'d'*64,'c'*64)
        raw=fixed.encoded(self.plan);identifier=self.plan['launch_id']
        self.root.write('actor-fd-plan-'+identifier+'.json',raw)
        actor={'launch_id':identifier,'parent_launch_id':self.root.nonce,'role':'manager',
            'creator':self.guardian.parent,'child':self.child,'entry':dict(self.child),
            'plan':{'fd_plan_sha256':live.digest(raw)},'fd_plan':self.plan,'local_fixed':fixed.expected_local(self.plan),
            'acked':False,'failed':False,'armed':True,'original_persisted':True}
        self.protocol.actors[identifier]=actor
        read=self.root.read
        def unlocked_read(name):
            self.assertFalse(self.protocol.lock._is_owned(),'hash/read holds actor lock')
            return read(name)
        with mock.patch.object(self.root,'read',side_effect=unlocked_read):
            self.assertTrue(self.protocol._ack(actor))
        self.assertTrue(actor['acked'])
        saved=live.decode(self.root.read('actor-ack-'+identifier+'.json'),
            {'schema_version','nonce','launch_id','parent_launch_id','creator','child','entry','plan','fd_plan','local_fixed','fixed_attestation'})
        self.assertEqual(len(saved['fixed_attestation']),3)


class Increment4OrderingTests(unittest.TestCase):
    def test_owned_descriptor_close_consumes_only_its_actual_acquisition(self):
        item=fixed.OwnedFD.open_null()
        actual=item.fd
        item.close();item.close()
        with self.assertRaises(fixed.DescriptorError):item.fileno()
        with self.assertRaises(OSError):os.fstat(actual)

    def test_failed_owner_wrapper_closes_only_its_new_actual_open(self):
        opened=set();released=[];original_open=os.open;original_close=os.close
        def acquire(*args,**kwargs):
            fd=original_open(*args,**kwargs);opened.add(fd);return fd
        def close(fd):
            original_close(fd);opened.discard(fd);released.append(fd)
        try:
            with mock.patch.object(fixed.os,'open',side_effect=acquire),mock.patch.object(fixed.os,'close',side_effect=close),mock.patch.object(fixed.OwnedFD,'__init__',side_effect=RuntimeError('wrapper failed')):
                with self.assertRaisesRegex(RuntimeError,'wrapper failed'):fixed.OwnedFD.open_null()
            self.assertEqual(len(released),1)
            self.assertFalse(opened,'actual newly opened descriptor leaked on wrapper failure')
        finally:
            for fd in tuple(opened):original_close(fd)
