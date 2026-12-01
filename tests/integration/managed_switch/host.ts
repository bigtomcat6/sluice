import { join } from "node:path"
import { appendLog, paths, runDir, waitForPlugin } from "./env"
import type { Core } from "./core"

export type HostBundle = {
  host: any
  productPluginID: string
  issuerPluginID: string
  accountDefinition: any
  eventTrace: Array<Record<string, unknown>>
  hookTrace: Array<Record<string, unknown>>
  issuerStats: { authorize: number; refresh: number; generations: number }
  issuerControl: {
    setExpiry: (mode: "normal" | "rotate") => void
    generations: () => number
  }
  pluginInventory: () => Promise<Array<Record<string, unknown>>>
  productInstances: () => Promise<number>
  connectMethod: (methodID: string, label: string) => Promise<void>
  connections: () => Promise<Array<{ id: string; label: string; method: string }>>
  listAccounts: () => Promise<Record<string, unknown>>
  identifyAccounts: (refs: string[]) => Promise<Record<string, unknown>>
  prompt: (sessionID: string, text: string, delivery?: "queue" | "steer") => Promise<{ id: string }>
  wait: (sessionID: string) => Promise<void>
  context: (sessionID: string) => Promise<unknown[]>
  createSession: (title: string) => Promise<{ id: string }>
  close: () => Promise<void>
}

const PRODUCT_PLUGIN_ID = "modelrouter.managed-accounts"
const ISSUER_PLUGIN_ID = "mrmsi-synthetic-issuer"

