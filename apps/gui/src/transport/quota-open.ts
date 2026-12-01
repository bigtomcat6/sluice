// The single native entrypoint that opens the official OpenDesign activation
// page. It is injected into the provider page from App and called only from a
// user click; native re-validates the URL independently and never receives an
// arbitrary one from polling state.
import { invoke } from "@tauri-apps/api/core";
export type OpenActivation = (url: string) => Promise<void>;
export const nativeOpenActivation: OpenActivation = async url => { await invoke("quota_auth_open", { url }); };
