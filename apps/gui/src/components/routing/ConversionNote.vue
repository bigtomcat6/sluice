<script setup lang="ts">
import { computed, ref } from "vue";
import type { ConfigDocument, ConversionReport } from "../../control/config-client";
import { listText } from "../../routepure";
import { useModalFocus } from "../../composables/useModalFocus";

// Spec §4.3: what the automatic v1–v4 → v5 conversion did, in plain words.
const props = defineProps<{ report: ConversionReport; document: ConfigDocument }>();
const emit = defineEmits<{ close: [] }>();
const box = ref<HTMLElement | null>(null);
const when = computed(() => { const d = new Date(props.report.converted_at); return Number.isNaN(d.getTime()) ? props.report.converted_at : d.toLocaleString("zh-CN", { hour12: false }); });
const routes = computed(() => Object.entries(props.report.routes));
const dropped = computed(() => Object.entries(props.report.dropped_members).filter(([, v]) => v.length));
const unused = computed(() => Object.entries(props.report.unused_failover).filter(([, v]) => v.length));
const merged = computed(() => Object.entries(props.report.merged_schedules).filter(([, v]) => v.length));
const scheduleName = (id: string) => props.document.schedules.find(s => s.id === id)?.name ?? id;
const close = () => emit("close");
useModalFocus({
  open: () => true,
  root: box,
  onClose: close,
  initialFocus: root => root.querySelector<HTMLElement>("[data-conversion-close]") ?? root,
  restoreFocus: () => document.querySelector<HTMLElement>("[data-conversion-open]"),
});
</script>
<template>
  <div class="conversion-note" data-conversion-note>
    <div class="cn-mask" aria-hidden="true" @click="close"></div>
    <div ref="box" class="cn-box" role="dialog" aria-modal="true" aria-labelledby="conversion-title">
      <h2 id="conversion-title">路由设置已升级到新格式</h2>
      <p class="cn-muted">从第 {{ report.from_version }} 版转换，时间 {{ when }}。原文件已备份，转换说明不含任何凭据。</p>
      <h3>每条路由现在的名单</h3>
      <ul><li v-for="[id, r] in routes" :key="id" data-conversion-route><code>{{ id }}</code>：{{ listText(document, r.route) }}，最多试 {{ r.attempts }} 个</li></ul>
      <template v-if="dropped.length"><h3>没有用上的目标组成员</h3><ul><li v-for="[g, ids] in dropped" :key="g">原目标组 <code>{{ g }}</code>：{{ ids.join("、") }}</li></ul></template>
      <template v-if="unused.length"><h3>没有并入名单的已关闭故障转移候选</h3><ul><li v-for="[r, ids] in unused" :key="r">路由 <code>{{ r }}</code>：{{ ids.join("、") }}</li></ul></template>
      <template v-if="merged.length"><h3>合并过的时段</h3><ul><li v-for="[s, from] in merged" :key="s">{{ scheduleName(s) }} ← {{ from.map(f => `${f.group} 的规则 ${f.rule}`).join("、") }}</li></ul></template>
      <div class="cn-btns"><button type="button" class="primary-action" data-conversion-close @click="close">知道了</button></div>
    </div>
  </div>
</template>
<style scoped>
.conversion-note { position: fixed; inset: 0; z-index: 70; display: grid; place-items: center; padding: 24px; }
.cn-mask { position: absolute; inset: 0; background: var(--overlay); }
.cn-box { position: relative; box-sizing: border-box; width: min(640px, 100%); max-height: 100%; overflow-y: auto; padding: 20px 22px; border-radius: 16px; background: var(--panel); color: var(--ink); box-shadow: var(--shadow-dialog); overflow-wrap: anywhere; }
.cn-box h2 { margin: 0 0 6px; font-size: 17px; } .cn-box h3 { margin: 14px 0 4px; font-size: 13px; }
.cn-box ul { margin: 0; padding-left: 18px; font-size: 13px; display: grid; gap: 3px; }
.cn-muted { margin: 0; color: var(--muted-text); font-size: 12.5px; }
.cn-btns { display: flex; justify-content: flex-end; margin-top: 16px; }
@media (max-width: 600px) { .conversion-note { padding: 12px; } }
</style>
