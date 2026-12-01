import { describe, expect, it } from "vitest";
import type { QuotaBalance, QuotaReport, QuotaWindow } from "../src/control/quota-client";
import { compareQuotaRank, quotaRank, quotaRemaining, type QuotaRank, type QuotaRankInput } from "../src/quotapure";

const NOW = Date.parse("2026-11-25T12:00:00Z");
const at = (value: string) => Date.parse(value);

const win = (over: Partial<QuotaWindow> = {}): QuotaWindow => ({
  id: "rolling", unit: "percent", used: null, limit: null, remaining: null,
  used_percent: null, limited: null, resets_at: null, ...over,
});
const balance = (over: Partial<QuotaBalance> = {}): QuotaBalance => ({ id: "purchased", unit: "units", remaining: 0, ...over });
const report = (over: Partial<QuotaReport> = {}): QuotaReport => ({
  provider: "a", vendor: "opencode-go", config_revision: "a".repeat(64), status: "ready",
  checked_at: "2026-11-25T11:00:00Z", updated_at: "2026-11-25T11:00:00Z",
  plan: null, windows: [], balances: [], exhaustion: null, ...over,
});
const rankOf = (value: QuotaReport | null | undefined, over: Partial<QuotaRankInput> = {}) =>
  quotaRank({ hasListQuota: true, connected: true, report: value, ...over }, NOW);
const rank = (tier: QuotaRank["tier"], score = 0, recoverAt: number | null = null): QuotaRank => ({ tier, score, recoverAt, settled: true });

