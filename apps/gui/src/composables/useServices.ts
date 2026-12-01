import { computed, onMounted, onUnmounted, ref, shallowRef, watch, type Ref } from "vue";
import {combineConnectionEvidence,decodeConfigEvidence,readClientActivity,type ActivityReport,type ConfigEvidence,type EvidenceBaseline} from "../control/client-activity-client";
import {HttpError,type FetchLike} from "../control/api/client";
import {CONTROL_URL} from "../transport/tauri-fetch";
import { invoke } from "@tauri-apps/api/core";
import type { Snapshot } from "../control/api/schema";
import { credentialSummary, effectiveRouteTarget, localClock, sanitize } from "../control/display";
import type { SettingsInvoke } from "../transport/settings";
import type { OpenCodeVersion } from "../transport/core-tools";
import { decodeOpenCodeTarget, isOpenCodeConfigPath, type OpenCodeTarget } from "../transport/opencode-config";
import { safeCode } from "../transport/safe-code";
export type { OpenCodeTarget } from "../transport/opencode-config";
interface OpenCodePreview { id:number; path:string; lines:string[] }
export interface OpenCodeCheck { target?:OpenCodeTarget; state:"good"|"caution"|"error"|"absent"; reason:string; details:string[]; shadow:boolean; evidence?:ConfigEvidence|null }
export interface Light { label:string; color:"green"|"yellow"|"red"|"gray"; mark:string; reason:string }
export function serviceLights(s:Snapshot|null,connected:boolean,coreLabel:string,checked:boolean,opencode:OpenCodeCheck|null,managing=false):Light[] {
 if(connected&&s?.core?.state==='draining')coreLabel=coreLabel.replace('运行中','正在停止');
 const core:Light={label:"Core",color:!checked?"gray":managing||/启动中|停止中|正在停止/.test(coreLabel)?"yellow":!connected?"red":s?.core?.test||s?.core?.state==="draining"?"yellow":"green",mark:"",reason:sanitize(`${connected&&s?.core?.test?"测试 Core · ":""}${coreLabel}`)};
 const provider:Light={label:"提供商",color:"gray",mark:"",reason:"Core 没连上"};
 if(connected&&s){
  const routes=s.endpoints.map(e=>{
   const selection=s.selections.find(v=>v.endpoint===e.id);
   const target=selection?effectiveRouteTarget(selection):null,state=target?s.providers.find(p=>p.id===target)?.credential_state:undefined;
   const secondary=e.upstreams.some(u=>u.provider!==target&&s.providers.find(p=>p.id===u.provider)?.credential_state==="unavailable");
   return {id:e.id,secondary,missing:!target||!e.upstreams.length,unreadable:target!==null&&state==="unavailable",unchecked:target===null||state!=="locally_available"};
  });
  const bad=routes.find(r=>r.missing||r.unreadable);
  const unchecked=routes.some(r=>r.unchecked);
  const secondary=routes.some(r=>r.secondary);
  provider.color=bad?"red":unchecked||secondary?"yellow":"green";
  provider.reason=credentialSummary(bad?.missing?bad.id:undefined,bad?.unreadable?bad.id:undefined,unchecked,secondary);
 }
 const oc:Light={label:"OpenCode",color:!opencode||opencode.state==="absent"?"gray":opencode.state==="good"?"green":opencode.state==="error"?"red":"yellow",mark:"",reason:opencode?sanitize(opencode.reason):"还没检查 OpenCode 接入"};
 return [core,provider,oc].map(l=>({...l,mark:{green:"✓",yellow:"!",red:"×",gray:"—"}[l.color]}));
}
export function useServices(snapshot:Ref<Snapshot|null>,connected:Ref<boolean>,visible:Ref<boolean>,call:SettingsInvoke=invoke,fetch?:FetchLike){
 const version=ref<OpenCodeVersion>("1"),providerPath=computed(()=>version.value==="2"?"providers.sluice":"provider.sluice");
 const check=shallowRef<OpenCodeCheck|null>(null),health=ref("还没检查"),healthTime=ref(""),logs=ref(""),message=ref(""),busy=ref(false);
 const activity=shallowRef<ActivityReport|null>(null),activityError=ref(""),baseline=shallowRef<EvidenceBaseline|null>(null);
 const evidence=computed(()=>combineConnectionEvidence(check.value,activity.value,baseline.value));
 let activityAbort:AbortController|undefined,activityTicket=0,activityTask:Promise<void>|undefined;
 const activityTarget=()=>JSON.stringify([connected.value,snapshot.value?.server_epoch,version.value]);
 function cancelActivity(){activityTicket++;activityAbort?.abort();activityTask=undefined;}
 async function activityCheck(){
  if(!fetch||!active||!visible.value||document.hidden||!connected.value||!snapshot.value)return;
  if(activityTask)return activityTask;
  const ticket=++activityTicket,target=activityTarget(),epoch=snapshot.value.server_epoch,c=new AbortController();activityAbort=c;
  activityTask=(async()=>{try{const report=await readClientActivity({fetch,signal:c.signal,baseUrl:CONTROL_URL,token:"rust-owned"});if(active&&!c.signal.aborted&&ticket===activityTicket&&target===activityTarget()){if(report.server_epoch!==epoch)throw new Error("activity_epoch");activity.value=report;activityError.value=""}}catch(error){if(active&&!c.signal.aborted&&ticket===activityTicket&&target===activityTarget()){activity.value=null;activityError.value=error instanceof HttpError&&error.status===404?"此 Core 不支持流量观察，请升级":"无法查询本次 Core 的流量观察"}}finally{if(ticket===activityTicket)activityTask=undefined}})();return activityTask;
 }
 const target=shallowRef<OpenCodeTarget|null>(null),targetPath=computed(()=>target.value?.path??"默认全局 opencode.json");
 const targetIsCurrent=(generation:string)=>target.value?.generation===generation;
 const rememberedTarget=shallowRef<OpenCodeTarget|null>(null);
 const editorTarget=computed(()=>target.value?.chosen?target.value:rememberedTarget.value);
 const editorTargetPath=computed(()=>editorTarget.value?.path??"默认全局 opencode.json");
 const targetGeneration=computed(()=>editorTarget.value?.generation??null),targetChosen=computed(()=>editorTarget.value?.chosen===true);
 const writePending=ref(false),targetSelectBlocked=computed(()=>busy.value||writePending.value);
 async function restoreEditorTarget(){
  if(editorTarget.value)return;
  const restored=decodeOpenCodeTarget(await call("opencode_target",{action:"remembered"}));
  if(active&&restored)rememberedTarget.value=restored;
 }
 let targetGuard:(()=>Promise<boolean>)|undefined;
 const preview=shallowRef<OpenCodePreview|null>(null);
 function adoptTarget(next:OpenCodeTarget):"adopted"|"current"|"rejected"{
  if(target.value){
   const current=target.value,currentGeneration=BigInt(current.generation),nextGeneration=BigInt(next.generation);
   if(nextGeneration<currentGeneration)return "rejected";
   if(nextGeneration===currentGeneration)return next.path===current.path&&next.is_default===current.is_default?"current":"rejected";
  }
  // An in-flight prepare is rechecked against its captured target/generation on
  // completion, so it reports instead of installing a preview for the old target.
  preview.value=null;target.value=next;return "adopted";
 }
  let active=true,lastCheck=-Infinity,checkTicket=0,healthTicket=0,logsTicket=0,healthBusy=false,previewTicket=0,preparing=false,targetTicket=0,timer:ReturnType<typeof setInterval>|undefined,deferred:ReturnType<typeof setTimeout>|undefined;
 const healthTarget=()=>JSON.stringify([connected.value,snapshot.value?.server_epoch,snapshot.value?.core?.pid,snapshot.value?.core?.started_at,snapshot.value?.settings.data_addr,snapshot.value?.settings.control_addr]);
 async function inspect(force=false,resetBaseline=false){
  if(!active||(!force&&(!visible.value||document.hidden)))return;
  void activityCheck();
  if(!force&&Date.now()-lastCheck<30000){if(!deferred)deferred=setTimeout(()=>{deferred=undefined;void inspect();},30000-(Date.now()-lastCheck));return;}
   const s=connected.value?snapshot.value:null;
  lastCheck=Date.now();const ticket=++checkTicket,identity=activityTarget();
   try {const result=await call("opencode_check",{dataAddr:s?.settings.data_addr??null,routes:s?.endpoints.map(e=>e.id)??[],...(version.value==="2"?{version:"2"}:{})}) as OpenCodeCheck;const decodedTarget=result?.target===undefined?null:decodeOpenCodeTarget(result.target);if(!result||!["good","caution","error","absent"].includes(result.state)||typeof result.reason!=="string"||!Array.isArray(result.details)||result.details.some(d=>typeof d!=="string")||typeof result.shadow!=="boolean"||(result.target!==undefined&&!decodedTarget))throw new Error();if(active&&ticket===checkTicket&&identity===activityTarget()){
 const clean:OpenCodeCheck={state:result.state,reason:result.reason,details:[...result.details],shadow:result.shadow,evidence:decodeConfigEvidence(result.evidence),...(decodedTarget?{target:decodedTarget}:{})};
 if(decodedTarget&&adoptTarget(decodedTarget)==="rejected")return;
 check.value=clean;const e=clean.evidence;if(e&&(e.configuration_matches??(clean.state==="good"))&&snapshot.value&&connected.value&&(!baseline.value||resetBaseline)){baseline.value={epoch:snapshot.value.server_epoch,...e}}
 }}
  catch{if(active&&ticket===checkTicket)check.value={state:"error",reason:"读不懂这个文件",details:[],shadow:false};}
 }
 async function healthCheck(){
  const s=snapshot.value;if(!active||!visible.value||document.hidden||!connected.value||!s||healthBusy)return;
   healthBusy=true;const ticket=++healthTicket,target=healthTarget();const current=()=>active&&ticket===healthTicket&&target===healthTarget();
   try{const result=await call("service_health");if(current()){health.value=typeof result==="string"?sanitize(result):"连不上";healthTime.value=localClock(new Date().toISOString());}}
   catch{if(current()){health.value="连不上";healthTime.value=localClock(new Date().toISOString());}}
   finally{if(ticket===healthTicket)healthBusy=false;}
 }
  async function loadLogs(){
   if(!active||!connected.value)return;
   const ticket=++logsTicket,target=healthTarget(),current=()=>active&&ticket===logsTicket&&target===healthTarget();
   try{const result=await call("service_logs") as {available:boolean;lines:string[]};if(current())logs.value=result.available?result.lines.map(sanitize).join("\n"):"日志不可用";}
   catch{if(current())logs.value="日志不可用";}
  }
 function invalidatePreview(){previewTicket++;preview.value=null;if(preparing){preparing=false;busy.value=false;}}
 async function prepare(){
  if(busy.value||writePending.value)return;
  if(target.value?.chosen===false){message.value="请先选择本次会话的接入配置文件";return;}
  busy.value=true;preparing=true;const ticket=++previewTicket,selected=target.value;message.value="";
  try{
   const result=await (version.value==="2"?call("opencode_preview",{version:"2"}):call("opencode_preview"));
   if(!result||typeof result!=="object")throw new Error();
   const p=result as OpenCodePreview;
   const currentTarget=target.value;
   if(!Number.isSafeInteger(p.id)||p.id<=0||!isOpenCodeConfigPath(p.path)||!Array.isArray(p.lines)||p.lines.some(line=>typeof line!=="string")||(currentTarget!==null&&currentTarget.path!==p.path)||(selected!==null&&(selected.path!==p.path||!targetIsCurrent(selected.generation))))throw new Error();
   if(active&&ticket===previewTicket)preview.value=p;
  }catch(error){if(active&&ticket===previewTicket){const code=safeCode(error);message.value=code==="opencode_selection_required"?"请先选择本次会话的接入配置文件":code==="opencode_target_missing"?"文件不在了；请更换文件":code==="opencode_conflict"?"配置冲突：文件里的 provider 或模型声明与预览不一致；未写入、未覆盖，请重新检查后再预览":`无法安全写入：${code}；未写入，请重新检查目标与文件后再预览`;}}
  finally{if(active&&ticket===previewTicket){preparing=false;busy.value=false;}}
 }
 async function commit(){if(!preview.value||busy.value||writePending.value)return;busy.value=true;const id=preview.value.id;try{await call("opencode_write",{id});if(active){preview.value=null;await inspect(true,true);message.value=target.value?.is_default===false?(version.value==="2"?"已写入所选 JSON/JSONC 文件；OpenCode 通常会自动重载，保存不等于已加载":"已写入所选 JSON/JSONC 文件；请确认 OpenCode 会加载此文件，并重启 OpenCode"):(version.value==="2"?"已写入；OpenCode 通常会自动重载，保存不等于已加载":"已写入；重启 OpenCode 后生效");}}catch{if(active){preview.value=null;message.value="未能确认写入完成，请重新检查配置和备份后再试";}}finally{if(active)busy.value=false;}}
 async function chooseTarget(reset=false,mode:"open"|"choose"="open"){
  if(busy.value||writePending.value)return;
  busy.value=true;
  let approved=true;
  if(targetGuard){try{approved=await targetGuard();}catch{approved=false;}}
  if(!approved){busy.value=false;return;}
  message.value="";const ticket=++targetTicket;
  try{
   const result=await call("opencode_target",{action:reset?"default":mode});
   if(!active||ticket!==targetTicket||result===null)return;
   const next=decodeOpenCodeTarget(result);
   if(!next?.chosen)throw new Error();
   const adoption=adoptTarget(next);
   if(adoption==="rejected")throw new Error();
   if(adoption==="adopted"){checkTicket++;check.value=null;await inspect(true);}
  }catch{if(active&&ticket===targetTicket)message.value="无法选择 JSON 或 JSONC 文件，请重试";}
  finally{if(active&&ticket===targetTicket)busy.value=false;}
 }
 function setTargetGuard(guard:(()=>Promise<boolean>)|undefined){targetGuard=guard;}
 function setWritePending(value:boolean){writePending.value=value;}
 function visibility(){if(document.hidden){cancelActivity();checkTicket++;clearTimeout(deferred);deferred=undefined;}else if(visible.value){void inspect();void healthCheck();void activityCheck();}}
 watch(version,()=>{cancelActivity();activity.value=null;activityError.value="";baseline.value=null;invalidatePreview();checkTicket++;check.value=null;message.value="";void inspect(true);},{flush:"sync"});
  watch(()=>JSON.stringify([connected.value,snapshot.value?.server_epoch,snapshot.value?.core?.pid,snapshot.value?.core?.started_at,snapshot.value?.settings.data_addr,snapshot.value?.settings.config_path,snapshot.value?.endpoints.map(e=>e.id)]),()=>{checkTicket++;check.value=null;void inspect();});
  watch(visible,v=>{if(v){void inspect(true);void healthCheck();void activityCheck();}else{cancelActivity();checkTicket++;clearTimeout(deferred);deferred=undefined;}});
  watch(healthTarget,()=>{healthTicket++;healthBusy=false;health.value="还没检查";healthTime.value="";}, {flush:"sync"});
  watch(healthTarget,()=>{logsTicket++;logs.value="";}, {flush:"sync"});
 watch(activityTarget,()=>{cancelActivity();activity.value=null;activityError.value="";baseline.value=null;},{flush:"sync"});
 watch(()=>target.value?.generation,()=>{baseline.value=null;},{flush:"sync"});
 onMounted(()=>{void inspect(true);document.addEventListener("visibilitychange",visibility);timer=setInterval(()=>{void healthCheck();void inspect();void activityCheck();},30000);});
  onUnmounted(()=>{active=false;cancelActivity();checkTicket++;logsTicket++;targetTicket++;clearInterval(timer);clearTimeout(deferred);document.removeEventListener("visibilitychange",visibility);});
 return {activity,activityError,evidence,activityCheck,connected,version,providerPath,target,targetPath,editorTarget,editorTargetPath,restoreEditorTarget,targetGeneration,targetIsCurrent,targetChosen,targetSelectBlocked,writePending,setTargetGuard,setWritePending,chooseTarget,check,health,healthTime,logs,message,busy,preview,inspect,loadLogs,prepare,commit,invalidatePreview,cancel:()=>{if(!busy.value)invalidatePreview();}};
}
