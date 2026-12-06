<script setup lang="ts">
import { computed, nextTick, onMounted, onUnmounted, ref, watch } from "vue";
import RouteRow from "../components/RouteRow.vue";
import RouteSpotlight, { type SpotlightTarget } from "../components/RouteSpotlight.vue";
import type { ConfigDocument } from "../control/config-client";
import type { useRouteDraft } from "../composables/useRouteDraft";
import type { RouteProtocolProjection } from "../transport/opencode-config";
import ConversionNote from "../components/routing/ConversionNote.vue";
import { conversionDigest, conversionRead, markConversionRead } from "../routing/conversion";
import { browserStorage, type StorageLike } from "../targetgroups/storage";
import "../route-pipeline.css";
const props = defineProps<{ document: ConfigDocument | null; flow: ReturnType<typeof useRouteDraft>; disabled: boolean; blockedReason: string; canStart: boolean; storage?: StorageLike; routeProtocols?: readonly RouteProtocolProjection[] | null }>();
const emit = defineEmits<{ integrate: []; start: []; navigate: [page: "模型" | "提供商"] }>();
const { edit, busy, local, created } = props.flow;
const now = ref(Date.now()), peakOpen = ref(false), editing = computed(() => !!edit.value);
const spotlight = ref<SpotlightTarget | null>(null);
function setSpotlight(owner: string, target: SpotlightTarget) {
  if (edit.value && (edit.value.region === "new" ? owner === "new" : edit.value.id === owner)) spotlight.value = target;
}
watch(() => edit.value ? `${edit.value.region}:${edit.value.id}` : "", () => { spotlight.value = null; }, { flush: "sync" });
let interval: ReturnType<typeof setInterval> | undefined;
function clock() { clearInterval(interval); if (!document.hidden) { now.value = Date.now(); interval = setInterval(() => { now.value = Date.now(); }, peakOpen.value ? 1000 : 30000); } }
watch(peakOpen, clock);
let newOpener: HTMLElement | null = null;
function startNew(event: MouseEvent) { if (!props.disabled && props.flow.open("new", "new")) newOpener = event.currentTarget as HTMLElement; }
watch(() => edit.value?.region, (region, previous) => {
  if (previous !== "new" || region === "new") return;
  const opener = newOpener; newOpener = null;
  void nextTick(() => { if (!edit.value && opener?.isConnected && !opener.closest("[inert]")) opener.focus(); });
});
onMounted(() => { document.addEventListener("visibilitychange", clock); clock(); });
// Spec §4.3: the conversion report opens by itself once per report text.
const conversionOpen = ref(false), storage = props.storage ?? browserStorage();
let conversionTicket = 0;
watch(() => props.document?.conversionText, async text => {
  const ticket = ++conversionTicket;
  if (!text) return;
  let digest: string;
  try { digest = await conversionDigest(text); } catch { return; }
  if (ticket !== conversionTicket || conversionRead(storage, digest)) return;
  markConversionRead(storage, digest); conversionOpen.value = true;
}, { immediate: true });
onUnmounted(() => { document.removeEventListener("visibilitychange", clock); clearInterval(interval); });
</script>
<template>
  <section class="routes-page" aria-label="路由">
    <p v-if="!editing && flow.message.value" role="status">{{ flow.message.value }}</p>
    <header class="head" :inert="editing || undefined"><div><h1>路由</h1><p class="lede">每条路由是 OpenCode 里 sluice 下的一个模型。</p></div><div class="head-btns"><button class="primary-action" :class="{ 'has-stash': !!local.stash.new }" data-new-route :title="local.stash.new ? '有一份暂存的新路由，点这里接着填' : undefined" :disabled="disabled" @click="startNew">新建路由</button><button :disabled="disabled" @click="emit('integrate')">接入 OpenCode</button><button v-if="document?.conversion" data-conversion-open @click="conversionOpen = true">查看转换说明</button></div></header>
    <div :inert="editing || undefined"><p v-if="blockedReason" role="status">{{ blockedReason }} <button v-if="canStart" :disabled="disabled && !canStart" @click="emit('start')">启动</button></p><div v-if="created" class="notice" role="status"><b>要在 OpenCode 里用 {{ created }}，还差三步：</b><ol><li>复制接入片段，合并进 opencode.json（sluice 下会多出 {{ created }} 这个模型）。</li><li>把要用它的 agent（一个或多个）绑到 <code>sluice/{{ created }}</code>。</li><li>重启一次 OpenCode。</li></ol><div class="btnrow"><button class="primary-action" :disabled="disabled" @click="emit('integrate')">接入 OpenCode</button><button @click="created = ''">知道了</button></div></div><div v-if="document && !document.links.length" class="empty-state"><p>还没有路由</p><template v-if="!document.models.length || !document.providers.length"><p>先保存模型和提供商，再新建路由。</p><button @click="emit('navigate', '模型')">模型页</button> <button @click="emit('navigate', '提供商')">提供商页</button></template><button v-else class="primary-action" :disabled="disabled" @click="startNew">新建路由</button></div></div>
    <div v-if="document" class="rows"><div class="cols" aria-hidden="true" :inert="editing || undefined"><span>路由</span><span></span><div class="cols-r"><span>模型</span><span></span><span>目标</span></div></div><RouteRow v-for="route in document.links" :key="route.id" :route="route" :document="document" :flow="flow" :disabled="disabled" :now="now" :route-protocols="routeProtocols" @peak-visible="peakOpen = $event" @spotlight="setSpotlight(route.id, $event)" /><RouteRow v-if="edit?.region === 'new'" key="new" :document="document" :flow="flow" :disabled="disabled" :now="now" :route-protocols="routeProtocols" @peak-visible="peakOpen = $event" @spotlight="setSpotlight('new', $event)" /></div>
 <RouteSpotlight v-if="editing && spotlight" :target="spotlight" />
    <ConversionNote v-if="conversionOpen && document?.conversion && !editing" :report="document.conversion" :document="document" @close="conversionOpen = false" />
    <div v-if="editing && edit?.region !== 'switch'" data-route-overlay class="route-mask" :aria-hidden="true" @click="!busy && flow.exit()"></div>
  </section>
</template>
