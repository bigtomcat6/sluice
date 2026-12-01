import type { QuotaReport } from "./quota-client";

// CommandCode exposes the real monthly balance but no documented monthly cap
// in the report. For a known plan id, the same verified monthly credit
// allowance the Core uses is the display denominator, so the list estimate
// cannot disagree with the account freeze. An unknown plan still gets the
// provisional 70-credit display estimate; that value is never presented as an
// upstream limit, written to a report or used to claim a generic-429 freeze.
const estimatedMonthlyCredits = 70;
const commandCodePlanCredits: Readonly<Record<string, number>> = {
  "individual-go": 10,
  "individual-pro": 30,
  "individual-pro-v1": 80,
  "individual-goat": 70,
  "individual-max": 150,
  "individual-ultra": 300,
  "teams-pro": 40,
};

// commandCodeMonthlyCredits returns the verified monthly allowance for an exact
// plan id. Only the one verified billing-cadence suffix is accepted; an unknown
// prefix, substring or other suffix stays unknown rather than guessing.
export function commandCodeMonthlyCredits(planId: string): number | null {
  const id = planId.toLowerCase().replaceAll("_", "-").replace(/-monthly$/, "");
  return Object.hasOwn(commandCodePlanCredits, id) ? commandCodePlanCredits[id]! : null;
}

export function commandCodeMonthlyEstimate(current: QuotaReport | null) {
  if (current?.vendor !== "commandcode" || current.plan === null) return null;
  const credits = commandCodeMonthlyCredits(current.plan.id) ?? estimatedMonthlyCredits;
  const remaining = current.balances.find(balance => balance.id === "monthly")?.remaining ?? null;
  const aboveBaseline = remaining !== null && remaining > credits;
  const used = remaining !== null && !aboveBaseline ? credits - remaining : null;
  return { remaining, used, usedPercent: used === null ? null : used / credits * 100, aboveBaseline, periodEnd: current.plan.resets_at };
}
