import "./env"
import "./guard"
import { chmodSync, lstatSync, readFileSync, readdirSync, unlinkSync, writeFileSync } from "node:fs"
import { join } from "node:path"
import { afterAll, beforeAll, describe, expect, test } from "bun:test"
import {
  ledgerRoot,
  leafTrapCount,
  networkState as envNetwork,
  paths,
  readHostLog,
  readIntents,
  readLedger,
  writeEvidence,
} from "./env"
import { configureCanonicalUpstream, networkState as netState } from "./guard"
import { startFakeUpstreams, type WireEntry } from "./upstream"
import { startCore, type Core } from "./core"
import { bootHost, type HostBundle } from "./host"

const chosenModel = "gpt-5.6-sol"
const methodID = "chatgpt-token-sharing"

let upstream: ReturnType<typeof startFakeUpstreams>
let core: Core
let host: HostBundle
let refA = ""
let refB = ""
let genA = 0
let genB = 0

type Message = Record<string, unknown>

function digestOf(value: string) {
  return new Bun.CryptoHasher("sha256").update(value).digest("hex")
}

function bearerDigest(generation: number) {
  return digestOf(`Bearer access-refreshed-${methodID}-${generation}`)
}

async function refByLabel(label: string) {
  const catalog = (await host.listAccounts()).catalog as Array<Record<string, unknown>>
  const entry = catalog.find((item) => item.label === label)
  if (!entry || typeof entry.connection_ref !== "string") throw new Error(`catalog entry ${label} is missing`)
  return entry.connection_ref
}

async function selectSubscription(ref: string) {
  const state = await core.state()
  return core.select(state.selection_revision as string, {
    kind: "subscription",
    connection_ref: ref,
    model: chosenModel,
  })
}

async function selectApi() {
  const state = await core.state()
  return core.select(state.selection_revision as string, {
    kind: "api",
    endpoint: "modelresponses",
    provider: "a",
    model: "modelresponses",
    config_revision: core.configRevision,
  })
}

async function settle(sessionID: string) {
  await Promise.race([
    host.wait(sessionID).catch(() => undefined),
    Bun.sleep(5_000),
  ])
  await Bun.sleep(100)
}

async function waitForHeldResponse(gate: { received: Promise<WireEntry> }, timeoutMs = 5_000) {
  const result = await Promise.race([
    gate.received.then((entry) => ({ entry })),
    Bun.sleep(timeoutMs).then(() => ({ entry: undefined })),
  ])
  return result.entry
}

function sessionIntents(sessionID: string) {
  return readIntents().intents.filter((intent) => intent.sessionID === sessionID)
}

function sessionLedger(sessionID: string) {
  return readLedger().records.filter((record) => record.sessionAffinity === sessionID)
}

function failureInfo(sessionIDs: string[]) {
  const lines = readHostLog().split("\n")
  const relevant = lines.filter((line) => sessionIDs.some((id) => id.length > 0 && line.includes(id)))
  const signatures = [
    "history_incompatible",
    "cannot replay an OpenAI message phase",
    "cannot replay provider reasoning",
    "target-bound history requires a private provenance record",
    "provenance digest does not match",
    "provenance credential identity changed",
    "provenance target",
    "ledger entry is invalid",
    "provenance record is not valid JSON",
  ].filter((signature) => relevant.some((line) => line.includes(signature)))
  const errors = relevant
    .filter(
      (line) =>
        line.includes("ManagedSwitchError") || line.includes("ObserverError") || line.includes("Error:"),
    )
    .slice(-4)
  return {
    oldProducerRed: signatures.length > 0,
    oldProducerSignatures: signatures,
    hostLogErrors: errors.map((line) => line.slice(0, 600)),
  }
}

function inputItems(entry: WireEntry) {
  return entry.input as Array<Record<string, unknown>>
}

function textOf(item: Record<string, unknown>) {
  if (item.type !== "message") return ""
  const content = Array.isArray(item.content) ? item.content : []
  return content.map((part) => String((part as Record<string, unknown>).text ?? "")).join("")
}

function userTexts(entry: WireEntry) {
  return inputItems(entry)
    .filter((item) => item.type === "message" && item.role === "user")
    .map(textOf)
}

function assistantTexts(entry: WireEntry) {
  return inputItems(entry)
    .filter((item) => item.type === "message" && item.role === "assistant")
    .map(textOf)
}

function lastUserText(entry: WireEntry) {
  return userTexts(entry).at(-1) ?? ""
}

function callsOf(entry: WireEntry) {
  return inputItems(entry).filter((item) => item.type === "function_call")
}

function outputsOf(entry: WireEntry) {
  return inputItems(entry).filter((item) => item.type === "function_call_output")
}

function hasPhase(entry: WireEntry) {
  return inputItems(entry).some((item) => item.type === "message" && Object.hasOwn(item, "phase"))
}

function encryptedKeys(entry: WireEntry) {
  return inputItems(entry).filter((item) => Object.hasOwn(item, "encrypted_content")).length
}

function itemIds(entry: WireEntry) {
  return inputItems(entry).flatMap((item) => (typeof item.id === "string" ? [item.id] : []))
}

function segments(entry: WireEntry) {
  const out: Array<{ kind: string; role?: string; value?: string }> = []
  for (const item of inputItems(entry)) {
    if (item.type === "message") {
      const content = Array.isArray(item.content) ? item.content : []
      for (const part of content)
        out.push({
          kind: "text",
          role: String(item.role ?? ""),
          value: String((part as Record<string, unknown>).text ?? ""),
        })
    } else if (item.type === "function_call") out.push({ kind: "call", value: String(item.call_id ?? "") })
    else if (item.type === "function_call_output")
      out.push({ kind: "output", value: String(item.call_id ?? "") })
    else out.push({ kind: String(item.type) })
  }
  return out
}

