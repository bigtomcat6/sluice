// Terminal-safe, pure display helpers. They are the single place that strips
// escape/control sequences from untrusted control-plane strings and that
// measures/clips display width without splitting a wide glyph. No OpenTUI and
// no terminal access, so they are unit-testable offline.
import type { RoutingRequest, SelectionSummary } from "./api/schema"

// Missing observations stay absent; callers provide the wording for known values.
export function joinSentence(fragments: readonly (string | null | undefined)[]): string {
  return fragments.flatMap(fragment => fragment?.trim() ? [fragment.trim()] : []).join(" · ")
}

export function serviceLightSentences(coreLabel: string, providers: readonly { credential_state?: string }[] | null, connected: boolean, opencodeState?: string): [string, string, string] {
  const core = `Core ${sanitize(coreLabel).replace(/（[^）]*）/g, "").trim()}`
  const services = connected && providers !== null
    ? `服务 ${providers.filter(provider => provider.credential_state === "locally_available").length} / ${providers.length} 可用`
    : "服务状态未知"
  const opencode = opencodeState === "good" ? "OpenCode 已接入"
    : opencodeState === "absent" ? "OpenCode 未接入"
    : opencodeState === "caution" || opencodeState === "error" ? "OpenCode 接入需检查" : "OpenCode 还没检查"
  return [core, services, opencode]
}

// Stable request errors from gateway validation/relay, session admission and
// the app dispatcher/data edge. Unknown future codes stay in request details.
const requestErrors: Record<string, string> = {
  failover_all_cooling: "可用服务都在冷却，请稍后重试",
  quota_account_frozen: "账号额度已用尽，稍后自动重试",
  provider_capacity_full: "所选服务的并发或速率已满，请稍后重试",
  session_finalize_pending: "会话记录正在落盘，请稍后重试",
  config_changed: "请求期间配置已变化，请重新发送",
  invalid_request_id: "请求标识无效",
  sse_event_too_large: "服务返回的单条消息过大",
  nonstream_response_too_large: "服务返回的内容过大",
  stream_truncated: "回答在传输完成前中断",
  stream_failed: "服务在回答过程中出错",
  upstream_auth_failed: "服务未通过身份认证",
  upstream_rate_limited: "服务请求过于频繁，请稍后再试",
  upstream_rejected: "服务拒绝了这次请求",
  context_length_exceeded: "消息超出模型的上下文上限",
  upstream_unavailable: "服务暂时不可用",
  upstream_read_failed: "读取服务回答失败",
  upstream_timeout: "等待服务回答超时",
  downstream_write_failed: "向应用传送回答失败",
  cancelled: "请求已取消",
  transform_failed: "转换服务回答失败",
  upstream_protocol_mismatch: "服务返回的格式与请求不一致",
  thinking_unsupported: "所选服务不支持请求的思考设置",
  thinking_not_observed: "所选服务未返回要求的思考内容",
  thinking_verification_buffer_limit: "服务返回的思考内容超出校验上限",
  invalid_json: "请求不是有效的 JSON",
  invalid_request: "请求内容无效",
  request_too_large: "请求内容过大",
  request_budget_unavailable: "本机共享实时请求预算不足，请稍后重试",
  json_depth_exceeded: "请求内容嵌套过深",
  duplicate_field: "请求含有重复字段",
  unsupported_parameter: "请求含有不支持的参数",
  unsupported_feature: "请求使用了不支持的功能",
  unknown_model: "请求的模型不可用",
  invalid_messages: "消息格式无效",
  unsupported_content: "消息含有不支持的内容",
  invalid_tool_history: "工具调用记录不完整或无效",
  conflicting_max_tokens: "请求中的输出上限设置相互冲突",
  session_required: "请求缺少会话标识",
  session_header_conflict: "请求中的会话标识相互冲突",
  session_invalid: "请求中的会话标识无效",
  model_required: "请求未指定模型",
  installation_secret_invalid: "本机会话密钥无效",
  credential_unavailable: "读不到目标服务的凭据",
  session_capacity: "活跃会话已达上限",
  internal_error: "Core 内部出错",
  no_account: "路由还没有可用的目标服务",
  telemetry_unavailable: "本地请求记录暂时不可用",
  store_unavailable: "本地数据库暂时不可用",
  upstream_connect_failed: "连接服务失败",
  link_not_found: "请求的路由不存在，可能已被删除",
  forbidden: "请求的来源或主机地址不被允许",
  unauthorized: "请求未通过本机身份认证",
  router_unavailable: "Core 暂时不可用",
  invalid_path: "请求地址无效",
  not_found: "请求的地址不存在",
  unsupported_media_type: "请求的内容类型不受支持",
  router_busy: "同时进行的请求已达上限",
  router_draining: "Core 正在停止，暂不接受新请求",
  method_not_allowed: "请求方法不受支持",
}

