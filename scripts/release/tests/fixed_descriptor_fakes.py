"""Pure fixture setup: real owned files/pipes, injected process/kernel facts.

No subprocess, DarwinIdentity, SuspendedCodeSign, App or public libproc call.
These fakes supply unit boundaries only and never establish native admission.
"""
import os
from pathlib import Path
import uuid
from scripts.release import live_core_upgrade as live
from scripts.release import lifecycle_fixed_descriptors as fixed


class FixedFixture:
    def __init__(self,guardian,runtime=None):
        self.guardian=guardian;self.root=guardian.root;self.owned=[];self.plans=[];self.children={};self.sequence=0
        if runtime is None:
            if 'unit-runtime' not in self.root.directories:self.root.mkdir('unit-runtime')
            runtime=self.root.path/'unit-runtime'
        if 'controls' not in self.root.directories:self.root.mkdir('controls')
        self.runtime=Path(runtime)
        self.relative=str(self.runtime.relative_to(self.root.path))
        self.binding_relative=self.relative+'/.lifecycle-fixture.json'
        if self.binding_relative in self.root.files:
            self.binding_raw=self.root.read(self.binding_relative)
        else:
            identity=fixed.root_identity(self.runtime,self.root.directories[self.relative])
            self.binding_raw=live.encoded({'schema_version':1,'test':True,'build_mode':live.MODE,
                'nonce':self.root.nonce,'trial_root':str(self.root.path),'home':str(self.root.path),
                'runtime_root':str(self.runtime),'config_path':str(self.root.path/'config.toml'),
                'state_dir':str(self.root.path/'state'),'device':identity['device'],'inode':identity['inode'],'uid':identity['uid']})
            self.root.write(self.binding_relative,self.binding_raw)
        self.binding_sha256=live.digest(self.binding_raw)
        source_name='compiled-source-manifest.json' if 'compiled-source-manifest.json' in self.root.files else self.relative+'/unit-source-manifest.json'
        if source_name not in self.root.files:self.root.write(source_name,b'unit-only-source-manifest')
        self.source_sha256=live.digest(self.root.read(source_name))
        guardian._fd_attestor.snapshot=self.snapshot
    def scope(self,role):
        return {'kind':'bootstrap_describe' if role=='bootstrap_describe' else 'runtime_actor',
                'outer_root':fixed.root_identity(self.root.path,self.root.fd),
                'runtime_root':fixed.root_identity(self.runtime,self.root.directories[self.relative])}
    def bind(self,plan,identifier=None):
        identifier=identifier or uuid.uuid4().hex
        self.sequence+=1;path=self.relative+'/unit-output-'+str(self.sequence)
        self.root.write(path,b'');parent,leaf=self.root.parts(path)
        stdin=fixed.OwnedFD.open_null();self.owned.append(stdin)
        output=fixed.OwnedFD.open(leaf,os.O_WRONLY|os.O_NOFOLLOW|os.O_CLOEXEC,dir_fd=parent);self.owned.append(output)
        notification=None
        if plan['role'].startswith('gui_'):
            reader,notification=fixed.OwnedFD.pipe();self.owned.extend((reader,notification))
            os.set_blocking(reader.fd,False);os.set_blocking(notification.fd,False)
        bundle=fixed.FixedStdio(stdin,output,output,notification)
        meta=self.guardian._prepare_fixed(bundle,plan,self.scope(plan['role']),identifier)
        result=dict(plan,fd_plan_sha256=meta['fd_plan_sha256'])
        self.plans.append(self.guardian._fixed_pending[identifier][1])
        return identifier,result,meta
    def entry(self,plan,identifier,peer):
        self.children[peer['pid']]=self.guardian._fixed_pending[identifier][1]
        return {**{k:plan[k] for k in ('role','executable','raw_sha256','source_tree_sha256','binding_sha256',
                'policy_sha256','argv_sha256','env_sha256','fd_plan_sha256')},
                'local_fixed':fixed.expected_local(self.guardian._fixed_pending[identifier][1])}
    def inspection_context(self,raw,requesting_launch_id=None):
        return {'kind':'bootstrap_describe','runtime_root':self.scope('bootstrap_describe')['runtime_root'],
                'binding_sha256':self.binding_sha256,'source_tree_sha256':self.source_sha256,
                'requesting_launch_id':self.root.nonce}
    forged_pipe_handle=None
    def snapshot(self,request):
        plans=[value[1] for value in self.guardian._fixed_pending.values()]
        child_plan=self.children.get(request.identity['pid'])
        if child_plan is None:
            for launch in reversed(self.guardian.launches):
                if not launch.resolved and launch.handle is not None and launch.handle.pid==request.identity['pid']:
                    child_plan=self.guardian._fixed_pending[launch.launch_id][1];break
        if child_plan is not None:
            mapping=next(m for m in child_plan['mappings'] if m['target']==request.fd)
            origin=next(o for o in child_plan['objects'] if o['id']==mapping['object_id']);cloexec=False
        else:
            origin=next(o for plan in reversed(plans) for o in plan['objects'] if o['parent_fd']==request.fd)
            cloexec=origin['parent_cloexec']
        result={k:origin[k] for k in ('device','inode','rdev','mode','uid','nlink')}
        result.update(openflags=17,cloexec=cloexec,file_type=1,guardflags=0)
        if origin['kind']=='pipe':result.update(inode=0,nlink=1,pipe_handle=self.forged_pipe_handle or origin['inode'],pipe_peerhandle=102,pipe_status=0)
        return result
    def close(self):
        origins=list(self.owned)
        for bundle,_,_ in self.guardian._fixed_pending.values():
            origins.extend((bundle.stdin,bundle.stdout,bundle.stderr))
            if bundle.notification is not None:origins.append(bundle.notification)
        for control in self.guardian.controls:
            origins.extend(getattr(control,'_origins',{}).values())
            if isinstance(control,fixed.FixedStdio):origins.extend((control.stdin,control.stdout,control.stderr))
        seen=set()
        for origin in origins:
            if id(origin) not in seen:origin.close();seen.add(id(origin))
