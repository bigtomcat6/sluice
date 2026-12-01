import type { StorageLike } from "./storage";

export const TIMEZONE_RECENT_KEY = "model-router:target-group-timezones:v1";
export const MAX_RECENT_TIMEZONES = 8;
const MAX_RECENT_BYTES = 4096;
const CONTROL = /[\u0000-\u001f\u007f-\u009f]/;
// ECMA-402 accepts bare UTC offset identifiers here, but Core validates the
// saved value with time.LoadLocation, which only accepts time zone names.
const OFFSET_IDENTIFIER = /^[+-]\d{2}(?::?\d{2})?$/;

export interface TimezoneCatalog { zones: string[]; full: boolean }

function browserLocalZone(): string {
  try {
    const zone = Intl.DateTimeFormat().resolvedOptions().timeZone;
    return typeof zone === "string" ? zone : "";
  } catch { return ""; }
}

export function usableZone(zone: unknown): zone is string {
  if (typeof zone !== "string" || !zone || zone === "Local" || zone.length > 128 || CONTROL.test(zone) || !zone.isWellFormed()) return false;
  if (OFFSET_IDENTIFIER.test(zone)) return false;
  try { new Intl.DateTimeFormat("en-US", { timeZone: zone }); return true; } catch { return false; }
}

// timezoneCatalog uses the complete runtime IANA directory when the platform
// exposes it. Extras keep an existing/legacy value visible even when that
// value is not listed by Intl.supportedValuesOf.
export function timezoneCatalog(extras: Iterable<string> = []): TimezoneCatalog {
  const zones = new Set<string>(["UTC"]);
  let full = false;
  try {
    const supported = typeof Intl.supportedValuesOf === "function" ? Intl.supportedValuesOf("timeZone") : [];
    if (Array.isArray(supported) && supported.length) {
      full = true;
      for (const zone of supported) if (usableZone(zone)) zones.add(zone);
    }
  } catch { /* Older WebViews keep a bounded fallback below. */ }
  const local = browserLocalZone();
  if (usableZone(local)) zones.add(local);
  for (const zone of extras) if (usableZone(zone)) zones.add(zone);
  return {
    full,
    zones: [...zones].sort((a, b) => a === "UTC" ? -1 : b === "UTC" ? 1 : a.localeCompare(b, "en")),
  };
}

// Computes the offset at one instant so the same IANA zone can show +05:00 in
// winter and +04:00 in summer. It never guesses from a stored offset.
export function zoneOffsetMinutes(zone: string, at: number): number | null {
  if (!usableZone(zone)) return null;
  const instant = Math.floor(at / 1000) * 1000;
  try {
    const parts = new Intl.DateTimeFormat("en-GB", {
      timeZone: zone, year: "numeric", month: "2-digit", day: "2-digit",
      hour: "2-digit", minute: "2-digit", second: "2-digit", hourCycle: "h23",
    }).formatToParts(instant);
    const value = (type: Intl.DateTimeFormatPartTypes) => Number(parts.find(part => part.type === type)?.value);
    const wall = Date.UTC(value("year"), value("month") - 1, value("day"), value("hour"), value("minute"), value("second"));
    return Math.round((wall - instant) / 60000);
  } catch { return null; }
}

export function formatZoneOffset(minutes: number | null): string {
  if (minutes === null) return "偏移未知";
  const sign = minutes < 0 ? "-" : "+";
  const absolute = Math.abs(minutes);
  return `UTC${sign}${String(Math.floor(absolute / 60)).padStart(2, "0")}:${String(absolute % 60).padStart(2, "0")}`;
}

// Numeric shortcuts accept +8, -5, +08, +08:00, +05:30, +05:45, +0530 and
// the same forms prefixed with UTC. A missing sign is read as positive.
export function parseTimezoneOffsetQuery(query: string): number | null {
  const match = /^(?:UTC)?\s*([+-])?\s*(\d{1,2})(?::?(\d{2}))?$/i.exec(query.trim());
  if (!match) return null;
  const hours = Number(match[2]), minutes = match[3] === undefined ? 0 : Number(match[3]);
  if (hours > 18 || minutes > 59) return null;
  return (match[1] === "-" ? -1 : 1) * (hours * 60 + minutes);
}

export function filterTimezoneCatalog(zones: readonly string[], query: string, at: number): string[] {
  const normalized = query.trim().toLocaleLowerCase().replace(/_/g, " ");
  if (!normalized) return [...zones];
  const offset = parseTimezoneOffsetQuery(normalized);
  // A numeric shortcut means an offset lookup, not a substring match:
  // "+8" must not also surface Etc/GMT+8 (which is UTC-08:00).
  if (offset !== null) return zones.filter(zone => zoneOffsetMinutes(zone, at) === offset);
  return zones.filter(zone => zone.toLocaleLowerCase().replace(/_/g, " ").includes(normalized));
}

export function orderTimezoneZones(zones: readonly string[], recent: readonly string[]): string[] {
  const available = new Set(zones), ordered: string[] = [];
  for (const zone of recent) if (available.has(zone) && !ordered.includes(zone)) ordered.push(zone);
  for (const zone of zones) if (!ordered.includes(zone)) ordered.push(zone);
  return ordered;
}

export function readRecentTimezones(storage: StorageLike | undefined): string[] {
  if (!storage) return [];
  try {
    const raw = storage.getItem(TIMEZONE_RECENT_KEY);
    if (!raw || raw.length > MAX_RECENT_BYTES) return [];
    const parsed = JSON.parse(raw) as unknown;
    if (typeof parsed !== "object" || parsed === null || Array.isArray(parsed)) return [];
    const value = parsed as { version?: unknown; recent?: unknown };
    if (value.version !== 1 || !Array.isArray(value.recent)) return [];
    return [...new Set(value.recent.filter(usableZone))].slice(0, MAX_RECENT_TIMEZONES);
  } catch { return []; }
}

// Returns false for unavailable/quota-denied storage so callers never claim
// the preference was remembered when it was not.
export function rememberTimezone(storage: StorageLike | undefined, zone: string): boolean {
  if (!storage || !usableZone(zone)) return false;
  const recent = [zone, ...readRecentTimezones(storage).filter(value => value !== zone)].slice(0, MAX_RECENT_TIMEZONES);
  try { storage.setItem(TIMEZONE_RECENT_KEY, JSON.stringify({ version: 1, recent })); return true; } catch { return false; }
}
