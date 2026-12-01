// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from "vitest"
import { defineComponent, h, shallowRef } from "vue"
import { flushPromises, mount } from "@vue/test-utils"
import { decodeStrictScopesJSON } from "../src/control/strict-decode"
import { useStrictSelection } from "../src/composables/useStrictSelection"
import StrictSelectionPanel from "../src/components/StrictSelectionPanel.vue"
import { fixture } from "./fake-control"

const scope = {
  id: "a".repeat(32),
  instance_id: "opencode-1",
  location: "/workspace",
  created_at: "2026-11-13T12:00:00Z",
  expires_at: "2026-11-14T12:00:00Z",
  revision: 2,
  selection_revision: 1,
  catalog: [
    { id: "api:sluice/chat", label: "Router chat", kind: "api", capabilities: ["chat", "tools"], status: "available" },
    { id: "subscription:runtime", label: "订阅账号", kind: "subscription", capabilities: [], status: "unsupported", reason: "runtime binding is not per-turn" },
  ],
  selection: { endpoint: "deepseek", provider: "a", model: "deepseek", config_revision: "b".repeat(64), revision: 1, set_at: "2026-11-13T12:00:00Z" },
  bindings: [{ id: "c".repeat(32), session_hash: "d".repeat(16), human_root_hash: "e".repeat(16), endpoint: "deepseek", provider: "a", model: "deepseek-v4.1-flash", config_revision: "b".repeat(64), claimed_at: "2026-11-13T12:00:00Z", expires_at: "2026-11-13T12:30:00Z", state: "active" }],
}

afterEach(() => vi.restoreAllMocks())

describe("strict selection contract", () => {
  it("decodes the exact safe shape and keeps pending separate from active binding", () => {
    const decoded = decodeStrictScopesJSON(JSON.stringify({ scopes: [scope] }))
    expect(decoded).toHaveLength(1)
    expect(decoded[0].selection?.provider).toBe("a")
    expect(decoded[0].bindings[0].state).toBe("active")
    expect(JSON.stringify(decoded)).not.toContain("capability")
    expect(JSON.stringify(decoded)).not.toContain("credential")
  })

  it("rejects unknown, capability-looking, duplicate and malformed fields", () => {
    expect(() => decodeStrictScopesJSON(JSON.stringify({ scopes: [{ ...scope, capability: "secret" }] }))).toThrow()
    expect(() => decodeStrictScopesJSON(JSON.stringify({ scopes: [scope] }).replace('"scopes"', '"scopes","capability":"x"'))).toThrow()
    expect(() => decodeStrictScopesJSON('{"scopes":[],"scopes":[]}')).toThrow()
    expect(() => decodeStrictScopesJSON(JSON.stringify({ scopes: [{ ...scope, bindings: [{ ...scope.bindings[0], state: "maybe" }] }] }))).toThrow()
    expect(() => decodeStrictScopesJSON(JSON.stringify({ scopes: [{ ...scope, selection: { ...scope.selection, revision: -1 } }] }))).toThrow()
  })
})

describe("strict selection flow", () => {
  it("reads scopes, writes only the next-turn selection and refuses stale revisions", async () => {
    let current = { scopes: [scope] }
    let expected = 1
    const calls: { url: string; init: Parameters<Parameters<typeof useStrictSelection>[0]>[1] }[] = []
    const fetch = async (url: string, init: Parameters<Parameters<typeof useStrictSelection>[0]>[1]) => {
      calls.push({ url, init })
      if (init.method === "GET") return { status: 200, ok: true, json: async () => current } as never
      if (init.method === "POST") {
        const body = JSON.parse(init.body ?? "{}")
        if (body.selection_revision !== expected) return { status: 409, ok: false } as never
        expected = 2
        current = { scopes: [{ ...scope, selection_revision: 2, selection: { ...scope.selection, provider: "b", revision: 2 } }] }
        return { status: 200, ok: true, json: async () => current.scopes[0] } as never
      }
      return { status: 200, ok: true, json: async () => ({ revoked: true }) } as never
    }
    const strict = useStrictSelection(fetch as never)
    await strict.refresh()
    expect(strict.scopes.value[0].bindings[0].state).toBe("active")
    await strict.select(strict.scopes.value[0], "deepseek", "b")
    expect(calls.at(-1)?.url).toBe("tauri-control://core/api/v3/opencode/scopes/" + scope.id + "/selection")
    expect(JSON.parse(String(calls.at(-1)?.init.body))).toEqual({ selection_revision: 1, endpoint: "deepseek", provider: "b", model: "deepseek" })
    expect(strict.scopes.value[0].selection?.provider).toBe("b")
    expect(strict.scopes.value[0].bindings[0].provider).toBe("a")
    // The next write uses the new revision; a stale UI revision is rejected.
    await strict.select({ ...strict.scopes.value[0], selection_revision: 1 }, "deepseek", "a")
    await flushPromises()
    expect(strict.error.value).toContain("版本")
    expect(strict.scopes.value[0].selection?.provider).toBe("b")
  })

  it("pairs through native only and rejects a receipt carrying a secret", async () => {
    const invoke = vi.fn(async (_command: string, _args?: Record<string, unknown>) => ({ scope_id: "a".repeat(32), path: "/private/scope.json", expires_at: "2026-11-14T12:00:00Z" }))
    const fetch = async () => ({ status: 200, ok: true, json: async () => ({ scopes: [scope] }) }) as never
    const strict = useStrictSelection(fetch as never, invoke)
    await strict.pairScope("opencode-1", "/workspace")
    expect(invoke).toHaveBeenCalledWith("strict_pair_scope", { instance_id: "opencode-1", location: "/workspace" })
    expect(strict.pairing.value?.path).toBe("/private/scope.json")
    expect(strict.scopes.value).toHaveLength(1)
    expect(JSON.stringify(strict.pairing.value)).not.toContain("capability")
    const bad = useStrictSelection(fetch as never, async () => ({ scope_id: "a".repeat(32), path: "/private/scope.json", expires_at: "2026-11-14T12:00:00Z", capability: "secret" }))
    await bad.pairScope("i", "/l")
    expect(bad.error.value).toContain("无效")
    expect(bad.pairing.value).toBeNull()
  })
})

describe("strict selection panel", () => {
  it("renders pending and active binding separately and disables subscription hot switch", async () => {
    const fetch = async (url: string, init: { method: string }) => {
      if (init.method === "GET") return { status: 200, ok: true, json: async () => ({ scopes: [scope] }) } as never
      return { status: 200, ok: true, json: async () => scope } as never
    }
    const wrapper = mount(defineComponent(() => () => h(StrictSelectionPanel, { snapshot: fixture(), connected: true, disabled: false, fetch })))
    await flushPromises()
    expect(wrapper.get("[data-strict-pending]").text()).toContain("a / deepseek")
    expect(wrapper.get("[data-strict-active]").text()).toContain("a / deepseek")
    expect(wrapper.get("[data-strict-subscription]").text()).toContain("不支持")
    expect(wrapper.text()).toContain("下一轮")
    expect(wrapper.text()).toContain("本轮已冻结")
    wrapper.unmount()
  })
})
