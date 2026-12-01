import { describe, expect, it } from "vitest";
import type { ConditionTrace } from "../../src/control/condition";
import type {
  AllocationNodeWire,
  AllocationObservation,
  AllocationPathWire,
  AllocationPreview,
  AllocationTreeWire,
} from "../../src/control/allocation";
import type { SourceStep } from "../../src/control/routing-decode";
import { decodeAllocationObservation, decodeAllocationPreview, decodeRoutingPreview } from "../../src/control/routing-decode";
import { decodeSnapshot } from "../../src/control/api/decode";
import { decodeHistoryPage } from "../../src/control/history-client";
import { hotSnapshotFixture, requestFixture, sessionFixture } from "./test-fixtures";

const routeStep = (index = 0): SourceStep => ({ kind: "route", index });

function allocationPath(): AllocationPathWire {
  return {
    source: [routeStep()],
    nodes: [{
      node_key: "route[0]/group:alloc",
      group_id: "alloc",
      member: { kind: "provider", id: "a" },
      rule_epoch: "3",
      binding_revision: "7",
    }],
  };
}

function observation(): AllocationObservation {
  return {
    state: "bound",
    scope: "allocation",
    reason: "initial",
    path: allocationPath(),
    attempts: [
      { number: 1, scope: "legacy", path: null },
      { number: 2, scope: "allocation", path: allocationPath() },
      { number: 3, scope: "allocation", path: allocationPath() },
    ],
    waits: [
      { attempt: 2, kind: "capacity", elapsed_ms: null },
      { attempt: 3, kind: "upstream_429", elapsed_ms: "0" },
      { attempt: 3, kind: "capacity", elapsed_ms: "1250" },
    ],
    revision: "5",
    generation: "9",
  };
}

const trace = (matched = true): ConditionTrace => ({
  path: "schedule", kind: "all", matched,
  children: [{ path: "schedule/0", kind: "weekday", matched }],
});

function providerNode(key: string, provider: string, source: SourceStep[] = [routeStep()]): AllocationNodeWire {
  return { key, kind: "provider", card: { provider }, source, conditions: [], children: [] };
}

function tree(): AllocationTreeWire {
  const rootSource = [routeStep(), { kind: "group" as const, id: "alloc", index: 0 }];
  const branchSource = [...rootSource, { kind: "member" as const, index: 0 }];
  return {
    items: [{
      key: "route[0]", kind: "allocation", group_id: "alloc", mode: "sequential",
      card: { group: "alloc" }, source: rootSource, conditions: [],
      children: [
        {
          key: "route[0]/member[0]", kind: "rules", group_id: "branch",
          card: { group: "branch" }, source: branchSource,
          conditions: [{ rule_id: "r1", schedule_id: "peak", state: "matched", trace: trace() }],
          children: [providerNode("route[0]/member[0]/rule[0]", "a", [...branchSource, { kind: "rule", id: "r1", index: 0 }])],
        },
        providerNode("route[0]/member[1]", "a", [...rootSource, { kind: "member", index: 1 }]),
      ],
    }],
    evaluated_at: "2026-11-12T10:00:00Z",
    has_allocation: true,
    errors: [],
  };
}

function preview(state: AllocationPreview["state"] = "complete", withTree = state !== "unavailable"): AllocationPreview {
  return { state, as_of: "2026-11-12T10:00:00Z", tree: withTree ? tree() : null, loads: [], decisions: [], pin: null };
}

function record(value: unknown): Record<string, unknown> { return value as Record<string, unknown> }
function rows(value: unknown): Record<string, unknown>[] { return value as Record<string, unknown>[] }
function mutate<T extends object>(value: T, edit: (raw: Record<string, unknown>) => void): Record<string, unknown> {
  const out = structuredClone(value) as unknown as Record<string, unknown>;
  edit(out);
  return out;
}
function pathOf(raw: Record<string, unknown>): Record<string, unknown> { return record(raw.path) }
function attemptsOf(raw: Record<string, unknown>): Record<string, unknown>[] { return rows(raw.attempts) }
function waitsOf(raw: Record<string, unknown>): Record<string, unknown>[] { return rows(raw.waits) }
function nodesOf(raw: Record<string, unknown>): Record<string, unknown>[] { return rows(pathOf(raw).nodes) }
function treeItems(raw: Record<string, unknown>): Record<string, unknown>[] { return rows(record(raw.tree).items) }
function firstItem(raw: Record<string, unknown>): Record<string, unknown> { return treeItems(raw)[0]! }

