// Schedule condition tree. Same wire shape as the former target-group rules;
// decodeCondition in ./api/decode owns the strict bounds.
export type Condition =
  | { all: Condition[] }
  | { any: Condition[] }
  | { weekday: number[] }
  | { time: { start: string; end: string } }
  | { date: { op: "in" | "not_in"; values: string[] } }

export interface ConditionTrace {
  path: string
  kind: "all" | "any" | "weekday" | "time" | "date"
  matched: boolean
  children?: ConditionTrace[]
}
