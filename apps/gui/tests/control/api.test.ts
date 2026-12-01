// Copied from apps/tui/tests/api2.test.ts at 0152f99; Vitest/import adaptation.
import {expect,test} from "vitest"
import {CompatibilityError,DecodeError,decodeSnapshot} from "../../src/control/api/decode"
import {fetchSnapshot,readSnapshotJSON} from "../../src/control/api/client"
import {streamSnapshots} from "../../src/control/api/events"
import {applySnapshot,emptyState,cloneSnapshot} from "../../src/control/state/store"
import {hotSnapshotFixture,sessionFixture,requestFixture} from "./test-fixtures"
import type {Snapshot} from "../../src/control/api/schema"
export function api2Fixture():Snapshot { const s=hotSnapshotFixture(); s.sequence="9223372036854775807"; s.sessions=[sessionFixture()]; s.recent_requests=[requestFixture()]; s.counts={sessions_total:1,requests_retained_total:1}; s.usage_today_utc!.providers=[{provider:"historic",requests:1,errors:0,complete_usage_requests:1,unknown_usage_requests:0,prompt_tokens:40,cached_tokens:20,output_tokens:4,cache_hit_rate:0.5}]; return s }
test("API3 canonical listeners reject former legacy grammar",()=>{
 for(const addr of ["127.0.0.1:08787","127.0.0.1:+8787","127.0.0.1:+08787","127.0.0.1:"+"0".repeat(40)+"8787","127.0.0.1:","127.0.0.1: 8787","127.0.0.1:8787 ","127.0.0.1:0x2253","127.0.0.1:8787x","127.0.0.1:8787\n","127.0.0.1:1023","127.0.0.1:65536","127.0.0.1:-8787","[127.0.0.1]:+08787","localhost:8787","127.0.0.2:8787","[::1]:8787"]) {const s=api2Fixture(); s.settings.data_addr=addr; expect(()=>decodeSnapshot(s)).toThrow(DecodeError)}
 for(const addr of ["127.0.0.1:1024","127.0.0.1:65535"]) {const s=api2Fixture(); s.settings.data_addr=addr; expect(decodeSnapshot(s)).toEqual({...s,recent_requests:s.recent_requests.map(r=>({...r,first_text_at_ms:null,answer_generation_ms:null,usage:{...r.usage,reasoning_tokens:null}}))})}
})
test("API3 DTO and every array/map/statistic is deeply owned and frozen",()=>{
 const s=api2Fixture(); s.selections[0].finishing_sessions={constructor:1,historic:2}
 const state=applySnapshot(emptyState(),decodeSnapshot(s)); const original=cloneSnapshot(state.snapshot!)
 function walk(a:unknown,b:unknown):void { if(a===null || typeof a!=="object") {expect(b).toEqual(a);return}; expect(a).not.toBe(b);expect(Object.isFrozen(b)).toBe(true); for(const k of Object.keys(a)) walk(Reflect.get(a,k),Reflect.get(Object(b),k)) }
 walk(s,state.snapshot)
 s.providers[0].models[0].id="mutated";s.endpoints[0].upstreams[0].model="mutated";Object.defineProperty(s.selections[0].finishing_sessions,"constructor",{value:99,writable:true,enumerable:true,configurable:true});s.usage_today_utc!.providers[0].cache_hit_rate=0;s.recent_requests[0].usage.prompt_tokens=1
 expect(state.snapshot).toEqual(original)
 const exposed=cloneSnapshot(state.snapshot!);expect(Object.getPrototypeOf(exposed.selections[0].finishing_sessions)).toBeNull();Object.defineProperty(exposed.selections[0].finishing_sessions,"constructor",{value:100,writable:true,enumerable:true,configurable:true});expect(Object.entries(state.snapshot!.selections[0].finishing_sessions).find(([id])=>id==="constructor")?.[1]).toBe(1)
 for(const map of [null,{"__proto__":1},JSON.parse('{"__proto__":1}'),{bad:-1},{bad:1.5},{bad:9007199254740992}]) {const raw=api2Fixture();raw.selections[0].finishing_sessions=Object.assign(Object.create(null),map);if(map===null) {const wire={...raw,selections:[{...raw.selections[0],finishing_sessions:null}]};expect(()=>decodeSnapshot(wire)).toThrow();continue}; if(Object.keys(map).length)expect(()=>decodeSnapshot(raw)).toThrow()}
})
test("API3 complete large graph plus 100 sessions / 50 requests roundtrips without loss",async()=>{
  const s=api2Fixture();s.settings.config_path="<".repeat(4096);s.sessions=Array.from({length:100},(_,i)=>sessionFixture(i));s.recent_requests=Array.from({length:50},(_,i)=>requestFixture(i));s.counts={sessions_total:10000,requests_retained_total:50000};s.truncated={sessions:true,requests:true,route_stats:true}
  s.route_stats=Array.from({length:200},(_,i)=>({endpoint:`ep${i}`,provider:"historic",model:"old-model",requests:Number.MAX_SAFE_INTEGER,usage_complete_requests:Number.MAX_SAFE_INTEGER,prompt_tokens:Number.MAX_SAFE_INTEGER,cached_tokens:Number.MAX_SAFE_INTEGER,speed_requests:Number.MAX_SAFE_INTEGER,speed_output_tokens:Number.MAX_SAFE_INTEGER,generation_ms:Number.MAX_SAFE_INTEGER}))
 s.providers=Array.from({length:8},(_,i)=>({id:`p${i}`,name:"<".repeat(256),api:"openai-compatible",credential_source:"env",credential_state:"not_checked" as const,preset:null,base_url:"https://example.invalid/v1",cache_ttl_seconds:300,models:[{id:"m".repeat(64),upstream:"<".repeat(256),context_limit:8192,output_limit:4096}]}))
 s.endpoints=Array.from({length:16},(_,i)=>({id:`ep${i}`,default:"p0",models:["m".repeat(64)],model:"m".repeat(64),context_limit:8192,output_limit:4096,upstreams:s.providers.map(p=>({provider:p.id,model:p.models[0].id}))}))
 s.selections=s.endpoints.map(e=>({endpoint:e.id,current:"p0",default:"p0",generation:"9223372036854775807",selected_at:s.generated_at,reset_from:"removed",finishing_sessions:{p1:10000,p2:10000,p3:10000,p4:10000,p5:10000,p6:10000,p7:10000}}))
 expect(new TextEncoder().encode(JSON.stringify(s)).length).toBeLessThanOrEqual(512*1024)
 expect(decodeSnapshot(s)).toEqual({...s,recent_requests:s.recent_requests.map(r=>({...r,first_text_at_ms:null,answer_generation_ms:null,usage:{...r.usage,reasoning_tokens:null}}))})
 const fetched=await fetchSnapshot({baseUrl:"http://127.0.0.1:8788",token:"SYNTHETIC_ONLY",signal:new AbortController().signal,fetch:async()=>new Response(JSON.stringify(s))})
 expect(fetched.sessions).toHaveLength(100);expect(fetched.recent_requests).toHaveLength(50);expect(fetched.selections[0].generation).toBe("9223372036854775807")
})
test("API3 provider-model capabilities are strict when present and never leak unknown aliases",()=>{
 const s=api2Fixture()
 s.providers[0].models[0].capabilities={tools:true,images:true,reasoning:false,image_upstream:true,input_modalities:["text","image"],output_modalities:["text"],refreshed_at:"2026-11-24T10:00:00Z",failed_at:"2026-11-24T11:00:00Z",refresh_error:"HTTP 401"}
 expect(decodeSnapshot(s).providers[0].models[0].capabilities).toEqual(s.providers[0].models[0].capabilities)
 // The Core projects only its finite modality vocabulary, so a raw upstream
 // media type or arbitrary text is rejected rather than shown.
 const rejects=[(x:any)=>{x.image_upstream="yes"},(x:any)=>{x.input_modalities=["text",7]},(x:any)=>{x.input_modalities=["image/jpeg"]},(x:any)=>{x.input_modalities=["x".repeat(33)]},(x:any)=>{x.refreshed_at="not-a-time"},(x:any)=>{x.refresh_error="bad\u0007"}]
 for(const change of rejects){const raw=api2Fixture();raw.providers[0].models[0].capabilities={tools:true,images:false,reasoning:false,image_upstream:null,input_modalities:null,output_modalities:null};change(raw.providers[0].models[0].capabilities);expect(()=>decodeSnapshot(raw)).toThrow()}
 const raw=api2Fixture();raw.providers[0].models[0].capabilities={tools:true,images:false,reasoning:false,image_upstream:null,input_modalities:null,output_modalities:null};expect(decodeSnapshot(raw).providers[0].models[0].capabilities!.image_upstream).toBeNull()
 raw.providers[0].models[0].capabilities={tools:true,images:false,reasoning:false,image_upstream:null,input_modalities:null,output_modalities:null,secret:"PRIVATE_SENTINEL"} as any
 expect(JSON.stringify(decodeSnapshot(raw))).not.toContain("PRIVATE_SENTINEL")
})
test("API3 required fields and optional observation are strict when present; exact additive aliases ignored",()=>{
 const raw=api2Fixture();raw.selections[0].finishing_sessions={}
 const nullable=new Set(["preset","reset_from","dispatch_at","finished_at","first_byte_at","duration_ms","ttft_ms","upstream_status","error_code","prompt_tokens","cached_tokens","output_tokens","cache_hit_rate","sessions_total","requests_retained_total","usage_today_utc","state"])
 function walk(node:unknown,path="root"):void {if(Array.isArray(node)){node.forEach(v=>walk(v,path));return};if(node===null||typeof node!=="object"||path.endsWith("finishing_sessions"))return;const o=node as Record<string,unknown>;for(const [k,v] of Object.entries(o)){delete o[k];if(k==="credential_state")expect(decodeSnapshot(raw).providers[0].credential_state).toBe("not_checked");else expect(()=>decodeSnapshot(raw)).toThrow();o[k]={secret:"PRIVATE_SENTINEL"};expect(()=>decodeSnapshot(raw)).toThrow();if(v!==null&&!nullable.has(k)){o[k]=null;expect(()=>decodeSnapshot(raw)).toThrow()};o[k]=v;walk(v,path+"."+k)};o.additive={secret:"PRIVATE_SENTINEL"};o.ID="PRIVATE_SENTINEL";expect(JSON.stringify(decodeSnapshot(raw))).not.toContain("PRIVATE_SENTINEL");delete o.additive;delete o.ID}
 walk(raw)
})
test("API3 graph, source and numeric domains stay strict",()=>{
 for(const change of [(s:Snapshot)=>{s.endpoints[0].upstreams[0].provider="missing"},(s:Snapshot)=>{s.endpoints[0].upstreams[0].model="missing"},(s:Snapshot)=>{s.selections[0].current="missing"},(s:Snapshot)=>{s.endpoints[0].output_limit=s.endpoints[0].context_limit+1},(s:Snapshot)=>{s.providers[0].credential_source="PRIVATE_REF"},(s:Snapshot)=>{s.providers.push(s.providers[0])},(s:Snapshot)=>{s.counts.sessions_total=9007199254740992},(s:Snapshot)=>{s.sessions[0].inflight_requests=-1},(s:Snapshot)=>{s.data_state="unavailable"},(s:Snapshot)=>{s.usage_today_utc!.providers[0].cache_hit_rate=1.1}]){const s=api2Fixture();change(s);expect(()=>decodeSnapshot(s)).toThrow()}
})
test("API3 legacy Core/build mismatch is explicit, unavailable does not require admission closed",()=>{
 for(const raw of [{},{api_version:1},{api_version:2},{...api2Fixture(),providers:undefined},{...api2Fixture(),core_build:{version:"other",commit:"other"}}])expect(()=>decodeSnapshot(raw,{version:"release",commit:"a".repeat(40)})).toThrow(CompatibilityError)
  const s=api2Fixture();s.data_state="unavailable";s.sessions=[];s.recent_requests=[];s.counts={sessions_total:null,requests_retained_total:null};s.usage_today_utc=null;s.truncated={sessions:false,requests:false,route_stats:false};s.status.telemetry_degraded=true
 expect(decodeSnapshot(s).status.ready).toBe(true)
})
test("API3 bounded REST, fatal UTF8, static errors and released readers",async()=>{
 expect(await readSnapshotJSON(new Response(JSON.stringify(api2Fixture())))).toEqual(api2Fixture())
 for(const bytes of [new Uint8Array(512*1024+1),new Uint8Array([0xff]),new TextEncoder().encode("not JSON PRIVATE_SENTINEL")]){let cancelled=false;const eof=bytes.length<512*1024&&bytes[0]!==0xff;const body=new ReadableStream<Uint8Array>({start(c){c.enqueue(bytes);if(eof)c.close()},cancel(){cancelled=true}});try{await readSnapshotJSON({body,ok:true,status:200});throw new Error("accepted")}catch(e){expect(e).toBeInstanceOf(DecodeError);expect(String(e)).not.toContain("PRIVATE_SENTINEL")};if(!eof)expect(cancelled).toBe(true);expect(body.locked).toBe(false)}
 await expect(readSnapshotJSON({body:null,ok:true,status:200})).rejects.toBeInstanceOf(DecodeError)
})
test("API3 GET-only REST/SSE 404/405 never fall back",async()=>{
 for(const status of [404,405]){const paths:string[]=[];const options={baseUrl:"http://127.0.0.1:8788",token:"CONTROL_ONLY",signal:new AbortController().signal,fetch:async(url:string)=>{paths.push(url);return new Response("PRIVATE_SENTINEL",{status})},onSnapshot(){}};await expect(fetchSnapshot(options)).rejects.toBeInstanceOf(CompatibilityError);await expect(streamSnapshots(options)).rejects.toBeInstanceOf(CompatibilityError);expect(paths).toEqual([options.baseUrl+"/api/v3/snapshot",options.baseUrl+"/api/v3/events"])}
})
test("API3 SSE snapshot cap independent of 1MiB frame and fatal UTF8",async()=>{
 for(const bytes of [new TextEncoder().encode("event: snapshot\ndata: "+" ".repeat(512*1024+1)+"\n\n"),new Uint8Array([0xff])]){let cancelled=0;const body=new ReadableStream<Uint8Array>({start(c){c.enqueue(bytes)},cancel(){cancelled++}});await expect(streamSnapshots({baseUrl:"http://127.0.0.1:8788",token:"CONTROL_ONLY",signal:new AbortController().signal,fetch:async()=>({status:200,ok:true,body}),onSnapshot(){throw new Error("unsafe frame")}})).rejects.toBeInstanceOf(DecodeError);expect(cancelled).toBe(1);expect(body.locked).toBe(false)}
})
