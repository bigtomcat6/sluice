// @vitest-environment jsdom
import { describe, expect, it } from "vitest";
import { defineComponent, h, reactive, ref } from "vue";
import { mount, flushPromises } from "@vue/test-utils";
import LimitsEditor from "../src/components/LimitsEditor.vue";
import { buildConfigPut, configIssues, decodeConfig, type ConfigProvider, type RouterLimits } from "../src/control/config-client";
import { configFixture } from "./config-fixture";
import { mountProviderSetup } from "./provider-setup-host";

function mountEditor(initial?: RouterLimits) {
  const limits = ref<RouterLimits | undefined>(initial);
  const w = mount(defineComponent({
    setup() {
      return () => h(LimitsEditor, {
        modelValue: limits.value,
        "onUpdate:modelValue": (value: RouterLimits | undefined) => { limits.value = value; },
      });
    },
  }));
  return { w, limits };
}

describe("provider limits editor", () => {
  it("treats blank concurrency as unlimited and only keeps meaningful declarations", async () => {
    const x = mountEditor();
    const input = x.w.get<HTMLInputElement>("[data-limit-concurrency]");
    expect(input.element.value).toBe("");
    expect(input.attributes("min")).toBe("1");
    expect(input.attributes("max")).toBe("1024");
    expect(x.w.get("[data-limits-trial]").text()).toBe("试用");
    await input.setValue("2");
    expect(x.limits.value).toEqual({ concurrency: 2 });
    await input.setValue("");
    expect(x.limits.value).toBeUndefined();
  });

  it("adds up to four rate rules, labels them RPS/RPM/TPS/TPM, edits and deletes them", async () => {
    const x = mountEditor();
    const add = x.w.get("[data-add-rate]");
    for (let i = 0; i < 4; i++) await add.trigger("click");
    expect(x.limits.value?.rates).toEqual([
      { unit: "requests", per: "second", limit: 1 },
      { unit: "requests", per: "minute", limit: 1 },
      { unit: "tokens", per: "second", limit: 1 },
      { unit: "tokens", per: "minute", limit: 1 },
    ]);
    expect(x.w.findAll("[data-rate-badge]").map(node => node.text())).toEqual(["RPS", "RPM", "TPS", "TPM"]);
    expect(add.attributes("disabled")).toBeDefined();

    const first = x.w.get('[data-limit-rate="0"]');
    await first.get("[data-rate-unit]").setValue("tokens");
    await first.get("[data-rate-per]").setValue("minute");
    await first.get("[data-rate-limit]").setValue("1000");
    expect(x.limits.value?.rates?.[0]).toEqual({ unit: "tokens", per: "minute", limit: 1000 });
    expect(x.w.get('[data-limit-rate="0"] [data-rate-badge]').text()).toBe("TPM");

    await x.w.get('[data-limit-rate="3"] [data-remove-rate]').trigger("click");
    expect(x.limits.value?.rates).toEqual([
      { unit: "tokens", per: "minute", limit: 1000 },
      { unit: "requests", per: "minute", limit: 1 },
      { unit: "tokens", per: "second", limit: 1 },
    ]);
    expect(x.w.findAll("[data-limit-rate]")).toHaveLength(3);
    expect(add.attributes("disabled")).toBeUndefined();
  });

  it("warns about a duplicate unit and window without inventing another rule set", async () => {
    const x = mountEditor({ rates: [
      { unit: "requests", per: "second", limit: 1 },
      { unit: "requests", per: "minute", limit: 1 },
    ] });
    expect(x.w.find("[data-limit-duplicate]").exists()).toBe(false);
    const second = x.w.get('[data-limit-rate="1"]');
    await second.get("[data-rate-unit]").setValue("requests");
    await second.get("[data-rate-per]").setValue("second");
    expect(x.w.get("[data-limit-duplicate]").text()).toContain("单位和窗口相同");
    await second.get("[data-rate-per]").setValue("minute");
    expect(x.w.find("[data-limit-duplicate]").exists()).toBe(false);
  });

  it("uses the existing request and token rate bounds for the active unit", async () => {
    const x = mountEditor({ rates: [{ unit: "requests", per: "second", limit: 1 }] });
    const row = x.w.get('[data-limit-rate="0"]');
    expect(row.get("[data-rate-limit]").attributes("max")).toBe("1000000");
    await row.get("[data-rate-unit]").setValue("tokens");
    expect(row.get("[data-rate-limit]").attributes("max")).toBe("1000000000");
  });
});

