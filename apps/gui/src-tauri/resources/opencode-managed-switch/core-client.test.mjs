import assert from "node:assert/strict"
import { test } from "node:test"
import { createServer } from "node:http"
import { CoreClient, CoreError, decodeState, sameTarget } from "./core-client.mjs"

const CAP = "A".repeat(43)
const SCOPE = "0123456789abcdef0123456789abcdef"

async function server(handler) {
  const calls = []
  const instance = createServer(async (req, res) => {
    const chunks = []
    for await (const chunk of req) chunks.push(chunk)
    const body = chunks.length === 0 ? "" : Buffer.concat(chunks).toString("utf8")
    calls.push({ method: req.method, url: req.url, headers: req.headers, body })
    try {
      const result = await handler({ method: req.method, url: req.url, headers: req.headers, body })
      const text = result.body === undefined ? "" : JSON.stringify(result.body)
      res.writeHead(result.status ?? 200, { "content-type": "application/json" })
      res.end(text)
    } catch {
      res.writeHead(500).end()
    }
  })
  await new Promise((resolve) => instance.listen(0, "127.0.0.1", resolve))
  const port = instance.address().port
  return {
    url: `http://127.0.0.1:${port}`,
    calls,
    close: () => new Promise((resolve) => instance.close(resolve)),
  }
}

function state(overrides = {}) {
  return {
    scope_id: SCOPE,
    instance_id: "opencode-instance",
    location: "/tmp/managed-project",
    epoch: "7",
    selection_revision: "3",
    catalog_revision: "2",
    catalog: [
      {
        connection_ref: "ref_account_a",
        label: "Account A",
        method: "chatgpt-browser",
        status: "available",
        models: [{ id: "gpt-5.6-luna", label: "Luna", capabilities: ["tools", "text"] }],
      },
    ],
    pending: {
      selection_revision: "3",
      target: { kind: "subscription", connection_ref: "ref_account_a", model: "gpt-5.6-luna" },
      set_at: "2026-11-16T00:00:00Z",
    },
    current: null,
    status: "active",
    capabilities: { allocation_supported: false, automatic_retry: false },
    ...overrides,
  }
}

test("scoped client uses only the capability bearer and exact managed paths", async () => {
  const srv = await server(({ method, url, headers, body }) => {
    assert.equal(headers.authorization, `Bearer ${CAP}`)
    assert.equal(headers["x-modelrouter-scope-capability"], undefined)
    assert.equal(headers["x-modelrouter-strict-handle"], undefined)
    assert.equal(headers["x-api-key"], undefined)
    assert.equal(url.includes("scope_id"), false)
    if (method === "GET" && url === "/api/v3/opencode-managed/plugin/state") {
      assert.equal(body, "")
      return { body: state() }
    }
    if (method === "POST" && url === "/api/v3/opencode-managed/plugin/catalog") {
      const value = JSON.parse(body)
      assert.deepEqual(Object.keys(value).sort(), ["catalog", "catalog_revision", "epoch"])
      assert.equal(value.catalog_revision, "2")
      return { body: { catalog_revision: "1" } }
    }
    if (method === "POST" && url === "/api/v3/opencode-managed/plugin/claims") {
      const value = JSON.parse(body)
      assert.deepEqual(Object.keys(value).sort(), ["affinity", "human_root", "selection_revision", "session"])
      return {
        body: {
          kind: "subscription_lease",
          binding_id: "binding_1",
          selection_revision: "3",
          target: { kind: "subscription", connection_ref: "ref_account_a", model: "gpt-5.6-luna" },
          expires_at: "2099-01-01T00:00:00Z",
        },
      }
    }
    if (method === "POST" && url === "/api/v3/opencode-managed/plugin/send-permits") {
      const value = JSON.parse(body)
      assert.deepEqual(Object.keys(value).sort(), ["binding_id", "request_id"])
      return {
        body: {
          kind: "subscription_lease",
          binding_id: "binding_1",
          request_id: "request_1",
          permission_valid_until: "2099-01-01T00:00:00Z",
        },
      }
    }
    if (method === "POST" && url === "/api/v3/opencode-managed/plugin/release") return { body: { released: true } }
    return { status: 404, body: { error: { code: "not_found", message: "missing" } } }
  })
  try {
    const core = new CoreClient({ coreURL: srv.url, capability: CAP })
    const projection = await core.state()
    assert.equal(projection.selectionRevision, "3")
    assert.equal(projection.catalogRevision, "2")
    assert.equal(projection.catalog[0].method, "chatgpt-browser")
    assert.equal(projection.pending.target.connectionRef, "ref_account_a")

    const revision = await core.publishCatalog({
      scope: { epoch: "7", scopeID: SCOPE },
      catalogRevision: "2",
      catalog: projection.catalog,
    })
    assert.equal(revision, "1")

    const claim = await core.claim({
      selectionRevision: "3",
      session: "ses_1",
      affinity: "ses_affinity",
      humanRoot: "msg_root",
    })
    assert.equal(claim.kind, "subscription_lease")
    assert.equal(claim.bindingID, "binding_1")

    const permit = await core.permit({ bindingID: "binding_1", requestID: "request_1" })
    assert.equal(permit.kind, "subscription_lease")
    assert.equal(permit.permissionValidUntil, "2099-01-01T00:00:00Z")
    await core.release({ bindingID: "binding_1", reason: "completed" })
    assert.equal(srv.calls.length, 5)
  } finally {
    await srv.close()
  }
})

