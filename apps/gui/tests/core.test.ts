// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from "vitest";
import { flushPromises, mount } from "@vue/test-utils";
import App from "../src/App.vue";
import { coreState, fakeCore } from "./fake-core";
import { fakeManager } from "./fake-manager";
import { fakeControl, fixture } from "./fake-control";

const wrappers: ReturnType<typeof mount>[] = [];
function setup(initial = coreState(), router = "/fake/router") {
  let trayListener: (event: unknown) => void = () => {};
  const core = fakeCore(initial), control = fakeControl();
  const settingsInvoke = async (command: string) => {
    if (command === "settings_get") return { router_path: router, config_path: null, state_dir: null };
    if (command === "settings_inspect") return { router_source: "custom", effective_router_path: router || null, router_available: !!router, config_path: "/fake/config", state_dir: "/fake/state", control_addr: null, config_error: null, token: "ok" };
  };
  const wrapper = mount(App, { attachTo: document.body, props: { transport: control.transport, settingsInvoke, coreIpc: core.ipc, trayIpc: { update: async () => {}, listen: async handler => { trayListener = handler; return () => {}; } } } }); wrappers.push(wrapper);
  // Lifecycle controls and diagnostics live on the Services Core card.
  void wrapper.get("[data-services-entry]").trigger("click");
  const button = (label: string) => wrapper.findAll("button").find(b => b.text() === label)!;
  return { core, control, wrapper, button, select: () => trayListener({ kind: 'select', endpoint: 'deepseek', account: 'b' }) };
}
afterEach(() => { wrappers.splice(0).forEach(w => w.unmount()); document.body.replaceChildren(); vi.useRealTimers(); vi.restoreAllMocks(); vi.unstubAllGlobals(); });
describe("owned Core UI", () => {
  it.each(["stop", "quit"])("releases its live SSE only after confirmed %s so it cannot hold Core drain open", async (action) => {
    const x = setup(coreState({ kind: "running" })); await flushPromises();await x.wrapper.get("[data-services-entry]").trigger("click");await flushPromises();
    expect(x.control.cancelled).toBe(0);
    if (action === "stop") await x.button("停止").trigger("click");
    else { x.core.emit(coreState({ revision: 1, kind: "running", quit_requested: true })); await flushPromises(); }
    expect(x.control.cancelled).toBe(0);
    await x.button("取消").trigger("click"); await flushPromises();
    expect(x.control.cancelled).toBe(0);
    if (action === "stop") await x.button("停止").trigger("click");
    else { x.core.emit(coreState({ revision: 3, kind: "running", quit_requested: true })); await flushPromises(); }
    await x.button(action === "stop" ? "确认停止" : "停止 Core 并退出").trigger("click"); await flushPromises();
    expect(x.control.cancelled).toBe(1);
    expect(x.button("重新连接").attributes("disabled")).toBeDefined();
    expect(x.wrapper.text()).toContain("已断开");
  });
  it("C8 external Core with observed identity can stop; disconnected none/exited can start and log", async () => {
    const x = setup(); await flushPromises();await x.wrapper.get("[data-services-entry]").trigger("click");await flushPromises();
    const s=fixture();s.sequence="2";Object.assign(s,{core:{pid:123,started_at:123456,version:"dev",commit:"none",test:true,state:"running"}});x.control.emit(s);await flushPromises();
    expect(x.wrapper.text()).toContain("运行中（外部启动）");
    expect(x.wrapper.text()).not.toContain("外部启动：请在启动它的终端按 Ctrl+C");
    expect(x.button("停止")).toBeDefined();
    await x.button("断开").trigger("click");
    x.core.emit(coreState({ revision: 1, kind: "exited", code: 7 })); await flushPromises();
    expect(x.wrapper.text()).toContain("未运行（上次退出码 7）");
    expect(x.button("启动")).toBeDefined(); expect(x.button("查看日志")).toBeDefined();
  });
  it("disconnect unknown supersedes a newer live revision while connected replies stay ordered", async () => {
    const x = setup(coreState({ revision: 5, kind: "running" })); await flushPromises();
    expect(x.wrapper.text()).toContain("运行中（GUI 启动）");
    x.core.emit(coreState({ revision: 1, kind: "unknown", connected: false })); await flushPromises();
    expect(x.wrapper.text()).toContain("Core 状态未知（管理器未连接）");
    x.core.emit(coreState({ revision: 0, kind: "running" })); await flushPromises();
    expect(x.wrapper.text()).toContain("Core 状态未知（管理器未连接）");
    x.core.emit(coreState({ revision: 2, kind: "running" })); await flushPromises();
    expect(x.wrapper.text()).toContain("Core 状态未知（管理器未连接）");
    x.core.emit(coreState({ revision: 6, kind: "running" })); await flushPromises();
    expect(x.wrapper.text()).toContain("运行中（GUI 启动）");
  });
  it("keeps the maximum canonical revision watermark beyond 2^53 across unknown presentations", async () => {
    const x = setup(coreState({ revision: "9007199254740995", kind: "running" })); await flushPromises();
    expect(x.wrapper.text()).toContain("运行中（GUI 启动）");
    x.core.emit(coreState({ revision: "1", kind: "unknown", connected: false })); await flushPromises();
    expect(x.wrapper.text()).toContain("Core 状态未知（管理器未连接）");
    x.core.emit(coreState({ revision: "9007199254740993", kind: "running" })); await flushPromises();
    expect(x.wrapper.text()).toContain("Core 状态未知（管理器未连接）");
    x.core.emit(coreState({ revision: "9007199254740994", kind: "running" })); await flushPromises();
    expect(x.wrapper.text()).toContain("Core 状态未知（管理器未连接）");
    x.core.emit(coreState({ revision: "9007199254740996", kind: "running" })); await flushPromises();
    expect(x.wrapper.text()).toContain("运行中（GUI 启动）");
  });
  it("projects startup delay but never grants force from legacy 35s/40s timers", async () => {
    vi.useFakeTimers(); const x = setup(coreState({ kind: "running" })); await flushPromises();await x.wrapper.get("[data-services-entry]").trigger("click");await flushPromises();
    expect(x.wrapper.text()).toContain("运行中（GUI 启动）");
    await x.button("断开").trigger("click"); expect(x.wrapper.text()).toContain("启动中…");
    await vi.advanceTimersByTimeAsync(14750); expect(x.wrapper.text()).not.toContain("已启动但连不上控制接口");
    await vi.advanceTimersByTimeAsync(250); expect(x.wrapper.text()).toContain("已启动但连不上控制接口");
    x.core.emit(coreState({ revision: 1, kind: "stopping" })); await flushPromises();
    expect(x.wrapper.text()).toContain("停止中，等待进行中的请求…");
    await vi.advanceTimersByTimeAsync(34750); expect(x.button("强制结束")).toBeUndefined();
    await vi.advanceTimersByTimeAsync(5250); expect(x.button("强制结束")).toBeUndefined();
    expect(x.core.calls.filter(c => c.command === "core_stop")).toHaveLength(0);
  });
  it("stop requires exact warning, cancel sends nothing and repeated confirmation sends once", async () => {
    const x = setup(coreState({ kind: "running" })); await flushPromises();await x.wrapper.get("[data-services-entry]").trigger("click");await flushPromises();
    await x.button("停止").trigger("click");
    expect(x.wrapper.get('[role="dialog"]').text()).toContain("停止 Core？进行中的请求最多等 30 秒；OpenCode 在此期间会连不上 router");
    await x.button("取消").trigger("click"); expect(x.core.calls.filter(c => c.command === "core_stop")).toHaveLength(0);
    await x.button("停止").trigger("click"); const confirm = x.button("确认停止");
    await confirm.trigger("click"); await confirm.trigger("click"); await flushPromises();
    expect(x.core.calls.filter(c => c.command === "core_stop")).toEqual([{ command: "core_stop", args: { force: false } }]);
  });
  it.each([
    [false, "confirm"], [false, "cancel"],
  ] as const)("preserves a newer native quit after a delayed stop reply (force=%s, %s)", async (force, outcome) => {
    const x = setup(coreState({ kind: force ? "stopping" : "running", stop_elapsed_ms: force ? 35000 : 0 }));
    await flushPromises();await x.wrapper.get("[data-services-entry]").trigger("click");await flushPromises();
    const invoke = x.core.ipc.invoke;
    let releaseStop!: (value: unknown) => void;
    x.core.ipc.invoke = async (command, args) => {
      const reply = await invoke(command, args);
      return command === "core_stop" ? new Promise(resolve => { releaseStop = resolve; }) : reply;
    };
    await x.button(force ? "强制结束" : "停止").trigger("click");
    await x.button(force ? "确认强制结束" : "确认停止").trigger("click"); await flushPromises();
    x.core.emit(coreState({ revision: 2, kind: "stopping", quit_requested: true })); await flushPromises();
    releaseStop(coreState({ revision: 1, kind: "stopping" })); await flushPromises();
    expect(x.wrapper.get('[role="dialog"]').text()).toContain("退出会停止由 GUI 启动的 Core");
    expect(x.button("停止 Core 并退出").attributes("disabled")).toBeUndefined();
    expect(x.button("取消").attributes("disabled")).toBeUndefined();
    await x.button(outcome === "confirm" ? "停止 Core 并退出" : "取消").trigger("click"); await flushPromises();
    expect(x.core.calls.filter(c => c.command === "core_stop")).toEqual([{ command: "core_stop", args: { force } }]);
    expect(x.core.calls.filter(c => c.command === "core_quit_confirm")).toHaveLength(outcome === "confirm" ? 1 : 0);
    expect(x.core.calls.filter(c => c.command === "core_quit_cancel")).toHaveLength(outcome === "cancel" ? 1 : 0);
    if (outcome === "confirm") {
      expect(x.wrapper.get('[role="dialog"]').text()).toContain("等待 Core 退出后关闭 GUI");
      expect(x.button("取消")).toBeUndefined();
    } else expect(x.wrapper.find('[role="dialog"]').exists()).toBe(false);
  });
  it("start reconnects the existing controller and missing router disables start", async () => {
    const x = setup(); await flushPromises();await x.wrapper.get("[data-services-entry]").trigger("click");await flushPromises(); await x.button("断开").trigger("click");
    await x.button("启动").trigger("click"); await flushPromises();
    expect(x.control.calls.filter(c => c.url.endsWith("/events"))).toHaveLength(2);
    expect(x.control.cancelled).toBe(1);
    const y = setup(coreState(), ""); await flushPromises();await y.wrapper.get("[data-services-entry]").trigger("click");await flushPromises(); await y.button("断开").trigger("click");
    expect(y.button("启动").attributes("disabled")).toBeDefined(); expect(y.wrapper.text()).toContain("Core 不可用，请在设置页的高级分区检查 Core 来源或自定义路径");
  });
  it("late quit request survives subscription/query race, cancels or waits for actual exit", async () => {
    const x = setup(coreState({ kind: "running", quit_requested: true })); await flushPromises();
    expect(x.wrapper.get('[role="dialog"]').text()).toContain("退出会停止由 GUI 启动的 Core");
    await x.button("取消").trigger("click"); await flushPromises();
    expect(x.wrapper.find('[role="dialog"]').exists()).toBe(false);
    expect(x.core.calls.filter(c => c.command === "core_quit_confirm")).toHaveLength(0);
    x.core.emit(coreState({ revision: 2, kind: "running", quit_requested: true })); await flushPromises();
    await x.button("停止 Core 并退出").trigger("click"); await flushPromises();
    expect(x.wrapper.get('[role="dialog"]').text()).toContain("等待 Core 退出后关闭 GUI");
    expect(x.button("取消")).toBeUndefined();
    expect(x.core.calls.filter(c => c.command === "core_quit_confirm")).toHaveLength(1);
    expect(x.core.calls.some(c => c.command === "exit")).toBe(false);
  });
  it("settings locks only config/state for owned child, displays sanitized tail and unlocks on exit", async () => {
    const x = setup(coreState({ kind: "running" })); await flushPromises();
    await x.button("设置").trigger("click"); await flushPromises();
    expect(x.wrapper.get('input[name="router_path"]').attributes("disabled")).toBeUndefined();
    for (const name of ["config_path", "state_dir"]) expect(x.wrapper.get(`input[name="${name}"]`).attributes("disabled")).toBeDefined();
    expect(x.wrapper.text()).toContain("先停止 Core"); expect(x.wrapper.text()).not.toContain("line-two");
    x.core.emit(coreState({ revision: 1, kind: "exited", signal: 15 })); await flushPromises();
    expect(x.wrapper.get('input[name="config_path"]').attributes("disabled")).toBeUndefined();
  });
  it("ignores a stale status reply after a newer quit event and removes a late subscription on unmount", async () => {
    let resolveStatus!: (value: unknown) => void;
    const core = fakeCore(coreState({ kind: "running" })), invoke = core.ipc.invoke;
    core.ipc.invoke = (command, args) => command === "core_status" ? new Promise(resolve => { resolveStatus = resolve; }) : invoke(command, args);
    const wrapper = mount(App, { props: { transport: fakeControl().transport, coreIpc: core.ipc } }); wrappers.push(wrapper);
    await flushPromises();
    core.emit(coreState({ revision: 2, kind: "running", quit_requested: true })); await flushPromises();
    resolveStatus(coreState({ revision: 1, kind: "running" })); await flushPromises();
    expect(wrapper.get('[role="dialog"]').text()).toContain("退出会停止");
    wrapper.unmount(); wrappers.pop(); expect(core.unlistened).toBe(true);
    let finishListen!: (off: () => void) => void;
    const off = vi.fn(); core.ipc.listen = () => new Promise(resolve => { finishListen = resolve; });
    const late = mount(App, { props: { transport: fakeControl().transport, coreIpc: core.ipc } });
    late.unmount(); finishListen(off); await flushPromises(); expect(off).toHaveBeenCalledOnce();
  });
  it("a native quit interrupts a selection dialog safely, focuses its own dialog and restores selection on cancel", async () => {
    const x = setup(coreState({ kind: "running" })); await flushPromises();
    x.select(); await flushPromises();
    expect(document.activeElement).toBe(x.wrapper.get('[role="dialog"]').element);
    x.core.emit(coreState({ revision: 1, kind: "running", quit_requested: true })); await flushPromises();
    expect(x.wrapper.get('[role="dialog"]').text()).toContain("退出会停止");
    expect(document.activeElement).toBe(x.wrapper.get('[role="dialog"]').element);
    await x.wrapper.get('[role="dialog"]').trigger("keydown", { key: "Escape" }); await flushPromises();
    expect(x.wrapper.get('[role="dialog"]').text()).toContain("a → b");
    expect(document.activeElement).toBe(x.wrapper.get('[role="dialog"]').element);
    expect(x.control.calls.filter(c => c.init.method === "POST")).toHaveLength(0);
  });
  it("resumed confirmed quit stays waiting with no cancel, while state/listen errors fail closed and stay safe", async () => {
    const x = setup(coreState({ kind: "stopping", quit_requested: true, quit_confirmed: true })); await flushPromises();
    expect(x.wrapper.get('[role="dialog"]').text()).toContain("等待 Core 退出"); expect(x.button("取消")).toBeUndefined();
    const core = fakeCore(); core.ipc.listen = async () => { throw "PRIVATE_TOKEN_DIAGNOSTIC"; };
    const wrapper = mount(App, { props: { transport: fakeControl().transport, coreIpc: core.ipc } }); wrappers.push(wrapper); await flushPromises();
    await wrapper.get("[data-services-entry]").trigger("click"); await flushPromises();
    expect(wrapper.text()).toContain("Core 状态错误：io"); expect(wrapper.text()).not.toContain("PRIVATE_TOKEN");
    expect(wrapper.findAll("button").some(b => ["停止", "启动"].includes(b.text()))).toBe(false);
  });
  it("renders log text escaped/sanitized and never renders raw IPC diagnostics", async () => {
    const x = setup(); await flushPromises(); const invoke = x.core.ipc.invoke;
    x.core.ipc.invoke = (command, args) => command === "core_log_tail" ? Promise.resolve('<img src=x>\u001b[31mred\u200b') : invoke(command, args);
    await x.wrapper.get("[data-services-entry]").trigger("click"); await flushPromises(); await x.wrapper.get('[data-segment-value="startup"]').trigger("click"); await x.wrapper.get("[data-logs-refresh]").trigger("click"); await flushPromises();
    const startup = x.wrapper.get('[data-log-source="startup"]');
    expect(x.core.calls.length).toBeGreaterThan(0);
    expect(startup.text()).toContain("<img src=x>"); expect(startup.find("img").exists()).toBe(false);
    expect(startup.text()).not.toContain("\u001b"); expect(startup.text()).not.toContain("\u200b");
    x.core.ipc.invoke = async () => { throw "PRIVATE_TOKEN_DIAGNOSTIC"; };
    await x.wrapper.get("[data-logs-refresh]").trigger("click"); await flushPromises();
    expect(x.wrapper.text()).toContain("读取日志失败：io"); expect(x.wrapper.text()).not.toContain("PRIVATE_TOKEN");
  });
  it("preserves multiline log boundaries including empty and trailing lines in DOM text", async () => {
    const x = setup(); await flushPromises(); const invoke = x.core.ipc.invoke;
    x.core.ipc.invoke = (command, args) => command === "core_log_tail"
      ? Promise.resolve('\nline-one\u001b[31m\n\n<img src=x>line-two\u200b\r\n尾行\u0000\n') : invoke(command, args);
    await x.wrapper.get("[data-services-entry]").trigger("click"); await flushPromises(); await x.wrapper.get('[data-segment-value="startup"]').trigger("click"); await x.wrapper.get("[data-logs-refresh]").trigger("click"); await flushPromises();
    expect(x.wrapper.get('[data-log-source="startup"]').element.textContent).toBe('\nline-one\n\n<img src=x>line-two\n尾行\n');
    expect(x.wrapper.find("img").exists()).toBe(false);
  });
});


