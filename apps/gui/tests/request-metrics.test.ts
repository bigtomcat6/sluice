// @vitest-environment jsdom
import { describe, expect, it } from "vitest";
import { mount } from "@vue/test-utils";
import Requests from "../src/pages/Requests.vue";
import { hotSnapshotFixture, requestFixture } from "./control/test-fixtures";

describe("request metric availability", () => {
  it("distinguishes pending requests, historical missing timing and measured speed", async () => {
    const snapshot = hotSnapshotFixture();
    snapshot.recent_requests = [
      { ...requestFixture(1), status: "inflight", finished_at: null, ttft_ms: null, duration_ms: null,
        first_byte_at: null, upstream_status: null,
        usage: { state: null, cached_tokens: null, prompt_tokens: null, output_tokens: null } },
      { ...requestFixture(2), ttft_ms: null },
      { ...requestFixture(3), duration_ms: 5000, ttft_ms: 1000,
        usage: { state: "complete", cached_tokens: 0, prompt_tokens: 100, output_tokens: 200 } },
    ];
    const wrapper = mount(Requests, { props: { snapshot } });
    try {
      const rows = wrapper.findAll("[data-request]");
      expect(rows[0].text()).toContain("待完成");
      expect(rows[0].text()).toContain("进行中");
      expect(rows[0].text()).toContain("待返回 / 待返回 / 待返回");
      expect(rows[1].text()).toContain("未采集");
      expect(rows[1].text()).toContain("无法计算");
      expect(rows[2].text()).toContain("1000ms");
      expect(rows[2].text()).toContain("50 tok/s");
      expect(rows[2].text()).toContain("0 / 100 / 200");
      await rows[0].trigger("click");
      expect(wrapper.get("[data-detail]").text()).toContain("首字节");
      expect(wrapper.get("[data-detail]").text()).toContain("待完成");
      expect(wrapper.get("[data-detail]").text()).not.toContain("未采集");
      expect(wrapper.text()).not.toContain("?");
    } finally { wrapper.unmount(); }
  });

  it("keeps absent usage distinct from reported zero after completion", () => {
    const snapshot = hotSnapshotFixture();
    snapshot.recent_requests = [{ ...requestFixture(1), usage: { state: "partial", cached_tokens: null, prompt_tokens: 100, output_tokens: 0 } }];
    const wrapper = mount(Requests, { props: { snapshot } });
    try { expect(wrapper.get("[data-request]").text()).toContain("未提供 / 100 / 0"); }
    finally { wrapper.unmount(); }
  });
});
