"""Task1 adapter/collector checks; run explicitly with isolated Python, not pytest discovery."""
import importlib.util
import ast
import copy
import hashlib
import json
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest
from unittest.mock import patch
import zipfile

HERE = Path(__file__).resolve().parent
def load(name):
    spec = importlib.util.spec_from_file_location(name, HERE/(name+".py"))
    assert spec is not None and spec.loader is not None
    module = importlib.util.module_from_spec(spec); spec.loader.exec_module(module)
    return module

class CollectionTests(unittest.TestCase):
    def test_task3_rows_require_complete_executed_schema_predicates(self):
        matrix=load("matrix")
        rows=json.loads((HERE.parent/"testdata/coverage-matrix.json").read_bytes())["rows"]
        schema=[r for r in rows if r["python_file"].endswith("test_schema.py")]
        self.assertEqual(len(schema),29)
        self.assertEqual({r["status"] for r in schema},{"PORTED"})
        proof=matrix.task3_evidence()
        for r in schema:
            self.assertTrue(set(r["go_test_ids"]).issubset(proof["passed_go_test_ids"]))
            self.assertEqual(r["reason_code"],"CLOSED_V2_SCHEMA_PREDICATES_PASSED")
        self.assertEqual(proof["semantic_differential"],"BLOCKED_TASK_4_NOT_IMPLEMENTED")

    def test_task3_registry_shape_checks_do_not_complete_task4_semantics(self):
        matrix=load("matrix")
        with patch.object(matrix,"task4_evidence",return_value=None):
            rows=json.loads(matrix.generate(load("collect").collect()))["rows"]
        for name in ("test_external_receipt_binds_go_run_context", "test_ledger_known_cost_must_match_observed_requests"):
            row=next(r for r in rows if r["node_id"].endswith("::"+name))
            self.assertEqual(row["status"],"BLOCKED")
            self.assertEqual(row["reason_code"],"TASK_4_SEMANTIC_DIFFERENTIAL_PENDING")

    def test_task3_missing_assertion_cannot_complete_schema_rows(self):
        matrix=load("matrix")
        path=HERE.parent/"testdata/task-3-coverage.json"
        original=path.read_bytes()
        proof=json.loads(original)
        proof["passed_go_test_ids"].remove("internal/contract/TestSchemaClosure/test_provider")
        try:
            path.write_text(json.dumps(proof))
            with self.assertRaisesRegex(ValueError,"TASK3_ASSERTION_NOT_EXECUTED"):
                matrix.task3_evidence()
        finally: path.write_bytes(original)

    def test_task3_source_change_invalidates_evidence(self):
        matrix=load("matrix")
        proof=matrix.task3_evidence()
        for name in proof["source_sha256"]:
            with self.subTest(source=name):
                path=HERE.parent/name
                original=path.read_bytes()
                try:
                    path.write_bytes(original+b" ")
                    with self.assertRaisesRegex(ValueError,"TASK3_SOURCE_EVIDENCE_MISMATCH"):
                        matrix.task3_evidence()
                finally: path.write_bytes(original)

    def test_matrix_cli_ignores_matching_unchecked_hash_helper_cache(self):
        c = load("collect")
        root = Path(tempfile.mkdtemp(prefix="task-1-matrix-cache-",dir=c.PRIVATE))
        source = HERE/"collect.py"
        cache = Path(importlib.util.cache_from_source(str(source)))
        original = cache.read_bytes() if cache.exists() else None
        had_parent = cache.parent.exists()
        matrix_path = HERE.parent/"testdata/coverage-matrix.json"
        original_matrix = matrix_path.read_bytes()
        marker = root/"unchecked-helper-executed"
        poison = root/"collect.py"
        poison.write_text("from pathlib import Path; Path("+repr(str(marker))+").write_text('UNAUTHENTICATED_HELPER_CACHE_EXECUTED')\nraise RuntimeError('UNAUTHENTICATED_HELPER_CACHE_EXECUTED')\n")
        try:
            cache.parent.mkdir(exist_ok=True)
            subprocess.run([sys.executable,"-I","-S","-c",
                "import importlib.util, pathlib, py_compile, sys; py_compile.compile(sys.argv[1],cfile=sys.argv[2],doraise=True,invalidation_mode=py_compile.PycInvalidationMode.UNCHECKED_HASH); p=pathlib.Path(sys.argv[2]); raw=p.read_bytes(); p.write_bytes(raw[:8]+importlib.util.source_hash(pathlib.Path(sys.argv[3]).read_bytes())+raw[16:])",
                str(poison),str(cache),str(source)],env={"PATH":"/usr/bin:/bin"},check=True,capture_output=True)
            result = subprocess.run([sys.executable,"-I","-S",str(HERE/"matrix.py")],cwd=HERE.parent,env={"PATH":"/usr/bin:/bin"},capture_output=True,text=True)
            (root/"matrix-cli.log").write_text(result.stdout+result.stderr)
            self.assertFalse(marker.exists(),"matrix CLI executed unchecked helper cache before authentication")
            self.assertEqual(result.returncode,0,result.stdout+result.stderr)
            self.assertEqual(json.loads(result.stdout),{"rows":253,"status":"BLOCKED","semantic_assertions":4534})
            self.assertEqual(matrix_path.read_bytes(),original_matrix)
        finally:
            if original is None: cache.unlink(missing_ok=True)
            else: cache.write_bytes(original)
            if not had_parent: cache.parent.rmdir()
            matrix_path.write_bytes(original_matrix)

    def test_matrix_regeneration_and_helper_backed_schema_rows(self):
        c = load("collect").collect()
        matrix = load("matrix").generate(c)
        self.assertEqual(matrix,(HERE.parent/"testdata/coverage-matrix.json").read_bytes())
        rows = {r["node_id"].split("::")[1]:r for r in json.loads(matrix)["rows"] if r["python_file"].endswith("test_schema.py")}
        for name, dimensions in {
            "test_ledger":("ok('CUMULATIVE_LEDGER_V2', ledger())","doc['cumulative_go'] = 6","doc['go_known_count'] = 1","doc['attempts'] = 2","doc['pair_post_counts'] = [1]","bad('CUMULATIVE_LEDGER_V2', doc)"),
            "test_provider":("ok('PROVIDER_PROVENANCE_V2', provider())","doc['states'] = list(reversed(doc['states']))","doc['states'][0]['proof_refs'] = [H64, H64]","bad('PROVIDER_PROVENANCE_V2', doc)"),
            "test_go":("ok('GO_BOUNDARY_V2', go())","doc['requests'][0]['actual_post'] = 2","doc['requests'][0]['receipt_state'] = 'COMPLETE'","doc['requests'][0]['missing_flags'] = ['CORE_EPOCH']","doc['ttl_seconds'] = 3600","bad('GO_BOUNDARY_V2', doc)"),
            "test_report":("ok('HAI_VERIFIER_REPORT_V2', report())","report(result='REJECT', exit_code=2)","report(exit_code=1)","doc['checks'] = list(reversed(doc['checks']))","doc['error_codes'] = ['E_SCHEMA', 'E_SCHEMA']","bad('HAI_VERIFIER_REPORT_V2', doc)"),
        }.items():
            text = "\n".join(rows[name]["semantic_assertions"])
            for dimension in (*dimensions,"SV.validate(schema_id, doc)","with pytest.raises(HAIError) as ei:","assert ei.value.code == code"):
                self.assertIn(dimension,text,(name,dimension))

    def test_matrix_keeps_every_call_mutation_and_helper_predicate(self):
        c = load("collect")
        rows = json.loads((HERE.parent/"testdata/coverage-matrix.json").read_bytes())["rows"]
        trees = {}
        missing = []
        for row in rows:
            path = row["python_file"]
            if path not in trees:
                raw = subprocess.check_output(["/usr/bin/git","cat-file","blob",c.SHA+":"+path],cwd=c.ROOT,env={"PATH":"/usr/bin:/bin"})
                self.assertEqual(hashlib.sha256(raw).hexdigest(),row["python_file_sha256"])
                trees[path] = ast.parse(raw)
            tree = trees[path]
            fn = next(n for n in tree.body if isinstance(n,ast.FunctionDef) and n.name == row["node_id"].split("::")[1].split("[")[0])
            text = "\n".join(row["semantic_assertions"])
            for n in ast.walk(fn):
                if isinstance(n,(ast.Call,ast.Assign,ast.AnnAssign,ast.AugAssign,ast.Delete,ast.Assert,ast.For,ast.While)) and ast.unparse(n) not in text:
                    missing.append(row["node_id"]+": "+ast.unparse(n))
            for helper in (n for n in tree.body if isinstance(n,ast.FunctionDef) and n.name in {x.id for x in ast.walk(fn) if isinstance(x,ast.Name)}):
                if ast.unparse(helper) not in text:
                    missing.append(row["node_id"]+": helper "+helper.name)
        self.assertEqual(missing,[],"lost source predicates/setup: "+"; ".join(missing[:12]))

    def test_matrix_semantic_owners(self):
        rows = json.loads((HERE.parent/"testdata/coverage-matrix.json").read_bytes())["rows"]
        owners = {r["node_id"].split("::")[1]:"/".join(r["go_test_ids"][0].split("/")[:3]) for r in rows}
        expected = {
            "test_source_race_is_detected":"internal/seal/TestSealCustody",
            "test_wheel_lock_verifies_offline_and_rejects_substitution":"internal/buildproof/TestClosureCompleteness",
            "test_launch_timeout_is_fixed_code":"internal/launch/TestLaunchProtocol",
            "test_plan_environment_values_are_fixed":"internal/launch/TestLaunchEnvironment",
            "test_report_mutation_changes_hash_and_extra_key_rejected":"internal/verify/TestReportIdentity",
            "test_require_host_guarantees_fails_closed":"internal/launch/TestRuntimeGate",
            "test_operational_path_never_passes_even_with_observed_identity":"internal/launch/TestRuntimeGate",
            "test_runtime_closure_is_always_blocked_without_enforced_boundary":"internal/launch/TestRuntimeGate",
            "test_supplied_closure_string_cannot_open_runtime":"internal/launch/TestRuntimeGate",
            "test_verify_fd_accepts_only_fd":"cmd/haiv-verify/TestCLITransport",
            "test_oversize_fd_is_byte_equivalent_and_binds_entire_stream":"cmd/haiv-verify/TestCLITransport",
            "test_fd_and_bytes_identity_error_reports_are_equivalent":"cmd/haiv-verify/TestCLITransport",
            "test_verifier_never_accepts_path_like_input":"cmd/haiv-verify/TestCLITransport",
        }
        matrix = load("matrix")
        for name, owner in expected.items():
            with self.subTest(name=name):
                row = next(r for r in rows if r["node_id"].split("::")[1] == name)
                family = Path(row["python_file"]).stem.removeprefix("test_")
                self.assertEqual(matrix.owner(family,name),owner)
                self.assertEqual(owners[name],owner)

    def test_collection_ignores_ancestor_config(self):
        c = load("collect")
        parent = Path(tempfile.mkdtemp(prefix="task-1-fix-config-",dir=c.PRIVATE))
        (parent/"pytest.ini").write_text("[pytest]\npython_files = alien.py\nrequired_plugins = non_existent_review_plugin\n")
        snapshot, hashes = c.fresh_snapshot()
        nested = parent/snapshot.name
        snapshot.rename(nested)
        with patch.object(c,"fresh_snapshot",return_value=(nested,hashes)):
            self.assertEqual(c.collect()["total"],253)

    def test_real_collection(self):
        c = load("collect").collect()
        self.assertEqual(c["total"], 253)
        self.assertEqual(len(set(c["node_ids"])), 253)
        self.assertEqual(list(c["family_counts"].values()), [25,19,29,16,48,20,11,15,3,33,34])
    def test_matrix_is_bijective_and_only_evidenced_rows_complete(self):
        c = load("collect").collect()
        rows = json.loads((HERE.parent/"testdata/coverage-matrix.json").read_bytes())["rows"]
        self.assertEqual(len(rows),253)
        self.assertEqual({r["node_id"] for r in rows},set(c["node_ids"]))
        keys = {"python_sha","python_file","python_file_sha256","node_id","semantic_assertions","status","go_test_ids","differential_case_ids","replacement_proof_ids","reason_code"}
        for r in rows:
            self.assertEqual(set(r),keys)
            self.assertEqual(r["python_sha"],c["python_sha"])
            self.assertEqual(r["python_file_sha256"],c["file_hashes"][r["python_file"]])
            family = Path(r["python_file"]).stem.removeprefix("test_")
            mapping = load("matrix").task2_assertions(family,r["node_id"].split("::")[1])
            schema_mapping = load("matrix").task3_assertions(family,r["node_id"].split("::")[1])
            if mapping:
                self.assertEqual(r["status"],mapping[0])
                self.assertNotEqual(r["reason_code"],"GO_ASSERTION_NOT_IMPLEMENTED")
            elif schema_mapping:
                self.assertEqual(r["status"],"PORTED")
                self.assertEqual(r["go_test_ids"],schema_mapping)
                self.assertEqual(r["reason_code"],"CLOSED_V2_SCHEMA_PREDICATES_PASSED")
            elif r["node_id"].split("::")[1] in load("task4").MAPPINGS:
                self.assertEqual(r["status"],"PORTED")
                self.assertEqual(r["go_test_ids"],load("task4").MAPPINGS[r["node_id"].split("::")[1]])
                self.assertEqual(r["reason_code"],"COMPLETE_TASK4_SEMANTIC_PREDICATES_PASSED")
            elif r["node_id"].split("::")[1] in load("task4").BLOCKED_MAPPINGS:
                reason,ids=load("task4").BLOCKED_MAPPINGS[r["node_id"].split("::")[1]]
                self.assertEqual(r["status"],"BLOCKED")
                self.assertEqual(r["go_test_ids"],ids)
                self.assertEqual(r["reason_code"],reason)
            elif r["node_id"].split("::")[1] in load("task5").MAPPINGS:
                proof=load("task5").evidence()
                ids=proof["mapping"][r["node_id"].split("::")[1]]
                self.assertEqual(r["status"],"PORTED")
                self.assertEqual(r["go_test_ids"],ids)
                self.assertEqual(r["reason_code"],"COMPLETE_TASK5_V3_TRANSPORT_REPORT_PREDICATES_PASSED")
            elif r["node_id"].split("::")[1] in load("task6").MAPPINGS:
                self.assertEqual(r["status"],"PORTED")
                self.assertEqual(r["go_test_ids"],load("task6").MAPPINGS[r["node_id"].split("::")[1]])
                self.assertEqual(r["reason_code"],"COMPLETE_TASK6_CURRENT_DARWIN_PREDICATES_PASSED")
            elif r["node_id"].split("::")[1] in load("task6").REPLACEMENTS:
                self.assertEqual(r["status"],"NOT_APPLICABLE")
                self.assertEqual(r["replacement_proof_ids"],load("task6").REPLACEMENTS[r["node_id"].split("::")[1]])
            else:
                self.assertEqual(r["status"],"BLOCKED")
                self.assertEqual(r["reason_code"],"TASK_4_SEMANTIC_DIFFERENTIAL_PENDING" if load("matrix").task4_owner(r["go_test_ids"][0]) else "GO_ASSERTION_NOT_IMPLEMENTED")
            self.assertTrue(r["go_test_ids"])
            self.assertTrue(r["semantic_assertions"])
        run = next(r for r in rows if r["node_id"].endswith("::test_external_receipt_binds_go_run_context"))
        for field in ("run_id","audit_id","candidate","package_sha256","authorization_ref","case_id","recorded_at_utc"):
            self.assertTrue(any(field in a for a in run["semantic_assertions"]),field)

