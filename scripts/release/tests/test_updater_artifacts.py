"""Updater archive/signature tests use only synthetic signing commands."""
import base64
import json
import os
from pathlib import Path
import re
import shutil
import subprocess
import tarfile
import unittest
from unittest.mock import patch
from scripts.release import signing, updater_artifacts
from scripts.release.build_macos import sha256
from scripts.release.contract import ReleaseError
from scripts.release.tests import test_archive
from scripts.release.tests.fakes import FakeCommands


NODE_SPEC=json.loads(Path(updater_artifacts.__file__).with_name('toolchains.json').read_text())['node']
NODE_VERSION=NODE_SPEC['version']
NODE_READY=json.dumps(NODE_SPEC,sort_keys=True)
RUST_SPEC=json.loads(Path(updater_artifacts.__file__).with_name('toolchains.json').read_text())['rust']
RUST_VERSION=RUST_SPEC['version']
RUST_READY=json.dumps(RUST_SPEC,sort_keys=True)


class UpdaterArtifactTests(unittest.TestCase):
    def setUp(self):
        self.fixture=test_archive.ArchiveTests();self.fixture.setUp();self.addCleanup(self.fixture.doCleanups)
        app=self.fixture.app
        signature=app/'Contents/_CodeSignature';signature.mkdir()
        (signature/'CodeResources').write_bytes(b'PUBLIC SIGNATURE RESOURCES')
        ticket=app/'Contents/CodeResources';ticket.write_bytes(b'PUBLIC NOTARIZATION TICKET');ticket.chmod(0o644)
        support=app/'Contents/Resources/support';support.mkdir();support.chmod(0o750)
        (support/'data').write_bytes(b'PUBLIC SUPPORT DATA');(support/'data').chmod(0o640)
        (app/'Contents/Resources/current').symlink_to('support')

        self.key='PUBLIC-FIXTURE-UPDATER-KEY';self.password='PUBLIC-FIXTURE-UPDATER-PASSWORD'
        self.tools=self.fixture.root/'tools';self.node_install=self.tools/('node-'+NODE_VERSION)
        (self.node_install/'bin').mkdir(parents=True);(self.node_install/'.ready').write_text(NODE_READY)
        self.node=self.node_install/'bin/node'
        self.node.write_text('#!/bin/sh\nif [ "$1" = "--version" ]; then echo v'+NODE_VERSION+'; exit 0; fi\nexit 0\n')
        self.node.chmod(0o755)
        self.node_version=('v'+NODE_VERSION).encode();self.sign_kwargs=None
        self.rust_install=self.tools/('rust-'+RUST_VERSION)
        (self.rust_install/'bin').mkdir(parents=True);(self.rust_install/'.ready').write_text(RUST_READY)
        self.cargo=self.rust_install/'bin/cargo';self.rustc=self.rust_install/'bin/rustc'
        for binary in [self.cargo,self.rustc]:
            binary.write_text('#!/bin/sh\nexit 0\n');binary.chmod(0o755)
        self.cargo_version=('cargo '+RUST_VERSION+' (fixture)').encode()
        self.verifier_mode='ok';self.verifier_kwargs=None;self.build_kwargs=None
        self.built_files=None;self.built_manifest=None;self.built_cwd=None
        self.source_missing=set();self.source_overrides={};self.source_duplicate=False
        self.source_data={name:b'commit-source:'+name.encode()+b'\n'
                          for name in updater_artifacts.VERIFIER_SOURCES}
        self.source_oids={name:f'{index+1:040x}'
                          for index,name in enumerate(updater_artifacts.VERIFIER_SOURCES)}
        self.build_failure=None;self.run_mode='normal';self.git_calls=[]
        self.env={'MODELROUTER_RELEASE_UPDATER':'1',
                  'TAURI_SIGNING_PRIVATE_KEY':self.key,
                  'TAURI_SIGNING_PRIVATE_KEY_PASSWORD':self.password,
                  'RELEASE_TOOLS_DIR':str(self.tools),
                  'UNRELATED_RELEASE_SECRET':'DO-NOT-FORWARD'}
        self.tauri=self.fixture.root/'tauri'
        self.tauri.write_text('#!/bin/sh\nexit 0\n');self.tauri.chmod(0o755)
        cli=patch.object(updater_artifacts,'TAURI_CLI',self.tauri);cli.start();self.addCleanup(cli.stop)
        self.mode='ok';self.fail_tokens=None
        self.fake=FakeCommands()
        commands=patch.object(signing,'command',self.commands);commands.start();self.addCleanup(commands.stop)
        self.out=self.fixture.root/'release'

    def commands(self,args,**kwargs):
        args=[str(a) for a in args]
        if args[:1]==['git']:
            return self.git(args,kwargs)
        if args[1:]==['--version'] and args[0].endswith('/bin/node'):
            self.fake.calls.append((args,kwargs.get('input')))
            return subprocess.CompletedProcess(args,0,self.node_version,b'')
        if args[1:]==['--version'] and args[0].endswith('/bin/cargo'):
            self.fake.calls.append((args,kwargs.get('input')))
            return subprocess.CompletedProcess(args,0,self.cargo_version,b'')
        if args[1:2]==[str(self.tauri)]:
            self.fake.calls.append((args,kwargs.get('input')))
            return self.sign(args,kwargs)
        if args[1:2]==['build'] and '--example' in args and 'verify_updater' in args:
            return self.build(args,kwargs)
        if args[0].endswith('/debug/examples/verify_updater'):
            return self.verify_updater(args,kwargs)
        if self.fail_tokens and all(token in args for token in self.fail_tokens):
            raise ReleaseError('command_failed')
        accepted={key:value for key,value in kwargs.items() if key in ('input','timeout','max_output')}
        return self.fake(args,**accepted)

    def git(self,args,kwargs):
        self.fake.calls.append((args,kwargs.get('input')))
        self.git_calls.append(args)
        if args[3:4]==['ls-tree']:
            records=[]
            for name in updater_artifacts.VERIFIER_SOURCES:
                if name in self.source_missing:continue
                mode,kind=(b'100644',b'blob')
                mode,kind=self.source_overrides.get(name,(mode,kind))
                oid=self.source_oids.get(name,'0'*40).encode()
                records.append(mode+b' '+kind+b' '+oid+b'\t'+name.encode()+b'\0')
                if self.source_duplicate:records.append(records[-1])
            return subprocess.CompletedProcess(args,0,b''.join(records),b'')
        if args[3:5]==['cat-file','blob']:
            for index,name in enumerate(updater_artifacts.VERIFIER_SOURCES):
                if self.source_oids[name]==args[5]:
                    return subprocess.CompletedProcess(args,0,self.source_data[name],b'')
            raise ReleaseError('command_failed')
        raise AssertionError(args)

    def build(self,args,kwargs):
        self.fake.calls.append((args,kwargs.get('input')))
        self.build_kwargs=kwargs;self.built_cwd=kwargs.get('cwd')
        if self.build_failure=='io':raise OSError('fixture build I/O failure')
        if self.build_failure=='command':
            raise signing.CommandFailed(101,b'fixture compiler failure\n')
        self.built_manifest=Path(args[args.index('--manifest-path')+1])
        tree=self.built_manifest.parents[2]
        self.built_files={name:(tree/name).read_bytes() for name in updater_artifacts.VERIFIER_SOURCES}
        binary=Path(kwargs['env']['CARGO_TARGET_DIR'])/'debug/examples/verify_updater'
        if self.build_failure!='missing-binary':
            binary.parent.mkdir(parents=True,exist_ok=True)
            binary.write_text('#!/bin/sh\nexit 0\n');binary.chmod(0o755)
        return subprocess.CompletedProcess(args,0,b'',b'')

    def verify_updater(self,args,kwargs):
        self.fake.calls.append((args,kwargs.get('input')))
        self.verifier_kwargs=kwargs
        if self.verifier_mode=='io':
            raise OSError('fixture verifier I/O failure')
        if self.verifier_mode=='command-failed':
            raise signing.CommandFailed(1,b'verify_updater_error=updater_verification_failed\n')
        if self.verifier_mode=='no-key':
            raise signing.CommandFailed(1,b'verify_updater_error=updater_pin_unconfigured\n')
        if self.verifier_mode=='garbage':
            raise signing.CommandFailed(1,b'some unrelated failure\n')
        return subprocess.CompletedProcess(args,0,b'verify_updater_ok\n',b'')

    def sign(self,args,kwargs):
        if self.mode=='fail':raise ReleaseError('command_failed')
        self.assertEqual(args[2:4],['signer','sign'])
        version=args[args.index('--app-version')+1]
        self.sign_kwargs=kwargs
        tar=Path(args[-1]);name=tar.name
        if self.mode=='missing':return subprocess.CompletedProcess(args,0,b'',b'')
        file_name='other-'+name if self.mode=='wrong-file' else name
        trusted_version='9.9.9' if self.mode=='wrong-version' else version
        fields=[f'timestamp:{1700000000}',f'file:{file_name}']
        if self.mode!='no-version':fields.append(f'version:{trusted_version}')
        if self.mode=='extra-field':fields.append('extra:1')
        signature_line=base64.b64encode(b'ED'+b'12345678'+b's'*64).decode()
        global_sig=b'g' if self.mode=='short-global' else b'g'*64
        global_line=base64.b64encode(global_sig).decode()
        armored=('untrusted comment: signature from tauri secret key\n'+signature_line+
                 '\ntrusted comment: '+'\t'.join(fields)+'\n'+global_line+'\n')
        encoded='***' if self.mode=='bad-base64' else base64.b64encode(armored.encode()).decode()
        Path(str(tar)+'.sig').write_text(encoded)
        return subprocess.CompletedProcess(args,0,b'',b'')

    def make(self,app=None,out=None,env=None,same_as=None):
        return updater_artifacts.make_updater_artifacts(app or self.fixture.app,
                                                        self.fixture.identity,out or self.out,
                                                        env=self.env if env is None else env,same_as=same_as)

    def test_archive_round_trips_one_signed_root_and_returns_metadata(self):
        result=self.make()
        app=self.fixture.app;version=self.fixture.identity.version
        filename=f'Sluice-{version}-macos-arm64.app.tar.gz'
        self.assertEqual(result,{'filename':filename,'sha256':sha256(self.out/filename),
                                 'size':(self.out/filename).stat().st_size,
                                 'signature_filename':filename+'.sig',
                                 'signature_sha256':sha256(self.out/(filename+'.sig'))})
        self.assertEqual(sorted(path.name for path in self.out.iterdir()),sorted([filename,filename+'.sig']))
        self.assertFalse((self.out/filename).is_symlink());self.assertFalse((self.out/(filename+'.sig')).is_symlink())
        with tarfile.open(self.out/filename) as bundle:
            members=bundle.getmembers()
            self.assertEqual(members[0].name,'Sluice.app');self.assertTrue(members[0].isdir())
            self.assertEqual({m.name.split('/',1)[0] for m in members},{'Sluice.app'})
            self.assertFalse(any(m.name.startswith('/') or m.name.startswith('./') for m in members))
            modes={m.name:m.mode&0o777 for m in members}
            self.assertEqual(modes['Sluice.app/Contents/Resources/support'],0o750)
            self.assertEqual(modes['Sluice.app/Contents/Resources/support/data'],0o640)
            self.assertEqual(modes[f'Sluice.app/Contents/MacOS/{self.fixture.core_name}'],0o755)
            self.assertEqual(modes['Sluice.app/Contents/CodeResources'],0o644)
            self.assertEqual(bundle.extractfile('Sluice.app/Contents/CodeResources').read(),
                             b'PUBLIC NOTARIZATION TICKET')
            self.assertEqual(bundle.extractfile('Sluice.app/Contents/_CodeSignature/CodeResources').read(),
                             b'PUBLIC SIGNATURE RESOURCES')
            for name in [self.fixture.core_name,'sluice-gui']:
                self.assertEqual(bundle.extractfile('Sluice.app/Contents/MacOS/'+name).read(),
                                 (app/'Contents/MacOS'/name).read_bytes())
            link=bundle.getmember('Sluice.app/Contents/Resources/current')
            self.assertEqual(link.type,tarfile.SYMTYPE);self.assertEqual(link.linkname,'support')
        self.assertEqual([path.name for path in self.out.iterdir() if path.name.startswith('updater-stage-')],[])

        signer=[args for args,_ in self.fake.calls if args[1:2]==[str(self.tauri)]]
        self.assertEqual(len(signer),1)
        self.assertEqual(signer[0][:5],[str(self.node),str(self.tauri),'signer','sign','--app-version'])
        self.assertEqual(signer[0][5],version)
        self.assertEqual(Path(signer[0][6]).name,filename)
        self.assertTrue(Path(signer[0][6]).parent.name.startswith('updater-stage-'))
        self.assertNotIn(self.key,' '.join(signer[0]));self.assertNotIn(self.password,' '.join(signer[0]))
        self.assertNotIn(self.key.encode(),(self.out/(filename+'.sig')).read_bytes())
        self.assertNotIn(self.password.encode(),(self.out/(filename+'.sig')).read_bytes())

        self.assertEqual(self.sign_kwargs['cwd'],str(Path(signer[0][6]).parent))
        self.assertEqual(set(self.sign_kwargs['env']),{'PATH','TAURI_SIGNING_PRIVATE_KEY','TAURI_SIGNING_PRIVATE_KEY_PASSWORD'})
        self.assertEqual(self.sign_kwargs['env']['TAURI_SIGNING_PRIVATE_KEY'],self.key)
        self.assertEqual(self.sign_kwargs['env']['TAURI_SIGNING_PRIVATE_KEY_PASSWORD'],self.password)

        verify=[args for args,_ in self.fake.calls
                if args[0]=='/usr/bin/codesign' and '--verify' in args and '--deep' in args and '--strict' in args]
        self.assertEqual(len(verify),2)
        self.assertTrue(any('updater-stage-' in args[-1] and args[-1].endswith('/Sluice.app') for args in verify))
        self.assertEqual(len([args for args,_ in self.fake.calls if args[:3]==['xcrun','stapler','validate']]),2)
        self.assertEqual(len([args for args,_ in self.fake.calls if args[:2]==['/usr/sbin/spctl','--assess']]),2)

        build=[args for args,_ in self.fake.calls if args[0]==str(self.cargo) and args[1:2]==['build']]
        run=[args for args,_ in self.fake.calls if args[0].endswith('/debug/examples/verify_updater')]
        self.assertEqual((len(build),len(run)),(1,1))
        self.assertEqual(build[0][1:4],['build','--locked','--offline'])
        self.assertTrue(any('updater-stage-' in argument and argument.endswith(filename)
                            for argument in run[0]))
        self.assertNotIn(self.key,' '.join(build[0]+run[0]))
        self.assertNotIn('TAURI_SIGNING_PRIVATE_KEY',self.build_kwargs['env'])
        self.assertNotIn('TAURI_SIGNING_PRIVATE_KEY',self.verifier_kwargs['env'])
        self.assertNotIn(self.password,str(self.build_kwargs['env'])+str(self.verifier_kwargs['env']))

    def test_verifier_runs_before_either_final_file_is_published(self):
        real=self.verify_updater;seen=[]
        def verify(args,kwargs):
            seen.append([path.name for path in self.out.iterdir()
                         if path.name.startswith('Sluice-')])
            return real(args,kwargs)
        with patch.object(self,'verify_updater',side_effect=verify):self.make()
        self.assertEqual(seen,[[]])

    def test_existing_artifact_or_signature_is_never_overwritten(self):
        filename=f'Sluice-{self.fixture.identity.version}-macos-arm64.app.tar.gz'
        for index,name in enumerate([filename,filename+'.sig']):
            with self.subTest(name=name):
                out=self.fixture.root/('existing-'+str(index));out.mkdir()
                target=out/name;target.write_bytes(b'OLD');self.fake.calls.clear()
                with self.assertRaisesRegex(ReleaseError,'updater_output_exists'):self.make(out=out)
                self.assertEqual(target.read_bytes(),b'OLD')
                self.assertEqual([args for args,_ in self.fake.calls if args[1:2]==[str(self.tauri)]],[])
                self.assertEqual([path.name for path in out.iterdir() if path.name.startswith('updater-stage-')],[])
        out=self.fixture.root/'existing-symlink';out.mkdir();target=out/filename
        target.symlink_to(out/'missing');self.fake.calls.clear()
        with self.assertRaisesRegex(ReleaseError,'updater_output_exists'):self.make(out=out)
        self.assertTrue(target.is_symlink());self.assertFalse((out/'missing').exists())
        self.assertEqual([args for args,_ in self.fake.calls if args[1:2]==[str(self.tauri)]],[])

    def test_signer_key_and_cli_failures_publish_nothing(self):
        cases=[('signer',lambda:patch.object(self,'mode','fail')),('key',self._remove_key),('cli',self._remove_cli)]
        for index,(name,prepare) in enumerate(cases):
            with self.subTest(case=name),prepare():
                out=self.fixture.root/('failure-'+str(index));out.mkdir();(out/'keep').write_text('KEEP')
                self.fake.calls.clear()
                with self.assertRaises(ReleaseError):self.make(out=out)
                self.assertEqual(sorted(path.name for path in out.iterdir()),['keep'])
                self.assertEqual((out/'keep').read_text(),'KEEP')
                signer=[args for args,_ in self.fake.calls if args[1:2]==[str(self.tauri)]]
                self.assertEqual(len(signer),1 if name=='signer' else 0,msg=name)

    def _remove_key(self):
        return patch.dict(self.env,{'TAURI_SIGNING_PRIVATE_KEY':'','TAURI_SIGNING_PRIVATE_KEY_PATH':''})

    def _remove_cli(self):
        return patch.object(updater_artifacts,'TAURI_CLI',self.fixture.root/'missing-tauri')

    def test_malformed_or_mismatched_signature_is_rejected_before_publication(self):
        filename=f'Sluice-{self.fixture.identity.version}-macos-arm64.app.tar.gz'
        cases={'missing':'updater_signature_missing','wrong-file':'updater_signature_invalid',
               'wrong-version':'updater_signature_invalid','no-version':'updater_signature_invalid',
               'extra-field':'updater_signature_invalid','bad-base64':'updater_signature_invalid',
               'short-global':'updater_signature_invalid'}
        for index,(mode,code) in enumerate(cases.items()):
            with self.subTest(mode=mode):
                out=self.fixture.root/('signature-'+str(index));self.mode=mode
                with self.assertRaisesRegex(ReleaseError,code):self.make(out=out)
                self.assertEqual([path.name for path in out.iterdir()],[])
                self.mode='ok'

    def test_unpacked_tree_differences_are_rejected(self):
        def change_content(app):(app/'Contents/Resources/icon.icns').write_bytes(b'changed')
        def change_mode(app):(app/'Contents/Resources/support/data').chmod(0o600)
        def change_link(app):
            link=app/'Contents/Resources/current';link.unlink();link.symlink_to('MacOS',target_is_directory=True)
        def add_file(app):(app/'Contents/Resources/extra').write_bytes(b'extra')
        mutations={'content':change_content,'mode':change_mode,'link':change_link,'extra':add_file}
        real=updater_artifacts._unpack
        for index,(name,mutation) in enumerate(mutations.items()):
            with self.subTest(mutation=name):
                out=self.fixture.root/('tree-'+str(index))
                def unpack(archive,destination,mutation=mutation):
                    real(archive,destination);mutation(destination/'Sluice.app')
                with patch.object(updater_artifacts,'_unpack',side_effect=unpack):
                    with self.assertRaisesRegex(ReleaseError,'updater_archive_mismatch'):self.make(out=out)
                self.assertEqual([path.name for path in out.iterdir()],[])

    def test_packaged_copy_must_be_the_same_final_app(self):
        packaged=self.fixture.root/'packaged';shutil.copytree(self.fixture.app,packaged,symlinks=True)
        result=self.make(same_as=packaged)
        self.assertEqual(result['filename'],f'Sluice-{self.fixture.identity.version}-macos-arm64.app.tar.gz')
        (packaged/'Contents/Resources/icon.icns').write_bytes(b'changed')
        out=self.fixture.root/'different';out.mkdir()
        with self.assertRaisesRegex(ReleaseError,'updater_archive_mismatch'):self.make(out=out,same_as=packaged)
        self.assertEqual([path.name for path in out.iterdir()],[])

    def test_pinned_toolchain_must_be_present_exact_and_executable(self):
        def check(name,env,code):
            out=self.fixture.root/('toolchain-'+name);out.mkdir();(out/'keep').write_text('KEEP')
            self.fake.calls.clear()
            with self.assertRaisesRegex(ReleaseError,code):self.make(out=out,env=env)
            self.assertEqual(sorted(path.name for path in out.iterdir()),['keep'])
            self.assertEqual([args for args,_ in self.fake.calls if args[1:2]==[str(self.tauri)]],[])
        check('missing',{**self.env,'RELEASE_TOOLS_DIR':str(self.fixture.root/'absent')},'updater_toolchain_missing')
        self.node_install.joinpath('.ready').write_text(NODE_READY+'\n')
        check('ready',dict(self.env),'updater_toolchain_mismatch')
        self.node_install.joinpath('.ready').write_text(NODE_READY)
        self.node_version=b'v0.0.0\n'
        check('version',dict(self.env),'updater_toolchain_mismatch')
        self.node_version=('v'+NODE_VERSION).encode()
        self.node.chmod(0o644)
        check('mode',dict(self.env),'updater_toolchain_invalid')
        self.node.chmod(0o755)
        self.node.unlink();self.node.symlink_to(self.fixture.root/'foreign-node')
        check('link',dict(self.env),'updater_toolchain_invalid')

    def test_pinned_toolchain_is_discovered_under_derived_data(self):
        derived=self.fixture.root/'DerivedData';tools=derived/'project/Build/tools'
        for source in [self.node_install,self.rust_install]:
            destination=tools/source.name;destination.parent.mkdir(parents=True,exist_ok=True)
            shutil.copytree(source,destination,symlinks=True)
        env={key:value for key,value in self.env.items() if key!='RELEASE_TOOLS_DIR'}
        env['CI_DERIVED_DATA_PATH']=str(derived)
        self.env=env
        self.assertEqual(self.make()['filename'],f'Sluice-{self.fixture.identity.version}-macos-arm64.app.tar.gz')

    def test_cargo_is_required_for_the_explicit_updater(self):
        def link_cargo(tools):
            path=tools/self.rust_install.name/'bin/cargo'
            path.unlink();path.symlink_to(self.fixture.root/'foreign-cargo')
        cases=[
            ('missing',lambda tools:shutil.rmtree(tools/self.rust_install.name),'updater_toolchain_missing'),
            ('ready',lambda tools:(tools/self.rust_install.name/'.ready').write_text(RUST_READY+'\n'),'updater_toolchain_mismatch'),
            ('mode',lambda tools:(tools/self.rust_install.name/'bin/cargo').chmod(0o644),'updater_toolchain_invalid'),
            ('rustc',lambda tools:(tools/self.rust_install.name/'bin/rustc').unlink(),'updater_toolchain_missing'),
            ('link',link_cargo,'updater_toolchain_invalid'),
        ]
        for index,(name,mutate,code) in enumerate(cases):
            with self.subTest(case=name):
                tools=self.fixture.root/('tools-'+name);tools.mkdir()
                shutil.copytree(self.node_install,tools/self.node_install.name)
                shutil.copytree(self.rust_install,tools/self.rust_install.name)
                mutate(tools)
                out=self.fixture.root/('cargo-'+str(index));out.mkdir();(out/'keep').write_text('KEEP')
                self.fake.calls.clear()
                with self.assertRaisesRegex(ReleaseError,code):
                    self.make(out=out,env={**self.env,'RELEASE_TOOLS_DIR':str(tools)})
                self.assertEqual(sorted(path.name for path in out.iterdir()),['keep'])
                self.assertEqual([args for args,_ in self.fake.calls if args[1:2]==[str(self.tauri)]],[])
        self.cargo_version=b'cargo 0.0.0\n'
        try:
            out=self.fixture.root/'cargo-version';out.mkdir()
            with self.assertRaisesRegex(ReleaseError,'updater_toolchain_mismatch'):
                self.make(out=out)
            self.assertEqual([args for args,_ in self.fake.calls if args[1:2]==[str(self.tauri)]],[])
        finally:
            self.cargo_version=('cargo '+RUST_VERSION+' (fixture)').encode()

    def test_private_key_file_is_read_without_exposing_its_path(self):
        reference=self.fixture.root/'updater.key';reference.write_text(self.key+'\n');reference.chmod(0o600)
        env={key:value for key,value in self.env.items() if key!='TAURI_SIGNING_PRIVATE_KEY'}
        env['TAURI_SIGNING_PRIVATE_KEY_PATH']=str(reference)
        self.env=env
        self.make()
        signer=[args for args,_ in self.fake.calls if args[1:2]==[str(self.tauri)]]
        self.assertEqual(len(signer),1)
        self.assertNotIn(str(reference),' '.join(signer[0]))
        self.assertEqual(self.sign_kwargs['env']['TAURI_SIGNING_PRIVATE_KEY'],self.key)
        self.assertNotIn('TAURI_SIGNING_PRIVATE_KEY_PATH',self.sign_kwargs['env'])

    def test_invalid_private_key_sources_fail_before_any_command(self):
        reference=self.fixture.root/'updater.key';reference.write_text(self.key);reference.chmod(0o600)
        def check(name,env,code):
            out=self.fixture.root/('key-'+name);out.mkdir()
            self.fake.calls.clear()
            with self.assertRaisesRegex(ReleaseError,code):self.make(out=out,env=env)
            self.assertEqual([path.name for path in out.iterdir()],[])
            self.assertEqual(self.fake.calls,[])
        check('ambiguous',{**self.env,'TAURI_SIGNING_PRIVATE_KEY':self.key,'TAURI_SIGNING_PRIVATE_KEY_PATH':str(reference)},'updater_signing_key_ambiguous')
        check('missing',{**self.env,'TAURI_SIGNING_PRIVATE_KEY':'','TAURI_SIGNING_PRIVATE_KEY_PATH':str(self.fixture.root/'absent')},'updater_signing_key_unreadable')
        reference.chmod(0o644)
        check('group',{**self.env,'TAURI_SIGNING_PRIVATE_KEY':'','TAURI_SIGNING_PRIVATE_KEY_PATH':str(reference)},'updater_signing_key_not_private')
        reference.chmod(0o600)
        link=self.fixture.root/'updater-link.key';link.symlink_to(reference)
        check('symlink',{**self.env,'TAURI_SIGNING_PRIVATE_KEY':'','TAURI_SIGNING_PRIVATE_KEY_PATH':str(link)},'updater_signing_key_unreadable')
        check('newline',{**self.env,'TAURI_SIGNING_PRIVATE_KEY':'line\nbreak'},'updater_signing_key_invalid')
        check('empty',{**self.env,'TAURI_SIGNING_PRIVATE_KEY':'','TAURI_SIGNING_PRIVATE_KEY_PATH':''},'updater_signing_key_missing')

    def test_only_an_explicit_request_selects_updater_assets(self):
        self.assertTrue(updater_artifacts.configured({'MODELROUTER_RELEASE_UPDATER':'1','TAURI_SIGNING_PRIVATE_KEY':'key'}))
        self.assertTrue(updater_artifacts.configured({'MODELROUTER_RELEASE_UPDATER':'1','TAURI_SIGNING_PRIVATE_KEY_PATH':'/key'}))
        self.assertFalse(updater_artifacts.configured({}))
        self.assertFalse(updater_artifacts.configured({'MODELROUTER_RELEASE_UPDATER':'0'}))
        self.assertFalse(updater_artifacts.configured({'TAURI_SIGNING_PRIVATE_KEY':'','TAURI_SIGNING_PRIVATE_KEY_PATH':''}))
        with self.assertRaisesRegex(ReleaseError,'updater_request_required'):
            updater_artifacts.configured({'TAURI_SIGNING_PRIVATE_KEY':'key'})
        with self.assertRaisesRegex(ReleaseError,'updater_request_required'):
            updater_artifacts.configured({'MODELROUTER_RELEASE_UPDATER':'0','TAURI_SIGNING_PRIVATE_KEY_PATH':'/key'})
        with self.assertRaisesRegex(ReleaseError,'updater_request_invalid'):
            updater_artifacts.configured({'MODELROUTER_RELEASE_UPDATER':'true'})

    def _candidate_worktree(self):
        candidate=self.fixture.root/'candidate-worktree'
        for name in updater_artifacts.VERIFIER_SOURCES:
            target=candidate/name;target.parent.mkdir(parents=True,exist_ok=True)
            target.write_bytes((updater_artifacts.REPO/name).read_bytes())
        pin=b'fixture candidate updater public pin\n'
        (candidate/updater_artifacts.PUBLIC_KEY_SOURCE).write_bytes(pin)
        node={**NODE_SPEC,'url':'https://fixture.invalid/node'}
        rust={**RUST_SPEC,'url':'https://fixture.invalid/rust'}
        (candidate/'scripts/release/toolchains.json').write_text(
            json.dumps({'node':node,'rust':rust},sort_keys=True))
        cli=candidate/'apps/gui/node_modules/@tauri-apps/cli/tauri.js'
        cli.parent.mkdir(parents=True,exist_ok=True);cli.write_text('#!/bin/sh\nexit 0\n');cli.chmod(0o755)
        tools=self.fixture.root/'candidate-tools'
        for name,spec,relative,observed in [
                ('node',node,'bin/node','v'+node['version']),
                ('rust',rust,'bin/cargo','cargo '+rust['version']+' (fixture)')]:
            install=tools/(name+'-'+spec['version']);binary=install/relative
            binary.parent.mkdir(parents=True);(install/'.ready').write_text(json.dumps(spec,sort_keys=True))
            binary.write_text('#!/bin/sh\nif [ "$1" = "--version" ]; then echo '+observed+'; exit 0; fi\nexit 0\n')
            binary.chmod(0o755)
        rustc=tools/('rust-'+rust['version'])/'bin/rustc';rustc.write_text('#!/bin/sh\nexit 0\n');rustc.chmod(0o755)
        return candidate,cli,tools,pin

    def test_candidate_worktree_binds_signer_toolchains_and_native_pin(self):
        candidate,cli,tools,pin=self._candidate_worktree()
        self.tauri=cli.resolve()
        self.env={**self.env,'SLUICE_CANDIDATE_ROOT':str(candidate),'RELEASE_TOOLS_DIR':str(tools)}
        self.make()
        self.assertEqual(self.built_files[updater_artifacts.PUBLIC_KEY_SOURCE],pin)
        self.assertNotEqual(pin,(updater_artifacts.REPO/updater_artifacts.PUBLIC_KEY_SOURCE).read_bytes())
        signer=[args for args,_ in self.fake.calls if args[1:2]==[str(self.tauri)]]
        self.assertEqual(len(signer),1)
        self.assertEqual(signer[0][0],str(tools/('node-'+NODE_VERSION)/'bin/node'))

    def test_verify_staged_reads_exact_blobs_from_the_candidate_worktree(self):
        candidate,_,tools,_=self._candidate_worktree()
        calls=self._verify_staged(env={'RELEASE_TOOLS_DIR':str(tools),
                                       'SLUICE_CANDIDATE_ROOT':str(candidate)})
        ls=[args for args in calls if args[3:4]==['ls-tree']]
        self.assertEqual(len(ls),1)
        self.assertEqual(ls[0][2],str(candidate.resolve()))
        self.assertEqual(self.built_files,self.source_data)

    def test_verifier_failure_never_publishes_signer_output(self):
        filename=f'Sluice-{self.fixture.identity.version}-macos-arm64.app.tar.gz'
        for index,mode in enumerate(['command-failed','no-key','garbage']):
            with self.subTest(mode=mode):
                out=self.fixture.root/('verifier-'+str(index));self.verifier_mode=mode
                self.fake.calls.clear()
                with self.assertRaises(ReleaseError) as caught:self.make(out=out)
                expected={'command-failed':'updater_verification_failed','no-key':'updater_pin_unconfigured',
                          'garbage':'updater_verification_failed'}[mode]
                self.assertEqual(caught.exception.code,expected)
                self.assertEqual([path.name for path in out.iterdir() if path.name.startswith('Sluice-')],[])
                signer=[args for args,_ in self.fake.calls if args[1:2]==[str(self.tauri)]]
                build=[args for args,_ in self.fake.calls if args[0]==str(self.cargo) and args[1:2]==['build']]
                run=[args for args,_ in self.fake.calls if args[0].endswith('/debug/examples/verify_updater')]
                self.assertEqual((len(signer),len(build),len(run)),(1,1,1))
                self.assertIn('--locked',build[0])
                self.assertIn('--offline',build[0])
                self.assertNotIn(self.key,' '.join(build[0]+run[0]))
                self.assertNotIn('TAURI_SIGNING_PRIVATE_KEY',self.build_kwargs['env'])
                self.assertNotIn('TAURI_SIGNING_PRIVATE_KEY',self.verifier_kwargs['env'])
                self.assertNotIn(self.password,str(self.build_kwargs['env'])+str(self.verifier_kwargs['env']))
                self.verifier_mode='ok'

    def test_explicit_request_without_key_or_pin_aborts_before_packaging(self):
        without_key={key:value for key,value in self.env.items()
                     if key not in ('TAURI_SIGNING_PRIVATE_KEY','TAURI_SIGNING_PRIVATE_KEY_PATH')}
        with self.assertRaisesRegex(ReleaseError,'updater_signing_key_missing'):
            updater_artifacts.require_ready(without_key)
        self.verifier_mode='no-key'
        with self.assertRaisesRegex(ReleaseError,'updater_pin_unconfigured'):
            updater_artifacts.require_ready(dict(self.env))
        self.verifier_mode='ok'

    def test_verifier_environment_excludes_signer_credentials(self):
        self.make()
        self.assertIsNotNone(self.build_kwargs);self.assertIsNotNone(self.verifier_kwargs)
        build=self.build_kwargs['env'];run=self.verifier_kwargs['env']
        self.assertEqual(build['RUSTC'],str(self.rustc))
        self.assertNotIn('TAURI_SIGNING_PRIVATE_KEY',build)
        self.assertNotIn('TAURI_SIGNING_PRIVATE_KEY_PASSWORD',build)
        self.assertNotIn('UNRELATED_RELEASE_SECRET',build)
        self.assertTrue(build['PATH'].startswith(str(self.cargo.parent)+':'))
        self.assertTrue(build['CARGO_TARGET_DIR'])
        self.assertFalse(Path(build['CARGO_TARGET_DIR']).is_relative_to(updater_artifacts.REPO))
        self.assertTrue(build['CARGO_HOME'])
        self.assertFalse(Path(build['CARGO_HOME']).is_relative_to(updater_artifacts.REPO))
        self.assertEqual((build['CARGO_NET_OFFLINE'],build['RUSTFLAGS']),('true',''))
        self.assertEqual(set(run),{'PATH','LC_ALL'})
        verifier=[args for args,_ in self.fake.calls
                  if args[0]==str(self.cargo) and args[1:2]==['build']]
        self.assertEqual(len(verifier),1)
        self.assertIn('--locked',verifier[0])
        self.assertIn('--offline',verifier[0])
        self.assertEqual(verifier[0][1:4],['build','--locked','--offline'])

    def _verify_staged(self,env=None,identity=None):
        archive=self.fixture.root/'staged.tar.gz';archive.write_bytes(b'archive bytes')
        signature=self.fixture.root/'staged.tar.gz.sig';signature.write_bytes(b'signature bytes')
        self.fake.calls.clear();self.git_calls.clear()
        updater_artifacts.verify_staged(archive,signature,identity or self.fixture.identity,
                                        {'RELEASE_TOOLS_DIR':str(self.tools)} if env is None else env)
        return self.git_calls

    def test_verify_staged_compiles_offline_from_the_exact_commit_blobs(self):
        calls=self._verify_staged()
        ls=[args for args in calls if args[3:4]==['ls-tree']]
        self.assertEqual(len(ls),1)
        self.assertEqual(ls[0][4:7],['-z',self.fixture.identity.commit,'--'])
        self.assertEqual(tuple(ls[0][7:]),updater_artifacts.VERIFIER_SOURCES)
        self.assertFalse([args for args in calls if args[3:4]==['diff']])
        cat=[args for args in calls if args[3:5]==['cat-file','blob']]
        self.assertEqual(len(cat),len(updater_artifacts.VERIFIER_SOURCES))
        # Only the commit blobs are compiled, not same-named live files.
        self.assertEqual(self.built_files,self.source_data)
        for name in self.source_data:
            self.assertNotEqual(self.source_data[name],(updater_artifacts.REPO/name).read_bytes())
        self.assertIsNotNone(self.built_manifest)
        self.assertFalse(self.built_manifest.is_relative_to(updater_artifacts.REPO))
        self.assertEqual(self.built_cwd,'/')
        build=[args for args,_ in self.fake.calls
               if args[0]==str(self.cargo) and args[1:2]==['build']]
        self.assertEqual(len(build),1)
        self.assertEqual(build[0][1:4],['build','--locked','--offline'])
        self.assertIn('--example',build[0]);self.assertIn('verify_updater',build[0])
        self.assertNotIn('apps/gui/src-tauri/Cargo.toml',build[0])
        run=[args for args,_ in self.fake.calls if args[0].endswith('/debug/examples/verify_updater')]
        self.assertEqual(len(run),1)
        self.assertEqual(run[0][-4:],[str((self.fixture.root/'staged.tar.gz').absolute()),
                                      str((self.fixture.root/'staged.tar.gz.sig').absolute()),
                                       '0.1.0-beta.1',
                                       'Sluice-0.1.0-beta.1-macos-arm64.app.tar.gz'])

    def test_verify_staged_ignores_cargo_config_in_the_temp_ancestor(self):
        ancestor=self.fixture.root.resolve()
        config=ancestor/'.cargo';config.mkdir()
        (config/'config.toml').write_text('[build]\nrustc-wrapper = "/usr/bin/false"\n')
        env={'RELEASE_TOOLS_DIR':os.path.relpath(self.tools)}
        with patch.object(updater_artifacts.tempfile,'tempdir',str(ancestor)):
            self._verify_staged(env=env)
        self.assertTrue(self.built_manifest.is_relative_to(ancestor))
        self.assertFalse(Path(self.built_cwd).is_relative_to(ancestor))
        for observed,expected in [(self._builds()[0][0],self.cargo),
                                  (self.build_kwargs['env']['RUSTC'],self.rustc)]:
            path=Path(observed)
            self.assertTrue(path.is_absolute() and path.samefile(expected))

    def test_verify_staged_refuses_existing_or_unreadable_root_cargo_config(self):
        entry=self.fixture.root/'root-cargo'
        entry.symlink_to(self.fixture.root/'missing')
        real=os.lstat
        for error in (None,PermissionError('fixture access denied')):
            with self.subTest(error=error):
                def lstat(path,*args,**kwargs):
                    if Path(path)==Path('/.cargo'):
                        if error is not None:raise error
                        path=entry
                    return real(path,*args,**kwargs)
                with patch.object(updater_artifacts.os,'lstat',side_effect=lstat):
                    with self.assertRaisesRegex(ReleaseError,'updater_verifier_cwd_unsafe'):
                        self._verify_staged()
                self.assertEqual(self._builds(),[])

    def test_verify_staged_refuses_an_unsupported_cargo_host(self):
        with patch.object(updater_artifacts.sys,'platform','unsupported'):
            with self.assertRaisesRegex(ReleaseError,'updater_verifier_cwd_unsafe'):
                self._verify_staged()
        self.assertEqual(self._builds(),[])

    def test_verify_staged_needs_no_signing_key_or_packaging_request(self):
        env={'RELEASE_TOOLS_DIR':str(self.tools),'UNRELATED_RELEASE_SECRET':'DO-NOT-FORWARD'}
        self._verify_staged(env=env)
        run=[args for args,_ in self.fake.calls if args[0].endswith('/debug/examples/verify_updater')]
        self.assertEqual(len(run),1)
        self.assertNotIn('TAURI_SIGNING_PRIVATE_KEY',self.verifier_kwargs['env'])
        self.assertNotIn('UNRELATED_RELEASE_SECRET',self.verifier_kwargs['env'])
        self.assertNotIn('UNRELATED_RELEASE_SECRET',self.build_kwargs['env'])

    def _builds(self):
        return [args for args,_ in self.fake.calls
                if args[1:2]==['build'] and '--example' in args and 'verify_updater' in args]

    def test_verify_staged_refuses_missing_or_non_regular_commit_inputs(self):
        def missing():self.source_missing.add('scripts/release/Cargo.lock')
        def symlink():self.source_overrides['apps/gui/src-tauri/examples/verify_updater.rs']=(b'120000',b'blob')
        def tree():self.source_overrides['scripts/release/Cargo.toml']=(b'040000',b'tree')
        def submodule():self.source_overrides['scripts/release/Cargo.lock']=(b'160000',b'commit')
        def duplicate():self.source_duplicate=True
        for name,change in [('missing',missing),('symlink',symlink),('tree',tree),
                            ('submodule',submodule),('duplicate',duplicate)]:
            with self.subTest(case=name):
                self.source_missing=set();self.source_overrides={};self.source_duplicate=False
                change()
                self.fake.calls.clear()
                with self.assertRaisesRegex(ReleaseError,'updater_source_mismatch'):
                    self._verify_staged()
                self.assertEqual(self._builds(),[])
        self.source_missing=set();self.source_overrides={};self.source_duplicate=False

    def test_verify_staged_refuses_an_unsafe_or_non_commit_source(self):
        unsafe=(*updater_artifacts.VERIFIER_SOURCES,'../outside')
        with patch.object(updater_artifacts,'VERIFIER_SOURCES',unsafe):
            with self.assertRaisesRegex(ReleaseError,'updater_source_mismatch'):
                self._verify_staged()
        class Foreign:
            version=self.fixture.identity.version
            commit='not-a-commit'
        with self.assertRaisesRegex(ReleaseError,'updater_source_mismatch'):
            self._verify_staged(identity=Foreign())
        self.assertEqual(self._builds(),[])

    def test_verifier_build_or_local_io_failures_are_fixed_release_errors(self):
        self.build_failure='io'
        with self.assertRaisesRegex(ReleaseError,'updater_verifier_io_failed'):self._verify_staged()
        self.build_failure='missing-binary'
        with self.assertRaisesRegex(ReleaseError,'updater_verification_failed'):self._verify_staged()
        self.build_failure='command'
        with self.assertRaisesRegex(ReleaseError,'updater_verification_failed'):self._verify_staged()
        self.build_failure=None;self.verifier_mode='io'
        with self.assertRaisesRegex(ReleaseError,'updater_verifier_io_failed'):self._verify_staged()
        self.verifier_mode='ok'
        with patch.object(updater_artifacts.tempfile,'mkdtemp',side_effect=OSError('fixture')):
            with self.assertRaisesRegex(ReleaseError,'updater_verifier_io_failed'):self._verify_staged()
        real=updater_artifacts.shutil.rmtree
        def cleanup(path,*args,**kwargs):
            if Path(path).name.startswith('updater-verifier-'):
                raise OSError('fixture cleanup failure')
            return real(path,*args,**kwargs)
        with patch.object(updater_artifacts.shutil,'rmtree',side_effect=cleanup):
            with self.assertRaisesRegex(ReleaseError,'updater_verifier_io_failed'):self._verify_staged()

    def test_staging_io_failure_is_a_fixed_release_error(self):
        out=self.fixture.root/'release-file';out.write_text('NOT A DIRECTORY')
        self.fake.calls.clear()
        with self.assertRaisesRegex(ReleaseError,'updater_staging_io_failed'):self.make(out=out)
        self.assertEqual([args for args,_ in self.fake.calls if args[1:2]==[str(self.tauri)]],[])

    def test_standalone_lock_matches_the_app_lock_for_every_shared_crate(self):
        def packages(path):
            result={}
            for block in path.read_text().split('[[package]]')[1:]:
                name=re.search(r'^name = "(.*)"',block,re.M)
                version=re.search(r'^version = "(.*)"',block,re.M)
                checksum=re.search(r'^checksum = "(.*)"',block,re.M)
                if name:result.setdefault(name.group(1),set()).add(
                    (version.group(1) if version else None,
                     checksum.group(1) if checksum else None))
            return result
        app=packages(updater_artifacts.REPO/'apps/gui/src-tauri/Cargo.lock')
        standalone=packages(updater_artifacts.REPO/'scripts/release/Cargo.lock')
        shared=set(standalone)-{'sluice-release-verifier'}
        self.assertTrue(shared)
        for name in sorted(shared):
            with self.subTest(crate=name):
                self.assertIn(name,app)
                self.assertTrue(standalone[name]<=app[name],
                                (name,standalone[name],app[name]))
        manifest=(updater_artifacts.REPO/'scripts/release/Cargo.toml').read_text()
        for name in ['base64','libc','minisign-verify','serde']:
            self.assertRegex(manifest,r'(?m)^'+re.escape(name)+r'\s*=.*"=\d+\.\d+\.\d+"')

    def test_stage_cleanup_failure_removes_owned_publication_and_reports(self):
        filename=f'Sluice-{self.fixture.identity.version}-macos-arm64.app.tar.gz'
        real=updater_artifacts.shutil.rmtree
        def cleanup(path,*args,**kwargs):
            if Path(path).name.startswith('updater-stage-'):
                raise OSError('fixture cleanup failure')
            return real(path,*args,**kwargs)
        with patch.object(updater_artifacts.shutil,'rmtree',side_effect=cleanup):
            with self.assertRaisesRegex(ReleaseError,'updater_stage_cleanup_failed'):self.make()
        self.assertFalse((self.out/filename).exists())
        self.assertFalse((self.out/(filename+'.sig')).exists())
        self.assertTrue(any(path.name.startswith('updater-stage-') for path in self.out.iterdir()))

    def test_original_signer_failure_is_not_masked_by_stage_cleanup_failure(self):
        self.mode='fail'
        real=updater_artifacts.shutil.rmtree
        def cleanup(path,*args,**kwargs):
            if Path(path).name.startswith('updater-stage-'):
                raise OSError('fixture cleanup failure')
            return real(path,*args,**kwargs)
        with patch.object(updater_artifacts.shutil,'rmtree',side_effect=cleanup):
            with self.assertRaisesRegex(ReleaseError,'command_failed'):self.make()

    def test_publication_race_removes_only_the_owned_tar(self):
        filename=f'Sluice-{self.fixture.identity.version}-macos-arm64.app.tar.gz'
        signature=self.out/(filename+'.sig')
        real=updater_artifacts._publish
        def publish(staged,final):
            if final.name.endswith('.sig'):final.write_bytes(b'FOREIGN')
            return real(staged,final)
        with patch.object(updater_artifacts,'_publish',side_effect=publish):
            with self.assertRaisesRegex(ReleaseError,'updater_output_exists'):self.make()
        self.assertEqual(signature.read_bytes(),b'FOREIGN')
        self.assertFalse((self.out/filename).exists())
        self.assertEqual([path.name for path in self.out.iterdir() if path.name.startswith('updater-stage-')],[])

    def test_apple_verification_failures_publish_nothing(self):
        cases=[('/usr/bin/codesign','--verify'),('xcrun','stapler','validate'),('/usr/sbin/spctl','--assess')]
        for index,tokens in enumerate(cases):
            with self.subTest(tokens=tokens):
                out=self.fixture.root/('verify-'+str(index));out.mkdir();(out/'keep').write_text('KEEP')
                self.fail_tokens=tokens
                with self.assertRaisesRegex(ReleaseError,'command_failed'):self.make(out=out)
                self.assertEqual(sorted(path.name for path in out.iterdir()),['keep'])
                self.assertEqual((out/'keep').read_text(),'KEEP')
                self.assertEqual([args for args,_ in self.fake.calls if args[1:2]==[str(self.tauri)]],[])
                self.fail_tokens=None


if __name__=='__main__':
    unittest.main()
