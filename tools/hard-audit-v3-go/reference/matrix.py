"""Deterministic inventory from the fixed collected Git blobs.

All calls (including ok/bad), assignments/deletions, rejection contexts and loop
dimensions are retained, not just literal-valued assignments. Reachable local
test helpers and module-level dimension definitions are source-bound too.
No production behavior is executed. Task2/3 completion rows require source-bound
executed Go assertion evidence; all other rows retain their owning blockers.
"""
import ast
import hashlib
import importlib.util
import json
from pathlib import Path
import subprocess
import types

HERE = Path(__file__).resolve().parent

def collector():
    spec = importlib.util.spec_from_file_location("collect",HERE/"collect.py")
    assert spec is not None and spec.loader is not None
    c = importlib.util.module_from_spec(spec)
    # Trusted tracked worker bootstrap too must bypass an unmeasured helper cache.
    exec(compile((HERE/"collect.py").read_bytes(),str(HERE/"collect.py"),"exec"),c.__dict__)
    return c

def semantic_assertions(tree, fn):
    symbols = {}
    for n in tree.body:
        if isinstance(n,ast.FunctionDef): symbols[n.name] = n
        elif isinstance(n,(ast.Assign,ast.AnnAssign)):
            targets = n.targets if isinstance(n,ast.Assign) else [n.target]
            for target in targets:
                for name in ast.walk(target):
                    if isinstance(name,ast.Name): symbols[name.id] = n
    assertions, visited = [], set()
    def record(n, kind):
        assertions.append(kind+"@"+str(n.lineno)+": "+ast.unparse(n))
    def visit(block):
        for n in ast.walk(block):
            if isinstance(n,ast.Assert): record(n,"ASSERT")
            elif isinstance(n,(ast.For,ast.While)): record(n,"LOOP_DIMENSIONS")
            elif isinstance(n,ast.With) and any("raises" in ast.unparse(i.context_expr) for i in n.items): record(n,"REJECTION")
            elif isinstance(n,(ast.Assign,ast.AnnAssign,ast.AugAssign,ast.Delete)): record(n,"SETUP_OR_MUTATION")
            elif isinstance(n,ast.Call): record(n,"CALL_PREDICATE_OR_SETUP")
        for name in sorted({n.id for n in ast.walk(block) if isinstance(n,ast.Name)}):
            dependency = symbols.get(name)
            if dependency is None or dependency is fn or name in visited: continue
            visited.add(name)
            record(dependency,"HELPER_DEFINITION" if isinstance(dependency,ast.FunctionDef) else "SOURCE_DIMENSIONS")
            visit(dependency)
    visit(fn)
    return list(dict.fromkeys(assertions))