class AdapterTests(unittest.TestCase):
    def setUp(self): self.d = load("differential")
    def test_projection_receipt_cardinality_and_passed_event_binding(self):
        d=self.d;projection={"checks":{},"error_codes":[],"manifest_state":"VALID","manifest_sha256":"aa"*32,"input_digest":"bb"*32}
        rows=[{"Name":"case","ExpectedProjection":projection}]
        events=[{"Package":"hard-audit-v3-go/internal/verify","Action":"pass","Test":test} for test in ("TestDifferentialProjection","TestDifferentialProjection/case")]
        events.append({"Package":"hard-audit-v3-go/internal/verify","Action":"output","Test":"TestDifferentialProjection/case","Output":"GO_PROJECTION "+json.dumps({"name":"case","projection":projection})})
        encode=lambda e:b"\n".join(json.dumps(x).encode() for x in e)
        d.validate_go_comparison(rows,encode(events))
        wrong=copy.deepcopy(events);wrong[-1]["Output"]=wrong[-1]["Output"].replace('"VALID"','"INVALID"')
        for attack in (events[:-1],events+[events[-1]],events+[events[0]],wrong,[dict(e,Test="wrong") for e in events]):
            with self.assertRaises(ValueError):d.validate_go_comparison(rows,encode(attack))
    def test_real_compatibility_rows_are_blocked_not_library_pass(self):
        rows=json.loads((HERE.parent/"testdata/semantic-vectors.cj2").read_bytes())["rows"]
        identity=next(row for row in rows if row.get("CryptoCompatibility"))
        self.assertFalse(identity["ReferenceCryptoAccepted"])
        self.assertEqual(identity["CompatibilityStatus"],"BLOCKED_GO_ED25519_REFERENCE_COMPATIBILITY")
        self.assertEqual(identity["classification"],"KNOWN_PUBLIC_ENCODING_REJECTION_STDLIB_MISMATCH")
        transition=next(row for row in rows if row.get("CompatibilityStatus")=="BLOCKED_CALENDAR_BAND_TRANSITION_COMPATIBILITY")
        self.assertEqual(transition["ExpectedProjection"]["error_codes"],["E_TIME_PRECISION"])
    def test_closed_external_projection(self):
        binding = dict(receipt_sha256="aa"*32,provider="OPENCODE_GO",event="NO_FILE_CREDENTIAL_STORAGE",event_utc="2026-10-03T00:00:00Z",authenticator="AUTH_OWNER_INVENTORY_V2",read_scope="FILE_PROVENANCE_METADATA_ONLY",incident_sha256="bb"*32,process_ref=None)
        anchor = dict(ordinal=1,case="test",target="Go",record_sha256="aa"*32,original_signature_receipt_sha256="bb"*32,verification_receipt_sha256="cc"*32,time_utc="2026-10-03T00:00:00Z",candidate="dd"*20,package_sha256="cc"*32)
        e = {"provider_bindings":[dict(binding,proof_id="11"*16)],"legacy_anchors":[dict(anchor,result="PASS",scheme="LEGACY_HMAC_RECEIPT_ONLY")]}
        n = self.d.normalize(e)
        self.assertEqual(n.get("provider_bindings"),[binding])
        self.assertEqual(n.get("legacy_anchors"),[anchor])
        self.assertIn("proof_id",e["provider_bindings"][0])
        for key, value in (("result","FAIL"),("scheme","ED25519_PURE")):
            e["legacy_anchors"][0][key] = value
            with self.assertRaises(ValueError): self.d.normalize(e)
            e["legacy_anchors"][0][key] = anchor.get(key, "PASS" if key == "result" else "LEGACY_HMAC_RECEIPT_ONLY")
        for key in ("result","scheme"):
            value=e["legacy_anchors"][0].pop(key)
            with self.assertRaises(ValueError): self.d.normalize(e)
            e["legacy_anchors"][0][key]=value
    def test_legacy_consistency_and_no_operational_stripping(self):
        e = {"ledger_predecessor":{"ledger_sha256":"f2"*32,"phase_chain":["aa"*32]},"ledger_history_anchor":{"known_count":0,"known_nano":None},"ledger_phase_records":[{"record_sha256":"bb"*32}],"ledger_predecessor_sha256":"f3"*32}
        with self.assertRaises(ValueError): self.d.normalize(e)
        e["ledger_predecessor_sha256"] = "f2"*32
        e["ledger_phase_chain"] = ["aa"*32,"bb"*32]
        e["ledger_baseline_known_count"] = 1
        with self.assertRaises(ValueError): self.d.normalize(e)
        e["ledger_baseline_known_count"] = 0
        e["ledger_baseline_known_nano"] = 0
        self.assertNotIn("ledger_phase_chain",self.d.normalize(e))
        e["unexpected_authority"] = True
        with self.assertRaises(ValueError): self.d.normalize(e)
    def test_clock_projection_preserves_full_source(self):
        source = {"human_source_review_binding":"d1"*32,"proofs":[{"line_start":1,"line_end":2}]}
        e = dict(trusted_boundary_utc="2026-10-05T00:00:00Z",trusted_boundary_weekday=0,trusted_band="PEAK",source_clock_authority=source,trusted_source_clock_binding="d1"*32)
        self.assertEqual(self.d.normalize(e).get("clock_authority"),dict(boundary_utc=e["trusted_boundary_utc"],weekday=0,band="PEAK",source_clock=source))
        e["trusted_source_clock_binding"] = "e1"*32
        with self.assertRaises(ValueError): self.d.normalize(e)
    def test_projection_comparison_does_not_filter_errors(self):
        p = {"checks":{"SCHEMAS":"PASS"},"error_codes":[],"manifest_state":"VALID","manifest_sha256":"aa"*32,"input_digest":"bb"*32}
        self.assertTrue(self.d.compare_projection(p,p.copy()))
        for key, value in (("error_codes",["E_VERIFIER_IDENTITY"]),("checks",{"SCHEMAS":"REJECT"}),("input_digest","cc"*32),("manifest_state","INVALID")):
            with self.subTest(key=key): self.assertFalse(self.d.compare_projection(p,dict(p,**{key:value})))
        self.assertFalse(self.d.compare_projection(p,dict(p,extra=True)))
    def test_missing_engine_is_blocked(self):
        path=HERE.parent/"testdata/task-4-differential.json"
        original=path.read_bytes()
        try:
            path.unlink()
            self.assertEqual(self.d.engine_status(),{"status":"BLOCKED","code":"TASK_4_COMPARISON_NOT_EXECUTED"})
        finally: path.write_bytes(original)

    def test_actual_go_comparison_is_required(self):
        self.assertEqual(self.d.engine_status(),{"status":"PASS","scope":"GO_PYTHON_SEMANTIC_PROJECTION_ONLY"})
        proof=json.loads((HERE.parent/"testdata/task-4-differential.json").read_bytes())
        self.assertGreaterEqual(proof["projection_rows"],1345)
        self.assertEqual(proof["go_projection_comparison"],"EXECUTED_PASS")
        self.assertEqual(proof["discrepancies"],0)

