"""Task2 synthetic byte oracle only; never Python operational admission.

One normative format: wire.parse_wire + the pinned closed MANIFEST validator +
wire.validate_bindings. Partial low-level helper manifests are not operational
profiles. Role payload schemas/semantics remain Tasks3/4, not this adapter.
"""
import base64
import copy
import hashlib
import json
from pathlib import Path
import subprocess
import sys
import types

HERE = Path(__file__).resolve().parent

def collector():
    p = HERE/"collect.py"
    c = types.ModuleType("collect")
    c.__file__ = str(p)
    exec(compile(p.read_bytes(),str(p),"exec"),c.__dict__)
    return c

def worker(snapshot, output):
    c = collector()
    finish = c.bind_oracle(snapshot)
    from haiv2 import cj2, wire, schemas_v2
    from haiv2.errors import HAIError
    import _fixtures as f
    rows = []
    def add(kind, name, raw):
        row = dict(kind=kind, name=name, raw_base64=base64.b64encode(raw).decode(), code="",
                   rejected_sha256=hashlib.sha256(b"HARD_AUDIT_REJECTED_INPUT_V2\0"+raw).hexdigest())
        try:
            if kind == "cj2":
                encoded = cj2.dumps(cj2.loads(raw))
            elif kind == "body":
                encoded = wire.b64_decode(raw.decode("utf-8"))
            else:
                env = wire.parse_wire(raw)
                schemas_v2.validate("HAI_MANIFEST_V2",env["manifest"])
                wire.validate_bindings(env["manifest"],wire.decoded_members(env))
                encoded = wire.canonical_wire(env)
                row.update(manifest_sha256=wire.manifest_sha256(env["manifest"]),input_sha256=wire.root_sha256(env))
            row["output_sha256"] = hashlib.sha256(encoded).hexdigest()
        except HAIError as e:
            row["code"] = e.code
        rows.append(row)
    for name,value in (("null",None),("true",True),("false",False),("zero",0),("max",(1<<53)-1),
                       ("unicode","é"),("controls",'"\\\n\t\r\b\f\0\x1f'),("slash","a/b"),
                       ("keys",{"a":1,"A":2,"_":3,"é":4}),("array",[True,None,7])):
        add("cj2",name,cj2.dumps(value))
    bads = (b'{"a":1,"a":2}',b'{"\\u0061":1,"a":2}',b'{"b":1,"a":2}',b'{"a": 1}',b'{ "a":1}',b'[1, 2]',
            b'{}\n',b'\t{}',b'{}x',b'1 2',b'',b'\xef\xbb\xbf{}',b'"\xff"',b'-1',b'-0',b'+1',b'01',b'1.0',b'1e3',
            b'NaN',b'Infinity',b'0x1',b'9007199254740992',b'10000000000000000',b'"\\u0041"',b'"\\/"',b'"\\u00e9"',
            b'"\\u001F"',b'"\\ud800"',b'"\\udfff"',b'"\\ud83d\\ude00"',b'"\x01"',b'"\\x"',b'"abc',b'['*33+b']'*33)
    for i,raw in enumerate(bads): add("cj2","negative_%02d"%i,raw)
    add("cj2","depth32",b'['*32+b'0'+b']'*32)
    for i,raw in enumerate((b'',b'a',b'ab',b'abc',b'\0\xff'*10)):
        add("body","positive_%d"%i,base64.b64encode(raw))
    for i,s in enumerate(("QQ","QQ==\n","QQ==\r","Q Q==","QQ+=","QQ-_","Q===","é","QR==","YWJ=")):
        add("body","negative_%d"%i,s.encode())
    env, _ = f.synthetic_bundle()
    add("wire","synthetic",wire.canonical_wire(env))
    incident, _ = f.incident_bundle()
    add("wire","incident",wire.canonical_wire(incident))
    for n in range(1,4):
        go, _, _ = f.go_boundary_bundle(attempt=n)
        add("wire","go%d"%n,wire.canonical_wire(go))
    mutations = [("format",("format",),"OTHER"),("version",("version",),1),("bool_version",("version",),True),
                 ("profile",("manifest","profile"),"INCIDENT"),("sha",("manifest","files",0,"sha256"),"00"*32),
                 ("context",("manifest","files",0,"candidate"),"ee"*20),
                 ("role",("manifest","files",0,"schema_id"),"SYNTHETIC_B_V2"),
                 ("path",("manifest","files",0,"relative_path"),"../approved-a.json"),
                 ("cyclic",("manifest","input_sha256"),"aa"*32),
                 ("member_extra",("members",0,"extra"),True),
                 ("member_bad_payload",("members",0,"data_base64"),base64.b64encode(b'{not json').decode())]
    for name,path,value in mutations:
        bad = copy.deepcopy(env); at = bad
        for key in path[:-1]: at = at[key]
        at[path[-1]] = value
        add("wire",name,cj2.dumps(bad,max_string_bytes=wire.BODY_MAX))
    for name,change in (("member_duplicate",lambda b:b["members"].append(copy.deepcopy(b["members"][0]))),
                        ("member_unsorted",lambda b:b["members"].reverse()),
                        ("member_missing",lambda b:b["members"].pop()),
                        ("manifest_partial",lambda b:b.update(manifest={"schema_id":"HAI_MANIFEST_V2","files":[{"logical_name":"approved-a.json"},{"logical_name":"approved-b.json"}]})),
                        ("envelope_extra",lambda b:b.update(extra=True))):
        bad = copy.deepcopy(env); change(bad); add("wire",name,cj2.dumps(bad))
    for i,raw in enumerate((wire.canonical_wire(env)+b'\n',b' '+wire.canonical_wire(env),wire.canonical_wire(env).replace(b'{"format"',b'{"format" ',1))):
        add("wire","canonical_negative_%d"%i,raw)
    output.write_bytes(cj2.dumps(dict(schema_id="HAI_GO_CONTRACT_DIFFERENTIAL_V3",python_sha=c.SHA,scope="PUBLIC_SYNTHETIC_TEST_ONLY",rows=rows)))
    finish()

