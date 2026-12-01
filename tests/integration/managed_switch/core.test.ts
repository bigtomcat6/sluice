import "./env"
import "./guard"
import { afterAll, beforeAll, describe, expect, test } from "bun:test"
import { paths, writeEvidence } from "./env"
import { configureCanonicalUpstream } from "./guard"
import { startFakeUpstreams } from "./upstream"
import { startCore, type Core } from "./core"

let upstream: ReturnType<typeof startFakeUpstreams>
let core: Core

beforeAll(async () => {
  upstream = startFakeUpstreams()
  configureCanonicalUpstream(upstream.origin)
  core = await startCore({
    binary: process.env.MR_MANAGED_ROUTER_BIN ?? "",
    upstreamOrigin: upstream.origin,
    instance: "managed-core-acceptance",
    location: paths.project,
    epoch: "1",
  })
})

afterAll(async () => {
  await core?.stop().catch(() => undefined)
  upstream?.stop()
})

const apiTarget = () => ({
  kind: "api" as const,
  endpoint: "modelresponses",
  provider: "a",
  model: "modelresponses",
  config_revision: core.configRevision,
})

describe("managed Core authority and data edge", () => {
  test("API target claim, single-use receipt, JSON and SSE data edge", async () => {
    expect(core.configRevision).toMatch(/^[0-9a-f]{64}$/)
    const state0 = await core.state()
    expect(state0.selection_revision).toBe("0")
    const selected = await core.select("0", apiTarget())
    expect((selected.pending as Record<string, unknown>).selection_revision).toBe("1")

    const claim = await core.claim({
      selectionRevision: "1",
      session: "managed-session",
      affinity: "affinity",
      humanRoot: "root-1",
    })
    expect(claim.kind).toBe("api_receipt")
    expect((claim.target as Record<string, unknown>).kind).toBe("api")
    expect(String(claim.expires_at)).toMatch(/^20\d\d-\d\d-\d\dT/)
    const bindingID = claim.binding_id as string

    const permit = await core.permit(bindingID, "req-json")
    expect(permit.kind).toBe("api_receipt")
    expect(permit.data_endpoint).toBe(`${core.dataURL}/v1/responses`)
    expect(permit.data_endpoint).not.toContain("/v1/chat/completions")
    expect(String(permit.expires_at)).toMatch(/^20\d\d-\d\d-\d\dT/)
    expect(typeof permit.receipt).toBe("string")
    const receipt = permit.receipt as string

    const jsonBody = JSON.stringify({
      model: "modelresponses",
      input: [{ type: "message", role: "user", content: [{ type: "input_text", text: "synthetic json" }] }],
      stream: false,
    })
    const first = await core.data("/v1/responses", receipt, jsonBody)
    expect(first.status).toBe(200)
    const firstText = await first.text()
    expect(firstText).toContain('"status":"completed"')
    const apiWire = () => upstream.wire.filter((entry) => entry.server === "api")
    expect(apiWire().length).toBe(1)

    const replay = await core.data("/v1/responses", receipt, jsonBody)
    expect(replay.status).toBe(401)
    expect(apiWire().length).toBe(1)

    const duplicate = await core.permit(bindingID, "req-json").catch((error) => String(error))
    expect(String(duplicate)).toContain("permit_consumed")

    const permit2 = await core.permit(bindingID, "req-sse")
    const sseBody = JSON.stringify({
      model: "modelresponses",
      input: [{ type: "message", role: "user", content: [{ type: "input_text", text: "synthetic sse" }] }],
      stream: true,
    })
    const second = await core.data("/v1/responses", permit2.receipt as string, sseBody)
    expect(second.status).toBe(200)
    const secondText = await second.text()
    expect(secondText).toContain("response.completed")
    expect(apiWire().length).toBe(2)

    await core.release(bindingID, "completed")
    const afterRelease = await core.permit(bindingID, "req-after-release").catch((error) => String(error))
    expect(String(afterRelease)).toContain("binding_terminal")

    writeEvidence("10-core-api-edge.json", {
      result: "PASS",
      required: true,
      target: "core.api-edge",
      configRevision: core.configRevision,
      selection: selected.pending,
      claim,
      permit: {
        kind: permit.kind,
        bindingID: permit.binding_id,
        requestID: permit.request_id,
        dataEndpoint: permit.data_endpoint,
        expiresAt: permit.expires_at,
        receiptDigest: new Bun.CryptoHasher("sha256").update(receipt).digest("hex"),
      },
      firstStatus: first.status,
      firstHasCompleted: firstText.includes('"status":"completed"'),
      replayStatus: replay.status,
      duplicatePermit: String(duplicate),
      secondStatus: second.status,
      secondHasCompleted: secondText.includes("response.completed"),
      afterRelease: String(afterRelease),
      upstreamApiSends: apiWire().length,
      wire: apiWire().map((entry) => ({
        path: entry.path,
        authorizationKind: entry.authorizationKind,
        authorizationDigest: entry.authorizationDigest,
        model: entry.model,
        bodyDigest: entry.bodyDigest,
      })),
    })
  })

  test("subscription permit is a lease with no Core data endpoint or receipt", async () => {
    const state = await core.state()
    const revision = state.selection_revision as string
    const catalogRevision = await core.publishCatalog([
      {
        connection_ref: "synthetic-connection-ref",
        label: "Synthetic account",
        method: "chatgpt-token-sharing",
        status: "available",
        models: [{ id: "gpt-5.6-sol", label: "gpt-5.6-sol", capabilities: ["tools", "text"] }],
      },
    ])
    expect(catalogRevision).toBe("1")
    const selected = await core.select(revision, {
      kind: "subscription",
      connection_ref: "synthetic-connection-ref",
      model: "gpt-5.6-sol",
    })
    const pending = selected.pending as Record<string, unknown>
    expect(pending.selection_revision).toBe("2")

    const claim = await core.claim({
      selectionRevision: "2",
      session: "managed-subscription",
      affinity: "affinity-2",
      humanRoot: "root-2",
    })
    expect(claim.kind).toBe("subscription_lease")
    const permit = await core.permit(claim.binding_id as string, "req-lease")
    expect(permit.kind).toBe("subscription_lease")
    expect(permit.receipt).toBeUndefined()
    expect(permit.data_endpoint).toBeUndefined()
    expect(typeof permit.permission_valid_until).toBe("string")

    const permit2 = await core.permit(claim.binding_id as string, "req-lease-2")
    expect(permit2.kind).toBe("subscription_lease")
    expect(permit2.permission_valid_until).toBeTruthy()
    const duplicateLease = await core.permit(claim.binding_id as string, "req-lease").catch((error) => String(error))
    expect(String(duplicateLease)).toContain("permit_consumed")
    const beforeLeaseAuth = upstream.wire.length
    const leaseAsDataAuth = await core.data("/v1/responses", permit.permission_valid_until as string, "{}")
    expect(leaseAsDataAuth.status).toBe(401)
    expect(upstream.wire.length).toBe(beforeLeaseAuth)

    writeEvidence("11-core-subscription-lease.json", {
      result: "PASS",
      required: true,
      target: "core.subscription-lease",
      catalogRevision,
      selection: selected.pending,
      claim,
      permit,
      permit2,
      duplicateLease: String(duplicateLease),
      leaseAsDataAuth: leaseAsDataAuth.status,
      noDataEdgeSecret: true,
      zeroNewUpstream: upstream.wire.length === beforeLeaseAuth,
    })
  })

  test("API request containing unsupported bound state is rejected, not stripped", async () => {
    const state = await core.state()
    const revision = state.selection_revision as string
    const selected = await core.select(revision, apiTarget())
    const pending = selected.pending as Record<string, unknown>
    expect(pending.selection_revision).toBe("3")
    const claim = await core.claim({
      selectionRevision: "3",
      session: "managed-phase",
      affinity: "affinity-phase",
      humanRoot: "root-phase",
    })
    const permit = await core.permit(claim.binding_id as string, "req-phase")
    const before = upstream.wire.filter((entry) => entry.server === "api").length
    const body = JSON.stringify({
      model: "modelresponses",
      input: [{ type: "item_reference", id: "msg_upstream" }],
      stream: false,
    })
    const response = await core.data("/v1/responses", permit.receipt as string, body)
    const text = await response.text()
    const error = JSON.parse(text) as { error?: { type?: string; code?: string } }
    expect(response.status).toBe(400)
    expect(error.error?.type).toBe("unsupported_feature")
    expect(error.error?.code).toBe("unsupported_feature")
    expect(text).not.toContain("json-answer")
    expect(upstream.wire.filter((entry) => entry.server === "api").length).toBe(before)
    writeEvidence("14-core-bound-state-reject.json", {
      result: "PASS",
      required: true,
      target: "core.api-bound-state-reject",
      status: response.status,
      body: text,
      zeroNewUpstream: true,
    })
  })

  test("control bearer and scope capability are not interchangeable", async () => {
    const controlAsPlugin = await fetch(`${core.controlURL}/api/v3/opencode-managed/plugin/state`, {
      headers: { authorization: `Bearer ${core.controlToken}` },
    })
    expect(controlAsPlugin.status).toBe(401)
    const pluginAsControl = await fetch(`${core.controlURL}/api/v3/opencode-managed/scopes`, {
      headers: { authorization: `Bearer ${core.capability}` },
    })
    expect(pluginAsControl.status).toBe(401)
    writeEvidence("12-core-auth-separation.json", {
      result: "PASS",
      required: true,
      target: "core.auth-separation",
      controlBearerOnPluginState: controlAsPlugin.status,
      scopeCapabilityOnControlList: pluginAsControl.status,
    })
  })

  test("revoke destroys the capability and no late send is authorized", async () => {
    const before = upstream.wire.filter((entry) => entry.server === "api").length
    await core.control(`/api/v3/opencode-managed/scopes/${core.scopeID}`, "DELETE")
    const late = await core.claim({
      selectionRevision: "2",
      session: "late-session",
      affinity: "late-affinity",
      humanRoot: "late-root",
    }).catch((error) => String(error))
    expect(String(late)).toContain("capability_invalid")
    expect(upstream.wire.filter((entry) => entry.server === "api").length).toBe(before)
    writeEvidence("13-core-revoke.json", {
      result: "PASS",
      required: true,
      target: "core.revoke",
      lateClaim: String(late),
      zeroNewUpstream: true,
    })
  })
})
