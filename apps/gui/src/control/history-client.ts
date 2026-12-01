import { authHeaders, discardBody, AuthError, HttpError, readSnapshotJSON, type FetchSnapshotOptions } from './api/client';
import { decodeRoutingRequest } from './api/decode';
import type { RoutingRequest } from './api/schema';
export interface HistoryQuery { limit?:number;cursor?:string;from?:string;to?:string;endpoint?:string;provider?:string;model?:string;session_hash?:string;status?:string;error_code?:string }
export interface HistoryPage {server_epoch:string;as_of:string;items:RoutingRequest[];next_cursor:string|null;coverage:{configured_retention_days:number;terminal_cap:number;live:boolean}}
export interface DecisionTrace {version:number;state:'complete'|'truncated'|'unavailable';source:'manual'|'target_group'|'unknown';admitted_provider:string;selected_provider:string;config_revision:string;selected_generation:string;group_id:string|null;rule_id:string|null;evaluated_at_ms:number|null;desired_provider:string|null;group_state:string|null;binding_provider:string|null;binding_model:string|null;cache_ttl_seconds:number|null;binding_last_activity_ms:number|null;conditions:{path:string;kind:'all'|'any'|'weekday'|'time'|'date';matched:boolean}[]}
export interface HistoryDetail {diagnostics?:HistoryDiagnostics;response_model?:HistoryResponseModel|null;request:RoutingRequest;decision:DecisionTrace;attempts:HistoryAttempt[];skips:{provider:string;model?:string;reason:'cooling_skip'|'capacity_skip'|'image_unsupported'|'image_refused';retry_at_ms:number|null}[];attempt_usage:{known:boolean;prompt_tokens:number|null;cached_tokens:number|null;output_tokens:number|null}|null;dispatch_started:boolean|null}
export interface UpstreamError {message:string;truncated:boolean}
// Failure diagnostics are optional on the existing detail response, so an
// older Core keeps the old request-detail view. Every field is a closed local
// enum or a bounded observation; no upstream text is part of this object.
const DIAGNOSTIC_STATES=['available','partial','unavailable']as const;
const DIAGNOSTIC_SOURCES=['router','upstream']as const;
const DIAGNOSTIC_STAGES=['prehistory','privacy_prepare','dispatch','response','stream','recovery']as const;
const DIAGNOSTIC_REASONS=['unknown','privacy_prepare','privacy_policy_unavailable','privacy_service_not_ready','privacy_repository_unavailable','privacy_detector_unavailable','upstream_stream','tool_identity_id_conflict','dns','connect','tls','timeout','http','stream','cancel','recovery']as const;
export type HistoryDiagnosticState=(typeof DIAGNOSTIC_STATES)[number];
export type HistoryDiagnosticSource=(typeof DIAGNOSTIC_SOURCES)[number];
export type HistoryDiagnosticStage=(typeof DIAGNOSTIC_STAGES)[number];
export type HistoryDiagnosticReason=(typeof DIAGNOSTIC_REASONS)[number];
export interface HistoryDiagnostic {
 attempt_no:number;
 stage:HistoryDiagnosticStage;
 reason:HistoryDiagnosticReason;
 source:HistoryDiagnosticSource;
 observed_at_ms:number;
 upstream_http?:number;
 downstream_http?:number;
 dispatch_started?:boolean;
 downstream_committed?:boolean;
}
export interface HistoryDiagnostics {state:HistoryDiagnosticState;records:HistoryDiagnostic[]}
export interface HistoryAttempt {upstream_error?:UpstreamError;response_model?:HistoryResponseModel|null;reasoning_tokens?:number|null;first_text_at_ms?:number|null;answer_generation_ms?:number|null;number:number;provider:string;model:string;upstream_model:string;config_revision:string;reason:string;started_at_ms:number;finished_at_ms:number|null;recovered_at_ms:number|null;ttft_ms:number|null;upstream_status:number|null;status:string;error_code:string|null;downstream_commit_state:string;prompt_tokens:number|null;cached_tokens:number|null;output_tokens:number|null;usage_state:string|null;dispatch_started:boolean|null;first_token_deadline_ms?:number|null;upstream_whole?:boolean|null}
const fail=():never=>{throw new Error('history_invalid')};
export interface HistoryResponseModel {
 returned_model: string;
 conflicting_model: string;
 state: 'match' | 'different' | 'missing' | 'conflict' | 'invalid';
}
function responseModel(v:unknown):HistoryResponseModel|null {
 if(v===undefined||v===null)return null;
 const r=obj(v),returned_model=str(r.returned_model),conflicting_model=str(r.conflicting_model);
 const state=enumValue(r.state,['match','different','missing','conflict','invalid'] as const);
 for(const name of [returned_model,conflicting_model])if(!/^[\x20-\x7e]*$/.test(name)||name.trim()!==name)return fail();
 if(state==='missing'&&(returned_model!==''||conflicting_model!=='') || ['match','different','conflict'].includes(state)&&!returned_model)return fail();
 if(state==='conflict'?(!conflicting_model||conflicting_model===returned_model):!!conflicting_model)return fail();
 return {returned_model,conflicting_model,state};
}
const obj=(v:unknown):Record<string,unknown>=>v!==null&&typeof v==='object'&&!Array.isArray(v)?v as Record<string,unknown>:fail();
function str(v:unknown,max=256):string{return typeof v==='string'&&new TextEncoder().encode(v).length<=max&&!/[\u0000-\u001f\u007f]/.test(v)?v:fail()}
function enumValue<T extends string>(v:unknown,values:readonly T[]):T{return typeof v==='string'&&values.includes(v as T)?v as T:fail()}
function nullableString(v:unknown,max=256):string|null{return v===null?null:str(v,max)}
function nullableNumber(v:unknown):number|null{return v===null?null:typeof v==='number'&&Number.isSafeInteger(v)&&v>=0?v:fail()}
function answerFacts(o:Record<string,unknown>){return {reasoning_tokens:Object.hasOwn(o,'reasoning_tokens')?nullableNumber(o.reasoning_tokens):null,first_text_at_ms:Object.hasOwn(o,'first_text_at_ms')?nullableNumber(o.first_text_at_ms):null,answer_generation_ms:Object.hasOwn(o,'answer_generation_ms')?nullableNumber(o.answer_generation_ms):null}}
// The optional upstream error keeps old Core responses compatible. Both fields
// are required when present and message length is bounded in UTF-8 bytes.
function upstreamError(v:unknown):UpstreamError|undefined{
 if(v===undefined)return undefined;
 const e=obj(v);if(typeof e.truncated!=='boolean'||typeof e.message!=='string'||new TextEncoder().encode(e.message).length>2048)return fail();
 return {message:e.message,truncated:e.truncated};
}
function upstreamErrorFacts(a:Record<string,unknown>){const value=upstreamError(a.upstream_error);return value===undefined?{}:{upstream_error:value}}
// dispatch_started is a required field whose explicit null means unknown. An
// absent field is a contract error, not old-Core compatibility.
function dispatchObservation(v:unknown):boolean|null{return v===null?null:typeof v==='boolean'?v:fail()}
const MAX_DATE_MS=8640000000000000;
function optionalHTTPStatus(v:unknown):number|undefined{return typeof v==='number'&&Number.isInteger(v)&&v>=100&&v<=599?v:fail()}
function optionalObservation(v:unknown):boolean|undefined{return typeof v==='boolean'?v:fail()}
// The bounded local diagnostic enum. An unknown member is an invalid response,
// not a reason to print an upstream identifier.
function historyDiagnostic(v:unknown):HistoryDiagnostic{
 const r=obj(v),attempt_no=nullableNumber(r.attempt_no),observed_at_ms=nullableNumber(r.observed_at_ms);
 if(attempt_no===null||attempt_no>4||observed_at_ms===null||observed_at_ms>MAX_DATE_MS)return fail();
 const record:HistoryDiagnostic={attempt_no,stage:enumValue(r.stage,DIAGNOSTIC_STAGES),reason:enumValue(r.reason,DIAGNOSTIC_REASONS),source:enumValue(r.source,DIAGNOSTIC_SOURCES),observed_at_ms};
 if(r.upstream_http!==undefined)record.upstream_http=optionalHTTPStatus(r.upstream_http);
 if(r.downstream_http!==undefined)record.downstream_http=optionalHTTPStatus(r.downstream_http);
 if(r.dispatch_started!==undefined)record.dispatch_started=optionalObservation(r.dispatch_started);
 if(r.downstream_committed!==undefined)record.downstream_committed=optionalObservation(r.downstream_committed);
 return record;
}
// The diagnostics object is optional as a whole; absent means an older Core
// and must stay indistinguishable from no diagnostics. Attempt 0 is reserved
// for a request that never reached dispatch, so five records are the ceiling
// and a duplicate attempt number would break the request/attempt distinction.
function historyDiagnostics(v:unknown):HistoryDiagnostics|undefined{
 if(v===undefined)return undefined;
 const d=obj(v),state=enumValue(d.state,DIAGNOSTIC_STATES);
 if(!Array.isArray(d.records)||d.records.length>5)return fail();
 const records=d.records.map(historyDiagnostic),attempts=new Set(records.map(record=>record.attempt_no));
 if(attempts.size!==records.length)return fail();
 return {state,records};
}
function time(v:unknown):string{const s=str(v,35);return /^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(?:\.\d+)?Z$/.test(s)&&Number.isFinite(Date.parse(s))?s:fail()}
export function decodeHistoryPage(raw:unknown):HistoryPage{
 const r=obj(raw),c=obj(r.coverage);if(!Array.isArray(r.items)||r.items.length>100||c.configured_retention_days!==14||c.terminal_cap!==50000||c.live!==true)return fail();
 const epoch=str(r.server_epoch,64);if(!epoch)return fail();
 return {server_epoch:epoch,as_of:time(r.as_of),items:r.items.map(decodeRoutingRequest),next_cursor:nullableString(r.next_cursor,2048),coverage:{configured_retention_days:14,terminal_cap:50000,live:true}};
}
export function decodeHistoryDetail(raw:unknown):HistoryDetail{
 const r=obj(raw),d=obj(r.decision);if(d.version!==1||!Array.isArray(d.conditions)||d.conditions.length>128||!Array.isArray(r.attempts)||r.attempts.length>1041)return fail();
 const state=enumValue(d.state,['complete','truncated','unavailable'] as const),source=enumValue(d.source,['manual','target_group','unknown'] as const);
 const conditions=d.conditions.map(v=>{const c=obj(v);if(typeof c.matched!=='boolean')return fail();const path=str(c.path,128);if(!/^[a-z][a-z0-9_.\[\]]*$/.test(path))return fail();return {path,kind:enumValue(c.kind,['all','any','weekday','time','date'] as const),matched:c.matched}});
 const decision:DecisionTrace={version:1,state,source,admitted_provider:str(d.admitted_provider,64),selected_provider:str(d.selected_provider,64),config_revision:str(d.config_revision,64),selected_generation:str(d.selected_generation,19),group_id:nullableString(d.group_id,64),rule_id:nullableString(d.rule_id,64),evaluated_at_ms:nullableNumber(d.evaluated_at_ms),desired_provider:nullableString(d.desired_provider,64),group_state:nullableString(d.group_state,16),binding_provider:nullableString(d.binding_provider,64),binding_model:nullableString(d.binding_model,64),cache_ttl_seconds:nullableNumber(d.cache_ttl_seconds),binding_last_activity_ms:nullableNumber(d.binding_last_activity_ms),conditions};
 if(!/^(0|[1-9][0-9]*)$/.test(decision.selected_generation)||BigInt(decision.selected_generation)>9223372036854775807n)return fail();
 for(const id of [decision.admitted_provider,decision.selected_provider,decision.group_id,decision.rule_id,decision.desired_provider,decision.binding_provider,decision.binding_model]){if(id!==null&&id!==''&&!/^[a-z0-9][a-z0-9._-]{0,63}$/.test(id))return fail()}
 if(source!=='unknown'&&(!/^[a-f0-9]{64}$/.test(decision.config_revision)||!decision.admitted_provider||!decision.selected_provider||decision.selected_generation==='0'))return fail();
 if(decision.group_state!==null&&!['ready','pending','error','unknown'].includes(decision.group_state))return fail();
 if(decision.cache_ttl_seconds!==null&&decision.cache_ttl_seconds>86400)return fail();
  const attempts:HistoryAttempt[]=r.attempts.map((v,i)=>{const a=obj(v),number=nullableNumber(a.number);if(number!==i+1)return fail();const started=nullableNumber(a.started_at_ms);if(started===null)return fail();return {...answerFacts(a),...upstreamErrorFacts(a),response_model:responseModel(a.response_model),number,provider:str(a.provider,64),model:str(a.model,64),upstream_model:str(a.upstream_model),config_revision:str(a.config_revision,64),reason:enumValue(a.reason,['initial','cooling_skip','retryable_http']),started_at_ms:started,finished_at_ms:nullableNumber(a.finished_at_ms),recovered_at_ms:nullableNumber(a.recovered_at_ms),ttft_ms:nullableNumber(a.ttft_ms),upstream_status:nullableNumber(a.upstream_status),status:enumValue(a.status,['inflight','completed','failed','cancelled','interrupted']),error_code:nullableString(a.error_code,64),downstream_commit_state:enumValue(a.downstream_commit_state,['no','yes','unknown']),prompt_tokens:nullableNumber(a.prompt_tokens),cached_tokens:nullableNumber(a.cached_tokens),output_tokens:nullableNumber(a.output_tokens),usage_state:a.usage_state===null?null:enumValue(a.usage_state,['complete','partial','missing','invalid']),dispatch_started:dispatchObservation(a.dispatch_started),...(Object.hasOwn(a,'first_token_deadline_ms')?{first_token_deadline_ms:nullableNumber(a.first_token_deadline_ms)}:{}),...(Object.hasOwn(a,'upstream_whole')?{upstream_whole:a.upstream_whole===null?null:typeof a.upstream_whole==='boolean'?a.upstream_whole:fail()}:{})}});
 const skipRows=r.skips;if(!Array.isArray(skipRows)||skipRows.length>16)return fail();const skips=skipRows.map(v=>{const s=obj(v);const model=s.model===undefined?undefined:str(s.model,64);if(model!==undefined&&!['image_unsupported','image_refused'].includes(String(s.reason)))return fail();return {provider:str(s.provider,64),...(model===undefined?{}:{model}),reason:enumValue(s.reason,['cooling_skip','capacity_skip','image_unsupported','image_refused']),retry_at_ms:nullableNumber(s.retry_at_ms)}});
 let attempt_usage:HistoryDetail['attempt_usage']=null;if(r.attempt_usage!==null){const u=obj(r.attempt_usage);if(typeof u.known!=='boolean')return fail();attempt_usage={known:u.known,prompt_tokens:nullableNumber(u.prompt_tokens),cached_tokens:nullableNumber(u.cached_tokens),output_tokens:nullableNumber(u.output_tokens)};if(!u.known&&[u.prompt_tokens,u.cached_tokens,u.output_tokens].some(x=>x!==null)||u.known&&[u.prompt_tokens,u.cached_tokens,u.output_tokens].some(x=>x===null))return fail()}
 const diagnostics=historyDiagnostics(r.diagnostics);
 return {response_model:responseModel(r.response_model),request:decodeRoutingRequest(r.request),decision,attempts,skips,attempt_usage,dispatch_started:dispatchObservation(r.dispatch_started),...(diagnostics===undefined?{}:{diagnostics})};
}
async function read(options:FetchSnapshotOptions,path:string,body?:string,maxBytes=body===undefined?64*1024:256*1024):Promise<unknown>{
 const response=await options.fetch(options.baseUrl+path,{method:body===undefined?'GET':'POST',headers:{...authHeaders(options.token,'application/json'),...(body===undefined?{}:{'content-type':'application/json'})},signal:options.signal,...(body===undefined?{}:{body})});
 if(!response.ok){await discardBody(response);if(response.status===401||response.status===403)throw new AuthError(response.status);throw new HttpError(response.status)}
 return readSnapshotJSON(response,options.signal,false,maxBytes);
}
export async function queryHistory(options:FetchSnapshotOptions,query:HistoryQuery):Promise<HistoryPage>{const body=JSON.stringify(query);if(new TextEncoder().encode(body).length>8*1024)return fail();return decodeHistoryPage(await read(options,'/api/v3/history/requests/query',body))}
// A full detail may carry the durable attempt history (32 MiB); the list read
// stays at 256 KiB and every other GET keeps its 64 KiB default.
export async function readHistoryDetail(options:FetchSnapshotOptions,id:string):Promise<HistoryDetail>{if(!/^[a-f0-9]{32}$/.test(id))return fail();return decodeHistoryDetail(await read(options,`/api/v3/history/requests/${id}`,undefined,32*1024*1024))}
