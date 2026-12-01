import { expect, test } from "bun:test"
import { spawnSync } from "node:child_process"
import { mkdtempSync, readFileSync, rmSync } from "node:fs"
import { tmpdir } from "node:os"
import { join } from "node:path"

// Regression for a silent runner: when BUN_BIN cannot execute any test, the
// summary must still fail against the complete required-target manifest instead
// of accepting the single resource.unit evidence file.
test("the managed runner rejects a no-op BUN with the missing-target manifest", () => {
  const parent = mkdtempSync(join(tmpdir(), "managed-noop-"))
  try {
    const result = spawnSync("sh", [join(import.meta.dir, "run.sh")], {
      encoding: "utf8",
      timeout: 60_000,
      env: {
        ...process.env,
        BUN_BIN: "/usr/bin/true",
        MR_MANAGED_ROUTER_BIN: "/usr/bin/true",
        MR_MANAGED_TMP: parent,
      },
    })
    expect(result.status).not.toBe(0)
    const run = /^RUN=(.+)$/m.exec(result.stdout)?.[1]
    expect(run).toBeTruthy()
    const summary = JSON.parse(readFileSync(join(run!, "evidence", "summary.json"), "utf8")) as {
      accepted: boolean
      requiredPass: string[]
      requiredBlocked: string[]
      manifestMissing: string[]
    }
    expect(summary.accepted).toBe(false)
    expect(summary.requiredPass).toEqual(["resource.unit"])
    expect(summary.requiredBlocked).toContain("host.single-product")
    expect(summary.requiredBlocked).toContain("core.api-bound-state-reject")
    expect(summary.manifestMissing.length).toBeGreaterThan(0)
    expect(summary.manifestMissing).toEqual(
      expect.arrayContaining(["host.single-product", "core.api-bound-state-reject"]),
    )
  } finally {
    rmSync(parent, { recursive: true, force: true })
  }
}, 60_000)
