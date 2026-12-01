// @vitest-environment jsdom
import { expect,it } from "vitest";
import { mount,flushPromises } from "@vue/test-utils";
import App from "../src/App.vue";
import { fakeControl } from "./fake-control";
import { fakeCore } from "./fake-core";
import { document as privacyDocument, withModel, withSelection, summary, record } from "./control/privacy-fixtures";

type PrivacyDocument = ReturnType<typeof privacyDocument>;
// Mounts the real App and probe against a local privacy fake. afterRemove models
// what a NEW post-removal GET observes, including concurrent editor changes.
function mountedProbe(afterRemove:(doc:PrivacyDocument)=>PrivacyDocument=doc=>doc,failPreview=false) {
  const reports:string[]=[],diagnostics:{stage:string;status:string}[]=[];let savedWords:unknown,reloadFlags:unknown;let puts=0,cleared=false,removed=false;
  Object.defineProperty(window,"__privacyTrial",{configurable:true,value:{nonce:"a".repeat(32),document:1}});
  const fake=fakeControl(),original=fake.transport.fetch;
  fake.transport.fetch=async(url,init)=>{
    if(url.endsWith("/privacy")){
      if(init.method==="PUT"){puts++;savedWords=JSON.parse(String(init.body)).settings.words;}
      let doc=withModel(privacyDocument(),"astrlink-guard",{installed:puts>0&&!removed});doc.revision=puts?"rev-2":"rev-1";
      if(puts)doc.settings={...doc.settings,enabled:true,personal:true,model_enabled:!removed};
      return new Response(JSON.stringify(removed?afterRemove(doc):doc));
    }
    if(url.endsWith("/preview"))return new Response(JSON.stringify({text:"masked",simulation:true,truncated:false,hits:failPreview?[]:[{id:"h1",kind:"TERM",by:"word",action:"mask",placeholder:"masked",length:22,count:1}]}));
    if(url.endsWith("/model/cancel")||url.endsWith("/model/remove")){removed=url.endsWith("/remove");const doc=privacyDocument();return new Response(JSON.stringify(doc.model));}
    if(url.endsWith("/clear")){cleared=true;return new Response(JSON.stringify(summary()));}
    if(url.includes("/masking/summary"))return new Response(JSON.stringify(summary()));
    if(url.includes("/masking/records?"))return new Response(JSON.stringify({records:cleared?[]:[1,2,3].map(n=>({...record(),id:`r${n}`,counts:{masked:1,restored:1,warned:0,blocked:0}})),next_cursor:"",coverage:"complete",truncated:false}));
    return original(url,init);
  };
  Object.defineProperty(window,"__TAURI_INTERNALS__",{configurable:true,value:{invoke:async(command:string,args:{action:{kind:string;stage?:string;status?:string;flags?:unknown;observation?:{step:string}}})=>{
    if(command==="privacy_probe"){if(args.action.kind==="reload_state"){reloadFlags=args.action.flags;return true;}if(args.action.kind==="diagnostic"){diagnostics.push({stage:args.action.stage!,status:args.action.status!});return true;}reports.push(args.action.observation?.step??args.action.kind);return true;}return null;
  }}});
  const w=mount(App,{props:{transport:fake.transport,coreIpc:fakeCore().ipc,trayIpc:{update:async()=>{},listen:async()=>()=>{}},coreToolsIpc:{migrationStatus:async()=>false,migrate:async()=>{},integrate:async()=>""},settingsInvoke:async cmd=>cmd==="settings_get"?{router_path:"",config_path:null,state_dir:null,auto_start_core:false}:null}});
  return {reports,diagnostics,fake,w,get puts(){return puts;},get savedWords(){return savedWords;},get reloadFlags(){return reloadFlags;},get cleared(){return cleared;},get removed(){return removed;},
    close(){w.unmount();delete (window as unknown as Record<string,unknown>).__privacyTrial;delete (window as unknown as Record<string,unknown>).__TAURI_INTERNALS__;}};
}

it.each([false,true])("native mounted probe reports safe progress and handles preview failure=%s",async(failPreview)=>{
  const x=mountedProbe(doc=>doc,failPreview);
  try {
    await flushPromises();
    expect(x.reports.includes("mounted")).toBe(true);
    expect(x.puts).toBe(1);
    expect(x.reloadFlags).toEqual({reload_returned:true,current_identity:true,controller_available:true,document_available:true,has_draft:true,unsupported:false,model_supported:true,model_installed:false});
    expect(x.savedWords).toEqual(["native@example.invalid"]);
    expect(x.diagnostics).toContainEqual({stage:"waiting_connection",status:"started"});
    expect(x.reports.includes("saved")).toBe(true);
    await flushPromises();await flushPromises();
    if(failPreview){
      expect(x.diagnostics).toContainEqual({stage:"preview",status:"failed"});
      expect(x.reports.includes("finish") || x.cleared || x.removed).toBe(false);
      return;
    }
    expect(x.reports.includes("finish") && x.cleared && x.removed).toBe(true);
    expect(x.reports.filter(r=>!["request","finish"].includes(r)).join(",")).toBe("mounted,saved,preview,ordinary,stream,tools,observed,cleared,cancelled,unloaded,cleanup");
    expect(x.fake.calls.filter(c=>c.url.endsWith("/events")).length).toBe(1);
  }finally{x.close();}
});

it("native probe checks the original removed target even if the selection changed",async()=>{
  // Another editor changes the selection after the removal POST. The probe must
  // still check models[originalID] for the target it asked to remove.
  const x=mountedProbe(doc=>withSelection(withModel({...withModel(doc,"astrlink-guard",{installed:false,running:false}),settings:{...doc.settings,model_enabled:false}},"privacy-filter-q8",{installed:true}),"privacy-filter-q8"));
  try {
    await flushPromises();await flushPromises();
    expect(x.removed).toBe(true);expect(x.reports.includes("unloaded")).toBe(true);
    expect(x.diagnostics.filter(d=>d.status==="failed")).toEqual([]);expect(x.reports.includes("finish")).toBe(true);
  }finally{x.close();}
});

it("native probe fails unloaded when the removed target is still reported installed",async()=>{
  const x=mountedProbe(doc=>withModel({...doc,settings:{...doc.settings,model_enabled:false}},"astrlink-guard",{installed:true,running:true}));
  try {
    await flushPromises();await flushPromises();
    expect(x.diagnostics).toContainEqual({stage:"unloaded",status:"failed"});expect(x.reports.includes("finish")).toBe(false);
  }finally{x.close();}
});
