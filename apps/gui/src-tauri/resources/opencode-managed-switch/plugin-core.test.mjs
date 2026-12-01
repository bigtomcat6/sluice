import assert from "node:assert/strict"
import { test } from "node:test"
import { chmodSync, mkdirSync, mkdtempSync, readFileSync, realpathSync, rmSync, statSync, symlinkSync, unlinkSync, writeFileSync } from "node:fs"
import { execFileSync } from "node:child_process"
import { createServer } from "node:http"
import { join } from "node:path"
import { tmpdir } from "node:os"
import {
  setupManaged,
  accountRPCDefinition,
  pluginScope,
  assertSupportedHostVersion,
} from "./plugin-core.mjs"
import { hasManagedHostAdmission } from "./registry.mjs"
import { createManagedProviderModel } from "./provider-entry.mjs"

const SCOPE = {
  scope_id: "0123456789abcdef0123456789abcdef",
  instance_id: "opencode-instance",
  location: "/tmp/managed-project",
  epoch: "7",
}
const CAP = "A".repeat(43)
const CONNECTION = { type: "credential", id: "cred_plugin", label: "Account A", method: "oauth" }
const MAC_BUN = process.platform === "darwin" && !!process.versions.bun
const REFUSAL_ATTR = "local.modelrouter.managed.setup-refusal"
const VERSION_CODE = "opencode_version_unsupported"
const VERSION_ERROR = /requires the tested OpenCode 2\.4\.2 release/

function admission(dir) {
  return {
    scope: {
      scopeID: SCOPE.scope_id,
      instanceID: SCOPE.instance_id,
      location: SCOPE.location,
      epoch: SCOPE.epoch,
    },
    capabilityFile: join(dir, "capability.json"),
    pairingRoot: dir,
  }
}

function nativeBinding() {
  const base = mkdtempSync(join(realpathSync.native(tmpdir()), "managed-plugin-binding-"))
  const dir = join(base, "opencode-managed", "scopes", SCOPE.scope_id)
  mkdirSync(dir, { recursive: true, mode: 0o700 })
  const binding = join(dir, "binding.json")
  writeFileSync(binding, JSON.stringify({ version: 1, ...SCOPE }), { mode: 0o600 })
  return { dir, base, binding }
}

function refusalAttributes(binding) {
  return execFileSync("/usr/bin/xattr", [binding], { encoding: "utf8" }).trim()
}

async function coreServer() {
  const published = []
  const instance = createServer(async (req, res) => {
    const chunks = []
    for await (const chunk of req) chunks.push(chunk)
    const body = chunks.length ? JSON.parse(Buffer.concat(chunks).toString("utf8")) : undefined
    if (req.method === "GET" && req.url === "/api/v3/opencode-managed/plugin/state") {
      res.writeHead(200, { "content-type": "application/json" })
      res.end(
        JSON.stringify({
          scope_id: SCOPE.scope_id,
          instance_id: SCOPE.instance_id,
          location: SCOPE.location,
          epoch: SCOPE.epoch,
          selection_revision: "0",
          catalog_revision: "0",
          catalog: [],
          pending: null,
          current: null,
          status: "active",
          capabilities: { allocation_supported: false, automatic_retry: false },
        }),
      )
      return
    }
    if (req.method === "POST" && req.url === "/api/v3/opencode-managed/plugin/catalog") {
      published.push(body)
      res.writeHead(200, { "content-type": "application/json" })
      res.end(JSON.stringify({ catalog_revision: "1" }))
      return
    }
    res.writeHead(404, { "content-type": "application/json" })
    res.end(JSON.stringify({ error: { code: "not_found", message: "missing" } }))
  })
  await new Promise((resolve) => instance.listen(0, "127.0.0.1", resolve))
  return {
    url: `http://127.0.0.1:${instance.address().port}`,
    published,
    close: () => new Promise((resolve) => instance.close(resolve)),
  }
}

