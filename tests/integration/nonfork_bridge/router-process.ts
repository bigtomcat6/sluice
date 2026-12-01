import { randomBytes } from "node:crypto"
import { appendFileSync, chmodSync, mkdirSync, writeFileSync } from "node:fs"
import { join } from "node:path"
import { RouterClient } from "./router-client"

export type RouterProcess = Readonly<{
  dataURL: string
  controlURL: string
  pair: Readonly<{ scopeID: string; capability: string }>
  configRevision: string
  client: RouterClient
  log: () => string
  stop: () => void
}>

const routeID = "modelresponses"

/**
 * Starts the real Go Core through the existing privacy-container wrapper. The
 * wrapper and its flags are reused read-only; no product file is changed.
 */
export async function startRouter(input: {
  binary: string
  runRoot: string
  projectDir: string
  upstreamA: string
  upstreamB: string
  instance: string
  trace: (phase: string, data?: Record<string, unknown>) => void
}): Promise<RouterProcess> {
  const stateDir = join(input.runRoot, "router-state")
  for (const dir of [stateDir, join(input.runRoot, "router-home"), join(input.runRoot, "router-xdg/config"), join(input.runRoot, "router-xdg/data"), join(input.runRoot, "router-xdg/cache"), join(input.runRoot, "router-xdg/state")])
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
  const configPath = join(input.runRoot, "router.toml")
  writeFileSync(configPath, `schema_version = 4\n[server]\ndata_addr = "${dataAddr}"\ncontrol_addr = "${controlAddr}"\n`, { mode: 0o600 })
  writeFileSync(
    join(stateDir, "router.json"),
    JSON.stringify({
      version: 6,
      models: [{ id: routeID, name: "Managed Responses", context_limit: 1_000_000, output_limit: 384_000 }],
      providers: [
        {
          id: "a",
          name: "Synthetic Router A",
          preset: null,
          protocol: "openai-responses",
          base_url: `${input.upstreamA}/v1`,
          auth: { type: "env", env: "NONFORK_BRIDGE_KEY_A" },
          models: [{ model: routeID, upstream: routeID }],
        },
        {
          id: "b",
          name: "Synthetic Router B",
          preset: null,
          protocol: "openai-responses",
          base_url: `${input.upstreamB}/v1`,
          auth: { type: "env", env: "NONFORK_BRIDGE_KEY_B" },
          models: [{ model: routeID, upstream: routeID }],
        },
      ],
      links: [
        {
          id: routeID,
          models: [routeID],
          model: routeID,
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
    cwd: input.runRoot,
    env: {
      ...process.env,
      HOME: join(input.runRoot, "router-home"),
      XDG_CONFIG_HOME: join(input.runRoot, "router-xdg/config"),
      XDG_DATA_HOME: join(input.runRoot, "router-xdg/data"),
      XDG_CACHE_HOME: join(input.runRoot, "router-xdg/cache"),
      XDG_STATE_HOME: join(input.runRoot, "router-xdg/state"),
      TMPDIR: input.runRoot,
      STRICT_LOOP_CONTAINER: input.runRoot,
      NONFORK_BRIDGE_KEY_A: "synthetic-router-key-a",
      NONFORK_BRIDGE_KEY_B: "synthetic-router-key-b",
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
      const text = new TextDecoder().decode(value)
      log += text
      appendFileSync(join(input.runRoot, "router-live.log"), text)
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
  const control = async (path: string, method: string, body?: unknown): Promise<unknown> => {
    const response = await fetch(`${controlURL}${path}`, {
      method,
      headers: {
        authorization: `Bearer ${controlToken}`,
        ...(body === undefined ? {} : { "content-type": "application/json" }),
      },
      body: body === undefined ? undefined : JSON.stringify(body),
    })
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
          ? String((parsed as { error?: { code?: unknown } }).error?.code ?? "control_error")
          : "control_error"
      throw new Error(`control ${method} ${path}: ${response.status} ${code}`)
    }
    return parsed
  }
  const paired = (await control("/api/v3/opencode/scopes", "POST", {
    instance_id: input.instance,
    location: input.projectDir,
  })) as { scope: { id: string }; capability: string }
  if (!paired?.scope?.id || typeof paired.capability !== "string") throw new Error("router pairing response is invalid")
  const capabilityFile = join(input.runRoot, "router-capability.json")
  writeFileSync(
    capabilityFile,
    JSON.stringify({
      version: 1,
      scope_id: paired.scope.id,
      instance_id: input.instance,
      location: input.projectDir,
      core_url: controlURL,
      capability: paired.capability,
    }),
    { mode: 0o600 },
  )
  chmodSync(capabilityFile, 0o600)
  const client = new RouterClient({ controlURL, dataURL, controlToken, dataToken })
  client.scopeID = paired.scope.id
  client.capability = paired.capability
  const configRevision = await client.configRevision()
  input.trace("router.ready", {
    scopeID: paired.scope.id,
    configRevision,
    instance: input.instance,
  })
  return {
    dataURL,
    controlURL,
    pair: { scopeID: paired.scope.id, capability: paired.capability },
    configRevision,
    client,
    log: () => log,
    stop: () => router.kill(),
  }
}

async function freePort(): Promise<number> {
  const server = Bun.serve({ hostname: "127.0.0.1", port: 0, fetch: () => new Response("") })
  const port = server.port
  server.stop(true)
  return port
}
