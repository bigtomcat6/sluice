import contextlib
import hashlib
import io
import json
import os
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch
from urllib.parse import unquote,urlsplit
from scripts.release.github import (GitHubClient,EXTERNAL_REGRESSION,EXTERNAL_REGRESSION_CONTEXT,
                                    LINUX_RACE_CONTEXT,LINUX_RACE_CREATOR,REQUIRED_CHECKS,
                                    MAX_BUFFERED_BYTES,MAX_DOWNLOAD_BYTES,MAX_MANIFEST_BYTES,
                                    MAX_RELEASE_ID,MAX_SIGNATURE_BYTES,asset_fingerprint,verification_proof,
                                    require_verification_proof,PIN_FIELDS,require_journal_proof)
from scripts.release.http import HttpResponse
from scripts.release.contract import ReleaseError,parse_identity,candidate_tag


def _pin(verified):
    values={field:verified[field] for field in PIN_FIELDS if field!='proof_sha256'}
    values['proof_sha256']=verified['proof_sha256']
    return values


RUN_URL='https://github.com/bigtomcat6/sluice/actions/runs/1'
RUN_ID=9001
RUN_ATTEMPT=1
JOB_ID=77
DISPATCH='a'*40


class Api:
    def __init__(self):
        self.calls=[];self.downloads=[];self.sha='a'*40;self.tags={};self.releases=[];self.assets=[];self.asset_bytes={}
        self.statuses=[{'context':LINUX_RACE_CONTEXT,'state':'success',
                        'creator':{'login':LINUX_RACE_CREATOR},
                        'target_url':'https://github.com/bigtomcat6/sluice/actions/runs/1'}]
        self.run={'id':1,'path':'.github/workflows/nightly.yml','head_branch':'main',
                  'event':'workflow_dispatch','head_sha':'a'*40,
                  'status':'in_progress','conclusion':None}
        self.release_run={'id':RUN_ID,'run_attempt':RUN_ATTEMPT,
                          'path':'.github/workflows/release-macos.yml',
                          'event':'workflow_dispatch','head_branch':'main','head_sha':DISPATCH,
                          'status':'completed','conclusion':'success',
                          'repository':{'full_name':'bigtomcat6/sluice'}}
        self.jobs=[{'id':JOB_ID,'run_id':RUN_ID,'run_attempt':RUN_ATTEMPT,'name':'build-macos',
                    'head_branch':'main','head_sha':DISPATCH,'status':'completed','conclusion':'success',
                    'labels':['macos-26'],'runner_group_name':'GitHub Actions'}]
        self.attempt_runs={};self.attempt_jobs={}
        self.run_status=200;self.release_run_status=200;self.statuses_code=200
        self.reset_draft_tag=False;self.on_run=None
        self.compare_status='ahead';self.compare_code=200;self.compare_payload=None
        self.require_upload_json_accept=False
    @property
    def tag(self):return self.tags.get(candidate_tag(parse_identity('0.1.0','a'*40),'fixture'))
    @tag.setter
    def tag(self,value):
        self.tags={candidate_tag(parse_identity('0.1.0','a'*40),'fixture'):value} if value else {}
    def request(self,method,url,**kwargs):
        self.calls.append((method,url,kwargs));path=urlsplit(url).path;status=200;data={}
        if path=='/repos/bigtomcat6/sluice':data={'default_branch':'main'}
        elif '/git/ref/heads/' in path:data={'object':{'type':'commit','sha':self.sha}}
        elif '/git/ref/tags/' in path:
            sha=self.tags.get(unquote(path.split('/git/ref/tags/')[1]))
            if sha is None:status=404
            else:data={'object':{'type':'commit','sha':sha}}
        elif path.endswith('/git/refs') and method=='POST':
            payload=json.loads(kwargs['body']);self.tags[payload['ref'].removeprefix('refs/tags/')]=payload['sha'];status=201;data={'object':{'type':'commit','sha':payload['sha']}}
        elif path.endswith('/releases') and method=='GET':data=self.releases
        elif path.endswith('/releases') and method=='POST':
            data={'id':1,'assets':[],**json.loads(kwargs['body'])};self.releases.append(data);status=201
        elif path.endswith('/releases/1/assets') and method=='GET':data=self.assets
        elif '/releases/assets/' in path and method=='GET':
            identifier=int(path.rsplit('/',1)[1]);body=self.asset_bytes[identifier]
            self.downloads.append((identifier,kwargs.get('max_bytes'),kwargs.get('download_path') is not None))
            if kwargs.get('download_path') is not None:
                Path(kwargs['download_path']).write_bytes(body)
                return HttpResponse(200,{},b'')
            return HttpResponse(200,{},body)
        elif path.endswith('/releases/1'):
            if method=='PATCH':
                payload=json.loads(kwargs['body']);self.releases[0].update(payload)
                if payload.get('draft') is False:self.releases[0].setdefault('published_at','2026-01-01T00:00:00Z')
                if self.reset_draft_tag and 'tag_name' not in payload:self.releases[0]['tag_name']='untagged-fixture'
            data={**self.releases[0],'assets':self.assets}
        elif path.endswith('/statuses'):status=self.statuses_code;data=self.statuses
        elif '/attempts/' in path and path.endswith('/jobs'):
            attempt=int(path.rsplit('/attempts/',1)[1].split('/')[0])
            jobs=self.attempt_jobs.get(attempt,self.jobs)
            data={'total_count':len(jobs),'jobs':jobs}
        elif '/attempts/' in path:
            attempt=int(path.rsplit('/',1)[1])
            status=self.release_run_status;data=self.attempt_runs.get(attempt,self.release_run)
        elif path.startswith('/repos/bigtomcat6/sluice/actions/runs/'):
            status=self.run_status;data=self.run
            if self.on_run is not None:
                hook=self.on_run;self.on_run=None;hook()
        elif '/compare/' in path:
            base=unquote(path.split('/compare/')[1]).split('...')[0]
            data=self.compare_payload if self.compare_payload is not None else {
                'status':self.compare_status,'base_commit':{'sha':base},
                'merge_base_commit':{'sha':base}};status=self.compare_code
        elif 'uploads.github.com' in url:
            if self.require_upload_json_accept and kwargs['headers']['Accept']!='application/vnd.github+json':status=415;data={'message':'unsupported Accept header'}
            else:status=201;data={'id':2,'name':'asset','state':'uploaded','size':kwargs['upload_path'].stat().st_size}
        else:raise AssertionError((method,path))
        return HttpResponse(status,{},json.dumps(data).encode())


