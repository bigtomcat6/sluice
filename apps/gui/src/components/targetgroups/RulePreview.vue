<script setup lang="ts">
import { computed, onUnmounted, ref, shallowRef, watch } from "vue";
import { ConfigValidationError, type Schedule } from "../../control/config-client";
import type { SchedulePreview } from "../../control/routing-decode";
import type { ConditionTrace } from "../../control/condition";
import type { PolicyDraft } from "../../composables/usePolicyDraft";
import { nowInstant, whenLabel } from "../../routing/order";

// Spec §8.6: the schedule editor previews through POST routing/preview with
// subject {schedule}; only the newest request's answer is shown.
const props = defineProps<{ flow: Pick<PolicyDraft, "preview">; schedule: Schedule; at: string | null; debounce?: number; clock?: () => Date }>();
const result = shallowRef<SchedulePreview | null>(null), error = ref(""), loading = ref(false);
const now = () => props.clock?.() ?? new Date();
const key = computed(() => JSON.stringify([props.schedule, props.at]));
let timer: ReturnType<typeof setTimeout> | undefined, seq = 0, ctl: AbortController | undefined;
async function run() {
  const mine = ++seq; ctl?.abort(); ctl = new AbortController();
  try {
    const r = await props.flow.preview({ at: props.at ?? nowInstant(now()), draft: { schedules: [props.schedule] }, subject: { schedule: props.schedule.id } }, ctl.signal);
    if (mine !== seq) return;
    if (!("schedule" in r)) throw new Error("mismatched preview");
    result.value = r.schedule; error.value = ""; loading.value = false;
  } catch (e) {
    if (mine !== seq || (e as Error)?.name === "AbortError") return;
    result.value = null; loading.value = false;
    error.value = e instanceof ConfigValidationError ? `预览算不出来：${e.field} 有问题，先改好再看。` : "预览暂时算不出来（预览没有成功），不影响编辑和生效。";
  }
}
watch(key, () => { loading.value = true; clearTimeout(timer); timer = setTimeout(() => void run(), props.debounce ?? 200); }, { immediate: true });
onUnmounted(() => { clearTimeout(timer); ctl?.abort(); seq++; });
const next = computed(() => {
  const n = result.value?.next_change; if (!n) return "看不到之后的变化。";
  if (n.state === "known") return `${whenLabel(n.at!, now())} ${result.value!.active ? "离开" : "进入"}这个时段`;
  if (n.state === "none_until") return `${whenLabel(n.checked_until!, now())} 前都不会变化`;
  return "下次变化的时间暂时算不出来";
});
const flat = computed(() => { const out: ConditionTrace[] = []; const walk = (t: ConditionTrace) => { out.push(t); t.children?.forEach(walk); }; if (result.value) walk(result.value.trace); return out; });
</script>
<template>
  <section class="tg-preview" data-rule-preview aria-label="时段预览">
    <div class="tg-preview-head"><h3>预览</h3><span class="tg-badge">草稿</span></div>
    <p v-if="error" class="tg-invalid" role="alert" data-preview-error>{{ error }}</p>
    <p v-else-if="!result" role="status">正在计算预览…</p>
    <template v-else>
      <dl class="tg-facts" :class="{ stale: loading }">
        <dt>那个时刻</dt><dd data-preview-active>{{ result.active ? '在时段内' : '不在时段内' }}</dd>
        <dt>下一次变化</dt><dd data-preview-next>{{ next }}</dd>
      </dl>
      <details v-if="flat.length"><summary>查看条件判断</summary><ul class="tg-list"><li v-for="(t, i) in flat" :key="i"><code>{{ t.path }}</code>{{ t.matched ? '满足' : '不满足' }}</li></ul></details>
      <p class="tg-note">只读预览，不会修改配置。</p>
    </template>
  </section>
</template>
