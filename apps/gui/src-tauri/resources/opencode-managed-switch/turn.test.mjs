import assert from "node:assert/strict"
import { test } from "node:test"
import { TurnState, TurnError, sessionAffinity } from "./turn.mjs"
import { connectionRef } from "./scope.mjs"
import { ProvenanceLedger } from "./ledger.mjs"
import { createProvenanceRecord, credentialIdentityDigest } from "./provenance.mjs"
import { historyDigest } from "./portable.mjs"
import { normalizeTargetIdentity, targetIdentity } from "./profiles.mjs"
import { chmodSync, mkdirSync, mkdtempSync, readFileSync, readdirSync, rmSync, symlinkSync, unlinkSync, writeFileSync } from "node:fs"
import { join } from "node:path"
import { tmpdir } from "node:os"

const SCOPE = {
  scopeID: "0123456789abcdef0123456789abcdef",
  instanceID: "opencode-instance",
  location: "/tmp/managed-project",
  epoch: "7",
}
const CONNECTION_ID = "cred_turn"
const REF = connectionRef(SCOPE, CONNECTION_ID)

function credential(access = "access-not-real", account = "account-a") {
  return {
    type: "oauth",
    methodID: "chatgpt-browser",
    refresh: "refresh-not-real",
    access,
    expires: Date.now() + 60_000,
    metadata: { accountID: account },
  }
}

function catalogEntry() {
  return {
    connection_ref: REF,
    label: "Account A",
    method: "chatgpt-browser",
    status: "available",
    models: [{ id: "gpt-5.6-luna", label: "Luna", capabilities: ["tools", "text"] }],
  }
}

function core(options = {}) {
  const claims = []
  const releases = []
  let conflicts = options.conflicts ?? 0
  return {
    claims,
    releases,
    async state() {
      return {
        selectionRevision: "3",
        catalogRevision: "1",
        catalog: options.emptyCatalog ? [] : [catalogEntry()],
        pending: options.noPending
          ? undefined
          : {
              selectionRevision: "3",
              target: { kind: "subscription", connectionRef: REF, model: "gpt-5.6-luna" },
            },
      }
    },
    async claim(input) {
      claims.push(input)
      if (conflicts > 0) {
        conflicts--
        const error = new Error("conflict")
        error.code = "selection_conflict"
        throw error
      }
      return {
        kind: "subscription_lease",
        bindingID: `binding_${claims.length}`,
        selectionRevision: input.selectionRevision,
        target: { kind: "subscription", connectionRef: REF, model: "gpt-5.6-luna" },
        expiresAt: "2099-01-01T00:00:00Z",
      }
    },
    async release(input) {
      releases.push(input)
      return true
    },
  }
}

function state(overrides = {}) {
  const dir = mkdtempSync(join(tmpdir(), "managed-turn-"))
  chmodSync(dir, 0o700)
  const ledger = new ProvenanceLedger(dir)
  const resolves = []
  const turn = new TurnState({
    scope: SCOPE,
    core: overrides.core ?? core(),
    bridgeEpoch: "A".repeat(43),
    ledger,
    sessionInfo: async (sessionID) => ({ id: sessionID, parentID: "ses_parent" }),
    resolveCredential: async (connection) => {
      resolves.push(connection)
      return overrides.credential ?? credential()
    },
    connections: new Map([[REF, { type: "credential", id: CONNECTION_ID, label: "Account A", method: "oauth" }]]),
    ...overrides,
  })
  turn.hooks.ready = true
  return { turn, resolves, ledger, dir }
}

function context(sessionID, root, options = {}) {
  return {
    sessionID,
    model: { providerID: "modelrouter-managed", id: "modelresponses" },
    messages: [{ id: root, role: "user", content: [{ type: "text", text: "hello" }] }],
    options,
  }
}

