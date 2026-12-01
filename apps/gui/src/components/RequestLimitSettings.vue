<script setup lang="ts">
import { computed } from "vue";
import { REQUEST_LIMIT_DEFAULT, type RequestLimitController } from "../composables/useRequestLimit";
import CheckRow from "./CheckRow.vue";
import StatusTag from "./StatusTag.vue";
const props = defineProps<{ controller: RequestLimitController; disabled?: boolean }>();
const blocked = computed(() => !!props.disabled || !props.controller.available.value || !props.controller.document.value || props.controller.busy.value);
const canSave = computed(() => !blocked.value && !props.controller.validation.value && !!props.controller.dirty.value);
</script>
<template>
  <section class="settings-group request-limit" aria-label="请求" data-settings-request>
    <h2>请求 <StatusTag class="request-limit-trial" data-request-limit-trial>试用</StatusTag></h2>
    <div class="setting-row">
      <span id="request-limit-label">同时处理的请求上限<small>默认 {{ REQUEST_LIMIT_DEFAULT }}；当前生效 <b data-request-limit-effective>{{ controller.effective.value ?? "未知" }}</b></small></span>
      <span class="request-limit-field">
        <input id="request-limit-input" name="max_concurrent_requests" type="number" min="1" max="128" step="1" inputmode="numeric"
          :value="controller.input.value" :disabled="blocked" :aria-invalid="controller.validation.value ? 'true' : undefined"
          aria-labelledby="request-limit-label" aria-describedby="request-limit-note" @input="controller.setInput(($event.target as HTMLInputElement).value)">
        <button type="button" data-request-limit-save :disabled="!canSave" @click="controller.save()">{{ controller.busy.value ? "保存中…" : "保存" }}</button>
      </span>
    </div>
    <p id="request-limit-note" class="supporting">超过时排队，最多等 60 秒；保存后立即生效，调低上限不会中断正在跑的请求。</p>
    <div class="setting-row">
      <span id="request-exclusive-label">同一上游只允许一个账号<small>默认关闭；当前生效 <b data-request-exclusive-effective>{{ controller.effectiveExclusive.value ? "开" : "关" }}</b>。按协议、域名和端口区分上游，不按路径；只限制代理推理</small></span>
      <span class="request-limit-field">
        <CheckRow id="request-exclusive-input" name="upstream_account_exclusive" data-request-exclusive-input title="启用"
          :model-value="controller.exclusive.value" :disabled="blocked" aria-labelledby="request-exclusive-label" aria-describedby="request-exclusive-note"
          @update:model-value="controller.setExclusive" />
        <button type="button" data-request-exclusive-save :disabled="!canSave" @click="controller.save()">{{ controller.busy.value ? "保存中…" : "保存" }}</button>
      </span>
    </div>
    <p id="request-exclusive-note" class="supporting">新请求沿用正在通信的账号，同账号仍可并发；若有请求排队等待切换账号且目标并发和速率允许，之后到达的同账号请求会按普通容量规则排队等待，所有通信结束后才可切换账号，等待切换不会延长原有等待预算。热开启不会终止在途请求，会等待旧通信收敛；其他上游互不影响。</p>
    <p v-if="controller.hint.value" class="supporting" data-request-limit-hint>{{ controller.hint.value }}</p>
    <p v-if="controller.validation.value" class="warning" role="status" data-request-limit-invalid>{{ controller.validation.value }}</p>
    <p v-if="controller.sumWarning.value" class="warning" role="status" data-request-limit-sum>{{ controller.sumWarning.value }}</p>
    <p v-if="controller.status.value" :class="{ warning: controller.statusError.value }" role="status" data-request-limit-status>{{ controller.status.value }}</p>
  </section>
</template>
<style scoped>
.request-limit .setting-row { align-items: flex-start; }
.request-limit-field { display: flex; align-items: center; gap: 8px; flex: none; }
.request-limit-field input { width: 96px; padding: 7px 9px; }
.request-limit-field .check-row { flex: none; margin: 0; }
.request-limit .supporting, .request-limit .warning { margin: 8px 0 0; overflow-wrap: anywhere; }
.request-limit-trial { margin-left: 6px; vertical-align: 1px; }
@media (max-width: 759px) { .request-limit-field { width: 100%; justify-content: flex-end; } }
</style>
