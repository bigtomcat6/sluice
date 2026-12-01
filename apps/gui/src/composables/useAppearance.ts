import { reactive, watch } from "vue";
import { navPages, type NavPage } from "../navigation";
export type Theme = "system" | "light" | "dark";
export type Density = "comfortable" | "compact";
// "reduce" turns motion off whatever the system says; "system" follows it.
export type Motion = "system" | "reduce";
export type Sidebar = "expanded" | "collapsed";
export type Accent = "indigo" | "blue" | "teal" | "orange" | "rose" | "graphite";
export type Zoom = 0.9 | 1 | 1.1 | 1.25;
const KEY = "sluice.appearance.v1";
const ACCENTS: readonly Accent[] = ["indigo", "blue", "teal", "orange", "rose", "graphite"];
const ZOOMS: readonly Zoom[] = [0.9, 1, 1.1, 1.25];
// Unknown keys are dropped and duplicates keep the first position. Hiding all
// pages is treated as hiding none so the sidebar can never become empty.
function savedHiddenPages(value: unknown): NavPage[] {
  if (!Array.isArray(value)) return [];
  const pages = value.filter((page): page is NavPage => typeof page === "string" && (navPages as readonly string[]).includes(page));
  const unique = [...new Set(pages)];
  return unique.length === navPages.length ? [] : unique;
}
export function useAppearance(options?: { setZoom?: (factor: number) => Promise<void> }) {
 const preferences = reactive<{ theme: Theme; density: Density; motion: Motion; sidebar: Sidebar; accent: Accent; zoom: Zoom; hiddenPages: NavPage[]; startPage: NavPage }>({ theme: "system", density: "comfortable", motion: "system", sidebar: "expanded", accent: "indigo", zoom: 1, hiddenPages: [], startPage: "路由" });
 try {
  const saved = JSON.parse(localStorage.getItem(KEY) ?? "null");
  if (saved && ["system", "light", "dark"].includes(saved.theme)) preferences.theme = saved.theme;
  if (saved && ["comfortable", "compact"].includes(saved.density)) preferences.density = saved.density;
  if (saved && ["system", "reduce"].includes(saved.motion)) preferences.motion = saved.motion;
  if (saved && ["expanded", "collapsed"].includes(saved.sidebar)) preferences.sidebar = saved.sidebar;
  if (saved && ACCENTS.includes(saved.accent)) preferences.accent = saved.accent;
  if (saved && ZOOMS.includes(saved.zoom)) preferences.zoom = saved.zoom;
  if (saved) preferences.hiddenPages = savedHiddenPages(saved.hiddenPages);
  if (saved && (navPages as readonly string[]).includes(saved.startPage)) preferences.startPage = saved.startPage;
 } catch { /* Storage can be unavailable; system appearance remains usable. */ }
 function apply() { document.documentElement.dataset.theme = preferences.theme; document.documentElement.dataset.density = preferences.density; document.documentElement.dataset.motion = preferences.motion; document.documentElement.dataset.accent = preferences.accent; document.documentElement.style.setProperty("--ui-zoom", String(preferences.zoom)); }
 apply();
 // Page zoom lives in the WebView, not in CSS. Native writes are serialized so
 // a slow 125% cannot land after a newer 110%; the preference, CSS variable and
 // storage stay synchronous. A synchronous throw or rejection only ends that
 // write, never the queue, because jsdom has no Tauri host.
 const writeZoom = options?.setZoom;
 const zoomQueue: number[] = [];
 let writingZoom = false;
 async function drainZoom() {
  writingZoom = true;
  while (zoomQueue.length) {
   const factor = zoomQueue.shift()!;
   try { await writeZoom!(factor); } catch { /* keep the queue usable */ }
  }
  writingZoom = false;
 }
 function applyZoom(factor: number) {
  if (!writeZoom) return;
  zoomQueue.push(factor);
  if (!writingZoom) void drainZoom();
 }
 applyZoom(preferences.zoom);
 watch(() => preferences.zoom, applyZoom, { flush: "sync" });
 // Also apply the "all hidden means none hidden" rule to live edits, not only
 // to a value read back from storage.
 watch(() => preferences.hiddenPages, pages => { if (pages.length === navPages.length) preferences.hiddenPages = []; }, { flush: "sync" });
 watch(preferences, () => { apply(); try { localStorage.setItem(KEY, JSON.stringify(preferences)); } catch { /* Session preferences still apply. */ } }, { flush: "sync", deep: true });
 return preferences;
}
