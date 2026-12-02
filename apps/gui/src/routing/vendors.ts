import type { ConfigModel, ConfigProvider } from "../control/config-client";
import type { ProviderRecency } from "../control/routing-decode";
import { brandName } from "../routepure";

// Vendors come from brandName(); anything unmapped is "其他" (spec §8.3).
export const OTHER = "other";
const NAMES: Record<string, string> = { deepseek: "DeepSeek", zhipu: "智谱 GLM", kimi: "Kimi", qwen: "通义千问", minimax: "MiniMax", mistral: "Mistral", openai: "OpenAI", claude: "Anthropic", gemini: "Google", typesafeai: "TypeSafe AI", [OTHER]: "其他" };
const ORDER = ["deepseek", "zhipu", "kimi", "qwen", "minimax", "mistral", "openai", "claude", "gemini", "typesafeai", OTHER];
export const vendorOf = (m: Pick<ConfigModel, "id" | "name">) => brandName(m).brand ?? OTHER;
export const vendorName = (vendor: string) => NAMES[vendor] ?? vendor;

export function groupModelsByVendor(models: ConfigModel[]): { vendor: string; name: string; models: ConfigModel[] }[] {
  return ORDER.map(vendor => ({ vendor, name: vendorName(vendor), models: models.filter(m => vendorOf(m) === vendor) })).filter(g => g.models.length);
}

export function usedAgo(at: number, now: number) {
  const min = Math.max(0, Math.floor((now - at) / 60000));
  if (min < 1) return "刚才";
  if (min < 60) return `${min} 分钟前`;
  if (min < 1440) return `${Math.floor(min / 60)} 小时前`;
  return `${Math.floor(min / 1440)} 天前`;
}

const nameOf = (p: ConfigProvider) => p.name ?? p.id;
// Providers that serve `model`, most recently used first. Unknown recency
// (the endpoint failed or is missing) stays explicit and sorts by name.
export function recentProviders(model: string, providers: ConfigProvider[], recency: ProviderRecency | null, now = Date.now()): { shown: string[]; more: boolean; rows: { provider: string; label: string }[] } {
  const offering = providers.filter(p => p.models.some(m => m.model === model)).sort((a, b) => nameOf(a).localeCompare(nameOf(b)));
  let rows: { provider: string; label: string }[];
  if (!recency) rows = offering.map(p => ({ provider: p.id, label: "最近使用：未知" }));
  else {
    const last = new Map(recency.items.filter(i => i.model === model).map(i => [i.provider, Date.parse(i.last_used_at)]));
    rows = [...offering].sort((a, b) => (last.get(b.id) ?? -Infinity) - (last.get(a.id) ?? -Infinity))
      .map(p => ({ provider: p.id, label: last.has(p.id) ? `${usedAgo(last.get(p.id)!, now)}用过` : "没有使用记录" }));
  }
  return { shown: rows.slice(0, 3).map(r => r.provider), more: rows.length > 3, rows };
}