test("prompt enqueue does not claim; the first context claims and freezes once", async () => {
  const c = core()
  const s = state({ core: c })
  s.turn.recordPrompt({ sessionID: "ses_1", messageID: "msg_root_1" })
  assert.equal(c.claims.length, 0)
  assert.equal(s.resolves.length, 0)

  const options = await s.turn.applyContext(context("ses_1", "msg_root_1"))
  assert.equal(c.claims.length, 1)
  assert.equal(c.claims[0].selectionRevision, "3")
  assert.equal(c.claims[0].session, "ses_1")
  assert.equal(c.claims[0].affinity, "ses_parent")
  assert.equal(c.claims[0].humanRoot, "msg_root_1")
  assert.equal(s.resolves.length, 1)
  assert.equal(options.managedBinding.handle.length >= 24, true)
  const binding = s.turn.get(options.managedBinding.handle)
  assert.equal(binding.state, "active")
  assert.equal(binding.credential.methodID, "chatgpt-browser")
  assert.equal(binding.historyTarget.model, "gpt-5.6-luna")
  assert.match(binding.credential.identityDigest, /^[0-9a-f]{64}$/)
})

test("tool continuation reuses the original claim and credential snapshot", async () => {
  const c = core()
  let nextCredential = credential()
  const s = state({
    core: c,
    credential: nextCredential,
  })
  s.turn.resolveCredential = async (connection) => {
    s.resolves.push(connection)
    return nextCredential
  }
  s.turn.recordPrompt({ sessionID: "ses_1", messageID: "msg_root_1" })
  const first = await s.turn.applyContext(context("ses_1", "msg_root_1"))
  const binding = s.turn.get(first.managedBinding.handle)
  const digest = binding.credential.identityDigest

  nextCredential = credential("different-access", "account-b")
  const second = await s.turn.applyContext(
    context("ses_1", "msg_root_1", { managedBinding: { handle: binding.handle, epoch: s.turn.bridgeEpoch } }),
  )
  assert.equal(second.managedBinding.handle, binding.handle)
  assert.equal(c.claims.length, 1)
  assert.equal(s.resolves.length, 1)
  assert.equal(binding.credential.identityDigest, digest)
})

test("a new root claims the next pending selection; no pending fails closed", async () => {
  const c = core()
  const s = state({ core: c })
  s.turn.recordPrompt({ sessionID: "ses_1", messageID: "msg_root_1" })
  await s.turn.applyContext(context("ses_1", "msg_root_1"))
  s.turn.recordPrompt({ sessionID: "ses_1", messageID: "msg_root_2" })
  await s.turn.applyContext(context("ses_1", "msg_root_2"))
  assert.equal(c.claims.length, 2)
  assert.equal(c.claims[1].humanRoot, "msg_root_2")

  const empty = state({ core: core({ noPending: true }) })
  empty.turn.recordPrompt({ sessionID: "ses_2", messageID: "msg_root_3" })
  await assert.rejects(
    empty.turn.applyContext(context("ses_2", "msg_root_3")),
    (error) => error instanceof TurnError && error.code === "pending_unavailable",
  )
})

test("selection conflict is re-read and retried; a sealed binding never revives", async () => {
  const c = core({ conflicts: 1 })
  const s = state({ core: c })
  s.turn.recordPrompt({ sessionID: "ses_1", messageID: "msg_root_1" })
  const options = await s.turn.applyContext(context("ses_1", "msg_root_1"))
  assert.equal(c.claims.length, 2)
  const binding = s.turn.get(options.managedBinding.handle)
  await s.turn.seal("cancelled")
  assert.equal(binding.state, "sealed")
  assert.equal(c.releases.length, 1)
  await assert.rejects(
    s.turn.applyContext(
      context("ses_1", "msg_root_1", { managedBinding: { handle: binding.handle, epoch: s.turn.bridgeEpoch } }),
    ),
    (error) => error instanceof TurnError && error.code === "binding_terminal",
  )
})

