"""Private fixed descriptor facts; only canonical Guardian invokes attestation.

No import-time native calls, no PID/FD enumeration and no wire/RPC endpoints.
Public declarations below are copied from the bounded Root SDK artifact.
"""
from __future__ import annotations

from dataclasses import dataclass
import ctypes
import fcntl
import hashlib
import json
import os
from pathlib import Path
import stat


class DescriptorError(ValueError):
    pass


def need(value,reason):
    if not value:raise DescriptorError(reason)


def encoded(value):
    return (json.dumps(value,sort_keys=True,separators=(',',':'),ensure_ascii=False,allow_nan=False)+'\n').encode()


def sha(raw):return hashlib.sha256(raw).hexdigest()


def hex_value(value,length):
    return isinstance(value,str) and len(value)==length and all(c in '0123456789abcdef' for c in value)


def uint(value,bits):return type(value) is int and 0<=value<2**bits


def exact(value,fields):
    need(type(value) is dict and set(value)==set(fields) and all(v is not None for v in value.values()),'schema')
    return value


def root_identity(path,fd):
    info=os.fstat(fd)
    need(stat.S_ISDIR(info.st_mode) and stat.S_IMODE(info.st_mode)==0o700,'root_kind')
    return {'path':str(path),'device':info.st_dev,'inode':info.st_ino,'uid':info.st_uid}


def check_root(value):
    exact(value,('path','device','inode','uid'))
    need(isinstance(value['path'],str) and Path(value['path']).is_absolute() and
         str(Path(value['path']))==value['path'] and '..' not in Path(value['path']).parts,'root_path')
    need(all(uint(value[k],64 if k!='uid' else 32) for k in ('device','inode','uid')),'root_numbers')


def local_fact(fd):
    """Borrow an already owned origin or one validated inherited fixed slot.

    Never creates an owning File for a runtime's fd0/1/2/notification descriptor.
    """
    need(type(fd) is int and 0<=fd<2**31,'local_label')
    try:
        info=os.fstat(fd);flags=fcntl.fcntl(fd,fcntl.F_GETFL);phase=fcntl.fcntl(fd,fcntl.F_GETFD)
    except OSError as error:raise DescriptorError('closed_or_unsupported') from error
    if stat.S_ISREG(info.st_mode):
        kind='regular'
        need(info.st_uid==os.getuid() and info.st_nlink==1 and stat.S_IMODE(info.st_mode)==0o600,'regular_recipe')
    elif stat.S_ISCHR(info.st_mode):
        null=os.stat(os.devnull)
        need(stat.S_ISCHR(null.st_mode) and info.st_rdev==null.st_rdev,'fixed_null_device')
        kind='null'
    elif stat.S_ISFIFO(info.st_mode):kind='pipe'
    else:raise DescriptorError('unsupported_object')
    access={os.O_RDONLY:'read',os.O_WRONLY:'write',os.O_RDWR:'readwrite'}.get(flags&os.O_ACCMODE)
    need(access is not None,'access')
    # Darwin local dev_t is signed32; public vinfo_stat uses its uint32 bits.
    need(-(2**31)<=info.st_dev<2**32 and -(2**31)<=info.st_rdev<2**32,'device_width')
    value={'kind':kind,'device':info.st_dev&0xffffffff,'inode':info.st_ino,
           'rdev':info.st_rdev&0xffffffff,'mode':info.st_mode,'uid':info.st_uid,
           'nlink':info.st_nlink,'access':access,'append':bool(flags&os.O_APPEND),
           'nonblock':bool(flags&os.O_NONBLOCK),'cloexec':bool(phase&fcntl.FD_CLOEXEC)}
    need(uint(value['inode'],64) and uint(value['mode'],16) and uint(value['nlink'],16) and uint(value['uid'],32),'stat_width')
    return value


_ACQUIRED=object()
class OwnedFD:
    """Minted only at an actual open/pipe acquisition; close is token-based."""
    def __init__(self,fd,key):
        need(key is _ACQUIRED,'actual_acquisition_required')
        self.fd=fd;self.closed=False
    @classmethod
    def open(cls,path,flags,*,dir_fd=None):
        fd=os.open(path,flags,dir_fd=dir_fd)
        try:return cls(fd,_ACQUIRED)
        except BaseException:
            os.close(fd)
            raise
    @classmethod
    def open_null(cls,write=False):
        return cls.open(os.devnull,(os.O_WRONLY if write else os.O_RDONLY)|os.O_NOFOLLOW|os.O_CLOEXEC)
    @classmethod
    def pipe(cls):
        read,write=os.pipe()
        reader=None
        try:
            reader=cls(read,_ACQUIRED)
            return reader,cls(write,_ACQUIRED)
        except BaseException:
            if reader is None:os.close(read)
            else:reader.close()
            os.close(write)
            raise
    def fileno(self):
        need(not self.closed,'closed_origin')
        return self.fd
    def close(self):
        if not self.closed:
            os.close(self.fd);self.closed=True


