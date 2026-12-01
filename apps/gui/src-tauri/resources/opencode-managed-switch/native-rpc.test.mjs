import assert from "node:assert/strict"
import { test } from "node:test"
import { readFileSync } from "node:fs"
import {
  RPCServer,
  canonicalFields,
  parseNativeRequest,
  requestFields,
  responseFields,
  rpcMac,
  sha256Hex,
} from "./native-rpc.mjs"

const fixture = JSON.parse(
  readFileSync(new URL("../../../../../tests/fixtures/managed-switch-rpc.json", import.meta.url), "utf8"),
)
const scope = {
  scopeID: fixture.rendezvous.scope_id,
  instanceID: fixture.rendezvous.instance_id,
  location: fixture.rendezvous.location,
  epoch: fixture.rendezvous.pairing_epoch,
}
const key = fixture.rpc_key_b64url
const port = fixture.rendezvous.port
const bridgeEpoch = fixture.rendezvous.bridge_epoch

function canonicalFor(kind, entry, status) {
  const fields =
    kind === "request"
      ? requestFields({
          scope,
          bridgeEpoch,
          port,
          nonce: entry.nonce,
          action: entry === fixture.list ? "listAccounts" : "identifyAccounts",
          bodyHash: entry.body_sha256,
        })
      : responseFields({
          scope,
          bridgeEpoch,
          port,
          nonce: entry.nonce,
          action: entry === fixture.list ? "listAccounts" : "identifyAccounts",
          bodyHash: entry.response_body_sha256,
          status,
        })
  return canonicalFields(fields)
}

test("shared fixture canonical bytes and request MACs match byte-for-byte", () => {
  for (const [entry, action] of [
    [fixture.list, "listAccounts"],
    [fixture.identify, "identifyAccounts"],
  ]) {
    assert.equal(sha256Hex(Buffer.from(entry.body, "utf8")), entry.body_sha256)
    const canonical = canonicalFor("request", entry)
    assert.equal(canonical.toString("hex"), entry.canonical_hex)
    assert.equal(rpcMac(key, canonical), entry.mac_b64url)
    assert.equal(parseNativeRequest(entry.body).action, action)
  }
})

test("shared fixture response bytes, status-bound canonical and MAC match", () => {
  for (const [entry, action] of [
    [fixture.list, "listAccounts"],
    [fixture.identify, "identifyAccounts"],
  ]) {
    assert.equal(sha256Hex(Buffer.from(entry.response_body, "utf8")), entry.response_body_sha256)
    const canonical = canonicalFor("response", entry, entry.response_status)
    assert.equal(canonical.toString("hex"), entry.response_canonical_hex)
    assert.equal(rpcMac(key, canonical), entry.response_mac_b64url)
    assert.equal(JSON.parse(entry.response_body).action, action)
  }
})

test("nonce, body, identity, direction and status tampering change the MAC", () => {
  const list = fixture.list
  const base = canonicalFor("request", list)
  const mac = rpcMac(key, base)
  const tampered = (fields) => rpcMac(key, canonicalFields(fields))
  const request = (overrides = {}) =>
    requestFields({
      scope,
      bridgeEpoch,
      port,
      nonce: list.nonce,
      action: "listAccounts",
      bodyHash: list.body_sha256,
      ...overrides,
    })
  assert.notEqual(tampered(request({ nonce: "A".repeat(22) })), mac)
  assert.notEqual(tampered(request({ bodyHash: "0".repeat(64) })), mac)
  assert.notEqual(tampered(request({ bridgeEpoch: "A".repeat(43) })), mac)
  assert.notEqual(tampered(request({ port: port + 1 })), mac)
  const response = (overrides = {}) =>
    responseFields({
      scope,
      bridgeEpoch,
      port,
      nonce: list.nonce,
      action: "listAccounts",
      bodyHash: list.response_body_sha256,
      status: 200,
      ...overrides,
    })
  const responseMac = rpcMac(key, canonicalFields(response()))
  assert.notEqual(rpcMac(key, canonicalFields(response({ status: 401 }))), responseMac)
  assert.notEqual(rpcMac(key, canonicalFields(response({ action: "identifyAccounts" }))), responseMac)
  assert.notEqual(rpcMac(key, canonicalFields(response({ bodyHash: "0".repeat(64) }))), responseMac)
  const wrongDirection = canonicalFields([
    ...requestFields({
      scope,
      bridgeEpoch,
      port,
      nonce: list.nonce,
      action: "listAccounts",
      bodyHash: list.body_sha256,
    }),
  ])
  assert.notEqual(rpcMac(key, wrongDirection), responseMac)
})