test("public session affinity follows parentID, fork.sessionID then id", () => {
  assert.equal(sessionAffinity({ id: "ses_root" }), "ses_root")
  assert.equal(sessionAffinity({ id: "ses_child", parentID: "ses_parent" }), "ses_parent")
  assert.equal(sessionAffinity({ id: "ses_fork", fork: { sessionID: "ses_source" } }), "ses_source")
  assert.throws(() => sessionAffinity({ id: "ses_bad", parentID: "" }), TurnError)
})

test("a multi-root context batch is rejected instead of guessing", async () => {
  const s = state({ core: core() })
  s.turn.recordPrompt({ sessionID: "ses_1", messageID: "msg_root_1" })
  s.turn.recordPrompt({ sessionID: "ses_1", messageID: "msg_root_2" })
  await assert.rejects(
    s.turn.applyContext({
      sessionID: "ses_1",
      model: { providerID: "modelrouter-managed", id: "modelresponses" },
      messages: [
        { id: "msg_root_1", role: "user", content: [{ type: "text", text: "one" }] },
        { id: "msg_root_2", role: "user", content: [{ type: "text", text: "two" }] },
      ],
      options: {},
    }),
    (error) => error instanceof TurnError && error.code === "turn_ambiguous",
  )
})

test("an expired frozen credential is never re-resolved", async () => {
  const c = core()
  let calls = 0
  const s = state({
    core: c,
    credential: credential(),
  })
  s.turn.resolveCredential = async () => {
    calls++
    return credential("access", `account-${calls}`)
  }
  s.turn.recordPrompt({ sessionID: "ses_1", messageID: "msg_root_1" })
  const options = await s.turn.applyContext(context("ses_1", "msg_root_1"))
  const binding = s.turn.get(options.managedBinding.handle)
  const original = binding.credential
  binding.credential = Object.freeze({ ...original, value: { ...original.value, expires: Date.now() - 1 } })
  await s.turn.ensureCredential(binding)
  assert.equal(calls, 1)
  assert.equal(binding.credential.value.expires < Date.now(), true)
})

function frozenTarget(account = "account-old", access = "access-old", refresh = "refresh-old") {
  const identity = targetIdentity({
    kind: "subscription",
    integrationID: "openai",
    connection: { type: "credential", id: CONNECTION_ID, label: "Account", method: "oauth" },
    methodID: "chatgpt-browser",
    model: "gpt-5.6-luna",
    metadata: { accountID: account },
  })
  return normalizeTargetIdentity(
    {
      ...identity,
      identityDigest: credentialIdentityDigest({
        type: "oauth",
        methodID: "chatgpt-browser",
        refresh,
        access,
        expires: Date.now() + 60_000,
        metadata: { accountID: account },
      }),
    },
    { requireIdentityDigest: true },
  )
}

function oldHistory() {
  return [
    { id: "msg_old_user", role: "user", content: [{ type: "text", text: "old turn" }] },
    {
      id: "msg_old_asst",
      role: "assistant",
      content: [
        {
          type: "reasoning",
          text: "old reasoning",
          providerMetadata: { openai: { itemId: "rs_old", reasoningEncryptedContent: "enc-old" } },
        },
        {
          type: "text",
          text: "old answer",
          providerMetadata: { openai: { itemId: "msg_old", phase: "final_answer" } },
        },
      ],
    },
    { id: "msg_root_new", role: "user", content: [{ type: "text", text: "new root" }] },
  ]
}

