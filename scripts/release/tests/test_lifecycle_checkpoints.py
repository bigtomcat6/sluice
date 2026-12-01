"""Pure canonical owner checks; fake observer identities never leave this memory."""
import threading
import unittest
from scripts.release import live_core_upgrade as live
from scripts.release.tests.test_lifecycle_protocol import ProtocolTests

class CheckpointTests(unittest.TestCase):
    setUp=ProtocolTests.setUp
    close_handles=ProtocolTests.close_handles
    frame=ProtocolTests.frame
    prepare=ProtocolTests.prepare
    # Inherit only setup/helpers, not broad discovery of the parent tests.
    def acked(self):
        launch,plan,peer,claimed,entry=self.prepare()
        self.protocol.handle(self.frame('register_started',{'child':claimed},launch),self.peer)
        self.protocol.handle(self.frame('child_entry',entry,launch,launch),peer)
        return launch,peer
    def fact(self,name='manager.reply.before_send'):
        return {'name':name,'purpose':'accepted_reply','operation_id':'f'*32,
            'expected_revision':2,'next_revision':2,'content_sha256':'1'*64,'ordinal':1,'request_digest':'2'*64}
    def test_checkpoint_records_exact_fact_and_refuses_replay(self):
        launch,peer=self.acked();fact=self.fact()
        response=self.protocol.handle(self.frame('checkpoint',fact,launch,launch),peer)
        self.assertEqual(response['status'],'continue')
        saved=self.root.read('actor-checkpoint-'+live.digest(live.encoded([launch,fact]))+'.json')
        self.assertEqual(live.decode(saved,{'launch_id','fact','directive'})['fact'],fact)
        with self.assertRaisesRegex(live.FixtureError,'fixture_checkpoint_replay'):
            self.protocol.handle(self.frame('checkpoint',fact,launch,launch),peer)
    def test_checkpoint_hold_releases_lock_and_exact_drop_is_one_shot(self):
        launch,peer=self.acked();fact=self.fact()
        self.protocol.arm_checkpoint(launch,fact,'hold')
        result=[]
        worker=threading.Thread(target=lambda:result.append(self.protocol.handle(self.frame('checkpoint',fact,launch,launch),peer)))
        worker.start()
        self.assertTrue(self.protocol.checkpoint_entered(launch,fact).wait(1))
        self.assertTrue(self.protocol.lock.acquire(timeout=.2));self.protocol.lock.release()
        self.protocol.release_checkpoint(launch,fact,'drop_reply');worker.join(1)
        self.assertFalse(worker.is_alive());self.assertEqual(result[0]['status'],'drop_reply')
    def test_checkpoint_closed_schema_and_drop_purpose(self):
        launch,peer=self.acked()
        with self.assertRaises(live.FixtureError):self.protocol.handle(self.frame('checkpoint',dict(self.fact(),ordinal=99),launch,launch),peer)
    def test_checkpoint_must_be_exact_acked_sender(self):
        launch,plan,peer,claimed,entry=self.prepare()
        with self.assertRaises(live.FixtureError):self.protocol.handle(self.frame('checkpoint',self.fact(),launch,launch),peer)

    def test_checkpoint_fact_cannot_change_after_arming(self):
        launch,peer=self.acked();fact=self.fact();self.protocol.arm_checkpoint(launch,fact,'continue')
        with self.assertRaisesRegex(live.FixtureError,'fixture_checkpoint_plan_mismatch'):
            self.protocol.handle(self.frame('checkpoint',dict(fact,content_sha256='3'*64),launch,launch),peer)
    def test_checkpoint_hold_deadline_is_sticky_and_lock_free(self):
        launch,peer=self.acked();fact=self.fact();self.protocol.arm_checkpoint(launch,fact,'hold')
        owner=self
        class Expired:
            def wait(self,seconds):
                owner.assertEqual(seconds,2)
                owner.assertTrue(owner.protocol.lock.acquire(blocking=False));owner.protocol.lock.release()
                return False
            def set(self):pass
        self.protocol.checkpoint_plans[self.protocol._checkpoint_key(launch,fact)]['release']=Expired()
        with self.assertRaisesRegex(live.FixtureError,'fixture_checkpoint_deadline'):
            self.protocol.handle(self.frame('checkpoint',fact,launch,launch),peer)
        self.assertTrue(self.protocol.aborted)
        self.assertTrue(self.protocol.unresolved())
    def test_drop_cannot_be_armed_on_a_core_effect(self):
        launch,peer=self.acked();fact=dict(self.fact('engine.stop_if_idle.before_call'),purpose='stop_if_idle')
        with self.assertRaisesRegex(live.FixtureError,'fixture_checkpoint_directive'):
            self.protocol.arm_checkpoint(launch,fact,'drop_reply')
    def test_missing_content_is_rejected_at_actual_owner(self):
        launch,peer=self.acked();fact=self.fact();del fact['content_sha256']
        with self.assertRaises(live.FixtureError):self.protocol.handle(self.frame('checkpoint',fact,launch,launch),peer)
