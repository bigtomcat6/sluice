import { Database } from "bun:sqlite"
import { mkdirSync, readFileSync, readdirSync, writeFileSync, appendFileSync } from "node:fs"
import { join } from "node:path"

const run = process.env.MR_MANAGED_RUN
if (!run) throw new Error("MR_MANAGED_RUN is required (private run directory)")
for (const dir of [
  "home",
  "tmp",
  "xdg/config",
  "xdg/cache",
  "xdg/data",
  "xdg/state",
  "cache",
  "project",
  "db",
  "config",
  "evidence",
])
  mkdirSync(join(run, dir), { recursive: true, mode: 0o700 })

process.env.HOME = join(run, "home")
process.env.XDG_CONFIG_HOME = join(run, "xdg/config")
process.env.XDG_CACHE_HOME = join(run, "xdg/cache")
process.env.XDG_DATA_HOME = join(run, "xdg/data")
process.env.XDG_STATE_HOME = join(run, "xdg/state")
process.env.OPENCODE_CONFIG_DIR = join(run, "config")
process.env.TMPDIR = join(run, "tmp")
process.env.TMP = process.env.TMPDIR
process.env.TEMP = process.env.TMPDIR
process.env.BUN_INSTALL_CACHE_DIR = join(run, "cache")
process.env.BUN_RUNTIME_TRANSPILER_CACHE_PATH = join(run, "cache/transpile")

export const runDir = run
export const paths = {
  db: join(run, "db/opencode.sqlite"),
  config: join(run, "config"),
  project: join(run, "project"),
  evidence: join(run, "evidence"),
  pairingRoot: join(run, "pairing"),
  capabilityFile: join(run, "pairing/capability.json"),
}
mkdirSync(paths.pairingRoot, { recursive: true, mode: 0o700 })
process.chdir(paths.project)

/** Private 0700 provenance ledger directory. Tests may inspect or damage only completed records. */
export const ledgerRoot = join(paths.pairingRoot, "ledger")

export function writeEvidence(name: string, value: unknown) {
  const body = `${JSON.stringify(value, null, 2)}\n`
  writeFileSync(join(paths.evidence, name), body, { mode: 0o600 })
}

export function appendLog(name: string, text: string) {
  appendFileSync(join(paths.evidence, name), text, { mode: 0o600 })
}

/**
 * Read the real persistent plugin KV intents without exposing request IDs,
 * epochs or credential digests. This observes the same SQLite database the
 * product plugin uses; it is not a substitute for the plugin storage API.
 */
export function readIntents(): {
  intents: Array<Record<string, unknown>>
  error?: string
} {
  let db: Database | undefined
  try {
    db = new Database(paths.db, { readonly: true })
    const rows = db.query("select key, value from kv where key like '%:intent:%'").all() as Array<{
      key: string
      value: string
    }>
    const intents = rows.map((row) => {
      const value = JSON.parse(row.value) as Record<string, unknown>
      const step = value.step as Record<string, unknown> | undefined
      return {
        sessionID: value.sessionID,
        humanRoot: value.humanRoot,
        affinity: value.affinity,
        bindingID: value.bindingID,
        selectionRevision: value.selectionRevision,
        status: value.status,
        step: step
          ? { assistantID: step.assistantID, responseID: step.responseID,
              responseDigest: step.responseDigest, requestDigest: step.requestDigest }
          : null,
        requestDigestPresent: typeof value.requestDigest === "string",
        targetKind: (value.target as Record<string, unknown> | undefined)?.kind,
      }
    })
    return { intents }
  } catch (error) {
    return { intents: [], error: String(error) }
  } finally {
    db?.close()
  }
}

/** Read the private provenance ledger files (safe record shape only). */
export function readLedger(): {
  records: Array<Record<string, unknown>>
  error?: string
} {
  const root = join(paths.pairingRoot, "ledger")
  try {
    const records = readdirSync(root)
      .filter((name) => name.endsWith(".json"))
      .sort()
      .map((name) => {
        const value = JSON.parse(readFileSync(join(root, name), "utf8")) as Record<string, unknown>
        return {
          version: value.version,
          kind: value.kind,
          target: value.target,
          sessionAffinity: value.sessionAffinity,
          hostEpoch: value.hostEpoch,
          responseID: value.responseID,
          messageIDs: value.messageIDs,
          messageCount: value.messageCount,
          digest: value.digest,
        }
      })
    return { records }
  } catch (error) {
    if ((error as { code?: string })?.code === "ENOENT") return { records: [] }
    return { records: [], error: String(error) }
  }
}

export function readHostLog(): string {
  try {
    return readFileSync(join(paths.evidence, "host.log"), "utf8")
  } catch {
    return ""
  }
}

export function hostLogHas(needle: string): boolean {
  return readHostLog().includes(needle)
}

export function leafTrapCount() {
  return globalThis.__MR_MANAGED_LEAF_TRAPS__?.length ?? 0
}

export function networkState() {
  return globalThis.__MR_MANAGED_NET__ ?? { violations: [], fetchCalls: [], canonical: [] }
}

export async function waitForPlugin(
  host: { plugin: { list: (input?: unknown) => Promise<unknown> } },
  id: string,
  timeoutMs = 15_000,
) {
  const deadline = Date.now() + timeoutMs
  let last: unknown
  while (Date.now() < deadline) {
    const listing = (await host.plugin.list()) as { data?: Array<{ id: string; state?: { status?: string } }> }
    last = listing
    const match = listing?.data?.find((item) => item.id === id)
    if (match?.state?.status === "active") return { item: match, listing }
    if (match?.state?.status === "failed") {
      throw new Error(`MR_MANAGED_PLUGIN_FAILED:${id}:${JSON.stringify(match)}`)
    }
    await new Promise((resolve) => setTimeout(resolve, 20))
  }
  throw new Error(`MR_MANAGED_PLUGIN_NOT_ACTIVE:${id}:${JSON.stringify(last)}`)
}
