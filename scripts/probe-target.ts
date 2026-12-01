// Exact members of bun-types 1.3.14's Bun.Build.CompileTarget union.
const compileTargets: Bun.Build.CompileTarget[] = [
  "bun-darwin-x64", "bun-darwin-x64-baseline", "bun-darwin-x64-modern",
  "bun-darwin-arm64", "bun-darwin-arm64-baseline", "bun-darwin-arm64-modern",
  "bun-darwin-aarch64", "bun-darwin-aarch64-baseline", "bun-darwin-aarch64-modern",
  "bun-linux-x64", "bun-linux-x64-glibc", "bun-linux-x64-musl",
  "bun-linux-x64-baseline", "bun-linux-x64-modern",
  "bun-linux-x64-baseline-glibc", "bun-linux-x64-baseline-musl",
  "bun-linux-x64-modern-glibc", "bun-linux-x64-modern-musl",
  "bun-linux-arm64", "bun-linux-arm64-glibc", "bun-linux-arm64-musl",
  "bun-linux-arm64-baseline", "bun-linux-arm64-modern",
  "bun-linux-arm64-baseline-glibc", "bun-linux-arm64-baseline-musl",
  "bun-linux-arm64-modern-glibc", "bun-linux-arm64-modern-musl",
  "bun-linux-aarch64", "bun-linux-aarch64-glibc", "bun-linux-aarch64-musl",
  "bun-linux-aarch64-baseline", "bun-linux-aarch64-modern",
  "bun-linux-aarch64-baseline-glibc", "bun-linux-aarch64-baseline-musl",
  "bun-linux-aarch64-modern-glibc", "bun-linux-aarch64-modern-musl",
  "bun-windows-x64", "bun-windows-arm64", "bun-windows-aarch64",
  "bun-windows-x64-baseline", "bun-windows-x64-modern",
]

export function resolveProbeTarget(
  target: string | undefined,
  platform = process.platform,
  arch = process.arch,
): Bun.Build.CompileTarget {
  const os = platform === "win32" ? "windows" : platform
  const candidate = target ?? `bun-${os}-${arch}`
  const supported = compileTargets.find((value) => value === candidate)
  if (supported === undefined) throw new Error("Unsupported probe compile target")
  return supported
}
