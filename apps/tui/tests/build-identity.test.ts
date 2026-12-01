import { expect, test } from "bun:test"
import path from "node:path"
import { releaseDefines } from "../../../scripts/build-tui-options"

test("release identity is exact, quoted and limited to two fields", () => {
  const version = '0.1.0-"quoted"\\界'
  const commit = "a".repeat(40)
  const defs = releaseDefines(version, commit)
  expect(Object.keys(defs).sort()).toEqual(["__ROUTER_COMMIT__", "__ROUTER_VERSION__"])
  expect(JSON.parse(defs.__ROUTER_VERSION__!)).toBe(version)
  expect(JSON.parse(defs.__ROUTER_COMMIT__!)).toBe(commit)
  for (const bad of ["", "dev", "none", "unknown", "a".repeat(257), "界".repeat(86), "key\nsecret", "key\u0085secret"]) {
    expect(() => releaseDefines(bad, commit)).toThrow("release_identity_required")
    expect(() => releaseDefines(version, bad)).toThrow("release_identity_required")
  }
  expect(() => releaseDefines("界".repeat(85), "a".repeat(256))).not.toThrow()
})

test("supported Bun compiles build-info literals without ambient env values", async () => {
  // Mirrors pkgbuild.MinimumBunVersion (@opentui/core engines.bun >=1.3.0); newer Bun is allowed.
  expect(Bun.semver.satisfies(Bun.version, ">=1.3.0")).toBe(true)
  const prior = process.env.ROUTER_IDENTITY_KEY_SENTINEL
  process.env.ROUTER_IDENTITY_KEY_SENTINEL = "SECRET_VALUE_NOT_FOR_BUNDLE"
  try {
    const result = await Bun.build({
      entrypoints: [path.resolve(import.meta.dir, "../src/build-info.ts")],
      target: "bun",
      define: releaseDefines("0.1.0-registry-readonly", "a".repeat(40)),
    })
    expect(result.success).toBe(true)
    const text = await result.outputs[0]!.text()
    expect(text).toContain("0.1.0-registry-readonly")
    expect(text).toContain("a".repeat(40))
    expect(text).not.toContain("SECRET_VALUE_NOT_FOR_BUNDLE")
    expect(text).not.toContain("ROUTER_IDENTITY_KEY_SENTINEL")
  } finally {
    if (prior === undefined) delete process.env.ROUTER_IDENTITY_KEY_SENTINEL
    else process.env.ROUTER_IDENTITY_KEY_SENTINEL = prior
  }
})