def owner(family, name):
    # Schema lexical tests remain schema tests, even if the document is a ledger/report.
    defaults = {"cj2":"contract/TestCJ2", "wire":"contract/TestWire", "schema":"contract/TestSchemaClosure", "crypto":"verify/TestEd25519Compatibility", "seal":"seal/TestSealCustody"}
    if family in defaults:
        result = defaults[family]
        if family == "seal" and any(s in name for s in ("seal_members", "run_seal", "manifest_last")): result = "seal/TestSealPublication"
    elif family == "property": result = "contract/TestCJ2"
    elif family == "provider":
        if any(s in name for s in ("environment", "injected_real_key")): result = "launch/TestLaunchEnvironment"
        elif any(s in name for s in ("build_plan", "plan_argv", "launch_", "child_", "old_tree_receipt", "failed_child", "skeleton_status")): result = "launch/TestLaunchProtocol"
        elif "symlinked_private_dir" in name: result = "launch/TestLaunchCustody"
        elif "host_guarantees" in name: result = "launch/TestRuntimeGate"
        else: result = "verify/TestProviderAuthority"
    elif family == "negative":
        if "source_race" in name: result = "seal/TestSealCustody"
        elif "report_mutation" in name: result = "verify/TestReportIdentity"
        elif "time_contradiction" in name: result = "verify/TestClockBoundary"
        elif "path_like" in name: return "cmd/haiv-verify/TestCLITransport"
        elif any(s in name for s in ("ledger", "schema", "request_usage")): result = "contract/TestSchemaClosure"
        elif "duplicate_json" in name: result = "contract/TestCJ2"
        else: result = "contract/TestWire"
    elif family == "isolation":
        if any(s in name for s in ("seal", "interposition")): result = "seal/TestSealCustody"
        elif "bundle_and_report" in name: result = "verify/TestReportIdentity"
        else: result = "buildproof/TestClosureCompleteness"
    elif family == "final_residuals":
        if any(s in name for s in ("closure", "pin_registry", "source_group")): result = "buildproof/TestClosureCompleteness"
        elif "run_seal" in name or "cleanup" in name: result = "seal/TestSealPublication"
        elif any(s in name for s in ("held_root", "descriptor", "instrument")): result = "seal/TestSealCustody"
        elif any(s in name for s in ("ledger", "baseline", "history")): result = "verify/TestLedgerContinuity"
        elif "replacement" in name: result = "verify/TestProviderAuthority"
        else: result = "verify/TestExternalAnchors"
    elif family == "verifier":
        if any(s in name for s in ("runtime_closure", "supplied_closure", "operational_path")): result = "launch/TestRuntimeGate"
        elif any(s in name for s in ("verify_fd", "oversize_fd", "fd_and_bytes")): return "cmd/haiv-verify/TestCLITransport"
        elif any(s in name for s in ("report", "observed_identity", "crash_yields")): result = "verify/TestReportIdentity"
        elif "ledger" in name: result = "verify/TestLedgerContinuity"
        elif any(s in name for s in ("boundary_untrusted", "weekday", "source_clock", "band_", "null_source_receipt", "admission", "dispatch", "completion", "interval_state")): result = "verify/TestClockBoundary"
        elif "provider" in name: result = "verify/TestProviderAuthority"
        elif "full_" in name or "malformed_role" in name or "profile_downgrade" in name: result = "verify/TestFullProfiles"
        else: result = "verify/TestExternalAnchors"
    else: raise ValueError("UNKNOWN_COVERAGE_FAMILY")
    return "internal/"+result

