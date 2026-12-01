import { onMounted, onUnmounted, watch, type Ref } from "vue";
import { trayAction, trayIpc, type TrayIpc, type TrayModel, type TrayAction } from "../transport/tray";

export function useTray(model: Ref<TrayModel>, act: (action: TrayAction) => void, ipc: TrayIpc = trayIpc) {
  let active = true, off: (() => void) | undefined;
  // Serialize publications so an older async command cannot overwrite a newer projection.
  let publishing = Promise.resolve();
  watch(model, next => {
    publishing = publishing.then(async () => { if (active) await ipc.update(next); }).catch(() => {});
  }, { immediate: true, flush: "sync" });
  onMounted(async () => {
    try {
      const unlisten = await ipc.listen(value => { const action = trayAction(value); if (active && action) act(action); });
      if (active) off = unlisten; else unlisten();
    } catch { /* The window remains the repair/control surface if native IPC fails. */ }
  });
  onUnmounted(() => { active = false; off?.(); });
}
