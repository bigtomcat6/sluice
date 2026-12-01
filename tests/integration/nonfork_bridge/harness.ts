import { Context, Deferred, Effect, Exit, Layer, Schema, Scope } from "effect"
import { asc, eq } from "drizzle-orm"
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
import { SessionRunnerModel } from "@opencode/core/session/runner/model"
import { SessionModelTransport } from "@opencode/core/session/model-transport"
import { Instance } from "@opencode/core/instance/service"
import { Agent } from "@opencode/core/agent"
import { Tool } from "@opencode/core/tool"
import { Model } from "@opencode/core/model"
import { Provider } from "@opencode/core/provider"
import {
  Credential as PublicCredential,
  Model as PublicModel,
  Provider as PublicProvider,
} from "@opencode/plugin/effect"
import { ModelResolver } from "@opencode/core/model-resolver"
import { Integration } from "@opencode/core/integration"
import { Credential } from "@opencode/core/credential"
import { AISDK } from "@opencode/core/aisdk"
import { Plugin } from "@opencode/core/plugin"
import { PluginModule } from "@opencode/core/plugin/module"
import { PluginHooks } from "@opencode/core/plugin/hooks"
import { Job } from "@opencode/core/job"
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
import { LLMClient, RequestExecutor } from "@opencode/ai/route"
import { randomBytes } from "node:crypto"
import { existsSync, mkdirSync, realpathSync, writeFileSync } from "node:fs"
import { join } from "node:path"
import { fileURLToPath } from "node:url"
import type { Method, Target } from "./contract"
import { METHODS } from "./contract"
import type { Bridge, BridgeCounts } from "./bridge"
import { encodeScope } from "./cap"
import { BINDING_HEADER, MANAGED_MODEL_ID, MANAGED_PROVIDER_ID } from "./constants"
import { startFakeUpstreams, type FakeUpstreams, type WireEntry } from "./fake-upstream"
import { PendingSource } from "./fake-selection"
import { FixtureResolver, type ResolverObservation } from "./resolver"
import { startRouter, type RouterProcess } from "./router-process"
import { createScopeRuntime, removeScopeRuntime, type ScopeRuntime } from "./scope"
import { disableHooks } from "./turnstate"
import { Trace } from "./trace"
import { syntheticBody, syntheticMetadata, syntheticOAuth, syntheticTarget, SYNTHETIC_CONNECTION } from "./profile-fixtures"

export type ScenarioOutcome = Readonly<{
  label: string
  kind: string
  method?: Method
  failure?: string
  error?: Readonly<{ type: string; message: string }>
  wire: WireEntry[]
  resolver: ResolverObservation[]
  bridge: BridgeCounts
  events: string[]
  model?: string
  trace: Trace["events"]
}>

export type HarnessReport = Readonly<{
  ok: boolean
  scenarios: ScenarioOutcome[]
  trapLoads: number
  routerScope: Record<string, unknown>
}>

type Scenario =
  | Readonly<{ kind: "subscription"; label: string; method: Method; order: "reverse" | "forward" }>
  | Readonly<{ kind: "api-subscription" | "subscription-api"; label: string; method: Method }>
  | Readonly<{ kind: "missing-plugin" | "hooks-disabled" | "unload" | "reload" | "bridge-gone" | "missing-model" | "receipt-mismatch"; label: string; method: Method }>

const runRoot = process.env.NONFORK_BRIDGE_RUN
const routerBin = process.env.ROUTER_BIN
const probeRoot = process.env.OPENCODE_PROBE_ROOT ?? "unknown"

