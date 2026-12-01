"""Pure bootstrap ordering tests. No product, tool, socket or process starts."""
import json
import os
from pathlib import Path
import tempfile
import unittest
from types import SimpleNamespace
from unittest import mock
from scripts.release import live_core_upgrade as live
from scripts.release.tests.test_live_core_upgrade import synthetic_inputs, Observer, Handle, child
from scripts.release.tests.test_lifecycle_inspector import signed_bytes
from scripts.release.tests.fixed_descriptor_fakes import FixedFixture


class BootstrapTests(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp.cleanup)
        self.base = Path(self.temp.name).resolve()
        gui, router, self.source = synthetic_inputs()
        # Add a same-byte supported native compiler fact to the synthetic image.
        self.gui, self.router = gui, router
        for name, raw in [('gui', gui), ('router', router)]:
            (self.base/name).write_bytes(raw)
        self.endpoints = {'data_endpoint':'127.0.0.1:29001',
            'control_endpoint':'127.0.0.1:29002','fake_endpoint':'127.0.0.1:29003'}
    def prepare(self):
        result = live.prepare_bootstrap(self.base/'owned', self.base/'gui',
            self.base/'router', self.endpoints, self.source, observer=Observer())
        self.addCleanup(lambda: [os.close(fd) for fd in result.root.directories.values()])
        result._unit_fixed=FixedFixture(result.guardian,result.runtime)
        self.addCleanup(result._unit_fixed.close)
        return result
    def test_missing_native_adapter_fact_refuses_before_root_or_prearm(self):
        # The static reader remains truthful: it may describe unsupported bytes.
        self.assertNotIn('CGO_ENABLED',live.compiled_identity(self.gui,self.router)['go_build_facts'])
        with self.assertRaisesRegex(live.FixtureError,'fixture_native_cgo_required'):
            self.prepare()
        self.assertFalse((self.base/'owned').exists())
    def supported(self):
        gui, router, source = synthetic_inputs(cgo='1')
        (self.base/'gui').write_bytes(gui);(self.base/'router').write_bytes(router)
    def test_binding_and_fixed_artifact_admission_precede_describe_or_contract(self):
        self.supported();context=self.prepare()
        binding=json.loads(context.binding_raw)
        self.assertEqual(len(binding),12)
        self.assertEqual(context.protocol.binding_sha256,live.digest(context.binding_raw))
        self.assertEqual(context.protocol.artifacts[live.digest((self.base/'router').read_bytes())]['kind'],'go')
        self.assertFalse((context.app/'Contents/Resources/core-runtime-contract.json').exists())
        self.assertFalse((context.app/'Contents/Resources/lifecycle-fixture-build.json').exists())
        self.assertEqual(context.guardian.launches,[])
        self.assertIs(context.protocol.guardian,context.guardian)
    def test_signed_bytes_reach_only_same_guardian_inspector_after_context(self):
        self.supported()
        (self.base/'router').write_bytes(signed_bytes((self.base/'router').read_bytes()))
        context=self.prepare()
        raw=(self.base/'router').read_bytes()
        with mock.patch.object(context.guardian,'inspect_code',return_value={'code_sha256':'c'*64}) as inspector:
            self.assertEqual(context.code_identity(raw),'c'*64)
        inspector.assert_called_once_with(raw)
        other=live.Guardian(context.root,Observer())
        with self.assertRaisesRegex(live.FixtureError,'bootstrap_guardian_changed'):
            context.guardian=other;context.code_identity(raw)
    def test_bootstrap_prearm_closed_describe_only_before_source15(self):
        self.supported();context=self.prepare()
        plan=context.describe_plan()
        self.assertEqual(plan['role'],'bootstrap_describe')
        self.assertEqual(plan['ordinal'],1)
        self.assertEqual(plan['operation_id'],'')
        _,plan,_=context._unit_fixed.bind(plan)
        context.protocol._plan(plan)
        self.assertEqual(context.guardian.launches,[])

    def test_fixed_describe_retains_creation_before_ack_then_joins(self):
        self.supported();context=self.prepare();events=[]
        handle=Handle()
        output=b'{"unit_describe":"not_native_evidence"}\n'
        def start(argv,**kwargs):
            events.append('spawn')
            launch_id=kwargs['env']['ROUTER_FIXTURE_LAUNCH_ID']
            actor=context.protocol.actors[launch_id];plan=actor['plan']
            peer=dict(child(),executable=plan['executable'],raw_sha256=plan['raw_sha256'])
            context.guardian.observer.rows[42]=peer
            entry=context._unit_fixed.entry(plan,launch_id,peer)
            self.assertEqual(live.fixed.local_fact(kwargs['stdin'])['kind'],'null')
            self.assertTrue(context.root.read('actor-intent-'+launch_id+'.json'))
            self.assertTrue(context.root.read('intent-'+launch_id+'.json'))
            response=context.protocol.handle(live.encoded({'schema_version':1,'kind':'child_entry',
                'nonce':context.root.nonce,'sender':launch_id,'launch_id':launch_id,'body':entry}),peer)
            self.assertEqual(response['status'],'pending')
            os.write(kwargs['stdout'],output)
            def wait(timeout):
                self.assertTrue(actor['acked'])
                self.assertIs(context.guardian.launches[0].handle,handle)
                self.assertEqual(context.guardian.observer.rows[handle.pid],peer)
                handle.waited=True
                context.guardian.observer.rows[handle.pid]=None
                events.append('wait-after-ack');return 0
            handle.wait=wait
            return handle
        server=mock.Mock();server.open.return_value=SimpleNamespace(path=context.root.path/'controls/guardian.sock')
        with mock.patch.object(live,'GuardianServer',return_value=server),mock.patch.object(live.subprocess,'Popen',side_effect=start):
            self.assertEqual(context.describe(),output)
        self.assertEqual(events,['spawn','wait-after-ack'])
        self.assertTrue(context.guardian.launches[0].resolved)
        self.assertEqual(context.root.read('bootstrap-describe-result.json'),output)
        with self.assertRaisesRegex(live.FixtureError,'bootstrap_describe_replay'):
            context.describe()

    def test_finalize_refuses_caller_supplied_formats_before_owned_describe(self):
        self.supported();context=self.prepare()
        with self.assertRaises((live.FixtureError,FileNotFoundError)):
            context.finish(live.encoded({'formats':{'invented':True}}))
        self.assertFalse((context.app/'Contents/Resources/core-runtime-contract.json').exists())


if __name__=='__main__':unittest.main()
