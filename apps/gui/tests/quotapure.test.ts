import { describe, expect, it } from "vitest";
import type { QuotaReport, QuotaWindow } from "../src/control/quota-client";
import { currencyAmount, mistralQuotaState, paygLabel, ptsAmount, quotaDisplay, quotaRank, quotaRemaining, quotaWindowLabel, tightestQuota, usdAmount } from "../src/quotapure";

const win = (over: Partial<QuotaWindow> = {}): QuotaWindow => ({ id: "rolling", unit: "percent", used: null, limit: null, remaining: null, used_percent: null, limited: null, resets_at: null, ...over });
const report = (over: Partial<QuotaReport> = {}): QuotaReport => ({ provider: "a", vendor: "opencode-go", config_revision: "a".repeat(64), status: "ready", checked_at: "2026-10-31T00:00:00Z", updated_at: "2026-10-31T00:00:00Z", plan: null, windows: [], balances: [], exhaustion: null, ...over });
const tight = (r: QuotaReport) => { const t = tightestQuota(r); return t?.kind === "window" ? [t.window.id, t.left] : t; };

describe("tightest quota", () => {
  it("takes the lowest remaining window", () => {
    expect(tight(report({ windows: [win({ used_percent: 20 }), win({ id: "weekly", used_percent: 62 }), win({ id: "monthly", used_percent: 10 })] }))).toEqual(["weekly", 38]);
  });
  it("breaks ties by earliest reset, unknown reset last, then id", () => {
    expect(tight(report({ windows: [win({ used_percent: 50 }), win({ id: "weekly", used_percent: 50, resets_at: "2026-11-02T00:00:00Z" }), win({ id: "monthly", used_percent: 50, resets_at: "2026-11-01T00:00:00Z" })] }))).toEqual(["monthly", 50]);
    expect(tight(report({ windows: [win({ id: "weekly", used_percent: 50 }), win({ id: "monthly", used_percent: 50 })] }))).toEqual(["monthly", 50]);
  });
  it("treats limited as nothing left even with a healthy percentage", () => {
    expect(tight(report({ windows: [win({ used_percent: 5 }), win({ id: "weekly", used_percent: 1, limited: true })] }))).toEqual(["weekly", 0]);
  });
  it("skips unknown windows and looks past the three shown in the summary", () => {
    const windows = [win({ id: "policy-0000000000000001" }), win({ id: "policy-0000000000000002", used_percent: 1 }), win({ id: "policy-0000000000000003", used_percent: 2 }), win({ id: "policy-0000000000000004", used_percent: 3 }), win({ id: "policy-0000000000000005", used_percent: 97 })];
    expect(tight(report({ windows }))).toEqual(["policy-0000000000000005", 3]);
  });
  it("falls back to the first known balance, and to nothing when all is unknown", () => {
    const t = tightestQuota(report({ windows: [win()], balances: [{ id: "free", unit: "credits", remaining: null }, { id: "wallet", unit: "USD", remaining: null, exact_decimal: "12.3" }] }));
    expect(t).toMatchObject({ kind: "balance", balance: { id: "wallet" } });
    expect(tightestQuota(report({ windows: [win()], balances: [{ id: "free", unit: "credits", remaining: null }] }))).toBeNull();
    expect(tightestQuota(null)).toBeNull();
  });
});

