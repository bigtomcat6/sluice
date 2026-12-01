"""Complete Task4 predicates only, with source-bound executed Go assertion IDs.

Unmapped transport/native/closure/report-admission nodes stay with later tasks.
Compiler rejection receipts are never test IDs. No family-wide pass promotion.
"""
import hashlib
import json
from pathlib import Path

MODULE=Path(__file__).resolve().parents[1]

def ids(test, dimensions):
    return ["internal/verify/"+test+"/"+d for d in dimensions.split()]

MAPPINGS={}
def bind(names,test,dimensions):
    for name in names.split(): MAPPINGS[name]=ids(test,dimensions)

bind("test_semantic_synthetic_report test_full_incident_profile_pending_gate_not_green test_full_go_boundary_profile_passes_semantics", "TestFullProfiles", "synthetic incident go1 go2 go3")
bind("test_manifest_profile_downgrade_rejected", "TestDifferentialProjection", "synthetic_manifest_profile")
bind("test_pin_mismatch_rejects", "TestExternalAnchors", "missing_manifest_sha256 missing_input_sha256 wrong_manifest_sha256 wrong_input_sha256")
MAPPINGS["test_pin_mismatch_rejects"]+=ids("TestDifferentialProjection","synthetic_wrong_manifest_sha256 synthetic_wrong_input_sha256")
bind("test_tampered_member_rejects_via_manifest_binding", "TestDifferentialProjection", "synthetic_member_digest")
bind("test_invalid_canonical_uses_raw_rejected_digest", "TestDifferentialProjection", "synthetic_LF synthetic_truncated synthetic_duplicate")
bind("test_prior_receipts_require_ordered_tuple_not_hash_set", "TestLegacyTuples", "ordinal case target record original verification time candidate package")
bind("test_go_boundary_missing_external_anchors_fail_closed", "TestExternalAnchors", "missing_signature_binding missing_signer_provenance missing_provider_bindings missing_legacy_anchors missing_incident_approval missing_clock_authority missing_request_receipts missing_ledger_predecessor missing_ledger_phase_records missing_ledger_nine_index_sha256")
bind("test_go_boundary_unpinned_incident_rejects", "TestExternalAnchors", "missing_incident_approval missing_incident_sha256")
bind("test_go_boundary_untrusted_boundary_rejects", "TestDifferentialProjection", "go1_go-boundary.json_boundary_utc")
bind("test_go_boundary_wrong_weekday_rejects", "TestClockBoundary", "weekday")
bind("test_go_boundary_provider_substitution_rejects", "TestProviderAuthority", "wrong_tuple")
bind("test_go_boundary_incident_repeated_gate_hash_rejected", "TestIncidentApprovals", "repeated_gate_hash")
bind("test_null_source_receipt_rejected_even_if_anchored", "TestClockBoundary", "null_source")
bind("test_unknown_band_rejected_even_if_anchored", "TestClockBoundary", "unknown_band")
bind("test_admission_and_dispatch_are_independent_sources", "TestClockBoundary", "independent_dispatch")
bind("test_dispatch_outside_its_interval_rejected", "TestClockBoundary", "dispatch_outside")
bind("test_completion_cannot_precede_admission", "TestClockBoundary", "completion_before")
bind("test_ledger_predecessor_anchor_required", "TestExternalAnchors", "missing_ledger_predecessor")
bind("test_ledger_known_cost_must_match_observed_requests", "TestLedgerAuthorityAccounting", "observed_cost_reconciliation old_unknowns_never_known_zero")
bind("test_incident_negative_human_verdict_rejected", "TestExternalAnchors", "human_FAIL human_INCONCLUSIVE human_REQUEST_CHANGES")
bind("test_incident_human_findings_nonzero_rejected", "TestExternalAnchors", "human_critical human_important human_findings")
bind("test_incident_gate_record_purpose_and_state_enforced", "TestIncidentApprovals", "gate_purpose gate_context")
MAPPINGS["test_incident_gate_record_purpose_and_state_enforced"]+=ids("TestExternalAnchors","gate_state")
bind("test_incident_inventory_purpose_enforced", "TestIncidentApprovals", "inventory_purpose inventory_context")
bind("test_incident_wrong_scope_is_review_pending", "TestExternalAnchors", "human_scope")
bind("test_provider_replacement_without_authority_is_not_applicable", "TestProviderAuthority", "pending_replacement_authenticates_present replacement_missing_authority")
bind("test_admission_window_uses_admission_interval_not_dispatch_upper", "TestClockBoundary", "router_not_dispatch_upper")
bind("test_completion_equal_to_admission_is_not_after", "TestClockBoundary", "completion_equal")
bind("test_go_time_contradiction_rejected_by_verifier", "TestBoundaryEdges", "session_after_pre")
bind("test_complete_request_invalid_interval_state_rejected", "TestClockBoundary", "invalid_state missing_state")
bind("test_source_clock_authority_is_full_not_hash_only", "TestExternalAnchors", "source_blob_sha256 source_line_start source_line_end")
bind("test_band_authority_is_mandatory", "TestExternalAnchors", "missing_clock_authority")
bind("test_ledger_attempt_two_and_three_keep_historical_baseline test_full_go_boundary_attempt_two_and_three_keep_immutable_baseline[2] test_full_go_boundary_attempt_two_and_three_keep_immutable_baseline[3] test_full_later_attempt_uses_distinct_predecessor_and_history_baseline[2] test_full_later_attempt_uses_distinct_predecessor_and_history_baseline[3] test_history_baseline_bytes_are_unchanged_across_later_attempts", "TestLedgerContinuity", "2 3 immutable_history")
bind("test_ledger_free_chain_and_bad_predecessor_rejected", "TestLedgerContinuity", "1_free_chain 1_predecessor_digest")
bind("test_malformed_role_document_is_schema_reject_not_engine_leak", "TestExternalAnchors", "malformed_go-boundary.json malformed_provider-provenance.json malformed_historical-index.json malformed_signatures.json")
bind("test_common_context_identity_substitution_rejected_for_incident", "TestExternalAnchors", "incident_context_candidate-identity.json incident_context_historical-index.json incident_context_source-clock-provenance.json incident_context_provider-provenance.json incident_context_incident-closure.json")
bind("test_external_receipt_binds_go_run_context", "TestExternalAnchors", "receipt_RUN_audit_id receipt_RUN_authorization_ref receipt_RUN_candidate receipt_RUN_package_sha256 receipt_RUN_run_id receipt_RUN_recorded_at_utc receipt_RUN_case_id")
bind("test_full_profile_relabelled_run_replay_is_not_an_external_anchor", "TestFullRunReplay", "audit_id authorization_ref candidate package_sha256 run_id recorded_at_utc")
MAPPINGS["test_full_profile_relabelled_run_replay_is_not_an_external_anchor"]+=ids("TestDifferentialProjection","go1_relabelled_RUN_approved_receipts go1_relabelled_RUN_old_receipts")
bind("test_ledger_prior_pair_count_prefix_cannot_be_rewritten test_ledger_predecessor_must_extend_the_immutable_baseline", "TestLedgerContinuity", "2_prefix_counts 2_phase_prefix 2_suffix_count 2_suffix_context")
bind("test_ledger_immutable_history_anchor_is_mandatory", "TestExternalAnchors", "missing_ledger_history_anchor")
bind("test_ledger_history_anchor_mismatch_is_rejected", "TestLedgerContinuity", "2_history_digest 3_history_digest")
bind("test_rfc8032_vectors_verify test_rfc8032_public_derivation_and_signing test_sign_verify_roundtrip test_tampered_message_rejected", "TestEd25519Compatibility", "1 2 3")
bind("test_domain_prefix", "TestSignatureSubmissions", "domain")
MAPPINGS["test_domain_prefix"]+=ids("TestFullProfiles","go1 go2 go3")
bind("test_wrong_key_rejected test_verify_proofs_rejects_unpinned_key", "TestEd25519Compatibility", "binding_public_key")
bind("test_noncanonical_base64_rejected", "TestSignatureSubmissions", "noncanonical_base64")
bind("test_malformed_signature_rejected", "TestEd25519Compatibility", "lengths_and_signatures")
bind("test_small_order_and_identity_rejected", "TestEd25519Compatibility", "point_substitutions_pinned")
MAPPINGS["test_small_order_and_identity_rejected"]+=ids("TestDifferentialProjection","go1_pinned_point_identity go1_pinned_point_small_order go1_pinned_point_noncanonical go1_pinned_point_mixed_order")
bind("test_verify_proofs_happy", "TestFullProfiles", "go1 go2 go3")
bind("test_verify_proofs_rejects_payload_change", "TestSignatureSubmissions", "signature_mutation domain")
bind("test_verify_proofs_rejects_context_change test_verify_proofs_context_is_bound_to_related_documents", "TestEd25519Compatibility", "binding_candidate binding_package_sha256 binding_boundary_utc binding_run_id")
bind("test_verify_proofs_full_external_binding_rejects_consistent_mutation", "TestSignatureSubmissions", "consistent_signer_id consistent_created_utc")
bind("test_verify_proofs_rejects_public_key_digest_substitution", "TestEd25519Compatibility", "binding_public_key_sha256")
bind("test_validate_frame_happy", "TestFullProfiles", "incident")
bind("test_referential_integrity", "TestProviderFacts", "referential_integrity")
bind("test_or_unresolved_requires_inactive_scope", "TestProviderAuthority", "OR_scope")
bind("test_verify_frame_rejects_untrusted_receipt", "TestProviderAuthority", "missing_binding")
bind("test_verify_frame_happy_and_full_tuple_binding", "TestProviderAuthority", "affirmative wrong_tuple")
bind("test_not_in_scope_with_empty_proofs_is_rejected", "TestProviderAuthority", "empty")
bind("test_unresolved_go_cannot_satisfy_paid_gate", "TestProviderAuthority", "unresolved_go")
bind("test_go_not_in_scope_cannot_use_or_receipt", "TestProviderAuthority", "OR_for_Go")
bind("test_provider_frame_incident_authority_is_external", "TestProviderAuthority", "incident_time")
bind("test_replacement_requires_both_key_and_fresh_process", "TestProviderAuthority", "replacement_created_missing replacement_fresh_missing")
bind("test_replacement_chain_complete_passes test_replacement_truthful_distinct_old_and_fresh_pass", "TestProviderAuthority", "replacement")
for name in ("test_replacement_chain_complete_passes","test_replacement_truthful_distinct_old_and_fresh_pass"):
    MAPPINGS[name]+=ids("TestDifferentialProjection","go1_authenticated_replacement")
