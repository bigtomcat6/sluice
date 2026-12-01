// @vitest-environment jsdom
import {afterEach,expect,it} from 'vitest';
import {mount,flushPromises} from '@vue/test-utils';
import App from '../src/App.vue';
import {fakeCore,coreState} from './fake-core';
import {fakeManager} from './fake-manager';
import {fakeControl,fixture} from './fake-control';
const wrappers:ReturnType<typeof mount>[]=[];
afterEach(()=>{wrappers.splice(0).forEach(w=>w.unmount());document.body.replaceChildren();});
function setup(){
 const manager=fakeManager(),core=fakeCore(coreState({kind:'running'})),s=fixture();
 s.core_build={version:'0.1.0',commit:'a'.repeat(40)};s.core={pid:123,started_at:1700000000000,version:'0.1.0',commit:'a'.repeat(40),state:'running',test:false};
 const control=fakeControl(s);core.ipc.manager=manager.ipc;
 const wrapper=mount(App,{attachTo:document.body,props:{coreIpc:core.ipc,transport:control.transport,settingsInvoke:async c=>c==='settings_get'?{router_path:'/fake/router',config_path:null,state_dir:null}:{router_source:'custom',router_available:true,effective_router_path:'/fake/router',config_path:'/fake/config',state_dir:'/fake/state',control_addr:null,config_error:null,token:'ok',app_source:'/Applications/Test.app'},trayIpc:{update:async()=>{},listen:async()=>()=>{}},coreToolsIpc:{migrationStatus:async()=>false,migrate:async()=>{},integrate:async()=>''}}});wrappers.push(wrapper);return {wrapper,manager,core,control};
}
it('service status navigates directly without disclosure and focuses the Core heading',async()=>{
 const x=setup();await flushPromises();expect(x.wrapper.find('header details.connection-details').exists()).toBe(false);
 const entry=x.wrapper.get('[data-services-entry]');expect(entry.element.tagName).toBe('BUTTON');await entry.trigger('click');await flushPromises();
 expect(x.wrapper.findAll('[data-service-card]')).toHaveLength(5);expect(document.activeElement).toBe(x.wrapper.get('[data-core-heading]').element);
 const calls=x.manager.calls.length;await x.wrapper.get('[data-services-entry]').trigger('click');await flushPromises();expect(document.activeElement).toBe(x.wrapper.get('[data-core-heading]').element);expect(x.manager.calls.length).toBe(calls);
});
it('offline service status still opens diagnostics and navigation preserves pending upgrade without mutation',async()=>{
 const x=setup();x.manager.raw.status.job={operation_id:'a'.repeat(32),kind:'idle_restart',state:'waiting_idle',result_code:null};await flushPromises();
 await x.wrapper.get('[data-services-entry]').trigger('click');await flushPromises();await x.wrapper.get('[data-disconnect]').trigger('click');await flushPromises();
 await x.wrapper.get('[data-services-entry]').trigger('click');await flushPromises();expect(x.wrapper.get('[data-core-service]').text()).toContain('等待自然空闲');expect(x.wrapper.find('[data-reconnect]').exists()).toBe(true);expect(x.manager.calls.filter(c=>c.command==='manager_action')).toHaveLength(0);
});
it('shared modal blocks service navigation and cancellation returns focus',async()=>{
 const x=setup();await flushPromises();await x.wrapper.get('[data-services-entry]').trigger('click');await flushPromises();const stop=x.wrapper.get('[data-core-stop]');(stop.element as HTMLElement).focus();await stop.trigger('click');await flushPromises();
 expect(x.wrapper.get('[data-services-entry]').attributes('disabled')).toBeDefined();await x.wrapper.get('[role=dialog]').trigger('keydown',{key:'Escape'});await flushPromises();expect(document.activeElement).toBe(stop.element);expect(x.manager.calls.filter(c=>c.command==='manager_action')).toHaveLength(0);
});
it('unfinished route edit blocks service navigation, then cancellation permits heading focus without controller recreation',async()=>{const x=setup();await flushPromises();await x.wrapper.get('[data-card="target"]').trigger('click');await flushPromises();expect(x.wrapper.get('[data-services-entry]').attributes('disabled')).toBeDefined();expect(x.wrapper.find('[data-core-service]').exists()).toBe(false);});
it('a superseding page choice prevents the asynchronous heading focus from stealing focus',async()=>{const x=setup();await flushPromises();const settings=x.wrapper.get<HTMLButtonElement>('[data-page="设置"]');settings.element.focus();const entering=x.wrapper.get('[data-services-entry]').trigger('click');const superseding=settings.trigger('click');await Promise.all([entering,superseding]);await flushPromises();expect(x.wrapper.find('[data-core-service]').exists()).toBe(false);expect(document.activeElement).toBe(settings.element);expect(x.manager.calls.filter(c=>c.command==='manager_action')).toHaveLength(0);});
