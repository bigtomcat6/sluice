import { expect, it } from "vitest";
import { resolvePreviewTime } from "../../src/targetgroups/preview-time";

it("returns both UTC instants for a repeated Sydney local time, sorted and round-trip verified", () => {
  expect(resolvePreviewTime("2026-04-05", "02:15", "Australia/Sydney")).toEqual({
    kind: "valid",
    instants: ["2026-04-04T15:15:00Z", "2026-04-04T16:15:00Z"],
  });
});

it("reports a nonexistent Sydney local time as a gap instead of shifting it", () => {
  expect(resolvePreviewTime("2026-10-04", "02:15", "Australia/Sydney")).toEqual({ kind: "gap" });
});

it("returns one verified instant for an ordinary Shanghai wall time and UTC", () => {
  expect(resolvePreviewTime("2026-10-04", "02:15", "Asia/Shanghai")).toEqual({
    kind: "valid", instants: ["2026-10-03T18:15:00Z"],
  });
  expect(resolvePreviewTime("2026-10-04", "02:15", "UTC")).toEqual({
    kind: "valid", instants: ["2026-10-04T02:15:00Z"],
  });
});

it("treats incomplete, impossible and invalid-zone input as invalid without changing the time", () => {
  for (const [date, time, zone] of [
    ["2026-10-04", "", "UTC"], ["", "02:15", "UTC"], ["2026-02-30", "02:15", "UTC"],
    ["2026-10-04", "24:00", "UTC"], ["2026-10-04", "2:15", "UTC"], ["2026-10-04", "02:60", "UTC"],
    ["2026-10-04", "02:15", ""], ["2026-10-04", "02:15", "Local"], ["2026-10-04", "02:15", "Not/AZone"],
  ] as const) expect(resolvePreviewTime(date, time, zone)).toEqual({ kind: "invalid" });
});
