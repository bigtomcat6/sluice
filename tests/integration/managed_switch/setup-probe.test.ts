import { expect, test } from "bun:test"
import { spawnSync } from "node:child_process"
import { existsSync, mkdirSync, mkdtempSync, rmSync, symlinkSync, writeFileSync } from "node:fs"
import { tmpdir } from "node:os"
import { join } from "node:path"

test("probe setup rejects the source itself, descendants and aliases before writing", () => {
  const root = mkdtempSync(join(tmpdir(), "managed-probe-path-"))
  try {
    const source = join(root, "source")
    const alias = join(root, "alias")
    mkdirSync(join(source, "packages/sdk/src"), { recursive: true })
    writeFileSync(join(source, "packages/sdk/src/opencode.ts"), "")
    writeFileSync(join(source, "bun.lock"), "")
    symlinkSync(source, alias)
    // Emulate the two Git identity queries in a disposable source, never the pinned checkout.
    writeFileSync(join(root, "git"), `#!/bin/sh
case "$3" in
  describe) echo v2.4.2 ;;
  rev-parse) echo fc31a485317970bcf6be7b431a9830aaef875731 ;;
  *) exit 99 ;;
esac
`, { mode: 0o700 })
    const destinations = [source, join(source, "direct"), `${alias}/`, join(alias, "aliased")]
    const caseAlias = join(root, "SOURCE")
    if (existsSync(caseAlias)) destinations.push(join(caseAlias, "case-alias"))
    const results = destinations.map((dest) =>
      spawnSync("sh", [join(import.meta.dir, "setup-probe.sh"), source, dest], {
        encoding: "utf8",
        env: { ...process.env, PATH: `${root}:${process.env.PATH}`, BUN_BIN: "/usr/bin/true" },
      }),
    )
    expect(results.map((result) => result.status)).toEqual(destinations.map(() => 64))
    expect(results.every((result) => result.stderr.includes("inside the pinned source"))).toBe(true)
    expect(["node_modules", "direct", "aliased", "case-alias"].some((entry) => existsSync(join(source, entry)))).toBe(false)
  } finally {
    rmSync(root, { recursive: true, force: true })
  }
})
