/**
 * Product setup/cleanup for the managed OpenCode switch.
 *
 * Entry `index.mjs` wraps this with `Plugin.define`. The setup uses only the
 * public plugin context: `provider.transform` with its real disposable
 * registration, `session.hook`, `session.get`, `session.context`,
 * `integration.get`, `integration.connection.resolve`, `storage` and
 * `rpc.register`. There is no `ctx.server`, no hand-made context and no narrow
 * domain adapter.
 *
 * Startup may read the safe Core catalog/state and never resolves a
 * credential. Explicit identification resolves only the selected opaque refs.
 */

import { readCapabilityFileSync } from "./cap-file.mjs"
import { newBridgeEpoch, newRPCKey, recordHostRefusalSync, removeRendezvousSync, writeRendezvousSync } from "./rendezvous.mjs"
import { admitManagedHost, releaseManagedHostAdmission } from "./registry.mjs"
import { CoreClient } from "./core-client.mjs"
import { normalizeScope } from "./scope.mjs"
import { Bridge } from "./bridge.mjs"
import { TurnState } from "./turn.mjs"
import { ProvenanceObserver, captureResponses } from "./observer.mjs"
import { ProvenanceLedger } from "./ledger.mjs"
import { AccountActions } from "./accounts.mjs"
import { RPCServer } from "./native-rpc.mjs"
import {
  BRIDGE_REQUEST_HEADER,
  BRIDGE_SEND_HEADER,
  MANAGED_MODEL_ID,
  MANAGED_PROVIDER_ID,
  OPENCODE_VERSION_UNSUPPORTED,
  TESTED_OPENCODE_VERSION,
} from "./constants.mjs"

const PLUGIN_ID = "modelrouter.managed-accounts"

