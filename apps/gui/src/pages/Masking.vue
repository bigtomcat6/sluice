<script setup lang="ts">
import { computed, onMounted, onUnmounted, ref } from "vue";
import type { Snapshot } from "../control/api/schema";
import { maskingActionLabels, maskingSourceLabels, sanitize } from "../control/display";
import { usageDateClock, usageProviderName, usageRangeText } from "../control/usage-display";
import type { MaskingController } from "../composables/useMasking";
import { useModalFocus } from "../composables/useModalFocus";
import MaskingDetail from "../components/MaskingDetail.vue";
import SegmentedControl from "../components/SegmentedControl.vue";
import StatMetric from "../components/StatMetric.vue";
const props = defineProps<{ controller: MaskingController; disabled?: boolean; snapshot?: Snapshot | null }>();
const emit = defineEmits<{ settings: [] }>();
const confirming = ref(false);
const timezone = Intl.DateTimeFormat().resolvedOptions().timeZone;
const dayOptions = [{ value: "1", label: "近 1 天" }, { value: "7", label: "近 7 天" }, { value: "30", label: "近 30 天" }];
const counts = [{ key: 'masked', label: '已替换', tone: 'success' }, { key: 'warned', label: '仅警告', tone: 'warning' }, { key: 'blocked', label: '已阻止', tone: 'danger' }, { key: 'restored', label: '已还原', tone: '' }] as const;
const results = [{ key: 'masked', label: '替换', tone: 'success' }, { key: 'warned', label: '警告', tone: 'warning' }, { key: 'blocked', label: '阻止', tone: 'danger' }, { key: 'restored', label: '还原', tone: '' }] as const;
const summary = computed(() => props.controller.summary.value);
const loading = computed(() => props.controller.busy.value && !summary.value);
const countValue = (key: typeof counts[number]['key']) => loading.value ? "…" : summary.value && summary.value.coverage !== 'unavailable' ? summary.value.counts[key] : null;
const rangeText = computed(() => summary.value ? usageRangeText(summary.value.from, summary.value.to, timezone, false) : '时间范围未知');
const coverageText = computed(() => {
  const coverage = props.controller.coverage.value;
  const covered = coverage === 'partial' ? '部分覆盖' : coverage === 'complete' ? '完整覆盖' : coverage === 'unavailable' ? '覆盖情况不可用' : '覆盖情况未知';
  const dropped = summary.value?.dropped;
  const loss = dropped === undefined ? '' : dropped > 0 ? ` · 丢失 ${dropped} 条` : ' · 无丢失';
  const cut = props.controller.truncated.value || summary.value?.truncated ? ' · 已截断' : '';
  return `${covered}${loss}${cut}`;
});
function bars(values: Record<string, number>, label: (key: string) => string) {
  const entries = Object.entries(values).sort((a, b) => b[1] - a[1]), max = Math.max(1, ...entries.map(entry => entry[1]));
  return entries.map(([key, count]) => ({ key, label: label(key), count, width: `${Math.max(3, count / max * 100)}%` }));
}
const distributions = computed(() => {
  const s = summary.value;
  if (!s) return [];
  return [
    { title: "命中类型", rows: bars(s.by_kind, key => key) },
    { title: "命中来源", rows: bars(s.by_source, key => maskingSourceLabels[key] ?? key) },
  ].filter(item => item.rows.length);
});
const unique = (values: string[]) => [...new Set(values)].map(value => ({ value, label: value }));
const filters = computed(() => [
  { key: 'provider', all: '全部 AI 服务', options: (props.snapshot?.providers ?? []).map(p => ({ value: p.id, label: p.name || p.id })) },
  { key: 'link', all: '全部路由', options: unique((props.snapshot?.endpoints ?? []).map(e => e.id)) },
  { key: 'model', all: '全部模型', options: unique((props.snapshot?.endpoints ?? []).flatMap(e => e.models)) },
  { key: 'kind', all: '全部类型', options: unique(Object.keys(summary.value?.by_kind ?? {})) },
  { key: 'by', all: '全部来源', options: Object.entries(maskingSourceLabels).map(([value, label]) => ({ value, label })) },
  { key: 'action', all: '全部动作', options: Object.entries(maskingActionLabels).map(([value, label]) => ({ value, label })) },
] as const);
type FilterKey = typeof filters.value[number]['key'];
const query = computed(() => props.controller.query as unknown as Record<FilterKey, string | undefined>);
const providerName = (id: string) => id ? usageProviderName(props.snapshot?.providers, id) : '未知 AI 服务';
const detailId = computed(() => props.controller.detail.value?.record.id);
const detailInList = computed(() => props.controller.records.value.some(record => record.id === detailId.value));
const confirmDialog = ref<HTMLElement | null>(null);
const page = ref<HTMLElement | null>(null);
let clearButton: HTMLElement | null = null;
function openConfirm(event: MouseEvent) { clearButton = event.currentTarget as HTMLElement; confirming.value = true; }
useModalFocus({ open: () => confirming.value, root: confirmDialog, onClose: () => { confirming.value = false; }, restoreFocus: () => clearButton, fallbackFocus: () => page.value });
onMounted(() => props.controller.refresh());
onUnmounted(() => props.controller.close());
function setDays(value: string) { props.controller.query.days = Number(value) as typeof props.controller.query.days; void props.controller.refresh(); }
function filter(key: FilterKey, event: Event) { const value = (event.target as HTMLSelectElement).value; if (value) query.value[key] = value; else delete query.value[key]; void props.controller.refresh(); }
async function clear() { confirming.value = false; await props.controller.clear(); }
</script>
<template>
  <section ref="page" class="masking-page">
    <div class="page-heading masking-heading"><div><h1>脱敏</h1><p>只记录有命中、阻止或脱敏失败的请求，不代表全部流量已受保护。</p></div><button type="button" data-masking-settings @click="emit('settings')">脱敏设置</button></div>
    <div class="masking-toolbar">
      <SegmentedControl :model-value="String(controller.query.days ?? 30)" :options="dayOptions" label="统计时间" :disabled="disabled" @update:model-value="setDays" />
      <p class="masking-range"><span>{{ rangeText }}</span><span role="status" data-masking-coverage>{{ coverageText }}</span></p>
      <button type="button" :disabled="disabled" @click="controller.refresh">刷新</button>
    </div>
    <section class="card masking-summary" aria-label="脱敏汇总">
      <div class="masking-counts"><div v-for="item in counts" :key="item.key" data-masking-count-card :data-tone="Number(countValue(item.key)) > 0 ? item.tone : undefined"><StatMetric :value="countValue(item.key)" :label="item.label" /></div></div>
      <div v-if="distributions.length" class="masking-distribution" data-masking-distribution>
        <div v-for="group in distributions" :key="group.title"><h2>{{ group.title }}</h2><ul><li v-for="row in group.rows" :key="row.key"><span class="masking-bar-label" :title="row.label">{{ row.label }}</span><span class="masking-bar"><i :style="{ width: row.width }" /></span><b>{{ row.count }}</b></li></ul></div>
      </div>
      <p class="masking-note">汇总包含全部目标，不随下方筛选变化。</p>
    </section>
    <section class="masking-records" aria-label="脱敏记录">
      <h2>记录</h2>
      <fieldset class="masking-filters" :disabled="disabled"><legend class="visually-hidden">筛选记录</legend>
        <select v-for="item in filters" :key="item.key" :name="item.key" :aria-label="item.all" :value="query[item.key] ?? ''" :data-active="query[item.key] ? '' : undefined" @change="filter(item.key, $event)"><option value="">{{ item.all }}</option><option v-for="option in item.options" :key="option.value" :value="option.value">{{ sanitize(option.label) }}</option><option v-if="query[item.key] && !item.options.some(option => option.value === query[item.key])" :value="query[item.key]">{{ sanitize(query[item.key] ?? '') }}</option></select>
      </fieldset>
      <p v-if="controller.message.value" class="warning" role="status">{{ controller.message.value }}</p>
      <div v-if="!controller.records.value.length" class="masking-empty" data-masking-empty>{{ controller.busy.value ? '正在读取…' : '没有匹配的脱敏记录。' }}</div>
      <div v-else class="table-scroll"><table class="masking-table"><thead><tr><th>时间</th><th>目标</th><th>处理结果</th><th><span class="visually-hidden">操作</span></th></tr></thead><tbody>
        <template v-for="record in controller.records.value" :key="record.id">
          <tr data-masking-row><td class="masking-time">{{ usageDateClock(Date.parse(record.time), timezone) }}</td><td class="masking-target"><strong>{{ sanitize(providerName(record.provider)) }}</strong><small>{{ record.model || '未知模型' }} · {{ record.link || '未知路由' }}</small></td><td><span class="masking-pills"><template v-for="item in results" :key="item.key"><span v-if="record.counts[item.key]" class="masking-pill" :data-tone="item.tone">{{ item.label }} {{ record.counts[item.key] }}</span></template><span v-if="!results.some(item => record.counts[item.key])" class="masking-pill">无命中</span></span></td><td class="masking-row-action"><button type="button" :disabled="disabled || controller.busy.value" :aria-expanded="detailId === record.id" @click="detailId === record.id ? controller.close() : controller.open(record.id)">{{ detailId === record.id ? '收起详情' : '查看详情' }}</button></td></tr>
          <tr v-if="detailId === record.id" class="masking-detail-row"><td colspan="4"><MaskingDetail :controller="controller" :provider-name="providerName" /></td></tr>
        </template>
      </tbody></table></div>
      <MaskingDetail v-if="detailId && !detailInList" :controller="controller" :provider-name="providerName" />
      <div class="masking-actions">
        <button v-if="controller.cursor.value" :disabled="disabled || controller.busy.value" @click="controller.next">下一页</button>
        <button class="danger-outline" data-masking-clear :disabled="disabled" @click="openConfirm">清空记录</button>
      </div>
    </section>
    <div v-if="confirming" class="modal-backdrop"><div ref="confirmDialog" class="confirmation card" role="dialog" aria-modal="true" aria-label="确认清空记录" tabindex="-1"><p>清空摘要、片段和正文对照。策略、密钥、模型和进行中请求的还原映射会保留，不删除模型或凭据。</p><button class="danger-outline" :disabled="disabled" @click="clear">确认清空</button><button @click="confirming = false">取消</button></div></div>
  </section>
</template>
