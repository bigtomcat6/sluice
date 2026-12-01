import assert from "node:assert/strict"
import { test } from "node:test"
import { chmodSync, mkdtempSync, mkdirSync, readFileSync, readdirSync, statSync, symlinkSync, unlinkSync, writeFileSync } from "node:fs"
import { join } from "node:path"
import { tmpdir } from "node:os"
import { ProvenanceLedger } from "./ledger.mjs"
import { createProvenanceRecord, credentialIdentityDigest } from "./provenance.mjs"

const AFFINITY = "ses_ledger_affinity"
const EPOCH = "epoch-ledger-1"

function root() {
  const dir = mkdtempSync(join(tmpdir(), "managed-ledger-"))
  chmodSync(dir, 0o700)
  return dir
}

function credential(access = "access-not-real") {
  return {
    type: "oauth",
    methodID: "chatgpt-browser",
    refresh: "refresh-not-real",
    access,
    expires: Date.now() + 60_000,
    metadata: { accountID: "account-not-real" },
  }
}

function record(overrides = {}) {
  const history = [
    { id: "msg_user", role: "user", content: [{ type: "text", text: "hello" }] },
    {
      id: "msg_assistant",
      role: "assistant",
      content: [
        {
          type: "reasoning",
          text: "reason",
          providerMetadata: { openai: { reasoningEncryptedContent: "enc" } },
        },
        {
          type: "text",
          text: "answer",
          providerMetadata: { openai: { phase: "final_answer" } },
        },
      ],
    },
  ]
  return createProvenanceRecord({
    target: {
      kind: "subscription",
      methodID: "chatgpt-browser",
      model: "gpt-5.6-luna",
      backend: "codex",
      connectionID: "cred_ledger",
      identityDigest: credentialIdentityDigest(credential()),
    },
    sessionAffinity: AFFINITY,
    hostEpoch: EPOCH,
    messageIDs: ["msg_assistant"],
    messages: history,
    ...overrides,
  })
}

test("private ledger writes 0600 and reads matching affinity/epoch only", () => {
  const dir = root()
  const ledger = new ProvenanceLedger(dir)
  const path = ledger.write(record())
  assert.equal(statSync(path).mode & 0o777, 0o600)
  assert.equal(statSync(join(dir, "ledger")).mode & 0o777, 0o700)
  assert.equal(readFileSync(path, "utf8").includes("access-not-real"), false)
  assert.equal(ledger.read({ sessionAffinity: AFFINITY, hostEpoch: EPOCH }).length, 1)
  assert.equal(ledger.read({ sessionAffinity: "other", hostEpoch: EPOCH }).length, 0)
  assert.equal(ledger.read({ sessionAffinity: AFFINITY, hostEpoch: "other" }).length, 0)
})

test("ledger rejects symlinks, wrong modes and corrupt entries", () => {
  const dir = root()
  const ledger = new ProvenanceLedger(dir)
  const path = ledger.write(record())
  const name = path.split("/").at(-1)
  const link = join(dir, "ledger", `link-${name}`)
  symlinkSync(path, link)
  assert.throws(() => ledger.read({ sessionAffinity: AFFINITY, hostEpoch: EPOCH }), /ledger entry is not a regular file/)
  unlinkSync(link)

  chmodSync(path, 0o644)
  assert.throws(() => ledger.read({ sessionAffinity: AFFINITY, hostEpoch: EPOCH }), /mode 0600/)
  chmodSync(path, 0o600)

  writeFileSync(path, "{not-json")
  assert.throws(() => ledger.read({ sessionAffinity: AFFINITY, hostEpoch: EPOCH }), /ledger entry is invalid/)
})

test("skipInvalidRecords keeps valid records beside corrupt, unreadable and mixed entries", () => {
  const dir = root()
  const ledger = new ProvenanceLedger(dir)
  const valid = ledger.write(record())
  const otherAffinity = ledger.write(record({ sessionAffinity: "ses_other" }))
  const corrupt = join(dir, "ledger", `${"a".repeat(64)}.json`)
  writeFileSync(corrupt, "{not-json", { mode: 0o600 })
  chmodSync(corrupt, 0o600)

  // The strict default still fails closed on the first damaged entry.
  assert.throws(() => ledger.read({ sessionAffinity: AFFINITY, hostEpoch: EPOCH }), /ledger entry is invalid/)

  const tolerant = ledger.read({ sessionAffinity: AFFINITY, hostEpoch: EPOCH }, { skipInvalidRecords: true })
  assert.equal(tolerant.length, 1)
  assert.equal(tolerant[0].messageIDs[0], "msg_assistant")
  assert.equal(tolerant[0].sessionAffinity, AFFINITY)

  // A permission-invalid entry beside a valid one is skipped for its own
  // record only; the valid record is still returned.
  chmodSync(otherAffinity, 0o644)
  assert.throws(() => ledger.read({ sessionAffinity: AFFINITY, hostEpoch: EPOCH }), /mode 0600/)
  assert.equal(ledger.read({ sessionAffinity: AFFINITY, hostEpoch: EPOCH }, { skipInvalidRecords: true }).length, 1)
  assert.equal(statSync(valid).mode & 0o777, 0o600)

  // Bad entries are never removed or rewritten by a read.
  assert.equal(readFileSync(corrupt, "utf8"), "{not-json")
})

