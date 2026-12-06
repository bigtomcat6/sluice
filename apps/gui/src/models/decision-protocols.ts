import { PROTOCOL_META, type Protocol } from "../control/config-client";

// The three decision wires translated by the Rust codecs. System One keeps its
// own native profile and its own copy; it is not one of these entries.
export const NEW_DECISION_PROTOCOLS = ["openai-decisions", "gemini-decisions", "openrouter-decisions"] as const;
export type NewDecisionProtocol = (typeof NEW_DECISION_PROTOCOLS)[number];
const newDecision = new Set<string>(NEW_DECISION_PROTOCOLS);

export function isNewDecisionProtocol(protocol: Protocol): protocol is NewDecisionProtocol {
  return newDecision.has(protocol);
}

// Family is the Core authority for pairing. A decision wire never converts to
// or from a conversation wire, and no body, model or header can change that.
export function isDecisionProtocol(protocol: Protocol): boolean {
  return PROTOCOL_META[protocol].family === "decision";
}

const USAGE_NOTES: Record<NewDecisionProtocol, string> = {
  "openai-decisions":
    "作为客户端时，若所选上游无法表达 total_tokens、缓存读取、缓存写入或推理 token 等必需用量字段，请求会在发送前以 400 unsupported_feature 拒绝，零发送。",
  "gemini-decisions":
    "作为 OpenAI Decisions 的上游时，本协议响应没有缓存写入用量字段；该组合会在发送前以 400 unsupported_feature 拒绝，零发送。",
  "openrouter-decisions":
    "作为 OpenAI Decisions 的上游时，本协议响应没有 total_tokens、缓存写入和推理 token 字段；该组合会在发送前以 400 unsupported_feature 拒绝，零发送。",
};

// One protocol-specific description for the setup and detail views. It names
// the non-streaming decision family, the usable pairing and the exact pre-send
// usage refusal. The public offline contract stays the source of truth.
export function decisionProtocolDescription(protocol: Protocol): string | null {
  if (!isNewDecisionProtocol(protocol)) return null;
  return `${PROTOCOL_META[protocol].label} · 非流式 decision 协议，只能和其他决策协议互转，不能和会话协议互转；目标路径 ${PROTOCOL_META[protocol].path}。${USAGE_NOTES[protocol]}具体规则见 docs/decision-protocols.md。`;
}

// Core fails closed when masking is enabled and this decision target has no
// approved masking profile. Only an existing local/LAN exception can skip the
// block; the GUI must not invent a switch or silently disable the policy.
export const DECISION_PROTOCOL_PRIVACY_NOTE =
  "隐私脱敏启用时，decision 请求没有可用的脱敏方案：除非该提供商已在“设置 → 隐私脱敏”的本机或局域网 AI 服务例外中，且实际地址是 localhost、.local、回环或私有 IP，否则会在发送前以 400 privacy_blocked 阻断。GUI 不会自动关闭策略；需要发送时请先关闭隐私脱敏，或按现有规则为本机/局域网地址配置例外。";

// Discovery is refused before credential resolution or an upstream probe. The
// separate describe lookup is local metadata and needs no credential.
export const DECISION_PROTOCOL_CATALOG_NOTE =
  "该 decision 协议不支持模型目录读取；Core 会在解析凭据和访问上游前拒绝。请手动填写上游模型 ID、上下文和输出上限。手动添加时的本地 models.dev describe 查询不需要凭据，仍然可用。";