describe("managed native App wiring", () => {
  it("configured unavailable proof blocks production-like business fetches without a permissive dev fallback", async () => {
    const core = fakeCore(), manager = fakeManager(); manager.raw.native_seam.compatibility = null;
    core.ipc.manager = manager.ipc;
    const control = fakeControl();
    const w = mount(App, {props:{coreIpc:core.ipc,transport:control.transport}}); wrappers.push(w);
    await flushPromises();
    await w.get("[data-services-entry]").trigger("click"); await flushPromises();
    expect(control.calls).toHaveLength(0);
    expect(w.get("[data-core-diagnostics]").text()).toContain("等待 Core 验证");
    expect(w.get("[data-core-diagnostics]").text()).not.toContain("版本不兼容");
  });
  it("busy idle-update proof loss waits for verification, blocks reads and recovers before rejecting a real mismatch", async () => {
    vi.useFakeTimers();
    const core = fakeCore(), manager = fakeManager();core.ipc.manager = manager.ipc;
    const p = manager.raw.native_seam.compatibility!;
    const raw = fixture(); raw.core_build = {...p.build};raw.core = {...p.identity,...p.build,test:true,state:'running'};
    raw.status.inflight_requests = 1;
    manager.raw.status.job = {operation_id:'d'.repeat(32),kind:'idle_restart',state:'waiting_idle',result_code:null};
    const control = fakeControl(raw);
    const w = mount(App, {props:{coreIpc:core.ipc,transport:control.transport}});wrappers.push(w);
    await flushPromises();await w.get("[data-services-entry]").trigger("click");await flushPromises();expect(w.text()).toContain("协议兼容已校验");
    expect(control.calls.filter(c => c.url.endsWith('/events'))).toHaveLength(1);
    control.emit({...raw,sequence:'2'});await flushPromises();expect(w.text()).toContain("0.1.0");
    const configReads = control.calls.filter(c=>c.url.endsWith('/config')).length;expect(configReads).toBeGreaterThan(0);
    manager.raw.native_seam.compatibility=null;manager.emit();await flushPromises();
    expect(control.cancelled).toBe(1);
    expect(w.get("[data-core-diagnostics]").text()).toContain("等待 Core 验证");
    expect(w.get("[data-core-diagnostics]").text()).not.toContain("版本不兼容");
    expect(w.text()).toContain("等待自然空闲");
    const count=control.calls.length;
    const stop = w.findAll('button').find(b=>b.text()==='停止');expect(stop).toBeDefined();
    expect(control.calls.length).toBe(count);
    await vi.advanceTimersByTimeAsync(1100);expect(control.calls.length).toBe(count);
    manager.raw.native_seam.compatibility=structuredClone(p);manager.emit();await flushPromises();
    expect(w.get("[data-core-diagnostics]").text()).toContain("协议兼容已校验");
    expect(control.calls.filter(c=>c.url.endsWith('/events'))).toHaveLength(2);
    control.emit({...raw,sequence:'3',api_version:999});await flushPromises();
    expect(w.get("[data-core-diagnostics]").text()).toContain("版本不兼容");
  });
});


