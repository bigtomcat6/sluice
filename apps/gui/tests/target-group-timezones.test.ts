import { afterEach, describe, expect, it, vi } from "vitest";
import {
  TIMEZONE_RECENT_KEY, filterTimezoneCatalog, formatZoneOffset, orderTimezoneZones,
  parseTimezoneOffsetQuery, readRecentTimezones, rememberTimezone, timezoneCatalog, usableZone, zoneOffsetMinutes,
} from "../src/targetgroups/timezones";

const JAN = Date.parse("2026-01-15T00:00:00Z");
const JUL = Date.parse("2026-07-15T00:00:00Z");
const OFFSET_IDENTIFIER = /^[+-]\d{2}(?::?\d{2})?$/;

function acceptOffsetTimezones() {
  const NativeDateTimeFormat = Intl.DateTimeFormat;
  vi.spyOn(Intl, "DateTimeFormat").mockImplementation(function (locale?: string | string[], options?: Intl.DateTimeFormatOptions) {
    const zone = options?.timeZone;
    if (typeof zone === "string" && OFFSET_IDENTIFIER.test(zone)) {
      return { resolvedOptions: () => ({ timeZone: zone }) } as unknown as Intl.DateTimeFormat;
    }
    return new NativeDateTimeFormat(locale, options);
  } as unknown as typeof Intl.DateTimeFormat);
}

function memoryStorage() {
  const values = new Map<string, string>();
  return {
    values,
    getItem(key: string) { return values.get(key) ?? null; },
    setItem(key: string, value: string) { values.set(key, value); },
    removeItem(key: string) { values.delete(key); },
  };
}

afterEach(() => vi.restoreAllMocks());

describe("timezone catalog and current offsets", () => {
  it("uses Intl's full directory when available and always keeps UTC", () => {
    const catalog = timezoneCatalog();
    expect(catalog.full).toBe(true);
    expect(catalog.zones).toContain("UTC");
    expect(catalog.zones.length).toBeGreaterThan(100);
  });

  it("keeps a valid existing zone visible when the platform directory omits it", () => {
    vi.spyOn(Intl, "supportedValuesOf").mockReturnValue(["UTC", "Asia/Shanghai"]);
    const catalog = timezoneCatalog(["Asia/Calcutta"]);
    expect(catalog.full).toBe(true);
    expect(catalog.zones).toContain("Asia/Calcutta");
  });

  it("does not claim a full directory when supportedValuesOf is unavailable and still offers the existing value", () => {
    vi.spyOn(Intl, "supportedValuesOf").mockImplementation(() => { throw new Error("unsupported"); });
    const catalog = timezoneCatalog(["Asia/Shanghai"]);
    expect(catalog.full).toBe(false);
    expect(catalog.zones).toContain("UTC");
    expect(catalog.zones).toContain("Asia/Shanghai");
  });

  it("computes current offsets, including negative, half-hour and 45-minute zones and DST", () => {
    expect(zoneOffsetMinutes("Asia/Shanghai", JAN)).toBe(480);
    expect(zoneOffsetMinutes("America/New_York", JAN)).toBe(-300);
    expect(zoneOffsetMinutes("America/New_York", JUL)).toBe(-240);
    expect(zoneOffsetMinutes("Asia/Kathmandu", JAN)).toBe(345);
    expect(zoneOffsetMinutes("Pacific/Chatham", JAN)).toBe(825);
    expect(zoneOffsetMinutes("Pacific/Chatham", JUL)).toBe(765);
    expect(zoneOffsetMinutes("Not/AZone", JAN)).toBeNull();
    expect(usableZone("Asia/Calcutta")).toBe(true);
    expect(usableZone("Local")).toBe(false);
  });

  it("formats offsets and accepts the documented numeric search shortcuts", () => {
    expect(formatZoneOffset(480)).toBe("UTC+08:00");
    expect(formatZoneOffset(-300)).toBe("UTC-05:00");
    expect(formatZoneOffset(345)).toBe("UTC+05:45");
    expect(formatZoneOffset(0)).toBe("UTC+00:00");
    expect(formatZoneOffset(null)).toBe("偏移未知");
    for (const [query, expected] of [["+8", 480], ["+08", 480], ["+08:00", 480], ["8", 480],
      ["-5", -300], ["+05:30", 330], ["+05:45", 345], ["UTC+8", 480], ["+8:30", 510], ["+0530", 330]] as const) {
      expect(parseTimezoneOffsetQuery(query), query).toBe(expected);
    }
    for (const query of ["", "Shanghai", "+25:00", "+8:70", "++8"]) expect(parseTimezoneOffsetQuery(query)).toBeNull();
  });

  it("matches names and numeric offsets against the offset at the requested instant", () => {
    const zones = timezoneCatalog().zones;
    expect(filterTimezoneCatalog(zones, "shanghai", JAN)).toContain("Asia/Shanghai");
    expect(filterTimezoneCatalog(zones, "new york", JAN)).toContain("America/New_York");
    expect(filterTimezoneCatalog(zones, "+8", JAN)).toContain("Asia/Shanghai");
    expect(filterTimezoneCatalog(zones, "+8", JAN)).not.toContain("Etc/GMT+8");
    expect(filterTimezoneCatalog(zones, "-5", JAN)).toContain("America/New_York");
    expect(filterTimezoneCatalog(zones, "-5", JUL)).not.toContain("America/New_York");
    expect(filterTimezoneCatalog(zones, "-4", JUL)).toContain("America/New_York");
    expect(filterTimezoneCatalog(zones, "+05:45", JAN).some(zone => zoneOffsetMinutes(zone, JAN) === 345)).toBe(true);
    expect(filterTimezoneCatalog(zones, "+05:30", JAN).some(zone => zoneOffsetMinutes(zone, JAN) === 330)).toBe(true);
    expect(filterTimezoneCatalog(zones, "no-such-zone", JAN)).toEqual([]);
  });

  it("rejects bare offsets even when Intl accepts them, while keeping named zones and aliases", () => {
    acceptOffsetTimezones();
    for (const zone of ["+08", "+08:00", "+05:30", "+05:45", "+0530", "-05:00", "+00:00", "-00:00"]) {
      expect(usableZone(zone), zone).toBe(false);
    }
    for (const zone of ["UTC", "GMT", "Asia/Calcutta", "Etc/GMT+8"]) expect(usableZone(zone), zone).toBe(true);
  });

  it("keeps offsets out of catalogs, extras and recent preferences", () => {
    acceptOffsetTimezones();
    vi.spyOn(Intl, "supportedValuesOf").mockReturnValue(["UTC", "Asia/Shanghai", "+08:00"]);
    const catalog = timezoneCatalog(["+05:30", "Etc/GMT-8", "Asia/Calcutta"]);
    expect(catalog.full).toBe(true);
    expect(catalog.zones).toEqual(expect.arrayContaining(["UTC", "Asia/Shanghai", "Asia/Calcutta", "Etc/GMT-8"]));
    for (const zone of ["+08", "+08:00", "+05:30", "+05:45", "+0530", "-05:00"]) expect(catalog.zones, zone).not.toContain(zone);

    const storage = memoryStorage();
    storage.setItem(TIMEZONE_RECENT_KEY, JSON.stringify({ version: 1, recent: ["+05:30", "UTC", "+08:00"] }));
    expect(readRecentTimezones(storage)).toEqual(["UTC"]);
    expect(rememberTimezone(storage, "+05:45")).toBe(false);
    expect(readRecentTimezones(storage)).toEqual(["UTC"]);
  });

  it("puts recent zones first, de-duplicated, without dropping the rest of the directory", () => {
    const zones = ["UTC", "Asia/Shanghai", "America/New_York"];
    expect(orderTimezoneZones(zones, ["America/New_York", "UTC", "America/New_York"])).toEqual(["America/New_York", "UTC", "Asia/Shanghai"]);
    expect(orderTimezoneZones(zones, ["Not/AZone"])).toEqual(zones);
  });
});

