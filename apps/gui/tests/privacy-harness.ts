import { defineComponent, h, ref, shallowRef } from "vue";
import { mount } from "@vue/test-utils";
import { usePrivacy } from "../src/composables/usePrivacy";
import PrivacySettings from "../src/components/PrivacySettings.vue";
import { emptyState, type ConnectionState } from "../src/control/state/store";
import type { FetchLike } from "../src/control/api/client";
import { fixture } from "./fake-control";
export const reply = (v: unknown, status = 200) => new Response(JSON.stringify(v), { status });
export const barrier = <T>() => { let resolve!: (v: T) => void; const promise = new Promise<T>(r => resolve = r); return { promise, resolve }; };
export function privacyHarness(fetch: FetchLike) {
  const state = shallowRef<ConnectionState>({ ...emptyState(), phase: "connected", snapshot: fixture(), generation: 1 });
  const visible = ref(true);
  let privacy!: ReturnType<typeof usePrivacy>;
  const successes: string[] = [], errors: string[] = [];
  const w = mount(defineComponent({ setup() {
    privacy = usePrivacy(state, fetch, { begin: () => ({ success: t => successes.push(t), error: t => errors.push(t), update: () => {} }) });
    return () => h(PrivacySettings, { controller: privacy, visible: visible.value });
  } }));
  const click = async (text: string) => { const b = w.findAll("button").find(b => b.text() === text); if (!b) throw Error("missing safe test control"); if (b.attributes("type") === "submit") await w.get("form").trigger("submit"); else await b.trigger("click"); };
  return { w, state, visible, get p() { return privacy; }, successes, errors, click };
}
