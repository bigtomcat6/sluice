<script setup lang="ts">
import {computed,onUnmounted,ref,toRef,watch} from 'vue';
import type {ConfigDocument,Credential,ConfigProvider} from '../control/config-client';
import {PROTOCOL_META,validBaseURL} from '../control/config-client';
import {acquiredLimits,availableImportID,buildImportDraft,catalogLimits,describeModels,importDocument,parseLimitInput,prefillLimitSources,resolveDefaultLimits,type AcquiredLimit,type CatalogItem,type CatalogItemComparison,type DescribeResponse,type ImportSelection} from '../control/model-catalog-client';
import {providerDisplayGroups,type ProviderDisplayGroup} from '../models/provider-groups';
import {displayModelName,exactTokens,shortTokens,splitId} from '../models/display';
import {useModelCatalog} from '../composables/useModelCatalog';
import type {FetchLike} from '../control/api/client';
import {sanitize} from '../control/display';
import {SYSTEM_ONE_OUTPUT_NOTE} from '../models/system-one';
import {DECISION_PROTOCOL_CATALOG_NOTE,isDecisionProtocol} from '../models/decision-protocols';
import {CONTROL_URL} from '../transport/tauri-fetch';
import BrandLogo from './BrandLogo.vue';
import ModelPicker,{type PickerGroup,type PickerRow} from './ModelPicker.vue';

const props=defineProps<{base:ConfigDocument;identity:string;fetch:FetchLike;busy:boolean;available:boolean;message:string}>();
const emit=defineEmits<{save:[document:ConfigDocument,credentials:Record<string,Credential>];close:[]}>();
// Prefix remote IDs so they never become prototype or Vue-internal object keys.
type LimitOrigin='provider'|'catalog'|'default'|'saved'|'manual'|'pick';
type Entry=ImportSelection&{selected:boolean;contextOrigin:LimitOrigin;outputOrigin:LimitOrigin;contextText?:string|null;outputText?:string|null};
const entries=ref<Record<string,Entry>>(Object.create(null)),localError=ref(''),selected=ref(''),query=ref('');
const groups=computed(()=>providerDisplayGroups(props.base.providers,props.base.presets));
const groupKey=ref(groups.value[0]?.key??''),accountID=ref(groups.value[0]?.providers[0]?.id??'');
const provider=ref(accountID.value),referenceChoice=ref('');
const currentProvider=computed(()=>props.base.providers.find(item=>item.id===provider.value)??null);
const decision=computed(()=>!!currentProvider.value&&isDecisionProtocol(currentProvider.value.protocol));
const catalogNote=computed(()=>systemOne.value?'System One 不支持模型目录；请关闭后手动添加模型并填写上下文上限（输出上限按 System One 规则等于上下文）。':DECISION_PROTOCOL_CATALOG_NOTE);
const flow=useModelCatalog(provider,toRef(props,'identity'),props.fetch,computed(()=>referenceChoice.value||null),()=>!decision.value);
const {items,cursor,updatedAt,status,error,refreshError,busy:reading,listSource,referenceProvider,referenceUpdatedAt,referenceVersion,referenceProviders,scopeRevision}=flow;
const group=computed(()=>groups.value.find(item=>item.key===groupKey.value)??groups.value[0]??null);
const account=computed(()=>group.value?.providers.find(item=>item.id===accountID.value)??group.value?.providers[0]??null);
const selectedItem=computed(()=>items.value.find(item=>item.upstream_id===selected.value)??null);
const listStale=computed(()=>status.value==='expired'||status.value==='stale');
// A decision account has no output budget. The wire still requires a positive
// output_limit, so imports write the context as the output limit.
const systemOne=computed(()=>account.value?.protocol==='system-one');
const entry=computed(()=>selectedItem.value?entries.value['$'+selectedItem.value.upstream_id]:undefined);
const selection=computed(()=>Object.values(entries.value).filter(item=>item.selected));
const stale=computed(()=>!props.identity.endsWith('/'+props.base.revision));
// The provider/account navigation must stay usable on a decision-only account:
// only the catalog network actions and the import itself are refused there.
const formBlocked=computed(()=>props.busy||!props.available||stale.value);
const blocked=computed(()=>decision.value||formBlocked.value);
const canApply=computed(()=>{if(blocked.value||reading.value||!selection.value.length||!account.value)return false;try{buildImportDraft(props.base,account.value.id,selection.value);return true}catch{return false}});
// Display only: a "Vendor: " prefix matching the row logo is hidden; the stored name is unchanged.
const shownName=(item:CatalogItem)=>displayModelName(sanitize(item.name||item.upstream_id),item.suggested_id);
const pickerGroups=computed<PickerGroup[]>(()=>account.value?[{key:account.value.id,name:sanitize(account.value.name||account.value.id),rows:items.value.map(item=>({id:item.upstream_id,name:shownName(item),logoId:item.suggested_id,logoName:shownName(item)}))}]:[]);
const emptyText=(text:string)=>text.trim()?`没有匹配「${text}」的模型。`:decision.value?(systemOne.value?'System One 不支持模型目录；可选择其他账号，或关闭后手动添加模型。':'该 decision 协议不支持模型目录；可选择其他账号，或关闭后手动添加模型。'):reading.value?'正在读取模型列表…':account.value?(referenceIsList.value?'参考目录没有可用模型；可在右上角 ⋯ 更新 models.dev 参考。':referenceProviders.value.length?'该账号没有已缓存的模型；点右上角刷新获取。':'该账号没有已缓存的模型；可在右上角 ⋯ 更新 models.dev 参考。'):'没有可用的已保存 AI 服务账号。';
const showId=(row:PickerRow)=>(row.name??'').toLowerCase()!==row.id.toLowerCase();

let describeEpoch=0;
const describeTimers=new Map<string,ReturnType<typeof setTimeout>>();
const describeControllers=new Map<string,AbortController>();
function cancelDescribe(key?:string){if(key!==undefined){const timer=describeTimers.get(key);if(timer!==undefined)clearTimeout(timer);describeTimers.delete(key);describeControllers.get(key)?.abort();describeControllers.delete(key);return}describeEpoch++;for(const timer of describeTimers.values())clearTimeout(timer);describeTimers.clear();for(const controller of describeControllers.values())controller.abort();describeControllers.clear()}
function resetEntries(){cancelDescribe();entries.value=Object.create(null);selected.value='';localError.value=''}
function resetScope(){referenceChoice.value='';resetEntries();query.value=''}
onUnmounted(()=>cancelDescribe());
function chooseGroup(key:string){groupKey.value=key}
watch(groups,list=>{const next=list.find(item=>item.key===groupKey.value)??list[0];groupKey.value=next?.key??'';if(!next||!next.providers.some(item=>item.id===accountID.value))accountID.value=next?.providers[0]?.id??''},{immediate:true});
watch(groupKey,()=>{if(!group.value?.providers.some(item=>item.id===accountID.value))accountID.value=group.value?.providers[0]?.id??''});
watch(accountID,id=>{provider.value=id;resetScope()},{immediate:true,flush:'sync'});
watch([()=>props.identity,()=>props.base.revision],resetScope,{flush:'sync'});
// A reference choice or a source/reference revision change belongs to a new
// row scope; never carry checked rows or an edited detail across it.
watch(referenceChoice,resetEntries,{flush:'sync'});
watch(scopeRevision,resetEntries,{flush:'sync'});
watch(referenceProviders,list=>{if(list.length&&referenceChoice.value&&!list.some(item=>item.id===referenceChoice.value))referenceChoice.value=''});
function chooseReference(event:Event){referenceChoice.value=(event.target as HTMLSelectElement).value;if(menu.value)menu.value.open=false}

