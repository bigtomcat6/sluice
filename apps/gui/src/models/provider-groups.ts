import type { ConfigProvider } from "../control/config-client";

// The frozen service identities shared with BrandLogo. A saved preset is the
// only proof that a provider belongs to an official service; a custom
// OpenAI-compatible endpoint is never inferred to be OpenAI from its hostname.
export interface ServiceIdentity { name: string; brand: string }
const SERVICES = new Map<string, ServiceIdentity>([
  ["opencode-go", { name: "OpenCode Go", brand: "opencode" }],
  ["commandcode", { name: "Command Code", brand: "commandcode" }],
  ["deepseek", { name: "DeepSeek", brand: "deepseek" }],
  ["openrouter", { name: "OpenRouter", brand: "openrouter" }],
  ["bigmodel", { name: "智谱 BigModel", brand: "zhipu" }],
  ["zai", { name: "Z.ai", brand: "zai" }],
  ["amd-radeon-cloud", { name: "AMD Radeon Cloud", brand: "amdradeoncloud" }],
  ["zro", { name: "Zro", brand: "zro" }],
  ["opendesign", { name: "OpenDesign", brand: "opendesign" }],
  ["ratecloud", { name: "Rate Cloud", brand: "ratecloud" }],
  ["openscale", { name: "OpenScale", brand: "openscale" }],
  ["openkodo", { name: "OpenKodo", brand: "openkodo" }],
]);
const PRESET_BRANDS = new Map([...SERVICES].map(([id, service]) => [id, service.brand]));
const HOST_BRANDS = new Map([
  ["opencode.ai", "opencode"], ["api.commandcode.ai", "commandcode"], ["api.deepseek.com", "deepseek"],
  ["openrouter.ai", "openrouter"], ["amr-link.open-design.ai", "opendesign"],
  ["open.bigmodel.cn", "zhipu"], ["api.z.ai", "zai"], ["developer.amd.com.cn", "amdradeoncloud"],
  ["zro.moonmath.ai", "zro"], ["api.mistral.ai", "mistral"], ["api.cline.bot", "cline"],
  ["llm.rate-cloud.com", "ratecloud"], ["api.openscale.so", "openscale"],
  ["api.openkodo.dev", "openkodo"],
]);
export const MONOCHROME_BRANDS = new Set(["openai", "kimi", "opencode", "commandcode", "openrouter", "opendesign", "zai", "amdradeoncloud", "zro", "cline", "typesafeai"]);

// BrandLogo's existing service resolver: a present but unrecognized preset must
// stay unrecognized, even with a known hostname.
export function serviceBrand(preset: string | null | undefined, baseUrl: string | undefined): string | null {
  if (preset) return PRESET_BRANDS.get(preset) ?? null;
  try { return HOST_BRANDS.get(new URL(baseUrl ?? "").hostname) ?? null; }
  catch { return null; }
}

export interface ProviderDisplayLogo {
  id: string;
  name: string;
  preset?: string | null;
}
export interface ProviderDisplayGroup {
  key: string;
  name: string;
  official: boolean;
  providers: ConfigProvider[];
  logo: ProviderDisplayLogo;
}
type PresetName = { id: string; name: string };

const own = <T,>(record: Record<string, T>, key: string) => Object.hasOwn(record, key) ? record[key] : undefined;

// The full endpoint remains part of the key: scheme, port, path and query all
// distinguish configurations that could route differently. An unparseable URL
// is uncertain and falls back to the saved provider ID.
function customEndpoint(baseUrl: string | undefined): { key: string; label: string } | null {
  const raw = (baseUrl ?? "").trim();
  if (!raw) return null;
  try {
    const url = new URL(raw);
    if (url.protocol !== "http:" && url.protocol !== "https:") return null;
    return { key: `${url.origin}${url.pathname}${url.search}`, label: url.hostname || "自定义服务商" };
  } catch {
    return null;
  }
}

export function providerDisplayGroups(providers: readonly ConfigProvider[], presets: readonly PresetName[] = []): ProviderDisplayGroup[] {
  const catalog: Record<string, string> = Object.create(null);
  for (const preset of presets) catalog[preset.id] = preset.name;
  const groups = new Map<string, ProviderDisplayGroup>();
  for (const provider of providers) {
    let key: string, name: string, official: boolean, logo: ProviderDisplayLogo;
    const service = provider.preset === null ? undefined : SERVICES.get(provider.preset);
    const catalogName = provider.preset === null ? undefined : own(catalog, provider.preset);
    const endpoint = provider.preset === null ? customEndpoint(provider.base_url) : null;
    if (provider.preset !== null && (service || catalogName)) {
      key = `preset:${provider.preset}`;
      name = service?.name ?? catalogName ?? provider.preset;
      official = true;
      logo = { id: provider.id, name, preset: provider.preset };
    } else if (endpoint) {
      key = `endpoint:${endpoint.key}`;
      name = endpoint.label;
      official = false;
      // No preset or base URL means BrandLogo cannot infer an official brand.
      logo = { id: provider.id, name };
    } else {
      key = `provider:${provider.id}`;
      name = "自定义服务商";
      official = false;
      logo = { id: provider.id, name };
    }
    const group = groups.get(key);
    if (group) group.providers.push(provider);
    else groups.set(key, { key, name, official, providers: [provider], logo });
  }
  return [...groups.values()];
}
