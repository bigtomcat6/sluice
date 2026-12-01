"""Task6 current-Darwin predicates only; Linux native execution remains blocked."""
import hashlib
import json
from pathlib import Path

MODULE=Path(__file__).resolve().parents[1]
PRIVATE=MODULE.parents[1]/"dist/hard-audit-v3-private"
def custody(*dims): return ["internal/seal/TestSealCustody/"+d for d in dims]
def publication(*dims): return ["internal/seal/TestSealPublication/"+d for d in dims]
MAPPINGS={}
def bind(names,ids):
    for name in names.split(): MAPPINGS[name]=ids
bind("test_open_approved_root_requires_absolute",custody("relative"))
bind("test_read_source_exact_open_and_stable_digest",custody("exact/actual_ab_decoy_trace")+publication("synthetic","checks/double_read_digest_with_restored_mtime"))
bind("test_read_source_rejects_symlink",custody("exact/leaf_symlink","exact/native_symlink_fifo_and_closed_names/confined","exact/native_symlink_fifo_and_closed_names/outside"))
bind("test_read_source_rejects_hardlink",custody("exact/hardlink"))
bind("test_read_source_rejects_traversal_and_absolute",custody("exact/traversal","exact/absolute","exact/backslash","exact/nul"))
bind("test_seal_members_writes_new_independent_inodes test_run_seal_produces_bound_durable_wire",publication("synthetic","incident","go1","go2","go3","checks/actual_durability_order"))
bind("test_seal_members_rejects_invalid_schema_and_cleans_up test_run_seal_failure_cleans_up_own_objects",custody("exact/full_schema_and_bounds"))
bind("test_seal_refuses_overwrite_when_name_collides test_write_manifest_last_refuses_overwrite",publication("checks/exclusive_collision","checks/exclusive_object_and_symlink_collision"))
bind("test_credential_pattern_scan",custody("exact/exact_credential_patterns"))
bind("test_create_private_root_mode_and_random_name",publication("synthetic","checks/exclusive_collision"))
bind("test_run_seal_prevalidation_prevents_any_destination_io",publication("checks/invalid_template_zero_output")+custody("exact/schema","exact/duplicate","exact/wrong_inode","exact/wrong_size","exact/wrong_mtime"))
bind("test_run_seal_error_after_copy_cleans_up_derived_objects test_run_seal_fsync_failure_cleans_up_created_objects",publication("checks/all_durable_operation_failures"))
bind("test_open_approved_root_checked_captures_ancestor_identity",custody("approved_private_root"))
bind("test_open_approved_root_checked_requires_expected_metadata",custody("missing_pin","wrong_inode","wrong_uid"))
bind("test_open_approved_root_rejects_symlinked_component",custody("root_symlink"))
bind("test_run_seal_root_open_failure_leaves_no_directory",publication("checks/all_durable_operation_failures/open:created-root","checks/all_durable_operation_failures/root-open"))
bind("test_source_race_is_detected",custody("source_races/before_open","source_races/after_open","source_races/during_read","source_races/after_read_mode","source_races/after_read_link","source_races/after_read_content")+publication("checks/double_read_digest_with_restored_mtime"))
bind("test_seal_instrumentation_records_exact_source_opens",custody("exact/actual_ab_decoy_trace"))
bind("test_run_seal_rejects_unauthenticated_raw_roots",custody("exact/zero_and_foreign_capabilities","exact/borrowed"))
bind("test_run_seal_parent_fsync_failure_cleans_up_without_quarantine",publication("checks/all_durable_operation_failures/fsync:parent"))
bind("test_run_seal_wire_write_failure_cleans_up_without_quarantine",publication("checks/all_durable_operation_failures/write:bundle.cj2"))
bind("test_cleanup_quarantines_a_substituted_inode",publication("checks/foreign_inode_quarantine"))
bind("test_closed_held_root_is_invalidated",custody("approved_private_root","exact/closed"))
bind("test_foreign_descriptor_cannot_borrow_approved_identity",custody("exact/zero_and_foreign_capabilities","exact/borrowed"))
bind("test_held_root_verify_live_rejects_stale_descriptor",custody("reused_fd","root_closed","stale_mode","renamed_root"))