describe("allocation observation strict decode", () => {
  it("round trips the closed C5 fields and keeps repeated same-provider attempts in order", () => {
    const decoded = decodeAllocationObservation(observation());
    expect(decoded).toEqual(observation());
    expect(decoded.attempts.map(attempt => attempt.number)).toEqual([1, 2, 3]);
    expect(decoded.attempts.flatMap(attempt => attempt.path?.nodes.map(node => node.member.id) ?? [])).toEqual(["a", "a"]);
    expect(decoded.waits[0]!.elapsed_ms).toBeNull();
    expect(decoded.waits[1]!.elapsed_ms).toBe("0");
  });

  it("accepts the maximum attempt, wait and decimal boundaries", () => {
    const raw = mutate(observation(), value => {
      value.attempts = Array.from({ length: 1041 }, (_, i) => ({ number: i + 1, scope: "allocation", path: allocationPath() }));
      value.waits = Array.from({ length: 2082 }, (_, i) => ({
        attempt: (i % 1041) + 1,
        kind: i < 1041 ? "capacity" : "upstream_429",
        elapsed_ms: i === 0 ? "0" : null,
      }));
      value.revision = "9223372036854775807";
      value.generation = "9223372036854775807";
    });
    expect(decodeAllocationObservation(raw).attempts).toHaveLength(1041);
    expect(decodeAllocationObservation(raw).waits).toHaveLength(2082);
  });

  it("rejects unknown, alias, null, wrong type and out-of-enum fields", () => {
    const cases: [string, (raw: Record<string, unknown>) => void][] = [
      ["unknown top field", raw => { raw.extra = true }],
      ["case alias", raw => { raw.Revision = raw.revision; delete raw.revision }],
      ["unknown state", raw => { raw.state = "future" }],
      ["unknown scope", raw => { raw.scope = "future" }],
      ["unknown reason", raw => { raw.reason = "future" }],
      ["null attempts", raw => { raw.attempts = null }],
      ["null waits", raw => { raw.waits = null }],
      ["zero revision", raw => { raw.revision = "0" }],
      ["leading zero revision", raw => { raw.revision = "05" }],
      ["revision over int64", raw => { raw.revision = "9223372036854775808" }],
      ["generation over int64", raw => { raw.generation = "9223372036854775808" }],
      ["legacy scope with path", raw => { raw.scope = "legacy" }],
      ["unknown attempt field", raw => { attemptsOf(raw)[0]!.extra = true }],
      ["attempt number zero", raw => { attemptsOf(raw)[0]!.number = 0 }],
      ["attempt number above the durable bound", raw => { attemptsOf(raw)[0]!.number = 1042 }],
      ["duplicate attempt number", raw => { attemptsOf(raw)[1]!.number = 1 }],
      ["legacy attempt with path", raw => { attemptsOf(raw)[0]!.path = allocationPath() }],
      ["allocation attempt without path", raw => { attemptsOf(raw)[1]!.path = null }],
      ["unknown attempt scope", raw => { attemptsOf(raw)[1]!.scope = "future" }],
      ["unknown wait field", raw => { waitsOf(raw)[0]!.extra = true }],
      ["unknown wait kind", raw => { waitsOf(raw)[0]!.kind = "future" }],
      ["wait attempt zero", raw => { waitsOf(raw)[0]!.attempt = 0 }],
      ["duplicate wait kind", raw => { waitsOf(raw)[1]!.attempt = 2; waitsOf(raw)[1]!.kind = "capacity" }],
      ["negative elapsed", raw => { waitsOf(raw)[1]!.elapsed_ms = "-1" }],
      ["leading zero elapsed", raw => { waitsOf(raw)[1]!.elapsed_ms = "01" }],
      ["elapsed over int64", raw => { waitsOf(raw)[1]!.elapsed_ms = "9223372036854775808" }],
      ["null path member", raw => { nodesOf(raw)[0]!.member = null }],
      ["unknown path member field", raw => { record(nodesOf(raw)[0]!.member).extra = true }],
      ["unknown member kind", raw => { record(nodesOf(raw)[0]!.member).kind = "future" }],
      ["non-slug member id", raw => { record(nodesOf(raw)[0]!.member).id = "A" }],
      ["zero rule epoch", raw => { nodesOf(raw)[0]!.rule_epoch = "0" }],
      ["leading zero binding revision", raw => { nodesOf(raw)[0]!.binding_revision = "07" }],
      ["empty path source", raw => { pathOf(raw).source = [] }],
      ["empty path nodes", raw => { pathOf(raw).nodes = [] }],
      ["unknown path source field", raw => { rows(pathOf(raw).source)[0]!.extra = true }],
    ];
    for (const [name, edit] of cases) expect(() => decodeAllocationObservation(mutate(observation(), edit)), name).toThrow();
  });

  it("rejects path identity duplicates and oversized arrays", () => {
    expect(() => decodeAllocationObservation(mutate(observation(), raw => {
      const nodes = nodesOf(raw);
      nodes.push(structuredClone(nodes[0]!));
    }))).toThrow();
    expect(() => decodeAllocationObservation(mutate(observation(), raw => {
      const duplicate = structuredClone(nodesOf(raw)[0]!);
      duplicate.node_key = "route[1]/group:alloc";
      nodesOf(raw).push(duplicate);
    }))).toThrow();
    expect(() => decodeAllocationObservation(mutate(observation(), raw => {
      const duplicate = structuredClone(nodesOf(raw)[0]!);
      duplicate.group_id = "branch";
      nodesOf(raw).push(duplicate);
    }))).toThrow();
    expect(decodeAllocationObservation(mutate(observation(), raw => {
      const second = structuredClone(nodesOf(raw)[0]!);
      second.node_key = "route[1]/group:other";
      second.group_id = "other";
      nodesOf(raw).push(second);
    })).path?.nodes).toHaveLength(2);
    expect(() => decodeAllocationObservation(mutate(observation(), raw => {
      raw.attempts = Array.from({ length: 1042 }, (_, i) => ({ number: i + 1, scope: "allocation", path: allocationPath() }));
    }))).toThrow();
    expect(() => decodeAllocationObservation(mutate(observation(), raw => {
      raw.waits = Array.from({ length: 2083 }, (_, i) => ({ attempt: (i % 1041) + 1, kind: i < 1041 ? "capacity" : "upstream_429", elapsed_ms: null }));
    }))).toThrow();
  });
});

