<script setup lang="ts">
import { computed, ref } from "vue";
import type { QuotaAuthState } from "../control/quota-auth-client";
import type { QuotaAuthBinding } from "../composables/useOpenDesignAuth";
// Only the public projection reaches this component: no key, secret, device ID
// or raw account/workspace identifier. The top-level labels describe the current
// binding; attempt labels describe the account awaiting confirmation.
const props = defineProps<{ state: QuotaAuthState | null; binding?: QuotaAuthBinding | null; loading: boolean; failure: string; disabled?: boolean }>();
const emit = defineEmits<{ start: []; open: []; confirm: []; cancel: []; remove: [] }>();
const confirmRemove = ref(false);
const status = computed(() => {
  if (!props.state) return props.failure ? "" : "尚未读取额度账户状态";
  return { none: "未绑定额度账户", pending: "等待批准", awaiting_binding: "已批准，等待确认绑定", bound: "额度账户已绑定", expired: "登录已过期，请重新登录", error: "登录失败，请重新登录" }[props.state.status];
});
// The confirmed binding is its own projection so a transient status failure
// still shows the account the Core keeps bound.
const confirmed = computed<QuotaAuthBinding | null>(() => props.binding ?? (props.state?.binding_revision ? { revision: props.state.binding_revision, account_label: props.state.account_label, workspace_label: props.state.workspace_label } : null));
const attempt = computed(() => props.state?.attempt ?? null);
const awaiting = computed(() => props.state?.status === "awaiting_binding");
const warnings = computed(() => (props.state?.warnings ?? []).map(code => code === "quota_accounts_directory_sync_failed" ? "绑定已保存，但目录同步失败；请检查私有 state 目录的可靠性" : code));
const startLabel = computed(() => confirmed.value ? "重新登录额度账户" : "登录 OpenDesign 查询额度");
function time(value: string | null) { return value ? new Date(value).toLocaleString() : "未知"; }
</script>
<template>
 <section class="od-auth" aria-label="OpenDesign 额度账户" :aria-busy="loading">
  <p role="status" aria-live="polite" data-od-status>{{ status }}</p>
  <p v-if="failure" class="warning" role="status">{{ failure }}</p>
  <p v-for="warning in warnings" :key="warning" class="supporting" role="status">{{ warning }}</p>
  <div v-if="confirmed" class="od-binding">
   <p>当前绑定：<b>{{ confirmed.account_label || '未知账户' }}</b><span v-if="confirmed.workspace_label"> · {{ confirmed.workspace_label }}</span></p>
   <button type="button" data-od-remove :disabled="loading" @click="confirmRemove = true">移除本地绑定</button>
   <div v-if="confirmRemove" class="od-guard">
    <p>仅移除本地绑定，服务端授权未撤销；不会删除或修改推理 Key，额度查询也会停止。</p>
    <button type="button" data-od-remove-confirm :disabled="loading" @click="confirmRemove = false; emit('remove')">确认移除</button>
    <button type="button" :disabled="loading" @click="confirmRemove = false">保留</button>
   </div>
  </div>
  <div v-if="attempt" class="od-attempt">
   <p v-if="awaiting">待确认账户 {{ attempt.account_label || '未知' }} · 工作区 {{ attempt.workspace_label || '未知' }}</p>
   <p v-else>待批准账户 {{ attempt.account_label || '未知' }} · 工作区 {{ attempt.workspace_label || '未知' }}</p>
   <p>设备授权码 <b>{{ attempt.user_code }}</b> · 服务端过期时间 {{ time(attempt.expires_at) }}</p>
   <p class="supporting">登录后返回授权页批准。批准前不会保存任何凭据；打开授权页只在你点击时发生。</p>
   <button type="button" data-od-open :disabled="loading" @click="emit('open')">打开授权页</button>
   <button type="button" data-od-cancel :disabled="loading" @click="emit('cancel')">取消登录</button>
   <template v-if="awaiting">
    <p class="supporting">控制 Key 的权限比只读额度更宽；推理 Key 的账户归属没有服务端反查接口，请自行确认它与该额度账户属于同一账户。</p>
    <button type="button" data-od-confirm :disabled="loading" @click="emit('confirm')">确认绑定额度账户</button>
   </template>
  </div>
  <p v-else-if="!confirmed" class="supporting">登录 OpenDesign 查询额度；额度账户使用独立的控制 Key，其权限比只读额度更宽；推理仍可使用原 Key，未登录不影响模型请求。</p>
  <details v-else class="od-account-help"><summary>额度账户说明</summary><p class="supporting">重新登录会先建立新的待确认账户；在确认提交之前，当前绑定和额度保持可用。推理 Key 不变。</p></details>
  <button v-if="!attempt" type="button" data-od-start :disabled="loading || disabled" @click="emit('start')">{{ startLabel }}</button>
 </section>
</template>
<style scoped>
.od-auth{border-top:1px solid var(--border);padding-top:16px;margin-top:16px;min-width:0;overflow-wrap:anywhere}
.od-auth p{font-size:12px;margin:6px 0}
.od-binding,.od-attempt,.od-guard{min-width:0}
.od-guard{border:1px solid var(--border-strong);border-radius:8px;padding:10px 12px;margin-top:8px}
.od-auth button{margin:4px 8px 4px 0}
.od-auth .warning{color:var(--warning)}
.od-auth{display:flex;flex-wrap:wrap;align-items:center;gap:8px 12px;border:0;padding:0;margin:12px 0 16px}
.od-auth>p,.od-binding,.od-attempt{flex-basis:100%}.od-auth p{margin:0;font-size:11px}.od-auth>p[data-od-status]{color:var(--muted-text)}
.od-binding{display:flex;flex-wrap:wrap;align-items:center;gap:8px}.od-binding>p{flex:1;min-width:0}.od-binding>button{border:0;background:transparent;color:var(--muted-text);padding:2px 0;font-size:11px;margin:0}.od-guard{flex-basis:100%;background:var(--subtle)}.od-guard p,.od-attempt p{margin:6px 0}.od-account-help{flex:1;font-size:11px;color:var(--muted-text)}.od-account-help summary{cursor:pointer}.od-account-help[open] p{margin-top:8px}.od-auth>button{margin:0;padding:4px 8px;font-size:11px}.od-auth .warning{color:var(--warning)}
</style>
