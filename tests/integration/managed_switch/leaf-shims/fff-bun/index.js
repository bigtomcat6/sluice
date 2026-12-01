// Throw-on-use leaf shim for @ff-labs/fff-bun. The real native package is
// absent from the read-only probe graph; fs.fff:false means this is never used.
const registry = (globalThis.__MR_MANAGED_LEAF_TRAPS__ ??= [])
function trap(method) {
  registry.push(`@ff-labs/fff-bun:${method}`)
  throw new Error(`UNEXPECTED_EXTERNAL_FILE_SEARCH:${method}`)
}
export const FileFinder = {
  isAvailable: () => trap("FileFinder.isAvailable"),
  create: () => trap("FileFinder.create"),
}
