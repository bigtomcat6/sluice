<script setup lang="ts">
import ConnectionEvidence from "../components/ConnectionEvidence.vue";
import { computed } from "vue";
import StatusTag from "../components/StatusTag.vue";
import SegmentedControl from "../components/SegmentedControl.vue";
import type { Snapshot } from "../control/api/schema";
import type { useServices } from "../composables/useServices";
import type { FetchLike } from "../control/api/client";
import StrictSelectionPanel from "../components/StrictSelectionPanel.vue";
import ManagedSelectionPanel from "../components/ManagedSelectionPanel.vue";
import type { ManagedNativeService } from "../transport/managed";
import { displayPath, sanitize } from "../control/display";
const props = defineProps<{ snapshot: Snapshot | null; connected: boolean; disabled: boolean; services: ReturnType<typeof useServices>; fetch?: FetchLike; strictInvoke?: (command: string, args?: Record<string, unknown>) => Promise<unknown>; managedNative?: ManagedNativeService }>();
const emit = defineEmits<{ integrate: []; routes: []; configure: [] }>();
const ready = computed(() => props.connected && props.services.check.value?.state === "good");
const address = computed(() => props.connected && props.snapshot ? `http://${props.snapshot.settings.data_addr}/v1` : null);
</script>
<template>
 <section class="applications-page">
  <div class="page-heading"><div><h1>应用连接</h1><p>连接 OpenCode，以后在流水线里切换模型。</p></div><StatusTag>本机应用</StatusTag></div>
  <article class="card application-card"><div class="section-heading"><div><h2>OpenCode</h2><p>使用 Sluice 中的路由</p></div><StatusTag :class="{ good: ready }">{{ ready ? '配置已接入' : '等待检查或接入' }}</StatusTag></div>
   <ol class="connection-steps" aria-label="接入步骤"><li class="current">01 检查应用</li><li :class="{ current: !!services.preview.value }">02 确认配置</li><li :class="{ current: ready }">03 开始使用</li></ol>
   <div class="version-field"><span>OpenCode 版本</span><SegmentedControl :model-value="services.version.value" label="OpenCode 版本" :options="[{ value: '1', label: 'v1' }, { value: '2', label: 'v2' }]" :disabled="disabled || services.busy.value" @update:model-value="services.version.value = $event === '2' ? '2' : '1'" /></div>
   <div class="opencode-target">
    <p>目标配置文件：<code data-opencode-target-path>{{ displayPath(services.targetPath.value) }}</code></p>
    <div class="action-row"><button data-opencode-target-choose :disabled="disabled || services.targetSelectBlocked.value" @click="services.chooseTarget()">选择已有配置…</button><button data-opencode-target-new :disabled="disabled || services.targetSelectBlocked.value" @click="services.chooseTarget(false, 'choose')">新建配置文件位置…</button><button v-if="!services.target.value?.chosen || !services.target.value.is_default" data-opencode-target-default :disabled="disabled || services.targetSelectBlocked.value" @click="services.chooseTarget(true)">使用默认文件</button></div>
    <p v-if="services.target.value && !services.target.value.is_default" class="supporting">项目配置可保存为项目目录的 opencode.json。其他文件名是否生效取决于 OpenCode 的加载方式；写入不代表已经加载。</p>
    <p class="supporting">支持 JSON 与 JSONC（扩展名不区分大小写）。新建位置只选择路径，不立即创建文件；选中已有文件会先读取并检查。</p>
   </div>
   <p role="status">{{ sanitize(services.check.value?.reason ?? '正在检查 OpenCode 配置…') }}</p><ul class="plain-list"><li v-for="detail in services.check.value?.details ?? []" :key="detail">{{ sanitize(detail) }}</li></ul>
   <p v-if="services.check.value?.shadow" class="warning">opencode.jsonc 里还有一份配置，会覆盖 opencode.json。</p>
   <ConnectionEvidence :evidence="services.evidence.value" :error="services.activityError.value" :started-at="services.activity.value?.started_at??null"/>
   <dl><dt>本机地址</dt><dd>{{ address || '连接本机服务后显示' }}</dd><dt>可用路由</dt><dd>{{ connected ? snapshot?.endpoints.map(e => sanitize(e.id)).join('、') || '暂无路由' : '等待连接' }}</dd></dl>
   <div class="action-row"><button class="primary-action" data-app-prepare :disabled="disabled || !connected || services.busy.value" @click="services.prepare">预览接入配置</button><button :disabled="services.busy.value || disabled" @click="services.inspect(true)">重新检查</button><button data-app-configure :disabled="disabled" @click="emit('configure')">编辑模型与路由</button><button :disabled="disabled" @click="emit('routes')">查看流水线</button></div>
   <p v-if="services.message.value" role="status" class="inline-notice">{{ services.message.value }}</p>
   <p class="supporting">预览后再确认写入。会更新当前 {{ services.providerPath.value }} 声明；升级时保留旧 provider 并同时更新两条，预览中会包含 approved 的 <code>model</code>、<code>small_model</code>、<code>agent</code>/<code>agents</code> 引用改写，先备份。写入不代表 OpenCode 已加载；是否自动重载取决于 OpenCode 版本与配置来源。</p>
   <p class="supporting">模型与路由编辑在独立的「OpenCode 配置」页进行；本页按钮仍只生成接入片段。</p>
  </article>
  <ManagedSelectionPanel v-if="props.managedNative" :snapshot="props.snapshot" :connected="props.connected" :disabled="props.disabled" :native="props.managedNative" />
  <StrictSelectionPanel v-if="props.fetch" :snapshot="props.snapshot" :connected="props.connected" :disabled="props.disabled" :fetch="props.fetch" :invoke="props.strictInvoke" />
  <details class="advanced"><summary>手动接入与兼容应用</summary><p>在支持 OpenAI 兼容接口的应用中填写本机地址，模型名称使用对应路由。具体接入方式由应用决定。</p><code v-if="address">{{ address }}</code><div class="action-row"><button :disabled="disabled || !connected" @click="emit('integrate')">接入 OpenCode</button></div></details>
 </section>
</template>

<style scoped>
.opencode-target { display: flex; flex-wrap: wrap; align-items: center; gap: 8px 14px; margin-block: 1rem; }
.opencode-target > p { margin: 0; }
.opencode-target > .action-row { margin: 0; }
.opencode-target > .supporting { flex-basis: 100%; }
.opencode-target code { overflow-wrap: anywhere; white-space: pre-wrap; }
</style>
