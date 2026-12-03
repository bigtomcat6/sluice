// @vitest-environment jsdom
import {readFileSync} from 'node:fs';
import {expect,it} from 'vitest';
import {mount,flushPromises} from '@vue/test-utils';
import {defineComponent,h,ref} from 'vue';
import {acquiredLimits,buildImportDraft,catalogLimits,decodeCatalogPage,decodeDescribeResponse,decodePreviewPage,importDocument,listCatalog,parseLimitInput,prefillLimitSources,prefillLimits,prefilledLimit,resolveDefaultLimits,type CatalogItem,type CatalogItemDetails} from '../src/control/model-catalog-client';
import {useModelCatalog} from '../src/composables/useModelCatalog';
import type {ConfigDocument,RouterInstanceSpec} from '../src/control/config-client';
const base:ConfigDocument={router_version:6,revision:'a'.repeat(64),models:[{id:'saved',context_limit:1000,output_limit:100}],providers:[{protocol:'openai-chat',id:'p',preset:null,base_url:'https://p.invalid',cache_ttl_seconds:300,auth:{type:'api',has_key:true,key_hint:'safe'},models:[]}],links:[],schedules:[],groups:[],presets:[],max_concurrent_requests:32};
const item:CatalogItem={upstream_id:'vendor/new',suggested_id:'new',importable:true,conflict:false,ambiguous:false,name:null,context_limit:null,output_limit:null,declared_capabilities:{tools:null,vision:null,reasoning:null},source_metadata:{},list_price:null};
const page=(id='vendor/new',cursor:string|null=null)=>({provider:'p',config_revision:base.revision,status:'loaded',updated_at:'2026-10-28T00:00:00Z',items:[{...item,upstream_id:id}],next_cursor:cursor,total:2,truncated:false});
it('ModelImportPreservesExistingValues and DoesNotSelectRoute',()=>{const result=buildImportDraft(base,'p',[{item,id:'saved',context:2000,output:200}]);expect(result.models).toEqual([{id:'saved',context_limit:1000,output_limit:100}]);expect(result.providers[0].auth).toEqual({type:'keep'});expect(result.links).toEqual(base.links);expect(result).not.toHaveProperty("selections");expect(result.groups).toEqual([]);expect(base.providers[0].models).toEqual([])});
it('ModelImportMissingLimitsCannotApply and IDCollisionAndLongUpstream',()=>{expect(()=>buildImportDraft(base,'p',[{item,id:'new',context:null,output:null}])).toThrow();expect(()=>buildImportDraft(base,'p',[{item:{...item,upstream_id:'x'.repeat(257),importable:false},id:'new',context:1000,output:100}])).toThrow();expect(()=>buildImportDraft(base,'p',[{item,id:'new',context:100,output:101}])).toThrow();expect(()=>buildImportDraft(base,'p',[{item,id:'new',context:1000,output:100},{item:{...item,upstream_id:'other'},id:'new',context:1000,output:100}])).toThrow()});
it('ModelDeclaredCapabilityUnknown and whitelist',()=>{const p=decodeCatalogPage({...page(),secret:'SECRET'});expect(p.items[0].declared_capabilities.tools).toBeNull();expect(JSON.stringify(p)).not.toContain('SECRET');expect(()=>decodeCatalogPage({...page(),items:[{...item,declared_capabilities:{tools:'yes',vision:null,reasoning:null}}]})).toThrow()});
const details={source:'provider',context_window:0,max_input_tokens:null,max_output_tokens:0,input_modalities:[],output_modalities:['text'],tools:false,vision:null,reasoning:true,comparison:{status:'different',official_provider:'vendor',official_id:'vendor/new',differing_fields:['tools'],reference_source:'models.dev'}} as const;
it('ModelCatalogDetails optional strict decode preserves zero false and empty list without changing catalog fields',()=>{
 const decoded=decodeCatalogPage({...page(),items:[{...item,context_limit:4096,output_limit:512,details,source_metadata:{details:{source:'provider',status:'fresh',fetched_at:'2026-10-28T00:00:00Z'}}}]}).items[0]!;
 expect(decoded.details).toEqual(details);
 expect(decoded.context_limit).toBe(4096);expect(decoded.output_limit).toBe(512);expect(decoded.source_metadata.details?.source).toBe('provider');
 const old=decodeCatalogPage(page()).items[0]!;expect(Object.hasOwn(old,'details')).toBe(false);
 const missingField={...details,comparison:{status:'unknown',official_provider:null,official_id:null,differing_fields:[],reference_source:'models.dev'}};
 expect(()=>decodeCatalogPage({...page(),items:[{...item,details:{...missingField,source:'catalog'}}]})).toThrow();
 expect(()=>decodeCatalogPage({...page(),items:[{...item,details:{...details,context_window:-1}}]})).toThrow();
 expect(()=>decodeCatalogPage({...page(),items:[{...item,details:{...details,input_modalities:['x'.repeat(33)]}}]})).toThrow();
 expect(()=>decodeCatalogPage({...page(),items:[{...item,details:{...details,extra:true}}]})).toThrow();
 expect(()=>decodeCatalogPage({...page(),items:[{...item,details:{...details,comparison:{...details.comparison,status:'equal'}}}]})).toThrow();
});
it('ModelCatalogAcquiredLimits keep the provider total window and the input cap separate',()=>{
 const detailsOf=(over:Partial<CatalogItemDetails>={}):CatalogItemDetails=>({source:'provider',context_window:null,max_input_tokens:null,max_output_tokens:null,input_modalities:null,output_modalities:null,tools:null,vision:null,reasoning:null,comparison:{status:'unknown',official_provider:null,official_id:null,differing_fields:[],reference_source:'models.dev'},...over});
 const declared=acquiredLimits({...item,context_limit:128000,output_limit:8000,details:detailsOf({max_input_tokens:32000,max_output_tokens:4000})});
 // The total window is the config context (the gateway counts input plus
 // requested output against it); a max input is a different quantity and
 // never substitutes for a missing window, even when both are declared.
 expect(declared.context).toEqual({value:128000,source:'catalog',detail:null,reason:null,stale:false});
 expect(declared.input).toEqual({value:32000,source:'provider',detail:'max_input_tokens',reason:null,stale:false});
 expect(declared.output).toEqual({value:4000,source:'provider',detail:'max_output_tokens',reason:null,stale:false});
 const total=acquiredLimits({...item,context_limit:9000,details:detailsOf({context_window:128000})});
 expect(total.context).toEqual({value:128000,source:'provider',detail:'context_window',reason:null,stale:false});
 expect(total.input).toEqual({value:null,source:null,detail:null,reason:'missing',stale:false});
 const both=acquiredLimits({...item,context_limit:9000,details:detailsOf({context_window:128000,max_input_tokens:32000})});
 expect(both.context).toEqual({value:128000,source:'provider',detail:'context_window',reason:null,stale:false});
 expect(both.input).toEqual({value:32000,source:'provider',detail:'max_input_tokens',reason:null,stale:false});
 // Absent detail fields fall back to the catalog metadata for the same exact row.
 const catalog=acquiredLimits({...item,context_limit:64000,output_limit:4096,details:detailsOf()});
 expect(catalog.context).toEqual({value:64000,source:'catalog',detail:null,reason:null,stale:false});
 expect(catalog.input).toEqual({value:null,source:null,detail:null,reason:'missing',stale:false});
 expect(catalog.output).toEqual({value:4096,source:'catalog',detail:null,reason:null,stale:false});
 // An explicit zero is a real declaration, not a missing field; it blocks the fallback and cannot fill a positive limit.
 const zero=acquiredLimits({...item,context_limit:9999,output_limit:777,details:detailsOf({context_window:0,max_output_tokens:0})});
 expect(zero.context).toEqual({value:null,source:'provider',detail:'context_window',reason:'zero',stale:false});
 expect(zero.input).toEqual({value:null,source:null,detail:null,reason:'missing',stale:false});
 expect(zero.output).toEqual({value:null,source:'provider',detail:'max_output_tokens',reason:'zero',stale:false});
 // Staleness marks the source actually used, including a stale catalog field.
 const staleProvider=acquiredLimits({...item,details:detailsOf({max_input_tokens:32000})},true);
 expect(staleProvider.input).toMatchObject({value:32000,stale:true});
 expect(staleProvider.context).toEqual({value:null,source:null,detail:null,reason:'missing',stale:false});
 // An unusable zero for the total window never borrows the input cap.
 const zeroWindow=acquiredLimits({...item,context_limit:9999,details:detailsOf({context_window:0,max_input_tokens:32000})});
 expect(zeroWindow.context).toEqual({value:null,source:'provider',detail:'context_window',reason:'zero',stale:false});
 expect(zeroWindow.input).toEqual({value:32000,source:'provider',detail:'max_input_tokens',reason:null,stale:false});
 const staleCatalog=acquiredLimits({...item,context_limit:64000,source_metadata:{context_limit:{source:'catalog',status:'stale',fetched_at:'2026-10-28T00:00:00Z'}}});
 expect(staleCatalog.context).toMatchObject({value:64000,source:'catalog',stale:true});
 // Reference-only rows carry nothing to acquire.
 expect(acquiredLimits(referenceItem('vendor/ref','ref-model'))).toEqual({context:{value:null,source:null,detail:null,reason:'missing',stale:false},input:{value:null,source:null,detail:null,reason:'missing',stale:false},output:{value:null,source:null,detail:null,reason:'missing',stale:false}});
 // Prefill only a fresh total-window or output declaration; a catalog reference,
 // an input cap, a stale source or a zero still needs the explicit chip or manual entry.
 expect(prefilledLimit(acquiredLimits({...item,details:detailsOf({context_window:128000})}).context)).toBe(128000);
 expect(prefilledLimit(acquiredLimits({...item,details:detailsOf({max_output_tokens:4096})}).output)).toBe(4096);
 expect(prefilledLimit(acquiredLimits({...item,context_limit:9000}).context)).toBeNull();
 expect(prefilledLimit(acquiredLimits({...item,details:detailsOf({max_input_tokens:32000})}).context)).toBeNull();
 expect(prefilledLimit(acquiredLimits({...item,details:detailsOf({max_input_tokens:32000})}).input)).toBeNull();
 expect(prefilledLimit(acquiredLimits({...item,details:detailsOf({max_output_tokens:4096})},true).output)).toBeNull();
 expect(prefilledLimit(acquiredLimits({...item,details:detailsOf({context_window:0})}).context)).toBeNull();
 expect(prefilledLimit(undefined)).toBeNull();
 // Canonical models.dev values stay available beside a provider input cap.
 expect(catalogLimits({...item,context_limit:8192,output_limit:1024,details:detailsOf({max_input_tokens:64000})})).toEqual({
  context:{value:8192,source:'catalog',detail:null,reason:null,stale:false},
  input:{value:null,source:null,detail:null,reason:'missing',stale:false},
  output:{value:1024,source:'catalog',detail:null,reason:null,stale:false},
 });
 expect(catalogLimits({...item,details:detailsOf({context_window:128000})})).toEqual({
  context:{value:null,source:null,detail:null,reason:'missing',stale:false},
  input:{value:null,source:null,detail:null,reason:'missing',stale:false},
  output:{value:null,source:null,detail:null,reason:'missing',stale:false},
 });
 expect(catalogLimits({...item,context_limit:8192,source_metadata:{context_limit:{source:'catalog',status:'stale',fetched_at:'2026-10-28T00:00:00Z'}}}).context).toMatchObject({value:8192,source:'catalog',stale:true});
 // A duplicate upstream row keeps Core's first declaration but must not borrow
 // provider or catalog values; the GUI defaults still apply so the row saves.
 expect(prefillLimitSources({...item,conflict:true,details:detailsOf({context_window:128000,max_output_tokens:4096})})).toEqual({context:{value:null,source:'default'},output:{value:null,source:'default'}});
 expect(prefillLimits({...item,conflict:true,details:detailsOf({context_window:128000,max_output_tokens:4096})})).toEqual({context:128000,output:32000});
 expect(prefillLimits({...item,details:detailsOf({context_window:128000,max_output_tokens:4096})})).toEqual({context:128000,output:4096});
});
it('ModelImportInputCapMaterializesOnlyWhenExplicitlyApplied',()=>{
 const detailsOf=(over:Partial<CatalogItemDetails>={}):CatalogItemDetails=>({source:'provider',context_window:null,max_input_tokens:null,max_output_tokens:null,input_modalities:null,output_modalities:null,tools:null,vision:null,reasoning:null,comparison:{status:'unknown',official_provider:null,official_id:null,differing_fields:[],reference_source:'models.dev'},...over});
 const row={...item,upstream_id:'vendor/new',suggested_id:'new',details:detailsOf({max_input_tokens:64000})};
 const withoutInput=importDocument(base,'p',[{item:row,id:'new',context:100000,output:10000}]);
 expect(withoutInput.providers[0]!.models[0]!).not.toHaveProperty('spec');
 // An explicit input cap materializes the instance spec from the values being
 // imported and the effective capabilities; it never changes the global model.
 const imported=importDocument(base,'p',[{item:row,id:'new',context:100000,output:10000,input:64000}]);
 expect(imported.models.find(m=>m.id==='new')).toEqual({id:'new',context_limit:100000,output_limit:10000});
 expect(imported.providers[0]!.models[0]!).toEqual({model:'new',upstream:'vendor/new',declared_capabilities:{tools:null,images:null,reasoning:null},spec:{context_limit:100000,output_limit:10000,tools:true,input_limit:64000}});
 expect(buildImportDraft(base,'p',[{item:row,id:'new',context:100000,output:10000,input:64000}]).router_version).toBe(7);
 // The cap must be a positive safe integer within the instance context.
 expect(()=>importDocument(base,'p',[{item:row,id:'new',context:1000,output:100,input:1001}])).toThrow();
 expect(()=>importDocument(base,'p',[{item:row,id:'new',context:1000,output:100,input:0}])).toThrow();
 expect(()=>importDocument(base,'p',[{item:row,id:'new',context:1000,output:100,input:1.5}])).toThrow();
 // An existing saved spec keeps its context and capabilities; only the input cap changes.
 const saved:ConfigDocument=JSON.parse(JSON.stringify(base));
 saved.models.push({id:'saved2',context_limit:2000,output_limit:200,capabilities:{tools:false}});
 saved.providers[0]!.models.push({model:'saved2',upstream:'vendor/new',declared_capabilities:{tools:null,images:null,reasoning:null},spec:{context_limit:1500,output_limit:150,tools:true,images:true}});
 const existing=importDocument(saved,'p',[{item:row,id:'saved2',context:2000,output:200,input:1000}]);
 expect(existing.providers[0]!.models.find(m=>m.model==='saved2')!.spec).toEqual({context_limit:1500,output_limit:150,tools:true,images:true,input_limit:1000});
 expect(()=>importDocument(saved,'p',[{item:row,id:'saved2',context:2000,output:200,input:1501}])).toThrow();
});
it('ModelCatalogList rejects a page for another provider account',async()=>{await expect(listCatalog({baseUrl:'',token:'',signal:new AbortController().signal,fetch:async()=>new Response(JSON.stringify({...page(),provider:'other'}))},'p')).rejects.toThrow()});
it('ModelImportInputCap leaves images unset for the refreshed upstream answer',()=>{
 const cases=JSON.parse(readFileSync('../../tests/fixtures/image-capability-import-specs.json','utf8')) as {global:boolean|null;declared:boolean|null;spec:RouterInstanceSpec}[];
 for (const {global,declared,spec} of cases) {
  const saved:ConfigDocument={...base,models:[{...base.models[0]!,capabilities:{images:global}}],providers:[{...base.providers[0]!,models:[{model:'saved',upstream:item.upstream_id,declared_capabilities:{images:declared}}]}]};
  const put=buildImportDraft(saved,'p',[{item,id:'saved',context:null,output:null,input:500}]);
  expect(put.providers[0]!.models[0]!.spec).toEqual(spec);
  expect(put.providers[0]!.models[0]!.spec).not.toHaveProperty('images');
 }
});
it('ModelCatalogReferenceSelection resets rows and ignores a late prior selection',async()=>{
 let release!:(value:Response)=>void;const urls:string[]=[];
 const identity=ref('epoch/'+base.revision),provider=ref('p'),reference=ref<string|null>(null);
 let flow!:ReturnType<typeof useModelCatalog>;
 const fetch=async(url:string)=>{urls.push(url);const selected=new URL(url).searchParams.get('catalog_provider');
  if(selected==='deepseek')return new Promise<Response>(r=>release=r);
  const items=selected==='openrouter'?[referenceItem('ref/model','ref-model')]:[{...item,upstream_id:'live/model'}];
  return new Response(JSON.stringify({...page(items[0]!.upstream_id,'next'),items,...(selected?{list_source:'models.dev',reference_provider:selected,reference_updated_at:'2026-10-28T00:00:05Z',reference_version:'v2',reference_providers:[{id:'deepseek',name:'DeepSeek'},{id:'openrouter',name:'OpenRouter'}]}:{})}))};
 const w=mount(defineComponent({setup(){flow=useModelCatalog(provider,identity,fetch,reference);return()=>h('div')}}));
 await flushPromises();
 expect(flow.items.value.map(row=>row.upstream_id)).toEqual(['live/model']);expect(urls[0]).not.toContain('catalog_provider');
 reference.value='deepseek';await flushPromises();expect(urls[1]).toContain('catalog_provider=deepseek');expect(flow.items.value).toEqual([]);expect(flow.cursor.value).toBeNull();
 reference.value='openrouter';await flushPromises();
 expect(urls[2]).toContain('catalog_provider=openrouter');expect(flow.items.value.map(row=>row.upstream_id)).toEqual(['ref/model']);
 expect(flow.listSource.value).toBe('models.dev');expect(flow.referenceVersion.value).toBe('v2');expect(flow.cursor.value).toBe('next');
 release(new Response(JSON.stringify(referencePage({items:[{...item,upstream_id:'late/model'}]}))));
 await flushPromises();expect(flow.items.value.map(row=>row.upstream_id)).toEqual(['ref/model']);expect(flow.cursor.value).toBe('next');
 w.unmount();
});
it('ModelCatalogReferenceSelection clears a prior list error before the next source',async()=>{
 let first=true;const identity=ref('epoch/'+base.revision),provider=ref('p'),reference=ref<string|null>(null);
 let flow!:ReturnType<typeof useModelCatalog>;
 const w=mount(defineComponent({setup(){flow=useModelCatalog(provider,identity,async()=>{if(first){first=false;return new Response('',{status:500})}return new Response(JSON.stringify(referencePage({items:[referenceItem('ref/model','ref-model')]})))},reference);return()=>h('div')}}));
 await flushPromises();expect(flow.error.value).toContain('获取失败');
 reference.value='openrouter';await flushPromises();
 expect(flow.error.value).toBe('');expect(flow.items.value.map(row=>row.upstream_id)).toEqual(['ref/model']);
 w.unmount();
});
it('ModelCatalogMidPageSourceChange resets accumulation, cursor and source identity',async()=>{
 let call=0;const identity=ref('epoch/'+base.revision),provider=ref('p'),reference=ref<string|null>('openrouter');
 let flow!:ReturnType<typeof useModelCatalog>;
 const w=mount(defineComponent({setup(){flow=useModelCatalog(provider,identity,async()=>{call++;
  const body=call===1?referencePage({list_source:'models.dev',reference_version:'models.dev-v1',items:[referenceItem('first','first-model')],next_cursor:'c1'}):referencePage({list_source:'opendesign-plugin',reference_version:'0.1.13+commit397da020de21218dd01916cc22500d8b92a17007',reference_updated_at:null,items:[referenceItem('second','second-model')],next_cursor:'c2'});
  return new Response(JSON.stringify(body));});return()=>h('div')}}));
 await flushPromises();await flow.next();
 expect(flow.items.value.map(row=>row.upstream_id)).toEqual(['second']);expect(flow.cursor.value).toBe('c2');
 expect(flow.listSource.value).toBe('opendesign-plugin');expect(flow.referenceVersion.value).toContain('0.1.13');expect(flow.referenceUpdatedAt.value).toBeNull();
 w.unmount();
});
it('ModelCatalogProviderRefreshFailure keeps the reference fallback and the prominent error until a real provider success',async()=>{
 let post=0;const identity=ref('epoch/'+base.revision),provider=ref('p'),reference=ref<string|null>(null);
 let flow!:ReturnType<typeof useModelCatalog>;
 const fetch=async(_url:string,init:{method:string})=>{if(init.method==='POST'){post++;return post===1?new Response('',{status:401}):new Response(JSON.stringify({provider:'p',config_revision:base.revision,status:'loaded',updated_at:'2026-10-30T00:00:00Z',total:1}))}
  return new Response(JSON.stringify(post>0?{...referencePage({items:[referenceItem('ref/model','ref-model')]}),updated_at:post>1?'2026-10-30T00:00:00Z':'2026-10-28T00:00:00Z'}:{...page(),list_source:'provider',reference_updated_at:'2026-10-28T00:00:00Z',reference_version:'v1',reference_providers:[{id:'openrouter',name:'OpenRouter'}]}))};
 const w=mount(defineComponent({setup(){flow=useModelCatalog(provider,identity,fetch,reference);return()=>h('div')}}));
 await flushPromises();flow.refreshProvider();await flushPromises();
 expect(post).toBe(1);expect(flow.refreshError.value).toContain('401');expect(flow.items.value.map(row=>row.upstream_id)).toEqual(['ref/model']);
 expect(flow.updatedAt.value).toBe('2026-10-28T00:00:00Z');expect(flow.referenceProvider.value).toBe('openrouter');
 reference.value='openrouter';await flushPromises();expect(flow.items.value.map(row=>row.upstream_id)).toEqual(['ref/model']);
 expect(flow.refreshError.value).toContain('401');
 flow.refreshProvider();await flushPromises();
 expect(post).toBe(2);expect(flow.refreshError.value).toBe('');expect(flow.updatedAt.value).toBe('2026-10-30T00:00:00Z');
 w.unmount();
});
it('ModelCatalogList accepts live rows on any selection but rejects fallback rows for another selection',async()=>{
 const options=(raw:unknown)=>({baseUrl:'',token:'',signal:new AbortController().signal,fetch:async()=>new Response(JSON.stringify(raw))});
 const live={...referencePage({list_source:'provider',reference_provider:null,items:[item]})};
 await expect(listCatalog(options(live),'p',undefined,'openrouter')).resolves.toMatchObject({list_source:'provider',items:[item]});
 await expect(listCatalog(options(referencePage({reference_provider:'deepseek'})),'p',undefined,'openrouter')).rejects.toThrow();
 await expect(listCatalog(options(referencePage({list_source:'opendesign-plugin',reference_provider:null})),'p',undefined,'openrouter')).rejects.toThrow();
});
const referenceItem=(upstream:string,suggested:string):CatalogItem=>({...item,upstream_id:upstream,suggested_id:suggested,context_limit:null,output_limit:null,source_metadata:{upstream_id:{source:'catalog',status:'fresh',fetched_at:'2026-10-28T00:00:00Z'}}});
const referencePage=(over:Record<string,unknown>={})=>({...page(),list_source:'models.dev',reference_provider:'openrouter',reference_updated_at:'2026-10-28T00:00:00Z',reference_version:'models-dev-rev',reference_providers:[{id:'openrouter',name:'OpenRouter'},{id:'deepseek',name:'DeepSeek'}],items:[referenceItem('vendor/ref','ref-model')],...over});
it('ModelCatalogReferenceFields decode optional oldserver pages and bounded reference identities',()=>{
 const old=decodeCatalogPage(page());
 expect(old.list_source).toBeNull();expect(old.reference_provider).toBeNull();expect(old.reference_updated_at).toBeNull();expect(old.reference_version).toBeNull();expect(old.reference_providers).toEqual([]);
 const full=decodeCatalogPage(referencePage());
 expect(full.list_source).toBe('models.dev');expect(full.reference_provider).toBe('openrouter');expect(full.reference_updated_at).toBe('2026-10-28T00:00:00Z');expect(full.reference_version).toBe('models-dev-rev');expect(full.reference_providers).toEqual([{id:'openrouter',name:'OpenRouter'},{id:'deepseek',name:'DeepSeek'}]);
 expect(full.items[0]?.details).toBeUndefined();expect(full.items[0]?.context_limit).toBeNull();expect(full.items[0]?.output_limit).toBeNull();expect(full.items[0]?.list_price).toBeNull();expect(full.items[0]?.declared_capabilities).toEqual({tools:null,vision:null,reasoning:null});expect(full.items[0]?.source_metadata.upstream_id?.source).toBe('catalog');
 expect(()=>decodeCatalogPage(referencePage({items:[{...item,source_metadata:{upstream_id:{source:'provider',status:'fresh',fetched_at:'2026-10-28T00:00:00Z'}}}]}))).toThrow();
 expect(decodeCatalogPage(referencePage({list_source:'provider'})).list_source).toBe('provider');
 expect(decodeCatalogPage(referencePage({list_source:'opendesign-plugin',reference_updated_at:null,reference_version:'0.1.13+commit397da020de21218dd01916cc22500d8b92a17007',reference_providers:[]})).reference_version).toBe('0.1.13+commit397da020de21218dd01916cc22500d8b92a17007');
 expect(()=>decodeCatalogPage(referencePage({list_source:'other'}))).toThrow();
 expect(()=>decodeCatalogPage(referencePage({reference_provider:'../bad'}))).toThrow();
 expect(()=>decodeCatalogPage(referencePage({reference_updated_at:'yesterday'}))).toThrow();
 expect(()=>decodeCatalogPage(referencePage({reference_version:'x'.repeat(129)}))).toThrow();
 expect(()=>decodeCatalogPage(referencePage({reference_providers:[{id:'a',name:'A'},{id:'a',name:'B'}]}))).toThrow();
 expect(()=>decodeCatalogPage(referencePage({reference_providers:[{id:'a',name:'A',extra:true}]}))).toThrow();
 expect(()=>decodeCatalogPage(referencePage({reference_providers:Array.from({length:513},(_,i)=>({id:'p'+i,name:'P'+i}))}))).toThrow();
});
it('ModelCatalogList sends the selected modelsdev provider with every page and validates it first',async()=>{
 const urls:string[]=[];
 const options={baseUrl:'http://control',token:'',signal:new AbortController().signal,fetch:async(url:string)=>{urls.push(url);const selected=new URL(url).searchParams.get('catalog_provider');return new Response(JSON.stringify(referencePage({reference_provider:selected??'openrouter'})))}};
 await listCatalog(options,'p',undefined,'openrouter');
 const first=new URL(urls[0]!);expect(first.searchParams.get('catalog_provider')).toBe('openrouter');expect(first.searchParams.get('limit')).toBe('50');
 await listCatalog(options,'p','cursor-1','deepseek');
 const second=new URL(urls[1]!);expect(second.searchParams.get('cursor')).toBe('cursor-1');expect(second.searchParams.get('catalog_provider')).toBe('deepseek');
 await expect(listCatalog(options,'p',undefined,'../bad')).rejects.toThrow();expect(urls).toHaveLength(2);
});
it('ModelImportPagedSelection keeps rows and rejects LateResults and 409',async()=>{let calls=0;let release!:(v:Response)=>void;const identity=ref('epoch/'+base.revision),provider=ref('p');let flow!:ReturnType<typeof useModelCatalog>;const w=mount(defineComponent({setup(){flow=useModelCatalog(provider,identity,async()=>{calls++;if(calls===3)return new Promise<Response>(r=>release=r);if(calls===4)return new Response('',{status:409});return new Response(JSON.stringify(page(calls===1?'first':'second',calls===1?'next':null)))});return()=>h('div')}}));await flushPromises();await flow.next();expect(flow.items.value.map(x=>x.upstream_id)).toEqual(['first','second']);const pending=flow.reload();await flushPromises();identity.value='newEpoch/'+base.revision;await flushPromises();expect(flow.updatedAt.value).toBeNull();expect(flow.status.value).toBe('not_loaded');release(new Response(JSON.stringify(page('stale'))));await pending;expect(flow.items.value).toEqual([]);expect(flow.error.value).toContain('变化');w.unmount()});
it('ModelImportDrawer treats arbitrary upstream IDs as data and fills defaults without explicit limits',async()=>{
 const {default:Drawer}=await import('../src/components/ModelImportDrawer.vue');const known={...item,upstream_id:'__proto__',suggested_id:'safe',context_limit:8192,output_limit:512};
 const w=mount(Drawer,{props:{base,identity:'epoch/'+base.revision,busy:false,available:true,message:'',fetch:async()=>new Response(JSON.stringify({...page(),items:[known]}))}});await flushPromises();
 expect(w.findAll('article input[type="checkbox"]')).toHaveLength(1);await w.get('article input[type="checkbox"]').setValue(true);
 await w.get('[data-model-row="__proto__"]').trigger('click');await flushPromises();
 const apply=w.findAll('button').find(b=>b.text()==='导入')!;
 // No provider declaration and no catalog match: the task-B defaults make the
 // row immediately importable, and both fields are labelled 默认.
 expect(apply.attributes('disabled')).toBeUndefined();
 expect(w.get<HTMLInputElement>('[data-limit="context"]').element.value).toBe(String(128000));
 expect(w.get<HTMLInputElement>('[data-limit="output"]').element.value).toBe(String(32000));
 expect(w.get('[data-limit-origin="context"]').text()).toBe('默认');
 expect(w.get('[data-limit-origin="output"]').text()).toBe('默认');
 await w.get('form').trigger('submit');expect(w.emitted('save')).toHaveLength(1);const saved=w.emitted('save')![0][0] as ConfigDocument;expect(saved.models.find(m=>m.id==='safe')?.context_limit).toBe(128000);expect(saved.models.find(m=>m.id==='safe')?.output_limit).toBe(32000);expect(saved.links).toEqual(base.links);expect(Object.hasOwn(Object.prototype,'item')).toBe(false);w.unmount();
});
it('ModelCatalogOutputDefaulted labels a synthesized output as default and uses the effective context',()=>{
 const source={source:'catalog' as const,status:'fresh' as const,fetched_at:'2026-10-28T00:00:00Z'};
 const synthesized={...item,context_limit:8192,output_limit:8192,catalog_match:'exact' as const,source_metadata:{context_limit:source,output_limit:source}};
 const pageDefaulted=decodeCatalogPage({...page(),output_defaulted:true,items:[synthesized]});
 expect(pageDefaulted.output_defaulted).toBe(true);expect(pageDefaulted.items[0]!.output_defaulted).toBe(true);
 expect(prefillLimitSources(pageDefaulted.items[0]!)).toEqual({context:{value:8192,source:'catalog'},output:{value:null,source:'default'}});
 expect(prefillLimits(pageDefaulted.items[0]!)).toEqual({context:8192,output:8192});
 expect(catalogLimits(pageDefaulted.items[0]!).output.value).toBeNull();
 // False and absent are both real catalog values.
 for(const flag of [false,undefined]){
  const decodedPage=decodeCatalogPage({...page(),...(flag===undefined?{}:{output_defaulted:flag}),items:[{...synthesized}]});
  expect(decodedPage.items[0]!.output_defaulted).toBe(flag);
  expect(prefillLimitSources(decodedPage.items[0]!)).toEqual({context:{value:8192,source:'catalog'},output:{value:8192,source:'catalog'}});
 }
 // A page flag applies only where the item did not state its own decision.
 const itemFalse=decodeCatalogPage({...page(),output_defaulted:true,items:[{...synthesized,output_defaulted:false}]});
 expect(itemFalse.items[0]!.output_defaulted).toBe(false);
 expect(()=>decodeCatalogPage({...page(),output_defaulted:'yes',items:[synthesized]})).toThrow();
 expect(()=>decodeCatalogPage({...page(),items:[{...synthesized,output_defaulted:1}]})).toThrow();
});
it('ModelDescribeOutputDefaulted decodes both item and top-level flags compatibly',()=>{
 const itemOf=(over:Record<string,unknown>={})=>({id:'gpt-5',context_limit:8192,output_limit:8192,match:'exact',...over});
 expect(decodeDescribeResponse({items:[itemOf({output_defaulted:true})]})).toMatchObject({items:[{outputDefaulted:true}]});
 expect(decodeDescribeResponse({items:[itemOf()],output_defaulted:true})).toMatchObject({outputDefaulted:true});
 expect(decodeDescribeResponse({items:[itemOf({output_defaulted:false})],output_defaulted:true}).items[0]!.outputDefaulted).toBe(false);
 expect(decodeDescribeResponse({items:[itemOf()]})).not.toHaveProperty('outputDefaulted');
 expect(()=>decodeDescribeResponse({items:[itemOf({output_defaulted:'yes'})]})).toThrow();
 expect(()=>decodeDescribeResponse({items:[itemOf({extra:true})]})).toThrow();
});
it('ModelLimitShorthand parses k and M as decimal multiples and rejects invalid text',()=>{
 expect(parseLimitInput('128000')).toBe(128000);
 expect(parseLimitInput('128k')).toBe(128000);
 expect(parseLimitInput('1M')).toBe(1000000);
 expect(parseLimitInput(' 1m ')).toBe(1000000);
 expect(parseLimitInput('1.5k')).toBe(1500);
 expect(parseLimitInput('abc')).toBeNull();
 expect(parseLimitInput('0')).toBeNull();
 expect(parseLimitInput('-1')).toBeNull();
 expect(parseLimitInput('1.5')).toBeNull();
 expect(parseLimitInput('')).toBeNull();
 const source={source:'catalog' as const,status:'fresh' as const,fetched_at:'2026-10-28T00:00:00Z'};
 const onlyContext={...item,context_limit:8192,output_limit:null,catalog_match:'exact' as const,source_metadata:{context_limit:source}};
 expect(resolveDefaultLimits(prefillLimits(onlyContext).context,null)).toEqual({context:8192,output:8192,outputDefaulted:true});
});
it('ModelPreviewOutputDefaulted applies the page flag to preview items',()=>{
 const source={source:'catalog' as const,status:'fresh' as const,fetched_at:'2026-10-28T00:00:00Z'};
 const synthesized={...item,context_limit:8192,output_limit:8192,catalog_match:'exact' as const,source_metadata:{context_limit:source,output_limit:source}};
 const preview=decodePreviewPage({status:'loaded',items:[synthesized],total:1,truncated:false,output_defaulted:true});
 expect(preview.output_defaulted).toBe(true);
 expect(preview.items[0]!.output_defaulted).toBe(true);
 expect(prefillLimits(preview.items[0]!)).toEqual({context:8192,output:8192});
 const real=decodePreviewPage({status:'loaded',items:[synthesized],total:1,truncated:false,output_defaulted:false});
 expect(prefillLimitSources(real.items[0]!).output).toEqual({value:8192,source:'catalog'});
 expect(()=>decodePreviewPage({status:'loaded',items:[synthesized],total:1,truncated:false,output_defaulted:'yes'})).toThrow();
});
it('ModelPrefillFallsThroughProviderZeroToTheDefaultCappedByProviderContext',()=>{
 const itemWithZeroOutput={...item,context_limit:null,output_limit:null,catalog_match:'exact' as const,details:{source:'provider' as const,context_window:8192,max_input_tokens:null,max_output_tokens:0,input_modalities:null,output_modalities:null,tools:null,vision:null,reasoning:null,comparison:{status:'unknown' as const,official_provider:null,official_id:null,differing_fields:[],reference_source:'models.dev' as const}}};
 const sources=prefillLimitSources(itemWithZeroOutput);
 expect(sources.context).toEqual({value:8192,source:'provider'});
 expect(sources.output).toEqual({value:null,source:'default'});
 expect(prefillLimits(itemWithZeroOutput)).toEqual({context:8192,output:8192});
});