export async function setupManaged(ctx, deps = {}) {
  const options = ctx.options ?? {}
  // Version admission is first: it needs no capability, bridge, Core client or
  // registration, and a malformed options object cannot mask an unsupported
  // host behind a different setup error.
  try {
    assertSupportedHostVersion(ctx.app?.version)
  } catch (error) {
    // A scoped, static status lets Native report why the bridge is absent.
    // Never persist the host-provided version or an arbitrary error string.
    try {
      recordHostRefusalSync(options.pairing_root, pluginScope(options), true)
    } catch {}
    throw error
  }
  const scope = pluginScope(options)
  const { pairing_root: pairingRoot, capability_file: capabilityFile } = options
  try {
    recordHostRefusalSync(pairingRoot, scope, false)
  } catch {}
  const capability = readCapabilityFileSync(capabilityFile, scope)
  if (capability.scope.scopeID !== scope.scopeID) throw new Error("capability scope does not match plugin options")
  const core = new CoreClient({ coreURL: capability.coreURL, capability: capability.capability })
  const bridgeEpoch = newBridgeEpoch()
  const rpcKey = newRPCKey()

  const ledger = new ProvenanceLedger(pairingRoot)
  const turn = new TurnState({
    scope,
    core,
    bridgeEpoch,
    ledger,
    sessionInfo: (sessionID) => ctx.session.get({ sessionID }),
    resolveCredential: (connection) => ctx.integration.connection.resolve(connection),
  })
  const observer = new ProvenanceObserver({
    scope,
    bridgeEpoch,
    storage: ctx.storage,
    ledger,
    sessionContext: (sessionID, options) => ctx.session.context({ sessionID }, options),
    trace: (phase, data) => trace(ctx, phase, data),
  })
  // An incomplete intent scan throws here, before any provider/hook/RPC
  // registration. A scanned open intent blocks only its own session.
  await observer.recover()
  turn.confirmRoot = (sessionID, humanRoot) => observer.confirmRoot(sessionID, humanRoot)
  turn.beforeContext = async (sessionID, humanRoot, event) => {
    if (!observer.hasCandidate(sessionID, humanRoot)) return
    await observer.waitDelivered(sessionID, humanRoot)
  }

  const accounts = new AccountActions({
    scope,
    core,
    integration: ctx.integration,
    turns: turn,
    trace: (phase, data) => trace(ctx, phase, data),
  })
  const initial = await accounts.listAccounts()

  const bridge = new Bridge({
    scope,
    capability: capability.capability,
    bridgeEpoch,
    hooksReady: () => turn.hooks.ready && !turn.hooks.disabled && bridge.isReady(),
    getBinding: (handle) => turn.get(handle),
    turn,
    core,
    observer,
    serve: deps.serve,
    trace: (phase, data) => trace(ctx, phase, data),
  })
  let provider
  let promptHook
  let contextHook
  let requestHook
  let responseHook
  let admission
  const rpcRegistrations = []
  let closed = false

  const cleanup = async () => {
    if (closed) return
    closed = true
    // Withdraw this generation from both readers before yielding to teardown.
    if (admission) {
      releaseManagedHostAdmission(admission)
      removeRendezvousSync(pairingRoot, admission.bridgeEpoch)
    }
    turn.hooks.disabled = true
    turn.hooks.ready = false
    turn.beginClose()
    try {
      await turn.seal("cancelled")
    } catch {}
    try {
      await observer.stop()
    } catch {}
    for (const registration of [responseHook, requestHook, contextHook, promptHook]) {
      try {
        await registration?.dispose?.()
      } catch {}
    }
    for (const registration of rpcRegistrations) {
      try {
        await registration?.dispose?.()
      } catch {}
    }
    try {
      await bridge.close()
    } catch {}
    try {
      await provider?.dispose?.()
    } catch {}
    trace(ctx, "plugin.closed", { scopeID: scope.scopeID, epoch: scope.epoch })
  }

  try {
    await bridge.start()
    const port = Number(new URL(bridge.url).port)
    bridge.rpc = new RPCServer({
      scope,
      bridgeEpoch,
      port,
      rpcKey,
      accounts,
      trace: (phase, data) => trace(ctx, phase, data),
    })
    promptHook = await ctx.session.hook(
      "prompt",
      async (event) => {
        turn.recordPrompt(event)
        observer.recordPrompt(event)
      },
    )
    contextHook = await ctx.session.hook(
      "context",
      async (event) => {
        const previous = [...turn.turns.values()].filter(
          (binding) => binding.state === "active" && binding.sessionID === event.sessionID,
        )
        await observer.closePrevious(event, previous)
        await turn.applyContext(event)
        const binding = turn.get(event.options?.managedBinding?.handle)
        if (binding) observer.bindRoot(event.sessionID, binding.humanRoot, binding)
      },
      { providerID: MANAGED_PROVIDER_ID },
    )
    requestHook = await ctx.session.hook(
      "model.request",
      async (event) => {
        if (event.model?.providerID !== MANAGED_PROVIDER_ID || event.model?.id !== MANAGED_MODEL_ID) return
        if (!event.headers || typeof event.headers !== "object") throw new Error("managed request headers are unavailable")
        const requestID = await observer.beforeSend(event)
        event.headers[BRIDGE_REQUEST_HEADER] = requestID
        event.headers["x-opencode-session-id"] = event.sessionID
      },
      { providerID: MANAGED_PROVIDER_ID },
    )
    responseHook = await ctx.session.hook(
      "http.response",
      async (event) => {
        if (event.response?.headers?.get?.(BRIDGE_SEND_HEADER) === null) return
        const requestID = event.response.headers.get(BRIDGE_SEND_HEADER)
        if (!requestID) return
        const observation = await captureResponses(event.response)
        if (!observation) {
          observer.blockSession(event.sessionID, "response_observer_missing")
          return
        }
        observer.attachResponse(requestID, observation)
      },
      { providerID: MANAGED_PROVIDER_ID },
    )
    observer.startEvents(ctx.event)

    provider = await ctx.provider.transform((editor) => {
      const packageURL = managedPackageURL()
      const settings = {
        capabilityFile,
        pairingRoot,
        scope: {
          scope_id: scope.scopeID,
          instance_id: scope.instanceID,
          location: scope.location,
          epoch: scope.epoch,
        },
        include: [],
      }
      editor.add({
        info: {
          id: MANAGED_PROVIDER_ID,
          name: "ModelRouter managed Responses",
          activation: "enabled",
          package: packageURL,
          compatibility: { supportsPromptCacheKey: false },
        },
        models: [
          {
            id: MANAGED_MODEL_ID,
            modelID: MANAGED_MODEL_ID,
            providerID: MANAGED_PROVIDER_ID,
            name: "Managed Responses",
            package: packageURL,
            settings,
            compatibility: { supportsPromptCacheKey: false },
            headers: {},
            body: {},
            capabilities: { tools: true, input: ["text"], output: ["text"] },
            variants: [],
            time: { released: 0 },
            cost: [],
            status: "active",
            enabled: true,
            limit: { context: 200_000, output: 32_000 },
          },
        ],
      })
    })

    const rpc = await ctx.rpc.register(accountRPCDefinition(), {
      listAccounts: async () => accounts.listAccounts(),
      identifyAccounts: async (input) => accounts.identifyAccounts(input),
    })
    rpcRegistrations.push(rpc)

    // Native sees the atomic file as soon as it is published. All registrations
    // and hooks must be ready first; publish the matching proof without yielding.
    turn.hooks.ready = true
    try {
      writeRendezvousSync(pairingRoot, { scope, bridgeEpoch, port, rpcKey, processStart: deps.processStart })
    } catch (error) {
      if (error?.code !== "process_identity_unavailable") throw error
      // Without exact process identity neither reader can select this listener.
      turn.hooks.ready = false
      trace(ctx, "rendezvous.identify.disabled", { scopeID: scope.scopeID })
      return cleanup
    }
    admission = admitManagedHost({ scope, capabilityFile, pairingRoot, bridgeEpoch, port })
    trace(ctx, "plugin.ready", {
      scopeID: scope.scopeID,
      epoch: scope.epoch,
      bridgeEpoch,
      catalog: initial.catalog.length,
    })
    return cleanup
  } catch (error) {
    await cleanup()
    throw error
  }
}