describe("quota display", () => {
  it("names the four states and marks only low remainders", () => {
    expect(quotaDisplay(report({ windows: [win({ used_percent: 62 })] }))).toMatchObject({ text: "38%", tone: "normal", fill: 38, stale: false });
    expect(quotaDisplay(report({ windows: [win({ used_percent: 90 })] }))).toMatchObject({ text: "10%", tone: "warning", fill: 10 });
    expect(quotaDisplay(report({ windows: [win({ used_percent: 93 })] }))).toMatchObject({ text: "7%", tone: "warning" });
    expect(quotaDisplay(report({ windows: [win({ used_percent: 100 })] }))).toMatchObject({ text: "已用完", tone: "danger", fill: 0 });
    expect(quotaDisplay(report({ windows: [win({ limited: true })] }))).toMatchObject({ text: "已用完", tone: "danger" });
    expect(quotaDisplay(report({ balances: [{ id: "wallet", unit: "USD", remaining: null, exact_decimal: "12.3" }] }))).toMatchObject({ text: "余 12.3", fill: null, tone: "normal" });
    expect(quotaDisplay(report())).toBeNull();
  });
  it("names the quota period only when it is known", () => {
    expect(quotaDisplay(report({ windows: [win({ id: "weekly", used_percent: 20 })] }))).toMatchObject({ text: "周80%" });
    expect(quotaDisplay(report({ windows: [win({ id: "monthly", used_percent: 20 })] }))).toMatchObject({ text: "月80%" });
    expect(quotaDisplay(report({ windows: [win({ id: "rolling", used_percent: 20 })] }))).toMatchObject({ text: "80%" });
    expect(quotaDisplay(report({ windows: [win({ id: "weekly-0123456789abcdef", duration_seconds: 604800, used_percent: 20 })] }))).toMatchObject({ text: "周80%" });
    expect(quotaDisplay(report({ windows: [win({ id: "policy-0000000000000001", duration_seconds: 172800, used_percent: 20 })] }))).toMatchObject({ text: "剩 80%" });
  });
  it("itemizes every window and balance, marks the tightest, and notes partial and stale data", () => {
    const shown = quotaDisplay(report({ status: "stale", windows: [win({ used_percent: 62, resets_at: "2026-11-01T00:00:00Z" }), win({ id: "weekly" })], balances: [{ id: "wallet", unit: "USD", remaining: null, exact_decimal: "12.3" }] }))!;
    expect(shown.stale).toBe(true);
    const lines = shown.title.split("\n");
    expect(lines[1]).toContain("5 小时：剩余 38%"); expect(lines[1]).toContain("重置"); expect(lines[1]).toContain("最接近用完");
    expect(lines[2]).toBe("每周：剩余未知"); expect(lines[3]).toBe("钱包：12.3 USD"); expect(lines.at(-1)).toBe("数据已过时");
    expect(quotaDisplay(report({ status: "partial", windows: [win({ used_percent: 1 })] }))!.title).toContain("部分额度暂不可用");
  });
});

