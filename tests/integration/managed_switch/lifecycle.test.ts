import "./env"
import "./guard"
import { readFileSync } from "node:fs"
import { randomBytes } from "node:crypto"
import { join } from "node:path"
import { afterAll, beforeAll, describe, expect, test } from "bun:test"
import { paths, runDir, writeEvidence } from "./env"
import { configureCanonicalUpstream, networkState as netState } from "./guard"
import { startFakeUpstreams } from "./upstream"
import { startCore, type Core } from "./core"
import { bootHost, type HostBundle } from "./host"

let upstream: ReturnType<typeof startFakeUpstreams>
let core: Core

beforeAll(async () => {
  upstream = startFakeUpstreams()
  configureCanonicalUpstream(upstream.origin)
  core = await startCore({
    binary: process.env.MR_MANAGED_ROUTER_BIN ?? "",
    upstreamOrigin: upstream.origin,
    instance: "managed-lifecycle-acceptance",
    location: paths.project,
    epoch: "1",
  })
})

afterAll(async () => {
  await core?.stop().catch(() => undefined)
  upstream?.stop()
})

type Rendezvous = {
  bridge_epoch: string
  port: number
  pairing_epoch: string
  scope_id: string
  instance_id: string
  location: string
  rpc_key: string
  process_start_sec: number
  process_start_usec: number
}

function readRendezvous(): Rendezvous {
  return JSON.parse(readFileSync(join(core.pairingRoot, "rendezvous.json"), "utf8")) as Rendezvous
}

async function prepareAndSend(host: HostBundle) {
  await host.connectMethod("chatgpt-token-sharing", "synthetic-chatgpt-token-sharing")
  const listed = await host.listAccounts()
  const catalog = listed.catalog as Array<Record<string, unknown>>
  const chosen = catalog.find((entry) => typeof entry.label === "string" && entry.label.includes("chatgpt-token-sharing"))
  expect(chosen).toBeDefined()
  const ref = chosen!.connection_ref as string
  await host.identifyAccounts([ref])
  const state = await core.state()
  const revision = state.selection_revision as string
  await core.select(revision, { kind: "subscription", connection_ref: ref, model: "gpt-5.6-sol" })
  const session = await host.createSession("lifecycle turn")
  await host.prompt(session.id, "lifecycle first turn")
  await host.wait(session.id)
  return { ref, sessionID: session.id }
}