// Automatic origins follow a refreshed row; saved values, manual edits
// (including clearing), and explicit chip picks stay authoritative.
function isAutoOrigin(origin:LimitOrigin){return origin==='provider'||origin==='catalog'||origin==='default'}
function autoLimits(item:CatalogItem){
 const prefills=prefillLimitSources(item,listStale.value),resolved=resolveDefaultLimits(prefills.context.value,prefills.output.value);
 return {context:resolved.context,output:resolved.output,contextOrigin:(prefills.context.value!==null?prefills.context.source:'default') as LimitOrigin,outputOrigin:(prefills.output.value!==null?prefills.output.source:'default') as LimitOrigin};
}
function refreshAuto(current:Entry,item:CatalogItem){
 current.item=item;
 const prefills=prefillLimitSources(item,listStale.value);
 if(isAutoOrigin(current.contextOrigin)){current.context=resolveDefaultLimits(prefills.context.value,null).context;current.contextOrigin=prefills.context.value!==null?prefills.context.source:'default'}
 if(isAutoOrigin(current.outputOrigin)){const resolved=resolveDefaultLimits(current.context,prefills.output.value);current.output=resolved.output;current.outputOrigin=prefills.output.value!==null?prefills.output.source:'default'}
}
// The describe lookup is advisory and keyed by the immutable upstream ID, never
// the editable public ID. The selected provider's effective base URL is omitted
// when unknown so Core can still answer for supported IDs.
function selectedBaseURL():string|undefined{
 const target=props.base.providers.find(item=>item.id===provider.value);if(!target)return undefined;
 return target.preset===null?target.base_url:props.base.presets.find(item=>item.id===target.preset)?.base_url;
}
function applyDescribe(current:Entry,response:DescribeResponse,item:CatalogItem){
 const result=response.items.find(candidate=>candidate.id===item.upstream_id);if(!result)return;
 const outputDefaulted=result.outputDefaulted??response.outputDefaulted===true;
 if(current.contextOrigin==='default'&&result.context_limit!==null){
   current.context=result.context_limit;current.contextOrigin='catalog';
 }
 if(!systemOne.value&&!decision.value&&current.outputOrigin==='default'){
   // A synthesized output is a default capped by the effective chosen context,
   // which may be a user-edited value rather than the response's context.
   const resolved=resolveDefaultLimits(current.context,outputDefaulted?null:result.output_limit);
   current.output=resolved.output;current.outputOrigin=resolved.outputDefaulted?'default':'catalog';
 }
}
function scheduleDescribe(current:Entry,item:CatalogItem){
 const key='$'+item.upstream_id;
 cancelDescribe(key);
 if(systemOne.value||decision.value||current.contextOrigin==='saved'||current.outputOrigin==='saved')return;
 if(current.contextOrigin!=='default'&&current.outputOrigin!=='default')return;
 const epoch=describeEpoch,providerId=provider.value,upstream=item.upstream_id;
 const timer=setTimeout(()=>{
  describeTimers.delete(key);
  if(epoch!==describeEpoch)return;
  const base=selectedBaseURL(),controller=new AbortController();describeControllers.set(key,controller);
  const request={baseUrl:CONTROL_URL,token:"rust-owned",fetch:props.fetch,signal:controller.signal};
  void describeModels(request,{...(base&&validBaseURL(base)?{base_url:base}:{}),ids:[upstream]}).then(response=>{
   if(controller.signal.aborted||epoch!==describeEpoch||providerId!==provider.value)return;
   const live=entries.value[key];if(!live||!live.selected||live.item?.upstream_id!==upstream)return;
   applyDescribe(live,response,item);
  }).catch(()=>{}).finally(()=>{if(describeControllers.get(key)===controller)describeControllers.delete(key)});
 },400);
 describeTimers.set(key,timer);
}
watch([items,listStale],([rows,stale],[,previousStale])=>{const seen=new Set<string>();for(const item of rows){const key='$'+item.upstream_id;seen.add(key);const current=entries.value[key];if(current){
 // Appending another page retains the earlier item objects. Keep their
 // current values and any debounced/in-flight lookup intact.
 if(current.item===item&&stale===previousStale)continue;
 refreshAuto(current,item);if(current.selected)scheduleDescribe(current,item);continue
 }const reserved=new Set(Object.values(entries.value).map(entry=>entry.id));const id=availableImportID(props.base,provider.value,item,reserved);reserved.add(id);const saved=props.base.models.find(model=>model.id===id),auto=autoLimits(item),spec=props.base.providers.find(entry=>entry.id===provider.value)?.models.find(model=>model.model===id)?.spec;entries.value[key]={item,id,context:saved?saved.context_limit:auto.context,output:saved?saved.output_limit:auto.output,input:spec?.input_limit??null,contextOrigin:saved?'saved':auto.contextOrigin,outputOrigin:saved?'saved':auto.outputOrigin,selected:false}}
 for(const key of Object.keys(entries.value))if(!seen.has(key)){cancelDescribe(key);delete entries.value[key]}
 if(selected.value&&!rows.some(item=>item.upstream_id===selected.value))selected.value=''});
