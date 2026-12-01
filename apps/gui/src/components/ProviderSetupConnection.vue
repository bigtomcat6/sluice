<script setup lang="ts">
import { computed, onBeforeUnmount, ref } from "vue";
import { PROTOCOL_META, type ConfigDocument, type ConfigProvider } from "../control/config-client";
import SegmentedControl from "./SegmentedControl.vue";

const props = defineProps<{ provider: ConfigProvider; document: ConfigDocument; existing: boolean; custom: boolean }>();
const password = defineModel<string>("password", { required: true });
const authType = defineModel<"api" | "opencode" | "env">("authType", { required: true });
const reference = defineModel<string>("reference", { required: true });
const authChanged = defineModel<boolean>("authChanged", { required: true });
const passwordInput = ref<HTMLInputElement | null>(null);
onBeforeUnmount(() => {
  // The editor can be replaced without the dialog closing. Wipe the DOM copy
  // before detaching it; ConfigEditor owns the draft used for save review.
  if (passwordInput.value) passwordInput.value.value = "";
});

const authOptions = computed(() => [
  { value: "api", label: "粘贴 key", attrs: { "data-auth": "api" } },
  { value: "opencode", label: "OpenCode 已保存的 key", attrs: { "data-auth": "opencode" } },
  ...(props.provider.auth.type === "env" ? [{ value: "env", label: "保留 Core 环境变量", attrs: { "data-auth": "env" } }] : []),
]);
const auth = computed({
  get: () => authType.value,
  set: (value: string) => {
    authType.value = value as "api" | "opencode" | "env";
    authChanged.value = true;
    password.value = "";
    reference.value = "";
  },
});
const presetBase = computed(() => props.provider.preset === null ? "" : props.document.presets.find(preset => preset.id === props.provider.preset)?.base_url ?? "");
const fixedBase = computed(() => props.provider.preset === null ? props.provider.base_url ?? "" : presetBase.value);
const protocol = computed(() => PROTOCOL_META[props.provider.protocol]);
</script>
<template>
  <section class="provider-setup-connection" aria-label="连接">
    <h3>连接</h3>
    <div class="setup-fields">
      <label class="setup-field"><span>名称</span><input v-model="provider.name" name="name" maxlength="256"></label>
      <div class="setup-field setup-credential">
        <span>凭据</span>
        <div class="setup-credential-body">
          <SegmentedControl v-model="auth" :options="authOptions" label="凭据来源" />
          <label v-if="authType === 'api'" class="setup-subfield">{{ existing ? '新 key（留空表示不改）' : 'key' }}<input ref="passwordInput" v-model="password" name="password" type="password" autocomplete="new-password" maxlength="8192"></label>
          <label v-else-if="authType === 'opencode'" class="setup-subfield">OpenCode 引用名<input v-model="reference" name="ref" maxlength="256" autocapitalize="off" autocorrect="off" spellcheck="false" @input="authChanged = true"></label>
          <p v-else class="supporting">环境变量：{{ provider.auth.env }}（原样保留；GUI 不读取值）</p>
          <p class="supporting">已保存的 key 不可读取。GUI 和 Rust 不读取 OpenCode auth.json。</p>
        </div>
      </div>
      <div v-if="!custom" class="setup-field"><span>地址</span><div class="setup-fixed-address"><code>{{ fixedBase }}</code><span class="setup-muted">固定地址 · {{ protocol.label }}</span></div></div>
      <label v-else class="setup-field"><span>地址</span><input v-model="provider.base_url" name="base_url" type="url" autocapitalize="off" autocorrect="off" spellcheck="false" :placeholder="protocol.base"></label>
    </div>
  </section>
</template>
<style scoped>
.provider-setup-connection { display: grid; gap: 12px; min-width: 0; }
.provider-setup-connection h3 { margin: 0; font-size: 13px; letter-spacing: .04em; color: var(--muted-text); }
.setup-fields { display: grid; gap: 12px; min-width: 0; }
.setup-field { display: grid; grid-template-columns: minmax(88px, 150px) minmax(0, 1fr); align-items: start; gap: 12px; min-width: 0; font-size: 13px; }
.setup-field > span:first-child { padding-top: 7px; color: var(--muted-text); }
.setup-field input { box-sizing: border-box; width: 100%; }
.setup-credential-body { display: grid; gap: 8px; min-width: 0; }
.setup-subfield { display: grid; gap: 4px; font-size: 12px; color: var(--muted-text); min-width: 0; }
.setup-fixed-address { display: flex; flex-wrap: wrap; align-items: baseline; gap: 4px 10px; min-width: 0; padding-top: 7px; }
.setup-fixed-address code { font-family: ui-monospace, "SF Mono", Menlo, Consolas, monospace; font-size: 12px; color: var(--muted-text); overflow-wrap: anywhere; }
.setup-fixed-address .setup-muted { color: var(--muted-text); font-size: 12px; }
@media (max-width: 560px) {
  .setup-field { grid-template-columns: minmax(0, 1fr); gap: 4px; }
  .setup-field > span:first-child { padding-top: 0; }
}
</style>
