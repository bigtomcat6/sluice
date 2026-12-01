import type { ScopeKey, Target } from "./contract"
import type { Bridge } from "./bridge"
import type { PendingSource } from "./fake-selection"
import type { FixtureResolver } from "./resolver"
import type { RouterClient } from "./router-client"
import type { Trace } from "./trace"
import { MANAGED_MODEL_ID, MANAGED_PROVIDER_ID } from "./constants"

export type PublicSessionInfo = Readonly<{
  id: string
  parentID?: string
  fork?: Readonly<{ sessionID: string }>
}>

export type TurnRecord = {
  readonly key: string
  readonly sessionID: string
  readonly humanRoot: string
  readonly affinity: string
  readonly handle: string
  readonly epoch: string
  readonly target: Target
  state: "active" | "sealed"
  apiHandle?: string
}

export type BridgeConfig = Readonly<{
  capabilityFile: string
  transport: Readonly<{ chatgpt: string; openai: string }>
}>

export type ScopeRuntime = {
  readonly id: string
  scope: ScopeKey
  readonly authority: PendingSource
  readonly resolver: FixtureResolver
  readonly router: RouterClient | undefined
  readonly trace: Trace
  readonly managed: Readonly<{ providerID: string; modelID: string }>
  readonly hooks: { prompt: boolean; context: boolean; ready: boolean; disabled: boolean }
  readonly prompts: Map<string, string>
  readonly turns: Map<string, TurnRecord>
  bridgeConfig: BridgeConfig
  /** Public `ctx.session.get` adapter, installed by plugin setup. */
  sessionInfo: ((sessionID: string) => Promise<PublicSessionInfo>) | undefined
  capability: string | undefined
  bridge: Bridge | undefined
  queue: Promise<void>
}

const REGISTRY = Symbol.for("modelrouter.nonfork.scopeRuntimes")
const runtimes: Map<string, ScopeRuntime> = (() => {
  const global = globalThis as typeof globalThis & { [REGISTRY]?: Map<string, ScopeRuntime> }
  const existing = global[REGISTRY]
  if (existing) return existing
  const created = new Map<string, ScopeRuntime>()
  global[REGISTRY] = created
  return created
})()

export function createScopeRuntime(input: {
  id: string
  scope: ScopeKey
  authority: PendingSource
  resolver: FixtureResolver
  router?: RouterClient
  trace: Trace
  bridgeConfig: BridgeConfig
  sessionInfo?: (sessionID: string) => Promise<PublicSessionInfo>
}): ScopeRuntime {
  const runtime: ScopeRuntime = {
    id: input.id,
    scope: input.scope,
    authority: input.authority,
    resolver: input.resolver,
    router: input.router,
    trace: input.trace,
    managed: { providerID: MANAGED_PROVIDER_ID, modelID: MANAGED_MODEL_ID },
    hooks: { prompt: false, context: false, ready: false, disabled: false },
    prompts: new Map(),
    turns: new Map(),
    bridgeConfig: input.bridgeConfig,
    sessionInfo: input.sessionInfo,
    capability: undefined,
    bridge: undefined,
    queue: Promise.resolve(),
  }
  runtimes.set(runtime.id, runtime)
  return runtime
}

export function getScopeRuntime(id: string): ScopeRuntime | undefined {
  return runtimes.get(id)
}

export function removeScopeRuntime(id: string): void {
  runtimes.delete(id)
}

export function turnKey(sessionID: string, humanRoot: string): string {
  return `${sessionID}\u0000${humanRoot}`
}

export function targetKey(target: Target): string {
  return JSON.stringify(target, Object.keys(target).sort())
}

/** Serializes freezes so one root cannot observe two pending revisions. */
export function withTurnQueue<T>(runtime: ScopeRuntime, operation: () => Promise<T>): Promise<T> {
  const next = runtime.queue.then(operation, operation)
  runtime.queue = next.then(
    () => undefined,
    () => undefined,
  )
  return next
}
