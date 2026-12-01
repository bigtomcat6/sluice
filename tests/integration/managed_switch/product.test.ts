import "./env"
import "./guard"
import { afterAll, beforeAll, describe, expect, test } from "bun:test"
import {
  hostLogHas,
  leafTrapCount,
  networkState as envNetwork,
  paths,
  readHostLog,
  readIntents,
  readLedger,
  writeEvidence,
} from "./env"
import { configureCanonicalUpstream, networkState as netState } from "./guard"
import { startFakeUpstreams } from "./upstream"
import { startCore, type Core } from "./core"
import { bootHost, type HostBundle } from "./host"

let upstream: ReturnType<typeof startFakeUpstreams>
let core: Core
let host: HostBundle
let bootError: unknown
const refsByMethod: Record<string, string> = {}
const chosenModel = "gpt-5.6-sol"
const methods = ["chatgpt-token-sharing", "chatgpt-browser", "chatgpt-headless"]
const instance = "managed-acceptance"
const epoch = "1"

beforeAll(async () => {
  upstream = startFakeUpstreams()
  configureCanonicalUpstream(upstream.origin)
  core = await startCore({
    binary: process.env.MR_MANAGED_ROUTER_BIN ?? "",
    upstreamOrigin: upstream.origin,
    instance,
    location: paths.project,
    epoch,
  })
  try {
    host = await bootHost({
      core,
      resourceDir: process.env.MR_MANAGED_RESOURCE_DIR ?? "",
      opencodeSrc: process.env.MR_MANAGED_OPENCODE_SRC ?? "",
    })
  } catch (error) {
    bootError = error
  }
})

afterAll(async () => {
  await host?.close().catch(() => undefined)
  await core?.stop().catch(() => undefined)
  upstream?.stop()
})

function sessionEvents(sessionID: string) {
  return host.eventTrace.filter((event) => (event.data as Record<string, unknown> | undefined)?.sessionID === sessionID)
}

function sessionHooks(sessionID: string) {
  return host.hookTrace.filter((event) => event.sessionID === sessionID)
}

function sessionIntents(sessionID: string) {
  return readIntents().intents.filter((intent) => intent.sessionID === sessionID)
}

function sessionLedger(sessionID: string) {
  return readLedger().records.filter((record) => record.sessionAffinity === sessionID)
}

function sessionErrors(sessionID: string) {
  return readHostLog()
    .split("\n")
    .filter((line) => line.includes(sessionID) && line.includes("ObserverError"))
    .slice(-3)
}

function assistantOf(context: unknown[]) {
  return (context as Array<Record<string, unknown>>).find((message) => message.type === "assistant")
}

function partsOf(assistant: Record<string, unknown> | undefined) {
  return Array.isArray(assistant?.content) ? (assistant!.content as Array<Record<string, unknown>>) : []
}

function wireSummary(entries: ReturnType<typeof startFakeUpstreams>["wire"]) {
  return entries.map((entry) => ({
    server: entry.server,
    path: entry.path,
    method: entry.method,
    authorizationKind: entry.authorizationKind,
    authorizationDigest: entry.authorizationDigest,
    accountHeader: entry.accountHeader,
    sessionHeader: entry.sessionHeader,
    isContinuation: entry.isContinuation,
    inputTypes: entry.inputTypes,
    messagePhases: entry.messagePhases,
    reasoningItems: entry.reasoningItems,
    bodyDigest: entry.bodyDigest,
    input: entry.input,
  }))
}

async function selectSubscription(ref: string) {
  const state = await core.state()
  const selected = await core.select(state.selection_revision as string, {
    kind: "subscription",
    connection_ref: ref,
    model: chosenModel,
  })
  return selected.pending
}

async function selectApi() {
  const state = await core.state()
  const selected = await core.select(state.selection_revision as string, {
    kind: "api",
    endpoint: "modelresponses",
    provider: "a",
    model: "modelresponses",
    config_revision: core.configRevision,
  })
  return selected.pending
}

