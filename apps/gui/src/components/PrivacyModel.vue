<script setup lang="ts">
import { computed } from "vue";
import type { PrivacyController } from "../composables/usePrivacy";
import { PRIVACY_MODEL_IDS, type PrivacyModelCoreMode, type PrivacyModelID } from "../control/privacy-decode";
import SegmentedControl from "./SegmentedControl.vue";
const props = defineProps<{ controller: PrivacyController; visible: boolean; disabled?: boolean }>();
const { document, draft, busy, available, removeOutcome, docSync, modelMessage } = props.controller;
const text = (model: { downloading: boolean; loading: boolean; installed: boolean; running: boolean }) =>
  model.downloading ? "正在下载" : model.loading ? "正在加载" : model.installed ? "已安装" : "未安装";
// Fixed local identities and approximate sizes from the pinned file sets:
// the guard's int8 ONNX, external weights and tokenizer total 38,958,270 bytes;
// the privacy-filter-q8.gguf is 1,637,572,192 bytes.
const specs: Record<PrivacyModelID, { name: string; note: string; source: string; size: string; equipment: string }> = {
  "astrlink-guard": {
    name: "AstrLink Guard",
    note: "新配置由 Core 默认选中。",
    source: "QuantumNous/astrlink-guard，修订 7216b6a3b897ef903d4b1ba367ae6fb95b0fa5e4 的 int8 ONNX 固定文件集（Hugging Face，Apache-2.0），含外置权重和 tokenizer，合计 38,958,270 字节。约 37 MB；12 层 BERT，在 Core 进程内的 CPU 上运行，不需要 GGUF 或 helper 程序。",
    size: "约 37 MB",
    equipment: "Core 进程内 CPU · 无需 helper",
  },
  "privacy-filter-q8": {
    name: "Privacy Filter",
    note: "旧配置可能仍选中。",
    source: "LocalAI-io/privacy-filter-GGUF，修订 935d86882f4b5dc6e0eef05aae48ae5ba0a82a7a 的 privacy-filter-q8.gguf（Hugging Face，Apache-2.0），helper 为固定 Magpie pf-v2。约 1.64 GB（1,637,572,192 字节）；请预留模型、helper、下载临时文件所需磁盘空间。",
    size: "约 1.64 GB",
    equipment: "独立 pf-serve helper · 设备见最近观察状态",
  },
};
const models = computed(() => PRIVACY_MODEL_IDS.map(id => ({ id, spec: specs[id], status: document.value?.models[id] })));
const modelOptions = PRIVACY_MODEL_IDS.map(id => ({ value: id, label: `${specs[id].name}（${specs[id].size}）`, attrs: { "data-privacy-model-choice": id } }));
function chooseModel(value: string) {
  const id = PRIVACY_MODEL_IDS.find(item => item === value);
  if (id && draft.value) draft.value.model_id = id;
}
// Core negotiates the paired status counts with a fixed native opt-in. Their
// presence is the capability; an old API has neither field, which is different
// from a supported API reporting zero efficiency cores on this machine.
const guardStatus = computed(() => document.value?.models["astrlink-guard"]);
const guardCores = computed(() => guardStatus.value?.cores ?? null);
const coresSupported = computed(() => document.value?.cores_supported === true);
const savedCoreMode = computed<PrivacyModelCoreMode>(() => document.value?.settings.model_cores ?? "all");
const efficiencyCores = computed(() => guardCores.value?.efficiency_cores ?? 0);
// The paired counts are independent facts, not a placement measurement: cores
// is the current shared CPU concurrency budget and efficiency_cores is a
// hardware count. The saved mode is the chosen thread-priority policy. Only a
// saved efficiency choice on hardware without efficiency cores falls back to
// all; a budget that matches the hardware count does not prove any placement.
const efficiencyFallback = computed(() => savedCoreMode.value === "efficiency" && efficiencyCores.value === 0);
const coreModeLabel = (mode: PrivacyModelCoreMode) => mode === "efficiency" ? "仅用能效核" : "全部核";
const coreDraftLabel = computed(() => coreModeLabel(draft.value?.model_cores ?? "all"));
const coreOptions = computed(() => [
  { value: "all", label: "全部核", attrs: { "data-privacy-core-choice": "all" } },
  { value: "efficiency", label: efficiencyCores.value > 0 ? `仅用能效核（${efficiencyCores.value} 核）` : "仅用能效核", disabled: efficiencyCores.value === 0, attrs: { "data-privacy-core-choice": "efficiency", ...(efficiencyCores.value === 0 ? { title: "这台机器没有能效核" } : {}) } },
]);
function chooseCores(value: string) {
  if (draft.value) draft.value.model_cores = value === "efficiency" ? "efficiency" : "all";
}
function deviceLabel(device: string) {
  return device === "cpu" ? "CPU" : device === "metal" ? "Metal" : device === "vulkan" ? "Vulkan" : "未知设备";
}
function down(model: { supported: boolean; installed: boolean; downloading: boolean; loading: boolean }) {
  return props.disabled || busy.value || !available.value || !model.supported || model.downloading || model.loading || model.installed;
}
// The backoff deadline is a fixed instant from Core; show it in the user's own
// zone, and fall back to the raw value rather than inventing a time.
function backoffTime(ms: number) {
  const at = new Date(ms);
  return Number.isFinite(at.getTime()) ? at.toLocaleString() : String(ms);
}
// A refusal can be recorded before a model loads, even during a crash backoff.
function requestRefusal(model: { error_code: string }) {
  return model.error_code === "privacy_payload_too_large";
}
</script>
<template>
  <section v-if="visible && document" class="advanced privacy-model" aria-label="本地隐私模型">
    <h3>本地隐私模型</h3>
    <p class="supporting" data-privacy-selected-model>
      已保存：{{ specs[document.settings.model_id].name }} · 隐私脱敏{{ document.settings.enabled ? '已开启' : '已关闭' }} · 本地模型检测{{ document.settings.enabled && document.settings.model_enabled ? '已启用' : '未启用' }}<template v-if="!document.settings.enabled && document.settings.model_enabled">（模型选项已开启，但总开关已关闭）</template>。
    </p>
    <fieldset v-if="draft" class="privacy-model-choice" :disabled="disabled || busy">
      <legend>检测使用哪个本地模型（草稿）</legend>
      <SegmentedControl label="检测使用哪个本地模型" :model-value="draft.model_id" :options="modelOptions" :disabled="disabled || busy" @update:model-value="chooseModel" />
      <p class="supporting" data-privacy-model-draft>{{ specs[draft.model_id].name }}{{ draft.model_id === document.settings.model_id ? " · 已保存" : " · 未保存" }} · {{ specs[draft.model_id].note }}</p>
      <p class="supporting">选择只改草稿，保存时才通过同一 revision CAS 生效；不会启用检测、下载或切换已有请求。新配置由 Core 默认选择 AstrLink Guard，旧配置可能仍为 Privacy Filter。</p>
      <p class="supporting" data-privacy-model-reuse>切换检测模型后，已有内容先查当前模型的缓存；只有当前模型没读过的内容，才沿用切换前模型的检测结果。取用的检测结果、规则和已知值不变时，替换出的字节不变，上游提示词缓存通常不受影响；当前模型也读过同一段内容时，按当前模型的结果重新打码。两边都没读过的内容仍不会发出，必须由当前模型检测完成。旧结果被清出缓存或旧模型被移除后，这段内容会由当前模型重新检测。</p>
    </fieldset>
    <p v-else class="supporting">草稿不可用，无法选择模型；请重新读取。</p>
    <div v-for="item in models" :key="item.id" class="privacy-model-card" :data-privacy-model="item.id">
      <h4>{{ item.spec.name }}<small v-if="item.id === document.settings.model_id" class="supporting"> · 当前选择</small></h4>
      <p class="supporting">{{ item.spec.source }}</p>
      <p class="supporting">{{ item.spec.equipment }}</p>
      <template v-if="item.status">
        <p v-if="!item.status.supported" role="status">当前平台不支持这个本地模型。</p>
        <dl><dt>最近观察状态</dt><dd>{{ text(item.status) }} · {{ item.status.running ? '运行中' : '未运行' }}</dd><dt>下载字节</dt><dd>{{ item.status.done }} / {{ item.status.total }}</dd><dt>设备</dt><dd v-if="item.id === 'astrlink-guard' && coresSupported && guardCores">Go 检测 {{ deviceLabel(item.status.device) }} · 共享 CPU 并发上限 {{ guardCores.cores }} 核{{ item.status.gpu ? ' · GPU' : '' }}</dd><dd v-else>{{ item.status.device }} · {{ item.status.gpu ? 'GPU' : 'CPU / 未启用 GPU' }}</dd><dt>排队 / 加载耗时</dt><dd>{{ item.status.waiting }} / {{ item.status.load_ms }} ms</dd></dl>
        <template v-if="item.id === 'astrlink-guard' && coresSupported">
          <p class="supporting" :class="{ warning: efficiencyFallback }" :role="efficiencyFallback ? 'status' : undefined" data-privacy-model-cores-observed>
            <template v-if="guardCores">最近观察 Go 检测：共享 CPU 并发上限 {{ guardCores.cores }} 核。</template>
            <template v-else>最近观察没有提供 Go 检测的共享 CPU 并发上限。</template>
            已保存线程优先级策略：{{ coreModeLabel(savedCoreMode) }}<template v-if="efficiencyFallback">；这台机器没有能效核，按全部核处理</template>。
          </p>
          <fieldset v-if="draft" class="privacy-model-choice privacy-model-cores" :disabled="disabled || busy || !available">
            <legend>检测用哪些核（草稿）</legend>
            <SegmentedControl label="检测用哪些核" :model-value="draft.model_cores" :options="coreOptions" :disabled="disabled || busy || !available" @update:model-value="chooseCores" />
            <p class="supporting" data-privacy-model-cores-draft>草稿：{{ coreDraftLabel }}{{ draft.model_cores === document.settings.model_cores ? " · 已保存" : " · 未保存" }}</p>
            <p class="supporting">全部核：不限制 Go 检测线程为后台优先级，检测最快，会和 agent、编译抢 CPU。</p>
            <p class="supporting">仅用能效核：把 Go 检测线程设为后台优先级，尽量把性能核留给 agent，检测会变慢。</p>
            <p v-if="efficiencyCores === 0" class="supporting" data-privacy-model-cores-none>这台机器没有能效核。</p>
            <p class="supporting">切换只影响之后新开始的窗口；不改变检测结果、缓存或已经在排队的请求。只有 Go 检测在计算窗口时按此策略设置线程优先级，系统不保证线程实际落在哪些核上；ORT 试验引擎使用独立进程和共享槽位预算，不保证只在能效核上运行。能效核忙时检测可能明显变慢，排队请求会跟着等待（检测失败即关闭）。降级到不识别此设置的旧版 Core 前，请先保存为全部核。</p>
          </fieldset>
          <p v-else class="supporting">草稿不可用，无法选择检测核数；请重新读取。</p>
        </template>
        <p v-if="item.status.error_code && !requestRefusal(item.status)" class="warning" role="status">这个模型不可用；启用模型策略且它被选中时会阻止发送，请检查安装状态后明确重试。</p>
        <p v-else-if="requestRefusal(item.status)" role="status">最近一次检测因这个请求的内容本身无法读取而拒绝发送（固定错误码 <code>{{ item.status.error_code }}</code>）。这次拒绝不会增加故障次数或延长退避。<template v-if="item.status.running">检测器仍在运行。</template></p>
        <div v-if="item.status.failure_count > 0" class="warning" data-privacy-model-backoff role="status">
          检测器已连续失败 {{ item.status.failure_count }} 次。<template v-if="!requestRefusal(item.status)">最后一次错误码：<code>{{ item.status.error_code || '未知' }}</code>。</template>
          <template v-if="item.status.backoff_until_ms > 0">退避到 {{ backoffTime(item.status.backoff_until_ms) }} 后重试；这期间未缓存的请求都按失败即关闭处理，不会发送未打码的内容。</template>
          <template v-else>当前不在退避中。</template>
        </div>
        <div class="action-row">
          <button :disabled="down(item.status) || item.status.installed" @click="!down(item.status) && controller.modelOperation('download', item.id)">下载 {{ item.spec.name }}（{{ item.spec.size }}）</button>
          <button :disabled="disabled || busy || !available || !item.status.downloading" @click="!disabled && controller.modelOperation('cancel', item.id)">取消下载</button>
          <button class="danger-outline" :disabled="disabled || busy || !available || removeOutcome === 'unknown'" @click="!disabled && controller.modelOperation('remove', item.id)">移除 {{ item.spec.name }}</button>
        </div>
      </template>
    </div>
    <p class="supporting">安装完成不会自动开启检测；请显式勾选“启用本地模型检测”并保存。切换模型不会启用检测，也不会迁移或更改已有策略。取消、移除和下载以服务器返回及最新状态为准，不乐观更新。仅在此页可见且下载或加载中每秒读取。</p>
    <p v-if="modelMessage" role="status">{{ modelMessage }}</p>
    <p v-if="removeOutcome === 'running'" role="status">移除请求正在等待响应。</p>
    <p v-if="removeOutcome === 'unknown'" class="warning" role="status">移除结果未知，操作可能仍在进行。手动刷新只更新最近观察事实，不能证明移除已结束；不会自动重发。</p>
    <p v-if="removeOutcome === 'success'" role="status">移除操作已结束，服务器已确认成功。</p>
    <p v-if="removeOutcome === 'error'" class="warning" role="status">移除操作失败（服务器已确定返回）；最新设置、模型和清理警告仍以权威文档为准，不表示回滚。</p>
    <p v-if="docSync === 'pending'" class="warning" role="status">操作已结束，状态同步未完成。请手动刷新；下次修改前必须先完成重读。</p>
    <p v-else-if="docSync === 'synced'" class="supporting">已取得操作结束后新读取的状态。</p>
  </section>
</template>
<style scoped>
.privacy-model-choice { display: grid; justify-items: start; gap: 8px; margin: 14px 0; padding: 0; border: 0; }
.privacy-model-choice legend { padding: 0; margin-bottom: 8px; color: var(--muted-text); font-size: 12px; font-weight: 600; }
.privacy-model-choice:disabled { opacity: .6; }
.privacy-model-choice p { margin: 0; }
.privacy-model-card { margin-top: 14px; padding-top: 12px; border-top: 1px solid var(--border); }
.privacy-model-card h4 { display: flex; align-items: center; gap: 6px; margin: 0 0 8px; font-size: 13px; }
.privacy-model-card dl { display: grid; grid-template-columns: auto minmax(0, 1fr); gap: 6px 14px; margin: 0 0 8px; font-size: 12.5px; }
.privacy-model-card dt { color: var(--muted-text); }
.privacy-model-card dd { margin: 0; min-width: 0; overflow-wrap: anywhere; font-variant-numeric: tabular-nums; }
</style>