def task2_assertions(family, name):
    # Every listed ID is an actually executed assertion, never a planned test
    # name. The fixed evidence below binds these to the exact source snapshot.
    cj2 = {
        "test_encodes_scalars_canonically":"null true false zero integer maxuint",
        "test_sorts_object_keys_ascii":"key_order",
        "test_no_whitespace_and_fixed_array_order":"array_order mixed_array",
        "test_slash_is_not_escaped":"slash slash_object",
        "test_minimal_escaping":"minimal_escaping unicode",
        "test_rejects_out_of_range_int":"exact_bounds overflow",
        "test_rejects_negative_and_float":"negative nan infinity exact_bounds",
        "test_rejects_non_string_keys_and_unknown_types":"typed_owned exact_bounds",
        "test_rejects_depth_over_bound":"exact_bounds",
        "test_rejects_oversize_string":"exact_bounds string_bound",
        "test_round_trip_valid":"null true false zero maxuint slash_newline nested",
        "test_rejects_duplicate_keys_before_canonicalization":"duplicate escaped_duplicate",
        "test_rejects_object_order_not_sorted":"unordered",
        "test_rejects_whitespace":"space_value space_key space_array lf tab",
        "test_rejects_trailing_bytes_and_lf":"two_values extra null_lf array_lf",
        "test_rejects_bom":"bom",
        "test_bool_is_valid_json_but_not_an_integer":"typed_owned true false",
        "test_rejects_canonical_int_violations":"negative plus leading_zero float exponent nan infinity hex",
        "test_rejects_overflowing_int":"overflow",
        "test_rejects_input_over_bound_before_parse":"input_bound exact_bounds",
        "test_rejects_depth_over_bound_in_input":"depth_container",
        "test_reencoding_equality_required":"escape_ascii escape_slash escape_unicode",
        "test_invalid_utf8_rejected":"utf8",
        "test_loads_requires_bytes":"typed_owned exact_bounds",
        "test_lone_surrogate_rejected":"high_surrogate low_surrogate",
    }
    wire = {
        "test_base64_canonical_round_trip":"base64",
        "test_base64_rejects_noncanonical":"base64",
        "test_base64_rejects_non_ascii_and_over_body":"base64",
        "test_build_and_parse_round_trip":"synthetic incident go1 go2 go3 manifest_partial",
        "test_members_sorted_unique":"member_duplicate member_unsorted order_and_ownership",
        "test_member_set_must_equal_manifest_exactly":"member_missing member_not_manifest manifest_closed",
        "test_member_decoded_must_be_closed_cj2":"member_payload_noncanonical member_payload_lf",
        "test_member_decoded_over_bound_rejected":"large_wire encode_rejects",
        "test_count_and_total_bounds":"member_none count_bound allocation_bounds large_wire",
        "test_exact_keys_rejected_on_member_and_envelope":"member_extra envelope_extra envelope_missing manifest_closed",
        "test_format_and_version_fixed":"format version bool_version",
        "test_manifest_sha256_is_sha256_of_cj2_manifest":"manifest_hash_primitive synthetic incident go1 go2 go3",
        "test_root_digest_domain_separated_from_manifest":"synthetic incident go1 go2 go3",
        "test_cyclic_digest_fields_forbidden":"manifest_manifest_sha256 manifest_input_sha256 manifest_root_sha256",
        "test_wire_over_bound_rejected":"allocation_bounds full_rejected_domain",
        "test_parse_requires_canonical_bytes":"canonical_wire",
        "test_validate_bindings_rejects_arbitrary_manifest_bytes":"member_sha member_size manifest_partial synthetic",
        "test_large_wire_parses_beyond_standalone_document_bound":"large_wire",
        "test_base64_body_bound_allows_wire_max_member":"base64 large_wire encode_rejects",
    }
    properties = {
        "test_random_canonical_round_trip":"generated_roundtrip_1000",
        "test_byte_mutations_are_never_silently_reparsed_to_a_different_value":"byte_mutations",
        "test_random_valid_ints_never_exceed_bound":"generated_uints_500",
    }
    static = {
        "test_rejects_negative_and_float":"UNSIGNED_VALUE_CONSTRUCTORS_EXCLUDE_NEGATIVE_FLOAT_NAN_INFINITY; byte forms and invalid Values reject",
        "test_rejects_non_string_keys_and_unknown_types":"MAP_STRING_VALUE_API_EXCLUDES_NONSTRING_KEYS_AND_UNKNOWN_TYPES; invalid zero Value rejects",
        "test_loads_requires_bytes":"BYTE_SLICE_API_EXCLUDES_STRING_INPUT; invalid canonical bytes and owned values tested",
    }
    partial = {
        "test_build_and_parse_round_trip":"PARTIAL_MANIFEST_AND_MIXED_PROFILE_HELPER",
        "test_members_sorted_unique":"PARTIAL_MANIFEST_AND_NONROLE_NAMES",
        "test_member_set_must_equal_manifest_exactly":"PARTIAL_MANIFEST_AND_NONROLE_NAMES",
        "test_member_decoded_must_be_closed_cj2":"PARTIAL_MANIFEST_AND_NONROLE_NAME",
        "test_member_decoded_over_bound_rejected":"PARTIAL_MANIFEST_AND_NONROLE_NAME",
        "test_count_and_total_bounds":"PARTIAL_MANIFEST_HELPER_EMPTY_MEMBER_SET",
        "test_exact_keys_rejected_on_member_and_envelope":"PARTIAL_MANIFEST_AND_NONROLE_NAME",
        "test_format_and_version_fixed":"PARTIAL_MANIFEST_AND_NONROLE_NAME",
        "test_cyclic_digest_fields_forbidden":"PARTIAL_MANIFEST_AND_NONROLE_NAME",
        "test_wire_over_bound_rejected":"PARTIAL_MANIFEST_CUSTOM_TEN_BYTE_LIMIT_NOT_OPERATIONAL_API",
        "test_parse_requires_canonical_bytes":"PARTIAL_MANIFEST_AND_NONROLE_NAME",
        "test_validate_bindings_rejects_arbitrary_manifest_bytes":"ARBITRARY_PARTIAL_MANIFEST_MATCHING_HASH_IS_NOT_OPERATIONAL_ACCEPTANCE",
        "test_large_wire_parses_beyond_standalone_document_bound":"PARTIAL_MANIFEST_NONROLE_M0_TO_M7_REPLACED_BY_EXACT_GO_BOUNDARY_ROLES",
    }
    if family == "cj2" and name in cj2:
        return ("NOT_APPLICABLE" if name in static else "PORTED", "TestCJ2", cj2[name], static.get(name,"CJ2_PREDICATES_PASSED"))
    if family == "wire" and name in wire:
        return ("NOT_APPLICABLE" if name in partial else "PORTED", "TestWire", wire[name], partial.get(name,"WIRE_PREDICATES_PASSED"))
    if family == "property" and name in properties:
        return ("PORTED","TestCJ2Properties",properties[name],"BOUNDED_DETERMINISTIC_GENERATION_AND_EXHAUSTIVE_BYTE_MUTATIONS")
    if family == "negative" and name == "test_duplicate_json_keys_rejected_before_parse":return ("PORTED","TestCJ2","duplicate","CJ2_PREDICATES_PASSED")
    if family == "negative" and name == "test_bundle_level_noncanonical_and_dup_are_rejected":return ("PORTED","TestWire","canonical_wire","WIRE_PREDICATES_PASSED")
    return None

