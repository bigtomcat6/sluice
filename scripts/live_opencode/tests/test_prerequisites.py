import copy
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch
from scripts.live_opencode.contract import Plan,atomic_json
from scripts.live_opencode.tests import test_report

class PrerequisiteTests(unittest.TestCase):
    def setup_plan(self,root):
        p,_=test_report.ReportTests().inputs();d=copy.deepcopy(p.data)
        d.update(repo=str(root),report_dir=str(root/'advanced'),providers=[{'id':'a','model':'flash'},{'id':'b','model':'flash'}]);d['case']['id']='switch-context'
        return Plan(d)
    def test_any_basic_failure_blocks_advanced_before_key_confirmation_or_spawn(self):
        from scripts.live_opencode.prerequisites import check_prerequisites
        with tempfile.TemporaryDirectory() as tmp:
            g=check_prerequisites(self.setup_plan(Path(tmp)),Path(tmp))
            self.assertFalse(g.ok);self.assertEqual(len(g.blockers),8)
    def test_all_eight_matching_basic_passes_allow_prepare_only(self):
        from scripts.live_opencode.prerequisites import check_prerequisites
        from scripts.live_opencode.report import compatibility_digest
        with tempfile.TemporaryDirectory() as tmp:
            root=Path(tmp);p=self.setup_plan(root);entries=[]
            for provider in p.providers:
                for case in ('smoke','stream','continuation','tools'):
                    entries.append({'provider_ids':[provider['id']],'case':case,'compatibility_digest':compatibility_digest(Plan(p.data|{'providers':[provider]})),'run_id':provider['id']+'-'+case,'state':'finished','report_sha256':'hash','started_at':len(entries)})
            atomic_json(root/'index.json',entries)
            with patch('scripts.live_opencode.prerequisites.validated_report',return_value={'status':'PASS','cleanup':{'ok':True}}):
                self.assertTrue(check_prerequisites(p,root).ok)
                entries.append(entries[0]|{'state':'started','started_at':99});atomic_json(root/'index.json',entries)
                self.assertFalse(check_prerequisites(p,root).ok)
    def test_latest_failure_overrides_old_pass(self):
        from scripts.live_opencode.prerequisites import check_prerequisites
        from scripts.live_opencode.report import compatibility_digest
        with tempfile.TemporaryDirectory() as tmp:
            root=Path(tmp);p=self.setup_plan(root)
            row={'provider_ids':['a'],'case':'smoke','compatibility_digest':compatibility_digest(Plan(p.data|{'providers':[p.providers[0]]})),'run_id':'old','state':'finished','report_sha256':'hash','started_at':1}
            rows=[row,row|{'run_id':'new','started_at':2}];atomic_json(root/'index.json',rows)
            def reports(entry,root): return {'status':'PASS' if entry['run_id']=='old' else 'FAIL','cleanup':{'ok':True}}
            with patch('scripts.live_opencode.prerequisites.validated_report',side_effect=reports):
                self.assertIn('a/smoke',check_prerequisites(p,root).blockers)

    def seed(self,root):
        import uuid
        from scripts.live_opencode.contract import CASES,digest,file_hash
        from scripts.live_opencode.report import compatibility_digest
        from scripts.live_opencode.plan import write_plan
        p=self.setup_plan(root.parent);entries=[]
        for provider in p.providers:
            for case in ('smoke','stream','continuation','tools'):
                d=copy.deepcopy(p.data);rid=str(uuid.uuid4());cap,out,timeout=CASES[case]
                d.update(schema_version=1,run_id=rid,report_dir=str(root/rid),providers=[provider],prerequisite_refs=[])
                d['case'].update(id=case,max_requests=cap,max_output_tokens=out,timeout_seconds=timeout)
                d.pop('digest',None);d['digest']=digest(d);basic=Plan(d);write_plan(basic)
                consume=root/rid/'consumed';consume.write_text(basic.digest);consume.chmod(0o600)
                keys=['all_stages_passed','cli_success','marker_observed','cli_no_errors','budget_respected','gateway_success','core_complete','route_correct','session_stable','cleanup_success','no_execution_failure','stream_deltas','usage_observed','history_carried','read_tool_observed','tool_followup_observed']
                report={'status':'PASS','run_id':rid,'plan_digest':basic.digest,'case':case,'provider_ids':[provider['id']],'assertions':dict.fromkeys(keys,True),'evidence_origin':'live','cleanup':{'ok':True},'compatibility_digest':compatibility_digest(basic)}
                atomic_json(root/rid/'report.json',report)
                entries.append({'run_id':rid,'provider_ids':[provider['id']],'case':case,'compatibility_digest':report['compatibility_digest'],'started_at':len(entries),'state':'finished','report_sha256':file_hash(root/rid/'report.json')})
        atomic_json(root/'index.json',entries);return p,entries

    def test_real_private_reports_gate_all_statuses_and_cleanup(self):
        from scripts.live_opencode.prerequisites import check_prerequisites
        from scripts.live_opencode.contract import strict_json,file_hash
        with tempfile.TemporaryDirectory() as tmp:
            root=Path(tmp)/'.router-live-tests';root.mkdir(mode=0o700);p,rows=self.seed(root)
            # write_plan assumes results at <repo>/.router-live-tests, use its repo.
            self.assertTrue(check_prerequisites(p,root).ok)
            for row in rows:
                path=root/row['run_id']/'report.json';original=strict_json(path.read_bytes())
                for status in ('FAIL','PARTIAL','NOT_RUN'):
                    atomic_json(path,original|{'status':status});row['report_sha256']=file_hash(path);atomic_json(root/'index.json',rows)
                    self.assertFalse(check_prerequisites(p,root).ok)
                atomic_json(path,original|{'cleanup':{'ok':False}});row['report_sha256']=file_hash(path);atomic_json(root/'index.json',rows)
                self.assertFalse(check_prerequisites(p,root).ok)
                atomic_json(path,original);row['report_sha256']=file_hash(path);atomic_json(root/'index.json',rows)
            self.assertTrue(check_prerequisites(p,root).ok)

    def test_synthetic_manual_or_foreign_identity_report_not_eligible(self):
        from scripts.live_opencode.prerequisites import check_prerequisites
        from scripts.live_opencode.contract import file_hash,strict_json
        with tempfile.TemporaryDirectory() as tmp:
            root=Path(tmp)/'.router-live-tests';root.mkdir(mode=0o700);p,rows=self.seed(root)
            row=rows[0];path=root/row['run_id']/'report.json';original=strict_json(path.read_bytes())
            atomic_json(path,original|{'evidence_origin':'synthetic'});row['report_sha256']=file_hash(path);atomic_json(root/'index.json',rows)
            self.assertFalse(check_prerequisites(p,root).ok)
            atomic_json(path,original);row['report_sha256']=file_hash(path);atomic_json(root/'index.json',rows)
            (path.parent/'consumed').unlink()
            self.assertFalse(check_prerequisites(p,root).ok)
    def test_prerequisite_change_between_plan_confirmation_and_start_blocks(self):
        from scripts.live_opencode.prerequisites import check_prerequisites,verify_prerequisite_refs,register_started
        from scripts.live_opencode.contract import LiveError
        with tempfile.TemporaryDirectory() as tmp:
            root=Path(tmp)/'.router-live-tests';root.mkdir(mode=0o700);p,rows=self.seed(root)
            p=Plan(p.data|{'prerequisite_refs':check_prerequisites(p,root).refs})
            verify_prerequisite_refs(p,root)
            rows.append(rows[0]|{'run_id':'new-pending','state':'started','started_at':100});atomic_json(root/'index.json',rows)
            with self.assertRaises(LiveError): verify_prerequisite_refs(p,root)
            with self.assertRaises(LiveError): register_started(p,root)

    def test_switch_stream_and_tools_require_matching_ordered_pair_context_pass(self):
        from scripts.live_opencode.prerequisites import check_prerequisites
        with tempfile.TemporaryDirectory() as tmp:
            root=Path(tmp)/'.router-live-tests';root.mkdir(mode=0o700);p,rows=self.seed(root)
            p.case['id']='switch-stream'
            self.assertEqual(check_prerequisites(p,root).blockers,['a+b/switch-context'])
    def test_blocked_public_run_never_confirms_reads_key_or_spawns(self):
        import uuid,contextlib,io
        from scripts.live_opencode.contract import CASES,digest
        from scripts.live_opencode.plan import write_plan
        from scripts.live_opencode.__main__ import main
        with tempfile.TemporaryDirectory() as tmp:
            repo=Path(tmp);p=self.setup_plan(repo);d=copy.deepcopy(p.data);rid=str(uuid.uuid4())
            d.update(schema_version=1,run_id=rid,report_dir=str(repo/'.router-live-tests'/rid),prerequisite_refs=[])
            cap,out,timeout=CASES['switch-context'];d['case'].update(max_requests=cap,max_output_tokens=out,timeout_seconds=timeout)
            d.pop('digest',None);d['digest']=digest(d);path=write_plan(Plan(d))
            with patch('scripts.live_opencode.__main__.verify_identity'),patch('scripts.live_opencode.approval.confirm_once') as confirmation,patch('scripts.live_opencode.runner.read_selected_key') as key,patch('subprocess.Popen') as spawn,contextlib.redirect_stderr(io.StringIO()):
                self.assertEqual(main(['run','--plan',str(path)]),3)
                confirmation.assert_not_called();key.assert_not_called();spawn.assert_not_called()