describe("Zro account quota display", () => {
  const free = win({ id: "free", used: 100, limit: 100, remaining: 0, used_percent: 100, limited: true });
  const plan = win({ id: "plan", unit: "units", used: 7.5, limit: 10, remaining: 2.5, used_percent: null, limited: false });
  const zro = (over: Partial<QuotaReport> = {}) => report({ vendor: "zro", plan: { id: "plan_2026", resets_at: null }, windows: [free, plan], balances: [{ id: "purchased", unit: "units", remaining: 5 }], ...over });
  it("names the bucket and never turns one empty bucket into an account-exhausted badge", () => {
    const shown = quotaDisplay(zro())!;
    expect(shown).toMatchObject({ text: "免费 0%", tone: "warning", fill: 0, stale: false });
    const lines = shown.title.split("\n");
    expect(lines[0]).toBe("额度");
    expect(lines[1]).toBe("免费额度：剩余 0%（已达上限）（最接近用完）");
    expect(lines[2]).toContain("套餐额度：已用 7.5 USD / 上限 10 USD · 剩余 2.5 USD");
    expect(lines[3]).toBe("用量包：5 USD");
  });
  it("shows the paid plan as a percentage when the free bucket has no known remainder", () => {
    const shown = quotaDisplay(zro({ windows: [win({ id: "free" }), plan], balances: [] }))!;
    expect(shown).toMatchObject({ text: "25%", tone: "normal", fill: 25 });
  });
  it("shows a free-only remainder as a plain percentage", () => {
    const shown = quotaDisplay(zro({ windows: [win({ id: "free", used_percent: 40 })], balances: [] }))!;
    expect(shown).toMatchObject({ text: "60%", tone: "normal", fill: 60 });
    expect(shown.title).toContain("免费额度：剩余 60%");
  });
  it("keeps the free percentage plain when only a cash pack also exists", () => {
    const shown = quotaDisplay(zro({ windows: [win({ id: "free", used_percent: 40 })], balances: [{ id: "purchased", unit: "units", remaining: 12.5 }] }))!;
    expect(shown).toMatchObject({ text: "60%", fill: 60 });
    expect(shown.title).toContain("用量包：12.5 USD");
  });
  it("labels only the free percentage when another usable percentage exists", () => {
    const other = win({ id: "plan", unit: "units", used: 2, limit: 10, remaining: 8, used_percent: null, limited: false });
    const shown = quotaDisplay(zro({ windows: [win({ id: "free", used_percent: 40 }), other], balances: [] }))!;
    expect(shown).toMatchObject({ text: "免费 60%", tone: "normal", fill: 60 });
  });
  it("shows the tighter paid plan as a plain percentage even when free also has one", () => {
    const tighter = win({ id: "plan", unit: "units", used: 9, limit: 10, remaining: 1, used_percent: null, limited: false });
    const shown = quotaDisplay(zro({ windows: [win({ id: "free", used_percent: 40 }), tighter], balances: [] }))!;
    expect(shown).toMatchObject({ text: "10%", tone: "warning", fill: 10 });
  });
  it("shows a plan-only remainder as a plain percentage", () => {
    const shown = quotaDisplay(report({ vendor: "zro", windows: [plan], balances: [] }))!;
    expect(shown).toMatchObject({ text: "25%", tone: "normal", fill: 25 });
  });
  it("keeps a free bucket without a denominator honest even beside a pack", () => {
    const shown = quotaDisplay(zro({ windows: [win({ id: "free", limited: true })], balances: [{ id: "purchased", unit: "units", remaining: 5 }] }))!;
    expect(shown).toMatchObject({ text: "免费已达上限", tone: "normal", fill: null });
  });
  it("keeps the quota title descriptive while only the compact text changes", () => {
    const other = win({ id: "plan", unit: "units", used: 2, limit: 10, remaining: 8, used_percent: null, limited: false });
    const shown = quotaDisplay(zro({ windows: [win({ id: "free", used_percent: 40 }), other], balances: [{ id: "purchased", unit: "units", remaining: 5 }] }))!;
    expect(shown.text).toBe("免费 60%");
    expect(shown.title.split("\n")).toEqual([
      "额度",
      "免费额度：剩余 60%（最接近用完）",
      "套餐额度：已用 2 USD / 上限 10 USD · 剩余 8 USD",
      "用量包：5 USD",
    ]);
  });
  it("keeps a tiny positive amount distinct from a true zero and from unknown", () => {
    expect(usdAmount(0)).toBe("0 USD");
    expect(usdAmount(0.00004)).toBe("<0.0001 USD");
    expect(usdAmount(0.0001)).toBe("0.0001 USD");
    expect(usdAmount(null)).toBe("未知");
    const tiny = quotaDisplay(report({ vendor: "zro", windows: [], balances: [{ id: "purchased", unit: "units", remaining: 0.00004 }] }))!;
    expect(tiny).toMatchObject({ text: "用量包 <0.0001 USD", fill: null, tone: "normal" });
    expect(tiny.title).toBe("额度\n用量包：<0.0001 USD");
  });
  it("names the bucket, never the account, when only a limited bucket is known", () => {
    const shown = quotaDisplay(zro({ windows: [win({ id: "free", limited: true })], balances: [] }))!;
    expect(shown.text).toBe("免费已达上限");
    expect(shown.text).not.toContain("已用完");
    expect(shown.fill).toBeNull();
    expect(quotaDisplay(report({ windows: [win({ limited: true })] }))!.text).toBe("已用完");
  });
  it("keeps a pack-only account visible and a reset-only free bucket unknown", () => {
    const pack = quotaDisplay(report({ vendor: "zro", windows: [], balances: [{ id: "purchased", unit: "units", remaining: 12.5 }] }))!;
    expect(pack).toMatchObject({ text: "用量包 12.5 USD", fill: null, tone: "normal" });
    expect(pack.title).toBe("额度\n用量包：12.5 USD");
    const resetOnly = report({ vendor: "zro", plan: null, windows: [win({ id: "free", resets_at: "2026-11-20T00:00:00Z" })], balances: [] });
    expect(quotaDisplay(resetOnly)).toBeNull();
    expect(quotaWindowLabel(resetOnly.windows[0])).toBe("免费");
  });
});

