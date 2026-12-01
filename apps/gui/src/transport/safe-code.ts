export const nativeCodes = ["settings_invalid", "config_unreadable", "config_invalid", "token_missing", "token_invalid", "connect_failed", "timeout", "too_large", "redirect_refused", "io", "core_running", "core_not_owned", "core_force_early", "protocol", "unsupported", "runtime_unsupported", "source_invalid", "source_changed", "signature_invalid", "bundle_mismatch", "team_mismatch", "release_manifest_invalid", "app_contract_invalid", "code_digest_mismatch", "binary_digest_mismatch", "runtime_io", "runtime_version_exists", "candidate_invalid", "invalid_request", "request_id_conflict", "revision_conflict", "core_identity_unverified", "core_identity_mismatch", "transaction_busy", "core_stop_not_current", "core_stop_unverified", "core_force_already_requested", "manager_outdated", "open_rejected", "open_unavailable", "opencode_conflict", "opencode_unsupported", "opencode_target_missing", "opencode_recovery_required", "opencode_token_stale", "platform_migration_conflict", "platform_migration_locked", "platform_migration_inflight", "platform_migration_identity", "platform_migration_stop_timeout", "platform_migration_failed"] as const;
const codes = new Set<string>([...nativeCodes, "opencode_selection_required", "core_force_sent", "core_force_outcome_unknown", "core_stop_requested", "core_stop_timeout", "core_restart_aborted", "core_restart_timeout", "export_busy", "export_cancelled", "export_limit", "export_cursor_invalid", "export_target_exists", "export_target_changed", "export_unavailable"]);
// Codes whose only remedy is one user step get that step instead of the bare code.
const steps: Record<string, string> = {
  manager_outdated: "后台管理器还是旧版本，无法准备新版内置 Core。请先停止 Core 再重试，App 会换用新版后台管理器",
  platform_migration_conflict: "迁移前和迁移后的数据目录同时存在，未迁移、未合并。请先备份，确认保留哪一份后再处理",
  platform_migration_locked: "数据目录正被其他进程占用，未迁移。请先停止其他 Sluice 进程再重试",
  platform_migration_inflight: "仍有在途请求，未迁移。请等请求结束后重试",
  platform_migration_identity: "无法确认占用数据目录的进程身份，未迁移、未强杀。请先手动停止旧进程",
  platform_migration_stop_timeout: "旧进程未在时限内停止，未迁移。请先手动停止后重试",
  platform_migration_failed: "数据目录迁移失败，未完成。请保留原目录并重试，或查看日志",
  opencode_token_stale: "撤销会恢复迁移前已失效的 token 路径，未写入。请重新预览接入，把新旧条目更新到当前 Core",
};
export function describeCode(value: unknown): string {
  const code = safeCode(value);
  return steps[code] ?? code;
}
export function safeCode(value: unknown): string {
  if (typeof value === "string") return codes.has(value) ? value : "io";
  if (value && typeof value === "object" && typeof (value as { code?: unknown }).code === "string") {
    const code = (value as { code: string }).code;
    return codes.has(code) ? code : "io";
  }
  return "io";
}
