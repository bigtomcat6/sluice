import assert from "node:assert/strict"
import { test } from "node:test"
import {
  canonicalLocation,
  catalogEntry,
  connectionRef,
  decodeScope,
  encodeScope,
  normalizeScope,
  validateCatalog,
} from "./scope.mjs"

const SCOPE = {
  scope_id: "0123456789abcdef0123456789abcdef",
  instance_id: "opencode-instance",
  location: "/tmp/managed-project",
  epoch: "7",
}

test("scope normalization is canonical and rejects unsafe values", () => {
  assert.deepEqual(normalizeScope({ ...SCOPE, location: "/tmp//managed//project/" }), {
    scopeID: SCOPE.scope_id,
    instanceID: SCOPE.instance_id,
    location: "/tmp/managed/project",
    epoch: "7",
  })
  assert.equal(canonicalLocation("/tmp//a//b/"), "/tmp/a/b")
  assert.throws(() => normalizeScope({ ...SCOPE, location: "relative" }), /absolute/)
  assert.throws(() => normalizeScope({ ...SCOPE, location: "/tmp/../x" }), /\.\./)
  assert.throws(() => normalizeScope({ ...SCOPE, epoch: "07" }), /decimal/)
  assert.throws(() => normalizeScope({ ...SCOPE, scope_id: "bad" }), /32 lowercase hex/)
  assert.throws(() => normalizeScope({ ...SCOPE, extra: true }), /unsupported field/)
})

test("scope header is exact and opaque refs are stable per native id", () => {
  const scope = normalizeScope({ ...SCOPE, location: "/tmp/managed-project" })
  const encoded = encodeScope(scope)
  assert.deepEqual(decodeScope(encoded), scope)
  assert.throws(() => decodeScope(Buffer.from(JSON.stringify({ ...SCOPE, extra: true })).toString("base64url")), /unsupported/)
  const a = connectionRef(scope, "cred_a")
  const b = connectionRef(scope, "cred_b")
  assert.match(a, /^[A-Za-z0-9_-]{43}$/)
  assert.notEqual(a, b)
  assert.equal(a, connectionRef(scope, "cred_a"))
  assert.notEqual(a, connectionRef({ ...scope, epoch: "8" }, "cred_a"))
})

test("safe catalog entries keep unknown methods non-executable and reject duplicates", () => {
  const unknown = catalogEntry({
    connectionRef: "ref_account",
    label: "Account",
    methodID: "unknown",
    status: "unknown",
  })
  assert.equal(unknown.method, "unknown")
  assert.deepEqual(unknown.models, [])
  const available = catalogEntry({
    connectionRef: "ref_account",
    label: "Account",
    methodID: "chatgpt-browser",
    status: "available",
  })
  assert.equal(available.models.some((model) => model.id === "gpt-5.6-luna"), true)
  assert.equal(validateCatalog([unknown]).length, 1)
  assert.throws(() => validateCatalog([unknown, unknown]), /duplicated/)
  assert.throws(() => catalogEntry({ connectionRef: "", label: "x", methodID: "unknown" }), /connection_ref/)
})