export async function runNonforkBridge(): Promise<HarnessReport> {
  if (!runRoot || !routerBin) throw new Error("NONFORK_BRIDGE_RUN and ROUTER_BIN are required")
  const projectPath = join(runRoot, "project")
  for (const dir of [
    projectPath,
    join(runRoot, "home"),
    join(runRoot, "xdg/config"),
    join(runRoot, "xdg/data"),
    join(runRoot, "xdg/cache"),
    join(runRoot, "xdg/state"),
    join(runRoot, "tmp"),
  ])
    mkdirSync(dir, { recursive: true, mode: 0o700 })
  const projectDir = realpathSync(projectPath)

  const runTrace = new Trace()
  const upstreams = startFakeUpstreams(runTrace)
  let router: RouterProcess | undefined
  const outcomes: ScenarioOutcome[] = []
  try {
    router = await startRouter({
      binary: routerBin,
      runRoot,
      projectDir,
      upstreamA: upstreams.routerA,
      upstreamB: upstreams.routerB,
      instance: "nonfork-bridge",
      trace: (phase, data) => {
        runTrace.record(phase, data)
      },
    })
    const scenarios = buildScenarios()
    const report = await Effect.runPromise(
      Effect.scoped(
        Effect.gen(function* () {
          const services = yield* Layer.build(baseLayer(projectDir, runRoot, upstreams.routerA, upstreams.routerB))
          const instances = Instance.Service.of({ provide: () => (effect) => Effect.provide(effect, services) })
          const executionServices = yield* Layer.build(
            SessionExecution.layer.pipe(
              Layer.provide(Layer.succeedContext(services)),
              Layer.provide(Layer.succeed(Instance.Service, instances)),
            ),
          )
          const all = Context.merge(Context.add(services, Instance.Service, instances), executionServices)
          return yield* Effect.gen(function* () {
            const db = (yield* Database.Service).db
            const hooks = yield* PluginHooks.Service
            const agents = yield* Agent.Service
            const tools = yield* Tool.Service
            const execution = yield* SessionExecution.Service
            const compaction = yield* SessionCompaction.Service
            const providers = yield* Provider.Service
            const models = yield* Model.Service
            const integrations = yield* Integration.Service
            const store = yield* SessionStore.Service
            const modules = yield* PluginModule.make()
            yield* compaction.transform((editor) => editor.configure({ auto: false, precompute: false }))
            yield* agents.transform((editor) => editor.update(Agent.ID.make("build"), (agent) => { agent.mode = "primary" }))
            yield* installNativeTrap(providers, models, runRoot)
            let barrier: { started: Deferred.Deferred<void>; release: Deferred.Deferred<void> } | undefined
            let currentTrace = runTrace
            let bindingCapture: ((handle: string | null) => void) | undefined
            yield* tools.transform((editor) =>
              editor.add({
                name: "probe_tool",
                description: "Private barrier tool",
                input: Schema.Struct({}),
                output: Schema.Struct({ text: Schema.String }),
                options: { codemode: false },
                execute: () =>
                  Effect.gen(function* () {
                    if (!barrier) return yield* Effect.die("probe tool used without a scenario barrier")
                    currentTrace.record("internal.tool.started")
                    yield* Deferred.succeed(barrier.started, undefined)
                    yield* Deferred.await(barrier.release)
                    currentTrace.record("internal.tool.released")
                    return { output: { text: "actual-tool" }, content: "actual-tool" }
                  }),
              }),
            )
            yield* hooks.register("session", "context" as never, ((event: any) => Effect.sync(() => {
              currentTrace.record("observe.context", {
                sessionID: event.sessionID,
                model: { id: event.model?.id, providerID: event.model?.providerID },
                messages: event.messages.map((message: any) => ({ id: message.id, role: message.role })),
              })
            })) as never, { providerID: MANAGED_PROVIDER_ID })
            yield* hooks.register("session", "http.request" as never, ((event: any) => Effect.gen(function* () {
              const body = yield* Effect.promise(() => event.request.clone().text())
              // The handle stays in memory for a replay assertion; it is never
              // written to the trace or the report.
              bindingCapture?.(event.request.headers.get(BINDING_HEADER))
              currentTrace.record("observe.http.request", {
                sessionID: event.sessionID,
                kind: event.kind,
                bindingHeader: event.request.headers.get(BINDING_HEADER) !== null,
                bridgeAuthHeader: event.request.headers.get("x-modelrouter-bridge-auth") !== null,
                scopeHeader: event.request.headers.get("x-modelrouter-scope") !== null,
                body,
              })
            })) as never, { providerID: MANAGED_PROVIDER_ID })

            for (const scenario of scenarios) {
              const trace = new Trace()
              currentTrace = trace
              const outcome = yield* runOne({
                scenario,
                router,
                upstreams,
                trace,
                modules,
                hooks,
                db,
                agents,
                execution,
                providers,
                models,
                integrations,
                store,
                projectDir,
                runRoot,
                setBarrier: (next) => { barrier = next },
                currentTrace: () => currentTrace,
                setBindingCapture: (next) => { bindingCapture = next },
              }).pipe(Effect.exit)
              outcomes.push(summarize(scenario, outcome, trace))
            }
            return {
              ok: outcomes.every((outcome) => outcome.failure === undefined) && trapMarker(runRoot) === 0,
              scenarios: outcomes,
              trapLoads: trapMarker(runRoot),
              routerScope: (yield* Effect.promise(() => router!.client.readScope())) as Record<string, unknown>,
            } satisfies HarnessReport
          }).pipe(Effect.provide(all))
        }),
      ),
    )
    writeFileSync(join(runRoot, "harness-report.json"), `${JSON.stringify({
      probeRoot,
      router: { dataURL: router.dataURL, controlURL: router.controlURL, scopeID: router.pair.scopeID },
      ...report,
    }, null, 2)}\n`, { mode: 0o600 })
    return report
  } finally {
    router?.stop()
    upstreams.stop()
  }
}

