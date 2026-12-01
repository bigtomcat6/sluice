import type { ProviderStats } from "../api/schema"
import type { ConnectionState } from "../state/store"
import { clip, displayWidth, sanitize, shortHash, windowLines } from "../display"
export interface OverviewInput { state: ConnectionState; width: number }
export interface AccountChoice { endpoint: string; accountId: string }
interface OverviewRow { text: string; choice?: AccountChoice; current?: boolean }
export function groupLine(label: string, stats: ProviderStats): string {
  const rate=stats.cache_hit_rate===null?"N/A":`${(stats.cache_hit_rate*100).toFixed(1)}%`
  return `${sanitize(label)}: requests ${stats.requests}, errors ${stats.errors}, cache ${rate}, complete ${stats.complete_usage_requests}, unknown ${stats.unknown_usage_requests} (unknown not zero)`
}
function endpointLines(value: string, width: number): string[] {
  const lines: string[]=[]; let line="",cells=0
  for (const char of value) { const size=displayWidth(char); if (cells+size>Math.max(2,width-1)) { lines.push(line); line=width>3?"  ":""; cells=line.length }; line+=char; cells+=size }
  lines.push(line); return lines
}
export function overviewRows({state,width}: OverviewInput): OverviewRow[] {
  const s=state.snapshot
  if (!s) return [{text:"Overview"},{text:"No snapshot yet. Waiting for the read-only control connection."}]
  const lines=["Overview",`Loaded file: ${sanitize(s.settings.config_path)}`,`Revision: ${sanitize(s.config_revision)}`]
  const choices = new Map<number, OverviewRow>()
  for (const v of s.selections) {
    const endpoint=s.endpoints.find(e=>e.id===v.endpoint)
    if (endpoint) lines.push(...endpointLines(`  path ${sanitize(endpoint.path_prefix)} | advertised minimum context ${endpoint.context_limit} / output ${endpoint.output_limit}`,width))
    for (const line of [`Endpoint ${sanitize(v.endpoint)}: current ${sanitize(v.current)} | default ${sanitize(v.default)}`,`  generation ${sanitize(v.generation)} | selected_at ${sanitize(v.selected_at)}`]) lines.push(...endpointLines(line,width))
    for (const id of new Set(endpoint?.upstreams.map(u=>u.provider) ?? [])) {
      const current = id === v.current
      const text = `  ${current ? "*" : " "} 账号 ${sanitize(id)}${current ? " (当前)" : ""}`
      choices.set(lines.length, {text,choice:{endpoint:v.endpoint,accountId:id},current})
      lines.push(text)
    }
    if (v.reset_from!==null) lines.push(...endpointLines(`保存的选择 ${sanitize(v.reset_from)} 已不在配置中，已回到 default ${sanitize(v.default)}`,width))
    for (const [id,n] of Object.entries(v.finishing_sessions)) lines.push(...endpointLines(`  ${sanitize(id)}: ${n} 个会话正在跑完当前这一轮 (finishing)`,width))
  }
  lines.push(`Ready: ${s.status.ready?"yes":"no"} | telemetry: ${s.status.telemetry_degraded?"degraded":"ok"} | inflight: ${s.status.inflight_requests}`)
  lines.push(`Data: ${s.data_state}${s.data_state==="unavailable"?" (durable records unavailable; routing unchanged)":""}`)
  lines.push(`Usage for ${s.usage_today_utc?.day??"N/A"} (coverage=retained_records, local records only):`)
  if (s.usage_today_utc) for (const p of s.usage_today_utc.providers) lines.push(...endpointLines(groupLine(p.provider,p),width))
  else lines.push("  Provider usage: N/A; unknown not zero")
  lines.push("Recent requests (content-free):")
  if (!s.recent_requests.length) lines.push("  none retained")
  for (const r of s.recent_requests) {
    lines.push(...endpointLines(`  ${shortHash(r.session_hash)} Endpoint ${sanitize(r.endpoint)} | provider ${sanitize(r.provider)} | turn ${sanitize(r.turn)} | decision ${sanitize(r.decision)}`,width))
    lines.push(...endpointLines(`    generation ${sanitize(r.selection_generation)} | ${sanitize(r.error_code??r.status)} | ttft ${r.ttft_ms===null?"N/A":r.ttft_ms+"ms"} dur ${r.duration_ms===null?"N/A":r.duration_ms+"ms"}`,width))
    lines.push(...endpointLines(`    request ${shortHash(r.request_id)} cached ${r.usage.cached_tokens??"?"} / prompt ${r.usage.prompt_tokens??"?"} / output ${r.usage.output_tokens??"?"}`,width))
  }
  return lines.map((text,i)=>choices.get(i) ?? {text})
}
export function projectOverview(input: OverviewInput): string[] {
  return overviewRows(input).map(row=>row.text)
}
export function Overview(props: {state:ConnectionState;width:number;height:number;offset:number;focused?:AccountChoice;onSelect?:(choice:AccountChoice)=>void;mouseEnabled?:boolean}) {
  const visible=()=>{
    const rows=overviewRows({state:props.state,width:props.width})
    const window=windowLines(rows.map(row=>row.text),props.height,props.offset)
    return rows.slice(window.offset,window.offset+window.visible.length)
  }
  return <>{visible().map(row=><text
    fg={row.current ? "green" : undefined}
    onMouseUp={event=>{if(props.mouseEnabled && event.button===0 && row.choice)props.onSelect?.(row.choice)}}
  >{clip(`${row.choice && props.focused?.endpoint===row.choice.endpoint && props.focused?.accountId===row.choice.accountId ? ">" : ""}${row.text}`,props.width)}</text>)}</>
}
