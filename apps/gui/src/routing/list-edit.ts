import { cardKey, cardRowKey, specModeOf, type Card, type ConfigDocument, type SpecMode } from "../control/config-client";
import { offers } from "../routepure";

export { cardKey };
export const rowKey = cardRowKey;
// Rebuild a card from the option spelling used by list and rule selectors.
export function cardFromKey(value: string): Card {
  if (value.startsWith("group:")) return { group: value.slice(6) };
  const rest = value.slice("provider:".length), [provider, model] = rest.split("\0");
  return { provider: provider!, ...(model === undefined ? {} : { model }) };
}
export const modelsFor = (doc: ConfigDocument, provider: string): string[] => doc.models.filter(m => offers(doc, provider, m.id)).map(m => m.id);
// Every concrete provider/model instance plus every group on the same plane.
// A converted list mixes models and may only reference converted groups; a
// legacy list keeps provider-only cards and may still reference legacy
// allocation groups exactly as before. An instance allocation group is the one
// direct-only instance list: it never offers a group reference.
export function cardChoices(doc: ConfigDocument, spec_mode: SpecMode | undefined, excludeGroup?: string, allocation = false): Card[] {
  const groups = doc.groups.filter(g => g.id !== excludeGroup && (spec_mode === undefined ? specModeOf(g) === undefined : specModeOf(g) !== undefined)).map(g => ({ group: g.id }) as Card);
  if (spec_mode === undefined) return [...doc.providers.map(p => ({ provider: p.id }) as Card), ...groups];
  const instances = doc.providers.flatMap(p => p.models.filter(m => doc.models.some(x => x.id === m.model)).map(m => ({ provider: p.id, model: m.model }) as Card));
  return allocation ? instances : [...instances, ...groups];
}
// Pure list edits for the target area and the failover-group editor. Each
// returns a new array; out-of-range moves return the list unchanged.
export function moveCard(list: Card[], from: number, to: number): Card[] {
  if (from < 0 || from >= list.length || to < 0 || to >= list.length || from === to) return list;
  const next = [...list], [card] = next.splice(from, 1);
  next.splice(to, 0, card);
  return next;
}
export function removeCard(list: Card[], i: number): Card[] {
  return i < 0 || i >= list.length ? list : list.filter((_, j) => j !== i);
}
export function addCard(list: Card[], c: Card, at = list.length): Card[] {
  if (list.some(x => cardKey(x) === cardKey(c))) return list;
  const next = [...list];
  next.splice(Math.max(0, Math.min(at, list.length)), 0, c);
  return next;
}
// Cards that are not on the list, matching `query` by id or name. Instance
// mode lists every provider/model pair and every instance group; an instance
// allocation group lists only direct provider/model pairs. Legacy keeps
// provider-only cards and may reference any legacy group, including an old
// allocation group exactly as before.
export function notParticipating(doc: ConfigDocument, list: Card[], query: string, spec_mode?: SpecMode, allocation = false): Card[] {
  const used = new Set(list.map(cardKey)), q = query.trim().toLowerCase();
  const hit = (id: string, name?: string) => !q || id.toLowerCase().includes(q) || (name ?? "").toLowerCase().includes(q);
  if (spec_mode !== undefined) {
    const instances = doc.providers.flatMap(p => p.models
      .filter(m => doc.models.some(x => x.id === m.model))
      .map(m => ({ provider: p.id, model: m.model, providerName: p.name, modelName: doc.models.find(x => x.id === m.model)?.name })))
      .filter(m => hit(m.provider, m.providerName) || hit(m.model, m.modelName))
      .map(({ provider, model }) => ({ provider, model }) as Card);
    if (allocation) return instances.filter(c => !used.has(cardKey(c)));
    return [...instances, ...doc.groups.filter(g => specModeOf(g) !== undefined && hit(g.id, g.name)).map(g => ({ group: g.id }) as Card)].filter(c => !used.has(cardKey(c)));
  }
  const cards: Card[] = [
    ...doc.providers.filter(p => hit(p.id, p.name)).map(p => ({ provider: p.id }) as Card),
    ...doc.groups.filter(g => hit(g.id, g.name) && specModeOf(g) === undefined).map(g => ({ group: g.id }) as Card),
  ];
  return cards.filter(c => !used.has(cardKey(c)));
}
// A temporary switch may pick any provider that serves the model, on the list or not.
export function pinChoices(doc: ConfigDocument, model: string): string[] {
  return doc.providers.filter(p => offers(doc, p.id, model)).map(p => p.id);
}