describe("allocation observation old and unknown", () => {
  it("leaves allocation absent on old snapshot and history rows", () => {
    const snapshot = decodeSnapshot({ ...hotSnapshotFixture(), sessions: [sessionFixture()], recent_requests: [requestFixture()] });
    expect("allocation" in snapshot.selections[0]!).toBe(false);
    expect("allocation" in snapshot.sessions[0]!).toBe(false);
    expect("allocation" in snapshot.recent_requests[0]!).toBe(false);
    const page = decodeHistoryPage({
      server_epoch: "a".repeat(32), as_of: "2026-11-12T10:00:00Z",
      items: [requestFixture()], next_cursor: null,
      coverage: { configured_retention_days: 14, terminal_cap: 50000, live: true },
    });
    expect("allocation" in page.items[0]!).toBe(false);
  });

  it("keeps the optional allocation branch on selections, sessions, requests and history", () => {
    const raw = structuredClone(hotSnapshotFixture());
    raw.selections[0]!.allocation = preview();
    raw.sessions = [{ ...sessionFixture(), allocation: observation() }];
    raw.recent_requests = [{ ...requestFixture(), allocation: observation() }];
    const decoded = decodeSnapshot(raw);
    expect(decoded.selections[0]!.allocation).toEqual(preview());
    expect(decoded.sessions[0]!.allocation).toEqual(observation());
    expect(decoded.recent_requests[0]!.allocation).toEqual(observation());

    const page = decodeHistoryPage({
      server_epoch: "a".repeat(32), as_of: "2026-11-12T10:00:00Z",
      items: [{ ...requestFixture(), allocation: observation() }], next_cursor: null,
      coverage: { configured_retention_days: 14, terminal_cap: 50000, live: true },
    });
    expect(page.items[0]!.allocation).toEqual(observation());
  });

  it("rejects null and case aliases instead of treating them as absent", () => {
    const base = structuredClone(hotSnapshotFixture());
    const nullSelection = structuredClone(base);
    (nullSelection.selections[0] as unknown as Record<string, unknown>).allocation = null;
    expect(() => decodeSnapshot(nullSelection)).toThrow();
    const aliasSelection = structuredClone(base);
    const selection = aliasSelection.selections[0] as unknown as Record<string, unknown>;
    selection.Allocation = preview();
    expect(() => decodeSnapshot(aliasSelection)).toThrow();
    const nullSession = structuredClone(base);
    nullSession.sessions = [{ ...sessionFixture() }];
    (nullSession.sessions[0] as unknown as Record<string, unknown>).allocation = null;
    expect(() => decodeSnapshot(nullSession)).toThrow();
    const aliasRequest = structuredClone(base);
    aliasRequest.recent_requests = [requestFixture()];
    const request = aliasRequest.recent_requests[0] as unknown as Record<string, unknown>;
    request.Allocation = observation();
    expect(() => decodeSnapshot(aliasRequest)).toThrow();
  });

  it("keeps known null denominators and genuine zero, while unknown never becomes zero", () => {
    const unknown = mutate(preview(), raw => {
      raw.loads = [{
        node_key: "route[0]", known: false,
        provider: { concurrency: null, effective: null }, model: { concurrency: null, effective: null },
      }];
    });
    const decodedUnknown = decodeAllocationPreview(unknown);
    expect(decodedUnknown.loads[0]).toEqual({
      node_key: "route[0]", known: false,
      provider: { concurrency: null, effective: null }, model: { concurrency: null, effective: null },
    });
    expect(() => decodeAllocationPreview(mutate(preview(), raw => {
      raw.loads = [{
        node_key: "route[0]", known: false,
        provider: { concurrency: "0", effective: null }, model: { concurrency: null, effective: null },
      }];
    }))).toThrow();
    const known = decodeAllocationPreview(mutate(preview(), raw => {
      raw.loads = [{
        node_key: "route[0]", known: true,
        provider: { concurrency: null, effective: "0" }, model: { concurrency: "0", effective: "0" },
      }];
    }));
    expect(known.loads[0]!.provider.effective).toBe("0");
    expect(known.loads[0]!.model.concurrency).toBe("0");
    expect(() => decodeAllocationPreview(mutate(preview(), raw => {
      raw.loads = [{
        node_key: "route[0]", known: true,
        provider: { concurrency: "9007199254740992", effective: "0" }, model: { concurrency: null, effective: "0" },
      }];
    }))).toThrow();
  });
});

