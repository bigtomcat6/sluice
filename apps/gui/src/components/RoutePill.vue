<script setup lang="ts">
import { computed } from "vue";
import { brandName, levelNames, levelShort } from "../routepure";
import type { ConfigModel, Thinking } from "../control/config-client";
import BrandLogo from "./BrandLogo.vue";
import StatusTag from "./StatusTag.vue";
// Target badges (spec §8.1): pin, the primary is cooling, a preferred
// candidate was skipped; `count` is the list length, `bad` unsupported items.
export interface PillBadges { pin?: boolean; cooling?: boolean; unavailable?: boolean; count?: number; bad?: number }
const props = defineProps<{ route: string; kind: "route" | "model" | "target"; title: string; label: string; tip: string; model?: ConfigModel; thinking?: { level: Thinking; source: string }; disabled: boolean; changed?: boolean; bad?: boolean; empty?: boolean; peak?: boolean; group?: boolean; groupBadge?: { id: string; name: string }; service?: { id: string; name?: string; preset?: string | null; base_url?: string }; badges?: PillBadges; tab?: boolean; selected?: boolean }>();
const emit = defineEmits<{ main: [] }>();
const brand = computed(() => props.model ? brandName(props.model) : null);
</script>
<template>
  <div class="cell"><div class="pill" :class="{ changed, bad, empty, selected }" :title="tip">
    <button class="main" :data-route="route" :data-card="kind" type="button" :role="tab ? 'tab' : undefined" :aria-selected="tab ? !!selected : undefined" :disabled="disabled" :aria-label="label" @click="emit('main')">
      <BrandLogo v-if="model" class="logo" type="model" :id="model.id" :name="model.name" /><span v-else-if="service" class="logo-wrap" :class="{ 'has-group': groupBadge }"><BrandLogo class="logo" type="service" :id="service.id" :name="service.name" :preset="service.preset" :base-url="service.base_url" /><span v-if="groupBadge" class="group-corner" :data-group-corner="groupBadge.id" aria-hidden="true"><svg viewBox="0 0 20 20"><rect x="3" y="5" width="10" height="10" rx="2" fill="none" stroke="currentColor" stroke-width="1.6"/><path d="M7 3h8a2 2 0 0 1 2 2v8" fill="none" stroke="currentColor" stroke-width="1.6"/></svg></span></span><span v-if="group" class="group-icon" aria-hidden="true"><svg viewBox="0 0 20 20"><rect x="3" y="5" width="10" height="10" rx="2" fill="none" stroke="currentColor" stroke-width="1.6"/><path d="M7 3h8a2 2 0 0 1 2 2v8" fill="none" stroke="currentColor" stroke-width="1.6"/></svg></span><span class="t" :class="{ mono: kind === 'route' }">{{ brand?.short ?? title }}</span>
      <span v-if="peak" class="pk" title="高峰时段，价格是低峰的两倍" aria-label="高峰时段，价格是低峰的两倍"><svg viewBox="0 0 16 16" aria-hidden="true"><path d="M2 11.5l4-4 3 3 5-5.5M10 5h4v4" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round"/></svg></span>
      <span v-if="thinking" class="end"><StatusTag class="thb" :tone="thinking.level === 'follow' ? 'muted' : 'neutral'" :title="`思考程度：${levelNames[thinking.level]}（${thinking.source}）`"><svg viewBox="0 0 16 16" aria-hidden="true"><path d="M6 13.5h4M6.5 11.5h3M8 2a4 4 0 0 0-2.4 7.2c.5.4.9 1 .9 1.8h3c0-.8.4-1.4.9-1.8A4 4 0 0 0 8 2z" fill="none" stroke="currentColor" stroke-width="1.5" stroke-linecap="round"/></svg>{{ levelShort[thinking.level] }}</StatusTag></span>
      <span v-else-if="badges" class="end" data-badges>
        <span v-if="badges.pin" class="bdg pin" data-badge="pin"><svg viewBox="0 0 16 16" aria-hidden="true"><path d="M5.5 2h5M6.5 2l-.5 4.5L3.5 9h9L10 6.5 9.5 2M8 9v5" fill="none" stroke="currentColor" stroke-width="1.6" stroke-linecap="round" stroke-linejoin="round"/></svg>置顶</span>
        <span v-if="badges.cooling" class="bdg warn" data-badge="cooling">冷却</span>
        <span v-if="badges.unavailable" class="bdg warn" data-badge="unavailable">首选不可用</span>
        <span v-if="badges.bad" class="bdg bad" data-badge="bad">{{ badges.bad }} 项不支持</span>
        <span v-if="(badges.count ?? 0) > 1" class="bdg count" data-badge="count" :aria-label="`名单 ${badges.count} 项`"><svg viewBox="0 0 16 16" aria-hidden="true"><path d="M5.5 4h8M5.5 8h8M5.5 12h8M2.5 4h.01M2.5 8h.01M2.5 12h.01" fill="none" stroke="currentColor" stroke-width="1.7" stroke-linecap="round"/></svg>{{ badges.count }}</span>
      </span>
    </button>
  </div><slot /></div>
</template>
