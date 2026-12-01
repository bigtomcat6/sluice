"""Fixed-SHA synthetic collection. No source-tree discovery or historical runtime."""
import hashlib
import importlib.machinery
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import zipfile

MODULE = Path(__file__).resolve().parents[1]
ROOT = MODULE.parents[1]
PRIVATE = ROOT / "dist/hard-audit-v3-private"
SHA = "818b01d01cd65ecb6dd4a530961bceba400d634e"
MODULE_NAMES = ("__init__", "cj2", "crypto", "errors", "instrument", "launcher", "provider", "runtime", "schema", "schemas_v2", "seal", "synthetic_child", "timeutil", "verifier", "wire")
FAMILIES = {"cj2":25,"wire":19,"schema":29,"crypto":16,"verifier":48,"seal":20,"negative":11,"isolation":15,"property":3,"provider":33,"final_residuals":34}
SOURCE_PATHS = tuple("tools/hard-audit-v2/haiv2/"+n+".py" for n in MODULE_NAMES) + tuple("tests/hard-audit-v2/"+n+".py" for n in ("conftest", "_fixtures", *("test_"+f for f in FAMILIES)))

def provenance():
    p = json.loads((MODULE/"reference/provenance.json").read_bytes())
    if p["python_sha"] != SHA or tuple(r["path"] for r in p["source_files"]) != SOURCE_PATHS:
        raise ValueError("REFERENCE_PROVENANCE_MISMATCH")
    return p

def oracle_inputs():
    p = provenance()
    pins = json.loads((PRIVATE/"task-1-bootstrap.json").read_bytes())
    python = Path(pins["oracle_python"])
    if hashlib.sha256(python.resolve(strict=True).read_bytes()).hexdigest() != p["oracle"]["executable_sha256"]:
        raise ValueError("ORACLE_PIN_MISMATCH")
    site = Path(pins["oracle_site"])
    if not site.is_absolute():
        raise ValueError("ORACLE_SITE_NOT_ABSOLUTE")
    files = {}
    for wheel in p["oracle"]["wheels"]:
        artifact = PRIVATE/"task-1-wheels"/wheel["name"]
        if hashlib.sha256(artifact.read_bytes()).hexdigest() != wheel["sha256"]:
            raise ValueError("ORACLE_ARTIFACT_MISMATCH")
        # Verify exact wheel-listed imports/native code, not a directory hash.
        with zipfile.ZipFile(artifact) as z:
            for name in z.namelist():
                if name.endswith("/") or name.endswith(".dist-info/RECORD"):
                    continue
                if Path(name).is_absolute() or ".." in Path(name).parts:
                    raise ValueError("ORACLE_ARTIFACT_PATH")
                if (site/name).read_bytes() != z.read(name):
                    raise ValueError("ORACLE_INSTALLED_INPUT_MISMATCH")
                path = (site/name).resolve(strict=True)
                if not path.is_relative_to(site.resolve()):
                    raise ValueError("ORACLE_INSTALLED_PATH_MISMATCH")
                digest = hashlib.sha256(z.read(name)).hexdigest()
                if path in files and files[path] != digest:
                    raise ValueError("ORACLE_WHEEL_MAPPING_CONFLICT")
                files[path] = digest
    return python, site, files

def oracle():
    return str(oracle_inputs()[0])

def bind_oracle(snapshot):
    """Both -I -S workers import only authenticated sources/native wheel members.

    CPython/stdlib remain test-bootstrap metadata, NOT a paid runtime closure.
    No addsitedir, .pth, sitecustomize, bytecode or pytest rewriting is used.
    """
    python, site, files = oracle_inputs()
    if not sys.flags.isolated or not sys.flags.no_site or Path(sys.executable).resolve() != python.resolve():
        raise ValueError("ORACLE_STARTUP_NOT_ISOLATED")
    for row in provenance()["source_files"]:
        path = snapshot/row["path"]
        if path.resolve(strict=True) != path:
            raise ValueError("ORACLE_SNAPSHOT_PATH_MISMATCH")
        files[path] = row["sha256"]
    def checked(path):
        raw = path.read_bytes()
        if hashlib.sha256(raw).hexdigest() != files[path]:
            raise ValueError("ORACLE_EXECUTED_INPUT_MISMATCH")
        return raw
    for path in files: checked(path)
    class SourceOnly(importlib.machinery.SourceFileLoader):
        def get_code(self, fullname):
            path = Path(self.path).resolve()
            return compile(checked(path), str(path), "exec", dont_inherit=True)
    def stdlib(path):
        return path.is_relative_to(Path(sys.base_prefix).resolve()) and "site-packages" not in path.parts and path.suffix != ".pyc"
    class AuthenticatedImports:
        def find_spec(self, fullname, path=None, target=None):
            spec = importlib.machinery.PathFinder.find_spec(fullname, path, target)
            if spec is None: return None
            if not spec.origin or spec.origin in ("built-in", "frozen"):
                raise ValueError("ORACLE_UNLISTED_IMPORT")
            origin = Path(spec.origin).resolve()
            if origin in files:
                checked(origin)
                if origin.suffix == ".py": spec.loader = SourceOnly(fullname,str(origin))
                elif not isinstance(spec.loader,importlib.machinery.ExtensionFileLoader):
                    raise ValueError("ORACLE_UNLISTED_LOADER")
            elif not stdlib(origin):
                raise ValueError("ORACLE_UNLISTED_IMPORT")
            return spec
    sys.meta_path[sys.meta_path.index(importlib.machinery.PathFinder)] = AuthenticatedImports()
    sys.path[:0] = [str(snapshot/"tools/hard-audit-v2"),str(snapshot/"tests/hard-audit-v2"),str(site)]
    sys.dont_write_bytecode = True
    def finish():
        loaded = []
        helpers = {Path(__file__).resolve(), (MODULE/"reference/differential.py").resolve(), (MODULE/"reference/contract.py").resolve()}
        for name, module in tuple(sys.modules.items()):
            file = getattr(module,"__file__",None)
            if not file or str(file).startswith("<"): continue
            path = Path(file).resolve()
            if path in files:
                checked(path)
                loaded.append({"module":name,"file":str(path),"sha256":files[path],"input_kind":"SOURCE_ONLY" if path.suffix == ".py" else "WHEEL_NATIVE"})
            elif path not in helpers and not stdlib(path):
                raise ValueError("ORACLE_IMPORT_OUTSIDE_AUTHENTICATED_INPUTS")
        for path in files: checked(path)
        (snapshot/"oracle-loaded.json").write_text(json.dumps({"scope":"TEST_ONLY_NOT_PAID_CPYTHON_CLOSURE","site":str(site),"loaded_inputs":loaded},indent=2)+"\n")
    return finish

