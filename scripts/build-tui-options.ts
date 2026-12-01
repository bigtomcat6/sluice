export function releaseDefines(version: string, commit: string): Record<string, string> {
  const valid = (s: string) => s.length > 0 && new TextEncoder().encode(s).length <= 256 &&
    !/[\u0000-\u001f\u007f-\u009f]/.test(s) && !["dev", "none", "unknown"].includes(s)
  if (!valid(version) || !valid(commit)) throw new Error("release_identity_required")
  return { __ROUTER_VERSION__: JSON.stringify(version), __ROUTER_COMMIT__: JSON.stringify(commit) }
}
