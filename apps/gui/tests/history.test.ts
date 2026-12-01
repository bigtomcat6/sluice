// @vitest-environment jsdom
import { afterEach, expect, it, vi } from 'vitest';
import { flushPromises, mount } from '@vue/test-utils';
import { ref, defineComponent, h } from 'vue';
import { requestFixture, hotSnapshotFixture } from './control/test-fixtures';
import { decodeHistoryPage, queryHistory, decodeHistoryDetail, readHistoryDetail } from '../src/control/history-client';
import { useRequestHistory } from '../src/composables/useRequestHistory';
import type { FetchLike } from '../src/control/api/client';
const page=(id=1,cursor:string|null=null)=>({server_epoch:'a'.repeat(32),as_of:'2026-10-28T00:00:00Z',items:[requestFixture(id)],next_cursor:cursor,coverage:{configured_retention_days:14,terminal_cap:50000,live:true}});
afterEach(()=>vi.useRealTimers());
it('HistoryUIQueryAndPagination preserves unknown metrics and discards unknown wire fields',async()=>{
 const raw={...page(),private_key:'SECRET'};const p=decodeHistoryPage(raw);expect(p.items[0].request_id).toBe(requestFixture().request_id);expect(JSON.stringify(p)).not.toContain('SECRET');
 const seen:string[]=[];const fetch:FetchLike=async(url,init)=>{seen.push(url);expect(init.method).toBe('POST');return new Response(JSON.stringify(page()))};
 await queryHistory({baseUrl:'tauri-control://core',token:'rust-owned',fetch,signal:new AbortController().signal},{limit:50});expect(seen).toEqual(['tauri-control://core/api/v3/history/requests/query']);
 expect(()=>decodeHistoryPage({...page(),items:Array(101).fill(requestFixture())})).toThrow();
 expect(()=>decodeHistoryPage({...page(),next_cursor:5})).toThrow();
});
it('HistoryUIUnknownAndTruncatedTrace does not infer old decisions',()=>{
 const unknown={version:1,state:'unavailable',admitted_provider:'',selected_provider:'',config_revision:'',selected_generation:'0',source:'unknown',group_id:null,rule_id:null,evaluated_at_ms:null,desired_provider:null,group_state:null,binding_provider:null,binding_model:null,cache_ttl_seconds:null,binding_last_activity_ms:null,conditions:[]};
 const base={request:requestFixture(),decision:unknown,attempts:[],skips:[],attempt_usage:null,dispatch_started:null};
 expect(decodeHistoryDetail(base).decision.state).toBe('unavailable');
 expect(()=>decodeHistoryDetail({...base,decision:{...unknown,state:'invented'}})).toThrow();
});
it('HistoryUIFilterEpochAndLateResult rejects superseded page results and does not poll',async()=>{
 vi.useFakeTimers();const snapshot=ref(({...hotSnapshotFixture(),server_epoch:'a'.repeat(32)})),active=ref(true);let resolve!:(r:Response)=>void;let calls=0;
 const fetch:FetchLike=async()=>{calls++;if(calls===1)return new Promise<Response>(r=>resolve=r);return new Response(JSON.stringify(page(2)))};
 let flow!:ReturnType<typeof useRequestHistory>;
 const w=mount(defineComponent({setup(){flow=useRequestHistory(snapshot,active,fetch);return()=>h('div')}}));await flushPromises();
 flow.filters.value={provider:'b'};await vi.advanceTimersByTimeAsync(251);await flushPromises();
 resolve(new Response(JSON.stringify(page(1))));await flushPromises();expect(flow.rows.value.map(r=>r.request_id)).toEqual([requestFixture(2).request_id]);
 await vi.advanceTimersByTimeAsync(120000);expect(calls).toBe(2);
 active.value=false;await flushPromises();w.unmount();
});
it('HistoryUIOldCore404 explicitly requests upgrade',async()=>{
 const s=ref(({...hotSnapshotFixture(),server_epoch:'a'.repeat(32)}));let flow!:ReturnType<typeof useRequestHistory>;
 const w=mount(defineComponent({setup(){flow=useRequestHistory(s,ref(true),async()=>new Response('',{status:404}));return()=>h('div')}}));await flushPromises();expect(flow.error.value).toContain('升级');expect(flow.rows.value).toEqual([]);w.unmount();
});

