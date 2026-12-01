import { computed, ref } from "vue"
import { CONTROL_URL } from "../transport/tauri-fetch"
import type { FetchLike, HttpResponse } from "../control/api/client"
import { decodeStrictScopes, type StrictScope } from "../control/strict-decode"
import { invoke as tauriInvoke } from "@tauri-apps/api/core"

export type StrictPairing = { scope_id: string; path: string; expires_at: string }
type Invoke = (command: string, args?: Record<string, unknown>) => Promise<unknown>
type ScopeState = { scopes: StrictScope[]; available: boolean }

function receipt(value: unknown): StrictPairing {
  if (!value || typeof value !== "object" || Array.isArray(value)) throw new Error("invalid_pairing")
  const record = value as Record<string, unknown>
  if (Object.keys(record).length !== 3 || typeof record.scope_id !== "string" || !/^[0-9a-f]{32}$/.test(record.scope_id) || typeof record.path !== "string" || record.path.length === 0 || record.path.length > 4096 || typeof record.expires_at !== "string" || record.expires_at.length > 35) throw new Error("invalid_pairing")
  return { scope_id: record.scope_id, path: record.path, expires_at: record.expires_at }
}

function controller(): AbortController { return new AbortController() }

async function payload(raw: HttpResponse): Promise<unknown> {
  if (raw.body === null) return null
  if (typeof raw.json === "function") return raw.json()
  const reader = raw.body.getReader()
  const chunks: Uint8Array[] = []
  let total = 0
  for (;;) {
    const { done, value } = await reader.read()
    if (done) break
    if (value) {
      total += value.byteLength
      if (total > 512 * 1024) throw new Error("too_large")
      chunks.push(value)
    }
  }
  const bytes = new Uint8Array(total)
  let offset = 0
  for (const chunk of chunks) { bytes.set(chunk, offset); offset += chunk.byteLength }
  const text = new TextDecoder().decode(bytes)
  return text ? JSON.parse(text) : null
}

async function body(fetch: FetchLike, url: string, init: { method: string; headers?: Record<string, string>; body?: string }): Promise<unknown> {
  const raw = await fetch(url, { method: init.method, headers: init.headers ?? {}, body: init.body, signal: controller().signal })
  if (!raw.ok) throw new Error(raw.status === 409 ? "conflict" : "unavailable")
  return payload(raw)
}

// useStrictSelection is the GUI's small opt-in control surface. Pairing runs
// through the native command because the capability must be written to a
// private file; the WebView receives only the non-secret path and scope id.
export function useStrictSelection(fetch: FetchLike, pair: Invoke = tauriInvoke) {
  const state = ref<ScopeState>({ scopes: [], available: false })
  const busy = ref(false)
  const error = ref("")
  const pairing = ref<StrictPairing | null>(null)
  const scopes = computed(() => state.value.scopes)
  const active = computed(() => scopes.value.flatMap((scope) => scope.bindings.filter((binding) => binding.state === "active").map((binding) => ({ scope, binding }))))

  async function refresh(): Promise<void> {
    if (busy.value) return
    busy.value = true
    error.value = ""
    try {
      await load()
    } catch (failure) {
      state.value = { ...state.value, available: false }
      error.value = failure instanceof Error && failure.message === "conflict" ? "严格选择已被修改，请刷新后重试" : "严格切换暂不可用"
    } finally {
      busy.value = false
    }
  }

  async function load(): Promise<void> {
    state.value = { scopes: decodeStrictScopes(await body(fetch, `${CONTROL_URL}/api/v3/opencode/scopes`, { method: "GET" })), available: true }
  }

  async function pairScope(instanceID: string, location: string): Promise<void> {
    if (busy.value) return
    if (!instanceID.trim() || !location.trim()) { error.value = "请填写 OpenCode 实例与 Location"; return }
    busy.value = true
    error.value = ""
    try {
      pairing.value = receipt(await pair("strict_pair_scope", { instance_id: instanceID.trim(), location: location.trim() }))
      await load()
    } catch (failure) {
      error.value = failure instanceof Error && failure.message === "invalid_pairing" ? "受信配对返回无效" : "配对失败，请确认 Core 正在运行"
    } finally {
      busy.value = false
    }
  }

  async function select(scope: StrictScope, endpoint: string, provider: string): Promise<void> {
    if (busy.value) return
    busy.value = true
    error.value = ""
    try {
      const updated = decodeStrictScopes({ scopes: [await body(fetch, `${CONTROL_URL}/api/v3/opencode/scopes/${scope.id}/selection`, {
        method: "POST",
        headers: { "content-type": "application/json" },
        body: JSON.stringify({ selection_revision: scope.selection_revision, endpoint, provider, model: endpoint }),
      })] })[0]
      state.value = { ...state.value, scopes: state.value.scopes.map((entry) => entry.id === updated.id ? updated : entry) }
    } catch (failure) {
      error.value = failure instanceof Error && failure.message === "conflict" ? "选择版本已变化；已保留原选择，请刷新后重试" : "无法写入下一轮选择"
    } finally {
      busy.value = false
    }
  }

  async function revoke(scope: StrictScope): Promise<void> {
    if (busy.value) return
    busy.value = true
    error.value = ""
    try {
      await body(fetch, `${CONTROL_URL}/api/v3/opencode/scopes/${scope.id}`, { method: "DELETE" })
      state.value = { ...state.value, scopes: state.value.scopes.filter((entry) => entry.id !== scope.id) }
    } catch {
      error.value = "撤销配对失败"
    } finally {
      busy.value = false
    }
  }

  return { scopes, active, busy, error, pairing, refresh, pairScope, select, revoke }
}