function buildScenarios(): Scenario[] {
  const scenarios: Scenario[] = []
  for (const method of METHODS) {
    scenarios.push({ kind: "subscription", label: `${method}-reverse`, method, order: "reverse" })
    scenarios.push({ kind: "subscription", label: `${method}-forward`, method, order: "forward" })
  }
  scenarios.push({ kind: "api-subscription", label: "api-subscription", method: "chatgpt-browser" })
  scenarios.push({ kind: "subscription-api", label: "subscription-api", method: "chatgpt-headless" })
  scenarios.push({ kind: "missing-plugin", label: "missing-plugin", method: "chatgpt-token-sharing" })
  scenarios.push({ kind: "hooks-disabled", label: "hooks-disabled", method: "chatgpt-token-sharing" })
  scenarios.push({ kind: "unload", label: "unload", method: "chatgpt-headless" })
  scenarios.push({ kind: "reload", label: "reload", method: "chatgpt-headless" })
  scenarios.push({ kind: "bridge-gone", label: "bridge-gone", method: "chatgpt-token-sharing" })
  scenarios.push({ kind: "missing-model", label: "missing-model", method: "chatgpt-token-sharing" })
  scenarios.push({ kind: "receipt-mismatch", label: "receipt-mismatch", method: "chatgpt-token-sharing" })
  const only = process.env.NONFORK_BRIDGE_SCENARIOS?.split(",").map((item) => item.trim()).filter(Boolean)
  return only && only.length > 0 ? scenarios.filter((scenario) => only.includes(scenario.label)) : scenarios
}

function baseLayer(projectDir: string, runRoot: string, routerA: string, routerB: string) {
  const npm = Layer.succeed(
    Npm.Service,
    Npm.Service.of({
      add: () => Effect.die("unexpected npm add"),
      resolve: () => Effect.die("unexpected npm resolve"),
      check: () => Effect.die("unexpected npm check"),
      update: () => Effect.die("unexpected npm update"),
      which: () => Effect.succeed(undefined),
    }),
  )
  const transport = Layer.succeed(
    SessionModelTransport.Service,
    SessionModelTransport.Service.of({
      bind: () => ({ execute: () => Effect.die("unexpected websocket execution") }),
      close: () => Effect.void,
      closeAll: Effect.void,
    }),
  )
  const empty = { load: () => Effect.succeed(Instructions.empty) }
  const baseline = Instructions.make({
    key: Instructions.Key.make("nonfork-bridge/private"),
    codec: Schema.toCodecJson(Schema.String),
    read: Effect.succeed("Synthetic nonfork-bridge instructions"),
    render: { initial: String, changed: (_old, current) => current, removed: () => "removed" },
  })
  return Layer.mergeAll(
    LayerNode.compile(
      LayerNode.group([
        SessionRunnerLLM.node,
        Database.node,
        Bus.node,
        SessionProjector.node,
        SessionStore.node,
        SessionInbox.node,
        Agent.node,
        Model.node,
        Tool.node,
        PluginHooks.node,
        Job.node,
        FSUtil.node,
        SessionCompaction.node,
        LayerNodePlatform.llmClient,
        Plugin.node,
        Image.node,
        Provider.node,
        ModelResolver.node,
        SessionRunnerModel.node,
        Integration.node,
        Credential.node,
        Npm.node,
        AISDK.node,
        SessionModelTransport.node,
      ]),
      {
        replacements: [
          Database.node.replace(Database.configured({ path: join(runRoot, "probe.sqlite") })),
          Bus.node.replace(Bus.configured({ persist: true })),
          Snapshot.node.replace(Snapshot.noopLayer),
          Image.node.replace(
            Layer.mock(Image.Service, {
              normalize: () => Effect.die("unexpected image"),
              transform: () => Effect.die("unexpected image"),
              reload: () => Effect.die("unexpected image"),
            }),
          ),
          LayerNodePlatform.llmClient.replace(LLMClient.layer.pipe(Layer.provide(RequestExecutor.fetchLayer))),
          SessionModelTransport.node.replace(transport),
          Location.node.replace(Location.boundNode({ directory: AbsolutePath.make(projectDir) })),
          Plugin.node.replace(Layer.mock(Plugin.Service, { awaitActivation: Effect.void })),
          InstructionBuiltIns.node.replace(Layer.mock(InstructionBuiltIns.Service, { load: () => Effect.succeed(baseline) })),
          InstructionDiscovery.node.replace(Layer.mock(InstructionDiscovery.Service, { project: true, global: true, ...empty })),
          SkillInstructions.node.replace(Layer.mock(SkillInstructions.Service, empty)),
          ReferenceInstructions.node.replace(Layer.mock(ReferenceInstructions.Service, empty)),
          McpInstructions.node.replace(Layer.mock(McpInstructions.Service, empty)),
          Npm.node.replace(npm),
          AISDK.node.replace(Layer.mock(AISDK.Service, { model: () => Effect.die("unexpected aisdk") })),
        ],
      },
    ),
    Config.testLayer([]),
    Watcher.layer({ enabled: false }),
    npm,
  )
}

