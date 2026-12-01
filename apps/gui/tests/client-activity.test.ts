// @vitest-environment jsdom
import {expect,it} from 'vitest';
import {combineConnectionEvidence,decodeClientActivity,observedTime,type ActivityReport} from '../src/control/client-activity-client';
const report:ActivityReport={server_epoch:'a'.repeat(32),started_at:'2026-10-28T00:00:00Z',clients:[]};
const good={state:'good' as const,reason:'配置通过',details:[],shadow:false,evidence:{version:'1' as const,checked_at:1793145600000,provider_fingerprint:'a'.repeat(16),core_target_fingerprint:'b'.repeat(16)}};
it('ConnectionConfiguredWithoutTrafficIsNeutral and LegacyUnmarkedUnknown',()=>{const c=combineConnectionEvidence(good,report,null);expect(c.observed).toBe(false);expect(c.traffic).toContain('尚未观察');const legacy={...report,clients:[{client:'unattributed' as const,last_seen_at:report.started_at,last_request_id:null,last_endpoint:null,last_admission:'rejected' as const,last_outcome:'failed' as const}]};expect(combineConnectionEvidence(good,legacy,null).observed).toBe(false)});
it('ConnectionFailedRequestStillObserved and clock rollback uses absolute time',()=>{const r={...report,clients:[{client:'opencode' as const,last_seen_at:report.started_at,last_request_id:null,last_endpoint:null,last_admission:'rejected' as const,last_outcome:'failed' as const}]};expect(combineConnectionEvidence(good,r,null).observed).toBe(true);expect(observedTime(report.started_at,Date.parse(report.started_at)-1)).toBe(report.started_at)});
it('ConnectionDriftBaselineVersionEpoch only compares nonsecret evidence',()=>{const baseline={epoch:report.server_epoch,...good.evidence};expect(combineConnectionEvidence({...good,evidence:{...good.evidence,provider_fingerprint:'c'.repeat(16)}},report,baseline).drift).toBe(true);expect(combineConnectionEvidence({...good,evidence:{...good.evidence,version:'2'}},report,baseline).drift).toBe(false);expect(combineConnectionEvidence(good,{...report,server_epoch:'b'.repeat(32)},baseline).drift).toBe(false);expect(JSON.stringify(decodeClientActivity({...report,key:'SECRET'}))).not.toContain('SECRET')});
it('ClientActivity decoder rejects invalid tags, excess rows and malformed time',()=>{expect(()=>decodeClientActivity({...report,clients:Array(3).fill({})})).toThrow();expect(()=>decodeClientActivity({...report,started_at:'invalid'})).toThrow()});

import {mount,flushPromises} from '@vue/test-utils';
import {defineComponent,h,ref,shallowRef} from 'vue';
import {useServices} from '../src/composables/useServices';
import {fixture} from './fake-control';
it('ConnectionLateResultIgnored and hidden reads cancel without extra SSE',async()=>{
 const s=shallowRef({...fixture(),server_epoch:'a'.repeat(32)}),visible=ref(true);let release!:(r:Response)=>void,calls=0;let services!:ReturnType<typeof useServices>;
 const w=mount(defineComponent({setup(){services=useServices(s,ref(true),visible,async()=>({state:'good',reason:'通过',details:[],shadow:false}),async()=>{calls++;if(calls===1)return new Promise<Response>(r=>release=r);return new Response(JSON.stringify({...report,server_epoch:'b'.repeat(32),clients:[{client:'opencode',last_seen_at:report.started_at,last_request_id:null,last_endpoint:null,last_admission:'accepted',last_outcome:'failed'}]}))});return()=>h('p',services.evidence.value.traffic)}}));await flushPromises();s.value={...s.value,server_epoch:'b'.repeat(32)};await flushPromises();release(new Response(JSON.stringify(report)));await flushPromises();expect(services.activity.value?.server_epoch).toBe('b'.repeat(32));expect(services.evidence.value.observed).toBe(true);visible.value=false;await flushPromises();await services.activityCheck();expect(calls).toBe(2);w.unmount();
});
it('ConnectionOldCore404 reports upgrade, not no traffic',async()=>{let services!:ReturnType<typeof useServices>;const w=mount(defineComponent({setup(){services=useServices(shallowRef(fixture()),ref(true),ref(true),async()=>({state:'good',reason:'通过',details:[],shadow:false}),async()=>new Response('',{status:404}));return()=>h('p',services.activityError.value)}}));await flushPromises();expect(w.text()).toContain('升级');expect(services.activity.value).toBeNull();w.unmount()});

it('ConnectionBaseline follows the selected JSON file while preserving Core traffic observations',async()=>{
 let selected=false,changed=false,selectedChanged=false,generation=1;let services!:ReturnType<typeof useServices>;
 const target=()=>({path:selected?'/fixture/project/opencode.json':'/fixture/global/opencode.json',is_default:!selected,chosen:true,missing:false,generation:String(generation)});
 const w=mount(defineComponent({setup(){services=useServices(shallowRef({...fixture(),server_epoch:report.server_epoch}),ref(true),ref(true),async command=>{
  if(command==='opencode_target'){selected=!selected;generation++;return target()}
  if(command==='opencode_check')return {...good,state:selected?'caution':'good',target:target(),evidence:{...good.evidence,configuration_matches:!selected||!selectedChanged,provider_fingerprint:selected?(selectedChanged?'e'.repeat(16):'c'.repeat(16)):changed?'d'.repeat(16):good.evidence.provider_fingerprint}};
  throw new Error('unexpected command');
 },async()=>new Response(JSON.stringify({...report,clients:[{client:'opencode',last_seen_at:report.started_at,last_request_id:null,last_endpoint:null,last_admission:'accepted',last_outcome:'failed'}]})));return()=>h('div')}}));
 try{
  await flushPromises();expect(services.evidence.value.observed).toBe(true);expect(services.evidence.value.drift).toBe(false);
  changed=true;await services.inspect(true);expect(services.evidence.value.drift).toBe(true);
  await services.chooseTarget();expect(services.target.value?.path).toBe('/fixture/project/opencode.json');expect(services.evidence.value.drift).toBe(false);expect(services.evidence.value.observed).toBe(true);
  selectedChanged=true;await services.inspect(true);expect(services.evidence.value.drift).toBe(true);
  await services.chooseTarget(true);expect(services.target.value?.is_default).toBe(true);expect(services.evidence.value.drift).toBe(false);
 }finally{w.unmount()}
});
