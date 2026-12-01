import { LLMRequest, LanguageModel } from "@opencode/ai/effect"
import { Auth, Endpoint, Route } from "@opencode/ai/route"
import { OpenAIResponses } from "@opencode/ai/protocols/openai-responses"
import type { ScopeKey } from "./contract"
import { readCapabilitySync } from "./cap"
import { bridgeHeaders } from "./bridge-headers"
import { validatePortableHistory } from "./portable"

type Settings = {
  readonly baseURL: string
  readonly capabilityFile: string
  readonly scope: ScopeKey
  readonly include?: ReadonlyArray<string>
}

/**
 * File-loaded provider package for the fixed managed model. It is
 * account-agnostic: the answer-account choice travels only in the per-request
 * bridge binding, never in model settings or the request body.
 */
export const model = (modelID: string, raw: Settings) => {
  if (!raw || typeof raw !== "object") throw new Error("managed provider settings are unavailable")
  const baseURL = loopbackBase(raw.baseURL)
  if (typeof raw.capabilityFile !== "string" || raw.capabilityFile.length === 0)
    throw new Error("managed provider capability path is unavailable")
  if (!raw.scope || typeof raw.scope !== "object") throw new Error("managed provider scope is unavailable")
  if (raw.include !== undefined && (!Array.isArray(raw.include) || raw.include.length !== 0))
    throw new Error("managed provider include must be empty")
  const capability = readCapabilitySync(raw.capabilityFile, raw.scope)

  const route = Route.make({
    id: "modelrouter-managed-responses",
    provider: "modelrouter-managed",
    providerMetadataKey: "openai",
    protocol: OpenAIResponses.protocol,
    endpoint: Endpoint.path(OpenAIResponses.PATH, { baseURL }),
    transport: OpenAIResponses.httpTransport,
    auth: Auth.none,
    headers: ({ request }) =>
      bridgeHeaders({ capability, scope: raw.scope, options: request.providerOptions }),
    defaults: { providerOptions: { store: false, include: [] } },
  })
  const routed = {
    ...route,
    body: {
      ...route.body,
      from: (request: Parameters<typeof route.body.from>[0]) => {
        // The canonical history is checked before any protocol lowering.
        validatePortableHistory(request.messages)
        // Internal routing state is request-scoped and must never become a
        // provider wire option. The route headers callback already consumed it.
        const providerOptions = request.providerOptions
        if (providerOptions?.managedBinding === undefined) return route.body.from(request)
        const { managedBinding: _internal, ...wireOptions } = providerOptions
        return route.body.from(
          LLMRequest.update(request, {
            providerOptions: Object.keys(wireOptions).length === 0 ? undefined : wireOptions,
          }),
        )
      },
    },
  }
  return LanguageModel.update(route.model({ id: modelID }), {
    route: routed,
    compatibility: { supportsPromptCacheKey: false },
  })
}

function loopbackBase(value: unknown): string {
  if (typeof value !== "string") throw new Error("managed provider baseURL is unavailable")
  let url: URL
  try {
    url = new URL(value)
  } catch {
    throw new Error("managed provider baseURL is invalid")
  }
  if (url.protocol !== "http:") throw new Error("managed provider baseURL must be loopback HTTP")
  if (!["127.0.0.1", "localhost", "[::1]"].includes(url.hostname))
    throw new Error("managed provider baseURL must be loopback")
  return value
}