describe("allocation tree bounded decode", () => {
  it("keeps the allocation branch on route and group previews", () => {
    const route = decodeRoutingPreview({
      route: {
        order: [], cut: 1, incompatible: [], reasons: [], next_change: null,
        next_order: [], pin_expires_at: null, cooling_now: [], allocation: preview(),
      },
    }, "route");
    expect("route" in route && route.route.allocation).toEqual(preview());
    const group = decodeRoutingPreview({ group: { order: [], next_change: null, allocation: preview() } }, "group");
    expect("group" in group && group.group.allocation).toEqual(preview());
  });

  it("rejects trees beyond the C5 depth and child bounds", () => {
    const chain = (groups: number): AllocationTreeWire => {
      let child: AllocationNodeWire = providerNode("leaf", "a");
      for (let i = groups; i >= 1; i--) {
        child = {
          key: `group-${i}`, kind: "allocation", group_id: `g${i}`, mode: "sequential",
          card: { group: `g${i}` }, source: [routeStep()], conditions: [], children: [child],
        };
      }
      return { items: [child], evaluated_at: "2026-11-12T10:00:00Z", has_allocation: true, errors: [] };
    };
    const valid = mutate(preview(), raw => { raw.tree = chain(4) });
    expect(decodeAllocationPreview(valid).tree?.items).toHaveLength(1);
    const tooDeep = mutate(preview(), raw => { raw.tree = chain(5) });
    expect(() => decodeAllocationPreview(tooDeep)).toThrow();
    const tooManyChildren = mutate(preview(), raw => {
      firstItem(raw).children = Array.from({ length: 17 }, (_, i) => providerNode(`child-${i}`, "a"));
    });
    expect(() => decodeAllocationPreview(tooManyChildren)).toThrow();
    const tooManyItems = mutate(preview(), raw => {
      record(raw.tree).items = Array.from({ length: 17 }, (_, i) => providerNode(`item-${i}`, "a"));
    });
    expect(() => decodeAllocationPreview(tooManyItems)).toThrow();
  });

  it("rejects ancestor cycles but accepts sibling group reuse", () => {
    expect(() => decodeAllocationPreview(mutate(preview(), raw => {
      const child = record(rows(firstItem(raw).children)[0]);
      child.group_id = "alloc";
      record(child.card).group = "alloc";
    }))).toThrow();

    const sibling = mutate(preview(), raw => {
      const children = rows(firstItem(raw).children);
      const clone = structuredClone(record(children[0]));
      clone.key = "route[0]/member[1]";
      clone.source = [routeStep(), { kind: "group", id: "alloc", index: 0 }, { kind: "member", index: 1 }];
      children.push(clone);
    });
    expect(decodeAllocationPreview(sibling).tree).not.toBeNull();
  });

  it("rejects malformed node kinds, cards, modes, conditions and sources", () => {
    const cases: [string, (raw: Record<string, unknown>) => void][] = [
      ["unknown node field", raw => { firstItem(raw).extra = true }],
      ["provider with mode", raw => { const provider = record(rows(firstItem(raw).children)[1]); provider.mode = "sequential" }],
      ["provider with child", raw => { const provider = record(rows(firstItem(raw).children)[1]); provider.children = [providerNode("child", "b")] }],
      ["provider with group id", raw => { const provider = record(rows(firstItem(raw).children)[1]); provider.group_id = "alloc" }],
      ["card with two keys", raw => { record(rows(firstItem(raw).children)[1]).card = { provider: "a", group: "alloc" } }],
      ["card without key", raw => { record(rows(firstItem(raw).children)[1]).card = {} }],
      ["card group mismatch", raw => { firstItem(raw).card = { group: "other" } }],
      ["allocation without mode", raw => { delete firstItem(raw).mode }],
      ["unknown allocation mode", raw => { firstItem(raw).mode = "mystery" }],
      ["failover with mode", raw => {
        firstItem(raw).kind = "failover";
        delete firstItem(raw).mode;
        firstItem(raw).mode = "sequential";
      }],
      ["rules without group id", raw => { const rules = record(rows(firstItem(raw).children)[0]); delete rules.group_id }],
      ["conditions on failover", raw => {
        firstItem(raw).kind = "failover";
        delete firstItem(raw).mode;
        firstItem(raw).conditions = [{ rule_id: "r1", schedule_id: "peak", state: "matched", trace: trace() }];
      }],
      ["matched condition with null trace", raw => {
        const rules = record(rows(firstItem(raw).children)[0]);
        rows(rules.conditions)[0]!.trace = null;
      }],
      ["matched condition with false trace", raw => {
        const rules = record(rows(firstItem(raw).children)[0]);
        record(rows(rules.conditions)[0]!.trace).matched = false;
      }],
      ["unknown condition state", raw => { const rules = record(rows(firstItem(raw).children)[0]); rows(rules.conditions)[0]!.state = "future" }],
      ["unknown condition field", raw => { const rules = record(rows(firstItem(raw).children)[0]); rows(rules.conditions)[0]!.extra = true }],
      ["null trace children", raw => { const rules = record(rows(firstItem(raw).children)[0]); record(rows(rules.conditions)[0]!.trace).children = null }],
      ["empty source", raw => { firstItem(raw).source = [] }],
      ["source over nine", raw => { firstItem(raw).source = Array.from({ length: 10 }, () => routeStep()) }],
      ["over 32 conditions", raw => {
        const rules = record(rows(firstItem(raw).children)[0]);
        rules.conditions = Array.from({ length: 33 }, () => ({ rule_id: "r1", schedule_id: "peak", state: "not_matched", trace: trace(false) }));
      }],
      ["null source", raw => { firstItem(raw).source = null }],
      ["null children", raw => { firstItem(raw).children = null }],
      ["unknown tree field", raw => { record(raw.tree).extra = true }],
      ["unknown error reason", raw => { record(raw.tree).errors = [{ schedule: "peak", group: "branch", reason: "future" }] }],
    ];
    for (const [name, edit] of cases) expect(() => decodeAllocationPreview(mutate(preview(), edit)), name).toThrow();
  });

  it("does not fabricate a tree for truncated or unavailable previews", () => {
    const truncated = decodeAllocationPreview(preview("truncated", false));
    expect(truncated).toEqual({ state: "truncated", as_of: "2026-11-12T10:00:00Z", tree: null, loads: [], decisions: [], pin: null });
    const unavailable = decodeAllocationPreview(preview("unavailable", false));
    expect(unavailable.tree).toBeNull();
    expect(() => decodeAllocationPreview(mutate(preview("complete", false), raw => { raw.state = "complete" }))).toThrow();
    expect(() => decodeAllocationPreview(mutate(preview("unavailable", true), raw => { raw.state = "unavailable" }))).toThrow();
    expect(() => decodeAllocationPreview(mutate(preview("unavailable", false), raw => {
      raw.decisions = [{ node_key: "route", member_key: "m", comparison: "ordered" }];
    }))).toThrow();
    expect(() => decodeAllocationPreview(mutate(preview(), raw => { raw.as_of = "2026-02-30T10:00:00Z" }))).toThrow();
    expect(() => decodeAllocationPreview(mutate(preview(), raw => { record(raw.tree).evaluated_at = "2026-02-30T10:00:00Z" }))).toThrow();
    expect(() => decodeAllocationPreview(mutate(preview(), raw => { raw.loads = null }))).toThrow();
    expect(() => decodeAllocationPreview(mutate(preview(), raw => {
      raw.decisions = [{ node_key: "route", member_key: "m", comparison: "future" }];
    }))).toThrow();
  });
});

