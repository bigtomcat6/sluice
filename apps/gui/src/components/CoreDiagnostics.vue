<script setup lang="ts">
import { onMounted, onUnmounted, shallowRef } from 'vue';
import { localClock, sanitize } from '../control/display';
import { safeCode } from '../transport/safe-code';
import type { SettingsInspection } from '../transport/settings';
import type { Snapshot } from '../control/api/schema';
import type { useCore } from '../composables/useCore';
import type { ManagedCoreController } from '../composables/useManagedCore';
const props=defineProps<{snapshot:Snapshot|null;connected:boolean;phase:string;buildLabel:string;hint:string;core:ReturnType<typeof useCore>;managed?:ManagedCoreController;blocked:boolean;saving:boolean;locked:boolean;migrationNeeded:boolean;reconnectBlocked?:boolean;inspect?:()=>Promise<unknown>}>();
defineEmits<{reconnect:[];disconnect:[];migration:[];logs:[]}>();
const inspection=shallowRef<SettingsInspection|null>(null);
let alive=true;
onUnmounted(()=>{alive=false;});
onMounted(async()=>{try{const value=await props.inspect?.();if(alive&&typeof (value as SettingsInspection|undefined)?.config_path==='string')inspection.value=value as SettingsInspection;}catch{/* The rest of the card still works without path details. */}});
</script>
<template>
 <section data-core-diagnostics aria-label="Core 连接与诊断" class="core-section">
  <h3>连接与诊断</h3><div data-connection-summary><strong role="status">{{ phase }}</strong> · Core {{ snapshot ? sanitize(snapshot.core_build.version) : '—' }} · {{ buildLabel }} · 快照 {{ snapshot ? localClock(snapshot.generated_at) : '—' }}</div>
  <p v-if="snapshot&&!connected" class="supporting">上次快照，信息可能已过时；不能证明 Core 仍在运行。</p>
  <p v-if="snapshot?.core?.test" class="warning" role="status">测试 Core</p>
  <div class="action-row"><button data-reconnect :disabled="saving||reconnectBlocked||core.state.value?.kind==='stopping'||!!core.state.value?.quit_requested" @click="$emit('reconnect')">重新连接</button><button data-disconnect :disabled="saving" @click="$emit('disconnect')">断开</button><button v-if="migrationNeeded" :disabled="blocked" @click="$emit('migration')">迁移配置</button><button v-if="core.canForce.value" data-force :disabled="core.busy.value||locked" @click="core.openForce">强制结束</button><button data-view-core-logs :disabled="saving" @click="$emit('logs')">查看日志</button></div>
  <p v-if="managed?.status.value?.manual_stop&&!core.canForce.value" class="warning" role="status">强制结束不可用：{{ managed.status.value.manual_stop.force.kind==='blocked' ? managed.status.value.manual_stop.force.code : '管理观测已过期、操作待确认或结果未知，请等待新的管理观测' }}</p>
  <p v-else-if="managed&&!managed.snapshot.value?.connected" class="warning">管理器未连接；缓存状态不授予操作权限。</p>
  <p v-if="core.showStart.value&&!core.routerReady.value">Core 不可用，请在设置页的高级分区检查 Core 来源或自定义路径</p>
  <p v-if="hint" class="warning">{{ hint }}</p>
  <details v-if="inspection" class="advanced" data-core-paths><summary>路径与令牌状态</summary><dl><dt>Core 状态</dt><dd>{{ inspection.router_available ? "可用" : "不可用" }}</dd><dt>当前 Core 路径</dt><dd>{{ sanitize(inspection.effective_router_path ?? "不可用") }}</dd><dt>config 路径</dt><dd>{{ sanitize(inspection.config_path) }}</dd><dt>state 目录</dt><dd>{{ sanitize(inspection.state_dir) }}</dd><dt>控制地址</dt><dd>{{ sanitize(inspection.control_addr ?? '不可用') }}</dd><dt>令牌状态</dt><dd>{{ { ok: '正常', missing: '缺失', invalid: '无效' }[inspection.token] ?? '无效' }}</dd><template v-if="inspection.config_error"><dt>配置问题</dt><dd>{{ safeCode(inspection.config_error) }}</dd></template></dl><p class="supporting">从 Finder 启动 App 不会加载终端环境变量；env 凭据请从终端启动 Core，或改用 file 或 opencode 引用。</p></details>
  <template v-if="snapshot"><p v-if="snapshot.status.telemetry_degraded" class="warning">遥测降级</p><p v-if="!snapshot.status.ready" class="warning">不接受新请求</p><p v-if="snapshot.data_state!=='ready'" class="warning">本地记录不可用：{{ sanitize(snapshot.data_state) }}</p></template>
 </section>
</template>
