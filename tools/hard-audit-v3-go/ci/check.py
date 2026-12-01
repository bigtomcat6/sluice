"""Fixed nested-module dispatcher. Bootstrap handles are private, not env discovery."""
import hashlib
import json
import os
from pathlib import Path
import stat
import subprocess
import sys
import tempfile

MODULE = Path(__file__).resolve().parents[1]
PRIVATE = MODULE.parents[1] / "dist/hard-audit-v3-private"

def trusted_dir(path):
    for p in (path, *path.parents):
        s = p.lstat()
        if not stat.S_ISDIR(s.st_mode) or s.st_mode & 0o022 or s.st_uid not in (0, os.getuid()):
            raise ValueError("UNTRUSTED_PARENT")

def run(args):
    if Path.cwd() != MODULE:
        raise ValueError("NESTED_MODULE_CWD_REQUIRED")
    if not args:
        raise ValueError("FIXED_VERB_REQUIRED")
    verb, *rest = args
    packages = ("./...", "./internal/testfixture", "./internal/contract", "./internal/verify", "./internal/seal", "./internal/launch", "./internal/native", "./internal/buildproof", "./cmd/haiv-verify", "./cmd/haiv-seal")
    if verb == "unit":
        if not rest or rest[0] not in packages or len(rest) not in (1, 3):
            raise ValueError("FIXED_PACKAGE_REQUIRED")
        if len(rest) == 3 and (rest[1] != "-run" or rest[2] not in ("^TestFixtureIdentities$", "^TestFixtureIntegrity$", "^TestFixtureMutations$", "^TestCJ2$", "^TestWire$", "^TestCJ2Properties$", "^TestContractDifferential$", "^TestSchemaClosure$", "^TestRegistryTrust$", "^TestFullProfiles$", "^TestExternalAnchors$", "^TestLedgerContinuity$", "^TestProviderAuthority$", "^TestClockBoundary$", "^TestEd25519Compatibility$", "^TestSemanticReport$", "^TestReportClosed$", "^TestConcurrentVerify$", "^TestPanicFixedCode$", "^TestDifferentialProjection$", "^TestCalendar$", "^TestReportIdentity$", "^TestCLITransport$", "^TestSealCustody$", "^TestSealPublication$", "^TestLaunchCustody$", "^TestLaunchEnvironment$", "^TestLaunchProtocol$", "^TestClosureCompleteness$", "^TestReproComparison$", "^TestRuntimeGate$", "^TestCoverageBijective$", "^TestPacketScope$")):
            raise ValueError("FIXED_TEST_FLAGS_REQUIRED")
        cmd = ["test", "-count=1"] + (["-v"] if len(rest) == 3 else []) + rest
    elif verb == "vet" and not rest:
        cmd = ["vet", "./..."]
    elif verb == "build" and not rest:
        # Separate implemented graphs; no launcher output until Task7.
        cmd = ["build", "-a", "-trimpath", "-buildvcs=false", "-buildmode=exe", "-ldflags=-buildid=", "-o", "VERIFIER_OUTPUT", "./cmd/haiv-verify"]
    elif verb == "fuzz" and not rest:
        for name in ("CJ2", "Wire", "Bundle"):
            package="./internal/verify" if name=="Bundle" else "./internal/contract"
            cmd = ["test", package, "-run", "^$", "-fuzz", "^Fuzz"+name+"$", "-fuzztime=30s", "-parallel=1"]
            code = run_go("fuzz-"+name, cmd)
            if code: return code
        print(json.dumps({"status":"PASS","scope":"PURE_CONTRACT_AND_VERIFIER","fuzz_targets":3,"seconds_each":30,"parallel":1}))
        return 0
    elif verb in ("collect", "differential", "differential-contract") and not rest:
        trusted_dir(PRIVATE)
        worker = "contract" if verb == "differential-contract" else verb
        result = subprocess.run(["/usr/bin/python3", "-I", str(MODULE/"reference"/(worker+".py"))], env={"PATH":"/usr/bin:/bin"}, cwd=MODULE)
        return result.returncode
    else:
        tasks = {"race":8,"build":5,"closure":8,"repro":8,"fuzz":2,"differential":4,"runtime":9,"packet":10,"validate":10}
        if verb in tasks and (not rest or verb == "runtime" and rest in (["darwin-arm64"], ["linux-amd64"])):
            print(json.dumps({"status":"BLOCKED", "code":f"TASK_{tasks[verb]}_NOT_IMPLEMENTED"}, sort_keys=True)); return 2
        raise ValueError("FIXED_VERB_REQUIRED")
    return run_go(verb, cmd)