def reference_vectors():
    c = collector()
    python = c.oracle()
    snapshot, _ = c.fresh_snapshot()
    output = snapshot/"contract-vectors.cj2"
    result = subprocess.run([python,"-I","-S",str(Path(__file__).resolve()),"--snapshot-worker",str(snapshot),str(output)],
                            cwd=snapshot,env=c.fresh_env(snapshot),stdout=subprocess.PIPE,stderr=subprocess.STDOUT)
    (snapshot/"contract.log").write_bytes(result.stdout)
    if result.returncode: raise ValueError("CONTRACT_REFERENCE_FAILED")
    return output.read_bytes()

def main():
    raw = reference_vectors()
    expected = HERE.parent/"testdata/contract-vectors.cj2"
    if raw != expected.read_bytes(): raise ValueError("CONTRACT_REFERENCE_MISMATCH")
    pin = collector().provenance()["contract_derivation"]
    if len(raw)!=pin["output"]["bytes"] or hashlib.sha256(raw).hexdigest()!=pin["output"]["sha256"] or len(json.loads(raw)["rows"])!=pin["rows"]:
        raise ValueError("CONTRACT_PROVENANCE_MISMATCH")
    result = subprocess.run([str(HERE.parent/"ci/check.sh"),"unit","./internal/contract","-run","^TestContractDifferential$"],
                            cwd=HERE.parent,env={"PATH":"/usr/bin:/bin"},stdout=subprocess.PIPE,stderr=subprocess.STDOUT)
    c = collector(); (c.PRIVATE/"task-2-differential-go.log").write_bytes(result.stdout)
    if result.returncode: raise ValueError("CONTRACT_GO_COMPARISON_FAILED")
    rows = json.loads(raw)["rows"]
    state = dict(status="PASS",scope="TASK_2_TEST_ONLY_NOT_OPERATIONAL",rows=len(rows),
                 counts={kind:sum(r["kind"]==kind for r in rows) for kind in ("cj2","body","wire")},
                 positive=sum(not r["code"] for r in rows),negative=sum(bool(r["code"]) for r in rows),discrepancies=0)
    (c.PRIVATE/"task-2-differential.json").write_text(json.dumps(state,indent=2)+"\n")
    print(json.dumps(state))

if __name__ == "__main__":
    if len(sys.argv)==4 and sys.argv[1]=="--snapshot-worker": worker(Path(sys.argv[2]),Path(sys.argv[3])); sys.exit(0)
    if len(sys.argv)!=1: sys.exit(2)
    try: main()
    except (ValueError,OSError,KeyError):
        print(json.dumps({"status":"BLOCKED","code":"CONTRACT_DIFFERENTIAL_FAILED"}));sys.exit(2)