export function errorText(code: string): string {
  return Object.hasOwn(requestErrors, code) ? requestErrors[code]! : "其他错误"
}

export function requestStatusText(status: string, error?: string | null): string {
  if (error) return errorText(error)
  const text: Record<string, string> = { inflight: "正在回答", completed: "已完成", failed: "请求失败", cancelled: "请求已取消", interrupted: "请求已中断" }
  return Object.hasOwn(text, status) ? text[status]! : "请求状态未知"
}

export function usageStateText(state: string | null, pending: boolean): string {
  const text: Record<string, string> = { complete: "用量完整", partial: "用量不完整", missing: "用量未知" }
  return state === null ? pending ? "用量待返回" : "用量未采集" : Object.hasOwn(text, state) ? text[state]! : "用量未知"
}

export function commitStateText(state: string): string {
  const text: Record<string, string> = { yes: "已开始向应用传送回答", no: "尚未向应用传送回答", unknown: "是否传送回答未知" }
  return Object.hasOwn(text, state) ? text[state]! : "是否传送回答未知"
}

export function requestDiagnostics(r: RoutingRequest): string {
  return sanitize(`request_id=${r.request_id} · decision=${r.decision} · error_code=${r.error_code ?? "null"} · upstream_status=${r.upstream_status ?? "null"}`)
}

export function credentialText(state: string | undefined): string {
  const text: Record<string, string> = { not_checked: "还没检查", locally_available: "本机可读取", unavailable: "读不到凭据" }
  return state === undefined ? text.not_checked! : Object.hasOwn(text, state) ? text[state]! : "凭据状态未知"
}

export function credentialObservation(state: string | undefined): string {
  return `最近一次本地观察：${credentialText(state)}（可能早于凭据修改）`
}

export const credentialExplanation = "最近一次本地观察只说明本机能否读取凭据，不代表服务那边已经验证通过。"

export function credentialSummary(missingRoute: string | undefined, unreadableRoute: string | undefined, unchecked: boolean, secondary: boolean): string {
  const observation = missingRoute !== undefined ? `${sanitize(missingRoute)} 没有可用的目标`
    : unreadableRoute !== undefined ? `${sanitize(unreadableRoute)} 的当前目标读不到凭据`
    : unchecked ? "有路由的当前目标还没检查凭据" : secondary ? "有非当前目标读不到凭据" : "每条路由的当前目标凭据都本机可读取"
  return `最近一次本地观察：${observation}`
}

// effectiveRouteTarget is the provider Core expects a route to use now. The
// routing view is authoritative over the legacy selection: its primary (pin or
// plan), then a persisted current selection, then the first automatic plan
// candidate that passed the local check. An empty or wholly unavailable plan
// stays null; callers must not invent a usable target.
export function effectiveRouteTarget(selection: Pick<SelectionSummary, "current" | "routing">): string | null {
  const routing = selection.routing
  if (!routing) return selection.current
  if (routing.primary.provider) return routing.primary.provider
  if (selection.current) return selection.current
  const unavailable = new Set(routing.unavailable.map(item => item.provider))
  return routing.plan.find(item => !unavailable.has(item.provider))?.provider ?? null
}

