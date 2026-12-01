// @vitest-environment jsdom
import { afterEach, expect, it, vi } from "vitest";
import { readFileSync, existsSync } from "node:fs";
import { mount, flushPromises } from "@vue/test-utils";
import App from "../src/App.vue";
import { fakeCore, coreState } from "./fake-core";
import { fakeControl, fixture } from "./fake-control";
import { invoke } from "@tauri-apps/api/core";
const script = () => { expect(existsSync("src/dev/c8-probe.js")).toBe(true); return new Function(`return (${readFileSync("src/dev/c8-probe.js", "utf8")})`)(); };
afterEach(() => { delete (window as any).__c8Probe; document.body.replaceChildren(); vi.useRealTimers(); });
it.each([true,false])("compares the full webview bounds and retains every predicate before rejecting a mismatch (%s)", async nativeOk => {
  vi.useFakeTimers();
  document.body.innerHTML='<nav><button data-services-entry><span class="visually-hidden">服务</span><i data-light data-color="green"></i><i data-light data-color="yellow"></i><i data-light data-color="gray"></i></button><button data-page="设置">设置</button></nav>';
  const entry=document.querySelector('[data-services-entry]')!;
  vi.spyOn(entry,'getBoundingClientRect').mockReturnValue({top:516,bottom:552} as DOMRect);
  vi.spyOn(document.querySelector('[data-page="设置"]')!,'getBoundingClientRect').mockReturnValue({top:556,bottom:592} as DOMRect);
  const real=getComputedStyle;
  const tokens:any={'--success':'rgb(52, 101, 56)','--warning':'rgb(149, 100, 0)','--danger':'rgb(159, 47, 45)'};
  const lightColor:any={green:tokens['--success'],yellow:tokens['--warning'],gray:'rgb(133, 139, 149)'};
  vi.stubGlobal('getComputedStyle',(n:Element)=>({backgroundColor:lightColor[n.getAttribute('data-color')!] ?? tokens[/var\((.+)\)/.exec(n.getAttribute('style')??'')?.[1] ?? '']}));
  vi.stubGlobal('innerWidth',640); vi.stubGlobal('innerHeight',600);
  const actions:any[]=[];
  (window as any).__TAURI_INTERNALS__={invoke:async(_:string,{action}:any)=>{actions.push(action); return action.kind==='c8_viewport'?nativeOk:true;}};
  const source=readFileSync('src/dev/c8-probe.js','utf8');
  const layout=source.slice(source.indexOf('    await services(); await call({kind:"c8_narrow"})'),source.indexOf('    await trace("layout","return")'));
  const running=new Function(`return (${source.replace('check(mode==="c8");','{'+layout.replace('await services(); ','')+' return;}')})`)()('c8');
  try {await vi.advanceTimersByTimeAsync(1000); await running;
    expect(actions).toContainEqual({kind:'c8_viewport',width:640,height:600,scale:window.devicePixelRatio});
    expect(actions.some(a=>a.step==='c8_layout')).toBe(nativeOk);
    expect(actions.some(a=>a.step==='failed')).toBe(!nativeOk);
    for(const [metric,value] of Object.entries({c8_viewport_ok:Number(nativeOk),c8_labels_ok:1,c8_colors_ok:1,c8_bottom_ok:1,c8_focus_ok:1}))
      expect(actions).toContainEqual({kind:'measure',metric,value,sequence:'0'});
  } finally {vi.stubGlobal('getComputedStyle',real); vi.unstubAllGlobals();}
});
it("fails a hung native control boundary within five seconds without continuing or retrying", async () => {
  vi.useFakeTimers();
  const actions:any[]=[];
  (window as any).__TAURI_INTERNALS__={invoke:(_:string,{action}:any)=>{
    actions.push(action);
    return action.kind==='c8_tray_stop' ? new Promise(()=>{}) : Promise.resolve(true);
  }};
  const source=readFileSync('src/dev/c8-probe.js','utf8').replace('check(mode==="c8");',
    'await trace("tray_stop","enter"); await call({kind:"c8_tray_stop"}); await report("c8_confirmations"); return;');
  const running=new Function(`return (${source})`)()('c8');
  await vi.advanceTimersByTimeAsync(4999);
  expect(actions.some(a=>a.step==='failed')).toBe(false);
  await vi.advanceTimersByTimeAsync(200); await running;
  expect(actions.filter(a=>a.kind==='c8_tray_stop')).toHaveLength(1);
  expect(actions).toContainEqual({kind:'c8_trace',stage:'tray_stop',edge:'failed'});
  expect(actions.at(-1)).toEqual({kind:'report',step:'failed',ok:false});
  expect(actions.some(a=>a.step==='c8_confirmations')).toBe(false);
});
it("rejects non-C8 modes before interacting with the document", async () => {
  const actions: unknown[] = [];
  (window as any).__TAURI_INTERNALS__ = { invoke: async (_: string, {action}: any) => actions.push(action) };
  await script()("c5");
  expect(actions).toEqual([{kind:"report",step:"failed",ok:false}]);
});
it("uses the mounted App services entry and external Core card before any lifecycle mutation", async () => {
  const s=fixture(); s.core={pid:123,started_at:123456,version:"dev",commit:"none",test:true,state:"running"};
  const core=fakeCore(coreState()), control=fakeControl(s);
  const w=mount(App,{attachTo:document.body,props:{transport:control.transport,coreIpc:core.ipc,
    settingsInvoke:async c=>c==="settings_get"?{router_path:"/fake/router",config_path:"/fake/config",state_dir:"/fake/state",auto_start_core:false}:{router_source:"custom",effective_router_path:"/fake/router",router_available:true,config_path:"/fake/config",state_dir:"/fake/state",control_addr:null,config_error:null,token:"ok"},
    coreToolsIpc:{migrationStatus:async()=>false,migrate:async()=>{},integrate:async()=>""},
    trayIpc:{update:async()=>{},listen:async()=>()=>{}}}});
  const actions: any[]=[];
  (window as any).__TAURI_INTERNALS__={invoke:async(_:string,{action}:any)=>{actions.push(action);if(action.step==="c8_ready")throw new Error("bounded_stage");}};
  try { await flushPromises(); await script()("c8");
    expect(w.get('[data-services-entry]').attributes('aria-current')).toBe('page');
    expect(w.findAll('[data-service-card]')).toHaveLength(5);
    expect(actions).toContainEqual({kind:"report",step:"c8_ready",ok:true});
    expect(actions.at(-1)).toEqual({kind:"report",step:"failed",ok:false});
    expect(core.calls.some(c=>["core_manage","core_start","core_stop"].includes(c.command))).toBe(false);
  } finally {w.unmount();}
});

