import unittest
from scripts.live_opencode.contract import Plan,Evidence,CleanupResult
class ReportTests(unittest.TestCase):
    def inputs(self):
        p=Plan({'run_id':'x','digest':'digest','case':{'id':'smoke','max_requests':1,'max_output_tokens':1024,'timeout_seconds':120,'prompts':['p'],'allow_read':False},'providers':[{'id':'a','model':'flash'}],'package_identity':{'core':{'version':'v','commit':'c'}},'opencode_identity':{},'workflow_sha256':'w','profiles_sha256':'p','env_file':'/env','prerequisite_refs':[]})
        e=Evidence([0],[{'marker':True,'error':False,'tool_failed':False,'read_completed':False}], [{'status':200,'done':True,'error':False,'deltas':2,'finish_reason':'stop','session_ref':'same','history_marker':False}], {'data_state':'ready','status':{'ready':True},'core_build':{'version':'v','commit':'c'},'recent_requests':[{'request_id':'id','provider':'a','upstream_model':'flash','endpoint':'test','session_hash':'hash','status':'completed','usage':{'prompt_tokens':3,'cached_tokens':None,'output_tokens':2},'turn':'new_turn'}]},[],[],None,.2,CleanupResult(),[True])
        return p,e
    def test_zero_exit_without_terminal_core_evidence_is_not_pass(self):
        from scripts.live_opencode.report import evaluate
        p,e=self.inputs();e.core_snapshot={};self.assertNotEqual(evaluate(p,e)['status'],'PASS')
    def test_missing_usage_is_unknown_not_zero(self):
        from scripts.live_opencode.report import evaluate
        p,e=self.inputs();r=evaluate(p,e);self.assertEqual(r['status'],'PASS');self.assertIsNone(r['usage'][0]['cached_tokens']);self.assertEqual(r['cache_observations'][0]['cache'],'unknown')
    def test_wrong_provider_model_or_extra_request_fails(self):
        from scripts.live_opencode.report import evaluate
        for field,value in [('provider','b'),('upstream_model','other'),('status','failed')]:
            p,e=self.inputs();e.core_snapshot['recent_requests'][0][field]=value;self.assertNotEqual(evaluate(p,e)['status'],'PASS')
    def test_length_finish_or_budget_rejection_cannot_pass(self):
        from scripts.live_opencode.report import evaluate
        p,e=self.inputs();e.gateway_events[0]['finish_reason']='length';self.assertNotEqual(evaluate(p,e)['status'],'PASS')
    def test_cleanup_failure_downgrades_success(self):
        from scripts.live_opencode.report import evaluate
        p,e=self.inputs();e.cleanup.ok=False;self.assertNotEqual(evaluate(p,e)['status'],'PASS')
    def test_no_report_field_contains_secret_response_error_or_reasoning(self):
        from scripts.live_opencode.report import evaluate
        p,e=self.inputs();e.core_snapshot['secret']='SENTINEL';e.cli_events[0]['raw']='SENTINEL';e.gateway_events[0]['raw']='SENTINEL';self.assertNotIn('SENTINEL',str(evaluate(p,e)))
    def test_tools_requires_observed_call_and_followup(self):
        from scripts.live_opencode.report import evaluate
        p,e=self.inputs();p.case['id']='tools';self.assertNotEqual(evaluate(p,e)['status'],'PASS')
    def test_stream_requires_deltas_before_done(self):
        from scripts.live_opencode.report import evaluate
        p,e=self.inputs();p.case['id']='stream';e.gateway_events[0]['deltas']=1;self.assertNotEqual(evaluate(p,e)['status'],'PASS')
    def test_failed_final_stage_cannot_use_earlier_marker(self):
        from scripts.live_opencode.report import evaluate
        p,e=self.inputs();p.case.update(id='continuation',prompts=['first','second'],max_requests=2)
        e.cli_exit_codes=[0,0];e.gateway_events=[e.gateway_events[0],dict(e.gateway_events[0],history_marker=True)]
        e.core_snapshot['recent_requests']*=2;e.stage_results=[True,False]
        self.assertNotEqual(evaluate(p,e)['status'],'PASS')
    def test_stream_unknown_cache_keeps_usage_and_routing_pass(self):
        from scripts.live_opencode.report import evaluate
        p,e=self.inputs();p.case['id']='stream'
        r=evaluate(p,e);self.assertEqual(r['status'],'PASS');self.assertEqual(r['cache_observations'][0]['cache'],'unknown')

    def test_report_retains_actual_exits_and_stage_evidence_without_raw_fields(self):
        from scripts.live_opencode.report import evaluate
        p,e=self.inputs();e.cli_events[0].update(type='text',stage=0,raw='SECRET')
        r=evaluate(p,e)
        self.assertEqual(r['cli_exit_codes'],[0]);self.assertEqual(r['stage_results'],[True])
        self.assertEqual(r['cli_events'][0]['type'],'text');self.assertEqual(r['gateway_events'][0]['status'],200)
        self.assertNotIn('SECRET',str(r))
