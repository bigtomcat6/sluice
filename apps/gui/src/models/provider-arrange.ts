import type { ConfigProvider } from "../control/config-client";
import type { ProviderConfig } from "../control/api/schema";
import type { StorageLike } from "../targetgroups/storage";
import { compareQuotaRank, type QuotaTier } from "../quotapure";
import { providerDisplayGroups } from "./provider-groups";

// Arrangement is a local presentation choice. It never changes the configured
// provider order or anything the Core reads for routing.
export type ProviderSort = "quota" | "name" | "manual";
export interface ProviderArrange { sort: ProviderSort; grouped: boolean; order: string[] }
// The subset of a QuotaRank the list needs to order providers and label groups.
export interface ProviderRankLike { tier: QuotaTier; score: number; recoverAt: number | null; settled: boolean }

export const PROVIDER_ARRANGE_KEY = "model-router:provider-arrange:v1";

export function defaultProviderArrange(providerIds: readonly string[]): ProviderArrange {
  return { sort: "quota", grouped: true, order: [...providerIds] };
}

// A manual order keeps every live provider exactly once: removed providers drop
// out and providers added elsewhere join at the end in configuration order.
export function manualProviderOrder(order: readonly string[], providerIds: readonly string[]) {
  const live = new Set(providerIds), seen = new Set<string>(), next: string[] = [];
  for (const id of order) if (live.has(id) && !seen.has(id)) { seen.add(id); next.push(id); }
  for (const id of providerIds) if (!seen.has(id)) { seen.add(id); next.push(id); }
  return next;
}

export function readProviderArrange(storage: StorageLike | undefined, providerIds: readonly string[]): ProviderArrange {
  const fallback = defaultProviderArrange(providerIds);
  if (!storage) return fallback;
  let value: unknown;
  try {
    const text = storage.getItem(PROVIDER_ARRANGE_KEY);
    if (text === null) return fallback;
    value = JSON.parse(text);
  } catch { return fallback; }
  if (!value || typeof value !== "object" || Array.isArray(value)) return fallback;
  const record = value as Record<string, unknown>;
  if (record.sort !== "quota" && record.sort !== "name" && record.sort !== "manual") return fallback;
  if (typeof record.grouped !== "boolean") return fallback;
  if (!Array.isArray(record.order) || !record.order.every(id => typeof id === "string")) return fallback;
  return { sort: record.sort, grouped: record.grouped, order: manualProviderOrder(record.order, providerIds) };
}

export function writeProviderArrange(storage: StorageLike | undefined, arrange: ProviderArrange) {
  if (!storage) return;
  try { storage.setItem(PROVIDER_ARRANGE_KEY, JSON.stringify({ sort: arrange.sort, grouped: arrange.grouped, order: arrange.order })); }
  catch { /* Storage stays optional in restricted WebViews. */ }
}

const indexOf = (list: readonly string[], id: string) => {
  const index = list.indexOf(id);
  return index < 0 ? Infinity : index;
};

// Move one row to the target's visual position: moving down lands after the
// target, moving up lands before it, so a one-step move is always a swap.
export function moveProviderOrder(order: readonly string[], fromId: string, toId: string): string[] {
  const from = indexOf(order, fromId), to = indexOf(order, toId);
  if (!Number.isFinite(from) || !Number.isFinite(to) || from === to) return [...order];
  const next = [...order];
  next.splice(from, 1);
  const target = next.indexOf(toId);
  next.splice(from < to ? target + 1 : target, 0, fromId);
  return next;
}

export interface VisualGroup { key: string; members: readonly string[] }
// Move a whole group block. The members keep their relative order and only the
// blocks are re-sequenced.
export function moveGroupOrder(groups: readonly VisualGroup[], fromKey: string, toKey: string): string[] {
  const from = groups.findIndex(group => group.key === fromKey), to = groups.findIndex(group => group.key === toKey);
  if (from < 0 || to < 0 || from === to) return groups.flatMap(group => [...group.members]);
  const blocks = groups.map(group => ({ key: group.key, members: [...group.members] })), [moved] = blocks.splice(from, 1);
  const target = blocks.findIndex(group => group.key === toKey);
  blocks.splice(from < to ? target + 1 : target, 0, moved);
  return blocks.flatMap(group => group.members);
}

export interface ArrangedGroup {
  key: string;
  name: string;
  // Members in their group order. Their CSS order values are in `orders`.
  members: (ConfigProvider | ProviderConfig)[];
  orders: number[];
  heading: boolean;
  headingOrder: number;
  // Counts cover only members visible under the current search.
  visible: number;
  quotaKnown: boolean;
  remaining: number;
  exhausted: number;
}
export interface ProviderArrangement {
  groups: ArrangedGroup[];
  positions: Map<string, number>;
  // The visual provider sequence used as the starting point for a drag.
  flat: string[];
}

export interface ArrangeInput {
  providers: readonly (ConfigProvider | ProviderConfig)[];
  presets: readonly { id: string; name: string }[];
  arrange: ProviderArrange;
  ranks: ReadonlyMap<string, ProviderRankLike>;
  /** Counts may follow a later refresh while the frozen `ranks` keep row order. */
  countRanks?: ReadonlyMap<string, ProviderRankLike>;
  // False keeps quota priority in configuration order until every row settles.
  ready: boolean;
  visible?: ReadonlySet<string>;
}