describe("managed product lifecycle", () => {
  test("provider registration disposes, old bridge URL closes, and a reload rejects the old binding with a valid cap/scope", async () => {
    const host1 = await bootHost({
      core,
      resourceDir: process.env.MR_MANAGED_RESOURCE_DIR ?? "",
      opencodeSrc: process.env.MR_MANAGED_OPENCODE_SRC ?? "",
    })
    const first = await prepareAndSend(host1)
    const oldRendezvous = readRendezvous()
    const oldState = await core.state()
    const oldBinding = oldState.current as Record<string, unknown>
    expect(oldBinding.binding_id).toBeTruthy()
    const oldURL = `http://127.0.0.1:${oldRendezvous.port}/v1/responses`
    await host1.close()

    const oldURLResult = await fetch(oldURL, {
      method: "POST",
      headers: { "content-type": "application/json" },
      body: "{}",
    })
      .then((response) => ({ status: response.status }))
      .catch((error) => ({ error: String(error) }))
    expect("error" in oldURLResult).toBe(true)

    const host2 = await bootHost({
      core,
      resourceDir: process.env.MR_MANAGED_RESOURCE_DIR ?? "",
      opencodeSrc: process.env.MR_MANAGED_OPENCODE_SRC ?? "",
    })
    const newRendezvous = readRendezvous()
    expect(newRendezvous.port).not.toBe(oldRendezvous.port)
    expect(newRendezvous.bridge_epoch).not.toBe(oldRendezvous.bridge_epoch)
    const models = await host2.host.model.list({})
    expect(
      models.data.some(
        (item: { providerID: string; id: string }) =>
          item.providerID === "modelrouter-managed" && item.id === "modelresponses",
      ),
    ).toBe(true)

    const { encodeScope } = await import(`${process.env.MR_MANAGED_RESOURCE_DIR}/scope.mjs`)
    const oldScope = encodeScope({
      scopeID: oldRendezvous.scope_id,
      instanceID: oldRendezvous.instance_id,
      location: oldRendezvous.location,
      epoch: oldRendezvous.pairing_epoch,
    })
    const beforeReplay = upstream.wire.length
    const replay = await fetch(`http://127.0.0.1:${newRendezvous.port}/v1/responses`, {
      method: "POST",
      headers: {
        "content-type": "application/json",
        "x-modelrouter-bridge-auth": core.capability,
        "x-modelrouter-scope": oldScope,
        "x-modelrouter-binding": String(oldBinding.binding_id),
        "x-modelrouter-managed-request": "old-binding-replay-request-0001",
        "x-opencode-session-id": first.sessionID,
      },
      body: JSON.stringify({ model: "modelresponses", input: [] }),
    })
    const replayBody = (await replay.json()) as { error?: { code?: string } }
    expect(replay.status).toBe(409)
    expect(replayBody.error?.code).toBe("unknown_binding")
    expect(upstream.wire.length).toBe(beforeReplay)

    const nativeRPC = await import(`${process.env.MR_MANAGED_RESOURCE_DIR}/native-rpc.mjs`)
    const oldBody = JSON.stringify({ version: 1, action: "listAccounts", payload: {} })
    const oldNonce = randomBytes(16).toString("base64url")
    const oldRequestMac = nativeRPC.rpcMac(
      oldRendezvous.rpc_key,
      nativeRPC.canonicalFields(
        nativeRPC.requestFields({
          scope: {
            scopeID: oldRendezvous.scope_id,
            instanceID: oldRendezvous.instance_id,
            location: oldRendezvous.location,
            epoch: oldRendezvous.pairing_epoch,
          },
          bridgeEpoch: oldRendezvous.bridge_epoch,
          port: oldRendezvous.port,
          nonce: oldNonce,
          action: "listAccounts",
          bodyHash: nativeRPC.sha256Hex(oldBody),
        }),
      ),
    )
    const oldRPCReplay = await fetch(`http://127.0.0.1:${newRendezvous.port}/v1/modelrouter-managed/rpc`, {
      method: "POST",
      headers: {
        "content-type": "application/json",
        "x-modelrouter-managed-version": "1",
        "x-modelrouter-managed-nonce": oldNonce,
        "x-modelrouter-managed-mac": oldRequestMac,
      },
      body: oldBody,
    })
    expect(oldRPCReplay.status).toBe(401)
    expect(upstream.wire.length).toBe(beforeReplay)

    const beforeRevoke = upstream.wire.length
    await core.control(`/api/v3/opencode-managed/scopes/${core.scopeID}`, "DELETE")
    const revokedSession = await host2.createSession("revoked scope")
    const revokedPrompt = await host2
      .prompt(revokedSession.id, "must not send after revoke")
      .then(() => ({ accepted: true }))
      .catch((error) => ({ accepted: false, error: String(error) }))
    await host2.wait(revokedSession.id).catch(() => undefined)
    expect(upstream.wire.length).toBe(beforeRevoke)

    await core.stop()
    const beforeUnreachable = upstream.wire.length
    const unreachableSession = await host2.createSession("core unreachable")
    const unreachablePrompt = await host2
      .prompt(unreachableSession.id, "must not send with Core down")
      .then(() => ({ accepted: true }))
      .catch((error) => ({ accepted: false, error: String(error) }))
    await host2.wait(unreachableSession.id).catch(() => undefined)
    expect(upstream.wire.length).toBe(beforeUnreachable)
    await host2.close()

    const host3 = await bootHost({
      core,
      resourceDir: process.env.MR_MANAGED_RESOURCE_DIR ?? "",
      opencodeSrc: process.env.MR_MANAGED_OPENCODE_SRC ?? "",
      includeProduct: false,
    })
    const without = await host3.host.model.list({})
    expect(
      without.data.some(
        (item: { providerID: string; id: string }) =>
          item.providerID === "modelrouter-managed" && item.id === "modelresponses",
      ),
    ).toBe(false)
    await host3.close()

    writeEvidence("20-lifecycle-reload.json", {
      result: "PASS",
      required: true,
      target: "lifecycle.old-epoch-cap",
      oldBridge: { port: oldRendezvous.port, bridgeEpoch: oldRendezvous.bridge_epoch },
      newBridge: { port: newRendezvous.port, bridgeEpoch: newRendezvous.bridge_epoch },
      oldURL: oldURLResult,
      oldBindingID: oldBinding.binding_id,
      replay: {
        status: replay.status,
        code: replayBody.error?.code,
        capAcceptedNotMissing: replay.status !== 401,
        oldScopeEpoch: oldRendezvous.pairing_epoch,
        newScopeEpoch: newRendezvous.pairing_epoch,
        oldEpochRejectedAsUnknownBinding: replayBody.error?.code === "unknown_binding",
        oldHandlePresent: true,
        zeroNewUpstream: upstream.wire.length === beforeReplay,
      },
      oldNativeRPCReplay: {
        status: oldRPCReplay.status,
        oldRPCKeyDigest: new Bun.CryptoHasher("sha256").update(oldRendezvous.rpc_key).digest("hex"),
        oldBridgeEpochPresent: oldRendezvous.bridge_epoch.length === 43,
        oldPort: oldRendezvous.port,
        newPort: newRendezvous.port,
        processStartUsec: oldRendezvous.process_start_usec,
        rejected: oldRPCReplay.status === 401,
      },
      revoke: {
        prompt: revokedPrompt,
        zeroNewUpstream: upstream.wire.length === beforeRevoke,
      },
      coreUnreachable: {
        prompt: unreachablePrompt,
        zeroNewUpstream: upstream.wire.length === beforeUnreachable,
      },
      reloadProviderVisible: true,
      afterDisposeProviderVisible: false,
      leafTraps: (globalThis.__MR_MANAGED_LEAF_TRAPS__ ?? []).length,
      network: netState(),
    })
  })
})
