"""Test-only V2->V3 fixture projection, NOT operational Registry normalization.

Future Go adapter contract: each Case supplies four exact byte strings. Task4
compares Project(VerifyBundle(Bundle, NewRegistry(Registry, pin, Observation)))
against ExpectedProjection, in addition to independent Go expected predicates.
Never compare Python verify_bytes or filter semantic errors by their names.
"""
import base64
import copy
from dataclasses import asdict
import hashlib
import importlib.util
import json
from pathlib import Path
import subprocess
import sys

HERE = Path(__file__).resolve().parent
PROVIDER_KEYS = ("receipt_sha256","provider","event","event_utc","authenticator","read_scope","incident_sha256","process_ref")
LEGACY_KEYS = ("ordinal","case","target","record_sha256","original_signature_receipt_sha256","verification_receipt_sha256","time_utc","candidate","package_sha256")
TYPED_KEYS = ("signature_binding","provider_bindings","replacement_authority","incident_utc","incident_sha256","legacy_anchors","incident_approval","request_receipts","ledger_history_anchor","ledger_predecessor","ledger_phase_records","ledger_nine_index_sha256")
CLOCK_KEYS = ("trusted_boundary_utc","trusted_boundary_weekday","trusted_band","source_clock_authority","trusted_source_clock_binding")
LOOSE_KEYS = ("ledger_predecessor_sha256","ledger_phase_chain","ledger_baseline_known_count","ledger_baseline_known_nano")
PROJECTION_KEYS = {"checks","error_codes","manifest_state","manifest_sha256","input_digest"}
REGISTRY_KEYS = {"schema_id","expected_build","manifest_sha256","input_sha256","signer_provenance","clock_authority",*TYPED_KEYS}

def to_reference_extras(registry):
    # Accept the already projected *test fixture* only. Unlike normalize(),
    # this direction must never strip a V2 helper extra from V3 input.
    if set(registry) != REGISTRY_KEYS or registry["schema_id"] != "HAI_GO_REGISTRY_V3":
        raise ValueError("CLOSED_REFERENCE_REGISTRY_REQUIRED")
    for field,keys in (("provider_bindings",PROVIDER_KEYS),("legacy_anchors",LEGACY_KEYS)):
        if any(set(row) != set(keys) for row in registry[field]):
            raise ValueError("CLOSED_REFERENCE_AUTHORITY_REQUIRED")
    n = copy.deepcopy({k:registry[k] for k in TYPED_KEYS})
    clock = registry["clock_authority"]
    if clock is not None:
        if set(clock) != {"boundary_utc","weekday","band","source_clock"}:
            raise ValueError("CLOSED_REFERENCE_CLOCK_REQUIRED")
        n.update(trusted_boundary_utc=clock["boundary_utc"],trusted_boundary_weekday=clock["weekday"],trusted_band=clock["band"],source_clock_authority=copy.deepcopy(clock["source_clock"]),trusted_source_clock_binding=clock["source_clock"]["human_source_review_binding"])
    return n

def normalize(extras):
    if set(extras) - set(TYPED_KEYS+CLOCK_KEYS+LOOSE_KEYS):
        raise ValueError("UNKNOWN_REFERENCE_AUTHORITY")
    n = copy.deepcopy({k:extras[k] for k in TYPED_KEYS if k in extras})
    for field, keys, permitted_extra in (("provider_bindings",PROVIDER_KEYS,{"proof_id"}),("legacy_anchors",LEGACY_KEYS,{"result","scheme"})):
        if field not in n: continue
        out = []
        for row in n[field]:
            if set(row)-set(keys)-permitted_extra or set(keys)-set(row):
                raise ValueError("REFERENCE_AUTHORITY_KEYS")
            if field == "legacy_anchors" and (row.get("result") != "PASS" or row.get("scheme") != "LEGACY_HMAC_RECEIPT_ONLY"):
                raise ValueError("LEGACY_FIXED_FACT_MISMATCH")
            out.append({k:row[k] for k in keys})
        n[field] = out
    if any(k in extras for k in CLOCK_KEYS):
        if any(k not in extras for k in CLOCK_KEYS): raise ValueError("REFERENCE_CLOCK_INCOMPLETE")
        source = extras["source_clock_authority"]
        if source["human_source_review_binding"] != extras["trusted_source_clock_binding"]:
            raise ValueError("REFERENCE_CLOCK_BINDING_MISMATCH")
        n["clock_authority"] = dict(boundary_utc=extras["trusted_boundary_utc"],weekday=extras["trusted_boundary_weekday"],band=extras["trusted_band"],source_clock=copy.deepcopy(source))
    if "ledger_predecessor_sha256" in extras and extras["ledger_predecessor_sha256"] != extras["ledger_predecessor"]["ledger_sha256"]:
        raise ValueError("REFERENCE_PREDECESSOR_MISMATCH")
    if "ledger_phase_chain" in extras:
        chain = list(extras["ledger_predecessor"]["phase_chain"]) + [r["record_sha256"] for r in extras["ledger_phase_records"]]
        if list(extras["ledger_phase_chain"]) != chain: raise ValueError("REFERENCE_PHASE_CHAIN_MISMATCH")
    for loose, typed in (("ledger_baseline_known_count","known_count"),("ledger_baseline_known_nano","known_nano")):
        if loose in extras and extras[loose] != (extras["ledger_history_anchor"][typed] or 0):
            raise ValueError("REFERENCE_BASELINE_MISMATCH")
    return n

