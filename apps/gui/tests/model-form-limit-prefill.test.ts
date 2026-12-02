// @vitest-environment jsdom
import { afterEach, expect, it, vi } from "vitest";
import { flushPromises, mount } from "@vue/test-utils";
import { reactive } from "vue";
import ModelForm from "../src/components/ModelForm.vue";
import ConfigEditor from "../src/components/ConfigEditor.vue";
import { decodeConfig, type ConfigDocument } from "../src/control/config-client";
import { configFixture } from "./config-fixture";

const wrappers: ReturnType<typeof mount>[] = [];
afterEach(() => { wrappers.splice(0).forEach(wrapper => wrapper.unmount()); vi.useRealTimers(); });
const base = (): ConfigDocument => decodeConfig(configFixture());

function describeFetch(over: Record<string, unknown> = {}, calls: { url: string; body: any }[] = []) {
  return async (url: string, init?: any) => {
    calls.push({ url, body: init?.body ? JSON.parse(init.body) : null });
    if (url.endsWith("/api/v3/models/describe")) return Response.json({ items: [{ id: "m1", context_limit: 64000, output_limit: 64000, match: "exact" }], output_defaulted: true, ...over });
    return new Response("{}", { status: 404 });
  };
}

it("Models page describes a new model without base_url and applies capped defaults", async () => {
  vi.useFakeTimers();
  const calls: { url: string; body: any }[] = [];
  const model = { id: "", context_limit: 0, output_limit: 0 };
  const wrapper = mount(ModelForm, { props: { model, existing: false, fetch: describeFetch({}, calls) } });
  wrappers.push(wrapper);
  await wrapper.get('input[name="id"]').setValue("m1");
  await vi.advanceTimersByTimeAsync(400);
  await flushPromises();
  expect(calls).toHaveLength(1);
  expect(calls[0]!.url).toContain("/api/v3/models/describe");
  expect(calls[0]!.body).toEqual({ ids: ["m1"] });
  expect(model.context_limit).toBe(64000);
  expect(model.output_limit).toBe(32000);
  expect(wrapper.get('[data-limit-origin="context"]').text()).toBe("models.dev");
  expect(wrapper.get('[data-limit-origin="output"]').text()).toBe("默认");
  expect(wrapper.get<HTMLInputElement>('input[name="context_limit"]').element.value).toBe("64000");
  expect(wrapper.get<HTMLInputElement>('input[name="output_limit"]').element.value).toBe("32000");
  expect(wrapper.get('input[name="context_limit"]').attributes("type")).toBe("text");
});

it("ModelForm parses shorthand and keeps invalid text visible", async () => {
  const model = { id: "m1", context_limit: 0, output_limit: 0 };
  const wrapper = mount(ModelForm, { props: { model, existing: true } });
  wrappers.push(wrapper);
  await wrapper.get('input[name="context_limit"]').setValue("2M");
  await wrapper.get('input[name="output_limit"]').setValue("1m");
  expect(model.context_limit).toBe(2000000);
  expect(model.output_limit).toBe(1000000);
  await wrapper.get('input[name="context_limit"]').setValue("abc");
  expect(model.context_limit).toBe(0);
  expect(wrapper.get<HTMLInputElement>('input[name="context_limit"]').element.value).toBe("abc");
});

it("ModelForm ignores a late describe when the id clears and preserves user edits", async () => {
  vi.useFakeTimers();
  const pending: Array<(response: Response) => void> = [];
  const fetch = async (url: string) => url.endsWith("/models/describe") ? new Promise<Response>(resolve => pending.push(resolve)) : new Response("{}", { status: 404 });
  const model = { id: "", context_limit: 0, output_limit: 0 };
  const wrapper = mount(ModelForm, { props: { model, existing: false, fetch } });
  wrappers.push(wrapper);
  await wrapper.get('input[name="id"]').setValue("m1");
  await vi.advanceTimersByTimeAsync(400);
  expect(pending).toHaveLength(1);
  await wrapper.get('input[name="id"]').setValue("");
  pending[0]!(Response.json({ items: [{ id: "m1", context_limit: 64000, output_limit: 64000, match: "exact" }], output_defaulted: true }));
  await flushPromises();
  expect(model.context_limit).toBe(128000);
  expect(model.output_limit).toBe(32000);

  await wrapper.get('input[name="id"]').setValue("m2");
  await vi.advanceTimersByTimeAsync(400);
  expect(pending).toHaveLength(2);
  await wrapper.get('input[name="context_limit"]').setValue("8192");
  pending[1]!(Response.json({ items: [{ id: "m2", context_limit: 64000, output_limit: 64000, match: "exact" }], output_defaulted: true }));
  await flushPromises();
  expect(model.context_limit).toBe(8192);
  expect(model.output_limit).toBe(8192);
  expect(wrapper.find('[data-limit-origin="context"]').exists()).toBe(false);
  expect(wrapper.get('[data-limit-origin="output"]').text()).toBe("默认");
});

