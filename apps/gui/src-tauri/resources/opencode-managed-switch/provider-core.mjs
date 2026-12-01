/**
 * Host-independent managed Responses model factory.
 *
 * `managed-provider.mjs` supplies the pinned AI companion and host Effect; this
 * module keeps the route/body logic testable with narrow fakes.
 *
 * The context hook has already rebuilt the canonical history into the exact
 * projection owned by the frozen target (native state retained only for
 * assistants proven by an actual this-round response). This gate verifies the
 * LLM input is byte-for-byte that projection using the private registry
 * binding; a caller's provider options cannot claim trust.
 */

import { MANAGED_MODEL_ID, MANAGED_PROVIDER_ID } from "./constants.mjs"
import { bridgeHeaders } from "./provider-options.mjs"
import { assertProjectedHistory } from "./provenance.mjs"
import { getBinding } from "./registry.mjs"

const INTERNAL_OPTION_KEYS = new Set([
  "managedHistory",
  "managedProjection",
  "managedTrust",
  "historyProjection",
  "trusted",
])

export function createManagedModel(host, modelID, settings) {
  const baseURL = loopbackBase(settings?.baseURL)
  const scope = normalizeSettingsScope(settings?.scope)
  const capability = requireCapability(settings?.capability)
  if (settings?.include !== undefined && (!Array.isArray(settings.include) || settings.include.length !== 0))
    throw new Error("managed provider include must be empty")
  const { LanguageModel, Route, Endpoint, OpenAIResponses, Effect } = host
  const route = Route.make({
    id: "modelrouter-managed-responses",
    provider: MANAGED_PROVIDER_ID,
    providerMetadataKey: "openai",
    protocol: OpenAIResponses.protocol,
    endpoint: Endpoint.path(OpenAIResponses.PATH, { baseURL }),
    transport: OpenAIResponses.httpTransport,
    auth: host.Auth.none,
    headers: ({ request }) =>
      bridgeHeaders({ capability, scope, options: request.providerOptions }),
    options: { providerOptions: { store: false, include: [] } },
  })
  const routed = {
    ...route,
    body: {
      ...route.body,
      from: (request) =>
        Effect.suspend(() => {
          const options = request.providerOptions
          const binding = bindingOption(options)
          const record = getBinding(binding.handle)
          if (!record) throw new Error("managed binding is not registered")
          if (!sameScope(record.scope, scope)) throw new Error("managed binding scope changed")
          if (record.bridgeEpoch !== binding.epoch) throw new Error("managed binding epoch changed")
          if (record.state !== "active") throw new Error("managed binding is not active")
          const historyTarget = record.credential?.target ?? record.historyTarget
          if (!historyTarget) throw new Error("managed history target is unavailable")
          assertProjectedHistory(record, request.messages, { target: historyTarget })
          const wireOptions = callerWireOptions(options)
          return route.body.from({
            ...request,
            providerOptions: Object.keys(wireOptions).length === 0 ? undefined : wireOptions,
          })
        }),
    },
  }
  return LanguageModel.update(route.model({ id: modelID }), {
    route: routed,
    compatibility: { supportsPromptCacheKey: false },
  })
}

/**
 * The caller may supply only the opaque `{handle, epoch}` binding option. Any
 * extra key is a forged trust claim and is rejected, never ignored.
 */
function bindingOption(options) {
  if (typeof options !== "object" || options === null || Array.isArray(options))
    throw new Error("managed binding option is missing")
  for (const key of Object.keys(options)) {
    if (INTERNAL_OPTION_KEYS.has(key)) throw new Error(`managed provider option ${key} is not caller-supplied`)
  }
  const value = options.managedBinding
  if (typeof value !== "object" || value === null || Array.isArray(value))
    throw new Error("managed binding option is missing")
  const keys = Object.keys(value)
  if (keys.length !== 2 || !keys.includes("handle") || !keys.includes("epoch"))
    throw new Error("managed binding option is not opaque")
  if (typeof value.handle !== "string" || !/^[A-Za-z0-9_-]{24,128}$/.test(value.handle))
    throw new Error("managed binding handle is invalid")
  if (typeof value.epoch !== "string" || !/^[A-Za-z0-9_-]{43}$/.test(value.epoch))
    throw new Error("managed binding epoch is invalid")
  return { handle: value.handle, epoch: value.epoch }
}

function callerWireOptions(options) {
  const { managedBinding: _internal, ...wireOptions } = options
  return wireOptions
}

export function loopbackBase(value) {
  if (typeof value !== "string" || value.length === 0 || value.length > 256)
    throw new Error("managed provider baseURL is unavailable")
  let url
  try {
    url = new URL(value)
  } catch {
    throw new Error("managed provider baseURL is invalid")
  }
  if (url.protocol !== "http:" || url.hostname !== "127.0.0.1")
    throw new Error("managed provider baseURL must be loopback HTTP")
  if (url.username || url.password || url.search || url.hash)
    throw new Error("managed provider baseURL must not carry credentials or query")
  if (url.pathname !== "/v1" && url.pathname !== "/v1/")
    throw new Error("managed provider baseURL must end at /v1")
  const port = Number(url.port)
  if (!Number.isInteger(port) || port < 1024 || port > 65535)
    throw new Error("managed provider baseURL port is invalid")
  return `http://127.0.0.1:${port}/v1`
}

function normalizeSettingsScope(value) {
  if (!isRecord(value)) throw new Error("managed provider scope is unavailable")
  const scope = {
    scopeID: value.scope_id,
    instanceID: value.instance_id,
    location: value.location,
    epoch: value.epoch,
  }
  if (
    typeof scope.scopeID !== "string" ||
    !/^[0-9a-f]{32}$/.test(scope.scopeID) ||
    typeof scope.instanceID !== "string" ||
    scope.instanceID.length === 0 ||
    typeof scope.location !== "string" ||
    !scope.location.startsWith("/") ||
    typeof scope.epoch !== "string" ||
    !/^(0|[1-9][0-9]{0,18})$/.test(scope.epoch)
  )
    throw new Error("managed provider scope is invalid")
  return scope
}

function requireCapability(value) {
  if (typeof value !== "string" || !/^[A-Za-z0-9_-]{32,128}$/.test(value))
    throw new Error("managed provider capability is unavailable")
  return value
}

function isRecord(value) {
  return typeof value === "object" && value !== null && !Array.isArray(value)
}

function sameScope(a, b) {
  return (
    a.scopeID === b.scopeID &&
    a.instanceID === b.instanceID &&
    a.location === b.location &&
    a.epoch === b.epoch
  )
}
