<script setup lang="ts">
// One reusable native-modal frame for details sheets. The caller owns `open`:
// an approved Escape, backdrop press or × request emits `close`, and the
// caller clears `open`. Native cancel is prevented until that gate passes.
import { nextTick, onBeforeUnmount, ref, useId, watch } from "vue";
import "../foundation.css";

const props = withDefaults(defineProps<{
  open: boolean;
  title: string;
  /** The row that opened the dialog; otherwise the active element is captured. */
  opener?: HTMLElement | null;
  /** Return false to keep the dialog open. Not called for parent-driven closes. */
  beforeClose?: () => boolean;
  /** The close button's accessible name; callers can keep a detail-specific one. */
  closeLabel?: string;
}>(), { closeLabel: "关闭" });
const emit = defineEmits<{ close: [] }>();

const dialog = ref<HTMLDialogElement | null>(null);
const headingID = `detail-dialog-title-${useId().replace(/[^A-Za-z0-9_-]/g, "")}`;

let restoreTo: HTMLElement | null = null;
let restoreFallback: HTMLElement | null = null;
let approving = false;
let nativeCloses = 0;
let pointerSeen = false;
let backdropPress = false;

function currentFocus(): HTMLElement | null {
  const active = document.activeElement;
  return active instanceof HTMLElement && active !== document.body ? active : null;
}

function focusable(element: HTMLElement | null): element is HTMLElement {
  return !!element?.isConnected && !element.closest("[inert]") && !element.matches(":disabled");
}

function restoreFocus() {
  const candidates = [restoreTo, restoreFallback];
  restoreTo = restoreFallback = null;
  for (const candidate of candidates) {
    if (!focusable(candidate)) continue;
    candidate.focus({ preventScroll: true });
    if (document.activeElement === candidate) return;
  }
}

function openNative() {
  const element = dialog.value;
  if (!element || element.open) return;
  restoreTo = props.opener ?? null;
  restoreFallback = currentFocus();
  if (restoreFallback === restoreTo) restoreFallback = null;
  if (typeof element.showModal === "function" && element.isConnected) element.showModal();
  else element.setAttribute("open", "");
  // The dialog itself owns the initial focus: the browser's own first-control
  // choice would land on 编辑 and paint a focus ring for a pointer open. A
  // programmatic focus is suppressed by :focus-visible, so only keyboard
  // navigation draws the ring.
  element.focus({ preventScroll: true });
}

function closeNative() {
  const element = dialog.value;
  if (!element || (!element.open && !element.hasAttribute("open"))) return;
  if (typeof element.close === "function") {
    nativeCloses += 1;
    element.close();
  } else {
    element.removeAttribute("open");
  }
}

function requestClose() {
  if (!props.open || approving) return;
  if (props.beforeClose && !props.beforeClose()) return;
  approving = true;
  emit("close");
  void nextTick(() => { approving = false; });
}

function cancel(event: Event) {
  event.preventDefault();
  requestClose();
}

function pointerDown(event: PointerEvent) {
  pointerSeen = true;
  backdropPress = event.button === 0 && event.target === dialog.value;
}

function click(event: MouseEvent) {
  // A keyboard click on the dialog itself (detail 0) is not a backdrop press;
  // only clicks with a pointer ancestor may light-dismiss.
  const pressedBackdrop = pointerSeen ? backdropPress : event.detail !== 0;
  pointerSeen = false;
  backdropPress = false;
  if (pressedBackdrop && event.target === dialog.value) requestClose();
}

function nativeClose() {
  if (nativeCloses > 0) {
    nativeCloses -= 1;
    return;
  }
  // A close outside the component's request paths (a consumer's dialog.close())
  // still has to resync the controlled caller and return focus.
  if (props.open) emit("close");
  restoreFocus();
}

watch(() => props.open, async open => {
  if (open) {
    await nextTick();
    if (props.open) openNative();
    return;
  }
  await nextTick();
  if (props.open) return;
  closeNative();
  restoreFocus();
}, { immediate: true, flush: "post" });

// A reused dialog can switch rows without closing; the latest opener is the
// row that owns the eventual focus return.
watch(() => props.opener, opener => {
  if (!props.open || !opener) return;
  restoreTo = opener;
  if (restoreFallback === opener) restoreFallback = null;
});

onBeforeUnmount(() => {
  closeNative();
  restoreFocus();
});
</script>

