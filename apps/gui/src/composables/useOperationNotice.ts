import { onUnmounted, shallowRef } from "vue";

export interface ResultTicket {
  success(text: string): void;
  error(text: string): void;
  update(text: string): void;
}
interface ResultOptions { retainError?: boolean; background?: boolean }
export interface ResultSink { begin(options?: ResultOptions): ResultTicket }

// Tickets prevent late completions (including clipboard promises) reviving old results.
export function useOperationNotice() {
  const current = shallowRef<{ text: string; error: boolean } | null>(null);
  let serial = 0, transientSerial = 0, active = true, timer: ReturnType<typeof setTimeout> | undefined;
  function clearTransient() { transientSerial++; clearTimeout(timer); current.value = null; }
  function dismiss() { serial++; clearTransient(); }
  function begin(options: ResultOptions = {}): ResultTicket {
    if (!options.background) dismiss();
    const ticket = serial, transient = transientSerial;
    const valid = () => active && ticket === serial;
    function publish(text: string, error: boolean) {
      if (!valid() || (transient !== transientSerial && !(error && options.retainError))) return;
      clearTimeout(timer); current.value = { text, error };
      if (!error) timer = setTimeout(() => { if (valid()) clearTransient(); }, 8000);
    }
    return { success: text => publish(text, false), error: text => publish(text, true),
      update: text => { if (valid() && transient === transientSerial && current.value && !current.value.error) current.value = { text, error: false }; } };
  }
  function pageChanged() { if (!current.value?.error) clearTransient(); }
  onUnmounted(() => { active = false; dismiss(); });
  return { current, begin, dismiss, pageChanged };
}
