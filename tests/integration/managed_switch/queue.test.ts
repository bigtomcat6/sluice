import "./env"
import "./guard"
import { afterAll, beforeAll, describe, expect, test } from "bun:test"
import { leafTrapCount, networkState, paths, readHostLog, readIntents, writeEvidence } from "./env"
import { configureCanonicalUpstream } from "./guard"
import { startFakeUpstreams, type WireEntry } from "./upstream"
import { startCore, type Core } from "./core"
import { bootHost, type HostBundle } from "./host"

let upstream: ReturnType<typeof startFakeUpstreams>
let core: Core
let host: HostBundle
let ref = ""

beforeAll(async () => {
  upstream = startFakeUpstreams("portable-tool")
  configureCanonicalUpstream(upstream.origin)
  core = await startCore({
    binary: process.env.MR_MANAGED_ROUTER_BIN ?? "",
    upstreamOrigin: upstream.origin,
    instance: "managed-queue-acceptance",
    location: paths.project,
    epoch: "1",
  })
  host = await bootHost({
    core,
    resourceDir: process.env.MR_MANAGED_RESOURCE_DIR ?? "",
    opencodeSrc: process.env.MR_MANAGED_OPENCODE_SRC ?? "",
  })
  await host.connectMethod("chatgpt-browser", "synthetic-chatgpt-browser")
  const catalog = (await host.listAccounts()).catalog as Array<Record<string, unknown>>
  ref = catalog.find((entry) => String(entry.label).includes("chatgpt-browser"))!.connection_ref as string
  await host.identifyAccounts([ref])
})

afterAll(async () => {
  await host?.close().catch(() => undefined)
  await core?.stop().catch(() => undefined)
  upstream?.stop()
})

async function select(kind: "subscription" | "api") {
  const state = await core.state()
  return core.select(state.selection_revision as string, kind === "subscription" ? {
    kind, connection_ref: ref, model: "gpt-5.6-sol",
  } : {
    kind, endpoint: "modelresponses", provider: "a", model: "modelresponses", config_revision: core.configRevision,
  })
}

function lastUserText(entry: WireEntry) {
  const users = entry.input.filter((item): item is Record<string, unknown> =>
    typeof item === "object" && item !== null && "role" in item && item.role === "user")
  const content = users.at(-1)?.content
  return typeof content === "string" ? content : Array.isArray(content)
    ? content.map((part) => part.text ?? "").join("") : ""
}

describe("queued A,A,B ordering on the real host", () => {
  for (const from of ["subscription", "api"] as const) {
    const to = from === "subscription" ? "api" : "subscription"
    for (const order of ["select-queue", "queue-select"] as const) {
      test(`${from} A,A then queued ${to} B (${order})`, async () => {
        await select(from)
        const session = await host.createSession(`A,A,B ${from} ${order}`)
        const start = upstream.wire.length
        const gate = upstream.holdNextResponse()
        const aText = `A first tool turn ${from} ${order}`
        const bText = `B queued next turn ${from} ${order}`
        const a = await host.prompt(session.id, aText)
        let b: { id: string }
        let aCurrent: Record<string, unknown> | null
        try {
          const first = await gate.received
          expect(first.server).toBe(from)
          aCurrent = (await core.state()).current as Record<string, unknown> | null
          if (order === "select-queue") {
            await select(to)
            b = await host.prompt(session.id, bText, "queue")
          } else {
            b = await host.prompt(session.id, bText, "queue")
            await select(to)
          }
        } finally {
          gate.release()
        }
        await host.wait(session.id)

        const entries = upstream.wire.slice(start)
        const intents = readIntents().intents.filter((intent) => intent.sessionID === session.id)
        const aIntents = intents.filter((intent) => intent.humanRoot === a.id)
        const bIntents = intents.filter((intent) => intent.humanRoot === b!.id)
        const finalCurrent = (await core.state()).current as Record<string, unknown> | null
        const actualServers = entries.map((entry) => entry.server)
        const actualRoots = entries.map(lastUserText)
        const errors = readHostLog().split("\n").filter((line) => line.includes(session.id) && line.includes("Error:"))
        const portable = entries.slice(1).every((entry) => entry.reasoningItems.length === 0 &&
          entry.messagePhases.every((item) => item.role !== "assistant" || !item.phaseKeyPresent))
        const passed = JSON.stringify(actualServers) === JSON.stringify([from, from, to]) &&
          JSON.stringify(actualRoots) === JSON.stringify([aText, aText, bText]) &&
          entries[1]?.isContinuation === true && entries[2]?.isContinuation === true && portable &&
          aIntents.length === 2 && aIntents.every((intent) => intent.status === "complete" &&
            intent.bindingID === aIntents[0].bindingID && intent.affinity === session.id && intent.targetKind === from) &&
          bIntents.length === 1 && bIntents[0].bindingID !== aIntents[0].bindingID &&
          bIntents[0].affinity === session.id && bIntents[0].targetKind === to &&
          bIntents[0].selectionRevision !== aIntents[0].selectionRevision &&
          aCurrent!.binding_id === aIntents[0].bindingID &&
          aCurrent!.selection_revision === aIntents[0].selectionRevision &&
          finalCurrent?.binding_id === bIntents[0].bindingID &&
          finalCurrent?.selection_revision === bIntents[0].selectionRevision &&
          aCurrent!.session_hash === finalCurrent?.session_hash &&
          aCurrent!.human_root_hash !== finalCurrent?.human_root_hash && errors.length === 0
        const name = from === "subscription" ? "06-queued-aab-subscription-api" : "06b-queued-aab-api-subscription"
        writeEvidence(`${name}${order === "select-queue" ? "" : "-queue-select"}.json`, {
          result: passed ? "PASS" : "BLOCKED_PRODUCT_BUG", required: true,
          target: `queue.aab.${from}-to-${to}${order === "select-queue" ? "" : ".queue-select"}`,
          reason: passed ? undefined : "root_binding_or_portable_tool_sequence_mismatch",
          sessionID: session.id, sameSession: true, freshSessionUsed: false, historyStripped: false,
          queuedDelivery: "queue", selectionQueueOrder: order,
          expectedServers: [from, from, to], actualServers,
          expectedRoots: [aText, aText, bText], actualRoots,
          admittedRootIDs: { A: a.id, B: b!.id }, aCurrent, finalCurrent,
          portableHistoryObserved: portable, intents, observerErrors: errors,
          wire: entries.map((entry) => ({
            server: entry.server, path: entry.path, isContinuation: entry.isContinuation,
            inputTypes: entry.inputTypes, messagePhases: entry.messagePhases, reasoningItems: entry.reasoningItems,
            authorizationDigest: entry.authorizationDigest, bodyDigest: entry.bodyDigest,
          })),
          note: "The first real response is gated at the loopback upstream while selection/queue interleave. Both A sends must retain A's admitted root and binding; B uses the new selection with the full portable tool transcript.",
          leafTraps: leafTrapCount(), network: networkState(),
        })
        expect(passed).toBe(true)
      })
    }
  }
})
