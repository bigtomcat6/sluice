import { expect, test } from "vitest";
import { decodeSnapshot, DecodeError, CompatibilityError } from "../../src/control/api/decode";
import { fetchSnapshot, postSelection } from "../../src/control/api/client";
import { streamSnapshots } from "../../src/control/api/events";
import { openSelection } from "../../src/control/state/selection-flow";
import { applySnapshot, emptyState } from "../../src/control/state/store";
import { hotSnapshotFixture } from "./test-fixtures";

function populated() {
  const s = hotSnapshotFixture();
  return { ...s, api_version: 3,
    providers: s.providers.map(p => ({ ...p, credential_source: "managed_local", preset: null, base_url: "https://example.invalid/v1", cache_ttl_seconds: 300,
      models: p.models.map(m => ({ ...m, upstream: "vendor/deepseek" })) })),
    endpoints: s.endpoints.map(e => ({ ...e, models: ["deepseek", "smaller"], model: "deepseek", context_limit: 4096, output_limit: 1024 })),
  };
}
function unassigned() {
  const s = populated();
  return { ...s, providers: [], endpoints: [{ ...s.endpoints[0], default: "", upstreams: [] }],
    selections: [{ ...s.selections[0], current: null, default: null, generation: "", selected_at: "", finishing_sessions: {} }] };
}
test("v3 empty library decodes without inventing providers, links or selections", () => {
  const s = { ...populated(), providers: [], endpoints: [], selections: [] };
  expect(decodeSnapshot(s)).toEqual(s);
});
test("v3 provider metadata, resolved upstream and fixed switchable-model limits roundtrip", () => {
  expect(decodeSnapshot(populated())).toEqual(populated());
  const s = populated(); s.providers[0].models = [];
  s.endpoints = []; s.selections = [];
  expect(decodeSnapshot(s)).toEqual(s);
});
test("v3 unassigned link has null selections and no selectable action", () => {
  const s = unassigned(), decoded = decodeSnapshot(s);
  expect(decoded).toEqual(s);
  expect(openSelection(applySnapshot(emptyState(), decoded), { endpoint: "deepseek", accountId: "a" }, null, true)).toBeNull();
});
test("startup SaveSelection failure retains genuine effective providers and default with strict absent metadata", () => {
  const s = populated();
  const raw = { ...s, selections: [{ ...s.selections[0], current: null, generation: "", selected_at: "", finishing_sessions: {} }] };
  expect(decodeSnapshot(raw).selections[0]).toMatchObject({ current: null, default: "a", generation: "", selected_at: "", finishing_sessions: {} });
  for (const patch of [{ generation: "1" }, { generation: "0" }, { selected_at: "2026-10-19T00:00:00Z" }, { finishing_sessions: { old: 1 } }, { default: null }]) {
    expect(() => decodeSnapshot({ ...raw, selections: [{ ...raw.selections[0], ...patch }] })).toThrow(DecodeError);
  }
});
test("v2 snapshots stop explicitly rather than accepting a compatibility variant", () => {
  expect(() => decodeSnapshot({ ...populated(), api_version: 2 })).toThrow(CompatibilityError);
});
test("v3 new required fields reject missing, wrong scalar type and forbidden null", () => {
  const s = populated();
  for (const [row, keys, nullable] of [
    [s.providers[0], ["preset", "base_url", "cache_ttl_seconds"], ["preset"]],
    [s.providers[0].models[0], ["upstream"], []],
    [s.endpoints[0], ["models", "model"], []],
  ] as [object, string[], string[]][]) {
    const o = row as Record<string, unknown>;
    for (const key of keys) {
      const prior = o[key]; delete o[key]; expect(() => decodeSnapshot(s)).toThrow(DecodeError);
      o[key] = {}; expect(() => decodeSnapshot(s)).toThrow(DecodeError);
      if (!nullable.includes(key)) { o[key] = null; expect(() => decodeSnapshot(s)).toThrow(DecodeError); }
      o[key] = prior;
    }
  }
});
test("v3 TTL bounds and canonical resolved addresses are strict without leaking rejected values", () => {
  for (const ttl of [0, 300, 86400]) {
    const s = populated(); s.providers[0].cache_ttl_seconds = ttl; expect(decodeSnapshot(s)).toEqual(s);
  }
  for (const ttl of [-1, 86401, 0.5, "300", null]) {
    const s = populated(); (s.providers[0] as Record<string, unknown>).cache_ttl_seconds = ttl;
    expect(() => decodeSnapshot(s)).toThrow(DecodeError);
  }
  for (const url of ["https://example.invalid/v1", "https://example.invalid/" + "x".repeat(300), "http://127.0.0.1/v1", "http://localhost:1234/v1"]) {
    const s = populated(); s.providers[0].base_url = url; expect(decodeSnapshot(s)).toEqual(s);
  }
  for (const url of ["http://example.invalid/v1", "http://127.0.0.2/v1", "https://user:PRIVATE_SENTINEL@example.invalid/v1", "https://example.invalid/v1?key=PRIVATE_SENTINEL", "https://example.invalid/v1#PRIVATE_SENTINEL", "https://example.invalid/v1/", "https://example.invalid/a/../v1", "http://127.1/v1", "https://example.invalid/\n"]) {
    const s = populated(); s.providers[0].base_url = url;
    expect(() => decodeSnapshot(s)).toThrow(DecodeError);
    try { decodeSnapshot(s); } catch (error) { expect(String(error)).not.toContain("PRIVATE_SENTINEL"); }
  }
});
test("v3 graph and absence invariants reject malformed unassigned states", () => {
  for (const patch of [
    { current: "" }, { default: "" }, { current: "a" }, { default: "a" },
    { generation: "0" }, { generation: "1" }, { selected_at: "2026-10-07T08:00:00Z" }, { finishing_sessions: { a: 1 } },
  ]) {
    const s = unassigned(); Object.assign(s.selections[0], patch); expect(() => decodeSnapshot(s)).toThrow(DecodeError);
  }
  for (const patch of [
    { models: [] }, { models: ["deepseek", "deepseek"] }, { model: "absent" }, { default: "absent" },
    { context_limit: 0 }, { output_limit: 4097 }, { id: "Upper" },
  ]) {
    const s = populated(); Object.assign(s.endpoints[0], patch); expect(() => decodeSnapshot(s)).toThrow(DecodeError);
  }
});
test("v3 additive secrets are not retained or interpreted", () => {
  const s = populated();
  const decoded = decodeSnapshot({ ...s, unknown_stats: [{ key: "PRIVATE_SENTINEL" }], providers: s.providers.map(p => ({ ...p, auth: { key: "PRIVATE_SENTINEL" }, env: "PRIVATE_SENTINEL" })) });
  expect(decoded).toEqual(s); expect(JSON.stringify(decoded)).not.toContain("PRIVATE_SENTINEL");
});
test("v3 REST/SSE/selection use only the three approved routes, exact provider body and int64 receipt", async () => {
  const calls: { url: string; init: any }[] = [];
  const options = { baseUrl: "tauri-control://core", token: "SYNTHETIC_ONLY", signal: new AbortController().signal,
    fetch: async (url: string, init: any) => {
      calls.push({ url, init });
      return new Response(url.endsWith("/selection") ? '{"endpoint":"deepseek","current":"a","generation":9223372036854775807}'
        : url.endsWith("/events") ? `event: snapshot\ndata: ${JSON.stringify(populated())}\n\n` : JSON.stringify(populated()));
    } };
  await fetchSnapshot(options); const seen: unknown[] = [];
  await streamSnapshots({ ...options, onSnapshot: s => seen.push(s) });
  expect(seen).toEqual([populated()]);
  expect(await postSelection(options, "deepseek", "a")).toEqual({ endpoint: "deepseek", current: "a", generation: "9223372036854775807" });
  expect(calls.map(c => c.url)).toEqual(["tauri-control://core/api/v3/snapshot", "tauri-control://core/api/v3/events", "tauri-control://core/api/v3/endpoints/deepseek/selection"]);
  expect(calls[2].init.body).toBe('{"provider":"a"}');
});

