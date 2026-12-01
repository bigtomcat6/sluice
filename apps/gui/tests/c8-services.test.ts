// @vitest-environment jsdom
import { afterEach, expect, it, vi } from "vitest";
import { serviceLights } from "../src/composables/useServices";
import { useServices } from "../src/composables/useServices";
import { defineComponent, h, ref, shallowRef } from "vue";
import { flushPromises, mount } from "@vue/test-utils";
import App from "../src/App.vue";
import Settings from "../src/pages/Settings.vue";
import Services from "../src/pages/Services.vue";
import { fakeCore, coreState } from "./fake-core";
import { fakeControl, fixture } from "./fake-control";
import type { Snapshot } from "../src/control/api/schema";
type RoutingFixture = NonNullable<Snapshot["selections"][number]["routing"]>;
const planItem = (provider: string) => ({ provider, source: [{ kind: "route" as const, index: 0 }] });
const routingFixture = (patch: Partial<RoutingFixture> = {}): RoutingFixture => ({
  plan: [], attempts: 2, pin: null, primary: { provider: "", by: "plan" }, unavailable: [], next_change: null, schedule_errors: [], ...patch,
});
const mounted: ReturnType<typeof mount>[]=[];
afterEach(()=>{mounted.splice(0).forEach(w=>w.unmount());vi.restoreAllMocks();vi.useRealTimers();});
function setup(inflight=0,router="/fake/router",preview:boolean|(()=>Promise<unknown>)=false) {
 const s=fixture();s.status.inflight_requests=inflight;
 Object.assign(s,{core:{pid:123,started_at:123456,version:"dev",commit:"none",test:true,state:"running"}});
 const core=fakeCore(coreState()),control=fakeControl(s);
 let trayAction:(event:unknown)=>void=()=>{};
 if(preview){const original=core.ipc.invoke;core.ipc.invoke=async(command,args)=>command==='opencode_preview'?typeof preview==='function'?preview():{id:1,path:"/fixture/global/opencode.json",lines:['+ "sluice": {}']}:original(command,args);}
 const wrapper=mount(App,{attachTo:document.body,props:{transport:control.transport,coreIpc:core.ipc,settingsInvoke:async(command)=>command==="settings_get"?{router_path:router,config_path:"/fake/config",state_dir:"/fake/state"}:{router_source:"custom",effective_router_path:router||null,router_available:!!router,config_path:"/fake/config",state_dir:"/fake/state",control_addr:null,config_error:null,token:"ok"},trayIpc:{update:async()=>{},listen:async(handler)=>{trayAction=handler;return()=>{};}}}});mounted.push(wrapper);
 return {wrapper,core,control,trayAction:(kind:'stop'|'restart')=>trayAction({kind})};
}
it("has one keyboard-accessible bottom services entry, no new nav item, and five cards",async()=>{
 const {wrapper}=setup();await flushPromises();
 expect(wrapper.get("nav").find('[data-page="服务"]').exists()).toBe(false);
 const entry=wrapper.find('[data-services-entry]');expect(entry.exists()).toBe(true);
 if(!entry.exists())return;
 expect(entry.attributes("aria-label")).toContain("服务：");
 expect(entry.findAll('[role="status"]')).toHaveLength(3);
 for(const status of entry.findAll('[role="status"]')){
  expect(status.attributes('aria-live')).toBe('polite');expect(status.attributes('aria-label')).toBe(status.attributes('title'));
  expect(entry.attributes('aria-label')).toContain(status.attributes('title'));
  expect(status.text()).toMatch(/[✓!×—] (Core|服务|OpenCode)/);
 }
 await entry.trigger("click");await flushPromises();
 expect(entry.attributes("aria-current")).toBe("page");
 expect(wrapper.get("nav").find('[data-page][aria-current="page"]').exists()).toBe(false);
 expect(wrapper.findAll('[data-service-card]')).toHaveLength(5);
 expect(wrapper.text()).toContain("测试 Core");
});
it("renders the compact service status with three dots and real Core memory",async()=>{
 const {wrapper}=setup();await flushPromises();
 const entry=wrapper.get("[data-services-entry]");
 expect(wrapper.find('.service-title').exists()).toBe(false);
 expect(wrapper.findAll('.service-light')).toHaveLength(3);
 expect(entry.text()).not.toContain('服务状态 ›');
 expect(wrapper.get('[data-service-core-memory]').text()).toBe('256 MB');
 expect(wrapper.find('[data-service-privacy-memory]').exists()).toBe(false);
 await wrapper.get('.service-status').trigger('mouseenter');
 expect(wrapper.get('[role="tooltip"]').text()).toContain('运存 256 MB');
});
it("offers stop and restart for an observed externally launched Core and confirms exact inflight warning",async()=>{
 const {wrapper,core}=setup(3);await flushPromises();await wrapper.get("[data-services-entry]").trigger("click");await flushPromises();
 const stop=wrapper.findAll("button").find(b=>b.text()==="停止");expect(stop).toBeDefined();
 if(!stop)return;
 await stop.trigger("click");
 expect(wrapper.get('[role="dialog"]').text()).toContain("进行中的 3 个请求最多再等 30 秒，之后会被中断");
 expect(core.calls.filter(c=>c.command==="core_stop")).toHaveLength(0);
 await wrapper.get('[role="dialog"]').findAll("button").find(b=>b.text()==="取消")!.trigger("click");
 expect(wrapper.findAll("button").find(b=>b.text()==="重启当前版本…")).toBeDefined();
});
it("restart without router path is disabled with a settings explanation",async()=>{
 const {wrapper}=setup(0,"");await flushPromises();await wrapper.get("[data-services-entry]").trigger("click");await flushPromises();
 const restart=wrapper.findAll("button").find(b=>b.text()==="重启当前版本…");expect(restart).toBeDefined();
 if(restart){expect(restart.attributes("disabled")).toBeDefined();expect(restart.attributes("title")).toContain("设置")}
});

