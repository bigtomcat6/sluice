import type { ConnectionState } from "../state/store"
import { clip,sanitize,windowLines } from "../display"
export function projectSettings(state:ConnectionState,_width:number):string[] {
  const s=state.snapshot
  if (!s) return ["Settings (read-only)","No snapshot yet."]
  return ["Settings (read-only)",`Config: ${sanitize(s.settings.config_path)}`,`Control: ${sanitize(s.settings.control_addr)} | Data: ${sanitize(s.settings.data_addr)}`,`Revision: ${sanitize(s.config_revision)}`,"Source: loaded TOML (restart to reload; no watcher)",...s.providers.map(p=>`Provider ${sanitize(p.id)}: credential source ${sanitize(p.credential_source)} (type only)`),"Change: edit config then restart"]
}
export function Settings(props:{state:ConnectionState;width:number;height:number;offset:number}) {
  const visible=()=>windowLines(projectSettings(props.state,props.width),props.height,props.offset).visible
  return <>{visible().map(line=><text>{clip(line,props.width)}</text>)}</>
}
