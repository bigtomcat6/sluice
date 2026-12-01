import type { ConnectionInfo, CredentialValue } from "@opencode/client"
import type { Method, SessionIdentity, SubscriptionTarget } from "./contract"

/**
 * Pure synthetic fixtures for the nonfork bridge harness. They deliberately
 * use the public resolver return shapes (CredentialValue/ConnectionInfo) and
 * contain no real token, account, client, or URL.
 */
export const SYNTHETIC_ACCESS = "synthetic-access-token-not-real"
export const SYNTHETIC_REFRESH = "synthetic-refresh-token-not-real"
export const SYNTHETIC_ACCOUNT_ID = "synthetic-account-id"
export const SYNTHETIC_CLIENT_ID = "synthetic-client-id"
export const SYNTHETIC_CONNECTION_ID = "cred_synthetic_oauth"

export const SYNTHETIC_CONNECTION: ConnectionInfo = {
  type: "credential",
  id: SYNTHETIC_CONNECTION_ID,
  label: "Synthetic OAuth",
  method: "oauth",
}

export const SYNTHETIC_SESSION: SessionIdentity = {
  sessionID: "ses_synthetic_child",
  // A human message root is msg_*, never a session ID. The affinity is a
  // separate public session value so the tests catch session-id=humanRoot.
  humanRoot: "msg_synthetic_root",
  affinity: "ses_synthetic_affinity_parent",
}

export type SyntheticMetadata = Record<string, string | string[]>

export function defaultModel(methodID: Method): string {
  return methodID === "chatgpt-token-sharing" ? "gpt-5.6-sol" : "gpt-5.6-luna"
}

export function syntheticMetadata(methodID: Method, overrides: SyntheticMetadata = {}): SyntheticMetadata {
  if (methodID === "chatgpt-token-sharing")
    return {
      clientID: SYNTHETIC_CLIENT_ID,
      scopes: ["chatgpt.tokens.use.direct"],
      ...overrides,
    }
  return { accountID: SYNTHETIC_ACCOUNT_ID, ...overrides }
}

export type SyntheticOAuthInput = {
  methodID?: Method
  access?: string
  refresh?: string
  expires?: number
  metadata?: SyntheticMetadata
}

export function syntheticOAuth(input: SyntheticOAuthInput = {}): CredentialValue {
  const methodID = input.methodID ?? "chatgpt-token-sharing"
  return {
    type: "oauth",
    methodID,
    refresh: input.refresh ?? SYNTHETIC_REFRESH,
    access: input.access ?? SYNTHETIC_ACCESS,
    expires: input.expires ?? Date.now() + 60 * 60 * 1000,
    metadata: input.metadata ?? syntheticMetadata(methodID),
  }
}

export type SyntheticTargetInput = {
  methodID?: Method
  model?: string
  metadata?: SyntheticMetadata
  connection?: ConnectionInfo
}

export function syntheticTarget(input: SyntheticTargetInput = {}): SubscriptionTarget {
  const methodID = input.methodID ?? "chatgpt-token-sharing"
  return {
    kind: "subscription",
    integrationID: "openai",
    connection: input.connection ?? SYNTHETIC_CONNECTION,
    methodID,
    model: input.model ?? defaultModel(methodID),
    metadata: input.metadata ?? syntheticMetadata(methodID),
  }
}

export function syntheticBody(model: string, overrides: Record<string, unknown> = {}): Record<string, unknown> {
  return {
    model,
    instructions: "synthetic instructions",
    input: [
      { type: "message", role: "user", content: [{ type: "input_text", text: "synthetic prompt" }] },
      { type: "function_call", call_id: "call_synthetic_1", name: "lookup", arguments: '{"query":"synthetic"}' },
      { type: "function_call_output", call_id: "call_synthetic_1", output: "synthetic result" },
      {
        type: "message",
        role: "assistant",
        status: "completed",
        content: [{ type: "output_text", text: "synthetic answer" }],
      },
    ],
    stream: true,
    store: false,
    tools: [
      {
        type: "function",
        name: "lookup",
        description: "Synthetic lookup",
        parameters: { type: "object", properties: { query: { type: "string" } } },
        strict: false,
      },
    ],
    tool_choice: "auto",
    max_output_tokens: 1024,
    ...overrides,
  }
}
