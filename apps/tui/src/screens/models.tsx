import type { ConnectionState } from "../state/store"
import { clip,sanitize,windowLines } from "../display"
export function projectModels(state:ConnectionState,_width:number):string[] {
  const lines=["Models (endpoint upstreams; read-only)"]
  if (!state.snapshot) return [...lines,"No snapshot; source unavailable"]
  if (state.stale || state.phase!=="connected") lines.push("Stale loaded configuration; not current data")
  for (const e of state.snapshot.endpoints) {
    lines.push(`Endpoint ${sanitize(e.id)} | path ${sanitize(e.path_prefix)} | default ${sanitize(e.default)}`)
    lines.push(`  advertised minimum context ${e.context_limit} / output ${e.output_limit}`)
    for (const u of e.upstreams) lines.push(`  provider ${sanitize(u.provider)} | upstream model ${sanitize(u.model)}`)
  }
  return lines
}
export function Models(props:{state:ConnectionState;width:number;height:number;offset:number}) {
  const visible=()=>windowLines(projectModels(props.state,props.width),props.height,props.offset).visible
  return <>{visible().map(line=><text>{clip(line,props.width)}</text>)}</>
}