bind("test_replacement_chain_requires_termination", "TestProviderAuthority", "replacement_terminated_missing")
bind("test_replacement_chain_requires_creation_after_revocation", "TestProviderAuthority", "replacement_chronology")
MAPPINGS["test_replacement_chain_requires_creation_after_revocation"]+=ids("TestProviderAuthority","replacement_duplicate_GO_KEY_REVOKED replacement_duplicate_GO_KEY_CREATED replacement_duplicate_FRESH_GO_PROCESS_CREATED replacement_duplicate_NATIVE_EPHEMERAL_INJECTION replacement_duplicate_OLD_AUDIT_TREE_TERMINATED")
MAPPINGS["test_replacement_chain_requires_creation_after_revocation"]+=ids("TestDifferentialProjection","go1_added_duplicate_GO_KEY_REVOKED go1_added_duplicate_GO_KEY_CREATED go1_added_duplicate_FRESH_GO_PROCESS_CREATED go1_added_duplicate_NATIVE_EPHEMERAL_INJECTION go1_added_duplicate_OLD_AUDIT_TREE_TERMINATED")
bind("test_replacement_requires_typed_external_authority", "TestProviderAuthority", "replacement_missing_authority")
bind("test_replacement_missing_incident_time_is_rejected", "TestProviderAuthority", "replacement_missing_time")
bind("test_replacement_policy_flags_cannot_be_self_asserted", "TestProviderAuthority", "replacement_swap replacement_persisted")
bind("test_replacement_incident_authority_is_mandatory", "TestProviderAuthority", "replacement_incident")
bind("test_replacement_process_ref_must_match_approved_process", "TestProviderAuthority", "replacement_role_swap")
bind("test_replacement_requires_distinct_old_and_fresh_refs", "TestProviderAuthority", "replacement_same_refs")
bind("test_replacement_role_events_bound_to_wrong_process_rejected", "TestProviderAuthority", "replacement_role_swap")
MAPPINGS["test_bare_receipt_hash_is_never_enough"]=["internal/verify/TestRegistryTrust/authority_mutations",*ids("TestProviderAuthority","missing_binding wrong_tuple")]

