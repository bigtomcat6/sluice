// Real offline closed loop for the strict per-turn trial. It is driven by
// tests/integration/strict_loop/run.sh, which supplies OPENCODE_PROBE_ROOT and
// a built Router binary. No installed OpenCode, account, OAuth or quota is used.
import { test, expect } from "bun:test"
import { randomBytes } from "node:crypto"
import { appendFileSync, chmodSync, mkdirSync, writeFileSync } from "node:fs"
import { join } from "node:path"
import { Context, Deferred, Effect, Exit, Layer, Schema, Scope } from "effect"
import { eq, asc } from "drizzle-orm"
import { LayerNode } from "@opencode/util/effect/layer-node"
import { FSUtil } from "@opencode/util/fs-util"
import { Npm } from "@opencode/util/npm"
import { Watcher } from "@opencode/core/filesystem/watcher"
import { Database } from "@opencode/core/database/database"
import { Bus } from "@opencode/core/bus"
import { EventTable } from "@opencode/core/event/sql"
import { Project } from "@opencode/core/project"
import { ProjectTable } from "@opencode/core/project/sql"
import { SessionTable } from "@opencode/core/session/sql"
import { SessionSchema } from "@opencode/core/session/schema"
import { Session } from "@opencode/core/session/session"
import { SessionInbox } from "@opencode/core/session/inbox"
import { SessionStore } from "@opencode/core/session/store"
import { SessionProjector } from "@opencode/core/session/projector"
import { SessionRunnerLLM } from "@opencode/core/session/runner/llm"
import { SessionExecution } from "@opencode/core/session/execution"
import { SessionCompaction } from "@opencode/core/session/compaction"
import { Instance } from "@opencode/core/instance/service"
import { Agent } from "@opencode/core/agent"
import { Tool } from "@opencode/core/tool"
import { Model } from "@opencode/core/model"
import { Provider } from "@opencode/core/provider"
import { Integration } from "@opencode/core/integration"
import { AISDK } from "@opencode/core/aisdk"
import { Job } from "@opencode/core/job"
import { Plugin } from "@opencode/core/plugin"
import { PluginModule } from "@opencode/core/plugin/module"
import { PluginHooks } from "@opencode/core/plugin/hooks"
import { Config } from "@opencode/core/config"
import { Snapshot } from "@opencode/core/snapshot"
import { Image } from "@opencode/core/image"
import { Location } from "@opencode/core/location"
import { AbsolutePath } from "@opencode/core/schema"
import { Instructions } from "@opencode/core/instructions/index"
import { InstructionBuiltIns } from "@opencode/core/instructions/builtins"
import { InstructionDiscovery } from "@opencode/core/instruction-discovery"
import { SkillInstructions } from "@opencode/core/skill/instructions"
import { ReferenceInstructions } from "@opencode/core/reference/instructions"
import { McpInstructions } from "@opencode/core/mcp/instructions"
import { LayerNodePlatform } from "@opencode/core/effect/app-node-platform"
import { SessionModelTransport } from "@opencode/core/session/model-transport"
import { makePluginHost, httpRuntime, realTransportLayer } from "../probe/src/helpers"

const runRoot = process.env.STRICT_LOOP_RUN!
const order = process.env.STRICT_LOOP_ORDER!
const pluginDir = process.env.STRICT_LOOP_PLUGIN_DIR!
const routerBin = process.env.ROUTER_BIN!
if (!runRoot || !pluginDir || !routerBin) throw new Error("strict-loop environment is incomplete")
if (order !== "reverse" && order !== "forward" && order !== "refusal") throw new Error(`unsupported order: ${order}`)

const dataToken = randomBytes(32).toString("base64url")
const controlToken = randomBytes(32).toString("base64url")
const hmacKey = randomBytes(32)
const keyA = "synthetic-key-a"
const keyB = "synthetic-key-b"
const routeID = "strict"
const providerID = "local-router"

function loopback(server: { port: number }) {
  return `127.0.0.1:${server.port}`
}

function sse(events: unknown[]) {
  return events.map((event) => `data: ${JSON.stringify(event)}\n\n`).join("")
}