function installNativeTrap(providers: Provider.Interface, models: Model.Interface, runRoot: string) {
  return Effect.gen(function* () {
    const marker = join(runRoot, "trap-loaded.txt")
    const packageURL = new URL("./trap-provider.ts", import.meta.url).href
    const providerID = Provider.ID.make("native-trap")
    const modelID = Model.ID.make("native-trap")
    yield* providers.transform((editor) =>
      editor.add({
        info: Provider.Info.make({
          id: providerID,
          name: "Native trap",
          activation: "enabled",
          package: packageURL,
        }),
        models: [
          Model.Info.make({
            id: modelID,
            modelID,
            providerID,
            name: "Native trap",
            package: packageURL,
            settings: { baseURL: "http://127.0.0.1:9/v1" },
            headers: {},
            body: {},
            capabilities: { tools: true, input: ["text"], output: ["text"] },
            variants: [],
            time: { released: 0 },
            cost: [],
            status: "active",
            enabled: true,
            limit: { context: 1000, output: 100 },
          }),
        ],
      }),
    )
    yield* models.transform((editor) => editor.default.set(providerID, modelID))
  })
}

function trapMarker(runRoot: string): number {
  // The trap provider only appends when its package is actually imported.
  return existsSync(join(runRoot, "trap-loaded.txt")) ? 1 : 0
}

function summarize(
  scenario: Scenario,
  exit: Exit.Exit<ScenarioOutcome, unknown>,
  trace: Trace,
): ScenarioOutcome {
  if (Exit.isSuccess(exit)) return exit.value
  return {
    label: scenario.label,
    kind: scenario.kind,
    method: "method" in scenario ? scenario.method : undefined,
    failure: failureTag(exit),
    wire: [],
    resolver: [],
    bridge: emptyCounts(),
    events: [],
    trace: trace.events,
  }
}

function eventError(events: ReadonlyArray<{ type: string; data: unknown }>): { type: string; message: string } | undefined {
  const failed = events.find((event) => event.type === "session.execution.failed.1")
  if (!failed || typeof failed.data !== "object" || failed.data === null) return undefined
  const error = (failed.data as { error?: unknown }).error
  if (typeof error !== "object" || error === null) return undefined
  const type = (error as { type?: unknown }).type
  const message = (error as { message?: unknown }).message
  if (typeof type !== "string") return undefined
  return { type, message: typeof message === "string" ? redact(message) : "" }
}

function exitError(exit: Exit.Exit<unknown, unknown>): { type: string; message: string } {
  if (Exit.isSuccess(exit)) return { type: "none", message: "" }
  for (const reason of exit.cause.reasons) {
    if (reason._tag === "Fail" && reason.error && typeof reason.error === "object") {
      const error = reason.error as { _tag?: unknown; message?: unknown }
      const type = typeof error._tag === "string" ? error._tag : "model_unavailable"
      const message = typeof error.message === "string" ? redact(error.message) : ""
      return { type, message }
    }
  }
  return { type: "model_unavailable", message: redact(exit.cause.toString()) }
}

function failureTag(exit: Exit.Exit<unknown, unknown>): string {
  if (Exit.isSuccess(exit)) return "none"
  const reasons = exit.cause.reasons
  for (const reason of reasons) {
    if (reason._tag === "Fail" && reason.error && typeof reason.error === "object") {
      const tag = (reason.error as { _tag?: unknown })._tag
      if (typeof tag === "string") return tag
      const message = (reason.error as { message?: unknown }).message
      if (typeof message === "string" && message.length > 0) return redact(message)
    }
  }
  return `failure:${redact(Exit.isFailure(exit) ? exit.cause.toString() : "")}`
}

function redact(value: string): string {
  return value
    .replace(/Bearer\s+\S+/gi, "Bearer [redacted]")
    .replace(/[A-Za-z0-9_-]{40,}/g, "[redacted]")
    .slice(0, 200)
}

function emptyCounts(): BridgeCounts {
  return { requests: 0, rejected: {}, upstreamSends: 0, resolverCalls: 0, apiClaims: 0, releaseFailures: 0 }
}

type RunInput = {
  scenario: Scenario
  router: RouterProcess
  upstreams: FakeUpstreams
  trace: Trace
  modules: PluginModule.Interface
  hooks: PluginHooks.Interface
  db: Database.Interface["db"]
  agents: Agent.Interface
  execution: SessionExecution.Interface
  providers: Provider.Interface
  models: Model.Interface
  integrations: Integration.Interface
  store: SessionStore.Interface
  projectDir: string
  runRoot: string
  setBarrier: (barrier: { started: Deferred.Deferred<void>; release: Deferred.Deferred<void> } | undefined) => void
  currentTrace: () => Trace
  setBindingCapture: (capture: ((handle: string | null) => void) | undefined) => void
}

