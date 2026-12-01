// The GUI has one palette, src/tokens.css. These checks keep it that way: no
// colour literal in any other style or component, no token renamed into a
// local alias (the --tg-*, --live-*, --ma-* and route-page layers this replaced),
// and text that stays readable on the grounds it sits on in both themes.
import { describe, expect, it } from "vitest";
import { readdirSync, readFileSync } from "node:fs";
import { join, relative } from "node:path";

const SRC = "src";
const TOKENS = join(SRC, "tokens.css");

function styleFiles(dir: string): string[] {
  return readdirSync(dir, { withFileTypes: true }).flatMap(entry => {
    const path = join(dir, entry.name);
    if (entry.isDirectory()) return styleFiles(path);
    return /\.(css|vue)$/.test(entry.name) ? [path] : [];
  });
}

const tokensText = readFileSync(TOKENS, "utf8");
const tokenNames = new Set([...tokensText.matchAll(/(?<![\w-])(--[a-z0-9-]+)\s*:/g)].map(m => m[1]));
const others = styleFiles(SRC).filter(path => path !== TOKENS);

// Accent switch blocks deliberately repeat the four accent roles as aliases of
// preset tokens. They are excluded from the single-definition count below, and
// their shape is validated by the rule further down in this file.
const PRESETS = ["blue", "teal", "orange", "rose", "graphite"] as const;
const ACCENT_ROLES = ["ink", "surface", "line", "on"] as const;
const ACCENT_BLOCK = /:root\[data-accent="([^"]+)"\]\s*\{([^}]*)\}/g;
const baseTokensText = tokensText.replace(/:root\[data-accent="[^"]+"\]\s*\{[^}]*\}/g, "");

function accentBlockErrors(text: string): string[] {
  const errors: string[] = [];
  for (const match of text.matchAll(ACCENT_BLOCK)) {
    const [, preset, body] = match;
    if (!(PRESETS as readonly string[]).includes(preset!)) errors.push(`unknown preset ${preset}`);
    // The last declaration in a block may omit its semicolon; still count it,
    // otherwise a rogue alias appended at the end would be invisible.
    const assignments = [...body!.matchAll(/(?<![\w-])(--[a-z0-9-]+)\s*:\s*([^;]+)\s*(?:;|$)/g)];
    for (const role of ACCENT_ROLES) {
      if (!assignments.some(([, name]) => name === `--accent-${role}`)) errors.push(`${preset!} misses --accent-${role}`);
    }
    for (const [, name, value] of assignments) {
      const role = (name as string).replace("--accent-", "");
      if (!(ACCENT_ROLES as readonly string[]).includes(role)) { errors.push(`${preset} may not assign ${name}`); continue; }
      const expected = `var(--accent-${preset}-${role})`;
      if (value!.trim() !== expected) errors.push(`${preset} ${name} must be exactly ${expected}`);
    }
    if (/#[0-9a-fA-F]{3,8}\b|(?:rgba?|hsla?|hwb|lab|lch|oklab|oklch|light-dark)\(/.test(body!)) errors.push(`${preset} block contains a colour literal`);
    if (assignments.length !== ACCENT_ROLES.length) errors.push(`${preset} block must assign only the four accent roles`);
  }
  return errors;
}
const SAMPLE_PRESETS = {
  blue: `--accent-ink: var(--accent-blue-ink); --accent-surface: var(--accent-blue-surface); --accent-line: var(--accent-blue-line); --accent-on: var(--accent-blue-on);`,
};

// Hex colours, colour functions and light-dark pairs; a component names a
// token instead. #hex is matched only where an id selector or anchor can't be.
const COLOR_LITERAL = /(?<![\w-])#[0-9a-fA-F]{3,8}\b|(?<![\w-])(?:rgba?|hsla?|hwb|lab|lch|oklab|oklch|light-dark)\(/g;

describe("one palette", () => {
  it("has the tokens every style relies on", () => {
    for (const name of ["--surface", "--panel", "--subtle", "--ink", "--muted-text", "--border", "--border-strong",
      "--accent-ink", "--danger", "--success", "--warning", "--overlay",
      "--seg-track", "--seg-thumb", "--seg-edge", "--control-text", "--selected-ring", "--shadow-pop", "--shadow-dialog",
      "--nav-hover", "--nav-selected", "--accent-indigo-ink"]) {
      expect(tokenNames, name).toContain(name);
    }
  });

  it("keeps colour literals out of every other style and component", () => {
    const found = others.flatMap(path => readFileSync(path, "utf8").split("\n").flatMap((line, i) =>
      [...line.matchAll(COLOR_LITERAL)].map(m => `${relative(SRC, path)}:${i + 1}: ${m[0]}`)));
    expect(found).toEqual([]);
  });

  it("never renames a token into a local alias", () => {
    const aliases = others.flatMap(path => [...readFileSync(path, "utf8")
      .matchAll(/(?<![\w-])(--[a-z0-9-]+)\s*:\s*var\(\s*(--[a-z0-9-]+)\s*\)\s*[;}]/g)]
      .filter(m => tokenNames.has(m[2]))
      .map(m => `${relative(SRC, path)}: ${m[1]} = ${m[2]}`));
    expect(aliases).toEqual([]);
  });

  it("defines each token once", () => {
    // Preset switch blocks deliberately repeat the four accent roles; they are
    // validated separately below and excluded from the single-definition count.
    const names = [...baseTokensText.matchAll(/(?<![\w-])(--[a-z0-9-]+)\s*:/g)].map(m => m[1]);
    expect(names.filter((n, i) => names.indexOf(n) !== i)).toEqual([]);
    for (const path of others) {
      const redefined = [...readFileSync(path, "utf8").matchAll(/(?<![\w-])(--[a-z0-9-]+)\s*:/g)]
        .map(m => m[1]).filter(n => tokenNames.has(n));
      expect(redefined, relative(SRC, path)).toEqual([]);
    }
  });

  it("switches each preset only through four same-name token aliases", () => {
    expect(accentBlockErrors(tokensText)).toEqual([]);
    for (const preset of PRESETS) {
      const block = tokensText.match(new RegExp(`:root\\[data-accent="${preset}"\\]\\s*\\{([^}]*)\\}`));
      expect(block, preset).not.toBeNull();
      for (const role of ACCENT_ROLES) {
        expect(block![1]!).toMatch(new RegExp(`--accent-${role}\\s*:\\s*var\\(--accent-${preset}-${role}\\)\\s*;`));
      }
    }
    expect(tokensText).not.toContain(':root[data-accent="indigo"]');
  });

  it("fails a preset block with a literal colour, a wrong alias or a missing role", () => {
    const wrap = (body: string) => `:root[data-accent="blue"] { ${body} }`;
    const literal = accentBlockErrors(wrap(SAMPLE_PRESETS.blue.replace("var(--accent-blue-ink)", "#123456")));
    expect(literal).toContain("blue --accent-ink must be exactly var(--accent-blue-ink)");
    expect(literal).toContain("blue block contains a colour literal");
    expect(accentBlockErrors(wrap(SAMPLE_PRESETS.blue.replace("var(--accent-blue-surface)", "var(--accent-teal-surface)")))
      .some(error => error.includes("blue --accent-surface must be exactly var(--accent-blue-surface)"))).toBe(true);
    expect(accentBlockErrors(wrap(SAMPLE_PRESETS.blue.replace("--accent-line: var(--accent-blue-line);", "")))
      .some(error => error.includes("blue misses --accent-line"))).toBe(true);
    expect(accentBlockErrors(wrap(SAMPLE_PRESETS.blue).replace('data-accent="blue"', 'data-accent="violet"'))
      .some(error => error.includes("unknown preset violet"))).toBe(true);
    // A final declaration without its semicolon is valid CSS, and must still be
    // counted so an extra rogue alias cannot hide at the end of the block.
    expect(accentBlockErrors(wrap(SAMPLE_PRESETS.blue.replace(/;$/, "")))).toEqual([]);
    expect(accentBlockErrors(wrap(`${SAMPLE_PRESETS.blue} --accent-ink: var(--accent-rose-ink)`)))
      .toContain("blue block must assign only the four accent roles");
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
const pairs = new Map([...tokensText.matchAll(
  /(?<![\w-])(--[a-z0-9-]+)\s*:\s*light-dark\(\s*(#[0-9a-fA-F]{3,6})\s*,\s*(#[0-9a-fA-F]{3,6})\s*\)\s*;/g)]
  .map(m => [m[1], { light: m[2], dark: m[3] }]));

describe("readable text in both themes", () => {
  const AA = 4.5;
  const cases: [string, string][] = [
    ...["--ink", "--muted-text"].flatMap(fg => ["--surface", "--panel", "--subtle"].map(bg => [fg, bg] as [string, string])),
    ["--control-text", "--seg-track"], ["--ink", "--seg-thumb"], ["--ink", "--nav-selected"],
    ["--accent-ink", "--accent-surface"], ["--accent-ink", "--panel"], ["--accent-on", "--accent-ink"],
    ...PRESETS.flatMap(preset => [
      [`--accent-${preset}-ink`, `--accent-${preset}-surface`] as [string, string],
      [`--accent-${preset}-ink`, "--panel"] as [string, string],
      [`--accent-${preset}-on`, `--accent-${preset}-ink`] as [string, string],
    ]),
    ["--danger", "--danger-surface"], ["--danger", "--panel"], ["--danger-on", "--danger"],
    ["--success", "--success-surface"], ["--success", "--panel"],
    ["--warning", "--warning-surface"], ["--warning", "--panel"],
  ];
  it.each(cases)("%s on %s reads at WCAG AA", (fg, bg) => {
    const f = pairs.get(fg), b = pairs.get(bg);
    expect(f, `${fg} is a light-dark pair of hex colours`).toBeDefined();
    expect(b, `${bg} is a light-dark pair of hex colours`).toBeDefined();
    for (const theme of ["light", "dark"] as const) {
      expect(contrast(f![theme], b![theme]), `${fg} on ${bg}, ${theme}`).toBeGreaterThanOrEqual(AA);
    }
  });
});

// A selected mark is a line, not a block of text, and a switch's track is a
// graphic control: WCAG 3:1 applies to both in light and dark.
describe("neutral marks in both themes", () => {
  const MIN = 3;
  const cases: [string, string][] = [
    ["--control-text", "--panel"], ["--control-text", "--surface"], ["--panel", "--ink"],
  ];
  it.each(cases)("%s on %s reads at 3:1", (fg, bg) => {
    const f = pairs.get(fg), b = pairs.get(bg);
    expect(f, `${fg} is a light-dark pair of hex colours`).toBeDefined();
    expect(b, `${bg} is a light-dark pair of hex colours`).toBeDefined();
    for (const theme of ["light", "dark"] as const) {
      expect(contrast(f![theme], b![theme]), `${fg} on ${bg}, ${theme}`).toBeGreaterThanOrEqual(MIN);
    }
  });
});
