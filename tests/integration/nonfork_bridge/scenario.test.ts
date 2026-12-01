import { expect, test } from "bun:test"
import { METHODS } from "./contract"
import { runNonforkBridge, type HarnessReport, type ScenarioOutcome } from "./harness"

const report = await runNonforkBridge()

function scenario(label: string): ScenarioOutcome {
  const found = report.scenarios.find((item) => item.label === label)
  if (!found) throw new Error(`missing scenario ${label}`)
  return found
}

function expectSubscription(label: string, method: (typeof METHODS)[number], server: "openai" | "chatgpt") {
  const result = scenario(label)
  expect(result.failure).toBeUndefined()
  expect(result.method).toBe(method)
  expect(result.model).toBe("modelresponses")
  expect(result.wire).toHaveLength(3)
  expect(result.wire.map((entry) => entry.server)).toEqual([server, server, server])
  expect(result.wire.map((entry) => entry.account)).toEqual(["a", "a", "b"])
  expect(result.wire.every((entry) => entry.authorizationPresent)).toBe(true)
  expect(result.wire.every((entry) => entry.bridgeAuthHeader === false && entry.bindingHeader === false)).toBe(true)
  expect(result.wire[1].body).toContain("actual-tool")
  expect(result.wire[1].body).not.toContain("U2")
  expect(result.wire[2].body).toContain("U2")
  for (const entry of result.wire) {
    expect(entry.body).not.toContain("managedBinding")
    expect(entry.body).not.toContain("prompt_cache_key")
    expect(entry.body).not.toContain("reasoning.encrypted_content")
    expect(entry.body).not.toContain("x-modelrouter-bridge-auth")
  }
  expect(result.resolver.map((entry) => [entry.account, entry.generation])).toEqual([
    ["a", 1],
    ["a", 2],
    ["b", 1],
  ])
  expect(result.resolver.every((entry) => entry.targetMethod === method && entry.connectionMethod === "oauth")).toBe(true)
  expect(result.resolver.every((entry) => entry.refreshCount === 0)).toBe(true)
  expect(result.bridge).toMatchObject({
    requests: 3,
    upstreamSends: 3,
    resolverCalls: 3,
    apiClaims: 0,
    releaseFailures: 0,
    rejected: {},
  })
  expect(result.events).toContain("session.execution.succeeded.1")
  expect(result.events).not.toContain("session.execution.failed.1")
  const http = result.trace.filter((event) => event.phase === "observe.http.request")
  expect(http).toHaveLength(3)
  expect(http.every((event) => event.bindingHeader === true && event.bridgeAuthHeader === true && event.scopeHeader === true)).toBe(true)
  const freezes = result.trace.filter((event) => event.phase === "turn.freeze")
  expect(freezes.map((event) => event.revision)).toEqual([0, 1])
  const sessionID = freezes[0].sessionID
  const humanRoot = freezes[0].humanRoot
  expect(freezes[0].affinity).toBe(sessionID)
  expect(humanRoot).toMatch(/^msg_/)
  expect(result.trace.some((event) => event.phase === "host.provider.transform")).toBe(true)
  expect(result.trace.some((event) => event.phase === "plugin.provider.registered")).toBe(true)
  expect(result.trace.some((event) => event.phase === "host.session.get")).toBe(true)
  for (const entry of result.wire) {
    expect(entry.sessionID).toBe(sessionID)
    expect(entry.sessionID).not.toBe(humanRoot)
  }
}

test("subscription matrix freezes A across the tool continuation and selects B for the next root", () => {
  expect(report.ok).toBe(true)
  expect(report.scenarios).toHaveLength(15)
  expect(report.trapLoads).toBe(0)
  expectSubscription("chatgpt-token-sharing-reverse", "chatgpt-token-sharing", "openai")
  expectSubscription("chatgpt-token-sharing-forward", "chatgpt-token-sharing", "openai")
  expectSubscription("chatgpt-browser-reverse", "chatgpt-browser", "chatgpt")
  expectSubscription("chatgpt-browser-forward", "chatgpt-browser", "chatgpt")
  expectSubscription("chatgpt-headless-reverse", "chatgpt-headless", "chatgpt")
  expectSubscription("chatgpt-headless-forward", "chatgpt-headless", "chatgpt")
}, 120000)

