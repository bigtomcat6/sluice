<script setup lang="ts">
// One modal frame for App's seven confirmations: the veil and card stay put
// while their contents swap, so focus, the Tab trap and the exposed card all
// survive a change of kind. Motion is App's shared grow/shrink (motion.ts);
// both are no-ops under reduced motion or without Element.animate.
import { onBeforeUnmount, ref, watch } from "vue";
import { growFrom, originRect, shrinkTo, swapIn, takePress } from "../motion";

defineOptions({ inheritAttrs: false });
const props = defineProps<{
  open: boolean;
  kind?: string | null;
  label: string;
  cardClass?: string;
}>();

const card = ref<HTMLElement | null>(null);
// The card as mounted: a template ref is cleared before Vue runs the leave
// hook, but the veil keeps those exact contents on screen until done. Dropped
// once the leave ends, so a detached card is not kept reachable.
let shown: HTMLElement | null = null;
// The press the dialog grew from, reused when it folds away.
let origin: Element | null = null;
defineExpose({ card });

// The leaving card stays on screen during the fold. Wipe the DOM value before
// the shrink even if the form's own teardown does not run for this transition.
function wipeKey(root: HTMLElement) {
  for (const input of root.querySelectorAll<HTMLInputElement>('input[type="password"]')) input.value = "";
}

function enter(el: Element) {
  shown = card.value;
  if (!shown) return;
  origin = takePress();
  growFrom(el as HTMLElement, shown, originRect(origin, shown));
}

function leave(el: Element, done: () => void) {
  const veil = el as HTMLElement;
  const target = shown ?? card.value ?? veil.firstElementChild as HTMLElement | null;
  const pressed = origin;
  veil.classList.add("leaving");
  veil.setAttribute("inert", "");
  let finished = false;
  const finish = () => {
    if (finished) return;
    finished = true;
    veil.classList.remove("leaving");
    veil.removeAttribute("inert");
    // Only the old card owns this cleanup; a reopen can use the same trigger.
    if (shown === target) { shown = null; origin = null; }
    done();
  };
  if (!target) { finish(); return; }
  wipeKey(target);
  shrinkTo(veil, target, originRect(pressed, target)).then(finish, finish);
}

// A leave can end without us: reopening calls Vue's leave callback directly
// (onLeaveCancelled is v-show only), dropping the old veil mid-shrink. Stop
// whatever is left on it so a forwards-filled shrink cannot linger on a
// detached element (or on the next dialog if a node were ever reused).
function leaveEnded(el: Element) {
  for (const animation of el.getAnimations?.({ subtree: true }) ?? []) animation.cancel();
}

// One dialog's contents giving way to another's while the frame stays open.
watch([() => props.open, () => props.kind], ([open, kind], [wasOpen, wasKind]) => {
  if (open && wasOpen && kind && wasKind) swapIn(card.value);
}, { flush: "post" });

// A whole dialog torn down with a leave still in flight never reaches the
// shrink's finish, and its card is already detached: drop both references.
onBeforeUnmount(() => { shown = null; origin = null; });
</script>

<template>
  <Transition :css="false" @enter="enter" @leave="leave" @after-leave="leaveEnded">
    <div v-if="open" class="modal-backdrop">
      <div ref="card" v-bind="$attrs" class="confirmation card" :class="cardClass" role="dialog" aria-modal="true" :aria-label="label" tabindex="-1">
        <slot />
      </div>
    </div>
  </Transition>
</template>