// ANSI OSC (terminated by BEL or ST), CSI, and remaining single ESC sequences.
const OSC = /\u001b\][^\u0007\u001b]*(?:\u0007|\u001b\\)/g
const CSI = /\u001b\[[0-?]*[ -/]*[@-~]/g
const ESC_SEQUENCE = /\u001b[@-Z\\-_]?/g

// Format (Cf) code points that are not printable and are dropped. ZWJ is
// included, so a joiner sequence degrades to its safe component glyphs.
function isFormat(cp: number): boolean {
  return (
    (cp >= 0x200b && cp <= 0x200f) ||
    (cp >= 0x2028 && cp <= 0x202e) ||
    (cp >= 0x2060 && cp <= 0x206f) ||
    (cp >= 0xfff9 && cp <= 0xfffb) ||
    (cp >= 0x1d173 && cp <= 0x1d17a) ||
    cp === 0xe0001 ||
    (cp >= 0xe0020 && cp <= 0xe007f) ||
    cp === 0xfeff
  )
}

function isPrintable(cp: number): boolean {
  if (cp < 0x20) return false
  if (cp === 0x7f) return false
  if (cp >= 0x80 && cp <= 0x9f) return false
  if (cp >= 0xd800 && cp <= 0xdfff) return false
  if (isFormat(cp)) return false
  return true
}

// sanitize removes terminal control sequences and non-printables while keeping
// ordinary Unicode (CJK, accented letters, emoji) intact.
export function sanitize(value: string): string {
  const stripped = value.replace(OSC, "").replace(CSI, "").replace(ESC_SEQUENCE, "")
  let out = ""
  for (const char of stripped) {
    const cp = char.codePointAt(0)
    if (cp !== undefined && isPrintable(cp)) out += char
  }
  return out
}

// Destination paths must preserve filename identity, including invisible
// characters and literal backslashes. Render them using reversible escapes.
export function displayPath(value: string): string {
  let out = ""
  for (const char of JSON.stringify(value).slice(1, -1)) {
    const cp = char.codePointAt(0)
    out += cp !== undefined && isPrintable(cp) ? char : char.split("")
      .map(unit => `\\u${unit.charCodeAt(0).toString(16).padStart(4, "0")}`).join("")
  }
  return out
}

export function configWarningSentences(warnings: readonly string[], currentProvider: (route: string) => string | null | undefined): string[] {
  return warnings.map(code => {
    if (code === "selection_not_persisted") return "有路由的选择没能写进数据库，Core 会在下次修改或重启时重试"
    const selection = /^selection_changed:([a-z][a-z0-9_-]{0,31})$/.exec(code)
    if (selection) {
      const provider = currentProvider(selection[1])
      if (provider === undefined) return `${selection[1]} 的当前提供商已不在生效列表里，等待更新后的快照确认选择`
      return provider ? `${selection[1]} 的当前提供商已不在生效列表里，已切到 ${sanitize(provider)}` : `${selection[1]} 的生效列表为空，当前选择已清空`
    }
    const limits = /^declaration_limits_changed:([a-z][a-z0-9_-]{0,31})$/.exec(code)
    return limits ? `${limits[1]} 宣告的上限变了，需要重新复制接入片段并重启一次 OpenCode` : sanitize(code)
  })
}

function isCombining(cp: number): boolean {
  return (
    (cp >= 0x0300 && cp <= 0x036f) ||
    (cp >= 0x0483 && cp <= 0x0489) ||
    (cp >= 0x0591 && cp <= 0x05bd) ||
    (cp >= 0x0610 && cp <= 0x061a) ||
    (cp >= 0x064b && cp <= 0x065f) ||
    (cp >= 0x0670 && cp <= 0x0670) ||
    (cp >= 0x06d6 && cp <= 0x06dc) ||
    (cp >= 0x0730 && cp <= 0x074a) ||
    (cp >= 0x07a6 && cp <= 0x07b0) ||
    (cp >= 0x0900 && cp <= 0x0903) ||
    (cp >= 0x093a && cp <= 0x094f) ||
    (cp >= 0x0951 && cp <= 0x0957) ||
    (cp >= 0x1ab0 && cp <= 0x1aff) ||
    (cp >= 0x1dc0 && cp <= 0x1dff) ||
    (cp >= 0x20d0 && cp <= 0x20ff) ||
    (cp >= 0xfe00 && cp <= 0xfe0f) ||
    (cp >= 0xfe20 && cp <= 0xfe2f)
  )
}

function isWide(cp: number): boolean {
  return (
    (cp >= 0x1100 && cp <= 0x115f) ||
    (cp >= 0x2e80 && cp <= 0x303e) ||
    (cp >= 0x3041 && cp <= 0x33ff) ||
    (cp >= 0x3400 && cp <= 0x4dbf) ||
    (cp >= 0x4e00 && cp <= 0x9fff) ||
    (cp >= 0xa000 && cp <= 0xa4cf) ||
    (cp >= 0xac00 && cp <= 0xd7a3) ||
    (cp >= 0xf900 && cp <= 0xfaff) ||
    (cp >= 0xfe10 && cp <= 0xfe19) ||
    (cp >= 0xfe30 && cp <= 0xfe6f) ||
    (cp >= 0xff00 && cp <= 0xff60) ||
    (cp >= 0xffe0 && cp <= 0xffe6) ||
    (cp >= 0x1f300 && cp <= 0x1faff) ||
    (cp >= 0x20000 && cp <= 0x3fffd)
  )
}

function charWidth(cp: number): number {
  if (isCombining(cp)) return 0
  if (isWide(cp)) return 2
  return 1
}

// displayWidth counts terminal cells, treating wide CJK/emoji as two and
// combining marks/format characters as zero.
export function displayWidth(value: string): number {
  let total = 0
  for (const char of value) {
    const cp = char.codePointAt(0)
    if (cp !== undefined) total += charWidth(cp)
  }
  return total
}

// clip bounds a string to maxWidth cells. It never splits a wide glyph and
// appends an ellipsis when it actually shortens the value.
export function clip(value: string, maxWidth: number): string {
  if (maxWidth <= 0) return ""
  if (displayWidth(value) <= maxWidth) return value
  const limit = maxWidth - 1
  let out = ""
  let used = 0
  for (const char of value) {
    const cp = char.codePointAt(0)
    const width = cp === undefined ? 0 : charWidth(cp)
    if (used + width > limit) break
    out += char
    used += width
  }
  return `${out}\u2026`
}

// pad right-pads a display string to width cells (no-op when it already fits).
export function pad(value: string, width: number): string {
  const current = displayWidth(value)
  return current >= width ? value : value + " ".repeat(width - current)
}

// formatDuration renders an idle age compactly.
export function formatDuration(seconds: number): string {
  if (!Number.isFinite(seconds) || seconds < 0) return "N/A"
  if (seconds < 60) return `${Math.floor(seconds)}s`
  if (seconds < 3600) return `${Math.floor(seconds / 60)}m`
  if (seconds < 86400) return `${Math.floor(seconds / 3600)}h`
  return `${Math.floor(seconds / 86400)}d`
}

// formatTimestamp returns a sanitized UTC RFC3339 timestamp for display. It
// never consults the host clock, so rendered values stay deterministic.
export function formatTimestamp(timestamp: string): string {
  return sanitize(timestamp)
}

const pad2 = (value: number) => String(value).padStart(2, "0");

// localClock renders an RFC3339 instant as host-local HH:mm:ss (D7). Unparseable
// values keep the sanitized time-of-day characters instead of guessing a zone.
export function localClock(timestamp: string): string {
  const ms = Date.parse(timestamp);
  if (!Number.isFinite(ms)) return sanitize(timestamp).slice(11, 19);
  const d = new Date(ms);
  return `${pad2(d.getHours())}:${pad2(d.getMinutes())}:${pad2(d.getSeconds())}`;
}

// localDateTime is localClock with the host-local calendar date in front.
export function localDateTime(timestamp: string): string {
  const ms = Date.parse(timestamp);
  if (!Number.isFinite(ms)) return sanitize(timestamp);
  const d = new Date(ms);
  return `${d.getFullYear()}-${pad2(d.getMonth() + 1)}-${pad2(d.getDate())} ${localClock(timestamp)}`;
}

// History filters stay UTC RFC3339 on the wire; datetime-local inputs show host wall time.
export function toLocalInput(timestamp: string | undefined): string {
  const ms = Date.parse(timestamp ?? "");
  if (!Number.isFinite(ms)) return "";
  const d = new Date(ms);
  return `${d.getFullYear()}-${pad2(d.getMonth() + 1)}-${pad2(d.getDate())}T${pad2(d.getHours())}:${pad2(d.getMinutes())}`;
}
export function fromLocalInput(value: string): string | undefined {
  const ms = value ? new Date(value).getTime() : NaN;
  return Number.isFinite(ms) ? new Date(ms).toISOString().replace(/\.\d{3}Z$/, "Z") : undefined;
}

// shortHash is the 12-character session prefix used by the Sessions view.
export function shortHash(hash: string): string {
  return sanitize(hash).slice(0, 12)
}

// The logical client session id is the only attribution a request row may show.
// The affinity session HMAC is a separate value and must never stand in for it;
// no title is guessed, and a missing source stays explicit.
const CLIENT_SESSION_SHORT = 12
export function clientSessionLabel(request: Pick<RoutingRequest, "client_session">): string {
  const session = request.client_session
  if (!session) return "未识别会话"
  return `OpenCode ${sanitize(session.id).slice(0, CLIENT_SESSION_SHORT)}`
}

// WindowLines is the visible slice of a longer body plus its clamping metadata.
export interface WindowLines {
  visible: string[]
  offset: number
  maxOffset: number
  total: number
}

// windowLines returns the height-sized viewport at offset, clamped to the
// content. It is the single definition of "scroll by one line" for the
// Overview and Settings bodies; headers/footers stay outside this window.
export function windowLines(lines: string[], height: number, offset: number): WindowLines {
  const total = lines.length
  const size = Math.max(0, Math.floor(height))
  const maxOffset = Math.max(0, total - size)
  const clamped = Math.min(Math.max(0, Math.floor(offset)), maxOffset)
  return { visible: lines.slice(clamped, clamped + size), offset: clamped, maxOffset, total }
}

export const maskingSourceLabels: Record<string, string> = { rule: "规则", yours: "你的规则", word: "敏感词", model: "本地模型", known: "已知格式" };
export const maskingActionLabels: Record<string, string> = { mask: "替换", warn: "警告", block: "阻止" };
