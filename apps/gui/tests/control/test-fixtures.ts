import type { Snapshot, RoutingRequest, RoutingSession } from "../../src/control/api/schema"
import { CORE_BUILD } from "../../src/control/build-info"
export const FIXTURE_EPOCH = "00000000-0000-4000-8000-000000000000"
export function hotSnapshotFixture(): Snapshot {
  return {
    api_version:3,core_build:{...CORE_BUILD},server_epoch:FIXTURE_EPOCH,sequence:"1",generated_at:"2026-10-07T08:00:00Z",config_revision:"a".repeat(64),data_state:"ready",
    status:{ready:true,telemetry_degraded:false,inflight_requests:0},settings:{config_path:"/example/config.toml",data_addr:"127.0.0.1:8787",control_addr:"127.0.0.1:8788"},
    providers:[{id:"a",name:"A",api:"openai-compatible",credential_source:"env",credential_state:"not_checked",preset:null,base_url:"https://example.invalid/v1",cache_ttl_seconds:300,models:[{id:"deepseek",upstream:"deepseek",context_limit:8192,output_limit:4096}]}],
    endpoints:[{id:"deepseek",default:"a",models:["deepseek"],model:"deepseek",upstreams:[{provider:"a",model:"deepseek"}],context_limit:8192,output_limit:4096}],
    selections:[{endpoint:"deepseek",current:"a",generation:"1",selected_at:"2026-10-07T08:00:00Z",default:"a",reset_from:null,finishing_sessions:{}}],
    sessions:[],recent_requests:[],route_stats:[],route_stats_window_seconds:900,counts:{sessions_total:0,requests_retained_total:0},usage_today_utc:{day:"2026-10-07",coverage:"retained_records",providers:[]},truncated:{sessions:false,requests:false,route_stats:false},
  }
}
export function snapshot(epoch = FIXTURE_EPOCH, sequence = "1", overrides: Partial<Snapshot> = {}): Snapshot { return {...hotSnapshotFixture(),server_epoch:epoch,sequence,...overrides} }
export function configuredSnapshot(epoch = FIXTURE_EPOCH, sequence = "1"): Snapshot { return snapshot(epoch,sequence) }
export function sessionFixture(i = 1): RoutingSession { return {model:"deepseek",session_hash:i.toString(16).padStart(64,"0"),endpoint:"deepseek",provider:"a",created_at:"2026-10-07T08:00:00Z",last_activity_at:"2026-10-07T08:00:01Z",inflight_requests:0} }
export function requestFixture(i = 1): RoutingRequest { return {model:"deepseek",request_id:i.toString(16).padStart(32,"0"),session_hash:sessionFixture(i).session_hash,endpoint:"deepseek",provider:"a",upstream_model:"deepseek",turn:"new_turn",decision:"new_session",selection_generation:"1",started_at:"2026-10-07T08:00:00Z",dispatch_at:"2026-10-07T08:00:00Z",finished_at:"2026-10-07T08:00:01Z",first_byte_at:"2026-10-07T08:00:00Z",duration_ms:1000,ttft_ms:10,upstream_status:200,status:"completed",commit_state:"yes",error_code:null,usage:{prompt_tokens:40,cached_tokens:20,output_tokens:4,state:"complete"}} }
