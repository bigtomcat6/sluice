<script setup lang="ts">
defineProps<{ name: string }>();
</script>

<template>
  <svg class="nav-icon" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.7" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true" focusable="false">
    <template v-if="name === 'brand'"><circle cx="5" cy="12" r="2.5" /><circle cx="19" cy="6" r="2.5" /><circle cx="19" cy="18" r="2.5" /><path d="M7.5 12H10c3 0 3-6 6.5-6M10 12c3 0 3 6 6.5 6" /></template>
    <template v-else-if="name === 'core'"><rect x="4" y="4" width="16" height="16" rx="3" /><rect x="8" y="8" width="8" height="8" rx="1" /><path d="M9 1v3M15 1v3M9 20v3M15 20v3M1 9h3M1 15h3M20 9h3M20 15h3" /></template>
    <template v-else-if="name === '路由'"><circle cx="6" cy="19" r="2.5" /><circle cx="18" cy="5" r="2.5" /><path d="M8.5 19H17a3.5 3.5 0 0 0 0-7H7a3.5 3.5 0 0 1 0-7h8.5" /></template>
    <path v-else-if="name === '实时路由'" d="M22 12h-4l-3 8L9 4l-3 8H2" />
    <template v-else-if="name === '提供商'"><rect x="3" y="4" width="18" height="7" rx="2" /><rect x="3" y="13" width="18" height="7" rx="2" /><path d="M7 7.5h.01M7 16.5h.01" /></template>
    <template v-else-if="name === '模型'"><path d="m21 8-9-5-9 5v8l9 5 9-5Z" /><path d="m3 8 9 5 9-5M12 13v8" /></template>
    <template v-else-if="name === '运行状态'"><path d="M4 4v16h16M8 16v-4M12 16V8M16 16v-6" /></template>
    <template v-else-if="name === '脱敏'"><path d="M12 3 4 6v6c0 5 8 9 8 9s8-4 8-9V6Z" /><path d="m8 12 3 3 5-6" /></template>
    <template v-else-if="name === '应用连接'"><path d="M12 22v-5M9 8V3M15 8V3M18 8v4a6 6 0 0 1-12 0V8Z" /></template>
    <template v-else-if="name === 'OpenCode 配置'"><rect x="4" y="3" width="16" height="18" rx="2" /><path d="M8 8h8M8 12h8M8 16h5" /></template>
    <template v-else-if="name === 'sidebar'"><rect x="3" y="4" width="18" height="16" rx="2" /><path d="M9 4v16" /></template>
    <path v-else-if="name === 'status'" d="M2 12h4l2.5-7 5 14 2.5-7h6" />
    <template v-else-if="name === '设置'"><path d="M4 6h9M17 6h3M4 12h3M11 12h9M4 18h11M19 18h1" /><circle cx="15" cy="6" r="2" /><circle cx="9" cy="12" r="2" /><circle cx="17" cy="18" r="2" /></template>
  </svg>
</template>