class FixedStdio:
    """Borrows creator capabilities, preserving each actual close owner."""
    def __init__(self,stdin,stdout,stderr,notification=None):
        values=(stdin,stdout,stderr) if notification is None else (stdin,stdout,stderr,notification)
        need(all(isinstance(value,OwnedFD) and not value.closed for value in values),'owned_origins_required')
        self.stdin,self.stdout,self.stderr=stdin,stdout,stderr
        self.notification=notification;self.resolved=False
    def facts(self):
        objects=[];mappings=[];provenance=[];seen={}
        entries=[(0,'stdin',self.stdin),(1,'output',self.stdout),(2,'stderr',self.stderr)]
        if self.notification is not None:entries.append((self.notification.fileno(),'notification',self.notification))
        for target,label,origin in entries:
            fd=origin.fileno();fact=local_fact(fd)
            if target==0:need(fact['kind']=='null' and fact['access']=='read','stdin_recipe')
            elif label=='notification':need(target>2 and fact['kind']=='pipe' and fact['access']=='write','notification_recipe')
            else:need(fact['kind'] in ('regular','null') and fact['access'] in ('write','readwrite'),'output_recipe')
            identity=id(origin)
            if identity not in seen:
                seen[identity]=label
                objects.append({'id':label,'parent_fd':fd,**{k:v for k,v in fact.items() if k!='cloexec'},'parent_cloexec':fact['cloexec']})
            object_id=seen[identity]
            mappings.append({'target':target,'object_id':object_id,'child_cloexec':'clear_after_exec'})
            provenance.append({'target':target,'object_id':object_id,'operation':'direct_same_file'})
        return objects,mappings,provenance
    def plan(self,*,nonce,launch_id,role,source_tree_sha256,binding_sha256,raw_sha256,operation_id,revision,ordinal,scope):
        objects,mappings,provenance=self.facts()
        value={'schema_version':1,'kind':'fixture_fixed_descriptors','test':True,
               'nonce':nonce,'launch_id':launch_id,'role':role,'source_tree_sha256':source_tree_sha256,
               'binding_sha256':binding_sha256,'raw_sha256':raw_sha256,'operation_id':operation_id,
               'revision':revision,'ordinal':ordinal,'scope':scope,'objects':objects,
               'mappings':mappings,'mapping_provenance':provenance}
        return parse_plan(encoded(value))
    def close(self):
        # Outputs/notification have existing independent close/finalization
        # owners. Only the explicit input belongs to this added control.
        self.stdin.close();self.resolved=True


COMMON={'schema_version','kind','test','nonce','launch_id','role','source_tree_sha256','binding_sha256',
        'raw_sha256','operation_id','revision','ordinal','scope','objects','mappings','mapping_provenance'}
FACT={'kind','device','inode','rdev','mode','uid','nlink','access','append','nonblock'}
OBJECT=FACT|{'id','parent_fd','parent_cloexec'}
ROLES={'core','manager','successor','bootstrap_describe','bootstrap_prepare','bootstrap_selection',
       'gui_paths_only','gui_observe','gui_quit','gui_schedule_idle','gui_core_controls','code_inspector'}


