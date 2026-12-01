import { randomBytes } from "node:crypto"
import { chmodSync, mkdirSync, writeFileSync } from "node:fs"
import { join } from "node:path"
import { runDir } from "./env"

export type ManagedTarget =
  | { kind: "api"; endpoint: string; provider: string; model: string; config_revision: string }
  | { kind: "subscription"; connection_ref: string; model: string }

export type Core = {
  dataURL: string
  controlURL: string
  controlToken: string
  dataToken: string
  scopeID: string
  capability: string
  epoch: string
  configRevision: string
  capabilityFile: string
  pairingRoot: string
  location: string
  instance: string
  control: (path: string, method: string, body?: unknown) => Promise<Record<string, unknown>>
  plugin: (path: string, method: string, body?: unknown) => Promise<Record<string, unknown>>
  state: () => Promise<Record<string, unknown>>
  publishCatalog: (catalog: unknown[], expected?: string) => Promise<string>
  select: (revision: string, target: ManagedTarget) => Promise<Record<string, unknown>>
  permit: (bindingID: string, requestID: string) => Promise<Record<string, unknown>>
  claim: (input: {
    selectionRevision: string
    session: string
    affinity: string
    humanRoot: string
  }) => Promise<Record<string, unknown>>
  release: (bindingID: string, reason: string) => Promise<void>
  data: (path: string, receipt: string, body: string) => Promise<Response>
  stop: () => Promise<void>
}