def task2_evidence():
    p = HERE.parent/"testdata/task-2-coverage.json"
    if not p.exists(): return None
    proof = json.loads(p.read_bytes())
    if proof["schema_id"] != "TASK_2_EXECUTED_ASSERTION_EVIDENCE" or proof["scope"] != "TEST_ONLY_NOT_OPERATIONAL":raise ValueError("TASK2_EVIDENCE_IDENTITY")
    expected_paths = {"internal/contract/"+name for name in ("code.go","cj2.go","wire.go","cj2_test.go","wire_test.go","fuzz_test.go")}
    expected_paths.update("internal/testfixture/"+name for name in ("fixtures.go","fixtures_data.go","fixtures_test.go"))
    expected_paths.update(("testdata/corpus.cj2","testdata/contract-vectors.cj2","reference/contract.py"))
    if set(proof["source_sha256"]) != expected_paths or proof["differential_rows"] != 85 or proof["differential_discrepancies"] != 0:raise ValueError("TASK2_EVIDENCE_INCOMPLETE")
    if proof["compile_negative"]["status"] != "EXPECTED_REJECT" or proof["compile_negative"]["rejected_expressions"] != 6:raise ValueError("TASK2_STATIC_PREDICATE_MISSING")
    for path,digest in proof["source_sha256"].items():
        if hashlib.sha256((HERE.parent/path).read_bytes()).hexdigest()!=digest:raise ValueError("TASK2_SOURCE_EVIDENCE_MISMATCH")
    return proof

SCHEMA_NODES = tuple("test_"+s for s in (
    "int_rejects_bool", "int_range", "string_ascii_byte_bound", "regex_and_enum",
    "null_and_nullable", "utc_calendar_and_leap_second", "auth_exact_reference",
    "version_and_cost_and_reqid", "b64_fixed_canonical", "manifest_valid_all_profiles",
    "manifest_unknown_and_free_text_rejected", "manifest_cross_field", "identity",
    "history", "sourceclock", "incident_containment_consistency", "ledger",
    "signatures", "provider", "go", "report", "human_receipt",
    "incident_uses_full_four_provider_states_only", "report_uses_explicit_v2_field_names",
    "human_receipt_findings_are_integer_counts", "cost_and_quota_observed_flags_must_be_exact_bool",
    "ledger_has_run_fields", "unknown_schema_id", "no_free_text_anywhere"))
SCHEMA_NEGATIVES = tuple("test_"+s for s in (
    "ledger_predecessor_is_mandatory", "bool_as_integer_rejected_in_schema",
    "ledger_discontinuity_rejected", "ledger_zero_attempt_sum_is_unconditional",
    "request_usage_cost_quota_contradictions"))

def task3_assertions(family, name):
    if family == "schema" and name in SCHEMA_NODES or family == "negative" and name in SCHEMA_NEGATIVES:
        ids=["internal/contract/TestSchemaClosure/"+name]
        # These Python values are not members of Go's typed Value API. Preserve
        # their byte-level negative predicates, not compiler errors as test IDs.
        if name == "test_int_range": ids += ["internal/contract/TestCJ2/negative", "internal/contract/TestCJ2/float"]
        return ids
    return None

def task4_owner(test_id):
    return any(test_id.startswith("internal/verify/"+name+"/") for name in (
        "TestFullProfiles", "TestExternalAnchors", "TestLedgerContinuity",
        "TestProviderAuthority", "TestClockBoundary", "TestEd25519Compatibility"))

