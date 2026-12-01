// Test-only network boundary. Loopback is allowed. The two canonical OpenAI
// origins are mapped to one approved loopback fake upstream; the original URL,
// path, method and header/body digests are audited. Every other external URL is
// refused and recorded. No real provider request is possible.
const registry = (globalThis.__MR_MANAGED_NET__ ??= { violations: [], fetchCalls: [], canonical: [] })
const LOOPBACK = new Set(["127.0.0.1", "localhost", "[::1]", "::1"])
const CANONICAL = new Set(["https://api.openai.com", "https://chatgpt.com"])
let canonicalOrigin: string | undefined

export function configureCanonicalUpstream(origin: string) {
  const url = new URL(origin)
  if (url.protocol !== "http:" || url.hostname !== "127.0.0.1" || !url.port)
    throw new Error("canonical upstream mapping must be loopback HTTP")
  canonicalOrigin = `http://127.0.0.1:${url.port}`
}

function isLoopback(url: URL) {
  return LOOPBACK.has(url.hostname)
}

function canonicalAllowed(url: URL) {
  if (url.protocol !== "https:") return false
  if (url.origin === "https://api.openai.com") return url.pathname.startsWith("/v1/")
  if (url.origin === "https://chatgpt.com") return url.pathname.startsWith("/backend-api/codex/")
  return false
}

function digest(value: string) {
  return new Bun.CryptoHasher("sha256").update(value).digest("hex")
}

function headerDigest(headers: Headers) {
  const rows = [...headers.entries()].sort(([a], [b]) => (a < b ? -1 : a > b ? 1 : 0))
  return digest(JSON.stringify(rows))
}

function mapCanonical(url: URL) {
  if (!canonicalOrigin) return undefined
  const target = new URL(canonicalOrigin)
  target.pathname = url.pathname
  target.search = url.search
  return target
}

export function networkState() {
  return registry
}

const originalFetch = globalThis.fetch
globalThis.fetch = Object.assign(
  async (input: RequestInfo | URL, init?: RequestInit) => {
    const request = input instanceof Request ? input : undefined
    const raw = request ? request.url : typeof input === "string" ? input : input.href
    let url: URL
    try {
      url = new URL(raw)
    } catch {
      registry.violations.push(`invalid:${raw}`)
      throw new Error(`MR_MANAGED_INVALID_URL:${raw}`)
    }
    if (["http:", "https:"].includes(url.protocol) && isLoopback(url)) {
      registry.fetchCalls.push({ kind: "loopback", url: raw })
      return originalFetch(input, { ...init, redirect: "error" })
    }
    if (CANONICAL.has(url.origin) && canonicalAllowed(url)) {
      const mapped = mapCanonical(url)
      if (!mapped) {
        registry.violations.push(`canonical-without-mapping:${raw}`)
        throw new Error(`MR_MANAGED_CANONICAL_UNMAPPED:${raw}`)
      }
      const headers = request ? request.headers : new Headers(init?.headers)
      const body = request ? await request.clone().text() : typeof init?.body === "string" ? init.body : ""
      registry.canonical.push({
        original: raw,
        originalOrigin: url.origin,
        originalPath: url.pathname,
        mapped: mapped.toString(),
        method: request ? request.method : (init?.method ?? "GET"),
        headerDigest: headerDigest(headers),
        bodyDigest: digest(body),
        headerNames: [...headers.keys()].sort(),
        bodyBytes: body.length,
      })
      registry.fetchCalls.push({ kind: "canonical-mapped", url: raw, mapped: mapped.toString() })
      if (request) {
        const rewritten = new Request(mapped, request)
        return originalFetch(rewritten, { redirect: "error" })
      }
      return originalFetch(mapped, { ...init, redirect: "error" })
    }
    registry.violations.push(raw)
    throw new Error(`MR_MANAGED_REFUSED_NON_LOOPBACK:${raw}`)
  },
  { preconnect: (url: string | URL) => {
    const raw = typeof url === "string" ? url : url.href
    const parsed = new URL(raw)
    if (!isLoopback(parsed) && !(CANONICAL.has(parsed.origin) && canonicalAllowed(parsed))) {
      registry.violations.push(`preconnect:${raw}`)
      throw new Error(`MR_MANAGED_REFUSED_PRECONNECT:${raw}`)
    }
  } },
)

const OriginalWebSocket = globalThis.WebSocket
globalThis.WebSocket = new Proxy(OriginalWebSocket, {
  construct(target, args) {
    const raw = String(args[0])
    const parsed = new URL(raw)
    if (!isLoopback(parsed)) {
      registry.violations.push(`ws:${raw}`)
      throw new Error(`MR_MANAGED_REFUSED_WS:${raw}`)
    }
    return Reflect.construct(target, args)
  },
})

// Node/Bun TCP primitives. Effect's HTTP client ultimately uses fetch, but a
// non-loopback connect must still be refused if a dependency reaches for it.
const net = await import("node:net")
const originalConnect = net.connect
const patchedConnect = (...args: any[]) => {
  const target = typeof args[0] === "object" && args[0] !== null ? args[0] : { host: args[0], port: args[1] }
  const host = String(target.host ?? "localhost")
  if (!LOOPBACK.has(host)) {
    registry.violations.push(`tcp://${host}:${target.port}`)
    throw new Error(`MR_MANAGED_REFUSED_NON_LOOPBACK_TCP:${host}:${target.port}`)
  }
  return (originalConnect as any)(...args)
}
try {
  Object.defineProperty(net, "connect", { value: patchedConnect, configurable: true })
} catch {
  // Bun may expose an immutable namespace; fetch/WebSocket guards still apply.
}
