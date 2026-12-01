<script setup lang="ts">
import StatusTag from "../components/StatusTag.vue";
import type { Snapshot } from "../control/api/schema";
import { sanitize } from "../control/display";
defineProps<{ snapshot: Snapshot; blockedReason: string }>();
const emit = defineEmits<{ select: [choice: { endpoint: string; accountId: string }] }>();
function move(event: KeyboardEvent) {
  if (event.key !== "ArrowDown" && event.key !== "ArrowUp") return;
  event.preventDefault();
  const button = event.target as HTMLButtonElement;
  const rows = Array.from(button.closest("section")!.querySelectorAll<HTMLButtonElement>("[data-choice]"));
  rows[Math.min(rows.length - 1, Math.max(0, rows.indexOf(button) + (event.key === "ArrowDown" ? 1 : -1)))]?.focus();
}
</script>

<template>
  <section aria-label="概览">
    <h1>概览</h1>
    <p v-if="blockedReason" role="status">{{ blockedReason }}</p>
    <p v-if="!snapshot.endpoints.length">还没有路由</p>
    <article v-for="endpoint in snapshot.endpoints" :key="endpoint.id" class="card">
      <h2>{{ sanitize(endpoint.id) }} sluice/{{ sanitize(endpoint.id) }} <small>ctx {{ endpoint.context_limit }} · out {{ endpoint.output_limit }}</small></h2>
      <p v-if="!endpoint.upstreams.length">还没有提供商</p>
      <template v-for="selection in snapshot.selections.filter(s => s.endpoint === endpoint.id)" :key="selection.endpoint">
        <p v-if="selection.reset_from" class="warning">选择已重置，原账号：{{ sanitize(selection.reset_from) }}</p>
        <div v-for="upstream in endpoint.upstreams" :key="upstream.provider" class="account-row">
          <button :data-choice="sanitize(`${endpoint.id}/${upstream.provider}`)" :aria-disabled="!!blockedReason || selection.current === upstream.provider"
            :title="blockedReason || (selection.current === upstream.provider ? '已经是当前账号' : '切换账号')"
            @keydown="move" @keydown.enter.prevent="emit('select', { endpoint: endpoint.id, accountId: upstream.provider })"
            @click="emit('select', { endpoint: endpoint.id, accountId: upstream.provider })">
            {{ selection.current === upstream.provider ? '● 当前' : '○ 其他' }}　{{ sanitize(upstream.provider) }}　{{ sanitize(upstream.model) }}
            <StatusTag v-if="selection.default === upstream.provider">默认</StatusTag>
          </button>
          <span v-if="selection.finishing_sessions[upstream.provider] > 0">{{ selection.finishing_sessions[upstream.provider] }} 个会话正在跑完本轮</span>
        </div>
      </template>
    </article>
    <h2>今日用量（UTC）{{ snapshot.usage_today_utc ? sanitize(snapshot.usage_today_utc.day) : '' }}</h2>
    <p>未知不等于 0；仅统计保留记录。</p>
    <table><thead><tr><th>服务</th><th>请求</th><th>错误</th><th>缓存命中</th><th>用量完整</th><th>用量未知</th></tr></thead>
      <tbody><tr v-for="usage in snapshot.usage_today_utc?.providers ?? []" :key="usage.provider">
        <td>{{ sanitize(usage.provider) }}</td><td>{{ usage.requests }}</td><td>{{ usage.errors }}</td><td>{{ usage.cache_hit_rate === null ? '?' : `${(usage.cache_hit_rate * 100).toFixed(1)}%` }}</td><td>{{ usage.complete_usage_requests }}</td><td>{{ usage.unknown_usage_requests }}</td>
      </tr></tbody></table>
  </section>
</template>