function textEvents(text: string, seq: number) {
  const id = `resp_${order}_${seq}`
  const item = { type: "message", id: `msg_${id}`, role: "assistant", status: "completed", content: [{ type: "output_text", text }] }
  return [
    { type: "response.created", response: { id, model: routeID, status: "in_progress" } },
    { type: "response.output_item.added", item: { type: "message", id: `msg_${id}`, role: "assistant" } },
    { type: "response.output_text.delta", item_id: `msg_${id}`, delta: text },
    { type: "response.output_text.done", item_id: `msg_${id}`, text },
    { type: "response.content_part.added", item_id: `msg_${id}`, part: { type: "output_text", text: "" } },
    { type: "response.content_part.done", item_id: `msg_${id}`, part: { type: "output_text", text } },
    { type: "response.output_item.done", item },
    { type: "response.completed", response: { id, model: routeID, status: "completed", output: [item] } },
  ]
}

function toolEvents(seq: number) {
  const id = `resp_${order}_${seq}`
  const item = { type: "function_call", id: `fc_${id}`, call_id: `call_${id}`, name: "probe_tool", arguments: "{}" }
  return [
    { type: "response.created", response: { id, model: routeID, status: "in_progress" } },
    { type: "response.output_item.added", item },
    { type: "response.function_call_arguments.delta", item_id: item.id, delta: "{}" },
    { type: "response.function_call_arguments.done", item_id: item.id, arguments: "{}" },
    { type: "response.output_item.done", item },
    { type: "response.completed", response: { id, model: routeID, status: "completed", output: [item] } },
  ]
}

type Wire = { provider: string; authorization: string; body: string }
const wire: Wire[] = []
let seqA = 0
let seqB = 0

const fakeA = Bun.serve({
  hostname: "127.0.0.1",
  port: 0,
  async fetch(request) {
    const body = await request.text()
    wire.push({ provider: "a", authorization: request.headers.get("authorization") === null ? "missing" : "present", body })
    const events = seqA++ === 0 ? toolEvents(1) : textEvents("continued-A", 2)
    return new Response(sse(events), { headers: { "content-type": "text/event-stream" } })
  },
})
const fakeB = Bun.serve({
  hostname: "127.0.0.1",
  port: 0,
  async fetch(request) {
    const body = await request.text()
    wire.push({ provider: "b", authorization: request.headers.get("authorization") === null ? "missing" : "present", body })
    return new Response(sse(textEvents("answer-B", ++seqB)), { headers: { "content-type": "text/event-stream" } })
  },
})

const root = runRoot
const stateDir = join(root, "state")
const configPath = join(root, "config.toml")
for (const dir of [stateDir, join(root, "home"), join(root, "xdg/config"), join(root, "xdg/data"), join(root, "xdg/cache"), join(root, "xdg/state"), join(root, "project")]) {
  mkdirSync(dir, { recursive: true, mode: 0o700 })
}
for (const [name, value] of [
  ["data-token", dataToken],
  ["control-token", controlToken],
  ["session-hmac-key", hmacKey],
] as const) {
  writeFileSync(join(stateDir, name), value, { mode: 0o600 })
}
const freePort = async () => {
  const server = Bun.serve({ hostname: "127.0.0.1", port: 0, fetch: () => new Response("") })
  const address = server.port
  server.stop(true)
  return address
}
const dataPort = await freePort()
const controlPort = await freePort()
const dataAddr = `127.0.0.1:${dataPort}`
const controlAddr = `127.0.0.1:${controlPort}`
writeFileSync(configPath, `schema_version = 4\n[server]\ndata_addr = "${dataAddr}"\ncontrol_addr = "${controlAddr}"\n`, { mode: 0o600 })
writeFileSync(join(stateDir, "router.json"), JSON.stringify({
  version: 6,
  models: [{ id: routeID, name: "Strict", context_limit: 1_000_000, output_limit: 384_000 }],
  providers: [
    { id: "a", name: "Synthetic A", preset: null, protocol: "openai-responses", base_url: `http://${loopback(fakeA)}/v1`, auth: { type: "env", env: "STRICT_LOOP_KEY_A" }, models: [{ model: routeID, upstream: routeID }] },
    { id: "b", name: "Synthetic B", preset: null, protocol: "openai-responses", base_url: `http://${loopback(fakeB)}/v1`, auth: { type: "env", env: "STRICT_LOOP_KEY_B" }, models: [{ model: routeID, upstream: routeID }] },
  ],
  links: [{ id: routeID, models: [routeID], model: routeID, route: [{ provider: "a" }, { provider: "b" }], attempts: 1 }],
  retired: { providers: [] },
}), { mode: 0o600 })