it("exact old wrapper retains protected manual stop while business and force remain unavailable", async () => {
  const core = fakeCore(), manager = fakeManager(); delete manager.raw.native_seam; core.ipc.manager = manager.ipc;
  const control = fakeControl();
  const w = mount(App,{props:{coreIpc:core.ipc,transport:control.transport,settingsInvoke:async command=>command==='settings_get'?{router_path:'/fake/router',config_path:null,state_dir:null}:{router_source:'custom',router_available:true,effective_router_path:'/fake/router',config_path:'/fake/config',state_dir:'/fake/state',control_addr:null,config_error:null,token:'ok'}}});wrappers.push(w);await flushPromises();await w.get("[data-services-entry]").trigger("click");await flushPromises();
  expect(control.calls).toHaveLength(0);expect(w.findAll('button').some(b=>b.text()==='强制结束')).toBe(false);
  const stop=w.findAll('button').find(b=>b.text()==='停止')!;await stop.trigger('click');await flushPromises();
  expect(core.calls.filter(c=>c.command==='core_manage')).toHaveLength(1);
  expect(manager.calls.filter(c=>c.command==='manager_action')).toHaveLength(0);
});


it.each([true,false])("manager connected=%s controls force independently of unavailable business HTTP", async connected => {
  const core=fakeCore(),manager=fakeManager();core.ipc.manager=manager.ipc;
  const identity=manager.raw.status.core.identity;
  manager.raw.status.manual_stop={operation_id:'2'.repeat(32),core:identity,stop_elapsed_ms:40000,force:{kind:'eligible'}};
  manager.raw.native_seam.compatibility=null;manager.raw.connected=connected;manager.raw.core.connected=connected;manager.raw.core.kind=connected?'stopping':'unknown';
  const control=fakeControl();const w=mount(App,{props:{coreIpc:core.ipc,transport:control.transport}});wrappers.push(w);await flushPromises();await w.get("[data-services-entry]").trigger("click");await flushPromises();
  const force=w.findAll('button').find(b=>b.text()==='强制结束');
  if(connected){expect(force).toBeDefined();await force!.trigger('click');await w.findAll('button').find(b=>b.text()==='确认强制结束')!.trigger('click');await flushPromises();expect(manager.calls.filter(c=>c.command==='manager_action')).toHaveLength(1);}
  else expect(force).toBeUndefined();
  expect(core.calls.filter(c=>c.command==='core_stop')).toHaveLength(0);expect(control.calls).toHaveLength(0);
});

