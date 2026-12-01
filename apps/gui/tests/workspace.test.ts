// @vitest-environment jsdom
import { afterEach, expect, it, vi } from "vitest";
import { flushPromises, mount } from "@vue/test-utils";
import Providers from "../src/pages/Providers.vue";
import Models from "../src/pages/Models.vue";
import Requests from "../src/pages/Requests.vue";
import App from "../src/App.vue";
import { decodeConfig } from "../src/control/config-client";
import { configFixture } from "./config-fixture";
import { providersHarness } from "./routing/policy-harness";
import { fakeControl, fixture } from "./fake-control";
import { fakeCore, coreState } from "./fake-core";
import { requestFixture } from "./control/test-fixtures";
const mounted: ReturnType<typeof mount>[] = [];
afterEach(() => { mounted.splice(0).forEach(w => w.unmount()); vi.restoreAllMocks(); localStorage.clear(); document.documentElement.removeAttribute("data-theme"); document.documentElement.removeAttribute("data-density"); });
it("filters configured models by name and provider and preserves reference deletion guards", async () => {
 const w=mount(Models,{props:{document:decodeConfig(configFixture()),disabled:false}});mounted.push(w);
 await w.get('[aria-label="搜索模型"]').setValue('大模型');
 expect(w.findAll('[data-model-row]')).toHaveLength(1);
 await w.get('[data-model-row="big"]').trigger('click');
 expect(w.get('[data-delete-model="big"]').attributes('disabled')).toBeDefined();
 await w.get('[aria-label="按 AI 服务筛选"]').setValue('b');expect(w.findAll('[data-model-row]')).toHaveLength(0);
 await w.get('[aria-label="搜索模型"]').setValue('');expect(w.findAll('[data-model-row]').map(r=>r.attributes('data-model-row'))).toContain('small');
 await w.get('[data-model-row="small"]').trigger('click');
 await w.get('[data-edit-model="small"]').trigger('click');expect(w.emitted('edit')?.[0]).toEqual(['small']);
});
it("selects real service details, resets removed selection and never claims stale credentials are connected", async () => {
 const doc=decodeConfig(configFixture()),s=fixture();s.providers[0].credential_state='locally_available';
 const w=mount(Providers,{props:{document:doc,snapshot:s,disabled:false,connected:true}});mounted.push(w);
 await w.get('[data-provider-select="b"]').trigger('click');expect(w.get('[data-provider-detail]').text()).toContain('环境变量 CORE_KEY');
 await w.setProps({document:{...doc,providers:doc.providers.filter(p=>p.id!=='b')},connected:false});
 expect(w.find('[data-provider-detail]').exists()).toBe(false);
 await w.get('[data-provider-select="a"]').trigger('click');
 expect(w.get('[data-provider-detail]').text()).toContain('凭据状态未知');
 expect(w.get('[data-provider-detail]').text()).not.toContain('连接正常');
 expect(w.find('[data-edit-provider="a"]').exists()).toBe(true);
});
it("filters actual failed requests without losing truncation or null usage", async () => {
 const s=fixture();s.recent_requests=[requestFixture(1),{...requestFixture(2),status:'failed',error_code:'upstream_timeout',usage:{cached_tokens:null,prompt_tokens:null,output_tokens:null,state:null}}];s.truncated.requests=true;
 const w=mount(Requests,{props:{snapshot:s}});mounted.push(w);
 await w.get('[data-segment-value="failed"]').trigger('click');expect(w.findAll('[data-request]')).toHaveLength(1);expect(w.text()).toContain('已截断');expect(w.text()).toContain('未提供 / 未提供 / 未提供');
 await w.get('[data-request]').trigger('keydown',{key:'Enter'});expect(w.get('[data-detail]').text()).toContain(s.recent_requests[1].request_id);
});
function app(previewPath="/fixture/global/opencode.json"){const core=fakeCore(),control=fakeControl(),original=core.ipc.invoke;core.ipc.invoke=async(command,args)=>{if(command==='opencode_preview'){core.calls.push({command,args});return{id:42,path:previewPath,lines:['+ sluice']};}return original(command,args);};const w=mount(App,{props:{transport:control.transport,coreIpc:core.ipc,settingsInvoke:async(command)=>command==='settings_get'?{router_path:'/fake/router',config_path:null,state_dir:null,auto_start_core:false}:command==='autostart_status'?false:{ router_source: "custom", effective_router_path: "/fake/router", router_available: true,config_path:'/fake/config',state_dir:'/fake/state',control_addr:'127.0.0.1:8788',token:'ok',config_error:null},trayIpc:{update:async()=>{},listen:async()=>()=>{}}}});mounted.push(w);return{w,core,control};}


