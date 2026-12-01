import type { ConnectionState } from "../state/store"
import { clip, sanitize, windowLines } from "../display"
export function projectProviders(state:ConnectionState,_width:number):string[] {
  const lines=["Providers (loaded TOML; read-only)"]
  if (!state.snapshot) return [...lines,"No snapshot; source unavailable"]
  if (state.stale || state.phase!=="connected") lines.push("Stale loaded configuration; not current data")
  for (const p of state.snapshot.providers) {
    lines.push(`${sanitize(p.id)}: ${sanitize(p.name)} | ${sanitize(p.api)}`)
    lines.push(`  credential source ${sanitize(p.credential_source)} (type only; not upstream verified)`)
    for (const m of p.models) lines.push(`  model ${sanitize(m.id)} | context ${m.context_limit} / output ${m.output_limit}`)
  }
  return lines
}
export function Providers(props:{state:ConnectionState;width:number;height:number;offset:number}) {
  const visible=()=>windowLines(projectProviders(props.state,props.width),props.height,props.offset).visible
  return <>{visible().map(line=><text>{clip(line,props.width)}</text>)}</>
}