function managedApp(options:{count?:number|null;auto?:boolean;settingsReady?:Promise<void>;manager?:ReturnType<typeof fakeManager>;core?:ReturnType<typeof fakeCore>}={}) {
  const core=options.core??fakeCore(),manager=options.manager??fakeManager();core.ipc.manager=manager.ipc;
  const p=manager.raw.native_seam?.compatibility;
  const raw=fixture();if(p){raw.core_build={...p.build};raw.core={...p.identity,...p.build,test:true,state:'running'};}
  raw.status.inflight_requests=options.count??0;
  if(options.count===null)manager.raw.native_seam.compatibility=null;
  const control=fakeControl(raw);
  const settingsInvoke=async(command:string)=>{await options.settingsReady;return command==='settings_get'?{router_path:'/fake/router',config_path:null,state_dir:null,auto_start_core:options.auto??false}:{router_source:'custom',router_available:true,effective_router_path:'/fake/router',config_path:'/fake/config',state_dir:'/fake/state',control_addr:null,config_error:null,token:'ok'};};
  const w=mount(App,{props:{coreIpc:core.ipc,transport:control.transport,settingsInvoke}});wrappers.push(w);
  return{core,manager,control,raw,w,button:(text:string)=>w.findAll('button').find(b=>b.text()===text)!,actions:()=>manager.calls.filter(c=>c.command==='manager_action')};
}
function absentManager(){const manager=fakeManager();manager.raw.status.core={state:'absent',identity:null,build:null};manager.raw.core.kind='none';manager.raw.core.elapsed_ms=0;manager.raw.native_seam.compatibility=null;return manager;}
it.each([['stop',0],['stop',null],['stop',2],['restart',0],['restart',null],['restart',2]] as const)('modern %s count %s requires visible explicit confirmation before true consent',async (action,count)=>{
  const x=managedApp({count});await flushPromises();await x.w.get("[data-services-entry]").trigger("click");await flushPromises();const label=action==='stop'?'停止':'重启当前版本…',accept=action==='stop'?'确认停止':'确认重启';await x.button(label).trigger('click');
  expect(x.w.find('[role="dialog"]').exists()).toBe(true);expect(x.actions()).toHaveLength(0);
  expect(x.w.get('[role="dialog"]').text()).toContain(count===null?'未知':String(count));
  await x.button('取消').trigger('click');expect(x.actions()).toHaveLength(0);
  await x.button(label).trigger('click');const confirm=x.button(accept);await confirm.trigger('click');await confirm.trigger('click');await flushPromises();
  expect(x.actions()).toHaveLength(1);expect((x.actions()[0].args!.action as any).command.confirmed_inflight).toBe(true);
});
it('changed activity availability/value closes modern confirmation without retargeting',async()=>{
  const x=managedApp({count:2});await flushPromises();await x.w.get("[data-services-entry]").trigger("click");await flushPromises();await x.button('停止').trigger('click');
  x.control.emit({...x.raw,sequence:'2',status:{...x.raw.status,inflight_requests:3}});await flushPromises();
  expect(x.w.find('[role="dialog"]').exists()).toBe(false);expect(x.actions()).toHaveLength(0);
  await x.button('停止').trigger('click');await x.button('断开').trigger('click');await flushPromises();
  expect(x.w.find('[role="dialog"]').exists()).toBe(false);expect(x.actions()).toHaveLength(0);
});
it.each([true,false])('initial authoritative absent manager honors stored startup opt-in %s once without HTTP',async auto=>{
  const x=managedApp({auto,manager:absentManager()});await flushPromises();
  expect(x.core.calls.filter(c=>c.command==='core_start')).toHaveLength(auto?1:0);expect(x.control.calls).toHaveLength(0);
  x.manager.emit();x.manager.emit();await flushPromises();expect(x.core.calls.filter(c=>c.command==='core_start')).toHaveLength(auto?1:0);
});
it.each(['running','unverified','disconnected','rejected','invalid','late','superseded'])('initial %s outcome never becomes a later absence startup',async kind=>{
  let time=0;vi.spyOn(performance,'now').mockImplementation(()=>time);const manager=kind==='running'?fakeManager():absentManager();
  if(kind==='unverified')manager.raw.status.core={state:'unverified',identity:null,build:null};
  if(kind==='disconnected'){manager.raw.connected=false;manager.raw.core.connected=false;manager.raw.core.kind='unknown';}
  const initial=manager.observation();const invoke=manager.ipc.invoke;let finish!:(v:unknown)=>void;
  if(['rejected','invalid','late','superseded'].includes(kind))manager.ipc.invoke=(command,args)=>command==='manager_status'?kind==='rejected'?Promise.reject({code:'io'}):kind==='invalid'?Promise.resolve({unexpected:true}):new Promise(r=>finish=r):invoke(command,args);
  const x=managedApp({auto:true,manager});await flushPromises();
  if(kind==='superseded')manager.emit();if(kind==='late')time=3000;if(finish)finish(initial);await flushPromises();
  manager.raw.status.core={state:'absent',identity:null,build:null};manager.raw.native_seam.compatibility=null;manager.raw.connected=true;manager.raw.core.connected=true;manager.raw.core.kind='none';time+=100;manager.emit();await flushPromises();
  expect(x.core.calls.filter(c=>c.command==='core_start')).toHaveLength(0);vi.restoreAllMocks();
});
it.each([1000,3000])('delayed settings preserve original absent outcome and freshness at %sms',async delay=>{
  let time=0;vi.spyOn(performance,'now').mockImplementation(()=>time);let ready!:()=>void;const settingsReady=new Promise<void>(r=>ready=r);
  const x=managedApp({auto:true,manager:absentManager(),settingsReady});await flushPromises();time=delay;ready();await flushPromises();
  expect(x.core.calls.filter(c=>c.command==='core_start')).toHaveLength(delay<3000?1:0);vi.restoreAllMocks();
});
it.each([false,true])('lifecycle suspension resumes after authoritative new running proof; user disconnect=%s wins',async userDisconnect=>{
  let time=0;vi.spyOn(performance,'now').mockImplementation(()=>time);const x=managedApp({count:2});await flushPromises();await x.w.get("[data-services-entry]").trigger("click");await flushPromises();
  await x.button('重启当前版本…').trigger('click');await x.button('确认重启').trigger('click');await flushPromises();expect(x.actions()).toHaveLength(1);
  x.manager.raw.core.kind='stopping';x.manager.raw.native_seam.compatibility=null;x.manager.emit();await flushPromises();expect(x.control.cancelled).toBe(1);
  if(userDisconnect)await x.button('断开').trigger('click');
  const identity={pid:456,started_at:1700000000001};x.manager.raw.status.core.identity=identity;x.manager.raw.core.kind='running';
  x.manager.raw.native_seam.compatibility={kind:'verified_contract',identity,build:x.manager.raw.status.core.build,control_contract:{snapshot:'snapshot-v3-configured-v1',configuration:'configuration-v3-v1'}};
  // Public proof build has only version/commit.
  x.manager.raw.native_seam.compatibility.build={version:'0.1.0',commit:'a'.repeat(40)};
  x.raw.core={...identity,version:'0.1.0',commit:'a'.repeat(40),test:true,state:'running'};
  time=1100;x.manager.emit();await flushPromises();expect(x.control.calls.filter(c=>c.url.endsWith('/events'))).toHaveLength(userDisconnect?1:2);
  expect(x.actions()).toHaveLength(1);vi.restoreAllMocks();
});
it('retained older release snapshot survives disconnect then proof expiry without rendering strict mismatch',async()=>{
  vi.stubGlobal('__ROUTER_VERSION__','gui-release-2');vi.stubGlobal('__ROUTER_COMMIT__','f'.repeat(40));vi.resetModules();
  const ReleaseApp=(await import('../src/App.vue')).default;const build=(await import('../src/control/build-info')).CORE_BUILD;expect(build.version).toBe('gui-release-2');
  vi.useFakeTimers();const core=fakeCore(),manager=fakeManager();core.ipc.manager=manager.ipc;const p=manager.raw.native_seam.compatibility;
  const raw=fixture();raw.core_build=p.build;raw.core={...p.identity,...p.build,test:true,state:'running'};const control=fakeControl(raw);
  const w=mount(ReleaseApp,{props:{coreIpc:core.ipc,transport:control.transport}});wrappers.push(w);await flushPromises();await w.get("[data-services-entry]").trigger("click");await flushPromises();
  await w.findAll('button').find(b=>b.text()==='断开')!.trigger('click');await vi.advanceTimersByTimeAsync(3000);
  expect(w.text()).toContain('版本未校验');expect(w.text()).toContain('已断开');expect(control.calls.filter(c=>c.url.endsWith('/events'))).toHaveLength(1);
  vi.unstubAllGlobals();vi.resetModules();
});