function runOne(input: RunInput): Effect.Effect<ScenarioOutcome, unknown> {
  const { scenario, trace } = input
  let runtime: ScopeRuntime | undefined
  let lastBridge: Bridge | undefined
  let pluginScope: Scope.Scope | undefined
  let sessionID: SessionSchema.ID | undefined
  let lastBinding: string | undefined
  const wireStart = input.upstreams.wire.length
  return Effect.gen(function* () {
    const scopeID = `scope-${scenario.label}-${randomBytes(6).toString("hex")}`
    const epoch = randomBytes(12).toString("base64url")
    const capPath = join(input.runRoot, `bridge-cap-${scopeID}.json`)
    const scope = {
      instance: "nonfork-bridge",
      location: input.projectDir,
      workspaceID: "workspace",
      epoch,
    }
    const authority = new PendingSource(join(input.runRoot, `pending-${scopeID}.json`))
    const resolver = new FixtureResolver(input.integrations, trace)
    runtime = createScopeRuntime({
      id: scopeID,
      scope,
      authority,
      resolver,
      router: input.router.client,
      trace,
      bridgeConfig: {
        capabilityFile: capPath,
        transport: { chatgpt: input.upstreams.chatgpt, openai: input.upstreams.openai },
      },
    })
    input.setBindingCapture((handle) => {
      if (handle) lastBinding = handle
    })
    const method = "method" in scenario ? scenario.method : "chatgpt-token-sharing"
    const targetA = subscriptionTarget(method, "a", scenario.label)
    const targetB = subscriptionTarget(method, "b", scenario.label)
    resolver.register(targetA.connection, method, "a")
    resolver.register(targetB.connection, method, "b")
    const selectPending = (expected: number | null, target: Target) =>
      Effect.gen(function* () {
        const pending = yield* Effect.promise(() => authority.compareAndSet(expected, target))
        trace.record("pending.select", {
          expected,
          revision: pending.revision,
          target: pendingTargetLabel(pending.target),
        })
      })

    if (scenario.kind === "api-subscription" || scenario.kind === "subscription-api" || scenario.kind === "receipt-mismatch") {
      if (scenario.kind === "api-subscription" || scenario.kind === "receipt-mismatch") {
        yield* selectPending(null, apiTarget("a", input.router.configRevision))
      } else {
        yield* selectPending(null, targetA)
      }
    } else if (scenario.kind !== "missing-model" && scenario.kind !== "missing-plugin") {
      yield* selectPending(null, targetA)
    }

    const pluginPath = fileURLToPath(new URL("./index.ts", import.meta.url))
    const loadPlugin = (options: Record<string, unknown>) =>
      Effect.gen(function* () {
        const host = makePublicHost({
          hooks: input.hooks,
          providers: input.providers,
          store: input.store,
          trace,
          options: { scope_id: scopeID, ...options },
        })
        const loaded: any = yield* input.modules.load(
          { type: "add", target: pluginPath, options: { scope_id: scopeID, ...options } },
          { install: false },
        )
        if (!("id" in loaded)) throw new Error("plugin did not load")
        const nextScope = yield* Scope.fork(yield* Effect.scope)
        pluginScope = nextScope
        yield* loaded.effect(host).pipe(Effect.provideService(Scope.Scope, nextScope))
        lastBridge = runtime?.bridge
        return nextScope
      })

    if (scenario.kind !== "missing-plugin") yield* loadPlugin({})

    sessionID = SessionSchema.ID.make(`ses_nonfork_${scenario.label.replace(/[^a-z0-9_]/gi, "_")}_${randomBytes(3).toString("hex")}`)
    yield* input.db.insert(ProjectTable).values({ id: Project.ID.global, worktree: AbsolutePath.make(input.projectDir), sandboxes: [] }).onConflictDoNothing().run().pipe(Effect.orDie)
    yield* input.db.insert(SessionTable).values({
      id: sessionID,
      project_id: Project.ID.global,
      slug: `nonfork-${scenario.label}`,
      directory: AbsolutePath.make(input.projectDir),
      title: `Nonfork bridge ${scenario.label}`,
      version: "nonfork-bridge",
    }).run().pipe(Effect.orDie)
    const session = (yield* Session.make()).forSession(sessionID)
    const switched = yield* Effect.exit(
      session.switchModel({ model: Model.Ref.make({ providerID: Provider.ID.make(MANAGED_PROVIDER_ID), id: Model.ID.make(MANAGED_MODEL_ID) }) }),
    )
    if (Exit.isFailure(switched)) {
      const events = yield* input.db.select().from(EventTable).where(eq(EventTable.aggregate_id, sessionID)).orderBy(asc(EventTable.seq)).all().pipe(Effect.orDie)
      const error = exitError(switched)
      trace.record("scenario.model_unavailable", { type: error.type })
      return {
        label: scenario.label,
        kind: scenario.kind,
        method,
        wire: [],
        resolver: [],
        bridge: emptyCounts(),
        events: events.map((event) => event.type),
        error,
        model: undefined,
        trace: trace.events,
      } satisfies ScenarioOutcome
    }
    yield* waitModel(input.store, sessionID)
    const readback = yield* input.store.get(sessionID)
    if (scenario.kind === "missing-model") {
      // Negative setup: remove the provider registered by the real plugin
      // setup through the real Provider.Service. This is not the registration path.
      yield* input.providers.transform((editor) => editor.remove(Provider.ID.make(MANAGED_PROVIDER_ID)))
    }

    if (scenario.kind === "missing-plugin") {
      // No plugin means no managed provider. The prompt fails model
      // resolution; bound the wait because there is no execution to settle.
      const prompted = yield* session.prompt({ text: `U2 ${scenario.label} missing plugin`, delivery: "queue" }).pipe(
        Effect.timeout("5 seconds"),
        Effect.exit,
      )
      yield* awaitIdleBounded(input.execution, sessionID, trace)
      trace.record("scenario.prompt", { settled: Exit.isSuccess(prompted) })
    } else if (scenario.kind === "missing-model") {
      yield* session.prompt({ text: `U2 ${scenario.label} missing model`, delivery: "queue" })
      yield* awaitIdleBounded(input.execution, sessionID, trace)
    } else if (scenario.kind === "bridge-gone") {
      yield* Effect.promise(() => runtime!.bridge!.close())
      const prompt = yield* session.prompt({ text: `U2 ${scenario.label} fail closed`, delivery: "queue" })
      yield* awaitIdleBounded(input.execution, sessionID, trace)
      trace.record("scenario.prompt", { id: prompt.id })
    } else if (scenario.kind === "hooks-disabled" || scenario.kind === "unload" || scenario.kind === "reload") {
      // One successful turn first, then remove/reload the plugin scope.
      yield* session.prompt({ text: `U2 ${scenario.label} success first`, delivery: "queue" })
      yield* input.execution.awaitIdle(sessionID)
      if (scenario.kind === "reload") {
        const oldBridgeURL = runtime!.bridge!.url
        const oldCapability = runtime!.capability!
        const oldScope = runtime!.scope
        const oldBinding = lastBinding
        if (!oldBinding) throw new Error("reload scenario did not observe a binding")
        if (pluginScope) {
          yield* Scope.close(pluginScope, Exit.void)
          pluginScope = undefined
        }
        const oldURL = yield* Effect.promise(() =>
          replayBinding(oldBridgeURL, oldScope, oldCapability, oldBinding, sessionID!),
        )
        trace.record("scenario.old_binding_replay", { target: "old_url", ...oldURL })
        const nextEpoch = randomBytes(12).toString("base64url")
        runtime!.scope = { ...oldScope, epoch: nextEpoch }
        yield* loadPlugin({})
        const newBridgeURL = runtime!.bridge!.url
        const newCapability = runtime!.capability!
        const oldScopeReplay = yield* Effect.promise(() =>
          replayBinding(newBridgeURL, oldScope, newCapability, oldBinding, sessionID!),
        )
        trace.record("scenario.old_binding_replay", { target: "new_url_old_scope", ...oldScopeReplay })
        const oldBindingReplay = yield* Effect.promise(() =>
          replayBinding(newBridgeURL, runtime!.scope, newCapability, oldBinding, sessionID!),
        )
        trace.record("scenario.old_binding_replay", { target: "new_url_new_scope", ...oldBindingReplay })
        yield* session.prompt({ text: `U3 ${scenario.label} new root`, delivery: "queue" })
        yield* input.execution.awaitIdle(sessionID)
      } else {
        if (pluginScope) {
          yield* Scope.close(pluginScope, Exit.void)
          pluginScope = undefined
        }
        if (scenario.kind === "hooks-disabled") {
          runtime!.scope = { ...runtime!.scope, epoch: randomBytes(12).toString("base64url") }
          yield* loadPlugin({ disable_hooks: true })
        }
        yield* session.prompt({ text: `U3 ${scenario.label} after hooks disabled`, delivery: "queue" })
        yield* awaitIdleBounded(input.execution, sessionID, trace)
      }
    } else if (scenario.kind === "receipt-mismatch") {
      // Core selection is B while the frozen expected target says A.
      yield* setCoreSelection(input.router, "b")
      yield* session.prompt({ text: `U2 ${scenario.label} receipt mismatch`, delivery: "queue" })
      yield* awaitIdleBounded(input.execution, sessionID, trace)
    } else if (scenario.kind === "api-subscription") {
      yield* setCoreSelection(input.router, "a")
      yield* toolPair({
        session,
        sessionID,
        input,
        barrier: input.setBarrier,
        u1: `U1 ${scenario.label} tool turn`,
        u2: `U2 ${scenario.label} queued subscription`,
        beforeRelease: Effect.gen(function* () {
          yield* selectPending(0, targetB)
        }),
      })
    } else if (scenario.kind === "subscription-api") {
      yield* setCoreSelection(input.router, "b")
      yield* toolPair({
        session,
        sessionID,
        input,
        barrier: input.setBarrier,
        u1: `U1 ${scenario.label} tool turn`,
        u2: `U2 ${scenario.label} queued api`,
        beforeRelease: Effect.gen(function* () {
          yield* selectPending(0, apiTarget("b", input.router.configRevision))
        }),
      })
    } else {
      const order = scenario.order
      yield* toolPair({
        session,
        sessionID,
        input,
        barrier: input.setBarrier,
        u1: `U1 ${scenario.label} tool turn`,
        u2: `U2 ${scenario.label} queued turn`,
        reverse: order === "reverse",
        beforeRelease: Effect.gen(function* () {
          yield* selectPending(0, targetB)
        }),
      })
    }

    const events = yield* input.db.select().from(EventTable).where(eq(EventTable.aggregate_id, sessionID)).orderBy(asc(EventTable.seq)).all().pipe(Effect.orDie)
    const wire = input.upstreams.wire.slice(wireStart)
    return {
      label: scenario.label,
      kind: scenario.kind,
      method,
      wire,
      resolver: resolver.observations.slice(),
      bridge: structuredClone(lastBridge?.counts ?? emptyCounts()),
      events: events.map((event) => event.type),
      error: eventError(events),
      model: readback?.model?.id,
      trace: trace.events,
    } satisfies ScenarioOutcome
  }).pipe(
    Effect.ensuring(
      Effect.suspend(() => {
        const steps: Array<Effect.Effect<unknown, unknown>> = []
        if (pluginScope) steps.push(Scope.close(pluginScope, Exit.void))
        if (runtime?.bridge) steps.push(Effect.promise(() => runtime!.bridge!.close()))
        if (runtime) steps.push(Effect.sync(() => removeScopeRuntime(runtime!.id)))
        input.setBarrier(undefined)
        input.setBindingCapture(undefined)
        return Effect.forEach(steps, (step) => step.pipe(Effect.catchCause(() => Effect.void)), { discard: true })
      }),
    ),
  )
}

