// Throw-on-use leaf shim for @opencode/pty. No persistent PTY is created in
// this run; any binaryPath read is a recorded trap.
const registry = (globalThis.__MR_MANAGED_LEAF_TRAPS__ ??= [])
function trap(property) {
  registry.push(`@opencode/pty:binaryPath.${property}`)
  throw new Error(`UNEXPECTED_EXTERNAL_PTY:binaryPath.${property}`)
}
export const binaryPath = {
  get path() {
    return trap("path")
  },
  get version() {
    return trap("version")
  },
  get sha256() {
    return trap("sha256")
  },
}
