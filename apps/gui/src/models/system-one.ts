// System One is a native decision protocol. Its models answer a decision
// profile and have no output-token limit, but the shared config invariant still
// requires a positive output_limit, so the GUI saves the context as the output.
export const SYSTEM_ONE_OUTPUT_NOTE = "决策模型没有输出上限，保存时输出上限等于上下文上限。";
export const SYSTEM_ONE_OUTPUT_HINT = "决策模型没有输出上限，0 不是“不限输出”的写法；保存时输出上限等于上下文上限，上下文上限须为正整数，手动填 0 不能保存。";

export interface SystemOneSuggestedModel {
  upstream: string;
  context_limit: number | null;
}
export interface SystemOneVendor {
  key: string;
  name: string;
  base_url: string;
  verified: boolean;
  models: readonly SystemOneSuggestedModel[];
}

// GUI-only vendor shortcuts. None of these is a Core preset: filling one keeps
// preset:null and only writes the base URL plus a non-authoritative suggestion
// list. Model discovery stays an explicit, unsupported action for System One.
export const SYSTEM_ONE_VENDORS: readonly SystemOneVendor[] = [
  {
    key: "typesafe", name: "TypeSafe", base_url: "https://api.typesafe.ai/v1", verified: true,
    models: [{ upstream: "jev-latest", context_limit: null }, { upstream: "jev-preview", context_limit: null }],
  },
  {
    key: "opencode-zen", name: "OpenCode Zen", base_url: "https://opencode.ai/inference/systemone/v1", verified: true,
    models: [
      { upstream: "jev-1.14", context_limit: 64000 },
      { upstream: "jev-1.13", context_limit: 64000 },
      { upstream: "jev-1.13-free", context_limit: 64000 },
      { upstream: "gemini-decision-1", context_limit: 262144 },
      { upstream: "gpt-6-luna-decision", context_limit: 1050000 },
    ],
  },
  {
    key: "vercel", name: "Vercel AI Gateway", base_url: "https://ai-gateway.vercel.sh/typesafe/v1", verified: false,
    models: [{ upstream: "typesafe-ai/jev", context_limit: null }],
  },
  {
    key: "bailian-beijing", name: "百炼（北京）", base_url: "https://<WorkspaceId>.cn-beijing.maas.aliyuncs.com/compatible-mode/v1", verified: false,
    models: [{ upstream: "decision-model-preview", context_limit: null }],
  },
  {
    key: "bailian-singapore", name: "百炼（新加坡 ap-southeast-1）", base_url: "https://<WorkspaceId>.ap-southeast-1.maas.aliyuncs.com/compatible-mode/v1", verified: false,
    models: [{ upstream: "decision-model-preview", context_limit: null }],
  },
  {
    key: "bailian-token-plan", name: "百炼 Token Plan", base_url: "https://token-plan.cn-beijing.maas.aliyuncs.com/compatible-mode/v1", verified: false,
    models: [{ upstream: "decision-model-preview", context_limit: null }],
  },
  {
    key: "qianwen", name: "千问", base_url: "https://maas.qianwenaiapi.com/compatible-mode/v1", verified: false,
    models: [{ upstream: "decision-model-preview", context_limit: null }],
  },
];

// The Bailian workspace URL is a template, not a usable address. The check is
// deliberately case-insensitive and runs before any config save.
export function hasUnreplacedWorkspaceID(baseUrl: string | undefined): boolean {
  return /<workspaceid>/i.test(baseUrl ?? "");
}