describe("quota rank tiers", () => {
  it("puts usable subscription quota first and scores the tightest window", () => {
    const ranked = rankOf(report({
      windows: [win({ used_percent: 20 }), win({ id: "weekly", used_percent: 60, resets_at: "2026-12-02T12:00:00Z" })],
    }));
    expect(ranked).toEqual({ tier: 1, score: 40, recoverAt: null, settled: true });
  });

  it("counts CommandCode's monthly estimate as another percentage window", () => {
    const estimateOnly = rankOf(report({
      vendor: "commandcode",
      plan: { id: "go", resets_at: "2026-12-01T12:00:00Z" },
      balances: [{ id: "monthly", unit: "credits", remaining: 35 }],
    }));
    expect(estimateOnly).toMatchObject({ tier: 1, score: 50, settled: true });

    const competing = rankOf(report({
      vendor: "commandcode",
      plan: { id: "go", resets_at: "2026-12-01T12:00:00Z" },
      windows: [win({ used_percent: 10 })],
      balances: [{ id: "monthly", unit: "credits", remaining: 35 }],
    }));
    expect(competing).toMatchObject({ tier: 1, score: 50 });
  });

  it("puts balance-only providers second", () => {
    expect(rankOf(report({
      windows: [win({ used: 1.2 })],
      balances: [balance({ remaining: 5 })],
    }))).toMatchObject({ tier: 2, score: 0, recoverAt: null, settled: true });
    expect(rankOf(report({
      balances: [balance({ id: "wallet", unit: "USD", remaining: null, exact_decimal: "0.00000001" })],
    }))).toMatchObject({ tier: 2 });
  });

  it("puts providers that do not query quota third", () => {
    expect(rankOf(report({ windows: [win({ used_percent: 20 })], balances: [balance({ remaining: 5 })] }), { hasListQuota: false }))
      .toMatchObject({ tier: 3, settled: true });
    expect(rankOf(report({ status: "unsupported" }))).toMatchObject({ tier: 3, settled: true });
    expect(rankOf(report({ windows: [win({ used: 1.25 })] }))).toMatchObject({ tier: 3, score: 0, settled: true });
    expect(rankOf(report())).toMatchObject({ tier: 3, settled: true });
  });

  it("puts unknown states fourth", () => {
    expect(rankOf(report({ windows: [win({ used_percent: 20 })] }), { connected: false })).toMatchObject({ tier: 4, settled: true });
    expect(rankOf(report({ status: "auth_required" }))).toMatchObject({ tier: 4, settled: true });
    expect(rankOf(report({ status: "unavailable" }))).toMatchObject({ tier: 4, settled: true });
    expect(rankOf(null, { failed: true })).toMatchObject({ tier: 4, settled: true });
    expect(rankOf(report({ windows: [win({ used_percent: 20 })] }), { failed: true })).toMatchObject({ tier: 4, settled: true });
  });

  it("keeps a missing first answer unsettled until it fails or arrives", () => {
    expect(rankOf(null)).toMatchObject({ tier: 4, settled: false });
    expect(rankOf(null, { loading: true })).toMatchObject({ tier: 4, settled: false });
    expect(rankOf(report({ error_code: "queued", status: "unavailable" }))).toMatchObject({ tier: 4, settled: false });
    expect(rankOf(report({ status: "unavailable" }), { loading: true })).toMatchObject({ tier: 4, settled: false });
    expect(rankOf(report({ windows: [win({ used_percent: 20 })] }), { loading: true })).toMatchObject({ tier: 1, settled: true });
  });

  it("uses the confirmed runtime freeze even without a reader or report", () => {
    const until = "2026-11-25T13:00:00Z";
    // A Core freeze is authoritative account state for an explicit error on a
    // provider that has no quota reader: the row must sort last and carry its
    // recovery time, without a quota report or an exhaustion projection.
    expect(rankOf(null, { hasListQuota: false, frozenUntil: until })).toEqual(rank(5, 0, at(until)));
    expect(rankOf(report(), { hasListQuota: false, frozenUntil: until })).toEqual(rank(5, 0, at(until)));
    expect(rankOf(report({ status: "unsupported" }), { frozenUntil: until })).toEqual(rank(5, 0, at(until)));
    // The Core clears the field on a successful recovery probe; a passed
    // horizon alone is not recovery, so the row keeps the frozen tier.
    expect(rankOf(report(), { hasListQuota: false, frozenUntil: "2026-11-25T11:00:00Z" })).toMatchObject({ tier: 5, recoverAt: at("2026-11-25T11:00:00Z") });
    // Disconnected or invalid data cannot claim a runtime freeze.
    expect(rankOf(report(), { hasListQuota: false, connected: false, frozenUntil: until })).toMatchObject({ tier: 4 });
  });

  it("never treats the provisional monthly estimate alone as an exhausted account", () => {
    // A zero monthly balance under the provisional denominator is display
    // evidence only. With spendable purchased credits it must not claim the
    // exhausted tier from a generic report; the confirmed runtime freeze or
    // the report's own exhaustion projection is required.
    expect(rankOf(report({
      vendor: "commandcode",
      plan: { id: "unknown-plan", resets_at: "2026-12-01T12:00:00Z" },
      balances: [balance({ id: "monthly", remaining: 0 }), balance({ id: "purchased", remaining: 2 })],
    }))).toMatchObject({ tier: 1, score: 0, recoverAt: null });
  });

  it("puts exhausted providers last", () => {
    expect(rankOf(report({ status: "no_subscription" }))).toMatchObject({ tier: 5, settled: true });
    expect(rankOf(report({ windows: [win({ used_percent: 100 })] }))).toMatchObject({ tier: 5 });
    expect(rankOf(report({ windows: [win({ remaining: 0 })] }))).toMatchObject({ tier: 5 });
    expect(rankOf(report({ windows: [win({ remaining_exact: "000", limit_exact: "5" })] }))).toMatchObject({ tier: 5 });
    expect(rankOf(report({ windows: [win({ used_percent: 20, limited: true })] }))).toMatchObject({ tier: 5 });
    expect(rankOf(report({ balances: [balance({ remaining: 0 })] }))).toMatchObject({ tier: 5, recoverAt: null });
  });

  it("does not treat AMD's manual display cap as an exhausted vendor allowance", () => {
    const daily = (over: Partial<QuotaWindow> = {}) => win({ id: "daily", unit: "pts", used: 5, limit: 5, remaining: 0, used_percent: 100, limited: false, resets_at: null, limit_source: "local", ...over });
    // A local 0 is a red display value, not a vendor stop: no badge tier and no
    // exhausted-window recovery time unless the Core projects exhaustion. A
    // local headroom still orders the row among usable allowances.
    expect(rankOf(report({ vendor: "amd-radeon-cloud", windows: [daily()] }))).toMatchObject({ tier: 3, score: 0, recoverAt: null, settled: true });
    expect(rankOf(report({ vendor: "amd-radeon-cloud", windows: [daily({ remaining: 4, used: 1, used_percent: 20 })] }))).toMatchObject({ tier: 1, score: 80 });
    // A vendor stop remains exhausted even when a local cap is also shown.
    expect(rankOf(report({ vendor: "amd-radeon-cloud", windows: [daily()], exhaustion: { windows: ["daily"], resets_at: null } }))).toMatchObject({ tier: 5, score: 0, recoverAt: null });
  });

  it("keeps AMD's badge and group exhaustion on the active Core projection only", () => {
    const expired = "2026-11-25T10:00:00Z";
    const stale = win({ id: "daily", unit: "pts", used: 5, limit: 5, remaining: 0, used_percent: 100, limited: true, resets_at: expired });
    // A retained known reset stops the projection. An explicit null is
    // authoritative even when stale window numbers still look exhausted, and
    // no local cap can substitute for the Core's projection.
    expect(rankOf(report({ vendor: "amd-radeon-cloud", status: "stale", windows: [stale], exhaustion: { windows: ["daily"], resets_at: expired } }))).toEqual(rank(1, 100));
    expect(rankOf(report({ vendor: "amd-radeon-cloud", status: "stale", windows: [stale], exhaustion: null }))).toEqual(rank(1, 100));
    // An unknown reset remains active instead of being treated as expired.
    const unknown = win({ ...stale, resets_at: null });
    expect(rankOf(report({ vendor: "amd-radeon-cloud", status: "stale", windows: [unknown], exhaustion: { windows: ["daily"], resets_at: null } }))).toMatchObject({ tier: 5, score: 0, recoverAt: null });
    // A future projection is still current.
    const future = "2026-11-25T13:00:00Z";
    expect(rankOf(report({ vendor: "amd-radeon-cloud", windows: [win({ ...stale, resets_at: future })], exhaustion: { windows: ["daily"], resets_at: future } }))).toMatchObject({ tier: 5, recoverAt: at(future) });
  });

  it("counts a tiny positive local AMD remainder as usable even when it displays as 0%", () => {
    const tiny = win({ id: "daily", unit: "pts", used: 999.96, limit: 1000, remaining: 0.04, used_percent: 99.996, limited: false, resets_at: null, limit_source: "local" });
    expect(quotaRemaining(tiny)?.value).toBe(0);
    expect(rankOf(report({ vendor: "amd-radeon-cloud", windows: [tiny] }))).toMatchObject({ tier: 1, score: 0, recoverAt: null });
  });

  it("only ranks Mistral budgets as exhausted for an active Core hard stop", () => {
    const reset = "2026-12-01T12:00:00Z";
    const budget = win({ id: "monthly-vibe", unit: "currency", used: 100, limit: 100, remaining: 0, used_percent: 100, limited: true, resets_at: reset });
    const exhaustion = { windows: [budget.id], resets_at: reset };
    for (const payg_enabled of [true, undefined]) {
      expect(rankOf(report({ vendor: "mistral", windows: [{ ...budget, payg_enabled }] }))).toEqual(rank(1));
    }
    expect(rankOf(report({ vendor: "mistral", windows: [{ ...budget, payg_enabled: false }] }))).toEqual(rank(1));
    expect(rankOf(report({ vendor: "mistral", windows: [{ ...budget, payg_enabled: false }], exhaustion }))).toEqual(rank(5, 0, at(reset)));
    const past = "2026-11-24T12:00:00Z";
    expect(rankOf(report({ vendor: "mistral", status: "stale", windows: [{ ...budget, payg_enabled: false, resets_at: past }], exhaustion: { ...exhaustion, resets_at: past } }))).toEqual(rank(1, 100));
  });
});