/**
 * Narrow public-context host for the prototype. The provider editor wrapper is
 * the same mapping as `packages/core/src/plugin/host.ts` and calls the real
 * `Provider.Service.transform`; it is not a mock registry and never returns an
 * expected registration. `session.hook` is the real PluginHooks registry and
 * `session.get` reads the real SessionStore row. Unused domains are inert.
 */
function makePublicHost(input: {
  hooks: PluginHooks.Interface
  providers: Provider.Interface
  store: SessionStore.Interface
  trace: Trace
  options: Record<string, unknown>
}): any {
  const unused = () => {
    throw new Error("public host method is not available")
  }
  const group = () => new Proxy({}, { get: () => unused })
  const host: Record<string, unknown> = {
    app: { name: "nonfork-bridge", version: "0", channel: "probe" },
    location: { directory: "/tmp", workspace: "/tmp", project: "probe", worktree: "/tmp" },
    options: input.options,
    session: {
      hook: (
        name: string,
        callback: Parameters<PluginHooks.Interface["register"]>[2],
        options?: { providerID?: string },
      ) => input.hooks.register("session", name as never, callback as never, options),
      get: (query: { sessionID: SessionSchema.ID }) =>
        input.store.get(query.sessionID).pipe(
          Effect.flatMap((info) =>
            info ? Effect.succeed(info) : Effect.fail(new Error(`session not found: ${query.sessionID}`)),
          ),
        ),
      list: unused,
      create: unused,
      remove: unused,
      switchAgent: unused,
      switchModel: unused,
      prompt: unused,
      generate: unused,
      command: unused,
      compact: unused,
      synthetic: unused,
      interrupt: unused,
      update: unused,
      move: unused,
      wait: unused,
      context: unused,
      instructions: { entry: { list: unused, put: unused, remove: unused } },
    },
    provider: {
      list: unused,
      get: unused,
      reload: () => Effect.void,
      transform: (callback: (editor: any) => void) => {
        input.trace.record("host.provider.transform", { implementation: "Provider.Service.transform" })
        return input.providers.transform((editor) => {
          callback({
            list: editor.list,
            get: (id: string) => editor.get(PublicProvider.ID.make(id)),
            add: (definition: any) =>
              editor.add({
                ...definition,
                sourceConnection:
                  definition.sourceConnection?.type === "credential"
                    ? {
                        ...definition.sourceConnection,
                        id: PublicCredential.ID.make(definition.sourceConnection.id),
                      }
                    : definition.sourceConnection,
              }),
            update: (id: string, update: (provider: any) => void) =>
              editor.update(PublicProvider.ID.make(id), update),
            remove: (id: string) => editor.remove(PublicProvider.ID.make(id)),
            models: {
              set: (id: string, models: any) => editor.models.set(PublicProvider.ID.make(id), models),
              update: (providerID: string, modelID: string, update: (model: any) => void) =>
                editor.models.update(PublicProvider.ID.make(providerID), PublicModel.ID.make(modelID), update),
              remove: (providerID: string, modelID: string) =>
                editor.models.remove(PublicProvider.ID.make(providerID), PublicModel.ID.make(modelID)),
            },
          })
        })
      },
    },
    model: {
      list: unused,
      get: unused,
      reload: () => Effect.void,
      transform: unused,
    },
    storage: {
      get: () => Effect.succeed(undefined),
      set: () => Effect.void,
      remove: () => Effect.void,
      scan: () => Effect.succeed([]),
    },
  }
  for (const key of [
    "agent",
    "aisdk",
    "command",
    "credential",
    "event",
    "generate",
    "integration",
    "mcp",
    "permission",
    "plugin",
    "reference",
    "rpc",
    "shell",
    "skill",
    "tool",
    "vcs",
    "websearch",
    "worktree",
  ])
    host[key] = group()
  host.experimental = { terminal: group(), generate: group(), artifact: group() }
  return host
}

