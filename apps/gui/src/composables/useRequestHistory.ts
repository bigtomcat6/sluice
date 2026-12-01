import { onMounted, onUnmounted, ref, shallowRef, watch, type Ref } from 'vue';
import { AuthError, HttpError, type FetchLike } from '../control/api/client';
import { queryHistory, readHistoryDetail, type HistoryQuery, type HistoryDetail } from '../control/history-client';
import type { RoutingRequest, Snapshot } from '../control/api/schema';
import { CONTROL_URL } from '../transport/tauri-fetch';
export interface RequestHistoryOptions {
 /** Added to every page query; the owning page does not expose this as a filter. */
 fixed?:HistoryQuery;
 /** Keep the last rows while disconnected; reads still require an active connection. */
 retainOnInactive?:boolean;
}
export function useRequestHistory(snapshot:Ref<Snapshot|null>,active:Ref<boolean>,fetch:FetchLike,options:RequestHistoryOptions={}){
 const fixed=options.fixed??{},filters=ref<HistoryQuery>({}),rows=shallowRef<RoutingRequest[]>([]),nextCursor=ref<string|null>(null),asOf=ref(''),error=ref(''),busy=ref(false),detail=shallowRef<HistoryDetail|null>(null),detailError=ref(''),unsupported=ref(false),authBlocked=ref(false);
 let alive=true,ticket=0,detailTicket=0,abort:AbortController|undefined,detailAbort:AbortController|undefined,timer:ReturnType<typeof setTimeout>|undefined,detailId:string|undefined;
 const identity=()=>active.value||options.retainOnInactive?snapshot.value?.server_epoch??'':'';
 const key=()=>JSON.stringify([fixed,filters.value]);
 const AUTH_MESSAGE='控制连接认证失败，请重新连接';
 const message=(e:unknown)=>e instanceof AuthError?AUTH_MESSAGE:e instanceof HttpError&&e.status===404?'当前 Core 不支持请求历史，请升级 Core':e instanceof HttpError&&e.status===409?'历史游标已失效，请刷新':'请求历史暂不可用';
 const stop=()=>{ticket++;detailTicket++;abort?.abort();detailAbort?.abort();clearTimeout(timer);busy.value=false};
 // A rejected credential is connection-wide: cancel both reads until a new
 // epoch or reconnect brings a fresh authentication context.
 const blockAuth=()=>{authBlocked.value=true;error.value=AUTH_MESSAGE;ticket++;detailTicket++;abort?.abort();detailAbort?.abort();clearTimeout(timer);busy.value=false};
 // Quiet refreshes preserve the rows and selected detail until results arrive.
 async function load(append=false,quiet=false){
  if(!alive||!identity()||!active.value||document.hidden||authBlocked.value)return;
  if(append&&(!nextCursor.value||rows.value.length>=500))return;
  abort?.abort();abort=new AbortController();const operation=++ticket,epoch=identity(),queryKey=key();busy.value=true;error.value='';
  if(!append&&!quiet){rows.value=[];nextCursor.value=null;asOf.value='';detail.value=null;detailId=undefined;detailTicket++;detailAbort?.abort()}
  try{
   const result=await queryHistory({baseUrl:CONTROL_URL,token:'rust-owned',fetch,signal:abort.signal},{...filters.value,...fixed,limit:Math.min(50,500-(append?rows.value.length:0)),...(append&&nextCursor.value?{cursor:nextCursor.value}:{})});
   if(!alive||!active.value||operation!==ticket||epoch!==identity()||queryKey!==key())return;
   if(result.server_epoch!==epoch){error.value='Core 已变化，请重新连接后刷新';return}
   const combined=append?[...rows.value,...result.items]:result.items;rows.value=[...new Map(combined.map(r=>[r.request_id,r])).values()];nextCursor.value=result.next_cursor;asOf.value=result.as_of;
  }catch(e){
   if(!alive||!active.value||operation!==ticket||epoch!==identity())return;
   if(e instanceof AuthError){blockAuth();return}
   error.value=message(e);if(e instanceof HttpError&&e.status===404)unsupported.value=true
  }finally{if(alive&&operation===ticket)busy.value=false}
 }
 async function openDetail(id:string){
  if(!alive||!identity()||!active.value||authBlocked.value)return;detailAbort?.abort();detailAbort=new AbortController();const operation=++detailTicket,epoch=identity();detailId=id;detail.value=null;detailError.value='';
  try{const value=await readHistoryDetail({baseUrl:CONTROL_URL,token:'rust-owned',fetch,signal:detailAbort.signal},id);if(alive&&active.value&&operation===detailTicket&&epoch===identity())detail.value=value}
  catch(e){
   if(!alive||!active.value||operation!==detailTicket||epoch!==identity())return;
   if(e instanceof AuthError){blockAuth();return}
   detailError.value=e instanceof HttpError&&e.status===404?'记录已被清理或不存在':'请求详情暂不可用'
  }
 }
 function closeDetail(){detailId=undefined;detailTicket++;detailAbort?.abort();detail.value=null;detailError.value=''}
 const visibility=()=>{if(document.hidden)stop();else if(detailId&&!detail.value&&!detailError.value&&!authBlocked.value)void openDetail(detailId)};
 watch(identity,()=>{stop();authBlocked.value=false;unsupported.value=false;rows.value=[];nextCursor.value=null;detail.value=null;detailId=undefined;detailError.value='';error.value='';asOf.value='';if(identity())void load()},{flush:'sync'});
 watch(filters,()=>{stop();rows.value=[];nextCursor.value=null;detail.value=null;detailId=undefined;detailError.value='';timer=setTimeout(()=>void load(),250)},{deep:true});
 // Reconnecting refreshes at once; retained rows stay until the new result.
 watch(active,on=>{if(!on){ticket++;detailTicket++;abort?.abort();detailAbort?.abort();clearTimeout(timer);busy.value=false}if(on){authBlocked.value=false;if(options.retainOnInactive)void load(false,true)}},{flush:'sync'});
 onMounted(()=>{document.addEventListener('visibilitychange',visibility);void load()});
 onUnmounted(()=>{alive=false;stop();document.removeEventListener('visibilitychange',visibility)});
 return {filters,rows,nextCursor,asOf,error,busy,detail,detailError,unsupported,authBlocked,refresh:()=>load(),refreshQuiet:()=>load(false,true),loadNext:()=>load(true),openDetail,closeDetail};
}