it("confirmation preserves the identity of a JSON filename containing an invisible character", async () => {
 const {w}=app("/fixture/router\u200b.json");await flushPromises();
 await w.get('[data-page="应用连接"]').trigger('click');await flushPromises();
 await w.get('[data-app-prepare]').trigger('click');await flushPromises();
 expect(w.get('[role="dialog"] code').text()).toBe("/fixture/router\\u200b.json");
});

function groupApp() {
 const snap=fixture();
 const control=fakeControl(snap), original=control.transport.fetch, settingsCalls:{command:string;args?:Record<string,unknown>}[]=[];
 let putBody:any=null, releasePut!: (response:Response)=>void;
 const put=new Promise<Response>(resolve=>{releasePut=resolve});
 control.transport.fetch=async(url,init)=>{
  if(url.endsWith('/config')&&init.method==='GET'){const response=await original(url,init);const doc=await (response as Response).json();doc.groups=[{id:'auto',name:'自动选择',kind:'failover',members:[{provider:'a'},{provider:'b'}]}];return new Response(JSON.stringify(doc));}
  if(url.endsWith('/config')&&init.method==='PUT'){putBody=JSON.parse(init.body!);return put;}
  return original(url,init);
 };
 const core=fakeCore(coreState({kind:'running'}));
 const settingsInvoke=async(command:string,args?:Record<string,unknown>)=>{
  settingsCalls.push({command,args});
  if(command==='settings_get')return{router_path:'/fake/router',config_path:null,state_dir:null,auto_start_core:false};
  if(command==='autostart_status')return false;
  if(command==='settings_inspect')return{router_source:'custom',effective_router_path:'/fake/router',router_available:true,config_path:'/fake/config',state_dir:'/fake/state',control_addr:null,config_error:null,token:'ok'};
  if(command==='settings_set'||command==='autostart_set')return undefined;
  return undefined;
 };
 const w=mount(App,{props:{transport:control.transport,coreIpc:core.ipc,settingsInvoke,trayIpc:{update:async()=>{},listen:async()=>()=>{}}}});mounted.push(w);
 return {w,core,control,settingsCalls,put:()=>putBody,releasePut,snap};
}
async function connectionAction(w: ReturnType<typeof mount>, label: string) {
 const previousPage=w.find('nav [aria-current="page"]').attributes('data-page');
 await w.get('[data-services-entry]').trigger('click'); await flushPromises();
 const button=w.get('[data-service-core]').findAll('button').find(b=>b.text()===label)!;
 await button.trigger('click'); await flushPromises();
 if(previousPage){await w.get(`[data-page="${previousPage}"]`).trigger('click');await flushPromises();}
}
async function openGroupDraft(x:ReturnType<typeof groupApp>){
 await flushPromises();
 await x.w.get('[data-page="提供商"]').trigger('click');await flushPromises();
 await x.w.get('[data-provider-tab="groups"]').trigger('click');await flushPromises();
 await x.w.get('[data-group-select="auto"]').trigger('click');await flushPromises();
 await x.w.get('[data-edit-group="auto"]').trigger('click');await flushPromises();
 await x.w.get('[data-group-name]').setValue('自动选择 2');await flushPromises();
}

it("application page uses real preview/write IPC only after explicit confirmation and retains one stream",async()=>{
 const {w,core,control}=app();await flushPromises();await w.get('[data-page="应用连接"]').trigger('click');await flushPromises();
 expect(w.text()).toContain('没有接入');expect(core.calls.some(c=>c.command==='opencode_write')).toBe(false);
 await w.get('[data-app-prepare]').trigger('click');await flushPromises();
 const dialog=w.get('[role="dialog"]').text();
 expect(dialog).toContain('+ sluice');
 expect(dialog).toContain('model、small_model、agent/agents');
 expect(dialog).toContain('保留旧 provider');
 expect(dialog).not.toContain('不修改 agent');
 expect(core.calls.some(c=>c.command==='opencode_write')).toBe(false);
 await w.get('[role="dialog"]').findAll('button').find(b=>b.text()==='写入')!.trigger('click');await flushPromises();
 expect(core.calls.filter(c=>c.command==='opencode_write')).toEqual([{command:'opencode_write',args:{id:42}}]);expect(control.calls.filter(c=>c.url.endsWith('/events'))).toHaveLength(1);
});

