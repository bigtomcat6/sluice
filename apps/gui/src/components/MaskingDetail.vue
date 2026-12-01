<script setup lang="ts">
import { onUnmounted, shallowRef, watch } from "vue";
import type { MaskingController } from "../composables/useMasking";
import { maskingActionLabels, maskingSourceLabels } from "../control/display";
const props = defineProps<{ controller: MaskingController; providerName?: (id: string) => string }>();
const tones: Record<string, string> = { mask: "success", warn: "warning", block: "danger" };
const expanded = shallowRef(false), rows = shallowRef<string[]>([]), more = shallowRef(false), copied = shallowRef("");
// The strict client's body is already a bounded string. Keep only an offset and
// one render window, never a full split/serialized copy or all-body iterator.
let offset = 0, copyGeneration = 0;
function discard() { copyGeneration++; offset = 0; rows.value = []; more.value = false; expanded.value = false; copied.value = ""; }
function window() {
  const body = props.controller.detail.value?.payload?.body;
  rows.value = [];
  if (body === undefined || !expanded.value) return;
  const next: string[] = [];
  while (offset < body.length && next.length < 200) {
    let end = Math.min(offset + 512, body.length);
    if (end < body.length && body.charCodeAt(end - 1) >= 0xd800 && body.charCodeAt(end - 1) <= 0xdbff) end--;
    // Physical newlines are separate rows; minified/escaped input remains bounded.
    const newline = body.slice(offset, end).indexOf("\n");
    if (newline >= 0) end = offset + newline + 1;
    next.push(body.slice(offset, end)); offset = end;
  }
  rows.value = next; more.value = offset < body.length;
}
watch(() => props.controller.detail.value?.record.id, discard, { flush: "sync" });
watch(() => props.controller.detail.value?.payload, () => { offset = 0; window(); }, { flush: "sync" });
async function expand() { expanded.value = true; await props.controller.loadPayload(); }
function copy(value: string) {
  const ticket = copyGeneration;
  // Do not retain the clicked string in an async component frame.
  try {
    void navigator.clipboard.writeText(value).then(() => { if (ticket === copyGeneration) copied.value = "已复制原值"; }, () => { if (ticket === copyGeneration) copied.value = "复制失败"; });
  } catch { if (ticket === copyGeneration) copied.value = "复制失败"; }
}
onUnmounted(discard);
</script>
<template>
  <section v-if="controller.detail.value" class="masking-detail" aria-label="脱敏记录详情" @keydown.esc="controller.close">
    <div class="masking-detail-head"><div><h3>脱敏详情</h3><small>{{ controller.detail.value.record.id }}</small></div><button type="button" @click="controller.close">关闭详情</button></div>
    <dl>
      <div><dt>实际目标</dt><dd>{{ (providerName ?? (id => id))(controller.detail.value.record.provider) || '—' }} / {{ controller.detail.value.record.model || '—' }} / {{ controller.detail.value.record.link || '—' }}</dd></div>
      <div><dt>派发尝试</dt><dd>{{ controller.detail.value.record.dispatch_attempted ? '是（不代表 AI 服务已收到）' : '否' }}</dd></div>
      <div><dt>本地脱敏耗时</dt><dd>{{ controller.detail.value.record.masking_us ?? '未知' }} µs</dd></div>
      <div><dt>本地模型等待</dt><dd>{{ controller.detail.value.record.model_wait_us ?? '未知' }} µs（不是 AI 服务的首字耗时）</dd></div>
      <div v-if="controller.detail.value.record.reused_texts > 0 && controller.detail.value.record.reused_model_artifact" data-masking-reuse><dt>沿用的检测结果</dt><dd>{{ controller.detail.value.record.reused_texts }} 段文本 · 模型 {{ controller.detail.value.record.reused_model_artifact.model_sha256.slice(0, 12) }}… · {{ controller.detail.value.record.reused_model_artifact.detector_version }} · {{ controller.detail.value.record.reused_model_artifact.target }}（切换前的检测结果；不含正文）</dd></div>
      <div><dt>未列出的命中</dt><dd>{{ controller.detail.value.record.extra_values }} 项 · {{ controller.detail.value.record.truncated ? '命中已截断' : '命中未截断' }}</dd></div>
    </dl>
    <ul class="masking-hits"><li v-for="hit in controller.detail.value.record.values" :key="hit.id">
      <div class="masking-hit-row"><span class="masking-pill" :data-tone="tones[hit.action]">{{ maskingActionLabels[hit.action] ?? hit.action }}</span><strong>{{ hit.kind }}</strong><span class="masking-hit-meta">{{ maskingSourceLabels[hit.by] ?? hit.by }} · 长度 {{ hit.length }} · {{ hit.count }} 次</span><code>{{ hit.placeholder }}</code><button type="button" :disabled="controller.busy.value" @click="controller.reveal(hit.id)">查看原值</button></div>
      <div v-for="original in controller.detail.value.originals.filter(o => o.hitID === hit.id)" :key="original.hitID" class="masking-hit-original"><span class="masking-original">{{ original.value }}</span><button type="button" @click="copy(original.value)">复制原值</button></div>
    </li></ul>
    <button v-if="!expanded || !controller.detail.value.payload" type="button" :disabled="controller.busy.value" @click="expand">展开正文与片段</button>
    <template v-if="expanded">
      <p class="supporting">实际外发正文（可能含原文）。每次最多 200 行、每段最多 512 UTF-16 单位；仅展示当前片段，不代表全文可见。</p>
      <div class="masking-body" aria-label="正文当前片段"><pre v-for="(row, i) in rows" :key="i" data-body-row>{{ row }}</pre></div>
      <button v-if="more" type="button" data-body-next @click="window">后续正文片段（替换当前窗口）</button>
      <ul><li v-for="snip in controller.detail.value.payload?.snips" :key="snip.hit_id" class="masking-original">{{ snip.text }}</li></ul>
    </template>
    <p v-if="controller.detail.value.message" role="status">{{ controller.detail.value.message }}</p><p v-if="copied" role="status">{{ copied }}</p>
  </section>
</template>