it.each([
  { edit: null, expected: [128000, 32000] },
  { edit: "context_limit", expected: [16000, 16000] },
  { edit: "output_limit", expected: [128000, 16000] },
])("ModelForm resets only automatic limits on ID change, with edited field $edit", async ({ edit, expected }) => {
  vi.useFakeTimers();
  const fetch = describeFetch({ items: [{ id: "m1", context_limit: 64000, output_limit: 8000, match: "exact", output_defaulted: false }] });
  const model = reactive({ id: "", context_limit: 0, output_limit: 0 });
  const wrapper = mount(ModelForm, { props: { model, existing: false, fetch } });
  wrappers.push(wrapper);
  const id = wrapper.get<HTMLInputElement>('input[name="id"]');
  await id.setValue("m1");
  await vi.advanceTimersByTimeAsync(400);
  await flushPromises();
  expect([model.context_limit, model.output_limit]).toEqual([64000, 8000]);
  if (edit) await wrapper.get(`input[name="${edit}"]`).setValue("16k");

  // Read the save-ready draft in the same turn, before Vue's next tick or the new lookup.
  const changed = id.setValue("m2");
  expect([model.context_limit, model.output_limit]).toEqual(expected);
  await changed;
  expect(wrapper.findAll("[data-limit-origin]").map(label => label.text())).toEqual(edit ? ["默认"] : ["默认", "默认"]);
  await vi.advanceTimersByTimeAsync(400);
  await flushPromises();
  expect([model.context_limit, model.output_limit]).toEqual(expected);
});

it("ModelForm keeps saved values and hides output for System One", async () => {
  const fetch = vi.fn(async () => Response.json({}));
  const model = { id: "saved", context_limit: 200000, output_limit: 20000 };
  const saving = mount(ModelForm, { props: { model, existing: true, fetch } });
  wrappers.push(saving);
  expect(model).toEqual({ id: "saved", context_limit: 200000, output_limit: 20000 });
  expect(saving.find("[data-limit-origin]").exists()).toBe(false);
  const decision = { id: "saved", context_limit: 64000, output_limit: 64000 };
  const system = mount(ModelForm, { props: { model: decision, existing: true, systemOneOnly: true, fetch } });
  wrappers.push(system);
  expect(system.find('input[name="output_limit"]').exists()).toBe(false);
  expect((system.get('input[name="context_limit"]').element as HTMLInputElement).value).toBe("64000");
  expect(fetch).not.toHaveBeenCalled();
});

it("ConfigEditor Models page caller uses the no-base_url describe path", async () => {
  vi.useFakeTimers();
  const calls: { url: string; body: any }[] = [];
  const document = base();
  const wrapper = mount(ConfigEditor, {
    props: { session: { kind: "model", deleting: false, base: document } as any, busy: false, available: true, message: "", fetch: describeFetch({}, calls) },
  });
  wrappers.push(wrapper);
  await wrapper.get('input[name="id"]').setValue("m1");
  await vi.advanceTimersByTimeAsync(400);
  await flushPromises();
  expect(calls).toHaveLength(1);
  expect(calls[0]!.body).toEqual({ ids: ["m1"] });
  expect(wrapper.get('input[name="context_limit"]').element).toMatchObject({ value: "64000" });
  expect(wrapper.get('input[name="output_limit"]').element).toMatchObject({ value: "32000" });
});

it("ModelForm lets an explicit item output_defaulted false override the response flag", async () => {
  vi.useFakeTimers();
  const fetch = async (url: string) => url.endsWith("/models/describe")
    ? Response.json({ items: [{ id: "m1", context_limit: 64000, output_limit: 4096, match: "exact", output_defaulted: false }], output_defaulted: true })
    : new Response("{}", { status: 404 });
  const model = { id: "", context_limit: 0, output_limit: 0 };
  const wrapper = mount(ModelForm, { props: { model, existing: false, fetch } });
  wrappers.push(wrapper);
  await wrapper.get('input[name="id"]').setValue("m1");
  await vi.advanceTimersByTimeAsync(400);
  await flushPromises();
  expect(model.output_limit).toBe(4096);
  expect(wrapper.get('[data-limit-origin="output"]').text()).toBe("models.dev");
});