# Executed negative/fixture proofs are retained, but must not masquerade as
# complete arbitrary-crypto or real changing-calendar acceptance coverage.
BLOCKED_MAPPINGS={
    "test_small_order_and_identity_rejected":("BLOCKED_GO_ED25519_REFERENCE_COMPATIBILITY", MAPPINGS.pop("test_small_order_and_identity_rejected")+ids("TestEd25519Compatibility","equation_valid_identity_R_intact_provenance")+ids("TestDifferentialProjection","go1_equation_valid_identity_R_intact_provenance")),
    "test_unknown_band_rejected_even_if_anchored":("BLOCKED_CALENDAR_BAND_TRANSITION_COMPATIBILITY", MAPPINGS.pop("test_unknown_band_rejected_even_if_anchored")+ids("TestDifferentialProjection","go1_authenticated_calendar_band_transition")),
    "test_full_go_boundary_profile_passes_semantics":("PARTIAL_COMPATIBILITY_BLOCKED", MAPPINGS.pop("test_full_go_boundary_profile_passes_semantics")+ids("TestDifferentialProjection","go1_authenticated_calendar_band_transition go1_equation_valid_identity_R_intact_provenance")),
}

def evidence():
    path=MODULE/"testdata/task-4-coverage.json"
    if not path.exists(): return None
    proof=json.loads(path.read_bytes())
    if proof["schema_id"]!="TASK_4_EXECUTED_ASSERTION_EVIDENCE" or proof["scope"]!="TEST_ONLY_NOT_OPERATIONAL" or proof["differential_discrepancies"]!=0: raise ValueError("TASK4_EVIDENCE_INCOMPLETE")
    if proof["mapping"]!=MAPPINGS: raise ValueError("TASK4_MAPPING_MISMATCH")
    if proof["blocked_mapping"]!={name:list(value) for name,value in BLOCKED_MAPPINGS.items()}: raise ValueError("TASK4_BLOCKED_MAPPING_MISMATCH")
    for source,digest in proof["source_sha256"].items():
        if hashlib.sha256((MODULE/source).read_bytes()).hexdigest()!=digest: raise ValueError("TASK4_SOURCE_EVIDENCE_MISMATCH")
    for values in [*MAPPINGS.values(),*(value[1] for value in BLOCKED_MAPPINGS.values())]:
        if not set(values).issubset(proof["passed_go_test_ids"]): raise ValueError("TASK4_ASSERTION_NOT_EXECUTED")
    return proof

