import {authHeaders,HttpError,readSnapshotJSON,type FetchSnapshotOptions,type HttpResponse} from './api/client';
import {buildConfigPut,isProtocol,normalizeSystemOneProviderOutputs,PROTOCOL_META,resolveCapabilities,validBaseURL,validID,type ConfigDocument,type ConfigPut,type Credential,type Protocol} from './config-client';
export interface FieldSource {source:'provider'|'catalog'|'user';fetched_at:string;status:'fresh'|'stale'}
export interface CatalogItemComparison {status:'different'|'same'|'unknown';official_provider:string|null;official_id:string|null;differing_fields:string[];reference_source:'models.dev'}
export interface CatalogItemDetails {source:'provider';context_window:number|null;max_input_tokens:number|null;max_output_tokens:number|null;input_modalities:string[]|null;output_modalities:string[]|null;tools:boolean|null;vision:boolean|null;reasoning:boolean|null;comparison:CatalogItemComparison}
export type CatalogMatch = 'exact' | 'same_model' | null;
export interface CatalogItem {upstream_id:string;suggested_id:string;importable:boolean;conflict:boolean;ambiguous:boolean;name:string|null;context_limit:number|null;output_limit:number|null;declared_capabilities:{tools:boolean|null;vision:boolean|null;reasoning:boolean|null};source_metadata:Record<string,FieldSource>;list_price:{currency:'USD';per_tokens:1000000;input:string|null;output:string|null;cache_read:string|null;cache_write:string|null}|null;details?:CatalogItemDetails;catalog_match?:CatalogMatch;output_defaulted?:boolean}
export type CatalogListSource='provider'|'models.dev'|'opendesign-plugin';
export type AcquiredLimitDetail='context_window'|'max_input_tokens'|'max_output_tokens';
export interface AcquiredLimit {value:number|null;source:'provider'|'catalog'|null;detail:AcquiredLimitDetail|null;reason:'missing'|'zero'|null;stale:boolean}
export interface AcquiredLimits {context:AcquiredLimit;input:AcquiredLimit;output:AcquiredLimit}
export interface CatalogReferenceProvider {id:string;name:string}
export interface CatalogPage {provider:string;config_revision:string;status:'not_loaded'|'loaded'|'expired'|'stale';updated_at:string|null;list_source:CatalogListSource|null;reference_provider:string|null;reference_updated_at:string|null;reference_version:string|null;reference_providers:CatalogReferenceProvider[];items:CatalogItem[];next_cursor:string|null;total:number;truncated:boolean;output_defaulted?:boolean}
export interface ImportSelection {item:CatalogItem;id:string;context:number|null;output:number|null;input?:number|null;name?:string}
const fail=():never=>{throw new Error('catalog_invalid')};
const obj=(v:unknown):Record<string,unknown>=>v!==null&&typeof v==='object'&&!Array.isArray(v)?v as Record<string,unknown>:fail();
function text(v:unknown,max=256):string {return typeof v==='string'&&new TextEncoder().encode(v).length<=max&&!/[\u0000-\u001f\u007f]/.test(v)?v:fail()}
function positive(v:unknown):number|null {return v===null?null:typeof v==='number'&&Number.isSafeInteger(v)&&v>0?v:fail()}
function nonnegative(v:unknown):number|null {return v===null?null:typeof v==='number'&&Number.isSafeInteger(v)&&v>=0?v:fail()}
function bool(v:unknown):boolean|null {return v===null||typeof v==='boolean'?v:fail()}
function nullableText(v:unknown,max:number):string|null {return v===null?null:text(v,max)}
function stamp(v:unknown):string|null {if(v===null)return null;const s=text(v,35);return s.endsWith('Z')&&Number.isFinite(Date.parse(s))?s:fail()}
function referenceStamp(v:unknown):string|null {if(v===undefined||v===null)return null;const s=text(v,35);return /^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d{1,9})?(?:Z|[+-]\d{2}:\d{2})$/.test(s)&&Number.isFinite(Date.parse(s))?s:fail()}
function referenceSource(v:unknown):CatalogListSource|null {if(v===undefined||v===null)return null;const s=text(v,32);return s==='provider'||s==='models.dev'||s==='opendesign-plugin'?s:fail()}
function referenceProviderID(v:unknown):string|null {if(v===undefined||v===null)return null;const s=text(v,64);return validID(s)?s:fail()}
function referenceVersion(v:unknown):string|null {return v===undefined||v===null?null:text(v,128)}
function referenceProviders(v:unknown):CatalogReferenceProvider[] {
 if(v===undefined)return [];
 if(!Array.isArray(v)||v.length>512)return fail();
 const seen=new Set<string>();
 return v.map(raw=>{const p=exactObject(raw,['id','name']),id=text(p.id,64);if(!validID(id)||seen.has(id))return fail();seen.add(id);return {id,name:text(p.name,128)}});
}
function exactObject(v:unknown,keys:string[]):Record<string,unknown>{const r=obj(v);return Object.keys(r).length===keys.length&&keys.every(k=>Object.hasOwn(r,k))?r:fail()}
function modalities(v:unknown):string[]|null {return v===null?null:Array.isArray(v)&&v.length<=16?v.map(x=>text(x,32)):fail()}
function decodeComparison(v:unknown):CatalogItemComparison {
 const c=exactObject(v,['status','official_provider','official_id','differing_fields','reference_source']),status=text(c.status,16);
 if(!['different','same','unknown'].includes(status)||c.reference_source!=='models.dev')return fail();
 const differing=c.differing_fields;
 if(!Array.isArray(differing)||differing.length>8)return fail();
 return {status:status as CatalogItemComparison['status'],official_provider:nullableText(c.official_provider,128),official_id:nullableText(c.official_id,4096),differing_fields:differing.map(x=>text(x,32)),reference_source:'models.dev'};
}
function decodeDetails(v:unknown):CatalogItemDetails {
 const d=exactObject(v,['source','context_window','max_input_tokens','max_output_tokens','input_modalities','output_modalities','tools','vision','reasoning','comparison']);
 if(d.source!=='provider')return fail();
 return {source:'provider',context_window:nonnegative(d.context_window),max_input_tokens:nonnegative(d.max_input_tokens),max_output_tokens:nonnegative(d.max_output_tokens),input_modalities:modalities(d.input_modalities),output_modalities:modalities(d.output_modalities),tools:bool(d.tools),vision:bool(d.vision),reasoning:bool(d.reasoning),comparison:decodeComparison(d.comparison)};
}
function optionalBool(v:unknown):boolean|undefined {return v===undefined||v===null?undefined:typeof v==='boolean'?v:fail()}
function decodeCatalogItem(v:unknown):CatalogItem {
 const i=obj(v),c=obj(i.declared_capabilities),upstream=text(i.upstream_id,4096),id=text(i.suggested_id,64);
 if(!upstream||!validID(id)||typeof i.importable!=='boolean'||typeof i.conflict!=='boolean'||typeof i.ambiguous!=='boolean')return fail();
 const sources:Record<string,FieldSource>={};
 for(const [k,value]of Object.entries(obj(i.source_metadata))){if(!['upstream_id','name','context_limit','output_limit','tools','vision','reasoning','list_price','details'].includes(k))continue;const s=obj(value);if(!['provider','catalog','user'].includes(String(s.source))||!['fresh','stale'].includes(String(s.status)))return fail();sources[k]={source:s.source as FieldSource['source'],fetched_at:stamp(s.fetched_at)??fail(),status:s.status as FieldSource['status']}}
 let price:CatalogItem['list_price']=null;if(i.list_price!==null){const p=obj(i.list_price);if(p.currency!=='USD'||p.per_tokens!==1000000)return fail();const decimal=(v:unknown)=>{if(v===null)return null;const s=text(v,64);return /^(0|[1-9][0-9]*)(\.[0-9]+)?([eE][+-]?[0-9]+)?$/.test(s)?s:fail()};price={currency:'USD',per_tokens:1000000,input:decimal(p.input),output:decimal(p.output),cache_read:decimal(p.cache_read),cache_write:decimal(p.cache_write)}}
 const decoded:CatalogItem={upstream_id:upstream,suggested_id:id,importable:i.importable,conflict:i.conflict,ambiguous:i.ambiguous,name:i.name===null?null:text(i.name),context_limit:positive(i.context_limit),output_limit:positive(i.output_limit),declared_capabilities:{tools:bool(c.tools),vision:bool(c.vision),reasoning:bool(c.reasoning)},source_metadata:sources,list_price:price};
 // `catalog_match` is a top-level addition from the newer Core. An older Core
 // omits it entirely, so absence stays distinguishable from an explicit null
 // (the newer Core's "no match") and the caller falls back to source metadata.
 if(i.catalog_match!==undefined)decoded.catalog_match=i.catalog_match===null?null:i.catalog_match==='exact'||i.catalog_match==='same_model'?i.catalog_match:fail();
 // Task A marks a synthesized output with output_defaulted. It may appear on
 // the item or once on the page; false/absent both mean a real catalog value.
 const itemDefaulted=optionalBool(i.output_defaulted);if(itemDefaulted!==undefined)decoded.output_defaulted=itemDefaulted;
 if(i.details!==undefined)decoded.details=decodeDetails(i.details);
 return decoded;
}
export function decodeCatalogPage(raw:unknown):CatalogPage {
 const r=obj(raw),provider=text(r.provider,64),revision=text(r.config_revision,64),status=text(r.status,32);
 if(!validID(provider)||!/^[a-f0-9]{64}$/.test(revision)||!['not_loaded','loaded','expired','stale'].includes(status)||!Array.isArray(r.items)||r.items.length>100||typeof r.total!=='number'||!Number.isSafeInteger(r.total)||r.total<0||r.total>2000||typeof r.truncated!=='boolean')return fail();
 const source=referenceSource(r.list_source),referenceProvider=referenceProviderID(r.reference_provider),referenceUpdatedAt=referenceStamp(r.reference_updated_at),refVersion=referenceVersion(r.reference_version),refProviders=referenceProviders(r.reference_providers),reference=source==='models.dev'||source==='opendesign-plugin';
 const pageDefaulted=optionalBool(r.output_defaulted);
 const items=r.items.map(decodeCatalogItem).map(item=>pageDefaulted!==undefined&&item.output_defaulted===undefined?{...item,output_defaulted:pageDefaulted}:item);
 if(reference&&items.some(i=>i.details!==undefined||i.context_limit!==null||i.output_limit!==null||i.list_price!==null||i.declared_capabilities.tools!==null||i.declared_capabilities.vision!==null||i.declared_capabilities.reasoning!==null||i.source_metadata.upstream_id?.source!=='catalog'))return fail();
 return {provider,config_revision:revision,status:status as CatalogPage['status'],updated_at:stamp(r.updated_at),list_source:source,reference_provider:referenceProvider,reference_updated_at:referenceUpdatedAt,reference_version:refVersion,reference_providers:refProviders,items,next_cursor:r.next_cursor===null?null:text(r.next_cursor,2048),total:r.total,truncated:r.truncated,...(pageDefaulted!==undefined?{output_defaulted:pageDefaulted}:{})};
}
// errorFields reads the bounded machine code and sanitized server reason from
// a failed response independently: an unusable code never hides a safe reason
// and vice versa. Anything unexpected becomes absent.
const boundedErrorText=(value:unknown,max:number):string|undefined=>typeof value==='string'&&value.length>0&&value.length<=max&&!/[\u0000-\u001f\u007f]/.test(value)?value:undefined
async function errorFields(r:HttpResponse):Promise<{code?:string;detail?:string}>{
 try{
  if(!r.body)return {}
  const reader=r.body.getReader(),decoder=new TextDecoder(),chunks:Uint8Array[]=[];let total=0
  for(;;){const {done,value}=await reader.read();if(done)break;total+=value.byteLength;if(total>8192){await reader.cancel();return {}}chunks.push(value)}
  const all=new Uint8Array(total);let offset=0;for(const chunk of chunks){all.set(chunk,offset);offset+=chunk.byteLength}
  const v=JSON.parse(decoder.decode(all)) as unknown
  if(v===null||typeof v!=='object'||Array.isArray(v))return {}
  const m=(v as Record<string,unknown>).error
  if(m===null||typeof m!=='object'||Array.isArray(m))return {}
  const code=boundedErrorText((m as Record<string,unknown>).code,64),detail=boundedErrorText((m as Record<string,unknown>).message,256)
  return {...(code===undefined?{}:{code}),...(detail===undefined?{}:{detail})}
 }catch{return {}}}
