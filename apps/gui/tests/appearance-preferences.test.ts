// @vitest-environment jsdom
// Appearance preferences own the root attributes, the zoom CSS variable and the
// native page zoom. A bad stored value must never override the documented default.
import { afterEach, describe, expect, it, vi } from "vitest";
import { nextTick } from "vue";
import { useAppearance } from "../src/composables/useAppearance";
import { navPages } from "../src/navigation";

const KEY = "sluice.appearance.v1";

afterEach(() => {
  localStorage.clear();
  for (const name of ["accent", "theme", "density", "motion"]) document.documentElement.removeAttribute(`data-${name}`);
  document.documentElement.style.removeProperty("--ui-zoom");
  vi.restoreAllMocks();
});

describe("appearance preferences", () => {
  it("defaults the new fields", () => {
    const appearance = useAppearance();
    expect(appearance.accent).toBe("indigo");
    expect(appearance.zoom).toBe(1);
    expect(appearance.hiddenPages).toEqual([]);
    expect(appearance.startPage).toBe("路由");
  });

  it("writes accent and zoom to the root, persists them and reads them back", async () => {
    const appearance = useAppearance({ setZoom: async () => {} });
    appearance.accent = "teal";
    appearance.zoom = 1.25;
    appearance.hiddenPages = ["模型", "脱敏"];
    appearance.startPage = "提供商";
    await nextTick();
    expect(document.documentElement.dataset.accent).toBe("teal");
    expect(document.documentElement.style.getPropertyValue("--ui-zoom")).toBe("1.25");
    const saved = JSON.parse(localStorage.getItem(KEY)!);
    expect([saved.accent, saved.zoom, saved.hiddenPages, saved.startPage]).toEqual(["teal", 1.25, ["模型", "脱敏"], "提供商"]);
    const reloaded = useAppearance();
    expect([reloaded.accent, reloaded.zoom, reloaded.hiddenPages, reloaded.startPage]).toEqual(["teal", 1.25, ["模型", "脱敏"], "提供商"]);
  });

  it("ignores unknown accent, zoom and start page, and drops unknown or duplicate pages", () => {
    localStorage.setItem(KEY, JSON.stringify({
      accent: "violet", zoom: 0.8, hiddenPages: ["模型", "未知", "模型", "设置"], startPage: "未知",
    }));
    const appearance = useAppearance();
    expect(appearance.accent).toBe("indigo");
    expect(appearance.zoom).toBe(1);
    expect(appearance.hiddenPages).toEqual(["模型"]);
    expect(appearance.startPage).toBe("路由");
  });

  it("treats every navigation page hidden as nothing hidden", async () => {
    localStorage.setItem(KEY, JSON.stringify({ hiddenPages: [...navPages] }));
    const appearance = useAppearance();
    expect(appearance.hiddenPages).toEqual([]);
    appearance.hiddenPages = [...navPages];
    await nextTick();
    expect(appearance.hiddenPages).toEqual([]);
  });

  it("calls the injected zoom once on init and again only when zoom changes", async () => {
    const setZoom = vi.fn(async () => {});
    const appearance = useAppearance({ setZoom });
    expect(setZoom.mock.calls).toEqual([[1]]);
    appearance.theme = "dark";
    appearance.accent = "rose";
    appearance.density = "compact";
    appearance.motion = "reduce";
    appearance.sidebar = "collapsed";
    appearance.hiddenPages = ["模型"];
    appearance.startPage = "应用连接";
    await nextTick();
    expect(setZoom.mock.calls).toHaveLength(1);
    appearance.zoom = 1.1;
    await nextTick();
    expect(setZoom.mock.calls).toEqual([[1], [1.1]]);
  });

  it("works without an injected zoom", async () => {
    const appearance = useAppearance();
    appearance.zoom = 1.25;
    await nextTick();
    expect(document.documentElement.style.getPropertyValue("--ui-zoom")).toBe("1.25");
  });

  it("serializes native zoom writes so a delayed earlier tier cannot finish last", async () => {
    let release!: () => void;
    const first = new Promise<void>(resolve => { release = resolve; });
    const calls: number[] = [];
    const setZoom = vi.fn((factor: number) => {
      calls.push(factor);
      return calls.length === 1 ? first : Promise.resolve();
    });
    const appearance = useAppearance({ setZoom });
    expect(calls).toEqual([1]);

    appearance.zoom = 1.25;
    appearance.zoom = 1.1;
    await nextTick();
    expect(appearance.zoom).toBe(1.1);
    expect(document.documentElement.style.getPropertyValue("--ui-zoom")).toBe("1.1");
    expect(JSON.parse(localStorage.getItem(KEY)!).zoom).toBe(1.1);
    expect(calls).toEqual([1]);

    release();
    await vi.waitFor(() => expect(calls).toEqual([1, 1.25, 1.1]));
  });

  it("keeps the zoom queue usable after a synchronous throw and a rejection", async () => {
    const calls: number[] = [];
    const setZoom = vi.fn((factor: number) => {
      calls.push(factor);
      if (factor === 1) throw new Error("sync");
      if (factor === 1.1) return Promise.reject(new Error("async"));
      return Promise.resolve();
    });
    const appearance = useAppearance({ setZoom });
    appearance.zoom = 1.1;
    await nextTick();
    appearance.zoom = 1.25;
    await nextTick();

    await vi.waitFor(() => expect(calls).toEqual([1, 1.1, 1.25]));
    expect(appearance.zoom).toBe(1.25);
    expect(JSON.parse(localStorage.getItem(KEY)!).zoom).toBe(1.25);
  });
});
