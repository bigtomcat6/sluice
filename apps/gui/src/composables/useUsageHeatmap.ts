import { computed, onMounted, onUnmounted, shallowRef, watch, type Ref } from "vue";
import { AuthError, HttpError } from "../control/api/client";
import type { FetchLike } from "../control/api/client";
import type { Snapshot } from "../control/api/schema";
import type { UsageCalendarSource, UsageQuery } from "../control/usage-types";
import { readUsageCalendar, calendarQueryOf, type UsageCalendar, type UsageCalendarQuery } from "../control/usage-calendar";
import { CONTROL_URL } from "../transport/tauri-fetch";

const REFRESH_MS = 5 * 60000;

function sameQuery(actual: UsageCalendarQuery, expected: UsageCalendarQuery): boolean {
  return JSON.stringify(actual) === JSON.stringify(expected);
}

export function useUsageHeatmap(filters: Ref<UsageQuery>, snapshot: Ref<Snapshot | null>, connected: Ref<boolean>, fetch: FetchLike) {
  const calendar = shallowRef<UsageCalendar | null>(null);
  const legacyCalendar = shallowRef<UsageCalendar | null>(null);
  const failed = shallowRef(false);
  const legacyFailed = shallowRef(false);
  const loading = shallowRef(false);
  const unsupported = shallowRef(false);
  const query = computed(() => calendarQueryOf(filters.value, "utc"));
  const legacyQuery = computed(() => calendarQueryOf(filters.value, "legacy"));
  const scope = computed(() => connected.value && snapshot.value
    ? `${snapshot.value.server_epoch}|${JSON.stringify(query.value)}` : "");
  let ticket = 0, alive = true, halted = false, abort: AbortController | undefined;
  let timer: ReturnType<typeof setInterval> | undefined;
  const visible = () => typeof document === "undefined" || !document.hidden;

  async function readOne(source: UsageCalendarSource): Promise<UsageCalendar> {
    const expected = source === "utc" ? query.value : legacyQuery.value;
    const controller = abort!;
    const value = await readUsageCalendar(
      { baseUrl: CONTROL_URL, token: "rust-owned", fetch, signal: controller.signal },
      expected,
    );
    if (value.server_epoch !== snapshot.value?.server_epoch || !sameQuery(value.resolved_query, expected)) {
      throw new Error("calendar scope changed");
    }
    return value;
  }

  async function refresh(): Promise<void> {
    if (!alive || !scope.value || halted || !visible()) return;
    const current = ++ticket;
    abort?.abort();
    const controller = abort = new AbortController();
    loading.value = true;
    const [utc, legacy] = await Promise.allSettled([readOne("utc"), readOne("legacy")]);
    if (!alive || current !== ticket || controller.signal.aborted) return;
    if (utc.status === "fulfilled") {
      calendar.value = utc.value;
      failed.value = false;
    } else {
      calendar.value = null;
      failed.value = true;
      unsupported.value = utc.reason instanceof HttpError && utc.reason.status === 404;
      halted = unsupported.value || utc.reason instanceof AuthError;
    }
    if (legacy.status === "fulfilled") {
      legacyCalendar.value = legacy.value;
      legacyFailed.value = false;
    } else {
      // Legacy evidence is a separate, optional source. Its absence never
      // hides the UTC calendar or claims that legacy days were rebuilt.
      legacyCalendar.value = null;
      legacyFailed.value = true;
    }
    loading.value = false;
  }

  function cancel(): void {
    ticket++;
    abort?.abort();
    abort = undefined;
    loading.value = false;
  }

  watch(scope, () => {
    cancel();
    calendar.value = null;
    legacyCalendar.value = null;
    failed.value = false;
    legacyFailed.value = false;
    unsupported.value = false;
    halted = false;
    void refresh();
  });
  function visibility(): void { if (visible()) void refresh(); else cancel(); }
  onMounted(() => {
    void refresh();
    timer = setInterval(() => { if (visible()) void refresh(); }, REFRESH_MS);
    if (typeof document !== "undefined") document.addEventListener("visibilitychange", visibility);
  });
  onUnmounted(() => {
    alive = false;
    cancel();
    if (timer !== undefined) clearInterval(timer);
    if (typeof document !== "undefined") document.removeEventListener("visibilitychange", visibility);
  });
  return { calendar, legacyCalendar, failed, legacyFailed, loading, unsupported, refresh };
}
