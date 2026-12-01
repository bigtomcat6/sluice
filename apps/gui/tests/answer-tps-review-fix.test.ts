import { describe, expect, it } from "vitest";
import { decodeRoutingRequest } from "../src/control/api/decode";
import { localDateTime } from "../src/control/display";
import { answerFacts, answerFirstTextText, attemptAnswerFacts } from "../src/livepure";
import { requestFixture } from "./control/test-fixtures";

describe("AnswerTPS first-text date formatting regression", () => {
  it.each([1791350400000, 0, null, Number.MAX_SAFE_INTEGER, undefined])("preserves the decoded fact and safely formats %s", value => {
    const raw = requestFixture();
    const decoded = decodeRoutingRequest(value === undefined ? raw : { ...raw, first_text_at_ms: value });
    const facts = answerFacts(decoded);
    expect(facts.firstTextAt).toBe(value ?? null);
    const expected = value === undefined || value === null || value === Number.MAX_SAFE_INTEGER
      ? "未知" : localDateTime(new Date(value).toISOString());
    expect(answerFirstTextText(facts)).toBe(expected);
    expect(facts.firstTextAt).toBe(value ?? null);
    const attempt = attemptAnswerFacts({ status: "completed", finished_at_ms: 1, usage_state: "complete", output_tokens: 10, first_text_at_ms: value });
    expect(answerFirstTextText(attempt)).toBe(expected);
    expect(attempt.firstTextAt).toBe(value ?? null);
  });
});