test("a new root after an account switch rebuilds old native history into plaintext", async () => {
  const s = state()
  const raw = oldHistory()
  const before = structuredClone(raw)
  s.ledger.write(
    createProvenanceRecord({
      target: frozenTarget(),
      sessionAffinity: "ses_parent",
      hostEpoch: s.turn.bridgeEpoch,
      messageIDs: ["msg_old_asst"],
      messages: raw.slice(0, 2),
    }),
  )
  s.turn.recordPrompt({ sessionID: "ses_1", messageID: "msg_root_new" })
  const event = {
    sessionID: "ses_1",
    model: { providerID: "modelrouter-managed", id: "modelresponses" },
    messages: raw,
    options: {},
  }
  const options = await s.turn.applyContext(event)
  assert.equal(event.messages[1].content[0].type, "text")
  assert.match(event.messages[1].content[0].text, /^\u3010\u5386\u53f2 reasoning\/summary\uff08\u539f\u6587\uff09\u3011\nold reasoning\n\u3010\u5386\u53f2 reasoning\/summary \u7ed3\u675f\u3011$/)
  assert.equal(event.messages[1].providerMetadata, undefined)
  assert.equal(JSON.stringify(event.messages).includes("enc-old"), false)
  assert.deepEqual(raw, before)
  const binding = s.turn.get(options.managedBinding.handle)
  assert.equal(binding.projection.rawDigest, historyDigest(raw))
  assert.equal(binding.projection.digest, historyDigest(event.messages))
  assert.deepEqual(binding.projection.trustedAssistantIDs, [])
})

test("a corrupt prior-account ledger entry cannot erase the new root's own proof", async () => {
  const s = state()
  s.turn.recordPrompt({ sessionID: "ses_1", messageID: "msg_root_new" })
  const first = await s.turn.applyContext({
    sessionID: "ses_1",
    model: { providerID: "modelrouter-managed", id: "modelresponses" },
    messages: oldHistory(),
    options: {},
  })
  const binding = s.turn.get(first.managedBinding.handle)

  const raw = [
    ...oldHistory().slice(0, 2),
    { id: "msg_root_new", role: "user", content: [{ type: "text", text: "new root" }] },
    {
      id: "msg_new_asst",
      role: "assistant",
      content: [
        {
          type: "reasoning",
          text: "tool reasoning",
          providerMetadata: { openai: { itemId: "rs_new", reasoningEncryptedContent: "enc-new" } },
        },
        {
          type: "tool-call",
          id: "call_new",
          name: "lookup",
          input: { query: "b-business" },
          providerMetadata: { openai: { itemId: "fc_new" } },
        },
      ],
    },
  ]
  const tool = {
    role: "tool",
    content: [{ type: "tool-result", id: "call_new", name: "lookup", result: { type: "text", value: "ok" } }],
  }
  // The old A record is genuinely corrupt JSON on disk; the new B record for
  // the current root is a real validated record in the same directory.
  mkdirSync(join(s.dir, "ledger"), { mode: 0o700 })
  writeFileSync(join(s.dir, "ledger", "corrupt-old-a.json"), "{damaged-provenance", { mode: 0o600 })
  chmodSync(join(s.dir, "ledger", "corrupt-old-a.json"), 0o600)
  s.ledger.write(
    createProvenanceRecord({
      target: binding.historyTarget,
      sessionAffinity: binding.affinity,
      hostEpoch: s.turn.bridgeEpoch,
      messageIDs: ["msg_new_asst"],
      messages: raw,
    }),
  )

  const next = {
    sessionID: "ses_1",
    model: { providerID: "modelrouter-managed", id: "modelresponses" },
    messages: [...raw, tool],
    options: { managedBinding: { handle: binding.handle, epoch: s.turn.bridgeEpoch } },
  }
  await s.turn.applyContext(next)
  assert.deepEqual(binding.projection.trustedAssistantIDs, ["msg_new_asst"])
  assert.deepEqual(binding.projection.materializedAssistantIDs, ["msg_old_asst"])
  assert.equal(JSON.stringify(next.messages).includes("enc-old"), false)
  assert.equal(JSON.stringify(next.messages).includes("rs_old"), false)
  assert.equal(JSON.stringify(next.messages).includes("enc-new"), true)
  assert.equal(JSON.stringify(next.messages).includes("rs_new"), true)

  // The corrupt old record stays on disk; reads do not delete history.
  assert.equal(readFileSync(join(s.dir, "ledger", "corrupt-old-a.json"), "utf8"), "{damaged-provenance")
  assert.equal(readdirSync(join(s.dir, "ledger")).filter((name) => name.endsWith(".json")).length, 2)
})

