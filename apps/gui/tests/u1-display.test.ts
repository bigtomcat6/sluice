// @vitest-environment jsdom
import { readFileSync } from "node:fs";
import { spawnSync } from "node:child_process";
import { dirname, resolve } from "node:path";
import { fileURLToPath } from "node:url";
import { expect, it } from "vitest";
import { mount } from "@vue/test-utils";
import Requests from "../src/pages/Requests.vue";
import Providers from "../src/pages/Providers.vue";
import { decodeConfig } from "../src/control/config-client";
import { configFixture } from "./config-fixture";
import { hotSnapshotFixture, requestFixture } from "./control/test-fixtures";
const gui = resolve(dirname(fileURLToPath(import.meta.url)), "..");

it("gives every known Go request error a sentence instead of a raw code", () => {
  const source = (path: string) => readFileSync(resolve(gui, "../..", path), "utf8");
  const codes = new Set<string>();
  for (const path of ["internal/gateway/relay.go", "internal/gateway/validate.go", "internal/session/identity.go"]) {
    for (const match of source(path).matchAll(/\bCode\w+\s*=\s*"([a-z_]+)"/g)) codes.add(match[1]);
  }
  const dispatch = source("internal/app/dispatch.go");
  for (const match of dispatch.slice(dispatch.indexOf("var errorMessages")).matchAll(/"([a-z_]+)"\s*:/g)) codes.add(match[1]);
  for (const match of dispatch.matchAll(/(?:return http\.Status\w+,|d\.fail\(w, http\.Status\w+,|d\.finishRequestFailure\(ctx, w, sel, \d+,)\s*"([a-z_]+)"/g)) codes.add(match[1]);
  for (const match of source("internal/app/serve.go").matchAll(/writeDataError\(w, http\.Status\w+, "([a-z_]+)"/g)) codes.add(match[1]);
  expect(codes.size).toBeGreaterThan(40);
  const snapshot = hotSnapshotFixture();
  snapshot.recent_requests = [...codes].map((code, i) => ({ ...requestFixture(i + 1), status: "failed", error_code: code }));
  const w = mount(Requests, { props: { snapshot } });
  try {
    w.findAll("[data-request]").forEach((row, i) => {
      const result = row.findAll("td")[6].text();
      expect(result, [...codes][i]).not.toContain([...codes][i]);
      expect(result, [...codes][i]).not.toBe("其他错误");
      expect(result, [...codes][i]).toMatch(/[\u4e00-\u9fff]/);
    });
  } finally { w.unmount(); }
});

it("keeps unknown request codes in the final diagnostic line of keyboard-expanded details", async () => {
  const snapshot = hotSnapshotFixture();
  snapshot.recent_requests = [{ ...requestFixture(), decision: "future_decision", status: "failed", error_code: "future_error", upstream_status: 599 }];
  const w = mount(Requests, { props: { snapshot } });
  try {
    const row = w.get("[data-request]");
    expect(row.text()).toContain("路由决策未知");
    expect(row.text()).toContain("其他错误");
    for (const raw of ["future_decision", "future_error", "599", snapshot.recent_requests[0].request_id]) expect(w.text()).not.toContain(raw);
    await row.trigger("keydown", { key: "Enter" });
    const detail = w.get("[data-detail]");
    const raw = detail.get("small code");
    expect(detail.element.textContent?.trim().endsWith(raw.text())).toBe(true);
    for (const value of ["request_id=", snapshot.recent_requests[0].request_id, "decision=future_decision", "error_code=future_error", "upstream_status=599"]) expect(raw.text()).toContain(value);
    expect(detail.get("dl").text()).not.toContain("599");
    await row.trigger("keydown", { key: " " });
    expect(w.find("[data-detail]").exists()).toBe(false);
  } finally { w.unmount(); }
});

it.each([['not_checked', '还没检查'], ['locally_available', '本机可读取'], ['unavailable', '读不到凭据']] as const)("qualifies %s as the last local observation", async (state, text) => {
  const snapshot = hotSnapshotFixture(); snapshot.providers[0].credential_state = state;
  const w = mount(Providers, { props: { document: decodeConfig(configFixture()), snapshot, connected: true, disabled: false } });
  try {
    expect(w.get('[data-provider-select="a"]').text()).toContain(text);
    await w.get('[data-provider-select="a"]').trigger('click');
    expect(w.get('[data-provider-detail]').text()).toContain("最近一次本地观察");
    expect(w.text()).not.toContain("已验证");
  } finally { w.unmount(); }
});

it("has no obsolete route/target terminology or integration-entry wording in GUI source", () => {
  const result = spawnSync("git", ["grep", "-nE", "当前路由|旧路由|原路由|OpenCode 接入片段", "--", "src"], { cwd: gui, encoding: "utf8" });
  expect(result.stderr).toBe("");
  expect(result.stdout).toBe("");
  expect(result.status).toBe(1);
});