def compare_projection(expected, actual):
    return set(expected) == PROJECTION_KEYS and set(actual) == PROJECTION_KEYS and expected == actual

def engine_status():
    proof = HERE.parent/"testdata/task-4-differential.json"
    if not proof.exists(): return {"status":"BLOCKED","code":"TASK_4_COMPARISON_NOT_EXECUTED"}
    p = json.loads(proof.read_bytes())
    for path,digest in p["source_sha256"].items():
        if hashlib.sha256((HERE.parent/path).read_bytes()).hexdigest() != digest:
            return {"status":"BLOCKED","code":"TASK_4_SOURCE_CHANGED"}
    return {"status":p["status"],"scope":"GO_PYTHON_SEMANTIC_PROJECTION_ONLY"}

def collector():
    spec = importlib.util.spec_from_file_location("collect",HERE/"collect.py")
    assert spec is not None and spec.loader is not None
    c = importlib.util.module_from_spec(spec)
    # Trusted tracked worker bootstrap too must bypass an unmeasured helper cache.
    exec(compile((HERE/"collect.py").read_bytes(),str(HERE/"collect.py"),"exec"),c.__dict__)
    return c

def reference_cases():
    c = collector()
    python = c.oracle()
    snapshot, _ = c.fresh_snapshot()
    output = snapshot/"corpus.cj2"
    result = subprocess.run([python,"-I","-S",str(Path(__file__).resolve()),"--snapshot-worker",str(snapshot),str(output)],env=c.fresh_env(snapshot),cwd=snapshot,stdout=subprocess.PIPE,stderr=subprocess.STDOUT)
    (snapshot/"adapter.log").write_bytes(result.stdout)
    if result.returncode:
        sys.stdout.buffer.write(result.stdout)
        raise ValueError("REFERENCE_ADAPTER_FAILED")
    return output.read_bytes()

def worker(snapshot, output):
    finish = collector().bind_oracle(Path(snapshot))
    import _fixtures as f
    from haiv2 import cj2, verifier, wire
    build = dict(verifier_source_sha256=f.H64,verifier_executable_sha256=f.H64B,toolchain_manifest_sha256=f.H64C,dependencies_manifest_sha256=f.H64D,build_input_sha256=f.H64E,go_version="go1.24.5",platform_os="darwin",platform_arch="arm64",build_mode="exe",cgo_enabled=0)
    corpus = {"schema_id":"HAI_GO_SYNTHETIC_CORPUS_V3","python_sha":collector().SHA,"fixture_scope":"PUBLIC_SYNTHETIC_NOT_OPERATIONAL_AUTHORITY","cases":[],"fixture_signer_receipts":[]}
    for case_id in ("synthetic","incident","go1","go2","go3"):
        if case_id == "synthetic": env, members = f.synthetic_bundle(); extras = {}
        elif case_id == "incident": env, members = f.incident_bundle(); extras = {"legacy_anchors":f.legacy_anchors()}
        else: env, members, extras = f.go_boundary_bundle(attempt=int(case_id[-1]))
        raw = wire.canonical_wire(env)
        projection = normalize(extras)
        signature = projection.get("signature_binding")
        signer = None
        if signature:
            # These explicit synthetic receipts do NOT authenticate GenerateKey
            # or a real producer. Published-seed test derivation is checked by
            # independent Go stdlib signing/Verify assertions.
            receipts = {}
            for kind in ("producer_source","source_evidence","production_receipt"):
                receipt = {"fixture_scope":"SYNTHETIC_PUBLIC_RFC8032_NOT_REAL_GENERATION","kind":kind,"public_binding":signature,"public_vector":"RFC8032 section 7.1 TEST 3","generation_claim":"TEST_ONLY_GO_STDLIB_PUBLIC_VECTOR_NOT_GENERATEKEY_EVIDENCE"}
                digest = hashlib.sha256(cj2.dumps(receipt)).hexdigest()
                receipts[kind+"_sha256"] = digest
                if case_id == "go1": corpus["fixture_signer_receipts"].append({"sha256":digest,"receipt":receipt})
            signer = dict(schema_id="HAI_ED25519_SIGNER_PROVENANCE_V3",public_binding=signature,**receipts,generation_api="crypto/ed25519.GenerateKey",key_lifecycle="EXTERNAL_EPHEMERAL_RUN_SIGNER")
        registry = dict(schema_id="HAI_GO_REGISTRY_V3",expected_build=build,manifest_sha256=wire.manifest_sha256(env["manifest"]),input_sha256=wire.root_sha256(env),signature_binding=None,signer_provenance=signer,provider_bindings=[],replacement_authority=None,incident_utc=None,incident_sha256=None,legacy_anchors=[],incident_approval=None,clock_authority=None,request_receipts=[],ledger_history_anchor=None,ledger_predecessor=None,ledger_phase_records=[],ledger_nine_index_sha256=None)
        if "incident_approval" in projection: projection["incident_approval"] = asdict(projection["incident_approval"])
        registry.update(projection)
        expected = verifier.ExpectedRegistry(verifier_source_sha256=f.H64,script_sha256=f.H64,verifier_executable_sha256=f.H64,interpreter_sha256=f.H64,dependencies_manifest_sha256=f.H64,runtime_version="cpython-3.12.10",os_name="darwin",arch="arm64",manifest_sha256=registry["manifest_sha256"],input_sha256=registry["input_sha256"],**extras)
        semantic = verifier.verify_semantics(raw,expected)
        projected = to_reference_extras(registry)
        if projected["incident_approval"] is not None:
            projected["incident_approval"] = verifier.IncidentApproval(**projected["incident_approval"])
        projected_expected = verifier.ExpectedRegistry(verifier_source_sha256=f.H64,script_sha256=f.H64,verifier_executable_sha256=f.H64,interpreter_sha256=f.H64,dependencies_manifest_sha256=f.H64,runtime_version="cpython-3.12.10",os_name="darwin",arch="arm64",manifest_sha256=registry["manifest_sha256"],input_sha256=registry["input_sha256"],**projected)
        if not compare_projection(semantic,verifier.verify_semantics(raw,projected_expected)):
            raise ValueError("CLOSED_EXTERNAL_FIXTURE_PROJECTION_MISMATCH")
        if semantic["error_codes"]: raise ValueError("POSITIVE_REFERENCE_CASE_REJECTED")
        expected_checks = {name:("PASS" if case_id.startswith("go") or index < 4 or case_id == "incident" and name == "PRIOR_RECEIPTS" else "NOT_APPLICABLE") for index,name in enumerate(verifier.CHECKS)}
        if semantic["checks"] != expected_checks: raise ValueError("INDEPENDENT_PROFILE_CHECKS_MISMATCH")
        row = {"case_id":case_id,"normalization":"CLOSED_EXTERNAL_FIXTURE_PROJECTION"}
        for field, value in (("Bundle",raw),("Registry",cj2.dumps(registry)),("Observation",cj2.dumps(build)),("ExpectedProjection",cj2.dumps(semantic))):
            row[field] = base64.b64encode(value).decode("ascii")
            row[field+"_sha256"] = hashlib.sha256(value).hexdigest()
        corpus["cases"].append(row)
    output.write_bytes(cj2.dumps(corpus))
    finish()

