// @vitest-environment node
import { describe, expect, it } from "vitest";
import {
  usageConcurrencyDayStart,
  usageConcurrencyDayStartWire,
  usageConcurrencyDuration,
  usageConcurrencyNextDayStart,
  usageConcurrencyTok,
} from "../src/components/usage/usage-concurrency-format";

const SANTIAGO = "America/Santiago";

describe("usage concurrency formatting", () => {
  it("finds local midnight in the displayed timezone and writes canonical UTC milliseconds", () => {
    const start = usageConcurrencyDayStart(Date.parse("2026-11-25T15:30:00.000Z"), "Asia/Shanghai");
    expect(new Date(start).toISOString()).toBe("2026-11-24T16:00:00.000Z");
    expect(usageConcurrencyDayStartWire(start)).toMatch(/^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}\.\d{3}Z$/);
    expect(usageConcurrencyDayStartWire(start)).toBe("2026-11-24T16:00:00.000Z");
  });

  it("handles a non-UTC local day and a date on the other side of the UTC day", () => {
    const start = usageConcurrencyDayStart(Date.parse("2026-11-25T02:00:00.000Z"), "America/New_York");
    expect(new Date(start).toISOString()).toBe("2026-11-24T05:00:00.000Z");
  });

  it("starts a skipped civil midnight at the first valid instant of that local day", () => {
    const now = Date.parse("2026-09-06T04:10:00.000Z");
    const start = usageConcurrencyDayStart(now, SANTIAGO);
    expect(new Date(start).toISOString()).toBe("2026-09-06T04:00:00.000Z");
    expect(usageConcurrencyDayStartWire(start)).toBe("2026-09-06T04:00:00.000Z");
    expect(new Date(usageConcurrencyNextDayStart(start, SANTIAGO)).toISOString()).toBe("2026-09-07T03:00:00.000Z");
  });

  it("shares the day boundary on normal days and both Sydney transitions", () => {
    const normal = Date.parse("2026-11-24T16:00:00.000Z");
    expect(new Date(usageConcurrencyNextDayStart(normal, "Asia/Shanghai")).toISOString()).toBe("2026-11-25T16:00:00.000Z");

    const spring = Date.parse("2026-10-03T14:00:00.000Z");
    const springEnd = usageConcurrencyNextDayStart(spring, "Australia/Sydney");
    expect(new Date(springEnd).toISOString()).toBe("2026-10-04T13:00:00.000Z");
    expect(springEnd - spring).toBe(23 * 60 * 60 * 1000);

    const fall = Date.parse("2026-04-04T13:00:00.000Z");
    const fallEnd = usageConcurrencyNextDayStart(fall, "Australia/Sydney");
    expect(new Date(fallEnd).toISOString()).toBe("2026-04-05T14:00:00.000Z");
    expect(fallEnd - fall).toBe(25 * 60 * 60 * 1000);
  });

  it("formats durations, nulls and speeds without turning null into zero", () => {
    expect(usageConcurrencyDuration(174 * 60_000)).toBe("2.9 小时");
    expect(usageConcurrencyDuration(10 * 60_000)).toBe("10 分钟");
    expect(usageConcurrencyDuration(0)).toBe("0 分钟");
    expect(usageConcurrencyTok(null)).toBe("—");
    expect(usageConcurrencyTok(0)).toBe("0");
    expect(usageConcurrencyTok(904.6)).toBe("905");
  });
});