describe("provider form limits", () => {
  function fixture() {
    const document = reactive(decodeConfig(configFixture()));
    const provider = document.providers[0]!;
    provider.limits = { concurrency: 2 };
    provider.models[0]!.limits = { concurrency: 2 };
    const x = mountProviderSetup(document, { providerId: "a" });
    return { document, provider, w: x.wrapper };
  }

  it("shows a trial provider limit area and expandable per-model limits only for selected models", async () => {
    const { w } = fixture();
    await flushPromises();
    const providerLimits = w.get("[data-provider-limits]");
    expect(providerLimits.text()).toContain("限额");
    expect(providerLimits.text()).toContain("试用");
    expect(providerLimits.get<HTMLInputElement>("[data-limit-concurrency]").element.value).toBe("2");

    const rows = w.findAll("[data-model-limits]");
    expect(rows.map(row => row.attributes("data-model-limits"))).toEqual(["big", "small"]);
    expect(rows[0]!.text()).toContain("单独限额");
    expect(rows[0]!.text()).toContain("已设置");
    expect(rows[1]!.text()).not.toContain("已设置");
    expect(rows[1]!.text()).toContain("试用");
    w.unmount();
  });

  it("edits provider and model limits while preserving names, upstreams, credentials and unrelated limits", async () => {
    const { document, provider, w } = fixture();
    await flushPromises();
    await w.get("[data-provider-limits] [data-limit-concurrency]").setValue("3");
    await w.get("[data-provider-limits] [data-add-rate]").trigger("click");
    await w.get('[data-provider-limits] [data-limit-rate="0"] [data-rate-limit]').setValue("60");

    const big = w.get('[data-model-limits="big"]');
    await big.get("summary").trigger("click");
    await big.get("[data-limit-concurrency]").setValue("1");
    await big.get("[data-add-rate]").trigger("click");
    await big.get("[data-rate-unit]").setValue("tokens");
    await big.get("[data-rate-limit]").setValue("500");

    provider.name = "改名后的提供商";
    provider.models[0]!.upstream = "renamed-upstream";

    const next = JSON.parse(JSON.stringify(document));
    next.providers[0] = JSON.parse(JSON.stringify(provider)) as ConfigProvider;
    const put = buildConfigPut(document, next);
    expect(put.providers[0]).toMatchObject({
      id: "a",
      name: "改名后的提供商",
      cache_ttl_seconds: 300,
      auth: { type: "keep" },
      limits: { concurrency: 3, rates: [{ unit: "requests", per: "second", limit: 60 }] },
      models: [
        { model: "big", upstream: "renamed-upstream", limits: { concurrency: 1, rates: [{ unit: "tokens", per: "second", limit: 500 }] } },
        { model: "small" },
      ],
    });
    expect(put.providers[0]!.models[1]!.limits).toEqual({});
    w.unmount();
  });

  it("clears both scopes to explicit empty objects on save", async () => {
    const { document, provider, w } = fixture();
    await flushPromises();
    await w.get("[data-provider-limits] [data-limit-concurrency]").setValue("");
    const big = w.get('[data-model-limits="big"]');
    await big.get("[data-limit-concurrency]").setValue("");

    expect(provider.limits).toBeUndefined();
    expect(provider.models[0]!.limits).toBeUndefined();
    const next = JSON.parse(JSON.stringify(document));
    next.providers[0] = JSON.parse(JSON.stringify(provider)) as ConfigProvider;
    const put = buildConfigPut(document, next);
    expect(put.providers[0]!.limits).toEqual({});
    expect(put.providers[0]!.models[0]!.limits).toEqual({});
    w.unmount();
  });

  it("shows the unmaterialized spec as a muted status tag and a materialized one as neutral", async () => {
    const document = reactive(decodeConfig(configFixture()));
    const pending = mountProviderSetup(document, { providerId: "a" });
    await flushPromises();
    const spec = () => pending.wrapper.get('[data-model-spec="big"]');
    const pendingTag = spec().get(".provider-model-spec-state");
    expect(pendingTag.text()).toBe("未实体化 · 显示当前生效");
    expect(pendingTag.classes()).toContain("foundation-status-tag");
    expect(pendingTag.attributes("data-tone")).toBe("muted");
    pending.wrapper.unmount();

    const saved = reactive(decodeConfig(configFixture()));
    saved.providers[0]!.models[0]!.spec = { context_limit: 1000, output_limit: 100, tools: true, images: false };
    const materialized = mountProviderSetup(saved, { providerId: "a" });
    await flushPromises();
    const row = materialized.wrapper.get('[data-model-spec="big"]');
    expect(row.find(".provider-model-spec-state").exists()).toBe(false);
    const tag = row.get(".provider-model-limits-state");
    expect(tag.text()).toBe("已实体化");
    expect(tag.attributes("data-tone")).toBe("neutral");
    materialized.wrapper.unmount();
  });
});