const displayName = (provider: ConfigProvider | ProviderConfig) => provider.name?.trim() || provider.id;
const unknownRank: ProviderRankLike = { tier: 4, score: 0, recoverAt: null, settled: false };

export function compareProviderRank(a: ConfigProvider | ProviderConfig, b: ConfigProvider | ProviderConfig, ranks: ReadonlyMap<string, ProviderRankLike>, configIndex: ReadonlyMap<string, number>) {
  // Quota priority shares its tier/score/recovery rule with B3; equal ranks keep
  // the configured order.
  const ranked = compareQuotaRank(ranks.get(a.id) ?? unknownRank, ranks.get(b.id) ?? unknownRank);
  return ranked || (configIndex.get(a.id) ?? 0) - (configIndex.get(b.id) ?? 0);
}

export function arrangeProviders(input: ArrangeInput): ProviderArrangement {
  const { providers, presets, arrange, ranks, ready } = input;
  const countRanks = input.countRanks ?? ranks;
  const visible = input.visible ?? new Set(providers.map(provider => provider.id));
  const configIndex = new Map(providers.map((provider, index) => [provider.id, index]));
  const manualOrder = manualProviderOrder(arrange.order, providers.map(provider => provider.id));
  const manualIndex = new Map(manualOrder.map((id, index) => [id, index]));
  const quotaReady = arrange.sort === "quota" && ready;

  const byName = (a: ConfigProvider | ProviderConfig, b: ConfigProvider | ProviderConfig) =>
    displayName(a).localeCompare(displayName(b), "zh") || (configIndex.get(a.id) ?? 0) - (configIndex.get(b.id) ?? 0);
  const byManual = (a: ConfigProvider | ProviderConfig, b: ConfigProvider | ProviderConfig) =>
    (manualIndex.get(a.id) ?? Infinity) - (manualIndex.get(b.id) ?? Infinity) || (configIndex.get(a.id) ?? 0) - (configIndex.get(b.id) ?? 0);
  const byRank = (a: ConfigProvider | ProviderConfig, b: ConfigProvider | ProviderConfig) => compareProviderRank(a, b, ranks, configIndex);
  const compare = arrange.sort === "name" ? byName : arrange.sort === "manual" ? byManual : quotaReady ? byRank : (a: ConfigProvider | ProviderConfig, b: ConfigProvider | ProviderConfig) => (configIndex.get(a.id) ?? 0) - (configIndex.get(b.id) ?? 0);

  // Snapshot providers share the display fields read by providerDisplayGroups;
  // the document carries the editable ConfigProvider shape.
  const groups = providerDisplayGroups(providers as readonly ConfigProvider[], presets).map(group => {
    const members = [...group.providers].sort(compare);
    const shown = members.filter(member => visible.has(member.id));
    let quotaKnown = false, remaining = 0, exhausted = 0;
    for (const member of shown) {
      const rank = countRanks.get(member.id);
      // Usable data (and an exhausted tier) labels the heading even while a later
      // read is in flight; a provisional loading tier with no data is ignored.
      if (!rank) continue;
      if (rank.tier === 1 || rank.tier === 2) { remaining += 1; quotaKnown = true; }
      if (rank.tier === 5) { exhausted += 1; quotaKnown = true; }
    }
    // Group order follows the best member: the first member after the same sort.
    const sortKey = members[0];
    return { ...group, members, shown, quotaKnown, remaining, exhausted, sortKey, firstConfig: configIndex.get(group.providers[0]?.id ?? "") ?? 0 };
  });
  // The group's position follows its first member by the same rule: best rank,
  // group name, or first manual position.
  if (arrange.grouped) groups.sort((a, b) => {
    if (arrange.sort === "name") return a.name.localeCompare(b.name, "zh") || a.firstConfig - b.firstConfig;
    const left = a.sortKey, right = b.sortKey;
    if (left && right) {
      if (arrange.sort === "manual") return byManual(left, right) || a.firstConfig - b.firstConfig;
      if (quotaReady) return byRank(left, right);
    }
    return a.firstConfig - b.firstConfig;
  });

  const positions = new Map<string, number>(), arranged: ArrangedGroup[] = [];
  let cursor = 0;
  if (!arrange.grouped) {
    const flat = [...providers].sort(compare);
    flat.forEach((provider, index) => positions.set(provider.id, index));
    for (const group of groups) {
      const orders = group.members.map(member => positions.get(member.id) ?? 0);
      arranged.push({ key: group.key, name: group.name, members: group.members, orders, heading: false, headingOrder: 0, visible: group.shown.length, quotaKnown: group.quotaKnown, remaining: group.remaining, exhausted: group.exhausted });
    }
  } else {
    for (const group of groups) {
      // A service group with at least two configured members keeps its heading
      // while any member is visible; filtered counts never hide a real group
      // just because the search narrowed it to one row.
      const heading = group.members.length >= 2 && group.shown.length > 0, headingOrder = cursor;
      if (heading) cursor += 1;
      const orders = group.members.map(member => visible.has(member.id) ? cursor++ : headingOrder);
      arranged.push({ key: group.key, name: group.name, members: group.members, orders, heading, headingOrder, visible: group.shown.length, quotaKnown: group.quotaKnown, remaining: group.remaining, exhausted: group.exhausted });
    }
  }
  const flat = arrange.grouped
    ? groups.flatMap(group => group.members.map(member => member.id))
    : [...providers].sort(compare).map(provider => provider.id);
  return { groups: arranged, positions, flat };
}
