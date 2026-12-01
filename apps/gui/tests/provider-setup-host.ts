import { defineComponent, h, ref } from "vue";
import { mount } from "@vue/test-utils";
import ProviderSetup from "../src/components/ProviderSetup.vue";
import type { FetchLike } from "../src/control/api/client";
import type { Snapshot } from "../src/control/api/schema";
import type { ConfigDocument } from "../src/control/config-client";

// Mounts the real setup page for an existing provider. Tests get the reactive
// document and credential draft instead of reimplementing the editor wiring.
export function mountProviderSetup(document: ConfigDocument, options: { providerId: string; base?: ConfigDocument; fetch?: FetchLike; snapshot?: Snapshot | null; password?: string; authType?: "api" | "opencode" | "env"; reference?: string } = { providerId: "" }) {
  const password = ref(options.password ?? ""), authType = ref<"api" | "opencode" | "env">(options.authType ?? "api"), reference = ref(options.reference ?? ""), authChanged = ref(false);
  const base = options.base ?? JSON.parse(JSON.stringify(document)) as ConfigDocument;
  const wrapper = mount(defineComponent({
    setup() {
      return () => h(ProviderSetup, {
        document, base, providerId: options.providerId, existing: true, busy: false, available: true, fetch: options.fetch, snapshot: options.snapshot,
        password: password.value, authType: authType.value, reference: reference.value, authChanged: authChanged.value,
        "onUpdate:password": (value: string) => { password.value = value; },
        "onUpdate:authType": (value: "api" | "opencode" | "env") => { authType.value = value; },
        "onUpdate:reference": (value: string) => { reference.value = value; },
        "onUpdate:authChanged": (value: boolean) => { authChanged.value = value; },
      });
    },
  }));
  return { wrapper, password, authType, reference, authChanged, document, base };
}
