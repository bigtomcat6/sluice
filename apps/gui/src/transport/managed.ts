// Native managed boundary. Every Core read/write in this feature goes through
// the fixed Tauri command allowlist below; the WebView never fetches a loopback
// Core URL and never receives the control token, scope capability or pairing
// secret. Missing commands fail closed with native_unavailable.

import { invoke as tauriInvoke } from "@tauri-apps/api/core";
import {
  decodeManagedCatalogList,
  decodeManagedNativePreview,
  decodeManagedNativeStatus,
  decodeManagedNativeWrite,
  decodeManagedPairReceipt,
  decodeManagedRevoke,
  decodeManagedScope,
  decodeManagedScopeList,
  decodeManagedSelectionRequest,
  isManagedScopeID,
  ManagedDecodeError,
  type ManagedCatalog,
  type ManagedNativePreview,
  type ManagedNativeStatus,
  type ManagedNativeWrite,
  type ManagedPairReceipt,
  type ManagedScopeProjection,
  type ManagedSelectionRequest,
} from "../control/api/managed";

export const MANAGED_NATIVE_COMMANDS = {
  status: "managed_status",
  scopesList: "managed_scopes_list",
  scopePair: "managed_scope_pair",
  scopeGet: "managed_scope_get",
  scopeSelect: "managed_scope_select",
  scopeRevoke: "managed_scope_revoke",
  preview: "managed_preview",
  enable: "managed_enable",
  undoPreview: "managed_undo_preview",
  undo: "managed_undo",
  accountsList: "managed_accounts_list",
  accountsIdentify: "managed_accounts_identify",
} as const;

export type ManagedInvoke = (command: string, args?: Record<string, unknown>) => Promise<unknown>;

export interface ManagedPairInput {
  instance_id: string;
  location: string;
  /// Compatibility-only: Native owns the authoritative initial pairing epoch
  /// and ignores a caller-supplied value. Never forwarded.
  epoch?: string;
}

export interface ManagedPreviewInput {
  scope_id: string;
  generation: string;
}

export interface ManagedEnableInput extends ManagedPreviewInput {
  plan_id: string;
}

export interface ManagedUndoPreviewInput extends ManagedPreviewInput {
  undo_id: string;
}

export interface ManagedIdentifyInput {
  scope_id: string;
  connection_refs: string[];
  confirmed: true;
}

export interface ManagedNativeService {
  status(scopeId: string | null): Promise<ManagedNativeStatus>;
  listScopes(): Promise<ManagedScopeProjection[]>;
  getScope(scopeId: string): Promise<ManagedScopeProjection>;
  pair(input: ManagedPairInput): Promise<ManagedPairReceipt>;
  select(scopeId: string, request: ManagedSelectionRequest): Promise<ManagedScopeProjection>;
  revoke(scopeId: string): Promise<boolean>;
  preview(input: ManagedPreviewInput): Promise<ManagedNativePreview>;
  enable(input: ManagedEnableInput): Promise<ManagedNativeWrite>;
  undoPreview(input: ManagedUndoPreviewInput): Promise<ManagedNativePreview>;
  undo(input: ManagedEnableInput): Promise<ManagedNativeWrite>;
  listAccounts(scopeId: string): Promise<ManagedCatalog[]>;
  identifyAccounts(input: ManagedIdentifyInput): Promise<ManagedCatalog[]>;
}

export class ManagedNativeError extends Error {
  readonly code: string;

  constructor(code: string) {
    super(code);
    this.name = "ManagedNativeError";
    this.code = code;
  }
}

function scopeID(value: string): string {
  if (!isManagedScopeID(value)) throw new ManagedNativeError("invalid_request");
  return value;
}

function generation(value: string): string {
  if (!value || value.length > 128) throw new ManagedNativeError("invalid_request");
  return value;
}

function planID(value: string): string {
  if (!/^[1-9][0-9]{0,18}$/.test(value)) throw new ManagedNativeError("invalid_request");
  return value;
}

function undoID(value: string): string {
  if (!/^[A-Za-z0-9._~-]{1,128}$/.test(value)) throw new ManagedNativeError("invalid_request");
  return value;
}

function nativeCode(error: unknown): string {
  if (typeof error === "string") {
    const value = error.trim();
    if (/^[a-z0-9_]{1,64}$/.test(value)) return value;
    if (/not found|unknown command|not allowed|not registered|not available/i.test(value)) return "native_unavailable";
    return "native_error";
  }
  if (error && typeof error === "object" && !Array.isArray(error)) {
    const code = (error as { code?: unknown }).code;
    if (typeof code === "string" && /^[a-z0-9_]{1,64}$/.test(code)) return code;
  }
  return "native_error";
}