describe("managed product full host", () => {
  test("single product implementation activates with real persistent KV and startup resolves no credential", async () => {
    if (bootError) throw bootError
    const inventory = await host.pluginInventory()
    const product = inventory.find((item) => item.id === host.productPluginID)
    expect(product?.state?.status).toBe("active")
    expect(await host.productInstances()).toBe(1)
    const models = await host.host.model.list({})
    const managed = models.data.filter((item: { providerID: string }) => item.providerID === "modelrouter-managed")
    expect(managed.map((item: { id: string }) => item.id)).toContain("modelresponses")

    const state = await core.state()
    expect(state.status).toBe("active")
    expect(state.catalog).toEqual([])
    const listed = await host.listAccounts()
    expect(Array.isArray(listed.catalog)).toBe(true)
    expect((listed.catalog as unknown[]).length).toBe(0)
    expect(host.issuerStats.authorize).toBe(0)
    expect(host.issuerStats.refresh).toBe(0)
    expect(readIntents().error).toBeUndefined()
    expect(leafTrapCount()).toBe(0)
    expect(netState().violations).toEqual([])

    writeEvidence("01-startup.json", {
      result: "PASS",
      required: true,
      target: "host.single-product",
      productPluginID: host.productPluginID,
      productInstances: await host.productInstances(),
      productPluginState: product?.state?.status,
      productSource: product?.source,
      managedModels: managed.map((item: { id: string }) => item.id),
      storage: {
        kind: "real fixed-host plugin KV (ctx.storage) backed by SQLite",
        database: paths.db,
        intentScanError: readIntents().error,
        initialIntentCount: readIntents().intents.length,
      },
      coreScope: {
        scopeID: core.scopeID,
        epoch: core.epoch,
        status: state.status,
        catalog: state.catalog,
      },
      leafTraps: leafTrapCount(),
      network: envNetwork(),
    })
  })

  test("public OAuth connect/complete/resolve identifies only the chosen opaque ref and publishes a safe catalog", async () => {
    if (bootError) throw bootError
    for (const methodID of methods) await host.connectMethod(methodID, `synthetic-${methodID}`)

    const listed = await host.listAccounts()
    const catalog = listed.catalog as Array<Record<string, unknown>>
    expect(catalog.length).toBeGreaterThanOrEqual(3)
    expect(catalog.every((entry) => entry.method === "unknown" && entry.status === "unknown")).toBe(true)
    expect(catalog.every((entry) => typeof entry.connection_ref === "string")).toBe(true)
    for (const methodID of methods) {
      const entry = catalog.find(
        (item) => typeof item.label === "string" && item.label.includes(methodID),
      )
      expect(entry).toBeDefined()
      refsByMethod[methodID] = entry!.connection_ref as string
    }

    host.issuerStats.refresh = 0
    const identified = await host.identifyAccounts([refsByMethod["chatgpt-browser"]])
    const identifyRefreshes = host.issuerStats.refresh
    const identifiedCatalog = identified.catalog as Array<Record<string, unknown>>
    expect(identifiedCatalog.length).toBe(1)
    expect(identifiedCatalog[0].method).toBe("chatgpt-browser")
    expect(identifiedCatalog[0].status).toBe("available")
    expect(host.issuerStats.authorize).toBe(3)
    expect(identifyRefreshes).toBeGreaterThanOrEqual(1)

    const state = await core.state()
    const coreCatalog = state.catalog as Array<Record<string, unknown>>
    expect(coreCatalog.length).toBe(1)
    expect(coreCatalog[0].connection_ref).toBe(refsByMethod["chatgpt-browser"])
    expect(coreCatalog[0].method).toBe("chatgpt-browser")
    expect(coreCatalog[0].status).toBe("available")
    const text = JSON.stringify(state)
    expect(text).not.toContain("access-first")
    expect(text).not.toContain("refresh-first")
    expect(text).not.toContain("acct-chatgpt")
    expect(text).not.toContain("chatgpt.tokens.use.direct")

    writeEvidence("02-identify.json", {
      result: "PASS",
      required: true,
      target: "oauth.three-methods-identify",
      methods,
      listed: catalog.map((entry) => ({
        connection_ref: entry.connection_ref,
        label: entry.label,
        method: entry.method,
        status: entry.status,
      })),
      identified: identifiedCatalog,
      coreCatalog,
      secretTextAbsent: true,
      issuerStats: { ...host.issuerStats, identifyRefreshes },
      refreshPath:
        "real public ctx.integration.connection.resolve with synthetic issuer refresh; not a fixture resolver",
      leafTraps: leafTrapCount(),
      network: envNetwork(),
    })
  })

  test("same-target tool continuation closes the real step for all three methods", async () => {
    if (bootError) throw bootError
    const results: Array<Record<string, unknown>> = []
    for (const methodID of methods) {
      const ref = refsByMethod[methodID]
      await host.identifyAccounts([ref])
      await selectSubscription(ref)
      upstream.setMode("full-tool")
      const session = await host.createSession(`method ${methodID}`)
      const start = upstream.wire.length
      const firstRoot = await host.prompt(session.id, `first managed turn ${methodID}`)
      await host.wait(session.id).catch(() => undefined)
      const nextRoot = await host.prompt(session.id, `next same-account user turn ${methodID}`)
      await host.wait(session.id)

      const entries = upstream.wire.slice(start)
      const subscription = entries.filter((entry) => entry.server === "subscription")
      const context = (await host.context(session.id)) as Array<Record<string, unknown>>
      const assistant = assistantOf(context)
      const parts = partsOf(assistant)
      const textPart = parts.find((part) => part.type === "text")
      const reasoningPart = parts.find((part) => part.type === "reasoning")
      const toolPart = parts.find((part) => part.type === "tool")
      const intents = sessionIntents(session.id)
      const ledger = sessionLedger(session.id)
      const errors = sessionErrors(session.id)
      const hooks = sessionHooks(session.id)
      const events = sessionEvents(session.id)

      const phaseNative = (textPart?.native ?? undefined) as Record<string, unknown> | undefined
      const reasoningNative = (reasoningPart?.native ?? undefined) as Record<string, unknown> | undefined
      const firstSend = subscription[0]
      const secondSend = subscription[1]
      const nextUserSend = subscription[2]
      const firstWirePhase = firstSend?.messagePhases.find((item) => item.role === "assistant")
      const secondWirePhase = secondSend?.messagePhases.find((item) => item.role === "assistant")
      const secondWireReasoning = secondSend?.reasoningItems[0]
      const closed = intents.some((intent) => intent.status === "complete")
      const firstIntents = intents.filter((intent) => intent.humanRoot === firstRoot.id)
      const nextIntents = intents.filter((intent) => intent.humanRoot === nextRoot.id)
      const nextUserNullPhase = nextUserSend?.messagePhases.some((item) =>
        item.role === "assistant" && item.phaseKeyPresent && item.phase === null)
      const passed =
        subscription.length === 3 &&
        secondSend?.isContinuation === true &&
        phaseNative?.phase === "commentary" &&
        reasoningNative?.reasoningEncryptedContent === "enc-1" &&
        secondWirePhase?.phase === "commentary" && secondWireReasoning?.encrypted === "enc-1" &&
        nextUserNullPhase && nextUserSend?.reasoningItems[0]?.encrypted === "enc-1" &&
        new Set(subscription.map((entry) => entry.authorizationDigest)).size === 1 &&
        firstIntents.length === 2 && firstIntents.every((intent) => intent.status === "complete" &&
          intent.bindingID === firstIntents[0].bindingID && intent.affinity === session.id) &&
        nextIntents.length === 1 && nextIntents[0].bindingID !== firstIntents[0].bindingID &&
        closed && ledger.length >= 2 && errors.length === 0
      const record = {
        methodID,
        sessionID: session.id,
        passed,
        subscriptionSends: subscription.length,
        firstSend: firstSend
          ? {
              path: firstSend.path,
              authorizationKind: firstSend.authorizationKind,
              accountHeader: firstSend.accountHeader,
              originator: firstSend.originator,
              codexHeader: firstSend.codexHeader,
              bodyDigest: firstSend.bodyDigest,
            }
          : null,
        secondSend: secondSend
          ? {
              path: secondSend.path,
              isContinuation: secondSend.isContinuation,
              inputTypes: secondSend.inputTypes,
              messagePhases: secondSend.messagePhases,
              reasoningItems: secondSend.reasoningItems,
              bodyDigest: secondSend.bodyDigest,
            }
          : null,
        nextUserSend: nextUserSend ? {
          path: nextUserSend.path, messagePhases: nextUserSend.messagePhases,
          reasoningItems: nextUserSend.reasoningItems, bodyDigest: nextUserSend.bodyDigest,
        } : null,
        admittedRootIDs: { first: firstRoot.id, nextUser: nextRoot.id },
        nextUserNullPhase,
        persisted: {
          assistantID: assistant?.id,
          finish: assistant?.finish,
          phaseNative,
          reasoningNative,
          toolNative: (toolPart?.native ?? undefined) as Record<string, unknown> | undefined,
        },
        exactPhaseComparison: {
          persistedPhaseKeyPresent: phaseNative !== undefined && Object.hasOwn(phaseNative, "phase"),
          persistedPhase: phaseNative?.phase,
          nextWirePhaseKeyPresent: secondWirePhase?.phaseKeyPresent,
          nextWirePhase: secondWirePhase?.phase,
          persistedReasoningEncryptedPresent:
            reasoningNative !== undefined && Object.hasOwn(reasoningNative, "reasoningEncryptedContent"),
          persistedReasoningEncrypted: reasoningNative?.reasoningEncryptedContent,
          nextWireReasoningEncryptedKeyPresent: secondWireReasoning?.encryptedKeyPresent,
          nextWireReasoningEncrypted: secondWireReasoning?.encrypted,
        },
        intents,
        ledgerRecords: ledger.length,
        eventOrder: [...events.map((event) => event.type), ...hooks.map((hook) => hook.hook)],
        publicHookOrder: hooks,
        observerErrors: errors,
        expected: {
          subscriptionSends: 3,
          secondSendContinuation: true,
          phase: "commentary",
          reasoningEncrypted: "enc-1",
          intentStatus: "complete",
          ledgerRecords: 2,
        },
        note:
          "The tool continuation retains the first root/binding/credential, then the next same-account user root creates a fresh binding. Commentary, encrypted reasoning and the second answer's legal null phase are replayed exactly.",
        leafTraps: leafTrapCount(),
        network: envNetwork(),
      }
      results.push(record)
      writeEvidence(`03-method-${methodID}.json`, {
        result: passed ? "PASS" : "BLOCKED_PRODUCT_BUG",
        required: true,
        target: `subscription.method.${methodID}.tool-continuation`,
        reason: passed ? undefined : "observer_intent_open_before_tool_continuation",
        ...record,
      })
    }
    const failed = results.filter((result) => result.passed !== true)
    if (failed.length > 0)
      throw new Error(
        `BLOCKED_PRODUCT_BUG: tool continuation did not close for ${failed.map((item) => item.methodID).join(", ")}; actual sends=${JSON.stringify(
          failed.map((item) => ({ method: item.methodID, sends: item.subscriptionSends, intents: item.intents })),
        )}`,
      )
  })

  test("API target uses the default Responses data edge and its portable tool continuation", async () => {
    if (bootError) throw bootError
    await selectApi()
    upstream.setMode("portable-tool")
    const session = await host.createSession("managed api")
    const start = upstream.wire.length
    await host.prompt(session.id, "api managed turn")
    await host.wait(session.id).catch(() => undefined)
    await Bun.sleep(300)
    const entries = upstream.wire.slice(start)
    const apiWire = entries.filter((entry) => entry.server === "api")
    const intents = sessionIntents(session.id)
    const ledger = sessionLedger(session.id)
    const errors = sessionErrors(session.id)
    const context = (await host.context(session.id)) as Array<Record<string, unknown>>
    const assistant = assistantOf(context)
    const parts = partsOf(assistant)
    const textPart = parts.find((part) => part.type === "text")
    const reasoningPart = parts.find((part) => part.type === "reasoning")
    const first = apiWire[0]
    const second = apiWire[1]
    const noChatFallback = apiWire.every((entry) => entry.path === "/v1/responses")
    const closed = intents.some((intent) => intent.status === "complete")
    const passed =
      apiWire.length >= 2 &&
      second?.isContinuation === true &&
      first?.path === "/v1/responses" &&
      second?.path === "/v1/responses" &&
      noChatFallback &&
      closed
    writeEvidence("05-api-default-responses.json", {
      result: passed ? "PASS" : "BLOCKED_PRODUCT_BUG",
      required: true,
      target: "api.default-responses.tool-continuation",
      reason: passed ? undefined : "observer_intent_open_before_api_tool_continuation",
      sessionID: session.id,
      apiSends: apiWire.length,
      firstSend: first
        ? {
            path: first.path,
            authorizationKind: first.authorizationKind,
            model: first.model,
            bodyHasStreamTrue: first.body.includes('"stream":true'),
            bodyDigest: first.bodyDigest,
          }
        : null,
      secondSend: second
        ? { path: second.path, authorizationKind: second.authorizationKind, bodyDigest: second.bodyDigest }
        : null,
      noChatFallback,
      defaultResponsesOnly: noChatFallback,
      persisted: {
        assistantID: assistant?.id,
        finish: assistant?.finish,
        phaseNative: (textPart?.native ?? undefined) as Record<string, unknown> | undefined,
        reasoningNative: (reasoningPart?.native ?? undefined) as Record<string, unknown> | undefined,
      },
      intents,
      ledgerRecords: ledger.length,
      observerErrors: errors,
      expected: { apiSends: 2, paths: ["/v1/responses", "/v1/responses"], intentStatus: "complete" },
      leafTraps: leafTrapCount(),
      network: envNetwork(),
    })
    if (!passed)
      throw new Error(
        `BLOCKED_PRODUCT_BUG: API tool continuation did not send; actual sends=${apiWire.length}, intents=${JSON.stringify(intents)}`,
      )
  })

  test("no leaf trap and no non-loopback network violation in the whole product run", () => {
    expect(leafTrapCount()).toBe(0)
    expect(netState().violations).toEqual([])
    writeEvidence("08-network-leaf.json", {
      result: "PASS",
      required: true,
      target: "safety.leaf-and-network",
      leafTraps: leafTrapCount(),
      network: envNetwork(),
      hostLogHasIntentOpen: hostLogHas("intent_open"),
    })
  })
})
