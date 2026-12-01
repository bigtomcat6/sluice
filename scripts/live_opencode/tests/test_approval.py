import tempfile
from pathlib import Path
import unittest
from unittest.mock import patch
from scripts.live_opencode.contract import Plan,LiveError

class ApprovalTests(unittest.TestCase):
    def test_no_tty_or_wrong_id_has_zero_side_effects(self):
        from scripts.live_opencode.approval import confirm_once
        with tempfile.TemporaryDirectory() as tmp:
            p=Plan({'run_id':'id','digest':'digest','report_dir':tmp,'providers':[],'case':{'id':'smoke','max_requests':1,'max_output_tokens':1024,'timeout_seconds':120}})
            with patch('scripts.live_opencode.approval.verify_identity'),patch('scripts.live_opencode.approval.tty_answer',return_value='wrong'):
                with self.assertRaises(LiveError): confirm_once(p)
            self.assertFalse((Path(tmp)/'consumed').exists())
            with patch('scripts.live_opencode.approval.verify_identity'),patch('scripts.live_opencode.approval.tty_answer',side_effect=LiveError('no_tty')):
                with self.assertRaises(LiveError): confirm_once(p)
            self.assertFalse((Path(tmp)/'consumed').exists())

    def test_plan_consumed_once_under_concurrency(self):
        from scripts.live_opencode.approval import confirm_once
        from concurrent.futures import ThreadPoolExecutor
        with tempfile.TemporaryDirectory() as tmp:
            p=Plan({'run_id':'id','digest':'digest','report_dir':tmp,'providers':[],'case':{'id':'smoke','max_requests':1,'max_output_tokens':1024,'timeout_seconds':120}})
            def consume():
                try: return confirm_once(p)
                except LiveError: return None
            with patch('scripts.live_opencode.approval.verify_identity'),patch('scripts.live_opencode.approval.tty_answer',return_value='id'),ThreadPoolExecutor(max_workers=5) as pool:
                self.assertEqual(sum(x is not None for x in pool.map(lambda _:consume(),range(5))),1)

    def test_identity_change_requires_new_plan(self):
        from scripts.live_opencode.approval import confirm_once
        with tempfile.TemporaryDirectory() as tmp:
            p=Plan({'run_id':'id','digest':'digest','report_dir':tmp,'providers':[],'case':{'id':'smoke','max_requests':1,'max_output_tokens':1024,'timeout_seconds':120}})
            with patch('scripts.live_opencode.approval.verify_identity',side_effect=LiveError('identity_changed')),patch('scripts.live_opencode.approval.tty_answer') as answer:
                with self.assertRaises(LiveError): confirm_once(p)
                answer.assert_not_called()
            self.assertFalse((Path(tmp)/'consumed').exists())
