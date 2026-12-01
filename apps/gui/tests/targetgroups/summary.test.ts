import { expect, it } from "vitest";
import { summarizeCondition } from "../../src/targetgroups/summary";

it("summarizes the RF5 weekday/time tree with faithful AND/OR parentheses", () => {
  expect(summarizeCondition({ all: [
    { weekday: [1, 2, 3, 4, 5] },
    { any: [{ time: { start: "09:00", end: "12:00" } }, { time: { start: "14:00", end: "18:00" } }] },
  ]})).toBe("周一至周五 且（09:00–12:00 或 14:00–18:00）");
  expect(summarizeCondition({ date: { op: "not_in", values: [] } })).toBe("不在排除日期中（尚未填写）");
});

it("preserves every authored nesting level instead of flattening operators", () => {
  expect(summarizeCondition({ any: [
    { all: [{ weekday: [6, 7] }, { time: { start: "10:00", end: "11:30" } }] },
    { date: { op: "in", values: ["2026-10-01", "2026-10-02"] } },
  ]})).toBe("（周六至周日 且 10:00–11:30） 或 在指定日期中（2026-10-01、2026-10-02）");
  expect(summarizeCondition({ all: [
    { all: [{ weekday: [1] }, { weekday: [2] }] },
    { any: [{ any: [{ time: { start: "23:00", end: "02:00" } }] }] },
  ]})).toBe("（周一 且 周二） 且（23:00–24:00 或 00:00–02:00，均为当前本地日期）");
});

it("does not turn a Monday cross-midnight condition into Tuesday morning", () => {
  const text = summarizeCondition({ all: [
    { weekday: [1] },
    { time: { start: "23:00", end: "02:00" } },
  ] });
  expect(text).toBe("周一 且（23:00–24:00 或 00:00–02:00，均为当前本地日期）");
  expect(text).not.toContain("次日");
  expect(text).not.toContain("周二");
});

it("formats date exceptions and weekday sets completely without evaluating truth", () => {
  expect(summarizeCondition({ weekday: [1, 3, 5, 7] })).toBe("周一、周三、周五、周日");
  expect(summarizeCondition({ weekday: [1, 2, 3] })).toBe("周一至周三");
  expect(summarizeCondition({ date: { op: "not_in", values: ["2026-10-01"] } })).toBe("不在排除日期中（2026-10-01）");
  expect(summarizeCondition({ date: { op: "in", values: [] } })).toBe("在指定日期中（尚未填写，不会命中）");
  expect(summarizeCondition({ time: { start: "00:00", end: "24:00" } })).toBe("00:00–24:00");
});

