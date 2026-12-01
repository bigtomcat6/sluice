// Final DTO fixtures with real Solid/OpenTUI rendering. The old registry/fee/TTL
// cases are migrated to provider/upstream/selection/usage facts, not empty data.
import { describe, expect, test } from "bun:test"
import path from "node:path"
import { testRender } from "@opentui/solid"
import { ManualClock, type TestRendererSetup } from "@opentui/core/testing"
import { App, createTuiShutdown, runSelftest, syntheticSource, type AppSource, type QuitReason } from "../src/app"
import { decodeSnapshot } from "../src/api/decode"
import { CORE_BUILD } from "../src/build-info"
import { clip, sanitize, displayWidth, windowLines } from "../src/display"
import { projectOverview } from "../src/screens/overview"
import { projectSessions } from "../src/screens/sessions"
import { projectSettings } from "../src/screens/settings"
import { projectProviders } from "../src/screens/providers"
import { projectModels } from "../src/screens/models"
import { projectConnection } from "../src/components/status-line"
import { applySnapshot, emptyState, type ConnectionState } from "../src/state/store"
import { hotSnapshotFixture, sessionFixture, requestFixture } from "../src/state/test-fixtures"
import type { Snapshot } from "../src/api/schema"

function rich(): Snapshot {
 const s=hotSnapshotFixture()
 s.providers.push({id:"b",name:"Provider B",api:"openai-compatible",credential_source:"opencode",models:[{id:"model-b",context_limit:8192,output_limit:4096}]})
 s.endpoints[0].upstreams.push({provider:"b",model:"model-b"})
 s.selections[0]={...s.selections[0],current:"b",generation:"9223372036854775807",reset_from:"removed",finishing_sessions:{a:1}}
 s.sessions=Array.from({length:100},(_,i)=>sessionFixture(i));s.recent_requests=Array.from({length:50},(_,i)=>({...requestFixture(i),provider:i%2?"b":"a",turn:i%2?"continuation":"new_turn",decision:i%2?"turn_continuation":"follow_selection"}))
 s.status={ready:true,telemetry_degraded:true,inflight_requests:2};s.counts={sessions_total:10000,requests_retained_total:50000};s.truncated={sessions:true,requests:true}
 s.usage_today_utc!.providers=[{provider:"a",requests:3,errors:1,complete_usage_requests:2,unknown_usage_requests:1,prompt_tokens:40,cached_tokens:20,output_tokens:4,cache_hit_rate:0.5},{provider:"historic",requests:1,errors:0,complete_usage_requests:0,unknown_usage_requests:1,prompt_tokens:null,cached_tokens:null,output_tokens:null,cache_hit_rate:null}]
 expect(decodeSnapshot(s)).toEqual(s);return s
}
function source(state:ConnectionState):AppSource & {disconnects:number;refreshes:number} {
 const box={disconnects:0,refreshes:0,state:()=>state,subscribe:(listener:(s:ConnectionState)=>void)=>{listener(state);return()=>{}},refresh:()=>{box.refreshes++},disconnect:()=>{box.disconnects++}};return box
}
const named:Record<string,string>={escape:"\u001b",tab:"\t","shift+tab":"\u001b[Z",up:"\u001b[A",down:"\u001b[B",backspace:"\u007f"}
const clocks=new WeakMap<TestRendererSetup,ManualClock>()
async function press(setup:TestRendererSetup,key:string):Promise<string> {setup.mockInput.pressKey(named[key]??key);if(key==="escape")clocks.get(setup)!.advance(30);await setup.renderOnce();return setup.captureCharFrame()}
async function withApp(state:ConnectionState,width:number,height:number,run:(setup:TestRendererSetup,s:ReturnType<typeof source>,reasons:QuitReason[])=>Promise<void>,ctrlCWindowMs=400):Promise<void> {
 const s=source(state),reasons:QuitReason[]=[];const shutdown=createTuiShutdown(s,()=>{},()=>{})
 const clock=new ManualClock()
 const setup=await testRender(()=><App source={s} ctrlCWindowMs={ctrlCWindowMs} onQuit={r=>{reasons.push(r);shutdown(r)}}/>,{width,height,exitOnCtrlC:false,clock})
 clocks.set(setup,clock)
 try {await setup.renderOnce();await run(setup,s,reasons)} finally {setup.renderer.stop();await setup.renderer.idle();setup.renderer.destroy()}
}
function bounds(frame:string,width:number):void {expect(frame).not.toMatch(/[\u001b\u0001\u0007\u0085]/u);for(const line of frame.split("\n"))expect(displayWidth(line)).toBeLessThanOrEqual(width)}
async function scroll(setup:TestRendererSetup):Promise<string> {let frames="",previous="";for(let i=0;i<400;i++){const frame=await press(setup,"down");frames+=frame;if(frame===previous)break;previous=frame};return frames}