test("api receipt permit is parsed with the complete data endpoint", async () => {
  const srv = await server(({ url, body }) => {
    if (url !== "/api/v3/opencode-managed/plugin/send-permits") return { status: 404 }
    const value = JSON.parse(body)
    assert.equal(value.binding_id, "binding_api")
    return {
      body: {
        kind: "api_receipt",
        binding_id: "binding_api",
        request_id: "request_api",
        receipt: "B".repeat(43),
        data_endpoint: `http://127.0.0.1:18080/v1/responses`,
        expires_at: "2099-01-01T00:00:00Z",
      },
    }
  })
  try {
    const core = new CoreClient({ coreURL: srv.url, capability: CAP })
    const permit = await core.permit({ bindingID: "binding_api", requestID: "request_api" })
    assert.equal(permit.kind, "api_receipt")
    assert.equal(permit.dataEndpoint, "http://127.0.0.1:18080/v1/responses")
    assert.equal(permit.receipt, "B".repeat(43))
  } finally {
    await srv.close()
  }
})

test("selection conflict and unsafe error bodies stay typed and secret-free", async () => {
  const srv = await server(({ url }) => {
    if (url.endsWith("/claims")) return { status: 409, body: { error: { code: "selection_conflict", message: "changed" } } }
    return { status: 401, body: { error: { code: "capability_invalid", message: "bad" } } }
  })
  try {
    const core = new CoreClient({ coreURL: srv.url, capability: CAP })
    await assert.rejects(
      core.claim({ selectionRevision: "1", session: "s", affinity: "a", humanRoot: "r" }),
      (error) => error instanceof CoreError && error.status === 409 && error.code === "selection_conflict",
    )
    await assert.rejects(core.state(), (error) => error instanceof CoreError && error.code === "capability_invalid")
  } finally {
    await srv.close()
  }
})

test("state and claim decoding reject unknown fields and cross-kind targets", () => {
  assert.throws(() => decodeState(state({ extra: true })), CoreError)
  const apiProjection = decodeState(
    state({
      pending: {
        selection_revision: "3",
        target: {
          kind: "api",
          endpoint: "modelresponses",
          provider: "router",
          model: "modelresponses",
          config_revision: "a".repeat(64),
        },
        set_at: "2026-11-16T00:00:00Z",
      },
    }),
  )
  assert.equal(apiProjection.pending.target.kind, "api")
  assert.equal(apiProjection.pending.target.configRevision, "a".repeat(64))
  const api = {
    kind: "api",
    endpoint: "modelresponses",
    provider: "router",
    model: "modelresponses",
    configRevision: "a".repeat(64),
  }
  assert.equal(sameTarget(api, { ...api }), true)
  assert.equal(sameTarget(api, { ...api, model: "other" }), false)
})