describe("AMD Radeon daily pts display", () => {
  const daily = (over: Partial<QuotaWindow> = {}) => win({ id: "daily", unit: "pts", used: 1.25, limit: 5, remaining: 3.75, used_percent: 25, limited: false, resets_at: "2026-11-21T00:00:00Z", ...over });
  const amd = (over: Partial<QuotaReport> = {}) => report({ vendor: "amd-radeon-cloud", windows: [daily()], ...over });
  it("names the daily remaining in pts and keeps the reset in the badge title", () => {
    const shown = quotaDisplay(amd())!;
    expect(shown).toMatchObject({ text: "剩 3.75 pts", tone: "normal", fill: 75, stale: false });
    const lines = shown.title.split("\n");
    expect(lines[0]).toBe("额度");
    expect(lines[1]).toContain("每日额度：剩余 3.75 pts");
    expect(lines[1]).toContain("重置");
    expect(shown.title).not.toContain("本地上限");
  });
  it("marks a manual cap as local on the badge while keeping the share and a full tooltip", () => {
    const shown = quotaDisplay(amd({ windows: [daily({ used: 0.625, limit: 5, remaining: 4.375, used_percent: 12.5, limit_source: "local" })] }))!;
    expect(shown).toMatchObject({ text: "本地 87.5%", tone: "normal", fill: 87.5, stale: false });
    expect(shown.title).toContain("每日额度（本地上限）：剩余 4.375 pts");
    expect(shown.title).toContain("本地上限仅用于本机显示");
    expect(shown.title).toContain("不改变路由、请求上限或 AMD 返回的用量");
  });
  it("keeps a red zero on a local cap explicitly local instead of implying vendor enforcement", () => {
    const shown = quotaDisplay(amd({ windows: [daily({ used: 5, limit: 5, remaining: 0, used_percent: 100, limited: false, limit_source: "local" })] }))!;
    expect(shown).toMatchObject({ text: "本地 0%", tone: "danger", fill: 0 });
    expect(shown.title).toContain("每日额度（本地上限）：剩余 0 pts");
    expect(shown.title).not.toContain("已用完");
  });
  it("shows only the reported spend for a zero cap, without remaining, percentage or limited claims", () => {
    const shown = quotaDisplay(amd({ windows: [daily({ used: 0.5, limit: 0, remaining: 0, used_percent: 100, limited: true, resets_at: null })] }))!;
    expect(shown).toMatchObject({ text: "已用 0.5 pts", tone: "normal", fill: null });
    expect(shown.title).toBe("额度\n每日额度：已用 0.5 pts");
    expect(shown.title).not.toContain("已用完");
    expect(shown.title).not.toContain("上限");
  });
  it("marks stale daily points and omits an unknown reset", () => {
    const shown = quotaDisplay(amd({ status: "stale", windows: [daily({ resets_at: null })] }))!;
    expect(shown).toMatchObject({ text: "剩 3.75 pts", stale: true });
    expect(shown.title).toContain("数据已过时");
    expect(shown.title).not.toContain("重置");
  });
  it("formats pts explicitly, keeps a true zero and marks a tiny nonzero value", () => {
    expect(ptsAmount(0)).toBe("0 pts");
    expect(ptsAmount(1.25)).toBe("1.25 pts");
    expect(ptsAmount(0.00004)).toBe("<0.0001 pts");
    expect(ptsAmount(0.0001)).toBe("0.0001 pts");
    expect(ptsAmount(null)).toBe("未知");
    expect(ptsAmount(undefined)).toBe("未知");
  });
  it("labels the daily window without changing the known legacy labels", () => {
    expect(quotaWindowLabel(win({ id: "daily", unit: "pts" }))).toBe("每日");
    expect(quotaWindowLabel(win({ id: "weekly" }))).toBe("每周");
  });
});