describe("quota rank score", () => {
  it("projects only the final hour before a reset and uses the tightest value", () => {
    expect(rankOf(report({ windows: [win({ used_percent: 80, resets_at: "2026-11-25T12:30:00Z" })] })).score).toBe(60);
    expect(rankOf(report({ windows: [win({ used_percent: 80, resets_at: "2026-11-25T13:00:00Z" })] })).score).toBe(20);
    expect(rankOf(report({ windows: [win({ used_percent: 80, resets_at: "2026-11-25T14:00:00Z" })] })).score).toBe(20);
    expect(rankOf(report({ windows: [win({ used_percent: 80 })] })).score).toBe(20);
    expect(rankOf(report({
      windows: [win({ used_percent: 20 }), win({ id: "weekly", used_percent: 60, resets_at: "2026-12-02T12:00:00Z" })],
    })).score).toBe(40);
  });

  it("counts stale data whose reset already passed as full for ordering", () => {
    expect(rankOf(report({
      status: "stale",
      windows: [win({ used_percent: 90, resets_at: "2026-11-25T10:00:00Z" })],
    }))).toMatchObject({ tier: 1, score: 100 });
    expect(rankOf(report({
      status: "stale",
      windows: [win({ used_percent: 90, resets_at: "2026-11-25T12:30:00Z" })],
    })).score).toBe(55);
  });

  it("keeps a zero remainder in the exhausted tier even when it resets immediately", () => {
    expect(rankOf(report({
      windows: [win({ used_percent: 100, resets_at: "2026-11-25T12:01:00Z" })],
    }))).toMatchObject({ tier: 5 });
  });
});

