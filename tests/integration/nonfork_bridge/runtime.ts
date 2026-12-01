import { Model, Provider } from "@opencode/plugin/effect"
import type { ScopeKey } from "./contract"
import { MANAGED_MODEL_ID, MANAGED_PROVIDER_ID } from "./constants"

export type InstallInput = Readonly<{
  bridgeURL: string
  capabilityFile: string
  scope: ScopeKey
}>

export type ManagedProviderRegistration = Readonly<{ dispose: () => Promise<void> }>

export type PublicProviderEditor = {
  add: (input: { info: Provider.Info; models: readonly Model.Info[] }) => void
}

/** The public `ctx.provider.transform` surface the plugin setup uses. */
export type PublicProviderDomain = {
  transform: (callback: (editor: PublicProviderEditor) => void) => Promise<ManagedProviderRegistration>
}

export function managedPackageURL(): string {
  return new URL("./managed-provider.ts", import.meta.url).href
}

/**
 * Registers the fixed managed provider/model through the public plugin
 * provider transform. The transform is scoped to the plugin activation, so
 * unloading the plugin removes the provider; this is not a harness pre-install.
 */
export function registerManagedProvider(
  provider: PublicProviderDomain,
  input: InstallInput,
): Promise<ManagedProviderRegistration> {
  const packageURL = managedPackageURL()
  const settings = {
    baseURL: `${input.bridgeURL}/v1`,
    capabilityFile: input.capabilityFile,
    scope: input.scope,
    include: [],
  }
  const info = Provider.Info.make({
    id: Provider.ID.make(MANAGED_PROVIDER_ID),
    name: "ModelRouter managed Responses",
    activation: "enabled",
    package: packageURL,
    compatibility: { supportsPromptCacheKey: false },
  })
  const model = Model.Info.make({
    id: Model.ID.make(MANAGED_MODEL_ID),
    modelID: Model.ID.make(MANAGED_MODEL_ID),
    providerID: Provider.ID.make(MANAGED_PROVIDER_ID),
    name: "Managed Responses",
    package: packageURL,
    settings,
    compatibility: { supportsPromptCacheKey: false },
    headers: {},
    body: {},
    capabilities: { tools: true, input: ["text"], output: ["text"] },
    variants: [],
    time: { released: 0 },
    cost: [],
    status: "active",
    enabled: true,
    limit: { context: 200_000, output: 32_000 },
  })
  return provider.transform((editor) => {
    editor.add({ info, models: [model] })
  })
}
