import { onMounted, onUnmounted, ref } from "vue";

// One minute clock for the whole provider list. Every reset countdown reads the
// same ref, so the list keeps a single aligned timer instead of one timer per
// row. The tick lands on the next whole minute; a hidden tab catches up as soon
// as it becomes visible again.
const now = ref(Date.now());
let users = 0;
let timer: ReturnType<typeof setTimeout> | undefined;

function schedule() {
  clearTimeout(timer);
  timer = setTimeout(() => {
    now.value = Date.now();
    schedule();
  }, 60_000 - Date.now() % 60_000);
}

function visible() {
  if (document.visibilityState === "visible") now.value = Date.now();
}

export function useMinuteClock() {
  onMounted(() => {
    users += 1;
    if (users === 1) {
      now.value = Date.now();
      schedule();
      document.addEventListener("visibilitychange", visible);
    }
  });
  onUnmounted(() => {
    users -= 1;
    if (users === 0) {
      clearTimeout(timer);
      timer = undefined;
      document.removeEventListener("visibilitychange", visible);
    }
  });
  return now;
}