def parse_plan(raw):
    need(isinstance(raw,bytes) and 0<len(raw)<=65536,'plan_size')
    def pairs(entries):
        value={}
        for k,v in entries:
            need(k not in value,'duplicate_key');value[k]=v
        return value
    try:value=json.loads(raw,object_pairs_hook=pairs,parse_constant=lambda _:need(False,'nonfinite'))
    except (UnicodeError,json.JSONDecodeError) as error:raise DescriptorError('plan_json') from error
    exact(value,COMMON)
    need(type(value['schema_version']) is int and value['schema_version']==1 and value['test'] is True and
         value['kind']=='fixture_fixed_descriptors' and value['role'] in ROLES,'plan_kind')
    need(all(hex_value(value[k],n) for k,n in [('nonce',32),('launch_id',32),('raw_sha256',64),
         ('source_tree_sha256',64),('binding_sha256',64)]),'plan_hash')
    need(value['launch_id']!='0'*32 and all(uint(value[k],64) for k in ('revision','ordinal')) and value['ordinal']>0,'plan_correlation')
    role=value['role'];operation=value['operation_id']
    need(operation=='' or hex_value(operation,32),'operation')
    if role in ('core','successor'):need(hex_value(operation,32) and value['revision']>0 and value['ordinal'] in ((1,2) if role=='core' else (1,)),'effect_correlation')
    if role=='manager':need(value['ordinal']==1,'manager_ordinal')
    scope=value['scope'];need(type(scope) is dict,'scope')
    if role=='code_inspector':
        exact(scope,('kind','outer_root','inspection_directory','inspection_id','input_raw_sha256','requesting_context'))
        need(scope['kind']=='guardian_direct_inspector' and hex_value(scope['inspection_id'],32) and hex_value(scope['input_raw_sha256'],64),'inspection_scope')
        check_root(scope['inspection_directory'])
        context=exact(scope['requesting_context'],('kind','runtime_root','binding_sha256','source_tree_sha256','requesting_launch_id'))
        need(context['kind'] in ('bootstrap_describe','runtime_actor') and context['binding_sha256']==value['binding_sha256'] and
             context['source_tree_sha256']==value['source_tree_sha256'] and hex_value(context['requesting_launch_id'],32),'request_scope')
        check_root(context['runtime_root'])
    else:
        exact(scope,('kind','outer_root','runtime_root'))
        need(scope['kind']==('bootstrap_describe' if role=='bootstrap_describe' else 'runtime_actor'),'scope_phase')
        check_root(scope['runtime_root'])
    check_root(scope['outer_root'])
    need(type(value['objects']) is list and 2<=len(value['objects'])<=4,'object_bound')
    objects={};fds=set()
    for item in value['objects']:
        exact(item,OBJECT)
        need(item['id'] in ('stdin','output','stderr','notification') and item['id'] not in objects and
             uint(item['parent_fd'],31) and item['parent_fd'] not in fds,'origin_label')
        need(item['kind'] in ('regular','null','pipe') and item['access'] in ('read','write','readwrite'),'origin_kind')
        need(all(uint(item[k],bits) for k,bits in [('device',32),('rdev',32),('inode',64),('mode',16),('uid',32),('nlink',16)]) and
             all(type(item[k]) is bool for k in ('append','nonblock','parent_cloexec')),'origin_fields')
        need((stat.S_ISREG(item['mode']) if item['kind']=='regular' else stat.S_ISCHR(item['mode']) if item['kind']=='null' else stat.S_ISFIFO(item['mode'])),'origin_mode')
        if item['kind']=='regular':need(item['uid']==scope['outer_root']['uid'] and item['nlink']==1 and stat.S_IMODE(item['mode'])==0o600,'regular_recipe')
        objects[item['id']]=item;fds.add(item['parent_fd'])
    mappings=value['mappings'];provenance=value['mapping_provenance']
    need(type(mappings) is list and type(provenance) is list and len(mappings)==len(provenance) and len(mappings) in (3,4),'mapping_bound')
    need(len(mappings)==3 or role.startswith('gui_'),'unknown_explicit_inheritance')
    targets=set();used=set()
    for index,mapping in enumerate(mappings):
        exact(mapping,('target','object_id','child_cloexec'));p=exact(provenance[index],('target','object_id','operation'))
        target=mapping['target'];object_id=mapping['object_id'];need(uint(target,31) and target not in targets and object_id in objects,'mapping')
        need(target==index if index<3 else target>2 and object_id=='notification','closed_target')
        need(mapping['child_cloexec']=='clear_after_exec' and p['target']==target and p['object_id']==object_id and
             p['operation'] in ('direct_same_file','try_clone_from_retained'),'clone_provenance')
        item=objects[object_id]
        if index==0:need(object_id=='stdin' and item['kind']=='null' and item['access']=='read','stdin_recipe')
        elif index<3:need(object_id in ('output','stderr') and item['kind'] in ('regular','null') and item['access'] in ('write','readwrite'),'output_recipe')
        else:need(item['kind']=='pipe' and item['access']=='write' and target==item['parent_fd'],'notification_mapping')
        targets.add(target);used.add(object_id)
    need(used==set(objects),'dangling_origin')
    return value


def expected_local(plan):
    objects={x['id']:x for x in plan['objects']}
    return [{'target':m['target'],**{k:v for k,v in objects[m['object_id']].items() if k in FACT},'cloexec':False} for m in plan['mappings']]


