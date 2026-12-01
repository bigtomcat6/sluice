import unittest
class EvidenceTests(unittest.TestCase):
    def test_evidence_discards_secret_error_and_reasoning_text(self):
        from scripts.live_opencode.evidence import parse_cli_event,observe_sse
        e=parse_cli_event(b'{"type":"text","sessionID":"secret-session","part":{"text":"MR_abc SECRET"}}','MR_abc')
        self.assertTrue(e['marker']);self.assertNotIn('SECRET',str(e));self.assertNotIn('secret-session',str(e))
        frames=observe_sse(b'data: {"choices":[{"delta":{"content":"x","reasoning_content":"SECRET"},"finish_reason":null}],"usage":{"prompt_tokens":10,"prompt_cache_hit_tokens":0,"completion_tokens":2}}\n\ndata: [DONE]\n\n')
        self.assertNotIn('SECRET',str(frames));self.assertEqual(frames[0]['usage']['cached_tokens'],0);self.assertTrue(frames[-1]['done'])

    def test_sse_frames_split_at_every_byte(self):
        from scripts.live_opencode.evidence import SSECollector
        c=SSECollector('MR_abc');events=[]
        for b in b'data: {"choices":[{"delta":{"content":"MR_abc"},"finish_reason":"stop"}]}\r\n\r\ndata: [DONE]\n\n': events+=c.feed(bytes([b]))
        self.assertEqual(sum(e.get('delta',0) for e in events),1);self.assertTrue(events[0]['marker']);self.assertTrue(events[-1]['done'])
    def test_collectors_reject_nonobject_json_roots(self):
        from scripts.live_opencode.evidence import EventCollector,SSECollector
        from scripts.live_opencode.contract import LiveError
        for raw in (b'[]',b'null',b'"text"',b'1'):
            with self.assertRaises(LiveError): EventCollector('MR_x').feed(raw+b'\n')
            with self.assertRaises(LiveError): SSECollector().feed(b'data: '+raw+b'\n\n')

    def test_completed_parts_assemble_only_within_message_and_stage(self):
        import json
        from scripts.live_opencode.evidence import EventCollector
        c=EventCollector('MR_abc')
        def feed(message,part,text):
            c.feed(json.dumps({'type':'text','sessionID':'s','part':{'id':part,'messageID':message,'text':text,'time':{'end':1}}}).encode()+b'\n')
        feed('m','p1','MR_');feed('m','p1','MR_');feed('m','p2','abc');c.finish()
        self.assertTrue(any(e['marker'] for e in c.events))
        self.assertEqual(c.text_snapshot()['messages'][0]['text'],'MR_abc')
        c.begin_stage();feed('m2','p3','MR_');feed('m3','p4','abc');c.finish()
        self.assertFalse(any(e['marker'] for e in c.events if e.get('stage')==1))
        c.begin_stage();feed('m4','p5','abc');c.finish()
        self.assertFalse(any(e['marker'] for e in c.events if e.get('stage')==2))

    def test_text_capture_is_bounded_and_omits_reasoning(self):
        import json
        from scripts.live_opencode.evidence import SSECollector
        c=SSECollector('MR_x')
        c.feed(b'data: '+json.dumps({'choices':[{'delta':{'content':'x'*70000,'reasoning_content':'SECRET'}}]}).encode()+b'\n\n')
        self.assertLessEqual(len(c.content.encode()),32768)
        self.assertTrue(c.content_truncated);self.assertNotIn('SECRET',c.content)

    def test_unfinished_parts_cannot_pass_or_enter_capture(self):
        from scripts.live_opencode.evidence import EventCollector
        c=EventCollector('MR_x')
        c.feed(b'{"type":"text","part":{"id":"p","messageID":"m","text":"MR_x","time":{"start":1}}}\n');c.finish()
        self.assertFalse(any(e['marker'] for e in c.events));self.assertEqual(c.text_snapshot()['messages'],[])

    def test_replaced_completed_snapshot_cannot_keep_stale_marker(self):
        from scripts.live_opencode.evidence import EventCollector
        c=EventCollector('MR_x')
        c.feed(b'{"type":"text","part":{"id":"p","messageID":"m","text":"MR_x","time":{"end":1}}}\n')
        c.feed(b'{"type":"text","part":{"id":"p","messageID":"m","text":"WRONG","time":{"end":2}}}\n');c.finish()
        self.assertFalse(any(e['marker'] for e in c.events));self.assertEqual(c.text_snapshot()['messages'][0]['text'],'WRONG')