it('startup failure, later reconnect and manager heartbeats never repeat the consumed opt-in',async()=>{
  let time=0;vi.spyOn(performance,'now').mockImplementation(()=>time);const core=fakeCore(),invoke=core.ipc.invoke;
  core.ipc.invoke=async(command,args)=>{const result=await invoke(command,args);if(command==='core_start')throw{code:'io'};return result;};
  const x=managedApp({auto:true,manager:absentManager(),core});await flushPromises();await x.w.get("[data-services-entry]").trigger("click");await flushPromises();expect(core.calls.filter(c=>c.command==='core_start')).toHaveLength(1);
  time=1100;x.manager.emit();await flushPromises();await x.button('重新连接').trigger('click');x.manager.emit();await flushPromises();expect(core.calls.filter(c=>c.command==='core_start')).toHaveLength(1);
});
it('settings delayed across a changed initial binding cannot start when absence returns',async()=>{
  let time=0;vi.spyOn(performance,'now').mockImplementation(()=>time);let ready!:()=>void;
  const x=managedApp({auto:true,manager:absentManager(),settingsReady:new Promise<void>(r=>ready=r)});await flushPromises();
  x.manager.raw.status.core={state:'unverified',identity:null,build:null};x.manager.emit();
  x.manager.raw.status.core={state:'absent',identity:null,build:null};x.manager.emit();time=1000;ready();await flushPromises();
  expect(x.core.calls.filter(c=>c.command==='core_start')).toHaveLength(0);
});
it('fresh business proof while Core remains stopping never opens a drain-holding SSE',async()=>{
  let time=0;vi.spyOn(performance,'now').mockImplementation(()=>time);const x=managedApp({count:2});await flushPromises();
  x.manager.raw.core.kind='stopping';x.manager.emit();await flushPromises();time=1100;x.manager.emit();await flushPromises();
  expect(x.control.calls.filter(c=>c.url.endsWith('/events'))).toHaveLength(1);expect(x.control.cancelled).toBe(1);expect(x.actions()).toHaveLength(0);
});
