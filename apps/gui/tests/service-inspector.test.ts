// @vitest-environment jsdom
import { afterEach, expect, it } from "vitest";
import { mount } from "@vue/test-utils";
import Providers from "../src/pages/Providers.vue";
import { decodeConfig } from "../src/control/config-client";
import { configFixture } from "./config-fixture";
import { fixture } from "./fake-control";
import type { FetchLike } from "../src/control/api/client";

const mounted: ReturnType<typeof mount>[] = [];
afterEach(() => { mounted.splice(0).forEach(w => w.unmount()); });

it("filters the provider list without cancelling its passive quota read", async () => {
  const reads: AbortSignal[] = [];
  const fetch: FetchLike = async (_url, init) => {
    reads.push(init.signal);
    return new Promise(resolve => init.signal.addEventListener("abort", () => resolve(new Response("{}", { status: 404 }))));
  };
  const raw = configFixture(); raw.providers[0].preset = null;
  Object.assign(raw.providers[0], { base_url: "https://opencode.ai/zen/go/v1" });
  const w = mount(Providers, { props: { document: decodeConfig(raw), snapshot: fixture(), connected: true, disabled: false, quotaFetch: fetch } });
  mounted.push(w);
  expect(reads).toHaveLength(1);
  await w.get('[aria-label="搜索提供商"]').setValue("127.0.0.1");
  expect(w.findAll("[data-provider-select]").filter(row => row.isVisible())).toHaveLength(1);
  expect(w.get('[data-provider-select="b"]').isVisible()).toBe(true);
  expect(reads[0].aborted).toBe(false);
  await w.get('[data-provider-select="b"]').trigger("click");
  expect(reads[0].aborted).toBe(false);
  expect(w.get('[data-provider-detail]').text()).toContain("环境变量 CORE_KEY");
});

it("keeps model-compatible routes distinct from currently observed use when disconnected", async () => {
  const raw = configFixture();
  const w = mount(Providers, { props: { document: decodeConfig(raw), snapshot: fixture(), connected: false, disabled: false } });
  mounted.push(w);
  await w.get('[data-provider-select="a"]').trigger('click');
  expect(w.get('[data-provider-references]').text()).toContain("build");
  expect(w.get('[data-provider-current-routes]').text()).toBe("未知");
});