test("API and subscription targets stay on their frozen branch in both directions", async () => {
  const apiFirst = scenario("api-subscription")
  expect(apiFirst.failure).toBeUndefined()
  expect(apiFirst.wire.map((entry) => entry.server)).toEqual(["router-a", "router-a", "chatgpt"])
  expect(apiFirst.wire[0].model).toBe("modelresponses")
  expect(apiFirst.wire[1].body).toContain("actual-tool")
  expect(apiFirst.bridge.apiClaims).toBe(1)
  expect(apiFirst.bridge.rejected).toEqual({})
  expect(apiFirst.events).toContain("session.execution.succeeded.1")
  expect(apiFirst.wire.every((entry) => entry.bridgeAuthHeader === false && entry.bindingHeader === false)).toBe(true)

  const subscriptionFirst = scenario("subscription-api")
  expect(subscriptionFirst.failure).toBeUndefined()
  expect(subscriptionFirst.wire.map((entry) => entry.server)).toEqual(["chatgpt", "chatgpt", "router-b"])
  expect(subscriptionFirst.wire[2].model).toBe("modelresponses")
  expect(subscriptionFirst.bridge.apiClaims).toBe(1)
  expect(subscriptionFirst.bridge.rejected).toEqual({})
  expect(subscriptionFirst.events).toContain("session.execution.succeeded.1")

  const runRoot = process.env.NONFORK_BRIDGE_RUN!
  const routerLog = await Bun.file(`${runRoot}/router-live.log`).text()
  expect(routerLog).not.toContain("synthetic-access")
  expect(routerLog).not.toContain("U1 chatgpt-browser-reverse")
  expect(routerLog).not.toContain("U1 chatgpt-headless-reverse")
  expect(routerLog).not.toContain("x-modelrouter-bridge-auth")
})

test("missing plugin, disabled hooks, unload, reload, bridge loss and missing model all fail closed without native fallback", () => {
  const missing = scenario("missing-plugin")
  expect(missing.wire).toHaveLength(0)
  expect(missing.resolver).toHaveLength(0)
  expect(missing.bridge).toMatchObject({ requests: 0, upstreamSends: 0, resolverCalls: 0, apiClaims: 0 })
  expect(missing.error).toBeDefined()
  expect(missing.error?.message).toContain("modelrouter-managed/modelresponses")

  const disabled = scenario("hooks-disabled")
  expect(disabled.wire).toHaveLength(1)
  expect(disabled.resolver).toHaveLength(1)
  expect(disabled.bridge.rejected).toEqual({ missing_binding: 1 })
  expect(disabled.events).toContain("session.execution.succeeded.1")
  expect(disabled.events).toContain("session.execution.failed.1")
  expect(disabled.error?.message).toContain("missing_binding")

  const unloaded = scenario("unload")
  expect(unloaded.wire).toHaveLength(1)
  expect(unloaded.resolver).toHaveLength(1)
  expect(unloaded.bridge.requests).toBe(1)
  expect(unloaded.bridge.upstreamSends).toBe(1)
  expect(unloaded.events).toContain("session.execution.succeeded.1")
  expect(unloaded.events).toContain("session.execution.failed.1")
  expect(unloaded.error).toBeDefined()

  const reloaded = scenario("reload")
  expect(reloaded.failure).toBeUndefined()
  expect(reloaded.wire).toHaveLength(2)
  expect(reloaded.resolver).toHaveLength(2)
  expect(reloaded.bridge).toMatchObject({
    requests: 3,
    upstreamSends: 1,
    resolverCalls: 1,
    apiClaims: 0,
    releaseFailures: 0,
    rejected: { scope_mismatch: 1, unknown_binding: 1 },
  })
  expect(reloaded.events).toContain("session.execution.succeeded.1")
  expect(reloaded.events).not.toContain("session.execution.failed.1")
  const replays = reloaded.trace.filter((event) => event.phase === "scenario.old_binding_replay")
  expect(replays).toHaveLength(3)
  const oldURL = replays.find((event) => event.target === "old_url")
  const oldScope = replays.find((event) => event.target === "new_url_old_scope")
  const oldBinding = replays.find((event) => event.target === "new_url_new_scope")
  expect(oldURL?.status === 401 || oldURL?.reachable === false).toBe(true)
  expect(oldScope).toMatchObject({ reachable: true, status: 401 })
  expect(oldBinding).toMatchObject({ reachable: true, status: 409 })

  const gone = scenario("bridge-gone")
  expect(gone.wire).toHaveLength(0)
  expect(gone.resolver).toHaveLength(0)
  expect(gone.bridge.requests).toBe(0)
  expect(gone.events).toContain("session.execution.failed.1")

  const model = scenario("missing-model")
  expect(model.wire).toHaveLength(0)
  expect(model.resolver).toHaveLength(0)
  expect(model.bridge.requests).toBe(0)
  expect(model.events).toContain("session.execution.failed.1")
  expect(model.error).toMatchObject({ type: "provider.no-route" })
  expect(model.error?.message).toContain("Model unavailable: modelrouter-managed/modelresponses")
  expect(report.trapLoads).toBe(0)
})

test("a Core claim receipt mismatch releases and seals without an inference send", () => {
  const mismatch = scenario("receipt-mismatch")
  expect(mismatch.wire).toHaveLength(0)
  expect(mismatch.bridge).toMatchObject({
    requests: 1,
    upstreamSends: 0,
    resolverCalls: 0,
    apiClaims: 1,
    releaseFailures: 0,
    rejected: { receipt_mismatch: 1 },
  })
  expect(mismatch.events).toContain("session.execution.failed.1")
  expect(mismatch.error?.message).toContain("receipt_mismatch")
  const bindings = report.routerScope.bindings as Array<{ provider: string; state: string }>
  expect(bindings.length).toBeGreaterThan(0)
  expect(bindings.every((binding) => binding.state === "released")).toBe(true)
  expect(bindings.some((binding) => binding.provider === "b")).toBe(true)
})
