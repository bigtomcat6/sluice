import { describe, expect, it } from "vitest";
import {
  decodeConfigPreview,
  decodeConfigProjection,
  decodeConfigWriteResult,
} from "../src/transport/opencode-config";
import { safeCode } from "../src/transport/safe-code";

const target = { path: "/fixture/opencode.JSONC", is_default: false, chosen: true, missing: false, generation: "2" };
const projection = {
  target,
  baseline_id: "1",
  exists: true,
  fields: [
    { field: { kind: "root" }, value: "openai/gpt-5", editable: true, inherited: false, scope: null, input_limit: 400000, reason: null },
    {
      field: { kind: "agent", agent_id: "coder" },
      value: "sluice/build#high",
      editable: true,
      inherited: false,
      scope: "primary",
      input_limit: 200000,
      reason: null,
    },
  ],
  opencode_models: ["openai/gpt-5", "openai/gpt-6.2-sol#xhigh"],
  router_models: ["sluice/build"],
  router_declared: ["sluice/build"],
  router_disabled: [],
  route_protocols: [],
  router_ready: true,
  warnings: ["文件保存不等于 OpenCode 已加载"],
  undo_id: "9",
};
const preview = {
  target,
  baseline_id: "1",
  draft_revision: "draft-1",
  plan_id: "2",
  lines: ["- 根模型：旧值不显示", "+ 根模型：openai/gpt-5"],
  warnings: ["运行时选模未验证"],
};