it.each(['取消','Escape'] as const)("inspects the stop confirmation and leaves by %s without any lifecycle mutation", async leave => {
  vi.useFakeTimers();
  const s=fixture(); s.status.inflight_requests=3;
  s.core={pid:123,started_at:123456,version:"dev",commit:"none",test:true,state:"running"};
  const core=fakeCore(coreState()), control=fakeControl(s), mutations:string[]=[];
  const original=core.ipc.invoke;
  core.ipc.invoke=async(command,args)=>{if(["core_manage","core_start","core_stop"].includes(command))mutations.push(command);return original(command,args);};
  const w=mount(App,{attachTo:document.body,props:{transport:control.transport,coreIpc:core.ipc,
    settingsInvoke:async c=>c==="settings_get"?{router_path:"/fake/router",config_path:"/fake/config",state_dir:"/fake/state",auto_start_core:false}:{router_source:"custom",effective_router_path:"/fake/router",router_available:true,router_error:null},
    coreToolsIpc:{migrationStatus:async()=>false,migrate:async()=>{},integrate:async()=>""},trayIpc:{update:async()=>{},listen:async()=>()=>{}}}});
  const actions:any[]=[];
  (window as any).__TAURI_INTERNALS__={invoke:async(_:string,{action}:any)=>{actions.push(action);return true;}};
  try {await flushPromises(); await w.get('[data-services-entry]').trigger('click'); await flushPromises(); await w.findAll('button').find(b=>b.text()==='停止')!.trigger('click'); await flushPromises();
    const exit=leave==='取消'?'d=>click(button("取消",d))':'d=>d.dispatchEvent(new KeyboardEvent("keydown",{key:"Escape",bubbles:true}))';
    const source=readFileSync('src/dev/c8-probe.js','utf8').replace('check(mode==="c8");',`await inspectConfirmation("确认停止","stop_confirm",${exit}); await report("c8_confirmations"); return;`);
    const running=new Function(`return (${source})`)()("c8");
    await vi.advanceTimersByTimeAsync(400); await flushPromises(); await vi.advanceTimersByTimeAsync(200); await running;
    expect(actions.some(a=>a.step==='failed')).toBe(false);
    expect(actions).toContainEqual({kind:'c8_capture',shot:'stop_confirm'});
    expect(actions).toContainEqual({kind:'report',step:'c8_confirmations',ok:true});
    expect(w.find('[role="dialog"]').exists()).toBe(false);
    expect(mutations).toEqual([]);
  } finally {w.unmount();}
});

