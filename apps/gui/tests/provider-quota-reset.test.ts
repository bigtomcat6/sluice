import { describe, expect, it } from "vitest";
import { quotaMonthlyResetDisplay, quotaResetDisplay, resetTimestamp } from "../src/components/provider-quota-reset";

// Every input and expectation is built in local time, so the suite does not
// depend on the machine's timezone or run date.
const at = (year: number, month: number, day: number, hour: number, minute: number, second = 0) =>
  new Date(year, month - 1, day, hour, minute, second).getTime();
const iso = (year: number, month: number, day: number, hour: number, minute: number, second = 0) =>
  new Date(year, month - 1, day, hour, minute, second).toISOString();
const NOW = at(2026, 12, 2, 13, 50);

describe("window reset time", () => {
  it("names a window that has never run instead of inventing a reset", () => {
    expect(quotaResetDisplay(null, NOW, "重置", false)).toMatchObject({
      text: "未开始", strong: "", rest: "未开始", tone: "muted", expired: false, title: "第一次使用后开始计时",
    });
  });

  it("keeps an unknown reset unknown once the window has usage", () => {
    expect(quotaResetDisplay(null, NOW, "重置", true)).toMatchObject({
      text: "重置时间未知", tone: "muted", expired: false,
    });
    expect(quotaResetDisplay(null, NOW, "重置", true).title).toBeUndefined();
  });

  it("shows the local clock and a compact countdown under 24 hours", () => {
    expect(quotaResetDisplay(iso(2026, 12, 2, 14, 49), NOW, "重置")).toMatchObject({
      text: "14:49 · 59分钟", strong: "14:49", rest: " · 59分钟", tone: "normal", expired: false,
    });
  });

  it("prefixes tomorrow and keeps an exact-hour countdown", () => {
    const now = at(2026, 12, 2, 14, 0);
    expect(quotaResetDisplay(iso(2026, 12, 3, 11, 0), now, "重置")).toMatchObject({
      text: "明天 11:00 · 21小时", strong: "明天 11:00", rest: " · 21小时",
    });
    const sameDay = at(2026, 12, 2, 14, 49);
    expect(quotaResetDisplay(iso(2026, 12, 2, 21, 49), sameDay, "重置").text).toBe("21:49 · 7小时");
  });

  it("spells out the restore verb and a minutes remainder inside 24 hours", () => {
    expect(quotaResetDisplay(iso(2026, 12, 2, 21, 40), NOW, "恢复")).toMatchObject({
      text: "21:40 恢复 · 7小时50分", strong: "21:40", rest: " 恢复 · 7小时50分",
    });
  });

  it("uses less-than-a-minute while the reset is still in the current minute", () => {
    const now = at(2026, 12, 2, 14, 49, 10);
    expect(quotaResetDisplay(iso(2026, 12, 2, 14, 49, 50), now, "重置").text).toBe("14:49 · 不到1分钟");
    expect(quotaResetDisplay(iso(2026, 12, 2, 14, 48, 50), now, "重置")).toMatchObject({
      text: "已重置 · 等待刷新", tone: "muted", expired: true,
    });
    // The reset already passed inside the printed minute, so it is waiting for
    // the poll even though the clock still reads 14:49.
    expect(quotaResetDisplay(iso(2026, 12, 2, 14, 49, 10), at(2026, 12, 2, 14, 49, 50), "重置").text).toBe("已重置 · 等待刷新");
  });

  it("floors days and hours between one and seven days", () => {
    expect(quotaResetDisplay(iso(2026, 12, 7, 11, 0), NOW, "重置").text).toBe("4 天 21 小时后重置");
    expect(quotaResetDisplay(iso(2026, 12, 6, 13, 50), NOW, "重置").text).toBe("4 天后重置");
    expect(quotaResetDisplay(iso(2026, 12, 6, 13, 50), NOW, "恢复").text).toBe("4 天后恢复");
  });

  it("uses actual elapsed time for the one-day and seven-day cutoffs", () => {
    const now = at(2026, 12, 2, 13, 50, 40);
    // 23h59m20s remains, but the truncated minute difference is a full day. The
    // short branch must win; its countdown still uses both truncated endpoints.
    expect(quotaResetDisplay(iso(2026, 12, 3, 13, 50, 0), now, "重置")).toMatchObject({
      text: "明天 13:50 · 24小时", strong: "明天 13:50",
    });
    // 6d23h59m20s remains, but the truncated minute difference is a full week.
    // The day and hour words floor the actual elapsed time.
    expect(quotaResetDisplay(iso(2026, 12, 9, 13, 50, 0), now, "重置").text).toBe("6 天 23 小时后重置");
    // Exactly seven days is the calendar branch, matching the table's 7 天及以上.
    expect(quotaResetDisplay(iso(2026, 12, 9, 13, 50, 0), at(2026, 12, 2, 13, 50, 0), "重置").text).toBe("12/9 重置 · 7 天");
  });

  it("switches to a calendar date from seven days on", () => {
    expect(quotaResetDisplay(iso(2026, 12, 21, 13, 50), NOW, "重置")).toMatchObject({
      text: "12/21 重置 · 19 天", strong: "", rest: "12/21 重置 · 19 天", tone: "normal",
    });
    expect(quotaResetDisplay(iso(2026, 12, 21, 13, 50), NOW, "续费").text).toBe("12/21 续费 · 19 天");
  });

  it("gives the full local timestamp as the hover title and marks a passed reset", () => {
    const reset = iso(2026, 12, 2, 14, 49);
    expect(quotaResetDisplay(reset, NOW, "重置").title).toBe(resetTimestamp(reset));
    expect(quotaResetDisplay(iso(2026, 12, 1, 9, 0), NOW, "重置")).toMatchObject({
      text: "已重置 · 等待刷新", tone: "muted", expired: true, title: resetTimestamp(iso(2026, 12, 1, 9, 0)),
    });
  });

  it("uses subscription wording and the warning tone for a cancelled renewal", () => {
    const reset = iso(2026, 12, 19, 10, 58);
    expect(quotaResetDisplay(reset, NOW, "续费")).toMatchObject({ text: "12/19 续费 · 16 天", tone: "normal" });
    expect(quotaResetDisplay(reset, NOW, "到期")).toMatchObject({ text: "12/19 到期 · 16 天", tone: "warning" });
    expect(quotaResetDisplay(reset, NOW, "本期结束")).toMatchObject({ text: "12/19 本期结束 · 16 天", tone: "normal" });
    expect(quotaResetDisplay(iso(2026, 12, 1, 9, 0), NOW, "本期结束")).toMatchObject({
      text: "本期已结束 · 等待刷新", tone: "muted", expired: true,
    });
  });
});