/**
 * Exact stable release pin. There is deliberately no "missing means proceed"
 * path: absent, empty, non-string, `unknown`, prerelease, patch-range and every
 * other reported value are refused with the same static code before the
 * capability file, bridge, Core client, hooks or provider registration.
 */
export function assertSupportedHostVersion(version) {
  if (version === TESTED_OPENCODE_VERSION) return
  const error = new Error(
    `managed OpenCode switch requires the tested OpenCode ${TESTED_OPENCODE_VERSION} release`,
  )
  error.code = OPENCODE_VERSION_UNSUPPORTED
  throw error
}

export function pluginScope(options) {
  if (typeof options !== "object" || options === null) throw new Error("managed plugin options are unavailable")
  const scope = normalizeScope({
    scope_id: options.scope_id,
    instance_id: options.instance_id,
    location: options.location,
    epoch: options.epoch,
  })
  if (typeof options.capability_file !== "string" || !options.capability_file.startsWith("/"))
    throw new Error("managed plugin capability_file is unavailable")
  if (typeof options.pairing_root !== "string" || !options.pairing_root.startsWith("/"))
    throw new Error("managed plugin pairing_root is unavailable")
  return scope
}

export function managedPackageURL() {
  return new URL("./managed-provider.mjs", import.meta.url).href
}

export function accountRPCDefinition() {
  const output = {
    type: "object",
    additionalProperties: false,
    required: ["catalog"],
    properties: { catalog: { type: "array" } },
  }
  return {
    id: "modelrouter-managed-accounts",
    methods: {
      listAccounts: {
        input: { type: "object", additionalProperties: false, properties: {} },
        output,
      },
      identifyAccounts: {
        input: {
          type: "object",
          additionalProperties: false,
          required: ["connection_refs"],
          properties: {
            connection_refs: {
              type: "array",
              minItems: 1,
              maxItems: 64,
              items: { type: "string", minLength: 1, maxLength: 256 },
            },
          },
        },
        output,
      },
    },
    events: {},
  }
}

export function setupErrorCode(error) {
  if (typeof error?.code === "string" && /^[a-z0-9_]{1,64}$/.test(error.code)) return error.code
  return "plugin_setup_failed"
}

function trace(ctx, phase, data = {}) {
  try {
    const value = { phase, at: Date.now(), ...data }
    if (typeof ctx.app?.log === "function") ctx.app.log("managed", value)
  } catch {}
}

export { PLUGIN_ID }