test('native verified older Core is admitted by REST and SSE with independently different GUI build; configured null blocks before effect',async()=>{
 const {readFileSync}=await import('node:fs');
 const native=JSON.parse(readFileSync(new URL('../fixtures/managed-native/actual-native-manager-snapshot.json',import.meta.url),'utf8'));
 const gui={version:'0.9.0-gui',commit:'f'.repeat(40)};
 const raw={...populated(),core_build:native.native_seam.compatibility.build,core:{...native.native_seam.compatibility.identity,...native.native_seam.compatibility.build,test:true,state:'running'}};
 let policy:any=native.native_seam.compatibility;let generation=1,calls=0;
 const opts={expectedBuild:gui,compatibilityPolicy:()=>policy,compatibilityGeneration:()=>generation,baseUrl:'tauri-control://core',token:'synthetic',signal:new AbortController().signal,fetch:async(url:string)=>{calls++;return new Response(url.endsWith('/events')?`event: snapshot\ndata: ${JSON.stringify(raw)}\n\n`:JSON.stringify(raw));}};
 expect((await fetchSnapshot(opts)).core_build.version).toBe('0.1.0');let seen=0;await streamSnapshots({...opts,onSnapshot:()=>seen++});expect(seen).toBe(1);
 policy=null;const before=calls;await expect(fetchSnapshot(opts)).rejects.toThrow(CompatibilityError);expect(calls).toBe(before);await expect(streamSnapshots({...opts,onSnapshot:()=>seen++})).rejects.toThrow(CompatibilityError);expect(seen).toBe(1);
});

test('REST completion and every SSE frame retain frozen local generation after revoke/reacquire of equal public proof',async()=>{
 const {readFileSync}=await import('node:fs');const native=JSON.parse(readFileSync(new URL('../fixtures/managed-native/actual-native-manager-snapshot.json',import.meta.url),'utf8'));const proof=native.native_seam.compatibility;
 const raw={...populated(),core_build:proof.build,core:{...proof.identity,...proof.build,test:true,state:'running'}};
 let generation=1;let complete!:(r:Response)=>void;const rest={expectedBuild:{version:'gui-new',commit:'f'.repeat(40)},compatibilityPolicy:()=>proof,compatibilityGeneration:()=>generation,baseUrl:'tauri-control://core',token:'synthetic',signal:new AbortController().signal,fetch:()=>new Promise<Response>(r=>complete=r)};
 const pending=fetchSnapshot(rest);generation++;complete(new Response(JSON.stringify(raw)));await expect(pending).rejects.toThrow(CompatibilityError);
 let push!:ReadableStreamDefaultController<Uint8Array>,seen=0;const stream=new ReadableStream<Uint8Array>({start(c){push=c;}});
 const sse=streamSnapshots({...rest,fetch:async()=>({status:200,ok:true,body:stream}),onSnapshot:()=>{seen++;generation++;}});await Promise.resolve();
 push.enqueue(new TextEncoder().encode(`event: snapshot\ndata: ${JSON.stringify(raw)}\n\nevent: snapshot\ndata: ${JSON.stringify({...raw,sequence:'2'})}\n\n`));
 await expect(sse).rejects.toThrow(CompatibilityError);expect(seen).toBe(1);
});
