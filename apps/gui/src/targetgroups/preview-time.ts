export type PreviewTimeResolution =
  | { kind: "valid"; instants: string[] }
  | { kind: "gap" }
  | { kind: "invalid" };

const DATE = /^(\d{4})-(\d{2})-(\d{2})$/;
const TIME = /^([01]\d|2[0-3]):([0-5]\d)$/;

function validDate(year: number, month: number, day: number): boolean {
  const leap = year % 4 === 0 && (year % 100 !== 0 || year % 400 === 0);
  const days = month === 2 ? (leap ? 29 : 28) : [4, 6, 9, 11].includes(month) ? 30 : 31;
  return month >= 1 && month <= 12 && day >= 1 && day <= days;
}

function localParts(zone: string, instant: number) {
  const parts = new Intl.DateTimeFormat("en-GB", {
    timeZone: zone, year: "numeric", month: "2-digit", day: "2-digit",
    hour: "2-digit", minute: "2-digit", second: "2-digit", hourCycle: "h23",
  }).formatToParts(instant);
  const part = (type: Intl.DateTimeFormatPartTypes) => Number(parts.find(value => value.type === type)?.value);
  return { year: part("year"), month: part("month"), day: part("day"), hour: part("hour"), minute: part("minute"), second: part("second") };
}

function offsetMinutes(zone: string, instant: number): number {
  const local = localParts(zone, instant);
  const wall = Date.UTC(local.year, local.month - 1, local.day, local.hour, local.minute, local.second);
  return Math.round((wall - instant) / 60000);
}

function instantText(instant: number): string {
  return new Date(instant).toISOString().replace(/\.\d{3}Z$/, "Z");
}

// resolvePreviewTime converts one local wall clock into verified UTC instants.
// Ambiguous times return every matching offset; nonexistent times return gap.
// It deliberately re-formats every candidate so Date never silently repairs a
// DST gap or picks one side of a fold.
export function resolvePreviewTime(localDate: string, localTime: string, zone: string): PreviewTimeResolution {
  if (!zone || zone === "Local") return { kind: "invalid" };
  const date = DATE.exec(localDate), time = TIME.exec(localTime);
  if (!date || !time) return { kind: "invalid" };
  const year = Number(date[1]), month = Number(date[2]), day = Number(date[3]);
  if (!validDate(year, month, day)) return { kind: "invalid" };
  try { new Intl.DateTimeFormat("en-US", { timeZone: zone }); } catch { return { kind: "invalid" }; }
  const hour = Number(time[1]), minute = Number(time[2]);
  const wall = Date.UTC(year, month - 1, day, hour, minute, 0);
  const offsets = new Set<number>();
  // Sample around the requested wall time so both sides of a fold/gap are
  // represented even when the local clock itself does not exist.
  for (let delta = -3 * 86400000; delta <= 3 * 86400000; delta += 6 * 3600000) {
    offsets.add(offsetMinutes(zone, wall + delta));
  }
  const matches = [...offsets]
    .map(offset => wall - offset * 60000)
    .filter(instant => {
      const local = localParts(zone, instant);
      return local.year === year && local.month === month && local.day === day && local.hour === hour && local.minute === minute && local.second === 0;
    })
    .sort((a, b) => a - b);
  return matches.length
    ? { kind: "valid", instants: [...new Set(matches.map(instantText))] }
    : { kind: "gap" };
}