class GitHubTests(unittest.TestCase):
    def setUp(self):
        self.api=Api();self.env=patch.dict(os.environ,{'FIXTURE_GH_TOKEN':'public-fixture'});self.env.start();self.addCleanup(self.env.stop)
        self.identity=parse_identity('0.1.0','a'*40);self.candidate=candidate_tag(self.identity,'fixture')
        self.client=GitHubClient(self.api,'bigtomcat6/sluice','FIXTURE_GH_TOKEN',expected_team_id='TESTTEAM01',candidate_tag=self.candidate)

    def _client(self,api):
        return GitHubClient(api,self.client.repository,'FIXTURE_GH_TOKEN',
                            expected_team_id='TESTTEAM01',candidate_tag=self.candidate)

    def _producer(self,**overrides):
        return {'dispatch_sha':DISPATCH,'actions_run_id':RUN_ID,'actions_run_attempt':RUN_ATTEMPT,
                'actions_job':'build-macos','actions_job_id':JOB_ID,**overrides}

    def _journal(self,**overrides):
        return {'request_id':'fixture','phase':'prepared','commit':self.identity.commit,
                'dispatch_sha':DISPATCH,'candidate_tag':self.candidate,
                'actions_run_id':RUN_ID,'actions_run_attempt':RUN_ATTEMPT,
                'actions_job':'build-macos','release_id':1,**overrides}

    def _bound(self,api=None,client=None):
        api=api or self.api;client=client or self.client
        release=client.ensure_draft(self.identity)
        client.write_journal(release,self._journal())
        return release

    def _status(self,**overrides):
        return {'context':LINUX_RACE_CONTEXT,'state':'success',
                'creator':{'login':LINUX_RACE_CREATOR},'target_url':RUN_URL,**overrides}

    def _promote(self,api,client,release):
        api.calls.clear()
        with tempfile.TemporaryDirectory() as tmp, \
             patch.object(client,'verify_assets',return_value={'checks':{'unit_regression':True}}):
            self.assertEqual(client.promote(release,self.identity,self._producer(),Path(tmp))['status'],'published')
        self.assertEqual(api.tags[self.identity.tag],self.identity.commit)
        self.assertEqual((api.releases[0]['tag_name'],api.releases[0]['draft']),(self.identity.tag,False))

    def _assert_linux_race_rejected(self,api,client,release,status_reads=1):
        api.calls.clear()
        output=io.StringIO()
        with tempfile.TemporaryDirectory() as tmp, \
             patch.object(client,'verify_assets',return_value={'checks':{'unit_regression':True}}), \
             contextlib.redirect_stdout(output):
            with self.assertRaisesRegex(ReleaseError,'linux_race_not_verified'):
                client.promote(release,self.identity,self._producer(),Path(tmp))
        self.assertEqual(output.getvalue().count(
            'gh workflow run nightly.yml --ref main -f sha='+self.identity.commit),1)
        self.assertEqual(output.getvalue().count('linux_race_not_verified'),1)
        self.assertEqual([call for call in api.calls if call[0]!='GET'],[])
        # target_url is parsed, never fetched: every request stays on the API host.
        self.assertEqual([call for call in api.calls
                          if urlsplit(call[1]).hostname!='api.github.com'],[])
        self.assertEqual(len([call for call in api.calls
                              if call[1].endswith('/statuses?per_page=100')]),status_reads)
        self.assertNotIn(self.identity.tag,api.tags)
        self.assertTrue(api.releases[0]['draft'])

    def test_candidate_draft_does_not_create_the_formal_tag(self):
        self.client.ensure_draft(self.identity)
        self.assertEqual(self.api.releases[0]['tag_name'],self.candidate)
        self.assertNotIn(self.identity.tag,self.api.tags)
        self.api.tags[self.identity.tag]='a'*40
        with self.assertRaisesRegex(ReleaseError,'formal_version_occupied'):self.client.ensure_draft(self.identity)

    def test_promotion_verifies_assets_before_creating_tag_and_publishes_same_release(self):
        release=self.client.ensure_draft(self.identity)
        self.client.write_journal(release,self._journal())
        with tempfile.TemporaryDirectory() as tmp:
            with patch.object(self.client,'verify_assets',side_effect=ReleaseError('bad_assets')):
                with self.assertRaisesRegex(ReleaseError,'bad_assets'):self.client.promote(release,self.identity,self._producer(),Path(tmp))
            self.assertNotIn(self.identity.tag,self.api.tags)
            with patch.object(self.client,'verify_assets',return_value={'release_id':release}) as verify:
                result=self.client.promote(release,self.identity,self._producer(),Path(tmp))
            self.assertEqual(verify.call_count,2)
        self.assertEqual(self.api.tags[self.identity.tag],self.identity.commit)
        self.assertEqual((self.api.releases[0]['id'],self.api.releases[0]['tag_name'],self.api.releases[0]['draft']),(release,self.identity.tag,False))
        self.assertEqual(result['status'],'published')

    def test_external_regression_promotion_requires_latest_trusted_success(self):
        from scripts.release.github import EXTERNAL_REGRESSION_CONTEXT
        release=self._bound()
        success={'context':EXTERNAL_REGRESSION_CONTEXT,'state':'success','creator':{'login':'bigtomcat6'}}
        candidate={'checks':{'unit_regression':False}}
        cases=[[],[{**success,'state':'failure'},success],[{**success,'state':'pending'},success],
               [{**success,'creator':{'login':'other'}}],[{**success,'creator':None}]]
        original=self.client._json
        for invalid in cases:
            def json_with_invalid_status(method,path,*args,**kwargs):
                if '/statuses?' in path:return [self._status(),*invalid]
                return original(method,path,*args,**kwargs)
            with self.subTest(invalid=invalid),tempfile.TemporaryDirectory() as tmp,patch.object(self.client,'verify_assets',return_value=candidate),patch.object(self.client,'_json',side_effect=json_with_invalid_status):
                with self.assertRaises(ReleaseError):self.client.promote(release,self.identity,self._producer(),Path(tmp))
            self.assertNotIn(self.identity.tag,self.api.tags)
        def json_with_status(method,path,*args,**kwargs):
            if '/statuses?' in path:
                self.assertIn('/commits/'+self.identity.commit+'/statuses?',path)
                return [self._status(),success,{**success,'state':'failure'}]
            return original(method,path,*args,**kwargs)
        with tempfile.TemporaryDirectory() as tmp,patch.object(self.client,'verify_assets',return_value=candidate),patch.object(self.client,'_json',side_effect=json_with_status):
            self.assertEqual(self.client.promote(release,self.identity,self._producer(),Path(tmp))['status'],'published')

    def _fresh(self):
        api=Api();client=self._client(api);release=self._bound(api,client)
        return api,client,release

    def _pinned_draft(self,work):
        api,client,release=self._fresh()
        api.statuses.append({'context':EXTERNAL_REGRESSION_CONTEXT,'state':'success',
                             'creator':{'login':'bigtomcat6'}})
        filename='Sluice-0.1.0-macos-arm64.dmg'
        image=b'pinned candidate bytes';digest=hashlib.sha256(image).hexdigest()
        manifest={'schema_version':1,'version':'0.1.0','marketing_version':'0.1.0',
                  'commit':self.identity.commit,'actions_run_id':str(RUN_ID),'actions_run_attempt':str(RUN_ATTEMPT),'actions_job':'build-macos','dmg_filename':filename,
                  'dmg_sha256':digest,'team_id':'TESTTEAM01',
                  'app_notarization_id':'00000000-0000-0000-0000-000000000002',
                  'dmg_notarization_id':'00000000-0000-0000-0000-000000000003',
                  'checks':{**dict.fromkeys(REQUIRED_CHECKS,True),'unit_regression':False,
                            'developer_tools_on_path':False},'regression':EXTERNAL_REGRESSION}
        api.asset_bytes={11:image,12:(digest+'  '+filename+'\n').encode(),13:json.dumps(manifest).encode()}
        api.assets=[{'id':i,'name':name,'state':'uploaded','size':len(api.asset_bytes[i])}
                    for i,name in [(11,filename),(12,filename+'.sha256'),(13,'release-manifest.json')]]
        original=api.request
        def request(method,url,**kwargs):
            path=urlsplit(url).path
            if '/releases/assets/' in path:
                identifier=int(path.rsplit('/',1)[1]);body=api.asset_bytes[identifier]
                if kwargs.get('download_path') is not None:
                    Path(kwargs['download_path']).write_bytes(body);return HttpResponse(200,{},b'')
                return HttpResponse(200,{},body)
            return original(method,url,**kwargs)
        api.request=request
        verified=client.verify_assets(release,self.identity,self._producer(),work)
        pin=_pin(verified)
        api.calls.clear()
        return api,client,release,pin

    def _run(self,**overrides):
        return {'id':1,'path':'.github/workflows/nightly.yml','head_branch':'main',
                'event':'workflow_dispatch','head_sha':self.identity.commit,
                'status':'completed','conclusion':'success',**overrides}

    def _reject_with(self,**changes):
        api,client,release=self._fresh()
        for key,value in changes.items():
            if key=='status':api.statuses=[value]
            elif key=='statuses':api.statuses=value
            elif key=='statuses_code':api.statuses_code=value
            elif key=='run':api.run=value
            elif key=='run_status':api.run_status=value
            elif key=='compare':api.compare_payload=value
            elif key=='compare_status':api.compare_code=value
            else:raise AssertionError(key)
        self._assert_linux_race_rejected(api,client,release)

    def test_promotion_accepts_a_verified_bot_linux_race_success(self):
        ancestor={'status':'ahead','base_commit':{'sha':self.identity.commit},
                  'merge_base_commit':{'sha':self.identity.commit}}
        cases=[('exact',{},self._run(),None),
               ('run-still-running',{},self._run(status='in_progress',conclusion=None),None),
               ('run-conclusion-failure',{},self._run(conclusion='failure'),None),
               ('exact-ignores-compare',{},self._run(),
                {'status':'diverged','base_commit':{'sha':'c'*40}}),
               ('ancestor',{'context':'CI/Linux-Race'},
                self._run(head_sha='b'*40,path='.github/workflows/nightly.yml@refs/heads/main',
                          event='schedule'),ancestor),
               ('creator-case',{'creator':{'type':'Bot','login':'GitHub-Actions[bot]'}},
                self._run(),None)]
        for label,status_changes,run,compare in cases:
            with self.subTest(case=label):
                api,client,release=self._fresh()
                api.statuses=[{**self._status(),**status_changes},
                              {**self._status(),'state':'failure'}]
                api.run=run
                if compare is not None:api.compare_payload=compare
                self._promote(api,client,release)
                comparisons=[call for call in api.calls if '/compare/' in call[1]]
                self.assertEqual(len(comparisons),2 if label=='ancestor' else 0)
                if label=='ancestor':
                    self.assertIn(self.identity.commit+'...'+'b'*40,
                                  unquote(comparisons[0][1]))
                self.assertTrue(any(call[1].endswith('/actions/runs/1')
                                    for call in api.calls))
                self.assertEqual([call for call in api.calls
                                  if urlsplit(call[1]).hostname!='api.github.com'],[])

    def test_linux_race_fetches_only_the_parsed_numeric_run_id(self):
        api,client,release=self._fresh()
        api.statuses=[self._status(target_url=RUN_URL.rsplit('/',1)[0]+'/42')]
        api.run=self._run(id=42)
        self._promote(api,client,release)
        self.assertEqual({url for method,url,_ in api.calls if '/actions/runs/' in url},
                         {'https://api.github.com/repos/'+self.client.repository+'/actions/runs/42'})

    def test_linux_race_status_url_must_be_the_canonical_same_repository_run(self):
        release=self._bound()
        prefix='https://github.com/bigtomcat6/sluice/actions/runs/'
        invalid=['http://github.com/bigtomcat6/sluice/actions/runs/1',
                 'https://github.example.com/bigtomcat6/sluice/actions/runs/1',
                 'https://api.github.com/bigtomcat6/sluice/actions/runs/1',
                 prefix.replace('bigtomcat6/sluice',
                                'other/sluice')+'1',
                 prefix.replace('bigtomcat6/sluice',
                                'bigtomcat6/Model-Router')+'1',
                 prefix+'1?x=1',prefix+'1#x',prefix+'1/jobs',prefix+'0',prefix+'01',
                 prefix+'1'*21,prefix+'1/',prefix,prefix.rstrip('/'),
                 'https://github.com/bigtomcat6/sluice/pull/1',
                 None,123]
        for url in invalid:
            with self.subTest(url=url):
                self.api.statuses=[self._status(target_url=url)]
                self._assert_linux_race_rejected(self.api,self.client,release)
        status=self._status();del status['target_url']
        with self.subTest(url='missing'):
            self.api.statuses=[status]
            self._assert_linux_race_rejected(self.api,self.client,release)

    def test_linux_race_status_unreadable_or_not_the_newest_bot_success_is_rejected(self):
        invalid=[('statuses-http',{'statuses_code':404}),
                 ('statuses-http-server',{'statuses_code':500}),
                 ('statuses-payload',{'statuses':{'message':'fixture'}}),
                 ('statuses-empty',{'statuses':[]}),
                 ('status-failure',{'status':self._status(state='failure')}),
                 ('status-pending',{'status':self._status(state='pending')}),
                 ('status-creator',{'status':self._status(creator={'login':'other'})}),
                 ('status-creator-missing',{'status':self._status(creator=None)})]
        for label,changes in invalid:
            with self.subTest(case=label):
                self._reject_with(**changes)

    def test_linux_race_run_metadata_must_describe_this_repository_nightly(self):
        changed='b'*40
        compare=lambda status,**fields: {'status':status,
                                         'base_commit':{'sha':self.identity.commit},
                                         'merge_base_commit':{'sha':self.identity.commit},**fields}
        invalid=[
            ('run-http',{'run_status':404}),('run-http-server',{'run_status':500}),
            ('run-payload',{'run':[]}),('run-id-mismatch',{'run':self._run(id=7)}),
            ('run-id-string',{'run':self._run(id='1')}),('run-id-bool',{'run':self._run(id=True)}),
            ('run-id-float',{'run':self._run(id=1.0)}),
            ('run-path',{'run':self._run(path='.github/workflows/ci.yml')}),
            ('run-path-ref',{'run':self._run(path='.github/workflows/nightly.yml@refs/heads/dev')}),
            ('run-path-missing',{'run':self._run(path=None)}),
            ('run-branch',{'run':self._run(head_branch='dev')}),
            ('run-branch-missing',{'run':self._run(head_branch=None)}),
            ('run-event',{'run':self._run(event='push')}),
            ('run-event-missing',{'run':self._run(event=None)}),
            ('run-head-uppercase',{'run':self._run(head_sha='A'*40)}),
            ('run-head-short',{'run':self._run(head_sha='a'*39)}),
            ('run-head-nonhex',{'run':self._run(head_sha='g'*40)}),
            ('run-head-long',{'run':self._run(head_sha='a'*41)}),
            ('run-head-missing',{'run':self._run(head_sha=None)}),
            ('compare-behind',{'run':self._run(head_sha=changed),
                               'compare':compare('behind')}),
            ('compare-diverged',{'run':self._run(head_sha=changed),
                                 'compare':compare('diverged')}),
            ('compare-identical',{'run':self._run(head_sha=changed),
                                  'compare':compare('identical')}),
            ('compare-http',{'run':self._run(head_sha=changed),'compare_status':500}),
            ('compare-payload',{'run':self._run(head_sha=changed),'compare':[]}),
            ('compare-base',{'run':self._run(head_sha=changed),
                             'compare':compare('ahead',base_commit={'sha':'c'*40})}),
            ('compare-merge-base',{'run':self._run(head_sha=changed),
                                   'compare':compare('ahead',merge_base_commit={'sha':'c'*40})}),
            ('compare-base-missing',{'run':self._run(head_sha=changed),
                                     'compare':{'status':'ahead',
                                                'merge_base_commit':{'sha':self.identity.commit}}}),
            ('compare-merge-base-missing',{'run':self._run(head_sha=changed),
                                           'compare':{'status':'ahead',
                                                      'base_commit':{'sha':self.identity.commit}}})]
        for label,changes in invalid:
            with self.subTest(case=label):
                self._reject_with(**changes)

    def test_newer_case_variant_linux_race_failure_blocks_older_success(self):
        release=self.client.ensure_draft(self.identity)
        self.client.write_journal(release,self._journal())
        # The older success is fully passable (canonical URL plus a matching run),
        # so only the newer case-variant failure can explain the rejection.
        statuses=[self._status(context='CI/Linux-Race',state='failure'),self._status()]
        original=self.client._json
        def json_with_statuses(method,path,*args,**kwargs):
            if '/statuses?' in path:return statuses
            return original(method,path,*args,**kwargs)
        with tempfile.TemporaryDirectory() as tmp, \
             patch.object(self.client,'verify_assets',return_value={'checks':{'unit_regression':True}}), \
             patch.object(self.client,'_json',side_effect=json_with_statuses):
            with self.assertRaisesRegex(ReleaseError,'linux_race_not_verified'):
                self.client.promote(release,self.identity,self._producer(),Path(tmp))
            self.assertFalse(any(call[1].endswith('/actions/runs/1')
                                 for call in self.api.calls))
        self.assertNotIn(self.identity.tag,self.api.tags)
        self.assertTrue(self.api.releases[0]['draft'])

    def test_linux_race_status_change_during_run_proof_blocks_all_writes(self):
        newer={'status':self._status(state='failure'),
               'untrusted-pending':self._status(state='pending',creator={'login':'other'}),
               'newer-success':self._status(target_url=RUN_URL.rsplit('/',1)[0]+'/2')}
        for label,status in newer.items():
            with self.subTest(case=label):
                api,client,release=self._fresh()
                def change_status(status=status):
                    api.statuses=[status,self._status()]
                api.on_run=change_status
                self._assert_linux_race_rejected(api,client,release,status_reads=2)
                self.assertTrue(any(call[1].endswith('/actions/runs/1')
                                    for call in api.calls))

    def test_linux_race_failure_during_asset_verification_blocks_all_writes(self):
        trusted={'context':LINUX_RACE_CONTEXT,'state':'success','creator':{'login':LINUX_RACE_CREATOR}}
        for existing_tag in (False,True):
            with self.subTest(existing_tag=existing_tag):
                api=Api();client=GitHubClient(api,self.client.repository,'FIXTURE_GH_TOKEN',
                                              expected_team_id='TESTTEAM01',candidate_tag=self.candidate)
                release=client.ensure_draft(self.identity)
                client.write_journal(release,self._journal())
                if existing_tag:api.tags[self.identity.tag]=self.identity.commit
                def verify_assets(*args,**kwargs):
                    api.statuses=[{**trusted,'state':'failure'},trusted]
                    return {'checks':{'unit_regression':True}}
                with tempfile.TemporaryDirectory() as tmp,patch.object(client,'verify_assets',side_effect=verify_assets):
                    with self.assertRaisesRegex(ReleaseError,'linux_race_not_verified'):
                        client.promote(release,self.identity,self._producer(),Path(tmp))
                if existing_tag:self.assertEqual(api.tags[self.identity.tag],self.identity.commit)
                else:self.assertNotIn(self.identity.tag,api.tags)
                self.assertTrue(api.releases[0]['draft'])
                published=[call for call in api.calls if call[0]=='PATCH'
                           and json.loads(call[2].get('body') or b'{}').get('draft') is False]
                self.assertEqual(published,[])

    def test_unknown_promotion_response_is_reconciled_without_a_second_publish(self):
        release=self.client.ensure_draft(self.identity)
        self.client.write_journal(release,self._journal())
        original=self.api.request;published=[]
        def request(method,url,**kwargs):
            response=original(method,url,**kwargs)
            if method=='PATCH' and json.loads(kwargs['body']).get('draft') is False:
                published.append(url);raise ReleaseError('http_transport_error')
            return response
        self.api.request=request
        with tempfile.TemporaryDirectory() as tmp,patch.object(self.client,'verify_assets',return_value={}):
            self.assertEqual(self.client.promote(release,self.identity,self._producer(),Path(tmp))['status'],'published')
        self.assertEqual(len(published),1)

    def test_new_requests_require_a_candidate_and_promotion_refuses_a_conflicting_formal_tag(self):
        client=GitHubClient(self.api,'bigtomcat6/sluice','FIXTURE_GH_TOKEN')
        with self.assertRaisesRegex(ReleaseError,'candidate_reference_required'):client.ensure_draft(self.identity)
        self.assertEqual(self.api.calls,[])
        release=self.client.ensure_draft(self.identity)
        self.client.write_journal(release,self._journal())
        self.api.tags[self.identity.tag]='b'*40
        with tempfile.TemporaryDirectory() as tmp,patch.object(self.client,'verify_assets',return_value={}):
            with self.assertRaisesRegex(ReleaseError,'tag_mismatch'):self.client.promote(release,self.identity,self._producer(),Path(tmp))
        self.assertTrue(self.api.releases[0]['draft'])
    def test_wrong_tag_or_diverged_source_never_creates_a_release(self):
        for sha,tag,status in [('b'*40,None,'diverged'),('a'*40,'b'*40,'ahead')]:
            self.api.sha=sha;self.api.tag=tag;self.api.compare_status=status
            with self.assertRaises(ReleaseError):self.client.ensure_draft(self.identity)
        self.assertFalse(any(m=='POST' and u.endswith('/releases') for m,u,_ in self.api.calls))
    def test_existing_draft_is_idempotent_and_published_release_is_immutable(self):
        self.assertEqual(self.client.ensure_draft(self.identity),1);self.assertEqual(self.client.ensure_draft(self.identity),1)
        self.assertEqual(sum(m=='POST' and u.endswith('/releases') for m,u,_ in self.api.calls),1)
        self.api.releases[0]['draft']=False
        with self.assertRaises(ReleaseError):self.client.ensure_draft(self.identity)
    def test_partial_asset_conflict_is_never_overwritten(self):
        release=self.client.ensure_draft(self.identity);self.api.assets=[{'id':10,'name':'asset','state':'starter','size':1}]
        with tempfile.TemporaryDirectory() as tmp:
            path=Path(tmp)/'asset';path.write_bytes(b'complete')
            with self.assertRaises(ReleaseError):self.client.upload_asset(release,path)
        self.assertFalse(any(m=='DELETE' or 'uploads.github.com' in u for m,u,_ in self.api.calls))

    def test_binary_asset_upload_requests_json_response_and_streams_raw_file(self):
        release=self.client.ensure_draft(self.identity);self.api.require_upload_json_accept=True
        with tempfile.TemporaryDirectory() as tmp:
            path=Path(tmp)/'asset';path.write_bytes(b'actual binary payload')
            with patch.object(Path,'read_bytes',side_effect=AssertionError('buffered upload')):
                self.assertEqual(self.client.upload_asset(release,path)['state'],'uploaded')
        headers=self.api.calls[-1][2]['headers']
        self.assertEqual(headers['Accept'],'application/vnd.github+json')
        self.assertEqual(headers['Content-Type'],'application/octet-stream')

    def test_downloaded_manifest_source_run_and_final_bytes_must_all_match(self):
        import hashlib
        run=str(RUN_ID)
        image=b'final immutable DMG bytes';digest=hashlib.sha256(image).hexdigest()
        filename='Sluice-0.1.0-macos-arm64.dmg'
        manifest={'schema_version':1,'version':'0.1.0','marketing_version':'0.1.0','commit':'a'*40,'actions_run_id':str(RUN_ID),'actions_run_attempt':str(RUN_ATTEMPT),'actions_job':'build-macos','dmg_filename':filename,'dmg_sha256':digest,'team_id':'TESTTEAM01','app_notarization_id':'00000000-0000-0000-0000-000000000002','dmg_notarization_id':'00000000-0000-0000-0000-000000000003','checks':{name:True for name in ['unit_regression','developer_id','app_notarization','dmg_notarization','gatekeeper','readonly_mount','mount_detached','health','snapshot','normal_exit','private_state']}}
        manifest['checks']['developer_tools_on_path']=False
        manifest['checks']['core_prepared']=True
        self.client.ensure_draft(self.identity)
        bodies={1:image,2:(digest+'  '+filename+'\n').encode(),3:json.dumps(manifest).encode()}
        original=self._serve_downloads(bodies)
        self.api.assets=[{'id':i,'name':name,'state':'uploaded','size':len(bodies[i])} for i,name in [(1,filename),(2,filename+'.sha256'),(3,'release-manifest.json')]]
        with tempfile.TemporaryDirectory() as tmp:
            verified=self.client.verify_assets(1,self.identity,self._producer(),Path(tmp))
            self.assertEqual((verified['actions_run_id'],verified['actions_run_attempt'],verified['actions_job']),(RUN_ID,RUN_ATTEMPT,'build-macos'))
            from scripts.release.github import verification_proof,proof_sha256
            proof=verification_proof(verified,self.identity)
            self.assertEqual((proof['release_id'],proof['actions_run_id'],proof['actions_run_attempt'],proof['actions_job'],proof['actions_job_id'],proof['dmg_sha256']),(1,RUN_ID,RUN_ATTEMPT,'build-macos',JOB_ID,digest))
            self.assertEqual(proof['manifest_sha256'],hashlib.sha256(bodies[3]).hexdigest())
            self.assertEqual(proof['sidecar_sha256'],hashlib.sha256(bodies[2]).hexdigest())
            self.assertEqual([a['name'] for a in proof['assets']],
                             sorted(['release-manifest.json',filename,filename+'.sha256']))
            self.assertEqual({a['id'] for a in proof['assets']},{1,2,3})
            self.assertEqual(proof_sha256(proof),verified['proof_sha256'])
            altered=json.loads(json.dumps(proof));altered['assets'][0]['id']+=1
            self.assertNotEqual(proof_sha256(altered),verified['proof_sha256'])
            missing_proof={**manifest,'checks':{k:v for k,v in manifest['checks'].items() if k!='core_prepared'}}
            bodies[3]=json.dumps(missing_proof).encode();self.api.assets[2]['size']=len(bodies[3])
            with self.assertRaisesRegex(ReleaseError,'release_checks_incomplete'):
                self.client.verify_assets(1,self.identity,self._producer(),Path(tmp))
            from scripts.release.github import EXTERNAL_REGRESSION
            trial={**manifest,'checks':{**manifest['checks'],'unit_regression':False},'regression':dict(EXTERNAL_REGRESSION)}
            bodies[3]=json.dumps(trial).encode();self.api.assets[2]['size']=len(bodies[3])
            self.assertFalse(self.client.verify_assets(1,self.identity,self._producer(),Path(tmp))['checks']['unit_regression'])
            trial['regression']={'scope':'hosted'};bodies[3]=json.dumps(trial).encode();self.api.assets[2]['size']=len(bodies[3])
            with self.assertRaisesRegex(ReleaseError,'release_checks_incomplete'):
                self.client.verify_assets(1,self.identity,self._producer(),Path(tmp))
            for field,value in [('commit','b'*40),('actions_run_id','1'),('actions_run_attempt','2'),('actions_job','other'),('dmg_sha256','0'*64)]:
                changed={**manifest,field:value};bodies[3]=json.dumps(changed).encode();self.api.assets[2]['size']=len(bodies[3])
                with self.subTest(field=field),self.assertRaises(ReleaseError):self.client.verify_assets(1,self.identity,self._producer(),Path(tmp))
        self.api.request=original

    def test_existing_tag_is_authoritative_when_github_returns_a_branch_target(self):
        self.client.ensure_draft(self.identity);self.api.releases[0]['target_commitish']='main'
        self.assertEqual(self.client.ensure_draft(self.identity),1)

    def test_journal_survives_reread_and_cannot_replace_a_bound_run(self):
        release=self.client.ensure_draft(self.identity)
        journal={'request_id':'first','reference_id':'ref','workflow_id':'workflow','product_id':'product','commit':'a'*40,'known_run_ids':[],'requested_at':1700000000,'run_id':None}
        self.client.write_journal(release,journal)
        self.assertEqual(self.client.read_journal(release),journal)
        bound={**journal,'run_id':'run-1'};self.client.write_journal(release,bound)
        with self.assertRaises(ReleaseError):self.client.write_journal(release,{**bound,'run_id':'run-2'})
        self.assertEqual(self.client.read_journal(release)['run_id'],'run-1')

    def test_journal_update_preserves_draft_tag_source_and_state(self):
        release=self.client.ensure_draft(self.identity);self.api.reset_draft_tag=True
        journal={'request_id':'first','commit':'a'*40,'run_id':None,'phase':'prepared'}
        self.client.write_journal(release,journal)
        self.assertEqual(self.client.read_journal(release),journal)
        payload=json.loads(next(args['body'] for method,url,args in reversed(self.api.calls) if method=='PATCH'))
        self.assertEqual((payload['tag_name'],payload['draft'],payload['prerelease']),(self.candidate,True,False))
        # The exact tag ref already pins the commit; Release must not move it.
        self.assertNotIn('target_commitish',payload)
        self.assertEqual(self.api.tag,'a'*40)

    def test_journal_rejects_a_mismatched_update_response_before_any_build(self):
        release=self.client.ensure_draft(self.identity);original=self.api.request
        def request(method,url,**kwargs):
            result=original(method,url,**kwargs)
            if method=='PATCH':
                data=json.loads(result.body);data['tag_name']='unexpected-tag'
                return HttpResponse(result.status,result.headers,json.dumps(data).encode())
            return result
        self.api.request=request
        with self.assertRaisesRegex(ReleaseError,'release_target_mismatch'):
            self.client.write_journal(release,{'commit':'a'*40,'run_id':None})

    def test_journal_write_requires_the_exact_record_in_the_update_response(self):
        release=self.client.ensure_draft(self.identity);original=self.api.request
        def request(method,url,**kwargs):
            response=original(method,url,**kwargs)
            if method=='PATCH':
                data=json.loads(response.body)
                data['body']='<!-- model-router-release:'+json.dumps({'schema_version':1,'version':'0.1.0','commit':'a'*40,'candidate_tag':self.candidate,'journal':None})+' -->'
                return HttpResponse(response.status,response.headers,json.dumps(data).encode())
            return response
        self.api.request=request
        with self.assertRaisesRegex(ReleaseError,'journal_update_mismatch'):
            self.client.write_journal(release,{'commit':'a'*40,'run_id':None})

    def test_actions_job_is_the_unique_completed_hosted_job_from_the_exact_attempt(self):
        expected={key:value for key,value in self._producer().items() if key!='actions_job_id'}
        self.assertEqual(self.client.require_actions_job(expected),self._producer())
        calls=[url for _,url,_ in self.api.calls]
        self.assertTrue(any(url.endswith('/actions/runs/'+str(RUN_ID)+'/attempts/1') for url in calls))
        self.assertTrue(any('/actions/runs/'+str(RUN_ID)+'/attempts/1/jobs?' in url for url in calls))
        self.assertFalse(any(url.endswith('/actions/runs/'+str(RUN_ID)) for url in calls))
        # The attempt endpoint is authoritative even when the run's latest
        # attempt is newer; the producer must stay bound to attempt 1.
        self.api.attempt_runs={1:dict(self.api.release_run)}
        self.api.attempt_jobs={1:[dict(self.api.jobs[0])]}
        self.api.release_run={**self.api.release_run,'run_attempt':2}
        self.api.jobs=[{**self.api.jobs[0],'run_attempt':2}]
        self.api.calls.clear()
        self.assertEqual(self.client.require_actions_job(expected),self._producer())
        self.assertFalse(any('/attempts/2' in url for _,url,_ in self.api.calls))

    def test_actions_job_rejects_a_wrong_run_attempt_job_or_runner(self):
        base_expected={key:value for key,value in self._producer().items() if key!='actions_job_id'}
        run_changes=[
            ('path',{'path':'.github/workflows/ci.yml'}),
            ('path-ref',{'path':'.github/workflows/release-macos.yml@refs/heads/dev'}),
            ('event',{'event':'push'}),('branch',{'head_branch':'dev'}),
            ('dispatch',{'head_sha':'b'*40}),('attempt',{'run_attempt':2}),
            ('id',{'id':RUN_ID+1}),('repository',{'repository':{'full_name':'other/repo'}}),
            ('repository-missing',{'repository':None})]
        job_changes=[
            ('name',{'name':'release'}),('id',{'id':0}),('run-id',{'run_id':RUN_ID+1}),
            ('attempt',{'run_attempt':2}),('branch',{'head_branch':'dev'}),
            ('dispatch',{'head_sha':'b'*40}),('status',{'status':'in_progress'}),
            ('conclusion',{'conclusion':'failure'}),('labels',{'labels':['ubuntu-24.04']}),
            ('labels-missing',{'labels':None}),('runner-group',{'runner_group_name':'Default'})]
        for label,changes in run_changes:
            with self.subTest(case='run-'+label):
                api=Api();api.release_run.update(changes);client=self._client(api)
                with self.assertRaises(ReleaseError):client.require_actions_job(base_expected)
        for label,changes in job_changes:
            with self.subTest(case='job-'+label):
                api=Api();api.jobs[0].update(changes);client=self._client(api)
                with self.assertRaises(ReleaseError):client.require_actions_job(base_expected)
        api=Api();api.jobs.append({'id':JOB_ID+1,'run_id':RUN_ID,'run_attempt':RUN_ATTEMPT,
                                   'name':'build-macos','head_branch':'main','head_sha':DISPATCH,
                                   'status':'completed','conclusion':'success',
                                   'labels':['macos-26'],'runner_group_name':'GitHub Actions'})
        with self.assertRaisesRegex(ReleaseError,'missing_or_ambiguous'):
            self._client(api).require_actions_job(base_expected)
        api=Api();api.jobs[0]['name']='release'
        with self.assertRaisesRegex(ReleaseError,'missing_or_ambiguous'):
            self._client(api).require_actions_job(base_expected)

    def test_actions_journal_requires_numeric_producer_coordinates(self):
        prepared=self._journal()
        self.assertEqual(self.client.actions_journal(prepared),
                         {'commit':'a'*40,'dispatch_sha':DISPATCH,'actions_run_id':RUN_ID,
                          'actions_run_attempt':RUN_ATTEMPT,'actions_job':'build-macos'})
        verified=self._journal(phase='verified',actions_job_id=JOB_ID)
        self.assertEqual(self.client.actions_journal(verified,require_verified=True)['actions_job_id'],JOB_ID)
        with self.assertRaisesRegex(ReleaseError,'journal_unverified'):
            self.client.actions_journal(prepared,require_verified=True)
        with self.assertRaisesRegex(ReleaseError,'journal_required'):
            self.client.actions_journal({'phase':'bound','run_id':'run'})
        for field in ['commit','dispatch_sha','actions_run_id','actions_run_attempt','actions_job']:
            changed={**prepared,field:None}
            with self.subTest(field=field),self.assertRaisesRegex(ReleaseError,'journal_invalid'):
                self.client.actions_journal(changed)
        with self.assertRaisesRegex(ReleaseError,'journal_invalid'):
            self.client.actions_journal({**verified,'actions_job_id':None},require_verified=True)

    def test_durable_journal_proof_is_required_for_resume(self):
        identity=self.identity
        run,manifest,bodies,assets=self._legacy_fixture()
        release=self.client.ensure_draft(identity)
        bodies[3]=json.dumps(manifest).encode();assets[2]['size']=len(bodies[3])
        self.api.assets=assets;original=self._serve_downloads(bodies)
        try:
            with tempfile.TemporaryDirectory() as tmp:
                verified=self.client.verify_assets(release,identity,self._producer(),Path(tmp))
        finally:self.api.request=original
        proof=verification_proof(verified,identity)
        journal=self._journal(phase='verified',actions_job_id=JOB_ID,proof=proof,
                              proof_sha256=verified['proof_sha256'])
        self.assertEqual(require_journal_proof(journal,identity)['proof'],proof)
        for field,value in [('actions_job_id',JOB_ID+1),('proof_sha256','0'*64),
                            ('dispatch_sha','b'*40),('proof',{**proof,'release_id':2})]:
            with self.subTest(field=field),self.assertRaises(ReleaseError):
                require_journal_proof({**journal,field:value},identity)
        self.client.write_journal(release,journal)
        self.api.sha='b'*40
        self.assertEqual(self.client.bound_identity('0.1.0',require_verified=True),identity)
        with self.assertRaisesRegex(ReleaseError,'journal_unverified'):
            require_journal_proof(self._journal(),identity)

    def test_promote_rejects_a_producer_that_is_not_the_journal_binding(self):
        release=self._bound()
        with tempfile.TemporaryDirectory() as tmp:
            with self.assertRaisesRegex(ReleaseError,'journal_identity_mismatch'):
                self.client.promote(release,self.identity,
                                    self._producer(actions_run_id=RUN_ID+1),Path(tmp))

    def test_resume_identity_requires_a_bound_private_draft_on_default_ancestry(self):
        release=self.client.ensure_draft(self.identity)
        journal={'commit':'a'*40,'run_id':'00000000-0000-0000-0000-000000000001','phase':'bound'}
        self.client.write_journal(release,journal);self.api.sha='b'*40;before=len(self.api.calls)
        self.assertEqual(self.client.bound_identity('0.1.0'),self.identity)
        self.assertTrue(all(method=='GET' for method,_,_ in self.api.calls[before:]))
        self.api.compare_status='diverged'
        with self.assertRaisesRegex(ReleaseError,'source_not_default_branch'):self.client.bound_identity('0.1.0')
        self.api.compare_status='ahead';self.api.releases[0]['draft']=False
        with self.assertRaisesRegex(ReleaseError,'published_release_immutable'):self.client.bound_identity('0.1.0')

    def test_resume_identity_refuses_unbound_or_moved_tag_without_writes(self):
        release=self.client.ensure_draft(self.identity)
        for journal in [None,{'commit':'a'*40,'phase':'prepared','run_id':None},{'commit':'b'*40,'phase':'bound','run_id':'run'}]:
            if journal is not None:self.client.write_journal(release,journal)
            before=len(self.api.calls)
            with self.assertRaisesRegex(ReleaseError,'release_(bound_request_required|actions_journal_invalid|journal_identity_mismatch)'):self.client.bound_identity('0.1.0')
            self.assertTrue(all(method=='GET' for method,_,_ in self.api.calls[before:]))
            # Each invalid fixture starts with an unbound marker, not a rebind.
            self.api.releases=[];self.api.tag=None;release=self.client.ensure_draft(self.identity)
        self.client.write_journal(release,{'commit':'a'*40,'phase':'bound','run_id':'run'})
        self.api.tag='b'*40
        with self.assertRaisesRegex(ReleaseError,'tag_mismatch'):self.client.bound_identity('0.1.0')

    def test_asset_fingerprint_is_the_canonical_sorted_descriptor_digest(self):
        first={'name':'b','id':2,'size':20,'sha256':'1'*64}
        second={'name':'a','id':1,'size':10,'sha256':'2'*64}
        expected=hashlib.sha256(json.dumps([second,first],sort_keys=True,separators=(',',':')).encode()).hexdigest()
        self.assertEqual(asset_fingerprint([first,second]),expected)
        self.assertEqual(asset_fingerprint([second,first]),expected)
        for invalid in [None,{},[{'name':'a','id':1,'size':10,'sha256':'0'*64,'extra':True}],
                        [{'name':'a','id':True,'size':10,'sha256':'0'*64}],
                        [{'name':'a','id':1,'size':-1,'sha256':'0'*64}],
                        [{'name':'a','id':1,'size':10,'sha256':'0'*63}],
                        [second,{**first,'name':'a'}]]:
            with self.subTest(invalid=invalid),self.assertRaisesRegex(ReleaseError,'release_proof_incomplete'):
                asset_fingerprint(invalid)

    def test_release_create_journal_and_publish_never_send_target_commitish(self):
        release=self.client.ensure_draft(self.identity)
        create=json.loads(next(args['body'] for method,url,args in self.api.calls
                               if method=='POST' and url.endswith('/releases')))
        self.assertNotIn('target_commitish',create)
        self.assertEqual(self.api.tags[self.candidate],self.identity.commit)
        self.client.write_journal(release,self._journal())
        journal_patch=json.loads(next(args['body'] for method,url,args in reversed(self.api.calls)
                                      if method=='PATCH' and url.endswith('/releases/1')))
        self.assertNotIn('target_commitish',journal_patch)
        with tempfile.TemporaryDirectory() as tmp, \
             patch.object(self.client,'verify_assets',return_value={'checks':{'unit_regression':True}}):
            self.client.promote(release,self.identity,self._producer(),Path(tmp))
        publish=[json.loads(args['body']) for method,url,args in self.api.calls
                 if method=='PATCH' and url.endswith('/releases/1')
                 and json.loads(args['body']).get('draft') is False]
        self.assertEqual(len(publish),1)
        self.assertNotIn('target_commitish',publish[0])
        self.assertEqual(self.api.tags[self.identity.tag],self.identity.commit)

    def test_tag_creation_failure_reports_tag_sha_status_without_creating_a_release(self):
        original=self.api.request;output=io.StringIO()
        def request(method,url,**kwargs):
            if method=='POST' and urlsplit(url).path.endswith('/git/refs'):
                return HttpResponse(403,{},b'{"message":"Resource not accessible by integration"}')
            return original(method,url,**kwargs)
        self.api.request=request
        with contextlib.redirect_stdout(output):
            with self.assertRaisesRegex(ReleaseError,'release_tag_create_failed'):
                self.client.ensure_draft(self.identity)
        event=json.loads(output.getvalue().strip())
        self.assertEqual((event['event'],event['tag'],event['commit'],event['code']),
                         ('release_tag_create_failed',self.candidate,
                          self.identity.commit,'github_http_403'))
        self.assertNotIn(self.candidate,self.api.tags)
        self.assertEqual(self.api.releases,[])
        self.assertNotIn('public-fixture',output.getvalue())

    def test_new_candidate_draft_accepts_an_ancestor_of_the_default_head(self):
        self.api.sha='b'*40
        release=self.client.ensure_draft(self.identity)
        body=json.loads(next(args['body'] for method,url,args in self.api.calls
                              if method=='POST' and url.endswith('/releases')))
        marker=json.loads(body['body'].split('<!-- model-router-release:')[1].split(' -->')[0])
        comparison=[url for method,url,_ in self.api.calls if '/compare/' in url]
        self.assertEqual(release,1)
        self.assertEqual(self.api.tags[self.candidate],self.identity.commit)
        self.assertNotIn('target_commitish',body)
        self.assertEqual((body['tag_name'],body['draft']),(self.candidate,True))
        self.assertEqual(marker['commit'],self.identity.commit)
        self.assertEqual(unquote(comparison[0]).split('/compare/')[1],
                         self.identity.commit+'...'+'b'*40)

    def test_new_candidate_draft_accepts_a_reported_identical_source(self):
        self.api.sha='b'*40;self.api.compare_status='identical'
        self.assertEqual(self.client.ensure_draft(self.identity),1)
        self.assertEqual(self.api.releases[0]['tag_name'],self.candidate)

    def test_new_candidate_draft_refuses_diverged_or_behind_default_source(self):
        for status in ['diverged','behind']:
            api=Api();api.sha='b'*40;api.compare_status=status
            client=self._client(api)
            before=len(api.calls)
            with self.subTest(status=status),self.assertRaisesRegex(ReleaseError,'release_source_not_default_branch'):
                client.ensure_draft(self.identity)
            self.assertEqual(api.releases,[])
            self.assertFalse(any(method!='GET' for method,_,_ in api.calls[before:]))

    def test_external_regression_gate_state_separates_missing_pending_and_untrusted_proofs(self):
        from scripts.release.github import EXTERNAL_REGRESSION_CONTEXT
        success={'context':EXTERNAL_REGRESSION_CONTEXT,'state':'success',
                 'creator':{'login':'bigtomcat6'}}
        cases=[([],'pending'),([{**success,'state':'pending'}],'pending'),
               ([{**success,'state':'failure'}],'failed'),([{**success,'state':'error'}],'failed'),
               ([{**success,'creator':{'login':'other'}}],'failed'),
               ([{**success,'creator':None}],'failed'),([success],'ready')]
        for statuses,expected in cases:
            with self.subTest(expected=expected,statuses=statuses):
                self.api.statuses=statuses
                state=self.client.external_regression_state(self.identity)
                self.assertEqual(state['state'],expected)
                if expected=='ready':self.assertEqual(state['status'],success)

    def test_linux_race_gate_state_waits_only_for_missing_or_pending_and_fails_closed_on_bad_proof(self):
        pending=self._status(state='pending')
        failure=self._status(state='failure')
        wrong_creator=self._status(creator={'login':'other'})
        bad_url=self._status(target_url='https://github.com/other/sluice/actions/runs/1')
        bad_run={'id':1,'path':'.github/workflows/nightly.yml','head_branch':'main',
                 'event':'workflow_dispatch','head_sha':'b'*40}
        cases=[([],'pending'),([pending],'pending'),([failure],'failed'),
               ([failure,self._status()],'failed'),([wrong_creator],'failed'),
               ([bad_url],'failed'),([self._status()],'ready')]
        for statuses,expected in cases:
            with self.subTest(expected=expected,statuses=statuses):
                api=Api();api.statuses=statuses
                client=self._client(api)
                state=client.linux_race_state(self.identity)
                self.assertEqual(state['state'],expected)
        api=Api();api.statuses=[self._status()]
        api.run=bad_run;api.compare_status='behind'
        self.assertEqual(self._client(api).linux_race_state(self.identity)['state'],'failed')

    def test_linux_race_gate_state_retries_a_transient_run_read_but_not_a_bad_run(self):
        api=Api();client=self._client(api)
        original=client._json;calls={'run':0}
        def transient_run(method,path,*args,**kwargs):
            if path.endswith('/actions/runs/1'):
                calls['run']+=1
                if calls['run']==1:raise ReleaseError('github_http_502')
            return original(method,path,*args,**kwargs)
        with patch.object(client,'_json',side_effect=transient_run):
            with self.assertRaisesRegex(ReleaseError,'github_http_502'):
                client.linux_race_state(self.identity)
        self.assertEqual(calls['run'],1)
        # A 404 or malformed run is a closed proof failure, not a missing gate.
        api.run_status=404
        self.assertEqual(self._client(api).linux_race_state(self.identity)['state'],'failed')

    def test_untrusted_pending_status_for_macos_or_linux_is_failed_not_waited(self):
        from scripts.release.github import EXTERNAL_REGRESSION_CONTEXT,LINUX_RACE_CONTEXT
        cases=[(EXTERNAL_REGRESSION_CONTEXT,{'login':'bigtomcat6'},
                {'context':EXTERNAL_REGRESSION_CONTEXT,'state':'pending','creator':{'login':'other'}}),
               (LINUX_RACE_CONTEXT,{'login':LINUX_RACE_CREATOR},
                {'context':LINUX_RACE_CONTEXT,'state':'pending','creator':{'login':'other'},
                 'target_url':RUN_URL})]
        for context,creator,pending in cases:
            with self.subTest(context=context):
                self.api.statuses=[pending]
                if context==LINUX_RACE_CONTEXT:state=self.client.linux_race_state(self.identity)
                else:state=self.client.external_regression_state(self.identity)
                self.assertEqual(state['state'],'failed')
                self.assertEqual(state['reason'],'creator')

    def test_promotion_revalidates_macos_after_slow_linux_run_proof_before_any_write(self):
        from scripts.release.github import EXTERNAL_REGRESSION_CONTEXT
        api=Api();client=self._client(api)
        release=client.ensure_draft(self.identity)
        client.write_journal(release,self._journal())
        macos={'context':EXTERNAL_REGRESSION_CONTEXT,'state':'success','creator':{'login':'bigtomcat6'}}
        api.statuses=[self._status(),macos]
        original=client._json;reads={'status':0}
        def flip_macos_on_run(method,path,*args,**kwargs):
            if path.endswith('/actions/runs/1'):
                api.statuses=[self._status(),{**macos,'state':'failure'}]
            return original(method,path,*args,**kwargs)
        def count_status(method,path,*args,**kwargs):
            if path.endswith('/statuses?per_page=100'):reads['status']+=1
            return flip_macos_on_run(method,path,*args,**kwargs)
        with tempfile.TemporaryDirectory() as tmp, \
             patch.object(client,'verify_assets',return_value={'checks':{'unit_regression':False}}), \
             patch.object(client,'_json',side_effect=count_status):
            with self.assertRaisesRegex(ReleaseError,'external_regression_not_verified'):
                client.promote(release,self.identity,self._producer(),Path(tmp))
        self.assertNotIn(self.identity.tag,api.tags)
        self.assertTrue(api.releases[0]['draft'])
        self.assertGreaterEqual(reads['status'],2)

    def test_promotion_rechecks_both_gates_after_a_separately_created_tag_before_publication(self):
        from scripts.release.github import EXTERNAL_REGRESSION_CONTEXT
        api=Api();client=self._client(api)
        release=client.ensure_draft(self.identity)
        client.write_journal(release,self._journal())
        api.tags[self.identity.tag]=self.identity.commit
        macos={'context':EXTERNAL_REGRESSION_CONTEXT,'state':'success','creator':{'login':'bigtomcat6'}}
        api.statuses=[self._status(),macos]
        original=client._json
        def flip_on_separate_tag(method,path,*args,**kwargs):
            result=original(method,path,*args,**kwargs)
            if '/git/ref/tags/'+self.identity.tag in path:
                api.statuses=[self._status(),{**macos,'state':'failure'}]
            return result
        with tempfile.TemporaryDirectory() as tmp, \
             patch.object(client,'verify_assets',return_value={'checks':{'unit_regression':False}}), \
             patch.object(client,'_json',side_effect=flip_on_separate_tag):
            with self.assertRaisesRegex(ReleaseError,'external_regression_not_verified'):
                client.promote(release,self.identity,self._producer(),Path(tmp))
        self.assertTrue(api.releases[0]['draft'])
        self.assertEqual([call for call in api.calls
                          if call[0]=='PATCH' and json.loads(call[2].get('body') or b'{}').get('draft') is False],[])

    def test_final_promotion_verification_must_match_the_pinned_candidate_fingerprint(self):
        with tempfile.TemporaryDirectory() as tmp:
            api,client,release,pin=self._pinned_draft(Path(tmp))
            for changed in [{**pin,'proof_sha256':'0'*64},{**pin,'release_id':2}]:
                with self.subTest(changed=changed),self.assertRaisesRegex(ReleaseError,'release_proof_mismatch'):
                    client.promote(release,self.identity,self._producer(),Path(tmp),pinned_proof=changed)
            self.assertNotIn(self.identity.tag,api.tags)
            self.assertTrue(api.releases[0]['draft'])
            self.assertEqual(client.promote(release,self.identity,self._producer(),Path(tmp),
                                            pinned_proof=pin)['status'],'published')

    def test_gate_failure_during_tag_creation_or_reconciliation_blocks_publication(self):
        for uncertain in (False,True):
            for index,code in enumerate(('linux_race_not_verified','external_regression_not_verified')):
                with self.subTest(uncertain=uncertain,gate=code),tempfile.TemporaryDirectory() as tmp:
                    api,client,release,pin=self._pinned_draft(Path(tmp))
                    original=api.request
                    def request(method,url,**kwargs):
                        response=original(method,url,**kwargs)
                        if method=='POST' and url.endswith('/git/refs'):
                            if uncertain:raise ReleaseError('http_transport_error')
                            api.statuses.insert(0,{**api.statuses[index],'state':'failure'})
                        elif uncertain and url.endswith('/git/ref/tags/'+self.identity.tag) and response.status==200:
                            api.statuses.insert(0,{**api.statuses[index],'state':'failure'})
                        return response
                    api.request=request
                    with self.assertRaisesRegex(ReleaseError,code):
                        client.promote(release,self.identity,self._producer(),Path(tmp),pinned_proof=pin)
                    self.assertEqual(api.tags[self.identity.tag],self.identity.commit)
                    self.assertTrue(api.releases[0]['draft'])
                    self.assertNotIn('PATCH',[method for method,_,_ in api.calls])

    def test_replacement_during_linux_proof_blocks_the_next_write(self):
        for stage in ('before-tag','existing-tag','after-tag'):
            with self.subTest(stage=stage),tempfile.TemporaryDirectory() as tmp:
                api,client,release,pin=self._pinned_draft(Path(tmp))
                def replace_asset():
                    api.assets[0]={**api.assets[0],'id':14}
                    api.asset_bytes[14]=api.asset_bytes.pop(11)
                if stage=='existing-tag':api.tags[self.identity.tag]=self.identity.commit
                if stage=='after-tag':
                    original=api.request
                    def request(method,url,**kwargs):
                        response=original(method,url,**kwargs)
                        if method=='POST' and url.endswith('/git/refs'):api.on_run=replace_asset
                        return response
                    api.request=request
                else:api.on_run=replace_asset
                with self.assertRaisesRegex(ReleaseError,'^release_proof_mismatch$'):
                    client.promote(release,self.identity,self._producer(),Path(tmp),pinned_proof=pin)
                self.assertEqual(self.identity.tag in api.tags,stage!='before-tag')
                self.assertTrue(api.releases[0]['draft'])
                self.assertNotIn('PATCH',[method for method,_,_ in api.calls])

    def test_replacement_at_publication_is_reported_as_a_post_write_failure(self):
        with tempfile.TemporaryDirectory() as tmp:
            api,client,release,pin=self._pinned_draft(Path(tmp))
            original=api.request
            def request(method,url,**kwargs):
                response=original(method,url,**kwargs)
                if method=='PATCH':
                    api.assets[0]={**api.assets[0],'id':14}
                    api.asset_bytes[14]=api.asset_bytes.pop(11)
                return response
            api.request=request
            with self.assertRaisesRegex(ReleaseError,'published_release_proof_mismatch'):
                client.promote(release,self.identity,self._producer(),Path(tmp),pinned_proof=pin)
            self.assertFalse(api.releases[0]['draft'])
            self.assertEqual([method for method,_,_ in api.calls].count('PATCH'),1)

    def test_promotion_checks_macos_and_linux_from_one_current_status_snapshot(self):
        from scripts.release.github import EXTERNAL_REGRESSION_CONTEXT
        api=Api();client=self._client(api)
        release=client.ensure_draft(self.identity)
        client.write_journal(release,self._journal())
        macos={'context':EXTERNAL_REGRESSION_CONTEXT,'state':'success','creator':{'login':'bigtomcat6'}}
        api.statuses=[self._status(),macos]
        original=client._json;reads={'status':0}
        def current_snapshot(method,path,*args,**kwargs):
            if path.endswith('/statuses?per_page=100'):
                reads['status']+=1
                return [self._status(),macos]
            return original(method,path,*args,**kwargs)
        with tempfile.TemporaryDirectory() as tmp, \
             patch.object(client,'verify_assets',return_value={'checks':{'unit_regression':False}}), \
             patch.object(client,'_json',side_effect=current_snapshot):
            self.assertEqual(client.promote(release,self.identity,self._producer(),Path(tmp))['status'],'published')
        self.assertEqual(reads['status'],4)
    def _verified(self,**overrides):
        """A minimal pre-verified v1 result: no attachment bindings."""
        return {'release_id':1,'schema_version':1,
                'manifest_sha256':'e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855',
                'asset_ids':{},'asset_sizes':{},'checks':{'unit_regression':True},**overrides}
    def _verified_v2(self,**overrides):
        """A pre-verified v2 result whose attachment bindings are revalidated."""
        return {**self._verified(),'schema_version':2,'updater':{},
                'native_updater_verified':True,**overrides}
    def _legacy_fixture(self):
        """The unchanged v1 emitter's three immutable assets and manifest."""
        import hashlib
        run=str(RUN_ID)
        image=b'final immutable DMG bytes';digest=hashlib.sha256(image).hexdigest()
        filename='Sluice-0.1.0-macos-arm64.dmg'
        manifest={'schema_version':1,'version':'0.1.0','marketing_version':'0.1.0','commit':'a'*40,'actions_run_id':str(RUN_ID),'actions_run_attempt':str(RUN_ATTEMPT),'actions_job':'build-macos','dmg_filename':filename,'dmg_sha256':digest,'team_id':'TESTTEAM01','app_notarization_id':'00000000-0000-0000-0000-000000000002','dmg_notarization_id':'00000000-0000-0000-0000-000000000003','checks':{name:True for name in ['unit_regression','developer_id','app_notarization','dmg_notarization','gatekeeper','readonly_mount','mount_detached','health','snapshot','normal_exit','private_state']}}
        manifest['checks']['developer_tools_on_path']=False
        manifest['checks']['core_prepared']=True
        bodies={1:image,2:(digest+'  '+filename+'\n').encode(),3:json.dumps(manifest).encode()}
        assets=[{'id':1,'name':filename,'state':'uploaded','size':len(image)},
                {'id':2,'name':filename+'.sha256','state':'uploaded','size':len(bodies[2])},
                {'id':3,'name':'release-manifest.json','state':'uploaded','size':len(bodies[3])}]
        return run,manifest,bodies,assets
    def _updater_fixture(self):
        import hashlib
        run=str(RUN_ID)
        filename='Sluice-0.1.0-macos-arm64.dmg';updater_filename='Sluice-0.1.0-macos-arm64.app.tar.gz'
        dmg=b'final immutable DMG bytes';tar=b'updater artifact bytes'*256;signature=b'minisign signature fixture'
        manifest={'schema_version':2,'version':'0.1.0','marketing_version':'0.1.0','commit':'a'*40,
                  'actions_run_id':str(RUN_ID),'actions_run_attempt':str(RUN_ATTEMPT),'actions_job':'build-macos','dmg_filename':filename,'dmg_sha256':hashlib.sha256(dmg).hexdigest(),
                  'team_id':'TESTTEAM01','app_notarization_id':'00000000-0000-0000-0000-000000000002',
                  'dmg_notarization_id':'00000000-0000-0000-0000-000000000003',
                  'updater':{'filename':updater_filename,'sha256':hashlib.sha256(tar).hexdigest(),'size':len(tar),
                             'signature_filename':updater_filename+'.sig',
                             'signature_sha256':hashlib.sha256(signature).hexdigest(),'platform':'darwin-aarch64'},
                  'checks':{name:True for name in ['unit_regression','developer_id','app_notarization','dmg_notarization','gatekeeper','readonly_mount','mount_detached','core_prepared','health','snapshot','normal_exit','private_state']}}
        manifest['checks']['developer_tools_on_path']=False
        bodies={1:dmg,2:(manifest['dmg_sha256']+'  '+filename+'\n').encode(),3:b'',4:tar,5:signature}
        assets=[{'id':1,'name':filename,'state':'uploaded','size':len(dmg)},
                {'id':2,'name':filename+'.sha256','state':'uploaded','size':len(bodies[2])},
                {'id':3,'name':'release-manifest.json','state':'uploaded','size':0},
                {'id':4,'name':updater_filename,'state':'uploaded','size':len(tar)},
                {'id':5,'name':updater_filename+'.sig','state':'uploaded','size':len(signature)}]
        return run,manifest,bodies,assets
    def _serve_downloads(self,bodies,*,api=None):
        api=api or self.api
        original=api.request
        def request(method,url,**kwargs):
            path=urlsplit(url).path
            if '/releases/assets/' in path:
                identifier=int(path.rsplit('/',1)[1])
                api.downloads.append((identifier,kwargs.get('max_bytes'),kwargs.get('download_path') is not None))
                body=bodies[identifier]() if callable(bodies[identifier]) else bodies[identifier]
                if kwargs.get('download_path') is not None:
                    Path(kwargs['download_path']).write_bytes(body)
                    return HttpResponse(200,{},b'')
                return HttpResponse(200,{},body)
            return original(method,url,**kwargs)
        api.request=request
        return original
    def _verify_updater_assets(self,manifest,bodies,assets,*,sync=True):
        bodies[3]=json.dumps(manifest).encode()
        for asset in assets:
            if asset.get('name')=='release-manifest.json':asset['size']=len(bodies[3])
            elif sync and asset.get('id') in bodies:asset['size']=len(bodies[asset['id']])
        self.api.assets=assets;self.client.ensure_draft(self.identity)
        original=self._serve_downloads(bodies)
        try:
            with tempfile.TemporaryDirectory() as tmp:
                return self.client.verify_assets(1,self.identity,self._producer(),Path(tmp))
        finally:self.api.request=original
    def _legacy_fixture_downloads(self):
        self.api=Api();self.client=self._client(self.api)
        run,manifest,bodies,assets=self._legacy_fixture()
        self.api.assets=assets;self.client.ensure_draft(self.identity)
        original=self._serve_downloads(bodies)
        try:
            with tempfile.TemporaryDirectory() as tmp:
                self.client.verify_assets(1,self.identity,self._producer(),Path(tmp))
        finally:self.api.request=original
        self.assertEqual(self.api.downloads,
                         [(3,len(bodies[3]),False),(2,len(bodies[2]),False),(1,len(bodies[1]),True)])
    def _bound_updater(self):
        run,manifest,bodies,assets=self._updater_fixture()
        bodies[3]=json.dumps(manifest).encode();assets[2]['size']=len(bodies[3])
        self.api.assets=assets;original=self._serve_downloads(bodies)
        release=self.client.ensure_draft(self.identity)
        self.client.write_journal(release,self._journal())
        self.api.calls.clear()
        return run,release,original,bodies
    def _published_calls(self,api=None):
        api=api or self.api
        return [call for call in api.calls if call[0]=='PATCH'
                and json.loads(call[2].get('body') or b'{}').get('draft') is False]
    def test_release_identity_is_bounded_before_any_request(self):
        release=self.client.ensure_draft(self.identity)
        self.api.calls.clear()
        for value in [0,-1,MAX_RELEASE_ID+1,2**100,True,False,1.0,'0','01','1\n','1'*20,'',None,[1],{}]:
            with self.subTest(value=value),self.assertRaisesRegex(ReleaseError,'release_target_mismatch'):
                self.client.list_assets(value)
        self.assertEqual(self.api.calls,[])
        self.assertEqual(self.client._release_number(release),release)
        self.assertEqual(self.client._release_number(str(release)),release)
        self.assertEqual(self.client._release_number(MAX_RELEASE_ID),MAX_RELEASE_ID)
    def test_bound_release_identity_must_match_the_requested_release(self):
        release=self._bound()
        original=self.api.request
        for forged in [2,True,'1']:
            def request(method,url,**kwargs):
                response=original(method,url,**kwargs)
                if urlsplit(url).path.endswith('/releases/1'):
                    data=json.loads(response.body);data['id']=forged
                    return HttpResponse(response.status,response.headers,json.dumps(data).encode())
                return response
            with self.subTest(forged=forged):
                self.api.request=request
                with tempfile.TemporaryDirectory() as tmp:
                    with self.assertRaisesRegex(ReleaseError,'release_target_mismatch'):
                        self.client.verify_assets(release,self.identity,self._producer(),Path(tmp))
    def test_published_release_requires_stable_explicit_publication(self):
        self.client.ensure_draft(self.identity)
        self.api.tags[self.identity.tag]=self.identity.commit
        published={**self.api.releases[0],'tag_name':self.identity.tag,'draft':False,
                   'prerelease':False,'published_at':'2026-01-01T00:00:00Z'}
        self.assertEqual(self.client._published(dict(published),self.identity)['published_at'],
                         '2026-01-01T00:00:00Z')
        cases=[('draft',{'draft':True}),('prerelease',{'prerelease':True}),
               ('published-at-missing',{'published_at':None}),('published-at-empty',{'published_at':''}),
               ('published-at-type',{'published_at':123}),('tag-name',{'tag_name':self.candidate})]
        for label,changes in cases:
            with self.subTest(case=label),self.assertRaisesRegex(ReleaseError,'release_promotion_mismatch'):
                self.client._published({**published,**changes},self.identity)
        self.api.tags[self.identity.tag]='b'*40
        with self.assertRaisesRegex(ReleaseError,'release_promotion_mismatch'):
            self.client._published(dict(published),self.identity)
    def test_v2_updater_release_requires_exact_assets_and_actual_digests(self):
        _,manifest,bodies,assets=self._updater_fixture()
        buffered=Path.read_bytes
        def read_bytes(path):
            if path.name.endswith(('.app.tar.gz','.sig')):raise AssertionError('buffered updater asset')
            return buffered(path)
        with patch.object(Path,'read_bytes',read_bytes):
            result=self._verify_updater_assets(manifest,bodies,assets)
        self.assertEqual((result['release_id'],result['schema_version'],result['updater']['platform']),
                         (1,2,'darwin-aarch64'))
        self.assertEqual(result['updater'],manifest['updater'])
    def test_every_verified_download_is_pinned_to_its_declared_size(self):
        _,manifest,bodies,assets=self._updater_fixture()
        self._verify_updater_assets(manifest,bodies,assets)
        sizes={asset['id']:asset['size'] for asset in assets}
        # 2 (sidecar) and 3 (manifest) arrive on the buffered path; 1, 4 and 5 stream.
        self.assertEqual(self.api.downloads,
                         [(3,sizes[3],False),(2,sizes[2],False),(1,sizes[1],True),
                          (4,sizes[4],True),(5,sizes[5],False)])
        self._legacy_fixture_downloads()
    def test_v2_updater_release_rejects_manifest_and_asset_drift(self):
        def legacy_with_updater(m,b,a):
            m['schema_version']=1;a[:]=[asset for asset in a if asset['id'] in (1,2,3)]
        cases=[
            ('schema-version',lambda m,b,a:m.update(schema_version=3),True,'release_manifest_invalid'),
            ('updater-missing',lambda m,b,a:m.pop('updater'),True,'release_manifest_updater_invalid'),
            ('updater-extra-key',lambda m,b,a:m['updater'].update(extra='x'),True,'release_manifest_updater_invalid'),
            ('updater-platform',lambda m,b,a:m['updater'].update(platform='darwin-x86_64'),True,'release_manifest_updater_invalid'),
            ('updater-platform-missing',lambda m,b,a:m['updater'].pop('platform'),True,'release_manifest_updater_invalid'),
            ('updater-filename',lambda m,b,a:m['updater'].update(filename=m['dmg_filename']),True,'release_manifest_updater_invalid'),
            ('updater-signature-filename',lambda m,b,a:m['updater'].update(signature_filename=m['dmg_filename']+'.sig'),True,'release_manifest_updater_invalid'),
            ('updater-tar-digest-format',lambda m,b,a:m['updater'].update(sha256='0'*63),True,'release_digest_invalid'),
            ('updater-tar-digest',lambda m,b,a:m['updater'].update(sha256='0'*64),True,'release_updater_asset_mismatch'),
            ('updater-tar-size',lambda m,b,a:m['updater'].update(size=m['updater']['size']+1),True,'release_updater_asset_mismatch'),
            ('updater-signature-digest-format',lambda m,b,a:m['updater'].update(signature_sha256='0'*63),True,'release_digest_invalid'),
            ('updater-signature-digest',lambda m,b,a:m['updater'].update(signature_sha256='0'*64),True,'release_updater_asset_mismatch'),
            ('tar-bytes',lambda m,b,a:b.update({4:b[4]+b'x'}),True,'release_updater_asset_mismatch'),
            ('tar-extra-bytes',lambda m,b,a:b.update({4:b[4]+b'x'}),False,'asset_download_incomplete'),
            ('signature-bytes',lambda m,b,a:b.update({5:b[5]+b'x'}),True,'release_updater_asset_mismatch'),
            ('signature-extra-bytes',lambda m,b,a:b.update({5:b[5]+b'x'}),False,'asset_download_incomplete'),
            ('signature-too-large',lambda m,b,a:a[4].update(size=MAX_SIGNATURE_BYTES+1),False,'release_updater_asset_mismatch'),
            ('asset-state',lambda m,b,a:a[3].update(state='starter'),True,'release_asset_state_invalid'),
            ('asset-size',lambda m,b,a:a[3].update(size=a[3]['size']+1),False,'release_updater_asset_mismatch'),
            ('asset-id',lambda m,b,a:a[3].pop('id'),True,'release_asset_state_invalid'),
            ('asset-id-zero',lambda m,b,a:a[3].update(id=0),True,'release_asset_state_invalid'),
            ('asset-id-duplicate',lambda m,b,a:a[3].update(id=a[4]['id']),True,'release_asset_state_invalid'),
            ('extra-asset',lambda m,b,a:a.append({'id':6,'name':'extra','state':'uploaded','size':1}),True,'release_assets_incomplete_or_conflicting'),
            ('missing-signature',lambda m,b,a:a.pop(),True,'release_assets_incomplete_or_conflicting'),
            ('duplicate-name',lambda m,b,a:a[4].update(name=a[0]['name']),True,'release_assets_incomplete_or_conflicting'),
            ('v1-five-assets',lambda m,b,a:m.update(schema_version=1),True,'release_manifest_updater_mismatch'),
            ('v1-five-assets-no-updater',lambda m,b,a:(m.pop('updater'),m.update(schema_version=1)),True,'release_manifest_updater_mismatch'),
            ('v1-updater-three-assets',legacy_with_updater,True,'release_manifest_updater_mismatch'),
            ('v2-three-assets',lambda m,b,a:a.__setitem__(slice(None),[asset for asset in a if asset['id'] in (1,2,3)]),True,'release_manifest_updater_mismatch')]
        for label,change,sync,code in cases:
            run,manifest,bodies,assets=self._updater_fixture();change(manifest,bodies,assets)
            with self.subTest(case=label):
                with self.assertRaises(ReleaseError) as caught:
                    self._verify_updater_assets(manifest,bodies,assets,sync=sync)
                self.assertEqual(caught.exception.code,code)
    def test_promotion_rejects_attachment_identity_drift_after_publication(self):
        cases={'asset-id':{'asset_ids':{'asset':2},'asset_sizes':{'asset':2}},
               'asset-size':{'asset_ids':{'asset':1},'asset_sizes':{'asset':3}},
               'manifest-digest':{'manifest_sha256':'0'*64}}
        for label,changes in cases.items():
            with self.subTest(case=label):
                api,client,release=self._fresh()
                with tempfile.TemporaryDirectory() as tmp, \
                     patch.object(client,'verify_assets',
                                  side_effect=[self._verified_v2(),self._verified_v2(**changes)]):
                    with self.assertRaisesRegex(ReleaseError,'release_asset_identity_changed'):
                        client.promote(release,self.identity,self._producer(),Path(tmp),
                                       verify_updater=lambda *args:None)
                self.assertFalse(api.releases[0]['draft'])
                self.assertEqual(len([call for call in api.calls if call[0]=='PATCH'
                                      and json.loads(call[2].get('body') or b'{}').get('draft') is False]),1)
    def test_v2_updater_candidate_is_readable_but_never_promoted_without_a_native_pin(self):
        # A v2 candidate may be downloaded and shape-checked, but without a
        # caller-bound native pinned-key verifier no v2 result can authorize
        # publishing. The refusal happens before the formal tag or release PATCH.
        run,manifest,bodies,assets=self._updater_fixture()
        bodies[3]=json.dumps(manifest).encode();assets[2]['size']=len(bodies[3])
        self.api.assets=assets;original=self._serve_downloads(bodies)
        release=self.client.ensure_draft(self.identity)
        self.client.write_journal(release,self._journal())
        body_before=self.api.releases[0]['body']
        downloads_before=0
        try:
            for require_updater_ready in (False,True):
                with self.subTest(require_updater_ready=require_updater_ready):
                    self.api.calls.clear();downloads_before=len(self.api.downloads)
                    with tempfile.TemporaryDirectory() as tmp:
                        with self.assertRaises(ReleaseError) as caught:
                            self.client.promote(release,self.identity,self._producer(),Path(tmp),
                                                require_updater_ready=require_updater_ready)
                    self.assertEqual(caught.exception.code,'release_updater_promotion_unverified')
                    # Reading and checking the v2 assets still happened.
                    self.assertGreater(len(self.api.downloads),downloads_before)
                    self.assertEqual([call[0] for call in self.api.calls if call[0]!='GET'],[])
                    self.assertNotIn(self.identity.tag,self.api.tags)
                    self.assertTrue(self.api.releases[0]['draft'])
                    self.assertEqual(self.api.releases[0]['body'],body_before)
                    self.assertFalse(any('uploads.github.com' in url for _,url,_ in self.api.calls))
        finally:self.api.request=original
    def test_v2_promotion_consumes_native_verification_of_the_exact_temp_assets(self):
        run,release,original,bodies=self._bound_updater()
        seen=[];paths=[]
        def verifier(archive,signature,identity):
            path=Path(archive);signature_path=Path(signature)
            # The exact downloaded names and bytes, consumed before their
            # private temporary directory is cleaned up.
            self.assertEqual((path.name,signature_path.name),
                             ('Sluice-0.1.0-macos-arm64.app.tar.gz',
                              'Sluice-0.1.0-macos-arm64.app.tar.gz.sig'))
            self.assertEqual((path.read_bytes(),signature_path.read_bytes()),
                             (bodies[4],bodies[5]))
            self.assertIs(identity,self.identity)
            seen.append(identity);paths.extend([path,signature_path])
        try:
            with tempfile.TemporaryDirectory() as tmp:
                result=self.client.promote(release,self.identity,self._producer(),Path(tmp),
                                           verify_updater=verifier)
        finally:self.api.request=original
        self.assertEqual(result['status'],'published')
        self.assertIs(result['native_updater_verified'],True)
        self.assertEqual(seen,[self.identity,self.identity])
        self.assertFalse(any(path.exists() for path in paths))
        self.assertEqual(self.api.tags[self.identity.tag],self.identity.commit)
        self.assertFalse(self.api.releases[0]['draft'])
    def test_v2_promotion_native_verification_failure_prevents_every_write(self):
        run,release,original,_=self._bound_updater()
        calls=[]
        def verifier(*args):
            calls.append(args);raise ReleaseError('updater_verification_failed')
        try:
            with tempfile.TemporaryDirectory() as tmp:
                with self.assertRaises(ReleaseError) as caught:
                    self.client.promote(release,self.identity,self._producer(),Path(tmp),
                                        verify_updater=verifier)
        finally:self.api.request=original
        self.assertEqual(caught.exception.code,'updater_verification_failed')
        self.assertEqual(len(calls),1)
        self.assertEqual([call[0] for call in self.api.calls if call[0]!='GET'],[])
        self.assertNotIn(self.identity.tag,self.api.tags)
        self.assertTrue(self.api.releases[0]['draft'])
    def test_v2_candidate_read_never_claims_native_verification(self):
        run,manifest,bodies,assets=self._updater_fixture()
        verified=self._verify_updater_assets(manifest,bodies,assets)
        self.assertIs(verified['schema_version'],2)
        self.assertIs(verified['native_updater_verified'],False)
    def test_unproven_manifest_schema_never_publishes_even_with_an_existing_tag(self):
        cases=[{'schema_version':2},{'schema_version':3},{'schema_version':1,'updater':{}},{}]
        for changes in cases:
            with self.subTest(changes=changes):
                api,client,release=self._fresh()
                api.tags[self.identity.tag]=self.identity.commit
                verified={k:v for k,v in self._verified().items() if k!='schema_version'}
                verified.update(changes)
                with tempfile.TemporaryDirectory() as tmp, \
                     patch.object(client,'verify_assets',return_value=verified):
                    with self.assertRaisesRegex(ReleaseError,'release_updater_promotion_unverified'):
                        client.promote(release,self.identity,self._producer(),Path(tmp),require_updater_ready=True)
                self.assertEqual(self._published_calls(api),[])
                self.assertTrue(api.releases[0]['draft'])
                self.assertEqual(api.tags[self.identity.tag],self.identity.commit)
    def test_v2_result_without_the_native_marker_never_publishes(self):
        # Passing a callable is not proof: only the marker set by a successful
        # verification inside the exact-download window authorizes publishing.
        api,client,release=self._fresh()
        verified={**self._verified(),'schema_version':2,'updater':{},
                  'native_updater_verified':False}
        with tempfile.TemporaryDirectory() as tmp, \
             patch.object(client,'verify_assets',return_value=verified):
            with self.assertRaisesRegex(ReleaseError,'release_updater_promotion_unverified'):
                client.promote(release,self.identity,self._producer(),Path(tmp),
                               verify_updater=lambda *args:None)
        self.assertEqual(self._published_calls(api),[])
        self.assertTrue(api.releases[0]['draft'])
        self.assertNotIn(self.identity.tag,api.tags)
    def test_v1_production_release_still_promotes_but_cannot_claim_updater_ready(self):
        # The hosted pipeline still emits v1; ordinary promotion must keep
        # working, while an explicit updater-ready caller fails before any write.
        for require_updater_ready,code in [(False,None),(True,'release_manifest_updater_required')]:
            with self.subTest(require_updater_ready=require_updater_ready):
                self.api=Api();self.client=self._client(self.api)
                run,manifest,bodies,assets=self._legacy_fixture()
                self.api.assets=assets;original=self._serve_downloads(bodies)
                release=self.client.ensure_draft(self.identity)
                self.client.write_journal(release,self._journal())
                self.api.calls.clear()
                try:
                    with tempfile.TemporaryDirectory() as tmp:
                        if code:
                            with self.assertRaises(ReleaseError) as caught:
                                self.client.promote(release,self.identity,self._producer(),Path(tmp),
                                                    require_updater_ready=True)
                            self.assertEqual(caught.exception.code,code)
                        else:
                            result=self.client.promote(release,self.identity,self._producer(),Path(tmp))
                            self.assertEqual((result['status'],result['schema_version']),('published',1))
                finally:self.api.request=original
                if code:
                    self.assertEqual(self._published_calls(),[])
                    self.assertNotIn(self.identity.tag,self.api.tags)
                    self.assertTrue(self.api.releases[0]['draft'])
                else:
                    self.assertEqual(len(self._published_calls()),1)
                    self.assertFalse(self.api.releases[0]['draft'])
    def test_v1_promotion_never_invokes_the_native_verifier(self):
        # The ordinary path supplies no Rust: a v1 result must never reach the
        # caller-bound verifier, even though orchestrate always provides it.
        self.api=Api();self.client=self._client(self.api)
        run,manifest,bodies,assets=self._legacy_fixture()
        self.api.assets=assets;original=self._serve_downloads(bodies)
        release=self.client.ensure_draft(self.identity)
        self.client.write_journal(release,self._journal())
        def verifier(*args):raise AssertionError('native verifier ran for v1')
        try:
            with tempfile.TemporaryDirectory() as tmp:
                result=self.client.promote(release,self.identity,self._producer(),Path(tmp),
                                           verify_updater=verifier)
        finally:self.api.request=original
        self.assertEqual((result['status'],result['schema_version']),('published',1))
        self.assertNotIn('native_updater_verified',result)
    def test_verification_directory_create_use_and_cleanup_io_is_a_release_error(self):
        from scripts.release import github
        with tempfile.TemporaryDirectory() as tmp:
            work=Path(tmp)/'work';work.mkdir();(work/'blocked').write_text('NOT A DIRECTORY')
            with self.assertRaisesRegex(ReleaseError,'release_verification_io_failed'):
                with github._verification_directory(work/'blocked','fixture-'):
                    pass
            with self.assertRaisesRegex(ReleaseError,'release_verification_io_failed'):
                with github._verification_directory(work,'fixture-'):
                    raise OSError('fixture body failure')
            real=tempfile._shutil.rmtree
            def cleanup(path,*args,**kwargs):
                if Path(path).name.startswith('fixture-'):
                    raise OSError('fixture cleanup failure')
                return real(path,*args,**kwargs)
            with patch.object(tempfile._shutil,'rmtree',side_effect=cleanup):
                with self.assertRaisesRegex(ReleaseError,'release_verification_io_failed'):
                    with github._verification_directory(work,'fixture-'):
                        pass
    def test_post_publication_verification_io_failure_reports_release_id_without_republishing(self):
        api=Api();client=self._client(api)
        run,manifest,bodies,assets=self._legacy_fixture()
        release=client.ensure_draft(self.identity)
        client.write_journal(release,self._journal())
        api.calls.clear()
        real=client.verify_assets;seen=[]
        def verify_assets(*args,**kwargs):
            seen.append(Path(args[3]).name)
            if len(seen)==1:return self._verified(release_id=release)
            # The published re-read sees the same assets, then the local work
            # directory is the only thing that fails.
            api.assets=assets
            return real(*args,**kwargs)
        with tempfile.TemporaryDirectory() as tmp:
            # promote() creates its post-publication work directory at this path.
            (Path(tmp)/'published').write_text('NOT A DIRECTORY')
            output=io.StringIO()
            with patch.object(client,'verify_assets',side_effect=verify_assets), \
                 contextlib.redirect_stdout(output):
                with self.assertRaises(ReleaseError) as caught:
                    client.promote(release,self.identity,self._producer(),Path(tmp))
        self.assertEqual(caught.exception.code,'release_published_verification_failed')
        self.assertEqual(seen,['candidate','published'])
        self.assertIn('release publish state: release_id='+str(release)
                      +' code=release_published_verification_failed detail=release_verification_io_failed',
                      output.getvalue())
        # The release is published once; the local failure never repeats a write.
        self.assertEqual(len([call for call in api.calls if call[0]=='PATCH'
                              and json.loads(call[2].get('body') or b'{}').get('draft') is False]),1)
        self.assertFalse(api.releases[0]['draft'])
        self.assertFalse(any('uploads.github.com' in url for _,url,_ in api.calls))
    def test_v2_promotion_rejects_manifest_drift_before_creating_the_tag(self):
        run,release,original,bodies=self._bound_updater()
        race=self.client.require_linux_race
        def drift(identity,*,proven=None):
            # Same byte length, different manifest digest: only the v2
            # revalidation can detect this after the initial verification.
            bodies[3]=bodies[3].replace(b'TESTTEAM01',b'TESTTEAM02')
            return race(identity,proven=proven)
        self.client.require_linux_race=drift
        try:
            with tempfile.TemporaryDirectory() as tmp:
                with self.assertRaisesRegex(ReleaseError,'release_asset_identity_changed'):
                    self.client.promote(release,self.identity,self._producer(),Path(tmp),
                                        verify_updater=lambda *args:None)
        finally:self.api.request=original
        self.assertEqual(self._published_calls(),[])
        self.assertNotIn(self.identity.tag,self.api.tags)
        self.assertTrue(self.api.releases[0]['draft'])
    def test_v2_promotion_rechecks_manifest_drift_after_the_tag_before_publishing(self):
        run,release,original,bodies=self._bound_updater()
        json_original=self.client._json
        def json_with_drift(method,path,*args,**kwargs):
            result=json_original(method,path,*args,**kwargs)
            if method=='POST' and path=='/git/refs':
                # The tag write lands, then the manifest is replaced before the
                # release PATCH; the last v2 revalidation must still see it.
                bodies[3]=bodies[3].replace(b'TESTTEAM01',b'TESTTEAM02')
            return result
        try:
            with patch.object(self.client,'_json',side_effect=json_with_drift), \
                 tempfile.TemporaryDirectory() as tmp:
                with self.assertRaisesRegex(ReleaseError,'release_asset_identity_changed'):
                    self.client.promote(release,self.identity,self._producer(),Path(tmp),
                                        verify_updater=lambda *args:None)
        finally:self.api.request=original
        self.assertEqual(self._published_calls(),[])
        self.assertEqual(self.api.tags[self.identity.tag],self.identity.commit)
        self.assertTrue(self.api.releases[0]['draft'])
    def test_newer_race_status_during_v2_snapshot_blocks_next_write(self):
        for existing_tag,snapshot_read,writes in [(False,2,[]),(True,2,[]),(False,3,['POST'])]:
            for state in ('pending','failure','success'):
                with self.subTest(existing_tag=existing_tag,snapshot_read=snapshot_read,state=state):
                    self.api=Api();self.client=self._client(self.api)
                    run,manifest,bodies,assets=self._updater_fixture()
                    bodies[3]=json.dumps(manifest).encode();assets[2]['size']=len(bodies[3])
                    self.api.assets=assets
                    release=self.client.ensure_draft(self.identity)
                    self.client.write_journal(release,self._journal())
                    if existing_tag:self.api.tags[self.identity.tag]=self.identity.commit
                    manifest_bytes=bodies[3];reads=0
                    def download_manifest():
                        nonlocal reads
                        reads+=1
                        if reads==snapshot_read:self.api.statuses.insert(0,self._status(state=state,id=42))
                        return manifest_bytes
                    bodies[3]=download_manifest
                    original=self._serve_downloads(bodies)
                    self.api.calls.clear()
                    try:
                        with tempfile.TemporaryDirectory() as tmp,contextlib.redirect_stdout(io.StringIO()):
                            with self.assertRaisesRegex(ReleaseError,'linux_race_not_verified'):
                                self.client.promote(release,self.identity,self._producer(),Path(tmp),
                                                    verify_updater=lambda *args:None)
                    finally:self.api.request=original
                    self.assertEqual(reads,snapshot_read)
                    self.assertEqual([method for method,_,_ in self.api.calls if method!='GET'],writes)
                    self.assertEqual(self.identity.tag in self.api.tags,existing_tag or bool(writes))
                    self.assertTrue(self.api.releases[0]['draft'])
    def test_pinned_v2_inventory_is_the_last_read_after_the_final_gate_lookup(self):
        # An attachment replaced during the gate lookup closest to the release
        # PATCH must be caught by the pinned inventory before anything publishes.
        with tempfile.TemporaryDirectory() as tmp:
            run,release,original,bodies=self._bound_updater()
            verified=self.client.verify_assets(1,self.identity,self._producer(),Path(tmp))
            pin=_pin(verified)
            self.api.tags[self.identity.tag]=self.identity.commit
            race=self.client.require_linux_race;calls={'gate':0}
            def replace_on_final_gate(identity,*,proven=None):
                calls['gate']+=1
                result=race(identity,proven=proven)
                if calls['gate']==2:
                    bodies[14]=bodies.pop(1)
                    self.api.assets[0]={**self.api.assets[0],'id':14}
                return result
            self.client.require_linux_race=replace_on_final_gate
            try:
                with self.assertRaisesRegex(ReleaseError,'^release_proof_mismatch$'):
                    self.client.promote(release,self.identity,self._producer(),Path(tmp),
                                        pinned_proof=pin,verify_updater=lambda *args:None)
            finally:self.api.request=original
            self.assertEqual(self._published_calls(),[])
            self.assertTrue(self.api.releases[0]['draft'])
    def test_pinned_v1_inventory_is_the_last_read_after_the_final_gate_lookup(self):
        with tempfile.TemporaryDirectory() as tmp:
            api,client,release,pin=self._pinned_draft(Path(tmp))
            api.tags[self.identity.tag]=self.identity.commit
            gates=client.require_promotion_gates
            def replace_on_gate(identity):
                result=gates(identity)
                api.assets[0]={**api.assets[0],'id':14}
                api.asset_bytes[14]=api.asset_bytes.pop(11)
                return result
            client.require_promotion_gates=replace_on_gate
            with self.assertRaisesRegex(ReleaseError,'^release_proof_mismatch$'):
                client.promote(release,self.identity,self._producer(),Path(tmp),pinned_proof=pin)
            self.assertEqual(self._published_calls(api),[])
            self.assertTrue(api.releases[0]['draft'])
    def test_v1_promotion_accepts_a_newer_independently_verified_linux_success(self):
        # main accepts a newer result whose own nightly run checks out. The v1
        # path must not compare it against an earlier proof and reject it.
        api,client,release=self._fresh()
        original=client._json
        def newer_success_after_tag(method,path,*args,**kwargs):
            result=original(method,path,*args,**kwargs)
            if method=='POST' and path=='/git/refs':
                api.statuses.insert(0,{**self._status(),'id':42,
                                       'target_url':RUN_URL.replace('/1','/2')})
                api.run={**api.run,'id':2}
            return result
        with tempfile.TemporaryDirectory() as tmp, \
             patch.object(client,'verify_assets',return_value={'checks':{'unit_regression':True}}), \
             patch.object(client,'_json',side_effect=newer_success_after_tag):
            self.assertEqual(client.promote(release,self.identity,self._producer(),Path(tmp))['status'],'published')
        self.assertEqual(api.tags[self.identity.tag],self.identity.commit)
        self.assertFalse(api.releases[0]['draft'])
    def test_post_publish_failures_report_the_bounded_release_id(self):
        release=self._bound()
        first=self._verified()
        output=io.StringIO()
        with tempfile.TemporaryDirectory() as tmp, \
             patch.object(self.client,'verify_assets',side_effect=[first,ReleaseError('late_proof_failed')]), \
             contextlib.redirect_stdout(output):
            with self.assertRaisesRegex(ReleaseError,'release_published_verification_failed'):
                self.client.promote(release,self.identity,self._producer(),Path(tmp))
        self.assertEqual(output.getvalue(),
                         'release publish state: release_id=1 code=release_published_verification_failed detail=late_proof_failed\n')
        self.assertEqual(len(self._published_calls()),1)
    def test_unconfirmed_publication_reports_the_release_and_never_retries(self):
        release=self._bound()
        original=self.api.request
        def request(method,url,**kwargs):
            if method=='GET' and urlsplit(url).path.endswith('/releases/1'):
                body=original(method,url,**kwargs);data=json.loads(body.body);data['draft']=True
                return HttpResponse(body.status,body.headers,json.dumps(data).encode())
            return original(method,url,**kwargs)
        self.api.request=request
        output=io.StringIO()
        with tempfile.TemporaryDirectory() as tmp, \
             patch.object(self.client,'verify_assets',return_value=self._verified()), \
             contextlib.redirect_stdout(output):
            with self.assertRaisesRegex(ReleaseError,'release_publish_not_confirmed'):
                self.client.promote(release,self.identity,self._producer(),Path(tmp))
        self.assertEqual(output.getvalue(),
                         'release publish state: release_id=1 code=release_publish_not_confirmed\n')
        self.assertEqual(len(self._published_calls()),1)
    def test_asset_bounds_are_enforced_before_transport(self):
        self.client.ensure_draft(self.identity)
        path=Path(tempfile.mkdtemp())/'asset'
        valid={'id':1,'state':'uploaded','size':10}
        cases=[({**valid,'size':MAX_DOWNLOAD_BYTES+1},MAX_DOWNLOAD_BYTES,'asset_download_too_large'),
               ({**valid,'size':-1},MAX_DOWNLOAD_BYTES,'asset_download_too_large'),
               ({**valid,'size':0},MAX_DOWNLOAD_BYTES,'asset_download_too_large'),
               ({**valid,'size':True},MAX_DOWNLOAD_BYTES,'asset_download_too_large'),
               ({**valid,'size':'10'},MAX_DOWNLOAD_BYTES,'asset_download_too_large'),
               ({**valid,'size':10},MAX_DOWNLOAD_BYTES+1,'asset_download_too_large'),
               ({**valid,'size':10},True,'asset_download_too_large'),
               ({**valid,'state':'starter'},MAX_DOWNLOAD_BYTES,'asset_not_uploaded'),
               ({**valid,'id':True},MAX_DOWNLOAD_BYTES,'asset_not_uploaded'),
               ({**valid,'id':0},MAX_DOWNLOAD_BYTES,'asset_not_uploaded')]
        for asset,limit,code in cases:
            self.api.calls.clear()
            with self.subTest(asset=asset,limit=limit):
                with self.assertRaises(ReleaseError) as caught:
                    self.client._download(asset,path,limit=limit)
                self.assertEqual(caught.exception.code,code)
                self.assertEqual(self.api.calls,[])
        self.api.calls.clear()
        buffered=[({'id':1,'state':'uploaded','size':10},MAX_BUFFERED_BYTES+1),
                  ({'id':1,'state':'uploaded','size':MAX_BUFFERED_BYTES+1},MAX_BUFFERED_BYTES),
                  ({'id':1,'state':'uploaded','size':0},MAX_BUFFERED_BYTES)]
        for asset,limit in buffered:
            with self.subTest(asset=asset,buffered=True), \
                 patch.object(self.client.transport,'request') as request:
                with self.assertRaises(ReleaseError) as caught:
                    self.client._download(asset,path,limit=limit,buffered=True)
                self.assertEqual(caught.exception.code,'asset_download_too_large')
                self.assertFalse(request.called)
        with patch.object(self.client.transport,'request',
                          return_value=HttpResponse(200,{},b'x'*11)):
            with self.assertRaises(ReleaseError) as caught:
                self.client._download({'id':1,'state':'uploaded','size':10},path,
                                      limit=MAX_BUFFERED_BYTES,buffered=True)
            self.assertEqual(caught.exception.code,'asset_download_incomplete')
            self.assertFalse(path.exists())
    def test_download_pins_exact_size_and_cleans_a_mismatched_owned_file(self):
        class Transport:
            def __init__(self,body,status=200):self.calls=[];self.body=body;self.status=status
            def request(self,method,url,**kwargs):
                self.calls.append((method,url,kwargs))
                if kwargs.get('download_path') is not None:
                    Path(kwargs['download_path']).write_bytes(self.body)
                    return HttpResponse(self.status,{},b'')
                return HttpResponse(200,{},self.body)
        stream=Transport(b'x'*10);self.client.transport=stream
        with tempfile.TemporaryDirectory() as tmp:
            root=Path(tmp);artifact=root/'artifact';metadata=root/'metadata'
            self.client._download({'id':1,'state':'uploaded','size':10},artifact,limit=MAX_DOWNLOAD_BYTES)
            self.client._download({'id':1,'state':'uploaded','size':10},metadata,
                                  limit=MAX_MANIFEST_BYTES,buffered=True)
            self.assertEqual((artifact.read_bytes(),metadata.read_bytes()),(b'x'*10,b'x'*10))
        self.assertEqual([(call[2].get('max_bytes'),call[2].get('download_path') is not None)
                          for call in stream.calls],[(10,True),(10,False)])
        for invalid in (Transport(b'x'*9),Transport(b'x'*10,206)):
            self.client.transport=invalid
            with self.subTest(status=invalid.status),tempfile.TemporaryDirectory() as tmp:
                target=Path(tmp)/'incomplete'
                with self.assertRaisesRegex(ReleaseError,'asset_download_incomplete'):
                    self.client._download({'id':1,'state':'uploaded','size':10},target,limit=MAX_DOWNLOAD_BYTES)
                self.assertFalse(target.exists())
            self.assertEqual([(call[2].get('max_bytes'),call[2].get('download_path') is not None)
                              for call in invalid.calls],[(10,True)])
        self.assertEqual(stream.calls[0][1],
                         'https://api.github.com/repos/bigtomcat6/sluice/releases/assets/1')
        self.assertEqual(stream.calls[0][2]['headers']['Authorization'],'Bearer public-fixture')
        self.client.transport=Transport(b'x'*11)
        with tempfile.TemporaryDirectory() as tmp:
            with self.assertRaises(ReleaseError) as caught:
                self.client._download({'id':1,'state':'uploaded','size':10},Path(tmp)/'extra',
                                      limit=MAX_BUFFERED_BYTES,buffered=True)
        self.assertEqual(caught.exception.code,'asset_download_incomplete')
        self.assertNotIn('public-fixture',str(caught.exception));self.assertNotIn('https://',str(caught.exception))
    def test_oversized_metadata_is_rejected_before_any_download(self):
        self.api=Api();self.client=self._client(self.api)
        run,manifest,bodies,assets=self._legacy_fixture()
        for name,size,code in [('release-manifest.json',MAX_MANIFEST_BYTES+1,'release_manifest_too_large'),
                               ('Sluice-0.1.0-macos-arm64.dmg.sha256',257,'release_sidecar_invalid')]:
            with self.subTest(asset=name):
                self.api=Api();self.client=self._client(self.api)
                fixture=[dict(asset) for asset in assets]
                next(asset for asset in fixture if asset['name']==name)['size']=size
                self.api.assets=fixture;self.client.ensure_draft(self.identity)
                self.api.calls.clear()
                original=self.client.transport.request;downloads=[]
                def request(method,url,**kwargs):
                    if '/releases/assets/' in urlsplit(url).path:downloads.append(url)
                    return original(method,url,**kwargs)
                with patch.object(self.client.transport,'request',new=request):
                    with tempfile.TemporaryDirectory() as tmp:
                        with self.assertRaises(ReleaseError) as caught:
                            self.client.verify_assets(1,self.identity,self._producer(),Path(tmp))
                self.assertEqual(caught.exception.code,code)
                self.assertEqual(downloads,[])

    def test_v2_five_asset_proof_is_exact_and_accepted_by_the_pin(self):
        run,manifest,bodies,assets=self._updater_fixture()
        verified=self._verify_updater_assets(manifest,bodies,assets)
        proof=verification_proof(verified,self.identity)
        names={record['name'] for record in proof['assets']}
        self.assertEqual(len(proof['assets']),5)
        self.assertEqual(names,{assets[0]['name'],assets[1]['name'],assets[2]['name'],
                                assets[3]['name'],assets[4]['name']})
        # Both updater byte digests travel with the proof, not just the DMG trio.
        self.assertEqual({record['name']:record['sha256'] for record in proof['assets']}['Sluice-0.1.0-macos-arm64.app.tar.gz'],
                         manifest['updater']['sha256'])
        self.assertEqual({record['name']:record['sha256'] for record in proof['assets']}['Sluice-0.1.0-macos-arm64.app.tar.gz.sig'],
                         manifest['updater']['signature_sha256'])
        pin=_pin(verified)
        self.assertEqual(require_verification_proof(verified,self.identity,pin),verified['proof_sha256'])

    def test_proof_requires_exactly_the_v2_five_and_the_v1_three_assets(self):
        run,manifest,bodies,assets=self._updater_fixture()
        verified=self._verify_updater_assets(manifest,bodies,assets)
        full=verification_proof(verified,self.identity)
        cases=[('v2-missing-signature',{**verified,'assets':verified['assets'][:-1]}),
               ('v2-missing-updater',{**verified,'assets':[asset for asset in verified['assets']
                                                            if not asset['name'].endswith('.app.tar.gz')]}),
               ('v2-extra-asset',{**verified,'assets':[*verified['assets'],
                                                       {'name':'extra','id':6,'size':1,'sha256':'0'*64}]})]
        for label,changed in cases:
            with self.subTest(case=label),self.assertRaisesRegex(ReleaseError,'release_proof_incomplete'):
                verification_proof(changed,self.identity)
        v1=[asset for asset in verified['assets'] if not asset['name'].endswith(('.app.tar.gz','.sig'))]
        legacy={**verified,'schema_version':1,'assets':v1};legacy.pop('updater')
        self.assertEqual(len(verification_proof(legacy,self.identity)['assets']),3)
        for label,changed in [('v1-extra-asset',{**legacy,'assets':[*v1,{'name':'extra','id':6,'size':1,'sha256':'0'*64}]}),
                              ('v1-fewer-assets',{**legacy,'assets':v1[:-1]})]:
            with self.subTest(case=label),self.assertRaisesRegex(ReleaseError,'release_proof_incomplete'):
                verification_proof(changed,self.identity)
        self.assertNotEqual(full,verification_proof(legacy,self.identity))

    def test_v1_extra_or_fewer_assets_are_rejected_before_promotion(self):
        run,manifest,bodies,assets=self._legacy_fixture()
        for label,fixture in [('extra',[*assets,{'id':6,'name':'extra','state':'uploaded','size':1}]),
                              ('fewer',assets[:2])]:
            with self.subTest(case=label):
                self.api=Api();self.client=self._client(self.api)
                self.api.assets=[*fixture];self.client.ensure_draft(self.identity)
                original=self._serve_downloads(bodies)
                try:
                    with tempfile.TemporaryDirectory() as tmp:
                        with self.assertRaises(ReleaseError) as caught:
                            self.client.verify_assets(1,self.identity,self._producer(),Path(tmp))
                finally:self.api.request=original
                self.assertEqual(caught.exception.code,'release_assets_incomplete_or_conflicting')

    def test_pinned_v2_publish_accepts_five_assets_and_rejects_changed_updater_hash(self):
        run,release,original,bodies=self._bound_updater()
        try:
            with tempfile.TemporaryDirectory() as tmp:
                verified=self.client.verify_assets(1,self.identity,self._producer(),Path(tmp))
                pin=_pin(verified)
                self.assertEqual(len(verified['assets']),5)
                # The pinned inventory check compares all five attachments.
                self.client._require_pinned_inventory(release,verified)
                # A changed archive or signature digest no longer matches the pin.
                for label,field in [('archive',0),('signature',1)]:
                    altered={**verified,'assets':[dict(record) for record in verified['assets']]}
                    name=('Sluice-0.1.0-macos-arm64.app.tar.gz' if field==0
                          else 'Sluice-0.1.0-macos-arm64.app.tar.gz.sig')
                    record=next(record for record in altered['assets'] if record['name']==name)
                    record['sha256']='0'*64
                    with self.subTest(case=label),self.assertRaisesRegex(ReleaseError,'release_proof_mismatch'):
                        require_verification_proof(altered,self.identity,pin)
                with tempfile.TemporaryDirectory() as tmp:
                    # A bound native verifier is the only way a v2 candidate may
                    # publish; this fixture stands in for the pinned Rust check.
                    self.assertEqual(self.client.promote(release,self.identity,self._producer(),Path(tmp),
                                                         pinned_proof=pin,
                                                         verify_updater=lambda *args:None)['status'],
                                     'published')
        finally:self.api.request=original
        self.assertEqual(len(self._published_calls()),1)
        self.assertFalse(self.api.releases[0]['draft'])