function segmentIndex(entry: WireEntry, predicate: (segment: { kind: string; role?: string; value?: string }) => boolean) {
  return segments(entry).findIndex(predicate)
}

function markerFor(text: string) {
  return `【历史 reasoning/summary（原文）】\n${text}\n【历史 reasoning/summary 结束】`
}

function partsOf(message: Message | undefined) {
  return Array.isArray(message?.content) ? (message!.content as Array<Record<string, unknown>>) : []
}

function nativeOf(part: Record<string, unknown> | undefined) {
  return (part?.native ?? {}) as Record<string, unknown>
}

function assistantWithTool(context: Message[]) {
  return context.find(
    (message) => message.type === "assistant" && partsOf(message).some((part) => part.type === "tool"),
  )
}

function textOfAssistant(message: Message | undefined) {
  return partsOf(message)
    .filter((part) => part.type === "text")
    .map((part) => String(part.text ?? ""))
    .join("")
}

function oldState(context: Message[]) {
  const assistant = assistantWithTool(context)
  if (!assistant) throw new Error("no persisted assistant tool step")
  const parts = partsOf(assistant)
  const reasoning = parts.find((part) => part.type === "reasoning")
  const text = parts.find((part) => part.type === "text")
  const tool = parts.find((part) => part.type === "tool")
  if (!reasoning || !text || !tool) throw new Error("the persisted assistant tool step is incomplete")
  const finalAnswer = context
    .filter((message) => message.type === "assistant" && !partsOf(message).some((part) => part.type === "tool"))
    .map(textOfAssistant)
    .join("")
  return {
    assistantID: String(assistant.id),
    assistant,
    reasoningText: String(reasoning.text),
    textText: String(text.text),
    callID: String(tool.id),
    finalAnswer,
    itemIDs: [nativeOf(reasoning).itemId, nativeOf(text).itemId, nativeOf(tool).itemId].filter(
      (value): value is string => typeof value === "string",
    ),
    encrypted: String(nativeOf(reasoning).reasoningEncryptedContent ?? ""),
    phase: nativeOf(text).phase,
    reasoningNative: nativeOf(reasoning),
    textNative: nativeOf(text),
    toolNative: nativeOf(tool),
  }
}

function expectNoOldBackendState(entry: WireEntry, old: ReturnType<typeof oldState>) {
  expect(entry.reasoningItems.length).toBe(0)
  expect(hasPhase(entry)).toBe(false)
  expect(encryptedKeys(entry)).toBe(0)
  expect(entry.body.includes(old.encrypted)).toBe(false)
  for (const id of old.itemIDs) expect(entry.body.includes(id)).toBe(false)
}

function expectToolSequence(
  entry: WireEntry,
  old: ReturnType<typeof oldState>,
  expected: { name: string; input: unknown; output: string },
) {
  const call = callsOf(entry).find((item) => item.call_id === old.callID)
  expect(call).toBeDefined()
  expect(call?.name).toBe(expected.name)
  expect(JSON.parse(String(call?.arguments))).toEqual(expected.input)
  expect(Object.hasOwn(call!, "id")).toBe(false)
  const output = outputsOf(entry).find((item) => item.call_id === old.callID)
  expect(output).toBeDefined()
  expect(output?.output).toBe(expected.output)
  const callIndex = segmentIndex(entry, (segment) => segment.kind === "call" && segment.value === old.callID)
  const outputIndex = segmentIndex(entry, (segment) => segment.kind === "output" && segment.value === old.callID)
  expect(callIndex).toBeGreaterThanOrEqual(0)
  expect(outputIndex).toBeGreaterThan(callIndex)
}

function ledgerFilesFor(sessionID: string) {
  try {
    return readdirSync(ledgerRoot)
      .filter((name) => name.endsWith(".json"))
      .flatMap((name) => {
        const path = join(ledgerRoot, name)
        try {
          const record = JSON.parse(readFileSync(path, "utf8")) as Record<string, unknown>
          return record.sessionAffinity === sessionID ? [{ name, path }] : []
        } catch {
          return []
        }
      })
  } catch {
    return []
  }
}

function assertPrivateLedger(path: string) {
  const info = lstatSync(path)
  expect(info.isFile()).toBe(true)
  expect(info.mode & 0o777).toBe(0o600)
}

beforeAll(async () => {
  upstream = startFakeUpstreams("full-tool")
  configureCanonicalUpstream(upstream.origin)
  core = await startCore({
    binary: process.env.MR_MANAGED_ROUTER_BIN ?? "",
    upstreamOrigin: upstream.origin,
    instance: "managed-history-acceptance",
    location: paths.project,
    epoch: "1",
  })
  host = await bootHost({
    core,
    resourceDir: process.env.MR_MANAGED_RESOURCE_DIR ?? "",
    opencodeSrc: process.env.MR_MANAGED_OPENCODE_SRC ?? "",
  })
  await host.connectMethod(methodID, "history-account-a")
  await host.connectMethod(methodID, "history-account-b")
  refA = await refByLabel("history-account-a")
  refB = await refByLabel("history-account-b")
  await host.identifyAccounts([refA, refB])
  const generations = host.issuerControl.generations()
  genA = generations - 1
  genB = generations
})

afterAll(async () => {
  await host?.close().catch(() => undefined)
  await core?.stop().catch(() => undefined)
  upstream?.stop()
})