function setChecked(id:string,event:Event){const target=entries.value['$'+id];if(!target)return;const checked=(event.target as HTMLInputElement).checked;target.selected=checked;if(checked&&target.item)scheduleDescribe(target,target.item);else cancelDescribe('$'+id)}
function checked(id:string){return entries.value['$'+id]?.selected??false}
function canImport(id:string){return items.value.find(item=>item.upstream_id===id)?.importable??false}
function accountLabel(item:ConfigProvider|null|undefined){return sanitize(item?.name||item?.id||'无')}
// Official services keep their own name; a custom address shows the user's account name instead of a hostname.
function groupLabel(item:ProviderDisplayGroup){return item.official?sanitize(item.name):accountLabel(item.providers[0])}
function idTaken(){return !!entry.value&&props.base.models.some(model=>model.id===entry.value!.id)}
function existingName():string{const id=entry.value?.id;return sanitize(props.base.models.find(model=>model.id===id)?.name||id||'')}
const canFillName=computed(()=>!!entry.value&&!!selectedItem.value?.name&&entry.value.name!==selectedItem.value.name&&!idTaken());
// Provider facts for this exact row win; the canonical catalog limit is only a
// fallback when the provider supplied no usable value. Stale sources still fill,
// but the guidance says where the number came from.
const acquired=computed(()=>selectedItem.value?acquiredLimits(selectedItem.value,listStale.value):null);
const canFillContext=computed(()=>{const limit=acquired.value?.context;return !!entry.value&&limit?.source==='provider'&&!!limit.value&&entry.value.context!==limit.value&&!idTaken()});
const canFillOutput=computed(()=>{const limit=acquired.value?.output;return !!entry.value&&limit?.source==='provider'&&!!limit.value&&entry.value.output!==limit.value&&!idTaken()});
const canFillInput=computed(()=>{const limit=acquired.value?.input;return !!entry.value&&limit?.source==='provider'&&!!limit.value&&entry.value.input!==limit.value&&!idTaken()});
function acceptName(){if(!entry.value||!selectedItem.value?.name||idTaken())return;entry.value.name=selectedItem.value.name}
function originText(origin:LimitOrigin):string{return origin==='provider'?'厂商':origin==='catalog'?'models.dev':origin==='default'?'默认':''}
// The visible limit input keeps the raw text while the user types so "128k"
// is not reformatted mid-entry; the parsed value drives validation/import.
function setEntryLimit(field:'context'|'output',event:Event){
 const current=entry.value;if(!current)return;
 const raw=(event.target as HTMLInputElement).value;
 current[field]=parseLimitInput(raw);
 if(field==='context'){current.contextOrigin='manual';current.contextText=raw}
 else{current.outputOrigin='manual';current.outputText=raw}
}
// The input cap is optional. An empty field means "no cap applied": it stays
// absent from the import selection, so a saved cap is not silently removed.
function setInput(event:Event){const current=entry.value;if(!current)return;const raw=(event.target as HTMLInputElement).value;current.input=raw.trim()===''?null:Number(raw)}
function acceptLimit(field:'context'|'input'|'output',limit:AcquiredLimit|undefined):boolean{if(!entry.value||!limit?.value||idTaken())return false;entry.value[field]=limit.value;if(field==='context'){entry.value.contextOrigin='pick';delete entry.value.contextText}else if(field==='output'){entry.value.outputOrigin='pick';delete entry.value.outputText}return true}
function acceptContext(){acceptLimit('context',acquired.value?.context)}
function acceptInput(){acceptLimit('input',acquired.value?.input)}
function acceptOutput(){acceptLimit('output',acquired.value?.output)}
// models.dev values stay separately selectable even when the provider declared
// an input cap or another field. They are never an automatic value and never
// take the primary fill chip that is reserved for the live provider row.
const catalogRefs=computed(()=>selectedItem.value?catalogLimits(selectedItem.value):null);
function referenceLimit(field:'context'|'output'):AcquiredLimit|null{
 const limit=catalogRefs.value?.[field],current=entry.value,provider=acquired.value?.[field];
 if(!limit?.value||!current||idTaken()||current[field]===limit.value)return null;
 // A provider total declaration with the same value makes the catalog row
 // redundant. An input cap is a different quantity, so it never hides the
 // catalog context reference even when the numbers happen to match.
 const sameKind=field==='context'?provider?.detail==='context_window':provider?.detail==='max_output_tokens';
 if(provider?.source==='provider'&&sameKind&&provider.value===limit.value)return null;
 return limit;
}
const contextReference=computed(()=>referenceLimit('context'));
const outputReference=computed(()=>referenceLimit('output'));
function referenceTitle(field:'context'|'output',limit:AcquiredLimit):string{return `models.dev 目录参考${field==='context'?'上下文':'输出'}：${exactTokens(limit.value!)}（第三方参考，不会自动填入${limit.stale?'；缓存可能已过期':''}）`}
function referenceLabel(field:'context'|'output',limit:AcquiredLimit):string{return `models.dev 参考${field==='context'?'上下文':'输出'} ${shortTokens(limit.value!)}${limit.stale?'（可能过期）':''}`}
function acceptReference(field:'context'|'output'){acceptLimit(field,referenceLimit(field)??undefined)}
const limitDetailLabel:Record<string,string>={context_window:'服务商声明的上下文窗口',max_input_tokens:'服务商声明的最大输入',max_output_tokens:'服务商声明的最大输出'};
// What the fill chips would write and where that number comes from; an explicit
// provider zero stays visible as an unusable declaration.
function fillTitle(limit:AcquiredLimit|undefined):string{
 if(!limit||limit.source!=='provider'||!limit.detail)return '';
 const value=limit.value!==null?exactTokens(limit.value):'0';
 const label=limit.detail==='max_input_tokens'?`${limitDetailLabel.max_input_tokens}（不是完整上下文窗口）`:limitDetailLabel[limit.detail]!;
 return `${label}：${value}${limit.stale?'（缓存可能已过期）':''}`;
}
function fillLabel(field:'context'|'input'|'output',limit:AcquiredLimit|undefined):string{
 if(!limit?.value||limit.source!=='provider')return '';
 return field==='input'?`填入最大输入 ${shortTokens(limit.value)}`:`填入 ${shortTokens(limit.value)}`
}
// Guidance where a fill chip is missing or not enough on its own: an explicit
// provider zero, a stale source, a missing declaration, or a provider that only
// declared an input cap. That cap is never a total window and is never
// auto-applied, so both fields say so beside their own explicit action.
type LimitNote={field:'context'|'input'|'output';text:string};
function limitNote(field:'context'|'input'|'output',limit:AcquiredLimit):string{
 const name=field==='context'?'上下文':field==='input'?'最大输入':'输出';
 if(referenceIsList.value)return `${name}：参考目录不含上限，请手动填写。`;
 if(limit.reason==='zero')return `${name}：服务商声明了 0，不能作为${name}上限；请手动填写有效值。`;
 if(limit.stale)return `${name}：来源缓存可能已过期，请核对后填入或手动填写。`;
 if(limit.value===null)return `${name}：服务商和目录都没有提供此上限；请手动填写。`;
 return '';
}
const limitNotes=computed<LimitNote[]>(()=>{
 const current=entry.value,acquiredNow=acquired.value;if(!current||!acquiredNow||idTaken())return [];
 const notes:LimitNote[]=[];
 const contextReferenceValue=catalogRefs.value?.context?.value??null;
 const providerInput=acquiredNow.input.source==='provider'?acquiredNow.input:null;
 if(!current.context){
  // A provider that declared only a maximum input has not declared a total
  // window; the two numbers are not interchangeable.
  if(providerInput&&providerInput.value!==null&&acquiredNow.context.detail!=='context_window'){
   notes.push({field:'context',text:`上下文：服务商只声明了最大输入（不是完整上下文窗口）；${contextReferenceValue?'请选择完整上下文窗口或改用 models.dev 参考。':'请手动填写完整上下文窗口。'}`});
  }else{const text=limitNote('context',acquiredNow.context);if(text)notes.push({field:'context',text})}
 }
 if(!current.output&&!systemOne.value){const text=limitNote('output',acquiredNow.output);if(text)notes.push({field:'output',text})}
 if(!current.input&&providerInput){
  notes.push({field:'input',text:providerInput.value===null?'最大输入：服务商声明了 0，不能作为最大输入上限；不会自动填入，请手动填写有效值。':`最大输入：服务商声明的最大输入（不是完整上下文窗口）；不会自动填入，可点“${fillLabel('input',providerInput)}”或手动填写。`});
 }
 return notes;
});
// Both limits are required config invariants; a pair that cannot be imported
// says so instead of leaving the button silently disabled. The optional input
// cap must also fit inside the instance context.
const limitPairNote=computed(()=>{
 const current=entry.value;if(!current)return '';
 const notes:string[]=[];
 if(!systemOne.value&&current.context&&current.output&&current.output>current.context)notes.push('输出上限不能大于上下文上限');
 if(current.input!==undefined&&current.input!==null&&(!Number.isSafeInteger(current.input)||current.input<1))notes.push('最大输入必须是正整数');
 else if(current.context&&current.input&&current.input>current.context)notes.push('输入上限不能大于上下文上限');
 return notes.length?`${notes.join('；')}；请调整后导入。`:'';
});
function close(){cancelDescribe();emit('close')}
function apply(){if(!canApply.value||!account.value)return;localError.value='';try{cancelDescribe();emit('save',importDocument(props.base,account.value.id,selection.value),{})}catch{localError.value=systemOne.value?'检查 ID、映射冲突和上下文上限':'检查 ID、映射冲突和上下文 / 输入 / 输出上限'}}

