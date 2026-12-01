import "./env"
import "./guard"
import { afterAll, beforeAll, describe, test } from "bun:test"
import { existsSync, readdirSync } from "node:fs"
import { join } from "node:path"
import {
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
let ref = ""
const chosenModel = "gpt-5.6-sol"

beforeAll(async () => {
  upstream = startFakeUpstreams("full-tool")
  configureCanonicalUpstream(upstream.origin)
  core = await startCore({
    binary: process.env.MR_MANAGED_ROUTER_BIN ?? "",
    upstreamOrigin: upstream.origin,
    instance: "managed-observer-acceptance",
    location: paths.project,
    epoch: "1",
  })
  host = await bootHost({
    core,
    resourceDir: process.env.MR_MANAGED_RESOURCE_DIR ?? "",
    opencodeSrc: process.env.MR_MANAGED_OPENCODE_SRC ?? "",
  })
  await host.connectMethod("chatgpt-browser", "synthetic-chatgpt-browser")
  const listed = await host.listAccounts()
  const catalog = listed.catalog as Array<Record<string, unknown>>
  const chosen = catalog.find((entry) => typeof entry.label === "string" && entry.label.includes("chatgpt-browser"))
  ref = chosen!.connection_ref as string
  await host.identifyAccounts([ref])
})

afterAll(async () => {
  await host?.close().catch(() => undefined)
  await core?.stop().catch(() => undefined)
  upstream?.stop()
})

function sessionIntents(sessionID: string) {
  return readIntents().intents.filter((intent) => intent.sessionID === sessionID)
}

function sessionLedger(sessionID: string) {
  return readLedger().records.filter((record) => record.sessionAffinity === sessionID)
}

async function waitLedger(sessionID: string, timeoutMs = 20_000) {
  const deadline = Date.now() + timeoutMs
  let read = readLedger()
  let records = read.records.filter((record) => record.sessionAffinity === sessionID)
  while (records.length === 0 && Date.now() < deadline) {
    await Bun.sleep(20)
    read = readLedger()
    records = read.records.filter((record) => record.sessionAffinity === sessionID)
  }
  return { records, error: read.error }
}

function sessionEvents(sessionID: string) {
  return host.eventTrace.filter((event) => (event.data as Record<string, unknown> | undefined)?.sessionID === sessionID)
}

function sessionHooks(sessionID: string) {
  return host.hookTrace.filter((event) => event.sessionID === sessionID)
}

function sessionErrors(sessionID: string) {
  return readHostLog()
    .split("\n")
    .filter((line) => line.includes(sessionID) && line.includes("ObserverError"))
    .slice(-4)
}

async function selectSubscription() {
  const state = await core.state()
  return core.select(state.selection_revision as string, {
    kind: "subscription",
    connection_ref: ref,
    model: chosenModel,
  })
}

function wireFor(start: number) {
  return upstream.wire.slice(start)
}

describe("managed observer step closure on the real host", () => {
  test("the real public Info path closes a step and writes the ledger at the next user-turn context", async () => {
    await selectSubscription()
    upstream.setMode("reasoning-text")
    const session = await host.createSession("observer user-turn closure")
    const start = upstream.wire.length
    await host.prompt(session.id, "closure first text turn")
    await host.wait(session.id).catch(() => undefined)
    await Bun.sleep(300)
    await host.prompt(session.id, "closure second user turn")
    await host.wait(session.id).catch(() => undefined)
    await Bun.sleep(300)

    const entries = wireFor(start)
    const subscription = entries.filter((entry) => entry.server === "subscription")
    const intents = sessionIntents(session.id)
    const ledger = await waitLedger(session.id, 20_000)
    const ledgerDir = join(paths.pairingRoot, "ledger")
    const ledgerDebug = {
      pairingRoot: paths.pairingRoot,
      ledgerDir,
      exists: existsSync(ledgerDir),
      names: existsSync(ledgerDir) ? readdirSync(ledgerDir) : [],
      direct: readLedger(),
    }
    const errors = sessionErrors(session.id)
    const passed =
      subscription.length >= 2 &&
      intents.some((intent) => intent.status === "complete") &&
      ledger.records.length >= 1
    writeEvidence("04b-observer-user-turn-closure.json", {
      result: passed ? "PASS" : "BLOCKED_PRODUCT_BUG",
      required: true,
      target: "observer.user-turn-closure",
      sessionID: session.id,
      subscriptionSends: subscription.length,
      firstStepClosedAtNextUserTurn: intents.some((intent) => intent.status === "complete"),
      ledgerRecords: ledger.records.length,
      ledgerError: ledger.error,
      ledgerDebug,
      intents,
      observerErrors: errors,
      persisted: {
        firstAssistant: intents.find((intent) => intent.status === "complete")?.step,
      },
      note:
        "The real public session.step.ended assistant ID + ctx.session.context Info + bridge response digest close the step and write the ledger at the next user-turn context. This is the same projection used by tool continuation.",
      leafTraps: leafTrapCount(),
      network: envNetwork(),
    })
    if (!passed)
      throw new Error(
        `BLOCKED_PRODUCT_BUG: observer did not close at the next user turn; intents=${JSON.stringify(intents)}, ledger=${ledger.records.length}, ledgerError=${ledger.error}`,
      )
  })

  test("tool continuation waits for the real prior step and closes it before the second send", async () => {
    await selectSubscription()
    upstream.setMode("full-tool")
    const session = await host.createSession("observer tool continuation")
    const start = upstream.wire.length
    await host.prompt(session.id, "observer first tool turn")
    await host.wait(session.id).catch(() => undefined)
    await Bun.sleep(400)

    const entries = wireFor(start)
    const subscription = entries.filter((entry) => entry.server === "subscription")
    const intents = sessionIntents(session.id)
    const ledger = sessionLedger(session.id)
    const events = sessionEvents(session.id)
    const hooks = sessionHooks(session.id)
    const errors = sessionErrors(session.id)
    const contextHook = hooks.find((hook) => hook.hook === "context")
    const stepEnded = events.find((event) => event.type === "session.step.ended")
    const passed = subscription.length === 2 && subscription[1]?.isContinuation === true &&
      intents.some((intent) => intent.status === "complete") && ledger.length >= 1 && errors.length === 0
    writeEvidence("04-observer-tool-continuation.json", {
      result: passed ? "PASS" : "BLOCKED_PRODUCT_BUG",
      required: true,
      target: "observer.tool-continuation",
      reason: passed ? undefined : "prior_step_not_closed_before_continuation",
      sessionID: session.id,
      actualSubscriptionSends: subscription.length,
      expectedSubscriptionSends: 2,
      intents,
      ledgerRecords: ledger.length,
      observerErrors: errors,
      publicOrder: {
        contextHookAt: contextHook?.at,
        contextMessages: contextHook?.messages,
        stepEndedReceivedAt: stepEnded?.receivedAt,
        hookOrder: hooks.map((hook) => ({ hook: hook.hook, at: hook.at })),
        eventOrder: events.map((event) => ({
          type: event.type,
          receivedAt: event.receivedAt,
          assistantMessageID: (event.data as Record<string, unknown> | undefined)?.assistantMessageID,
        })),
      },
      note: "The next context must wait for public step delivery and verified durable closure, without changing the public messages or weakening the one-open-intent send gate.",
      leafTraps: leafTrapCount(),
      network: envNetwork(),
    })
    if (!passed) throw new Error(
      `BLOCKED_PRODUCT_BUG: required observer.tool-continuation is not met; actual subscription sends=${subscription.length}, intents=${JSON.stringify(intents)}, errors=${JSON.stringify(errors)}`,
    )
  })
})
