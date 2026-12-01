import { onMounted, onUnmounted, shallowRef, watch } from "vue";
import { createConnectionController, type ConnectionDeps } from "../control/state/connection";
import { CONTROL_URL, createTauriFetch } from "../transport/tauri-fetch";
export function useConnection(deps: Partial<ConnectionDeps> = {}) {
  const controller = createConnectionController({ fetch: createTauriFetch().fetch, ...deps, baseUrl: CONTROL_URL, token: "rust-owned" });
  const state = shallowRef(controller.state());
  const snapshot = shallowRef(state.value.snapshot);
  const unsubscribe = controller.subscribe(next => { state.value = next; snapshot.value = next.snapshot; });
  if (deps.compatibilityPolicy) watch(() => JSON.stringify([deps.compatibilityGeneration?.(), deps.compatibilityPolicy?.()]), controller.compatibilityChanged, { flush: "sync" });
  onMounted(controller.start);
  onUnmounted(() => { unsubscribe(); controller.disconnect(); });
  return { controller, state, snapshot, businessFetch: controller.businessFetch };
}
