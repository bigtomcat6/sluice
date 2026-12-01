import { ref } from "vue";
import { safeCode } from "../transport/safe-code";
import { decodeLightweightMode, type SettingsInvoke } from "../transport/settings";

export type LightweightModeController = ReturnType<typeof useLightweightMode>;

export function useLightweightMode(call: SettingsInvoke) {
  const enabled = ref(false), ready = ref(false), busy = ref(false), error = ref("");
  const read = async () => decodeLightweightMode(await call("settings_get_lightweight_mode"));

  async function load() {
    // A remount must not replace an in-flight write or its readback with a fresh read.
    if (busy.value) return;
    busy.value = true;
    try {
      enabled.value = await read();
      if (!ready.value) error.value = "";
      ready.value = true;
    } catch {
      enabled.value = false;
      ready.value = false;
      error.value = "无法读取轻量模式设置";
    } finally { busy.value = false; }
  }

  async function save(next: boolean) {
    if (!ready.value || busy.value) return;
    busy.value = true;
    error.value = "";
    try {
      enabled.value = decodeLightweightMode(await call("settings_set_lightweight_mode", { enabled: next }));
    } catch (reason) {
      error.value = `没有保存：${safeCode(reason)}`;
      try { enabled.value = await read(); } catch { /* Keep the last acknowledged preference. */ }
    } finally { busy.value = false; }
  }

  return { enabled, ready, busy, error, load, save };
}