describe("CommandCode monthly reset", () => {
  const reset = iso(2026, 12, 19, 10, 58);

  it("follows the subscription instead of repeating its date", () => {
    expect(quotaMonthlyResetDisplay(reset, undefined, NOW)).toMatchObject({
      text: "随订阅重置", tone: "normal", expired: false, title: resetTimestamp(reset),
    });
    expect(quotaMonthlyResetDisplay(reset, true, NOW)).toMatchObject({ text: "随订阅重置", tone: "normal" });
  });

  it("switches to expiry wording with the warning tone for a cancelled subscription", () => {
    expect(quotaMonthlyResetDisplay(reset, false, NOW)).toMatchObject({
      text: "随订阅到期", tone: "warning",
    });
  });

  it("shows the ordinary passed-reset wording and keeps an unknown end unknown", () => {
    expect(quotaMonthlyResetDisplay(iso(2026, 12, 1, 9, 0), false, NOW)).toMatchObject({
      text: "已重置 · 等待刷新", tone: "muted", expired: true,
    });
    expect(quotaMonthlyResetDisplay(null, false, NOW)).toMatchObject({
      text: "重置时间未知", tone: "muted", expired: false,
    });
  });
});

describe("reset timestamp", () => {
  it("spells a local zero-padded 24-hour timestamp", () => {
    expect(resetTimestamp(iso(2026, 12, 2, 9, 5, 0))).toMatch(/09:05:00$/);
    expect(resetTimestamp(null)).toBe("");
    expect(resetTimestamp("not a date")).toBe("");
  });
});
