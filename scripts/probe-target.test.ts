import { expect, test } from "bun:test"
import { resolveProbeTarget } from "./probe-target"

test("unsupported probe targets fail with a stable input-free error", () => {
  for (const input of ["", "bun-freebsd-x64", "bun-linux-ia32", "bun-windows-arm64-modern", "secret-canary-target\n"]) {
    expect(() => resolveProbeTarget(input)).toThrow(/^Unsupported probe compile target$/)
  }
  expect(() => resolveProbeTarget(undefined, "freebsd", "x64")).toThrow(/^Unsupported probe compile target$/)
})

test("all installed official CompileTarget members remain accepted unchanged", () => {
  for (const arch of ["x64", "arm64", "aarch64"]) {
    for (const simd of ["", "-baseline", "-modern"]) {
      const darwin = `bun-darwin-${arch}${simd}`
      expect(darwin).toBe(resolveProbeTarget(darwin))
      for (const libc of ["", "-glibc", "-musl"]) {
        const linux = `bun-linux-${arch}${simd}${libc}`
        expect(linux).toBe(resolveProbeTarget(linux))
      }
    }
    const windows = `bun-windows-${arch}`
    expect(windows).toBe(resolveProbeTarget(windows))
  }
  for (const simd of ["baseline", "modern"]) {
    const windows = `bun-windows-x64-${simd}`
    expect(windows).toBe(resolveProbeTarget(windows))
  }
})

test("probe host defaults retain OS mapping and architecture", () => {
  for (const platform of ["darwin", "linux", "win32"] as const) {
    for (const arch of ["arm64", "x64"] as const) {
      expect(resolveProbeTarget(undefined, platform, arch)).toBe(`bun-${platform === "win32" ? "windows" : platform}-${arch}`)
    }
  }
  expect(`bun-${process.platform === "win32" ? "windows" : process.platform}-${process.arch}`).toBe(resolveProbeTarget(undefined))
  expect(resolveProbeTarget("bun-linux-x64", "darwin", "arm64")).toBe("bun-linux-x64")
})