function accounts(catalog) {
  const calls = { list: 0, identify: [] }
  return {
    calls,
    async listAccounts() {
      calls.list++
      return { catalog }
    },
    async identifyAccounts(input) {
      calls.identify.push(input)
      return { catalog }
    },
  }
}

function request(entry, action, overrides = {}) {
  const headers = {
    "content-type": "application/json",
    "x-modelrouter-managed-version": "1",
    "x-modelrouter-managed-nonce": entry.nonce,
    "x-modelrouter-managed-mac": entry.mac_b64url,
    ...overrides.headers,
  }
  return new Request(`http://127.0.0.1:${port}/v1/modelrouter-managed/rpc`, {
    method: overrides.method ?? "POST",
    headers,
    body: overrides.body ?? entry.body,
  })
}

function catalog() {
  return [
    {
      connection_ref: "ref-a",
      label: "Account A",
      method: "chatgpt-browser",
      status: "available",
      models: [{ id: "modelresponses", label: "Managed", capabilities: ["text"] }],
    },
  ]
}

test("native RPC returns the exact fixture response and shares the account actions", async () => {
  const a = accounts(catalog())
  const server = new RPCServer({ scope, bridgeEpoch, port, rpcKey: key, accounts: a })
  const response = await server.handle(request(fixture.list, "listAccounts"))
  assert.equal(response.status, 200)
  assert.equal(await response.text(), fixture.list.response_body)
  assert.equal(response.headers.get("x-modelrouter-managed-mac"), fixture.list.response_mac_b64url)
  assert.equal(a.calls.list, 1)
  assert.deepEqual(a.calls.identify, [])

  const identified = await server.handle(request(fixture.identify, "identifyAccounts"))
  assert.equal(identified.status, 200)
  assert.equal(await identified.text(), fixture.identify.response_body)
  assert.equal(identified.headers.get("x-modelrouter-managed-mac"), fixture.identify.response_mac_b64url)
  assert.deepEqual(a.calls.identify, [{ connection_refs: ["ref-a"] }])
})

test("native RPC rejects replay, tampered body, wrong MAC and wrong identity", async () => {
  const a = accounts(catalog())
  const server = new RPCServer({ scope, bridgeEpoch, port, rpcKey: key, accounts: a })
  assert.equal((await server.handle(request(fixture.list, "listAccounts"))).status, 200)
  const replay = await server.handle(request(fixture.list, "listAccounts"))
  assert.equal(replay.status, 409)
  assert.equal((await replay.json()).error.code, "nonce_reused")

  const tamperedBody = await server.handle(
    request(fixture.identify, "identifyAccounts", { body: fixture.identify.body.replace("ref-a", "ref-b") }),
  )
  assert.equal(tamperedBody.status, 401)
  const wrongMac = await server.handle(
    request(fixture.identify, "identifyAccounts", { headers: { "x-modelrouter-managed-mac": "A".repeat(43) } }),
  )
  assert.equal(wrongMac.status, 401)
  const wrongIdentity = new RPCServer({
    scope,
    bridgeEpoch: "A".repeat(43),
    port,
    rpcKey: key,
    accounts: a,
  })
  assert.equal((await wrongIdentity.handle(request(fixture.identify, "identifyAccounts"))).status, 401)
})

test("native request parsing is closed and rejects duplicate keys", () => {
  assert.deepEqual(parseNativeRequest(fixture.list.body), { action: "listAccounts", payload: {} })
  assert.deepEqual(parseNativeRequest(fixture.identify.body), {
    action: "identifyAccounts",
    payload: { connection_refs: ["ref-a"] },
  })
  assert.throws(() => parseNativeRequest('{"version":1,"version":1,"action":"listAccounts","payload":{}}'), /duplicate/)
  assert.throws(() => parseNativeRequest('{"version":1,"action":"listAccounts","payload":{},"extra":1}'), /extra/)
  assert.throws(
    () => parseNativeRequest('{"version":1,"action":"identifyAccounts","payload":{"connection_refs":[]}}'),
    /connection_refs/,
  )
  assert.throws(
    () => parseNativeRequest('{"version":1,"action":"identifyAccounts","payload":{"connection_refs":["a","a"]}}'),
    /connection_ref/,
  )
})