class Task4EvidenceTests(unittest.TestCase):
    def test_pin_mapping_covers_present_wrong_and_missing(self):
        self.assertTrue(set(load("task4").ids("TestExternalAnchors", "missing_manifest_sha256 missing_input_sha256 wrong_manifest_sha256 wrong_input_sha256")).issubset(load("task4").MAPPINGS["test_pin_mismatch_rejects"]))
    def test_every_completed_predicate_has_executed_source_bound_assertions(self):
        task4=load("task4");proof=task4.evidence()
        self.assertIsNotNone(proof)
        for values in task4.MAPPINGS.values(): self.assertTrue(set(values).issubset(proof["passed_go_test_ids"]))
        rows=json.loads((HERE.parent/"testdata/coverage-matrix.json").read_bytes())["rows"]
        for row in rows:
            name=row["node_id"].split("::")[1]
            if name in task4.MAPPINGS:
                self.assertEqual(row["status"],"PORTED")
                self.assertEqual(row["go_test_ids"],task4.MAPPINGS[name])
            if name in task4.BLOCKED_MAPPINGS:
                reason,ids=task4.BLOCKED_MAPPINGS[name]
                self.assertEqual(row["status"],"BLOCKED")
                self.assertEqual(row["reason_code"],reason)
                self.assertTrue(set(ids).issubset(proof["passed_go_test_ids"]))
            if any(x in row["go_test_ids"][0] for x in ("internal/launch/","internal/seal/","internal/buildproof/","cmd/haiv-verify/","TestReportIdentity/")) and name not in load("task5").MAPPINGS and name not in load("task6").MAPPINGS and name not in load("task6").REPLACEMENTS:
                self.assertEqual(row["status"],"BLOCKED")

    def test_missing_assertion_is_not_completion(self):
        task4=load("task4");path=HERE.parent/"testdata/task-4-coverage.json";original=path.read_bytes();proof=json.loads(original)
        proof["passed_go_test_ids"].remove(task4.MAPPINGS["test_domain_prefix"][0])
        try:
            path.write_text(json.dumps(proof))
            with self.assertRaisesRegex(ValueError,"TASK4_ASSERTION_NOT_EXECUTED"): task4.evidence()
        finally: path.write_bytes(original)
    def test_typed_registry_adapter_preserves_authorities(self):
        import base64
        d=load("differential")
        row = json.loads((HERE.parent/"testdata/corpus.cj2").read_bytes())["cases"][2]
        r = json.loads(base64.b64decode(row["Registry"]))
        e = d.to_reference_extras(r)
        for key in ("signature_binding","provider_bindings","legacy_anchors","ledger_history_anchor","ledger_predecessor","ledger_phase_records","request_receipts"):
            self.assertEqual(e.get(key),r[key])
        self.assertEqual(e.get("source_clock_authority"),r["clock_authority"]["source_clock"])
        with self.assertRaises(ValueError): d.to_reference_extras(dict(r,extra=True))
        r["provider_bindings"][0]["proof_id"] = "11"*16
        with self.assertRaises(ValueError): d.to_reference_extras(r)

