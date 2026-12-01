import { computed, type Ref } from "vue";
import { useQuota, type QuotaIdentity } from "./useQuota";
import { officialOpenDesignBase, useOpenDesignAuth } from "./useOpenDesignAuth";
import type { FetchLike } from "../control/api/client";
import { officialAmdRadeonBase, officialParts } from "../control/config-client";

export interface ProviderQuotaIdentity extends QuotaIdentity { baseURL?: string }

// One owner supplies both the list summary and its floating detail. Opening the
// detail changes only interaction ownership, never creates another quota poller.
export function useProviderQuota(source: Ref<ProviderQuotaIdentity>, fetch: FetchLike, open: (url: string) => Promise<void>, interactive?: Ref<boolean>) {
  const openDesign = computed(() => officialOpenDesignBase(source.value.baseURL ?? "") !== null);
  // The auth composable is inert unless this provider is officially OpenDesign,
  // so the two legacy vendors issue no quota-auth request at all.
  const auth = useOpenDesignAuth(computed(() => ({ provider: source.value.provider, revision: source.value.revision, epoch: source.value.epoch, connected: source.value.connected && openDesign.value })), fetch, open, interactive);
  // A confirmed binding stays visible and usable while a new device login is
  // pending, after a transient read failure, and across a re-login attempt; only
  // an authoritative Core answer, removal or an identity change replaces it. A
  // pending attempt never surfaces as the bound account.
  const boundRevision = computed(() => auth.binding.value?.revision);
  const identity = computed(() => ({ provider: source.value.provider, revision: source.value.revision, epoch: source.value.epoch, connected: source.value.connected && (!openDesign.value || !!boundRevision.value), ...(boundRevision.value ? { bindingRevision: boundRevision.value } : {}) }));
  const { report, loading: quotaLoading, warning, failure, queued, refresh } = useQuota(identity, fetch);
  const loading = computed(() => openDesign.value ? auth.loading.value || quotaLoading.value : quotaLoading.value);
  const status = computed(() => {
   if (!source.value.connected) return "Core 未连接";
   if (openDesign.value) {
    if (!boundRevision.value) {
     if (auth.failure.value) return auth.failure.value;
     if (auth.state.value?.error_code === "config_changed") return "额度账户凭据已变化，需要重新登录";
     if (auth.state.value?.error_code === "auth_required") return "额度账户需要重新登录";
     return auth.state.value?.status === "awaiting_binding" ? "已批准，等待确认绑定，暂不查询额度" : "未绑定额度账户，未查询额度";
    }
    if (report.value?.status === "auth_required") return "额度账户需要重新登录";
    // A queued answer is Core's serialization wait, not an account state. With a
    // confirmed binding it owns the status line even after a transient re-login
    // failure, which the separate login panel still reports.
    if (queued.value) return "排队查询中";
    if (auth.failure.value) return auth.failure.value;
   }
   // A queued answer is Core's serialization wait, not an account state. It owns
   // the status line while any same-identity data stays visible.
   if (queued.value) return "排队查询中";
   if (quotaLoading.value && !report.value) return "正在查询额度…";
   return failure.value || (report.value ? { ready: "额度已更新", partial: "部分额度暂不可用", stale: "显示上次额度，数据已过时", unsupported: "此提供商不支持额度查询", auth_required: "凭据无效或无权查询额度", no_subscription: "没有有效订阅", unavailable: "额度暂不可用" }[report.value.status] : "尚未查询");
  });
  const visible = computed(() => report.value && !["unsupported", "auth_required", "unavailable"].includes(report.value.status) ? report.value : null);
  const openDesignVisible = computed(() => openDesign.value && boundRevision.value ? visible.value : null);

 return { auth, openDesign, boundRevision, report, loading, warning, status, refresh, visible, openDesignVisible, queued };
}
export type ProviderQuotaModel = ReturnType<typeof useProviderQuota>;

// This only limits passive list reads. Core remains authoritative when a
// detail is explicitly opened, including endpoints unknown to this GUI. The
// AMD settings-field activity check lives in config-client because it also
// gates validation and the PUT of the dormant saved cap.
export function hasListQuota(base: string): boolean {
 if (officialOpenDesignBase(base)) return true;
 const parts = officialParts(base);
 if (!parts) return false;
 const { host, path } = parts;
 return host === "opencode.ai" && path === "/zen/go/v1"
   || host === "api.commandcode.ai" && path === "/provider/v1"
   || host === "api.cline.bot" && path === "/api/v1"
   || host === "zro.moonmath.ai" && path === "/v1"
   || host === "api.mistral.ai" && path === "/v1"
   || officialAmdRadeonBase(base) !== null;
}
