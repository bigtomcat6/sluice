import { onUnmounted, shallowRef, watch, type Ref, type ShallowRef } from "vue";
import { decodeRouteProtocols, type RouteProtocolProjection } from "../transport/opencode-config";
import type { SettingsInvoke } from "../transport/settings";

// The read-only peek uses the saved projection without waking the editor or quota.
export function useRouteProtocols(
  page: Readonly<Ref<string>>,
  call: SettingsInvoke,
): ShallowRef<RouteProtocolProjection[] | null> {
  const projection = shallowRef<RouteProtocolProjection[] | null>(null);
  let ticket = 0;

  async function refresh(): Promise<void> {
    const mine = ++ticket;
    projection.value = null;
    try {
      const next = await call("opencode_config_peek");
      if (mine === ticket) projection.value = decodeRouteProtocols(next);
    } catch {
      // A missing, unreadable or stale target only hides the badges.
    }
  }

  watch(page, value => {
    if (value === "路由") void refresh();
    else ticket += 1;
  }, { immediate: true });

  onUnmounted(() => { ticket += 1; });

  return projection;
}