def fresh_snapshot():
    p = provenance()
    root = Path(tempfile.mkdtemp(prefix="task-1-snapshot-", dir=PRIVATE))
    hashes = {}
    for row in p["source_files"]:
        path = row["path"]
        raw = subprocess.check_output(["/usr/bin/git", "cat-file", "blob", SHA+":"+path], cwd=ROOT, env={"PATH":"/usr/bin:/bin"})
        digest = hashlib.sha256(raw).hexdigest()
        if digest != row["sha256"]:
            raise ValueError("REFERENCE_BLOB_MISMATCH")
        dst = root/path
        dst.parent.mkdir(mode=0o700, parents=True, exist_ok=True)
        with dst.open("xb") as f: f.write(raw)
        dst.chmod(0o600)
        hashes[path] = digest
    return root, hashes

def fresh_env(root):
    for name in ("home", "tmp"):
        (root/name).mkdir(mode=0o700)
    return {"PATH":"/usr/bin:/bin","HOME":str(root/"home"),"TMPDIR":str(root/"tmp"),"LANG":"C","LC_ALL":"C","PYTEST_DISABLE_PLUGIN_AUTOLOAD":"1","PYTHONDONTWRITEBYTECODE":"1","PYTHONNOUSERSITE":"1","PYTHONHASHSEED":"0"}

def worker(snapshot, output):
    snapshot = Path(snapshot)
    finish = bind_oracle(snapshot)
    import pytest
    config = snapshot/"pytest-empty.ini"
    with config.open("xb") as f: f.write(b"")
    class Inventory:
        def pytest_collection_finish(self, session):
            output.write_text(json.dumps([i.nodeid for i in session.items]))
    args = ["-c", str(config), "--assert=plain", "--collect-only", "-q", "-p", "no:cacheprovider", "-o", "addopts=", "-o", "pythonpath=", "--rootdir", str(snapshot), "--confcutdir", str(snapshot/"tests/hard-audit-v2")]
    args += [str(snapshot/"tests/hard-audit-v2"/("test_"+f+".py")) for f in FAMILIES]
    code = pytest.main(args, plugins=[Inventory()])
    finish()
    return code

def collect():
    python = oracle()
    snapshot, hashes = fresh_snapshot()
    output = snapshot/"node-ids.json"
    cmd = [python,"-I","-S",str(Path(__file__).resolve()),"--snapshot-worker",str(snapshot),str(output)]
    result = subprocess.run(cmd, cwd=snapshot, env=fresh_env(snapshot), stdout=subprocess.PIPE, stderr=subprocess.STDOUT)
    (snapshot/"collection.log").write_bytes(result.stdout)
    if result.returncode:
        sys.stdout.buffer.write(result.stdout)
        raise ValueError("REFERENCE_COLLECTION_FAILED")
    nodes = json.loads(output.read_bytes())
    counts = {f:sum(n.startswith("tests/hard-audit-v2/test_"+f+".py::") for n in nodes) for f in FAMILIES}
    if len(nodes) != 253 or len(set(nodes)) != 253 or counts != FAMILIES:
        raise ValueError("REFERENCE_COLLECTION_COUNT_MISMATCH")
    evidence = {"python_sha":SHA,"file_hashes":hashes,"node_ids":nodes,"family_counts":counts,"total":253}
    (PRIVATE/"task-1-collection.json").write_text(json.dumps(evidence, indent=2)+"\n")
    return evidence

if __name__ == "__main__":
    if len(sys.argv) == 4 and sys.argv[1] == "--snapshot-worker":
        sys.exit(worker(sys.argv[2],Path(sys.argv[3])))
    if len(sys.argv) != 1: sys.exit(2)
    try:
        c = collect()
        print(json.dumps({"status":"COLLECTED","total":c["total"],"family_counts":c["family_counts"]}))
    except (ValueError, OSError, KeyError) as e:
        print(json.dumps({"status":"BLOCKED","code":str(e) if isinstance(e,ValueError) else "ORACLE_PROVENANCE_MISSING"})); sys.exit(2)