function context(coreURL, dir, options = {}) {
  const hooks = new Map()
  const disposals = []
  let rpcHandlers
  let providerInput
  const storage = new Map()
  const ctx = {
    app: { name: "opencode", version: "2.4.2", channel: "test" },
    options: {
      pairing_root: dir,
      capability_file: join(dir, "capability.json"),
      ...SCOPE,
    },
    session: {
      async get({ sessionID }) {
        return { id: sessionID, parentID: "ses_parent" }
      },
      async context() {
        return []
      },
      async hook(name, callback) {
        hooks.set(name, callback)
        return { dispose: async () => disposals.push(`hook:${name}`) }
      },
    },
    integration: {
      async get() {
        return { data: { id: "openai", methods: [{ id: "chatgpt-browser", type: "oauth" }], connections: [CONNECTION] } }
      },
      connection: {
        async resolve() {
          return {
            type: "oauth",
            methodID: "chatgpt-browser",
            refresh: "refresh-not-real",
            access: "access-not-real",
            expires: Date.now() + 60_000,
            metadata: { accountID: "account-a" },
          }
        },
      },
    },
    event: {
      subscribe({ signal }) {
        return {
          async *[Symbol.asyncIterator]() {
            while (!signal.aborted) await new Promise((resolve) => setTimeout(resolve, 5))
          },
        }
      },
    },
    storage: {
      async scan(input) {
        if (options.scan) return options.scan(input)
        return {
          entries: [...storage]
            .filter(([key]) => key.startsWith(input.prefix))
            .map(([key, value]) => ({ key, value })),
        }
      },
      async set(key, value) {
        storage.set(key, value)
      },
    },
    provider: {
      async transform(callback) {
        const editor = {
          add(input) {
            providerInput = input
          },
        }
        callback(editor)
        return { dispose: async () => disposals.push("provider") }
      },
    },
    rpc: {
      async register(definition, handlers) {
        assert.equal(definition.id, "modelrouter-managed-accounts")
        rpcHandlers = handlers
        return { dispose: async () => disposals.push("rpc") }
      },
    },
  }
  const cap = {
    version: 1,
    scope_id: SCOPE.scope_id,
    instance_id: SCOPE.instance_id,
    location: SCOPE.location,
    epoch: SCOPE.epoch,
    core_url: coreURL,
    capability: CAP,
    expires_at: "2099-01-01T00:00:00Z",
  }
  writeFileSync(ctx.options.capability_file, JSON.stringify(cap), { mode: 0o600 })
  chmodSync(ctx.options.capability_file, 0o600)
  return { ctx, hooks, disposals, get rpcHandlers() { return rpcHandlers }, get providerInput() { return providerInput } }
}

test("only the exact tested 2.4.2 host string is admitted; every other report is refused before capability or Core access", async () => {
  assert.doesNotThrow(() => assertSupportedHostVersion("2.4.2"))
  for (const version of [undefined, null, "", "unknown", 2.4, 42, "2.2.5", "2.4.0", "2.4.1", "2.4.3", "2.4.2-rc.1", "2.4.20", "v2.4.2", " 2.4.2", "2.4.2 SECRET-VERSION"]) {
    let failure
    try {
      assertSupportedHostVersion(version)
    } catch (error) {
      failure = error
    }
    assert.ok(failure, `expected ${String(version)} to be refused`)
    assert.equal(failure.code, VERSION_CODE)
    assert.equal(failure.message, "managed OpenCode switch requires the tested OpenCode 2.4.2 release")
  }
  const dir = mkdtempSync(join(tmpdir(), "managed-plugin-version-"))
  chmodSync(dir, 0o700)
  const h = context("http://127.0.0.1:1", dir)
  unlinkSync(h.ctx.options.capability_file)
  h.ctx.app = { name: "opencode", version: "2.4.1", channel: "test" }
  await assert.rejects(
    () => setupManaged(h.ctx, { serve: async () => ({ port: 19001, stop() {} }) }),
    (error) => error.code === VERSION_CODE && VERSION_ERROR.test(error.message),
  )
  assert.equal(hasManagedHostAdmission(admission(dir)), false)

  h.ctx.app = { name: "opencode", channel: "test" }
  await assert.rejects(
    () => setupManaged(h.ctx, { serve: async () => ({ port: 19001, stop() {} }) }),
    (error) => error.code === VERSION_CODE && VERSION_ERROR.test(error.message),
  )
  assert.equal(hasManagedHostAdmission(admission(dir)), false)
  await assert.rejects(
    () => setupManaged({ app: { name: "opencode", version: "2.4.1" }, options: {} }, {}),
    (error) => error.code === VERSION_CODE,
  )
  const refusal = { ...h.ctx, app: { name: "opencode", version: "2.4.2", channel: "test" } }
  refusal.options = { ...refusal.options, capability_file: "/definitely/missing/capability.json" }
  await assert.rejects(() => setupManaged(refusal), /ENOENT/)
  assert.equal(hasManagedHostAdmission(admission(dir)), false)
})

