export type ReminderPeriod = "short" | "day" | "week" | "month";

export interface ReminderSettings {
  enabled: boolean;
  hours_before: number;
  min_remaining_percent: number;
  periods: ReminderPeriod[];
}

export interface ReminderSettingsView extends ReminderSettings {
  permission: "granted" | "denied" | "unknown";
}

const PERIODS: readonly ReminderPeriod[] = ["short", "day", "week", "month"];

// The native reminder preference has exactly these keys. Unknown or wrong
// typed values are rejected here rather than sent back as a half-valid save.
export function decodeReminderSettings(value: unknown): ReminderSettingsView {
  if (!value || typeof value !== "object" || Array.isArray(value)) throw "settings_invalid";
  const item = value as Record<string, unknown>;
  if (Object.keys(item).some(key => !["enabled", "hours_before", "min_remaining_percent", "periods", "permission"].includes(key)) ||
    typeof item.enabled !== "boolean" ||
    typeof item.hours_before !== "number" || !Number.isInteger(item.hours_before) || item.hours_before < 1 || item.hours_before > 72 ||
    typeof item.min_remaining_percent !== "number" || !Number.isInteger(item.min_remaining_percent) || item.min_remaining_percent < 5 || item.min_remaining_percent > 95 ||
    !Array.isArray(item.periods) || item.periods.length > PERIODS.length ||
    item.periods.some(period => typeof period !== "string" || !PERIODS.includes(period as ReminderPeriod)) ||
    new Set(item.periods).size !== item.periods.length ||
    (item.permission !== "granted" && item.permission !== "denied" && item.permission !== "unknown")) throw "settings_invalid";
  return {
    enabled: item.enabled,
    hours_before: item.hours_before,
    min_remaining_percent: item.min_remaining_percent,
    periods: item.periods as ReminderPeriod[],
    permission: item.permission,
  };
}
