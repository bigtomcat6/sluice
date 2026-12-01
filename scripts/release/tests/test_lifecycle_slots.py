"""Guardian slot context/reservation owner; OS/creator observations stay fake."""
import os
from pathlib import Path
import tempfile
import unittest
from scripts.release import live_core_upgrade as live
from scripts.release.tests.test_live_core_upgrade import synthetic_inputs, Observer, child
from scripts.release.tests.fixed_descriptor_fakes import FixedFixture


class HelperSlotTests(unittest.TestCase):
    def setUp(self):
        self.temp=tempfile.TemporaryDirectory();self.addCleanup(self.temp.cleanup)
        base=Path(self.temp.name).resolve();gui,router,source=synthetic_inputs(cgo='1')
        (base/'gui').write_bytes(gui);(base/'router').write_bytes(router)
        endpoints={'data_endpoint':'127.0.0.1:29001','control_endpoint':'127.0.0.1:29002','fake_endpoint':'127.0.0.1:29003'}
        self.context=live.prepare_bootstrap(base/'owned',base/'gui',base/'router',endpoints,source,observer=Observer())
        self.root=self.context.root;self.protocol=self.context.protocol;self.peer=self.context.guardian.parent
        self.protocol.configure_runtime(self.context.runtime,self.root.path/'controls/guardian.sock')
        self.addCleanup(lambda:[os.close(fd) for fd in self.root.directories.values()])
        self.slots=[{'semantic_id':'selection-a','role':'bootstrap_selection','raw_sha256':live.digest(router),'ordinal':1},
                    {'semantic_id':'selection-b','role':'bootstrap_selection','raw_sha256':live.digest(router),'ordinal':2}]
        self.fixed=FixedFixture(self.context.guardian,self.context.runtime)
        self.addCleanup(self.fixed.close)
        self.spawns=0
    def frame(self,kind,body,sender=None,launch_id='0'*32):
        return live.encoded({'schema_version':1,'kind':kind,'nonce':self.root.nonce,
            'sender':sender or self.root.nonce,'launch_id':launch_id,'body':body})
    def base_plan(self,role,ordinal):
        return {'role':role,'executable':str(self.context.app/'Contents/MacOS'/('sluice-gui' if role.startswith('gui_') else 'sluice')),
            'raw_sha256':self.context.facts['gui_sha256' if role.startswith('gui_') else 'router_sha256'],
            'source_tree_sha256':self.context.facts['source_tree_sha256'],'binding_sha256':live.digest(self.context.binding_raw),
            'argv_sha256':'c'*64,'env_sha256':'d'*64,'policy_sha256':'e'*64,'operation_id':'','revision':0,'ordinal':ordinal}
    def gui(self,instance,slot,ordinal):
        self.protocol.bind_gui_helper_slot(instance,slot)
        _,plan,_=self.fixed.bind(self.base_plan('gui_observe',ordinal),instance)
        self.protocol.handle(self.frame('prearm',plan,launch_id=instance),self.peer)
        peer=dict(child(pid=70+ordinal),executable=plan['executable'],raw_sha256=plan['raw_sha256'])
        self.context.guardian.observer.rows[peer['pid']]=peer
        self.protocol.handle(self.frame('register_started',{'child':{k:peer[k] for k in self.protocol.IDENTITY}},launch_id=instance),self.peer)
        entry=self.fixed.entry(plan,instance,peer)
        result=self.protocol.handle(self.frame('child_entry',entry,sender=instance,launch_id=instance),peer)
        self.assertEqual(result['status'],'ack');return peer
    def invoke(self,instance,peer,ordinal):
        identifier,plan,_=self.fixed.bind(self.base_plan('bootstrap_selection',ordinal))
        value=self.protocol.handle(self.frame('prearm',plan,sender=instance,launch_id=identifier),peer)
        self.spawns+=1
        return value
    def test_two_declared_slots_reserve_distinct_calls_and_uncertain_replacement_refuses(self):
        self.protocol.declare_helper_slots(self.slots)
        a,b='1'*32,'2'*32
        pa=self.gui(a,'selection-a',1);pb=self.gui(b,'selection-b',2)
        self.assertEqual(self.invoke(a,pa,1)['status'],'allocated')
        self.assertEqual(self.invoke(b,pb,2)['status'],'allocated')
        self.assertFalse(self.protocol.aborted)
        replacement='3'*32;pr=self.gui(replacement,'selection-a',3)
        with self.assertRaisesRegex(live.FixtureError,'fixture_launch_key_already_reserved'):
            self.invoke(replacement,pr,1)
        self.assertEqual(self.spawns,2)
    def test_pipe_identity_is_its_handle_not_the_inode_it_reports(self):
        self.protocol.declare_helper_slots(self.slots)
        self.fixed.forged_pipe_handle=999
        with self.assertRaisesRegex(live.FixtureError,'public_object_mismatch'):
            self.gui('1'*32,'selection-a',1)
        self.assertEqual(self.spawns,0)
    def test_private_slot_context_is_bound_before_gui_prearm(self):
        self.protocol.declare_helper_slots(self.slots)
        instance='1'*32;self.protocol.bind_gui_helper_slot(instance,'selection-a')
        raw=self.root.read('trial/home/runtime/.fixture-helper-slot-'+instance+'.json')
        value=live.decode(raw,{'schema_version','kind','test','nonce','binding_sha256','source_tree_sha256','gui_instance','role','raw_sha256','slots'})
        self.assertEqual(value['gui_instance'],instance)
        self.assertEqual(value['binding_sha256'],live.digest(self.context.binding_raw))
        self.assertEqual(value['slots'],[{'semantic_id':'selection-a','ordinal':1}])
        self.assertEqual(self.protocol.keys,{})
    def test_duplicate_ordinal_or_late_slot_definition_cannot_relabel_retry(self):
        bad=[self.slots[0],dict(self.slots[1],ordinal=1)]
        with self.assertRaises(live.FixtureError):self.protocol.declare_helper_slots(bad)
        self.assertEqual(self.protocol.keys,{})
    def test_gui_cannot_use_another_declared_call_slot(self):
        self.protocol.declare_helper_slots(self.slots)
        instance='1'*32;peer=self.gui(instance,'selection-a',1)
        with self.assertRaisesRegex(live.FixtureError,'fixture_helper_slot_mismatch'):
            self.invoke(instance,peer,2)
        self.assertEqual(self.spawns,0)
    def test_global_declaration_is_sealed_by_first_gui_prearm(self):
        self.protocol.declare_helper_slots(self.slots)
        self.gui('1'*32,'selection-a',1)
        with self.assertRaises(live.FixtureError):
            self.protocol.declare_helper_slots([dict(self.slots[0],semantic_id='replacement',ordinal=3)])

    def test_unbound_gui_has_no_helper_permission_and_cannot_gain_late_slot(self):
        instance='1'*32
        _,plan,_=self.fixed.bind(self.base_plan('gui_observe',1),instance)
        self.protocol.handle(self.frame('prearm',plan,launch_id=instance),self.peer)
        value=live.decode(self.root.read('trial/home/runtime/.fixture-helper-slot-'+instance+'.json'),
            {'schema_version','kind','test','nonce','binding_sha256','source_tree_sha256','gui_instance','role','raw_sha256','slots'})
        self.assertEqual(value['slots'],[])
        with self.assertRaisesRegex(live.FixtureError,'fixture_helper_slots_sealed'):
            self.protocol.declare_helper_slots(self.slots)


if __name__=='__main__':unittest.main()
