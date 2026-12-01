// A selected, current, pinned or active item reads as one neutral state. This
// fails on any rule whose selector marks such a state and whose declarations
// still reach the accent ramp. Focus styles stay free: a focused item is not
// the same thing as a selected one. Neutral marks inside selected surfaces use
// the panel fill, and their exact rule in the owning file must reach the mark
// (through :deep() where a slot owns it) and outrank the original grey,
// including an `!important` grey.
import { describe, expect, it } from "vitest";
import { readdirSync, readFileSync } from "node:fs";
import { join, relative } from "node:path";

const SRC = "src";
const STATE = /\[aria-(pressed|selected|checked|current|expanded)|\[data-active|\.([\w-]+-)?(on|sel|selected|cur|current|pin|active)(?![\w-])|\.ta-nowline(?![\w-])|:checked/;
const ACCENT = /var\(\s*--accent/;

function styleFiles(dir: string): string[] {
  return readdirSync(dir, { withFileTypes: true }).flatMap(entry => {
    const path = join(dir, entry.name);
    if (entry.isDirectory()) return styleFiles(path);
    return /\.(css|vue)$/.test(entry.name) ? [path] : [];
  });
}

function styleText(path: string): string {
  const text = readFileSync(path, "utf8");
  if (!path.endsWith(".vue")) return text;
  return [...text.matchAll(/<style\b[^>]*>([\s\S]*?)<\/style>/g)].map(m => m[1]).join("\n");
}

// Splits at `separator` outside strings, parentheses and attribute brackets.
function splitTop(text: string, separator: (c: string) => boolean): string[] {
  const parts: string[] = [];
  let depth = 0, quote = "", start = 0;
  for (let i = 0; i < text.length; i++) {
    const c = text[i];
    if (quote) { if (c === "\\") i++; else if (c === quote) quote = ""; continue; }
    if (c === "\"" || c === "'") quote = c;
    else if (c === "(" || c === "[") depth++;
    else if (c === ")" || c === "]") depth--;
    else if (depth === 0 && separator(c)) { parts.push(text.slice(start, i)); start = i + 1; }
  }
  parts.push(text.slice(start));
  return parts.map(p => p.trim()).filter(Boolean);
}

type Rule = { selector: string; declarations: string[] };

// Each `{` opens a block whose prelude is a selector list unless it is an
// at-rule; a style block's declarations are the `;`-separated text inside it.
function styleRules(css: string): Rule[] {
  const text = css.replace(/\/\*[\s\S]*?\*\//g, "");
  const rules: Rule[] = [];
  const open: (Rule | null)[] = [];
  let depth = 0, quote = "", start = 0;
  for (let i = 0; i < text.length; i++) {
    const c = text[i];
    if (quote) { if (c === "\\") i++; else if (c === quote) quote = ""; continue; }
    if (c === "\"" || c === "'") { quote = c; continue; }
    if (c === "(" || c === "[") { depth++; continue; }
    if (c === ")" || c === "]") { depth--; continue; }
    if (depth > 0 || (c !== "{" && c !== "}" && c !== ";")) continue;
    const chunk = text.slice(start, i).trim();
    start = i + 1;
    if (c === "{") {
      const rule = chunk.startsWith("@") ? null : { selector: chunk, declarations: [] };
      if (rule) rules.push(rule);
      open.push(rule);
      continue;
    }
    const current = open.at(-1);
    if (current && chunk) current.declarations.push(chunk);
    if (c === "}") open.pop();
  }
  return rules;
}

function stateRules(path: string): string[] {
  return styleRules(styleText(path)).flatMap(rule => {
    const selectors = splitTop(rule.selector, c => c === ",")
      .filter(selector => !selector.includes(":focus") && STATE.test(selector));
    const accent = rule.declarations.filter(declaration => ACCENT.test(declaration));
    return selectors.length && accent.length
      ? [`${relative(SRC, path)}: ${selectors.join(", ")} { ${accent.join("; ")} }`]
      : [];
  });
}

type StyledRule = Rule & { file: string; scoped: boolean };

function sourceRules(): StyledRule[] {
  return styleFiles(SRC).flatMap(path => styleRules(styleText(path)).map(rule => ({ ...rule, file: path, scoped: path.endsWith(".vue") })));
}

// Vue scoped CSS adds one attribute selector to the rightmost compound (or the
// compound before :deep); :deep itself contributes only its argument. This is
// the smallest specificity model that matches the compiled styles.
function specificity(selector: string, scoped: boolean): number[] {
  const text = selector.replace(/:deep\(([^)]*)\)/g, " $1 ").replace(/:global\(([^)]*)\)/g, " $1 ");
  const ids = text.match(/#[\w-]+/g)?.length ?? 0;
  const classes = (text.match(/\.[\w-]+/g)?.length ?? 0)
    + (text.match(/\[[^\]]*\]/g)?.length ?? 0)
    + (text.match(/(?<!:):[a-z-]+(?:\([^)]*\))?/gi)?.length ?? 0)
    + (scoped ? 1 : 0);
  const elements = (text.match(/(?:^|[\s>+~,(])([a-z][\w-]*)/gi)?.length ?? 0)
    + (text.match(/::[a-z-]+/gi)?.length ?? 0);
  return [ids, classes, elements];
}

function compareSpecificity(a: number[], b: number[]): number {
  return a[0]! - b[0]! || a[1]! - b[1]! || a[2]! - b[2]!;
}

function selectorText(selector: string): string {
  return selector.replace(/\s+/g, " ").replace(/\[\s*([\w-]+)\s*=\s*"([^"]*)"\s*\]/g, "[$1=$2]");
}

const PANEL = /background-color\s*:\s*var\(\s*--panel\s*\)/;
const GREY = /background(?:-color)?\s*:\s*var\(\s*--subtle\s*\)/;
const TONE = /\[data-tone=(?:"(?:warning|danger|success|accent)"|warning|danger|success|accent)\]|\.(?:warn|bad|good)(?![\w-])/;
const IMPORTANT = /!\s*important\s*$/i;

function hasImportant(declarations: string[], pattern: RegExp): boolean {
  return declarations.some(declaration => pattern.test(declaration) && IMPORTANT.test(declaration));
}

type Weight = { important: boolean; specificity: number[] };

function weight(rule: { selector: string; scoped: boolean; declarations: string[] }, pattern: RegExp): Weight {
  return { important: hasImportant(rule.declarations, pattern), specificity: specificity(rule.selector, rule.scoped) };
}

// An !important declaration outranks every normal one before specificity counts.
function compareWeight(a: Weight, b: Weight): number {
  return Number(a.important) - Number(b.important) || compareSpecificity(a.specificity, b.specificity);
}

function weightText(w: Weight): string {
  return `${w.specificity.join("-")}${w.important ? " !important" : ""}`;
}

// Every selected surface and the exact neutral-mark rule that must stay legible
// on it. `file` and `selector` pin the rule to the stylesheet that can reach the
// mark: a scoped .vue rule needs :deep() for a mark its own template does not
// own, and moving it elsewhere breaks the compiled scope. `old` names the
// original grey rule and its file; an !important grey there wins the cascade.
type Pair = { file: string; selector: string; state: string; child: string; old: { file: string; selector: string } };
const PAIRS: Pair[] = [
  { file: "src/components/routing/route-dialog.css", selector: '.route-dialog .rd-fly .pill.selected .foundation-status-tag[data-tone="neutral"]', state: ".rd-fly .pill.selected", child: '.foundation-status-tag[data-tone="neutral"]', old: { file: "src/foundation.css", selector: ".foundation-status-tag" } },
  { file: "src/components/routing/route-dialog.css", selector: ".route-dialog .rd-fly .pill.selected .bdg.count", state: ".rd-fly .pill.selected", child: ".bdg.count", old: { file: "src/route-pipeline.css", selector: ".bdg" } },
  { file: "src/components/routing/route-dialog.css", selector: ".route-dialog .rd-fly .pill.selected .bdg.pin", state: ".rd-fly .pill.selected", child: ".bdg.pin", old: { file: "src/route-pipeline.css", selector: ".bdg" } },
  { file: "src/components/ModelImportDrawer.vue", selector: '.import-provider[aria-pressed="true"] .acq-badge', state: '.import-provider[aria-pressed="true"]', child: ".acq-badge", old: { file: "src/components/ModelImportDrawer.vue", selector: ".acq-badge" } },
  { file: "src/components/ModelPicker.vue", selector: ".ma-rowline.on :deep(.ma-more)", state: ".ma-rowline.on", child: ".ma-more", old: { file: "src/components/routing/ModelArea.vue", selector: ".ma-more" } },
  { file: "src/components/ModelPicker.vue", selector: ".ma-rowline.on :deep(.model-unused)", state: ".ma-rowline.on", child: ".model-unused", old: { file: "src/pages/Models.vue", selector: ".model-unused" } },
  { file: "src/targetgroups/target-groups.css", selector: '.tg-zone-option[aria-selected="true"] .tg-zone-tag', state: '.tg-zone-option[aria-selected="true"]', child: ".tg-zone-tag", old: { file: "src/targetgroups/target-groups.css", selector: ".tg-zone-tag" } },
  { file: "src/components/UsageOverview.vue", selector: '.usage-rank-list button[aria-pressed="true"] .usage-rank-share', state: '.usage-rank-list button[aria-pressed="true"]', child: ".usage-rank-share", old: { file: "src/components/UsageOverview.vue", selector: ".usage-rank-share" } },
  { file: "src/components/routing/route-dialog.css", selector: ".route-dialog .rd-fly .pill.selected .brand-logo.provider-initial", state: ".rd-fly .pill.selected", child: ".provider-initial", old: { file: "src/workspace-theme.css", selector: ".provider-initial" } },
  { file: "src/components/ModelImportDrawer.vue", selector: '.import-provider[aria-pressed="true"] :deep(.provider-initial)', state: '.import-provider[aria-pressed="true"]', child: ".provider-initial", old: { file: "src/workspace-theme.css", selector: ".provider-initial" } },
  { file: "src/components/ModelPicker.vue", selector: ".ma-rowline.on :deep(.brand-logo.provider-initial)", state: ".ma-rowline.on", child: ".provider-initial", old: { file: "src/workspace-theme.css", selector: ".provider-initial" } },
  { file: "src/targetgroups/target-groups.css", selector: '.tg-zone-option[aria-selected="true"] .brand-logo.provider-initial', state: '.tg-zone-option[aria-selected="true"]', child: ".provider-initial", old: { file: "src/workspace-theme.css", selector: ".provider-initial" } },
  { file: "src/components/UsageOverview.vue", selector: '.usage-rank-list button[aria-pressed="true"] :deep(.brand-logo.provider-initial)', state: '.usage-rank-list button[aria-pressed="true"]', child: ".provider-initial", old: { file: "src/workspace-theme.css", selector: ".provider-initial" } },
  { file: "src/components/routing/route-dialog.css", selector: ".route-dialog .rd-slot.pin .brand-logo.provider-initial", state: ".rd-slot.pin", child: ".provider-initial", old: { file: "src/workspace-theme.css", selector: ".provider-initial" } },
  { file: "src/components/routing/route-dialog.css", selector: ".route-dialog .rd-slot.model.on .brand-logo.provider-initial", state: ".rd-slot.model.on", child: ".provider-initial", old: { file: "src/workspace-theme.css", selector: ".provider-initial" } },
  { file: "src/components/routing/TargetArea.vue", selector: '.ta-chip[aria-pressed="true"] :deep(.brand-logo.provider-initial)', state: '.ta-chip[aria-pressed="true"]', child: ".provider-initial", old: { file: "src/workspace-theme.css", selector: ".provider-initial" } },
];

// Returns every pair whose required rule, file or cascade order is broken.
function pairProblems(pairs: Pair[], rules: StyledRule[]): string[] {
  const problems: string[] = [];
  for (const pair of pairs) {
    const label = `${pair.state} → ${pair.child}`;
    const state = selectorText(pair.state);
    const child = selectorText(pair.child);
    const old = selectorText(pair.old.selector);
    const wanted = selectorText(pair.selector);

    const oldRules = rules.flatMap(rule => rule.file === pair.old.file
      ? splitTop(rule.selector, c => c === ",")
        .filter(selector => selectorText(selector).includes(old) && rule.declarations.some(declaration => GREY.test(declaration)))
        .map(selector => ({ selector, scoped: rule.scoped, declarations: rule.declarations }))
      : []);
    if (!oldRules.length) {
      problems.push(`${label}: ${pair.old.file} no longer paints ${pair.old.selector} grey`);
      continue;
    }

    const exact = rules.flatMap(rule => rule.file === pair.file
      ? splitTop(rule.selector, c => c === ",")
        .filter(selector => selectorText(selector) === wanted && rule.declarations.some(declaration => PANEL.test(declaration)))
        .map(selector => ({ selector, scoped: rule.scoped, declarations: rule.declarations }))
      : []);
    if (!exact.length) {
      problems.push(`${label}: ${pair.file} must keep ${pair.selector} with the panel fill`);
      continue;
    }

    const selectedWinner = exact.map(rule => ({ ...rule, weight: weight(rule, PANEL) }))
      .sort((a, b) => compareWeight(a.weight, b.weight)).at(-1)!;
    const oldWinner = oldRules.map(rule => ({ ...rule, weight: weight(rule, GREY) }))
      .sort((a, b) => compareWeight(a.weight, b.weight)).at(-1)!;
    if (compareWeight(selectedWinner.weight, oldWinner.weight) <= 0) {
      problems.push(`${label}: ${weightText(selectedWinner.weight)} in ${pair.file} must beat ${weightText(oldWinner.weight)} from ${oldWinner.selector} in ${pair.old.file}`);
    }

    for (const rule of rules.flatMap(rule => splitTop(rule.selector, c => c === ",")
      .filter(selector => {
        const text = selectorText(selector);
        const at = text.indexOf(state);
        return at >= 0 && text.indexOf(child) > at && !text.includes(":hover")
          && rule.declarations.some(declaration => PANEL.test(declaration));
      })
      .map(selector => selectorText(selector)))) {
      if (TONE.test(rule)) problems.push(`${label}: tone stays in ${rule}`);
    }
  }
  return problems;
}

describe("one neutral mark for selected states", () => {
  it("finds accent-marked state rules the way it should", () => {
    const sample = (css: string) => styleRules(css).flatMap(rule => {
      const selectors = splitTop(rule.selector, c => c === ",")
        .filter(selector => !selector.includes(":focus") && STATE.test(selector));
      const accent = rule.declarations.filter(declaration => ACCENT.test(declaration));
      return selectors.length && accent.length ? [rule] : [];
    }).length;
    expect(sample(".a.on { color: var(--accent-ink) }")).toBe(1);
    expect(sample("@media (max-width: 700px) { .a[aria-pressed=true] { background: var(--accent-surface) } }")).toBe(1);
    expect(sample(".a:hover, .a.sel { border-color: var(--accent-ink) }")).toBe(1);
    expect(sample(".a.ta-pin { color: var(--accent-ink) }")).toBe(1);
    expect(sample(".a.ta-nowline { color: var(--accent-ink) }")).toBe(1);
    expect(sample(".a:focus { color: var(--accent-ink) }")).toBe(0);
    expect(sample(".a.online, .a.only { color: var(--accent-ink) }")).toBe(0);
    expect(sample(".a.icon, .a .icon { color: var(--accent-ink) }")).toBe(0);
    expect(sample(".a.on { color: var(--ink); background: var(--subtle) }")).toBe(0);
  });

  it("keeps accent out of every selected state rule", () => {
    const found = styleFiles(SRC).flatMap(stateRules);
    expect(found).toEqual([]);
  });

  it("enumerates every pair and beats the original grey background", () => {
    expect(pairProblems(PAIRS, sourceRules())).toEqual([]);
  });

  it("catches a lost :deep() and an !important grey", () => {
    const rules = sourceRules();
    const shallow = rules.map(rule => rule.file === "src/components/ModelPicker.vue"
      ? { ...rule, selector: rule.selector.replace(".ma-rowline.on :deep(.model-unused)", ".ma-rowline.on .model-unused") }
      : rule);
    expect(pairProblems(PAIRS, shallow)).toContainEqual(expect.stringContaining(":deep(.model-unused)"));

    const loud = rules.map(rule => rule.file === "src/route-pipeline.css" && rule.selector === ".routes-page .bdg.pin"
      ? { ...rule, declarations: rule.declarations.map(declaration => GREY.test(declaration) ? `${declaration} !important` : declaration) }
      : rule);
    expect(pairProblems(PAIRS, loud)).toContainEqual(expect.stringContaining("!important"));
  });
});
