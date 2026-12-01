"""Only complete Task5 report/transport predicates, never native admission.

V3 nullable identity/25-key Go body replaces CPython zero/script mechanics;
the captured original source statements are never dropped or rewritten.
"""
import hashlib
import json
from pathlib import Path

MODULE=Path(__file__).resolve().parents[1]
PRIVATE=MODULE.parents[1]/"dist/hard-audit-v3-private"
def report(*dims): return ["internal/verify/TestReportIdentity/"+d for d in dims]
def cli(*dims): return ["cmd/haiv-verify/TestCLITransport/"+d for d in dims]
MAPPINGS={
    "test_missing_observed_identity_rejects_and_does_not_report_expected":report("missing_honest_nulls","projection_identity_invariant")+cli("raw_observation/null"),
    "test_observed_identity_mismatch_rejects":report("observed_mismatch_honest","raw_invalid_marker_restrictive")+cli("raw_observation/version"),
    "test_deterministic_reports_same_input_same_hash":report("closed_v3")+cli("genuine_empty_eof","pre_runtime_closed_fd0"),
    "test_report_hash_preimage":report("closed_v3","hash_and_contradictions")+cli("synthetic","incident","go1","go2","go3","nonempty_malformed_eof"),
    "test_oversize_fd_is_byte_equivalent_and_binds_entire_stream":cli("bounds_full_digest/3145727","bounds_full_digest/3145728","bounds_full_digest/3145729","bounds_full_digest/3150728","bounded_memory_full_stream")+report("oversize_byte_stream_projection"),
    "test_no_values_or_extra_keys_in_report":report("closed_v3","field_mutations","marker_and_content_free"),
    "test_fd_and_bytes_identity_error_reports_are_equivalent":cli("identity_byte_equivalence")+report("projection_identity_invariant"),
    "test_report_mutation_changes_hash_and_extra_key_rejected":report("field_mutations","hash_and_contradictions"),
    "test_verifier_never_accepts_path_like_input":cli("args_20","args_27","args_1","args_6","submitted_anchors_and_path_are_data","missing_fd3","missing_fd4"),
    "test_bundle_and_report_are_marker_free_and_content_free":report("marker_and_content_free")+cli("raw_observation/invalid_hash","read_failure_no_receipt","poststart_ebadf_no_receipt"),
}
SOURCES=("internal/contract/schema.go","internal/verify/types.go","internal/verify/registry.go","internal/verify/verify.go","internal/verify/report.go","internal/verify/report_test.go","cmd/haiv-verify/main.go","cmd/haiv-verify/main_test.go","ci/check.py","reference/task5.py","reference/task5_test.py","reference/matrix.py","reference/reference_test.py","reference/task2_test.py")

def passed_events(raw):
    events=[json.loads(line) for line in raw.splitlines()]
    if any(e.get("Action") in ("fail","skip","build-fail") for e in events): raise ValueError("TASK5_FAILED_OR_SKIPPED_TEST")
    passed=sorted({e["Package"].removeprefix("hard-audit-v3-go/")+"/"+e["Test"] for e in events if e.get("Action")=="pass" and e.get("Test")})
    required={i for ids in MAPPINGS.values() for i in ids}
    required.update(cli("control_before_registry","control_registry_bounds","all_observation_presence_types","raw_float_control_cannot_pin","timeout_no_receipt_no_files"))
    if not required.issubset(passed): raise ValueError("TASK5_ASSERTION_NOT_EXECUTED")
    return passed

def evidence():
    path=MODULE/"testdata/task-5-coverage.json"
    if not path.exists(): return None
    p=json.loads(path.read_bytes())
    if p["schema_id"]!="TASK_5_EXECUTED_ASSERTION_EVIDENCE" or p["scope"]!="TEST_ONLY_NOT_OPERATIONAL" or p["mapping"]!=MAPPINGS or set(p["source_sha256"])!=set(SOURCES): raise ValueError("TASK5_EVIDENCE_INCOMPLETE")
    for path,digest in p["source_sha256"].items():
        if hashlib.sha256((MODULE/path).read_bytes()).hexdigest()!=digest: raise ValueError("TASK5_SOURCE_EVIDENCE_MISMATCH")
    raw=(PRIVATE/"task-5-unit-events.jsonl").read_bytes()
    if hashlib.sha256(raw).hexdigest()!=p["events_sha256"] or passed_events(raw)!=p["passed_go_test_ids"]: raise ValueError("TASK5_EVENT_RECEIPT_MISMATCH")
    return p

def record():
    raw=(PRIVATE/"task-5-unit-events.jsonl").read_bytes()
    p=dict(schema_id="TASK_5_EXECUTED_ASSERTION_EVIDENCE",scope="TEST_ONLY_NOT_OPERATIONAL",command="./ci/check.sh unit ./...",mapping=MAPPINGS,events_sha256=hashlib.sha256(raw).hexdigest(),passed_go_test_ids=passed_events(raw),source_sha256={s:hashlib.sha256((MODULE/s).read_bytes()).hexdigest() for s in SOURCES})
    (MODULE/"testdata/task-5-coverage.json").write_text(json.dumps(p,indent=2)+"\n")
    return p

if __name__=="__main__":
    import sys
    if len(sys.argv)!=1: sys.exit(2)
    p=record();print(json.dumps({"status":"EVIDENCED","mapped_predicates":len(MAPPINGS),"passed_go_test_ids":len(p["passed_go_test_ids"])}))
