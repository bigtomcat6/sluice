<script setup lang="ts">
import type { Snapshot } from "../control/api/schema";
import { sanitize } from "../control/display";
defineProps<{ snapshot: Snapshot }>();
</script>
<template>
  <section><h1>配置</h1><dl>
    <dt>config 路径</dt><dd>{{ sanitize(snapshot.settings.config_path) }}</dd>
    <dt>数据地址</dt><dd>{{ sanitize(snapshot.settings.data_addr) }}</dd>
    <dt>控制地址</dt><dd>{{ sanitize(snapshot.settings.control_addr) }}</dd>
    <dt>revision</dt><dd>{{ sanitize(snapshot.config_revision).slice(0, 12) }}</dd>
  </dl>
  <p v-if="!snapshot.providers.length">还没有提供商</p>
  <article v-for="provider in snapshot.providers" :key="provider.id" class="card">
    <h2>{{ sanitize(provider.id) }} · {{ sanitize(provider.name) }}</h2><p>凭据来源类型：{{ sanitize(provider.credential_source) }}</p>
    <ul><li v-for="model in provider.models" :key="model.id">{{ sanitize(model.id) }}　ctx {{ model.context_limit }} · out {{ model.output_limit }}</li></ul>
  </article>
  <p>修改配置后需重启 Core 生效</p></section>
</template>
