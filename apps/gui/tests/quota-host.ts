import { computed, defineComponent, h, type PropType } from "vue";
import { mount } from "@vue/test-utils";
import ProviderQuota from "../src/components/ProviderQuota.vue";
import { useProviderQuota, type ProviderQuotaModel } from "../src/composables/useProviderQuota";
import type { FetchLike } from "../src/control/api/client";

export const QUOTA_TEST_REFRESH = "[data-test-quota-refresh]";
export type QuotaHostProps = {
  provider: string;
  revision: string;
  epoch: string;
  connected: boolean;
  baseURL?: string;
  fetch?: FetchLike;
  open?: (url: string) => Promise<void>;
  model?: ProviderQuotaModel;
};

// Standalone quota tests used to click the component's own refresh action. The
// provider detail dialog now owns that single action, so direct mounts use this
// test-only toolbar instead of keeping a second production control.
export function mountQuotaWithToolbar(props: QuotaHostProps, options: { attachTo?: HTMLElement } = {}) {
  const Host = defineComponent({
    name: "QuotaTestHost",
    props: {
      provider: { type: String, required: true },
      revision: { type: String, required: true },
      epoch: { type: String, required: true },
      connected: { type: Boolean, required: true },
      baseURL: String,
      fetch: Function as PropType<FetchLike>,
      open: Function as PropType<(url: string) => Promise<void>>,
      model: Object as PropType<ProviderQuotaModel>,
    },
    setup(hostProps) {
      const owned = hostProps.model ? null : useProviderQuota(
        computed(() => ({ provider: hostProps.provider, revision: hostProps.revision, epoch: hostProps.epoch, connected: hostProps.connected, baseURL: hostProps.baseURL })),
        hostProps.fetch ?? (async () => { throw new Error("fetch_unavailable"); }),
        hostProps.open ?? (async () => { throw new Error("open_unavailable"); }),
      );
      const model = hostProps.model ?? owned!;
      return () => h("div", { class: "quota-test-host" }, [
        h("button", { type: "button", class: "quota-test-refresh", "data-test-quota-refresh": "", onClick: () => { void model.refresh(); } }, "刷新"),
        h(ProviderQuota, { ...hostProps, model }),
      ]);
    },
  });
  return mount(Host, { props, attachTo: options.attachTo });
}