def main(materialize=False):
    # A failed fresh execution must never leave an older PASS usable as this
    # run's receipt. Neither process exit0 nor an unrelated passing test proves
    # that every expected full projection was compared.
    c = collector()
    for receipt in (HERE.parent/"testdata/task-4-differential.json", c.PRIVATE/"task-4-differential.json"):
        receipt.unlink(missing_ok=True)
    raw = reference_cases()
    if raw != (HERE.parent/"testdata/corpus.cj2").read_bytes(): raise ValueError("SYNTHETIC_CORPUS_MISMATCH")
    c = collector()
    snapshot, _ = c.fresh_snapshot()
    output = snapshot/"semantic-vectors.cj2"
    result = subprocess.run([c.oracle(),"-I","-S",str(Path(__file__).resolve()),"--semantic-worker",str(snapshot),str(output)],env=c.fresh_env(snapshot),cwd=snapshot,stdout=subprocess.PIPE,stderr=subprocess.STDOUT)
    (snapshot/"semantic-adapter.log").write_bytes(result.stdout)
    if result.returncode:
        sys.stdout.buffer.write(result.stdout); raise ValueError("SEMANTIC_REFERENCE_FAILED")
    vectors = output.read_bytes()
    target = HERE.parent/"testdata/semantic-vectors.cj2"
    if target.exists() and target.read_bytes() != vectors and not materialize: raise ValueError("SEMANTIC_CORPUS_MISMATCH")
    if not target.exists() or materialize: target.write_bytes(vectors)
    # Execute Go in the same pinned fresh environment as every module test.
    import types
    dispatcher = types.ModuleType("task4_dispatcher")
    source = HERE.parent/"ci/check.py"
    # Compile into the actual dict; never execute helper bytecode/import caches.
    dispatcher.__file__ = str(source)
    exec(compile(source.read_bytes(),str(source),"exec"),dispatcher.__dict__)
    code, events_raw = dispatcher.run_go("task4-differential",["test","-count=1","-json","./internal/verify","-run","^TestDifferentialProjection$"],return_output=True)
    if code: raise ValueError("GO_SEMANTIC_COMPARISON_FAILED")
    rows=json.loads(vectors)["rows"]
    validate_go_comparison(rows, events_raw)
    sources = ["internal/verify/"+name for name in ("clock.go","context.go","crypto.go","ledger.go","provider.go","report.go","verify.go","types.go","registry.go","differential_test.go","semantics_test.go","clock_test.go","crypto_test.go","provider_test.go","anchors_test.go","fuzz_test.go")]
    sources += ["internal/contract/"+name for name in ("cj2.go","code.go","schema.go","wire.go","compatibility.go","compatibility_test.go")]
    sources += ["reference/differential.py","reference/compatibility_test.py","reference/collect.py","ci/check.py","testdata/corpus.cj2","testdata/semantic-vectors.cj2"]
    state=dict(status="PASS",scope="TEST_ONLY_NOT_OPERATIONAL",reference_case_count=5,projection_rows=len(rows),added_closed_provenance_rows=sum(row.get("classification")=="ADDED_CLOSED_PROVENANCE" for row in rows),discrepancies=0,go_projection_comparison="EXECUTED_PASS",source_sha256={path:hashlib.sha256((HERE.parent/path).read_bytes()).hexdigest() for path in sources})
    state["compatibility_status"]="PARTIAL_COMPATIBILITY_BLOCKED"
    state["blocked_gates"]=sorted({row["CompatibilityStatus"] for row in rows if "CompatibilityStatus" in row})
    state["stdlib_mismatch_rows"]=sum(bool(row.get("CryptoCompatibility")) for row in rows)
    (HERE.parent/"testdata/task-4-differential.json").write_text(json.dumps(state,indent=2)+"\n")
    (c.PRIVATE/"task-4-differential.json").write_text(json.dumps(state,indent=2)+"\n")
    print(json.dumps({k:v for k,v in state.items() if k!="source_sha256"})); return 0

