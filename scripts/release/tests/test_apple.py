import base64
import json
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch
from urllib.parse import urlsplit
from scripts.release.apple import AppleClient,der_to_jose,make_jwt
from scripts.release.http import HttpResponse
from scripts.release.contract import ReleaseError
from scripts.release.signing import command

SHA='a'*40


class Api:
    def __init__(self):self.calls=[];self.status=200;self.repo='sluice';self.deleted=False;self.modern=False;self.owned_workflow=True;self.owned_run=True
    def build(self):
        relationships={'workflow':{'data':{'type':'ciWorkflows','id':'workflow'}}}
        if not self.modern:relationships['product']={'data':{'type':'ciProducts','id':'product'}}
        return {'type':'ciBuildRuns','id':'run','relationships':relationships}
    def request(self,method,url,**kwargs):
        self.calls.append((method,url,kwargs));path=urlsplit(url).path
        if self.status!=200:return HttpResponse(self.status,{},b'{}')
        if path.endswith('/primaryRepositories'):data=[{'type':'scmRepositories','id':'repo','attributes':{'ownerName':'bigtomcat6','repositoryName':self.repo,'httpCloneUrl':'https://github.com/bigtomcat6/'+self.repo+'.git','sshCloneUrl':'git@github.com:bigtomcat6/'+self.repo+'.git'}}]
        elif path.endswith('/gitReferences'):data=[{'type':'scmGitReferences','id':'tag-ref','attributes':{'canonicalName':'refs/tags/sluice-candidate/0.1.0/aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa-fixture','name':'v0.1.0','kind':'TAG','isDeleted':self.deleted}}]
        elif path.endswith('/workflows'):data=[{'type':'ciWorkflows','id':'workflow'}] if self.owned_workflow else []
        elif path.endswith('/buildRuns'):data=[self.build()] if self.owned_run or '/ciWorkflows/' in path else []
        elif '/ciBuildRuns/' in path:data=self.build()
        elif method=='POST':data={'type':'ciBuildRuns','id':'new-run'}
        else:
            data={'type':'ciWorkflows','id':'workflow','relationships':{'repository':{'data':{'type':'scmRepositories','id':'repo'}}}}
            if not self.modern:data['relationships']['product']={'data':{'type':'ciProducts','id':'product'}}
        return HttpResponse(201 if method=='POST' else 200,{},json.dumps({'data':data}).encode())


class AppleTests(unittest.TestCase):
    def test_new_cloud_product_workflow_requires_target_product_membership(self):
        self.api.modern=True;self.client.resolve_reference('refs/tags/sluice-candidate/0.1.0/aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa-fixture',SHA)
        self.assertEqual(self.client.start_build('workflow','tag-ref'),'new-run')
        self.assertTrue(any('/ciProducts/product/workflows' in u for _,u,_ in self.api.calls))
        self.api.owned_workflow=False;self.api.calls.clear()
        with self.assertRaisesRegex(ReleaseError,'ownership_mismatch'):self.client.start_build('workflow','tag-ref')
        self.assertFalse(any(m=='POST' for m,_,_ in self.api.calls))

    def test_new_cloud_build_requires_explicit_product_membership_proof(self):
        self.api.modern=True;self.client.resolve_reference('refs/tags/sluice-candidate/0.1.0/aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa-fixture',SHA)
        build=self.client.read_build('run')
        self.assertEqual(build['_verified_product_id'],'product')
        self.assertEqual(self.client.list_builds('workflow')[0]['_verified_product_id'],'product')
        self.api.owned_run=False
        with self.assertRaisesRegex(ReleaseError,'product_membership'):self.client.read_build('run')
        with self.assertRaisesRegex(ReleaseError,'product_membership'):self.client.list_builds('workflow')

    def setUp(self):
        self.api=Api();self.patch=patch('scripts.release.apple.make_jwt',return_value='fixture.jwt');self.patch.start();self.addCleanup(self.patch.stop)
        self.client=AppleClient(self.api,'issuer','KEY001',Path('/unused.p8'),'product','bigtomcat6/sluice',lambda:1700000000,workflow_id='workflow')
    def test_canonical_tag_and_product_repository_are_validated(self):
        self.assertEqual(self.client.resolve_reference('refs/tags/sluice-candidate/0.1.0/aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa-fixture',SHA),'tag-ref')
        self.api.repo='other'
        with self.assertRaises(ReleaseError):self.client.resolve_reference('refs/tags/sluice-candidate/0.1.0/aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa-fixture',SHA)
        self.api.repo='sluice';self.api.deleted=True
        with self.assertRaises(ReleaseError):self.client.resolve_reference('refs/tags/sluice-candidate/0.1.0/aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa-fixture',SHA)
    def test_create_uses_the_validated_tag_reference_and_never_branch_head(self):
        self.client.resolve_reference('refs/tags/sluice-candidate/0.1.0/aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa-fixture',SHA)
        self.assertEqual(self.client.start_build('workflow','tag-ref'),'new-run')
        request=json.loads(next(k['body'] for m,_,k in self.api.calls if m=='POST'))
        self.assertEqual(request['data']['relationships']['sourceBranchOrTag']['data'],{'type':'scmGitReferences','id':'tag-ref'})
    def test_auth_permission_and_rate_errors_are_explicit_without_posts(self):
        for status in [401,403,429]:
            self.api.status=status
            with self.assertRaisesRegex(ReleaseError,str(status)):self.client.resolve_reference('refs/tags/sluice-candidate/0.1.0/aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa-fixture',SHA)
        self.assertFalse(any(m=='POST' for m,_,_ in self.api.calls))


class JwtTests(unittest.TestCase):
    def test_der_integer_padding_has_independent_jose_fixture(self):
        der=bytes.fromhex('3026022100')+b'\x80'+b'\0'*31+bytes.fromhex('020101')
        self.assertEqual(der_to_jose(der),b'\x80'+b'\0'*31+b'\0'*31+b'\x01')
        for bad in [b'',der+b'x',bytes.fromhex('3006020100020101')]:
            with self.assertRaises(ReleaseError):der_to_jose(bad)
    def test_jwt_has_short_expiry_and_verifies_with_openssl(self):
        with tempfile.TemporaryDirectory() as tmp:
            root=Path(tmp);key=root/'key.p8';public=root/'pub.pem'
            command(['/usr/bin/openssl','ecparam','-name','prime256v1','-genkey','-noout','-out',key]);key.chmod(0o600)
            command(['/usr/bin/openssl','ec','-in',key,'-pubout','-out',public])
            token=make_jwt('issuer','KEY001',key,1700000000);header,payload,sig=token.split('.')
            decode=lambda s:base64.urlsafe_b64decode(s+'='*(-len(s)%4))
            claims=json.loads(decode(payload));self.assertEqual(claims['aud'],'appstoreconnect-v1');self.assertEqual(claims['iat'],1700000000);self.assertLessEqual(claims['exp']-claims['iat'],300)
            raw=decode(sig)
            def integer(data):
                value=data.lstrip(b'\0') or b'\0'
                if value[0]&128:value=b'\0'+value
                return b'\x02'+bytes([len(value)])+value
            values=integer(raw[:32])+integer(raw[32:]);signature=root/'sig.der';signature.write_bytes(b'\x30'+bytes([len(values)])+values)
            result=command(['/usr/bin/openssl','dgst','-sha256','-verify',public,'-signature',signature],input=(header+'.'+payload).encode())
            self.assertIn(b'Verified OK',result.stdout)
