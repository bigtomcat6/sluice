// @vitest-environment jsdom
import { afterEach, expect, it } from "vitest";
import { mount, flushPromises } from "@vue/test-utils";
import App from "../src/App.vue";
import Settings from "../src/pages/Settings.vue";
import { fakeCore } from "./fake-core";
import { fakeControl } from "./fake-control";
import { decodeSettings } from "../src/transport/settings";
const wrappers: ReturnType<typeof mount>[]=[];
afterEach(()=>{wrappers.splice(0).forEach(w=>w.unmount());document.body.replaceChildren();});
it("bundled Core starts with an empty saved path when the current app contains Core",async()=>{
 const core=fakeCore(),control=fakeControl();
 const settingsInvoke=async(command:string)=>command==='settings_get' ? {router_source:'bundled',router_path:'',config_path:null,state_dir:null,auto_start_core:false} : {router_source:'bundled',effective_router_path:'/Applications/Sluice.app/Contents/MacOS/sluice',router_available:true,config_path:'/fake/config',state_dir:'/fake/state',control_addr:null,config_error:null,token:'missing'};
 const wrapper=mount(App,{attachTo:document.body,props:{transport:control.transport,settingsInvoke,coreIpc:core.ipc}});wrappers.push(wrapper);
 await flushPromises();await wrapper.get('[data-services-entry]').trigger('click');await flushPromises();await wrapper.findAll('button').find(b=>b.text()==='断开')!.trigger('click');await flushPromises();
 const start=wrapper.findAll('button').find(b=>b.text()==='启动')!;
 expect(start.attributes('disabled')).toBeUndefined();await start.trigger('click');await flushPromises();
 expect(core.calls.some(c=>c.command==='core_start')).toBe(true);
});
it("custom empty paths remain unavailable and legacy nonempty choices remain custom",()=>{
 expect(decodeSettings({router_path:'/custom/router',config_path:null,state_dir:null}).router_source).toBe('custom');
 expect(decodeSettings({router_path:'',config_path:null,state_dir:null}).router_source).toBe('bundled');
 expect(()=>decodeSettings({router_source:'other',router_path:'',config_path:null,state_dir:null})).toThrow();
});
it("switching to bundled preserves data paths and auto-start without persisting an effective app path",async()=>{
 let saved:unknown;
 const settingsInvoke=async(command:string,args?:Record<string,unknown>)=>{
  if(command==='settings_get')return {router_source:'custom',router_path:'/custom/router',config_path:'/keep/config',state_dir:'/keep/state',auto_start_core:true};
  if(command==='settings_set'){saved=args?.settings;return;}
  if(command==='autostart_status')return false;
  if(command==='settings_inspect')return {router_source:'bundled',router_available:true,effective_router_path:'/new app/Contents/MacOS/sluice',config_path:'/keep/config',state_dir:'/keep/state',control_addr:null,config_error:null,token:'ok'};
 };
 const wrapper=mount(Settings,{props:{settingsInvoke}});wrappers.push(wrapper);await flushPromises();
 await wrapper.get('select[name="router_source"]').setValue('bundled');await wrapper.get('form').trigger('submit');await flushPromises();
 expect(saved).toEqual({router_source:'bundled',router_path:'',config_path:'/keep/config',state_dir:'/keep/state',auto_start_core:true});
});