def run_go(verb, cmd, return_output=False):
    trusted_dir(PRIVATE)
    pins = json.loads((PRIVATE / "task-1-bootstrap.json").read_bytes())
    go = Path(pins["go_bin"])
    if not go.is_absolute() or go.is_symlink() or hashlib.sha256(go.read_bytes()).hexdigest() != pins["go_sha256"]:
        raise ValueError("GO_PIN_MISMATCH")
    # Tool acquisition/complete closure is Task8. Task1 authenticates the fixed
    # driver handle; the exclusive build-root parent, not Homebrew, is writable
    # only by the controller. Do not claim a complete toolchain closure here.
    if go.parent.parent != Path(pins["goroot"]) or go.stat().st_mode & 0o022:
        raise ValueError("GO_ROOT_MISMATCH")
    root = Path(tempfile.mkdtemp(prefix="task-2-go-" if verb.startswith("fuzz-") else "task-1-go-", dir=PRIVATE))
    for name in ("build-a", "build-b", "home", "tmp", "cache", "gopath"):
        (root / name).mkdir(mode=0o700)
    env = {"PATH":"/usr/bin:/bin", "GOWORK":"off", "GOTOOLCHAIN":"local", "GOENV":"off", "GOPROXY":"off", "GOSUMDB":"off", "CGO_ENABLED":"0", "GOFLAGS":"", "GOEXPERIMENT":"", "GOOS":"darwin", "GOARCH":"arm64", "GOARM64":"v8.0", "GOROOT":pins["goroot"], "HOME":str(root/"home"), "TMPDIR":str(root/"tmp"), "GOCACHE":str(root/"cache"), "GOPATH":str(root/"gopath"), "GOTRACEBACK":"none"}
    if verb == "unit": cmd.insert(1,"-json")
    if verb == "build": cmd[cmd.index("VERIFIER_OUTPUT")] = str(root/"build-a/haiv-verify")
    (root/"command.json").write_text(json.dumps({"argv":[str(go),*cmd],"cwd":str(MODULE),"environment":env},indent=2)+"\n")
    result = subprocess.run([str(go), *cmd], env=env, cwd=MODULE, stdout=subprocess.PIPE, stderr=subprocess.STDOUT)
    (root / "output.log").write_bytes(result.stdout)
    if verb == "build" and result.returncode == 0:
        binary=root/"build-a/haiv-verify"
        measured=subprocess.run([str(go),"version","-m",str(binary)],env=env,cwd=MODULE,stdout=subprocess.PIPE,stderr=subprocess.STDOUT)
        metadata=measured.stdout.decode("utf-8")
        if measured.returncode or "go1.24.5" not in metadata or "CGO_ENABLED=0" not in metadata or "-buildmode=exe" not in metadata:
            raise ValueError("VERIFIER_BUILD_METADATA_MISMATCH")
        proof={"binary":str(binary),"binary_sha256":hashlib.sha256(binary.read_bytes()).hexdigest(),"buildinfo":metadata,"scope":"VERIFIER_TEST_BUILD_ONLY_NOT_CLOSURE"}
        (PRIVATE/"task-5-build.json").write_text(json.dumps(proof,indent=2)+"\n")
        seal_binary=root/"build-b/haiv-seal"
        seal_cmd=cmd.copy()
        seal_cmd[seal_cmd.index("-o")+1]=str(seal_binary)
        seal_cmd[-1]="./cmd/haiv-seal"
        (root/"command-seal.json").write_text(json.dumps({"argv":[str(go),*seal_cmd],"cwd":str(MODULE),"environment":env},indent=2)+"\n")
        seal_result=subprocess.run([str(go),*seal_cmd],env=env,cwd=MODULE,stdout=subprocess.PIPE,stderr=subprocess.STDOUT)
        (root/"seal-build.log").write_bytes(seal_result.stdout)
        if seal_result.returncode:
            sys.stdout.buffer.write(seal_result.stdout)
            return seal_result.returncode
        measured=subprocess.run([str(go),"version","-m",str(seal_binary)],env=env,cwd=MODULE,stdout=subprocess.PIPE,stderr=subprocess.STDOUT)
        metadata=measured.stdout.decode("utf-8")
        if measured.returncode or "go1.24.5" not in metadata or "CGO_ENABLED=0" not in metadata or "-buildmode=exe" not in metadata:
            raise ValueError("SEALER_BUILD_METADATA_MISMATCH")
        seal_proof={"binary":str(seal_binary),"binary_sha256":hashlib.sha256(seal_binary.read_bytes()).hexdigest(),"buildinfo":metadata,"scope":"SEALER_TEST_BUILD_ONLY_NOT_CLOSURE"}
        (PRIVATE/"task-6-build.json").write_text(json.dumps(seal_proof,indent=2)+"\n")
        print(json.dumps({"status":"PASS","scope":"SEPARATE_VERIFIER_SEALER_TEST_BUILDS_NOT_CLOSURE","binary_sha256":proof["binary_sha256"],"cgo_enabled":0,"sealer":{"binary_sha256":seal_proof["binary_sha256"],"scope":seal_proof["scope"],"cgo_enabled":0},"remaining":{"haiv-runtime-launch":"TASK_7_NOT_IMPLEMENTED"}},sort_keys=True))
        return 0
    if verb == "unit": (PRIVATE/"go-unit-latest.jsonl").write_bytes(result.stdout)
    if verb == "unit" and result.returncode == 0:
        events = [json.loads(line) for line in result.stdout.splitlines()]
        if any(e.get("Action") == "skip" and e.get("Test") for e in events) or not any(e.get("Action") == "pass" and e.get("Test") for e in events):
            print(json.dumps({"status":"BLOCKED","code":"GO_ASSERTION_NOT_EXECUTED"})); return 2
    if verb == "unit":
        for line in result.stdout.splitlines():
            try:
                event = json.loads(line)
                sys.stdout.write(event.get("Output",""))
            except ValueError: sys.stdout.buffer.write(line+b"\n")
    else: sys.stdout.buffer.write(result.stdout)
    return (result.returncode, result.stdout) if return_output else result.returncode

if __name__ == "__main__":
    try:
        sys.exit(run(sys.argv[1:]))
    except (ValueError, OSError, KeyError) as e:
        print(json.dumps({"status":"BLOCKED", "code":str(e) if isinstance(e, ValueError) else "BOOTSTRAP_MISSING_OR_INVALID"}, sort_keys=True))
        sys.exit(2)