async function call<T>(invoke: ManagedInvoke, command: string, args: Record<string, unknown> | undefined, decode: (raw: unknown) => T): Promise<T> {
  try {
    return decode(await invoke(command, args));
  } catch (error) {
    if (error instanceof ManagedNativeError) throw error;
    if (error instanceof ManagedDecodeError) throw new ManagedNativeError("protocol");
    throw new ManagedNativeError(nativeCode(error));
  }
}

// `#[tauri::command]` defaults to camelCase argument names (tauri-macros
// `ArgumentCase::Camel`), so only the top-level IPC keys are `scopeId` and
// `request`. Nested request DTOs keep their Rust snake_case fields.
export function createNativeManagedService(invoke: ManagedInvoke = tauriInvoke): ManagedNativeService {
  return {
    async status(scopeId) {
      return call(invoke, MANAGED_NATIVE_COMMANDS.status, { scopeId: scopeId === null ? null : scopeID(scopeId) }, decodeManagedNativeStatus);
    },
    async listScopes() {
      return call(invoke, MANAGED_NATIVE_COMMANDS.scopesList, undefined, decodeManagedScopeList).then((value) => value.scopes);
    },
    async getScope(scopeId) {
      return call(invoke, MANAGED_NATIVE_COMMANDS.scopeGet, { scopeId: scopeID(scopeId) }, decodeManagedScope);
    },
    async pair(input) {
      if (!input.instance_id || input.instance_id.length > 256 || !input.location || input.location.length > 4096) {
        throw new ManagedNativeError("invalid_request");
      }
      // Pairing must not depend on the plugin being loaded: Native generates
      // the authoritative scope epoch. Omit the compatibility field entirely
      // rather than sending null to Core.
      return call(invoke, MANAGED_NATIVE_COMMANDS.scopePair, {
        request: { instance_id: input.instance_id, location: input.location },
      }, decodeManagedPairReceipt);
    },
    async select(scopeId, request) {
      const decoded = decodeManagedSelectionRequest(request);
      return call(invoke, MANAGED_NATIVE_COMMANDS.scopeSelect, {
        scopeId: scopeID(scopeId),
        request: decoded,
      }, decodeManagedScope);
    },
    async revoke(scopeId) {
      return call(invoke, MANAGED_NATIVE_COMMANDS.scopeRevoke, { scopeId: scopeID(scopeId) }, decodeManagedRevoke).then((value) => value.revoked);
    },
    async preview(input) {
      return call(invoke, MANAGED_NATIVE_COMMANDS.preview, {
        request: { scope_id: scopeID(input.scope_id), generation: generation(input.generation) },
      }, decodeManagedNativePreview);
    },
    async enable(input) {
      return call(invoke, MANAGED_NATIVE_COMMANDS.enable, {
        request: { scope_id: scopeID(input.scope_id), generation: generation(input.generation), plan_id: planID(input.plan_id) },
      }, decodeManagedNativeWrite);
    },
    async undoPreview(input) {
      return call(invoke, MANAGED_NATIVE_COMMANDS.undoPreview, {
        request: { scope_id: scopeID(input.scope_id), generation: generation(input.generation), undo_id: undoID(input.undo_id) },
      }, decodeManagedNativePreview);
    },
    async undo(input) {
      return call(invoke, MANAGED_NATIVE_COMMANDS.undo, {
        request: { scope_id: scopeID(input.scope_id), generation: generation(input.generation), plan_id: planID(input.plan_id) },
      }, decodeManagedNativeWrite);
    },
    async listAccounts(scopeId) {
      return call(invoke, MANAGED_NATIVE_COMMANDS.accountsList, { scopeId: scopeID(scopeId) }, decodeManagedCatalogList).then((value) => value.catalog);
    },
    async identifyAccounts(input) {
      if (input.confirmed !== true || input.connection_refs.length === 0 || input.connection_refs.length > 64 ||
        input.connection_refs.some((ref) => !/^[A-Za-z0-9._~-]{1,256}$/.test(ref)) ||
        new Set(input.connection_refs).size !== input.connection_refs.length) {
        throw new ManagedNativeError("invalid_request");
      }
      return call(invoke, MANAGED_NATIVE_COMMANDS.accountsIdentify, {
        request: { scope_id: scopeID(input.scope_id), connection_refs: [...input.connection_refs], confirmed: true },
      }, decodeManagedCatalogList).then((value) => value.catalog);
    },
  };
}