export async function bootHost(input: {
  core: Core
  resourceDir: string
  opencodeSrc: string
  includeProduct?: boolean
  extraPlugins?: any[]
  configContent?: string
}): Promise<HostBundle> {
  const includeProduct = input.includeProduct !== false
  const root = input.opencodeSrc.endsWith("/") ? input.opencodeSrc : `${input.opencodeSrc}/`
  const { create } = await import(`${root}packages/sdk/src/opencode.ts`)
  const { Plugin } = await import(`${root}packages/plugin/src/promise/index.ts`)

  const eventTrace: Array<Record<string, unknown>> = []
  const hookTrace: Array<Record<string, unknown>> = []
  const issuerStats = { authorize: 0, refresh: 0, generations: 0 }
  let issuerExpiry: "normal" | "rotate" = "normal"
  // Observation-only public hooks. The product's own hooks run independently;
  // this records the public hook/event order the fixed host actually uses.
  const hookTracePlugin = Plugin.define({
    id: "mrms-hook-trace",
    async setup(ctx: any) {
      await ctx.session.hook(
        "context",
        async (event: any) => {
          hookTrace.push({
            hook: "context",
            at: Date.now(),
            sessionID: event.sessionID,
            messages: Array.isArray(event.messages)
              ? event.messages.map((message: any) => ({ id: message?.id, role: message?.role }))
              : undefined,
          })
        },
        { providerID: "modelrouter-managed" },
      )
      await ctx.session.hook(
        "model.request",
        async (event: any) => {
          hookTrace.push({ hook: "model.request", at: Date.now(), sessionID: event.sessionID })
        },
        { providerID: "modelrouter-managed" },
      )
      await ctx.session.hook(
        "http.response",
        async (event: any) => {
          hookTrace.push({
            hook: "http.response",
            at: Date.now(),
            sessionID: event.sessionID,
            status: event.response?.status,
            hasSendHeader: Boolean(event.response?.headers?.get?.("x-modelrouter-send")),
          })
        },
        { providerID: "modelrouter-managed" },
      )
    },
  })
  const issuerPlugin = Plugin.define({
    id: ISSUER_PLUGIN_ID,
    async setup(ctx: any) {
      // Record the public event payloads the product observer relies on. This
      // is observation only; it never changes routing or hook behavior.
      const subscription = ctx.event.subscribe({
        types: ["session.inbox.delivered", "session.step.started", "session.step.ended", "session.step.failed"],
      })
      void (async () => {
        try {
          for await (const event of subscription)
            eventTrace.push({ ...(event as Record<string, unknown>), receivedAt: Date.now() })
        } catch {}
      })()
      // Synthetic issuer methods on the fixed public openai integration. The
      // method IDs are the product's fixed three, but authorize/refresh and
      // metadata are synthetic; this is not the built-in OpenAI OAuth flow.
      await ctx.integration.transform((editor: any) => {
        editor.update("openai", (integration: any) => {
          integration.name = "Synthetic OpenAI (managed acceptance)"
        })
        for (const methodID of ["chatgpt-token-sharing", "chatgpt-browser", "chatgpt-headless"]) {
          const metadata =
            methodID === "chatgpt-token-sharing"
              ? { clientID: methodID, scopes: ["chatgpt.tokens.use.direct"] }
              : { accountID: `acct-${methodID}` }
          editor.method.update({
            integrationID: "openai",
            method: { id: methodID, type: "oauth", label: `Synthetic ${methodID}` },
            authorize: async () => {
              issuerStats.authorize++
              return {
                url: `http://127.0.0.1:${new URL(input.core.controlURL).port}/synthetic/authorize?method=${methodID}`,
                instructions: "synthetic issuer; no real account is contacted",
                mode: "code",
                callback: async () => ({
                  type: "oauth",
                  methodID,
                  access: `access-first-${methodID}`,
                  refresh: `refresh-first-${methodID}`,
                  // Inside the host's refresh window: explicit identify must use
                  // the real store-locked refresh path, not a fixture resolver.
                  expires: Date.now() + 60_000,
                  metadata,
                }),
              }
            },
            refresh: async (credential: any) => {
              issuerStats.refresh++
              issuerStats.generations++
              const generation = issuerStats.generations
              return {
                type: "oauth",
                methodID,
                access: `access-refreshed-${methodID}-${generation}`,
                refresh: `refresh-rotated-${methodID}-${generation}`,
                expires:
                  Date.now() + (issuerExpiry === "rotate" ? 60_000 : 3_600_000),
                metadata,
              }
            },
            label: (credential: any) => `synthetic ${credential.methodID}`,
          })
        }
      })
      await ctx.tool.transform((editor: any) => {
        editor.add({
          name: "probe_tool",
          description: "Synthetic probe tool",
          options: { codemode: false },
          input: {
            type: "object",
            properties: { text: { type: "string" } },
            required: ["text"],
            additionalProperties: false,
          },
          output: {
            type: "object",
            properties: { text: { type: "string" } },
            required: ["text"],
            additionalProperties: false,
          },
          execute: async (value: { text: string }) => ({
            output: { text: `tool:${value.text}` },
            content: `tool:${value.text}`,
          }),
        })
      })
    },
  })

  const options = {
    pairing_root: input.core.pairingRoot,
    capability_file: input.core.capabilityFile,
    scope_id: input.core.scopeID,
    instance_id: input.core.instance,
    location: input.core.location,
    epoch: input.core.epoch,
  }
  const config =
    input.configContent ??
    (includeProduct ? JSON.stringify({ plugins: [{ package: input.resourceDir, options }] }) : "{}")
  const host = await create({
    plugins: [issuerPlugin, hookTracePlugin, ...(input.extraPlugins ?? [])],
    config: { directory: paths.project, project: false, claude: false, content: config },
    models: { fetch: false },
    fs: { filewatcher: false, fff: false },
    pty: { root: join(paths.project, ".pty") },
    database: { path: paths.db },
    app: { name: "managed-acceptance", version: "2.4.2", channel: "verify" },
    log: {
      level: "debug",
      emit: (entry: unknown) => appendLog("host.log", `${JSON.stringify(entry)}\n`),
    },
  })

  let productActivation
  try {
    if (includeProduct) productActivation = await waitForPlugin(host, PRODUCT_PLUGIN_ID, 20_000)
    await waitForPlugin(host, ISSUER_PLUGIN_ID, 20_000)
  } catch (error) {
    appendLog("host.log", `ACTIVATION_FAILURE ${String(error)}\n`)
    const listing = await host.plugin.list().catch(() => undefined)
    appendLog("host.log", `PLUGIN_LIST ${JSON.stringify(listing)}\n`)
    await host.close().catch(() => undefined)
    throw error
  }

  const product = await import(`${input.resourceDir}/plugin-core.mjs`)
  const accountDefinition = product.accountRPCDefinition()

  const connectMethod = async (methodID: string, label: string) => {
    const attempt = await host.integration.oauth.connect({
      integrationID: "openai",
      methodID,
      answer: {},
      label,
    })
    const attemptValue = attempt.data ?? attempt
    await host.integration.oauth.complete({
      integrationID: "openai",
      attemptID: attemptValue.attemptID,
      code: "synthetic-code",
    })
  }

  const rpc = () => host.rpc(accountDefinition)
  const listAccounts = async () => (await rpc().listAccounts({})) as Record<string, unknown>
  const identifyAccounts = async (refs: string[]) =>
    (await rpc().identifyAccounts({ connection_refs: refs })) as Record<string, unknown>
  const connections = async () => {
    const result = (await host.integration.get({ integrationID: "openai" })) as {
      data?: { connections?: Array<Record<string, unknown>> }
    }
    const list = result?.data?.connections ?? []
    return list.flatMap((item) =>
      item.type === "credential" && typeof item.id === "string" && typeof item.label === "string"
        ? [{ id: item.id, label: item.label, method: String(item.method ?? "") }]
        : [],
    )
  }

  const createSession = async (title: string) => {
    const session = await host.sessions.create({
      location: { directory: paths.project },
      model: { providerID: "modelrouter-managed", id: "modelresponses" },
      title,
    })
    return { id: session.id }
  }
  const prompt = async (sessionID: string, text: string, delivery?: "queue" | "steer") => {
    return host.sessions.prompt({ sessionID, text, ...(delivery === undefined ? {} : { delivery }) })
  }
  const wait = async (sessionID: string) => {
    await host.experimental.session.wait({ sessionID })
  }
  const context = async (sessionID: string) => host.sessions.context({ sessionID })

  return {
    host,
    productPluginID: PRODUCT_PLUGIN_ID,
    issuerPluginID: ISSUER_PLUGIN_ID,
    accountDefinition,
    eventTrace,
    hookTrace,
    issuerStats,
    issuerControl: {
      setExpiry: (mode: "normal" | "rotate") => {
        issuerExpiry = mode
      },
      generations: () => issuerStats.generations,
    },
    pluginInventory: async () => {
      const listing = (await host.plugin.list()) as { data?: Array<Record<string, unknown>> }
      return listing.data ?? []
    },
    productInstances: async () => {
      const listing = (await host.plugin.list()) as { data?: Array<Record<string, unknown>> }
      return (listing.data ?? []).filter((item) => item.id === PRODUCT_PLUGIN_ID).length
    },
    connectMethod,
    connections,
    listAccounts,
    identifyAccounts,
    prompt,
    wait,
    context,
    createSession,
    close: async () => {
      await host.close()
    },
  }
}
