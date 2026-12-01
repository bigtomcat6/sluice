import type { ConnectionInfo } from "@opencode/client"

/**
 * The three public OpenAI OAuth methods in OpenCode 2.2.5. The names are the
 * Integration.MethodID values registered by the source provider plugins; the
 * bridge must not derive them from ConnectionInfo (whose `method` field only
 * says key/oauth/external).
 */
export const METHODS = ["chatgpt-token-sharing", "chatgpt-browser", "chatgpt-headless"] as const
export type Method = (typeof METHODS)[number]

export type ApiTarget = Readonly<{
  kind: "api"
  endpoint: string
  provider: string
  model: string
  configRevision: string
}>

export type SubscriptionTarget = Readonly<{
  kind: "subscription"
  integrationID: "openai"
  connection: ConnectionInfo
  methodID: Method
  model: string
  metadata: Readonly<Record<string, unknown>>
}>

export type Target = ApiTarget | SubscriptionTarget

export type Pending = Readonly<{ revision: number; target: Target }>

export type ScopeKey = Readonly<{
  instance: string
  location: string
  workspaceID: string
  epoch: string
}>

/**
 * Public session identity used by the profile mapper. `affinity` is the fixed
 * OpenCode `SessionAffinity.get` value (`parentID ?? fork.sessionID ?? id`)
 * derived from public `ctx.session.get` data. It is not the human message root.
 */
export type SessionIdentity = Readonly<{ sessionID: string; humanRoot: string; affinity: string }>
