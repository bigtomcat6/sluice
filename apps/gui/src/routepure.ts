import type { AllocationMode } from "./control/allocation";
import { cardKey, declaredLimits, decodeCard, DEFAULT_ATTEMPTS, instanceSpec, instanceThinkingModels, isThinking, MAX_ROUTE, reachableProviders, resolveCapabilities, specModeOf, validLinkID, type Card, type ConfigDocument, type ConfigLink, type ConfigModel, type LinkFirstTokenTimeout, type SpecMode, type Thinking } from "./control/config-client";

export const levelNames: Record<Thinking | "inherit", string> = { inherit: "跟随全局", follow: "跟随 OpenCode", off: "关闭", low: "低", medium: "中", high: "高", max: "最高", on: "开启" };
export const levelShort: Record<Thinking, string> = { follow: "跟随", off: "off", low: "low", medium: "mid", high: "high", max: "max", on: "on" };
export const allocationModeText = (mode: AllocationMode) => ({ sequential: "顺序分配", balanced: "均衡分配", quota_first: "额度优先", pace: "按节奏", fastest: "速度优先", weighted: "按权重" } as const)[mode];
// The trial input estimate D2 is deliberately not called a token count or a
// proven upper bound; it is the compact final body's UTF-8 bytes + 1024.
export const INSTANCE_TRIAL_NOTE = "容量筛选为试用估算：最终请求体 UTF-8 字节数 + 1024，不是精确 token 计数，也不是经证明的上限。";
export type Region = "switch" | "route" | "new";
export type Kind = "model" | "target";
// pin: undefined keeps the live pin, null restores list order, a string pins that provider.
// spec_mode: undefined keeps the saved mode; min/max explicitly converts a legacy list.
// spec_mode null is the draft-only "new route stays legacy" spelling; existing
// routes cannot go back to legacy.
export interface Intent { model?: string; spec_mode?: SpecMode | null; route?: Card[]; attempts?: number; first_token_timeout?: LinkFirstTokenTimeout | null; pin?: string | null; removeModels?: string[]; local?: Record<string, Thinking | "inherit">; global?: Record<string, Thinking>; name?: string }
// Keys written by pre-v5 GUI builds. A stash carrying any of them is dropped whole.
export const LEGACY_INTENT_KEYS = ["provider", "targetGroup", "removeProviders", "failover", "target_group", "selections"];
export interface Recent { models: string[]; targets: Record<string, string[]> }
export interface Stash { at: number; intent: Intent }
export interface LocalState { stash: Record<string, Stash>; recent: Record<string, Recent>; deleted: string[] }
export const modelName = (doc: ConfigDocument, id: string) => doc.models.find(m => m.id === id)?.name ?? id;
export const providerName = (doc: ConfigDocument, id: string | null) => doc.providers.find(p => p.id === id)?.name ?? id ?? "（还没选目标）";
export const offers = (doc: ConfigDocument, provider: string | null, model: string) => !!doc.providers.find(p => p.id === provider)?.models.some(m => m.model === model);
export const upstream = (doc: ConfigDocument, provider: string, model: string) => doc.providers.find(p => p.id === provider)?.models.find(m => m.model === model)?.upstream ?? model;
export const fmtK = (n: number) => n % 1048576 === 0 ? `${n / 1048576}M` : `${Math.round(n / 1024)}K`;
export const ago = (at: number, now = Date.now()) => { const min = Math.max(0, Math.round((now - at) / 60000)); return min < 1 ? "刚才" : min < 60 ? `${min} 分钟前` : `${Math.round(min / 60)} 小时前`; };
const uniq = <T>(xs: T[]) => [...new Set(xs)];
const own = <T>(values: Record<string, T> | undefined, key: string): T | undefined => values && Object.hasOwn(values, key) ? values[key] : undefined;
export function effThink(doc: ConfigDocument, route: ConfigLink | undefined, model: string): { level: Thinking; source: string } {
  if (route?.thinking && Object.hasOwn(route.thinking, model)) return { level: route.thinking[model], source: "本次" };
  const global = doc.models.find(m => m.id === model)?.thinking;
  return global ? { level: global, source: "全局" } : { level: "follow", source: "OpenCode" };
}
export function project(base: ConfigDocument, id: string, intent: Intent, currentPin: string | null) {
  const document = structuredClone(base);
  let route = document.links.find(l => l.id === id);
  const pin = intent.pin === undefined ? currentPin : intent.pin;
  if (!route) {
    // A new route exists only in the projection until Core accepts it. New
    // direct lists default to the explicit min instance plane.
    if (!intent.model) return { document, route, pin };
    route = { id: intent.name ?? "", models: [intent.model], model: intent.model, ...(intent.spec_mode === null ? {} : { spec_mode: "min" as const }), route: [], attempts: DEFAULT_ATTEMPTS };
    document.links.push(route);
  }
  route.models = route.models.filter(m => !intent.removeModels?.includes(m));
  if (intent.model) { if (!route.models.includes(intent.model)) route.models.push(intent.model); route.model = intent.model; }
  if (intent.spec_mode === null) delete route.spec_mode; else if (intent.spec_mode !== undefined) route.spec_mode = intent.spec_mode;
  if (intent.route) route.route = intent.route.map(c => ({ ...c }));
  if (intent.attempts !== undefined) route.attempts = intent.attempts;
  if (intent.first_token_timeout === null) delete route.first_token_timeout;
  else if (intent.first_token_timeout !== undefined) route.first_token_timeout = { ...intent.first_token_timeout };
  const keys = route.spec_mode === undefined ? route.models : instanceThinkingModels(document, route.route);
  route.thinking = Object.fromEntries(Object.entries(route.thinking ?? {}).filter(([m]) => keys.includes(m)));
  for (const [m, level] of Object.entries(intent.local ?? {})) {
    if (!keys.includes(m)) continue;
    if (level === "inherit") delete route.thinking[m]; else route.thinking[m] = level;
  }
  for (const [m, level] of Object.entries(intent.global ?? {})) {
    const model = document.models.find(x => x.id === m); if (!model) continue;
    if (level === "follow") delete model.thinking; else model.thinking = level;
  }
  return { document, route, pin };
}
export const instanceName = (doc: ConfigDocument, provider: string, model: string) => `${providerName(doc, provider)} · ${modelName(doc, model)}`;
export const cardName = (doc: ConfigDocument, c: Card) => "provider" in c ? c.model === undefined ? providerName(doc, c.provider) : instanceName(doc, c.provider, c.model) : doc.groups.find(g => g.id === c.group)?.name ?? c.group;
export const listText = (doc: ConfigDocument, list: Card[]) => list.length ? list.map(c => cardName(doc, c)).join(" → ") : "名单为空";
// Display of one instance's effective numeric/capability declaration. The
// legacy fallback is the fixed global projection, not an independent spec.
export function instanceSpecLabel(doc: ConfigDocument, provider: string, model: string): { text: string; explicit: boolean } | null {
  const spec = instanceSpec(doc, provider, model);
  if (!spec) return null;
  const wire = doc.providers.find(p => p.id === provider)?.models.find(m => m.model === model);
  const explicit = !!wire?.spec;
  // Capabilities follow the same precedence as routing. The fixed legacy
  // numeric projection must not make a globally closed tool capability look on.
  const caps = resolveCapabilities(doc.models.find(m => m.id === model)?.capabilities, wire?.spec, wire?.declared_capabilities);
  const text = [caps.tools ? "工具" : "无工具", caps.images ? "图片声明" : "无图片"].join("、");
  // The input cap is a separate declaration; absence stays absent rather than
  // being displayed as an inferred total window.
  const input = spec.input_limit === undefined ? "" : ` / 最大输入 ${fmtK(spec.input_limit)}`;
  return { text: `上下文 ${fmtK(spec.context_limit)}${input} / 输出 ${fmtK(spec.output_limit)} · ${text}`, explicit };
}
// Providers the list can reach on any branch that do not serve the model. An
// instance list has no shared-model requirement, so it never reports any.
export const incompatibleProviders = (doc: ConfigDocument, list: Card[], model: string, spec_mode?: SpecMode) => spec_mode !== undefined ? [] : reachableProviders(doc, list).filter(p => doc.providers.some(x => x.id === p) && !offers(doc, p, model));
export function nameError(name: string, doc: ConfigDocument) {
  if (!name) return "先起个名字";
  if (name.length > 32) return "最多 32 个字符";
  if (!validLinkID(name)) return "只能用小写字母、数字、- 和 _，并且以小写字母开头";
  return doc.links.some(l => l.id === name) ? `已经有一条叫 ${name} 的路由` : "";
}
export function review(base: ConfigDocument, id: string, intent: Intent, currentPin: string | null, unavailable: Record<string, string> = {}) {
  const result = { items: [] as string[], warnings: [] as string[], notes: [] as string[], block: "", shrink: false, incompatible: [] as string[] };
  const old = base.links.find(l => l.id === id), p = project(base, id, intent, currentPin), next = p.route;
  const mn = (m: string) => modelName(base, m), pn = (p: string | null) => providerName(base, p);
  const limitName = (key: string | undefined) => key && key.includes("/") ? instanceName(p.document, ...(key.split("/") as [string, string])) : key ? mn(key) : "";
  const instanceMode = !!next && next.spec_mode !== undefined;
  if (next) result.incompatible = incompatibleProviders(p.document, next.route, next.model, next.spec_mode);
  const unresolved = next?.route.filter(c => instanceMode && "provider" in c && !!c.provider && c.model === undefined).map(c => "provider" in c ? pn(c.provider) : "") ?? [];
  const blockIncompatible = () => {
    if (unresolved.length) return `名单已转换为实例语义，但 ${unresolved.join("、")} 还没有选择具体模型；请为每个成员选好模型再保存`;
    if (next?.route.some(c => instanceMode && "group" in c && p.document.groups.find(g => g.id === c.group) && specModeOf(p.document.groups.find(g => g.id === c.group)!) === undefined)) return "名单已转换为实例语义，但还引用了未转换的 legacy 组；请先转换该组或换掉它";
    if (!instanceMode && result.incompatible.length) return `${result.incompatible.map(pn).join("、")} 不支持 ${mn(next!.model)}；换个模型，或先把它们移出名单`;
    if (!instanceMode && p.pin && !offers(p.document, p.pin, next!.model)) return `${pn(p.pin)} 不支持 ${mn(next!.model)}，不能置顶`;
    return "";
  };
  if (instanceMode) result.notes.push(INSTANCE_TRIAL_NOTE);
  if (instanceMode && next?.spec_mode === "max") result.notes.push("max 表示各成员逐项上限的可选范围（能力取并集），不代表某一个成员同时支持这些上限的组合；请求仍由当前命中的同一个实例完整承接。");
  if (!old || !next) {
    result.block = nameError(intent.name ?? "", base) || (!intent.model ? "再选一个模型" : blockIncompatible());
    if (!result.block && !next?.route.length) result.notes.push("名单为空：创建后请求会报“没有可用提供商”，可以先创建，再在目标区加入实例或组。");
    if (!result.block) result.notes.push("创建后，要把接入片段加进 OpenCode，再重启一次 OpenCode。");
    return result;
  }
  // An explicit mode:"off" is savable on its own. Inherit is the canonical
  // absence; off with zero seconds is also canonical. Show both a mode change
  // and a custom-seconds change, and block invalid custom seconds before save.
  const oldTimeout = old.first_token_timeout;
  const newTimeout = next.first_token_timeout;
  const oldMode = oldTimeout?.mode ?? "inherit";
  const newMode = newTimeout?.mode ?? "inherit";
  const timeoutLabel = (mode: string) => ({ inherit: "跟随全局", custom: "自定义", off: "不启用" } as Record<string, string>)[mode] ?? mode;
  if (oldMode !== newMode) {
    const detail = newMode === "custom" && newTimeout?.mode === "custom" ? `（${newTimeout.seconds} 秒）`
      : newMode === "inherit" ? `（全局 ${p.document.first_token_timeout?.enabled ? `${p.document.first_token_timeout.seconds} 秒` : "未启用"}）` : "";
    result.items.push(`首字超时：${timeoutLabel(oldMode)} → ${timeoutLabel(newMode)}${detail}`);
  } else if (oldMode === "custom" && newMode === "custom" && oldTimeout?.mode === "custom" && newTimeout?.mode === "custom" && oldTimeout.seconds !== newTimeout.seconds) {
    result.items.push(`首字超时：${oldTimeout.seconds} 秒 → ${newTimeout.seconds} 秒`);
  }
  if (newTimeout?.mode === "custom" && (!Number.isSafeInteger(newTimeout.seconds) || newTimeout.seconds < 5 || newTimeout.seconds > 600)) result.block = "首字超时自定义值必须是 5–600 的整数秒";
  if (old.spec_mode === undefined && next.spec_mode !== undefined) {
    result.items.push(`名单从 legacy 转换为 ${next.spec_mode} 实例语义：按成员顺序尝试，旧置顶不再参与（不会删除）`);
    result.notes.push("首次保存会为名单涉及的实例实体化独立规格，之后不再跟随全局模型规格。");
  }
  if (old.spec_mode !== undefined && next.spec_mode !== undefined && old.spec_mode !== next.spec_mode) result.items.push(`聚合模式 ${old.spec_mode} → ${next.spec_mode}`);
  if (old.spec_mode !== undefined && next.spec_mode === undefined) result.block = "实例名单不能改回 legacy；要保留旧语义请新建一条路由";
  if (old.model !== next.model) result.items.push(`改用 ${mn(next.model)}，原来是 ${mn(old.model)}`);
  if (old.route.map(cardKey).join("|") !== next.route.map(cardKey).join("|")) result.items.push(`名单：${listText(p.document, next.route)}（原来 ${listText(base, old.route)}）`);
  // A route send budget is either the explicit -1 unlimited sentinel or a
  // numeric 1-4; zero is never a policy value.
  if (old.attempts !== next.attempts) result.items.push(old.attempts === -1 || next.attempts === -1
    ? `最多尝试 ${old.attempts === -1 ? "无限制" : `${old.attempts} 次`} → ${next.attempts === -1 ? "无限制" : `${next.attempts} 次`}`
    : `最多尝试 ${old.attempts} → ${next.attempts} 次`);
  if (next.spec_mode === undefined && p.pin !== currentPin) result.items.push(p.pin ? `置顶 ${pn(p.pin)}${currentPin ? `（原来置顶 ${pn(currentPin)}）` : ""}` : `恢复名单顺序（取消置顶 ${pn(currentPin)}）`);
  if (next.spec_mode !== undefined && (intent.pin !== undefined || currentPin !== null)) result.warnings.push("实例名单不支持置顶；草稿里的置顶不会提交，已保存的旧置顶也不会删除。要优先某个成员，请调整成员顺序。");
  for (const [a, b, title, name] of [[old.models, next.models, "模型", mn]] as const) {
    for (const value of b) if (!a.includes(value)) result.items.push(`${name(value)} 加入${title}列表`);
    for (const value of a) if (!b.includes(value)) result.items.push(`${name(value)} 移出${title}列表`);
  }
  for (const m of Object.keys(intent.local ?? {})) {
    const a = own(old.thinking, m) ?? "inherit", b = own(next.thinking, m) ?? "inherit";
    if (a !== b) result.items.push(`${mn(m)} 的思考程度（本次）：${levelNames[a]} → ${levelNames[b]}`);
  }
  for (const m of Object.keys(intent.global ?? {})) {
    const a = base.models.find(x => x.id === m)?.thinking ?? "follow", b = p.document.models.find(x => x.id === m)?.thinking ?? "follow";
    if (a === b) continue;
    const others = base.links.filter(l => l.id !== id && (l.spec_mode === undefined ? l.models : instanceThinkingModels(base, l.route)).includes(m));
    const affected = others.filter(l => !l.thinking || !Object.hasOwn(l.thinking, m)).map(l => l.id), own = others.filter(l => l.thinking && Object.hasOwn(l.thinking, m)).map(l => l.id);
    result.items.push(`${mn(m)} 的思考程度（全局）：${levelNames[a]} → ${levelNames[b]}${affected.length ? `，也会影响 ${affected.join("、")}` : "，没有其他跟随全局的路由"}${own.length ? `（${own.join("、")} 有单独设置，不受影响）` : ""}`);
  }
  const a = declaredLimits(base, old), b = declaredLimits(p.document, next), shrink: string[] = [], grow: string[] = [];
  for (const [label, av, bv] of [["上下文", a.context, b.context], ["输出", a.output, b.output]] as const) {
    if (bv < av) shrink.push(`${label} ${fmtK(av)} → ${fmtK(bv)}`); else if (bv > av) grow.push(`${label} ${fmtK(av)} → ${fmtK(bv)}`);
  }
  if (shrink.length) { result.shrink = true; result.warnings.push(`宣告的上限会变小（${shrink.join("，")}，由 ${limitName(b.context < a.context ? b.contextModels[0] : b.outputModels[0])} 决定）。要重新复制接入片段并重启 OpenCode 才生效；重启前 OpenCode 仍按原来的上限发送，已经很长的会话可能被上游拒绝。不想重启，可以把这个模型放进一条新路由。`); }
  if (grow.length) result.notes.push(`宣告的上限会变大（${grow.join("，")}）。重新复制接入片段并重启 OpenCode 后才用得上；不重启也能正常用。`);
  if (next.spec_mode === undefined && p.pin && p.pin !== currentPin && own(unavailable, p.pin)) result.warnings.push(`${pn(p.pin)} 最近一次本地观察读不到凭据，置顶后请求可能失败。${own(unavailable, p.pin)}`);
  if (!result.block) {
    const groupOf = (c: Card) => "group" in c ? p.document.groups.find(g => g.id === c.group) : undefined;
    if (!next.models.includes(next.model)) result.block = "当前模型不能移出列表";
    else if (new Set(next.route.map(cardKey)).size !== next.route.length) result.block = "名单里有重复的实例或组，请先移出重复项";
    else if (next.route.some(c => "group" in c && !groupOf(c))) result.block = "名单里有已经不存在的组，请移出后再生效";
    else if (instanceMode && next.route.some(c => "provider" in c && c.model !== undefined && !offers(p.document, c.provider, c.model))) result.block = "名单里有提供商没有声明的模型实例，请换掉或移出后再保存";
    else if (!instanceMode && next.route.some(c => "provider" in c && c.model !== undefined)) result.block = "legacy 名单不能直接放实例成员；把模式改为 min 或 max 后再保存";
    else if (!instanceMode && next.route.some(c => "group" in c && groupOf(c) && specModeOf(groupOf(c)!) !== undefined)) result.block = "legacy 名单不能引用实例组；把模式改为 min 或 max，或换掉这个组";
    else result.block = blockIncompatible();
  }
  return result;
}
export function candidates(doc: ConfigDocument, route: ConfigLink | undefined, kind: Kind, model: string, provider: string | null, query: string, recent: Recent = { models: [], targets: {} }) {
  const q = query.trim().toLowerCase(), selected = kind === "model" ? model : provider;
  const all = (kind === "model" ? doc.models.map(m => m.id) : doc.providers.filter(p => offers(doc, p.id, model)).map(p => p.id)).filter(id => id !== selected);
  const name = kind === "model" ? (id: string) => modelName(doc, id) : (id: string) => providerName(doc, id);
  const empty = kind === "model" ? "暂无其他模型，可在「模型」页添加。" : `暂无其他目标提供 ${modelName(doc, model)}。`;
  if (!all.length) return { ids: [], foot: "", empty };
  if (q) return { ids: all.filter(id => id.toLowerCase().includes(q) || name(id).toLowerCase().includes(q)), foot: "", empty: kind === "model" ? `没有匹配「${query}」的其他模型。` : `没有匹配「${query}」、又提供 ${modelName(doc, model)} 的其他目标。` };
  const history = kind === "model" ? recent.models : own(recent.targets, model) ?? [];
  const ids = uniq([...history, ...(kind === "model" ? route?.models ?? [] : []), ...all].filter(id => all.includes(id))).slice(0, 5);
  return { ids, foot: all.length > ids.length ? `还有 ${all.length - ids.length} 个，输入名字搜索。` : "", empty };

}
export interface Badge { text: string; bad: boolean; kind: string }
export function fitBadges(available: number, widths: number[]): boolean[] {
  let used = 0, fits = true;
  return widths.map((width, index) => { used += width + (index ? 4 : 0); fits &&= used <= available; return fits; });
}
export function modelBadges(doc: ConfigDocument, route: ConfigLink | undefined, id: string, selected: string): Badge[] {
  const m = doc.models.find(m => m.id === id)!, ref = doc.models.find(m => m.id === selected), limits = route && declaredLimits(doc, route);
  const add = !!route && !route.models.includes(id), out: Badge[] = [];
  if (id === selected) out.push({ text: "✓", bad: false, kind: "cur" }); else if (id === route?.model) out.push({ text: "●", bad: false, kind: "live" });
  for (const [value, other, declared, prefix] of [[m.context_limit, ref?.context_limit, limits?.context, ""], [m.output_limit, ref?.output_limit, limits?.output, "↑"]] as const) {
    const bad = add && declared !== undefined && value < declared;
    if (bad || value !== other) out.push({ text: prefix + fmtK(value), bad, kind: "" });
  }
  if (add) out.push({ text: "+", bad: false, kind: "add" });
  return out;
}
// Mistral's related model families share its mark but keep their own names.
const brands = [["deepseek", "deepseek", "DeepSeek "], ["glm", "zhipu", "GLM "], ["kimi", "kimi", "Kimi "], ["qwen", "qwen", "Qwen"], ["minimax", "minimax", "MiniMax "], ["mistral", "mistral", "Mistral "], ["devstral", "mistral", ""], ["codestral", "mistral", ""], ["magistral", "mistral", ""], ["gpt", "openai", "GPT "], ["claude", "claude", "Claude "], ["gemini", "gemini", "Gemini "]] as const;
export function brandName(model: Pick<ConfigModel, "id" | "name">) {
  const name = model.name ?? model.id;
  if (/^jev(?:-|$)/.test(model.id) && name.trim()) return { brand: "typesafeai", short: name };
  const entry = brands.find(([prefix]) => model.id.startsWith(prefix));
  const short = entry && name.startsWith(entry[2]) ? name.slice(entry[2].length) : name;
  return { brand: entry && short.trim() ? entry[1] : null, short: short.trim() ? short : name };
}