async function request(o:FetchSnapshotOptions,path:string,method:'GET'|'POST',bound:number,body?:string):Promise<unknown>{const r=await o.fetch(o.baseUrl+path,{method,headers:authHeaders(o.token,'application/json'),signal:o.signal,...(body===undefined?{}:{body})});if(!r.ok){const fields=await errorFields(r);throw new HttpError(r.status,fields.detail,fields.code)};return readSnapshotJSON(r,o.signal,false,bound)}
export async function listCatalog(o:FetchSnapshotOptions,provider:string,cursor?:string,catalogProvider?:string|null,limit=50):Promise<CatalogPage>{if(!validID(provider)||(catalogProvider!==undefined&&catalogProvider!==null&&catalogProvider!==''&&!validID(catalogProvider))||!Number.isSafeInteger(limit)||limit<1||limit>100)return fail();const q=new URLSearchParams({limit:String(limit),...(cursor?{cursor}:{}),...(catalogProvider?{catalog_provider:catalogProvider}:{})});if(q.toString().length>2048)return fail();const page=decodeCatalogPage(await request(o,`/api/v3/providers/${provider}/models/catalog?${q}`,'GET',256*1024));if(page.provider!==provider)return fail();if(catalogProvider&&page.list_source!=='provider'&&page.reference_provider!==catalogProvider)return fail();return page}
export async function refreshProviderCatalog(o:FetchSnapshotOptions,provider:string):Promise<{config_revision:string;updated_at:string;total:number}>{
 if(!validID(provider))return fail();
 const r=obj(await request(o,`/api/v3/providers/${provider}/models/refresh`,'POST',8192)),revision=text(r.config_revision,64),updatedAt=stamp(r.updated_at);
 if(r.provider!==provider||!/^[a-f0-9]{64}$/.test(revision)||r.status!=='loaded'||updatedAt===null||typeof r.total!=='number'||!Number.isSafeInteger(r.total)||r.total<0||r.total>2000)return fail();
 return {config_revision:revision,updated_at:updatedAt,total:r.total};
}
export async function refreshPublicCatalog(o:FetchSnapshotOptions):Promise<void>{const r=obj(await request(o,'/api/v3/catalog/refresh','POST',8192));if(r.status!=='loaded'||stamp(r.updated_at)===null||!/^([a-f0-9]{64})$/.test(text(r.revision,64)))return fail()}
// Provider declarations for this exact row win over the canonical models.dev
// metadata. Total `context_window` is the config context because the gateway
// admits input + requested output within `Limit.Context`; `max_input_tokens`
// is a separate input cap, never a fallback for the total window. An explicit
// zero is a real declaration, so it blocks the fill instead of becoming a
// positive limit or a missing value.
function acquiredLimit(item:CatalogItem,field:'context'|'input'|'output',providerStale:boolean):AcquiredLimit{
 const keys:AcquiredLimitDetail[]=field==='context'?['context_window']:field==='input'?['max_input_tokens']:['max_output_tokens'];
 const stale=providerStale||item.source_metadata.details?.status==='stale';
 let zero:AcquiredLimitDetail|null=null;
 for(const key of keys){const value=item.details?.[key];if(value===null||value===undefined)continue;
  // A positive declaration is always usable; a zero only wins when no usable
  // declaration exists, so it can neither fill nor borrow the catalog value.
  if(value>0)return {value,source:'provider',detail:key,reason:null,stale};
  zero??=key;
 }
 if(zero)return {value:null,source:'provider',detail:zero,reason:'zero',stale};
 // The canonical catalog has no input cap; only the total window and output
 // limit have a third-party reference value.
 if(field==='input')return {value:null,source:null,detail:null,reason:'missing',stale:false};
 const [canonical,metadata]=(field==='context'?[item.context_limit,item.source_metadata.context_limit]:[item.output_limit,item.source_metadata.output_limit]);
 if(canonical!==null)return {value:canonical,source:'catalog',detail:null,reason:null,stale:metadata?.status==='stale'};
 return {value:null,source:null,detail:null,reason:'missing',stale:false};
}
export function acquiredLimits(item:CatalogItem,providerStale=false):AcquiredLimits{return {context:acquiredLimit(item,'context',providerStale),input:acquiredLimit(item,'input',providerStale),output:acquiredLimit(item,'output',providerStale)}}
// Canonical models.dev values for the same exact row, kept apart from the
// provider declaration. They are an explicit third-party reference only and
// never prefill a new entry. A Task-A synthesized default output is excluded:
// its source is default and its value is min(DEFAULT_OUTPUT_LIMIT, context).
function catalogLimit(item:CatalogItem,field:'context'|'input'|'output'):AcquiredLimit{
 if(field==='input')return {value:null,source:null,detail:null,reason:'missing',stale:false};
 if(field==='output' && item.output_defaulted===true)return {value:null,source:null,detail:null,reason:'missing',stale:false};
 const [value,metadata]=(field==='context'?[item.context_limit,item.source_metadata.context_limit]:[item.output_limit,item.source_metadata.output_limit]);
 if(value!==null&&value>0)return {value,source:'catalog',detail:null,reason:null,stale:metadata?.status==='stale'};
 return {value:null,source:null,detail:null,reason:'missing',stale:false};
}
export function catalogLimits(item:CatalogItem):AcquiredLimits{return {context:catalogLimit(item,'context'),input:catalogLimit(item,'input'),output:catalogLimit(item,'output')}}
// Default limits used when neither the provider nor models.dev supplies a
// usable value. 128K context / 32K output are the user-chosen fallbacks; they
// let a transit-only `/models` response be saved without manual entry.
export const DEFAULT_CONTEXT_LIMIT = 128000;
export const DEFAULT_OUTPUT_LIMIT = 32000;
export type LimitSource = 'provider' | 'catalog' | 'default';
export interface PrefilledLimit { value: number | null; source: LimitSource }
export interface PrefilledLimits { context: PrefilledLimit; output: PrefilledLimit }

