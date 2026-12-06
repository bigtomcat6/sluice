import {computed,onUnmounted,ref,watch,type Ref} from 'vue';
import {HttpError,type FetchLike} from '../control/api/client';
import {listCatalog,refreshProviderCatalog,refreshPublicCatalog,type CatalogItem,type CatalogListSource,type CatalogPage,type CatalogReferenceProvider} from '../control/model-catalog-client';
import {CONTROL_URL} from '../transport/tauri-fetch';
const listFailure=(e:unknown)=>e instanceof HttpError&&e.status===404?'此 Core 不支持模型目录，请升级':e instanceof HttpError&&e.status===409?'配置或目录发生变化，请关闭草稿并重新获取':e instanceof HttpError&&e.status===429?'刷新过于频繁，请稍后明确重试':e instanceof HttpError&&(e.status===401||e.status===403)?'认证失败，请重新连接 Core':'获取失败，可继续手动添加；不会自动重试'+(e instanceof HttpError&&e.detail?'：'+e.detail:'');
const refreshFailure=(e:unknown)=>e instanceof HttpError&&(e.status===401||e.status===403)?`刷新服务商模型列表失败（${e.status}）：认证被拒绝；参考目录仍可查看` : e instanceof HttpError&&e.status===404?'此 Core 不支持模型目录，请升级':e instanceof HttpError&&e.status===409?'配置或目录发生变化，请关闭草稿并重新获取':e instanceof HttpError&&e.status===429?'刷新过于频繁，请稍后明确重试':'刷新服务商模型列表失败；可继续浏览参考目录或手动添加'+(e instanceof HttpError&&e.detail?'：'+e.detail:'');
export function useModelCatalog(provider:Ref<string>,identity:Ref<string>,fetch:FetchLike,reference?:Readonly<Ref<string|null>>,enabled:()=>boolean=()=>true){
 const items=ref<CatalogItem[]>([]),cursor=ref<string|null>(null),updatedAt=ref<string|null>(null),status=ref('not_loaded'),loadError=ref(''),refreshError=ref(''),busy=ref(false),error=computed(()=>refreshError.value||loadError.value);
 const listSource=ref<CatalogListSource|null>(null),referenceProvider=ref<string|null>(null),referenceUpdatedAt=ref<string|null>(null),referenceVersion=ref<string|null>(null),referenceProviders=ref<CatalogReferenceProvider[]>([]),scopeRevision=ref(0);
 let controller:AbortController|undefined,ticket=0,active=true,previousIdentity='',previousUpdated:string|null=null;
 const selected=()=>reference?.value?.trim()||null;
 const key=()=>identity.value+'/'+provider.value+'/'+(selected()??'');
 const identityKey=()=>identity.value+'/'+provider.value;
 const pageScope=(page:CatalogPage)=>[page.list_source??'',page.reference_provider??'',page.reference_version??''].join('|');
 const options=(signal:AbortSignal)=>({fetch,signal,baseUrl:CONTROL_URL,token:'rust-owned'});
 let scoped: string|null=null;
 function resetList(){items.value=[];cursor.value=null;updatedAt.value=null;status.value='not_loaded';loadError.value='';busy.value=false;listSource.value=null;referenceProvider.value=null;referenceUpdatedAt.value=null;referenceVersion.value=null;scoped=null}
 async function load(append=false,refresh?:'provider'|'public'){
  if(!enabled()||!provider.value||!identity.value)return;controller?.abort();const c=new AbortController(),serial=++ticket,target=key(),id=provider.value,choice=selected();controller=c;busy.value=true;
  const current=()=>active&&!c.signal.aborted&&serial===ticket&&target===key();
  try{
   if(refresh==='provider'){try{const receipt=await refreshProviderCatalog(options(c.signal),id);if(!current())return;refreshError.value='';updatedAt.value=receipt.updated_at}catch(e){if(!current())return;refreshError.value=refreshFailure(e)}}
   if(refresh==='public')await refreshPublicCatalog(options(c.signal));
   const page=await listCatalog(options(c.signal),id,append?cursor.value??undefined:undefined,choice);
   if(!current())return;
   if(!identity.value.endsWith('/'+page.config_revision))throw new HttpError(409);
   const nextScope=pageScope(page),scopeChanged=scoped!==null&&scoped!==nextScope;
   const merged=append&&!scopeChanged?[...items.value,...page.items]:page.items;
   items.value=[...new Map(merged.map(i=>[i.upstream_id,i])).values()].slice(0,2000);cursor.value=page.next_cursor;status.value=page.status;updatedAt.value=page.updated_at;
   listSource.value=page.list_source;referenceProvider.value=page.reference_provider;referenceUpdatedAt.value=page.reference_updated_at;referenceVersion.value=page.reference_version;referenceProviders.value=page.reference_providers;
   if(scopeChanged)scopeRevision.value++;scoped=nextScope;loadError.value='';
  }catch(e){if(active&&!c.signal.aborted&&serial===ticket&&target===key()){if(e instanceof HttpError&&e.status===409){items.value=[];cursor.value=null;updatedAt.value=null;status.value='not_loaded';listSource.value=null;referenceProvider.value=null;referenceUpdatedAt.value=null;referenceVersion.value=null;scoped=null;scopeRevision.value++};loadError.value=listFailure(e)}}
  finally{if(serial===ticket)busy.value=false}
 }
 watch(key,()=>{controller?.abort();ticket++;const identityChanged=identityKey()!==previousIdentity;previousIdentity=identityKey();previousUpdated=updatedAt.value;resetList();if(!identityChanged)updatedAt.value=previousUpdated;scopeRevision.value++;if(identityChanged){referenceProviders.value=[];refreshError.value=''}if(enabled()&&provider.value&&identity.value)void load()},{immediate:true});
 onUnmounted(()=>{active=false;controller?.abort()});
 return {items,cursor,updatedAt,status,error,refreshError,busy,listSource,referenceProvider,referenceUpdatedAt,referenceVersion,referenceProviders,scopeRevision,reload:()=>load(),next:()=>cursor.value?load(true):Promise.resolve(),refreshProvider:()=>load(false,'provider'),refreshPublic:()=>load(false,'public')};
}
