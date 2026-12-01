// scripts/build-tui.ts resolves the target native package and every license
// through packageRoot. Bun's isolated linker (with or without its global store)
// keeps optional and transitive packages beside their dependent, not in
// <repo>/node_modules, so resolution has to follow the dependent's real directory.
import { expect, test } from "bun:test"
import { mkdirSync, mkdtempSync, realpathSync, rmSync, symlinkSync, writeFileSync } from "node:fs"
import { tmpdir } from "node:os"
import path from "node:path"
import { packageRoot } from "../../../scripts/build-tui-packages"

const native = ["@opentui", "core-darwin-arm64"]
const nativeName = native.join("/")

function pkg(dir: string, name: string) {
  mkdirSync(dir, { recursive: true })
  writeFileSync(path.join(dir, "package.json"), JSON.stringify({ name }))
}

// Junctions need no privilege on Windows; POSIX ignores the type.
function link(target: string, at: string) {
  mkdirSync(path.dirname(at), { recursive: true })
  symlinkSync(target, at, "junction")
}

function withRoot(run: (root: string) => void) {
  const root = mkdtempSync(path.join(tmpdir(), "router-packages-"))
  try {
    run(root)
  } finally {
    rmSync(root, { recursive: true, force: true })
  }
}

test("hoisted install resolves every package from the repository's node_modules", () => {
  withRoot((root) => {
    const top = path.join(root, "repo", "node_modules")
    pkg(path.join(top, "@opentui", "core"), "@opentui/core")
    pkg(path.join(top, ...native), nativeName)
    pkg(path.join(top, "csstype"), "csstype") // types only: no JS entry to resolve
    const core = packageRoot(path.join(root, "repo"), "@opentui/core")
    expect(core).toBe(path.join(top, "@opentui", "core"))
    expect(packageRoot(path.join(root, "repo"), nativeName, core)).toBe(path.join(top, ...native))
    expect(packageRoot(path.join(root, "repo"), "csstype", core)).toBe(path.join(top, "csstype"))
  })
})

for (const globalStore of [false, true]) {
  test(`isolated install${globalStore ? " with a global store" : ""} resolves from the dependent's real directory`, () => {
    withRoot((root) => {
      const repo = path.join(root, "repo")
      const bun = path.join(repo, "node_modules", ".bun")
      const store = globalStore ? path.join(root, "store") : bun
      // Each entry holds one package beside links to its own dependencies.
      const entry = (id: string, ...name: string[]) => path.join(store, id, "node_modules", ...name)
      pkg(entry("core@1", "@opentui", "core"), "@opentui/core")
      pkg(entry("native@1", ...native), nativeName)
      pkg(entry("marked@1", "marked"), "marked")
      link(entry("native@1", ...native), entry("core@1", ...native))
      link(entry("marked@1", "marked"), entry("core@1", "marked"))
      if (globalStore) link(path.join(store, "core@1"), path.join(bun, "core@1"))
      // Only direct dependencies are linked at the top level.
      link(path.join(bun, "core@1", "node_modules", "@opentui", "core"), path.join(repo, "node_modules", "@opentui", "core"))
      // Packages outside the repository and the store entry are never used.
      pkg(path.join(root, "node_modules", "stray"), "stray")
      pkg(path.join(store, "node_modules", "stray"), "stray")

      const core = packageRoot(repo, "@opentui/core")
      expect(core).toBe(path.join(repo, "node_modules", "@opentui", "core"))
      expect(realpathSync(packageRoot(repo, nativeName, core))).toBe(realpathSync(entry("native@1", ...native)))
      expect(realpathSync(packageRoot(repo, "marked", core))).toBe(realpathSync(entry("marked@1", "marked")))
      expect(() => packageRoot(repo, nativeName)).toThrow(`required package ${nativeName} is not installed; refusing to build`)
      expect(() => packageRoot(repo, "stray")).toThrow("refusing to build")
      if (globalStore) expect(() => packageRoot(repo, "stray", core)).toThrow("refusing to build")
    })
  })
}
