import type { ConfigDocument, Thinking } from "../control/config-client";
import type { Intent } from "../routepure";

export type ThinkingScope = "local" | "global";
export interface ThinkingState { follow: boolean; level: Thinking; scope: ThinkingScope }
// Write rules (spec §8.3): following deletes the route's own value; local may
// store `follow`; global writes models[].thinking and drops the route value,
// with an empty string for `follow` because the global field cannot hold it.
export function thinkingWrite(doc: ConfigDocument, linkId: string, model: string, state: ThinkingState): { linkThinking: Record<string, Thinking>; modelThinking?: Exclude<Thinking, "follow"> | "" } {
  const rest = Object.fromEntries(Object.entries(doc.links.find(l => l.id === linkId)?.thinking ?? {}).filter(([m]) => m !== model));
  if (state.follow) return { linkThinking: rest };
  if (state.scope === "local") return { linkThinking: { ...rest, [model]: state.level } };
  return { linkThinking: rest, modelThinking: state.level === "follow" ? "" : state.level };
}

// Mirror a write into the draft intent that project() understands.
export function applyThinking(intent: Intent, model: string, write: ReturnType<typeof thinkingWrite>) {
  intent.local = { ...intent.local, [model]: Object.hasOwn(write.linkThinking, model) ? write.linkThinking[model] : "inherit" };
  const global = { ...intent.global };
  if (write.modelThinking === undefined) delete global[model]; else global[model] = write.modelThinking || "follow";
  intent.global = global;
}
