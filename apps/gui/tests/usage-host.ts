// Mounts the Usage page with the flow and export owners that App provides.
import { computed, defineComponent, h, toRef, type PropType } from "vue";
import type { FetchLike } from "../src/control/api/client";
import type { Snapshot } from "../src/control/api/schema";
import { useUsage } from "../src/composables/useUsage";
import { useUsageExport } from "../src/composables/useUsageExport";
import Usage from "../src/pages/Usage.vue";

export const UsageHost = defineComponent({
  props: {
    snapshot: { type: Object as PropType<Snapshot | null>, default: null },
    connected: { type: Boolean, default: true },
    active: { type: Boolean, default: true },
    fetch: { type: Function as PropType<FetchLike>, required: true },
    usdRequest: { type: Boolean, default: false },
  },
  emits: ["usdConsumed"],
  setup(props, { emit }) {
    const snapshot = toRef(props, "snapshot"), connected = toRef(props, "connected");
    const flow = useUsage(snapshot, computed(() => props.active && props.connected), props.fetch);
    const exporter = useUsageExport(flow, snapshot, connected);
    return () => h(Usage, {
      snapshot: props.snapshot, connected: props.connected, fetch: props.fetch, flow, exporter,
      usdRequest: props.usdRequest,
      onUsdConsumed: () => emit("usdConsumed"),
    });
  },
});
