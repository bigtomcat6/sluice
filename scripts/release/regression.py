"""Resumable local release regression. Cloud never calls this entry."""
import argparse
import contextlib
import fcntl
import hashlib
import json
import os
from pathlib import Path
import platform
import signal
import subprocess
import sys
import tempfile
import time
from . import build_macos
from .contract import ReleaseError
from .github import EXTERNAL_REGRESSION_CONTEXT,EXTERNAL_REGRESSION_CREATOR


def clean_commit(repo):
    head=subprocess.check_output(['git','rev-parse','HEAD'],cwd=repo,text=True).strip()
    if subprocess.check_output(['git','status','--porcelain','--untracked-files=all'],cwd=repo,text=True).strip():
        raise ReleaseError('regression_checkout_dirty')
    return head


@contextlib.contextmanager
def _work_lock(work):
    with (work/'lock').open('a') as lock:
        try:fcntl.flock(lock,fcntl.LOCK_EX|fcntl.LOCK_NB)
        except BlockingIOError:raise ReleaseError('regression_already_running') from None
        try:yield
        finally:fcntl.flock(lock,fcntl.LOCK_UN)


class Evidence:
    """Same-commit gate receipts, keyed by the full command identity."""

    def __init__(self,repo,work,tools,context,check_source,force=()):
        self.repo=repo;self.work=work;self.tools=tools;self.context=context
        self.check_source=check_source;self.force=set(force)
        self.target_sha=context.get('commit')

    def key(self,args,cwd,env):
        binaries={str(path):'$'+name for name,path in self.tools.items()}
        def normalize(value):
            if isinstance(value,(list,tuple)):
                return [normalize(item) for item in value]
            return binaries.get(str(value),str(value))
        # A one-command gate records the command itself, exactly as the
        # committed entry always has; multi-command gates record the ordered
        # list. Normalize every level so moving --tools-dir cannot change it.
        command=normalize(args[0] if len(args)==1 and isinstance(args[0],(list,tuple)) else args)
        # The entry supplies a fixed private HOME/TMPDIR/PATH. Keep every
        # caller-selectable test setting in the evidence identity.
        settings={k:env[k] for k in ['CGO_ENABLED','GOMAXPROCS','GOFLAGS','GOTOOLCHAIN',
                  'GOOS','GOARCH','LANG','LC_ALL','TZ'] if k in env}
        value={'context':self.context,'command':command,
               'cwd':str(cwd.relative_to(self.repo)),'environment':settings}
        return hashlib.sha256(json.dumps(value,sort_keys=True).encode()).hexdigest()

    def _artifacts(self,paths):
        recorded=[]
        try:
            for path in paths:
                path=Path(path)
                if path.is_symlink() or not path.is_file():return None
                recorded.append({'path':str(path.relative_to(self.repo)),
                                 'sha256':build_macos.sha256(path)})
        except (OSError,ValueError):return None
        return recorded

    def reuse(self,name,args,cwd,env,artifacts=()):
        self.check_source()
        if name in self.force:return False
        receipt,log=build_macos.receipt_paths(self.work,name)
        if receipt.is_symlink() or log.is_symlink():return False
        expected=self._artifacts(artifacts)
        if artifacts and expected is None:return False
        try:
            if receipt.stat().st_size>16384:return False
            record=json.loads(receipt.read_text())
            return (isinstance(record,dict) and record.get('exit')==0
                    and record.get('key')==self.key(args,cwd,env)
                    and record.get('log_sha256')==build_macos.sha256(log)
                    and (not artifacts or record.get('artifacts')==expected))
        except (OSError,ValueError):return False

    def invalidate(self,name):
        receipt,_=build_macos.receipt_paths(self.work,name)
        receipt.unlink(missing_ok=True)

    def record(self,name,args,cwd,env,artifacts=()):
        self.check_source()
        receipt,log=build_macos.receipt_paths(self.work,name)
        record={'exit':0,'context':self.context,
                'key':self.key(args,cwd,env),
                'log_sha256':build_macos.sha256(log)}
        if artifacts:
            recorded=self._artifacts(artifacts)
            if recorded is None:raise ReleaseError('regression_artifact_missing')
            record['artifacts']=recorded
        receipt.parent.mkdir(mode=0o700,exist_ok=True)
        with tempfile.NamedTemporaryFile(mode='w',dir=receipt.parent,delete=False) as stream:
            json.dump(record,stream,sort_keys=True);temporary=Path(stream.name)
        temporary.replace(receipt)


def _interrupt(signum,frame):
    raise KeyboardInterrupt


def _terminate_on_signals():
    for sig in (signal.SIGTERM,signal.SIGHUP):
        try:signal.signal(sig,_interrupt)
        except (OSError,ValueError):pass


GH_RETRY_ATTEMPTS=3
GH_RETRY_TIMEOUT_SECONDS=30
GH_RETRY_BACKOFF_SECONDS=(1,2)


def _gh_api(args,*,input=None,text=False):
    """Run one bounded gh API call; transient CLI or network failures retry."""
    for attempt in range(1,GH_RETRY_ATTEMPTS+1):
        try:
            return subprocess.run(['gh','api',*args],input=input,text=text,
                                  stdout=subprocess.PIPE,check=True,
                                  timeout=GH_RETRY_TIMEOUT_SECONDS)
        except (subprocess.CalledProcessError,subprocess.TimeoutExpired,OSError):
            if attempt==GH_RETRY_ATTEMPTS:raise
            delays=GH_RETRY_BACKOFF_SECONDS
            time.sleep(delays[min(attempt-1,len(delays)-1)])