class OracleExecutionTests(unittest.TestCase):
    def exercise(self, attack):
        c = load("collect")
        pins_path = c.PRIVATE/"task-1-bootstrap.json"
        original = pins_path.read_bytes()
        pins = json.loads(original)
        root = Path(tempfile.mkdtemp(prefix="task-1-fix-oracle-",dir=c.PRIVATE))
        subprocess.run([pins["oracle_python"],"-I","-S","-m","venv","--without-pip",str(root/"venv")],env={"PATH":"/usr/bin:/bin"},check=True,capture_output=True)
        python = root/"venv/bin/python"
        site = root/"venv/lib/python3.14/site-packages"
        for wheel in c.provenance()["oracle"]["wheels"]:
            with zipfile.ZipFile(c.PRIVATE/"task-1-wheels"/wheel["name"]) as z:
                z.extractall(site)
        marker = root/"startup-executed"
        if attack == "wrong-site":
            (site/"pytest/__init__.py").write_text("raise RuntimeError('UNVERIFIED_WRONG_SITE_EXECUTED')\n")
            (site/"nacl/__init__.py").write_text("raise RuntimeError('UNVERIFIED_WRONG_SITE_EXECUTED')\n")
        elif attack == "startup":
            payload = "from pathlib import Path; Path("+repr(str(marker))+").write_text('UNLISTED_STARTUP_EXECUTED')\n"
            (site/"review.pth").write_text("import pathlib; pathlib.Path("+repr(str(marker))+").write_text('UNLISTED_PTH_EXECUTED')\n")
            (site/"sitecustomize.py").write_text(payload)
        def poison_cache(target):
            raw = target.read_bytes()
            target.write_bytes(b"raise RuntimeError('CACHE_SUBSTITUTION_EXECUTED')\n")
            subprocess.run([str(python),"-I","-S","-c","import py_compile,sys; py_compile.compile(sys.argv[1],doraise=True,invalidation_mode=py_compile.PycInvalidationMode.UNCHECKED_HASH)",str(target)],env={"PATH":"/usr/bin:/bin"},check=True,capture_output=True)
            target.write_bytes(raw)
        if attack == "cache": poison_cache(site/"nacl/__init__.py")
        # The wrong executable has the same pinned resolved bytes; configured site is independent.
        pins["oracle_python"] = str(python)
        if attack != "wrong-site": pins["oracle_site"] = str(site)
        pins_path.write_text(json.dumps(pins))
        try:
            for worker in ("collect","differential","contract"):
                with self.subTest(worker=worker,attack=attack):
                    snapshots = []
                    fresh = c.fresh_snapshot
                    def snapshot():
                        result = fresh()
                        snapshots.append(result[0])
                        if attack == "snapshot-cache": poison_cache(result[0]/"tests/hard-audit-v2/_fixtures.py")
                        return result
                    with patch.object(c,"fresh_snapshot",side_effect=snapshot):
                        if worker == "collect": self.assertEqual(c.collect()["total"],253)
                        elif worker == "differential":
                            d = load("differential")
                            with patch.object(d,"collector",return_value=c):
                                self.assertEqual(d.reference_cases(),(HERE.parent/"testdata/corpus.cj2").read_bytes())
                        else:
                            d = load("contract")
                            with patch.object(d,"collector",return_value=c):
                                self.assertEqual(d.reference_vectors(),(HERE.parent/"testdata/contract-vectors.cj2").read_bytes())
                    self.assertFalse(marker.exists(),"unlisted startup code executed")
                    evidence = json.loads((snapshots[0]/"oracle-loaded.json").read_bytes())
                    self.assertEqual(evidence["site"],pins["oracle_site"])
                    self.assertEqual(evidence["scope"],"TEST_ONLY_NOT_PAID_CPYTHON_CLOSURE")
                    wheel_files = c.oracle_inputs()[2]
                    source_files = {snapshots[0]/r["path"]:r["sha256"] for r in c.provenance()["source_files"]}
                    approved = wheel_files.copy()
                    approved.update(source_files)
                    natives = set()
                    for row in evidence["loaded_inputs"]:
                        self.assertNotIn("__pycache__",row["file"])
                        self.assertEqual(row["sha256"],approved[Path(row["file"])])
                        if row["input_kind"] == "WHEEL_NATIVE": natives.add(row["module"])
                    self.assertIn("nacl._sodium",natives)
                    self.assertIn("_cffi_backend",natives)
        finally:
            pins_path.write_bytes(original)

    def test_actual_wrong_site_cannot_supply_imports(self): self.exercise("wrong-site")
    def test_actual_unlisted_startup_and_pth_do_not_execute(self): self.exercise("startup")
    def test_actual_cache_substitution_cannot_supply_code(self): self.exercise("cache")
    def test_actual_snapshot_cache_substitution_cannot_supply_code(self): self.exercise("snapshot-cache")

