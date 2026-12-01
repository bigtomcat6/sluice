import { Effect } from "effect"
import { Integration } from "@opencode/core/integration"
import type { ConnectionInfo, CredentialValue } from "@opencode/client"
import type { Method } from "./contract"
import { syntheticMetadata, syntheticOAuth } from "./profile-fixtures"
import type { Trace } from "./trace"

export type ResolverObservation = Readonly<{
  connectionID: string
  connectionMethod: string
  targetMethod: Method
  account: string
  generation: number
  refreshCount: number
  matched: boolean
}>

/**
 * Narrows only the public `Integration.connection.resolve` return value. The
 * real Integration service still owns definitions, connections and state; no
 * OAuth refresh is performed. `refreshCount` is recorded as zero so this run
 * cannot be mistaken for a real refresh test.
 */
export class FixtureResolver {
  readonly service: Integration.Interface
  readonly observations: ResolverObservation[] = []
  private readonly routes = new Map<string, { method: Method; account: string }>()
  private readonly generations = new Map<string, number>()

  constructor(real: Integration.Interface, private readonly trace: Trace) {
    const registered = this.routes
    const observations = this.observations
    const generations = this.generations
    this.service = Integration.Service.of({
      ...real,
      connection: {
        ...real.connection,
        resolve: (connection: ConnectionInfo) =>
          Effect.sync(() => {
            const route = registered.get(connection.type === "credential" ? connection.id : "")
            const generation = (generations.get(connection.id) ?? 0) + 1
            generations.set(connection.id, generation)
            const matched = route !== undefined
            const observation: ResolverObservation = {
              connectionID: connection.id,
              connectionMethod: connection.method,
              targetMethod: route?.method ?? "chatgpt-token-sharing",
              account: route?.account ?? "unknown",
              generation,
              refreshCount: 0,
              matched,
            }
            observations.push(observation)
            trace.record("resolver.resolve", observation as unknown as Record<string, unknown>)
            if (!route) return undefined
            return syntheticOAuth({
              methodID: route.method,
              access: `synthetic-access-${route.method}-${route.account}-g${generation}`,
              expires: Date.now() + 60 * 60 * 1000,
              metadata: syntheticMetadata(route.method),
            })
          }),
      },
    })
  }

  register(connection: ConnectionInfo, method: Method, account: string): void {
    this.routes.set(connection.id, { method, account })
  }

  async resolve(connection: ConnectionInfo): Promise<CredentialValue | undefined> {
    return Effect.runPromise(this.service.connection.resolve(connection))
  }

  calls(): number {
    return this.observations.length
  }
}