// A fresh provider declaration for this exact row can prefill a new entry
// without further confirmation. A catalog value is only a reference, an input
// cap is not a total window, and stale or zero declarations stay a deliberate
// chip/guidance decision.
export function prefilledLimit(limit:AcquiredLimit|undefined):number|null{
 return limit?.source==='provider'&&!limit.stale&&limit.value!==null&&(limit.detail==='context_window'||limit.detail==='max_output_tokens')?limit.value:null
}
// The numeric prefill used by callers that do not need provenance. It includes
// the task-B defaults, so every editable new row can be saved without manual
// entry even when both sources are unavailable. resolveDefaultLimits caps only
// a synthesized output at min(32000, effective context); an explicit pair is
// left alone for the existing mismatch guidance.
export function prefillLimits(item:CatalogItem,providerStale=false):{context:number|null;output:number|null}{
 const detailed=prefillLimitSources(item,providerStale);
 const resolved=resolveDefaultLimits(detailed.context.value,detailed.output.value);
 return {context:resolved.context,output:resolved.output};
}

// catalogEligibleForPrefill returns true when the catalog row represents a
// real match (exact or same_model) rather than an unrelated reference. An old
// Core that omits catalog_match falls back to that field's legacy
// source-metadata check so existing behaviour is preserved until the new field
// ships.
function catalogEligibleForPrefill(item: CatalogItem, field: 'context' | 'output'): boolean {
 if (item.catalog_match === 'exact' || item.catalog_match === 'same_model') return true;
 if (item.catalog_match === null) return false;
 return item.source_metadata[field === 'context' ? 'context_limit' : 'output_limit']?.source === 'catalog';
}

