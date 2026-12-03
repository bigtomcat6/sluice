// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from "vitest";
import { readFileSync } from "node:fs";
import { ref } from "vue";
import { flushPromises, mount } from "@vue/test-utils";
import ProviderQuota from "../src/components/ProviderQuota.vue";
import { hasListQuota, type ProviderQuotaModel } from "../src/composables/useProviderQuota";
import { QUOTA_TEST_REFRESH, mountQuotaWithToolbar } from "./quota-host";
import Providers from "../src/pages/Providers.vue";
import { decodeConfig } from "../src/control/config-client";
import { configFixture } from "./config-fixture";
import { hotSnapshotFixture } from "./control/test-fixtures";
import { decodeQuota, getQuota } from "../src/control/quota-client";
import type { FetchLike, HttpResponse } from "../src/control/api/client";
const revision="a".repeat(64), other="b".repeat(64);
const report=(provider="a",config_revision=revision)=>({provider,vendor:"opencode-go",config_revision,status:"ready",checked_at:"2026-10-27T08:00:00Z",updated_at:"2026-10-27T08:00:00Z",plan:{id:"go",resets_at:null},windows:[{id:"rolling",unit:"percent",used:null,limit:null,remaining:null,used_percent:null,limited:null,resets_at:null},{id:"weekly",unit:"percent",used:0,limit:100,remaining:100,used_percent:0,limited:false,resets_at:"2026-10-28T08:00:00Z"}],balances:[]});
const response=(value:unknown,status=200):HttpResponse=>({ok:status===200,status,body:new ReadableStream({start(c){c.enqueue(new TextEncoder().encode(JSON.stringify(value)));c.close();}})});
afterEach(()=>{vi.useRealTimers();});
describe("quota decoder",()=>{
 it("preserves unknown versus zero and discards unknown fields",()=>{const r=decodeQuota({...report(),secret:"SECRET"},"a",revision);expect(r.windows[0].used_percent).toBeNull();expect(r.windows[1].used_percent).toBe(0);expect(JSON.stringify(r)).not.toContain("SECRET");});
 it("retains only a real plan auto-renew flag and keeps an absent or malformed one unknown",()=>{
  for(const auto_renew of [true,false]) expect(decodeQuota({...report(),plan:{id:"go",resets_at:null,auto_renew}},"a",revision).plan).toEqual({id:"go",resets_at:null,auto_renew});
  for(const auto_renew of [undefined,null,"true",1,0,{},[]]) {
   const plan={id:"go",resets_at:null} as Record<string,unknown>;
   if(auto_renew!==undefined) plan.auto_renew=auto_renew;
   expect(decodeQuota({...report(),plan},"a",revision).plan).toEqual({id:"go",resets_at:null});
  }
 });
 it("accepts an explicit null, a populated projection and an older Core that omits it",()=>{
  expect(decodeQuota({...report(),exhaustion:null},"a",revision).exhaustion).toBeNull();
  expect(decodeQuota(report(),"a",revision).exhaustion).toBeNull();
  expect(decodeQuota({...report(),exhaustion:{windows:["weekly"],resets_at:"2026-10-30T08:00:00Z"}},"a",revision).exhaustion).toEqual({windows:["weekly"],resets_at:"2026-10-30T08:00:00Z"});
  expect(decodeQuota({...report(),exhaustion:{windows:["free","plan"],resets_at:null}},"a",revision).exhaustion).toEqual({windows:["free","plan"],resets_at:null});
 });
 it("rejects a malformed exhaustion projection",()=>{for(const exhaustion of [{windows:[],resets_at:null},{windows:["secret"],resets_at:null},{windows:["weekly"],resets_at:"SECRET"},{windows:["weekly"]},Array(33).fill("weekly")])expect(()=>decodeQuota({...report(),exhaustion},"a",revision)).toThrow(/^invalid_quota$/);});
 it("rejects mismatched identity, malformed numeric values and unbounded collections safely",()=>{for(const raw of [report("b"),report("a",other),{...report(),status:"SECRET"},{...report(),windows:[{...report().windows[0],used_percent:-1}]},{...report(),balances:Array(65).fill({id:"free",unit:"credits",remaining:1})}])expect(()=>decodeQuota(raw,"a",revision)).toThrow(/^invalid_quota$/);});
 it("bounds streamed replies and never returns raw errors",async()=>{const fetch:FetchLike=async()=>response("SECRET".repeat(12000));await expect(getQuota({baseUrl:"x",token:"",fetch,signal:new AbortController().signal},"a",revision)).rejects.toThrow(/^invalid_quota$/);});
});
describe("clinepass quota decoder",()=>{
 const cp=(over:Record<string,unknown>={})=>({provider:"cp",vendor:"clinepass",config_revision:revision,status:"ready",checked_at:"2026-11-17T08:00:00Z",updated_at:"2026-11-17T08:00:00Z",plan:null,
  windows:[
   {id:"rolling",unit:"percent",used:12.5,limit:100,remaining:87.5,used_percent:12.5,limited:null,resets_at:"2026-11-17T12:00:00Z"},
   {id:"weekly",unit:"percent",used:0,limit:100,remaining:100,used_percent:0,limited:null,resets_at:"2026-11-20T00:00:00Z"},
   {id:"monthly",unit:"percent",used:40,limit:100,remaining:60,used_percent:40,limited:null,resets_at:"2026-12-01T00:00:00Z"},
  ],balances:[],...over});
 it("decodes the three windows and keeps their reset times",()=>{const r=decodeQuota(cp(),"cp",revision);expect(r.vendor).toBe("clinepass");expect(r.windows.map(w=>w.id)).toEqual(["rolling","weekly","monthly"]);expect(r.windows[0].used_percent).toBe(12.5);expect(r.windows[0].resets_at).toBe("2026-11-17T12:00:00Z");});
 it("keeps failure states dataless instead of a zero allowance",()=>{for(const status of ["no_subscription","auth_required","unavailable"]){const r=decodeQuota(cp({status,windows:[],updated_at:null}),"cp",revision);expect(r.status).toBe(status);expect(r.windows).toEqual([]);expect(r.balances).toEqual([]);}});
 it("enables passive list reads only for the canonical Cline base",()=>{expect(hasListQuota("https://api.cline.bot/api/v1")).toBe(true);expect(hasListQuota("https://api.cline.bot/api/v1/")).toBe(true);expect(hasListQuota("https://api.cline.bot/v1")).toBe(false);expect(hasListQuota("https://api.cline.bot.evil/api/v1")).toBe(false);});
});
describe("zro account quota decoder",()=>{
 const zro=(over:Record<string,unknown>={})=>({provider:"z",vendor:"zro",config_revision:revision,status:"ready",checked_at:"2026-11-19T08:00:00Z",updated_at:"2026-11-19T08:00:00Z",plan:{id:"plan_2026",resets_at:null},
  windows:[
   {id:"free",unit:"percent",used:40,limit:100,remaining:60,used_percent:40,limited:false,resets_at:"2026-11-20T00:00:00Z"},
   {id:"plan",unit:"units",used:7.5,limit:10,remaining:2.5,used_percent:null,limited:false,resets_at:null},
  ],balances:[{id:"purchased",unit:"units",remaining:5}],...over});
 it("keeps free, paid plan and usage pack as separate buckets",()=>{
  const r=decodeQuota(zro(),"z",revision);
  expect(r.vendor).toBe("zro");
  expect(r.plan).toEqual({id:"plan_2026",resets_at:null});
  expect(r.windows.map(w=>[w.id,w.unit])).toEqual([["free","percent"],["plan","units"]]);
  expect(r.windows[0].resets_at).toBe("2026-11-20T00:00:00Z");
  expect(r.windows[0].remaining).toBe(60);
  expect(r.windows[1].used).toBe(7.5);
  expect(r.windows[1].limit).toBe(10);
  expect(r.windows[1].remaining).toBe(2.5);
  expect(r.balances).toEqual([{id:"purchased",unit:"units",remaining:5}]);
 });
 it("keeps zero values and missing values distinct",()=>{
  const r=decodeQuota(zro({windows:[
   {id:"free",unit:"percent",used:100,limit:100,remaining:0,used_percent:100,limited:true,resets_at:null},
   {id:"plan",unit:"units",used:0,limit:10,remaining:null,used_percent:null,limited:null,resets_at:null},
  ],balances:[{id:"purchased",unit:"units",remaining:0}]}),"z",revision);
  expect(r.windows[0].remaining).toBe(0);
  expect(r.windows[1].used).toBe(0);
  expect(r.windows[1].remaining).toBeNull();
  expect(r.balances[0].remaining).toBe(0);
 });
 it("accepts a free-only account but rejects cross-vendor ids and mismatched units",()=>{
  expect(decodeQuota(zro({plan:null,windows:[zro().windows[0] as unknown],balances:[]}),"z",revision).plan).toBeNull();
  for(const raw of [
   zro({windows:[{...zro().windows[0] as object,id:"rolling"}]}),
   zro({windows:[{...zro().windows[0] as object,unit:"units"}]}),
   zro({windows:[{...zro().windows[1] as object,unit:"percent"}]}),
   zro({balances:[{id:"purchased",unit:"credits",remaining:5}]}),
   zro({balances:[{id:"monthly",unit:"units",remaining:5}]}),
  ]) expect(()=>decodeQuota(raw,"z",revision)).toThrow(/^invalid_quota$/);
 });
 it("does not widen the legacy vendors with Zro ids or units",()=>{
  expect(()=>decodeQuota({...report(),windows:[{id:"free",unit:"percent",used:0,limit:100,remaining:100,used_percent:0,limited:null,resets_at:null}]},"a",revision)).toThrow(/^invalid_quota$/);
  expect(()=>decodeQuota({...report(),balances:[{id:"purchased",unit:"units",remaining:5}]},"a",revision)).toThrow(/^invalid_quota$/);
 });
 it("enables passive list reads only for the canonical Zro base",()=>{
  for(const base of ["https://zro.moonmath.ai/v1","https://zro.moonmath.ai/v1/","HTTPS://ZRO.MOONMATH.AI:443/v1"]) expect(hasListQuota(base)).toBe(true);
  for(const base of ["http://zro.moonmath.ai/v1","https://zro.moonmath.ai:8443/v1","https://zro.moonmath.ai/v2","https://zro.moonmath.ai/v1/models","https://zro.moonmath.ai/v1?x=1","https://zro.moonmath.ai/v1#x","https://zro.moonmath.ai/%76v1","https://user@zro.moonmath.ai/v1","https://zro.moonmath.ai.evil/v1"]) expect(hasListQuota(base)).toBe(false);
 });
});
describe("amd radeon cloud quota decoder",()=>{
 const amdWindow=(over:Record<string,unknown>={})=>({id:"daily",unit:"pts",used:1.25,limit:5,remaining:3.75,used_percent:25,limited:false,resets_at:"2026-11-21T00:00:00Z",
  by_model:[{model:"DeepSeek-V4-Flash",requests:0,total_tokens:0,cost:0},{model:"GLM-5.3-Flash",requests:12,total_tokens:345,cost:1.25}],...over});
 const amd=(over:Record<string,unknown>={})=>({provider:"amd",vendor:"amd-radeon-cloud",config_revision:revision,status:"ready",checked_at:"2026-11-20T08:00:00Z",updated_at:"2026-11-20T08:00:00Z",plan:null,windows:[amdWindow()],balances:[],...over});
 it("decodes the daily pts window and neutral model rows without leaking unknown fields",()=>{
  const r=decodeQuota(amd({secret:"SECRET",windows:[amdWindow({vendor_secret:"SECRET"})]}),"amd",revision);
  expect(r.vendor).toBe("amd-radeon-cloud");
  expect(r.windows).toHaveLength(1);
  expect(r.windows[0]).toMatchObject({id:"daily",unit:"pts",used:1.25,limit:5,remaining:3.75,used_percent:25,limited:false,resets_at:"2026-11-21T00:00:00Z"});
  expect(r.windows[0].by_model).toEqual([
   {model:"DeepSeek-V4-Flash",requests:0,total_tokens:0,cost:0},
   {model:"GLM-5.3-Flash",requests:12,total_tokens:345,cost:1.25},
  ]);
  expect(JSON.stringify(r)).not.toContain("SECRET");
 });
 it("keeps an absent model breakdown unknown and an explicit empty list known",()=>{
  expect(decodeQuota(amd({windows:[amdWindow({by_model:undefined})]}),"amd",revision).windows[0].by_model).toBeUndefined();
  expect(decodeQuota(amd({windows:[amdWindow({by_model:[]})]}),"amd",revision).windows[0].by_model).toEqual([]);
  expect(()=>decodeQuota(amd({windows:[amdWindow({by_model:null})]}),"amd",revision)).toThrow(/^invalid_quota$/);
 });
 it("accepts 64 bounded rows and 128 UTF-8 byte names but rejects malformed rows whole",()=>{
  const rows=Array.from({length:64},(_,i)=>({model:`model-${i}`,requests:i,total_tokens:i,cost:i/10}));
  expect(decodeQuota(amd({windows:[amdWindow({by_model:rows})]}),"amd",revision).windows[0].by_model).toHaveLength(64);
  expect(decodeQuota(amd({windows:[amdWindow({by_model:[{model:"a".repeat(128),requests:0,total_tokens:0,cost:0}]})]}),"amd",revision).windows[0].by_model).toHaveLength(1);
  expect(decodeQuota(amd({windows:[amdWindow({by_model:[{model:"模".repeat(42),requests:0,total_tokens:0,cost:0}]})]}),"amd",revision).windows[0].by_model).toHaveLength(1);
  const valid={model:"ok",requests:0,total_tokens:1,cost:0};
  for(const bad of [
   [...rows,valid],
   [{...valid,model:""}],
   [{...valid,model:"   "}],
   [{...valid,model:"a".repeat(129)}],
   [{...valid,model:"模".repeat(43)}],
   [{...valid,model:"a\u0000b"}],
   [{...valid,model:null}],
   [{...valid,requests:undefined}],
   [{...valid,requests:1.5}],
   [{...valid,requests:-1}],
   [{...valid,requests:9007199254740992}],
   [{...valid,total_tokens:"1"}],
   [{...valid,cost:-0.01}],
   [{...valid,cost:"0.01"}],
   [{...valid,cost:null}],
   [null],
   [[]],
  ]) expect(()=>decodeQuota(amd({windows:[amdWindow({by_model:bad})]}),"amd",revision)).toThrow(/^invalid_quota$/);
 });
 it("retains only the local cap marker on the AMD daily window",()=>{
  expect(decodeQuota(amd({windows:[amdWindow({limit_source:"local"})]}),"amd",revision).windows[0].limit_source).toBe("local");
  expect(decodeQuota(amd(),"amd",revision).windows[0].limit_source).toBeUndefined();
  for(const value of ["remote","server",0,1,true,null,""]) expect(()=>decodeQuota(amd({windows:[amdWindow({limit_source:value})]}),"amd",revision)).toThrow(/^invalid_quota$/);
  // A non-AMD vendor keeps its exact window shape; the AMD marker is not retained.
  const legacy=decodeQuota({...report(),windows:[{...report().windows[0],limit_source:"local"}]},"a",revision);
  expect(legacy.windows[0].limit_source).toBeUndefined();
 });
 it("keeps a zero cap used-only without inventing limit, remaining, percentage or limited state",()=>{
  const r=decodeQuota(amd({windows:[amdWindow({used:0.5,limit:null,remaining:null,used_percent:null,limited:null,resets_at:null,by_model:[]})]}),"amd",revision);
  expect(r.windows[0]).toMatchObject({id:"daily",unit:"pts",used:0.5,limit:null,remaining:null,used_percent:null,limited:null,resets_at:null,by_model:[]});
 });
 it("accepts finite AMD points beyond the JavaScript-safe integer while counts and other vendors stay bounded",()=>{
  const huge=Number.MAX_SAFE_INTEGER+1;
  const r=decodeQuota(amd({windows:[amdWindow({used:huge,limit:huge*2,remaining:huge,used_percent:50})]}),"amd",revision);
  expect(r.windows[0]).toMatchObject({used:huge,limit:huge*2,remaining:huge,used_percent:50});
  expect(()=>decodeQuota(amd({windows:[amdWindow({by_model:[{model:"m",requests:huge,total_tokens:0,cost:0}]})]}),"amd",revision)).toThrow(/^invalid_quota$/);
  expect(()=>decodeQuota({...report(),windows:[{...report().windows[0],used:huge}]},"a",revision)).toThrow(/^invalid_quota$/);
  for(const value of [-1,Infinity,NaN]) expect(()=>decodeQuota(amd({windows:[amdWindow({used:value})]}),"amd",revision)).toThrow(/^invalid_quota$/);
 });
 it("rejects foreign window ids, units and multi-window reports without widening legacy vendors",()=>{
  for(const raw of [
   amd({windows:[amdWindow({id:"rolling"})]}),
   amd({windows:[amdWindow({unit:"percent"})]}),
   amd({windows:[amdWindow(),amdWindow()]}),
   amd({plan:{id:"monthly",resets_at:null}}),
   amd({balances:[{id:"free",unit:"credits",remaining:1}]}),
   report(),
  ]) expect(()=>decodeQuota(raw,"amd",revision)).toThrow(/^invalid_quota$/);
  const legacy=decodeQuota({...report(),windows:[{...report().windows[0],by_model:[]}]},"a",revision);
  expect(legacy.windows[0].by_model).toBeUndefined();
  expect(()=>decodeQuota({...report(),windows:[amdWindow()]},"a",revision)).toThrow(/^invalid_quota$/);
 });
 it("enables passive list reads only for the two official AMD bases",()=>{
  for(const base of ["https://developer.amd.com.cn/radeon/api/v1","https://developer.amd.com.cn/radeon/v1","https://developer.amd.com.cn/radeon/api/v1/","https://developer.amd.com.cn/radeon/v1/","HTTPS://DEVELOPER.AMD.COM.CN:443/radeon/api/v1"]) expect(hasListQuota(base)).toBe(true);
  for(const base of ["http://developer.amd.com.cn/radeon/api/v1","https://developer.amd.com.cn/radeon","https://developer.amd.com.cn/radeon/api/v2","https://developer.amd.com.cn/radeon/api/v1/extra","https://developer.amd.com.cn:444/radeon/api/v1","https://developer.amd.com.cn/radeon/api/v1?x=1","https://developer.amd.com.cn/radeon/api/v1#x","https://user@developer.amd.com.cn/radeon/api/v1","https://developer.amd.com.cn/radeon/api/v1/../v1","https://developer.amd.com.cn.evil/radeon/api/v1","https://developer.amd.com.cn/%72adeon/api/v1"]) expect(hasListQuota(base)).toBe(false);
 });
});
describe("mistral budget quota decoder",()=>{
 const window=(over:Record<string,unknown>={})=>({id:"monthly-vibe",unit:"currency",used:127.5,limit:300,remaining:172.5,used_percent:42.5,limited:null,resets_at:"2026-12-01T00:00:00Z",currency:"EUR",payg_enabled:false,...over});
 const mistral=(over:Record<string,unknown>={})=>({provider:"m",vendor:"mistral",config_revision:revision,status:"ready",checked_at:"2026-11-24T08:00:00Z",updated_at:"2026-11-24T08:00:00Z",plan:{id:"Pro",resets_at:null},windows:[window()],balances:[],...over});
 it("decodes the Vibe or Studio month with native amounts, currency and PAYG",()=>{
  const r=decodeQuota(mistral({secret:"SECRET",windows:[window({studio_secret:"SECRET"})]}),"m",revision);
  expect(r.vendor).toBe("mistral");
  expect(r.plan).toEqual({id:"Pro",resets_at:null});
  expect(r.windows[0]).toMatchObject({id:"monthly-vibe",unit:"currency",used:127.5,limit:300,remaining:172.5,used_percent:42.5,limited:null,resets_at:"2026-12-01T00:00:00Z",currency:"EUR",payg_enabled:false});
  expect(JSON.stringify(r)).not.toContain("SECRET");
  expect(decodeQuota(mistral({windows:[window({id:"monthly-studio"})]}),"m",revision).windows[0].id).toBe("monthly-studio");
 });
 it("keeps zero, unknown and absent currency or PAYG distinct",()=>{
  const zero=decodeQuota(mistral({windows:[window({used:0,remaining:300,used_percent:0})]}),"m",revision).windows[0];
  expect(zero.used).toBe(0);
  expect(zero.remaining).toBe(300);
  expect(zero.currency).toBe("EUR");
  expect(zero.payg_enabled).toBe(false);
  const unknown=decodeQuota(mistral({windows:[window({used:null,limit:null,remaining:null,used_percent:null,limited:null,resets_at:null,currency:undefined,payg_enabled:undefined})]}),"m",revision).windows[0];
  expect(unknown.used).toBeNull();
  expect(unknown.currency).toBeUndefined();
  expect(unknown.payg_enabled).toBeUndefined();
 });
 it("accepts Free/Pro/Student/Team plan names and an omitted or null plan",()=>{
  for(const id of ["Free","Pro","Student","Team"]) expect(decodeQuota(mistral({plan:{id,resets_at:null}}),"m",revision).plan).toEqual({id,resets_at:null});
  const noPlan=mistral();delete (noPlan as Record<string,unknown>).plan;
  expect(decodeQuota(noPlan,"m",revision).plan).toBeNull();
  expect(decodeQuota(mistral({plan:null}),"m",revision).plan).toBeNull();
  expect(decodeQuota(mistral({exhaustion:{windows:["monthly-vibe"],resets_at:"2026-12-01T00:00:00Z"}}),"m",revision).exhaustion).toEqual({windows:["monthly-vibe"],resets_at:"2026-12-01T00:00:00Z"});
 });
 it("rejects foreign windows, units, balances, plan names and malformed optional fields",()=>{
  for(const raw of [
   mistral({windows:[window({id:"monthly"})]}),
   mistral({windows:[window({id:"daily"})]}),
   mistral({windows:[window({unit:"credits"})]}),
   mistral({windows:[window({unit:"percent"})]}),
   mistral({windows:[window(),window()]}),
   mistral({balances:[{id:"monthly",unit:"credits",remaining:1}]}),
   mistral({plan:{id:"individual",resets_at:null}}),
   mistral({exhaustion:{windows:["weekly"],resets_at:null}}),
   mistral({exhaustion:{windows:["monthly"],resets_at:null}}),
   mistral({windows:[window({currency:"eur"})]}),
   mistral({windows:[window({currency:"EURO"})]}),
   mistral({windows:[window({currency:"US"})]}),
   mistral({windows:[window({currency:""})]}),
   mistral({windows:[window({payg_enabled:"false"})]}),
   mistral({windows:[window({payg_enabled:null})]}),
   mistral({windows:[window({used_percent:100.01})]}),
  ]) expect(()=>decodeQuota(raw,"m",revision)).toThrow(/^invalid_quota$/);
 });
 it("accepts finite currency amounts beyond the JavaScript-safe integer while keeping them nonnegative",()=>{
  const huge=Number.MAX_SAFE_INTEGER+1;
  const r=decodeQuota(mistral({windows:[window({used:huge,limit:huge*2,remaining:huge})]}),"m",revision).windows[0];
  expect(r).toMatchObject({used:huge,limit:huge*2,remaining:huge});
  for(const value of [-1,Infinity,NaN]) expect(()=>decodeQuota(mistral({windows:[window({used:value})]}),"m",revision)).toThrow(/^invalid_quota$/);
 });
 it("does not widen the legacy vendors with Mistral ids or units",()=>{
  expect(()=>decodeQuota({...report(),windows:[window()]},"a",revision)).toThrow(/^invalid_quota$/);
  expect(()=>decodeQuota({...report(),windows:[{id:"monthly-vibe",unit:"currency",used:1,limit:2,remaining:1,used_percent:50,limited:null,resets_at:null,currency:"EUR",payg_enabled:false}]},"a",revision)).toThrow(/^invalid_quota$/);
  expect(decodeQuota(mistral({windows:[window({id:"monthly-vibe"})]}),"m",revision).vendor).toBe("mistral");
 });
 it("accepts a second display-only allowance and rejects a malformed marker",()=>{
  const informational=window({id:"monthly-studio",used:0,limit:50,remaining:50,used_percent:0,informational:true});
  const decoded=decodeQuota(mistral({windows:[window(),informational]}),"m",revision).windows;
  expect(decoded.map(w=>w.id)).toEqual(["monthly-vibe","monthly-studio"]);
  expect(decoded[0].informational).toBeUndefined();
  expect(decoded[1].informational).toBe(true);
  // An absent marker keeps the older single-budget meaning.
  expect(decodeQuota(mistral(),"m",revision).windows[0].informational).toBeUndefined();
  for(const raw of [
   mistral({windows:[window(),window({id:"monthly-studio",informational:"true"})]}),
   mistral({windows:[window(),window({id:"monthly-studio",informational:null})]}),
   mistral({windows:[window(),window({id:"monthly-studio"}),window({id:"monthly-studio",informational:true})]}),
  ]) expect(()=>decodeQuota(raw,"m",revision)).toThrow(/^invalid_quota$/);
 });
 it("reads the Core's top-level informational window while keeping the old single-window shape",()=>{
  const secondary=window({id:"monthly-studio",used:0,limit:50,remaining:50,used_percent:0,informational:true});
  const decoded=decodeQuota(mistral({windows:[window()],informational_window:secondary}),"m",revision).windows;
  expect(decoded.map(w=>w.id)).toEqual(["monthly-vibe","monthly-studio"]);
  expect(decoded[0].informational).toBeUndefined();
  expect(decoded[1].informational).toBe(true);
  // An older Core has no field and only the single primary month.
  const old=decodeQuota(mistral(),"m",revision);
  expect(old.windows.map(w=>w.id)).toEqual(["monthly-vibe"]);
  expect(old.windows[0].informational).toBeUndefined();
  for(const raw of [
   mistral({windows:[window()],informational_window:window({id:"monthly-studio"})}),
   mistral({windows:[window()],informational_window:window({id:"monthly-studio",informational:false})}),
   mistral({windows:[window()],informational_window:window({id:"monthly-studio",informational:"true"})}),
   mistral({windows:[window()],informational_window:window({id:"monthly-vibe",informational:true})}),
   mistral({windows:[window(),window({id:"monthly-studio"})],informational_window:window({id:"monthly-vibe",informational:true})}),
   mistral({windows:[window()],informational_window:window({id:"monthly-studio",unit:"percent",informational:true})}),
   mistral({windows:[window()],informational_window:null}),
   mistral({windows:[window()],informational_window:"x"}),
  ]) expect(()=>decodeQuota(raw,"m",revision)).toThrow(/^invalid_quota$/);
 });
 it("enables passive list reads only for the official Mistral base",()=>{
  for(const base of ["https://api.mistral.ai/v1","https://api.mistral.ai/v1/","HTTPS://API.MISTRAL.AI:443/v1"]) expect(hasListQuota(base)).toBe(true);
  for(const base of ["http://api.mistral.ai/v1","https://api.mistral.ai:8443/v1","https://api.mistral.ai","https://api.mistral.ai/v2","https://api.mistral.ai/v1/models","https://api.mistral.ai/v1?x=1","https://api.mistral.ai/v1#x","https://user@api.mistral.ai/v1","https://api.mistral.ai/%76v1","https://api.mistral.ai.evil/v1","https://api.mistral.ai/v1/../v1"]) expect(hasListQuota(base)).toBe(false);
 });
});
const odRevision="c".repeat(64), odBinding="d".repeat(32);
const od=(over:Record<string,unknown>={})=>({provider:"od",vendor:"opendesign",config_revision:odRevision,binding_revision:odBinding,status:"ready",checked_at:"2026-10-27T08:00:00Z",updated_at:"2026-10-27T08:00:00Z",plan:null,windows:[],balances:[],...over});
const odWindow=(over:Record<string,unknown>={})=>({id:"rolling",unit:"credits",used:null,limit:null,remaining:null,used_percent:null,limited:null,resets_at:null,duration_seconds:18000,reset_mode:"fixed",used_exact:"9007199254740993",limit_exact:"9007199254740994",remaining_exact:"1",updated_at:"2026-10-27T08:00:00Z",...over});
const odWallet=(over:Record<string,unknown>={})=>({id:"wallet",unit:"USD",remaining:null,exact_decimal:"0.00000001",updated_at:"2026-10-27T08:00:00Z",...over});
describe("opendesign quota decoder",()=>{
 it("keeps exact huge counts and tiny USD strings without rounding",()=>{const r=decodeQuota(od({windows:[odWindow()],balances:[odWallet()]}),"od",odRevision,odBinding);expect(r.windows[0].used).toBeNull();expect(r.windows[0].used_exact).toBe("9007199254740993");expect(r.windows[0].limit_exact).toBe("9007199254740994");expect(r.balances[0].remaining).toBeNull();expect(r.balances[0].exact_decimal).toBe("0.00000001");expect(JSON.stringify(r)).toContain("9007199254740993");});
 it("keeps a legitimate negative wallet decimal and retains the report windows",()=>{const r=decodeQuota(od({windows:[odWindow()],balances:[odWallet({exact_decimal:"-0.0012"})]}),"od",odRevision,odBinding);expect(r.windows.map(w=>w.id)).toEqual(["rolling"]);expect(r.windows[0].used_exact).toBe("9007199254740993");expect(r.balances[0].exact_decimal).toBe("-0.0012");expect(r.balances[0].remaining).toBeNull();});
 it("keeps zero and positive wallet decimals and still rejects malformed signed values",()=>{for(const value of ["0","0.00","12.3"])expect(decodeQuota(od({balances:[odWallet({exact_decimal:value})]}),"od",odRevision,odBinding).balances[0].exact_decimal).toBe(value);for(const value of ["","+0.01","NaN","Infinity","--1","-","- 1"])expect(()=>decodeQuota(od({balances:[odWallet({exact_decimal:value})]}),"od",odRevision,odBinding)).toThrow(/^invalid_quota$/);});
 it("accepts 32 stable rows and rejects 33",()=>{const rows=Array.from({length:32},(_,i)=>odWindow({id:`policy-${String(i).padStart(16,"0")}`,duration_seconds:18000+i}));expect(decodeQuota(od({windows:rows}),"od",odRevision,odBinding).windows).toHaveLength(32);const extra=[...rows,odWindow({id:"policy-ffffffffffffffff",duration_seconds:99999})];expect(()=>decodeQuota(od({windows:extra}),"od",odRevision,odBinding)).toThrow(/^invalid_quota$/);});
 it("requires the exact binding revision for opendesign and keeps legacy signatures",()=>{expect(()=>decodeQuota(od(),"od",odRevision)).toThrow(/^invalid_quota$/);expect(()=>decodeQuota(od(),"od",odRevision,other)).toThrow(/^invalid_quota$/);expect(()=>decodeQuota(od({binding_revision:""}),"od",odRevision,"")).toThrow(/^invalid_quota$/);expect(decodeQuota(report(),"a",revision).vendor).toBe("opencode-go");});
 it("rejects unknown window ids, bad reset modes and invalid exact decimals",()=>{for(const raw of [od({windows:[odWindow({id:"other"})]}),od({windows:[odWindow({id:"rolling-ABCDEF0123456789"})]}),od({windows:[odWindow({id:"policy-0123456789abcde"})]}),od({windows:[odWindow({reset_mode:"x".repeat(129)})]}),od({windows:[odWindow({used_exact:"-1"})]}),od({windows:[odWindow({used_exact:"1.5"})]}),od({windows:[odWindow({limit_exact:"9".repeat(80)+"e3"})]}),od({windows:[odWindow({duration_seconds:0})]}),od({balances:[odWallet({exact_decimal:"1e-8"})]}),
  od({balances:[odWallet({exact_decimal:"0.".repeat(2)+"1"})]}),od({balances:[odWallet({remaining:1})]}),od({balances:[odWallet({id:"purchased",unit:"credits"})]})])expect(()=>decodeQuota(raw,"od",odRevision,odBinding)).toThrow(/^invalid_quota$/);});
 it("accepts the reviewed stable id grammar and rejects unknown shapes",()=>{const r=decodeQuota(od({windows:[odWindow({reset_mode:"rolling-credit-refresh",used_exact:undefined,limit_exact:undefined,remaining_exact:undefined}),odWindow({id:"weekly",duration_seconds:604800,used:0,used_exact:"0",limit_exact:"100",remaining_exact:"100",used_percent:0})]}),"od",odRevision,odBinding);expect(r.windows[0].reset_mode).toBe("rolling-credit-refresh");expect(r.windows[0].used).toBeNull();expect(r.windows[0].used_exact).toBeUndefined();expect(r.windows[1].used).toBe(0);expect(r.windows[1].used_exact).toBe("0");});
 it("rejects a legacy balance that is null while allowing the null wallet",()=>{expect(()=>decodeQuota({...report(),balances:[{id:"free",unit:"credits",remaining:null}]},"a",revision)).toThrow(/^invalid_quota$/);const r=decodeQuota(od({balances:[odWallet()]}),"od",odRevision,odBinding);expect(r.balances[0].remaining).toBeNull();});
 it("refuses an opendesign response whose binding moved during the read",async()=>{const fetch:FetchLike=async()=>response(od({windows:[odWindow()],balances:[odWallet()]}));const options={baseUrl:"x",token:"",fetch,signal:new AbortController().signal};await expect(getQuota(options,"od",odRevision,false,odBinding)).resolves.toMatchObject({binding_revision:odBinding});await expect(getQuota(options,"od",odRevision,false,"e".repeat(32))).rejects.toThrow(/^invalid_quota$/);await expect(getQuota(options,"od",odRevision)).rejects.toThrow(/^invalid_quota$/);});
 it("accepts the data-less auth_required re-login projection but not a data-bearing one",async()=>{const options=(raw:unknown)=>({baseUrl:"x",token:"",fetch:(async()=>response(raw)) as FetchLike,signal:new AbortController().signal});for(const status of ["auth_required","unavailable"]){const raw=od({status,binding_revision:undefined,error_code:status==="auth_required"?status:"quota_auth_unavailable"});delete (raw as Record<string,unknown>).binding_revision;await expect(getQuota(options(raw),"od",odRevision,false,odBinding)).resolves.toMatchObject({status,vendor:"opendesign",windows:[],balances:[],binding_revision:odBinding});}for(const raw of [od({binding_revision:undefined,status:"auth_required",windows:[odWindow()]}),od({binding_revision:undefined,status:"auth_required",balances:[odWallet()]}),od({binding_revision:undefined,status:"auth_required",plan:{id:"design",resets_at:null}})]){delete (raw as Record<string,unknown>).binding_revision;await expect(getQuota(options(raw),"od",odRevision,false,odBinding)).rejects.toThrow(/^invalid_quota$/);}});
 it("never retains unknown fields or secret-shaped values",()=>{const r=decodeQuota(od({control_key:"SECRET",windows:[odWindow({device_secret:"SECRET"})],balances:[odWallet({token:"SECRET"})]}),"od",odRevision,odBinding);expect(JSON.stringify(r)).not.toContain("SECRET");});
});
describe("opendesign cross-layer boundary fixture",()=>{
 // The same file is produced by internal/opendesign (TestBoundaryFixtureMatchesProducer)
 // and decoded here, so a producer and consumer that disagree on the numeric
 // ceiling, the exact-string limit or the public response bound fail on the same
 // committed bytes.
 const fixture=()=>JSON.parse(readFileSync("../../tests/fixtures/quota/opendesign-boundary.json","utf8")) as {report:unknown;exact:Record<string,string>;config:string;binding:string;provider:string};
 it("decodes the Go producer's boundary report without loss",()=>{
  const {report,exact,config,binding,provider}=fixture();
  const decoded=decodeQuota(report,provider,config,binding);
  const [maxSafe,aboveMax,longDigits]=decoded.windows;
  expect(decoded.vendor).toBe("opendesign");
  expect(decoded.binding_revision).toBe(binding);
  expect(maxSafe.used).toBe(9007199254740991);
  expect(maxSafe.used_exact).toBe(exact.max_safe);
  expect(aboveMax.used).toBeNull();
  expect(aboveMax.used_exact).toBe(exact.above_max);
  expect(aboveMax.limit).toBeNull();
  expect(aboveMax.limit_exact).toBe(exact.above_max_plus_one);
  expect(longDigits.used_exact).toBe(exact.long_digits);
  expect(exact.long_digits.length).toBeGreaterThan(80);
  expect(longDigits.limit_exact).toBe(exact.long_digits_limit);
  expect(decoded.balances[0].exact_decimal).toBe(exact.tiny_decimal);
  expect((exact.tiny_decimal ?? "").length).toBeGreaterThan(80);
  expect(decoded.balances[0].remaining).toBeNull();
  expect(JSON.stringify(decoded)).toContain(exact.above_max_plus_one as string);
 });
 it("keeps the numeric ceiling at 2^53-1 for payload values",()=>{
  const accept=(value:string)=>decodeQuota(od({windows:[odWindow({used_exact:value,used:null})]}),"od",odRevision,odBinding);
  for(const value of ["9007199254740991","9007199254740992","9007199254740993","1".repeat(500)]) {
   expect(accept(value).windows[0].used_exact).toBe(value);
  }
  // The same payload bound applies to the wallet decimal, so a tiny value with
  // 90 fractional digits is accepted and never rounded.
  const tiny="0."+"0".repeat(90)+"1";
  expect(decodeQuota(od({balances:[odWallet({exact_decimal:tiny})]}),"od",odRevision,odBinding).balances[0].exact_decimal).toBe(tiny);
 });
});
describe("provider quota lifecycle and rendering",()=>{
 it("integrates in AI Services and cancels quota work when selecting target groups", async () => {
  let signal: AbortSignal | undefined;
  const fetch: FetchLike = async (_url, init) => {
   signal = init.signal;
   return new Promise(resolve => init.signal.addEventListener("abort", () => resolve(response(report()))));
  };
  const raw = configFixture(); raw.providers[0].preset = null;
  Object.assign(raw.providers[0], { base_url: "https://opencode.ai/zen/go/v1" });
  const w = mount(Providers, { props: { document: decodeConfig(raw), snapshot: hotSnapshotFixture(), connected: true, disabled: false, quotaFetch: fetch } });
  expect(w.find('.provider-quota-summary').exists()).toBe(true);
  expect(signal?.aborted).toBe(false);
  await w.get('[data-provider-tab="groups"]').trigger("click");
  expect(signal?.aborted).toBe(true);
  expect(w.find('[aria-label="订阅额度"]').exists()).toBe(false);
  expect(w.get('[data-provider-tab="groups"]').attributes("aria-selected")).toBe("true");
  w.unmount();
 });
 const base={provider:"a",revision,epoch:"epoch-1",connected:true};
 it("shows every detail reset time down to seconds while keeping the date format and relative time", async () => {
  // The compact reset rows used to omit the clock for another day and stopped
  // at HH:mm for today; both now name HH:mm:ss, including 00 seconds, while the
  // existing date shape and relative wording stay in place.
  vi.useFakeTimers();
  vi.setSystemTime(new Date(2026, 10, 20, 8, 0, 0));
  const todayReset=new Date(2026,10,20,20,30,0).toISOString(), nextDayReset=new Date(2026,10,21,0,0,0).toISOString(), planReset=new Date(2026,10,22,20,15,30).toISOString();
  const visible={provider:"a",vendor:"opencode-go",config_revision:revision,status:"ready",checked_at:"2026-10-27T08:00:00Z",updated_at:"2026-10-27T08:00:00Z",plan:{id:"go",resets_at:planReset},
   windows:[
    {id:"rolling",unit:"percent",used:25,limit:100,remaining:75,used_percent:25,limited:false,resets_at:todayReset},
    {id:"weekly",unit:"percent",used:0,limit:100,remaining:100,used_percent:0,limited:false,resets_at:nextDayReset},
   ],balances:[]};
  const model={auth:{},openDesign:ref(false),boundRevision:ref(undefined),loading:ref(false),warning:ref(""),status:ref("额度已更新"),refresh:()=>{},openDesignVisible:ref(null),queued:ref(false),visible:ref(visible)} as unknown as ProviderQuotaModel;
  const w=mount(ProviderQuota,{props:{...base,model}});
  expect(w.findAll(".quota-window-reset").map(node=>node.text())).toEqual([
   "20:30:00 重置 · 约 12.5 小时后",
   "11月21日 00:00:00 重置 · 约 16 小时后",
  ]);
  const notes=w.findAll(".quota-data-notes p").map(node=>node.text());
  const planNote=notes.find(text=>text.startsWith("套餐重置："));
  expect(planNote).toContain("20:15:30");
  expect(planNote).toContain("2026");
  expect(planNote).not.toContain("下午");
  const windowNote=notes.find(text=>text.includes("重置时间："));
  expect(windowNote).toMatch(/重置时间：.+ \d{2}:\d{2}:\d{2}$/);
  w.unmount();
 });
 it("keeps missing detail reset times unknown without inventing a clock", async () => {
  const visible={provider:"a",vendor:"opencode-go",config_revision:revision,status:"ready",checked_at:"2026-10-27T08:00:00Z",updated_at:"2026-10-27T08:00:00Z",plan:{id:"go",resets_at:null},
   windows:[{id:"rolling",unit:"percent",used:null,limit:null,remaining:null,used_percent:null,limited:null,resets_at:null}],balances:[]};
  const model={auth:{},openDesign:ref(false),boundRevision:ref(undefined),loading:ref(false),warning:ref(""),status:ref("额度已更新"),refresh:()=>{},openDesignVisible:ref(null),queued:ref(false),visible:ref(visible)} as unknown as ProviderQuotaModel;
  const w=mount(ProviderQuota,{props:{...base,model}});
  expect(w.get(".quota-window-reset").text()).toBe("重置时间未知");
  expect(w.text()).toContain("重置时间：未知");
  w.unmount();
 });
 it("shows the OpenDesign plan reset in HH:mm:ss", async () => {
  vi.useFakeTimers();
  vi.setSystemTime(new Date(2026, 10, 20, 8, 0, 0));
  const planReset=new Date(2026,10,22,9,5,0).toISOString();
  const openDesignVisible={provider:"od",vendor:"opendesign",config_revision:revision,binding_revision:"1".repeat(32),status:"ready",checked_at:"2026-10-27T08:00:00Z",updated_at:"2026-10-27T08:00:00Z",plan:{id:"design",resets_at:planReset},
   windows:[{id:"rolling",unit:"credits",used:null,limit:null,remaining:null,used_percent:null,limited:null,resets_at:new Date(2026,10,23,10,20,30).toISOString(),duration_seconds:18000,reset_mode:"fixed",remaining_exact:"1"}],balances:[]};
  const auth={state:ref(null),binding:ref(null),loading:ref(false),failure:ref(""),start:()=>{},openActivation:()=>{},confirm:()=>{},cancel:()=>{},remove:()=>{}};
  const model={auth,openDesign:ref(true),boundRevision:ref(undefined),loading:ref(false),warning:ref(""),status:ref("额度已更新"),refresh:()=>{},openDesignVisible:ref(openDesignVisible),queued:ref(false),visible:ref(null)} as unknown as ProviderQuotaModel;
  const w=mount(ProviderQuota,{props:{...base,provider:"od",model}});
  expect(w.get(".quota-plan").text()).toMatch(/重置 .+ 09:05:00$/);
  expect(w.get(".quota-window-reset").text()).toBe("11月23日 10:20:30 重置 · 4 天后");
  w.unmount();
 });
 it("shows unknown without a fake meter, remaining with a real meter and manual refresh uses POST",async()=>{const requests:{url:string;method:string}[]=[];const fetch:FetchLike=async(url,init)=>{requests.push({url,method:init.method});return response(report());};const w=mountQuotaWithToolbar({...base,fetch});await flushPromises();expect(w.get(".quota-heading h3").text()).toBe("额度");expect(w.get(".quota-updated").text()).toMatch(/^\d{2}:\d{2} 更新$/);expect(w.findAll(".quota-heading button").map(button=>button.attributes("data-quota-notes-toggle"))).toEqual([""]);expect(w.text()).toContain("未知");expect(w.findAll("meter")).toHaveLength(1);expect(w.get("meter").attributes("value")).toBe("100");expect(w.get(".quota-window-value").text()).toBe("剩余 未知");expect(w.text()).toContain("更新于");expect(w.get(".quota-shared-note").text()).toBe("多个 key 可能共享账户额度，不要相加。");await w.get(QUOTA_TEST_REFRESH).trigger("click");await flushPromises();expect(requests[1]).toEqual({url:"tauri-control://core/api/v3/providers/a/quota/refresh",method:"POST"});w.unmount();});
 it("aborts superseded reads and ignores stale results across provider/revision/epoch/disconnect",async()=>{const pending:{resolve:(r:HttpResponse)=>void;signal:AbortSignal}[]=[];const fetch:FetchLike=async(_url,init)=>new Promise(resolve=>pending.push({resolve,signal:init.signal}));const w=mount(ProviderQuota,{props:{...base,fetch}});await w.setProps({provider:"b"});expect(pending[0].signal.aborted).toBe(true);pending[0].resolve(response(report()));await flushPromises();expect(w.find("meter").exists()).toBe(false);await w.setProps({revision:other});expect(pending[1].signal.aborted).toBe(true);await w.setProps({epoch:"epoch-2"});expect(pending[2].signal.aborted).toBe(true);await w.setProps({connected:false});expect(pending[3].signal.aborted).toBe(true);pending[3].resolve(response(report("b",other)));await flushPromises();expect(w.text()).toContain("未连接");expect(w.find("meter").exists()).toBe(false);w.unmount();});
 it("polls only mounted and connected, keeps same-identity values only for network failures",async()=>{vi.useFakeTimers();let fail=false;const fetch:FetchLike=vi.fn(async()=>{if(fail)throw new Error("SECRET");return response(report());});const w=mount(ProviderQuota,{props:{...base,fetch}});await flushPromises();fail=true;await vi.advanceTimersByTimeAsync(60000);await flushPromises();expect(w.find("meter").exists()).toBe(true);expect(w.text()).toContain("上次");expect(w.text()).not.toContain("SECRET");await w.setProps({revision:other});await flushPromises();expect(w.find("meter").exists()).toBe(false);w.unmount();await vi.advanceTimersByTimeAsync(60000);expect(fetch).toHaveBeenCalledTimes(3);});
 it("explains confirmed missing CommandCode subscriptions without mislabeling partial reads", async () => {
  for (const status of ["ready", "partial"]) {
   const w = mount(ProviderQuota, { props: { ...base, fetch: async () => response({ ...report(), vendor: "commandcode", status, plan: null, windows: [], balances: [{ id: "purchased", unit: "credits", remaining: 12.5 }] }) } });
   await flushPromises();
   expect(w.text()).toContain("12.5 credits");
   if (status === "ready") expect(w.text()).toContain("无有效订阅，以下为账户余额");
   else { expect(w.text()).toContain("部分额度暂不可用"); expect(w.text()).not.toContain("无有效订阅"); }
   w.unmount();
  }
 });
 it("renders Zro free, plan and pack with explicit USD and preserves zero versus unknown", async () => {
  const zroReport=(over:Record<string,unknown>={})=>({provider:"a",vendor:"zro",config_revision:revision,status:"ready",checked_at:"2026-11-19T08:00:00Z",updated_at:"2026-11-19T08:00:00Z",plan:{id:"plan_2026",resets_at:null},
   windows:[{id:"free",unit:"percent",used:40,limit:100,remaining:60,used_percent:40,limited:false,resets_at:"2026-11-20T00:00:00Z"},{id:"plan",unit:"units",used:7.5,limit:10,remaining:2.5,used_percent:null,limited:false,resets_at:null}],
   balances:[{id:"purchased",unit:"units",remaining:5}],...over});
  const w=mount(ProviderQuota,{props:{...base,fetch:async()=>response(zroReport())}});
  await flushPromises();
  expect(w.text()).toContain("套餐：plan_2026");
  expect(w.text()).toContain("免费额度");
  expect(w.text()).toContain("已用 40% · 剩余 60%");
  expect(w.get(".quota-window-value").text()).toBe("剩余 60%");
  expect(w.text()).toContain("已用 7.5 USD / 上限 10 USD · 剩余 2.5 USD");
  expect(w.text()).toContain("用量包");
  expect(w.text()).toContain("5 USD");
  expect(w.findAll(".quota-window")[1].get(".quota-window-value").text()).toBe("剩余 $2.5");
  expect(w.findAll(".quota-window")[1].get("[role='meter']").attributes("aria-valuenow")).toBe("25");
  expect(w.get("meter").attributes("value")).toBe("60");
  w.unmount();
  const unknown=mount(ProviderQuota,{props:{...base,fetch:async()=>response(zroReport({plan:null,windows:[{id:"free",unit:"percent",used:null,limit:null,remaining:null,used_percent:null,limited:null,resets_at:"2026-11-20T00:00:00Z"}],balances:[{id:"purchased",unit:"units",remaining:0}]}))}});
  await flushPromises();
  expect(unknown.text()).toContain("剩余 未知");
  expect(unknown.text()).toContain("重置时间");
  expect(unknown.text()).toContain("用量包");
  expect(unknown.text()).toContain("0 USD");
  expect(unknown.text()).not.toContain("已用完");
  expect(unknown.find("meter").exists()).toBe(false);
  unknown.unmount();
 });
 it("distinguishes a removed provider from an older Core without reflecting error prose", async () => {
  const w = mount(ProviderQuota, { props: { ...base, fetch: async () => response({ error: { code: "provider_not_found", message: "SECRET" } }, 404) } });
  await flushPromises();
  expect(w.text()).toContain("提供商已不存在");
  expect(w.text()).not.toContain("SECRET");
  w.unmount();
 });
 it("stops blind polling on an older Core 404 and renders auth/no-subscription states distinctly",async()=>{vi.useFakeTimers();const fetch=vi.fn(async()=>response({},404));const w=mount(ProviderQuota,{props:{...base,fetch}});await flushPromises();expect(w.text()).toContain("不支持额度查询");await vi.advanceTimersByTimeAsync(120000);expect(fetch).toHaveBeenCalledTimes(1);w.unmount();for(const status of ["auth_required","no_subscription","partial","stale","unsupported","unavailable"]){const w=mount(ProviderQuota,{props:{...base,fetch:async()=>response({...report(),status})}});await flushPromises();expect(w.get('[data-quota-status]').text()).not.toBe(status);w.unmount();}});
});
describe("AMD Radeon quota rendering",()=>{
 const base={provider:"a",revision,epoch:"epoch-1",connected:true};
 const amdWindow=(over:Record<string,unknown>={})=>({id:"daily",unit:"pts",used:1.25,limit:5,remaining:3.75,used_percent:25,limited:false,resets_at:"2026-11-21T00:00:00Z",
  by_model:[{model:"DeepSeek-V4-Flash",requests:0,total_tokens:0,cost:0},{model:"GLM-5.3-Flash",requests:12,total_tokens:345,cost:1.25}],...over});
 const amd=(over:Record<string,unknown>={})=>({provider:"a",vendor:"amd-radeon-cloud",config_revision:revision,status:"ready",checked_at:"2026-11-20T08:00:00Z",updated_at:"2026-11-20T08:00:00Z",plan:null,windows:[amdWindow()],balances:[],...over});
 async function mountReport(raw:unknown){const w=mount(ProviderQuota,{props:{...base,fetch:async()=>response(raw)}});await flushPromises();return w;}
 it("shows daily limit, used, remaining, the known reset and neutral per-model rows",async()=>{
  const w=await mountReport(amd());
  expect(w.text()).toContain("每日额度");
  expect(w.text()).toContain("已用 1.25 pts / 上限 5 pts · 剩余 3.75 pts");
  expect(w.get(".quota-window-value").text()).toBe("剩余 3.75 pts");
  expect(w.text()).toContain("重置时间：");
  expect(w.text()).toContain("2026");
  expect(w.get("meter").attributes("value")).toBe("75");
  expect(w.text()).toContain("模型用量");
  expect(w.get(".quota-models").element.tagName).toBe("SECTION");
  expect(w.get(".quota-models").attributes("aria-label")).toBe("模型用量");
  expect(w.get(".quota-data-notes").attributes("open")).toBeUndefined();
  expect(w.get(".quota-models-detail").attributes("open")).toBeUndefined();
  expect(w.text()).toContain("统计周期由 AMD 决定（未标明）");
  expect(w.find(".quota-window .quota-models").exists()).toBe(false);
  expect(w.findAll(".quota-models th").map(node=>node.text())).toEqual(["模型","请求","tokens","pts"]);
  expect(w.findAll(".quota-models tbody tr").map(row=>row.findAll("td").map(cell=>cell.text()))).toEqual([
   ["DeepSeek-V4-Flash","0","0","0 pts"],
   ["GLM-5.3-Flash","12","345","1.25 pts"],
  ]);
  expect(w.text()).not.toContain("USD");
  w.unmount();
 });
 it.each([
  { limit: null, remaining: null, used_percent: null, limited: null },
  { limit: 0, remaining: 0, used_percent: 100, limited: true },
 ])("shows only the reported spend for a zero cap ($limit) and never a percentage, remaining or limit claim",async cap=>{
  const w=await mountReport(amd({windows:[amdWindow({used:0.5,...cap,resets_at:null,by_model:[]})]}));
  expect(w.text()).toContain("已用 0.5 pts");
  expect(w.text()).not.toContain("上限");
  expect(w.text()).not.toContain("剩余");
  expect(w.text()).not.toContain("已达限额");
  expect(w.text()).toContain("重置时间：未知");
  expect(w.text()).toContain("未报告模型用量明细");
  expect(w.find("meter").exists()).toBe(false);
  expect(w.text()).not.toContain("USD");
  w.unmount();
 });
 it("renders finite AMD points beyond the safe-integer ceiling",async()=>{
  const huge=Number.MAX_SAFE_INTEGER+1;
  const w=await mountReport(amd({windows:[amdWindow({used:huge,limit:huge*2,remaining:huge,used_percent:50,by_model:[]})]}));
  expect(w.text()).toContain(`${huge.toLocaleString(undefined,{maximumFractionDigits:4})} pts`);
  expect(w.get("meter").attributes("value")).toBe("50");
  w.unmount();
 });
 it("keeps an absent model breakdown unknown rather than reporting an empty one",async()=>{
  const unknown=await mountReport(amd({windows:[amdWindow({by_model:undefined})]}));
  expect(unknown.text()).toContain("模型用量明细未知");
  expect(unknown.find(".quota-models table").exists()).toBe(false);
  unknown.unmount();
  const empty=await mountReport(amd({windows:[amdWindow({by_model:[]})]}));
  expect(empty.text()).toContain("未报告模型用量明细");
  expect(empty.find(".quota-models table").exists()).toBe(false);
  empty.unmount();
 });
 it("keeps stale data clearly marked and auth or unavailable states dataless",async()=>{
  const stale=await mountReport(amd({status:"stale"}));
  expect(stale.get(".quota-heading .quota-stale").text()).toBe("上次额度 · 已过时");
  expect(stale.text()).toContain("显示上次额度，数据已过时。");
  expect(stale.text()).toContain("剩余 3.75 pts");
  stale.unmount();
  for(const status of ["auth_required","unavailable"]){
   const w=await mountReport(amd({status,windows:[],updated_at:null}));
   expect(w.text()).toContain(status==="auth_required"?"凭据无效或无权查询额度":"额度暂不可用");
   expect(w.text()).not.toContain("0 pts");
   expect(w.find("meter").exists()).toBe(false);
   expect(w.find(".quota-models").exists()).toBe(false);
   w.unmount();
  }
 });
});
describe("CommandCode monthly estimate",()=>{
 const base={provider:"a",revision,epoch:"epoch-1",connected:true};
 const cc=(over:Record<string,unknown>={})=>({...report(),vendor:"commandcode",plan:{id:"individual",resets_at:"2026-11-01T00:00:00Z"},
  windows:[
   {id:"rolling",unit:"credits",used:10,limit:100,remaining:90,used_percent:10,limited:false,resets_at:null},
   {id:"weekly",unit:"credits",used:20,limit:100,remaining:80,used_percent:20,limited:false,resets_at:null},
  ],
  balances:[
   {id:"monthly",unit:"credits",remaining:35},
   {id:"purchased",unit:"credits",remaining:12.5},
   {id:"free",unit:"credits",remaining:3},
  ],...over});
 async function mountReport(raw:unknown){const w=mount(ProviderQuota,{props:{...base,fetch:async()=>response(raw)}});await flushPromises();return w;}
 it("estimates monthly usage from the real balance and replaces the raw monthly row",async()=>{
  const w=await mountReport(cc());
  const card=w.get(".quota-estimate");
  expect(card.get(".quota-line b").text()).toBe("每月额度");
  expect(card.text()).not.toContain("（估算）");
  expect(card.text()).not.toContain("暂定基准");
  expect(card.text()).not.toContain("非官方上限");
  expect(card.text()).not.toContain("70 credits");
  expect(card.get(".quota-window-value").text()).toBe("剩余约 50%");
  expect(card.text()).toContain("已用估算 35 credits");
  expect(card.text()).toContain("剩余 35 credits");
  expect(card.text()).toContain("账期结束");
  expect(card.get("meter").attributes("aria-label")).toBe("每月额度剩余百分比（估算）");
  expect(card.get("meter").attributes("value")).toBe("50");
  const labels=w.findAll("dt").map(node=>node.text());
  expect(labels).toContain("购买余额");
  expect(labels).toContain("免费余额");
  expect(labels).not.toContain("每月余额");
  w.unmount();
 });
 it.each([{remaining:70,used:0,remainingPercent:100},{remaining:0,used:70,remainingPercent:0}])("estimates a $remaining-credit monthly balance as $remainingPercent% remaining",async({remaining,used,remainingPercent})=>{
  const w=await mountReport(cc({balances:[{id:"monthly",unit:"credits",remaining}]}));
  const card=w.get(".quota-estimate");
  expect(card.get(".quota-window-value").text()).toBe(`剩余约 ${remainingPercent}%`);
  expect(card.text()).toContain(`已用估算 ${used} credits`);
  expect(card.get("meter").attributes("value")).toBe(String(remainingPercent));
  w.unmount();
 });
 it("keeps a balance above the provisional baseline without inventing usage",async()=>{
  const w=await mountReport(cc({balances:[{id:"monthly",unit:"credits",remaining:85},{id:"purchased",unit:"credits",remaining:12.5}]}));
  const card=w.get(".quota-estimate");
  expect(card.text()).toContain("剩余 85 credits");
  expect(card.text()).toContain("暂无法计算月度使用量。");
  expect(card.text()).not.toContain("暂定基准");
  expect(card.text()).not.toContain("非官方上限");
  expect(card.text()).not.toContain("70 credits");
  expect(card.text()).not.toContain("已用估算");
  expect(card.find("meter").exists()).toBe(false);
  expect(w.findAll("dt").map(node=>node.text())).toContain("购买余额");
  w.unmount();
 });
 it("keeps a missing monthly balance and billing-period end unknown without a meter",async()=>{
  const w=await mountReport(cc({plan:{id:"individual",resets_at:null},balances:[{id:"purchased",unit:"credits",remaining:12.5}]}));
  const card=w.get(".quota-estimate");
  expect(card.text()).toContain("已用未知");
  expect(card.text()).toContain("剩余未知");
  expect(card.text()).toContain("账期结束：未知");
  expect(card.text()).not.toContain("暂定基准");
  expect(card.text()).not.toContain("70 credits");
  expect(card.find("meter").exists()).toBe(false);
  w.unmount();
 });
 it("treats an explicit null monthly balance as unknown without a meter",async()=>{
  // The strict legacy wire decoder rejects a null balance; this guards the
  // component's nullable projection if such a value reaches it.
  const model={auth:{},openDesign:ref(false),boundRevision:ref(undefined),loading:ref(false),warning:ref(""),status:ref("额度已更新"),refresh:()=>{},openDesignVisible:ref(null),queued:ref(false),
   visible:ref({provider:"a",vendor:"commandcode",config_revision:revision,status:"ready",checked_at:"2026-10-27T08:00:00Z",updated_at:"2026-10-27T08:00:00Z",plan:{id:"individual",resets_at:"2026-11-01T00:00:00Z"},windows:[],balances:[{id:"monthly",unit:"credits",remaining:null}]})} as unknown as ProviderQuotaModel;
  const w=mount(ProviderQuota,{props:{...base,model}});
  const card=w.get(".quota-estimate");
  expect(card.text()).toContain("已用未知");
  expect(card.text()).toContain("剩余未知");
  expect(card.find("meter").exists()).toBe(false);
  w.unmount();
 });
 it("keeps the raw monthly balance when CommandCode has no confirmed plan",async()=>{
  const w=await mountReport(cc({plan:null,windows:[]}));
  expect(w.find(".quota-estimate").exists()).toBe(false);
  expect(w.text()).toContain("无有效订阅，以下为账户余额");
  expect(w.text()).toContain("每月余额");
  expect(w.text()).toContain("35 credits");
  expect(w.text()).toContain("购买余额");
  w.unmount();
 });
 it("does not estimate another vendor's monthly balance",async()=>{
  const w=await mountReport({...report(),balances:[{id:"monthly",unit:"credits",remaining:35}]});
  expect(w.find(".quota-estimate").exists()).toBe(false);
  expect(w.text()).not.toContain("暂定基准");
  expect(w.text()).not.toContain("非官方上限");
  expect(w.text()).toContain("每月余额");
  w.unmount();
 });
 it.each(["partial","stale"] as const)("keeps the estimated card for a %s CommandCode report",async status=>{
  const w=await mountReport(cc({status}));
  expect(w.get(".quota-estimate").text()).toContain("每月额度");
  expect(w.text()).toContain(status==="partial"?"部分额度暂不可用":"显示上次额度");
  w.unmount();
 });
 it("does not show the estimate when CommandCode credentials need renewal",async()=>{
  const w=await mountReport(cc({status:"auth_required"}));
  expect(w.find(".quota-estimate").exists()).toBe(false);
  expect(w.text()).toContain("凭据无效或无权查询额度");
  w.unmount();
 });
});