const sourceLabels:Record<string,string>={upstream_id:'上游 ID',name:'名称',context_limit:'上下文',output_limit:'输出',tools:'工具',vision:'视觉',reasoning:'推理',list_price:'标价',details:'服务商声明'};
const fieldLabels:Record<string,string>={context_window:'上下文窗口',max_input_tokens:'最大输入',max_output_tokens:'最大输出',input_modalities:'输入模态',output_modalities:'输出模态',tools:'工具',vision:'视觉',reasoning:'推理'};
const modalityLabels:Record<string,string>={text:'文本',image:'图片',file:'文件',audio:'音频',video:'视频'};
function sourceLabel(field:string){return sourceLabels[field]??field}
function price(item:CatalogItem){const value=item.list_price;return value?`目录标价（USD / 100万 tokens）：输入 ${value.input??'未提供'}，输出 ${value.output??'未提供'}，缓存读 ${value.cache_read??'未提供'}，缓存写 ${value.cache_write??'未提供'}。不计算账单。`:'未提供目录标价。'}
type Fact={label:string;value:string|null;title?:string};
const tokens=(label:string,value:number|null|undefined):Fact=>value===null||value===undefined?{label,value:null}:{label,value:shortTokens(value),title:exactTokens(value)};
const modalities=(label:string,value:string[]|null|undefined):Fact=>({label,value:value===null||value===undefined?null:value.length?value.map(item=>modalityLabels[item]??sanitize(item)).join('、'):'无'});
const capability=(label:string,value:boolean|null|undefined):Fact=>({label,value:value===null||value===undefined?null:value?'支持':'不支持'});
// Only the provider's own declaration for this exact ID; unknown stays "未提供".
const facts=computed<Fact[]>(()=>{const d=selectedItem.value?.details;return [tokens('上下文',d?.context_window),tokens('最大输入',d?.max_input_tokens),tokens('最大输出',d?.max_output_tokens),modalities('输入',d?.input_modalities),modalities('输出',d?.output_modalities),capability('工具',d?.tools),capability('视觉',d?.vision),capability('推理',d?.reasoning)]});
const noFacts=computed(()=>facts.value.every(fact=>fact.value===null));
const comparison=computed(()=>selectedItem.value?.details?.comparison??null);
function official(value:CatalogItemComparison){const vendor=sanitize(value.official_provider??''),id=sanitize(value.official_id??'');return !vendor?id:!id?vendor:id.startsWith(vendor+'/')?id:`${vendor}/${id}`}
function differingText(value:CatalogItemComparison){return value.differing_fields.map(field=>fieldLabels[field]??sanitize(field)).join('、')||'已知字段'}
const comparisonText=computed(()=>{const value=comparison.value;if(!value||value.status!=='different')return '';const ref=official(value);return `与官方${ref?' '+ref+' ':''}不同：${differingText(value)}`});
function hasDifference(id:string){return items.value.find(item=>item.upstream_id===id)?.details?.comparison.status==='different'}
function warningTitle(id:string){const value=items.value.find(candidate=>candidate.upstream_id===id)?.details?.comparison;
 if(!value||value.status!=='different')return '';
 return `models.dev 参考存在已知差异：${differingText(value)}。参考 ${official(value)||'未提供'}。`}
const sourceNote=computed(()=>{
 if(referenceIsList.value)return `${listSource.value==='models.dev'?'名称来自 models.dev 参考目录':'名称来自 OpenDesign 固定目录'}，仅用于显示；参考目录不含服务商能力声明，当前账号可用性未验证；图标只用于显示。`;
 const origin=selectedItem.value?.source_metadata.name?.source;
 const name=origin==='provider'?'名称来自该服务商列表，仅用于显示':origin==='catalog'?'名称来自目录参考，仅用于显示，不是服务商声明':'名称仅用于显示';
 return `${name}；能力只来自该服务商对此精确 ID 的模型列表；图标只用于显示。`});

const menu=ref<HTMLDetailsElement|null>(null),refreshReferenceBusy=ref(false);
async function refreshReference(){
 if(menu.value)menu.value.open=false;
 if(refreshReferenceBusy.value||reading.value||blocked.value||!account.value)return;
 refreshReferenceBusy.value=true;
 try{await flow.refreshPublic()}finally{refreshReferenceBusy.value=false}
}