// prefillLimitSources extends prefillLimits with per-field provenance so the
// UI can label each auto-filled value. Stale catalog values remain eligible
// because the spec says "models.dev 的值过期也照样填". Provider-stale or zero
// declarations are unusable for prefill and fall through to catalog or
// defaults. Task-A `output_defaulted` suppresses a synthesized catalog output
// so it is treated as a default (min(DEFAULT_OUTPUT_LIMIT, chosen context)).
export function prefillLimitSources(item: CatalogItem, providerStale = false): PrefilledLimits {
 if (item.conflict) {
   return {
     context: { value: null, source: 'default' },
     output: { value: null, source: 'default' },
   };
 }
 const acquired = acquiredLimits(item, providerStale);
 const ctx = prefilledLimit(acquired.context);
 const out = prefilledLimit(acquired.output);
 // An explicit provider zero or stale declaration is intentionally ignored:
 // downstream UI keeps asking the user to review it instead of hiding it
 // behind defaults, while catalog/default fills remain possible per field.
 const defaultedOutput = item.output_defaulted === true;
 const catalogOk = catalogEligibleForPrefill(item, 'context');
 const catalogOutOk = catalogEligibleForPrefill(item, 'output');
 const ctxValue = ctx ?? (catalogOk ? item.context_limit : null);
 const outValue = out ?? (catalogOutOk && !defaultedOutput ? item.output_limit : null);
 const ctxSource: LimitSource = ctx !== null ? 'provider' : catalogOk && item.context_limit !== null ? 'catalog' : 'default';
 const outSource: LimitSource = out !== null ? 'provider' : catalogOutOk && !defaultedOutput && item.output_limit !== null ? 'catalog' : 'default';
 return {
   context: ctxValue !== null && ctxValue > 0 ? { value: ctxValue, source: ctxSource } : { value: null, source: 'default' },
   output: outValue !== null && outValue > 0 ? { value: outValue, source: outSource } : { value: null, source: 'default' },
 };
}