async function replayBinding(
  bridgeURL: string,
  scope: { instance: string; location: string; workspaceID: string; epoch: string },
  capability: string,
  binding: string,
  sessionID: string,
): Promise<{ reachable: boolean; status?: number }> {
  try {
    const response = await fetch(`${bridgeURL}/v1/responses`, {
      method: "POST",
      headers: {
        "content-type": "application/json",
        "x-modelrouter-bridge-auth": capability,
        "x-modelrouter-scope": encodeScope(scope),
        "x-modelrouter-binding": binding,
        "x-opencode-session-id": sessionID,
      },
      body: JSON.stringify(syntheticBody(MANAGED_MODEL_ID)),
    })
    await response.text().catch(() => "")
    return { reachable: true, status: response.status }
  } catch {
    return { reachable: false }
  }
}

function toolPair(input: {
  session: {
    prompt: (input: { text: string; delivery: "queue" }) => Effect.Effect<{ id: string }, unknown>
  }
  sessionID: SessionSchema.ID
  input: RunInput
  barrier: RunInput["setBarrier"]
  u1: string
  u2: string
  reverse?: boolean
  beforeRelease: Effect.Effect<void, unknown>
}): Effect.Effect<void, unknown> {
  return Effect.gen(function* () {
    const started = yield* Deferred.make<void>()
    const release = yield* Deferred.make<void>()
    input.barrier({ started, release })
    yield* input.session.prompt({ text: input.u1, delivery: "queue" })
    yield* Deferred.await(started).pipe(Effect.timeout("15 seconds"))
    let u2: { id: string } | undefined
    if (input.reverse) {
      u2 = yield* input.session.prompt({ text: input.u2, delivery: "queue" })
      yield* input.beforeRelease
    } else {
      yield* input.beforeRelease
      u2 = yield* input.session.prompt({ text: input.u2, delivery: "queue" })
    }
    if (u2) input.input.currentTrace().record("scenario.u2", { id: u2.id })
    yield* Deferred.succeed(release, undefined)
    yield* input.input.execution.awaitIdle(input.sessionID)
  })
}