test("supported setup with no capability leaves an unrelated status file alone", async () => {
  const dir = mkdtempSync(join(tmpdir(), "managed-plugin-unrelated-"))
  const marker = join(dir, "unsupported.json")
  writeFileSync(marker, "unrelated", { mode: 0o600 })
  const h = context("http://127.0.0.1:1", dir)
  unlinkSync(h.ctx.options.capability_file)
  await assert.rejects(() => setupManaged(h.ctx), /ENOENT/)
  assert.equal(readFileSync(marker, "utf8"), "unrelated")
})

test("unsupported setup does not write through root symlink, trailing slash, or ancestor alias", { skip: !MAC_BUN }, async () => {
  const { dir, base, binding } = nativeBinding()
  const alias = join(base, "alias", "opencode-managed", "scopes", SCOPE.scope_id)
  mkdirSync(join(alias, ".."), { recursive: true, mode: 0o700 })
  symlinkSync(dir, alias)
  const ancestor = join(base, "alias-parent")
  symlinkSync(base, ancestor)
  const h = context("http://127.0.0.1:1", dir)
  h.ctx.app.version = "2.2.5"
  for (const path of [alias, `${alias}/`, `${dir}/`, join(ancestor, "opencode-managed", "scopes", SCOPE.scope_id)]) {
    h.ctx.options.pairing_root = path
    await assert.rejects(() => setupManaged(h.ctx), VERSION_ERROR)
    assert.equal(refusalAttributes(binding), "")
    assert.throws(() => statSync(join(dir, "unsupported.json")), /ENOENT/)
  }
})

test("unsupported setup cannot mutate an unbound, mismatched, aliased or nonprivate binding", { skip: !MAC_BUN }, async () => {
  const { dir, binding } = nativeBinding()
  const h = context("http://127.0.0.1:1", dir)
  h.ctx.app.version = "2.2.5"
  const reject = () => assert.rejects(() => setupManaged(h.ctx), VERSION_ERROR)
  for (const [key, mismatched] of Object.entries({ scope_id: "a".repeat(32), instance_id: "other instance", location: "/other", epoch: "6" })) {
    writeFileSync(binding, JSON.stringify({ version: 1, ...SCOPE, [key]: mismatched }))
    await reject()
    assert.equal(refusalAttributes(binding), "")
  }
  writeFileSync(binding, JSON.stringify({ version: 1, ...SCOPE }))
  chmodSync(binding, 0o644)
  await reject()
  assert.equal(refusalAttributes(binding), "")
  chmodSync(binding, 0o600)
  chmodSync(dir, 0o755)
  await reject()
  assert.equal(refusalAttributes(binding), "")
  chmodSync(dir, 0o700)
  unlinkSync(binding)
  await reject()
  assert.throws(() => statSync(join(dir, "unsupported.json")), /ENOENT/)
  const other = join(dir, "other.json")
  writeFileSync(other, JSON.stringify({ version: 1, ...SCOPE }), { mode: 0o600 })
  symlinkSync(other, binding)
  await reject()
  assert.equal(refusalAttributes(other), "")
})

test("unsupported host records only the static code on its binding before capability or requests", { skip: !MAC_BUN }, async () => {
  const { dir, binding } = nativeBinding()
  const h = context("http://127.0.0.1:1", dir)
  h.ctx.app = { name: "opencode", version: "2.2.5 SECRET-VERSION" }
  const raw = readFileSync(binding, "utf8")
  unlinkSync(h.ctx.options.capability_file)
  await assert.rejects(
    () => setupManaged(h.ctx, { serve: async () => ({ port: 19001, stop() {} }) }),
    VERSION_ERROR,
  )
  assert.equal(refusalAttributes(binding), REFUSAL_ATTR)
  assert.equal(execFileSync("/usr/bin/xattr", ["-p", REFUSAL_ATTR, binding], { encoding: "utf8" }).trim(), "opencode_version_unsupported")
  assert.equal(readFileSync(binding, "utf8"), raw)
  assert.throws(() => statSync(join(dir, "unsupported.json")), /ENOENT/)
})

test("a supported setup clears the prior refusal only on its exact binding", { skip: !MAC_BUN }, async () => {
  const core = await coreServer()
  const { dir, binding } = nativeBinding()
  execFileSync("/usr/bin/xattr", ["-w", REFUSAL_ATTR, "opencode_version_unsupported", binding])
  const h = context(core.url, dir)
  let cleanup
  try {
    const cross = { ...h.ctx, options: { ...h.ctx.options, epoch: "6" } }
    await assert.rejects(() => setupManaged(cross), /capability scope does not match/)
    assert.equal(refusalAttributes(binding), REFUSAL_ATTR)
    cleanup = await setupManaged(h.ctx, {
      serve: async () => ({ port: 19001, stop() {} }),
      processStart: { sec: 12345, usec: 678 },
    })
    assert.equal(refusalAttributes(binding), "")
  } finally {
    await cleanup?.()
    await core.close()
  }
})