export function resolveDefaultLimits(context: number | null, output: number | null): { context: number | null; output: number | null; outputDefaulted: boolean } {
 const safeCtx = context !== null && Number.isSafeInteger(context) && context > 0 ? context : DEFAULT_CONTEXT_LIMIT;
 const safeOut = output !== null && Number.isSafeInteger(output) && output > 0 ? output : null;
 if (safeOut !== null) {
   // A provided output is not silently clamped: an explicit provider/catalog
   // pair that exceeds its context stays visible so the existing UI can explain
   // the mismatch. Core clamps catalogue lookup results before they reach here.
   return { context: safeCtx, output: safeOut, outputDefaulted: false };
 }
 const synthesized = safeCtx !== null ? Math.min(DEFAULT_OUTPUT_LIMIT, safeCtx) : null;
 return { context: safeCtx, output: synthesized, outputDefaulted: true };
}

// parseLimitInput accepts plain integers or k/m suffixes (decimal multiples,
// case-insensitive). Returns null for blank, invalid, zero, negative or
// non-safe-integer inputs so callers can distinguish "cleared" from "bad".
export function parseLimitInput(raw: string): number | null {
 const trimmed = raw.trim();
 if (!trimmed) return null;
 const match = /^(\d+(?:\.\d+)?)([kKmM])?$/.exec(trimmed);
 if (!match) return null;
 const num = Number(match[1]);
 if (!Number.isFinite(num) || num <= 0) return null;
 const suffix = match[2];
 let multiplier = 1;
 if (suffix) {
   const s = suffix.toLowerCase();
   multiplier = s === 'k' ? 1000 : 1000000;
 }
 const result = num * multiplier;
 if (!Number.isSafeInteger(result)) return null;
 // Reject fractional token counts: "1.5k" → 1500 is fine, but "1.5" alone is not.
 if (!suffix && !Number.isInteger(num)) return null;
 return result;
}

