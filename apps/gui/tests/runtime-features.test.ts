import { expect, test } from "vitest";
import { probeRuntimeFeatures } from "../src/dev/runtime-features";

// Node checks the probe, not WKWebView compatibility; the latter needs tauri dev.
test("reports exact int64 source and UTF-16 well-formedness, not just API presence", () => {
  expect(probeRuntimeFeatures()).toEqual({
    contextSource: true,
    int64Preserved: true,
    isWellFormed: true,
    rejectsLoneSurrogate: true,
    acceptsSurrogatePair: true,
  });
});
