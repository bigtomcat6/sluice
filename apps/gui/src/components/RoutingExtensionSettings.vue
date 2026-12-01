<script setup lang="ts">
import { computed } from "vue";
import type { RoutingExtensionController } from "../composables/useRoutingExtensions";
import CheckRow from "./CheckRow.vue";
const props = defineProps<{ controller: RoutingExtensionController; disabled?: boolean; privacyAllowed?: boolean }>();
const emit = defineEmits<{ privacy: [] }>();
const blocked = computed(() => !!props.disabled || !props.controller.available.value || !props.controller.document.value || props.controller.busy.value);
const canSave = computed(() => !blocked.value && !props.controller.validation.value && props.controller.dirty.value);
const flagsAny = computed(() => Object.entries(props.controller.flags).some(([key, value]) => key !== "version" && key !== "allocation_modes" && key !== "instance_allocation_groups" && value === true));
</script>
<template>
  <section v-if="flagsAny" class="settings-group routing-extension" aria-label="路由扩展" data-settings-routing-extension>
    <div v-if="controller.flags.first_token_timeout" class="setting-block" data-ext-first-token>
      <h2>首字超时换家</h2>
      <div class="setting-row">
        <span>首字超时换家<small>默认关闭。流式回复迟迟不出第一段内容时，改问下一个候选。</small></span>
        <CheckRow name="first_token_enabled" :model-value="controller.first.enabled" :disabled="blocked" title="启用" @update:model-value="controller.first.enabled = $event" />
      </div>
      <div class="setting-row">
        <span>等首字最多<small>正文、思考或工具调用，哪个先出都算首字。首字本来就慢的提供商（几十秒以上）请在提供商详情里勾选排除。</small></span>
        <span class="ext-field"><input v-model.number="controller.first.seconds" type="number" min="5" max="600" step="1" :disabled="blocked" aria-label="等首字最多（秒）"> 秒</span>
      </div>
      <div class="setting-row">
        <span>大请求不计时<small>输入超过这个量时预填充本来就慢，一直等。</small></span>
        <span class="ext-field">输入超过 <input v-model.number="controller.first.large_request_tokens" type="number" min="1000" max="10000000" step="10000" :disabled="blocked" aria-label="大请求阈值（tokens）"> tokens</span>
      </div>
    </div>
    <div v-if="controller.flags.patience" class="setting-block" data-ext-patience>
      <h2>候选都失败时等待重试</h2>
      <div class="setting-row">
        <span>等待重试<small>只在客户端还没收到任何内容、失败原因是临时的时候。0 表示不等。上限只算等待时间，不含每次发送；设得较高时，多次尝试的总时长可能超过客户端等响应头的期限。</small></span>
        <span class="ext-field"><input v-model="controller.draft.patience" type="number" min="0" max="240" step="1" :disabled="blocked" aria-label="候选都失败时等待重试（秒）"> 秒</span>
      </div>
    </div>
    <div v-if="controller.flags.image_describer" class="setting-block" data-ext-image>
      <h2>图片</h2>
      <div class="setting-row">
        <span>名单里没有能看图的模型时</span>
        <span class="ext-field"><select v-model="controller.draft.imageMode" :disabled="blocked" aria-label="名单里没有能看图的模型时"><option value="error">报错（现在的做法）</option><option value="note">换成一句文字说明</option><option value="describe">用视觉模型转述成文字</option></select></span>
      </div>
      <div v-if="controller.draft.imageMode === 'describe'" class="setting-row">
        <span>转述用的模型<small>只列能看图的提供商和模型。</small></span>
        <span class="ext-field"><select v-model="controller.draft.describerKey" :disabled="blocked || !controller.describerOptions.value.length" aria-label="转述用的模型"><option value="" disabled>选择能看图的模型…</option><option v-for="option in controller.describerOptions.value" :key="option.key" :value="option.key">{{ option.label }}</option></select></span>
      </div>
      <p class="supporting" :class="{ warning: controller.draft.imageMode === 'describe' && !privacyAllowed }" data-ext-image-privacy>图片会发给转述模型的提供商。需要先在隐私里打开「允许未经内容识别的媒体和文件输入」。<button v-if="!privacyAllowed" type="button" class="text-button" @click="emit('privacy')">去隐私设置</button></p>
    </div>
    <div v-if="controller.flags.cost" class="setting-block" data-ext-cost>
      <h2>费用</h2>
      <div class="setting-row">
        <span>人民币汇率<small>只用于把人民币标价换成美元，界面只显示美元。</small></span>
        <span class="ext-field">1 美元 = <input v-model="controller.draft.cnyPerUsd" type="number" min="0.1" max="100" step="0.01" :disabled="blocked" aria-label="人民币汇率"> 元</span>
      </div>
    </div>
    <p v-if="controller.validation.value" class="warning" role="status" data-ext-invalid>{{ controller.validation.value }}</p>
    <p v-if="controller.status.value" :class="{ warning: controller.statusError.value }" role="status" data-ext-status>{{ controller.status.value }}</p>
    <div class="ext-actions"><button type="button" data-ext-save :disabled="!canSave" @click="controller.save()">{{ controller.busy.value ? "保存中…" : "保存路由扩展设置" }}</button></div>
  </section>
</template>
<style scoped>
.routing-extension { display: grid; gap: 14px; }
.setting-block { display: grid; gap: 2px; padding-top: 12px; border-top: 1px solid var(--border); }
.setting-block:first-child { padding-top: 0; border-top: 0; }
.setting-block h2 { margin: 0 0 6px; font-size: 13px; }
.ext-field { display: inline-flex; align-items: center; gap: 6px; flex: none; }
.ext-field input { width: 104px; padding: 7px 9px; }
.supporting { margin: 8px 0 0; color: var(--muted-text); font-size: 11px; line-height: 1.6; }
.warning { color: var(--warning); }
.ext-actions { display: flex; justify-content: flex-end; }
@media (max-width: 759px) { .ext-field { width: 100%; justify-content: flex-end; } }
</style>
