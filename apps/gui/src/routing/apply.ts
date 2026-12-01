// Publishing one route draft: configuration first, then the pin with the
// revision that publication returned (spec §7.3). A failed pin never undoes
// the configuration; the caller must say so explicitly.
import { HttpError } from "../control/api/client";
import { ConfigConflictError, type ConfigPut, type ConfigReceipt } from "../control/config-client";
import type { PinReceipt } from "../control/routing-decode";

export interface ApplyDeps {
  put(put: ConfigPut): Promise<ConfigReceipt>;
  pin(endpoint: string, provider: string, revision: string): Promise<PinReceipt>;
  unpin(endpoint: string): Promise<PinReceipt>;
}
// put null: configuration unchanged. pin undefined: leave the live pin alone.
export interface ApplyDraft { endpoint: string; baseRevision: string; put: ConfigPut | null; pin: string | null | undefined }
export type PinOutcome = "applied" | "unchanged" | { failed: string };
export interface ApplyResult { config: "applied" | "unchanged"; pin: PinOutcome; revision: string; receipt?: ConfigReceipt; pinReceipt?: PinReceipt }

export const PIN_FAILED = "配置已生效，置顶没有生效";
export function pinFailureReason(error: unknown): string {
  if (error instanceof ConfigConflictError) return "配置在置顶前又被别处改过，请看一眼最新配置后重新置顶";
  if (error instanceof HttpError && (error.status === 404 || error.status === 422)) return "这个提供商不存在，或不支持路由的当前模型";
  if (error instanceof HttpError && error.status === 409) return "置顶和当前状态冲突，请刷新后重试";
  return "置顶请求没有成功，请检查连接后明确重试（不会自动重试）";
}
export function pinFailureText(result: Pick<ApplyResult, "config" | "pin">): string {
  if (typeof result.pin !== "object") return "";
  return `${result.config === "applied" ? PIN_FAILED : "置顶没有生效"}：${result.pin.failed}`;
}
// PUT errors propagate unchanged so the caller keeps its conflict/rebase flow.
export async function applyRouteDraft(deps: ApplyDeps, draft: ApplyDraft): Promise<ApplyResult> {
  let revision = draft.baseRevision, receipt: ConfigReceipt | undefined;
  if (draft.put) { receipt = await deps.put(draft.put); revision = receipt.revision; }
  const config = draft.put ? "applied" as const : "unchanged" as const;
  if (draft.pin === undefined) return { config, pin: "unchanged", revision, ...(receipt ? { receipt } : {}) };
  try {
    const pinReceipt = draft.pin === null ? await deps.unpin(draft.endpoint) : await deps.pin(draft.endpoint, draft.pin, revision);
    return { config, pin: "applied", revision, pinReceipt, ...(receipt ? { receipt } : {}) };
  } catch (error) {
    if (error instanceof DOMException && error.name === "AbortError") throw error;
    return { config, pin: { failed: pinFailureReason(error) }, revision, ...(receipt ? { receipt } : {}) };
  }
}
