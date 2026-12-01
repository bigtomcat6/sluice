import { computed, onBeforeUnmount, ref, watch, type Ref } from "vue";

// One explicit provider refresh covers quota and passive health together. The
// cooldown lives at module scope so closing and reopening the dialog cannot
// bypass it; a reopen simply reuses the last completed health report.
export const PROVIDER_REFRESH_COOLDOWN_MS = 10_000;
const lastCompleted = new Map<string, number>();
export function markProviderRefreshed(provider: string, at: number) {
  lastCompleted.set(provider, at);
}
export function clearProviderRefreshCooldowns() {
  lastCompleted.clear();
}
export function providerRefreshRemaining(provider: string, now: number) {
  const at = lastCompleted.get(provider);
  if (at === undefined) return 0;
  return Math.max(0, PROVIDER_REFRESH_COOLDOWN_MS - (now - at));
}

export function useProviderRefresh(options: { provider: Ref<string>; read: () => Promise<void>; run: () => Promise<void>; enabled: () => boolean; blocked?: () => boolean; now?: () => number }) {
  const now = options.now ?? Date.now;
  const busy = ref(false);
  const remaining = ref(0);
  let timer: ReturnType<typeof setInterval> | undefined;
  function tick() { remaining.value = providerRefreshRemaining(options.provider.value, now()); }
  // An explicit refresh starts only when every part of it can start. A passive
  // read owned elsewhere can make half of it a silent no-op, so the caller marks
  // that state as blocked instead of letting the cooldown restart alone.
  function blocked() { return options.blocked?.() === true; }
  async function complete(action: () => Promise<void>) {
    if (!options.enabled() || busy.value || remaining.value > 0) return;
    busy.value = true;
    try { await action(); }
    finally {
      busy.value = false;
      markProviderRefreshed(options.provider.value, now());
      tick();
    }
  }
  function refresh() { return blocked() ? Promise.resolve() : complete(options.run); }
  // Opening reads health once and counts as that provider's refresh, so a
  // reopen before the cooldown ends issues no second read. It never posts the
  // explicit quota refresh; the row's passive quota read already owns that GET.
  function opened() {
    tick();
    if (options.enabled()) void complete(options.read);
  }
  watch(options.provider, tick, { immediate: true });
  timer = setInterval(tick, 1000);
  onBeforeUnmount(() => { clearInterval(timer); });
  const label = computed(() => busy.value ? "刷新中" : remaining.value > 0 ? `${Math.ceil(remaining.value / 1000)}s` : "刷新");
  const disabled = computed(() => !options.enabled() || blocked() || busy.value || remaining.value > 0);
  return { busy, remaining, label, disabled, refresh, opened };
}