it("navigates to the independent OpenCode config page without changing the legacy integrate action",async()=>{
 const {w,core}=app(); await flushPromises(); await w.get('[data-page="应用连接"]').trigger('click'); await flushPromises();
 await w.get('[data-app-configure]').trigger('click'); await flushPromises();
 expect(w.get('h1').text()).toContain('OpenCode 配置'); expect(w.find('[data-opencode-choice-required]').exists()).toBe(true);
 expect(core.calls.some(c=>c.command==='opencode_config_read')).toBe(false);
 await w.get('[data-page="应用连接"]').trigger('click'); await flushPromises(); expect(w.find('[data-app-prepare]').exists()).toBe(true);
});

// A stub keeps this page-level regression on the page's side of the contract:
// it passes the requested id as `openGroupId` and clears it when `opened-group`
// arrives, regardless of how the child renders the dialog. The 组 tab's own
// suite covers that rendering.
const groupsStub = {
  name: "GroupsTab",
  props: { openGroupId: { type: String, default: "" } },
  emits: ["opened-group", "navigate-route"],
  template: `<div data-groups-stub :data-open-group="openGroupId"></div>`,
};

// Spec §3: a 时段 detail names the groups it feeds, not routes. Its group tag
// must move the page to the 组 tab and open that group's detail there; the id
// never travels as a route, and a later tab visit must not return to it. The
// target group is deliberately unreachable from any route, so a route
// navigation would have no row to reveal.
it("opens the named group in the groups tab from a schedule detail without navigating a route", async () => {
 const x=providersHarness(wire=>{
  wire.groups=[{id:'picker',name:'时段所属',kind:'rules',rules:[{id:'r1',if:'peak',then:{provider:'a'}}],else:{provider:'b'}}];
  wire.links[0].model='small'; wire.links[0].route=[];
 }, {}, {}, { global: { stubs: { GroupsTab: groupsStub } } });
 mounted.push(x.wrapper); await flushPromises();
 await x.wrapper.get('[data-provider-tab="groups"]').trigger('click'); await flushPromises();
 expect(x.wrapper.get('[data-open-group]').attributes('data-open-group')).toBe('');
 await x.wrapper.get('[data-provider-tab="schedules"]').trigger('click'); await flushPromises();
 await x.wrapper.get('[data-schedule-select="peak"]').trigger('click'); await flushPromises();
 await x.wrapper.get('[data-jump-group="picker"]').trigger('click'); await flushPromises();
 expect(x.wrapper.get('[data-provider-tab="groups"]').attributes('aria-selected')).toBe('true');
 expect(x.wrapper.get('[data-open-group]').attributes('data-open-group')).toBe('picker');
 expect(x.navigated).toEqual([]);
 x.wrapper.findComponent({ name: "GroupsTab" }).vm.$emit("opened-group"); await flushPromises();
 // The request clears only through the child's own acknowledgement; switching
 // away and back does not resurrect it.
 expect(x.wrapper.get('[data-open-group]').attributes('data-open-group')).toBe('');
 await x.wrapper.get('[data-provider-tab="schedules"]').trigger('click'); await flushPromises();
 await x.wrapper.get('[data-provider-tab="groups"]').trigger('click'); await flushPromises();
 expect(x.wrapper.get('[data-open-group]').attributes('data-open-group')).toBe('');
});

it("embeds group and schedule management in the AI service page without a new navigation destination", async () => {
 const snap=fixture();
 const control=fakeControl(snap), original=control.transport.fetch;
 control.transport.fetch=async(url,init)=>{
  if(url.endsWith('/config')&&init.method==='GET'){const response=await original(url,init);const doc=await (response as Response).json();doc.groups=[{id:'auto',name:'自动选择',kind:'failover',members:[{provider:'a'},{provider:'b'}]}];return new Response(JSON.stringify(doc));}
  return original(url,init);
 };
 const w=mount(App,{props:{transport:control.transport,coreIpc:fakeCore().ipc,settingsInvoke:async command=>command==='settings_get'?{router_path:'/fake/router',config_path:null,state_dir:null,auto_start_core:false}:{config_path:'/fake/config',state_dir:'/fake/state',control_addr:null,config_error:null,token:'ok'},trayIpc:{update:async()=>{},listen:async()=>()=>{}}}});mounted.push(w);
 await flushPromises(); const pages=w.get("nav").findAll("button").length;
 await w.get('[data-page="提供商"]').trigger('click'); await flushPromises();
 expect(w.find('[data-page="目标组"]').exists()).toBe(false);
 await w.get('[data-provider-tab="groups"]').trigger('click'); await flushPromises();
 expect(w.text()).toContain('自动选择'); expect(w.get('[data-new-group-menu]').attributes('disabled')).toBeUndefined();
 expect(w.find('[data-provider-tab="schedules"]').exists()).toBe(true);
 await w.get('[data-new-group-menu]').trigger('click'); await flushPromises();
 await w.get('[data-new-group="failover"]').trigger('click'); await flushPromises();
 expect(w.find('[data-group-editor]').exists()).toBe(true); expect(w.get("nav").findAll("button")).toHaveLength(pages);
 expect(control.calls.filter(c=>c.init.method==='POST'&&c.url.endsWith('/config'))).toHaveLength(0);
});


