"""App Store Connect API: one immutable tag, one known build, short-lived JWT."""
import base64
import json
from pathlib import Path
import re
from urllib.parse import quote,urlsplit
from .contract import ReleaseError,parse_candidate_tag
from .signing import command,_private_reference

BASE='https://api.appstoreconnect.apple.com'


class BuildOutcomeUnknown(ReleaseError):
    def __init__(self):super().__init__('cloud_create_outcome_unknown')


def der_to_jose(data:bytes)->bytes:
    try:
        def length(offset):
            size=data[offset];offset+=1
            if size&128:
                count=size&127
                if count not in [1,2]:raise ValueError()
                size=int.from_bytes(data[offset:offset+count],'big');offset+=count
            return size,offset
        if data[0]!=0x30:raise ValueError()
        size,offset=length(1)
        if offset+size!=len(data):raise ValueError()
        result=b'';order=0xffffffff00000000ffffffffffffffffbce6faada7179e84f3b9cac2fc632551
        for _ in range(2):
            if data[offset]!=2:raise ValueError()
            size,offset=length(offset+1);integer=data[offset:offset+size];offset+=size
            if not integer or len(integer)!=size or integer[0]&128:raise ValueError()
            value=int.from_bytes(integer,'big')
            if not 0<value<order:raise ValueError()
            result+=value.to_bytes(32,'big')
        if offset!=len(data):raise ValueError()
        return result
    except (ValueError,IndexError,OverflowError):raise ReleaseError('ecdsa_der_invalid') from None


def make_jwt(issuer_id:str,key_id:str,key_ref:Path,now:float)->str:
    key=_private_reference(str(key_ref))
    encode=lambda data:base64.urlsafe_b64encode(data).rstrip(b'=').decode()
    header=encode(json.dumps({'alg':'ES256','kid':key_id,'typ':'JWT'},separators=(',',':')).encode())
    claims=encode(json.dumps({'iss':issuer_id,'iat':int(now),'exp':int(now)+240,'aud':'appstoreconnect-v1'},separators=(',',':')).encode())
    unsigned=(header+'.'+claims).encode()
    signature=command(['/usr/bin/openssl','dgst','-sha256','-sign',key],input=unsigned,timeout=10).stdout
    return unsigned.decode()+'.'+encode(der_to_jose(signature))


def relation(record,name):
    data=record.get('relationships',{}).get(name,{}).get('data')
    return data.get('id') if isinstance(data,dict) else None