describe("final loaded configuration, selection and retained rows",()=>{
 for(const width of [80,120])test(`per-request cached/prompt observations survive projection and real scrolling at ${width}x24`,async()=>{
  const s=rich()
  const usages:Snapshot["recent_requests"][number]["usage"][]=[
   {cached_tokens:0,prompt_tokens:100,output_tokens:0,state:"complete"},
   {cached_tokens:17,prompt_tokens:123,output_tokens:4,state:"complete"},
   {cached_tokens:null,prompt_tokens:null,output_tokens:null,state:"missing"},
   {cached_tokens:null,prompt_tokens:50,output_tokens:null,state:"partial"},
  ]
  s.recent_requests=usages.map((usage,i)=>({...requestFixture(i+1),request_id:String(i+1).repeat(32),usage}))
  const state=applySnapshot(emptyState(),decodeSnapshot(s))
  const lines=projectOverview({state,width})
  const wants=["cached 0 / prompt 100 / output 0","cached 17 / prompt 123 / output 4","cached ? / prompt ? / output ?","cached ? / prompt 50 / output ?"]
  await withApp(state,width,24,async setup=>{
   const frames=await scroll(setup);bounds(frames,width)
   for(let i=0;i<wants.length;i++)expect(frames.split("\n").some(line=>line.includes(String(i+1).repeat(12))&&line.includes(wants[i]))).toBe(true)
   expect(frames).toContain("50.0%");expect(frames).toContain("provider a");expect(frames).toContain("new_turn");expect(frames).toContain("ttft 10ms")
  })
  for(let i=0;i<wants.length;i++)expect(lines.find(line=>line.includes(String(i+1).repeat(12)))??"").toContain(wants[i])
 })
 test("projections preserve current/default/generation/reset/finishing and actual unknown usage",()=>{
  const state=applySnapshot(emptyState(),rich());const text=projectOverview({state,width:120}).join("\n")
  for(const value of ["current b","default a","9223372036854775807","removed","finishing","50.0%","unknown 1","Ready: yes","degraded","provider b","continuation","turn_continuation"])expect(text).toContain(value)
  expect(text).toContain("historic: requests 1, errors 0, cache N/A");expect(text).not.toMatch(/USD|quota|fee|bill|\$/)
  expect(projectProviders(state,120).join("\n")).toContain("model model-b")
  expect(projectModels(state,120).join("\n")).toContain("advertised minimum context 8192 / output 4096")
  expect(projectModels(state,120).join("\n")).toContain("upstream model model-b")
  const sessions=projectSessions({state,width:120,query:"a",selected:0,height:24});expect(sessions.total).toBe(10000);expect(sessions.undisplayed).toBe(9900);expect(sessions.lines.join("\n")).not.toMatch(/TTL|IDLE|USD|cost/)
 })
 for(const [width,height] of [[60,16],[80,24],[120,40]])test(`five real native pages are bounded and scroll fully at ${width}x${height}`,async()=>{
  const state=applySnapshot(emptyState(),rich())
  await withApp(state,width,height,async setup=>{
   for(const [key,title] of [["1","Overview"],["2","Sessions"],["3","Settings"],["4","Providers"],["5","Models"]]){const frame=await press(setup,key);expect(frame).toContain(title);expect(frame.split("\n")[0]).toContain("degraded");bounds(frame,width);const frames=await scroll(setup);bounds(frames,width);expect(frames).not.toContain("Core stopped")}
  })
 })
 test("50 recent requests and long selections remain vertically reachable with fixed warnings",async()=>{
  const s=rich();s.recent_requests[49].error_code="last_request";s.selections[0].generation="9223372036854775807"
  await withApp(applySnapshot(emptyState(),s),60,16,async setup=>{const frames=await scroll(setup);expect(frames).toContain("last_request");expect(frames).toContain("finishing");expect(frames).toContain("degraded");expect(frames).toContain("admission:yes")})
 })
 test("empty and wholly unavailable durable views keep real loaded configuration and ready status",async()=>{
  for(const unavailable of [false,true]){const s=hotSnapshotFixture();if(unavailable){s.data_state="unavailable";s.counts={sessions_total:null,requests_retained_total:null};s.usage_today_utc=null};const state=applySnapshot(emptyState(),decodeSnapshot(s));await withApp(state,80,24,async setup=>{expect(setup.captureCharFrame()).toContain("current a");const frames=await scroll(setup);if(unavailable)expect(frames).toContain("N/A");expect(frames).not.toContain("$0.00")});expect(projectProviders(state,80).join("\n")).toContain("A")}
 })
 test("all-error retained requests display stable error codes, not raw error objects",()=>{const s=rich();for(const r of s.recent_requests){r.status="failed";r.error_code="upstream_error";r.usage={prompt_tokens:null,cached_tokens:null,output_tokens:null,state:"missing"}};const text=projectOverview({state:applySnapshot(emptyState(),s),width:120}).join("\n");expect(text).toContain("upstream_error");expect(text).toContain("N/A")})
 test("historical session endpoint/provider are never inferred from current selection",()=>{const s=rich();s.sessions=[{...sessionFixture(),endpoint:"gone-endpoint",provider:"gone-provider"}];const text=projectSessions({state:applySnapshot(emptyState(),s),width:120,query:"gone",selected:0,height:24}).lines.join("\n");expect(text).toContain("gone-endpoint");expect(text).toContain("gone-provider")})
 test("Settings are type-only credential metadata, loaded file and restart advice",()=>{const s=rich();const text=projectSettings(applySnapshot(emptyState(),s),120).join("\n");for(const v of ["/example/config.toml","127.0.0.1:8787","127.0.0.1:8788","opencode","edit config then restart"])expect(text).toContain(v);expect(text).not.toMatch(/Bearer|sk-|auth.json|TTL|price|API_KEY|verified live/)})
})
describe("keyboard, viewport, connection and teardown safety",()=>{
 test("Tab/Shift-Tab cycle all five pages; Sessions search digits/q do not quit",async()=>{
  await withApp(applySnapshot(emptyState(),rich()),80,24,async(setup,s,reasons)=>{
   for(const title of ["Sessions","Sessions","Settings","Providers","Models","Overview"]){expect(await press(setup,"tab")).toContain(title)}
   expect(await press(setup,"shift+tab")).toContain("Models");await press(setup,"2");await press(setup,"/");const search=await press(setup,"q");expect(search).toContain("q");await press(setup,"1");expect(reasons).toEqual([]);await press(setup,"escape");await press(setup,"r");expect(s.refreshes).toBe(1);await press(setup,"q");expect(reasons).toEqual(["quit"]);expect(s.disconnects).toBe(1)
  })
 })
 test("quit only disconnects, teardown is idempotent, Ctrl+C first arms and second exits TUI",async()=>{
  await withApp(applySnapshot(emptyState(),rich()),80,24,async(setup,s,reasons)=>{setup.mockInput.pressKey("c",{ctrl:true});await setup.renderOnce();expect(setup.captureCharFrame()).toContain("Ctrl+C again");expect(s.disconnects).toBe(0);setup.mockInput.pressKey("c",{ctrl:true});await setup.renderOnce();expect(reasons).toEqual(["ctrl_c_forced"]);expect(s.disconnects).toBe(1)})
  const s=source(emptyState());let destroys=0;const exits:number[]=[];const shutdown=createTuiShutdown(s,()=>{destroys++},code=>exits.push(code));await shutdown("ctrl_c_forced");await shutdown("quit");expect(destroys).toBe(1);expect(s.disconnects).toBe(1);expect(exits).toEqual([130])
 })
 test("Ctrl+C confirmation expires without quitting Core",async()=>{await withApp(applySnapshot(emptyState(),rich()),80,24,async(setup,s,reasons)=>{setup.mockInput.pressKey("c",{ctrl:true});await setup.renderOnce();expect(setup.captureCharFrame()).toContain("Ctrl+C again");await new Promise(r=>setTimeout(r,80));await setup.renderOnce();expect(setup.captureCharFrame()).not.toContain("Ctrl+C again");expect(reasons).toEqual([]);expect(s.disconnects).toBe(0);await press(setup,"q");expect(reasons).toEqual(["quit"])},30)})
 test("connection phase text retains stale time without claiming Core stopped",async()=>{
  for(const phase of ["connecting","connected","reconnecting","disconnected","authentication_required","incompatible"] as const){const state={...applySnapshot(emptyState(),rich()),phase,stale:true};const view=projectConnection(state);expect(view.detail).toContain("snapshot");await withApp(state,80,24,async setup=>{expect(setup.captureCharFrame()).toContain(view.label);expect(setup.captureCharFrame()).not.toContain("Core stopped")})}
  const state={...emptyState(),startHint:"router serve"};expect(projectConnection(state).detail).toContain("router serve")
 })
 test("windowLines clamps both ends and Sessions loaded search/viewport stay honest",()=>{
  const lines=Array.from({length:30},(_,i)=>String(i));expect(windowLines(lines,5,-100).visible).toEqual(lines.slice(0,5));expect(windowLines(lines,5,100).visible).toEqual(lines.slice(-5));const state=applySnapshot(emptyState(),rich());const end=projectSessions({state,width:80,query:"",selected:10000,height:16});expect(end.loaded).toBe(100);expect(end.undisplayed).toBe(9900);expect(end.lines.join("\n")).toContain("Detail:");expect(projectSessions({state,width:80,query:"no-match",selected:0,height:16}).lines.join("\n")).toContain("No loaded session matches")
 })
 test("resize below 80x24 still has a bounded usable body",async()=>{await withApp(applySnapshot(emptyState(),rich()),80,24,async setup=>{setup.renderer.resize(60,16);await setup.renderOnce();const frame=await press(setup,"2");expect(frame).toContain("Sessions");bounds(frame,60)})})
})
describe("terminal and output privacy",()=>{
 test("ANSI/OSC/C0/C1 and invisible joiners stripped; visible Unicode and width-aware clipping retained",()=>{expect(sanitize("\u001b]0;private\u0007A\u0001\u0085界👩‍💻")).not.toMatch(/[\u001b\u0001\u0007\u0085]/u);expect(sanitize("界👩‍💻")).toBe("界👩💻");expect(displayWidth(clip("界".repeat(100),60))).toBeLessThanOrEqual(60)})
 test("hostile long Unicode/provider text cannot escape its own columns or frame",async()=>{const s=rich();s.sessions[0].provider="\u001b[31m"+"界".repeat(100);const state=applySnapshot(emptyState(),s);for(const width of [80,120]){const text=projectSessions({state,width,query:"",selected:0,height:16}).lines.join("\n");expect(text).not.toContain("\u001b");await withApp(state,width,24,async setup=>{const frame=await press(setup,"2");expect(frame).toContain("ACTIVITY");bounds(frame,width)})}})
 test("unknown key/message/tool/raw-session/upstream/ref sentinels never reach DTO projections or any native page",async()=>{
  const sentinels=["sk-KEY_SENTINEL","PROMPT_SENTINEL","TOOL_ARGUMENT_SENTINEL","RAW_SESSION_SENTINEL","UPSTREAM_ERROR_SENTINEL","PRIVATE_ENV_SENTINEL","/private/auth.json"]
  const s=rich();const raw={...s,credential:sentinels[0],prompt:sentinels[1],tool_arguments:sentinels[2],raw_session:sentinels[3],upstream_error:sentinels[4],providers:s.providers.map(p=>({...p,env_name:sentinels[5],auth_file:sentinels[6]}))}
  for(const v of sentinels)expect(JSON.stringify(raw)).toContain(v)
  const state=applySnapshot(emptyState(),decodeSnapshot(raw));const text=[...projectOverview({state,width:120}),...projectProviders(state,120),...projectModels(state,120),...projectSettings(state,120),...projectSessions({state,width:120,query:"",selected:0,height:24}).lines].join("\n")
  for(const v of sentinels)expect(JSON.stringify(state)+text).not.toContain(v)
  for(const current of [state,{...state,stale:true,phase:"reconnecting" as const}])await withApp(current,100,30,async setup=>{for(const key of ["1","2","3","4","5"]){const frame=await press(setup,key);for(const v of sentinels)expect(frame).not.toContain(v);expect(frame).not.toMatch(/Bearer|api_key|authorization|sk-/)}})
 })
})
describe("selftest lifecycle",()=>{
 test("synthetic source is final same-build deep-frozen, not live control proof",()=>{const state=syntheticSource().state(),s=state.snapshot!;expect(decodeSnapshot(s,CORE_BUILD)).toEqual(s);expect(s.core_build).toEqual(CORE_BUILD);expect(s.sequence).toBe("0");expect(s.providers[0].name).toContain("Synthetic");for(const v of [s,s.providers,s.providers[0].models,s.endpoints,s.selections,s.selections[0].finishing_sessions,s.usage_today_utc!.providers])expect(Object.isFrozen(v)).toBe(true)})
 function deps(mount:()=>Promise<void>){const phases:string[]=[];let destroys=0;const value={captureCursor:async()=>()=>{},createRenderer:async(onDestroy:()=>void)=>({destroy:()=>{destroys++;onDestroy()}}),mount,wait:async()=>{},exitMs:0,emit:(p:string)=>{phases.push(p)}};return{value,phases,destroys:()=>destroys}}
 test("destroys exactly once on success",async()=>{const h=deps(async()=>{});await runSelftest(h.value);expect(h.destroys()).toBe(1);expect(h.phases).toEqual(["native-resolved","rendered"])})
 test("destroys exactly once when mount or report fails",async()=>{const mount=deps(async()=>{throw new Error("mount boom")});await expect(runSelftest(mount.value)).rejects.toThrow("mount boom");expect(mount.destroys()).toBe(1);expect(mount.phases).toEqual(["native-resolved"]);const emit=deps(async()=>{});emit.value.emit=p=>{emit.phases.push(p);if(p==="rendered")throw new Error("emit boom")};await expect(runSelftest(emit.value)).rejects.toThrow("emit boom");expect(emit.destroys()).toBe(1);expect(emit.phases).toEqual(["native-resolved","rendered"])})
})
describe("dependency boundary",()=>{
 interface SourceFile{path:string;text:string}
 function resolveRelative(from:string,spec:string,files:Map<string,SourceFile>):string|null{for(const suffix of ["",".ts",".tsx",".d.ts","/index.ts","/index.tsx"]){const resolved=path.normalize(path.join(path.dirname(from),spec+suffix));if(files.has(resolved))return resolved};return null}
 function scanSourceGraph(files:SourceFile[],root:string,allowed:Set<string>):{errors:string[];visited:string[]}{
  const byPath=new Map(files.map(f=>[path.normalize(f.path),f])),errors:string[]=[],visited=new Set<string>(),queue=[...byPath.keys()]
  const patterns=[/\bfrom\s*["']([^"']+)["']/g,/\bimport\s*["']([^"']+)["']/g,/\bimport\s*\(\s*["']([^"']+)["']/g,/\brequire\s*\(\s*["']([^"']+)["']/g]
   while(queue.length){const current=queue.shift()!;if(visited.has(current))continue;visited.add(current);const file=byPath.get(current);if(!file){errors.push("missing "+current);continue};for(const write of file.text.matchAll(/method:\s*["'](POST|PUT|PATCH|DELETE)["']/g)){if(write[1]!=="POST"||current!==path.join(root,"api/client.ts"))errors.push(current+": POST/write")};const specs=new Set<string>();for(const p of patterns)for(const m of file.text.matchAll(p))specs.add(m[1]);for(const spec of specs){if(spec.startsWith(".")){const resolved=resolveRelative(current,spec,byPath);if(!resolved){errors.push(current+": unresolved "+spec);continue};if(!resolved.startsWith(root+path.sep)){errors.push(current+": escapes "+spec);continue};queue.push(resolved);continue};if(/sqlite|modernc|auth|credential|oauth|keyring|home|dotenv/i.test(spec))errors.push(current+": forbidden "+spec);const ffi=spec==="bun:ffi"&&current===path.join(root,"platform/windows-cursor.ts");if(!allowed.has(spec)&&!ffi)errors.push(current+": unapproved "+spec)}}return{errors,visited:[...visited]}
 }
 const allowed=()=>new Set(["@opentui/core","@opentui/solid","solid-js"])
  test("real source graph remains closed, client-only POST and free of forbidden dependencies",async()=>{const root=path.resolve("apps/tui/src"),files:SourceFile[]=[];for await(const relative of new Bun.Glob("apps/tui/src/**/*.{ts,tsx}").scan({cwd:process.cwd()})){if(relative.includes(".test."))continue;files.push({path:path.resolve(relative),text:await Bun.file(relative).text()})};const result=scanSourceGraph(files,root,allowed());expect(files.length).toBeGreaterThan(0);expect(result.errors).toEqual([]);for(const f of ["app.tsx","screens/overview.tsx","api/client.ts"])expect(result.visited).toContain(path.join(root,f))})
 test("scanner still catches side-effect/dynamic/require/escaping imports and writes",()=>{const root=path.resolve("apps/tui/src");const result=scanSourceGraph([{path:path.join(root,"a.ts"),text:'import "bun:sqlite"'},{path:path.join(root,"b.ts"),text:'require("@opencode/auth")'},{path:path.join(root,"c.ts"),text:'import("../outside/mod")'},{path:path.join(root,"d.ts"),text:'export {x} from "./missing"'},{path:path.join(root,"e.ts"),text:'fetch("/api",{method:"POST"})'}],root,allowed());for(const v of ["bun:sqlite","@opencode/auth","mod","missing","POST"])expect(result.errors.some(e=>e.includes(v))).toBe(true)})
 test("FFI allowed only in exact Windows cursor module",()=>{const root=path.resolve("apps/tui/src");const result=scanSourceGraph([{path:path.join(root,"platform/windows-cursor.ts"),text:'import("bun:ffi")'},{path:path.join(root,"app.tsx"),text:'import("bun:ffi")'},{path:path.join(root,"platform/other.ts"),text:'import {dlopen} from "bun:ffi"'}],root,allowed());expect(result.errors).toHaveLength(2);expect(result.errors.every(e=>!e.includes("windows-cursor.ts"))).toBe(true)})
})
