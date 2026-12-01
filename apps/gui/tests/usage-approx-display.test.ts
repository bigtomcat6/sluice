import { describe, expect, it } from "vitest";
import { decodeUsageCalendar } from "../src/control/usage-calendar";
import {
  formatUsageCompact, formatUsageCount, formatUsageMetric, usageApproxNote, usageCacheProgressView,
  usageDetailRetentionText, usageDetailWindowText, usageLegacyCalendarNote, usageMetricSampleText,
  usageOverlapsDetail, usageStorageSplitKnown, usageStorageSummary, usageWithinDetail,
} from "../src/control/usage-display";
import type { UsageCoverage, UsageMetric } from "../src/control/usage-types";

const coverage: UsageCoverage = {
  detail_retention_hours: 72, terminal_cap: null, history_retention_days: 400, live: true,
  completeness: "incomplete", evidence: "no_coverage_ledger",
  detail_from_ms: Date.parse("2026-11-13T00:00:00Z"), detail_to_ms: Date.parse("2026-11-16T00:00:00Z"),
};
const tokens: UsageMetric = {
  value: 1.5, known_samples: 1.5, candidate_samples: 2, unknown_samples: 0.5, availability: "partial",
};

describe("weighted usage display", () => {
  it("rounds only the final label and keeps fractional samples explicit", () => {
    expect(formatUsageCount(1.5)).toBe("2");
    expect(formatUsageCount(1.4)).toBe("1");
    expect(formatUsageMetric(tokens, "tokens")).toBe("2（部分）");
    expect(formatUsageCompact(999.6)).toBe("1000");
    expect(formatUsageCompact(1_250.4)).toBe("1.3K");
    expect(usageMetricSampleText(tokens)).toBe("已知样本 1.5/2，未知 0.5");
  });

  it("keeps approximation wording separate from unknown/incomplete evidence", () => {
    expect(usageApproxNote(false)).toBe("");
    expect(usageApproxNote(true)).toContain("按重叠时长");
    expect(usageApproxNote(true)).toContain("不是逐请求的精确发生时间");
    expect(usageDetailRetentionText(coverage)).toContain("最近 72 小时");
    expect(usageDetailRetentionText(coverage)).toContain("400 天历史");
    expect(usageDetailWindowText(coverage, "Asia/Tokyo")).toContain("Asia/Tokyo");
    expect(usageDetailRetentionText({ ...coverage, detail_from_ms: coverage.detail_to_ms })).toContain("没有可查询");
    expect(usageLegacyCalendarNote()).toContain("原时区未知");
    expect(usageLegacyCalendarNote()).toContain("不能按当前时区重建");
  });

  it("gates drilling and export by the half-open detail interval", () => {
    expect(usageOverlapsDetail(coverage.detail_from_ms, coverage.detail_from_ms + 1, coverage)).toBe(true);
    expect(usageOverlapsDetail(coverage.detail_from_ms - 100, coverage.detail_from_ms, coverage)).toBe(false);
    expect(usageOverlapsDetail(coverage.detail_to_ms, coverage.detail_to_ms + 100, coverage)).toBe(false);
    expect(usageOverlapsDetail(coverage.detail_to_ms - 100, coverage.detail_to_ms + 100, coverage)).toBe(true);
    expect(usageOverlapsDetail(0, 1, null)).toBe(false);
    expect(usageWithinDetail(coverage.detail_from_ms, coverage.detail_to_ms, coverage)).toBe(true);
    expect(usageWithinDetail(coverage.detail_from_ms - 1, coverage.detail_to_ms, coverage)).toBe(false);
    expect(usageWithinDetail(coverage.detail_from_ms, coverage.detail_to_ms + 1, coverage)).toBe(false);
  });

  it("reports the soft storage budget without claiming a hard cap", () => {
    const over = usageStorageSummary({ budget_bytes: 1_073_741_824, used_bytes: 2_147_483_648, state: "over_budget" });
    expect(over?.label).toContain("数据占用 2048.0 MB");
    // A total without a measured split says so in the visible title.
    expect(over?.label).toContain("分类暂不可用");
    expect(over?.rows.map(row => row.text)).toEqual(["—", "—", "—"]);
    expect(over?.total).toBe("总占用 2048.0 MB/1 GB");
    expect(over?.overBudget).toBe(true);
    expect(over?.note).toContain("软预算");
    const unavailable = usageStorageSummary({
      budget_bytes: 1_073_741_824, used_bytes: 1, state: "unavailable",
      recent_bytes: 1, compressed_bytes: 0, unknown_bytes: 0,
    });
    expect(unavailable?.label).toBe("数据占用 —");
    expect(unavailable?.rows.map(row => row.text)).toEqual(["—", "—", "—"]);
    expect(unavailable?.total).toBe("总占用 —/1 GB");
    expect(unavailable?.note).toContain("暂不可读");
    const unknown = usageStorageSummary({ budget_bytes: 1_073_741_824, used_bytes: null, state: "within_budget" });
    expect(unknown?.label).toBe("数据占用 —");
    expect(unknown?.total).toBe("总占用 —/1 GB");
  });

  it("keeps a measured storage split in MB with em dashes for absent rows", () => {
    const summary = usageStorageSummary({
      budget_bytes: 1_073_741_824, used_bytes: 3_670_016, state: "within_budget",
      recent_bytes: 1_048_576, compressed_bytes: 2_097_152, unknown_bytes: 524_288,
    });
    expect(summary?.label).toBe("数据占用 3.5 MB");
    expect(summary?.rows.map(row => [row.key, row.text])).toEqual([
      ["recent", "1.0 MB"], ["compressed", "2.0 MB"], ["unknown", "0.5 MB"],
    ]);
    expect(summary?.total).toBe("总占用 3.5 MB/1 GB");
    expect(summary?.overBudget).toBe(false);
    const partial = usageStorageSummary({
      budget_bytes: 1_073_741_824, used_bytes: 1024, state: "within_budget", recent_bytes: 1024,
    });
    expect(partial?.rows.map(row => row.text)).toEqual(["<0.1 MB", "—", "—"]);
    expect(partial?.total).toBe("总占用 <0.1 MB/1 GB");
    // Absent categories stay em dashes and say so; the total is still shown.
    expect(partial?.label).toBe("数据占用 <0.1 MB · 分类暂不可用");
    expect(partial?.note).toContain("分类暂不可用");
  });

  it("detects a complete optional split without inventing absent bytes", () => {
    expect(usageStorageSplitKnown({ recent_bytes: 1, compressed_bytes: 2, unknown_bytes: 3 })).toBe(true);
    expect(usageStorageSplitKnown({ recent_bytes: 1, compressed_bytes: 2 })).toBe(false);
    expect(usageStorageSplitKnown({ recent_bytes: 1, compressed_bytes: -1, unknown_bytes: 3 })).toBe(false);
    expect(usageStorageSplitKnown(null)).toBe(false);
  });

  it("fills the updating ring only with trustworthy measured progress", () => {
    expect(usageCacheProgressView({ progress: { completed_units: 3, total_units: 10 } })).toEqual({
      completedUnits: 3, totalUnits: 10, ratio: 0.3, percent: 30,
    });
    expect(usageCacheProgressView({ progress: { completed_units: 199, total_units: 200 } })).toMatchObject({
      ratio: 0.995, percent: 99,
    });
    expect(usageCacheProgressView({ progress: { completed_units: 10, total_units: 10 } })?.percent).toBe(100);
    expect(usageCacheProgressView({ progress: { completed_units: 11, total_units: 10 } })).toBeNull();
    expect(usageCacheProgressView({ progress: { completed_units: 0, total_units: 0 } })).toBeNull();
    expect(usageCacheProgressView({ progress: { completed_units: -1, total_units: 4 } })).toBeNull();
    expect(usageCacheProgressView({})).toBeNull();
    expect(usageCacheProgressView(null)).toBeNull();
  });
});

