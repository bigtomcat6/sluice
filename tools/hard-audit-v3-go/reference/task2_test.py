"""Task2 coverage evidence and byte-reference regressions; test-only."""
import hashlib
import json
from pathlib import Path
import types
import unittest
from unittest.mock import patch

HERE = Path(__file__).resolve().parent

def load(name):
    p = HERE/(name+".py")
    module = types.ModuleType(name);module.__file__ = str(p)
    exec(compile(p.read_bytes(),str(p),"exec"),module.__dict__)
    return module

class Task2CoverageTests(unittest.TestCase):
    def test_final_completed_ids_are_passed_events_and_compiler_proof_is_separate(self):
        c = load("collect");matrix = load("matrix")
        proof = matrix.task2_evidence()
        raw = (c.PRIVATE/"task-2-unit-events.jsonl").read_bytes()
        self.assertEqual(hashlib.sha256(raw).hexdigest(),proof["go_event_sha256"])
        events = [json.loads(line) for line in raw.splitlines()]
        self.assertFalse(any(e["Action"] in ("skip","fail") for e in events))
        passed = {e["Package"].removeprefix("hard-audit-v3-go/")+"/"+e["Test"]
                  for e in events if e["Action"]=="pass" and e.get("Test")}
        self.assertEqual(passed,set(proof["passed_go_test_ids"]))
        # Task3 adds evidence, not aliases or promises to Task2's executed IDs.
        # Authenticate the independent raw JSON stream before taking its union.
        schema_proof=matrix.task3_evidence()
        schema_raw=(c.PRIVATE/"task-3-unit-events.jsonl").read_bytes()
        self.assertEqual(hashlib.sha256(schema_raw).hexdigest(),schema_proof["events_sha256"])
        schema_events=[json.loads(line) for line in schema_raw.splitlines()]
        self.assertFalse(any(e["Action"] in ("skip","fail") for e in schema_events))
        schema_passed={e["Package"].removeprefix("hard-audit-v3-go/")+"/"+e["Test"]
                       for e in schema_events if e["Action"]=="pass" and e.get("Test")}
        self.assertEqual(schema_passed,set(schema_proof["passed_go_test_ids"]))
        passed |= schema_passed
        # Task4 adds a separately authenticated actual executed stream, never
        # compiler-negative proof IDs masquerading as runtime test IDs.
        semantic_proof=matrix.task4_evidence()
        semantic_raw=(c.PRIVATE/"task-4-unit-events.jsonl").read_bytes()
        self.assertEqual(hashlib.sha256(semantic_raw).hexdigest(),semantic_proof["go_events_sha256"])
        semantic_events=[json.loads(line) for line in semantic_raw.splitlines()]
        self.assertFalse(any(e["Action"] in ("skip","fail","build-fail") for e in semantic_events))
        semantic_passed={e["Package"].removeprefix("hard-audit-v3-go/")+"/"+e["Test"] for e in semantic_events if e["Action"]=="pass" and e.get("Test")}
        self.assertEqual(semantic_passed,set(semantic_proof["passed_go_test_ids"]))
        passed |= semantic_passed
        transport_proof=load("task5").evidence()
        passed |= set(transport_proof["passed_go_test_ids"])
        seal_proof=load("task6").evidence()
        self.assertIsNotNone(seal_proof)
        passed |= set(seal_proof["passed_go_test_ids"])
        compiler = "GO_COMPILER_TASK2_VALUE_TYPE_REJECTION"
        self.assertNotIn(compiler,passed)
        collection = json.loads((c.PRIVATE/"task-1-collection.json").read_bytes())
        for label,raw_matrix in (("generated",matrix.generate(collection)),
                                 ("tracked",(HERE.parent/"testdata/coverage-matrix.json").read_bytes())):
            rows = json.loads(raw_matrix)["rows"]
            for row in rows:
                if row["status"]=="BLOCKED":continue
                with self.subTest(matrix=label,node=row["node_id"]):
                    self.assertTrue(row["go_test_ids"])
                    self.assertEqual(set(row["go_test_ids"])-passed,set())
            self.assertEqual({r["node_id"].split("::")[1] for r in rows if compiler in r["replacement_proof_ids"]},
                             {"test_rejects_negative_and_float","test_rejects_non_string_keys_and_unknown_types","test_loads_requires_bytes"})
    def test_completed_rows_use_actual_assertions_not_planned_names(self):
        rows = json.loads((HERE.parent/"testdata/coverage-matrix.json").read_bytes())["rows"]
        self.assertEqual(len(rows),253)
        by_name = {r["node_id"].split("::")[1]:r for r in rows}
        self.assertEqual(by_name["test_bool_is_valid_json_but_not_an_integer"]["status"],"PORTED")
        self.assertEqual(by_name["test_build_and_parse_round_trip"]["status"],"NOT_APPLICABLE")
        scope = [r for r in rows if r["python_file"].endswith(("test_cj2.py","test_wire.py"))]
        self.assertEqual(len(scope),44)
        self.assertTrue(all(r["status"] in ("PORTED","NOT_APPLICABLE") for r in scope))
        self.assertEqual(sum(r["status"]=="BLOCKED" for r in rows),38)
        for r in scope:
            self.assertTrue(r["go_test_ids"])
            self.assertNotIn("GO_ASSERTION_NOT_IMPLEMENTED",r["reason_code"])
            if r["status"]=="NOT_APPLICABLE":self.assertTrue(r["replacement_proof_ids"])
    def test_regeneration_is_source_bound_and_deterministic(self):
        c = load("collect")
        matrix = load("matrix")
        collection = json.loads((c.PRIVATE/"task-1-collection.json").read_bytes())
        self.assertEqual(matrix.generate(collection),(HERE.parent/"testdata/coverage-matrix.json").read_bytes())
    def test_changed_source_cannot_reuse_completion_evidence(self):
        matrix = load("matrix")
        source = HERE.parent/"internal/contract/cj2.go"
        read = Path.read_bytes
        def changed(path):return read(path)+b"\n" if path==source else read(path)
        with patch.object(Path,"read_bytes",changed):
            with self.assertRaisesRegex(ValueError,"TASK2_SOURCE_EVIDENCE_MISMATCH"):matrix.task2_evidence()
    def test_missing_execution_and_incomplete_source_proof_reject(self):
        matrix = load("matrix");c = load("collect")
        collection = json.loads((c.PRIVATE/"task-1-collection.json").read_bytes())
        p = HERE.parent/"testdata/task-2-coverage.json";proof = json.loads(p.read_bytes());read=Path.read_bytes
        for field,value,code in (("passed_go_test_ids",[],"TASK2_ASSERTION_NOT_EXECUTED"),("source_sha256",{},"TASK2_EVIDENCE_INCOMPLETE")):
            modified=dict(proof);modified[field]=value
            def changed(path):return json.dumps(modified).encode() if path==p else read(path)
            with patch.object(Path,"read_bytes",changed):
                with self.assertRaisesRegex(ValueError,code):matrix.generate(collection)

if __name__ == "__main__":unittest.main()