class DispatcherTests(unittest.TestCase):
    def invoke(self,*args):
        return subprocess.run([str(HERE.parent/"ci/check.sh"),*args],cwd=HERE.parent,env={"PATH":"/usr/bin:/bin","GOTOOLCHAIN":"auto","GOFLAGS":"-unknown-flag"},capture_output=True,text=True)
    def test_differential_executes_go_engine_and_compares_whole_corpus(self):
        r = self.invoke("differential")
        self.assertEqual(r.returncode,0,r.stdout+r.stderr)
        lines=[json.loads(line) for line in r.stdout.splitlines()]
        state=lines[-1]
        self.assertEqual(state["reference_case_count"],5)
        self.assertEqual(state["go_projection_comparison"],"EXECUTED_PASS")
        self.assertEqual(state["discrepancies"],0)
        actual=[json.loads(event["Output"].removeprefix("GO_PROJECTION ")) for event in lines if event.get("Output","").startswith("GO_PROJECTION ")]
        rows=json.loads((HERE.parent/"testdata/semantic-vectors.cj2").read_bytes())["rows"]
        self.assertEqual(len(actual),len(rows))
        self.assertEqual({row["name"] for row in actual},{row["Name"] for row in rows})
        self.assertEqual({row["name"]:row["projection"] for row in actual},{row["Name"]:row["ExpectedProjection"] for row in rows})
    def test_receipt_producer_rejects_actual_absent_skipped_suppressed_comparisons(self):
        source=HERE.parent/"internal/verify/differential_test.go"
        proof=HERE.parent/"testdata/task-4-differential.json"
        original=source.read_bytes(); receipt=proof.read_bytes()
        variants={
            "absent":original.replace(b"func TestDifferentialProjection(",b"func TestUnselectedProjection("),
            "skipped":original.replace(b"func TestDifferentialProjection(t *testing.T) {",b"func TestDifferentialProjection(t *testing.T) { t.SkipNow()"),
            "suppressed":original.replace(b'fmt.Println("GO_PROJECTION " + string(proof))',b'_ = proof'),
        }
        try:
            for name, raw in variants.items():
                with self.subTest(attack=name):
                    source.write_bytes(raw)
                    result=self.invoke("differential")
                    self.assertEqual(result.returncode,2,result.stdout[-1000:]+result.stderr)
                    self.assertFalse(proof.exists(),"stale or fabricated PASS receipt")
        finally:
            source.write_bytes(original); proof.write_bytes(receipt)
    def test_rejects_arbitrary_packages_flags_and_shell(self):
        for args in (("unit","../../..."),("unit","./...","-run",".*"),("vet",";touch"),("runtime","windows-amd64"),("build","-o","foreign"),("collect","foreign")):
            with self.subTest(args=args):
                self.assertEqual(self.invoke(*args).returncode,2)
    def test_targeted_unit_does_not_pass_without_assertions(self):
        r = self.invoke("unit","./internal/testfixture","-run","^TestCJ2$")
        self.assertEqual(r.returncode,2)
        self.assertEqual(json.loads(r.stdout),{"status":"BLOCKED","code":"GO_ASSERTION_NOT_EXECUTED"})
    def test_unit_constructs_fresh_go_environment(self):
        r = self.invoke("unit","./internal/testfixture","-run","^TestFixtureIdentities$")
        self.assertEqual(r.returncode,0,r.stdout+r.stderr)
        self.assertIn("--- PASS: TestFixtureIdentities",r.stdout)
        self.assertNotIn("unknown-flag",r.stdout+r.stderr)

if __name__ == "__main__": unittest.main()