describe("AMD daily pts setting", () => {
  const AMD = "https://developer.amd.com.cn/radeon/api/v1";
  function amdFixture(saved?: number) {
    // The saved cap arrives through the same strict GET decoder as Core's
    // reply, so reopening the editor never uses an unvalidated draft value.
    const raw = configFixture(), base = raw.providers[0]!;
    Object.assign(base, { preset: null, base_url: AMD });
    const saveable = base as unknown as Record<string, unknown>;
    if (saved !== undefined) saveable.amd_daily_pts_limit = saved; else delete saveable.amd_daily_pts_limit;
    const document = reactive(decodeConfig(raw));
    const provider = document.providers[0]!;
    const mountForm = () => mountProviderSetup(document, { providerId: "a" }).wrapper;
    const put = () => {
      const next = JSON.parse(JSON.stringify(document));
      next.providers[0] = { ...provider };
      return buildConfigPut(document, next);
    };
    return { document, provider, mountForm, put };
  }

  it("shows the field only for an official AMD base and keeps an untouched blank absent from the PUT", async () => {
    const x = amdFixture();
    const w = x.mountForm();
    await flushPromises();
    const input = w.get<HTMLInputElement>('input[name="amd_daily_pts_limit"]');
    expect(input.element.value).toBe("");
    expect(input.attributes("placeholder")).toBe("留空使用 AMD 返回的额度");
    expect(w.text()).toContain("仅用于本机额度窗口显示");
    expect(w.text()).toContain("不改变路由、请求上限或 AMD 返回的用量");
    expect(Object.hasOwn(x.put().providers[0]!, "amd_daily_pts_limit")).toBe(false);
    w.unmount();

    const raw = configFixture();
    raw.providers[0] = { ...raw.providers[0]!, preset: null, base_url: "https://example.invalid/v1" } as unknown as (typeof raw.providers)[number];
    const plain = reactive(decodeConfig(raw));
    const nonAmd = mountProviderSetup(plain, { providerId: "a" }).wrapper;
    await flushPromises();
    expect(nonAmd.find('input[name="amd_daily_pts_limit"]').exists()).toBe(false);
    await nonAmd.get('input[name="base_url"]').setValue(AMD);
    expect(nonAmd.find('input[name="amd_daily_pts_limit"]').exists()).toBe(true);
    expect(nonAmd.get<HTMLInputElement>('input[name="amd_daily_pts_limit"]').element.value).toBe("");
    await nonAmd.get('input[name="base_url"]').setValue("https://developer.amd.com.cn/radeon/api/v2");
    expect(nonAmd.find('input[name="amd_daily_pts_limit"]').exists()).toBe(false);
    await nonAmd.get('input[name="base_url"]').setValue(`${AMD}/`);
    expect(nonAmd.find('input[name="amd_daily_pts_limit"]').exists()).toBe(true);
    nonAmd.unmount();
  });

  it("follows an official AMD preset's base URL and hides the field for a non-AMD preset", async () => {
    const raw = configFixture();
    raw.presets.push({ id: "amd", name: "AMD Radeon", base_url: AMD, verified: true, models: [] });
    const plain = reactive(decodeConfig(raw));
    const presetProvider = plain.providers[0]!;
    const w = mountProviderSetup(plain, { providerId: "a" }).wrapper;
    await flushPromises();
    expect(presetProvider.preset).toBe("openrouter");
    expect(w.find('input[name="amd_daily_pts_limit"]').exists()).toBe(false);
    w.unmount();

    presetProvider.preset = "amd";
    delete presetProvider.base_url;
    const w2 = mountProviderSetup(plain, { providerId: "a" }).wrapper;
    await flushPromises();
    expect(w2.find('input[name="amd_daily_pts_limit"]').exists()).toBe(true);
    w2.unmount();
  });

  it("saves 1, shows it on reopen and sends an explicit 0 only when clearing a saved value", async () => {
    const first = amdFixture();
    const w = first.mountForm();
    await flushPromises();
    await w.get('input[name="amd_daily_pts_limit"]').setValue("1");
    expect(first.provider.amd_daily_pts_limit).toBe(1);
    expect(first.put().providers[0]!.amd_daily_pts_limit).toBe(1);
    w.unmount();

    // Reopen from Core's GET projection: the strict decoder accepts the saved
    // cap and the form starts with it instead of an empty clear draft.
    const reopened = amdFixture(1);
    const second = reopened.mountForm();
    await flushPromises();
    expect(second.get<HTMLInputElement>('input[name="amd_daily_pts_limit"]').element.value).toBe("1");
    await second.get('input[name="amd_daily_pts_limit"]').setValue("");
    expect(reopened.provider.amd_daily_pts_limit).toBe(0);
    expect(configIssues({ ...reopened.document, providers: [{ ...reopened.provider }] })).toEqual([]);
    expect(reopened.put().providers[0]!.amd_daily_pts_limit).toBe(0);
    second.unmount();
  });

  it.each(["0", "1.5", "1000001", "abc", "1e3", "-1"])("keeps %s as an invalid draft instead of clearing the saved value", async value => {
    const x = amdFixture(2);
    const w = x.mountForm();
    await flushPromises();
    await w.get('input[name="amd_daily_pts_limit"]').setValue(value);
    const shown = w.get<HTMLInputElement>('input[name="amd_daily_pts_limit"]').element.value;
    expect(shown).toBe(value);
    expect(x.provider.amd_daily_pts_limit).toBe(Number.NaN);
    expect(configIssues({ ...x.document, providers: [{ ...x.provider }] })).toContain("AMD 每日 pts 上限必须是 1–1000000 的整数（留空使用 AMD 返回的额度）");
    expect(() => x.put()).toThrow("配置数据无效");
    await w.get('input[name="amd_daily_pts_limit"]').setValue("");
    expect(x.provider.amd_daily_pts_limit).toBe(0);
    w.unmount();
  });

  it.each([
    { name: "an invalid edit", text: "abc", saved: 2, invalid: true },
    { name: "an explicit clear", text: "", saved: 2, invalid: false },
    { name: "a valid edit", text: "7", saved: 2, invalid: false },
  ])("keeps $name dormant after the base URL leaves AMD and validates it again on return", async ({ text, saved, invalid }) => {
    const x = amdFixture(saved);
    const w = x.mountForm();
    await flushPromises();
    const capInput = () => w.get<HTMLInputElement>('input[name="amd_daily_pts_limit"]');
    const next = () => ({ ...x.document, providers: [{ ...x.provider }] });
    await capInput().setValue(text);
    if (invalid) expect(configIssues(next())).not.toEqual([]);

    await w.get('input[name="base_url"]').setValue("https://example.invalid/v1");
    expect(w.find('input[name="amd_daily_pts_limit"]').exists()).toBe(false);
    // The hidden draft must not block the save or leak into the PUT, so Core
    // keeps the last saved cap while the field is dormant.
    expect(configIssues(next())).toEqual([]);
    const dormant = x.put();
    expect(Object.hasOwn(dormant.providers[0]!, "amd_daily_pts_limit")).toBe(false);
    expect(JSON.stringify(dormant)).not.toContain("amd_daily_pts_limit");

    // Switching back makes the same visible draft active again.
    await w.get('input[name="base_url"]').setValue(AMD);
    expect(w.find('input[name="amd_daily_pts_limit"]').exists()).toBe(true);
    expect(capInput().element.value).toBe(text);
    if (invalid) {
      expect(configIssues(next())).toContain("AMD 每日 pts 上限必须是 1–1000000 的整数（留空使用 AMD 返回的额度）");
      expect(() => x.put()).toThrow("配置数据无效");
    } else {
      expect(configIssues(next())).toEqual([]);
      expect(x.put().providers[0]!.amd_daily_pts_limit).toBe(text === "" ? 0 : Number(text));
    }
    w.unmount();
  });

  it("decodes a saved cap, accepts the integer bounds and rejects the draft-only clear spelling from GET", async () => {
    const raw = configFixture();
    raw.providers[0] = { ...raw.providers[0]!, preset: null, base_url: AMD, amd_daily_pts_limit: 1 } as unknown as (typeof raw.providers)[number];
    expect(decodeConfig(raw).providers[0]!.amd_daily_pts_limit).toBe(1);
    for (const value of [1_000_000, 1]) {
      const doc = decodeConfig({ ...raw, providers: [{ ...raw.providers[0]!, amd_daily_pts_limit: value }] });
      expect(doc.providers[0]!.amd_daily_pts_limit).toBe(value);
    }
    for (const value of [0, 0.5, 1.5, 1_000_001, "1", null]) {
      expect(() => decodeConfig({ ...raw, providers: [{ ...raw.providers[0]!, amd_daily_pts_limit: value }] })).toThrow("配置数据无效");
    }
  });
});
