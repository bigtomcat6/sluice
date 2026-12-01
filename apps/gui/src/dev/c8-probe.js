// DEBUG-only fixed C8 acceptance. Real rendered App controls/native commands;
// synthetic DOM clicks/keyboard events, not manual or hardware-input claims.
async function (mode) {
  if (window.__c8Probe) return;
  window.__c8Probe = true;
  const call = async action => {
    let timer;
    try {
      return await Promise.race([
        window.__TAURI_INTERNALS__.invoke("c4_probe", { action }),
        new Promise((_, reject) => { timer=setTimeout(()=>reject(new Error("c8_control_timeout")),5000); }),
      ]);
    } finally { clearTimeout(timer); }
  };
  const report = (step, ok = true) => call({kind:"report",step,ok});
  let stage;
  const trace = (value,edge) => { stage=value; return call({kind:"c8_trace",stage:value,edge}); };
  const check = ok => { if (!ok) throw new Error("c8_check"); };
  const sleep = ms => new Promise(resolve => setTimeout(resolve, ms));
  const all = (s, root = document) => [...root.querySelectorAll(s)];
  const one = s => document.querySelector(s);
  const text = n => n?.textContent?.trim() ?? "";
  const button = (label, root = document) => all("button",root).find(n => (n.getAttribute("data-page") || text(n)) === label);
  const enabled = n => n && !n.disabled && !n.closest("[inert], fieldset:disabled");
  const click = n => { check(enabled(n)); n.click(); };
  const wait = async (predicate, ms = 45000) => {
    const end=performance.now()+ms;
    while (!await predicate()) { if(performance.now()>end) throw new Error("c8_wait"); await sleep(50); }
  };
  // Window capture needs Screen Recording for the launching app. Without it the
  // functional stages still run; c8_acceptance.py reports the missing shots as NOT_RUN.
  const capture = async shot => {
    await sleep(150);
    try { check(await call({kind:"c8_capture",shot})); } catch (error) { if (error !== "capture_unavailable") throw error; }
  };
  const cards = () => all("[data-service-card]");
  const entry = () => one("[data-services-entry]");
  const connected = () => text(one("[data-service-core] [data-connection-summary] strong")) === "已连接";
  const pid = () => {
    const labels=all("dt",cards()[0]); const i=labels.findIndex(n=>text(n)==="PID");
    const value=Number(text(all("dd",cards()[0])[i])); check(Number.isSafeInteger(value)&&value>1); return value;
  };
  const measure = (metric,value) => call({kind:"measure",metric,value,sequence:"0"});
  const services = async () => { click(entry()); await wait(()=>cards().length===5); };
  const nav = async label => { click(button(label,one("nav"))); await wait(()=>text(one("main h1"))===({提供商:"AI 服务",运行状态:"用量 Usage"}[label]||label)); };
  const inflight = async value => {
    await trace(value,"enter");
    await nav("实时路由");
    await wait(()=>Number(one(".live-routing")?.getAttribute("data-live-inflight"))>0);
    await services();
    await trace(value,"return");
  };
  const modal = () => one('[role="dialog"][aria-label="确认 Core 操作"]');
  // The trial runs no lifecycle manager, so C8 inspects each dialog and leaves it without
  // confirming. Stopping, starting and restarting through the manager is outside C8.
  const inspectConfirmation = async (confirmLabel,shot,leave) => {
    await wait(()=>modal() && /进行中的 [1-9][0-9]* 个请求最多再等 30 秒/.test(text(modal())));
    const d=modal(); check(document.activeElement===d && button(confirmLabel,d));
    check(all('[role="status"]',d).every(n=>!text(n)));
    d.dispatchEvent(new KeyboardEvent("keydown",{key:"Tab",bubbles:true}));
    check(document.activeElement===all("button",d)[0]);
    d.dispatchEvent(new KeyboardEvent("keydown",{key:"Tab",shiftKey:true,bubbles:true}));
    check(document.activeElement===button("取消",d));
    if(shot) await capture(shot);
    leave(d); await wait(()=>!modal());
  };
  try {
    check(mode==="c8");
    await wait(()=>enabled(entry()));
    await services();
    await wait(()=>connected());
    check(!one('nav [data-page="服务"]') && all("[data-services-entry]").length===1);
    check(all("nav button[data-page]").map(n=>n.getAttribute("data-page")).join("|")==="路由|实时路由|提供商|模型|运行状态|脱敏|应用连接|OpenCode 配置|设置");
    check(entry().getAttribute("aria-current")==="page" && !one('nav [data-page][aria-current="page"]'));
    check(all('[role="status"]',entry()).length===3);
    for(const status of all('[role="status"]',entry())) {
      check(status.getAttribute("aria-live")==="polite" && status.getAttribute("title")===status.getAttribute("aria-label"));
      check(entry().getAttribute("aria-label").includes(status.getAttribute("title")));
    }
    check(text(cards()[0]).includes("其他方式启动") && text(cards()[0]).includes("测试 Core"));
    const external=pid(); await measure("c8_external_pid",external); await report("c8_ready"); await capture("ready");
    const cancel=d=>click(button("取消",d));
    const unchanged=()=>check(connected() && pid()===external);
    await inflight("external_inflight"); click(button("停止",cards()[0])); await inspectConfirmation("确认停止","stop_confirm",cancel); unchanged();
    // Exercise actual installed NSMenuItem target/action; same Vue confirmation.
    await inflight("stop_inflight"); await trace("tray_stop","enter");
    await call({kind:"c8_tray_stop"}); await trace("tray_stop","return");
    await inspectConfirmation("确认停止",null,d=>d.dispatchEvent(new KeyboardEvent("keydown",{key:"Escape",bubbles:true}))); unchanged();
    await inflight("restart_inflight"); await trace("tray_restart","enter");
    await call({kind:"c8_tray_restart"}); await trace("tray_restart","return");
    await inspectConfirmation("确认重启","restart_confirm",cancel); unchanged();
    await report("c8_confirmations");
    await trace("opencode","enter");
    await wait(()=>text(cards()[3]).includes("opencode.jsonc 里还有一份"));
    click(button("预览接入配置",cards()[3]));
    const preview=()=>one('[role="dialog"][aria-label="写入 OpenCode 配置"]');
    await wait(()=>preview() && enabled(button("写入",preview())));
    check(text(preview()).includes("先备份") && text(preview()).includes("model、small_model、agent/agents") && text(preview()).includes("保留旧 provider") && text(preview()).includes("opencode.jsonc"));
    check(text(preview().querySelector("pre")).includes("{file:") && !/Bearer |C4_SYNTHETIC/.test(text(preview())));
    await capture("opencode_preview"); click(button("写入",preview()));
    await wait(()=>!preview() && text(cards()[3]).includes("已写入；重启 OpenCode 后生效"));
    check(text(cards()[3]).includes("opencode.jsonc 里还有一份")); await capture("opencode_written"); await report("c8_opencode");
    await trace("opencode","return"); await trace("autostart","enter");
    await nav("设置"); const toggle=()=>one('input[name="autostart"]');
    await wait(()=>enabled(toggle())); check(toggle().checked===false); click(toggle());
    await sleep(50);
    await wait(()=>enabled(toggle()) && toggle().checked===true); await capture("autostart");
    click(toggle()); await sleep(50); await wait(()=>enabled(toggle()) && toggle().checked===false); await report("c8_autostart");
    await trace("autostart","return"); await trace("layout","enter");
    await services(); await call({kind:"c8_narrow"}); await sleep(500);
    const viewport=await call({kind:"c8_viewport",width:innerWidth,height:innerHeight,scale:devicePixelRatio});
    const lights=all("[data-light]",entry()), labels=all(".visually-hidden",entry());
    const bits=(nodes,predicate)=>nodes.reduce((mask,n,i)=>mask+(predicate(n)?2**i:0),0);
    const hidden=bits(labels,n=>n.getBoundingClientRect().width<=1);
    // Light colors follow the theme tokens, so resolve the expected value the same way.
    const token=name=>{const n=document.createElement("i"); n.setAttribute("style",`background:var(${name})`); document.body.append(n); const value=getComputedStyle(n).backgroundColor; n.remove(); return value;};
    const colors={green:token("--success"),yellow:token("--warning"),red:token("--danger"),gray:"rgb(133, 139, 149)"};
    const rgb=value=>{const m=/^rgb\((\d+), (\d+), (\d+)\)$/.exec(value);return m?1+Number(m[1])*65536+Number(m[2])*256+Number(m[3]):0;};
    for(let i=0;i<Math.min(lights.length,3);i++) {
      await measure(`c8_color${i}`,rgb(getComputedStyle(lights[i]).backgroundColor));
      await measure(`c8_expected_color${i}`,rgb(colors[lights[i].getAttribute("data-color")]));
    }
    const colorBits=bits(lights,n=>getComputedStyle(n).backgroundColor===colors[n.getAttribute("data-color")]);
    const settings=one('nav [data-page="设置"]'), settingsRect=settings.getBoundingClientRect(), rect=entry().getBoundingClientRect(); entry().focus();
    const predicates={c8_viewport_ok:viewport,c8_labels_ok:lights.length===3 && labels.length>0 && hidden===2**labels.length-1,
      c8_colors_ok:lights.length===3 && colorBits===7,c8_bottom_ok:settingsRect.bottom<=innerHeight && innerHeight-settingsRect.bottom<=16 && rect.bottom<=settingsRect.top,
      c8_focus_ok:document.activeElement===entry()};
    for(const [metric,value] of Object.entries({c8_inner_width:innerWidth,c8_inner_height:innerHeight,c8_dpr:devicePixelRatio,
      c8_light_count:lights.length,c8_label_count:labels.length,c8_hidden_bits:hidden,c8_color_bits:colorBits,
      c8_entry_top:rect.top,c8_entry_bottom:rect.bottom,...predicates})) await measure(metric,Number(value));
    check(Object.values(predicates).every(Boolean)); await capture("narrow"); await report("c8_layout");
    await trace("layout","return"); await trace("logs","enter");
    await call({kind:"set_wide"}); await sleep(300);
    check(await call({kind:"c8_logs",sample:"before_refresh"}));
    click(one("[data-logs-refresh]",cards()[4]));
    await wait(()=>text(cards()[4].querySelector("pre")) && !text(cards()[4]).includes("日志不可用"));
    check(await call({kind:"c8_logs",sample:"after_refresh"}));
    const manualLogs=text(cards()[4].querySelector("pre")); await sleep(31000);
    check(await call({kind:"c8_logs",sample:"after_idle"})); check(text(cards()[4].querySelector("pre"))===manualLogs);
    await wait(()=>text(cards()[1]).includes("正常") && !text(cards()[1]).includes("尚未检查"),35000);
    cards()[1].scrollIntoView({block:"center"}); await capture("health");
    check(!/Bearer |C4_SYNTHETIC|[\u202a-\u202e]/.test(text(cards()[4])));
    cards()[4].scrollIntoView({block:"end"}); await capture("logs");
    await trace("logs","return"); await report("c8_complete"); await report("probe_complete");
  } catch {
    try { if(stage) await trace(stage,"failed"); } catch { /* No unbounded diagnostic wait. */ }
    try { if(mode==="c8")await capture("failed"); } catch { /* Failure stays failed even if capture is unavailable. */ }
    await report("failed",false);
  }
}