def validate_go_comparison(rows, events_raw):
    events=[json.loads(line) for line in events_raw.splitlines()]
    package="hard-audit-v3-go/internal/verify"; test="TestDifferentialProjection"
    names=[row["Name"] for row in rows]
    if len(names)!=len(set(names)) or not names: raise ValueError("EXPECTED_PROJECTION_CARDINALITY")
    expected={row["Name"]:row["ExpectedProjection"] for row in rows}
    required={test,*(test+"/"+name for name in names)}
    passed=[event.get("Test") for event in events if event.get("Action")=="pass" and event.get("Test")]
    if any(e.get("Action") in ("skip","fail","build-fail") or e.get("Package")!=package for e in events) or len(passed)!=len(required) or set(passed)!=required:
        raise ValueError("GO_COMPARISON_ASSERTIONS_NOT_EXECUTED")
    actual={}
    compatibility={}
    for event in events:
        output=event.get("Output","")
        if output.startswith("GO_COMPATIBILITY "):
            proof=json.loads(output.removeprefix("GO_COMPATIBILITY "))
            name=proof.get("name")
            if name in compatibility or event.get("Test")!=test+"/"+str(name): raise ValueError("GO_COMPATIBILITY_EVENT_CARDINALITY")
            compatibility[name]=proof
        if not output.startswith("GO_PROJECTION "): continue
        proof=json.loads(output.removeprefix("GO_PROJECTION "))
        if set(proof)!={"name","projection"} or proof["name"] not in expected or proof["name"] in actual or event.get("Test")!=test+"/"+proof["name"]:
            raise ValueError("GO_PROJECTION_EVENT_CARDINALITY")
        if not compare_projection(expected[proof["name"]],proof["projection"]): raise ValueError("GO_PROJECTION_EVENT_MISMATCH")
        actual[proof["name"]]=proof["projection"]
    if len(actual)!=len(expected) or set(actual)!=set(expected): raise ValueError("GO_PROJECTION_EVENT_CARDINALITY")
    wanted={row["Name"]:{"name":row["Name"],"go_stdlib_accepted":True,"reference_accepted":False,"status":"BLOCKED_GO_ED25519_REFERENCE_COMPATIBILITY"} for row in rows if row.get("CryptoCompatibility")}
    if compatibility!=wanted: raise ValueError("GO_COMPATIBILITY_EVENT_MISMATCH")

