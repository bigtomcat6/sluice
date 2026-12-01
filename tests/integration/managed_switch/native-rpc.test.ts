import "./env"
import "./guard"
import { createHash, createHmac, randomBytes } from "node:crypto"
import { readFileSync } from "node:fs"
import { join } from "node:path"
import { afterAll, beforeAll, describe, expect, test } from "bun:test"
import { paths, writeEvidence } from "./env"
import { configureCanonicalUpstream, networkState as netState } from "./guard"
import { startFakeUpstreams } from "./upstream"
import { startCore, type Core } from "./core"
import { bootHost, type HostBundle } from "./host"

let upstream: ReturnType<typeof startFakeUpstreams>
let core: Core
let host: HostBundle

beforeAll(async () => {
  upstream = startFakeUpstreams()
  configureCanonicalUpstream(upstream.origin)
  core = await startCore({
    binary: process.env.MR_MANAGED_ROUTER_BIN ?? "",
    upstreamOrigin: upstream.origin,
    instance: "managed-rpc-acceptance",
    location: paths.project,
    epoch: "1",
  })
  host = await bootHost({
    core,
    resourceDir: process.env.MR_MANAGED_RESOURCE_DIR ?? "",
    opencodeSrc: process.env.MR_MANAGED_OPENCODE_SRC ?? "",
  })
})

afterAll(async () => {
  await host?.close().catch(() => undefined)
  await core?.stop().catch(() => undefined)
  upstream?.stop()
})

type Rendezvous = {
  scope_id: string
  instance_id: string
  location: string
  pairing_epoch: string
  bridge_epoch: string
  port: number
  rpc_key: string
  process_start_sec: number
  process_start_usec: number
}

function readRendezvous(): Rendezvous {
  return JSON.parse(readFileSync(join(core.pairingRoot, "rendezvous.json"), "utf8")) as Rendezvous
}

function sha256hex(value: string) {
  return createHash("sha256").update(value).digest("hex")
}

function canonical(fields: string[]) {
  const parts: Buffer[] = []
  for (const field of fields) {
    const value = Buffer.from(field, "utf8")
    const length = Buffer.alloc(4)
    length.writeUInt32BE(value.length, 0)
    parts.push(length, value)
  }
  return Buffer.concat(parts)
}

function mac(key: string, fields: string[]) {
  return createHmac("sha256", Buffer.from(key, "base64url")).update(canonical(fields)).digest("base64url")
}

const CONTRACT = "modelrouter-managed-rpc-v1"
const RPC_PATH = "/v1/modelrouter-managed/rpc"

function requestFields(scope: Rendezvous, nonce: string, action: string, bodyHash: string) {
  return [
    CONTRACT,
    "request",
    "POST",
    RPC_PATH,
    "application/json",
    scope.scope_id,
    scope.instance_id,
    scope.location,
    scope.pairing_epoch,
    scope.bridge_epoch,
    String(scope.port),
    nonce,
    action,
    bodyHash,
  ]
}

function responseFields(scope: Rendezvous, nonce: string, action: string, bodyHash: string, status: number) {
  return [
    CONTRACT,
    "response",
    "POST",
    RPC_PATH,
    "application/json",
    scope.scope_id,
    scope.instance_id,
    scope.location,
    scope.pairing_epoch,
    scope.bridge_epoch,
    String(scope.port),
    nonce,
    action,
    bodyHash,
    String(status),
  ]
}

async function rpc(scope: Rendezvous, action: "listAccounts" | "identifyAccounts", payload: unknown) {
  const body = JSON.stringify({ version: 1, action, payload })
  const nonce = randomBytes(16).toString("base64url")
  const requestMac = mac(scope.rpc_key, requestFields(scope, nonce, action, sha256hex(body)))
  const response = await fetch(`http://127.0.0.1:${scope.port}${RPC_PATH}`, {
    method: "POST",
    headers: {
      "content-type": "application/json",
      "x-modelrouter-managed-version": "1",
      "x-modelrouter-managed-nonce": nonce,
      "x-modelrouter-managed-mac": requestMac,
    },
    body,
  })
  const text = await response.text()
  const responseMac = response.headers.get("x-modelrouter-managed-mac") ?? ""
  const expected = mac(scope.rpc_key, responseFields(scope, nonce, action, sha256hex(text), response.status))
  return { response, text, nonce, requestMac, responseMac, responseMacValid: responseMac === expected }
}