test("a corrupt current-root proof still fails closed and admits no next send", async () => {
  const s = state()
  s.turn.recordPrompt({ sessionID: "ses_1", messageID: "msg_root_new" })
  const first = await s.turn.applyContext({
    sessionID: "ses_1",
    model: { providerID: "modelrouter-managed", id: "modelresponses" },
    messages: oldHistory(),
    options: {},
  })
  const binding = s.turn.get(first.managedBinding.handle)
  mkdirSync(join(s.dir, "ledger"), { mode: 0o700 })
  const raw = [
    ...oldHistory().slice(0, 2),
    { id: "msg_root_new", role: "user", content: [{ type: "text", text: "new root" }] },
    {
      id: "msg_new_asst",
      role: "assistant",
      content: [
        {
          type: "reasoning",
          text: "tool reasoning",
          providerMetadata: { openai: { itemId: "rs_new", reasoningEncryptedContent: "enc-new" } },
        },
        {
          type: "tool-call",
          id: "call_new",
          name: "lookup",
          input: {},
          providerMetadata: { openai: { itemId: "fc_new" } },
        },
      ],
    },
  ]
  for (const content of [
    "{damaged-current",
    "{\"kind\":\"managed-provenance\",\"messageIDs\":[\"msg_new_asst\",\"msg_new_asst\"]}",
  ]) {
    // Replace every record for this root with the damaged shape plus one
    // genuinely damaged current record.
    for (const name of readdirSync(join(s.dir, "ledger"))) {
      if (name.endsWith(".json")) writeFileSync(join(s.dir, "ledger", name), content, { mode: 0o600 })
    }
    writeFileSync(join(s.dir, "ledger", "damaged-current.json"), content, { mode: 0o600 })
    chmodSync(join(s.dir, "ledger", "damaged-current.json"), 0o600)
    const before = binding.projection
    await assert.rejects(
      s.turn.applyContext({
        sessionID: "ses_1",
        model: { providerID: "modelrouter-managed", id: "modelresponses" },
        messages: raw,
        options: { managedBinding: { handle: binding.handle, epoch: s.turn.bridgeEpoch } },
      }),
      (error) => error instanceof TurnError && error.code === "history_incompatible" && error.reason === "current_root_proof_missing",
    )
    assert.equal(binding.projection, before)
    assert.equal(binding.sends.size, 0)
    for (const name of readdirSync(join(s.dir, "ledger"))) {
      if (name.endsWith(".json")) unlinkSync(join(s.dir, "ledger", name))
    }
  }
})

test("a broken ledger root never becomes silent current-native authorization", async () => {
  // A trust-boundary failure (root mode, symlink root or a non-file entry)
  // removes native-reuse eligibility but must never authorize the current
  // root's provider state. It still fails closed with current_root_proof_missing.
  for (const damage of ["loose-mode", "symlink-root", "directory-entry"]) {
    const s = state()
    s.turn.recordPrompt({ sessionID: "ses_1", messageID: "msg_root_new" })
    const first = await s.turn.applyContext({
      sessionID: "ses_1",
      model: { providerID: "modelrouter-managed", id: "modelresponses" },
      messages: oldHistory(),
      options: {},
    })
    const binding = s.turn.get(first.managedBinding.handle)
    mkdirSync(join(s.dir, "ledger"), { mode: 0o700 })
    if (damage === "loose-mode") chmodSync(join(s.dir, "ledger"), 0o755)
    if (damage === "symlink-root") {
      mkdirSync(join(s.dir, "real-ledger"), { mode: 0o700 })
      rmSync(join(s.dir, "ledger"), { recursive: true, force: true })
      symlinkSync(join(s.dir, "real-ledger"), join(s.dir, "ledger"))
    }
    if (damage === "directory-entry") mkdirSync(join(s.dir, "ledger", "not-a-file.json"), { mode: 0o700 })
    const currentRoot = [
      ...oldHistory().slice(0, 2),
      { id: "msg_root_new", role: "user", content: [{ type: "text", text: "new root" }] },
      {
        id: "msg_new_asst",
        role: "assistant",
        content: [
          {
            type: "reasoning",
            text: "tool reasoning",
            providerMetadata: { openai: { itemId: "rs_new", reasoningEncryptedContent: "enc-new" } },
          },
        ],
      },
    ]
    const before = binding.projection
    await assert.rejects(
      s.turn.applyContext({
        sessionID: "ses_1",
        model: { providerID: "modelrouter-managed", id: "modelresponses" },
        messages: currentRoot,
        options: { managedBinding: { handle: binding.handle, epoch: s.turn.bridgeEpoch } },
      }),
      (error) =>
        error instanceof TurnError &&
        error.code === "history_incompatible" &&
        error.reason === "current_root_proof_missing",
      damage,
    )
    // The rejected projection left the previous proof and no send behind.
    assert.equal(binding.projection, before)
    assert.equal(binding.sends.size, 0)
  }
})