function subscriptionTarget(method: Method, account: "a" | "b", label: string) {
  const connection = {
    ...SYNTHETIC_CONNECTION,
    id: `cred_${method}_${account}_${label.replace(/[^a-z0-9]/gi, "")}`,
    label: `Synthetic ${account.toUpperCase()}`,
  }
  return syntheticTarget({
    methodID: method,
    connection,
    metadata: syntheticMetadata(method),
  })
}

function apiTarget(provider: "a" | "b", configRevision: string) {
  return {
    kind: "api" as const,
    endpoint: MANAGED_MODEL_ID,
    provider,
    model: MANAGED_MODEL_ID,
    configRevision,
  }
}

function pendingTargetLabel(target: Target): Record<string, unknown> {
  if (target.kind === "api")
    return { kind: "api", endpoint: target.endpoint, provider: target.provider, model: target.model }
  return { kind: "subscription", methodID: target.methodID, model: target.model, connectionID: target.connection.id }
}

function setCoreSelection(router: RouterProcess, provider: "a" | "b"): Effect.Effect<void, unknown> {
  return Effect.gen(function* () {
    const scope = (yield* Effect.promise(() => router.client.readScope())) as {
      selection_revision?: unknown
    }
    const revision = typeof scope.selection_revision === "number" ? scope.selection_revision : 0
    yield* Effect.promise(() => router.client.select(provider, revision))
  })
}

function waitModel(store: SessionStore.Interface, sessionID: SessionSchema.ID): Effect.Effect<void, unknown> {
  return Effect.gen(function* () {
    for (let attempt = 0; attempt < 200; attempt++) {
      const info = yield* store.get(sessionID)
      if (info?.model?.providerID === MANAGED_PROVIDER_ID && info.model.id === MANAGED_MODEL_ID) return
      yield* Effect.sleep("10 millis")
    }
    return yield* Effect.die("session model selection was not persisted")
  })
}

/**
 * Fail-closed scenarios only need a bounded observation window. A retry that
 * never settles is itself a failure of the closed loop and is recorded.
 */
function awaitIdleBounded(
  execution: SessionExecution.Interface,
  sessionID: SessionSchema.ID,
  trace: Trace,
): Effect.Effect<void, never> {
  return execution.awaitIdle(sessionID).pipe(
    Effect.timeout("10 seconds"),
    Effect.catchCause(() => Effect.sync(() => trace.record("scenario.idle_failed"))),
    Effect.asVoid,
  )
}