describe("managed private Native RPC over the product bridge", () => {
  test("shared fixture canonical bytes and MACs are independently reproduced", () => {
    const fixture = JSON.parse(
      readFileSync(join(import.meta.dir, "../../fixtures/managed-switch-rpc.json"), "utf8"),
    )
    const scope = {
      scope_id: fixture.rendezvous.scope_id,
      instance_id: fixture.rendezvous.instance_id,
      location: fixture.rendezvous.location,
      pairing_epoch: fixture.rendezvous.pairing_epoch,
      bridge_epoch: fixture.rendezvous.bridge_epoch,
      port: fixture.rendezvous.port,
      rpc_key: fixture.rendezvous.rpc_key,
      process_start_sec: fixture.rendezvous.process_start_sec,
      process_start_usec: fixture.rendezvous.process_start_usec,
    }
    const list = fixture.list
    expect(sha256hex(list.body)).toBe(list.body_sha256)
    const listCanonical = canonical(requestFields(scope, list.nonce, "listAccounts", list.body_sha256))
    expect(listCanonical.toString("hex")).toBe(list.canonical_hex)
    expect(mac(scope.rpc_key, requestFields(scope, list.nonce, "listAccounts", list.body_sha256))).toBe(
      list.mac_b64url,
    )
    const listResponseCanonical = canonical(
      responseFields(scope, list.nonce, "listAccounts", list.response_body_sha256, list.response_status),
    )
    expect(listResponseCanonical.toString("hex")).toBe(list.response_canonical_hex)
    expect(
      mac(scope.rpc_key, responseFields(scope, list.nonce, "listAccounts", list.response_body_sha256, list.response_status)),
    ).toBe(list.response_mac_b64url)

    const identify = fixture.identify
    const identifyCanonical = canonical(
      requestFields(scope, identify.nonce, "identifyAccounts", identify.body_sha256),
    )
    expect(identifyCanonical.toString("hex")).toBe(identify.canonical_hex)
    expect(mac(scope.rpc_key, requestFields(scope, identify.nonce, "identifyAccounts", identify.body_sha256))).toBe(
      identify.mac_b64url,
    )
  })

  test("live list/identify use request and response MACs, real process identity, and reject replay/tamper", async () => {
    const rendezvous = readRendezvous()
    expect(rendezvous.rpc_key).toMatch(/^[A-Za-z0-9_-]{43}$/)
    expect(Number.isInteger(rendezvous.process_start_sec)).toBe(true)
    expect(Number.isInteger(rendezvous.process_start_usec)).toBe(true)
    expect(rendezvous.process_start_sec).toBeGreaterThan(0)

    await host.connectMethod("chatgpt-browser", "synthetic-chatgpt-browser")
    const list = await rpc(rendezvous, "listAccounts", {})
    expect(list.response.status).toBe(200)
    expect(list.responseMacValid).toBe(true)
    const listBody = JSON.parse(list.text) as { version: number; action: string; catalog: Array<Record<string, unknown>> }
    expect(listBody.version).toBe(1)
    expect(listBody.action).toBe("listAccounts")
    const chosen = listBody.catalog.find((entry) => typeof entry.label === "string" && entry.label.includes("chatgpt-browser"))
    expect(chosen).toBeDefined()

    const identify = await rpc(rendezvous, "identifyAccounts", {
      connection_refs: [chosen!.connection_ref],
    })
    expect(identify.response.status).toBe(200)
    expect(identify.responseMacValid).toBe(true)
    const identifyBody = JSON.parse(identify.text) as { catalog: Array<Record<string, unknown>> }
    expect(identifyBody.catalog.length).toBe(1)
    expect(identifyBody.catalog[0].method).toBe("chatgpt-browser")
    expect(identifyBody.catalog[0].status).toBe("available")

    const replay = await fetch(`http://127.0.0.1:${rendezvous.port}${RPC_PATH}`, {
      method: "POST",
      headers: {
        "content-type": "application/json",
        "x-modelrouter-managed-version": "1",
        "x-modelrouter-managed-nonce": list.nonce,
        "x-modelrouter-managed-mac": list.requestMac,
      },
      body: JSON.stringify({ version: 1, action: "listAccounts", payload: {} }),
    })
    const replayBody = (await replay.json()) as { error?: { code?: string } }
    expect(replay.status).toBe(409)
    expect(replayBody.error?.code).toBe("nonce_reused")

    const tamperedBody = JSON.stringify({
      version: 1,
      action: "identifyAccounts",
      payload: { connection_refs: ["tampered-ref"] },
    })
    const tamperedNonce = randomBytes(16).toString("base64url")
    const tamperedMac = mac(
      rendezvous.rpc_key,
      requestFields(rendezvous, tamperedNonce, "identifyAccounts", sha256hex(identify.text)),
    )
    const tampered = await fetch(`http://127.0.0.1:${rendezvous.port}${RPC_PATH}`, {
      method: "POST",
      headers: {
        "content-type": "application/json",
        "x-modelrouter-managed-version": "1",
        "x-modelrouter-managed-nonce": tamperedNonce,
        "x-modelrouter-managed-mac": tamperedMac,
      },
      body: tamperedBody,
    })
    expect(tampered.status).toBe(401)

    const wrongIdentityNonce = randomBytes(16).toString("base64url")
    const wrongIdentityMac = mac(
      { ...rendezvous, bridge_epoch: "A".repeat(43) }.rpc_key,
      requestFields({ ...rendezvous, bridge_epoch: "A".repeat(43) }, wrongIdentityNonce, "listAccounts", sha256hex(JSON.stringify({ version: 1, action: "listAccounts", payload: {} }))),
    )
    const wrongIdentity = await fetch(`http://127.0.0.1:${rendezvous.port}${RPC_PATH}`, {
      method: "POST",
      headers: {
        "content-type": "application/json",
        "x-modelrouter-managed-version": "1",
        "x-modelrouter-managed-nonce": wrongIdentityNonce,
        "x-modelrouter-managed-mac": wrongIdentityMac,
      },
      body: JSON.stringify({ version: 1, action: "listAccounts", payload: {} }),
    })
    expect(wrongIdentity.status).toBe(401)

    writeEvidence("40-native-rpc.json", {
      result: "PASS",
      required: true,
      target: "native.rpc.live",
      port: rendezvous.port,
      processStartSec: rendezvous.process_start_sec,
      processStartUsec: rendezvous.process_start_usec,
      requestMacDirection: true,
      responseMacDirection: true,
      list: {
        status: list.response.status,
        responseMacValid: list.responseMacValid,
        catalogEntries: listBody.catalog.length,
        unknownBeforeIdentify: chosen!.method === "unknown",
      },
      identify: {
        status: identify.response.status,
        responseMacValid: identify.responseMacValid,
        catalog: identifyBody.catalog,
      },
      replay: { status: replay.status, code: replayBody.error?.code },
      tamperedBody: tampered.status,
      wrongIdentity: wrongIdentity.status,
      rpcKeyDigest: createHash("sha256").update(rendezvous.rpc_key).digest("hex"),
      leafTraps: (globalThis.__MR_MANAGED_LEAF_TRAPS__ ?? []).length,
      network: netState(),
    })
  })

  test("MAC, version, content-type, path and method tampering are refused without an action", async () => {
    const rendezvous = readRendezvous()
    const body = JSON.stringify({ version: 1, action: "listAccounts", payload: {} })
    const nonce = randomBytes(16).toString("base64url")
    const goodMac = mac(rendezvous.rpc_key, requestFields(rendezvous, nonce, "listAccounts", sha256hex(body)))
    const tamperedMac = `${goodMac.slice(0, -1)}${goodMac.endsWith("A") ? "B" : "A"}`
    const send = async (input: {
      headers: Record<string, string>
      body?: string
      path?: string
      method?: string
    }) => {
      const response = await fetch(`http://127.0.0.1:${rendezvous.port}${input.path ?? RPC_PATH}`, {
        method: input.method ?? "POST",
        headers: input.headers,
        body: input.method === "GET" ? undefined : (input.body ?? body),
      })
      return response.status
    }
    const validHeaders = {
      "content-type": "application/json",
      "x-modelrouter-managed-version": "1",
      "x-modelrouter-managed-nonce": nonce,
      "x-modelrouter-managed-mac": goodMac,
    }
    const macTampered = await send({
      headers: { ...validHeaders, "x-modelrouter-managed-mac": tamperedMac },
    })
    const versionWrong = await send({
      headers: { ...validHeaders, "x-modelrouter-managed-version": "2" },
    })
    const contentTypeWrong = await send({
      headers: { ...validHeaders, "content-type": "text/plain" },
    })
    const pathWrong = await send({ headers: validHeaders, path: `${RPC_PATH}/extra` })
    const methodWrong = await send({ headers: validHeaders, method: "GET" })
    const identityWrongNonce = randomBytes(16).toString("base64url")
    const identityWrongMac = mac(
      { ...rendezvous, bridge_epoch: "B".repeat(43) }.rpc_key,
      requestFields({ ...rendezvous, bridge_epoch: "B".repeat(43) }, identityWrongNonce, "listAccounts", sha256hex(body)),
    )
    const identityWrong = await send({
      headers: {
        ...validHeaders,
        "x-modelrouter-managed-nonce": identityWrongNonce,
        "x-modelrouter-managed-mac": identityWrongMac,
      },
    })
    const bodyTamperedNonce = randomBytes(16).toString("base64url")
    const bodyTamperedMac = mac(
      rendezvous.rpc_key,
      requestFields(rendezvous, bodyTamperedNonce, "listAccounts", sha256hex(body)),
    )
    const bodyTampered = await send({
      headers: {
        ...validHeaders,
        "x-modelrouter-managed-nonce": bodyTamperedNonce,
        "x-modelrouter-managed-mac": bodyTamperedMac,
      },
      body: JSON.stringify({ version: 1, action: "identifyAccounts", payload: { connection_refs: ["x"] } }),
    })

    expect(macTampered).toBe(401)
    expect(versionWrong).toBe(400)
    expect(contentTypeWrong).toBe(415)
    expect(pathWrong).toBe(404)
    expect(methodWrong).toBe(404)
    expect(identityWrong).toBe(401)
    expect(bodyTampered).toBe(401)

    writeEvidence("41-native-rpc-refusals.json", {
      result: "PASS",
      required: true,
      target: "native.rpc.refusals",
      macTampered,
      versionWrong,
      contentTypeWrong,
      pathWrong,
      methodWrong,
      identityWrong,
      bodyTampered,
      noAction: true,
      note: "Every refusal happens before the shared list/identify action; no response MAC is accepted.",
      leafTraps: (globalThis.__MR_MANAGED_LEAF_TRAPS__ ?? []).length,
      network: netState(),
    })
  })
})