it("never presses a lifecycle confirm control and reports no lifecycle checkpoint", () => {
  const source=readFileSync('src/dev/c8-probe.js','utf8');
  expect(source).not.toMatch(/click\(button\("确认|c8_external_stopped|c8_started|c8_restarted|c8_stop_observed/);
});

it("observes the rendered Refresh through imported invoke with native-like readonly IPC, then no logs polling for 31 seconds", async () => {
  vi.useFakeTimers();
  const s=fixture(); s.core={pid:123,started_at:123456,version:"dev",commit:"none",test:true,state:"running"};
  const core=fakeCore(coreState()), control=fakeControl(s), actions:any[]=[], samples:number[]=[];
  let reads=0;
  const nativeInvoke=async(command:string,args:any)=>{
    if(command==='service_logs')reads++;
    if(command!=='c4_probe')return core.ipc.invoke(command,args);
    const action=args.action; actions.push(action);
    if(action.kind==='c8_logs'){
      samples.push(reads);
      return reads===(action.sample==='before_refresh'?0:1);
    }
    return true;
  };
  const ipc={}; Object.defineProperty(ipc,'invoke',{value:nativeInvoke});
  (window as any).__TAURI_INTERNALS__=ipc;
  const w=mount(App,{attachTo:document.body,props:{transport:control.transport,
    coreIpc:{...core.ipc,invoke},
    settingsInvoke:async c=>c==='settings_get'?{router_path:'/fake/router',config_path:'/fake/config',state_dir:'/fake/state',auto_start_core:false}:{router_source:"custom",effective_router_path:"/fake/router",router_available:true,config_path:"/fake/config",state_dir:"/fake/state",control_addr:null,config_error:null,token:"ok"},
    coreToolsIpc:{migrationStatus:async()=>false,migrate:async()=>{},integrate:async()=>''},
    trayIpc:{update:async()=>{},listen:async()=>()=>{}}}});
  Element.prototype.scrollIntoView=vi.fn();
  try {
    await flushPromises(); await w.get('[data-services-entry]').trigger('click'); await flushPromises();
    const source=readFileSync('src/dev/c8-probe.js','utf8');
    // Run only the unchanged actual Logs stage, including the observer setup.
    const bounded=source.slice(0,source.indexOf('    await wait(()=>connected()'))+source.slice(source.indexOf('    await trace("layout","return");'));
    const running=new Function(`return (${bounded})`)()('c8');
    await vi.advanceTimersByTimeAsync(1000); await flushPromises();
    expect(reads).toBe(1);
    expect(w.findAll('[data-service-card]')[4].get('pre').text()).toBe('line-one\nline-two');
    await vi.advanceTimersByTimeAsync(32000); await running;
    expect(actions.filter(a=>a.step==='failed')).toEqual([]);
    expect(samples).toEqual([0,1,1]);
    expect(actions).toContainEqual({kind:'report',step:'c8_complete',ok:true});
    expect(reads).toBe(1);
    expect((window as any).__TAURI_INTERNALS__.invoke).toBe(nativeInvoke);
    expect(Object.getOwnPropertyDescriptor(ipc,'invoke')).toMatchObject({writable:false,configurable:false});
  } finally {w.unmount();}
});