it.each([
  ["运行中",true,true,false,"green","✓","运行中"],
  ["启动中…",false,true,false,"yellow","!","启动中…"],
  ["停止中，等待进行中的请求…",true,true,false,"yellow","!","停止中，等待进行中的请求…"],
  ["未运行",false,true,false,"red","×","未运行"],
  ["连不上",false,true,false,"red","×","连不上"],
  ["Core 状态读取中…",false,false,false,"gray","—","Core 状态读取中…"],
  ["运行中",true,true,true,"yellow","!","测试 Core · 运行中"],
 ] as const)("Core light: %s",(label,connected,checked,test,color,mark,reason)=>{
 const s=fixture();s.core={pid:123,started_at:123456,version:"dev",commit:"none",test,state:"running"};
  expect(serviceLights(s,connected,label,checked,null)[0]).toEqual({label:'Core',color,mark,reason});
});

it.each([
  ["locally_available","locally_available",true,"green","✓","最近一次本地观察：每条路由的当前目标凭据都本机可读取"],
  ["not_checked","locally_available",true,"yellow","!","最近一次本地观察：有路由的当前目标还没检查凭据"],
  ["locally_available","unavailable",true,"yellow","!","最近一次本地观察：有非当前目标读不到凭据"],
  ["unavailable","locally_available",true,"red","×","最近一次本地观察：deepseek 的当前目标读不到凭据"],
  ["locally_available","locally_available",false,"gray","—","Core 没连上"],
 ] as const)("provider light %s/%s connected=%s",(current,other,connected,color,mark,reason)=>{
 const s=fixture();s.providers[0].credential_state=current;s.providers[1].credential_state=other;
  const light=serviceLights(s,connected,"运行中",true,null)[1];expect(light).toEqual({label:'提供商',color,mark,reason});
});
it("a route without a target is red",()=>{
 const s=fixture();s.selections[0].current=null;
  expect(serviceLights(s,true,"运行中",true,null)[1]).toEqual({label:'提供商',color:"red",mark:"×",reason:'最近一次本地观察：deepseek 没有可用的目标'});
});
it("an automatic plan with no current selection uses its first available candidate",()=>{
 const s=fixture();s.selections[0].current=null;
 s.selections[0].routing=routingFixture({plan:[planItem("a"),planItem("b")]});
 s.providers[0].credential_state="locally_available";s.providers[1].credential_state="locally_available";
 expect(serviceLights(s,true,"运行中",true,null)[1]).toEqual({label:'提供商',color:"green",mark:"✓",reason:'最近一次本地观察：每条路由的当前目标凭据都本机可读取'});
});
it("an unavailable plan head falls through to the next usable candidate",()=>{
 const s=fixture();s.selections[0].current=null;
 s.selections[0].routing=routingFixture({plan:[planItem("a"),planItem("b")],unavailable:[{provider:"a",reason:"credential_unavailable"}]});
 s.providers[0].credential_state="unavailable";s.providers[1].credential_state="locally_available";
 expect(serviceLights(s,true,"运行中",true,null)[1]).toEqual({label:'提供商',color:"yellow",mark:"!",reason:'最近一次本地观察：有非当前目标读不到凭据'});
});
it("an automatic plan target that is unchecked stays a warning",()=>{
 const s=fixture();s.selections[0].current=null;
 s.selections[0].routing=routingFixture({plan:[planItem("a")]});
 expect(serviceLights(s,true,"运行中",true,null)[1]).toEqual({label:'提供商',color:"yellow",mark:"!",reason:'最近一次本地观察：有路由的当前目标还没检查凭据'});
});
it("an empty authoritative plan has no usable target rather than an inferred one",()=>{
 const s=fixture();s.selections[0].current=null;
 s.selections[0].routing=routingFixture();
 expect(serviceLights(s,true,"运行中",true,null)[1]).toEqual({label:'提供商',color:"red",mark:"×",reason:'最近一次本地观察：deepseek 没有可用的目标'});
});
it("a plan whose every candidate is unavailable has no usable target",()=>{
 const s=fixture();s.selections[0].current=null;
 s.selections[0].routing=routingFixture({plan:[planItem("a")],unavailable:[{provider:"a",reason:"credential_unavailable"}]});
 s.providers[0].credential_state="unavailable";
 expect(serviceLights(s,true,"运行中",true,null)[1]).toEqual({label:'提供商',color:"red",mark:"×",reason:'最近一次本地观察：deepseek 没有可用的目标'});
});
it("the authoritative routing primary wins over the plan head",()=>{
 const s=fixture();s.selections[0].current=null;
 s.selections[0].routing=routingFixture({plan:[planItem("a"),planItem("b")],primary:{provider:"b",by:"pin"},pin:{provider:"b",pinned_at:"2026-10-07T08:00:00Z",expires_at:null}});
 s.providers[0].credential_state="locally_available";s.providers[1].credential_state="unavailable";
 expect(serviceLights(s,true,"运行中",true,null)[1]).toEqual({label:'提供商',color:"red",mark:"×",reason:'最近一次本地观察：deepseek 的当前目标读不到凭据'});
});
it("an explicit current selection wins over the plan fallback",()=>{
 const s=fixture();s.selections[0].current="b";
 s.selections[0].routing=routingFixture({plan:[planItem("a")]});
 s.providers[0].credential_state="locally_available";s.providers[1].credential_state="unavailable";
 expect(serviceLights(s,true,"运行中",true,null)[1]).toEqual({label:'提供商',color:"red",mark:"×",reason:'最近一次本地观察：deepseek 的当前目标读不到凭据'});
});
it.each([["good","green","✓"],["caution","yellow","!"],["error","red","×"],["absent","gray","—"]] as const)("OpenCode light %s",(state,color,mark)=>{
  expect(serviceLights(null,false,"未运行",true,{state,reason:"检查结果",details:[],shadow:false})[2]).toEqual({label:'OpenCode',color,mark,reason:"检查结果"});
});
it("services Core card contains the relocated lifecycle controls",async()=>{
 const {wrapper}=setup();await flushPromises();await wrapper.get('[data-services-entry]').trigger('click');
 const card=wrapper.findAll('[data-service-card]')[0];
 expect(card.findAll('button').map(b=>b.text())).toEqual(expect.arrayContaining(['停止','重启当前版本…']));
});
it("checks OpenCode parse errors on startup even when Core is disconnected",async()=>{
 let services!:ReturnType<typeof useServices>;
 const wrapper=mount(defineComponent({setup(){services=useServices(shallowRef(null),ref(false),ref(true),async()=>({state:'error',reason:'读不懂这个文件',details:[],shadow:false}));return()=>h('p',services.check.value?.reason??'还没检查');}}));mounted.push(wrapper);
 await flushPromises();expect(wrapper.text()).toBe('读不懂这个文件');
});
it("OpenCode confirmation uses the shared modal boundary, traps focus and cancels without writing",async()=>{
 const {wrapper,core}=setup(0,"/fake/router",true);
 await flushPromises();await wrapper.get('[data-services-entry]').trigger('click');
 await wrapper.findAll('button').find(b=>b.text()==='预览接入配置')!.trigger('click');await flushPromises();
 const modal=wrapper.get('[role="dialog"]');expect(modal.element.closest('.workspace')).toBeNull();expect(wrapper.get('.workspace').attributes('inert')).toBeDefined();
 await modal.trigger('keydown',{key:'Tab'});expect(document.activeElement).toBe(modal.findAll('button')[0].element);
 await modal.trigger('keydown',{key:'Tab',shiftKey:true});expect(document.activeElement).toBe(modal.findAll('button').at(-1)!.element);
 await modal.trigger('keydown',{key:'Escape'});await flushPromises();expect(wrapper.find('[role="dialog"]').exists()).toBe(false);
 expect(core.calls.some(c=>c.command==='opencode_write')).toBe(false);
});
it("invalidates an old green result on Core target change and defers hidden-page recheck until visible",async()=>{
 vi.useFakeTimers();const snapshot=shallowRef(fixture()),visible=ref(false);let calls=0;
 const wrapper=mount(defineComponent({setup(){const services=useServices(snapshot,ref(true),visible,async(command)=>{if(command!=='opencode_check')throw new Error('unexpected polling');calls++;return {state:'good',reason:`检查 ${calls}`,details:[],shadow:false};});return()=>h('p',services.check.value?.reason??'还没检查');}}));mounted.push(wrapper);
 await flushPromises();expect(wrapper.text()).toBe('检查 1');
 const next=structuredClone(snapshot.value);next.settings.data_addr='127.0.0.1:19009';snapshot.value=next;await flushPromises();
 expect(wrapper.text()).toBe('还没检查');expect(calls).toBe(1);
 await vi.advanceTimersByTimeAsync(29999);expect(calls).toBe(1);
 await vi.advanceTimersByTimeAsync(1);await flushPromises();expect(wrapper.text()).toBe('还没检查');expect(calls).toBe(1);visible.value=true;await flushPromises();expect(wrapper.text()).toBe('检查 2');expect(calls).toBe(2);
});
it("discards checks and pending previews from the previous OpenCode version",async()=>{
 let services!:ReturnType<typeof useServices>,finishCheck!:(value:unknown)=>void,finishPreview!:(value:unknown)=>void;
 const wrapper=mount(defineComponent({setup(){services=useServices(shallowRef(fixture()),ref(true),ref(false),async(command,args)=>{
  if(command==='opencode_check')return args?.version==='2'?{state:'absent',reason:'v2 未接入',details:[],shadow:false}:new Promise(resolve=>{finishCheck=resolve;});
  if(command==='opencode_preview')return new Promise(resolve=>{finishPreview=resolve;});
  throw new Error('unexpected command');
 });return()=>h('p',services.check.value?.reason??'检查中');}}));mounted.push(wrapper);
 await flushPromises();const pending=services.prepare();await flushPromises();
 services.version.value='2';await flushPromises();
 finishCheck({state:'good',reason:'旧版本已接入',details:[],shadow:false});finishPreview({id:9,path:"/fixture/global/opencode.json",lines:['old v1']});await pending;await flushPromises();
 expect(wrapper.text()).toBe('v2 未接入');expect(services.preview.value).toBeNull();expect(services.busy.value).toBe(false);
});
it.each([true,false])("disconnected stale test/draining Core is red (test=%s)",test=>{
 const s=fixture();s.core={pid:123,started_at:1,version:'dev',commit:'none',test,state:'draining'};
 expect(serviceLights(s,false,'未运行',true,null)[0]).toMatchObject({color:'red',mark:'×',reason:'未运行'});
});
it.each(['failure','disagreement'])("autostart checkbox restores actual false DOM after %s",async(mode)=>{
 const wrapper=mount(Settings,{props:{settingsInvoke:async(command)=>{
  if(command==='autostart_set'){if(mode==='failure')throw new Error('io');return false;}
  if(command==='autostart_status')return false;
  if(command==='settings_get')return {router_path:'',config_path:null,state_dir:null};
  return null;
 }}});mounted.push(wrapper);await flushPromises();
 const input=wrapper.get<HTMLInputElement>('input[name="autostart"]');
 await input.setValue(true);await flushPromises();expect(input.element.checked).toBe(false);
});
it("discards delayed health on target/disconnection and clears the previous result immediately",async()=>{
 const s=shallowRef(fixture()),connected=ref(true);let resolve!:(v:unknown)=>void;
 const wrapper=mount(defineComponent({setup(){const services=useServices(s,connected,ref(true),async(command)=>command==='service_health'?new Promise(r=>{resolve=r;}):{state:'absent',reason:'没有接入',details:[],shadow:false});return()=>h('p',services.health.value+'|'+services.healthTime.value);}}));mounted.push(wrapper);
 await flushPromises();document.dispatchEvent(new Event('visibilitychange'));await flushPromises();
 connected.value=false;await flushPromises();resolve('正常');await flushPromises();expect(wrapper.text()).toBe('还没检查|');
});
it.each([false,true])("quit invalidates %s pending/visible OpenCode preview without blocking confirmation",async(pending)=>{
 let resolve!:(v:unknown)=>void;
 const {wrapper,core}=setup(0,'/fake/router',pending?()=>new Promise(r=>{resolve=r;}):true);
 await flushPromises();await wrapper.get('[data-services-entry]').trigger('click');
 await wrapper.findAll('button').find(b=>b.text()==='预览接入配置')!.trigger('click');await flushPromises();
 core.emit(coreState({revision:10,kind:'running',quit_requested:true}));await flushPromises();
 if(pending){resolve({id:99,path:"/fixture/global/opencode.json",lines:['+ sluice']});await flushPromises();}
 await wrapper.get('[role="dialog"]').findAll('button').find(b=>b.text()==='停止 Core 并退出')!.trigger('click');await flushPromises();
 expect(core.calls.some(c=>c.command==='core_quit_confirm')).toBe(true);
 core.emit(coreState({revision:20,kind:'exited'}));await flushPromises();expect(wrapper.find('[aria-label="写入 OpenCode 配置"]').exists()).toBe(false);
});
it("native fresh inflight result turns stale zero auto-action into a new confirmation",async()=>{
 const {wrapper,core}=setup(0);const invoke=core.ipc.invoke;
 core.ipc.invoke=async(command,args)=>command==='core_manage'?{kind:'confirmation_required',inflight:4}:invoke(command,args);
 await flushPromises();await wrapper.get('[data-services-entry]').trigger('click');await flushPromises();await wrapper.findAll('button').find(b=>b.text()==='停止')!.trigger('click');await flushPromises();
 expect(wrapper.get('[role="dialog"]').text()).toContain('进行中的 4 个请求');
});
it("Core card shows current Core version/commit, uptime and sanitized effective addresses",async()=>{
 vi.spyOn(Date,'now').mockReturnValue(303456);
 const s=fixture();
 s.core={pid:123,started_at:123456,version:'core\u001b[31m-version',commit:'1234567890',test:true,state:'running'};
 s.settings.data_addr='127.0.0.1:19001';s.settings.control_addr='127.0.0.1:19002';s.config_revision='a'.repeat(64);
 const wrapper=mount(defineComponent({setup(){const services=useServices(shallowRef(s),ref(true),ref(false),async()=>({state:'absent',reason:'没有接入',details:[],shadow:false}));return()=>h(Services,{snapshot:s,connected:true,label:'运行中',owned:false,services});}}));mounted.push(wrapper);await flushPromises();
 const text=wrapper.findAll('[data-service-card]')[0].text();
 for(const value of ['core-version','1234567','123','3 分钟','127.0.0.1:19001','127.0.0.1:19002','aaaaaaaaaaaa'])expect(text).toContain(value);
 expect(text).not.toContain('\u001b');
});
it("disconnected Core card marks retained metadata stale instead of claiming a live uptime/source",async()=>{
 vi.spyOn(Date,'now').mockReturnValue(303456);const s=fixture();s.core={pid:123,started_at:123456,version:'dev',commit:'none',test:true,state:'running'};
 const wrapper=mount(defineComponent({setup(){const services=useServices(shallowRef(s),ref(false),ref(false),async()=>({state:'absent',reason:'没有接入',details:[],shadow:false}));return()=>h(Services,{snapshot:s,connected:false,label:'未运行',owned:false,services});}}));mounted.push(wrapper);await flushPromises();
 const text=wrapper.findAll('[data-service-card]')[0].text();expect(text).toContain('来源未知');expect(text).toContain('上次快照');expect(text).not.toContain('3 分钟');
});
it("draining reason says stopping rather than only a stale running label",()=>{
 const s=fixture();s.core={pid:123,started_at:1,version:'dev',commit:'none',test:false,state:'draining'};
 expect(serviceLights(s,true,'运行中（外部启动）',true,null)[0]).toMatchObject({label:'Core',color:'yellow',mark:'!',reason:'正在停止（外部启动）'});
});
it.each(['stop','restart'] as const)("tray %s uses native fresh confirmation and preserves original identity",async(action)=>{
 const {wrapper,core,trayAction}=setup(0);const original=core.ipc.invoke;let attempts=0;const args:unknown[]=[];
 core.ipc.invoke=async(command,a)=>{if(command!=='core_manage')return original(command,a);args.push(a);return ++attempts===1?{kind:'confirmation_required',inflight:2}:{kind:'completed',state:coreState({revision:30,kind:'exited'})};};
 await flushPromises();trayAction(action);await flushPromises();expect(wrapper.get('[role="dialog"]').text()).toContain('进行中的 2 个请求');
 const modal=wrapper.get('[role="dialog"]');await modal.trigger('keydown',{key:'Tab'});expect(document.activeElement).toBe(modal.findAll('button')[0].element);
 await modal.findAll('button')[0].trigger('click');await flushPromises();
 expect(args).toEqual([{expected:{pid:123,started_at:123456},restart:action==='restart',confirmedInflight:null},{expected:{pid:123,started_at:123456},restart:action==='restart',confirmedInflight:2}]);
});
it("health only checks on the visible services page and 30-second timer; logs stay manual",async()=>{
 vi.useFakeTimers();const visible=ref(false);const calls:string[]=[];
 const wrapper=mount(defineComponent({setup(){useServices(shallowRef(fixture()),ref(true),visible,async(command)=>{calls.push(command);return command==='service_health'?'正常':{state:'absent',reason:'没有接入',details:[],shadow:false};});return()=>h('p');}}));mounted.push(wrapper);await flushPromises();
 await vi.advanceTimersByTimeAsync(30000);expect(calls.filter(c=>c==='service_health')).toHaveLength(0);
 visible.value=true;await flushPromises();expect(calls.filter(c=>c==='service_health')).toHaveLength(1);
 await vi.advanceTimersByTimeAsync(29999);expect(calls.filter(c=>c==='service_health')).toHaveLength(1);
 await vi.advanceTimersByTimeAsync(1);expect(calls.filter(c=>c==='service_health')).toHaveLength(2);
 visible.value=false;await vi.advanceTimersByTimeAsync(30000);expect(calls.filter(c=>c==='service_health')).toHaveLength(2);expect(calls).not.toContain('service_logs');
});