const router = Bun.spawn([routerBin, "--config", configPath, "--state-dir", stateDir, "serve"], {
  cwd: root,
  env: {
    ...process.env,
    HOME: join(root, "home"),
    XDG_CONFIG_HOME: join(root, "xdg/config"),
    XDG_DATA_HOME: join(root, "xdg/data"),
    XDG_CACHE_HOME: join(root, "xdg/cache"),
    XDG_STATE_HOME: join(root, "xdg/state"),
    TMPDIR: root,
    STRICT_LOOP_CONTAINER: root,
    STRICT_LOOP_KEY_A: keyA,
    STRICT_LOOP_KEY_B: keyB,
    NO_PROXY: "127.0.0.1,localhost,::1",
    no_proxy: "127.0.0.1,localhost,::1",
  },
  stdout: "pipe",
  stderr: "pipe",
})
let routerLog = ""
const collect = async (stream: ReadableStream<Uint8Array>) => {
  const reader = stream.getReader()
  for (;;) {
    const { done, value } = await reader.read()
    if (done) return
    const text = new TextDecoder().decode(value)
    routerLog += text
    appendFileSync(join(root, "router-live.log"), text)
  }
}
void collect(router.stdout as ReadableStream<Uint8Array>)
void collect(router.stderr as ReadableStream<Uint8Array>)

async function waitReady() {
  for (let i = 0; i < 500; i++) {
    try {
      const response = await fetch(`http://${dataAddr}/healthz`)
      if (response.status === 200 || response.status === 503) return
    } catch {}
    await Bun.sleep(20)
  }
  throw new Error(`model-router did not start: ${routerLog.slice(-4000)}`)
}
await waitReady()

async function control(path: string, method: string, body?: unknown) {
  const response = await fetch(`http://${controlAddr}${path}`, {
    method,
    redirect: "error",
    headers: { authorization: `Bearer ${controlToken}`, ...(body === undefined ? {} : { "content-type": "application/json" }) },
    body: body === undefined ? undefined : JSON.stringify(body),
  })
  const text = await response.text()
  let parsed: any = null
  try { parsed = text ? JSON.parse(text) : null } catch {}
  if (!response.ok) throw new Error(`control ${method} ${path}: ${response.status} ${text}`)
  return parsed
}

const pair = await control("/api/v3/opencode/scopes", "POST", { instance_id: "opencode-strict-loop", location: join(root, "project") })
const scopeID: string = pair.scope.id
const pairedDataAddr = (await control("/api/v3/snapshot", "GET")).settings?.data_addr
if (pairedDataAddr !== dataAddr || pairedDataAddr === controlAddr) throw new Error("strict-loop snapshot did not verify the data listener")
const capabilityFile = join(root, "capability.json")
writeFileSync(capabilityFile, JSON.stringify({
  version: 2,
  scope_id: scopeID,
  instance_id: "opencode-strict-loop",
  location: join(root, "project"),
  core_url: `http://${controlAddr}`,
  data_url: `http://${pairedDataAddr}`,
  capability: pair.capability,
}), { mode: 0o600 })
chmodSync(capabilityFile, 0o600)

async function select(provider: "a" | "b", revision: number) {
  return control(`/api/v3/opencode/scopes/${scopeID}/selection`, "POST", {
    selection_revision: revision,
    endpoint: routeID,
    provider,
    model: routeID,
  })
}
if (order !== "refusal") await select("a", 0)

