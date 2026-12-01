import { invoke } from "@tauri-apps/api/core";
import { probeRuntimeFeatures } from "./runtime-features";

export async function runRuntimeProbe() {
  // Only fixed feature results cross IPC; no credentials, paths or arbitrary log text.
  await invoke("g0_probe_report", { report: probeRuntimeFeatures() });
}
