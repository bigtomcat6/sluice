<script setup lang="ts">
import { computed, onUnmounted, ref, watch } from "vue";
import { PRIVACY_CLEANUP_WARNING, type PrivacyController } from "../composables/usePrivacy";
import type { PrivacyModelEngine } from "../control/privacy-decode";
import PrivacyPreview from "./PrivacyPreview.vue";
import PrivacyModel from "./PrivacyModel.vue";
import CheckRow from "./CheckRow.vue";
const props = defineProps<{ controller: PrivacyController; visible: boolean; disabled?: boolean }>();
const { document, draft, baseRevision, busy, loading, connected, unsupported, dirty, message } = props.controller;
watch(() => props.visible, value => props.controller.setVisible(value), { immediate: true, flush: "sync" });
onUnmounted(() => props.controller.setVisible(false));
const categoryLabels = { ssn: "社会保障号", passport: "护照", iban: "国际银行账号", birthday: "生日", mac: "MAC 地址", serial: "序列号", home: "主目录", userhost: "用户与主机", ip: "IP 地址", bucket: "存储桶" };
function lines(field: "words" | "allow" | "unmasked_providers") {
  // Preserve the user's trailing newline while editing, without sending blank entries.
  const input = ref("");
  watch(draft, value => { input.value = value?.[field].join("\n") ?? ""; }, { immediate: true, flush: "sync" });
  onUnmounted(() => { input.value = ""; });
  return computed({ get: () => input.value, set: (value: string) => { input.value = value; if (draft.value) draft.value[field] = value.split("\n").filter(s => s.trim()); } });
}
const words = lines("words"), allow = lines("allow"), providers = lines("unmasked_providers");
const actionKind = ref(""), rotateConfirmed = ref(false);
// The response's top-level model always equals models[settings.model_id];
// before saving, the draft's selection is what the warning is about.
const selectedModel = computed(() => document.value?.models[draft.value?.model_id ?? document.value.settings.model_id]);
// The engine switch is rendered only for this exact document's wire ack and
// host capability. A saved "ort" value is still preserved on other hosts, but
// it is never treated as an enable signal there.
const engineSupported = computed(() => document.value?.privacy_wire_version === 1 && document.value.model_engine_ort_supported === true);
const engine = computed<PrivacyModelEngine>({
  get: () => draft.value?.model_engine ?? "go",
  set: value => { if (draft.value) draft.value.model_engine = value === "ort" ? "ort" : "go"; },
});
watch(document, value => { if (!value) { actionKind.value = ""; rotateConfirmed.value = false; } });
const summaryPersonal = computed(() => {
  const d = draft.value;
  if (!d?.personal) return "未开启";
  const on = Object.keys(categoryLabels).filter(id => d.categories[id] ?? document.value?.categories.find(c => c.id === id)?.default_on ?? false).length;
  return `已开启 ${on} 类`;
});
const summaryWords = computed(() => {
  const d = draft.value;
  return d ? `${d.words.length} 个词 · ${d.rules.length} 条规则` : "";
});
const summaryAllow = computed(() => {
  const d = draft.value;
  return d ? `${d.allow.length} 个白名单 · ${d.unmasked_providers.length} 个例外` : "";
});
function addAction() { const kind = actionKind.value.trim(); if (draft.value && /^[A-Z][A-Z0-9_]{0,23}$/.test(kind)) { draft.value.actions[kind] = "mask"; actionKind.value = ""; } }
function setCategory(id: string, event: Event) { if (draft.value) draft.value.categories[id] = (event.target as HTMLInputElement).checked; }
</script>
<template>
  <section v-if="visible" class="settings-group privacy-settings" aria-label="隐私脱敏">
    <h2>隐私脱敏</h2>
    <p v-if="!connected" role="status">未连接 Core，无法判断隐私策略；这不代表脱敏已关闭。</p>
    <p v-else-if="unsupported" role="status">需要升级 Core 才能使用隐私脱敏。</p>
    <p v-if="message" role="status">{{ message }}</p>
    <button v-if="connected && (message || (document && baseRevision !== document.revision))" type="button" :disabled="disabled || loading" data-privacy-refresh @click="controller.reload()">重新读取</button>
    <template v-if="document">
      <p v-if="!draft" class="warning" role="status">草稿不可用，请重新读取。</p>
      <p v-if="draft && baseRevision !== document.revision" class="warning" role="status">设置已在别处更新。保存不会静默覆盖新设置；重新读取会放弃当前草稿。</p>
      <p v-if="document.warning_code === 'privacy_cleanup_pending'" class="inline-notice warning" role="status">{{ PRIVACY_CLEANUP_WARNING }}</p>
      <p v-if="!document.available" class="inline-notice warning" role="alert">隐私配置实际不可用，请显式修复。仅保存设置会保留原密钥；密钥损坏时需要单独修复。</p>
      <form v-if="draft" @submit.prevent="!disabled && controller.save()"><fieldset :disabled="disabled || busy || loading">
        <CheckRow v-model="draft.enabled" name="privacy-enabled" title="启用隐私脱敏" />
        <CheckRow v-model="draft.allow_opaque_media" name="privacy-allow-opaque-media" title="允许媒体和文件输入（试用）" />
        <p class="warning" data-privacy-media-warning>允许未经内容识别的媒体和文件输入（试用）。媒体内容及 URL 签名参数不会进行敏感识别；普通文本仍按当前隐私策略处理。媒体请求不保存可回看的完整外发正文。是否支持由接口决定；模型视觉能力未经验证。</p>
        <fieldset class="privacy-policy" :disabled="!draft.enabled" data-privacy-policy><legend>检测内容</legend>
        <CheckRow v-model="draft.secrets" name="privacy-secrets" title="密钥、Token、密码和私钥" />
        <details class="advanced" data-privacy-group="personal"><summary>个人信息 <small>{{ summaryPersonal }}</small></summary>
          <CheckRow v-model="draft.personal" name="privacy-personal" title="检测个人信息" />
          <div class="privacy-categories"><CheckRow v-for="(label, id) in categoryLabels" :key="id" :name="`privacy-category-${id}`" :model-value="draft.categories[id] ?? document.categories.find(c => c.id === id)?.default_on ?? false" :title="label" @change="setCategory(id, $event)" /></div>
        </details>
        <details class="advanced" data-privacy-group="words"><summary>敏感词和规则 <small>{{ summaryWords }}</small></summary>
          <label>自定义敏感词（每行一项）<textarea v-model="words" name="privacy-words" rows="3" autocapitalize="off" autocorrect="off" :spellcheck="false" /><small v-if="draft.words.length" class="supporting">{{ draft.words.length }} / 200 项，每项最多 256 字节</small></label>
          <CheckRow v-model="draft.words_any_case" name="privacy-words-any-case" title="忽略大小写" />
          <h3>自定义规则 <small class="supporting">{{ draft.rules.length }} / 32 条</small></h3>
          <div v-for="(rule, index) in draft.rules" :key="index" class="privacy-rule">
            <label>类型（大写 ASCII，最多 24 字符）<input v-model="rule.kind" :name="`privacy-rule-kind-${index}`" maxlength="24" autocapitalize="off" autocorrect="off" :spellcheck="false"></label>
            <label>匹配方式<select :value="rule.prefix === undefined ? 'regex' : 'prefix'" :aria-label="`规则 ${index + 1} 匹配方式`" @change="draft.rules[index] = ($event.target as HTMLSelectElement).value === 'prefix' ? { kind: rule.kind, prefix: '' } : { kind: rule.kind, regex: '' }"><option value="prefix">前缀（3–64 字节）</option><option value="regex">RE2（最多 300 字节，不能匹配空串）</option></select></label>
            <label v-if="rule.prefix !== undefined">前缀<input v-model="rule.prefix" :name="`privacy-rule-prefix-${index}`" maxlength="64" autocapitalize="off" autocorrect="off" :spellcheck="false"></label>
            <label v-else>RE2 正则<input v-model="rule.regex" :name="`privacy-rule-regex-${index}`" maxlength="300" autocapitalize="off" autocorrect="off" :spellcheck="false"></label>
            <button type="button" :aria-label="`移除规则 ${index + 1}`" @click="draft.rules.splice(index, 1)">移除规则</button>
          </div>
          <button type="button" :disabled="draft.rules.length >= 32" @click="draft.rules.push({ kind: 'CUSTOM', prefix: '' })">添加规则</button>
          <h3>命中动作</h3>
          <p class="supporting">未设置的类型默认替换。替换：改写后发送；警告：原样发送并记录；阻止：不发送整次请求。</p>
          <div v-for="(_, kind) in draft.actions" :key="kind" class="privacy-action"><label>{{ kind }}<select v-model="draft.actions[kind]" :aria-label="`${kind} 动作`"><option value="mask">替换</option><option value="warn">警告（原样发送）</option><option value="block">阻止</option></select></label><button type="button" :aria-label="`移除 ${kind} 动作`" @click="delete draft.actions[kind]">恢复默认</button></div>
          <label>动作类型<input v-model="actionKind" name="privacy-action-kind" maxlength="24" placeholder="例如 TOKEN" autocapitalize="off" autocorrect="off" :spellcheck="false"></label><button type="button" @click="addAction">添加动作</button>
        </details>
        <details class="advanced" data-privacy-group="allow"><summary>白名单和例外 <small>{{ summaryAllow }}</small></summary>
          <label>白名单（完整值，忽略大小写；每行一项）<textarea v-model="allow" name="privacy-allow" rows="3" autocapitalize="off" autocorrect="off" :spellcheck="false" /><small v-if="draft.allow.length" class="supporting">{{ draft.allow.length }} / 200 项，每项最多 256 字节</small></label>
          <p class="supporting">敏感词、规则和白名单保存后写入 Core 的私有设置文件。白名单优先于所有检测来源。</p>
          <CheckRow v-model="draft.preserve_format" name="privacy-preserve-format" title="保留格式（密钥使用稳定的同格式替代值）" />
          <label>本机或局域网 AI 服务例外（每行一个 AI 服务 ID）<textarea v-model="providers" name="privacy-unmasked-providers" rows="2" autocapitalize="off" autocorrect="off" :spellcheck="false" /></label>
          <p class="supporting">每次请求都会验证实际地址，只允许 localhost、.local、回环或私有 IP。局域网服务仍可能自行转发内容。</p>
        </details>
        <CheckRow v-model="draft.model_enabled" name="privacy-model-enabled" :disabled="!selectedModel?.installed && !draft.model_enabled" title="启用本地模型检测（安装后需要手动开启）" />
        <p v-if="draft.model_enabled && (!selectedModel?.installed || selectedModel.error_code)" class="warning">选中的模型不可用时会阻止发送，不会跳过模型、自动下载或切换模型。</p>
        <div v-if="engineSupported" class="privacy-engine" data-privacy-model-engine>
          <label>本地模型执行引擎<select v-model="engine" name="privacy-model-engine"><option value="ort">ORT CPU（默认）</option><option value="go">Go</option></select></label>
          <p class="supporting">切换只影响后续请求。ORT 使用独立辅助进程；实际线程数由本机核心数限制。线程数偏好即使切回 Go 也会保留。</p>
        </div>
        <p v-else class="supporting" data-privacy-model-engine-go-only>当前平台只使用 Go 检测引擎。</p>
      </fieldset>
        <div v-if="dirty || !document.available" class="privacy-save-bar" data-privacy-save-bar>
          <span>{{ document.available ? '有未保存的修改' : '设置需要修复' }}</span>
          <button v-if="dirty" type="button" data-privacy-discard @click="controller.reload()">放弃</button>
          <button class="primary-action" type="submit">{{ document.available ? '保存' : '修复设置（保留密钥）' }}</button>
        </div>
      </fieldset></form>
      <section v-if="!document.available" class="advanced"><h3>单独修复密钥</h3><p class="warning">修复密钥可能再次轮换密钥，旧替代值可能无法还原。请先确认。</p><CheckRow v-model="rotateConfirmed" name="privacy-repair-confirm" title="我确认可能再次轮换密钥" /><button :disabled="disabled || !draft || !rotateConfirmed || busy || loading" @click="!disabled && controller.save(true)">修复并轮换密钥</button></section>
      <p class="supporting">只处理协议允许的文本，协议结构、JSON Schema 和签名内容不会被改写。不能保证识别所有秘密。</p>
      <PrivacyPreview v-if="draft" :controller="controller" :visible="visible" :disabled="disabled" />
      <PrivacyModel :controller="controller" :visible="visible" :disabled="disabled" />
    </template>
  </section>
</template>
<style scoped>
.privacy-settings { margin-block: 0; padding-block: 0; border-block: 0; }
.privacy-policy { margin: 14px 0; padding: 0; border: 0; }
.privacy-policy legend { padding: 0; margin-bottom: 4px; color: var(--muted-text); font-size: 12px; font-weight: 600; }
.privacy-policy:disabled { opacity: .6; }
.privacy-policy summary small { color: var(--muted-text); font-weight: 400; }
.privacy-policy h3 { margin: 16px 0 8px; font-size: 13px; }
.privacy-engine { display: grid; gap: 6px; margin: 10px 0; }
.privacy-engine label { display: grid; gap: 4px; }
.privacy-save-bar { position: sticky; bottom: 0; z-index: 3; display: flex; align-items: center; flex-wrap: wrap; gap: 8px; margin-top: 12px; padding: 10px 12px; border: 1px solid var(--border); border-radius: 8px; background: var(--panel); }
.privacy-save-bar span { flex: 1; min-width: 120px; font-size: 12px; color: var(--muted-text); }
</style>