export async function startCore(input: {
  binary: string
  upstreamOrigin: string
  instance: string
  location: string
  epoch: string
}): Promise<Core> {
  const stateDir = join(runDir, "router-state")
  for (const dir of [
    stateDir,
    join(runDir, "router-home"),
    join(runDir, "router-xdg/config"),
    join(runDir, "router-xdg/data"),
    join(runDir, "router-xdg/cache"),
    join(runDir, "router-xdg/state"),
  ])
    mkdirSync(dir, { recursive: true, mode: 0o700 })
  const dataToken = randomBytes(32).toString("base64url")
  const controlToken = randomBytes(32).toString("base64url")
  const hmacKey = randomBytes(32)
  for (const [name, value] of [
    ["data-token", dataToken],
    ["control-token", controlToken],
    ["session-hmac-key", hmacKey],
  ] as const)
    writeFileSync(join(stateDir, name), value, { mode: 0o600 })

  const dataPort = await freePort()
  const controlPort = await freePort()
  const dataAddr = `127.0.0.1:${dataPort}`
  const controlAddr = `127.0.0.1:${controlPort}`
  const configPath = join(runDir, "router.toml")
  writeFileSync(
    configPath,
    `schema_version = 4\n[server]\ndata_addr = "${dataAddr}"\ncontrol_addr = "${controlAddr}"\n`,
    { mode: 0o600 },
  )
  writeFileSync(
    join(stateDir, "router.json"),
    JSON.stringify({
      version: 6,
      models: [{ id: "modelresponses", name: "Managed Responses", context_limit: 1_000_000, output_limit: 384_000 }],
      providers: [
        {
          id: "a",
          name: "Synthetic Router A",
          preset: null,
          protocol: "openai-responses",
          base_url: `${input.upstreamOrigin}/v1`,
          auth: { type: "env", env: "MR_MANAGED_KEY_A" },
          models: [{ model: "modelresponses", upstream: "modelresponses" }],
        },
        {
          id: "b",
          name: "Synthetic Router B",
          preset: null,
          protocol: "openai-responses",
          base_url: `${input.upstreamOrigin}/v1`,
          auth: { type: "env", env: "MR_MANAGED_KEY_B" },
          models: [{ model: "modelresponses", upstream: "modelresponses" }],
        },
      ],
      links: [
        {
          id: "modelresponses",
          models: ["modelresponses"],
          model: "modelresponses",
          route: [{ provider: "a" }, { provider: "b" }],
          attempts: 1,
        },
      ],
      retired: { providers: [] },
    }),
    { mode: 0o600 },
  )

  let log = ""
  const router = Bun.spawn([input.binary, "--config", configPath, "--state-dir", stateDir, "serve"], {
    cwd: runDir,
    env: {
      ...process.env,
      HOME: join(runDir, "router-home"),
      XDG_CONFIG_HOME: join(runDir, "router-xdg/config"),
      XDG_DATA_HOME: join(runDir, "router-xdg/data"),
      XDG_CACHE_HOME: join(runDir, "router-xdg/cache"),
      XDG_STATE_HOME: join(runDir, "router-xdg/state"),
      TMPDIR: join(runDir, "tmp"),
      STRICT_LOOP_CONTAINER: runDir,
      MR_MANAGED_KEY_A: "synthetic-router-key-a",
      MR_MANAGED_KEY_B: "synthetic-router-key-b",
      NO_PROXY: "127.0.0.1,localhost,::1",
      no_proxy: "127.0.0.1,localhost,::1",
    },
    stdout: "pipe",
    stderr: "pipe",
  })
  const collect = async (stream: ReadableStream<Uint8Array>) => {
    const reader = stream.getReader()
    for (;;) {
      const { done, value } = await reader.read()
      if (done) return
      log += new TextDecoder().decode(value)
    }
  }
  void collect(router.stdout as ReadableStream<Uint8Array>)
  void collect(router.stderr as ReadableStream<Uint8Array>)

  const controlURL = `http://${controlAddr}`
  const dataURL = `http://${dataAddr}`
  for (let attempt = 0; attempt < 500; attempt++) {
    try {
      const response = await fetch(`${dataURL}/healthz`)
      if (response.status === 200 || response.status === 503) break
    } catch {}
    if (attempt === 499) throw new Error(`model-router did not start: ${log.slice(-4000)}`)
    await Bun.sleep(20)
  }

  const control = async (path: string, method: string, body?: unknown): Promise<Record<string, unknown>> => {
    const response = await fetch(`${controlURL}${path}`, {
      method,
      headers: {
        authorization: `Bearer ${controlToken}`,
        ...(body === undefined ? {} : { "content-type": "application/json" }),
      },
      body: body === undefined ? undefined : JSON.stringify(body),
    })
    return decode(response, `control ${method} ${path}`)
  }
  const plugin = async (path: string, method: string, body?: unknown): Promise<Record<string, unknown>> => {
    const response = await fetch(`${controlURL}${path}`, {
      method,
      headers: {
        authorization: `Bearer ${capability}`,
        ...(body === undefined ? {} : { "content-type": "application/json" }),
      },
      body: body === undefined ? undefined : JSON.stringify(body),
    })
    return decode(response, `plugin ${method} ${path}`)
  }
  const decode = async (response: Response, label: string): Promise<Record<string, unknown>> => {
    const text = await response.text()
    let parsed: unknown
    try {
      parsed = text ? JSON.parse(text) : undefined
    } catch {
      parsed = undefined
    }
    if (!response.ok) {
      const code =
        typeof parsed === "object" && parsed !== null && "error" in parsed
          ? String((parsed as { error?: { code?: unknown } }).error?.code ?? "core_error")
          : "core_error"
      throw new Error(`${label}: ${response.status} ${code}`)
    }
    if (typeof parsed !== "object" || parsed === null || Array.isArray(parsed))
      throw new Error(`${label}: invalid response`)
    return parsed as Record<string, unknown>
  }

  const paired = await control("/api/v3/opencode-managed/scopes", "POST", {
    instance_id: input.instance,
    location: input.location,
    epoch: input.epoch,
  })
  const scope = paired.scope as Record<string, unknown> | undefined
  const scopeID = typeof scope?.scope_id === "string" ? scope.scope_id : undefined
  const capability = typeof paired.capability === "string" ? paired.capability : undefined
  const expiresAt = typeof paired.expires_at === "string" ? paired.expires_at : undefined
  if (!scopeID || !capability || !expiresAt) throw new Error("managed pairing response is invalid")

  const pairingRoot = join(runDir, "pairing")
  mkdirSync(pairingRoot, { recursive: true, mode: 0o700 })
  const capabilityFile = join(pairingRoot, "capability.json")
  writeFileSync(
    capabilityFile,
    JSON.stringify({
      version: 1,
      scope_id: scopeID,
      instance_id: input.instance,
      location: input.location,
      epoch: input.epoch,
      core_url: controlURL,
      capability,
      expires_at: expiresAt,
    }),
    { mode: 0o600 },
  )
  chmodSync(capabilityFile, 0o600)

  const config = await control("/api/v3/config", "GET")
  const configRevision = typeof config.revision === "string" ? config.revision : undefined
  if (!configRevision) throw new Error("config revision is unavailable")

  const state = async () => plugin("/api/v3/opencode-managed/plugin/state", "GET")
  const publishCatalog = async (catalog: unknown[], expected = "0") => {
    const result = await plugin("/api/v3/opencode-managed/plugin/catalog", "POST", {
      epoch: input.epoch,
      catalog_revision: expected,
      catalog,
    })
    if (typeof result.catalog_revision !== "string") throw new Error("catalog revision is unavailable")
    return result.catalog_revision
  }
  const select = (revision: string, target: ManagedTarget) =>
    control(`/api/v3/opencode-managed/scopes/${scopeID}/selection`, "POST", {
      selection_revision: revision,
      target,
    })
  const permit = (bindingID: string, requestID: string) =>
    plugin("/api/v3/opencode-managed/plugin/send-permits", "POST", { binding_id: bindingID, request_id: requestID })
  const claim = (body: { selectionRevision: string; session: string; affinity: string; humanRoot: string }) =>
    plugin("/api/v3/opencode-managed/plugin/claims", "POST", {
      selection_revision: body.selectionRevision,
      session: body.session,
      affinity: body.affinity,
      human_root: body.humanRoot,
    })
  const release = async (bindingID: string, reason: string) => {
    await plugin("/api/v3/opencode-managed/plugin/release", "POST", { binding_id: bindingID, reason })
  }
  const data = (path: string, receipt: string, body: string) =>
    fetch(`${dataURL}${path}`, {
      method: "POST",
      headers: {
        authorization: `Bearer ${receipt}`,
        "content-type": "application/json",
      },
      body,
    })

  return {
    dataURL,
    controlURL,
    controlToken,
    dataToken,
    scopeID,
    capability,
    epoch: input.epoch,
    configRevision,
    capabilityFile,
    pairingRoot,
    location: input.location,
    instance: input.instance,
    control,
    plugin,
    state,
    publishCatalog,
    select,
    permit,
    claim,
    release,
    data,
    stop: async () => {
      router.kill()
      await router.exited
    },
  }
}

async function freePort(): Promise<number> {
  const server = Bun.serve({ hostname: "127.0.0.1", port: 0, fetch: () => new Response("") })
  const port = server.port
  server.stop(true)
  return port
}