// POST /api/v3/models/describe contract. Task A owns the server side; this
// client only validates the wire shape and exposes typed results to the GUI.
export interface DescribeRequest { base_url?: string; ids: string[] }
export interface DescribeItem { id: string; context_limit: number | null; output_limit: number | null; match: CatalogMatch; outputDefaulted?: boolean }
export interface DescribeResponse { items: DescribeItem[]; outputDefaulted?: boolean }

function decodeDescribeItem(v: unknown): DescribeItem {
 const o = obj(v);
 const id = text(o.id, 4096);
 if (!id) return fail();
 if (!/^[\x20-\x7e]+$/.test(id)) return fail();
 const ctx = positive(o.context_limit);
 const out = positive(o.output_limit);
 const m = o.match;
 const match: CatalogMatch = m === null ? null : m === 'exact' || m === 'same_model' ? m : fail();
 const defaulted = optionalBool(o.output_defaulted);
 // Only the declared keys are allowed; extra fields mean a newer Core changed
 // the contract and this client must be updated explicitly.
 const keys = Object.keys(o);
 if (keys.some(k => !['id', 'context_limit', 'output_limit', 'match', 'output_defaulted'].includes(k))) return fail();
 return { id, context_limit: ctx, output_limit: out, match, ...(defaulted !== undefined ? { outputDefaulted: defaulted } : {}) };
}

