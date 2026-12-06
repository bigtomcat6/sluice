import { PROTOCOLS, PROTOCOL_META, type ConfigDocument, type Protocol } from "../control/config-client";
import { hasListQuota } from "../composables/useProviderQuota";
import { providerDisplayGroups } from "./provider-groups";

// The provider grid: one tile per service or protocol. A Core preset tile keeps
// the preset identity; a GUI-known service has no Core preset and only a fixed
// address. Everything else is a custom protocol tile.
export type ProviderSection = "subscription" | "metered" | "custom";
export interface ProviderCatalogTile {
  key: string;
  section: ProviderSection;
  name: string;
  preset: string | null;
  protocol: Protocol;
  base_url: string;
  logo: { id: string; name: string; preset?: string | null; baseUrl?: string };
  quota: boolean;
  added: number;
  summary: string;
  detail: string;
  custom: boolean;
}
export interface ProviderCatalogSection {
  id: ProviderSection;
  title: string;
  hint: string;
  tiles: ProviderCatalogTile[];
}

export const PROVIDER_SECTIONS: readonly { id: ProviderSection; title: string; hint: string }[] = [
  { id: "subscription", title: "订阅套餐", hint: "一个订阅，自带额度" },
  { id: "metered", title: "按量 API", hint: "按用量付费" },
  { id: "custom", title: "自定义", hint: "任何兼容的地址，按协议选" },
];

// GUI-known services whose addresses are frozen here because Core has no
// preset for them yet. Adding another one is one row in this table.
const KNOWN_SERVICES = new Map<string, { name: string; baseUrl: string }>([
  ["clinepass", { name: "ClinePass", baseUrl: "https://api.cline.bot/api/v1" }],
  ["opendesign", { name: "OpenDesign", baseUrl: "https://amr-link.open-design.ai/v1" }],
  ["mistral", { name: "Mistral", baseUrl: "https://api.mistral.ai/v1" }],
]);
const KNOWN_PROVIDER_BASES = new Map<string, string>([...KNOWN_SERVICES].map(([id, service]) => [service.baseUrl, id]));

// The approved grid order. A preset missing from this list still has a home:
// the title list stays fixed and every other Core preset falls into 按量 API.
const SUBSCRIPTION = ["opencode-go", "commandcode", "clinepass", "zro", "amd-radeon-cloud", "opendesign", "mistral", "bigmodel", "openkodo"] as const;
const METERED = ["deepseek", "zai", "openrouter"] as const;

const CUSTOM_SUMMARIES: Record<Protocol, string> = {
  "openai-chat": "Chat Completions",
  "openai-responses": "Responses",
  "anthropic-messages": "Messages",
  gemini: "generateContent",
  ollama: "本机 11434",
  "system-one": "原生 decision",
  "openai-decisions": "决策 · 非流式",
  "gemini-decisions": "决策 · 非流式",
  "openrouter-decisions": "决策 · 非流式",
};

function endpointGroupKey(baseUrl: string): string {
  try {
    const url = new URL(baseUrl);
    if (url.protocol !== "http:" && url.protocol !== "https:") return "";
    return `endpoint:${url.origin}${url.pathname}${url.search}`;
  } catch { return ""; }
}

function hostOf(baseUrl: string): string {
  try { return new URL(baseUrl).host; } catch { return ""; }
}

interface Source {
  preset: string | null;
  id: string;
  name: string;
  baseUrl: string;
}

// A provider is "known" when its saved endpoint is one of the fixed GUI-known
// services. Preset providers are recognized by their preset.
export function knownServiceBase(preset: string | null, baseUrl: string | undefined): string | null {
  if (preset !== null) return null;
  const raw = (baseUrl ?? "").trim();
  return KNOWN_PROVIDER_BASES.get(raw) ?? KNOWN_PROVIDER_BASES.get(raw.replace(/\/$/, "")) ?? null;
}