def corroborate(plan):
    # parse_plan has already restricted these targets to stdio and only the
    # precreated GUI notification mapping. All are borrowed, never owning Files.
    parsed=parse_plan(encoded(plan))
    actual=[{'target':m['target'],**local_fact(m['target'])} for m in parsed['mappings']]
    need(actual==expected_local(parsed),'inherited_local_mismatch')
    return actual


# Exact public SDK declarations: Root ten-file artifact manifest a7348db3... .
# ctypes supplies native C layout. No guessed offsets/packing/struct sizes.
class _ProcFileInfo(ctypes.Structure):
    _fields_=[('fi_openflags',ctypes.c_uint32),('fi_status',ctypes.c_uint32),('fi_offset',ctypes.c_int64),
              ('fi_type',ctypes.c_int32),('fi_guardflags',ctypes.c_uint32)]
class _VinfoStat(ctypes.Structure):
    _fields_=[('vst_dev',ctypes.c_uint32),('vst_mode',ctypes.c_uint16),('vst_nlink',ctypes.c_uint16),
              ('vst_ino',ctypes.c_uint64),('vst_uid',ctypes.c_uint32),('vst_gid',ctypes.c_uint32),
              ('vst_atime',ctypes.c_int64),('vst_atimensec',ctypes.c_int64),('vst_mtime',ctypes.c_int64),
              ('vst_mtimensec',ctypes.c_int64),('vst_ctime',ctypes.c_int64),('vst_ctimensec',ctypes.c_int64),
              ('vst_birthtime',ctypes.c_int64),('vst_birthtimensec',ctypes.c_int64),('vst_size',ctypes.c_int64),
              ('vst_blocks',ctypes.c_int64),('vst_blksize',ctypes.c_int32),('vst_flags',ctypes.c_uint32),
              ('vst_gen',ctypes.c_uint32),('vst_rdev',ctypes.c_uint32),('vst_qspare',ctypes.c_int64*2)]
class _Fsid(ctypes.Structure):_fields_=[('val',ctypes.c_int32*2)]
class _VnodeInfo(ctypes.Structure):_fields_=[('vi_stat',_VinfoStat),('vi_type',ctypes.c_int),('vi_pad',ctypes.c_int),('vi_fsid',_Fsid)]
class _VnodePath(ctypes.Structure):_fields_=[('vip_vi',_VnodeInfo),('vip_path',ctypes.c_char*1024)]
class _VnodeFD(ctypes.Structure):_fields_=[('pfi',_ProcFileInfo),('pvip',_VnodePath)]
class _PipeInfo(ctypes.Structure):_fields_=[('pipe_stat',_VinfoStat),('pipe_handle',ctypes.c_uint64),('pipe_peerhandle',ctypes.c_uint64),('pipe_status',ctypes.c_int),('rfu_1',ctypes.c_int)]
class _PipeFD(ctypes.Structure):_fields_=[('pfi',_ProcFileInfo),('pipeinfo',_PipeInfo)]


_ADMITTED=object()
@dataclass(frozen=True)
class _SnapshotRequest:
    identity: dict
    fd: int
    kind: str
    authority: object


class _PublicFixedSnapshot:
    def __init__(self):
        self.lib=ctypes.CDLL('/usr/lib/libSystem.B.dylib',use_errno=True)
        self.lib.proc_pidfdinfo.argtypes=[ctypes.c_int,ctypes.c_int,ctypes.c_int,ctypes.c_void_p,ctypes.c_int]
        self.lib.proc_pidfdinfo.restype=ctypes.c_int
    def __call__(self,request):
        need(isinstance(request,_SnapshotRequest) and request.authority is _ADMITTED,'snapshot_not_admitted')
        structure,flavor=(_PipeFD,6) if request.kind=='pipe' else (_VnodeFD,2)
        value=structure();size=ctypes.sizeof(value)
        need(self.lib.proc_pidfdinfo(request.identity['pid'],request.fd,flavor,ctypes.byref(value),size)==size,'public_snapshot_unavailable')
        info=value.pipeinfo.pipe_stat if request.kind=='pipe' else value.pvip.vip_vi.vi_stat
        result={k:int(getattr(info,'vst_'+v)) for k,v in [('device','dev'),('inode','ino'),('rdev','rdev'),('mode','mode'),('uid','uid'),('nlink','nlink')]}
        result.update(openflags=int(value.pfi.fi_openflags),cloexec=bool(value.pfi.fi_status&2),file_type=int(value.pfi.fi_type),guardflags=int(value.pfi.fi_guardflags))
        if request.kind=='pipe':result.update(pipe_handle=int(value.pipeinfo.pipe_handle),pipe_peerhandle=int(value.pipeinfo.pipe_peerhandle),pipe_status=int(value.pipeinfo.pipe_status))
        return result


