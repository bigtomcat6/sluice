<script setup lang="ts">
import ConnectionEvidence from "../components/ConnectionEvidence.vue";
import { credentialObservation, credentialText, displayPath, sanitize } from "../control/display";
import type { Snapshot } from "../control/api/schema";
import type { useServices } from "../composables/useServices";
import { computed, onMounted, ref } from "vue";
import GroupList from "../components/GroupList.vue";
import GroupRow from "../components/GroupRow.vue";
import SegmentedControl from "../components/SegmentedControl.vue";
const props=defineProps<{snapshot:Snapshot|null;connected:boolean;label:string;owned:boolean;services:ReturnType<typeof useServices>;disabled?:boolean;startupLog?:string;startupLogError?:string}>();
const emit=defineEmits<{configure:[];startupLogs:[]}>();
const logSource=ref(props.connected?'core':'startup');
const logOptions=[{value:'core',label:'Core 日志'},{value:'startup',label:'启动日志'}];
const startupText=computed(()=>(props.startupLog??'').split('\n').map(sanitize).join('\n'));
function refreshLogs(){if(logSource.value==='core')void props.services.loadLogs();else emit('startupLogs');}
function pickLogs(value:string){logSource.value=value;if(value==='startup')emit('startupLogs');}
onMounted(()=>emit('startupLogs'));
const logsCard=ref<HTMLElement|null>(null);
const providers=computed(()=>props.snapshot?.providers.map(p=>({...p,usage:props.snapshot?.usage_today_utc?.providers.find(u=>u.provider===p.id),current:props.snapshot?.selections.filter(s=>s.current===p.id).map(s=>sanitize(s.endpoint)).join('、')||'—'}))??[]);
const coreHeading = ref<HTMLElement | null>(null);
defineExpose({
  focusCore: () => { const heading = coreHeading.value?.querySelector<HTMLElement>("[data-core-heading]"); heading?.focus(); heading?.scrollIntoView?.({ block: "start" }); },
  focusLogs: () => { emit('startupLogs'); if(props.connected)void props.services.loadLogs(); else logSource.value='startup'; logsCard.value?.focus(); logsCard.value?.scrollIntoView?.({ block: "start" }); },
});
</script>
<template>
 <section class="services-page"><div class="page-heading"><div><h1>服务状态</h1><p>查看本机服务、健康检查与应用接入情况。</p></div></div>
 <div ref="coreHeading" tabindex="-1" data-core-heading-host><slot name="core"> <article class="card" data-service-card data-service-core><h2 tabindex="-1" data-core-heading>Core</h2><GroupList label="Core 运行状态"><GroupRow :title="sanitize(label)" :sentence="owned ? '本 GUI 启动' : connected ? '其他方式启动' : '来源未知'" /></GroupList>
 <p v-if="snapshot&&!connected">上次快照，Core 未连接；信息可能已过时。</p>
 <dl v-if="snapshot"><dt>版本 / 提交</dt><dd>{{ sanitize(snapshot.core?.version ?? snapshot.core_build.version) }} / {{ sanitize(snapshot.core?.commit ?? snapshot.core_build.commit).slice(0,7) }}</dd><dt>PID</dt><dd>{{ snapshot.core?.pid ?? '未知' }}</dd><dt>已运行</dt><dd>{{ connected&&snapshot.core ? `${Math.max(0,Math.floor((Date.now()-snapshot.core.started_at)/60000))} 分钟` : '未知' }}</dd><dt>数据地址</dt><dd>{{ sanitize(snapshot.settings.data_addr) }}</dd><dt>控制地址</dt><dd>{{ sanitize(snapshot.settings.control_addr) }}</dd><dt>配置版本</dt><dd>{{ sanitize(snapshot.config_revision).slice(0,12) }}</dd></dl><p v-else>Core 未连接</p><slot /></article></slot></div>
 <article class="card" data-service-card><h2>数据面</h2><p role="status">{{ services.health.value }} · 最近检查 {{ services.healthTime.value || '尚未检查' }}</p><p>窗口可见且服务页打开时，每 30 秒检查健康状态；不发送模型请求。</p></article>
 <article class="card" data-service-card><h2>AI 服务</h2><table><thead><tr><th>名称</th><th>凭据</th><th>今日请求 / 错误</th><th>正在服务的路由</th></tr></thead><tbody><tr v-for="p in providers" :key="p.id"><td>{{ sanitize(p.name || p.id) }}</td><td :title="credentialObservation(p.credential_state)">{{ credentialText(p.credential_state) }}</td><td>{{ p.usage?.requests??'未知' }} / {{ p.usage?.errors??'未知' }}</td><td>{{ p.current }}</td></tr></tbody></table></article>
 <article class="card" data-service-card><h2>OpenCode 接入（JSON / JSONC）</h2><p>目标配置文件：<code data-opencode-target-path>{{ displayPath(services.targetPath.value) }}</code></p><div class="version-field"><span>OpenCode 版本</span><SegmentedControl :model-value="services.version.value" label="服务页 OpenCode 版本" :options="[{ value: '1', label: 'v1' }, { value: '2', label: 'v2' }]" :disabled="services.busy.value" @update:model-value="services.version.value = $event === '2' ? '2' : '1'" /></div><p role="status">{{ sanitize(services.check.value?.reason??'还没检查') }}</p><ul><li v-for="detail in services.check.value?.details??[]" :key="detail">{{ sanitize(detail) }}</li></ul><p v-if="services.check.value?.shadow">opencode.jsonc 里还有一份，会覆盖 opencode.json</p><div class="action-row"><button data-services-opencode-target-choose :disabled="disabled||services.targetSelectBlocked.value" @click="!disabled && services.chooseTarget()">选择已有配置…</button><button data-services-opencode-target-new :disabled="disabled||services.targetSelectBlocked.value" @click="!disabled && services.chooseTarget(false,'choose')">新建配置文件位置…</button><button v-if="!services.target.value?.chosen || !services.target.value.is_default" data-services-opencode-target-default :disabled="disabled||services.targetSelectBlocked.value" @click="!disabled && services.chooseTarget(true)">使用默认文件</button><button data-services-opencode-configure :disabled="disabled" @click="!disabled && emit('configure')">编辑模型与路由</button></div><button :disabled="!connected||services.busy.value||disabled" @click="!disabled && services.prepare()">预览接入配置</button><p role="status">{{ services.message.value }}</p><p class="supporting">预览后再确认写入；更新 {{ services.providerPath.value }} 声明（升级时保留旧 provider 并同时更新两条），升级预览会包含 approved 的 model、small_model、agent/agents 引用改写；先备份。目标文件可在本页或「应用连接」选择已有配置或新建位置；模型与路由编辑在「OpenCode 配置」页。</p>
  <ConnectionEvidence :evidence="services.evidence.value" :error="services.activityError.value" :started-at="services.activity.value?.started_at??null"/>
  </article>
 <article ref="logsCard" class="card" data-service-card data-service-logs tabindex="-1"><div class="section-heading services-log-heading"><h2>日志</h2><div class="action-row"><SegmentedControl :model-value="logSource" :options="logOptions" label="日志来源" @update:model-value="pickLogs" /><button type="button" data-logs-refresh :disabled="logSource==='core'&&!connected" @click="refreshLogs">刷新</button></div></div>
  <p class="supporting">{{ logSource==='core' ? 'Core 统一日志，点刷新读取最近 200 行' : 'App 启动 Core 时的输出，最多 200 行' }}</p>
  <p v-if="logSource==='startup'&&startupLogError" role="status">{{ startupLogError }}</p>
  <pre data-log-source="core" v-show="logSource==='core'">{{ services.logs.value }}</pre><pre data-log-source="startup" v-show="logSource==='startup'">{{ startupText }}</pre></article>
 </section>
</template>
<style scoped>
.services-log-heading { display: flex; align-items: center; justify-content: space-between; flex-wrap: wrap; gap: 8px 16px; }
.services-log-heading h2 { margin: 0; }
[data-service-logs] pre { max-height: 320px; overflow: auto; white-space: pre-wrap; overflow-wrap: anywhere; }
[data-service-logs]:focus { outline: none; }
</style>