class AppleClient:
    def __init__(self,transport,issuer_id,key_id,key_ref:Path,product_id,repository,clock,*,workflow_id):
        self.transport=transport;self.issuer_id=issuer_id;self.key_id=key_id;self.key_ref=key_ref
        self.product_id=product_id;self.repository=repository;self.clock=clock;self.workflow_id=workflow_id
        self.token=None;self.token_time=0;self.repository_id=None;self.reference_id=None;self.reference_name=None

    def _json(self,method,path,body=None,*,expected=200):
        url=path if path.startswith('https:') else BASE+path
        if urlsplit(url).netloc!=urlsplit(BASE).netloc or urlsplit(url).scheme!='https':raise ReleaseError('apple_origin_invalid')
        now=self.clock()
        if self.token is None or now-self.token_time>=180:
            self.token=make_jwt(self.issuer_id,self.key_id,self.key_ref,now);self.token_time=now
        response=self.transport.request(method,url,headers={'Authorization':'Bearer '+self.token,'Content-Type':'application/json'},body=json.dumps(body).encode() if body is not None else None)
        if response.status!=expected:
            if method=='POST' and response.status>=500:raise BuildOutcomeUnknown()
            raise ReleaseError('apple_http_'+str(response.status))
        try:return json.loads(response.body)
        except ValueError:
            if method=='POST':raise BuildOutcomeUnknown() from None
            raise ReleaseError('apple_json_invalid') from None

    def _collection(self,path):
        result=[]
        while path:
            response=self._json('GET',path);result.extend(response['data'])
            if len(result)>1000:raise ReleaseError('apple_collection_too_large')
            path=response.get('links',{}).get('next')
        return result

    def _bind_repository(self):
        repos=self._collection('/v1/ciProducts/'+quote(self.product_id,safe='')+'/primaryRepositories?limit=50')
        matches=[]
        for repo in repos:
            attrs=repo.get('attributes',{});url=urlsplit(attrs.get('httpCloneUrl',''))
            path=url.path.removesuffix('.git').strip('/')
            if url.scheme=='https' and url.hostname=='github.com' and not url.username and path.lower()==self.repository.lower() and (attrs.get('ownerName','')+'/'+attrs.get('repositoryName','')).lower()==self.repository.lower():matches.append(repo)
        if len(matches)!=1:raise ReleaseError('cloud_repository_mismatch')
        self.repository_id=matches[0]['id']

    def resolve_reference(self,canonical_name,expected_commit):
        if not canonical_name.startswith('refs/tags/') or not re.fullmatch('[0-9a-f]{40}',expected_commit):raise ReleaseError('cloud_reference_invalid')
        tag=canonical_name[len('refs/tags/'):]
        if tag.startswith('sluice-candidate/'):parse_candidate_tag(tag,expected_commit)
        elif not re.fullmatch(r'v0\.1\.(?:0|[1-9][0-9]*)',tag):raise ReleaseError('cloud_reference_invalid')
        self._bind_repository()
        refs=self._collection('/v1/scmRepositories/'+quote(self.repository_id,safe='')+'/gitReferences?limit=100')
        matches=[ref for ref in refs if ref.get('attributes',{}).get('canonicalName')==canonical_name and ref['attributes'].get('kind')=='TAG' and ref['attributes'].get('isDeleted') is False]
        if not matches:raise ReleaseError('cloud_tag_reference_missing')
        if len(matches)!=1:raise ReleaseError('cloud_tag_reference_ambiguous')
        self.reference_id=matches[0]['id'];self.reference_name=canonical_name;return self.reference_id

    def _workflow(self,workflow_id):
        if self.repository_id is None:self._bind_repository()
        record=self._json('GET','/v1/ciWorkflows/'+quote(workflow_id,safe='')+'?include=repository')['data']
        product=relation(record,'product')
        if relation(record,'repository')!=self.repository_id or (product is not None and product!=self.product_id):
            raise ReleaseError('cloud_workflow_ownership_mismatch')
        # Xcode 27's non-App-Store products omit the product relationship.
        # Prove ownership through this exact product's collection instead.
        if product is None:
            owned=self._collection('/v1/ciProducts/'+quote(self.product_id,safe='')+'/workflows?limit=100')
            if not any(item.get('id')==workflow_id for item in owned):
                raise ReleaseError('cloud_workflow_ownership_mismatch')

    def _bind_build_products(self,records):
        missing=[r for r in records if relation(r,'product') is None]
        if not missing:return records
        owned=self._collection('/v1/ciProducts/'+quote(self.product_id,safe='')+'/buildRuns?limit=100')
        ids={item.get('id') for item in owned}
        result=[]
        for record in records:
            if relation(record,'product') is None:
                if record.get('id') not in ids:raise ReleaseError('cloud_build_product_membership_mismatch')
                record={**record,'_verified_product_id':self.product_id}
            result.append(record)
        return result

    def start_build(self,workflow_id,reference_id):
        if workflow_id!=self.workflow_id or reference_id!=self.reference_id:raise ReleaseError('cloud_build_not_bound')
        if not (self.reference_name or '').startswith('refs/tags/sluice-candidate/'):raise ReleaseError('candidate_reference_required')
        self._workflow(workflow_id)
        body={'data':{'type':'ciBuildRuns','attributes':{'clean':True},'relationships':{'workflow':{'data':{'type':'ciWorkflows','id':workflow_id}},'sourceBranchOrTag':{'data':{'type':'scmGitReferences','id':reference_id}}}}}
        try:response=self._json('POST','/v1/ciBuildRuns',body,expected=201)
        except ReleaseError as error:
            if error.code=='http_transport_error':raise BuildOutcomeUnknown() from None
            raise
        try:return response['data']['id']
        except (KeyError,TypeError):raise BuildOutcomeUnknown() from None

    def list_builds(self,workflow_id):
        self._workflow(workflow_id)
        records=self._collection('/v1/ciWorkflows/'+quote(workflow_id,safe='')+'/buildRuns?include=workflow,sourceBranchOrTag&limit=100')
        return self._bind_build_products(records)

    def read_build(self,run_id):
        record=self._json('GET','/v1/ciBuildRuns/'+quote(run_id,safe='')+'?include=workflow,sourceBranchOrTag')['data']
        return self._bind_build_products([record])[0]