it('HistoryDetailContract accepts the durable attempt bound and sixteen skips but no more',()=>{
 const unknown={version:1,state:'unavailable',admitted_provider:'',selected_provider:'',config_revision:'',selected_generation:'0',source:'unknown',group_id:null,rule_id:null,evaluated_at_ms:null,desired_provider:null,group_state:null,binding_provider:null,binding_model:null,cache_ttl_seconds:null,binding_last_activity_ms:null,conditions:[]};
 const attempt=(number:number)=>({number,provider:'a',model:'deepseek',upstream_model:'vendor/deepseek',config_revision:'b'.repeat(64),reason:'initial',started_at_ms:1793145599000,finished_at_ms:null,recovered_at_ms:null,ttft_ms:null,upstream_status:null,status:'failed',error_code:null,downstream_commit_state:'unknown',prompt_tokens:null,cached_tokens:null,output_tokens:null,usage_state:null,dispatch_started:null});
 const skip=(provider:string,reason='cooling_skip',retry_at_ms:number|null=null)=>({provider,reason,retry_at_ms});
 const detail=(patch:Record<string,unknown>={})=>({request:requestFixture(),decision:unknown,attempts:[],skips:[],attempt_usage:null,dispatch_started:null,...patch});
 const recorded=Array.from({length:1041},(_,i)=>attempt(i+1)), sixteen=Array.from({length:16},(_,i)=>skip(`p${i}`,i%2?'capacity_skip':'cooling_skip',i%2?null:1000));
 const decoded=decodeHistoryDetail(detail({attempts:recorded,skips:sixteen,attempt_usage:{known:false,prompt_tokens:null,cached_tokens:null,output_tokens:null}}));
 expect(decoded.attempts).toHaveLength(1041);expect(decoded.skips).toHaveLength(16);expect(decoded.skips[1]).toMatchObject({reason:'capacity_skip',retry_at_ms:null});expect(decoded.attempts[0]).toMatchObject({finished_at_ms:null,ttft_ms:null,upstream_status:null,error_code:null,usage_state:null,dispatch_started:null});
 expect(()=>decodeHistoryDetail(detail({attempts:[...recorded,attempt(1042)]}))).toThrow();
 expect(()=>decodeHistoryDetail(detail({skips:[...sixteen,skip('p16')]}))).toThrow();
 expect(()=>decodeHistoryDetail(detail({skips:[skip('p0','capacity_full')]}))).toThrow();
 const missingSkips=detail();delete (missingSkips as any).skips;expect(()=>decodeHistoryDetail(missingSkips)).toThrow();
 expect(()=>decodeHistoryDetail(detail({skips:null}))).toThrow();
 const missingUsage=detail();delete (missingUsage as any).attempt_usage;expect(()=>decodeHistoryDetail(missingUsage)).toThrow();
 const missingDispatch=detail();delete (missingDispatch as any).dispatch_started;expect(()=>decodeHistoryDetail(missingDispatch)).toThrow();
 const missingAttemptDispatch=attempt(1);delete (missingAttemptDispatch as any).dispatch_started;
 expect(()=>decodeHistoryDetail(detail({attempts:[missingAttemptDispatch as any]}))).toThrow();
 expect(decodeHistoryDetail(detail({attempts:[attempt(1)],attempt_usage:null,dispatch_started:null}))).toMatchObject({attempt_usage:null,dispatch_started:null,attempts:[{dispatch_started:null}]});
});
it('HistoryDetailReadReadsTheThirtyTwoMiBDetailBudget',async()=>{
 const unknown={version:1,state:'unavailable',admitted_provider:'',selected_provider:'',config_revision:'',selected_generation:'0',source:'unknown',group_id:null,rule_id:null,evaluated_at_ms:null,desired_provider:null,group_state:null,binding_provider:null,binding_model:null,cache_ttl_seconds:null,binding_last_activity_ms:null,conditions:[]};
 const body=JSON.stringify({request:requestFixture(),decision:unknown,attempts:[],skips:[],attempt_usage:null,dispatch_started:null,padding:'x'.repeat(200*1024)});
 const fetch:FetchLike=async()=>new Response(body);
 const detail=await readHistoryDetail({baseUrl:'tauri-control://core',token:'rust-owned',fetch,signal:new AbortController().signal},requestFixture().request_id);
 expect(detail.attempts).toEqual([]);
});
it('HistoryUIDetail renders projected huge usage as unknown while preserving zero and the safe boundary',async()=>{
 const {default:Decision}=await import('../src/components/RequestDecision.vue');
 const unknown={version:1,state:'unavailable',admitted_provider:'',selected_provider:'',config_revision:'',selected_generation:'0',source:'unknown',group_id:null,rule_id:null,evaluated_at_ms:null,desired_provider:null,group_state:null,binding_provider:null,binding_model:null,cache_ttl_seconds:null,binding_last_activity_ms:null,conditions:[]};
 const attempt={number:1,provider:'a',model:'deepseek',upstream_model:'vendor/deepseek',config_revision:'b'.repeat(64),reason:'initial',started_at_ms:1793145599000,finished_at_ms:1793145600000,recovered_at_ms:null,ttft_ms:0,upstream_status:503,status:'failed',error_code:'upstream_unavailable',downstream_commit_state:'no',prompt_tokens:null,cached_tokens:0,output_tokens:9007199254740991,usage_state:'complete',dispatch_started:null};
 const detail=decodeHistoryDetail(JSON.parse(JSON.stringify({request:requestFixture(),decision:unknown,attempts:[attempt],skips:[],attempt_usage:{known:false,prompt_tokens:null,cached_tokens:null,output_tokens:null},dispatch_started:null})));
 const w=mount(Decision,{props:{detail}});const row=w.get('section[aria-label="全部尝试"] ol li');expect(row.text()).toContain('a / vendor/deepseek');expect(row.text()).toContain('输入 未知 / 缓存 0 / 输出 9007199254740991');expect(row.text()).toContain('HTTP 503');expect(row.text()).toContain('首字 0');expect(w.text()).toContain('未知（至少一次用量不完整）');w.unmount();
  const base={request:requestFixture(),decision:unknown,attempts:[attempt],skips:[],attempt_usage:null,dispatch_started:null};
  expect(decodeHistoryDetail(base).attempts[0].prompt_tokens).toBeNull();
  expect(()=>decodeHistoryDetail({...base,attempts:[{...attempt,prompt_tokens:9007199254740992}]})).toThrow();
});