<template>
  <dialog
    ref="dialog"
    class="detail-dialog"
    :aria-labelledby="headingID"
    tabindex="-1"
    closedby="closerequest"
    @cancel="cancel"
    @close="nativeClose"
    @pointerdown="pointerDown"
    @click="click"
  >
    <header class="detail-dialog-head">
      <div v-if="$slots.icon" class="detail-dialog-icon"><slot name="icon" /></div>
      <div class="detail-dialog-heading">
        <h2 :id="headingID" class="detail-dialog-title">{{ title }}</h2>
        <div v-if="$slots.subtitle" class="detail-dialog-subtitle"><slot name="subtitle" /></div>
      </div>
      <div class="detail-dialog-actions">
        <slot name="actions" />
        <button class="icon-button detail-dialog-close" type="button" :aria-label="closeLabel" @click="requestClose">
          <svg viewBox="0 0 12 12" aria-hidden="true"><path d="M2.5 2.5l7 7M9.5 2.5l-7 7" fill="none" stroke="currentColor" stroke-width="1.6" stroke-linecap="round" /></svg>
        </button>
      </div>
    </header>
    <div class="detail-dialog-body">
      <slot />
    </div>
    <footer v-if="$slots.footer" class="detail-dialog-footer">
      <slot name="footer" />
    </footer>
  </dialog>
</template>

<style scoped>
.detail-dialog {
  box-sizing: border-box;
  width: min(760px, calc(100vw - 32px));
  max-width: none;
  max-height: calc(100dvh - 56px);
  margin: auto;
  padding: 0;
  overflow: hidden;
  overscroll-behavior: contain;
  border: 1px solid var(--border);
  border-radius: 12px;
  background: var(--panel);
  color: var(--ink);
  box-shadow: var(--shadow-dialog);
}
/* Author styles outrank the UA's closed-dialog display:none, so the frame
   only becomes a flex column while it is actually open. */
.detail-dialog:not([open]) { display: none; }
.detail-dialog[open] { display: flex; flex-direction: column; }
.detail-dialog::backdrop { background: var(--overlay); }
.detail-dialog:focus { outline: none; }
.detail-dialog:focus-visible { outline: 2px solid var(--accent-ink); outline-offset: 3px; }
:global(body:has(dialog.detail-dialog[open])) { overflow: hidden; }

.detail-dialog-head {
  display: flex;
  flex-wrap: wrap;
  align-items: flex-start;
  gap: 8px 12px;
  flex: none;
  padding: 14px 16px 14px 26px;
  border-bottom: 1px solid var(--border);
  background: var(--panel);
}
.detail-dialog-icon { display: grid; place-items: center; flex: none; width: 28px; height: 28px; }
.detail-dialog-icon :slotted(*) { max-width: 100%; max-height: 100%; }
.detail-dialog-heading { flex: 1 1 auto; min-width: 0; }
.detail-dialog-title { margin: 0; font-size: 16px; font-weight: 500; line-height: 1.4; overflow-wrap: anywhere; }
.detail-dialog-subtitle { display: flex; flex-wrap: wrap; align-items: center; gap: 4px 8px; margin-top: 3px; color: var(--muted-text); font-size: 12px; line-height: 1.5; overflow-wrap: anywhere; }
.detail-dialog-actions { display: flex; flex-wrap: wrap; align-items: center; justify-content: flex-end; gap: 6px; flex: none; margin-left: auto; }
.detail-dialog-close { width: 32px; height: 32px; flex: none; }
.detail-dialog-close svg { width: 12px; height: 12px; }

/* Slotted details own their own padding so sections can run edge to edge. */
.detail-dialog-body { flex: 1 1 auto; min-height: 0; overflow-y: auto; overscroll-behavior: contain; }
.detail-dialog-footer { display: flex; flex-wrap: wrap; align-items: center; justify-content: flex-end; gap: 8px; flex: none; padding: 12px 26px; border-top: 1px solid var(--border); background: var(--panel); }

@media (max-width: 480px) {
  .detail-dialog { width: calc(100vw - 20px); max-height: calc(100dvh - 28px); }
  .detail-dialog-head { padding: 12px 12px 12px 18px; }
  .detail-dialog-footer { padding: 10px 18px; }
}
@media (pointer: coarse) {
  .detail-dialog-close { min-width: 44px; min-height: 44px; }
}
</style>