describe("Mistral Vibe and Studio budget display", () => {
  const month = (over: Partial<QuotaWindow> = {}) => win({ id: "monthly-vibe", unit: "currency", used: 20, limit: 100, remaining: 80, used_percent: 20, limited: false, resets_at: "2099-12-01T00:00:00Z", currency: "EUR", payg_enabled: false, ...over });
  const mistral = (over: Partial<QuotaReport> = {}) => report({ vendor: "mistral", plan: { id: "Pro", resets_at: null }, windows: [month()], ...over });
  it("labels Vibe and Studio, keeps native amounts, percent and reset, and never assumes USD", () => {
    const vibe = quotaDisplay(mistral())!;
    expect(vibe).toMatchObject({ text: "Vibe 80%", tone: "normal", fill: 80, stale: false });
    const lines = vibe.title.split("\n");
    expect(lines[0]).toBe("额度");
    expect(lines[1]).toContain("Vibe 月度额度");
    expect(lines[1]).toContain("剩余 80%");
    expect(lines[1]).toContain("已用 20 EUR / 上限 100 EUR · 剩余 80 EUR");
    expect(lines[1]).toContain("重置");
    expect(lines[2]).toBe("按量付费：未启用（额度用尽后停止）");
    expect(lines.join("\n")).not.toContain("USD");
    const studio = quotaDisplay(mistral({ windows: [month({ id: "monthly-studio", used: 7.5, limit: 50, remaining: 42.5, used_percent: 15, currency: "JPY" })] }))!;
    expect(studio).toMatchObject({ text: "API 85%", fill: 85 });
    expect(studio.title).toContain("API 月度额度");
    expect(studio.title).toContain("42.5 JPY");
  });
  it("distinguishes no data from a true zero and leaves an unknown currency unitless", () => {
    const zero = quotaDisplay(mistral({ windows: [month({ used: 0, remaining: 100, used_percent: 0 })] }))!;
    expect(zero).toMatchObject({ text: "Vibe 100%", fill: 100 });
    expect(zero.title).toContain("剩余 100 EUR");
    const unknown = quotaDisplay(mistral({ windows: [month({ used: null, limit: null, remaining: null, used_percent: null, limited: null, resets_at: null, currency: undefined, payg_enabled: undefined })] }))!;
    expect(unknown).toMatchObject({ text: "Vibe 额度未知", fill: null, tone: "normal" });
    expect(unknown.title).toContain("币种未标明");
    expect(unknown.title).toContain("按量付费：未知");
    expect(unknown.title).not.toContain("USD");
    // A reset-only window has no amount to show and is not displayed as zero.
    expect(quotaDisplay(mistral({ windows: [month({ used: null, limit: null, remaining: null, used_percent: null, limited: null, resets_at: "2026-12-01T00:00:00Z", currency: undefined, payg_enabled: undefined })] }))).not.toBeNull();
  });
  it("only claims a hard stop when PAYG is explicitly false", () => {
    expect(quotaDisplay(mistral({ windows: [month({ used: 100, remaining: 0, used_percent: 100, limited: true, payg_enabled: true })] }))).toMatchObject({ text: "Vibe 0%（按量付费继续）", tone: "warning", fill: 0 });
    expect(quotaDisplay(mistral({ exhaustion: { windows: ["monthly-vibe"], resets_at: null }, windows: [month({ used: 100, remaining: 0, used_percent: 100, limited: true, payg_enabled: false })] }))).toMatchObject({ text: "Vibe 已用完", tone: "danger", fill: 0 });
    expect(quotaDisplay(mistral({ windows: [month({ used: 100, remaining: 0, used_percent: 100, limited: true, payg_enabled: undefined })] }))).toMatchObject({ text: "Vibe 0%", tone: "warning", fill: 0 });
    expect(quotaDisplay(mistral({ windows: [month({ used: 100, remaining: 0, used_percent: 100, limited: true, payg_enabled: undefined })] }))!.text).not.toContain("已用完");
    expect(paygLabel(month())).toBe("未启用（额度用尽后停止）");
    expect(paygLabel(month({ payg_enabled: true }))).toBe("已启用（超出预算后继续按量计费）");
    expect(paygLabel(month({ payg_enabled: undefined }))).toBe("未知（服务端未标明额度用尽后是否继续计费）");
  });
  it("shows only the native spend for an unknown allowance without inventing a percentage", () => {
    const shown = quotaDisplay(mistral({ windows: [month({ used: 12.5, limit: null, remaining: null, used_percent: null, limited: null, currency: undefined })] }))!;
    expect(shown).toMatchObject({ text: "Vibe 已用 12.5", fill: null, tone: "normal" });
    expect(shown.title).toContain("已用 12.5");
    expect(shown.title).not.toContain("上限");
    expect(shown.title).not.toContain("USD");
  });
  it("keeps a tiny nonzero remainder out of the rounded hard stop and PAYG continuation", () => {
    const shown = quotaDisplay(mistral({ windows: [month({ used: 99.999, remaining: 0.001, used_percent: 99.999 })] }))!;
    expect(shown).toMatchObject({ text: "Vibe <0.01%", tone: "warning", fill: 0 });
    expect(shown.text).not.toContain("已用完");
    expect(shown.title).toContain("0.001 EUR");
    expect(shown.title).not.toContain("已达套餐额度");
    expect(quotaDisplay(mistral({ windows: [month({ used: 99.999, remaining: 0.001, used_percent: 99.999, payg_enabled: true })] }))!.text).not.toContain("按量付费继续");
  });
  it("drops a stale hard stop after its reset and keeps a known reset when usage is unknown", () => {
    const stale = quotaDisplay(mistral({
      status: "stale",
      windows: [month({ used: 100, remaining: 0, used_percent: 100, limited: true, resets_at: "2020-01-01T00:00:00Z", payg_enabled: false })],
      exhaustion: { windows: ["monthly-vibe"], resets_at: "2020-01-01T00:00:00Z" },
    }))!;
    expect(stale).toMatchObject({ text: "Vibe 0%", tone: "warning", fill: 0, stale: true });
    expect(stale.text).not.toContain("已用完");
    expect(stale.title).toContain("数据已过时");
    expect(stale.title).not.toContain("已达套餐额度");
    const unknown = quotaDisplay(mistral({
      windows: [month({ used: null, limit: null, remaining: null, used_percent: null, limited: null, currency: undefined, payg_enabled: undefined })],
    }))!;
    expect(unknown.text).toBe("Vibe 额度未知");
    expect(unknown.title).toContain("剩余未知");
    expect(unknown.title).toContain("重置");
  });
  it("marks stale and partial data and handles an empty month", () => {
    expect(quotaDisplay(mistral({ status: "stale" }))).toMatchObject({ stale: true });
    expect(quotaDisplay(mistral({ status: "stale" }))!.title).toContain("数据已过时");
    expect(quotaDisplay(mistral({ status: "partial" }))!.title).toContain("部分额度暂不可用");
    expect(quotaDisplay(mistral({ windows: [] }))).toBeNull();
  });
  it("labels a currency amount without guessing a unit and marks tiny positives", () => {
    expect(currencyAmount(0, "EUR")).toBe("0 EUR");
    expect(currencyAmount(0.00004, "EUR")).toBe("<0.0001 EUR");
    expect(currencyAmount(0.0001, "EUR")).toBe("0.0001 EUR");
    expect(currencyAmount(null, "EUR")).toBe("未知");
    expect(currencyAmount(12.5)).toBe("12.5");
    expect(currencyAmount(0.00004)).toBe("<0.0001");
  });
  it("keeps the Vibe and Studio labels in the compact window label", () => {
    expect(quotaWindowLabel(win({ id: "monthly-vibe" }))).toBe("Vibe 月");
    expect(quotaWindowLabel(win({ id: "monthly-studio" }))).toBe("API 月");
    expect(quotaWindowLabel(win({ id: "monthly" }))).toBe("每月");
    expect(quotaWindowLabel(win({ id: "weekly" }))).toBe("每周");
  });
  it("excludes an informational allowance from ranking, hard stops and the compact budget", () => {
    const informational = month({ id: "monthly-studio", used: 50, limit: 50, remaining: 0, used_percent: 100, limited: true, payg_enabled: false, informational: true });
    const withBoth = mistral({ windows: [month(), informational] });
    expect(mistralQuotaState(informational, withBoth, Date.parse("2026-11-25T00:00:00Z"))).toMatchObject({ reached: false, hardStop: false });
    expect(quotaRank({ hasListQuota: true, connected: true, report: withBoth }, Date.parse("2026-11-25T00:00:00Z"))).toMatchObject({ tier: 1, score: 80 });
    expect(quotaDisplay(withBoth)).toMatchObject({ text: "Vibe 80%", fill: 80 });
    expect(tightestQuota(withBoth)).toMatchObject({ kind: "window", left: 80 });
  });
});

