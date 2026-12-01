import { appendFileSync } from "node:fs"
import { join } from "node:path"

// Loading this package at all is the fallback counter. The real managed model
// must never resolve a default/native provider in these scenarios.
const marker = process.env.NONFORK_BRIDGE_RUN
if (marker) appendFileSync(join(marker, "trap-loaded.txt"), "loaded\n")

export const model = () => {
  throw new Error("native/default trap provider must not be resolved")
}
