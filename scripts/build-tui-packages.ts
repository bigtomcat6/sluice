import { existsSync, realpathSync } from "node:fs"
import path from "node:path"

// packageRoot finds an installed package directory by reading the filesystem
// only: it never downloads, and a missing package is a hard error. It checks the
// repository's top-level node_modules first (Bun's hoisted layout, and the direct
// dependencies of an isolated install). It then walks up from the real directory
// of the dependent package `from`, as Node does, which finds the packages Bun's
// isolated linker keeps beside their dependent, including in its global store.
// The walk never leaves the repository or the node_modules tree holding `from`.
export function packageRoot(repoRoot: string, name: string, from: string = repoRoot): string {
  const segments = name.split("/")
  const top = path.join(repoRoot, "node_modules", ...segments)
  if (existsSync(path.join(top, "package.json"))) return top
  const stop = realpathSync(repoRoot)
  for (let dir = realpathSync(from); ; dir = path.dirname(dir)) {
    if (path.basename(dir) !== "node_modules") {
      const candidate = path.join(dir, "node_modules", ...segments)
      if (existsSync(path.join(candidate, "package.json"))) return candidate
    }
    if (dir === stop || !dir.split(path.sep).includes("node_modules")) break
  }
  throw new Error(`required package ${name} is not installed; refusing to build`)
}