export function decodeDescribeResponse(raw: unknown): DescribeResponse {
 const r = obj(raw);
 if (!Array.isArray(r.items) || r.items.length > 200) return fail();
 const items = r.items.map(decodeDescribeItem);
 const od = r.output_defaulted;
 const outputDefaulted = od === undefined ? undefined : typeof od === 'boolean' ? od : fail();
 const keys = Object.keys(r);
 if (keys.some(k => !['items', 'output_defaulted'].includes(k))) return fail();
 return { items, ...(outputDefaulted !== undefined ? { outputDefaulted } : {}) };
}

function validateDescribeRequest(req: DescribeRequest): void {
 if (!Array.isArray(req.ids) || req.ids.length < 1 || req.ids.length > 200) throw new Error('invalid_request');
 for (const id of req.ids) {
   if (typeof id !== 'string' || id.length < 1 || id.length > 4096) throw new Error('invalid_request');
   if (!/^[\x20-\x7e]+$/.test(id)) throw new Error('invalid_request');
 }
 if (req.base_url !== undefined) {
   if (typeof req.base_url !== 'string' || !validBaseURL(req.base_url)) throw new Error('invalid_request');
 }
}

export async function describeModels(o: FetchSnapshotOptions, req: DescribeRequest): Promise<DescribeResponse> {
 validateDescribeRequest(req);
 const body = JSON.stringify(req);
 return decodeDescribeResponse(await request(o, '/api/v3/models/describe', 'POST', 256 * 1024, body));
}
export function importDocument(base:ConfigDocument,provider:string,selection:ImportSelection[]):ConfigDocument {
 if(!selection.length||selection.length>2000)return fail();const draft=JSON.parse(JSON.stringify(base)) as ConfigDocument,p=draft.providers.find(p=>p.id===provider);if(!p)return fail();const seen=new Set<string>();
 // The catalog's `vision` flag is the saved snapshot's `images`; null means
 // unknown and is kept. A mapping that already has a snapshot (even one with
 // nulls) keeps it, because that snapshot may back a user decision.
 const snapshot=(c:CatalogItem['declared_capabilities'])=>({tools:c.tools,images:c.vision,reasoning:c.reasoning});
 for(const s of selection){if(!s.item.importable||!/[\x20-\x7e]/.test(s.item.upstream_id)||s.item.upstream_id.length>256||/[^\x20-\x7e]/.test(s.item.upstream_id)||!validID(s.id)||seen.has(s.id))return fail();seen.add(s.id);
 const output=p.protocol==='system-one'?s.context:s.output;
 const existing=draft.models.find(m=>m.id===s.id);if(!existing){if(!s.context||!output||!Number.isSafeInteger(s.context)||!Number.isSafeInteger(output)||s.context<1||output<1||output>s.context)return fail();draft.models.push({id:s.id,...(s.name?{name:s.name}:{}),context_limit:s.context,output_limit:output})}
 const model=draft.models.find(m=>m.id===s.id)!;
 let mapping=p.models.find(m=>m.model===s.id);if(mapping){if((mapping.upstream??mapping.model)!==s.item.upstream_id)return fail()}else{mapping={model:s.id,upstream:s.item.upstream_id,declared_capabilities:snapshot(s.item.declared_capabilities)};p.models.push(mapping)}
 if(mapping.declared_capabilities===undefined)mapping.declared_capabilities=snapshot(s.item.declared_capabilities)
 // An input cap is a separate, explicitly applied declaration. It never
 // changes the global model's total window or an existing spec's required
 // limits; an existing spec keeps its own effective context for validation.
 if(s.input!==undefined&&s.input!==null){
  const context=mapping.spec?mapping.spec.context_limit:model.context_limit;
  if(!Number.isSafeInteger(s.input)||s.input<1||s.input>context)return fail();
  if(mapping.spec)mapping.spec={...mapping.spec,input_limit:s.input};
  else{
   const caps=resolveCapabilities(model.capabilities,mapping.spec,mapping.declared_capabilities);
   // Images stay unset for the refreshed upstream answer; a catalog snapshot or
   // a previous inference must never become a manual instance value here.
   mapping.spec={context_limit:model.context_limit,output_limit:model.output_limit,tools:caps.tools,input_limit:s.input};
  }
 }
 }
 normalizeSystemOneProviderOutputs(draft,p,seen);
 return draft;
}
export function buildImportDraft(base:ConfigDocument,provider:string,selection:ImportSelection[]):ConfigPut{return buildConfigPut(base,importDocument(base,provider,selection))}
export function availableImportID(base:ConfigDocument,provider:string,item:CatalogItem,reserved:Set<string>):string{
 const mapping=base.providers.find(p=>p.id===provider)?.models.find(m=>(m.upstream??m.model)===item.upstream_id);if(mapping)return mapping.model;
 let id=item.suggested_id,n=2;while(base.models.some(m=>m.id===id)||reserved.has(id)){const suffix='-'+n++;id=item.suggested_id.slice(0,64-suffix.length)+suffix};return id;
}
// POST /api/v3/models/preview reads one unsaved provider. The body is the
// closed credential union and at most 16 KiB; the response is the same
// CatalogItem shape as a saved page, capped at 1000 items and 4 MiB. This
// client never logs, stores or retries the key.
export interface PreviewInput { protocol:Protocol; preset:string|null; base_url?:string; credential:Credential }
export interface PreviewPage { status:'loaded'; items:CatalogItem[]; total:number; truncated:boolean; output_defaulted?:boolean }
function previewBody(input:PreviewInput):string {
 if(!isProtocol(input.protocol))throw new Error('invalid_request');
 if(PROTOCOL_META[input.protocol].family==='decision')throw new HttpError(400,'unsupported_protocol','unsupported_protocol');
 const base=input.base_url;
 if(input.preset!==null&&input.preset!==undefined){
  if(!validID(input.preset)||input.protocol!=='openai-chat'||base!==undefined)throw new Error('invalid_request');
 }else if(typeof base!=='string'||!validBaseURL(base))throw new Error('invalid_request');
 let encoded:{type:'api';key:string}|{type:'opencode';ref:string}|{type:'env';env:string};
 if(input.credential.type==='api'){if(!textOKPreview(input.credential.key,1024))throw new Error('invalid_request');encoded={type:'api',key:input.credential.key}}
 else if(input.credential.type==='opencode'){if(!textOKPreview(input.credential.ref,256)||/[{}]/.test(input.credential.ref))throw new Error('invalid_request');encoded={type:'opencode',ref:input.credential.ref}}
 else{if(!/^[A-Za-z_][A-Za-z0-9_]{0,127}$/.test(input.credential.env))throw new Error('invalid_request');encoded={type:'env',env:input.credential.env}}
 const body=JSON.stringify({protocol:input.protocol,preset:input.preset??null,...(input.preset===null||input.preset===undefined?{base_url:base}:{}),credential:encoded});
 if(new TextEncoder().encode(body).byteLength>16*1024)throw new Error('too_large');
 return body;
}
function textOKPreview(value:string,max:number):boolean{return typeof value==='string'&&value.length>0&&new TextEncoder().encode(value).byteLength<=max&&!/[\u0000-\u001f\u007f]/.test(value)}
export function decodePreviewPage(raw:unknown):PreviewPage {
 const r=obj(raw),status=text(r.status,16);
 if(status!=='loaded'||!Array.isArray(r.items)||r.items.length>1000||typeof r.total!=='number'||!Number.isSafeInteger(r.total)||r.total<0||typeof r.truncated!=='boolean')return fail();
 const pageDefaulted=optionalBool(r.output_defaulted);
 const items=r.items.map(decodeCatalogItem).map(item=>pageDefaulted!==undefined&&item.output_defaulted===undefined?{...item,output_defaulted:pageDefaulted}:item);
 return {status:'loaded',items,total:r.total,truncated:r.truncated,...(pageDefaulted!==undefined?{output_defaulted:pageDefaulted}:{})};
}
export async function previewModels(o:FetchSnapshotOptions,input:PreviewInput):Promise<PreviewPage>{
 return decodePreviewPage(await request(o,'/api/v3/models/preview','POST',4*1024*1024,previewBody(input)));
}