function addedCount(preset: string | null, baseUrl: string, counts: Map<string, number>): number {
  const key = preset !== null ? `preset:${preset}` : endpointGroupKey(baseUrl);
  return key ? counts.get(key) ?? 0 : 0;
}

function summaryFor(quota: boolean, added: number, baseUrl: string): string {
  const parts = [quota ? "可读额度" : "", added ? `已添加 ${added}` : ""].filter(Boolean);
  if (parts.length) return parts.join(" · ");
  return hostOf(baseUrl) || "固定地址";
}

function detailFor(name: string, baseUrl: string, protocol: Protocol, quota: boolean, added: number): string {
  return [`${name} · ${baseUrl}`, `${protocol} · ${PROTOCOL_META[protocol].label}`, quota ? "可读额度" : "", added ? `已添加 ${added} 个` : ""].filter(Boolean).join(" · ");
}

export function providerCatalog(document: Pick<ConfigDocument, "providers" | "presets">): ProviderCatalogSection[] {
  const counts = new Map(providerDisplayGroups(document.providers, document.presets).map(group => [group.key, group.providers.length]));
  const presets = new Map(document.presets.map(preset => [preset.id, preset]));
  const classes = new Map<string, ProviderSection>([
    ...[...SUBSCRIPTION].map(id => [id, "subscription"] as const),
    ...[...METERED].map(id => [id, "metered"] as const),
  ]);
  const unknown = document.presets.filter(preset => !classes.has(preset.id));
  const bySection: Record<ProviderSection, ProviderCatalogTile[]> = { subscription: [], metered: [], custom: [] };

  function serviceTile(id: string, source: Source): ProviderCatalogTile {
    const preset = source.preset, baseUrl = source.baseUrl;
    const quota = hasListQuota(baseUrl), added = addedCount(preset, baseUrl, counts);
    return {
      key: preset !== null ? preset : id,
      section: "subscription", name: source.name, preset, protocol: "openai-chat", base_url: baseUrl,
      logo: { id: preset ?? id, name: source.name, preset, baseUrl }, quota, added,
      summary: summaryFor(quota, added, baseUrl),
      detail: detailFor(source.name, baseUrl, "openai-chat", quota, added), custom: false,
    };
  }

  // A fixed subscription order keeps the approved table stable; a missing
  // preset or known service simply does not render that tile.
  for (const id of SUBSCRIPTION) {
    const preset = presets.get(id);
    if (preset) { bySection.subscription.push(serviceTile(id, { preset: preset.id, id, name: preset.name, baseUrl: preset.base_url })); continue; }
    const known = KNOWN_SERVICES.get(id);
    if (known) bySection.subscription.push(serviceTile(id, { preset: null, id, name: known.name, baseUrl: known.baseUrl }));
  }
  const metered: Source[] = [];
  for (const id of METERED) {
    const preset = presets.get(id);
    if (preset) metered.push({ preset: preset.id, id, name: preset.name, baseUrl: preset.base_url });
  }
  for (const preset of unknown) metered.push({ preset: preset.id, id: preset.id, name: preset.name, baseUrl: preset.base_url });
  for (const source of metered) {
    const tile = serviceTile(source.id, source);
    tile.section = "metered";
    bySection.metered.push(tile);
  }
  for (const protocol of PROTOCOLS) {
    bySection.custom.push({
      key: `protocol:${protocol}`, section: "custom", name: protocol === "openai-chat" ? "OpenAI 兼容" : PROTOCOL_META[protocol].label,
      preset: null, protocol, base_url: PROTOCOL_META[protocol].base,
      logo: { id: `protocol-${protocol}`, name: PROTOCOL_META[protocol].label, preset: null },
      quota: false, added: 0, summary: CUSTOM_SUMMARIES[protocol],
      detail: `自定义 ${PROTOCOL_META[protocol].label} · ${PROTOCOL_META[protocol].base} → ${PROTOCOL_META[protocol].path}`, custom: true,
    });
  }
  return PROVIDER_SECTIONS.map(section => ({ ...section, tiles: bySection[section.id] }));
}