describe("allocation preview pin identity", () => {
  const withPin = (provider: string): Record<string, unknown> => mutate(preview(), raw => {
    raw.pin = { provider, pinned_at: "2026-11-14T00:00:00Z", expires_at: null };
  });
  const route = (allocation: Record<string, unknown>) => ({
    route: {
      order: [], cut: 2, incompatible: [], reasons: [], next_change: null,
      next_order: [], pin_expires_at: null, cooling_now: [], allocation,
    },
  });

  it("uses the explicit allocation pin for the requested pin instead of the empty flat order", () => {
    const payload = route(withPin("a"));
    const decoded = decodeRoutingPreview(payload, "route", "a");
    expect("route" in decoded && decoded.route.order).toEqual([]);
    expect("route" in decoded && decoded.route.allocation?.pin?.provider).toBe("a");
    expect(() => decodeRoutingPreview(payload, "route")).not.toThrow();
  });

  it("rejects a mismatched or missing explicit pin without rewriting decisions", () => {
    expect(() => decodeRoutingPreview(route(withPin("b")), "route", "a")).toThrow("配置数据无效");
    const missing = mutate(preview(), raw => { raw.pin = null });
    expect(() => decodeRoutingPreview(route(missing), "route", "a")).toThrow("配置数据无效");
  });

  it("accepts a capacity reference that differs from the pin", () => {
    const allocation = mutate(withPin("a"), raw => {
      raw.decisions = [{ node_key: "route[0]", member_key: "route[0]/member[1]", comparison: "ratio" }];
    });
    const decoded = decodeRoutingPreview(route(allocation), "route", "a");
    expect("route" in decoded && decoded.route.allocation?.decisions[0]?.member_key).toBe("route[0]/member[1]");
    expect("route" in decoded && decoded.route.allocation?.pin?.provider).toBe("a");
  });
});

