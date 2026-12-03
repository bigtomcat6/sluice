"""External macOS command boundary for package-state tests; never reads real keys."""
import json
import plistlib
from pathlib import Path
import shlex
import shutil
import subprocess


class FakeCommands:
    def __init__(self):
        self.calls=[]; self.team='TESTTEAM01'; self.timestamp=True; self.expired=False
        self.status='Accepted'; self.cancel=False; self.detach_failure=False; self.corrupt=False
        self.app=None; self.submissions=0
        # macOS 26 create-keychain leaves the user search list unchanged; delete
        # removes its entry. A signing identity is only found in a keychain on
        # that list, so tests model the list explicitly.
        self.search_list=['/fixture/login.keychain-db']; self.keychain=None
        self.search_states=[]; self.ignore_search_list_update=False

    def _search_line(self,parts):
        operation=parts[0]
        if operation=='create-keychain':self.keychain=Path(parts[-1])
        elif operation=='delete-keychain':
            self.keychain=None
            self.search_list=[p for p in self.search_list if p!=parts[-1]]

    def __call__(self,args,*,input=None,timeout=60,max_output=262144,env=None):
        from scripts.release.contract import ReleaseError
        from scripts.release.signing import CommandFailed
        args=[str(a) for a in args];self.calls.append((args,input))
        out=b'';err=b''
        if args[0]=='/usr/bin/security' and '-i' in args:
            self._search_line(shlex.split(input.decode()))
        elif args[0]=='/usr/bin/security' and 'find-identity' in args:
            out=('  1) '+'A'*40+' "Developer ID Application: Fixture (TESTTEAM01)"\n').encode()
        elif args[0]=='/usr/bin/security' and 'find-certificate' in args:out=b'PUBLIC FIXTURE CERTIFICATE'
        elif args[0]=='/usr/bin/security' and 'delete-keychain' in args:self._search_line(args[1:])
        elif Path(args[0]).name=='keychain-search-list':
            operation,keychain=args[1:]
            if self.ignore_search_list_update and operation=='add':raise CommandFailed(2,b'PRIVATE FIXTURE')
            self.search_list=[p for p in self.search_list if p!=keychain]
            if operation=='add':self.search_list.insert(0,keychain)
        elif 'x509' in args:
            if self.expired and '-checkend' in args:raise ReleaseError('command_failed')
            out=('sha1 Fingerprint='+':'.join(['AA']*20)+'\nsubject=CN=Developer ID Application: Fixture,OU=TESTTEAM01\n').encode()
        elif args[0]=='/usr/bin/codesign':
            if '--force' in args:self.search_states.append((args[-1],list(self.search_list)))
            if '--entitlements' in args and '--display' in args:out=plistlib.dumps({})
            elif '--display' in args:
                err=('Authority=Developer ID Application: Fixture\nTeamIdentifier='+self.team+'\nflags=0x10000(runtime)\n'+('Timestamp=Oct 25, 2026\n' if self.timestamp else '')).encode()
            elif '--verify' in args and self.corrupt:raise ReleaseError('command_failed')
            elif '--force' in args and args[-1].endswith('.app'):self.app=Path(args[-1])
        elif 'notarytool' in args:
            if 'submit' in args:
                self.submissions+=1;out=json.dumps({'id':f'00000000-0000-0000-0000-{self.submissions:012d}','status':'In Progress'}).encode()
            elif 'info' in args:
                if self.cancel:raise KeyboardInterrupt()
                out=json.dumps({'id':args[args.index('info')+1],'status':self.status}).encode()
        elif 'stapler' in args and 'staple' in args and args[-1].endswith('.dmg'):
            with Path(args[-1]).open('ab') as stream:stream.write(b'-stapled')
        elif 'stapler' in args and 'staple' in args and args[-1].endswith('.app'):
            ticket=Path(args[-1])/'Contents/CodeResources'
            ticket.write_bytes(b'PUBLIC NOTARIZATION TICKET');ticket.chmod(0o664)
        elif args[0]=='/usr/bin/hdiutil':
            if 'create' in args:Path(args[-1]).write_bytes(b'DMG')
            elif 'attach' in args:
                mount=Path(args[args.index('-mountpoint')+1]);shutil.copytree(self.app,mount/'Sluice.app')
                out=plistlib.dumps({'system-entities':[{'dev-entry':'/dev/disk999s1','mount-point':str(mount)}]})
            elif 'detach' in args:
                if self.detach_failure:raise ReleaseError('command_failed')
                shutil.rmtree(Path(args[-1])/'Sluice.app')
        elif args[0]=='/usr/bin/ditto' and '-c' in args:Path(args[-1]).write_bytes(b'ZIP')
        return subprocess.CompletedProcess(args,0,out,err)