describe("calendar legacy and approximation wire", () => {
  function calendar(overrides: Record<string, unknown> = {}) {
    return {
      server_epoch: "epoch", query_identity: "a".repeat(64),
      read_started: "2026-11-16T00:00:01Z", read_finished: "2026-11-16T00:00:02Z",
      resolved_query: { timezone: "Asia/Tokyo", endpoint: { mode: "all" }, provider: { mode: "all" }, model: { mode: "all" }, source: "legacy" },
      today: "2026-11-16", coverage_started: "2025-11-17", retention_days: 400, max_filter_groups: null,
      source: "legacy", timezone: null, stats_version: 1, data_version: "legacy-v1",
      days: [{ date: "2026-11-16", logical_requests: 1.5, counts_availability: "available", known_tokens: tokens, coverage: "partial", filter_coverage: "pruned", detail_state: "summary_only", drill: null, approx: true }],
      ...overrides,
    };
  }

  it("decodes a legacy day with no claimed timezone and weighted values", () => {
    const decoded = decodeUsageCalendar(calendar());
    expect(decoded.source).toBe("legacy");
    expect(decoded.timezone).toBeNull();
    expect(decoded.resolved_query.source).toBe("legacy");
    expect(decoded.days[0]!.approx).toBe(true);
    expect(decoded.days[0]!.logical_requests).toBe(1.5);
    expect(decoded.days[0]!.known_tokens.value).toBe(1.5);
  });

  it("rejects a UTC calendar without a zone and a legacy calendar that claims one", () => {
    expect(() => decodeUsageCalendar(calendar({ source: "utc", timezone: null }))).toThrow();
    expect(() => decodeUsageCalendar(calendar({ source: "legacy", timezone: "Asia/Tokyo" }))).toThrow();
    expect(() => decodeUsageCalendar(calendar({ max_filter_groups: 50000 }))).toThrow();
    expect(() => decodeUsageCalendar(calendar({ days: [{ ...calendar().days[0], approx: null }] }))).toThrow();
  });
});