def task3_evidence():
    p=HERE.parent/"testdata/task-3-coverage.json"
    if not p.exists(): return None
    proof=json.loads(p.read_bytes())
    if proof["schema_id"]!="TASK_3_EXECUTED_ASSERTION_EVIDENCE" or proof["scope"]!="TEST_ONLY_NOT_OPERATIONAL": raise ValueError("TASK3_EVIDENCE_IDENTITY")
    expected={"internal/contract/schema.go","internal/contract/schema_test.go","internal/verify/types.go","internal/verify/registry.go","internal/verify/registry_test.go","internal/contract/code.go","internal/contract/cj2.go","internal/contract/wire.go","internal/testfixture/fixtures.go","internal/testfixture/fixtures_data.go","testdata/corpus.cj2"}
    if set(proof["source_sha256"])!=expected or proof["v2_schema_count"]!=19 or proof["reference_schema_nodes"]!=29 or proof["semantic_differential"]!="BLOCKED_TASK_4_NOT_IMPLEMENTED": raise ValueError("TASK3_EVIDENCE_INCOMPLETE")
    required={"internal/contract/TestSchemaClosure/"+name for name in (*SCHEMA_NODES,*SCHEMA_NEGATIVES)}
    required.update(("internal/verify/TestRegistryTrust/owned_nested","internal/verify/TestRegistryTrust/identity_dimensions_preserve_snapshot","internal/verify/TestRegistryTrust/authority_mutations","internal/verify/TestRegistryTrust/transport_shape","internal/verify/TestRegistryTrust/v3_shapes"))
    if not required.issubset(proof["passed_go_test_ids"]): raise ValueError("TASK3_ASSERTION_NOT_EXECUTED")
    for path,digest in proof["source_sha256"].items():
        if hashlib.sha256((HERE.parent/path).read_bytes()).hexdigest()!=digest: raise ValueError("TASK3_SOURCE_EVIDENCE_MISMATCH")
    return proof

def task4_module():
    source=HERE/"task4.py";module=types.ModuleType("task4");module.__file__=str(source)
    exec(compile(source.read_bytes(),str(source),"exec"),module.__dict__)
    return module

def task4_evidence(): return task4_module().evidence()

def task5_evidence():
    source=HERE/"task5.py";module=types.ModuleType("task5");module.__file__=str(source)
    exec(compile(source.read_bytes(),str(source),"exec"),module.__dict__)
    return module.evidence()

def task6_evidence():
    source=HERE/"task6.py";module=types.ModuleType("task6");module.__file__=str(source)
    exec(compile(source.read_bytes(),str(source),"exec"),module.__dict__)
    return module.evidence()

