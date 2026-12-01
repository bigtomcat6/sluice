import { Bridge } from "./bridge"
import { newCapability, writeCapability } from "./cap"
import { getScopeRuntime, type PublicSessionInfo, type ScopeRuntime } from "./scope"
import { applyContext, disableHooks, enableHooks, recordPrompt, sealTurnIdentities } from "./turnstate"
import { MANAGED_PROVIDER_ID } from "./constants"
import { registerManagedProvider, type ManagedProviderRegistration, type PublicProviderDomain } from "./runtime"

type Registration = Readonly<{ dispose: () => Promise<void> }>
type PluginContext = {
  readonly options?: Record<string, unknown>
  readonly provider: PublicProviderDomain
  readonly session: {
    hook: (
      name: string,
      callback: (event: never) => Promise<void>,
      options?: { providerID?: string },
    ) => Promise<Registration>
    get: (input: { sessionID: string }) => Promise<PublicSessionInfo>
  }
}

function findRuntime(context: PluginContext): ScopeRuntime {
  const id = context.options?.scope_id
  if (typeof id !== "string" || id.length === 0) throw new Error("nonfork-bridge: plugin scope_id is missing")
  const runtime = getScopeRuntime(id)
  if (!runtime) throw new Error("nonfork-bridge: scope runtime is unavailable")
  return runtime
}

/**
 * The prototype OpenCode plugin owns its scope lifecycle: it creates the
 * bridge, writes the bridge-only capability, registers the managed provider
 * through the public provider transform, and installs both guard hooks.
 * Cleanup seals/revokes this scope's bindings, aborts its inflight requests,
 * stops its listener, and disposes every registration. A reload therefore
 * gets a new epoch/URL and the old binding cannot revive.
 */
export default {
  id: "modelrouter.nonfork.bridge",
  async setup(raw: PluginContext) {
    const runtime = findRuntime(raw)
    // A reload reuses the runtime after the previous cleanup disabled hooks.
    enableHooks(runtime)
    runtime.hooks.prompt = false
    runtime.hooks.context = false
    runtime.hooks.ready = false
    const capability = newCapability()
    await writeCapability(runtime.bridgeConfig.capabilityFile, {
      version: 1,
      scope: runtime.scope,
      capability,
    })
    runtime.capability = capability
    runtime.sessionInfo = async (sessionID) => {
      const info = await raw.session.get({ sessionID })
      runtime.trace.record("host.session.get", {
        sessionID: info.id,
        parentID: info.parentID,
        forkSessionID: info.fork?.sessionID,
      })
      return info
    }

    const bridge = new Bridge({
      scope: runtime.scope,
      capability,
      hooksReady: () => runtime.hooks.ready === true && runtime.hooks.disabled === false && runtime.bridge?.isReady() === true,
      resolveCredential: (connection) => runtime.resolver.resolve(connection),
      router: runtime.router,
      trace: runtime.trace,
      transport: runtime.bridgeConfig.transport,
    })
    await bridge.start()
    runtime.bridge = bridge

    let provider: ManagedProviderRegistration | undefined
    let prompt: Registration | undefined
    let context: Registration | undefined
    const cleanup = async () => {
      disableHooks(runtime, "plugin cleanup")
      runtime.hooks.prompt = false
      runtime.hooks.context = false
      runtime.hooks.ready = false
      sealTurnIdentities(runtime, "plugin cleanup")
      await context?.dispose()
      await prompt?.dispose()
      await bridge.close()
      await provider?.dispose()
      if (runtime.bridge === bridge) runtime.bridge = undefined
      runtime.capability = undefined
      runtime.sessionInfo = undefined
      runtime.trace.record("plugin.closed", { scopeID: runtime.id, epoch: runtime.scope.epoch })
    }

    try {
      provider = await registerManagedProvider(raw.provider, {
        bridgeURL: bridge.url,
        capabilityFile: runtime.bridgeConfig.capabilityFile,
        scope: runtime.scope,
      })
      runtime.trace.record("plugin.provider.registered", {
        providerID: runtime.managed.providerID,
        modelID: runtime.managed.modelID,
        via: "ctx.provider.transform",
      })
      if (raw.options?.disable_hooks === true) {
        disableHooks(runtime, "plugin option")
        runtime.trace.record("plugin.ready", {
          scopeID: runtime.id,
          epoch: runtime.scope.epoch,
          hooks: false,
        })
        return cleanup
      }
      prompt = await raw.session.hook("prompt", (async (event: never) => {
        recordPrompt(runtime, event)
      }) as never)
      runtime.hooks.prompt = true
      context = await raw.session.hook(
        "context",
        (async (event: never) => {
          await applyContext(runtime, event)
        }) as never,
        { providerID: MANAGED_PROVIDER_ID },
      )
      runtime.hooks.context = true
      runtime.hooks.ready = true
      runtime.trace.record("plugin.ready", {
        scopeID: runtime.id,
        epoch: runtime.scope.epoch,
        hooks: true,
      })
      return cleanup
    } catch {
      // Roll back a partially installed scope. The listener, capability and
      // any issued binding must not survive a failed setup.
      await cleanup()
      throw new Error("nonfork-bridge: hook registration failed")
    }
  },
}
