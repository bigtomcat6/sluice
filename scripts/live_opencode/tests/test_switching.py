import unittest
from scripts.live_opencode.tests import test_report
class SwitchingTests(unittest.TestCase):
    def test_hit_miss_unknown_never_changes_switch_oracle(self):
        from scripts.live_opencode.report import evaluate
        for cache in (0,4,None):
            p,e=test_report.ReportTests().inputs();e.core_snapshot['recent_requests'][0]['usage']={'prompt_tokens':10,'cached_tokens':cache,'output_tokens':2}
            self.assertEqual(evaluate(p,e)['status'],'PASS')
    def test_control_failures_do_not_change_selection(self):
        from scripts.live_opencode.switching import select_provider
        from scripts.live_opencode.contract import LiveError
        from unittest.mock import patch
        with patch('http.client.HTTPConnection',side_effect=OSError('synthetic')):
            with self.assertRaises(LiveError): select_provider(12345,'token','test','b',999999999999)
    def test_tool_followup_marker_is_in_current_tool_result(self):
        from scripts.live_opencode.report import evaluate
        from scripts.live_opencode.contract import Plan
        from scripts.live_opencode.tests import test_report
        p,e=test_report.ReportTests().inputs();d=dict(p.data);d['providers']=[{'id':'a','model':'flash'},{'id':'b','model':'flash'}];d['case']=dict(p.case,id='switch-tools',prompts=['first','next'],max_requests=3);p=Plan(d)
        e.cli_exit_codes=[0,0];e.stage_results=[True,True];e.cli_events[0]['read_completed']=True
        base=e.gateway_events[0]
        e.gateway_events=[base,dict(base,history_marker=False,roles=['user','assistant','tool'],tool_result_marker=True),dict(base,history_marker=True)]
        row=e.core_snapshot['recent_requests'][0]
        e.core_snapshot['recent_requests']=[dict(row,provider='a',started_at='1'),dict(row,provider='a',started_at='2',turn='continuation',decision='turn_continuation'),dict(row,provider='b',started_at='3')]
        e.switch_events=[{'ok':True}]
        self.assertEqual(evaluate(p,e)['status'],'PASS')
    def test_wrong_core_model_stops_before_control_switch(self):
        from scripts.live_opencode.switching import execute_switch_case
        from scripts.live_opencode.tests import test_report
        from types import SimpleNamespace
        from unittest.mock import patch
        from pathlib import Path
        import time
        p,e=test_report.ReportTests().inputs();p.case.update(id='switch-context',prompts=['first','second','third'],marker='MR_x');p.data['providers'].append({'id':'b','model':'flash'})
        e.core_snapshot['recent_requests'][0]['upstream_model']='WRONG_MODEL'
        fixture=SimpleNamespace(state=Path('/unused'),control_port=12345)
        gateway=SimpleNamespace(events=[],switch_events=[],failed=False)
        def stage(plan,fixture,collector,prompt,deadline):
            collector.events.append({'marker':True,'error':False,'tool_failed':False});gateway.events.append(dict(e.gateway_events[0]));return 0
        with patch('scripts.live_opencode.switching.run_cli_stage',side_effect=stage) as cli,patch('scripts.live_opencode.switching.private_read',return_value=b'token'),patch('scripts.live_opencode.switching.terminal_snapshot',return_value=e.core_snapshot),patch('scripts.live_opencode.switching.select_provider') as switch:
            execute_switch_case(p,fixture,gateway,time.monotonic()+5)
            self.assertEqual(cli.call_count,1);switch.assert_not_called();self.assertEqual(fixture.stage_results,[False])