describe("cross-target history replay on the real host", () => {
  test("subscription A to subscription B rebuilds the complete plaintext and tool history", async () => {
    const details: Record<string, unknown> = {}
    const sessionIDs: string[] = []
    try {
      await host.identifyAccounts([refA, refB])
      await selectSubscription(refA)
      upstream.setMode("full-tool")
      upstream.setTag("a")
      const session = await host.createSession("history sub to sub")
      sessionIDs.push(session.id)
      const start = upstream.wire.length
      await host.prompt(session.id, "A durable tool root")
      await settle(session.id)

      const aEntries = upstream.wire.slice(start).filter((entry) => entry.server === "subscription")
      expect(aEntries.length).toBe(2)
      const before = (await host.context(session.id)) as Message[]
      const old = oldState(before)
      details.a = {
        sends: aEntries.length,
        authorizationDigest: aEntries[0].authorizationDigest,
        encrypted: old.encrypted,
        phase: old.phase,
        callID: old.callID,
      }

      await selectSubscription(refB)
      upstream.setMode("rebuild-tool")
      upstream.setTag("b")
      const bStart = upstream.wire.length
      await host.prompt(session.id, "B new account root")
      await settle(session.id)

      const bEntries = upstream.wire.slice(bStart).filter((entry) => entry.server === "subscription")
      const first = bEntries[0]
      const continuation = bEntries[1]
      expect(bEntries.length).toBe(2)
      expect(first).toBeDefined()
      expect(continuation).toBeDefined()
      expect(first.authorizationDigest).toBe(bearerDigest(genB))
      expect(first.authorizationDigest).not.toBe(aEntries[0].authorizationDigest)

      expectNoOldBackendState(first, old)
      expect(userTexts(first)).toEqual(["A durable tool root", "B new account root"])
      const firstAssistant = assistantTexts(first).join("\n")
      expect(firstAssistant).toContain(markerFor(old.reasoningText))
      expect(firstAssistant).toContain(old.textText)
      expect(firstAssistant).toContain(old.finalAnswer)
      expectToolSequence(first, old, {
        name: "probe_tool",
        input: { text: "tool-input" },
        output: "tool:tool-input",
      })

      const markerIndex = segmentIndex(first, (segment) => String(segment.value).includes(markerFor(old.reasoningText)))
      const textIndex = segmentIndex(first, (segment) => segment.kind === "text" && segment.value === old.textText)
      const callIndex = segmentIndex(first, (segment) => segment.kind === "call" && segment.value === old.callID)
      const outputIndex = segmentIndex(first, (segment) => segment.kind === "output" && segment.value === old.callID)
      const answerIndex = segmentIndex(first, (segment) => String(segment.value).includes(old.finalAnswer))
      const rootIndex = segmentIndex(first, (segment) => segment.value === "B new account root")
      expect(markerIndex).toBeGreaterThanOrEqual(0)
      expect(markerIndex).toBeLessThan(textIndex)
      expect(textIndex).toBeLessThan(callIndex)
      expect(callIndex).toBeLessThan(outputIndex)
      expect(outputIndex).toBeLessThan(answerIndex)
      expect(answerIndex).toBeLessThan(rootIndex)

      expect(continuation.isContinuation).toBe(true)
      expect(continuation.authorizationDigest).toBe(first.authorizationDigest)
      expect(continuation.reasoningItems.length).toBe(1)
      expect(continuation.reasoningItems[0]?.encrypted).toBe("enc-b")
      expect(continuation.body.includes(old.encrypted)).toBe(false)
      for (const id of old.itemIDs) expect(continuation.body.includes(id)).toBe(false)
      const continuationAssistant = assistantTexts(continuation).join("\n")
      expect(continuationAssistant).toContain(markerFor(old.reasoningText))
      expect(continuationAssistant).toContain("working-b")
      const phases = continuation.messagePhases.filter((item) => item.phaseKeyPresent)
      expect(phases.length).toBe(1)
      expect(phases[0]?.phase).toBe("commentary")

      const after = (await host.context(session.id)) as Message[]
      const bAssistant = assistantWithTool(after.slice(before.length))
      expect(bAssistant).toBeDefined()
      const bParts = partsOf(bAssistant)
      const bReasoning = bParts.find((part) => part.type === "reasoning")
      const bTool = bParts.find((part) => part.type === "tool")
      expect(continuation.reasoningItems[0]?.id).toBe(nativeOf(bReasoning).itemId)
      const bCallID = String(bTool?.id)
      const bCall = callsOf(continuation).find((item) => item.call_id === bCallID)
      expect(bCall).toBeDefined()
      expect(bCall?.id).toBe(nativeOf(bTool).itemId)
      expect(outputsOf(continuation).some((item) => item.call_id === bCallID)).toBe(true)

      for (const message of before) {
        const current = after.find((item) => item.id === message.id)
        expect(current).toBeDefined()
        expect(
          JSON.stringify({ id: current?.id, type: current?.type, content: current?.content }),
        ).toBe(JSON.stringify({ id: message.id, type: message.type, content: message.content }))
      }
      expect(after.length).toBeGreaterThan(before.length)
      const oldPersisted = after.find((message) => message.id === old.assistantID)
      expect(nativeOf(partsOf(oldPersisted).find((part) => part.type === "reasoning"))).toEqual(
        old.reasoningNative,
      )
      expect(nativeOf(partsOf(oldPersisted).find((part) => part.type === "text"))).toEqual(old.textNative)

      const records = sessionLedger(session.id)
      const oldRecord = records.find(
        (record) => Array.isArray(record.messageIDs) && record.messageIDs.includes(old.assistantID),
      )
      const bRecord = records.find(
        (record) => Array.isArray(record.messageIDs) && record.messageIDs.includes(String(bAssistant?.id)),
      )
      expect(oldRecord).toBeDefined()
      expect(bRecord).toBeDefined()
      const oldTarget = oldRecord?.target as Record<string, unknown>
      const bTarget = bRecord?.target as Record<string, unknown>
      expect(oldTarget.connectionID).toBe(refA)
      expect(bTarget.connectionID).toBe(refB)
      expect(bTarget.identityDigest).not.toBe(oldTarget.identityDigest)
      expect((bRecord?.messageIDs as string[]).includes(old.assistantID)).toBe(false)
      expect(Number(bRecord?.messageCount)).toBeGreaterThan(Number(oldRecord?.messageCount))

      details.b = {
        sends: bEntries.length,
        authorizationDigest: first.authorizationDigest,
        continuationDigest: continuation.authorizationDigest,
        markerVerbatim: true,
        oldItemIDsAbsent: true,
        oldPhaseAbsent: true,
        callIDPreserved: old.callID,
        newStatePreserved: continuation.reasoningItems[0]?.id === nativeOf(bReasoning).itemId,
        oldTargetConnectionDigest: digestOf(String(oldTarget.connectionID)),
        newTargetConnectionDigest: digestOf(String(bTarget.connectionID)),
        newRecordMessageIDs: bRecord?.messageIDs,
        oldPrefixReusedForNewAccount: (bRecord?.messageIDs as string[]).includes(old.assistantID),
        localContextPreserved: true,
      }
      writeEvidence("40-history-sub-to-sub.json", {
        result: "PASS",
        required: true,
        target: "history.rebuild.subscription-to-subscription",
        ...details,
        note:
          "The same session switches to a second real OAuth subscription account. Prior assistant text is replayed verbatim, reasoning/summary plaintext is wrapped in the fixed marker, call_id is preserved, and no old encrypted reasoning/phase/native item id/response id crosses. The new account's own tool continuation keeps its own native state.",
        leafTraps: leafTrapCount(),
        network: envNetwork(),
      })
    } catch (error) {
      writeEvidence("40-history-sub-to-sub.json", {
        result: "BLOCKED_PRODUCT_BUG",
        required: true,
        target: "history.rebuild.subscription-to-subscription",
        reason: failureInfo(sessionIDs).oldProducerRed
          ? "old_producer_history_incompatible"
          : "new_history_rebuild_not_observed",
        error: String(error).slice(0, 2000),
        ...details,
        ...failureInfo(sessionIDs),
        leafTraps: leafTrapCount(),
        network: envNetwork(),
      })
      throw error
    }
  })

  test("subscription A to API target rebuilds a legal portable request on the default Responses edge", async () => {
    const details: Record<string, unknown> = {}
    const sessionIDs: string[] = []
    try {
      await host.identifyAccounts([refA, refB])
      await selectSubscription(refA)
      upstream.setMode("full-tool")
      upstream.setTag("api-a")
      const session = await host.createSession("history sub to api")
      sessionIDs.push(session.id)
      const start = upstream.wire.length
      await host.prompt(session.id, "A bound tool root")
      await settle(session.id)
      const aEntries = upstream.wire.slice(start).filter((entry) => entry.server === "subscription")
      expect(aEntries.length).toBe(2)
      const before = (await host.context(session.id)) as Message[]
      const old = oldState(before)

      await selectApi()
      upstream.setMode("portable-text")
      upstream.setTag("")
      const apiStart = upstream.wire.length
      await host.prompt(session.id, "API new root")
      await settle(session.id)

      const entries = upstream.wire.slice(apiStart)
      const apiEntries = entries.filter((entry) => entry.server === "api")
      expect(apiEntries.length).toBe(1)
      const first = apiEntries[0]
      expect(first.path).toBe("/v1/responses")
      expect(first.authorizationKind).toBe("router-key")
      expect(entries.every((entry) => entry.path === "/v1/responses")).toBe(true)
      expect(entries.every((entry) => !entry.path.includes("chat/completions"))).toBe(true)

      expectNoOldBackendState(first, old)
      expect(userTexts(first)).toEqual(["A bound tool root", "API new root"])
      const firstAssistant = assistantTexts(first).join("\n")
      expect(firstAssistant).toContain(markerFor(old.reasoningText))
      expect(firstAssistant).toContain(old.textText)
      expect(firstAssistant).toContain(old.finalAnswer)
      expectToolSequence(first, old, {
        name: "probe_tool",
        input: { text: "tool-input" },
        output: "tool:tool-input",
      })

      const lastResponse = host.hookTrace
        .filter((entry) => entry.sessionID === session.id && entry.hook === "http.response")
        .at(-1) as Record<string, unknown> | undefined
      expect(lastResponse?.status).toBe(200)

      const intents = sessionIntents(session.id)
      const apiIntent = intents.find((intent) => intent.targetKind === "api")
      expect(apiIntent).toBeDefined()
      const state = await core.state()
      const current = state.current as Record<string, unknown> | null
      expect(current?.binding_id).toBe(apiIntent?.bindingID)

      const after = (await host.context(session.id)) as Message[]
      for (const message of before) {
        const currentMessage = after.find((item) => item.id === message.id)
        expect(
          JSON.stringify({ id: currentMessage?.id, type: currentMessage?.type, content: currentMessage?.content }),
        ).toBe(JSON.stringify({ id: message.id, type: message.type, content: message.content }))
      }
      const oldPersisted = after.find((message) => message.id === old.assistantID)
      expect(nativeOf(partsOf(oldPersisted).find((part) => part.type === "reasoning"))).toEqual(
        old.reasoningNative,
      )

      details.api = {
        sends: apiEntries.length,
        path: first.path,
        authorizationKind: first.authorizationKind,
        status: lastResponse?.status,
        markerVerbatim: true,
        noPhaseOnWire: !hasPhase(first),
        noReasoningOnWire: first.reasoningItems.length === 0,
        noEncryptedOnWire: encryptedKeys(first) === 0,
        oldItemIDsAbsent: true,
        callIDPreserved: old.callID,
        intentTarget: apiIntent?.targetKind,
        currentBindingID: current?.binding_id,
        localContextPreserved: true,
      }
      writeEvidence("41-history-sub-to-api.json", {
        result: "PASS",
        required: true,
        target: "history.rebuild.subscription-to-api",
        ...details,
        note:
          "The same session switches from a bound subscription turn to an API target. The real /v1/responses data edge receives rebuilt plaintext and tool input without phase/reasoning/encrypted/native item ids, returns 200, and the new root binds the API target without a Chat fallback. The direct illegal-body bound-state guard stays in core.api-bound-state-reject.",
        leafTraps: leafTrapCount(),
        network: envNetwork(),
      })
    } catch (error) {
      writeEvidence("41-history-sub-to-api.json", {
        result: "BLOCKED_PRODUCT_BUG",
        required: true,
        target: "history.rebuild.subscription-to-api",
        reason: failureInfo(sessionIDs).oldProducerRed
          ? "old_producer_history_incompatible"
          : "new_history_rebuild_not_observed",
        error: String(error).slice(0, 2000),
        ...details,
        ...failureInfo(sessionIDs),
        leafTraps: leafTrapCount(),
        network: envNetwork(),
      })
      throw error
    }
  })

  test("API portable history followed by a subscription B root keeps the full tool transcript", async () => {
    const details: Record<string, unknown> = {}
    const sessionIDs: string[] = []
    try {
      await host.identifyAccounts([refA, refB])
      await selectApi()
      upstream.setMode("portable-tool")
      upstream.setTag("")
      const session = await host.createSession("history mixed api to sub")
      sessionIDs.push(session.id)
      const start = upstream.wire.length
      await host.prompt(session.id, "mixed api root")
      await settle(session.id)
      const apiEntries = upstream.wire.slice(start).filter((entry) => entry.server === "api")
      expect(apiEntries.length).toBe(2)
      const before = (await host.context(session.id)) as Message[]
      const apiCall = apiEntries[1] ? callsOf(apiEntries[1])[0] : undefined
      expect(apiCall).toBeDefined()
      const apiCallID = String(apiCall?.call_id)
      const apiItemIDs = before
        .filter((message) => message.type === "assistant")
        .flatMap((message) =>
          partsOf(message)
            .filter((part) => part.type === "text" || part.type === "reasoning")
            .map((part) => nativeOf(part).itemId),
        )
        .filter((value): value is string => typeof value === "string")

      await selectSubscription(refB)
      upstream.setMode("rebuild-tool")
      upstream.setTag("mixed-b")
      const bStart = upstream.wire.length
      await host.prompt(session.id, "mixed B root")
      await settle(session.id)

      const bEntries = upstream.wire.slice(bStart).filter((entry) => entry.server === "subscription")
      const first = bEntries[0]
      const continuation = bEntries[1]
      expect(bEntries.length).toBe(2)
      expect(first.authorizationDigest).toBe(bearerDigest(genB))
      expect(first.reasoningItems.length).toBe(0)
      expect(hasPhase(first)).toBe(false)
      expect(encryptedKeys(first)).toBe(0)
      expect(userTexts(first)).toEqual(["mixed api root", "mixed B root"])
      const apiCallOnWire = callsOf(first).find((item) => item.call_id === apiCallID)
      expect(apiCallOnWire).toBeDefined()
      expect(Object.hasOwn(apiCallOnWire!, "id")).toBe(false)
      expect(outputsOf(first).some((item) => item.call_id === apiCallID)).toBe(true)
      for (const id of apiItemIDs) expect(first.body.includes(id)).toBe(false)
      expect(continuation.reasoningItems.length).toBe(1)
      expect(continuation.reasoningItems[0]?.encrypted).toBe("enc-mixed-b")
      expect(assistantTexts(continuation).join("\n")).toContain("working-mixed-b")

      const records = sessionLedger(session.id)
      expect(records.length).toBeGreaterThanOrEqual(1)
      for (const record of records) {
        const target = record.target as Record<string, unknown>
        expect(target.kind).toBe("subscription")
        expect(target.connectionID).toBe(refB)
      }

      details.mixed = {
        apiSends: apiEntries.length,
        bSends: bEntries.length,
        apiCallIDPreserved: apiCallID,
        oldApiItemIDsAbsent: true,
        newStatePreserved: continuation.reasoningItems[0]?.encrypted === "enc-mixed-b",
        recordTargetsSubscriptionB: true,
      }
      writeEvidence("42-history-mixed-api-sub.json", {
        result: "PASS",
        required: true,
        target: "history.rebuild.mixed-api-subscription",
        ...details,
        note:
          "Portable API history is carried into a subscription B root without old API item ids; the new subscription account's own tool continuation keeps its own native state. Old API metadata does not authorize the new account.",
        leafTraps: leafTrapCount(),
        network: envNetwork(),
      })
    } catch (error) {
      writeEvidence("42-history-mixed-api-sub.json", {
        result: "BLOCKED_PRODUCT_BUG",
        required: true,
        target: "history.rebuild.mixed-api-subscription",
        reason: failureInfo(sessionIDs).oldProducerRed
          ? "old_producer_history_incompatible"
          : "new_history_rebuild_not_observed",
        error: String(error).slice(0, 2000),
        ...details,
        ...failureInfo(sessionIDs),
        leafTraps: leafTrapCount(),
        network: envNetwork(),
      })
      throw error
    }
  })

  test("credential generation rotation rebuilds a new root while the in-flight tool root keeps its frozen grant", async () => {
    const details: Record<string, unknown> = {}
    const sessionIDs: string[] = []
    try {
      // The rotate expiry must be active before connect: the fixed host may
      // resolve the freshly created credential on its own schedule, and a
      // resolve outside the rotate mode would leave a long-lived grant that no
      // later root re-resolves.
      host.issuerControl.setExpiry("rotate")
      await host.connectMethod(methodID, "history-account-c")
      const refC = await refByLabel("history-account-c")
      await host.identifyAccounts([refC])
      await selectSubscription(refC)
      upstream.setMode("full-tool")
      upstream.setTag("frozen-1")
      const session = await host.createSession("history credential rotation")
      sessionIDs.push(session.id)
      const start = upstream.wire.length
      await host.prompt(session.id, "frozen first root")
      await settle(session.id)
      const root1 = upstream.wire.slice(start).filter((entry) => entry.server === "subscription")
      const generationRoot1 = host.issuerControl.generations()
      expect(root1.length).toBe(2)
      expect(root1[0].authorizationDigest).toBe(bearerDigest(generationRoot1))
      expect(root1[1].authorizationDigest).toBe(bearerDigest(generationRoot1))
      const before = (await host.context(session.id)) as Message[]
      const old1 = oldState(before)

      const gate = upstream.holdNextResponse()
      upstream.setMode("rebuild-tool")
      upstream.setTag("frozen-2")
      const root2Start = upstream.wire.length
      await host.prompt(session.id, "frozen second root")
      const held = await waitForHeldResponse(gate)
      expect(held).toBeDefined()
      if (!held) throw new Error("no new-root send was observed after credential rotation")
      const generationRoot2 = host.issuerControl.generations()
      expect(held.authorizationDigest).toBe(bearerDigest(generationRoot2))
      expect(held.authorizationDigest).not.toBe(root1[0].authorizationDigest)
      await host.identifyAccounts([refC])
      expect(host.issuerControl.generations()).toBeGreaterThan(generationRoot2)
      gate.release()
      await settle(session.id)
      const root2 = upstream.wire.slice(root2Start).filter((entry) => entry.server === "subscription")
      expect(root2.length).toBe(2)
      expect(root2[0].authorizationDigest).toBe(bearerDigest(generationRoot2))
      expect(root2[1].authorizationDigest).toBe(bearerDigest(generationRoot2))
      expect(root2[0].reasoningItems.length).toBe(0)
      expectNoOldBackendState(root2[0], old1)
      expect(assistantTexts(root2[0]).join("\n")).toContain(markerFor(old1.reasoningText))
      expectToolSequence(root2[0], old1, {
        name: "probe_tool",
        input: { text: "tool-input" },
        output: "tool:tool-input",
      })
      expect(root2[1].reasoningItems.length).toBe(1)
      expect(root2[1].reasoningItems[0]?.encrypted).toBe("enc-frozen-2")
      const root2Context = (await host.context(session.id)) as Message[]
      const root2Assistant = assistantWithTool(root2Context.slice(before.length))
      expect(root2Assistant).toBeDefined()
      expect(root2[1].reasoningItems[0]?.id).toBe(
        nativeOf(partsOf(root2Assistant).find((part) => part.type === "reasoning")).itemId,
      )
      const root2Tool = partsOf(root2Assistant).find((part) => part.type === "tool")
      const root2CallID = String(root2Tool?.id)

      host.issuerControl.setExpiry("normal")
      await selectSubscription(refC)
      upstream.setMode("portable-text")
      upstream.setTag("")
      const root3Start = upstream.wire.length
      await host.prompt(session.id, "frozen third root")
      await settle(session.id)
      const root3 = upstream.wire.slice(root3Start).filter((entry) => entry.server === "subscription")
      const generationRoot3 = host.issuerControl.generations()
      expect(root3.length).toBe(1)
      expect(root3[0].authorizationDigest).toBe(bearerDigest(generationRoot3))
      expect(root3[0].authorizationDigest).not.toBe(bearerDigest(generationRoot2))
      expect(root3[0].reasoningItems.length).toBe(0)
      expect(hasPhase(root3[0])).toBe(false)
      expect(encryptedKeys(root3[0])).toBe(0)
      const root3Text = assistantTexts(root3[0]).join("\n")
      expect(root3Text).toContain(markerFor(old1.reasoningText))
      expect(root3Text).toContain(markerFor("reasoning-frozen-2"))
      expect(root3Text).toContain(old1.textText)
      expect(root3Text).toContain("working-frozen-2")
      expect(root3[0].body.includes(old1.encrypted)).toBe(false)
      expect(root3[0].body.includes("enc-frozen-2")).toBe(false)
      for (const id of old1.itemIDs) expect(root3[0].body.includes(id)).toBe(false)
      expect(callsOf(root3[0]).some((item) => item.call_id === root2CallID)).toBe(true)

      const after = (await host.context(session.id)) as Message[]
      for (const message of before) {
        const current = after.find((item) => item.id === message.id)
        expect(
          JSON.stringify({ id: current?.id, type: current?.type, content: current?.content }),
        ).toBe(JSON.stringify({ id: message.id, type: message.type, content: message.content }))
      }
      const records = sessionLedger(session.id)
      const targets = records.map((record) => record.target as Record<string, unknown>)
      expect(targets.length).toBeGreaterThanOrEqual(2)
      expect(new Set(targets.map((target) => String(target.connectionID))).size).toBe(1)
      expect(new Set(targets.map((target) => String(target.identityDigest))).size).toBeGreaterThanOrEqual(2)

      details.credential = {
        firstRootDigest: root1[0].authorizationDigest,
        rotatedRootDigest: root2[0].authorizationDigest,
        frozenContinuationDigest: root2[1].authorizationDigest,
        laterRootDigest: root3[0].authorizationDigest,
        generationFirst: generationRoot1,
        generationRoot2: generationRoot2,
        generationRoot3: generationRoot3,
        currentToolRootUsedFrozenGrant: root2[0].authorizationDigest === root2[1].authorizationDigest,
        newRootRebuiltAfterRotation: root3[0].reasoningItems.length === 0,
        markerVerbatim: true,
        sameConnectionRef: true,
        distinctIdentityDigests: new Set(targets.map((target) => String(target.identityDigest))).size,
        localContextPreserved: true,
      }
      writeEvidence("43-history-credential-generation.json", {
        result: "PASS",
        required: true,
        target: "history.rebuild.credential-generation",
        ...details,
        note:
          "The real store-locked OAuth refresh rotates the grant under the same connection ref. A root already admitted keeps its frozen access token across the tool step; later roots resolve the rotated generation and rebuild prior history as plaintext. The ledger keeps one connection id with distinct identity digests.",
        leafTraps: leafTrapCount(),
        network: envNetwork(),
      })
    } catch (error) {
      writeEvidence("43-history-credential-generation.json", {
        result: "BLOCKED_PRODUCT_BUG",
        required: true,
        target: "history.rebuild.credential-generation",
        reason: failureInfo(sessionIDs).oldProducerRed
          ? "old_producer_history_incompatible"
          : "new_history_rebuild_not_observed",
        error: String(error).slice(0, 2000),
        ...details,
        ...failureInfo(sessionIDs),
        leafTraps: leafTrapCount(),
        network: envNetwork(),
      })
      throw error
    }
  })

  test("missing or damaged old provenance does not block a new root", async () => {
    const details: Record<string, unknown> = {}
    const sessionIDs: string[] = []

    async function crossTargetVariant(kind: "missing" | "corrupt") {
      await host.identifyAccounts([refA, refB])
      await selectSubscription(refA)
      upstream.setMode("full-tool")
      // Distinct synthetic tags: B's own encrypted value must not contain the
      // old A ciphertext as a substring, or the leak check would be vacuous.
      upstream.setTag(kind === "corrupt" ? "old-a-corrupt" : `ledger-${kind}`)
      const session = await host.createSession(`history ledger ${kind}`)
      sessionIDs.push(session.id)
      await host.prompt(session.id, `A ledger root ${kind}`)
      await settle(session.id)
      const before = (await host.context(session.id)) as Message[]
      const old = oldState(before)
      const files = ledgerFilesFor(session.id)
      expect(files.length).toBeGreaterThanOrEqual(1)
      const recordFile =
        files.find((file) => {
          const record = JSON.parse(readFileSync(file.path, "utf8")) as Record<string, unknown>
          return Array.isArray(record.messageIDs) && record.messageIDs.includes(old.assistantID)
        }) ?? files[0]
      assertPrivateLedger(recordFile.path)
      const original = readFileSync(recordFile.path)
      // "corrupt" keeps the damaged old A record on disk across the whole B
      // turn: B's first root, the real probe_tool execution, its completed
      // step, and the continuation context that must still read B's own
      // private proof. Only then is the old record restored.
      const damaged = kind === "corrupt"
      try {
        if (kind === "missing") {
          unlinkSync(recordFile.path)
        } else {
          writeFileSync(recordFile.path, "{damaged-provenance", { mode: 0o600 })
          chmodSync(recordFile.path, 0o600)
        }
        await selectSubscription(refB)
        upstream.setMode(damaged ? "rebuild-tool" : "portable-text")
        upstream.setTag(damaged ? "new-b" : "")
        const bStart = upstream.wire.length
        await host.prompt(session.id, `B ledger root ${kind}`)
        await settle(session.id)
        const bEntries = upstream.wire.slice(bStart).filter((entry) => entry.server === "subscription")
        const first = bEntries[0]
        expect(first).toBeDefined()
        expectNoOldBackendState(first, old)
        expect(userTexts(first)).toEqual([`A ledger root ${kind}`, `B ledger root ${kind}`])
        expect(assistantTexts(first).join("\n")).toContain(markerFor(old.reasoningText))
        expectToolSequence(first, old, {
          name: "probe_tool",
          input: { text: "tool-input" },
          output: "tool:tool-input",
        })
        let continuation: Record<string, unknown> | undefined
        if (damaged) {
          // The real host executed probe_tool and sent the continuation while
          // the old A record was still corrupt JSON on disk. A single damaged
          // prior record must not erase B's own current-root proof.
          expect(bEntries.length).toBe(2)
          const next = bEntries[1]
          expect(next.isContinuation).toBe(true)
          expect(next.authorizationDigest).toBe(first.authorizationDigest)
          expect(next.reasoningItems.length).toBe(1)
          expect(next.reasoningItems[0]?.encrypted).toBe("enc-new-b")
          expect(next.body.includes(old.encrypted)).toBe(false)
          for (const id of old.itemIDs) expect(next.body.includes(id)).toBe(false)
          const nextAssistant = assistantTexts(next).join("\n")
          expect(nextAssistant).toContain(markerFor(old.reasoningText))
          expect(nextAssistant).toContain("working-new-b")
          const phases = next.messagePhases.filter((item) => item.phaseKeyPresent)
          expect(phases.length).toBe(1)
          expect(phases[0]?.phase).toBe("commentary")
          const after = (await host.context(session.id)) as Message[]
          const bAssistant = assistantWithTool(after.slice(before.length))
          expect(bAssistant).toBeDefined()
          const bReasoning = partsOf(bAssistant).find((part) => part.type === "reasoning")
          expect(next.reasoningItems[0]?.id).toBe(nativeOf(bReasoning).itemId)
          // Keep only safe identifiers/digests in evidence; never the wire body.
          continuation = {
            isContinuation: next.isContinuation,
            authorizationDigest: next.authorizationDigest,
            bodyDigest: next.bodyDigest,
            reasoningItemID: next.reasoningItems[0]?.id,
            reasoningEncrypted: next.reasoningItems[0]?.encrypted,
            phase: phases[0]?.phase,
            ownNativeStatePreserved: next.reasoningItems[0]?.id === nativeOf(bReasoning).itemId,
          }
        } else {
          expect(bEntries.length).toBe(1)
        }
        return { kind, sessionID: session.id, sends: bEntries.length, continuation, badOldRecordKeptOnDisk: damaged }
      } finally {
        writeFileSync(recordFile.path, original, { mode: 0o600 })
        chmodSync(recordFile.path, 0o600)
      }
    }

    async function digestMismatchVariant() {
      await host.identifyAccounts([refA, refB])
      await selectSubscription(refA)
      upstream.setMode("full-tool")
      upstream.setTag("ledger-digest")
      const session = await host.createSession("history ledger digest")
      sessionIDs.push(session.id)
      await host.prompt(session.id, "A ledger digest root")
      await settle(session.id)
      const before = (await host.context(session.id)) as Message[]
      const old = oldState(before)
      const files = ledgerFilesFor(session.id)
      expect(files.length).toBeGreaterThanOrEqual(1)
      const recordFile = files[0]
      assertPrivateLedger(recordFile.path)
      const original = readFileSync(recordFile.path)
      try {
        const record = JSON.parse(original.toString()) as Record<string, unknown>
        record.digest = "0".repeat(64)
        writeFileSync(recordFile.path, `${JSON.stringify(record)}\n`, { mode: 0o600 })
        chmodSync(recordFile.path, 0o600)
        expect(readLedger().error).toBeUndefined()
        upstream.setMode("rebuild-tool")
        upstream.setTag("ledger-digest-new")
        const start = upstream.wire.length
        await host.prompt(session.id, "A ledger digest next root")
        await settle(session.id)
        const entries = upstream.wire.slice(start).filter((entry) => entry.server === "subscription")
        const first = entries[0]
        expect(first).toBeDefined()
        expect(encryptedKeys(first)).toBe(0)
        expect(first.body.includes(old.encrypted)).toBe(false)
        for (const id of old.itemIDs) expect(first.body.includes(id)).toBe(false)
        expect(assistantTexts(first).join("\n")).toContain(markerFor(old.reasoningText))
        expectToolSequence(first, old, {
          name: "probe_tool",
          input: { text: "tool-input" },
          output: "tool:tool-input",
        })
        return { kind: "digest-mismatch", sessionID: session.id, sends: entries.length }
      } finally {
        writeFileSync(recordFile.path, original, { mode: 0o600 })
        chmodSync(recordFile.path, 0o600)
      }
    }

    try {
      const missing = await crossTargetVariant("missing")
      const corrupt = await crossTargetVariant("corrupt")
      const mismatch = await digestMismatchVariant()
      details.provenance = {
        variants: [missing, corrupt, mismatch],
        restoredLedgerEntries: true,
      }
      writeEvidence("44-history-provenance-damage.json", {
        result: "PASS",
        required: true,
        target: "history.rebuild.old-provenance-unavailable",
        ...details,
        note:
          "A missing record and a mixed-shape digest-mismatch record were injected after a completed step, never touching an active intent/current root. The new root still replayed the full plaintext/tool history. The corrupt variant keeps the damaged old A record on disk across the whole B turn: B's first root (with A's full plaintext/tool history), the real probe_tool execution and its completed step, and the B continuation context that reads B's own private proof. B produced two real subscription sends and kept its own new native state; a single damaged prior record did not erase B's current-root proof. Only then was the old A record restored.",
        leafTraps: leafTrapCount(),
        network: envNetwork(),
      })
    } catch (error) {
      writeEvidence("44-history-provenance-damage.json", {
        result: "BLOCKED_PRODUCT_BUG",
        required: true,
        target: "history.rebuild.old-provenance-unavailable",
        reason: failureInfo(sessionIDs).oldProducerRed
          ? "old_producer_history_incompatible"
          : "new_history_rebuild_not_observed",
        error: String(error).slice(0, 2000),
        ...details,
        ...failureInfo(sessionIDs),
        leafTraps: leafTrapCount(),
        network: envNetwork(),
      })
      throw error
    }
  })
})