// Verified 2026-10-21: https://api-docs.deepseek.com/zh-cn/quick_start/pricing
// Yuan / million tokens, [uncached input, output, cache hit]. No V4.1 catalog-ID guesses.
const prices = { "deepseek-flash": { low: [1, 4, .02], high: [2, 8, .04] }, "deepseek-v4-pro": { low: [4.5, 13.5, .15], high: [9, 27, .3] } };
export function verifiedPrice(actualUpstream: string) {
  const id = ["deepseek-v4-flash", "deepseek-v4-flash-vision-exp"].includes(actualUpstream) ? "deepseek-flash" : actualUpstream;
  return Object.hasOwn(prices, id) ? prices[id as keyof typeof prices] : null;
}
const DAY = 86400000, HOUR = 3600000;
export function peakNow(now = Date.now()) {
  const t = new Date(now), today = Date.UTC(t.getUTCFullYear(), t.getUTCMonth(), t.getUTCDate());
  for (let i = 0; i < 9; i++) {
    const day = today + i * DAY, wd = new Date(day).getUTCDay(); if (wd === 0 || wd === 6) continue;
    for (const [a, b] of [[1, 4], [6, 10]]) {
      if (now < day + a * HOUR) return { peak: false, next: day + a * HOUR };
      if (now < day + b * HOUR) return { peak: true, next: day + b * HOUR };
    }
  }
  throw Error("日期无效");
}
const weekdays = ["周日", "周一", "周二", "周三", "周四", "周五", "周六"];
function localParts(ms: number, zone: string) {
  const parts = new Intl.DateTimeFormat("en-GB", { timeZone: zone, weekday: "short", year: "numeric", month: "2-digit", day: "2-digit", hour: "2-digit", minute: "2-digit", hourCycle: "h23" }).formatToParts(ms);
  const part = (type: string) => parts.find(p => p.type === type)!.value;
  return { wd: ["Sun", "Mon", "Tue", "Wed", "Thu", "Fri", "Sat"].indexOf(part("weekday")), date: `${part("year")}-${part("month")}-${part("day")}`, hm: `${part("hour")}:${part("minute")}` };
}
export function timezoneLabel(now = Date.now(), zone = Intl.DateTimeFormat().resolvedOptions().timeZone) {
  const offset = new Intl.DateTimeFormat("en", { timeZone: zone, timeZoneName: "shortOffset" }).formatToParts(now).find(p => p.type === "timeZoneName")!.value.replace("GMT", "UTC");
  return `${zone}，${offset}`;
}
export function peakScheduleLocal(now = Date.now(), zone = Intl.DateTimeFormat().resolvedOptions().timeZone) {
  const t = new Date(now), today = Date.UTC(t.getUTCFullYear(), t.getUTCMonth(), t.getUTCDate()), monday = today - (t.getUTCDay() + 6) % 7 * DAY;
  const groups: { text: string; days: number[] }[] = [];
  for (const [a, b] of [[1, 4], [6, 10]]) for (let d = 0; d < 5; d++) {
    const start = localParts(monday + d * DAY + a * HOUR, zone), end = localParts(monday + d * DAY + b * HOUR, zone), text = `${start.hm}–${start.date !== end.date ? "次日 " : ""}${end.hm}`;
    const group = groups.find(g => g.text === text); if (group) group.days.push(start.wd); else groups.push({ text, days: [start.wd] });
  }
  const merged = new Map<string, string[]>();
  for (const g of groups) { const day = g.days.length === 1 ? weekdays[g.days[0]] : `${weekdays[g.days[0]]}至${weekdays[g.days[g.days.length - 1]]}`; merged.set(day, [...(merged.get(day) ?? []), g.text]); }
  return [...merged].map(([days, spans]) => `${days} ${spans.join("、")}`).join("；");
}
export function duration(ms: number) { const s = Math.max(0, Math.floor(ms / 1000)), d = Math.floor(s / 86400), h = Math.floor(s % 86400 / 3600), m = Math.floor(s % 3600 / 60); return `${d ? `${d} 天 ` : ""}${h ? `${h} 小时 ` : ""}${m} 分 ${String(s % 60).padStart(2, "0")} 秒`; }
export function whenLocal(ms: number, now = Date.now()) { const t = new Date(ms), day = t.toDateString() === new Date(now).toDateString() ? "今天" : t.toDateString() === new Date(now + DAY).toDateString() ? "明天" : weekdays[t.getDay()]; return `${day} ${String(t.getHours()).padStart(2, "0")}:${String(t.getMinutes()).padStart(2, "0")}`; }

