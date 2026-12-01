"""Task5 real build/transport coverage guards; isolated tooling only."""
import hashlib
import json
from pathlib import Path
import subprocess
import types
import unittest
from unittest.mock import patch

HERE=Path(__file__).resolve().parent
MODULE=HERE.parent

def load(name):
    p=HERE/(name+".py");m=types.ModuleType(name);m.__file__=str(p)
    exec(compile(p.read_bytes(),str(p),"exec"),m.__dict__)
    return m

class Task5Tests(unittest.TestCase):
    def test_stdin_ruling_requires_each_executed_regression(self):
        # Omitting any runtime/EOF/error characterization must invalidate evidence,
        # even when every older transport predicate passed. No runtime bug fix.
        t=load("task5")
        events=[json.loads(line) for line in (t.PRIVATE/"task-5-unit-events.jsonl").read_bytes().splitlines()]
        for dimension in ("pre_runtime_closed_fd0", "genuine_empty_eof", "nonempty_malformed_eof", "poststart_ebadf_no_receipt"):
            with self.subTest(dimension=dimension):
                reduced=b"\n".join(json.dumps(e).encode() for e in events if e.get("Test")!="TestCLITransport/"+dimension)
                with self.assertRaisesRegex(ValueError,"TASK5_ASSERTION_NOT_EXECUTED"):
                    t.passed_events(reduced)

    def test_stale_and_incomplete_evidence_rejected(self):
        t=load("task5");read=Path.read_bytes
        with patch.object(Path,"read_bytes",lambda p: read(p)+b"\n" if p==MODULE/"cmd/haiv-verify/main.go" else read(p)):
            with self.assertRaisesRegex(ValueError,"TASK5_SOURCE_EVIDENCE_MISMATCH"): t.evidence()
        raw=(t.PRIVATE/"task-5-unit-events.jsonl").read_bytes()
        events=[json.loads(line) for line in raw.splitlines()]
        for action in ("skip","fail","build-fail"):
            with self.assertRaisesRegex(ValueError,"TASK5_FAILED_OR_SKIPPED_TEST"):
                t.passed_events(raw+json.dumps({"Action":action,"Package":"hard-audit-v3-go/cmd/haiv-verify","Test":"TestCLITransport"}).encode()+b"\n")
        reduced=b"\n".join(json.dumps(e).encode() for e in events if e.get("Test")!="TestCLITransport/bounded_memory_full_stream")
        with self.assertRaisesRegex(ValueError,"TASK5_ASSERTION_NOT_EXECUTED"): t.passed_events(reduced)
        with patch.object(Path,"read_bytes",lambda p: raw+b"\n" if p==t.PRIVATE/"task-5-unit-events.jsonl" else read(p)):
            with self.assertRaisesRegex(ValueError,"TASK5_EVENT_RECEIPT_MISMATCH"): t.evidence()
    def test_only_complete_predicates_have_actual_events(self):
        task5=load("task5")
        self.assertEqual(len(task5.MAPPINGS),10)
        self.assertNotIn("test_verify_fd_accepts_only_fd",task5.MAPPINGS)
        self.assertNotIn("test_operational_path_never_passes_even_with_observed_identity",task5.MAPPINGS)
        self.assertNotIn("test_crash_yields_engine_error_not_success",task5.MAPPINGS)
        p=task5.evidence();self.assertIsNotNone(p)
        for ids in task5.MAPPINGS.values(): self.assertTrue(set(ids).issubset(p["passed_go_test_ids"]))
        rows=json.loads((MODULE/"testdata/coverage-matrix.json").read_bytes())["rows"]
        for r in rows:
            name=r["node_id"].split("::")[1]
            if name in task5.MAPPINGS:
                self.assertEqual(r["status"],"PORTED")
                self.assertEqual(r["go_test_ids"],task5.MAPPINGS[name])
            completed_seal=name in load("task6").MAPPINGS or name in load("task6").REPLACEMENTS
            if name in load("task4").BLOCKED_MAPPINGS or r["go_test_ids"][0].startswith(("internal/seal/","internal/launch/","internal/buildproof/")) and not completed_seal:
                self.assertEqual(r["status"],"BLOCKED")

    def test_build_is_actual_cgo0_separate_binaries(self):
        r=subprocess.run([str(MODULE/"ci/check.sh"),"build"],cwd=MODULE,env={"PATH":"/usr/bin:/bin"},stdout=subprocess.PIPE,stderr=subprocess.STDOUT)
        self.assertEqual(r.returncode,0,r.stdout)
        p=json.loads(r.stdout)
        self.assertEqual(p["status"],"PASS")
        self.assertEqual(p["scope"],"SEPARATE_VERIFIER_SEALER_TEST_BUILDS_NOT_CLOSURE")
        self.assertEqual(p["cgo_enabled"],0)
        self.assertEqual(p["remaining"],{"haiv-runtime-launch":"TASK_7_NOT_IMPLEMENTED"})
        private=MODULE.parents[1]/"dist/hard-audit-v3-private"
        actual=json.loads((private/"task-5-build.json").read_bytes())
        binary=Path(actual["binary"])
        self.assertEqual(hashlib.sha256(binary.read_bytes()).hexdigest(),p["binary_sha256"])
        self.assertIn("CGO_ENABLED=0",actual["buildinfo"])
        self.assertEqual({f.name for f in binary.parent.iterdir()},{"haiv-verify"})
        for verb in ("closure","repro","race","packet","validate"):
            r=subprocess.run([str(MODULE/"ci/check.sh"),verb],cwd=MODULE,env={"PATH":"/usr/bin:/bin"},stdout=subprocess.PIPE)
            self.assertEqual(r.returncode,2)
            self.assertEqual(json.loads(r.stdout)["status"],"BLOCKED")

if __name__=="__main__": unittest.main()
