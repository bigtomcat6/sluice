<script setup lang="ts">
// Deleting a referenced group or schedule is refused (spec §3.3, §8.6): name
// what still uses it and offer a jump to each route.
defineProps<{ title: string; routes: string[]; groups: string[] }>();
const emit = defineEmits<{ jump: [route: string]; close: [] }>();
</script>
<template>
  <div class="tg-detail tg-delete" role="alertdialog" aria-modal="false" :aria-label="title" data-delete-blocked>
    <h3>{{ title }}</h3>
    <p class="tg-note">还在用它的地方要先移出或换掉，才能删除。</p>
    <ul v-if="routes.length" class="tg-list"><li v-for="r in routes" :key="r"><span>路由 <code>{{ r }}</code></span><button type="button" :data-jump-route="r" @click="emit('jump', r)">去路由页</button></li></ul>
    <p v-if="groups.length" class="tg-note" data-blocked-groups>也被这些组引用：{{ groups.join("、") }}</p>
    <div class="tg-inline"><button type="button" data-blocked-close @click="emit('close')">知道了</button></div>
  </div>
</template>
