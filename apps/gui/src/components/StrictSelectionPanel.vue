<script setup lang="ts">
import { computed, onMounted, ref, shallowRef, watch } from "vue";
import StatusTag from "./StatusTag.vue";
import type { Snapshot } from "../control/api/schema";
import type { FetchLike } from "../control/api/client";
import { useStrictSelection } from "../composables/useStrictSelection";
const props = defineProps<{ snapshot: Snapshot | null; connected: boolean; disabled: boolean; fetch: FetchLike; invoke?: (command: string, args?: Record<string, unknown>) => Promise<unknown> }>();
const strict = useStrictSelection(props.fetch, props.invoke);
const instance = ref(""), location = ref(""), endpoint = ref(""), provider = ref("");
const scope = computed(() => strict.scopes.value.find((value) => value.id === selected.value) ?? strict.scopes.value[0] ?? null);
const selected = shallowRef<string | null>(null);
const endpoints = computed(() => props.snapshot?.endpoints.filter((entry) => entry.models.includes(entry.model)) ?? []);
const providers = computed(() => {
  const current = endpoints.value.find((entry) => entry.id === endpoint.value);
  return current ? current.upstreams.filter((upstream) => upstream.model === current.model).map((upstream) => upstream.provider) : [];
});
const active = computed(() => strict.scopes.value.flatMap((entry) => entry.bindings.filter((binding) => binding.state === "active").map((binding) => ({ scope: entry, binding }))));
const pendingLabel = computed(() => {
  const value = scope.value?.selection;
  return value ? `${value.provider} / ${value.endpoint}` : "尚未选择下一轮账号";
});
const activeLabel = computed(() => active.value.length === 0 ? "本轮还没有冻结绑定" : active.value.map(({ binding }) => `${binding.provider} / ${binding.endpoint}`).join("、"));
const subscription = computed(() => scope.value?.catalog.find((entry) => entry.kind === "subscription") ?? null);
watch(() => props.connected, (connected) => { if (connected) void strict.refresh(); }, { immediate: true });
watch(endpoints, (values) => { if (!endpoint.value && values.length) endpoint.value = values[0].id; }, { immediate: true });
watch(providers, (values) => { if (!provider.value && values.length) provider.value = values[0]; }, { immediate: true });
onMounted(() => { if (props.connected) void strict.refresh(); });
async function pair() { await strict.pairScope(instance.value, location.value); }
async function writeSelection() {
  const target = scope.value;
  if (!target || !endpoint.value || !provider.value) return;
  await strict.select(target, endpoint.value, provider.value);
}
async function revoke() { if (scope.value) await strict.revoke(scope.value); }
function chooseScope(id: string) { selected.value = id; }
</script>

<template>
 <article class="card strict-panel" data-strict-panel>
  <div class="section-heading"><div><h2>严格 API 按轮切换（试验）</h2><p>只影响显式接入的 Router provider/model；订阅账号不会在这里热切。</p></div><StatusTag :class="{ good: strict.scopes.value.length > 0 }">{{ strict.scopes.value.length ? '已配对' : '未配对' }}</StatusTag></div>
  <p class="supporting">配对由受信原生边界发起。能力文件只写到本机私有目录，不进入网页、URL 或日志。插件需要手动加入 OpenCode 配置；本页不会修改 OpenCode 配置。</p>
  <p class="supporting">旧能力文件缺少已验证的数据地址时，请先停用受管模型。在此选择并撤销旧配对（若仍显示），重新配对后，将 OpenCode 插件的 <code>capability_file</code> 改为新路径。请勿手动填写数据地址；严格模式恢复前不要使用受管模型。</p>
  <form v-if="!strict.scopes.value.length" class="strict-pair" @submit.prevent="pair">
   <label>OpenCode 实例<input v-model="instance" data-strict-instance placeholder="例如 opencode-local" :disabled="disabled || strict.busy.value" /></label>
   <label>Location<input v-model="location" data-strict-location placeholder="/workspace/project" :disabled="disabled || strict.busy.value" /></label>
   <button class="primary-action" data-strict-pair :disabled="disabled || strict.busy.value || !connected" type="submit">配对实例</button>
  </form>
  <p v-else class="supporting">能力文件：<code data-strict-path>{{ strict.pairing.value?.path ?? '已配对；路径仅在本次配对的返回中显示' }}</code></p>
  <div v-if="strict.scopes.value.length" class="strict-active">
   <label v-if="strict.scopes.value.length > 1">配对 scope<select data-strict-scope :value="scope?.id" @change="chooseScope(($event.target as HTMLSelectElement).value)"><option v-for="entry in strict.scopes.value" :key="entry.id" :value="entry.id">{{ entry.instance_id }} — {{ entry.location }}</option></select></label>
   <p><strong>下一轮选择（待生效）</strong>：<span data-strict-pending>{{ pendingLabel }}</span><span class="supporting"> 只影响下一次新的 OpenCode 轮次。</span></p>
   <p><strong>本轮已冻结</strong>：<span data-strict-active>{{ activeLabel }}</span></p>
   <div class="strict-form">
    <label>路由<select v-model="endpoint" data-strict-endpoint :disabled="disabled || strict.busy.value"><option value="" disabled>选择路由</option><option v-for="entry in endpoints" :key="entry.id" :value="entry.id">{{ entry.id }}</option></select></label>
    <label>API 账号<select v-model="provider" data-strict-provider :disabled="disabled || strict.busy.value || !endpoint"><option value="" disabled>选择账号</option><option v-for="entry in providers" :key="entry" :value="entry">{{ entry }}</option></select></label>
    <button data-strict-select :disabled="disabled || strict.busy.value || !scope || !endpoint || !provider" @click="writeSelection">设为下一轮</button>
   </div>
   <p class="supporting">设置只写“下一轮”。如果本轮已有冻结绑定，本次更改不会把进行中的工具续轮切到新账号。</p>
   <div class="action-row"><button data-strict-revoke :disabled="disabled || strict.busy.value" @click="revoke">撤销配对</button><button data-strict-refresh :disabled="disabled || strict.busy.value" @click="strict.refresh()">刷新状态</button></div>
  </div>
  <p class="warning" data-strict-subscription>订阅账号热切：不支持。OpenCode runtime 在 context 前已固定连接，等待公开 runtime 逐轮绑定；相关选项保持禁用。</p>
  <p v-if="subscription" class="supporting">{{ subscription.label }} — {{ subscription.reason }}</p>
  <p v-if="strict.error.value" role="status" class="inline-notice" data-strict-error>{{ strict.error.value }}</p>
  <p v-if="scope" class="supporting">选择 revision {{ scope.selection_revision }}；活动绑定 {{ active.length }}；回收由 Core 重启/撤销/过期边界负责。</p>
 </article>
</template>

<style scoped>
.strict-panel { display: grid; gap: 10px; }
.strict-pair, .strict-form { display: flex; flex-wrap: wrap; gap: 8px 14px; align-items: end; }
.strict-pair label, .strict-form label { display: grid; gap: 4px; }
.strict-form select, .strict-pair input { min-width: 180px; }
.strict-active { display: grid; gap: 8px; }
.strict-active strong { margin-inline-end: 6px; }
</style>