# Python's general monkeypatch guard/file-object registration is not an
# operational Go API. These are concrete Go custody/FD/creation replacements,
# not an assertion that a test hook is an OS sandbox or a public PhaseGuard.
REPLACEMENTS={
    "test_phase_operation_interposition_same_ab_flow_marker_free":custody("exact/actual_ab_decoy_trace","exact/foreign_basename","exact/native_symlink_fifo_and_closed_names")+["internal/verify/TestReportIdentity/marker_and_content_free"],
    "test_instrumentation_scope_is_honest":custody("exact/actual_ab_decoy_trace","exact/unsupported_primitive_fails_closed"),
    "test_instrument_absolute_foreign_path_with_allowed_basename_rejected":custody("exact/absolute","exact/foreign_basename"),
    "test_instrument_prefix_named_preexisting_file_rejected":custody("exact/prefix_lookalikes_are_not_inputs"),
    "test_instrument_traversal_rejected":custody("exact/traversal"),
    "test_instrument_rejects_preopened_foreign_fd_reads_and_file_objects":custody("exact/zero_and_foreign_capabilities","exact/foreign_basename"),
    "test_instrument_reused_descriptor_number_is_rejected":custody("reused_fd","exact/zero_and_foreign_capabilities"),
    "test_instrument_preexisting_root_lookalike_is_never_promoted":publication("checks/exclusive_collision"),
    "test_instrument_preexisting_rdwr_target_cannot_register_as_created":publication("checks/exclusive_object_and_symlink_collision"),
    "test_instrument_source_basename_under_wrong_root_rejected":custody("exact/foreign_basename","exact/actual_ab_decoy_trace"),
}
SOURCES=("internal/seal/seal.go","internal/seal/custody.go","internal/seal/custody_unix.go","internal/seal/custody_darwin.go","internal/seal/custody_linux.go","internal/seal/seal_test.go","internal/seal/seal_extra_test.go","cmd/haiv-seal/main.go","cmd/haiv-seal/main_test.go","internal/contract/code.go","internal/contract/cj2.go","internal/contract/wire.go","internal/contract/schema.go","internal/verify/report_test.go","internal/testfixture/fixtures.go","internal/testfixture/fixtures_data.go","testdata/corpus.cj2","ci/check.py","reference/task6.py","reference/task6_test.py")
IMPLEMENTATION_DOC="docs/evidence/hard-audit-v3/task-6-sealer-primitives.md"
def passed_events(raw):
    events=[json.loads(line) for line in raw.splitlines()]
    if any(e.get("Action") in ("fail","skip","build-fail") for e in events): raise ValueError("TASK6_FAILED_OR_SKIPPED_TEST")
    passed=sorted({e["Package"].removeprefix("hard-audit-v3-go/")+"/"+e["Test"] for e in events if e.get("Action")=="pass" and e.get("Test")})
    required={i for ids in (*MAPPINGS.values(),*REPLACEMENTS.values()) for i in ids}
    required.update(custody("authorized_native_regular_success"))
    required.update("cmd/haiv-seal/TestSealCLI/compiled_fd_control_and_graph/"+s for s in ("synthetic","incident","go1","go2","go3","missing_fd4","argv_refused","wrong_fd3_not_authority"))
    if not required.issubset(passed): raise ValueError("TASK6_ASSERTION_NOT_EXECUTED")
    return passed
def evidence():
    path=MODULE/"testdata/task-6-coverage.json"
    if not path.exists(): return None
    p=json.loads(path.read_bytes())
    if p["schema_id"]!="TASK_6_EXECUTED_ASSERTION_EVIDENCE" or p["scope"]!="CURRENT_DARWIN_SYNTHETIC_NOT_OPERATIONAL" or p["mapping"]!=MAPPINGS or p["replacements"]!=REPLACEMENTS or set(p["source_sha256"])!=set(SOURCES) or p["linux_native_status"]!="BLOCKED_NOT_EXECUTED_TASK10": raise ValueError("TASK6_EVIDENCE_INCOMPLETE")
    for path,d in p["source_sha256"].items():
        if hashlib.sha256((MODULE/path).read_bytes()).hexdigest()!=d: raise ValueError("TASK6_SOURCE_EVIDENCE_MISMATCH")
    if p["implementation_doc_sha256"]!={IMPLEMENTATION_DOC:hashlib.sha256((MODULE.parents[1]/IMPLEMENTATION_DOC).read_bytes()).hexdigest()}: raise ValueError("TASK6_IMPLEMENTATION_EVIDENCE_MISMATCH")
    raw=(PRIVATE/"task-6-resume-unit-events.jsonl").read_bytes()
    if hashlib.sha256(raw).hexdigest()!=p["events_sha256"] or passed_events(raw)!=p["passed_go_test_ids"]: raise ValueError("TASK6_EVENT_RECEIPT_MISMATCH")
    return p
def record():
    raw=(PRIVATE/"task-6-resume-unit-events.jsonl").read_bytes()
    p=dict(schema_id="TASK_6_EXECUTED_ASSERTION_EVIDENCE",scope="CURRENT_DARWIN_SYNTHETIC_NOT_OPERATIONAL",mapping=MAPPINGS,replacements=REPLACEMENTS,linux_native_status="BLOCKED_NOT_EXECUTED_TASK10",command="./ci/check.sh unit ./...",events_sha256=hashlib.sha256(raw).hexdigest(),passed_go_test_ids=passed_events(raw),source_sha256={s:hashlib.sha256((MODULE/s).read_bytes()).hexdigest() for s in SOURCES})
    p["implementation_doc_sha256"]={IMPLEMENTATION_DOC:hashlib.sha256((MODULE.parents[1]/IMPLEMENTATION_DOC).read_bytes()).hexdigest()}
    (MODULE/"testdata/task-6-coverage.json").write_text(json.dumps(p,indent=2)+"\n")
    return p