test("setup registers the managed provider, hooks and RPC; cleanup removes only its rendezvous", async () => {
  const core = await coreServer()
  const dir = mkdtempSync(join(tmpdir(), "managed-plugin-"))
  chmodSync(dir, 0o700)
  const h = context(core.url, dir)
  let cleanup
  try {
    cleanup = await setupManaged(h.ctx, {
      serve: async () => ({ port: 19001, stop() {} }),
      processStart: { sec: 12345, usec: 678 },
    })
    assert.equal(h.providerInput.info.id, "modelrouter-managed")
    assert.equal(h.providerInput.models[0].id, "modelresponses")
    assert.deepEqual(h.providerInput.models[0].settings.scope, SCOPE)
    assert.deepEqual(h.providerInput.models[0].settings.include, [])
    assert.equal(h.providerInput.models[0].settings.capabilityFile, h.ctx.options.capability_file)
    assert.equal(h.providerInput.models[0].settings.pairingRoot, dir)
    assert.equal(hasManagedHostAdmission(admission(dir)), true)
    for (const name of ["prompt", "context", "model.request", "http.response"]) assert.equal(h.hooks.has(name), true)
    assert.ok(h.rpcHandlers)

    const rendezvous = JSON.parse(readFileSync(join(dir, "rendezvous.json"), "utf8"))
    assert.equal(statSync(join(dir, "rendezvous.json")).mode & 0o777, 0o600)
    assert.equal(rendezvous.port, 19001)
    assert.equal(rendezvous.scope_id, SCOPE.scope_id)
    assert.equal(rendezvous.pairing_epoch, SCOPE.epoch)
    assert.equal(rendezvous.process_start_sec, 12345)

    const list = await h.rpcHandlers.listAccounts({})
    assert.equal(list.catalog.length, 1)
    assert.equal(list.catalog[0].method, "unknown")
    const identified = await h.rpcHandlers.identifyAccounts({ connection_refs: [list.catalog[0].connection_ref] })
    assert.equal(identified.catalog[0].method, "chatgpt-browser")
    assert.equal(identified.catalog[0].status, "available")
    assert.equal(core.published.length, 1)
    assert.equal(JSON.stringify(core.published[0]).includes("access-not-real"), false)
  } finally {
    await cleanup?.()
    await core.close()
  }
  assert.equal(hasManagedHostAdmission(admission(dir)), false)
  assert.equal(h.disposals.includes("provider"), true)
  assert.equal(h.disposals.includes("rpc"), true)
  assert.equal(h.disposals.includes("hook:context"), true)
  assert.throws(() => statSync(join(dir, "rendezvous.json")), /ENOENT/)
})

for (const outcome of ["fails", "succeeds"]) {
  test(`overlapping setup publishes only a complete matching generation when replacement ${outcome}`, async () => {
    const dir = mkdtempSync(join(realpathSync.native(tmpdir()), "managed-plugin-overlap-"))
    const core = await coreServer()
    const first = context(core.url, dir)
    const next = context(core.url, dir)
    const entered = Promise.withResolvers()
    const finish = Promise.withResolvers()
    const register = next.ctx.rpc.register
    next.ctx.rpc.register = async (...args) => {
      entered.resolve()
      await finish.promise
      if (outcome === "fails") throw new Error("registration failed")
      return register(...args)
    }
    const start = (h, port) => setupManaged(h.ctx, {
      serve: async () => ({ port, stop() {} }),
      processStart: { sec: 12345, usec: 678 },
    })
    const host = {
      Auth: {},
      Endpoint: { path: (_path, endpoint) => endpoint },
      OpenAIResponses: {},
      Route: { make: (route) => ({ ...route, model: ({ id }) => ({ id }) }) },
      LanguageModel: { update: (model, fields) => ({ ...model, ...fields }) },
    }
    const path = join(dir, "rendezvous.json")
    const nativeInput = () => {
      const { bridge_epoch, port } = JSON.parse(readFileSync(path, "utf8"))
      return { bridge_epoch, port }
    }
    const model = () => createManagedProviderModel(host, "modelresponses", first.providerInput.models[0].settings)
    const providerURL = () => model().route.endpoint.baseURL
    let disposeFirst, replacement
    try {
      disposeFirst = await start(first, 19001)
      const initial = nativeInput()
      assert.equal(initial.port, 19001)
      assert.equal(providerURL(), "http://127.0.0.1:19001/v1")

      replacement = start(next, 19002)
      await Promise.race([entered.promise, replacement])
      assert.deepEqual(nativeInput(), initial, "Native must not see a pending generation")
      assert.equal(providerURL(), "http://127.0.0.1:19001/v1")
      finish.resolve()
      if (outcome === "fails") {
        await assert.rejects(replacement, /registration failed/)
        assert.deepEqual(nativeInput(), initial)
        assert.equal(providerURL(), "http://127.0.0.1:19001/v1")
      } else {
        const disposeNext = await replacement
        const active = nativeInput()
        assert.equal(active.port, 19002)
        assert.notEqual(active.bridge_epoch, initial.bridge_epoch)
        assert.equal(providerURL(), "http://127.0.0.1:19002/v1")
        await disposeFirst()
        assert.deepEqual(nativeInput(), active)
        assert.equal(providerURL(), "http://127.0.0.1:19002/v1")

        const closing = disposeNext()
        assert.throws(model, { code: "managed_host_admission_missing" })
        assert.throws(nativeInput, { code: "ENOENT" })
        await closing
      }
    } finally {
      finish.resolve()
      const disposeNext = await replacement?.catch(() => {})
      await disposeNext?.()
      await disposeFirst?.()
      await core.close()
      rmSync(dir, { recursive: true, force: true })
    }
  })
}

