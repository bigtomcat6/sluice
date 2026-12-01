// Buttons use the tiers in src/foundation.css and status tags use StatusTag.
// This guard reads class tokens from selectors, class attributes and Vue class
// bindings, so layout names such as btnrow or btn-extra are not button classes.
// It stays red until every consumer has migrated off the old vocabulary.
import { describe, expect, it } from "vitest";
import { readdirSync, readFileSync } from "node:fs";
import { join, relative } from "node:path";
import * as ts from "typescript";

const SRC = "src";
const BUTTON_CLASSES = new Set([
  "btn", "tg-btn", "tg-primary", "tg-danger", "tg-icon", "masking-clear", "service-delete",
]);
const TAG_CLASSES = new Set([
  "thb", "provider-model-limits-state", "provider-model-spec-state", "request-limit-trial", "quota-local-limit",
  "limits-trial", "limits-rate-badge", "at-kind", "at-state-tag", "at-entry", "at-backup",
  "ma-in", "ta-staged", "ta-kind",
]);

function sourceFiles(dir: string, pattern: RegExp): string[] {
  return readdirSync(dir, { withFileTypes: true }).flatMap(entry => {
    const path = join(dir, entry.name);
    if (entry.isDirectory()) return sourceFiles(path, pattern);
    return pattern.test(entry.name) ? [path] : [];
  });
}

const styleFiles = () => sourceFiles(SRC, /\.(css|vue)$/);
const vueFiles = () => sourceFiles(SRC, /\.vue$/);

function styleText(path: string): string {
  const text = readFileSync(path, "utf8");
  if (!path.endsWith(".vue")) return text;
  return [...text.matchAll(/<style\b[^>]*>([\s\S]*?)<\/style>/g)].map(m => m[1]).join("\n");
}

// Class attributes live in the template; script and style bodies are not
// markup and could hold unrelated strings.
function markupText(path: string): string {
  return readFileSync(path, "utf8")
    .replace(/<!--[\s\S]*?-->/g, "")
    .replace(/<style\b[^>]*>[\s\S]*?<\/style>/g, "")
    .replace(/<script\b[^>]*>[\s\S]*?<\/script>/g, "");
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

// `[class~="btn"]` names a class just as `.btn` does; other attribute
// selectors, such as `[data-kind="btn"]`, are not class references. `*=` and
// `^=` match fragments, so they are not full class tokens either.
const CLASS_ATTRIBUTE = /\[\s*class\s*(?:~=|=)\s*(?:"([^"]*)"|'([^']*)'|([^\]\s]+))\s*\]/g;
function classTokens(selector: string): string[] {
  const tokens = [...selector.replace(/\[[^\]]*\]/g, "").matchAll(/\.(-?[_a-zA-Z][\w-]*)/g)].map(m => m[1]);
  for (const match of selector.matchAll(CLASS_ATTRIBUTE)) {
    addClassList(tokens, match[1] ?? match[2] ?? match[3] ?? "");
  }
  return tokens;
}

// A selector's subject is its last compound selector: in `.thb + .hint` the
// rule styles `.hint`, so it does not paint the tag `.thb`.
function subjectSelector(selector: string): string {
  return splitTop(selector, c => c === ">" || c === "+" || c === "~" || /\s/.test(c)).at(-1) ?? "";
}

const STATIC_CLASS = /(?<![:\w-])class\s*=\s*(?:"([^"]*)"|'([^']*)')/g;
const BOUND_CLASS = /:class\s*=\s*(?:"([^"]*)"|'([^']*)')/g;

function addClassList(tokens: string[], value: string): void {
  for (const token of value.split(/\s+/)) if (token) tokens.push(token);
}

// A comparison operand is a value being read, not a class name:
// `{ active: layout === 'btn' }` binds `active` only.
const COMPARISON = new Set<ts.SyntaxKind>([
  ts.SyntaxKind.EqualsEqualsToken, ts.SyntaxKind.EqualsEqualsEqualsToken,
  ts.SyntaxKind.ExclamationEqualsToken, ts.SyntaxKind.ExclamationEqualsEqualsToken,
  ts.SyntaxKind.LessThanToken, ts.SyntaxKind.LessThanEqualsToken,
  ts.SyntaxKind.GreaterThanToken, ts.SyntaxKind.GreaterThanEqualsToken,
  ts.SyntaxKind.InKeyword, ts.SyntaxKind.InstanceOfKeyword,
]);

// `parseDiagnostics` is the parser's own syntax-error list; it is on SourceFile
// at runtime but not in the public types.
type ParsedSourceFile = ts.SourceFile & { parseDiagnostics?: readonly ts.Diagnostic[] };