const trace: Array<Record<string, unknown>> = []
const record = (phase: string, data: Record<string, unknown> = {}) => trace.push({ seq: trace.length, phase, ...data })
const directory = AbsolutePath.make(join(root, "project"))
const sessionID = SessionSchema.ID.make(`ses_strict_loop_${order}`)
const selected = Model.Info.make({
  id: Model.ID.make(routeID),
  modelID: Model.ID.make(routeID),
  providerID: Provider.ID.make(providerID),
  name: "Router strict",
  package: "@opencode/ai/providers/openai-compatible/responses",
  settings: { baseURL: `http://${dataAddr}/v1`, apiKey: dataToken, include: [] },
  compatibility: { supportsPromptCacheKey: false },
  headers: {},
  body: {},
  capabilities: { tools: true, input: ["text"], output: ["text"] },
  variants: [],
  time: { released: 0 },
  cost: [],
  status: "active",
  enabled: true,
  limit: { context: 200_000, output: 32_000 },
})
const empty = { load: () => Effect.succeed(Instructions.empty) }
const baseline = Instructions.make({
  key: Instructions.Key.make("strict-loop/private"),
  codec: Schema.toCodecJson(Schema.String),
  read: Effect.succeed("Synthetic strict-loop instructions"),
  render: { initial: String, changed: (_old, current) => current, removed: () => "removed" },
})
const npm = Layer.succeed(Npm.Service, Npm.Service.of({
  add: () => Effect.die("unexpected npm add"),
  resolve: () => Effect.die("unexpected npm resolve"),
  check: () => Effect.die("unexpected npm check"),
  update: () => Effect.die("unexpected npm update"),
  which: () => Effect.succeed(undefined),
}))
const base = Layer.mergeAll(
  LayerNode.compile(LayerNode.group([
    SessionRunnerLLM.node, Database.node, Bus.node, SessionProjector.node, SessionStore.node,
    SessionInbox.node, Agent.node, Model.node, Tool.node, PluginHooks.node, Job.node,
    FSUtil.node, SessionCompaction.node, LayerNodePlatform.llmClient, Plugin.node, Image.node,
  ]), { replacements: [
    Database.node.replace(Database.configured({ path: join(root, "probe.sqlite") })),
    Bus.node.replace(Bus.configured({ persist: true })),
    Snapshot.node.replace(Snapshot.noopLayer),
    Image.node.replace(Layer.mock(Image.Service, { normalize: () => Effect.die("unexpected image"), transform: () => Effect.die("unexpected image"), reload: () => Effect.die("unexpected image") })),
    LayerNodePlatform.llmClient.replace(httpRuntime()),
    SessionModelTransport.node.replace(realTransportLayer()),
    Location.node.replace(Location.boundNode({ directory })),
    Plugin.node.replace(Layer.mock(Plugin.Service, { awaitActivation: Effect.void })),
    InstructionBuiltIns.node.replace(Layer.mock(InstructionBuiltIns.Service, { load: () => Effect.succeed(baseline) })),
    InstructionDiscovery.node.replace(Layer.mock(InstructionDiscovery.Service, { project: true, global: true, ...empty })),
    SkillInstructions.node.replace(Layer.mock(SkillInstructions.Service, empty)),
    ReferenceInstructions.node.replace(Layer.mock(ReferenceInstructions.Service, empty)),
    McpInstructions.node.replace(Layer.mock(McpInstructions.Service, empty)),
    Model.node.replace(Layer.mock(Model.Service, { get: () => Effect.succeed(selected), all: () => Effect.succeed([selected]), available: () => Effect.succeed([selected]), default: () => Effect.succeed(selected), small: () => Effect.undefined })),
    Provider.node.replace(Layer.mock(Provider.Service, { get: () => Effect.undefined })),
    Integration.node.replace(Layer.mock(Integration.Service, { connection: { active: () => Effect.undefined, resolve: () => Effect.die("unexpected credential resolve") } })),
    Npm.node.replace(npm),
    AISDK.node.replace(Layer.mock(AISDK.Service, { model: () => Effect.die("unexpected aisdk") })),
  ] }),
  Config.testLayer([]),
  Watcher.layer({ enabled: false }),
  npm,
)

