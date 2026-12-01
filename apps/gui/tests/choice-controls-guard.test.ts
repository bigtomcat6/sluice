// A choice among fixed options has one way to be written: SegmentedControl.
// A hand-made radio group would bring back its own look and keyboard rules.
import { describe, expect, it } from "vitest";
import { readdirSync, readFileSync } from "node:fs";
import { join, relative } from "node:path";

const SRC = "src";

function sourceFiles(dir: string): string[] {
  return readdirSync(dir, { withFileTypes: true }).flatMap(entry => {
    const path = join(dir, entry.name);
    if (entry.isDirectory()) return sourceFiles(path);
    return /\.(vue|ts|js)$/.test(entry.name) ? [path] : [];
  });
}

describe("one way to choose among options", () => {
  it("has no native radio input anywhere in the GUI source", () => {
    const found = sourceFiles(SRC).flatMap(path => readFileSync(path, "utf8").split("\n").flatMap((line, i) =>
      /type\s*=\s*["']radio["']/.test(line) ? [`${relative(SRC, path)}:${i + 1}`] : []));
    expect(found).toEqual([]);
  });
});
