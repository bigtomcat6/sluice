<script setup lang="ts">
import { computed, ref } from "vue";
import type { Snapshot } from "../control/api/schema";
import { sanitize, shortHash } from "../control/display";
const props = defineProps<{ snapshot: Snapshot }>();
const query = ref("");
const sessions = computed(() => props.snapshot.sessions.filter(s =>
  [shortHash(s.session_hash), sanitize(s.provider), sanitize(s.endpoint)].some(v => v.toLowerCase().includes(query.value.toLowerCase()))));
</script>
<template>
  <section><h1>会话</h1>
    <label>搜索已加载会话 <input v-model="query" type="search" placeholder="会话 / 账号 / 入口"></label>
    <p>已加载 {{ snapshot.sessions.length }} / 共 {{ snapshot.counts.sessions_total ?? '?' }} <span v-if="snapshot.truncated.sessions">（已截断，仅搜索已加载列表）</span></p>
    <table><thead><tr><th>会话</th><th>服务</th><th>入口</th><th>进行中</th><th>最近活动</th></tr></thead>
      <tbody><tr v-for="s in sessions" :key="s.session_hash"><td>{{ shortHash(s.session_hash) }}</td><td>{{ sanitize(s.provider) }}</td><td>{{ sanitize(s.endpoint) }}</td><td>{{ s.inflight_requests }}</td><td>{{ sanitize(s.last_activity_at) }}</td></tr></tbody>
    </table>
  </section>
</template>