test(`${order}: real Router + real OpenCode runner + shipped plugin`, async () => {
  try {
    await Effect.runPromise(Effect.scoped(Effect.gen(function* () {
      const services = yield* Layer.build(base)
      const instances = Instance.Service.of({ provide: () => (effect) => Effect.provide(effect, services) })
      const executionServices = yield* Layer.build(SessionExecution.layer.pipe(Layer.provide(Layer.succeedContext(services)), Layer.provide(Layer.succeed(Instance.Service, instances))))
      const all = Context.merge(Context.add(services, Instance.Service, instances), executionServices)
      yield* Effect.gen(function* () {
        const db = (yield* Database.Service).db
        const hooks = yield* PluginHooks.Service
        const agents = yield* Agent.Service
        const tools = yield* Tool.Service
        const execution = yield* SessionExecution.Service
        const compaction = yield* SessionCompaction.Service
        yield* compaction.transform((editor) => editor.configure({ auto: false, precompute: false }))
        yield* agents.transform((editor) => editor.update(Agent.ID.make("build"), (agent) => { agent.mode = "primary" }))
        const started = yield* Deferred.make<void>()
        const release = yield* Deferred.make<void>()
        yield* tools.transform((editor) => editor.add({
          name: "probe_tool", description: "Private barrier tool", input: Schema.Struct({}), output: Schema.Struct({ text: Schema.String }), options: { codemode: false },
          execute: () => Effect.gen(function* () {
            record("internal.tool.started")
            yield* Deferred.succeed(started, undefined)
            yield* Deferred.await(release)
            record("internal.tool.released")
            return { output: { text: "actual-tool" }, content: "actual-tool" }
          }),
        }))
        const store = new Map<string, unknown>()
        const host = makePluginHost(hooks, { selectionURL: "unused" }) as any
        // Model.Service above has a fixed synthetic inventory. Expose that
        // inventory to the public transform too; keep the runner's fixed
        // model so refusal cases still check the request guards for old sessions.
        let visible = true
        host.model = {
          ...host.model,
          transform: (transform: (editor: {
            list(id?: string): Array<typeof selected>
            remove(provider: string, model: string): void
          }) => void) => Effect.sync(() => {
            transform({
              list: (id) => visible && (id === undefined || id === providerID) ? [selected] : [],
              remove: (provider, model) => {
                if (provider === providerID && model === routeID) visible = false
              },
            })
            return { dispose: Effect.sync(() => { visible = true }) }
          }),
        }
        host.storage = {
          get: (key: string) => Effect.sync(() => store.get(key)),
          set: (key: string, value: unknown) => Effect.sync(() => { store.set(key, value) }),
          remove: (key: string) => Effect.sync(() => { store.delete(key) }),
          scan: () => Effect.succeed([]),
        }
        const modules = yield* PluginModule.make()
        const loaded: any = yield* modules.load({
          type: "add",
          target: pluginDir,
          options: { provider_id: providerID, models: [routeID], capability_file: capabilityFile },
        }, { install: false })
        if (!("id" in loaded)) throw new Error("shipped plugin did not load")
        const pluginScope = yield* Scope.fork(yield* Effect.scope)
        yield* loaded.effect(host).pipe(Effect.provideService(Scope.Scope, pluginScope))
        expect(visible).toBe(true)
        yield* hooks.register("session", "prompt" as never, ((event: any) => Effect.sync(() => {
          record("public.prompt", { sessionID: event.sessionID, messageID: event.messageID })
        })) as never)
        yield* hooks.register("session", "context" as never, ((event: any) => Effect.sync(() => {
          record("public.context", {
            sessionID: event.sessionID,
            messages: event.messages.map((message: any) => ({ id: message.id, role: message.role })),
            model: { id: event.model.id, providerID: event.model.providerID },
          })
        })) as never, { providerID })
        yield* hooks.register("session", "http.response" as never, ((event: any) => Effect.gen(function* () {
          const body = yield* Effect.promise(() => event.response.clone().text())
          record("public.http.response", { status: event.response.status, body })
        })) as never, { providerID })
        yield* hooks.register("session", "http.request" as never, ((event: any) => Effect.gen(function* () {
          const body = yield* Effect.promise(() => event.request.clone().text())
          record("public.http", {
            sessionID: event.sessionID,
            kind: event.kind,
            model: { id: event.model.id, providerID: event.model.providerID },
            strictHandle: event.request.headers.get("x-modelrouter-strict-handle") !== null,
            authorization: event.request.headers.get("authorization") !== null,
            body,
          })
        })) as never, { providerID })

        yield* db.insert(ProjectTable).values({ id: Project.ID.global, worktree: directory, sandboxes: [] }).onConflictDoNothing().run().pipe(Effect.orDie)
        yield* db.insert(SessionTable).values({ id: sessionID, project_id: Project.ID.global, slug: `strict-loop-${order}`, directory, title: "Strict loop, no automatic title", version: "strict-loop" }).run().pipe(Effect.orDie)
        const session = (yield* Session.make()).forSession(sessionID)
        const u1 = yield* session.prompt({ text: `U1 ${order} tool turn`, delivery: "queue" })
        record("oracle.U1.admitted", { id: u1.id })
        if (order === "refusal") {
          yield* execution.awaitIdle(sessionID)
          const events = yield* db.select().from(EventTable).where(eq(EventTable.aggregate_id, sessionID)).orderBy(asc(EventTable.seq)).all().pipe(Effect.orDie)
          record("internal.persisted-events", { types: events.map((event) => event.type) })
          expect(events.some((event) => event.type === "session.execution.failed.1")).toBe(true)
          expect(wire).toHaveLength(0)
          record("assertions.completed", { refusal: true })
          yield* Scope.close(pluginScope, Exit.void)
          // With a usable selection, missing capability options must still
          // refuse in the real loader/runner, not reach the ordinary route.
          const beforeGuards = yield* Effect.promise(() => control(`/api/v3/opencode/scopes/${scopeID}`, "GET"))
          yield* Effect.promise(() => select("a", 0))
          yield* Deferred.succeed(release, undefined)
          for (const [name, capabilityOptions] of [
            ["missing", {}],
            ["null", { capability_file: null }],
            ["number", { capability_file: 42 }],
          ] as const) {
            const guarded: any = yield* modules.load({
              type: "add", target: pluginDir,
              options: { provider_id: providerID, models: [routeID], ...capabilityOptions },
            }, { install: false })
            if (!("id" in guarded)) throw new Error("shipped guard plugin did not load")
            const guardScope = yield* Scope.fork(yield* Effect.scope)
            yield* guarded.effect(host).pipe(Effect.provideService(Scope.Scope, guardScope))
            expect(visible).toBe(false)
            const guardedID = SessionSchema.ID.make(`ses_strict_loop_guard_${name}`)
            yield* db.insert(SessionTable).values({ id: guardedID, project_id: Project.ID.global, slug: `strict-guard-${name}`, directory, title: "Strict guard, no automatic title", version: "strict-loop" }).run().pipe(Effect.orDie)
            const guardedSession = (yield* Session.make()).forSession(guardedID)
            yield* guardedSession.prompt({ text: `Capability ${name} must refuse`, delivery: "queue" })
            yield* execution.awaitIdle(guardedID)
            const refused = yield* db.select().from(EventTable).where(eq(EventTable.aggregate_id, guardedID)).all().pipe(Effect.orDie)
            expect(refused.some((event) => event.type === "session.execution.failed.1")).toBe(true)
            expect(wire).toHaveLength(0)
            const scope = yield* Effect.promise(() => control(`/api/v3/opencode/scopes/${scopeID}`, "GET"))
            expect(scope.bindings).toHaveLength(beforeGuards.bindings.length)
            record("guard.refused", { capabilityOption: name, targetSends: wire.length, addedBindings: scope.bindings.length - beforeGuards.bindings.length })
            yield* Scope.close(guardScope, Exit.void)
          }
          return
        }
        yield* Deferred.await(started).pipe(Effect.timeout("15 seconds"))
        let u2: { id: string }
        if (order === "reverse") {
          u2 = yield* session.prompt({ text: "U2 queued before selection B", delivery: "queue" })
          record("oracle.U2.admitted", { id: u2.id, afterSelection: false })
          yield* Effect.promise(() => select("b", 1))
          record("selection.change", { to: "b", afterQueueAdmission: true })
        } else {
          yield* Effect.promise(() => select("b", 1))
          record("selection.change", { to: "b", beforeQueueAdmission: true })
          u2 = yield* session.prompt({ text: "U2 queued after selection B", delivery: "queue" })
          record("oracle.U2.admitted", { id: u2.id, afterSelection: true })
        }
        const synthetic = yield* session.synthetic({ text: "Synthetic steer note, not a human root", delivery: "steer", resume: false })
        record("oracle.synthetic.admitted", { id: synthetic.id })
        yield* Deferred.succeed(release, undefined)
        yield* execution.awaitIdle(sessionID)
        const events = yield* db.select().from(EventTable).where(eq(EventTable.aggregate_id, sessionID)).orderBy(asc(EventTable.seq)).all().pipe(Effect.orDie)
        record("internal.persisted-events", { types: events.map((event) => event.type) })
        expect(events.at(-1)?.type).toBe("session.execution.succeeded.1")
        expect(events.some((event) => event.type === "session.execution.failed.1")).toBe(false)
        const scope = yield* Effect.promise(() => control(`/api/v3/opencode/scopes/${scopeID}`, "GET"))
        record("control.scope", { bindings: scope.bindings.length, states: scope.bindings.map((binding: any) => binding.state), selection: scope.selection?.provider, selection_revision: scope.selection_revision })
        expect(scope.bindings).toHaveLength(2)
        expect(scope.bindings.map((binding: any) => binding.state).sort()).toEqual(["active", "released"])
        expect(new Set(scope.bindings.map((binding: any) => binding.id)).size).toBe(2)
        expect(scope.selection.provider).toBe("b")
        expect(scope.selection_revision).toBe(2)
        expect(scope.catalog.some((entry: any) => entry.kind === "subscription" && entry.status === "unsupported")).toBe(true)
        expect(scope.catalog.find((entry: any) => entry.id === `api:${providerID}/${routeID}`)?.capabilities).toEqual(["chat", "tools", "http"])
        const prompts = trace.filter((event) => event.phase === "public.prompt")
        expect(prompts.map((event) => event.messageID)).toEqual([u1.id, u2.id])
        const contexts = trace.filter((event) => event.phase === "public.context")
        expect(contexts).toHaveLength(3)
        const ids = contexts.map((event) => (event.messages as Array<{ id?: string }>).map((message) => message.id))
        expect(ids[0]).toContain(u1.id)
        expect(ids[1]).toContain(u1.id)
        expect(ids[1]).not.toContain(u2.id)
        expect(ids[2]).toContain(u2.id)
        expect(JSON.stringify(contexts[1].messages)).toContain(synthetic.id)
        const http = trace.filter((event) => event.phase === "public.http")
        expect(http).toHaveLength(3)
        expect(http.every((event) => event.strictHandle === true && event.authorization === true)).toBe(true)
        expect(wire.map((request) => request.provider)).toEqual(["a", "a", "b"])
        expect(wire.every((request) => request.authorization === "present")).toBe(true)
        expect(wire[1].body).toContain("actual-tool")
        expect(wire[1].body).toContain("Synthetic steer note")
        expect(wire[1].body).not.toContain("U2 queued")
        expect(wire[2].body).toContain("U2 queued")
        for (const request of wire) {
          expect(request.body).toContain(`"model":"${routeID}"`)
          expect(request.body).not.toContain("reasoning.encrypted_content")
          expect(request.body).not.toContain("prompt_cache_key")
        }
        record("wire.observed", { providers: wire.map((request) => request.provider), bodies: wire.map((request) => request.body) })
        record("assertions.completed", { handleReuse: scope.bindings.length === 2 })
        yield* Scope.close(pluginScope, Exit.void)
      }).pipe(Effect.provide(all))
    })))
  } finally {
    writeFileSync(join(root, `trace-${order}.json`), JSON.stringify({ order, trace, wire }, null, 2), { mode: 0o600 })
    writeFileSync(join(root, `router-${order}.log`), routerLog, { mode: 0o600 })
    router.kill()
    fakeA.stop(true)
    fakeB.stop(true)
  }
}, 90000)