it("blocks Services, Settings and reconnect writes while a group PUT is pending, without blocking read navigation", async () => {
 const x=groupApp(); await openGroupDraft(x);
 await x.w.get('[data-policy-apply]').trigger('click'); await flushPromises();
 expect(x.put()).toMatchObject({groups:[{id:'auto',name:'自动选择 2'}]});
 await x.w.get('[data-services-entry]').trigger('click'); await flushPromises();
 const prepare=x.w.findAll('button').find(b=>b.text()==='预览接入配置')!;
 expect(prepare.attributes('disabled')).toBeDefined();
 await prepare.trigger('click'); await flushPromises();
 expect(x.core.calls.some(c=>c.command==='opencode_preview'||c.command==='opencode_write')).toBe(false);
 await x.w.get('[aria-label="服务页 OpenCode 版本"] [data-segment-value="2"]').trigger('click'); await flushPromises();
 expect(x.core.calls.filter(c=>c.command==='opencode_check').at(-1)?.args).toMatchObject({version:'2'});
 expect(prepare.attributes('disabled')).toBeDefined();
 await prepare.trigger('click'); await flushPromises();
 expect(x.core.calls.some(c=>c.command==='opencode_preview'||c.command==='opencode_write')).toBe(false);

 await x.w.get('[data-page="设置"]').trigger('click'); await flushPromises();
 expect(x.w.get('fieldset').element.disabled).toBe(true);
 await x.w.get('[data-services-entry]').trigger('click'); await flushPromises();
 expect(x.w.get('[data-service-core]').findAll('button').find(b=>b.text()==='重新连接')!.attributes('disabled')).toBeDefined();
 await x.w.get('[data-page="设置"]').trigger('click'); await flushPromises();
 await x.w.get('form').trigger('submit'); await flushPromises();
 expect(x.settingsCalls.filter(c=>c.command==='settings_set')).toHaveLength(0);
 const autostart=x.w.get('input[name="autostart"]');
 expect(autostart.attributes('disabled')).toBeDefined();
 await autostart.trigger('change'); await flushPromises();
 expect(x.settingsCalls.filter(c=>c.command==='autostart_set')).toHaveLength(0);

 x.core.emit(coreState({revision:2,kind:'running',quit_requested:true})); await flushPromises();
 expect(x.w.get('[role="dialog"]').text()).toContain('退出会停止');
 expect(x.w.findAll('button').find(b=>b.text()==='停止 Core 并退出')!.attributes('disabled')).toBeDefined();
 x.releasePut(new Response('{}',{status:500})); await flushPromises();
});

it("allows native quit confirmation over a non-busy group draft and preserves it on cancel", async () => {
 const x=groupApp(); await openGroupDraft(x);
 x.core.emit(coreState({revision:2,kind:'running',quit_requested:true})); await flushPromises();
 expect(x.w.get('[role="dialog"]').text()).toContain('退出会停止');
 const confirm=x.w.findAll('button').find(b=>b.text()==='停止 Core 并退出')!;
 expect(confirm.attributes('disabled')).toBeUndefined();
 await x.w.findAll('button').find(b=>b.text()==='取消')!.trigger('click'); await flushPromises();
 expect(x.w.find('[role="dialog"]').exists()).toBe(false);
 expect(x.w.find('[data-group-editor]').exists()).toBe(true);
 expect(x.w.get('[data-policy-apply]').attributes('disabled')).toBeUndefined();
 x.core.emit(coreState({revision:3,kind:'running',quit_requested:true})); await flushPromises();
 await x.w.findAll('button').find(b=>b.text()==='停止 Core 并退出')!.trigger('click'); await flushPromises();
 expect(x.core.calls.filter(c=>c.command==='core_quit_confirm')).toHaveLength(1);
});


