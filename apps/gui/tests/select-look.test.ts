// Native <select>s share one look, set once in src/workspace-theme.css next to
// the input rule: the input's box, border, radius and focus ring, plus a drawn
// arrow. This fails on any rule elsewhere whose subject is a select and that
// restyles its box (border, background, radius, padding, height, appearance).
// Layout rules (width, flex, margin) stay free.
import { describe, expect, it } from "vitest";
import { readdirSync, readFileSync } from "node:fs";
import { join, relative } from "node:path";

const SRC = "src";
const SHARED = join(SRC, "workspace-theme.css");
const BOX = /^(?:-webkit-|-moz-)?appearance$|^(?:border|background|padding)(?:-|$)|^(?:min-)?height$/;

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

type Rule = { selector: string; properties: string[] };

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
      const rule = chunk.startsWith("@") ? null : { selector: chunk, properties: [] };
      if (rule) rules.push(rule);
      open.push(rule);
      continue;
    }
    const current = open.at(-1);
    const colon = chunk.indexOf(":");
    if (current && colon > 0) current.properties.push(chunk.slice(0, colon).trim().toLowerCase());
    if (c === "}") open.pop();
  }
  return rules;
}

// True when the element a complex selector styles is a select.
function targetsSelect(selector: string): boolean {
  const compounds = splitTop(selector, c => c === " " || c === ">" || c === "+" || c === "~" || c === "\n" || c === "\t");
  return /^select(?![\w-])/i.test(compounds.at(-1) ?? "");
}

function selectBoxRules(path: string): string[] {
  return styleRules(styleText(path)).flatMap(rule => {
    const selectors = splitTop(rule.selector, c => c === ",").filter(targetsSelect);
    const box = rule.properties.filter(p => BOX.test(p));
    return selectors.length && box.length ? [`${relative(SRC, path)}: ${selectors.join(", ")} { ${box.join("; ")} }`] : [];
  });
}

describe("one select look", () => {
  it("finds select box rules the way it should", () => {
    const sample = (css: string) => styleRules(css).filter(rule =>
      splitTop(rule.selector, c => c === ",").some(targetsSelect) && rule.properties.some(p => BOX.test(p))).length;
    expect(sample(".a select { padding: 4px }")).toBe(1);
    expect(sample("@media (max-width: 700px) { .a > select:focus { border-color: red } }")).toBe(1);
    expect(sample("input,\nselect { -webkit-appearance: none }")).toBe(1);
    expect(sample(".a select { width: 100%; flex: 1; margin: 0 }")).toBe(0);
    expect(sample(".a-select, select option, .a:has(select) { border: 0 }")).toBe(0);
    expect(sample(".a select { background: url(\"data:x;y{z}\"); width: 1px }")).toBe(1);
  });

  it("keeps the select's box in the shared rule", () => {
    const shared = styleRules(readFileSync(SHARED, "utf8")).filter(rule =>
      splitTop(rule.selector, c => c === ",").includes("select"));
    const properties = shared.flatMap(rule => rule.properties);
    for (const name of ["appearance", "border", "border-radius", "padding", "background-image"]) {
      expect(properties, name).toContain(name);
    }
  });

  it("leaves no other style restyling a select's box", () => {
    const found = styleFiles(SRC).filter(path => path !== SHARED).flatMap(selectBoxRules);
    expect(found).toEqual([]);
  });
});