test("missing exact process identity skips rendezvous and keeps identify disabled", { skip: typeof Bun !== "undefined" }, async () => {
  const core = await coreServer()
  const dir = mkdtempSync(join(tmpdir(), "managed-plugin-noidentity-"))
  chmodSync(dir, 0o700)
  const h = context(core.url, dir)
  let cleanup
  try {
    cleanup = await setupManaged(h.ctx, { serve: async () => ({ port: 19002, stop() {} }) })
    assert.equal(h.providerInput.info.id, "modelrouter-managed")
    assert.equal(hasManagedHostAdmission(admission(dir)), false)
    assert.throws(() => statSync(join(dir, "rendezvous.json")), /ENOENT/)
  } finally {
    await cleanup?.()
    await core.close()
  }
  assert.equal(h.disposals.includes("provider"), true)
})

test("setup rejects an incomplete intent scan before provider, hook or RPC registration", async () => {
  const core = await coreServer()
  const dir = mkdtempSync(join(tmpdir(), "managed-plugin-incomplete-"))
  chmodSync(dir, 0o700)
  const prefix = `modelrouter-managed:${SCOPE.scope_id}:intent:`
  let calls = 0
  const scan = async () => {
    const start = calls++ * 256
    const entries = Array.from({ length: 256 }, (_, index) => ({
      key: `${prefix}ses_${start + index}:req_${start + index}`,
      value: { status: "complete" },
    }))
    return { entries, next: entries[255].key }
  }
  const h = context(core.url, dir, { scan })
  let cleanup
  let failure
  try {
    cleanup = await setupManaged(h.ctx, {
      serve: async () => ({ port: 19003, stop() {} }),
      processStart: { sec: 1, usec: 2 },
    })
  } catch (error) {
    failure = error
  }
  try {
    assert.ok(failure, "setup must reject an incomplete intent scan")
    assert.match(String(failure), /observer_unavailable|incomplete/)
    assert.equal(calls, 4)
    assert.equal(h.providerInput, undefined)
    assert.equal(h.hooks.size, 0)
    assert.equal(h.rpcHandlers, undefined)
    assert.deepEqual(h.disposals, [])
    assert.equal(hasManagedHostAdmission(admission(dir)), false)
    assert.throws(() => statSync(join(dir, "rendezvous.json")), /ENOENT/)
  } finally {
    await cleanup?.()
    await core.close()
  }
})

test("plugin options and RPC definition are closed and scope-bound", () => {
  assert.deepEqual(pluginScope({ ...SCOPE, pairing_root: "/tmp/x", capability_file: "/tmp/y" }), {
    scopeID: SCOPE.scope_id,
    instanceID: SCOPE.instance_id,
    location: SCOPE.location,
    epoch: SCOPE.epoch,
  })
  assert.throws(() => pluginScope({ ...SCOPE, pairing_root: "/tmp/x" }), /capability_file/)
  assert.throws(() => pluginScope({ ...SCOPE, pairing_root: "/tmp/x", capability_file: "/tmp/y", epoch: "07" }), /epoch/)
  const definition = accountRPCDefinition()
  assert.deepEqual(Object.keys(definition.methods).sort(), ["identifyAccounts", "listAccounts"])
  assert.equal(definition.methods.identifyAccounts.input.required[0], "connection_refs")
})