def generate(collection):
    c = collector()
    pins = {r["path"]:r["sha256"] for r in c.provenance()["source_files"]}
    if collection["python_sha"] != c.SHA or collection["file_hashes"] != pins:
        raise ValueError("MATRIX_SOURCE_PIN_MISMATCH")
    trees, rows = {}, []
    evidence = task2_evidence()
    schema_evidence = task3_evidence()
    semantic_evidence = task4_evidence()
    transport_evidence = task5_evidence()
    seal_evidence = task6_evidence()
    for node in collection["node_ids"]:
        path, name = node.split("::",1)
        if path not in pins: raise ValueError("UNLISTED_MATRIX_SOURCE")
        if path not in trees:
            raw = subprocess.check_output(["/usr/bin/git","cat-file","blob",c.SHA+":"+path],cwd=c.ROOT,env={"PATH":"/usr/bin:/bin"})
            if hashlib.sha256(raw).hexdigest() != pins[path]: raise ValueError("MATRIX_BLOB_MISMATCH")
            trees[path] = ast.parse(raw)
        fn = next(n for n in trees[path].body if isinstance(n,ast.FunctionDef) and n.name == name.split("[",1)[0])
        family = Path(path).stem.removeprefix("test_")
        cases = ["synthetic"] if family in ("cj2","wire","negative","seal","isolation","property") else ["incident","go1","go2","go3"]
        row = dict(python_sha=c.SHA,python_file=path,python_file_sha256=pins[path],node_id=node,semantic_assertions=semantic_assertions(trees[path],fn),status="BLOCKED",go_test_ids=[owner(family,name)+"/"+name],differential_case_ids=cases,replacement_proof_ids=[],reason_code="GO_ASSERTION_NOT_IMPLEMENTED")
        mapping = task2_assertions(family,name)
        if mapping and evidence:
            status,test,dimensions,reason = mapping
            ids = ["internal/contract/"+test+"/"+d for d in dimensions.split()]
            if not set(ids).issubset(evidence["passed_go_test_ids"]):raise ValueError("TASK2_ASSERTION_NOT_EXECUTED")
            row.update(status=status,go_test_ids=ids,differential_case_ids=["task2-contract-85-vectors"],replacement_proof_ids=ids.copy() if status=="NOT_APPLICABLE" else [],reason_code=reason)
            if status=="NOT_APPLICABLE" and family=="cj2":row["replacement_proof_ids"].append(evidence["compile_negative"]["proof_id"])
        schema_ids=task3_assertions(family,name)
        if schema_ids and schema_evidence:
            if not set(schema_ids).issubset(schema_evidence["passed_go_test_ids"]): raise ValueError("TASK3_ASSERTION_NOT_EXECUTED")
            row.update(status="PORTED",go_test_ids=schema_ids,differential_case_ids=["task3-closed-schema-predicates"],reason_code="CLOSED_V2_SCHEMA_PREDICATES_PASSED")
        elif row["status"]=="BLOCKED" and schema_evidence and task4_owner(row["go_test_ids"][0]):
            row["reason_code"]="TASK_4_SEMANTIC_DIFFERENTIAL_PENDING"
        if semantic_evidence and name in semantic_evidence["mapping"]:
            ids=semantic_evidence["mapping"][name]
            if not set(ids).issubset(semantic_evidence["passed_go_test_ids"]): raise ValueError("TASK4_ASSERTION_NOT_EXECUTED")
            row.update(status="PORTED",go_test_ids=ids,differential_case_ids=["task4-full-semantic-projection-corpus"],reason_code="COMPLETE_TASK4_SEMANTIC_PREDICATES_PASSED")
        if semantic_evidence and name in semantic_evidence["blocked_mapping"]:
            reason,ids=semantic_evidence["blocked_mapping"][name]
            if not set(ids).issubset(semantic_evidence["passed_go_test_ids"]): raise ValueError("TASK4_BLOCKED_PROOF_NOT_EXECUTED")
            row.update(status="BLOCKED",go_test_ids=ids,differential_case_ids=["task4-full-semantic-projection-corpus"],reason_code=reason)
        if transport_evidence and name in transport_evidence["mapping"]:
            ids=transport_evidence["mapping"][name]
            row.update(status="PORTED",go_test_ids=ids,differential_case_ids=["task5-compiled-cgo0-transport-and-closed-v3-report"],reason_code="COMPLETE_TASK5_V3_TRANSPORT_REPORT_PREDICATES_PASSED")
        if seal_evidence and name in seal_evidence["mapping"]:
            ids=seal_evidence["mapping"][name]
            row.update(status="PORTED",go_test_ids=ids,differential_case_ids=["task6-current-darwin-sealed-five-profiles"],reason_code="COMPLETE_TASK6_CURRENT_DARWIN_PREDICATES_PASSED")
        if seal_evidence and name in seal_evidence["replacements"]:
            ids=seal_evidence["replacements"][name]
            row.update(status="NOT_APPLICABLE",go_test_ids=ids,replacement_proof_ids=ids.copy(),differential_case_ids=["task6-current-darwin-fd-custody-replacements"],reason_code="PYTHON_GENERAL_PHASEGUARD_MECHANICS_REPLACED_BY_CLOSED_GO_FD_CUSTODY_NOT_OS_SANDBOX")
        rows.append(row)
    counts = {f:sum(Path(r["python_file"]).stem == "test_"+f for r in rows) for f in c.FAMILIES}
    if len(rows) != 253 or len({r["node_id"] for r in rows}) != 253 or counts != c.FAMILIES:
        raise ValueError("MATRIX_NODE_BIJECTION_MISMATCH")
    return (json.dumps({"schema_id":"PYTHON_TO_GO_COVERAGE_MATRIX","rows":rows},indent=2)+"\n").encode()

if __name__ == "__main__":
    c = collector()
    raw = generate(c.collect())
    (HERE.parent/"testdata/coverage-matrix.json").write_bytes(raw)
    rows = json.loads(raw)["rows"]
    print(json.dumps({"rows":len(rows),"status":"BLOCKED","semantic_assertions":sum(len(r["semantic_assertions"]) for r in rows)}))