test("skipInvalidRecords still fails closed on the private root and count boundary", () => {
  const dir = root()
  mkdirSync(join(dir, "real"), { mode: 0o700 })
  symlinkSync(join(dir, "real"), join(dir, "ledger"))
  const ledger = new ProvenanceLedger(dir)
  assert.throws(
    () => ledger.read({ sessionAffinity: AFFINITY, hostEpoch: EPOCH }, { skipInvalidRecords: true }),
    /ledger path is not a directory/,
  )

  const loose = root()
  mkdirSync(join(loose, "ledger"), { mode: 0o755 })
  const looseLedger = new ProvenanceLedger(loose)
  assert.throws(
    () => looseLedger.read({ sessionAffinity: AFFINITY, hostEpoch: EPOCH }, { skipInvalidRecords: true }),
    /ledger must be mode 0700/,
  )
})

test("skipInvalidRecords never trusts a duplicate-ID, digest-shape, symlink or mixed-version entry", () => {
  const dir = root()
  const ledger = new ProvenanceLedger(dir)
  const path = ledger.write(record())
  const original = JSON.parse(readFileSync(path, "utf8"))

  // Duplicate message IDs cannot authorize a prefix, even beside a good record.
  const duplicate = join(dir, "ledger", "duplicate.json")
  writeFileSync(
    duplicate,
    `${JSON.stringify({ ...original, messageIDs: ["msg_assistant", "msg_assistant"] })}\n`,
    { mode: 0o600 },
  )
  chmodSync(duplicate, 0o600)
  assert.equal(ledger.read({ sessionAffinity: AFFINITY, hostEpoch: EPOCH }, { skipInvalidRecords: true }).length, 1)

  // A malformed digest and a wrong version are equally ineligible.
  for (const [file, value] of [
    ["digest-shape.json", { ...original, digest: "not-a-digest" }],
    ["version.json", { ...original, version: 99 }],
  ]) {
    writeFileSync(join(dir, "ledger", file), `${JSON.stringify(value)}\n`, { mode: 0o600 })
    chmodSync(join(dir, "ledger", file), 0o600)
    assert.equal(ledger.read({ sessionAffinity: AFFINITY, hostEpoch: EPOCH }, { skipInvalidRecords: true }).length, 1)
  }

  // A symlink entry is skipped for its own record only; it never follows the
  // link even when the target is a valid record.
  const linkTarget = join(dir, "external-record.json")
  writeFileSync(linkTarget, `${JSON.stringify(original)}\n`, { mode: 0o600 })
  chmodSync(linkTarget, 0o600)
  symlinkSync(linkTarget, join(dir, "ledger", "link.json"))
  assert.equal(ledger.read({ sessionAffinity: AFFINITY, hostEpoch: EPOCH }, { skipInvalidRecords: true }).length, 1)
  assert.throws(() => ledger.read({ sessionAffinity: AFFINITY, hostEpoch: EPOCH }), /ledger entry is invalid/)
  assert.equal(statSync(path).mode & 0o777, 0o600)
  assert.equal(statSync(linkTarget).mode & 0o777, 0o600)
})

test("skipInvalidRecords rejects unsupported read options", () => {
  const dir = root()
  const ledger = new ProvenanceLedger(dir)
  assert.throws(() => ledger.read({ sessionAffinity: AFFINITY, hostEpoch: EPOCH }, { tolerant: true }), /not supported/)
  assert.throws(() => ledger.read({ sessionAffinity: AFFINITY, hostEpoch: EPOCH }, []), /must be an object/)
})

test("ledger directory itself must not be a symlink or a loose directory", () => {
  const dir = root()
  mkdirSync(join(dir, "real"), { mode: 0o700 })
  symlinkSync(join(dir, "real"), join(dir, "ledger"))
  const ledger = new ProvenanceLedger(dir)
  assert.throws(() => ledger.read({ sessionAffinity: AFFINITY, hostEpoch: EPOCH }), /ledger path is not a directory/)
  assert.throws(() => ledger.write(record()), /ledger path is not a directory/)

  const loose = root()
  mkdirSync(join(loose, "ledger"), { mode: 0o755 })
  const looseLedger = new ProvenanceLedger(loose)
  assert.throws(() => looseLedger.read({ sessionAffinity: AFFINITY, hostEpoch: EPOCH }), /ledger must be mode 0700/)
})

test("ledger writes are atomic and leave no temporary files", () => {
  const dir = root()
  const ledger = new ProvenanceLedger(dir)
  ledger.write(record())
  ledger.write(record({ sessionAffinity: "ses_other" }))
  const names = readdirSync(join(dir, "ledger"))
  assert.equal(names.some((name) => name.includes(".tmp")), false)
  assert.equal(names.length, 2)
})
