import json
import os
from pathlib import Path
import tempfile
import unittest
import uuid
from scripts.live_opencode.contract import atomic_json,private_dir

class DiagnosticTests(unittest.TestCase):
    def test_failure_artifact_replays_split_parts_and_redacts_tokens(self):
        from scripts.live_opencode.diagnostics import observe_stage,save_failure,replay
        from scripts.live_opencode.evidence import EventCollector
        from scripts.live_opencode.tests.test_report import ReportTests
        p,e=ReportTests().inputs();p.case['marker']='MR_abc'
        c=EventCollector('MR_abc')
        for pid,text in [('1','MR_'),('2','abc KEYVALUE')]:
            c.feed(json.dumps({'type':'text','part':{'id':pid,'messageID':'m','text':text,'time':{'end':1}}}).encode()+b'\n')
        c.finish()
        observation,capture=observe_stage(c,[{'index':1,'response_text':'MR_abc KEYVALUE','response_text_truncated':False}],0)
        self.assertTrue(observation['router_cli_equal']);self.assertTrue(observation['cli_assembled_marker']);self.assertFalse(observation['cli_individual_marker'])
        with tempfile.TemporaryDirectory() as tmp:
            p.data.update(report_dir=tmp,diagnostics={'scope':'synthetic-marker-final-answer'})
            path=save_failure(p,[capture],['KEYVALUE']);raw=path.read_bytes()
            self.assertNotIn(b'KEYVALUE',raw);self.assertIn(b'[REDACTED]',raw)
            self.assertLessEqual(len(raw),65536);self.assertEqual(path.stat().st_mode & 0o777,0o600)
            r=replay(path);self.assertTrue(r['stages'][0]['router_cli_equal']);self.assertTrue(r['stages'][0]['cli_assembled_marker'])
            from scripts.live_opencode.__main__ import main
            from unittest.mock import patch
            import contextlib
            import io
            with patch('subprocess.Popen',side_effect=AssertionError('unexpected_process')),patch('socket.socket',side_effect=AssertionError('unexpected_network')),contextlib.redirect_stdout(io.StringIO()):
                self.assertEqual(main(['replay','--evidence',str(path)]),0)

    def test_truncated_capture_is_not_reported_as_equal(self):
        from scripts.live_opencode.diagnostics import observe_stage
        from scripts.live_opencode.evidence import EventCollector
        c=EventCollector('MR_x');c.feed(b'{"type":"text","part":{"text":"x","time":{"end":1}}}\n');c.finish()
        row,_=observe_stage(c,[{'index':1,'response_text':'x','response_text_truncated':True}],0)
        self.assertIsNone(row['router_cli_equal'])

class RetentionTests(unittest.TestCase):
    def make(self,root,created,body='x'):
        run=private_dir(root/str(uuid.uuid4()))
        atomic_json(run/'failure-text.json',{'schema_version':1,'kind':'modelrouter-failure-text','run_id':run.name,'created_at':created,'stages':[],'padding':body})
        atomic_json(run/'report.json',{'status':'FAIL'})
        return run
    def test_cleanup_preview_age_capacity_and_preserves_reports_and_symlinks(self):
        from scripts.live_opencode.retention import cleanup_diagnostics
        with tempfile.TemporaryDirectory() as tmp:
            root=Path(tmp);root.chmod(0o700)
            old=self.make(root,0);new=self.make(root,1000000)
            external=root/'unrelated';external.write_text('KEEP')
            link=private_dir(root/str(uuid.uuid4()));(link/'failure-text.json').symlink_to(external)
            preview=cleanup_diagnostics(root,now=1000000)
            self.assertEqual(preview['selected_count'],1);self.assertTrue((old/'failure-text.json').exists())
            self.assertEqual(preview['skipped_count'],1)
            done=cleanup_diagnostics(root,now=1000000,apply=True)
            self.assertEqual(done['removed_count'],1);self.assertFalse((old/'failure-text.json').exists())
            self.assertTrue((old/'report.json').exists());self.assertTrue((new/'failure-text.json').exists());self.assertEqual(external.read_text(),'KEEP')
            cleanup_diagnostics(root,now=1000000,max_bytes=0,apply=True)
            self.assertFalse((new/'failure-text.json').exists());self.assertTrue((new/'report.json').exists())

    def test_invalid_or_active_artifacts_are_not_deleted(self):
        from scripts.live_opencode.retention import cleanup_diagnostics
        with tempfile.TemporaryDirectory() as tmp:
            root=Path(tmp);root.chmod(0o700);run=private_dir(root/str(uuid.uuid4()))
            atomic_json(run/'failure-text.json',{'unrelated':True})
            self.assertEqual(cleanup_diagnostics(root,now=1000000,apply=True)['removed_count'],0)
            self.assertTrue((run/'failure-text.json').exists())

    def test_cleanup_removes_only_stale_private_diagnostic_temp_files(self):
        from scripts.live_opencode.retention import cleanup_diagnostics
        with tempfile.TemporaryDirectory() as tmp:
            root=Path(tmp);root.chmod(0o700);run=private_dir(root/str(uuid.uuid4()))
            old=run/'failure-text.json.tmp';old.write_text('{partial');old.chmod(0o600);os.utime(old,(0,0))
            fresh=run/'other.tmp';fresh.write_text('KEEP')
            result=cleanup_diagnostics(root,now=90000,apply=True)
            self.assertEqual(result['removed_count'],1);self.assertFalse(old.exists());self.assertTrue(fresh.exists())