def semantic_worker(snapshot, output):
    c=collector();finish=c.bind_oracle(Path(snapshot))
    from haiv2 import cj2, verifier, wire
    corpus=json.loads((HERE.parent/"testdata/corpus.cj2").read_bytes())
    rows=[];bases={row["case_id"]:row for row in corpus["cases"]}
    def expected(registry):
        extras=to_reference_extras(registry)
        if extras["incident_approval"] is not None: extras["incident_approval"]=verifier.IncidentApproval(**extras["incident_approval"])
        return verifier.ExpectedRegistry(verifier_source_sha256="aa"*32,script_sha256="aa"*32,verifier_executable_sha256="aa"*32,interpreter_sha256="aa"*32,dependencies_manifest_sha256="aa"*32,runtime_version="cpython-3.12.10",os_name="darwin",arch="arm64",manifest_sha256=registry["manifest_sha256"],input_sha256=registry["input_sha256"],**extras)
    def add(name,raw,registry,observation,added=None):
        projection=verifier.verify_semantics(raw,expected(registry))
        case_id=name.split("_",1)[0];base=bases[case_id];original=base64.b64decode(base["Bundle"]);original_registry=json.loads(base64.b64decode(base["Registry"]))
        row={"Name":name,"CaseID":case_id,"WireMutation":"","EnvelopePatches":[],"DocumentPatches":[],"RegistryPatches":[],"ExpectedProjection":projection,"normalization":"CLOSED_EXTERNAL_FIXTURE_PROJECTION"}
        if added:
            row["classification"]="ADDED_CLOSED_PROVENANCE";row["ReferenceProjection"]=copy.deepcopy(projection)
            projection=copy.deepcopy(projection);projection["checks"][added[0]]="REJECT";projection["error_codes"]=sorted(set(projection["error_codes"]+[added[1]]));row["ExpectedProjection"]=projection
        def differences(before,after,path=()):
            if before==after: return []
            if isinstance(before,dict) and isinstance(after,dict) and set(before)==set(after):
                return [change for key in before for change in differences(before[key],after[key],path+(str(key),))]
            if isinstance(before,list) and isinstance(after,list) and len(before)==len(after):
                return [change for i in range(len(before)) for change in differences(before[i],after[i],path+(str(i),))]
            return [{"Path":list(path),"Value":after}]
        if raw==original+b"\n": row["WireMutation"]="LF"
        elif raw==original[:-1]: row["WireMutation"]="TRUNCATED"
        elif raw==b'{"format":"HARD_AUDIT_BYTE_BUNDLE",'+original[1:]: row["WireMutation"]="DUPLICATE"
        else:
            before,after=json.loads(original),json.loads(raw)
            for i,(a,b) in enumerate(zip(before["members"],after["members"])):
                if a!=b:
                    changes=differences(json.loads(base64.b64decode(a["data_base64"])),json.loads(base64.b64decode(b["data_base64"])))
                    row["DocumentPatches"] += [dict(change,Member=a["logical_name"]) for change in changes]
                    # Pin updates are literal envelope changes, not generated
                    # by Go's sealer/semantic engine under test.
                    after["members"][i]["data_base64"]=a["data_base64"]
            row["EnvelopePatches"]=differences(before,after)
        row["RegistryPatches"]=differences(original_registry,registry)
        rows.append(row)
    def pins(registry,env):
        registry["manifest_sha256"]=wire.manifest_sha256(env["manifest"]);registry["input_sha256"]=wire.root_sha256(env)
    def changed_bundle(env, members):
        e=copy.deepcopy(env)
        for member in e["members"]:
            data=members[member["logical_name"]];member["data_base64"]=base64.b64encode(data).decode()
        for entry in e["manifest"]["files"]:
            data=members[entry["logical_name"]];entry["sha256"]=hashlib.sha256(data).hexdigest();entry["byte_size"]=len(data)
        e["manifest"]["total_bytes"]=sum(entry["byte_size"] for entry in e["manifest"]["files"])
        return e,wire.canonical_wire(e)
    def setpath(root,path,value):
        for key in path[:-1]: root=root[key]
        root[path[-1]]=value
    def scalars(root,path=()):
        if isinstance(root,dict):
            for key,value in root.items(): yield from scalars(value,path+(key,))
        elif isinstance(root,list):
            for i,value in enumerate(root): yield from scalars(value,path+(i,))
        else: yield path,root
    def other(value):
        if value is None: return "UNKNOWN"
        if isinstance(value,bool): return not value
        if isinstance(value,int): return value+1
        if len(value)==64 and all(ch in "0123456789abcdef" for ch in value): return "0"*64 if value!="0"*64 else "1"*64
        if len(value)==40 and all(ch in "0123456789abcdef" for ch in value): return "0"*40
        if len(value)==32 and all(ch in "0123456789abcdef" for ch in value): return "0"*32
        if value.endswith("Z") and "T" in value: return "2020-01-01T00:00:00Z"
        return "UNKNOWN"
    for source in corpus["cases"]:
        name=source["case_id"];raw=base64.b64decode(source["Bundle"]);registry=json.loads(base64.b64decode(source["Registry"]));obs=json.loads(base64.b64decode(source["Observation"]));env=json.loads(raw)
        add(name,raw,registry,obs)
        for suffix,mutated in (("LF",raw+b"\n"),("truncated",raw[:-1]),("duplicate",b'{"format":"HARD_AUDIT_BYTE_BUNDLE",'+raw[1:])): add(name+"_"+suffix,mutated,registry,obs)
        for field,value in (("profile","INCIDENT" if name=="synthetic" else "SYNTHETIC"),("created_at_utc","2020-01-01T00:00:00Z"),("schema_id","OTHER")):
            e=copy.deepcopy(env);e["manifest"][field]=value;r=copy.deepcopy(registry);pins(r,e);add(name+"_manifest_"+field,cj2.dumps(e,max_string_bytes=wire.BODY_MAX),r,obs)
        e=copy.deepcopy(env);e["manifest"]["files"][0]["sha256"]="0"*64;r=copy.deepcopy(registry);pins(r,e);add(name+"_member_digest",cj2.dumps(e,max_string_bytes=wire.BODY_MAX),r,obs)
        e=copy.deepcopy(env);first=e["members"][0]["logical_name"];e["members"][0]["logical_name"]=""
        for entry in e["manifest"]["files"]:
            if entry["logical_name"]==first: entry["logical_name"]=""
        r=copy.deepcopy(registry);pins(r,e);add(name+"_manifest_empty_name",cj2.dumps(e,max_string_bytes=wire.BODY_MAX),r,obs)
        for field in ("manifest_sha256","input_sha256"):
            r=copy.deepcopy(registry);r[field]=None;add(name+"_missing_"+field,raw,r,obs)
            r=copy.deepcopy(registry);r[field]="0"*64;add(name+"_wrong_"+field,raw,r,obs)
        if name=="synthetic": continue
        for member in env["members"]:
            document=json.loads(base64.b64decode(member["data_base64"]))
            for path,value in scalars(document):
                mutated=copy.deepcopy(document);setpath(mutated,path,other(value));data=cj2.dumps(mutated);e=copy.deepcopy(env)
                for row in e["members"]:
                    if row["logical_name"]==member["logical_name"]: row["data_base64"]=base64.b64encode(data).decode()
                total=0
                for entry in e["manifest"]["files"]:
                    if entry["logical_name"]==member["logical_name"]: entry["byte_size"]=len(data);entry["sha256"]=hashlib.sha256(data).hexdigest()
                    total+=entry["byte_size"]
                e["manifest"]["total_bytes"]=total;r=copy.deepcopy(registry);pins(r,e)
                add(name+"_"+member["logical_name"]+"_"+"_".join(map(str,path)),cj2.dumps(e,max_string_bytes=wire.BODY_MAX),r,obs)
        if name.startswith("go"):
            for key in ("signature_binding","signer_provenance","incident_approval","incident_sha256","clock_authority","ledger_history_anchor","ledger_predecessor","ledger_nine_index_sha256"):
                r=copy.deepcopy(registry);r[key]=None
                # signer_provenance is a V3 addendum, absent in the Python oracle.
                if key=="signer_provenance": continue
                add(name+"_missing_"+key,raw,r,obs)
            for key in ("request_receipts","legacy_anchors","provider_bindings","ledger_phase_records"):
                r=copy.deepcopy(registry);r[key]=[];add(name+"_missing_"+key,raw,r,obs)
            for field,value in (("verdict","FAIL"),("verdict","INCONCLUSIVE"),("verdict","REQUEST_CHANGES"),("approval_scope","TOOL_SOURCE"),("critical",1),("important",1)):
                r=copy.deepcopy(registry);r["incident_approval"]["human_receipt"][field]=value;add(name+"_human_"+field+"_"+str(value),raw,r,obs)
            r=copy.deepcopy(registry);r["signer_provenance"]=None;add(name+"_added_missing_signer_provenance",raw,r,obs,("NEW_GO_ED25519","E_SIGNATURE"))
            r=copy.deepcopy(registry);r["incident_approval"]["human_receipt"]["findings"]=["E_SCHEMA"];add(name+"_added_nonempty_human_findings",raw,r,obs,("PROVIDER_GO_GATE","E_REVIEW_PENDING"))
            r=copy.deepcopy(registry);extra=copy.deepcopy(r["incident_approval"]["inventory_records"][0]);extra["inventory_ref"]="0"*64;r["incident_approval"]["inventory_records"].append(extra);add(name+"_added_surplus_inventory",raw,r,obs,("PROVIDER_GO_GATE","E_PROVENANCE"))
            r=copy.deepcopy(registry);r["ledger_predecessor"]["run_id"]="99"*16;add(name+"_added_predecessor_RUN",raw,r,obs,("TIME_BOUNDARY","E_PROVENANCE"))
            if name=="go2":
                r=copy.deepcopy(registry);r["ledger_history_anchor"]["known_count"]=1;r["ledger_history_anchor"]["known_nano"]=0;add(name+"_added_old_unknown_known_zero",raw,r,obs,("TIME_BOUNDARY","E_PROVENANCE"))
            if name=="go1":
                from haiv2.crypto import sign_with_seed
                # Full signed Sunday OFF_PEAK -> Monday PEAK observations.
                # All existing source proofs and UTC windows remain intact;
                # the receipt is changed to authenticate the actual pre band.
                members=wire.decoded_members(env);g=json.loads(members["go-boundary.json"])
                assert g["boundary_utc"]=="2026-10-05T00:00:00Z"
                assert g["requests"][0]["router_admission_utc"].startswith("2026-10-04T23:58:")
                assert g["requests"][1]["router_admission_utc"].startswith("2026-10-05T00:00:")
                g["requests"][0]["current_band"]="OFF_PEAK"
                assert g["requests"][1]["current_band"]=="PEAK"
                members["go-boundary.json"]=cj2.dumps(g)
                ledger=json.loads(members["cumulative-ledger.json"]);ledger["latest_pair_payload_sha256"]=hashlib.sha256(members["go-boundary.json"]).hexdigest();members["cumulative-ledger.json"]=cj2.dumps(ledger)
                sig=json.loads(members["signatures.json"])
                for proof in sig["proofs"]:
                    data=members[proof["payload_name"]];proof["payload_sha256"]=hashlib.sha256(data).hexdigest();proof["signature"]=sign_with_seed("c5aa8df43f9f837bedb7442f31dcb7b166d38535076f094b85ce3a2e0b4458f7",b"T18_GO_SIGNED_PAYLOAD_V2\0"+data)
                members["signatures.json"]=cj2.dumps(sig);e,transition=changed_bundle(env,members);r=copy.deepcopy(registry);r["request_receipts"][0]["current_band"]="OFF_PEAK";pins(r,e)
                add(name+"_authenticated_calendar_band_transition",transition,r,obs)
                assert rows[-1]["ExpectedProjection"]["error_codes"]==["E_TIME_PRECISION"]
                assert all(state==("REJECT" if check=="TIME_BOUNDARY" else "PASS") for check,state in rows[-1]["ExpectedProjection"]["checks"].items())
                rows[-1]["CompatibilityStatus"]="BLOCKED_CALENDAR_BAND_TRANSITION_COMPATIBILITY"
                # Equation-valid identity R under the unchanged approved key,
                # eleven-field binding and test-labelled signer provenance.
                import types
                scalar=types.ModuleType("public_scalar_test")
                scalar_path=HERE/"compatibility_test.py"
                exec(compile(scalar_path.read_bytes(),str(scalar_path),"exec"),scalar.__dict__)
                members=wire.decoded_members(env);sig=json.loads(members["signatures.json"])
                message=b"T18_GO_SIGNED_PAYLOAD_V2\0"+members["go-boundary.json"]
                identity=scalar.identity_r_signature(message)
                from nacl.signing import VerifyKey
                from nacl.exceptions import BadSignatureError
                try: VerifyKey(base64.b64decode(registry["signature_binding"]["public_key"])).verify(message,identity)
                except BadSignatureError: pass
                else: raise ValueError("FROZEN_BACKEND_IDENTITY_R_NOT_REJECTED")
                sig["proofs"][1]["signature"]=base64.b64encode(identity).decode();members["signatures.json"]=cj2.dumps(sig);e,identity_raw=changed_bundle(env,members);r=copy.deepcopy(registry);pins(r,e)
                add(name+"_equation_valid_identity_R_intact_provenance",identity_raw,r,obs)
                assert rows[-1]["ExpectedProjection"]["checks"]["NEW_GO_ED25519"]=="REJECT"
                rows[-1]["CryptoCompatibility"]=True
                rows[-1]["CompatibilityStatus"]="BLOCKED_GO_ED25519_REFERENCE_COMPATIBILITY"
                rows[-1]["ReferenceCryptoAccepted"]=False
                rows[-1]["classification"]="KNOWN_PUBLIC_ENCODING_REJECTION_STDLIB_MISMATCH"
                rows[-1]["comparison_exception"]="Composite Go guard agrees; raw Go stdlib accepts V2-prohibited identity R. Library compatibility remains BLOCKED."
                e=copy.deepcopy(env);members=wire.decoded_members(e);ledger=json.loads(members["cumulative-ledger.json"]);ledger["phase_chain"].append("fe"*32);ledger_bytes=cj2.dumps(ledger);sig=json.loads(members["signatures.json"])
                sig["proofs"][0]["payload_sha256"]=hashlib.sha256(ledger_bytes).hexdigest();sig["proofs"][0]["signature"]=sign_with_seed("c5aa8df43f9f837bedb7442f31dcb7b166d38535076f094b85ce3a2e0b4458f7",b"T18_GO_SIGNED_PAYLOAD_V2\0"+ledger_bytes)
                changed={"cumulative-ledger.json":ledger_bytes,"signatures.json":cj2.dumps(sig)}
                for member in e["members"]:
                    if member["logical_name"] in changed: member["data_base64"]=base64.b64encode(changed[member["logical_name"]]).decode()
                for entry in e["manifest"]["files"]:
                    if entry["logical_name"] in changed:
                        data=changed[entry["logical_name"]];entry["sha256"]=hashlib.sha256(data).hexdigest();entry["byte_size"]=len(data)
                e["manifest"]["total_bytes"]=sum(entry["byte_size"] for entry in e["manifest"]["files"]);r=copy.deepcopy(registry);record=copy.deepcopy(r["ledger_phase_records"][0]);record.update(record_sha256="fe"*32,new_go=0,attempts=0,pair_post_counts=[]);r["ledger_phase_records"].append(record);pins(r,e)
                add(name+"_added_free_approved_phase",cj2.dumps(e,max_string_bytes=wire.BODY_MAX),r,obs,("TIME_BOUNDARY","E_PROVENANCE"))
                from nacl.bindings import crypto_core_ed25519_add
                original_key=base64.b64decode(registry["signature_binding"]["public_key"])
                # Test-only point arithmetic in the authenticated public-vector
                # oracle, never custom Go crypto or operational key admission.
                order_two=bytes.fromhex("ec"+"ff"*30+"7f")
                mixed=crypto_core_ed25519_add(original_key,order_two)
                for kind,key in (("identity",b"\x01"+b"\0"*31),("small_order",order_two),("noncanonical",bytes.fromhex("ed"+"ff"*30+"7f")),("mixed_order",mixed)):
                    e=copy.deepcopy(env);members=wire.decoded_members(e);sig=json.loads(members["signatures.json"]);sig["public_key"]=base64.b64encode(key).decode();sig["public_key_sha256"]=hashlib.sha256(key).hexdigest()
                    for proof in sig["proofs"]: proof["public_key"]=sig["public_key"]
                    data=cj2.dumps(sig)
                    for member in e["members"]:
                        if member["logical_name"]=="signatures.json": member["data_base64"]=base64.b64encode(data).decode()
                    for entry in e["manifest"]["files"]:
                        if entry["logical_name"]=="signatures.json": entry["byte_size"]=len(data);entry["sha256"]=hashlib.sha256(data).hexdigest()
                    e["manifest"]["total_bytes"]=sum(entry["byte_size"] for entry in e["manifest"]["files"]);r=copy.deepcopy(registry);pins(r,e)
                    add(name+"_pinned_point_"+kind,cj2.dumps(e,max_string_bytes=wire.BODY_MAX),r,obs)
    # Full RUN replay: every submitted RUN/header/proof is consistently
    # relabelled and signed, all other typed authorities support the new RUN,
    # but original externally frozen request receipts still cannot be replayed.
    import _fixtures as f
    new_env,_,extras=f.go_boundary_bundle(run_id="99"*16)
    source=bases["go1"];obs=json.loads(base64.b64decode(source["Observation"]));original_registry=json.loads(base64.b64decode(source["Registry"]));r=copy.deepcopy(original_registry);projected=normalize(extras)
    if "incident_approval" in projected: projected["incident_approval"]=asdict(projected["incident_approval"])
    r.update(projected);r["signer_provenance"]["public_binding"]=r["signature_binding"]
    r["ledger_predecessor"]["run_id"]="99"*16;r["ledger_history_anchor"]["run_id"]="99"*16
    for fixture in corpus["fixture_signer_receipts"]:
        receipt=copy.deepcopy(fixture["receipt"]);receipt["public_binding"]=r["signature_binding"];r["signer_provenance"][receipt["kind"]+"_sha256"]=hashlib.sha256(cj2.dumps(receipt)).hexdigest()
    pins(r,new_env);new_raw=wire.canonical_wire(new_env)
    add("go1_relabelled_RUN_approved_receipts",new_raw,r,obs)
    r=copy.deepcopy(r);r["request_receipts"]=original_registry["request_receipts"]
    add("go1_relabelled_RUN_old_receipts",new_raw,r,obs)
    # The V2 replacement-without-authority shortcut did not authenticate any
    # present proof. Preserve the valid pending case and close only that bypass.
    import test_provider
    from _fixtures import manifest_for_members
    source=bases["incident"];obs=json.loads(base64.b64decode(source["Observation"]));r=json.loads(base64.b64decode(source["Registry"]));env=json.loads(base64.b64decode(source["Bundle"]))
    provider,bindings=test_provider._replacement_doc();members=wire.decoded_members(env);members["provider-provenance.json"]=cj2.dumps(provider);incident=json.loads(members["incident-closure.json"]);incident["go_state"]=provider["states"][0]["state"];incident["or_state"]=provider["states"][1]["state"];members["incident-closure.json"]=cj2.dumps(incident);manifest=manifest_for_members("INCIDENT",members);env=wire.build_envelope(manifest,list(members.items()));raw=wire.canonical_wire(env);pins(r,env);r["provider_bindings"]=[{k:b[k] for k in PROVIDER_KEYS} for b in bindings];r["incident_utc"]=provider["incident_utc"]
    add("incident_pending_replacement_authenticated",raw,r,obs)
    r=copy.deepcopy(r);r["provider_bindings"][0]["event"]="GO_KEY_CREATED"
    add("incident_added_pending_replacement_unauthenticated",raw,r,obs,("PROVIDER_GO_GATE","E_PROVENANCE"))
    # The complete approved replacement is accepted. Extra authenticated
    # lifecycle events cannot choose earlier times instead of pinned receipts.
    source=bases["go1"];obs=json.loads(base64.b64decode(source["Observation"]));registry=json.loads(base64.b64decode(source["Registry"]));env=json.loads(base64.b64decode(source["Bundle"]))
    provider,bindings=test_provider._replacement_doc();r=copy.deepcopy(registry)
    r["replacement_authority"]=f.replacement_authority(provider)
    r["incident_utc"]=provider["incident_utc"]
    def replacement_case(doc,r):
        members=wire.decoded_members(env);members["provider-provenance.json"]=cj2.dumps(doc)
        incident=json.loads(members["incident-closure.json"]);incident["go_state"]=doc["states"][0]["state"];incident["or_state"]=doc["states"][1]["state"];members["incident-closure.json"]=cj2.dumps(incident)
        r["provider_bindings"]=[{k:p[k] for k in PROVIDER_KEYS} for p in doc["proofs"]]
        e,raw=changed_bundle(env,members);pins(r,e);return raw
    raw=replacement_case(provider,r);add("go1_authenticated_replacement",raw,r,obs)
    assert not rows[-1]["ExpectedProjection"]["error_codes"]
    for event in ("GO_KEY_REVOKED","GO_KEY_CREATED","FRESH_GO_PROCESS_CREATED","NATIVE_EPHEMERAL_INJECTION","OLD_AUDIT_TREE_TERMINATED"):
        doc=copy.deepcopy(provider);duplicate=copy.deepcopy(next(p for p in doc["proofs"] if p["event"]==event));duplicate.update(proof_id="e1"*16,receipt_sha256="e1"*32)
        if event=="GO_KEY_REVOKED":doc["proofs"][0]["event_utc"]="2026-10-03T00:00:02Z"
        doc["proofs"].append(duplicate);doc["states"][0]["proof_refs"].append(duplicate["receipt_sha256"])
        reg=copy.deepcopy(r);raw=replacement_case(doc,reg)
        add("go1_added_duplicate_"+event,raw,reg,obs,("PROVIDER_GO_GATE","E_PROVENANCE"))
        rows[-1]["comparison_exception"]="Unique lifecycle selection and exact authority-pinned chronology; retain frozen reference projection separately."
    # Compact test-only mutation corpus, not a new bundle/Registry wire. Each
    # materialized input and every expected projection is still exact V2/CJ2.
    output.write_bytes(json.dumps({"schema_id":"HAI_GO_SEMANTIC_DIFFERENTIAL_V3","python_sha":c.SHA,"scope":"PUBLIC_SYNTHETIC_TEST_ONLY","bases":bases,"rows":rows},sort_keys=True,separators=(",",":"),ensure_ascii=False).encode())
    finish()

if __name__ == "__main__":
    if len(sys.argv) == 4 and sys.argv[1] == "--semantic-worker": semantic_worker(sys.argv[2],Path(sys.argv[3])); sys.exit(0)
    if len(sys.argv) == 4 and sys.argv[1] == "--snapshot-worker": worker(sys.argv[2],Path(sys.argv[3])); sys.exit(0)
    if sys.argv[1:]==["--materialize-semantic"]: sys.exit(main(materialize=True))
    if len(sys.argv) != 1: sys.exit(2)
    try: sys.exit(main())
    except (ValueError,OSError,KeyError) as e:
        print(json.dumps({"status":"BLOCKED","code":str(e) if isinstance(e,ValueError) else "REFERENCE_INPUT_MISSING"})); sys.exit(2)
