import { randomBytes } from "node:crypto"
import type { Target } from "./contract"
import { METHODS } from "./contract"
import { assertModelAllowed } from "./profiles"
import {
  turnKey,
  withTurnQueue,
  type PublicSessionInfo,
  type ScopeRuntime,
  type TurnRecord,
} from "./scope"
import { MANAGED_MODEL_ID, MANAGED_PROVIDER_ID } from "./constants"

/**
 * Mirrors the fixed source `packages/core/src/session/affinity.ts`:
 * children share the parent's affinity, forks share the fork source's, and a
 * root session uses its own ID. This uses only public `ctx.session.get` data;
 * it never imports the Core affinity module into the plugin.
 */
export function sessionAffinity(session: PublicSessionInfo): string {
  if (typeof session.id !== "string" || session.id.length === 0)
    throw new Error("nonfork-bridge: public session identity is invalid")
  if (session.parentID !== undefined) {
    if (typeof session.parentID !== "string" || session.parentID.length === 0)
      throw new Error("nonfork-bridge: public session parent identity is invalid")
    return session.parentID
  }
  if (session.fork !== undefined) {
    if (
      typeof session.fork !== "object" ||
      session.fork === null ||
      typeof session.fork.sessionID !== "string" ||
      session.fork.sessionID.length === 0
    )
      throw new Error("nonfork-bridge: public session fork identity is invalid")
    return session.fork.sessionID
  }
  return session.id
}

export type PromptEvent = Readonly<{ sessionID?: unknown; messageID?: unknown }>
export type ContextEvent = {
  sessionID?: unknown
  model?: { providerID?: unknown; id?: unknown } | unknown
  messages?: ReadonlyArray<{ id?: unknown; role?: unknown }>
  options?: Record<string, unknown>
}

/**
 * The prompt hook records only the public message ID. It never reads the
 * pending selection and never assigns a target to the session.
 */
export function recordPrompt(runtime: ScopeRuntime, event: PromptEvent): void {
  requireHooks(runtime)
  const sessionID = event.sessionID
  const messageID = event.messageID
  if (typeof sessionID !== "string" || sessionID.length === 0 || sessionID.length > 256)
    throw new Error("nonfork-bridge: prompt session identity is invalid")
  if (typeof messageID !== "string" || messageID.length === 0 || messageID.length > 256)
    throw new Error("nonfork-bridge: prompt message identity is invalid")
  runtime.prompts.set(messageID, sessionID)
  runtime.trace.record("public.prompt", { sessionID, messageID })
}

/**
 * The first real context for a registered human root freezes the pending
 * target. Later steps of the same root reuse that bridge binding; a new root
 * reads the next pending revision. Synthetic messages are never roots because
 * the prompt hook never registers them.
 */
export async function applyContext(runtime: ScopeRuntime, event: ContextEvent): Promise<Record<string, unknown>> {
  requireHooks(runtime)
  const bridge = runtime.bridge
  if (!bridge || !bridge.isReady()) throw new Error("nonfork-bridge: bridge is unavailable")
  if (typeof event.sessionID !== "string" || event.sessionID.length === 0)
    throw new Error("nonfork-bridge: context session identity is invalid")
  const sessionID = event.sessionID
  const model = event.model
  if (typeof model !== "object" || model === null)
    throw new Error("nonfork-bridge: context model is unavailable")
  const modelRecord = model as Record<string, unknown>
  if (modelRecord.providerID !== MANAGED_PROVIDER_ID || modelRecord.id !== MANAGED_MODEL_ID)
    throw new Error("nonfork-bridge: context model is not the managed model")

  const humanRoot = findRoot(runtime, sessionID, event.messages)
  if (!humanRoot) throw new Error("nonfork-bridge: human root is unavailable")
  const affinity = await resolveAffinity(runtime, sessionID)
  const key = turnKey(sessionID, humanRoot)
  const binding = await withTurnQueue(runtime, async () => {
    const existing = runtime.turns.get(key)
    if (existing) {
      if (existing.state !== "active") throw new Error("nonfork-bridge: turn identity was sealed")
      if (existing.epoch !== bridge.epoch || !bridge.has(existing.handle))
        throw new Error("nonfork-bridge: previous turn binding is not recoverable")
      if (existing.affinity !== affinity)
        throw new Error("nonfork-bridge: turn affinity changed")
      return { handle: existing.handle, epoch: existing.epoch }
    }
    const pending = await runtime.authority.read()
    validateTarget(runtime, pending.target)
    const handle = bridge.authorize({
      sessionID,
      humanRoot,
      affinity,
      target: pending.target,
      pendingRevision: pending.revision,
    })
    const record: TurnRecord = {
      key,
      sessionID,
      humanRoot,
      affinity,
      handle,
      epoch: bridge.epoch,
      target: pending.target,
      state: "active",
    }
    runtime.turns.set(key, record)
    runtime.trace.record("turn.freeze", {
      sessionID,
      humanRoot,
      affinity,
      revision: pending.revision,
      target: targetLabel(pending.target),
      bindingEpoch: bridge.epoch,
    })
    return { handle, epoch: bridge.epoch }
  })

  const options = event.options
  if (typeof options !== "object" || options === null || Array.isArray(options))
    throw new Error("nonfork-bridge: context options are unavailable")
  const current = options.managedBinding
  if (current !== undefined) {
    if (!sameBinding(current, binding)) throw new Error("nonfork-bridge: request already carries another binding")
  } else {
    options.managedBinding = binding
  }
  return options
}

