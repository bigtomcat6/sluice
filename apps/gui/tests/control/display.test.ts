// Pure display assertions from apps/tui/tests/render.test.tsx:109-115 at 0152f99.
import { expect, test } from "vitest";
import { clip, errorText, sanitize, displayWidth, windowLines } from "../../src/control/display";

test("ANSI/OSC/C0/C1 and invisible joiners stripped; visible Unicode and width-aware clipping retained", () => {
  expect(sanitize("\u001b]0;private\u0007A\u0001\u0085界👩‍💻")).not.toMatch(/[\u001b\u0001\u0007\u0085]/u);
  expect(sanitize("界👩‍💻")).toBe("界👩💻");
  expect(displayWidth(clip("界".repeat(100), 60))).toBeLessThanOrEqual(60);
});
test("windowLines clamps both ends", () => {
  const lines = Array.from({ length: 30 }, (_, i) => String(i));
  expect(windowLines(lines, 5, -100).visible).toEqual(lines.slice(0, 5));
  expect(windowLines(lines, 5, 100).visible).toEqual(lines.slice(-5));
});
test("provider_capacity_full explains the local limit in Chinese", () => {
  expect(errorText("provider_capacity_full")).toBe("所选服务的并发或速率已满，请稍后重试");
});
