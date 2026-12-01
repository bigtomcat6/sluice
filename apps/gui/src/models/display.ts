import { brandName } from "../routepure";

// Short token counts for list rows (1M, 64K, 262K); exact values stay in details or a title.
// Binary multiples keep the binary unit so they agree with the route picker's fmtK.
export function shortTokens(n: number): string {
  if (!Number.isFinite(n) || n === 0) return String(n);
  if (n % 1048576 === 0) return `${n / 1048576}M`;
  if (n % 1024 === 0) return `${n / 1024}K`;
  if (n >= 1e6) return `${+(n / 1e6).toFixed(1)}M`;
  if (n >= 1000) return `${Math.round(n / 1000)}K`;
  return String(n);
}
export const exactTokens = (n: number | null | undefined) => n === null || n === undefined ? "" : n.toLocaleString("en-US");

// Vendor labels that services put before the model name ("Anthropic: Claude Sonnet 4.5"), keyed by
// the brand BrandLogo resolves for the row. Only these are hidden; the stored name is unchanged.
const PREFIXES: Record<string, string[]> = {
  claude: ["anthropic", "claude"], openai: ["openai"], deepseek: ["deepseek"], gemini: ["google", "gemini"],
  zhipu: ["z.ai", "zai", "zhipu", "zhipu ai", "智谱"], kimi: ["moonshotai", "moonshot", "moonshot ai", "kimi"],
  qwen: ["qwen", "alibaba", "通义千问"], minimax: ["minimax"],
  mistral: ["mistral"],
};
export function displayModelName(name: string, logoId: string): string {
  const brand = brandName({ id: logoId, name }).brand, match = /^([^:]{1,32}):\s+(\S.*)$/.exec(name);
  return brand && match && PREFIXES[brand]?.includes(match[1].trim().toLowerCase()) ? match[2] : name;
}

// Split an ID so CSS can ellipsize the middle and keep suffixes such as ":free" visible.
export function splitId(id: string): [string, string] {
  const tail = Math.min(10, Math.floor(id.length / 2));
  return [id.slice(0, id.length - tail), id.slice(id.length - tail)];
}