describe("CommandCode monthly estimate", () => {
  const plan = { id: "go", resets_at: "2026-12-01T00:00:00Z" };
  const monthly = (remaining: number | null) => report({ vendor: "commandcode", plan, balances: [{ id: "monthly", unit: "credits", remaining }] });
  it("replaces the bare balance with a marked estimate and a bar", () => {
    expect(quotaDisplay(monthly(35))).toMatchObject({ text: "月约50%", tone: "normal", fill: 50 });
    expect(quotaDisplay(monthly(3))).toMatchObject({ text: "月约4.29%", tone: "warning", fill: 4.29 });
    expect(quotaDisplay(monthly(0))).toMatchObject({ text: "已用完", tone: "danger", fill: 0 });
    const lines = quotaDisplay(monthly(35))!.title.split("\n");
    expect(lines).toEqual(["额度", "每月（估算）：剩余 35 credits（约 50%）（最接近用完）"]);
  });
  it("competes with reported windows, and a tie stays with the window", () => {
    const withWindow = (used_percent: number) => ({ ...monthly(35), windows: [win({ used_percent })] });
    expect(tightestQuota(withWindow(10))).toMatchObject({ kind: "estimate", left: 50 });
    expect(tightestQuota(withWindow(80))).toMatchObject({ kind: "window", left: 20 });
    expect(tightestQuota(withWindow(50))).toMatchObject({ kind: "window", left: 50 });
  });
  it("uses the verified plan allowance only for an exact plan id", () => {
    const exact = (id: string, remaining: number) => report({ vendor: "commandcode", plan: { id, resets_at: "2026-12-01T00:00:00Z" }, balances: [{ id: "monthly", unit: "credits", remaining }] });
    expect(quotaDisplay(exact("individual-go", 5))).toMatchObject({ text: "月约50%" });
    expect(quotaDisplay(exact("individual-go-monthly", 5))).toMatchObject({ text: "月约50%" });
    // An unknown suffix or prefix keeps the provisional display denominator.
    expect(quotaDisplay(exact("individual-goat-weekly", 5))).toMatchObject({ text: "月约7.14%" });
    expect(quotaDisplay(exact("individual-go-plus", 5))).toMatchObject({ text: "月约7.14%" });
  });
  it("invents no percentage above the baseline, for an unknown balance, or for other reports", () => {
    expect(quotaDisplay(monthly(100))).toMatchObject({ text: "余 100", fill: null });
    expect(quotaDisplay(monthly(100))!.title).toBe("额度\n每月（估算）：剩余 100 credits");
    expect(tightestQuota(monthly(null))).toBeNull();
    expect(quotaDisplay(report({ vendor: "commandcode", plan: null, balances: [{ id: "monthly", unit: "credits", remaining: 35 }] }))).toMatchObject({ text: "余 35", fill: null });
    expect(quotaDisplay(report({ plan, balances: [{ id: "monthly", unit: "credits", remaining: 35 }] }))).toMatchObject({ text: "余 35", fill: null });
  });
});

describe("moved summary helpers keep behavior", () => {
  it("labels known, day, hour and raw windows", () => {
    expect(quotaWindowLabel(win({ id: "weekly" }))).toBe("每周");
    expect(quotaWindowLabel(win({ id: "policy-0000000000000001", duration_seconds: 172800 }))).toBe("2 天");
    expect(quotaWindowLabel(win({ id: "policy-0000000000000001", duration_seconds: 7200 }))).toBe("2 小时");
    expect(quotaWindowLabel(win({ id: "policy-0000000000000001", duration_seconds: 61 }))).toBe("policy-0000000000000001");
  });
  it("keeps exact arithmetic, the tiny-remainder marker and unknowns", () => {
    expect(quotaRemaining(win({ remaining_exact: "1", limit_exact: "100000" }))).toEqual({ value: 0, text: "<0.01%" });
    expect(quotaRemaining(win({ remaining_exact: "5", limit_exact: "3" }))).toBeNull();
    expect(quotaRemaining(win({ remaining: 3, limit: 4 }))).toEqual({ value: 75, text: "75%" });
    expect(quotaRemaining(win())).toBeNull();
  });
});
