export type SettingsInvoke = (command: string, args?: Record<string, unknown>) => Promise<unknown>;
export type RouterSource = "bundled" | "custom";
export interface GuiSettings { router_source: RouterSource; router_path: string; config_path: string | null; state_dir: string | null; auto_start_core: boolean }
export function decodeSettings(value: unknown): GuiSettings {
  if (!value || typeof value !== "object" || Array.isArray(value)) throw "settings_invalid";
  const s = value as Record<string, unknown>;
  if (Object.keys(s).some(k => !["router_source", "router_path", "config_path", "state_dir", "auto_start_core"].includes(k)) ||
    (s.router_source !== undefined && s.router_source !== "bundled" && s.router_source !== "custom") ||
    typeof s.router_path !== "string" || !(s.config_path === null || typeof s.config_path === "string") ||
    !(s.state_dir === null || typeof s.state_dir === "string") || (s.auto_start_core !== undefined && typeof s.auto_start_core !== "boolean")) throw "settings_invalid";
  return { router_source: s.router_source === undefined ? (s.router_path ? "custom" : "bundled") : s.router_source as RouterSource, router_path: s.router_path, config_path: s.config_path, state_dir: s.state_dir, auto_start_core: s.auto_start_core === true };
}

// The lightweight preference is a separate local RPC. It is not part of the
// Route/Settings document, so its strict boolean reply is decoded on its own.
export function decodeLightweightMode(value: unknown): boolean {
  if (typeof value !== "boolean") throw "settings_invalid";
  return value;
}
export interface SettingsInspection {
  app_source?: string | null;
  router_source: RouterSource; effective_router_path: string | null; router_available: boolean;
  config_path: string; state_dir: string; control_addr: string | null; config_error: string | null;
  token: "ok" | "missing" | "invalid";
}

export interface SettingsView { settings: GuiSettings; authority_revision: string | null }
export function decodeSettingsView(value: unknown): SettingsView {
  if (!value || typeof value !== "object" || Array.isArray(value)) throw "settings_invalid";
  const envelope = value as Record<string, unknown>;
  if ("settings" in envelope || "authority_revision" in envelope) {
    if (Object.keys(envelope).some(k => k !== "settings" && k !== "authority_revision") ||
      (envelope.authority_revision !== null && envelope.authority_revision !== undefined && typeof envelope.authority_revision !== "string") ||
      (typeof envelope.authority_revision === "string" && !/^(0|[1-9][0-9]*)$/.test(envelope.authority_revision))) throw "settings_invalid";
    return { settings: decodeSettings(envelope.settings), authority_revision: typeof envelope.authority_revision === "string" ? envelope.authority_revision : null };
  }
  return { settings: decodeSettings(value), authority_revision: null };
}

// Additive inspection metadata from Runtime's captured GUI source, never from
// selected router paths. Old native producers omit it; they cannot prepare.
export function decodeAppSource(value: unknown): string | null {
  if (!value || typeof value !== 'object' || Array.isArray(value)) throw 'settings_invalid';
  const source = (value as Record<string, unknown>).app_source;
  if (source === null || source === undefined) return null;
  if (typeof source !== 'string' || !source.isWellFormed() || !source.startsWith('/') || !source.endsWith('.app') || /[\u0000-\u001f\u007f-\u009f]/.test(source) || source.split('/').some(p => p === '.' || p === '..') || new TextEncoder().encode(source).length > 4096) throw 'settings_invalid';
  return source;
}
