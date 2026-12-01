// @vitest-environment jsdom
import { describe, expect, it } from "vitest";
import { flushPromises } from "@vue/test-utils";
import { privacyHarness, reply } from "./privacy-harness";
import { document as doc, withModel } from "./control/privacy-fixtures";

// The privacy page must show why a detector is refusing requests: the last
// fixed failure code, how many consecutive failures, and when it will be tried
// again. Today the document has no such fields, so the page shows nothing.
describe("privacy detector failure state", () => {
  it("decodes the fixed failure count and backoff deadline, and refuses unknown codes", async () => {
    const raw = withModel(doc(), "astrlink-guard", {
      installed: true, running: true, error_code: "privacy_model_helper_failed",
      failure_count: 2, backoff_until_ms: 1_700_000_060_000,
    } as never);
    const x = privacyHarness(async () => reply(raw));
    await flushPromises();
    const status = x.p.document.value?.models["astrlink-guard"];
    expect(status?.failure_count).toBe(2);
    expect(status?.backoff_until_ms).toBe(1_700_000_060_000);
    expect(x.p.document.value?.model.error_code).toBe("privacy_model_helper_failed");
    x.w.unmount();
  });

  it("shows the fixed code, the consecutive failures and when detection is retried", async () => {
    const raw = withModel(doc(), "astrlink-guard", {
      installed: true, running: true, error_code: "privacy_model_helper_failed",
      failure_count: 3, backoff_until_ms: 1_700_000_060_000,
    } as never);
    const x = privacyHarness(async () => reply(raw));
    await flushPromises();
    const text = x.w.text();
    expect(text).toContain("privacy_model_helper_failed");
    expect(text).toContain("3");
    expect(text).toMatch(/重试|退避/);
    x.w.unmount();
  });

  it("says nothing about failures when the detector is healthy", async () => {
    const raw = withModel(doc(), "astrlink-guard", { installed: true, running: true } as never);
    const x = privacyHarness(async () => reply(raw));
    await flushPromises();
    const text = x.w.text();
    expect(text).not.toContain("privacy_model_helper_failed");
    expect(text).not.toMatch(/连续失败/);
    x.w.unmount();
  });

  it("shows a request-local refusal without reporting the detector as unavailable", async () => {
    const raw = withModel(doc(), "astrlink-guard", {
      installed: true, running: true, error_code: "privacy_payload_too_large",
      failure_count: 0, backoff_until_ms: 0,
    } as never);
    const x = privacyHarness(async () => reply(raw));
    await flushPromises();
    const text = x.w.text();
    expect(text).toContain("privacy_payload_too_large");
    expect(text).toContain("仍在运行");
    expect(text).not.toContain("这个模型不可用");
    x.w.unmount();
  });

  it.each([[0, 0], [1, 0], [1, 1_700_000_060_000]])("shows a cold refusal with crash count %i and deadline %i", async (count, deadline) => {
    const raw = withModel(doc(), "astrlink-guard", {
      installed: true, running: false, error_code: "privacy_payload_too_large",
      failure_count: count, backoff_until_ms: deadline,
    });
    const x = privacyHarness(async () => reply(raw));
    await flushPromises();
    const text = x.w.get('[data-privacy-model="astrlink-guard"]').text();
    expect(text).toContain("未运行");
    expect(text).toContain("privacy_payload_too_large");
    expect(text).toContain("这个请求");
    if (count > 0) expect(text).toContain("连续失败 1 次");
    else expect(text).not.toContain("连续失败");
    expect(text).not.toMatch(/仍在运行|这个模型不可用/);
    if (deadline > 0) expect(text).toContain("退避到");
    x.w.unmount();
  });

  it("decodes an older Core that omits the additive failure fields", async () => {
    const raw = doc();
    const legacy: Record<string, unknown> = { ...raw, models: {} };
    for (const id of ["astrlink-guard", "privacy-filter-q8"] as const) {
      const status: Record<string, unknown> = { ...raw.models[id] };
      delete status.failure_count;
      delete status.backoff_until_ms;
      (legacy.models as Record<string, unknown>)[id] = status;
    }
    legacy.model = (legacy.models as Record<string, unknown>)[raw.settings.model_id];
    const x = privacyHarness(async () => reply(legacy));
    await flushPromises();
    const status = x.p.document.value?.models["astrlink-guard"];
    expect(status?.failure_count).toBe(0);
    expect(status?.backoff_until_ms).toBe(0);
    expect(x.w.text()).not.toMatch(/连续失败/);
    x.w.unmount();
  });

  it("rejects a negative count, a non-integer deadline and a non-string code", async () => {
    for (const patch of [
      { failure_count: -1 },
      { failure_count: 1.5 },
      { backoff_until_ms: -1 },
      { backoff_until_ms: "soon" },
      { error_code: "privacy_detector_unavailable" },
    ]) {
      const raw = withModel(doc(), "astrlink-guard", patch as never);
      const x = privacyHarness(async () => reply(raw));
      await flushPromises();
      expect(x.p.document.value, JSON.stringify(patch)).toBeNull();
      x.w.unmount();
    }
  });
});