it.each(['identity','disconnect'] as const)("clears resolved logs on %s changes without automatically reloading",async(change)=>{
 const snapshot=shallowRef(fixture()),connected=ref(true);let services!:ReturnType<typeof useServices>;let logCalls=0;
 const wrapper=mount(defineComponent({setup(){services=useServices(snapshot,connected,ref(false),async(command)=>{if(command==='service_logs'){logCalls++;return {available:true,lines:['Core A logs']};}return {state:'absent',reason:'没有接入',details:[],shadow:false};});return()=>h('pre',services.logs.value);}}));mounted.push(wrapper);
 await services.loadLogs();await flushPromises();expect(wrapper.text()).toBe('Core A logs');
 if(change==='disconnect')connected.value=false;
 else snapshot.value={...snapshot.value,server_epoch:'Core B'};
 expect(services.logs.value).toBe('');await flushPromises();expect(wrapper.text()).toBe('');expect(logCalls).toBe(1);
});
it.each(['resolve','reject'] as const)("ignores delayed A logs after B logs even when A requests %s",async(outcome)=>{
 const snapshot=shallowRef(fixture());let services!:ReturnType<typeof useServices>;let resolve!:(v:unknown)=>void,reject!:(e:Error)=>void;let calls=0;
 const wrapper=mount(defineComponent({setup(){services=useServices(snapshot,ref(true),ref(false),async(command)=>{if(command==='service_logs')return ++calls===1?new Promise((r,j)=>{resolve=r;reject=j;}):{available:true,lines:['Core B logs']};return {state:'absent',reason:'没有接入',details:[],shadow:false};});return()=>h('pre',services.logs.value);}}));mounted.push(wrapper);
 const old=services.loadLogs();snapshot.value={...snapshot.value,server_epoch:'Core B'};
 await services.loadLogs();await flushPromises();expect(wrapper.text()).toBe('Core B logs');
 if(outcome==='resolve')resolve({available:true,lines:['Core A logs']});else reject(new Error('A disconnected'));
 await old;await flushPromises();expect(wrapper.text()).toBe('Core B logs');
});
it("only accepts the latest manual logs request and ignores results after unmount",async()=>{
 let services!:ReturnType<typeof useServices>;const pending:((v:unknown)=>void)[]=[];
 const wrapper=mount(defineComponent({setup(){services=useServices(shallowRef(fixture()),ref(true),ref(false),async(command)=>command==='service_logs'?new Promise(r=>pending.push(r)):{state:'absent',reason:'没有接入',details:[],shadow:false});return()=>h('pre',services.logs.value);}}));
 const first=services.loadLogs(),second=services.loadLogs();pending[1]!({available:true,lines:['latest']});await second;
 pending[0]!({available:true,lines:['older']});await first;expect(services.logs.value).toBe('latest');
 const last=services.loadLogs();wrapper.unmount();pending[2]!({available:true,lines:['unmounted']});await last;expect(services.logs.value).toBe('latest');
});