const now=ref(Date.now()),timer=setInterval(()=>{now.value=Date.now()},1000);
onUnmounted(()=>clearInterval(timer));
function ageText(value:string|null,empty:string){const millis=value?Date.parse(value):NaN;if(!Number.isFinite(millis))return empty;const seconds=Math.max(0,Math.floor((now.value-millis)/1000));return seconds<60?`${seconds} 秒前`:seconds<3600?`${Math.floor(seconds/60)} 分钟前`:seconds<86400?`${Math.floor(seconds/3600)} 小时前`:`${Math.floor(seconds/86400)} 天前`}
const age=computed(()=>ageText(updatedAt.value,'尚未获取'));
const referenceAge=computed(()=>ageText(referenceUpdatedAt.value,listSource.value==='opendesign-plugin'?'无更新时间':'尚未获取'));
const referenceIsList=computed(()=>listSource.value==='models.dev'||listSource.value==='opendesign-plugin');
const referenceSourceLabel=computed(()=>listSource.value==='models.dev'?'models.dev 参考':listSource.value==='opendesign-plugin'?'OpenDesign 固定目录':listSource.value==='provider'?'服务商列表':'');
const referenceProviderName=computed(()=>{const id=referenceProvider.value;return id?(referenceProviders.value.find(item=>item.id===id)?.name||id):''});
const referenceMeta=computed(()=>{const label=referenceSourceLabel.value;if(!label)return '';const parts=[label];if(referenceProviderName.value)parts.push(referenceProviderName.value);const version=referenceVersion.value?`版本 ${sanitize(referenceVersion.value)}`:'';if(version)parts.push(version);if(listSource.value==='models.dev')parts.push(`参考更新 ${referenceAge.value}`);else if(listSource.value==='opendesign-plugin')parts.push('无更新时间','运行时 Key 与控制 Key 不同，目录不验证凭据');else{if(referenceUpdatedAt.value)parts.push(`参考更新 ${referenceAge.value}`);if(referenceChoice.value)parts.push('服务商列表优先；所选参考目录未替换当前列表')};return parts.join(' · ')});
const referenceOptions=computed(()=>referenceProviders.value.map(item=>{const name=sanitize(item.name||item.id);return {id:item.id,label:name===item.id?name:`${name} · ${item.id}`}}));
const cacheStale=computed(()=>status.value==='expired'||status.value==='stale'||((!!error.value||!!refreshError.value)&&(!!updatedAt.value||!!items.value.length)));
// One warning line, only for a failure, an outdated cache or a changed configuration.
const notice=computed(()=>[stale.value?'配置已变化，请关闭后重新打开':'',error.value===refreshError.value?'':error.value,localError.value||props.message,cacheStale.value?'缓存可能已过期，刷新失败不会推进“上次成功”时间':''].filter(Boolean).join('；'));
</script>
<template>
 <form data-model-import @submit.prevent="apply">
  <header class="acq-head"><h2>从服务商获取</h2><button type="button" class="icon-button acq-icon" aria-label="关闭" :disabled="busy" @click="close"><svg viewBox="0 0 16 16" aria-hidden="true"><path d="M4 4l8 8M12 4l-8 8" fill="none" stroke="currentColor" stroke-width="1.5" stroke-linecap="round"/></svg></button></header>
  <fieldset :disabled="formBlocked">
   <div class="import-layout">
    <nav class="import-providers" aria-label="已保存的 AI 服务">
     <button v-for="item in groups" :key="item.key" type="button" class="import-provider" :data-provider-group="item.key" :aria-pressed="item.key===group?.key" @click="chooseGroup(item.key)">
      <BrandLogo v-if="item.official" class="acq-plogo" type="service" :id="item.logo.id" :name="item.logo.name" :preset="item.logo.preset" />
      <span v-else class="acq-plogo acq-generic" aria-hidden="true"><svg viewBox="0 0 16 16"><rect x="2.5" y="2.5" width="11" height="4.5" rx="1.2"/><rect x="2.5" y="9" width="11" height="4.5" rx="1.2"/><circle cx="5" cy="4.75" r=".6"/><circle cx="5" cy="11.25" r=".6"/></svg></span>
      <span class="acq-pname">{{groupLabel(item)}}</span>
      <span v-if="item.providers.length>1" class="acq-badge" :title="`${item.providers.length} 个账号`">{{item.providers.length}}</span>
     </button>
     <p v-if="!groups.length" class="supporting">没有已保存的 AI 服务。</p>
    </nav>
    <div class="import-main">
     <p v-if="decision" class="acq-line warning acq-banner" data-decision-catalog role="alert">{{catalogNote}}</p>
     <p v-if="refreshError" class="acq-line warning acq-banner" data-provider-refresh-error role="alert">{{refreshError}}</p>
     <p v-if="referenceIsList" class="acq-line warning acq-banner" data-reference-unverified role="status">参考目录；当前账号可用性未验证。可显式勾选导入，但能力、上限与账号权限需自行确认。<template v-if="listSource==='opendesign-plugin'"> OpenDesign 运行时 Key 与控制 Key 不同，目录不验证凭据。</template></p>
     <ModelPicker v-model:query="query" class="acq-picker" :groups="pickerGroups" :group-heads="false" :selected="selected" :rail="false" :hover-detail="false" :disabled="formBlocked" :empty-text="emptyText" placeholder="选择一个模型查看详情" search-placeholder="搜索名称或 ID" @select="selected=$event">
      <template #lead><select v-if="group && group.providers.length>1" v-model="accountID" class="acq-account" aria-label="账号" data-account-select><option v-for="item in group.providers" :key="item.id" :value="item.id">{{accountLabel(item)}}</option></select></template>
      <template #toolbar>
       <span class="acq-age" :class="{stale:status==='expired'||status==='stale'}" data-catalog-age :title="updatedAt?`上次成功获取：${updatedAt}`:'尚未成功获取'">{{age}}</span>
       <button type="button" class="icon-button acq-icon" data-refresh :disabled="reading||blocked||!account" :aria-label="reading&&!refreshReferenceBusy?'正在刷新模型列表':'刷新模型列表'" :title="reading&&!refreshReferenceBusy?'正在刷新模型列表':'刷新模型列表'" :aria-busy="reading&&!refreshReferenceBusy" @click="flow.refreshProvider"><svg viewBox="0 0 16 16" :class="{spin:reading&&!refreshReferenceBusy}" aria-hidden="true"><path d="M13 8a5 5 0 1 1-1.5-3.6M13 2.5v3h-3" fill="none" stroke="currentColor" stroke-width="1.4" stroke-linecap="round" stroke-linejoin="round"/></svg></button>
       <details ref="menu" class="acq-menu"><summary class="icon-button acq-icon" aria-label="更多操作" title="更多操作"><svg viewBox="0 0 16 16" aria-hidden="true"><circle cx="3.5" cy="8" r="1.2"/><circle cx="8" cy="8" r="1.2"/><circle cx="12.5" cy="8" r="1.2"/></svg></summary>
        <div class="acq-menu-pop">
         <p v-if="referenceMeta" class="acq-reference-meta" data-reference-meta :title="referenceMeta"><span data-reference-source>{{referenceSourceLabel}}</span><template v-if="referenceProviderName"> · <span data-reference-provider>{{referenceProviderName}}</span></template><template v-if="referenceVersion"> · <span data-reference-version>版本 {{sanitize(referenceVersion)}}</span></template><template v-if="listSource==='opendesign-plugin'"> · <span data-reference-age>无更新时间</span> · <span data-reference-key-hint>运行时 Key 与控制 Key 不同，目录不验证凭据</span></template><template v-else> · <span data-reference-age :title="referenceUpdatedAt??''">参考更新 {{referenceAge}}</span></template></p>
         <label v-if="referenceOptions.length" class="acq-reference-field"><span>参考目录</span><select v-model="referenceChoice" data-reference-select :disabled="formBlocked||!account" aria-label="参考目录" @change="chooseReference"><option value="">自动匹配</option><option v-for="option in referenceOptions" :key="option.id" :value="option.id">{{option.label}}</option></select></label>
         <p v-else class="acq-menu-note" data-reference-empty>更新 models.dev 参考</p>
         <button type="button" data-refresh-reference :disabled="reading||blocked||!account" :aria-busy="refreshReferenceBusy" title="联网更新 models.dev 目录参考；不刷新服务商模型列表，也不改变“上次成功”时间" @click="refreshReference">{{refreshReferenceBusy?'正在更新 models.dev 参考…':'更新 models.dev 参考'}}</button>
        </div>
       </details>
      </template>
      <template #row-meta="{ row }"><code v-if="showId(row)" class="acq-id" :title="row.id"><span class="acq-id-head">{{splitId(row.id)[0]}}</span><span class="acq-id-tail">{{splitId(row.id)[1]}}</span></code></template>
      <template #row-trailing="{ row }">
       <span v-if="hasDifference(row.id)" class="acq-warning" :data-detail-warning="row.id" :title="warningTitle(row.id)" :aria-label="warningTitle(row.id)">!</span>
       <input class="acq-check" type="checkbox" :checked="checked(row.id)" :disabled="!canImport(row.id)" :title="canImport(row.id)?(referenceIsList?`${row.id} 参考目录建议；当前账号可用性未验证`:`导入 ${row.id}`):`${row.id} 超出可导入范围`" :aria-label="`导入 ${row.id}`" @change="setChecked(row.id,$event)">
      </template>
      <template #detail="{ row }">
       <div v-if="selectedItem && selectedItem.upstream_id===row.id" class="acq-detail" :data-model-detail="selectedItem.upstream_id">
        <div class="acq-detail-head">
         <BrandLogo class="acq-dlogo" type="model" :id="selectedItem.suggested_id" :name="shownName(selectedItem)" />
         <div><b>{{shownName(selectedItem)}}</b><code data-exact-provider-id>{{sanitize(selectedItem.upstream_id)}}</code></div>
         <span class="acq-info" tabindex="0" role="img" :title="sourceNote" :aria-label="sourceNote" data-source-note>i</span>
        </div>
        <p v-if="!selectedItem.importable" class="acq-line warning">上游 ID 超出可导入范围，保留原文，不能截断导入。</p>
        <p v-if="selectedItem.conflict" class="acq-line warning" data-limit-conflict>上游 ID 有重复声明；不会自动填入服务商或目录值，已用默认上限，请手动核对或显式填入。</p>
        <p v-else-if="selectedItem.ambiguous" class="acq-line warning">目录参考存在多行歧义；请手动核对。</p>
        <p v-if="referenceIsList" class="acq-line warning" data-reference-unverified>参考目录；当前账号可用性未验证</p>
        <p v-if="referenceIsList" class="acq-line acq-muted" data-reference-detail>{{referenceMeta}}</p>
        <section data-provider-details>
         <p v-if="noFacts" class="acq-line acq-muted">{{referenceIsList?'参考目录不含服务商能力信息（未提供）；当前账号可用性未验证':'服务商没有提供能力信息'}}</p>
         <dl v-else class="acq-grid"><div v-for="fact in facts" :key="fact.label"><dt>{{fact.label}}</dt><dd :class="{none:fact.value===null}" :title="fact.title" :data-fact="fact.label">{{fact.value??'未提供'}}</dd></div></dl>
        </section>
        <p v-if="comparison?.status==='different'" class="acq-line warning" data-comparison-status="different" data-reference-baseline>{{comparisonText}}</p>
        <p v-else-if="comparison?.status==='same'" class="acq-line acq-muted" data-comparison-status="same">与官方一致</p>
        <section v-if="entry && entry.selected" class="acq-settings" data-import-settings>
         <div class="acq-stitle">导入设置</div>
         <p v-if="selectedItem.conflict" class="acq-line warning" data-limit-conflict-note>上游 ID 有重复声明；不会自动填入服务商或目录值，已用默认上限，请手动核对或显式填入。</p>
         <p v-if="referenceIsList" class="acq-line warning" data-reference-import-warning>参考目录建议；当前账号可用性未验证，请确认覆盖范围与上限。</p>
         <div class="acq-field"><label>显示名称<input v-model="entry.name" maxlength="256"></label><button v-if="canFillName" type="button" class="acq-chip" data-fill="name" :title="sanitize(selectedItem.name ?? '')" @click="acceptName">填入</button></div>
         <div class="acq-field"><label>公共 ID<input v-model="entry.id" data-import-id class="mono" maxlength="64"></label></div>
         <p v-if="idTaken()" class="acq-line warning">已有模型「{{existingName()}}」，不会覆盖其名称、上限和思考配置。</p>
         <div v-if="limitNotes.length||limitPairNote" class="acq-limit-help" data-limit-help>
          <p v-for="note in limitNotes" :key="note.field" class="acq-line acq-muted" :data-limit-note="note.field">{{note.text}}</p>
          <p v-if="limitPairNote" class="acq-line warning" data-limit-note="range">{{limitPairNote}}</p>
         </div>
         <div class="acq-two" :class="{ 'acq-one': systemOne }">
          <div class="acq-field"><label>上下文<span v-if="entry?.context !== null && originText(entry?.contextOrigin)" class="acq-origin" data-limit-origin="context">{{ originText(entry?.contextOrigin) }}</span><input inputmode="numeric" :value="entry?.contextText ?? (entry?.context ?? '')" data-limit="context" type="text" min="1" step="1" placeholder="必填" @input="setEntryLimit('context',$event)"></label><button v-if="canFillContext" type="button" class="acq-chip" data-fill="context" :title="fillTitle(acquired?.context)" :aria-label="fillTitle(acquired?.context)" @click="acceptContext">{{fillLabel('context',acquired?.context)}}</button></div>
          <div v-if="!systemOne" class="acq-field"><label>输出<span v-if="entry?.output !== null && originText(entry?.outputOrigin)" class="acq-origin" data-limit-origin="output">{{ originText(entry?.outputOrigin) }}</span><input inputmode="numeric" :value="entry?.outputText ?? (entry?.output ?? '')" data-limit="output" type="text" min="1" step="1" placeholder="必填" @input="setEntryLimit('output',$event)"></label><button v-if="canFillOutput" type="button" class="acq-chip" data-fill="output" :title="fillTitle(acquired?.output)" :aria-label="fillTitle(acquired?.output)" @click="acceptOutput">{{fillLabel('output',acquired?.output)}}</button></div>
         </div>
         <p v-if="systemOne" class="acq-line acq-muted" data-system-one-output>{{SYSTEM_ONE_OUTPUT_NOTE}}</p>
         <div class="acq-field"><label>最大输入（可选）<input :value="entry.input ?? ''" data-limit="input" type="number" min="1" step="1" placeholder="未声明" @input="setInput"></label><button v-if="canFillInput" type="button" class="acq-chip" data-fill="input" :title="fillTitle(acquired?.input)" :aria-label="fillTitle(acquired?.input)" @click="acceptInput">{{fillLabel('input',acquired?.input)}}</button></div>
         <div v-if="contextReference||(!systemOne&&outputReference)" class="acq-alts" data-limit-alts>
          <button v-if="contextReference" type="button" class="acq-alt" data-fill="context-reference" :title="referenceTitle('context',contextReference)" :aria-label="referenceTitle('context',contextReference)" @click="acceptReference('context')">{{referenceLabel('context',contextReference)}}</button>
          <button v-if="!systemOne&&outputReference" type="button" class="acq-alt" data-fill="output-reference" :title="referenceTitle('output',outputReference)" :aria-label="referenceTitle('output',outputReference)" @click="acceptReference('output')">{{referenceLabel('output',outputReference)}}</button>
         </div>
        </section>
        <details class="acq-source"><summary>来源与价格</summary><p v-for="(source,field) in selectedItem.source_metadata" :key="field">{{sourceLabel(String(field))}}：{{source.source}} · {{source.fetched_at}} · {{source.status}}</p><p v-if="!Object.keys(selectedItem.source_metadata).length">没有字段来源记录。</p><p>{{price(selectedItem)}}</p></details>
       </div>
      </template>
     </ModelPicker>
     <div v-if="cursor" class="acq-pager"><button type="button" :disabled="reading||items.length>=2000" @click="flow.next">加载下一页</button></div>
    </div>
   </div>
  </fieldset>
  <footer class="acq-foot">
   <div class="acq-foot-left"><span class="acq-count">已选 <b>{{selection.length}}</b> 个</span><p v-if="notice" class="acq-notice warning" role="status" :title="notice" :data-stale-cache="cacheStale || undefined">{{notice}}</p></div>
   <div class="acq-actions"><button type="button" :disabled="busy" @click="close">取消</button><button type="submit" class="primary-action" :disabled="!canApply">导入</button></div>
  </footer>
 </form>
