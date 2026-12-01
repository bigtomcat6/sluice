"""Task6 real executed-proof and separate-binary dispatcher regressions."""
import hashlib
import json
from pathlib import Path
import subprocess
import types
import unittest
from unittest.mock import patch

HERE=Path(__file__).resolve().parent
def load(name):
    p=HERE/(name+".py");m=types.ModuleType(name);m.__file__=str(p)
    exec(compile(p.read_bytes(),str(p),"exec"),m.__dict__);return m

class Task6Tests(unittest.TestCase):
    def test_source_bound_executed_mapping(self):
        t=load("task6");p=t.evidence();self.assertIsNotNone(p)
        self.assertEqual(len(t.MAPPINGS),29);self.assertEqual(len(t.REPLACEMENTS),10)
        self.assertEqual(p["linux_native_status"],"BLOCKED_NOT_EXECUTED_TASK10")
        raw=(t.PRIVATE/"task-6-resume-unit-events.jsonl").read_bytes()
        events=[json.loads(line) for line in raw.splitlines()]
        for test in ("TestSealCustody/authorized_native_regular_success","TestSealPublication/checks/all_durable_operation_failures/fsync:parent","TestSealCLI/compiled_fd_control_and_graph/synthetic"):
            reduced=b"\n".join(json.dumps(e).encode() for e in events if e.get("Test")!=test)
            with self.assertRaisesRegex(ValueError,"TASK6_ASSERTION_NOT_EXECUTED"):t.passed_events(reduced)
        read=Path.read_bytes
        with patch.object(Path,"read_bytes",lambda p:read(p)+b"\n" if p==t.MODULE/"internal/seal/custody_darwin.go" else read(p)):
            with self.assertRaisesRegex(ValueError,"TASK6_SOURCE_EVIDENCE_MISMATCH"):t.evidence()
    def test_dispatcher_builds_separate_sealer(self):
        r=subprocess.run(["./ci/check.sh","build"],cwd=HERE.parent,env={"PATH":"/usr/bin:/bin"},stdout=subprocess.PIPE,stderr=subprocess.STDOUT)
        self.assertEqual(r.returncode,0,r.stdout);p=json.loads(r.stdout)
        self.assertIn("sealer",p,"no actual separate sealer build")
        actual=json.loads((HERE.parent.parents[1]/"dist/hard-audit-v3-private/task-6-build.json").read_bytes())
        binary=Path(actual["binary"])
        self.assertEqual(hashlib.sha256(binary.read_bytes()).hexdigest(),p["sealer"]["binary_sha256"])
        self.assertIn("CGO_ENABLED=0",actual["buildinfo"])
        self.assertEqual({f.name for f in binary.parent.iterdir()},{"haiv-seal"})
        self.assertEqual(p["remaining"],{"haiv-runtime-launch":"TASK_7_NOT_IMPLEMENTED"})

if __name__=="__main__":unittest.main()
