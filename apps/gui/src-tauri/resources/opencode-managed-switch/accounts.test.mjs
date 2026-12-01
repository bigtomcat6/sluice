import assert from "node:assert/strict"
import { test } from "node:test"
import { AccountActions } from "./accounts.mjs"
import { connectionRef } from "./scope.mjs"

const SCOPE = {
  scopeID: "0123456789abcdef0123456789abcdef",
  instanceID: "opencode-instance",
  location: "/tmp/managed-project",
  epoch: "7",
}

function core(overrides = {}) {
  const calls = []
  let revision = "2"
  return {
    calls,
    async state() {
      return {
        catalogRevision: revision,
        catalog: [],
      }
    },
    async publishCatalog(input) {
      calls.push(structuredClone(input))
      if (calls.length === 1 && overrides.conflict) {
        const error = new Error("conflict")
        error.code = "catalog_conflict"
        throw error
      }
      revision = String(Number(revision) + 1)
      return revision
    },
  }
}

function integration(connections, resolver = async () => undefined) {
  const resolves = []
  return {
    resolves,
    async get() {
      return {
        data: {
          id: "openai",
          methods: [{ id: "chatgpt-browser", type: "oauth", label: "Browser" }],
          connections,
        },
      }
    },
    connection: {
      async resolve(connection) {
        resolves.push(connection)
        return resolver(connection)
      },
    },
  }
}

function native(id, label = "Same label") {
  return { type: "credential", id, label, method: "oauth" }
}

function credential(methodID, accountID) {
  return {
    type: "oauth",
    methodID,
    refresh: "refresh-not-real",
    access: "access-not-real",
    expires: Date.now() + 60_000,
    metadata: methodID === "chatgpt-token-sharing" ? { clientID: "client", scopes: [] } : { accountID },
  }
}

test("listAccounts never resolves and keeps an unidentified native connection unknown", async () => {
  const coreClient = core()
  const integrationClient = integration([native("cred_a")])
  const turns = { connections: new Map(), setConnections(value) { this.connections = value }, setCatalog() {} }
  const actions = new AccountActions({ scope: SCOPE, core: coreClient, integration: integrationClient, turns })
  const result = await actions.listAccounts()
  assert.equal(integrationClient.resolves.length, 0)
  assert.equal(result.catalog.length, 1)
  assert.equal(result.catalog[0].method, "unknown")
  assert.equal(result.catalog[0].status, "unknown")
  assert.deepEqual(result.catalog[0].models, [])
  assert.equal(result.catalog[0].connection_ref, connectionRef(SCOPE, "cred_a"))
})

test("identifyAccounts resolves only selected refs and publishes safe entries", async () => {
  const coreClient = core()
  const integrationClient = integration([native("cred_a"), native("cred_b")], async (connection) => {
    return connection.id === "cred_a" ? credential("chatgpt-browser", "account-a") : credential("chatgpt-token-sharing")
  })
  const turns = { connections: new Map(), setConnections(value) { this.connections = value }, setCatalog() {} }
  const actions = new AccountActions({ scope: SCOPE, core: coreClient, integration: integrationClient, turns })
  await actions.listAccounts()
  const ref = connectionRef(SCOPE, "cred_a")
  const result = await actions.identifyAccounts({ connection_refs: [ref] })
  assert.equal(integrationClient.resolves.length, 1)
  assert.equal(integrationClient.resolves[0].id, "cred_a")
  assert.equal(result.catalog.length, 1)
  assert.equal(result.catalog[0].method, "chatgpt-browser")
  assert.equal(result.catalog[0].status, "available")
  assert.ok(result.catalog[0].models.some((model) => model.id === "gpt-5.6-luna"))
  assert.equal(JSON.stringify(coreClient.calls[0]).includes("access-not-real"), false)
  assert.equal(JSON.stringify(coreClient.calls[0]).includes("account-a"), false)
  assert.equal(coreClient.calls[0].catalog.length, 1)
})

test("same label does not re-bind; a removed native ref is invalid", async () => {
  const coreClient = core()
  const integrationClient = integration([native("cred_a")], async () => credential("chatgpt-browser", "account-a"))
  const turns = { connections: new Map(), setConnections(value) { this.connections = value }, setCatalog() {} }
  const actions = new AccountActions({ scope: SCOPE, core: coreClient, integration: integrationClient, turns })
  await actions.listAccounts()
  const refA = connectionRef(SCOPE, "cred_a")
  await actions.identifyAccounts({ connection_refs: [refA] })

  const replaced = integration([native("cred_b")], async () => credential("chatgpt-browser", "account-b"))
  const next = new AccountActions({ scope: SCOPE, core: coreClient, integration: replaced, turns })
  await next.listAccounts()
  await assert.rejects(next.identifyAccounts({ connection_refs: [refA] }), /unavailable/)
  const refB = connectionRef(SCOPE, "cred_b")
  assert.notEqual(refA, refB)
  await next.identifyAccounts({ connection_refs: [refB] })
  const last = coreClient.calls.at(-1)
  assert.equal(last.catalog.length, 1)
  assert.equal(last.catalog[0].connection_ref, refB)
})

test("catalog revision conflict is re-read and retried", async () => {
  const coreClient = core({ conflict: true })
  const integrationClient = integration([native("cred_a")], async () => credential("chatgpt-browser", "account-a"))
  const actions = new AccountActions({ scope: SCOPE, core: coreClient, integration: integrationClient })
  await actions.listAccounts()
  const ref = connectionRef(SCOPE, "cred_a")
  await actions.identifyAccounts({ connection_refs: [ref] })
  assert.equal(coreClient.calls.length, 2)
})