</template>
<style scoped>
/* The card never exceeds the window: list and detail scroll on their own and the footer stays visible. */
:global(.confirmation.card.import-modal){box-sizing:border-box;width:min(1240px,100%);height:min(820px,calc(100vh - 64px));max-height:none;padding:0;overflow:hidden;display:flex;flex-direction:column}
[data-model-import]{flex:1 1 auto;min-height:0;display:flex;flex-direction:column}
[data-model-import] button{margin:0}
.acq-head{flex:none;display:flex;align-items:center;justify-content:space-between;gap:12px;padding:16px 20px 12px}
.acq-head h2{margin:0;font-size:17px}
.acq-icon{flex:none;width:32px;height:32px;display:inline-grid;place-items:center}
.acq-icon svg{width:15px;height:15px}
[data-model-import] fieldset{flex:1 1 auto;min-width:0;min-height:0;max-width:none;margin:0;padding:0 20px 14px;display:flex}
.import-layout{flex:1 1 auto;min-width:0;min-height:0;display:grid;grid-template-columns:200px minmax(0,1fr);grid-template-rows:minmax(0,1fr);gap:16px}
.import-providers{min-height:0;overflow:auto;display:flex;flex-direction:column;gap:2px}
.import-provider{flex:none;display:flex;align-items:center;gap:10px;height:40px;padding:0 10px;border:0;border-radius:10px;background:transparent;color:var(--ink);font:inherit;font-size:13.5px;text-align:left}
.import-provider:hover{background:var(--subtle)}.import-provider[aria-pressed="true"]{background-color:var(--subtle);color:var(--ink);box-shadow:var(--selected-ring)}
.import-provider[aria-pressed="true"] .acq-badge,.import-provider[aria-pressed="true"] :deep(.provider-initial){background-color:var(--panel)}
.brand-logo.acq-plogo,.acq-plogo{flex:none;width:20px;height:20px}
.acq-generic{display:inline-grid;place-items:center;color:var(--muted-text)}.acq-generic svg{width:16px;height:16px;fill:none;stroke:currentColor;stroke-width:1.2}.acq-generic circle{fill:currentColor;stroke:none}
.acq-pname{flex:1 1 auto;min-width:0;white-space:nowrap;overflow:hidden;text-overflow:ellipsis}
.acq-badge{flex:none;box-sizing:border-box;min-width:18px;height:18px;padding:0 5px;border-radius:9px;background:var(--subtle);color:var(--muted-text);font-size:11px;font-weight:600;display:inline-grid;place-items:center}
.import-main{min-width:0;min-height:0;display:flex;flex-direction:column;gap:8px}
.import-main .acq-picker{flex:1 1 auto;min-height:0;gap:8px}
.acq-picker :deep(.ma-cols){flex-wrap:nowrap;align-items:stretch;min-height:0;gap:16px}
.acq-picker :deep(.ma-list){align-self:stretch;min-height:0;overflow:auto}
/* The list column is a scroller, not a squasher: rows keep their natural height. */
.acq-picker :deep(.ma-rowline),.acq-picker :deep(.ma-group){flex:none}
.acq-picker :deep(.ma-side){flex:0 0 320px;min-height:0}
/* Here the name gives way first; the ID keeps its tail (":free") through a middle ellipsis. */
.acq-picker :deep(.ma-name){flex-shrink:1000}
.acq-picker :deep(.ma-meta){flex-shrink:1}
.acq-picker :deep(.ma-rowtail){gap:8px;padding-right:10px}
.acq-account{flex:none;max-width:180px;height:34px;padding:0 8px;border:1px solid var(--border);border-radius:10px;background:var(--panel);color:var(--ink);font:inherit;font-size:13px}
.acq-age{flex:none;margin-left:auto;font-size:12px;color:var(--muted-text);white-space:nowrap;font-variant-numeric:tabular-nums}.acq-age.stale{color:var(--warning)}
.acq-icon:disabled{cursor:default}.acq-icon .spin{animation:acq-spin 1s linear infinite}
.acq-menu{position:relative;flex:none}.acq-menu summary{list-style:none}.acq-menu summary::-webkit-details-marker{display:none}.acq-menu summary svg{fill:currentColor}
.acq-menu-pop{position:absolute;z-index:8;right:0;top:calc(100% + 6px);width:260px;max-width:min(320px,calc(100vw - 32px));padding:6px;border:1px solid var(--border);border-radius:10px;background:var(--panel);box-shadow:var(--shadow-pop)}
.acq-menu-pop button{display:block;width:100%;padding:7px 10px;border:0;border-radius:7px;background:transparent;color:var(--ink);font:inherit;font-size:12.5px;text-align:left;white-space:nowrap}.acq-menu-pop button:hover:not(:disabled){background:var(--subtle)}.acq-menu-pop button:disabled{opacity:.6}
.acq-reference-field{display:grid;gap:4px;padding:4px 6px 8px;font-size:11.5px;color:var(--muted-text);--field-pad-y:5px;--field-pad-x:8px}
.acq-reference-field select{box-sizing:border-box;width:100%;color:var(--ink);font:inherit;font-size:12.5px}
.acq-reference-meta,.acq-menu-note{margin:0;padding:4px 6px 6px;font-size:11.5px;line-height:1.4;color:var(--muted-text);overflow-wrap:anywhere}
.acq-banner{margin:0;padding:7px 10px;border-radius:9px;background:var(--warning-surface);color:var(--warning)}
.acq-id{display:flex;min-width:0;font-family:ui-monospace,"SF Mono",Menlo,Consolas,monospace;font-size:11.5px;color:var(--muted-text);white-space:nowrap}
.acq-id-head{min-width:0;overflow:hidden;text-overflow:ellipsis}.acq-id-tail{flex:none}
.acq-check{flex:none;width:16px;height:16px;margin:0;accent-color:var(--accent-ink)}
.acq-warning{display:inline-grid;place-items:center;flex:none;width:16px;height:16px;border-radius:999px;background:var(--warning-surface);color:var(--warning);font-size:11px;font-weight:700;line-height:1}
.acq-detail{min-height:100%;display:flex;flex-direction:column;gap:14px;min-width:0}
.acq-detail-head{position:relative;display:flex;align-items:center;gap:10px;min-width:0;padding-right:22px}
.acq-detail-head>div{min-width:0;display:grid;gap:3px}.acq-detail-head b{font-size:15px;font-weight:650;overflow-wrap:anywhere}
.acq-detail-head code{font-family:ui-monospace,"SF Mono",Menlo,Consolas,monospace;font-size:11.5px;color:var(--muted-text);overflow-wrap:anywhere;user-select:all}
.brand-logo.acq-dlogo{width:28px;height:28px}
.acq-info{position:absolute;right:0;top:2px;box-sizing:border-box;width:16px;height:16px;border:1px solid var(--border);border-radius:50%;color:var(--muted-text);font:italic 600 10px/14px Georgia,serif;text-align:center;cursor:help}
.acq-line{margin:0;font-size:12.5px}.acq-muted{color:var(--muted-text)}
.acq-grid{margin:0;display:grid;grid-template-columns:1fr 1fr;gap:7px 18px;font-size:13px}
.acq-grid>div{display:flex;align-items:baseline;justify-content:space-between;gap:8px;min-width:0}
.acq-grid dt{font-size:12px;color:var(--muted-text);white-space:nowrap}.acq-grid dd{margin:0;min-width:0;text-align:right;white-space:nowrap;overflow:hidden;text-overflow:ellipsis}.acq-grid dd.none{color:var(--muted-text)}
.acq-settings{display:grid;gap:10px;padding-top:12px;border-top:1px solid var(--border)}
.acq-stitle{font-size:12px;font-weight:600;color:var(--muted-text)}
.acq-field{position:relative;min-width:0}
.acq-origin{font-size:11px;color:var(--muted-text);margin-left:4px;white-space:nowrap}
.acq-field label{display:grid;gap:4px;font-size:12px;color:var(--muted-text);min-width:0}
.acq-field input{box-sizing:border-box;width:100%;height:32px;padding:0 10px;border:1px solid var(--border);border-radius:8px;background:var(--surface);color:var(--ink);font:inherit;font-size:13px}
.acq-field input.mono{font-family:ui-monospace,"SF Mono",Menlo,Consolas,monospace;font-size:12px}
.acq-chip{position:absolute;right:4px;bottom:4px;height:24px;padding:0 8px;border:0;border-radius:6px;background:var(--accent-surface);color:var(--accent-ink);font:inherit;font-size:11.5px;white-space:nowrap}
.acq-limit-help{display:grid;gap:3px}
.acq-two{display:grid;grid-template-columns:1fr 1fr;gap:10px}
.acq-two.acq-one{grid-template-columns:1fr}
.acq-alts{display:flex;flex-wrap:wrap;gap:6px}
.acq-alt{height:24px;padding:0 8px;border:1px solid var(--border);border-radius:6px;background:transparent;color:var(--muted-text);font:inherit;font-size:11.5px;white-space:nowrap}
.acq-alt:hover{color:var(--ink);border-color:var(--accent-ink)}
.acq-source{margin-top:auto;font-size:12px;color:var(--muted-text)}.acq-source summary{cursor:pointer}.acq-source p{margin:6px 0 0;overflow-wrap:anywhere}
.acq-pager{display:flex;justify-content:flex-end}
.acq-foot{flex:none;display:flex;align-items:center;justify-content:space-between;gap:16px;padding:12px 20px;border-top:1px solid var(--border)}
.acq-foot-left{min-width:0;display:flex;align-items:center;gap:14px}
.acq-count{flex:none;font-size:12.5px;color:var(--muted-text)}.acq-count b{color:var(--ink);font-weight:600}
.acq-notice{min-width:0;margin:0;font-size:12px;white-space:nowrap;overflow:hidden;text-overflow:ellipsis}
.acq-actions{flex:none;display:flex;gap:8px}
@keyframes acq-spin{to{transform:rotate(360deg)}}
/* A narrow window stacks the list over the detail and lets the body scroll:
the list keeps a usable capped height with its own scrollbar, and the editor
grows naturally below it instead of being squeezed into what is left. */
@media (max-width:760px){
 [data-model-import] fieldset{overflow:auto}
 .import-layout{display:block}
 .import-providers{max-height:160px;margin-bottom:12px}
 .acq-picker :deep(.ma-cols){flex-wrap:nowrap;flex-direction:column}
 .acq-picker :deep(.ma-list){flex:0 1 auto;align-self:stretch;width:100%;max-height:min(50vh,360px)}
 .acq-picker :deep(.ma-side){flex:0 0 auto;align-self:stretch;width:100%;min-height:320px}
}
@media (prefers-reduced-motion:reduce){.acq-icon .spin{animation:none}}
</style>