describe("opencode config wire", () => {
  it("strictly copies the exact serialized projection shape used by Rust", () => {
    const decoded = decodeConfigProjection(projection);
    expect(decoded).toEqual(projection);
    expect(Object.keys(decoded!).sort()).toEqual(Object.keys(projection).sort());
    expect(Object.keys(decoded!.fields[0]).sort()).toEqual([
      "editable", "field", "inherited", "input_limit", "reason", "scope", "value",
    ]);
    expect(decoded!.undo_id).toBe("9");
  });

  it("copies the exact route protocol projection without guessing unknown values", () => {
    const withProtocols = (route_protocols: unknown[]) => ({ ...projection, route_protocols });
    expect(decodeConfigProjection(withProtocols([
      { route: "build", protocol: "chat" },
      { route: "reviewer", protocol: "responses" },
      { route: "legacy", protocol: null },
    ]))?.route_protocols).toEqual([
      { route: "build", protocol: "chat" },
      { route: "reviewer", protocol: "responses" },
      { route: "legacy", protocol: null },
    ]);
    for (const invalid of [
      [{ route: "build", protocol: "messages" }],
      [{ route: "build", protocol: "gemini" }],
      [{ route: "bad/route", protocol: "chat" }],
      [{ route: "Build", protocol: "chat" }],
      [{ route: "build", protocol: "chat", secret: "PRIVATE_SENTINEL" }],
      [{ route: "build", protocol: "chat" }, { route: "build", protocol: "responses" }],
      [{ route: "build" }],
    ]) expect(decodeConfigProjection(withProtocols(invalid))).toBeNull();
  });

  it("accepts every provider, small_model and unset inheritance states", () => {
    const decoded = decodeConfigProjection({
      ...projection,
      fields: [
        projection.fields[0],
        {
          field: { kind: "small_model" },
          value: "openai/gpt-5-mini",
          editable: true,
          inherited: false,
          scope: null,
          input_limit: null,
          reason: null,
        },
        {
          field: { kind: "agent", agent_id: "reviewer" },
          value: null,
          editable: true,
          inherited: true,
          scope: "subagent",
          input_limit: null,
          reason: null,
        },
        {
          field: { kind: "agent", agent_id: "thinker" },
          value: "commandcode/think",
          editable: true,
          inherited: false,
          scope: "all",
          input_limit: 272000,
          reason: null,
        },
        {
          field: { kind: "agent", agent_id: "team/reviewer" },
          value: null,
          editable: true,
          inherited: true,
          scope: "subagent",
          input_limit: null,
          reason: null,
        },
      ],
    });
    expect(decoded?.fields.map(field => field.field.kind)).toEqual(
      ["root", "small_model", "agent", "agent", "agent"],
    );
    expect(decoded?.fields[2].inherited).toBe(true);
    expect(decoded?.fields[3].scope).toBe("all");
    expect(decodeConfigProjection({ ...projection, opencode_models: ["sluice/build"] })).toBeNull();
    expect(decodeConfigProjection({
      ...projection,
      fields: [{ ...projection.fields[0], input_limit: 0 }],
    })).toBeNull();
    expect(decodeConfigProjection({
      ...projection,
      fields: [{ ...projection.fields[0], scope: "primary" }],
    })).toBeNull();
    expect(decodeConfigProjection({
      ...projection,
      fields: [{ ...projection.fields[0], inherited: "false" }],
    })).toBeNull();
    expect(decodeConfigProjection({
      ...projection,
      fields: [projection.fields[0], {
        ...projection.fields[1],
        field: { kind: "agent", agent_id: "../escape" },
      }],
    })).toBeNull();
  });

  it("accepts the canonical and both pre-rename router model prefixes", () => {
    const withPrefix = (value: string) => ({
      ...projection,
      fields: [projection.fields[0], { ...projection.fields[1], value }],
    });
    for (const value of ["sluice/build#high", "model-router/build#high", "local-router/build#high"]) {
      expect(decodeConfigProjection(withPrefix(value))?.fields[1].value).toBe(value);
    }
    // Other providers are OpenCode models, not Router routes.
    expect(decodeConfigProjection({
      ...projection,
      fields: [projection.fields[0], { ...projection.fields[1], value: "commandcode/think" }],
    })?.fields[1].value).toBe("commandcode/think");
    expect(decodeConfigProjection({
      ...projection,
      fields: [projection.fields[0], { ...projection.fields[1], value: "provider/with space" }],
    })).toBeNull();
    // A pre-rename provider is never offered as an OpenCode model.
    for (const provider of ["model-router", "local-router"]) {
      expect(decodeConfigProjection({ ...projection, opencode_models: [`${provider}/build`] })).toBeNull();
    }
  });

  it("requires declared router choices to be complete provider/model references", () => {
    const withRouterModels = (router_models: string[]) => ({ ...projection, router_models });
    expect(decodeConfigProjection(withRouterModels([
      "sluice/build",
      "model-router/legacy#high",
      "local-router/legacy#high",
    ]))?.router_models).toEqual([
      "sluice/build",
      "model-router/legacy#high",
      "local-router/legacy#high",
    ]);
    for (const invalid of [
      ["build"],
      ["other/build"],
      ["sluice/"],
      ["sluice/build\n"],
    ]) {
      expect(decodeConfigProjection(withRouterModels(invalid))).toBeNull();
    }
  });

  it("rejects unknown members at every nested projection level", () => {
    const values = [
      { ...projection, secret: "PRIVATE_SENTINEL" },
      { ...projection, target: { ...target, secret: "PRIVATE_SENTINEL" } },
      {
        ...projection,
        fields: [
          {
            ...projection.fields[0],
            field: { kind: "root", secret: "PRIVATE_SENTINEL" },
          },
        ],
      },
      {
        ...projection,
        fields: [
          {
            ...projection.fields[0],
            secret: "PRIVATE_SENTINEL",
          },
        ],
      },
      {
        ...projection,
        fields: [
          {
            ...projection.fields[0],
            value: { raw: "PRIVATE_SENTINEL" },
          },
        ],
      },
    ];
    for (const value of values) expect(decodeConfigProjection(value)).toBeNull();
  });

  it.each([
    { ...projection, baseline_id: 1 },
    { ...projection, baseline_id: "0" },
    { ...projection, baseline_id: "01" },
    { ...projection, undo_id: 9 },
    { ...projection, undo_id: "0" },
    { ...projection, exists: "true" },
    { ...projection, fields: [] },
    { ...projection, fields: [{ ...projection.fields[0], field: { kind: "other" } }] },
    {
      ...projection,
      fields: [
        projection.fields[0],
        { ...projection.fields[0], field: { kind: "root" } },
      ],
    },
    {
      ...projection,
      fields: [projection.fields[1]],
    },
    { ...projection, opencode_models: ["gpt-5", 1] },
    { ...projection, warnings: ["x".repeat(513)] },
  ])("rejects invalid ids, fields or scalar values (%j)", value => {
    expect(decodeConfigProjection(value)).toBeNull();
  });

  it("strictly decodes preview and write result without importing raw config", () => {
    expect(decodeConfigPreview(preview)).toEqual(preview);
    expect(decodeConfigPreview({ ...preview, plan_id: "0" })).toBeNull();
    expect(decodeConfigPreview({ ...preview, secret: "PRIVATE_SENTINEL" })).toBeNull();
    expect(
      decodeConfigPreview({
        ...preview,
        lines: [{ raw: "PRIVATE_SENTINEL" }],
      }),
    ).toBeNull();
    expect(decodeConfigWriteResult({ projection, status: "saved" })).toEqual({
      projection,
      status: "saved",
    });
    expect(decodeConfigWriteResult({ projection, status: "pending" })).toBeNull();
    expect(
      decodeConfigWriteResult({ projection, status: "saved", secret: "PRIVATE_SENTINEL" }),
    ).toBeNull();
  });

  it("does not turn a malformed response into an empty success", () => {
    expect(decodeConfigProjection({ fields: [] })).toBeNull();
    expect(decodeConfigProjection(null)).toBeNull();
    expect(decodeConfigPreview("failure")).toBeNull();
    expect(decodeConfigWriteResult([])).toBeNull();
  });

  it("maps only the fixed safe codes, including the new editor failures", () => {
    expect(safeCode("opencode_conflict")).toBe("opencode_conflict");
    expect(safeCode("opencode_unsupported")).toBe("opencode_unsupported");
    expect(safeCode("opencode_target_missing")).toBe("opencode_target_missing");
    expect(safeCode("opencode_recovery_required")).toBe("opencode_recovery_required");
    expect(safeCode("PRIVATE_SENTINEL")).toBe("io");
    expect(safeCode({ code: "opencode_conflict" })).toBe("opencode_conflict");
  });
});