// Strings are classes in a binding, but object keys name the classes and the
// values are only conditions, so a property assignment contributes only its
// key. An expression the parser cannot read fails the guard rather than
// silently falling back to a weaker text scan.
function bindingClassTokens(expression: string): string[] {
  const tokens: string[] = [];
  const add = (value: string) => addClassList(tokens, value);
  const file = ts.createSourceFile(
    "class-binding.ts", `const bound = (${expression});`, ts.ScriptTarget.Latest, true, ts.ScriptKind.TS,
  );
  if ((file as ParsedSourceFile).parseDiagnostics?.length) {
    throw new Error(`cannot parse class binding: ${expression}`);
  }

  const walk = (node: ts.Node): void => {
    if (ts.isStringLiteral(node) || ts.isNoSubstitutionTemplateLiteral(node)) { add(node.text); return; }
    if (ts.isTemplateExpression(node)) {
      add(node.head.text);
      for (const span of node.templateSpans) { add(span.literal.text); walk(span.expression); }
      return;
    }
    if (ts.isObjectLiteralExpression(node)) {
      for (const property of node.properties) {
        if (ts.isPropertyAssignment(property)) {
          if (ts.isIdentifier(property.name) || ts.isStringLiteral(property.name)) add(property.name.text);
          else if (ts.isComputedPropertyName(property.name)) walk(property.name.expression);
        } else if (ts.isShorthandPropertyAssignment(property)) add(property.name.text);
        else if (ts.isSpreadAssignment(property)) walk(property.expression);
      }
      return;
    }
    if (ts.isBinaryExpression(node)) {
      if (COMPARISON.has(node.operatorToken.kind)) return;
      walk(node.left); walk(node.right); return;
    }
    node.forEachChild(walk);
  };
  walk(file);
  return tokens;
}

function markupClassTokens(text: string): string[] {
  const tokens: string[] = [];
  for (const match of text.matchAll(STATIC_CLASS)) addClassList(tokens, match[1] ?? match[2] ?? "");
  for (const match of text.matchAll(BOUND_CLASS)) tokens.push(...bindingClassTokens(match[1] ?? match[2] ?? ""));
  return tokens;
}

function buttonClassHits(): string[] {
  const hits = new Set<string>();
  for (const path of styleFiles()) {
    for (const rule of styleRules(styleText(path))) {
      for (const token of classTokens(rule.selector)) {
        if (BUTTON_CLASSES.has(token)) hits.add(`${relative(SRC, path)}: .${token} in "${rule.selector}"`);
      }
    }
  }
  for (const path of vueFiles()) {
    for (const token of markupClassTokens(markupText(path))) {
      if (BUTTON_CLASSES.has(token)) hits.add(`${relative(SRC, path)}: ${token}`);
    }
  }
  return [...hits].sort();
}

function paints(property: string): boolean {
  return /(^|-)color$/.test(property)
    || /^background(-|$)/.test(property)
    || /^border(-[a-z]+)*-radius$/.test(property);
}

function paintProperties(declarations: string[]): string[] {
  return declarations.flatMap(declaration => {
    const property = declaration.split(":", 1)[0].trim().toLowerCase();
    return property && paints(property) ? [property] : [];
  });
}

function tagSelectors(selectorList: string): string[] {
  return splitTop(selectorList, c => c === ",")
    .filter(selector => classTokens(subjectSelector(selector)).some(token => TAG_CLASSES.has(token)));
}

function tagRuleHitsIn(css: string): string[] {
  return styleRules(css).flatMap(rule => {
    const tags = tagSelectors(rule.selector);
    const properties = paintProperties(rule.declarations);
    return tags.length && properties.length ? [`${tags.join(", ")} { ${properties.join(", ")} }`] : [];
  });
}

function tagRuleHits(): string[] {
  return styleFiles()
    .flatMap(path => tagRuleHitsIn(styleText(path)).map(hit => `${relative(SRC, path)}: ${hit}`))
    .sort();
}

// The two new foundation variants and the status-tone additions are exercised
// here; the old-vocabulary checks below stay red until the consumers migrate.
const foundationRules = styleRules(readFileSync(join(SRC, "foundation.css"), "utf8"));
function declarationsFor(selector: string): string[] {
  return foundationRules.flatMap(rule =>
    splitTop(rule.selector, c => c === ",").includes(selector) ? rule.declarations : []);
}

describe("foundation button variants", () => {
  it("offers a solid danger primary action", () => {
    expect(declarationsFor('button.primary-action[data-tone="danger"]')).toEqual(expect.arrayContaining([
      "border-color: var(--danger)",
      "background: var(--danger)",
      "color: var(--danger-on)",
    ]));
  });
  it("offers the small button size", () => {
    expect(declarationsFor('button[data-size="sm"]')).toEqual(expect.arrayContaining([
      "padding: 2px 9px",
      "font-size: 12px",
    ]));
  });
  it("keeps a dangerous text action text-only", () => {
    expect(declarationsFor('button.text-button[data-tone="danger"]')).toEqual(expect.arrayContaining([
      "color: var(--danger)",
    ]));
  });
  it("gives StatusTag success and warning their semantic tones", () => {
    expect(declarationsFor('.foundation-status-tag[data-tone="success"]')).toEqual(expect.arrayContaining([
      "color: var(--success)", "background: var(--success-surface)",
    ]));
    expect(declarationsFor('.foundation-status-tag[data-tone="warning"]')).toEqual(expect.arrayContaining([
      "color: var(--warning)", "background: var(--warning-surface)",
    ]));
  });
});

