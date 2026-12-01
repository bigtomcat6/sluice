<script setup lang="ts">
import { computed, onUnmounted, ref, watch } from "vue";
import type { FetchLike } from "../control/api/client";
import type { QuotaReport } from "../control/quota-client";
import { useProviderQuota } from "../composables/useProviderQuota";

// No markup: one quota poller per provider, shared by all of that provider's live cards.
const props = defineProps<{ provider: string; revision: string; epoch: string; connected: boolean; baseUrl: string; fetch: FetchLike; open: (url: string) => Promise<void> }>();
const emit = defineEmits<{ report: [provider: string, report: QuotaReport | null] }>();
const model = useProviderQuota(computed(() => ({ provider: props.provider, revision: props.revision, epoch: props.epoch, connected: props.connected, baseURL: props.baseUrl })), props.fetch, props.open, ref(false));
watch(() => model.openDesign.value ? model.openDesignVisible.value : model.visible.value, report => emit("report", props.provider, report), { immediate: true });
onUnmounted(() => emit("report", props.provider, null));
</script>
<template><!-- --></template>