@dataclass(frozen=True)
class FixedEdge:
    """Canonical Guardian mints only after its original constructor/entry checks."""
    plan: dict
    creator: dict
    child: dict
    local: list | None
    authority: object


class FixedDescriptorAttestor:
    def __init__(self,observe,snapshot=None):
        self.observe=observe;self.snapshot=snapshot;self._native=None
    def attest(self,edge):
        need(isinstance(edge,FixedEdge) and edge.authority is _ADMITTED,'edge_not_admitted')
        plan=parse_plan(encoded(edge.plan))
        identity_fields=('pid','birth','uid','ppid','pgid','executable','raw_sha256')
        def same(expected,current):
            return current is not None and current.get('complete') and all(expected.get(k)==current.get(k) for k in identity_fields)
        need(edge.creator.get('complete') and edge.child.get('complete') and edge.child['ppid']==edge.creator['pid'] and
             edge.child['uid']==edge.creator['uid'],'original_edge')
        if plan['role']!='code_inspector':need(edge.local==expected_local(plan),'child_local_corroboration')
        for original in (edge.creator,edge.child):need(same(original,self.observe(original['pid'])),'identity_before_snapshot')
        if self.snapshot is None:
            if self._native is None:self._native=_PublicFixedSnapshot()
            sample=self._native
        else:sample=self.snapshot
        objects={x['id']:x for x in plan['objects']};results=[]
        for mapping in plan['mappings']:
            origin=objects[mapping['object_id']]
            parent=sample(_SnapshotRequest(edge.creator,origin['parent_fd'],origin['kind'],_ADMITTED))
            child=sample(_SnapshotRequest(edge.child,mapping['target'],origin['kind'],_ADMITTED))
            fields={'device','inode','rdev','mode','uid','nlink','openflags','cloexec','file_type','guardflags'}
            if origin['kind']=='pipe':fields|={'pipe_handle','pipe_peerhandle','pipe_status'}
            for snapshot in (parent,child):
                exact(snapshot,fields)
                need(all(uint(snapshot[k],bits) for k,bits in [('device',32),('inode',64),('rdev',32),('mode',16),('uid',32),('nlink',16),('openflags',32),('guardflags',32)]) and
                     type(snapshot['cloexec']) is bool and type(snapshot['file_type']) is int,'public_field_types')
            # proc_pidfdinfo reports a pipe with inode 0 and nlink 1: its fstat inode is pipe_handle.
            compared=('device','rdev','mode','uid') if origin['kind']=='pipe' else ('device','inode','rdev','mode','uid','nlink')
            for field in compared:
                need(parent.get(field)==origin[field] and child.get(field)==origin[field],'public_object_mismatch')
            if origin['kind']=='pipe':
                need(parent.get('pipe_handle')==origin['inode'] and child.get('pipe_handle')==origin['inode'],'public_object_mismatch')
            need(parent.get('cloexec') is origin['parent_cloexec'] and child.get('cloexec') is False,'cloexec_phase')
            # SAME public field equality only. No fi_openflags/O_ACCMODE conversion.
            need(type(parent.get('openflags')) is int and parent['openflags']==child.get('openflags') and
                 parent.get('file_type')==child.get('file_type') and parent.get('guardflags')==child.get('guardflags')==0,'public_flags_mismatch')
            if origin['kind']=='pipe':
                need(parent.get('pipe_handle',0)>0 and parent.get('pipe_peerhandle',0)>0 and
                     all(parent.get(k)==child.get(k) for k in ('pipe_handle','pipe_peerhandle','pipe_status')),'pipe_endpoint_mismatch')
            portable={k:v for k,v in parent.items() if k not in ('pipe_handle','pipe_peerhandle')}
            results.append({'target':mapping['target'],'object_id':origin['id'],'public_comparison_sha256':sha(encoded(portable)),
                            'kernel_openflags_equal':True,'cloexec_phases_checked':True,'pipe_endpoint_equal':origin['kind']=='pipe'})
        for original in (edge.creator,edge.child):need(same(original,self.observe(original['pid'])),'identity_after_snapshot')
        return results