// WCAG 2 relative luminance and contrast of two opaque sRGB colours.
function channels(hex: string): number[] {
  const h = hex.slice(1);
  const full = h.length === 3 ? [...h].map(c => c + c).join("") : h;
  return [0, 2, 4].map(i => parseInt(full.slice(i, i + 2), 16) / 255);
}
function luminance(hex: string): number {
  const [r, g, b] = channels(hex).map(c => c <= 0.04045 ? c / 12.92 : ((c + 0.055) / 1.055) ** 2.4);
  return 0.2126 * r + 0.7152 * g + 0.0722 * b;
}
function contrast(a: string, b: string): number {
  const [hi, lo] = [luminance(a), luminance(b)].sort((x, y) => y - x);
  return (hi + 0.05) / (lo + 0.05);
}
const tokenPairs = new Map<string, { light: string; dark: string }>([...readFileSync(join(SRC, "tokens.css"), "utf8").matchAll(
  /(?<![\w-])(--[a-z0-9-]+)\s*:\s*light-dark\(\s*(#[0-9a-fA-F]{3,6})\s*,\s*(#[0-9a-fA-F]{3,6})\s*\)\s*;/g)]
  .map((m): [string, { light: string; dark: string }] => [m[1], { light: m[2], dark: m[3] }]));

describe("solid danger contrast", () => {
  it("keeps the danger label readable on the danger ground in both themes", () => {
    const ground = tokenPairs.get("--danger"), label = tokenPairs.get("--danger-on");
    expect(ground, "--danger is a light-dark pair of hex colours").toBeDefined();
    expect(label, "--danger-on is a light-dark pair of hex colours").toBeDefined();
    for (const theme of ["light", "dark"] as const) {
      expect(contrast(label![theme], ground![theme]), `--danger-on on --danger, ${theme}`).toBeGreaterThanOrEqual(4.5);
    }
  });
});

describe("the guard reads class tokens", () => {
  it("does not mistake substrings or page text for a button class", () => {
    expect(classTokens(".btn-extra .btnrow .btn")).toEqual(["btn-extra", "btnrow", "btn"]);
    expect(markupClassTokens('<span class="btn-extra">btn</span>')).toEqual(["btn-extra"]);
    expect(markupClassTokens('<i :class="{ btn: on, \'btn-extra\': extra }"></i>')).toEqual(expect.arrayContaining(["btn", "btn-extra"]));
    expect(markupClassTokens('<i :class="{ btn }"></i>')).toEqual(["btn"]);
    expect(markupClassTokens('<i :class="[\'btn\', on && \'primary-action\']"></i>')).toEqual(expect.arrayContaining(["btn", "primary-action"]));
  });
  it("does not read a comparison operand as a bound class", () => {
    expect(markupClassTokens('<i :class="{active: layout === \'btn\'}"></i>')).toEqual(["active"]);
  });
  it("reads a class attribute selector, but not a substring match", () => {
    expect(classTokens('[class~="btn"]')).toEqual(["btn"]);
    expect(classTokens('[class~="btn-extra"]')).toEqual(["btn-extra"]);
    expect(classTokens('[class="btn extra"]')).toEqual(["btn", "extra"]);
    expect(classTokens('[class*="btn"]')).toEqual([]);
    expect(classTokens('[data-class="btn"]')).toEqual([]);
  });
  it("styles a tag only when the tag is the selector subject", () => {
    expect(tagRuleHitsIn(".thb + .hint { color: var(--muted-text) }")).toEqual([]);
    expect(tagRuleHitsIn(".thb { display: flex }")).toEqual([]);
    expect(tagRuleHitsIn(".routes-page .thb { color: var(--muted-text) }")).toEqual([
      ".routes-page .thb { color }",
    ]);
    expect(tagRuleHitsIn(".hint + .thb:hover { background: var(--subtle) }")).toEqual([
      ".hint + .thb:hover { background }",
    ]);
  });
  it("separates paint from layout declarations", () => {
    expect(paintProperties(["color: var(--danger)"])).toEqual(["color"]);
    expect(paintProperties(["background-color: var(--subtle)"])).toEqual(["background-color"]);
    expect(paintProperties(["border-top-left-radius: 4px"])).toEqual(["border-top-left-radius"]);
    expect(paintProperties(["padding: 0", "display: flex", "border: 1px solid var(--border)", "box-shadow: var(--shadow)"])).toEqual([]);
  });
});

describe("one vocabulary for buttons", () => {
  it("has no old button class token in a selector, class attribute or class binding", () => {
    expect(buttonClassHits()).toEqual([]);
  });
});

describe("status tags own their colour", () => {
  it("does not let a named tag selector declare colour, background or radius", () => {
    expect(tagRuleHits()).toEqual([]);
  });
});