export function sealTurnIdentities(runtime: ScopeRuntime, reason: string): void {
  for (const record of runtime.turns.values()) {
    if (record.state === "active") {
      record.state = "sealed"
      runtime.trace.record("turn.sealed", { sessionID: record.sessionID, humanRoot: record.humanRoot, reason })
    }
  }
}

export function disableHooks(runtime: ScopeRuntime, reason: string): void {
  runtime.hooks.disabled = true
  runtime.hooks.ready = false
  runtime.trace.record("hooks.disabled", { reason })
}

export function enableHooks(runtime: ScopeRuntime): void {
  runtime.hooks.disabled = false
}

function requireHooks(runtime: ScopeRuntime): void {
  if (runtime.hooks.disabled) throw new Error("nonfork-bridge: hooks are disabled")
}

async function resolveAffinity(runtime: ScopeRuntime, sessionID: string): Promise<string> {
  if (!runtime.sessionInfo)
    throw new Error("nonfork-bridge: public session affinity is unavailable")
  const info = await runtime.sessionInfo(sessionID)
  if (!info || info.id !== sessionID)
    throw new Error("nonfork-bridge: public session identity does not match the context")
  return sessionAffinity(info)
}

function findRoot(
  runtime: ScopeRuntime,
  sessionID: string,
  messages: ContextEvent["messages"],
): string | undefined {
  if (!Array.isArray(messages)) return undefined
  let found: string | undefined
  for (const message of messages) {
    if (typeof message !== "object" || message === null) continue
    const id = message.id
    const role = message.role
    if (typeof id !== "string" || role !== "user") continue
    if (runtime.prompts.get(id) === sessionID) found = id
  }
  return found
}

function validateTarget(runtime: ScopeRuntime, target: Target): void {
  if (target.kind === "api") {
    if (target.endpoint !== runtime.managed.modelID || target.model !== runtime.managed.modelID)
      throw new Error("nonfork-bridge: API target does not match the managed model identity")
    if (!/^[a-z0-9][a-z0-9._-]{0,63}$/.test(target.provider))
      throw new Error("nonfork-bridge: API target provider is invalid")
    if (target.configRevision.length === 0 || target.configRevision.length > 128)
      throw new Error("nonfork-bridge: API target config revision is invalid")
    return
  }
  if (target.kind !== "subscription") throw new Error("nonfork-bridge: target kind is unknown")
  if (target.integrationID !== "openai") throw new Error("nonfork-bridge: subscription integration is not openai")
  if (!(METHODS as readonly string[]).includes(target.methodID))
    throw new Error("nonfork-bridge: subscription method is unknown")
  assertModelAllowed(target.methodID, target.model)
}

function targetLabel(target: Target): Record<string, unknown> {
  if (target.kind === "api")
    return { kind: "api", endpoint: target.endpoint, provider: target.provider, model: target.model }
  return { kind: "subscription", methodID: target.methodID, model: target.model, connectionID: target.connection.id }
}

function sameBinding(value: unknown, expected: { handle: string; epoch: string }): boolean {
  if (typeof value !== "object" || value === null) return false
  const record = value as Record<string, unknown>
  return record.handle === expected.handle && record.epoch === expected.epoch
}

export function newHandle(): string {
  return randomBytes(24).toString("base64url")
}
