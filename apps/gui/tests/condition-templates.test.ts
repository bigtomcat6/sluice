// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from "vitest";
import { nextTick } from "vue";
import { useConditionTemplates } from "../src/composables/useConditionTemplates";
import type { Condition } from "../src/control/condition";
import { MAX_TEMPLATES, TEMPLATE_STORAGE_KEY } from "../src/targetgroups/templates";
import type { StorageLike } from "../src/targetgroups/storage";

const condition: Condition = { all: [{ weekday: [1, 2, 3, 4, 5] }, { time: { start: "09:00", end: "12:00" } }] };

function memoryStorage(): StorageLike & { values: Map<string, string> } {
  const values = new Map<string, string>();
  return {
    values,
    getItem(key: string) { return values.get(key) ?? null; },
    setItem(key: string, value: string) { values.set(key, value); },
    removeItem(key: string) { values.delete(key); },
  };
}

afterEach(() => { localStorage.clear(); vi.restoreAllMocks(); });

describe("local condition templates", () => {
  it("persists only a name and the full condition tree, and survives a new instance", async () => {
    const storage = memoryStorage();
    const first = useConditionTemplates(storage);
    expect(first.state.value).toEqual({ kind: "ready", templates: [] });
    expect(first.save("工作日高峰", condition).ok).toBe(true);
    await nextTick();
    const raw = JSON.parse(storage.values.get(TEMPLATE_STORAGE_KEY)!);
    expect(raw).toEqual({ version: 1, templates: [{ name: "工作日高峰", when: condition }] });
    expect(Object.keys(raw.templates[0])).toEqual(["name", "when"]);

    const second = useConditionTemplates(storage);
    expect(second.state.value).toEqual({ kind: "ready", templates: [{ name: "工作日高峰", when: condition }] });
  });

  it("uses the browser key across real re-instantiation and keeps templates independent by deep copy", () => {
    const first = useConditionTemplates();
    expect(first.save("嵌套", condition).ok).toBe(true);
    const saved = first.state.value;
    expect(saved.kind).toBe("ready");
    if (saved.kind !== "ready") return;
    (saved.templates[0].when as any).all[0].weekday.push(6);
    expect(JSON.parse(localStorage.getItem(TEMPLATE_STORAGE_KEY)!).templates[0].when.all[0].weekday).toEqual([1, 2, 3, 4, 5]);
    expect(useConditionTemplates().state.value).toEqual({ kind: "ready", templates: [{ name: "嵌套", when: condition }] });
  });

  it("rejects duplicate names without silently overwriting the existing template", () => {
    const store = useConditionTemplates(memoryStorage());
    expect(store.save("高峰", condition).ok).toBe(true);
    const result = store.save("高峰", { weekday: [6, 7] });
    expect(result.ok).toBe(false);
    expect(result.message).toContain("同名");
    const state = store.state.value;
    expect(state.kind === "ready" && state.templates).toEqual([{ name: "高峰", when: condition }]);
  });

  it("enforces the template count and validates names and conditions", () => {
    const store = useConditionTemplates(memoryStorage());
    for (let index = 0; index < MAX_TEMPLATES; index++) expect(store.save(`模板 ${index}`, condition).ok).toBe(true);
    expect(store.save("超过上限", condition)).toMatchObject({ ok: false });
    expect(store.save("", condition).ok).toBe(false);
    expect(store.save("x".repeat(65), condition).ok).toBe(false);
    expect(store.save("坏条件", { all: [] } as any).ok).toBe(false);
    expect(store.save("超深", (() => { let value: any = { weekday: [1] }; for (let i = 0; i < 9; i++) value = { all: [value] }; return value; })()).ok).toBe(false);
  });

  it("enforces the byte capacity without changing already stored templates", () => {
    const store = useConditionTemplates(memoryStorage());
    const dates = Array.from({ length: 512 }, (_, index) => new Date(Date.UTC(2020, 0, 1 + index)).toISOString().slice(0, 10));
    let saved = 0;
    for (let index = 0; index < MAX_TEMPLATES; index++) {
      const result = store.save(`大模板 ${index}`, { date: { op: "not_in", values: dates } });
      if (!result.ok) { expect(result.message).toContain("容量"); break; }
      saved++;
    }
    expect(saved).toBeGreaterThan(0);
    expect(saved).toBeLessThan(MAX_TEMPLATES);
    const state = store.state.value;
    expect(state.kind).toBe("ready");
    if (state.kind === "ready") expect(state.templates).toHaveLength(saved);
  });

  it("shows corrupt and unknown-version data instead of overwriting it", () => {
    for (const raw of ["{bad", JSON.stringify({ version: 2, templates: [] }), JSON.stringify({ version: 1, templates: [{ name: "x", when: { all: [] } }] })]) {
      const storage = memoryStorage();
      storage.setItem(TEMPLATE_STORAGE_KEY, raw);
      const store = useConditionTemplates(storage);
      expect(store.state.value.kind).toBe("corrupt");
      if (store.state.value.kind === "corrupt") expect(store.state.value.message).toMatch(/损坏|版本|无法/);
      const result = store.save("新模板", condition);
      expect(result.ok).toBe(false);
      expect(storage.values.get(TEMPLATE_STORAGE_KEY)).toBe(raw);
    }
  });

  it("keeps the existing value and reports a quota or permission failure", () => {
    const storage = memoryStorage();
    const store = useConditionTemplates(storage);
    expect(store.save("保留", condition).ok).toBe(true);
    const before = storage.values.get(TEMPLATE_STORAGE_KEY);
    const setItem = vi.spyOn(storage, "setItem").mockImplementation(() => { throw new Error("quota"); });
    const result = store.save("写入失败", { weekday: [1] });
    expect(result.ok).toBe(false);
    expect(result.message).toMatch(/未保存|存储/);
    expect(storage.values.get(TEMPLATE_STORAGE_KEY)).toBe(before);
    expect(store.state.value).toMatchObject({ kind: "ready", templates: [{ name: "保留" }] });
    setItem.mockRestore();
  });

  it("deletes one template, refuses missing names, and only clears corrupt data on an explicit request", () => {
    const storage = memoryStorage();
    const store = useConditionTemplates(storage);
    expect(store.save("一", condition).ok).toBe(true);
    expect(store.save("二", { weekday: [6, 7] }).ok).toBe(true);
    expect(store.remove("一").ok).toBe(true);
    expect(store.state.value).toMatchObject({ kind: "ready", templates: [{ name: "二" }] });
    expect(store.remove("不存在").ok).toBe(false);

    storage.setItem(TEMPLATE_STORAGE_KEY, "{bad");
    const broken = useConditionTemplates(storage);
    expect(broken.resetCorrupt().ok).toBe(true);
    expect(storage.values.has(TEMPLATE_STORAGE_KEY)).toBe(false);
    expect(broken.state.value).toEqual({ kind: "ready", templates: [] });
  });

  it("reports unavailable storage without crashing", () => {
    const unavailable = { getItem: () => { throw new Error("denied"); }, setItem: () => { throw new Error("denied"); } };
    const store = useConditionTemplates(unavailable);
    expect(store.state.value.kind).toBe("unavailable");
    expect(store.save("x", condition).ok).toBe(false);
  });
});
