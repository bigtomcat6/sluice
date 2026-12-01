<script setup lang="ts">
import { computed, onMounted, onUnmounted, ref, watch } from "vue";
import NavigationIcon from "./NavigationIcon.vue";
import { formatMemory } from "../control/process-client";
import type { Light } from "../composables/useServices";

const props = defineProps<{
  lights: Light[];
  sentences: string[];
  coreMemory: number | null;
  privacyRunning: boolean;
  privacyMemory: number | null;
  current?: boolean;
  disabled?: boolean;
  collapsed?: boolean;
}>();
const emit = defineEmits<{ open: [] }>();
const popoverID = "service-status-popover";
const root = ref<HTMLElement | null>(null);
const expanded = ref(false);
const suppressed = ref(false);
const popoverStyle = ref<Record<string, string>>({});
const popoverPanelStyle = ref<Record<string, string>>({});
let anchorObserver: ResizeObserver | null = null;

const worst = computed<Light["color"]>(() => {
  const rank: Record<Light["color"], number> = { red: 0, yellow: 1, green: 2, gray: 3 };
  return props.lights.reduce<Light["color"]>((value, light) => rank[light.color] < rank[value] ? light.color : value, "gray");
});

const detailRows = computed(() => {
  const names = ["Core", "提供商", "OpenCode"];
  const icons = ["core", "提供商", "应用连接"];
  const rows = props.lights.map((light, index) => ({
    key: light.label,
    name: names[index] ?? light.label,
    icon: icons[index] ?? "core",
    state: light.reason,
    color: light.color,
    value: light.label === "Core" ? `运存 ${formatMemory(props.coreMemory)}` : undefined,
  }));
  if (props.privacyRunning) {
    rows.push({ key: "privacy", name: "脱敏模型", icon: "脱敏", state: "运行中", color: "green", value: `运存 ${formatMemory(props.privacyMemory)}` });
  }
  return rows;
});
const description = computed(() => {
  const parts = props.lights.map(light => light.reason);
  parts.push(`Core 运存 ${formatMemory(props.coreMemory)}`);
  if (props.privacyRunning) parts.push(`脱敏模型 运存 ${formatMemory(props.privacyMemory)}`);
  return `服务：${parts.join("；")}`;
});

function placePopover() {
  const entry = root.value?.querySelector<HTMLElement>("[data-services-entry]");
  if (!entry) return;
  const rect = entry.getBoundingClientRect();
  const gap = 8;
  const left = rect.right;
  const bottom = Math.max(8, window.innerHeight - rect.bottom);
  const width = Math.max(0, Math.min(340, window.innerWidth - rect.right - gap * 2));
  const height = Math.max(0, Math.min(window.innerHeight - 16, rect.bottom - 8));
  popoverStyle.value = { left: `${left}px`, bottom: `${bottom}px`, maxWidth: `${width + gap}px` };
  popoverPanelStyle.value = { maxHeight: `${height}px` };
}
function stopFollowingEntry() {
  anchorObserver?.disconnect();
  anchorObserver = null;
}
function followEntry() {
  const entry = root.value?.querySelector<HTMLElement>("[data-services-entry]");
  if (!entry || typeof ResizeObserver === "undefined") return;
  stopFollowingEntry();
  anchorObserver = new ResizeObserver(() => { if (expanded.value) placePopover(); });
  anchorObserver.observe(entry);
}
function open() {
  if (suppressed.value) return;
  placePopover();
  expanded.value = true;
  followEntry();
}
function closeDetails() { expanded.value = false; stopFollowingEntry(); }
function closeSession() { closeDetails(); suppressed.value = true; }
function leave() { closeDetails(); suppressed.value = false; }
function focusOut(event: FocusEvent) {
  const next = event.relatedTarget as Node | null;
  if (next && root.value?.contains(next)) return;
  leave();
}
function click() { if (props.disabled) return; closeDetails(); emit("open"); }
function escape(event: KeyboardEvent) {
  if (event.key !== "Escape" || !expanded.value) return;
  event.preventDefault();
  event.stopPropagation();
  closeSession();
}
watch(() => props.disabled, value => { if (value) { closeDetails(); suppressed.value = false; } });
watch(() => props.collapsed, () => { if (expanded.value) placePopover(); }, { flush: "post" });
onMounted(() => document.addEventListener("keydown", escape));
onUnmounted(() => { document.removeEventListener("keydown", escape); stopFollowingEntry(); });
</script>

<template>
  <div ref="root" class="service-status" :data-worst="worst" :data-collapsed="collapsed || undefined" @mouseenter="open" @mouseleave="leave" @focusin="open" @focusout="focusOut">
    <button
      data-services-entry
      type="button"
      :aria-current="current ? 'page' : undefined"
      :aria-label="description"
      :aria-expanded="expanded"
      :aria-controls="expanded ? popoverID : undefined"
      :aria-describedby="expanded ? popoverID : undefined"
      :disabled="disabled"
      @click="click"
    >
      <span class="service-icon-cell">
        <NavigationIcon name="status" />
        <i class="service-dot" aria-hidden="true"></i>
      </span>
      <span class="service-text">
        <span class="service-lights">
          <span v-for="(light, index) in lights" :key="light.label" role="status" aria-live="polite" :title="light.reason" :aria-label="light.reason" class="service-light">
            <i :data-light="light.label" :data-color="light.color" aria-hidden="true"></i>
            <span class="visually-hidden">{{ light.mark }} {{ sentences[index] }}</span>
          </span>
        </span>
        <span class="service-resource" data-service-core-memory :title="`Core 运存 ${formatMemory(coreMemory)}`" :aria-label="`Core 运存 ${formatMemory(coreMemory)}`">
          <NavigationIcon name="core" />
          <span>{{ formatMemory(coreMemory) }}</span>
        </span>
        <span v-if="privacyRunning" class="service-resource" data-service-privacy-memory :title="`脱敏模型运存 ${formatMemory(privacyMemory)}`" :aria-label="`脱敏模型运存 ${formatMemory(privacyMemory)}`">
          <NavigationIcon name="脱敏" />
          <span>{{ formatMemory(privacyMemory) }}</span>
        </span>
      </span>
    </button>
    <div v-if="expanded" :id="popoverID" class="service-popover" role="tooltip" :style="popoverStyle">
      <div class="service-popover-panel" :style="popoverPanelStyle">
        <span v-for="row in detailRows" :key="row.key" class="service-popover-row" :data-tone="row.color">
          <NavigationIcon :name="row.icon" />
          <b>{{ row.name }}</b>
          <span class="service-popover-state">{{ row.state }}</span>
          <span v-if="row.value" class="service-popover-value">{{ row.value }}</span>
        </span>
      </div>
    </div>
  </div>
</template>
