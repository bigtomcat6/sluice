import unittest
class RunnerTests(unittest.TestCase):
    def test_output_error_after_exit_preserves_known_return_code(self):
        from scripts.live_opencode.runner import run_cli_stage
        from scripts.live_opencode.evidence import EventCollector
        from scripts.live_opencode.contract import LiveError
        from scripts.live_opencode.tests.test_report import ReportTests
        from types import SimpleNamespace
        from unittest.mock import patch
        from pathlib import Path
        p,_=ReportTests().inputs()
        fixture=SimpleNamespace(opencode='/fake',workdir=Path('/tmp'),cli_env={},stage_observations=[],diagnostic_stages=[],gateway=SimpleNamespace(events=[]))
        class Child:
            process=SimpleNamespace(returncode=7)
            def start(self): return self
            def collect(self): raise LiveError('process_output_invalid')
            def stop(self,grace): return True
        with patch('scripts.live_opencode.runner.OwnedProcess',return_value=Child()):
            with self.assertRaises(LiveError): run_cli_stage(p,fixture,EventCollector('MR_x'),'p',1)
        self.assertEqual(fixture.stage_observations[0]['exit_code'],7)
    def test_cli_exception_preserves_exit_and_stage_capture_before_cleanup(self):
        from scripts.live_opencode.runner import run_cli_stage
        from scripts.live_opencode.evidence import EventCollector
        from scripts.live_opencode.contract import LiveError
        from scripts.live_opencode.tests.test_report import ReportTests
        from types import SimpleNamespace
        from unittest.mock import patch
        from pathlib import Path
        p,_=ReportTests().inputs();p.case['marker']='MR_x'
        fixture=SimpleNamespace(opencode='/fake',workdir=Path('/tmp'),cli_env={},stage_observations=[],diagnostic_stages=[],gateway=SimpleNamespace(events=[]))
        collector=EventCollector('MR_x')
        class Child:
            def start(self): return self
            def collect(self): collector.feed(b'{"type":"text","part":{"text":"MR_x","time":{"end":1}}}\n');return 0
            def stop(self,grace): return False
        with patch('scripts.live_opencode.runner.OwnedProcess',return_value=Child()):
            with self.assertRaises(LiveError): run_cli_stage(p,fixture,collector,'p',1)
        self.assertEqual(fixture.stage_observations[0]['exit_code'],0)
        self.assertTrue(fixture.stage_observations[0]['cli_assembled_marker'])
    def test_core_identity_or_auth_mismatch_never_launches_cli(self):
        from scripts.live_opencode.runner import validate_ready
        from scripts.live_opencode.contract import Plan,LiveError
        p=Plan({'package_identity':{'core':{'version':'v','commit':'c'}},'providers':[{'id':'a'}]})
        for snap in [{},{'api_version':2,'core_build':{'version':'wrong','commit':'c'},'status':{'ready':True},'selections':[{'endpoint':'test','current':'a'}]}]:
            with self.assertRaises(LiveError): validate_ready(p,snap)
    def test_wrong_core_model_stops_before_second_cli(self):
        from scripts.live_opencode.runner import execute_case
        from scripts.live_opencode.tests import test_report
        from types import SimpleNamespace
        from unittest.mock import patch
        from pathlib import Path
        import time
        p,e=test_report.ReportTests().inputs();p.case.update(id='continuation',prompts=['first','second'],marker='MR_x')
        e.core_snapshot['recent_requests'][0]['upstream_model']='WRONG_MODEL'
        fixture=SimpleNamespace(state=Path('/unused'),control_port=12345)
        gateway=SimpleNamespace(events=[],failed=False)
        def stage(plan,fixture,collector,prompt,deadline):
            collector.events.append({'marker':True,'error':False,'tool_failed':False});gateway.events.append(dict(e.gateway_events[0]));return 0
        with patch('scripts.live_opencode.runner.run_cli_stage',side_effect=stage) as cli,patch('scripts.live_opencode.runner.private_read',return_value=b'token'),patch('scripts.live_opencode.runner.terminal_snapshot',return_value=e.core_snapshot):
            execute_case(p,fixture,gateway,time.monotonic()+5)
            self.assertEqual(cli.call_count,1)
