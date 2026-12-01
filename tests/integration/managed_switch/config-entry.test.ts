import "./env"
import "./guard"
import { join } from "node:path"
import { pathToFileURL } from "node:url"
import { afterAll, beforeAll, describe, expect, test } from "bun:test"
import { appendLog, leafTrapCount, networkState as envNetwork, paths, writeEvidence } from "./env"
import { configureCanonicalUpstream, networkState as netState } from "./guard"
import { startFakeUpstreams } from "./upstream"
import { startCore, type Core } from "./core"
import { bootHost, type HostBundle } from "./host"

let upstream: ReturnType<typeof startFakeUpstreams>
let core: Core
let host: HostBundle
let legacyHost: any

beforeAll(async () => {
  upstream = startFakeUpstreams()
  configureCanonicalUpstream(upstream.origin)
  core = await startCore({
    binary: process.env.MR_MANAGED_ROUTER_BIN ?? "",
    upstreamOrigin: upstream.origin,
    instance: "managed-config-entry",
    location: paths.project,
    epoch: "1",
  })
})

afterAll(async () => {
  await host?.close().catch(() => undefined)
  await legacyHost?.close().catch(() => undefined)
  await core?.stop().catch(() => undefined)
  upstream?.stop()
})

function nativeConfig(resourceDir: string) {
  const directory = pathToFileURL(resourceDir).href
  const provider = pathToFileURL(join(resourceDir, "managed-provider.mjs")).href
  const options = {
    pairing_root: core.pairingRoot,
    capability_file: core.capabilityFile,
    scope_id: core.scopeID,
    instance_id: core.instance,
    location: core.location,
    epoch: core.epoch,
  }
  return JSON.stringify({
    $schema: "https://opencode.ai/config.json",
    model: "modelrouter-managed/modelresponses",
    plugins: [{ package: directory, options }],
    providers: {
      "modelrouter-managed": {
        package: provider,
        name: "ModelRouter managed Responses",
        settings: {
          capabilityFile: core.capabilityFile,
          pairingRoot: core.pairingRoot,
          scope: {
            scope_id: core.scopeID,
            instance_id: core.instance,
            location: core.location,
            epoch: core.epoch,
          },
          include: [],
        },
        compatibility: { supportsPromptCacheKey: false },
        models: {
          modelresponses: {
            name: "Managed Responses",
            limit: { context: 200_000, output: 32_000 },
          },
        },
      },
    },
  })
}