def status_identity():
    return _gh_api(['user','--jq','.login'],text=True).stdout.strip()


def record_status(commit,state):
    payload={'state':state,'context':EXTERNAL_REGRESSION_CONTEXT,
             'description':'Local release regression '+state}
    _gh_api(['--method','POST','repos/bigtomcat6/sluice/statuses/'+commit,
             '--input','-','--silent'],input=json.dumps(payload).encode())


def _status_record_failed():
    print(json.dumps({'status':'failed','code':'regression_status_record_failed'}),flush=True)


def _record_status(commit,state):
    """Record one status; report an exhausted upload without changing the state."""
    try:record_status(commit,state)
    except (subprocess.CalledProcessError,subprocess.TimeoutExpired,OSError):
        _status_record_failed();return False
    return True


def darwin_device_width_supported(value):
    """The fixed-descriptor facts expect Darwin's signed 32-bit dev_t.

    lifecycle_fixed_descriptors.local_fact encodes st_dev as uint32 after
    proving it is the signed 32-bit value Darwin reports. CPython 3.12+ instead
    sign-extends that value into unsigned 64-bit, so the same real descriptor
    fails 61 attestation fixtures with `device_width` before any product
    behavior runs. Accept the documented interpreter's value and refuse an
    interpreter that cannot report it.
    """
    return -(2**31)<=value<2**32


def main():
    parser=argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--repo',type=Path,default=Path.cwd())
    parser.add_argument('--work',type=Path,required=True,help='Persistent evidence directory outside the checkout')
    parser.add_argument('--tools-dir',type=Path,help='Existing pinned toolchain cache')
    parser.add_argument('--gate',action='append',choices=build_macos.MACOS_REGRESSION_GATES,help='Run only these missing gates; default: all')
    parser.add_argument('--rerun',action='store_true',help='Ignore passes for the selected gates')
    parser.add_argument('--record-status',action='store_true',help='Record the complete result on GitHub; never publishes a release')
    args=parser.parse_args()
    _terminate_on_signals()
    if sys.platform!='darwin' or platform.machine()!='arm64':raise ReleaseError('regression_requires_macos_arm64')
    if not darwin_device_width_supported(os.stat(os.devnull).st_dev):
        raise ReleaseError('regression_python_device_width')
    repo=args.repo.resolve();work=args.work.resolve()
    actual=Path(subprocess.check_output(['git','rev-parse','--show-toplevel'],cwd=repo,text=True).strip()).resolve()
    if repo!=actual:raise ReleaseError('regression_repository_root_required')
    if work==repo or work.is_relative_to(repo):raise ReleaseError('regression_work_inside_checkout')
    commit=clean_commit(repo)
    def check_source():
        if clean_commit(repo)!=commit:raise ReleaseError('regression_source_changed')
    work.mkdir(parents=True,exist_ok=True,mode=0o700)
    if work.stat().st_uid!=os.geteuid() or work.stat().st_mode & 0o077:
        raise ReleaseError('regression_work_not_private')
    with _work_lock(work):
        manifest=repo/'scripts/release/toolchains.json'
        tools=build_macos.ensure_toolchains(manifest,args.tools_dir or work/'tools')
        context={'commit':commit,'toolchains':json.loads(manifest.read_text()),
                 'system':[sys.platform,platform.mac_ver()[0],platform.release(),platform.machine(),sys.version],
                 'runner':{name:build_macos.sha256(Path(__file__).with_name(name))
                           for name in ['regression.py','build_macos.py']}}
        for name in ['home','tmp']:(work/name).mkdir(mode=0o700,exist_ok=True)
        env={'HOME':str(work/'home'),'TMPDIR':str(work/'tmp'),
             'PATH':':'.join(str(tools[name].parent) for name in ['node','rust','go','bun_gui'])+':/usr/bin:/bin:/usr/sbin:/sbin',
             'LANG':'en_US.UTF-8','TZ':'UTC','GOTOOLCHAIN':'local','GOFLAGS':'-mod=readonly',
             'ROUTER_COMMIT':commit}
        # Ignored node_modules must match the committed locks before any
        # result is reused; bun x must never resolve an unpinned test tool.
        for name,directory in [('bun_root',repo),('bun_gui',repo/'apps/gui')]:
            build_macos._run_logged([str(tools[name]),'install','--frozen-lockfile'],
                                    cwd=directory,env=env)
        selected=args.gate or build_macos.MACOS_REGRESSION_GATES
        evidence=Evidence(repo,work,tools,context,check_source,selected if args.rerun else ())
        if args.record_status:
            try:login=status_identity()
            except (subprocess.CalledProcessError,subprocess.TimeoutExpired,OSError):
                _status_record_failed();raise SystemExit(1) from None
            if login.lower()!=EXTERNAL_REGRESSION_CREATOR:raise ReleaseError('regression_status_account_mismatch')
            if not _record_status(commit,'pending'):raise SystemExit(1)
        try:
            result=build_macos.verify_release(repo,tools,work,env,selected=selected,evidence=evidence)
        except BaseException:
            # Only the regression itself can turn an earlier pending record into
            # failure. A status upload failure below must never do that.
            if args.record_status:_record_status(commit,'failure')
            raise
        if args.record_status:
            if result['status']!='passed':raise ReleaseError('regression_incomplete')
            if not _record_status(commit,'success'):raise SystemExit(1)
        print(json.dumps(result),flush=True)


if __name__=='__main__':
    try:main()
    except ReleaseError as error:
        print(json.dumps({'status':'failed','code':error.code}));raise SystemExit(1)