export interface Rect { left: number; top: number; width: number; height: number }
export function placePanel(card: Rect, size: { width: number; height: number }, viewport: { width: number; height: number }, preferred: "left" | "right", peek = false) {
  const width = Math.min(320, Math.max(232, size.width), viewport.width - 24), height = Math.min(Math.max(96, size.height), viewport.height - 24), gap = 14;
  const fits = { right: card.left + card.width + gap + width <= viewport.width - 12, left: card.left - gap - width >= 12 };
  const other = preferred === "left" ? "right" : "left", side = fits[preferred] ? preferred : fits[other] ? other : "below";
  if (peek && side === "below") return null;
  const top = side === "below" ? Math.min(card.top + card.height + 12, viewport.height - height - 12) : Math.max(12, Math.min(card.top + card.height / 2 - height / 2, viewport.height - height - 12));
  const left = side === "right" ? card.left + card.width + gap : side === "left" ? card.left - gap - width : Math.max(12, Math.min(card.left, viewport.width - width - 12));
  return { side, left, top: Math.max(12, top), width, height, caret: Math.min(Math.max(card.top + card.height / 2 - top - 6, 14), height - 26) };
}

const emptyLocal = (): LocalState => ({ stash: {}, recent: {}, deleted: [] });
const record = (v: unknown): v is Record<string, unknown> => !!v && typeof v === "object" && !Array.isArray(v);
export const legacyIntent = (raw: unknown) => record(raw) && LEGACY_INTENT_KEYS.some(k => Object.hasOwn(raw, k));
export function pruneIntent(raw: unknown, doc: ConfigDocument, region: Region = "switch", id = "", _current: string | null = null): Intent {
  if (!record(raw)) return {};
  const intent: Intent = {}, models = doc.models.map(m => m.id), providers = doc.providers.map(p => p.id);
  if (region !== "route") {
    if (typeof raw.model === "string" && models.includes(raw.model)) intent.model = raw.model;
    if (Array.isArray(raw.route) && raw.route.length <= MAX_ROUTE) {
      try {
        const list = raw.route.map(decodeCard);
        if (new Set(list.map(cardKey)).size === list.length && list.every(c => "provider" in c ? providers.includes(c.provider) : doc.groups.some(g => g.id === c.group))) intent.route = list;
      } catch { /* A malformed stashed list is dropped, not repaired. */ }
    }
    if (typeof raw.attempts === "number" && Number.isSafeInteger(raw.attempts) && (raw.attempts === -1 || raw.attempts >= 1 && raw.attempts <= 4)) intent.attempts = raw.attempts;
    if (raw.first_token_timeout === null) intent.first_token_timeout = null;
    else if (record(raw.first_token_timeout)) {
      const timeout = raw.first_token_timeout;
      if (timeout.mode === "inherit" || timeout.mode === "off") intent.first_token_timeout = { mode: timeout.mode };
      else if (timeout.mode === "custom" && typeof timeout.seconds === "number" && Number.isSafeInteger(timeout.seconds) && timeout.seconds >= 5 && timeout.seconds <= 600) intent.first_token_timeout = { mode: "custom", seconds: timeout.seconds };
    }
    if (raw.spec_mode === "min" || raw.spec_mode === "max") intent.spec_mode = raw.spec_mode;
    if (region === "new" && raw.spec_mode === null) intent.spec_mode = null;
    if (region !== "new" && (raw.pin === null || typeof raw.pin === "string" && providers.includes(raw.pin))) intent.pin = raw.pin;
  }
  if (region === "new") {
    if (typeof raw.name === "string" && raw.name.length <= 40 && !/[\u0000-\u001f\u007f]/.test(raw.name)) intent.name = raw.name;
    for (const field of ["local", "global"] as const) if (record(raw[field])) {
      const entries = Object.entries(raw[field]).slice(0, 4096).filter(([id, v]) => models.includes(id) && (field === "local" && v === "inherit" || isThinking(v) && doc.models.find(m => m.id === id)?.thinking_levels?.includes(v)));
      if (entries.length) Object.assign(intent, { [field]: Object.fromEntries(entries) });
    }
    return intent;
  }
  const list = (v: unknown, allowed: string[]) => Array.isArray(v) ? uniq(v.slice(0, 4096).filter((s): s is string => typeof s === "string" && allowed.includes(s))) : [];
  if (region === "route") {
    const route = doc.links.find(l => l.id === id);
    const m = list(raw.removeModels, models).filter(m => m !== route?.model); if (m.length) intent.removeModels = m;
  } else for (const field of ["local", "global"] as const) {
    if (!record(raw[field])) continue;
    const entries = Object.entries(raw[field]).slice(0, 4096).filter(([id, v]) => models.includes(id) && (field === "local" && v === "inherit" || isThinking(v) && doc.models.find(m => m.id === id)?.thinking_levels?.includes(v)));
    if (entries.length) Object.assign(intent, { [field]: Object.fromEntries(entries) });
  }
  return intent;
}
export function cleanLocal(raw: unknown, doc: ConfigDocument, discarded?: (key: string) => void, legacy?: (key: string) => void): LocalState {
  const out = emptyLocal(); if (!record(raw)) return out;
  const models = doc.models.map(m => m.id), providers = doc.providers.map(p => p.id);
  if (record(raw.stash)) for (const [key, v] of Object.entries(raw.stash).slice(0, 8193)) {
    const region = key === "new" ? "new" : key.endsWith(":switch") ? "switch" : key.endsWith(":route") ? "route" : null;
    if (!region || !record(v) || typeof v.at !== "number" || !Number.isSafeInteger(v.at) || v.at < 0) continue;
    if (legacyIntent(v.intent)) { legacy?.(key); continue; }
    if (key !== "new" && !doc.links.some(l => `${l.id}:${region}` === key)) { discarded?.(key); continue; }
    const intent = pruneIntent(v.intent, doc, region, key.slice(0, -(region.length + 1)));
    const original = v.intent;
    if (!record(original) || Object.keys(intent).length !== Object.keys(original).length || Object.entries(intent).some(([field, value]) => JSON.stringify(value) !== JSON.stringify(original[field]))) discarded?.(key);
    if (Object.keys(intent).length) out.stash[key] = { at: v.at, intent };
  }
  if (record(raw.recent)) for (const route of doc.links) {
    const v = raw.recent[route.id]; if (!record(v)) continue;
    const ids = Array.isArray(v.models) ? uniq(v.models.slice(0, 4096).filter((m): m is string => typeof m === "string" && models.includes(m))).slice(0, 8) : [];
    const targets: Record<string, string[]> = {};
    if (record(v.targets)) for (const m of ids) { const ps = v.targets[m]; if (Array.isArray(ps)) targets[m] = uniq(ps.slice(0, 4096).filter((p): p is string => typeof p === "string" && providers.includes(p) && offers(doc, p, m))).slice(0, 8); }
    Object.defineProperty(out.recent, route.id, { value: { models: ids, targets }, enumerable: true, configurable: true, writable: true });
  }
  if (Array.isArray(raw.deleted)) out.deleted = uniq(raw.deleted.slice(0, 256).filter((s): s is string => typeof s === "string" && validLinkID(s))).slice(0, 128);
  return out;
}
export const storageKey = (path: string) => `model-router:c7:${path}`;
export interface LocalStorage { getItem(key: string): string | null; setItem(key: string, value: string): void }
export function readLocal(storage: LocalStorage | undefined, path: string, doc: ConfigDocument, discarded?: (key: string) => void, legacy?: (key: string) => void): LocalState {
  try {
    const raw = storage?.getItem(storageKey(path)), state = raw && raw.length <= 131072 ? cleanLocal(JSON.parse(raw), doc, discarded, legacy) : emptyLocal();
    if (raw && raw !== JSON.stringify(state)) writeLocal(storage, path, state, doc);
    return state;
  } catch { return emptyLocal(); }
}
export function writeLocal(storage: LocalStorage | undefined, path: string, state: LocalState, doc: ConfigDocument) {
  try { const json = JSON.stringify(cleanLocal(state, doc)); if (json.length <= 131072) storage?.setItem(storageKey(path), json); } catch { /* Storage is optional; never affect a Core mutation. */ }
}
export function remember(state: LocalState, route: string, model: string, provider: string) {
  const old = Object.hasOwn(state.recent, route) ? state.recent[route] : { models: [], targets: {} };
  const models = uniq([model, ...old.models]).slice(0, 8), targets = Object.fromEntries(models.map(m => [m, m === model ? uniq([provider, ...(own(old.targets, m) ?? [])]).slice(0, 8) : own(old.targets, m) ?? []]));
  Object.defineProperty(state.recent, route, { value: { models, targets }, enumerable: true, configurable: true, writable: true });
}