describe("Native config fragment consumer", () => {
  test("positive: the Native directory package URL and provider fragment load the shipped plugin and serve a real request", async () => {
    const resourceDir = process.env.MR_MANAGED_RESOURCE_DIR ?? ""
    const content = nativeConfig(resourceDir)
    host = await bootHost({
      core,
      resourceDir,
      opencodeSrc: process.env.MR_MANAGED_OPENCODE_SRC ?? "",
      configContent: content,
    })
    const inventory = await host.pluginInventory()
    const product = inventory.find((item) => item.id === host.productPluginID)
    expect(product?.state?.status).toBe("active")
    expect(await host.productInstances()).toBe(1)
    const models = await host.host.model.list({})
    const managed = models.data.filter((item: { providerID: string }) => item.providerID === "modelrouter-managed")
    expect(managed.map((item: { id: string }) => item.id)).toContain("modelresponses")

    await host.connectMethod("chatgpt-browser", "synthetic-chatgpt-browser")
    const listed = await host.listAccounts()
    const catalog = listed.catalog as Array<Record<string, unknown>>
    const chosen = catalog.find((entry) => typeof entry.label === "string" && entry.label.includes("chatgpt-browser"))
    expect(chosen).toBeDefined()
    await host.identifyAccounts([chosen!.connection_ref as string])
    const state = await core.state()
    await core.select(state.selection_revision as string, {
      kind: "subscription",
      connection_ref: chosen!.connection_ref as string,
      model: "gpt-5.6-sol",
    })
    const session = await host.createSession("native config directory entry")
    const start = upstream.wire.length
    await host.prompt(session.id, "native directory entry first turn")
    await host.wait(session.id).catch(() => undefined)
    await Bun.sleep(300)
    const sends = upstream.wire.slice(start).filter((entry) => entry.server === "subscription")
    expect(sends.length).toBeGreaterThanOrEqual(1)
    expect(sends[0].path).toBe("/backend-api/codex/responses")
    expect(sends[0].authorizationKind).toBe("oauth-access")

    writeEvidence("30-native-directory-entry.json", {
      result: "PASS",
      required: true,
      target: "native.config.directory",
      nativeConfigEntry: {
        pluginPackage: pathToFileURL(resourceDir).href,
        providerPackage: pathToFileURL(join(resourceDir, "managed-provider.mjs")).href,
        hasOptions: true,
        hasProviderFragment: true,
      },
      productPluginState: product?.state?.status,
      productInstances: await host.productInstances(),
      productSource: product?.source,
      managedModels: managed.map((item: { id: string }) => item.id),
      realRequest: {
        subscriptionSends: sends.length,
        path: sends[0].path,
        authorizationKind: sends[0].authorizationKind,
        accountHeader: sends[0].accountHeader,
        bodyDigest: sends[0].bodyDigest,
      },
      note:
        "This uses the exact Native fragment shape: plugin package is a directory file URL (no index.mjs) and the provider package is managed-provider.mjs. The fixed 2.4.2 loader resolves package exports/index.mjs.",
      leafTraps: leafTrapCount(),
      network: envNetwork(),
    })
  })

  test("negative regression: a legacy file://.../index.mjs plugin entry is dropped by the fixed loader", async () => {
    const resourceDir = process.env.MR_MANAGED_RESOURCE_DIR ?? ""
    const entry = pathToFileURL(join(resourceDir, "index.mjs")).href
    const root = (process.env.MR_MANAGED_OPENCODE_SRC ?? "").replace(/\/$/, "")
    const { create } = await import(`${root}/packages/sdk/src/opencode.ts`)
    legacyHost = await create({
      config: {
        directory: paths.project,
        project: false,
        claude: false,
        content: JSON.stringify({
          plugins: [
            {
              package: entry,
              options: {
                pairing_root: join(paths.pairingRoot, "unused"),
                capability_file: join(paths.pairingRoot, "unused-capability.json"),
                scope_id: "0".repeat(32),
                instance_id: "config-entry-probe",
                location: paths.project,
                epoch: "1",
              },
            },
          ],
        }),
      },
      models: { fetch: false },
      fs: { filewatcher: false, fff: false },
      pty: { root: join(paths.project, ".pty") },
      database: { path: paths.db },
      app: { name: "managed-config-entry", version: "2.4.2", channel: "verify" },
      log: { level: "debug", emit: (value: unknown) => appendLog("host.log", `${JSON.stringify(value)}\n`) },
    })
    await Bun.sleep(600)
    const listing = await legacyHost.plugin.list()
    const product = listing.data.find((item: { id: string }) => item.id === "modelrouter.managed-accounts")
    expect(product).toBeUndefined()
    writeEvidence("31-legacy-file-entry.json", {
      result: "PASS_NEGATIVE_REGRESSION",
      required: false,
      target: "negative.legacy-file-entry",
      nativeConfigEntry: entry,
      fixedLoaderRule:
        "packages/core/src/config/plugin/source.ts scan(): configured plugin path must be a directory",
      observedPluginInventory: listing.data.map((item: { id: string; state?: { status?: string } }) => ({
        id: item.id,
        status: item.state?.status,
      })),
      productActive: product?.state?.status === "active",
      note:
        "Historical negative edge only. The current Native patch writes the directory URL; this test keeps the old file-entry failure from being silently hidden.",
      leafTraps: leafTrapCount(),
      network: envNetwork(),
    })
  })
})