test("same-root current native proof is retained; missing current proof rejects", async () => {
  const s = state()
  s.turn.recordPrompt({ sessionID: "ses_1", messageID: "msg_root_new" })
  const first = await s.turn.applyContext({
    sessionID: "ses_1",
    model: { providerID: "modelrouter-managed", id: "modelresponses" },
    messages: oldHistory(),
    options: {},
  })
  const binding = s.turn.get(first.managedBinding.handle)
  const raw = [
    ...oldHistory().slice(0, 2),
    { id: "msg_root_new", role: "user", content: [{ type: "text", text: "new root" }] },
    {
      id: "msg_new_asst",
      role: "assistant",
      content: [
        {
          type: "reasoning",
          text: "tool reasoning",
          providerMetadata: { openai: { itemId: "rs_new", reasoningEncryptedContent: "enc-new" } },
        },
        { type: "tool-call", id: "call_new", name: "lookup", input: {}, providerMetadata: { openai: { itemId: "fc_new" } } },
      ],
    },
    { role: "tool", content: [{ type: "tool-result", id: "call_new", name: "lookup", result: { type: "text", value: "ok" } }] },
  ]
  s.ledger.write(
    createProvenanceRecord({
      target: binding.historyTarget,
      sessionAffinity: binding.affinity,
      hostEpoch: s.turn.bridgeEpoch,
      messageIDs: ["msg_new_asst"],
      messages: raw.slice(0, 4),
    }),
  )
  const second = await s.turn.applyContext({
    sessionID: "ses_1",
    model: { providerID: "modelrouter-managed", id: "modelresponses" },
    messages: raw,
    options: { managedBinding: { handle: binding.handle, epoch: s.turn.bridgeEpoch } },
  })
  assert.equal(second.managedBinding.handle, binding.handle)
  assert.deepEqual(binding.projection.trustedAssistantIDs, ["msg_new_asst"])
  assert.deepEqual(binding.projection.materializedAssistantIDs, ["msg_old_asst"])
  assert.equal(binding.projection.trustedAssistantIDs.includes("msg_old_asst"), false)

  const missing = state()
  missing.turn.recordPrompt({ sessionID: "ses_1", messageID: "msg_root_new" })
  const claimed = await missing.turn.applyContext({
    sessionID: "ses_1",
    model: { providerID: "modelrouter-managed", id: "modelresponses" },
    messages: oldHistory(),
    options: {},
  })
  await assert.rejects(
    missing.turn.applyContext({
      sessionID: "ses_1",
      model: { providerID: "modelrouter-managed", id: "modelresponses" },
      messages: raw,
      options: { managedBinding: { handle: claimed.managedBinding.handle, epoch: missing.turn.bridgeEpoch } },
    }),
    (error) => error instanceof TurnError && error.code === "history_incompatible" && error.reason === "current_root_proof_missing",
  )
})