def record(events_raw):
    events=[json.loads(line) for line in events_raw.splitlines()]
    if any(event.get("Action") in ("fail","skip","build-fail") for event in events): raise ValueError("TASK4_FAILED_OR_SKIPPED_TEST")
    passed=sorted({event["Package"].removeprefix("hard-audit-v3-go/")+"/"+event["Test"] for event in events if event.get("Action")=="pass" and event.get("Test")})
    for values in [*MAPPINGS.values(),*(value[1] for value in BLOCKED_MAPPINGS.values())]:
        if not set(values).issubset(passed): raise ValueError("TASK4_ASSERTION_NOT_EXECUTED: "+str(set(values)-set(passed)))
    differential=json.loads((MODULE/"testdata/task-4-differential.json").read_bytes())
    if differential["status"]!="PASS" or differential["go_projection_comparison"]!="EXECUTED_PASS": raise ValueError("TASK4_DIFFERENTIAL_NOT_EXECUTED")
    paths=set(differential["source_sha256"])
    paths.update(("reference/task4.py","reference/matrix.py","reference/reference_test.py","internal/verify/anchors_test.go","internal/verify/fuzz_test.go"))
    for path,digest in differential["source_sha256"].items():
        if hashlib.sha256((MODULE/path).read_bytes()).hexdigest()!=digest: raise ValueError("TASK4_DIFFERENTIAL_SOURCE_CHANGED")
    proof=dict(schema_id="TASK_4_EXECUTED_ASSERTION_EVIDENCE",scope="TEST_ONLY_NOT_OPERATIONAL",command="./ci/check.sh unit ./...",go_events_sha256=hashlib.sha256(events_raw).hexdigest(),passed_go_test_ids=passed,mapping=MAPPINGS,differential_discrepancies=0,differential_rows=differential["projection_rows"],source_sha256={path:hashlib.sha256((MODULE/path).read_bytes()).hexdigest() for path in sorted(paths)})
    proof["blocked_mapping"]=BLOCKED_MAPPINGS
    (MODULE/"testdata/task-4-coverage.json").write_text(json.dumps(proof,indent=2)+"\n")
    return proof

if __name__=="__main__":
    import sys
    if len(sys.argv)!=1: sys.exit(2)
    private=MODULE.parents[1]/"dist/hard-audit-v3-private"
    proof=record((private/"task-4-unit-events.jsonl").read_bytes())
    print(json.dumps({"status":"EVIDENCED","mapped_predicates":len(MAPPINGS),"passed_go_test_ids":len(proof["passed_go_test_ids"])}))
