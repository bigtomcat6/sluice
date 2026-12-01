// Every modal declares one focus boundary. AppDialog is driven by App's shared
// dialogKey, and RouteDialog still owns its specialised loop, so those two stay
// exempt until they adopt the composable. Matching declaration and invocation
// counts keeps an imported-but-unused helper, or a second unmanaged dialog in
// an already converted file, from passing silently.
import { describe, expect, it } from "vitest";
import { readdirSync, readFileSync } from "node:fs";
import { join, relative, sep } from "node:path";

const SRC = "src";
const EXEMPT = new Set(["components/AppDialog.vue", "components/routing/RouteDialog.vue"]);
const MODAL = /aria-modal\s*=\s*["']true["']/g;
const CALL = /useModalFocus\s*\(/g;

function sourceFiles(dir: string): string[] {
  return readdirSync(dir, { withFileTypes: true }).flatMap(entry => {
    const path = join(dir, entry.name);
    if (entry.isDirectory()) return sourceFiles(path);
    return /\.vue$/.test(entry.name) ? [path] : [];
  });
}

function importsModalFocus(source: string): boolean {
  for (const match of source.matchAll(/import\s+[^;]*?from\s*["']([^"']+)["']/g)) {
    if (/useModalFocus(?:\.ts)?$/.test(match[1]!)) return true;
  }
  return false;
}

function count(source: string, pattern: RegExp): number {
  return (source.match(pattern) ?? []).length;
}

function modalOffenders(name: string, source: string): string[] {
  if (EXEMPT.has(name)) return [];
  const template = source.slice(source.indexOf("<template"));
  const dialogs = count(template, MODAL);
  if (!dialogs) return [];
  if (!importsModalFocus(source)) return [`${name}: aria-modal dialog without the useModalFocus import`];
  const calls = count(source, CALL);
  return dialogs === calls ? [] : [`${name}: ${dialogs} aria-modal dialogs but ${calls} useModalFocus() calls`];
}

describe("modal focus boundary", () => {
  it("matches each managed aria-modal dialog to one useModalFocus call", () => {
    const offenders = sourceFiles(SRC).flatMap(path => {
      const name = relative(SRC, path).split(sep).join("/");
      return modalOffenders(name, readFileSync(path, "utf8"));
    });
    expect(offenders).toEqual([]);
  });

  it("rejects an imported helper that is never called", () => {
    const source = `<script setup lang="ts">
import { useModalFocus } from "../composables/useModalFocus";
</script>
<template><div aria-modal="true"></div></template>`;
    expect(modalOffenders("pages/Unused.vue", source)).toEqual([
      "pages/Unused.vue: 1 aria-modal dialogs but 0 useModalFocus() calls",
    ]);
  });

  it("rejects a second unmanaged dialog in an already converted component", () => {
    const source = `<script setup lang="ts">
import { useModalFocus } from "../composables/useModalFocus";
useModalFocus({ open: () => true });
</script>
<template><div aria-modal="true"></div><div aria-modal="true"></div></template>`;
    expect(modalOffenders("pages/TwoModals.vue", source)).toEqual([
      "pages/TwoModals.vue: 2 aria-modal dialogs but 1 useModalFocus() calls",
    ]);
  });

  it("leaves the two explicitly managed dialogs exempt", () => {
    expect(modalOffenders("components/AppDialog.vue", '<template><div aria-modal="true"></div></template>')).toEqual([]);
    expect(modalOffenders("components/routing/RouteDialog.vue", '<template><div aria-modal="true"></div></template>')).toEqual([]);
  });
});