describe("quota rank recovery", () => {
  const exhausted = (resetsAt: string | null) => report({
    windows: [win({ used_percent: 100, resets_at: resetsAt })],
    exhaustion: { windows: ["rolling"], resets_at: resetsAt },
  });

  it("uses the exhaustion reset before an exhausted window reset", () => {
    expect(rankOf(exhausted("2026-11-25T14:00:00Z")).recoverAt).toBe(at("2026-11-25T14:00:00Z"));
    expect(rankOf(report({
      windows: [win({ used_percent: 100, resets_at: "2026-11-25T13:00:00Z" })],
      exhaustion: { windows: ["rolling"], resets_at: "2026-11-25T14:00:00Z" },
    })).recoverAt).toBe(at("2026-11-25T14:00:00Z"));
  });

  it("falls back to the nearest exhausted window reset and keeps unknown last", () => {
    expect(rankOf(report({
      exhaustion: { windows: ["rolling"], resets_at: null },
      windows: [
        win({ used_percent: 100, resets_at: "2026-11-25T14:00:00Z" }),
        win({ id: "weekly", used_percent: 100, resets_at: "2026-11-25T13:00:00Z" }),
      ],
    })).recoverAt).toBe(at("2026-11-25T13:00:00Z"));
    expect(rankOf(report({ windows: [win({ used_percent: 100 })] })).recoverAt).toBeNull();
  });

  it("orders exhausted providers by recovery with unknown last and keeps ties stable", () => {
    const values = [rank(5, 0, at("2026-11-25T14:00:00Z")), rank(5, 0, at("2026-11-25T13:00:00Z")), rank(5), rank(5, 0, at("2026-11-25T13:00:00Z"))];
    expect([...values].sort(compareQuotaRank)).toEqual([values[1], values[3], values[0], values[2]]);
    expect(compareQuotaRank(values[1], values[3])).toBe(0);
  });
});

describe("quota rank ordering", () => {
  it("orders tiers, then tier-one score, and keeps equal scores in configured order", () => {
    expect(compareQuotaRank(rank(1, 80), rank(1, 50))).toBeLessThan(0);
    expect(compareQuotaRank(rank(1, 50), rank(1, 50))).toBe(0);
    expect(compareQuotaRank(rank(1, 50), rank(2))).toBeLessThan(0);
    expect(compareQuotaRank(rank(3), rank(4))).toBeLessThan(0);
    expect(compareQuotaRank(rank(4), rank(5))).toBeLessThan(0);
    expect(compareQuotaRank(rank(5, 0, at("2026-11-25T13:00:00Z")), rank(5, 0, at("2026-11-25T14:00:00Z")))).toBeLessThan(0);
    expect(compareQuotaRank(rank(5, 0, at("2026-11-25T13:00:00Z")), rank(5))).toBeLessThan(0);
    expect(compareQuotaRank(rank(5), rank(5))).toBe(0);

    const stable = [{ id: "a", rank: rank(1, 50) }, { id: "b", rank: rank(1, 50) }, { id: "c", rank: rank(1, 80) }];
    expect([...stable].sort((left, right) => compareQuotaRank(left.rank, right.rank)).map(entry => entry.id)).toEqual(["c", "a", "b"]);
  });
});