describe("allocation instant excludes Go zero time", () => {
  const withAsOf = (value: unknown): Record<string, unknown> => mutate(preview(), raw => { raw.as_of = value });
  const withEvaluatedAt = (value: unknown): Record<string, unknown> => mutate(preview(), raw => { record(raw.tree).evaluated_at = value });

  it.each([
    "0001-01-01T00:00:00Z",
    "0001-01-01T00:00:00.000000000Z",
    "0001-01-01T00:00:00+00:00",
    "0001-01-01T08:00:00+08:00",
    "0000-12-31T16:00:00-08:00",
  ])("rejects the Go zero instant %s on both allocation timestamps", value => {
    expect(() => decodeAllocationPreview(withAsOf(value))).toThrow("配置数据无效");
    expect(() => decodeAllocationPreview(withEvaluatedAt(value))).toThrow("配置数据无效");
  });

  it.each([
    "0001-01-01T00:00:00.000000001Z",
    "0001-01-01T00:00:00.000000001+00:00",
    "0001-01-01T08:00:00.000000001+08:00",
    "0000-12-31T16:00:00.000000001-08:00",
    "1970-01-01T00:00:00Z",
  ])("accepts the nonzero instant %s and preserves its spelling", value => {
    expect(decodeAllocationPreview(withAsOf(value)).as_of).toBe(value);
    expect(decodeAllocationPreview(withEvaluatedAt(value)).tree?.evaluated_at).toBe(value);
  });

  it("keeps null and missing allocation instants invalid", () => {
    expect(() => decodeAllocationPreview(mutate(preview(), raw => { raw.as_of = null }))).toThrow("配置数据无效");
    expect(() => decodeAllocationPreview(mutate(preview(), raw => { delete raw.as_of }))).toThrow("配置数据无效");
    expect(() => decodeAllocationPreview(mutate(preview(), raw => { record(raw.tree).evaluated_at = null }))).toThrow("配置数据无效");
    expect(() => decodeAllocationPreview(mutate(preview(), raw => { delete record(raw.tree).evaluated_at }))).toThrow("配置数据无效");
  });
});
