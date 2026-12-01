import { nextTick, onBeforeUnmount, onMounted, watch, type Ref } from "vue";

// The selector App owned before this moved here, plus the fieldset guard the
// native focus order already applies.
const FOCUSABLE = "button:not(:disabled), input:not(:disabled), select:not(:disabled), textarea:not(:disabled), [tabindex='0']";

export interface ModalFocusOptions {
  /** Read at call time so a closing dialog stops handling keys immediately. */
  open: () => boolean;
  root: Ref<HTMLElement | null>;
  onClose: () => void;
  /** Defaults to the dialog card itself, which should carry tabindex="-1". */
  initialFocus?: (root: HTMLElement) => HTMLElement | null;
  /** Explicit owner; if it cannot take focus, use the page fallback directly. */
  restoreFocus?: () => HTMLElement | null;
  /** Page container used when the opener is gone or disabled. */
  fallbackFocus?: (root: HTMLElement) => HTMLElement | null;
}

export function modalFocusables(root: HTMLElement | null): HTMLElement[] {
  return Array.from(root?.querySelectorAll<HTMLElement>(FOCUSABLE) ?? [])
    .filter(element => !element.closest("fieldset:disabled"));
}

export function modalTabTarget(
  root: HTMLElement | null,
  shiftKey: boolean,
  active: Element | null = document.activeElement,
): HTMLElement | null {
  const elements = modalFocusables(root);
  if (!elements.length) return null;
  const index = elements.indexOf(active as HTMLElement);
  const next = index < 0
    ? (shiftKey ? elements.length - 1 : 0)
    : (index + (shiftKey ? -1 : 1) + elements.length) % elements.length;
  return elements[next] ?? null;
}

function focusElement(element: HTMLElement | null, addTabIndex = false): boolean {
  if (!element?.isConnected || element.closest("[inert]")) return false;
  if (addTabIndex && !element.hasAttribute("tabindex")) {
    element.setAttribute("tabindex", "-1");
    element.addEventListener("blur", () => element.removeAttribute("tabindex"), { once: true });
  }
  element.focus();
  return document.activeElement === element;
}

/**
 * Keyboard and focus boundary for a modal self-managed outside AppDialog.
 * It listens on the document because focus may already have fallen to the body;
 * an inert ancestor means a higher modal owns the keys.
 */
export function useModalFocus(options: ModalFocusOptions): void {
  let opener: HTMLElement | null = null;
  let page: HTMLElement | null = null;

  function restoreFocus() {
    // An explicit owner that cannot actually take focus goes straight to the
    // page fallback; the element active at open is only a guess, not a substitute.
    const preferred = options.restoreFocus ? options.restoreFocus() : null;
    const targets = options.restoreFocus ? [preferred, page] : [opener, page];
    for (const target of targets) {
      if (focusElement(target, target === page)) break;
    }
    opener = null;
    page = null;
  }

  function keydown(event: KeyboardEvent) {
    if (!options.open() || event.defaultPrevented) return;
    const root = options.root.value;
    if (!root?.isConnected || root.closest("[inert]")) return;
    if (event.key === "Escape") {
      event.preventDefault();
      event.stopPropagation();
      options.onClose();
      return;
    }
    if (event.key !== "Tab") return;
    event.preventDefault();
    focusElement(modalTabTarget(root, event.shiftKey) ?? root, true);
  }

  watch(options.open, async open => {
    if (open) {
      const active = document.activeElement;
      opener = active instanceof HTMLElement && active !== document.body ? active : null;
      await nextTick();
      const root = options.root.value;
      if (!root || !options.open()) return;
      page = options.fallbackFocus?.(root) ?? root.closest<HTMLElement>("section") ?? null;
      focusElement(options.initialFocus?.(root) ?? root, true);
    } else {
      await nextTick();
      restoreFocus();
    }
  }, { immediate: true });

  onMounted(() => document.addEventListener("keydown", keydown));
  onBeforeUnmount(() => {
    document.removeEventListener("keydown", keydown);
    // A parent v-if can remove an always-open dialog without toggling `open`.
    if (options.open()) void nextTick(restoreFocus);
  });
}
