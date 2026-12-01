import { validBaseURL, validID, type ConfigProvider } from "../control/config-client";

// A new provider starts with a readable name and a legal local id. The name
// suffix is the visible duplicate marker; the id suffix uses the same number
// but stays a single slug segment.
export function providerSlug(name: string, fallback: string): string {
  const slug = name.toLocaleLowerCase().replace(/[^a-z0-9._-]+/g, "-").replace(/-+/g, "-").replace(/^[^a-z0-9]+|[^a-z0-9]+$/g, "").slice(0, 64);
  if (slug && validID(slug)) return slug;
  return validID(fallback) ? fallback : "provider";
}

export function uniqueProviderName(name: string, providers: readonly Pick<ConfigProvider, "name" | "id">[]): string {
  const shown = (provider: Pick<ConfigProvider, "name" | "id">) => provider.name ?? provider.id;
  let candidate = name, suffix = 2;
  while (providers.some(provider => shown(provider) === candidate)) candidate = `${name} ${suffix++}`;
  return candidate;
}

export function uniqueProviderID(slug: string, providers: readonly Pick<ConfigProvider, "id">[]): string {
  const taken = new Set(providers.map(provider => provider.id));
  let candidate = slug, suffix = 2;
  while (taken.has(candidate)) {
    const tail = `-${suffix++}`;
    candidate = slug.slice(0, 64 - tail.length) + tail;
  }
  return candidate;
}

// Canonical spelling used to decide whether two model base URLs reach the same
// destination. It mirrors the relevant parts of Core's schema-4 canonical model
// base: lower-case scheme/host, keep a non-default port, drop HTTPS :443 and
// trim one trailing slash. An invalid draft keeps its raw spelling so an
// unfinished edit is never mistaken for the saved destination.
export function canonicalProviderBase(raw: string): string {
  if (!validBaseURL(raw)) return raw;
  const parts = /^(https|http):\/\/([^/]+)(\/.*)?$/.exec(raw);
  if (!parts) return raw;
  const scheme = parts[1], authority = parts[2], path = (parts[3] ?? "").replace(/\/$/, "");
  const v6 = /^\[([^\]]+)\](?::([0-9]+))?$/.exec(authority);
  const host = v6 ? `[${v6[1].toLowerCase()}]` : authority.replace(/:[0-9]+$/, "").toLowerCase();
  const port = v6 ? v6[2] : /:([0-9]+)$/.exec(authority)?.[1];
  return `${scheme}://${host}${port && !(scheme === "https" && port === "443") ? `:${port}` : ""}${path}`;
}

export function providerHost(baseUrl: string | undefined): string {
  try { return new URL(baseUrl ?? "").host || (baseUrl ?? ""); } catch { return baseUrl ?? ""; }
}