it("keeps a disconnected group draft unsubmittable, then publishes it against the reloaded base", async () => {
 const x=groupApp(); await openGroupDraft(x);
 await connectionAction(x.w,'断开');
 expect(x.w.find('[data-group-editor]').exists()).toBe(true);
 expect(x.w.get('[data-policy-apply]').attributes('disabled')).toBeDefined();
 await x.w.get('[data-policy-apply]').trigger('click'); await flushPromises();
 expect(x.put()).toBeNull();
 await x.w.get('[data-services-entry]').trigger('click'); await flushPromises();
 const reconnect=x.w.get('[data-service-core]').findAll('button').find(b=>b.text()==='重新连接')!;
 expect(reconnect.attributes('disabled')).toBeUndefined();
 await reconnect.trigger('click'); await flushPromises();
 await x.w.get('[data-page="提供商"]').trigger('click'); await flushPromises();
 const next=structuredClone(x.snap); next.sequence='3'; x.control.emit(next); await flushPromises();
 expect(x.w.find('[data-group-editor]').exists()).toBe(true);
 await x.w.get('[data-policy-apply]').trigger('click'); await flushPromises();
 expect(x.put()).toMatchObject({base_revision:x.snap.config_revision,groups:[{id:'auto',name:'自动选择 2'}]});
 x.releasePut(new Response('{}',{status:500})); await flushPromises();
});

it("always exposes discard while the config document is unavailable", async () => {
 const x=groupApp(); await openGroupDraft(x);
 await connectionAction(x.w,'断开');
 const discard=x.w.get('[data-policy-discard]');
 expect(discard.text()).toContain('放弃');
 await discard.trigger('click'); await flushPromises();
 expect(x.w.find('[data-group-editor]').exists()).toBe(false);
 expect(x.put()).toBeNull();
});

it("selects OpenCode v2 for checking and preview without writing until confirmed",async()=>{
 const {w,core}=app();await flushPromises();await w.get('[data-page="应用连接"]').trigger('click');await flushPromises();
 await w.get('[aria-label="OpenCode 版本"] [data-segment-value="2"]').trigger('click');await flushPromises();
 expect(core.calls.filter(c=>c.command==='opencode_check').at(-1)?.args).toMatchObject({version:'2'});
 await w.get('[data-app-prepare]').trigger('click');await flushPromises();
 expect(core.calls.filter(c=>c.command==='opencode_preview').at(-1)?.args).toEqual({version:'2'});
 expect(w.get('[role="dialog"]').text()).toContain('providers.sluice');
 expect(core.calls.some(c=>c.command==='opencode_write')).toBe(false);
 await w.get('[role="dialog"]').findAll('button').find(b=>b.text()==='取消')!.trigger('click');await flushPromises();
 await w.get('[aria-label="OpenCode 版本"] [data-segment-value="1"]').trigger('click');await flushPromises();
 expect(core.calls.filter(c=>c.command==='opencode_check').at(-1)?.args).not.toHaveProperty('version');
});
it("persists appearance separately from native settings and restores it on remount",async()=>{
 const {w,core}=app();await flushPromises();await w.get('[data-page="设置"]').trigger('click');await flushPromises();
 await w.get('[aria-label="界面主题"]').setValue('dark');await w.get('[aria-label="列表间距"]').setValue('compact');
 expect(document.documentElement.dataset.theme).toBe('dark');expect(document.documentElement.dataset.density).toBe('compact');expect(core.calls.some(c=>c.command==='settings_set')).toBe(false);
 w.unmount();const next=app();await flushPromises();expect(document.documentElement.dataset.theme).toBe('dark');expect(next.w.attributes('data-density')).not.toBe('comfortable');
});

it("keeps application writes disabled after the real connection is disconnected", async () => {
 const {w,core}=app(); await flushPromises();
 await w.get('[data-page="应用连接"]').trigger('click'); await flushPromises();
 await connectionAction(w,'断开');
 expect(w.get('[data-app-prepare]').attributes('disabled')).toBeDefined();
 expect(w.text()).toContain('连接本机服务后显示');
 expect(core.calls.some(c=>c.command==='opencode_preview'||c.command==='opencode_write')).toBe(false);
});
it("falls back safely from invalid or unavailable appearance storage", async () => {
 localStorage.setItem('sluice.appearance.v1',JSON.stringify({theme:'invalid',density:'invalid'}));
 const first=app(); await flushPromises(); expect(document.documentElement.dataset.theme).toBe('system'); first.w.unmount();
 vi.spyOn(Storage.prototype,'getItem').mockImplementation(()=>{throw new Error('unavailable');});
 vi.spyOn(Storage.prototype,'setItem').mockImplementation(()=>{throw new Error('unavailable');});
 const {w}=app(); await flushPromises(); await w.get('[data-page="设置"]').trigger('click'); await flushPromises();
 await w.get('[aria-label="界面主题"]').setValue('dark');
 expect(document.documentElement.dataset.theme).toBe('dark'); expect(w.find('[name="router_path"]').exists()).toBe(true);
});
