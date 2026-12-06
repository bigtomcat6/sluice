import {
  groupCards,
  isConversationProtocol,
  MAX_DEPTH,
  reachableProviders,
  type Card,
  type ConfigDocument,
  type ConfigLink,
  type ConfigProvider,
  type ConversationProtocol,
  type PolicyGroup,
} from "../control/config-client";
import { instanceName, providerName } from "../routepure";
import type { RouteProtocol, RouteProtocolProjection } from "../transport/opencode-config";

const LABELS: Record<ConversationProtocol, string> = {
  "openai-chat": "Chat",
  "openai-responses": "Responses",
  "anthropic-messages": "Messages",
  gemini: "Gemini",
  ollama: "Ollama",
};

const ROUTE_WIRE: Record<RouteProtocol, ConversationProtocol> = {
  chat: "openai-chat",
  responses: "openai-responses",
};

export const routeProtocolLabel = (protocol: RouteProtocol): string => LABELS[ROUTE_WIRE[protocol]];
export const protocolLabel = (protocol: ConversationProtocol): string => LABELS[protocol];

export interface CandidateProtocol {
  provider: string;
  model: string;
  protocol: ConversationProtocol;
  supported: boolean;
}

// Resolve one real provider/model pair exactly as Core's D policy selects a
// wire: a model-level responses_only requirement always uses Responses;
// otherwise the provider's primary protocol is the fallback and the route
// protocol is supported only when the primary or an additional protocol
// declares it. An unreadable provider/model protocol returns null so no badge
// claims a conversion that is not known.
export function candidateProtocol(
  doc: Pick<ConfigDocument, "providers">,
  candidate: { provider: string; model?: string },
  fallbackModel: string,
  routeProtocol: RouteProtocol,
): CandidateProtocol | null {
  const model = candidate.model ?? fallbackModel;
  if (!model) return null;
  const provider = doc.providers.find(item => item.id === candidate.provider);
  if (!provider || !isConversationProtocol(provider.protocol)) return null;
  const configured = provider.models.find(item => item.model === model);
  if (!configured) return null;
  if (configured.responses_only) {
    return { provider: provider.id, model, protocol: "openai-responses", supported: routeProtocol === "responses" };
  }
  const wanted = ROUTE_WIRE[routeProtocol];
  const supported = provider.protocol === wanted || (provider.additional_protocols ?? []).includes(wanted);
  return {
    provider: provider.id,
    model,
    // Report the wire the conversion actually selects, not just the primary:
    // an additional protocol that matches the route is the wire in use.
    protocol: supported ? wanted : provider.protocol,
    supported,
  };
}

// A route is decision-only only when every statically selectable leaf resolves
// to System One, mirroring Core's conversation reachability rather than just
// the current public model. Instance routes inspect their actual instance
// leaves; legacy routes can select any provider compatible with a declared
// model. Missing information is not proof that a route is decision-only.
function decisionOnly(doc: ConfigDocument, link: ConfigLink): boolean {
  const providers = new Map(doc.providers.map(provider => [provider.id, provider]));
  const resolved = new Set<ConfigProvider>();
  let missing = false;
  const consider = (providerId: string, model: string) => {
    const provider = providers.get(providerId);
    if (!provider) {
      missing = true;
      return;
    }
    if (provider.models.some(item => item.model === model)) resolved.add(provider);
  };
  if (link.spec_mode !== undefined) {
    const visit = (card: Card, depth: number, path: string[]) => {
      if (depth > MAX_DEPTH) return;
      if ("provider" in card) {
        if (card.model !== undefined) consider(card.provider, card.model);
        return;
      }
      if (path.includes(card.group)) return;
      const group = doc.groups.find(item => item.id === card.group);
      if (!group) {
        missing = true;
        return;
      }
      for (const child of groupCards(group)) visit(child, depth + 1, [...path, group.id]);
    };
    for (const card of link.route) visit(card, 1, []);
  } else {
    const models = [...new Set([link.model, ...link.models].filter(Boolean))];
    if (reachableProviders(doc, link.route).some(providerId => !providers.has(providerId))) return false;
    for (const provider of doc.providers) {
      if (provider.models.some(item => models.includes(item.model))) resolved.add(provider);
    }
  }
  if (missing || resolved.size === 0) return false;
  return [...resolved].every(provider => provider.protocol === "system-one");
}

// The route protocol is the package OpenCode actually points at; never infer
// it from the list. A decision-only route and any unknown projection hide it.
export function resolveRouteProtocol(
  doc: ConfigDocument,
  link: ConfigLink | undefined,
  projections: readonly RouteProtocolProjection[] | null | undefined,
): RouteProtocol | null {
  if (!link) return null;
  const protocol = projections?.find(row => row.route === link.id)?.protocol ?? null;
  if (!protocol || decisionOnly(doc, link)) return null;
  return protocol;
}

export interface GroupProtocolSummary {
  labels: string[];
  text: string;
  title: string;
}

interface GroupMemberProtocol extends CandidateProtocol {
  name: string;
}

function groupMembers(
  doc: ConfigDocument,
  group: PolicyGroup,
  routeModel: string,
  routeProtocol: RouteProtocol,
): GroupMemberProtocol[] {
  const members: GroupMemberProtocol[] = [];
  const seenGroups = new Set<string>();
  const seenCandidates = new Set<string>();
  const visit = (current: PolicyGroup, depth: number) => {
    if (depth > MAX_DEPTH || seenGroups.has(current.id)) return;
    seenGroups.add(current.id);
    for (const card of groupCards(current)) {
      if ("group" in card) {
        const child = doc.groups.find(item => item.id === card.group);
        if (child) visit(child, depth + 1);
        continue;
      }
      const resolved = candidateProtocol(doc, card, routeModel, routeProtocol);
      if (!resolved) continue;
      const key = `${resolved.provider}\0${resolved.model}`;
      if (seenCandidates.has(key)) continue;
      seenCandidates.add(key);
      members.push({
        ...resolved,
        name: card.model === undefined ? providerName(doc, card.provider) : instanceName(doc, card.provider, card.model),
      });
    }
  };
  visit(group, 1);
  return members;
}

export function groupProtocolSummary(
  doc: ConfigDocument,
  group: PolicyGroup,
  routeModel: string,
  routeProtocol: RouteProtocol,
): GroupProtocolSummary | null {
  const members = groupMembers(doc, group, routeModel, routeProtocol);
  const labels = [...new Set(members.filter(member => !member.supported).map(member => protocolLabel(member.protocol)))];
  if (!labels.length) return null;
  const parts = members.map(member => `${member.name} ${member.supported ? "收" : "只收"} ${protocolLabel(member.protocol)}`);
  return {
    labels,
    text: `含 ${labels.join("、")}`,
    title: `${group.name || group.id}里 ${parts.join("，")}。逐个成员看右侧实际顺序。`,
  };
}

export function protocolBadgeTitle(name: string, protocol: ConversationProtocol, routeProtocol: RouteProtocol): string {
  const actual = protocolLabel(protocol);
  const reasoning = protocol === "ollama"
    ? "上一轮的加密推理会丢掉，推理文字保留。"
    : "上一轮的推理内容不会带过去，对话照常继续。";
  return `${name} 只收 ${actual}。轮到这里时，Sluice 把 ${routeProtocolLabel(routeProtocol)} 请求转成 ${actual} 发出。${reasoning}`;
}