describe("recent timezone preferences", () => {
  it("caps at eight, moves a reused zone to the front and rejects corrupt preferences", () => {
    const storage = memoryStorage();
    expect(readRecentTimezones(storage)).toEqual([]);
    const zones = ["UTC", "Asia/Shanghai", "Asia/Tokyo", "America/New_York", "Europe/London", "Europe/Paris", "Australia/Sydney", "Asia/Kathmandu", "Pacific/Chatham"];
    for (const zone of zones) expect(rememberTimezone(storage, zone)).toBe(true);
    expect(readRecentTimezones(storage)).toEqual(zones.slice(1).reverse());
    expect(rememberTimezone(storage, "Asia/Shanghai")).toBe(true);
    expect(readRecentTimezones(storage)[0]).toBe("Asia/Shanghai");
    expect(new Set(readRecentTimezones(storage)).size).toBe(8);

    storage.setItem(TIMEZONE_RECENT_KEY, "{bad");
    expect(readRecentTimezones(storage)).toEqual([]);
    storage.setItem(TIMEZONE_RECENT_KEY, JSON.stringify({ version: 2, recent: ["UTC"] }));
    expect(readRecentTimezones(storage)).toEqual([]);
    storage.setItem(TIMEZONE_RECENT_KEY, JSON.stringify({ version: 1, recent: ["UTC", "UTC", "Not/AZone"] }));
    expect(readRecentTimezones(storage)).toEqual(["UTC"]);
  });

  it("reports a failed preference write instead of pretending the zone was remembered", () => {
    expect(rememberTimezone(undefined, "UTC")).toBe(false);
    const failing = { getItem: () => null, setItem: () => { throw new Error("quota"); } };
    expect(rememberTimezone(failing, "UTC")).toBe(false);
  });
});
