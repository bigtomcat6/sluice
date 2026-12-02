import { createHash } from "node:crypto";
import { readFileSync } from "node:fs";
import { expect, it } from "vitest";

it("F8 redistributed brand assets retain the complete pinned upstream MIT license verbatim", () => {
  // Verified original fetched 2026-10-21, not the mockup's abbreviated attribution:
  // https://raw.githubusercontent.com/lobehub/lobe-icons/49a2130df7bfa5eb1b088261bff20a37e2967789/LICENSE
  const original = `MIT License

Copyright (c) 2023 LobeHub

Permission is hereby granted, free of charge, to any person obtaining a copy
of this software and associated documentation files (the "Software"), to deal
in the Software without restriction, including without limitation the rights
to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
copies of the Software, and to permit persons to whom the Software is
furnished to do so, subject to the following conditions:

The above copyright notice and this permission notice shall be included in all
copies or substantial portions of the Software.

THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE
SOFTWARE.
`;
  expect(readFileSync("src/assets/brands/LICENSE", "utf8")).toBe(original);
});

it("keeps Mistral artwork byte-identical to the pinned upstream and names its fingerprint", () => {
  const svg = readFileSync("src/assets/brands/mistral.svg");
  expect(createHash("sha256").update(svg).digest("hex")).toBe("722f74b289d95486b43662fe24fa883b333701296f618406cd0ed502299170b6");
  const readme = readFileSync("src/assets/brands/README.md", "utf8");
  expect(readme).toContain("`mistral.svg`");
  expect(readme).toContain("722f74b289d95486b43662fe24fa883b333701296f618406cd0ed502299170b6");
});

it("keeps the official Rate Cloud and OpenScale marks byte-identical and inert", () => {
  const ratecloud = readFileSync("src/assets/brands/ratecloud.png");
  expect(createHash("sha256").update(ratecloud).digest("hex")).toBe("453ececa51264a74e0e22f6397583838a0ad9fff204703687a18cd0989567588");
  const openscale = readFileSync("src/assets/brands/openscale.svg", "utf8");
  expect(createHash("sha256").update(openscale).digest("hex")).toBe("7cd9dacafad0b5114501801b7eaf32aa3443175d7f28088f94e8a80178082ef2");
  expect(openscale).not.toMatch(/<script|\son[a-z]+\s*=|(?:href|src)\s*=\s*["']https?:/i);
  const readme = readFileSync("src/assets/brands/README.md", "utf8");
  for (const source of ["453ececa51264a74e0e22f6397583838a0ad9fff204703687a18cd0989567588", "7cd9dacafad0b5114501801b7eaf32aa3443175d7f28088f94e8a80178082ef2"]) {
    expect(readme).toContain(source);
  }
});

it("keeps the official Zro mark byte-identical and inert", () => {
  const zro = readFileSync("src/assets/brands/zro.svg", "utf8");
  expect(createHash("sha256").update(zro).digest("hex")).toBe("80c77fbfca498873b19beddff525e3c4fb2cda8b12501fb8dc4535b5a12451ab");
  expect(zro).not.toMatch(/<script|\son[a-z]+\s*=|(?:href|src)\s*=\s*["']https?:/i);
  const readme = readFileSync("src/assets/brands/README.md", "utf8");
  expect(readme).toContain("`zro.svg`");
  expect(readme).toContain("80c77fbfca498873b19beddff525e3c4fb2cda8b12501fb8dc4535b5a12451ab");
});

it("keeps the official OpenKodo mark byte-identical and inert", () => {
  const openkodo = readFileSync("src/assets/brands/openkodo.svg", "utf8");
  expect(createHash("sha256").update(openkodo).digest("hex")).toBe("5715880f44046e53730a78e3122f493897dff1469babc8f6b9c2937a697689d2");
  expect(openkodo).not.toMatch(/<script|\son[a-z]+\s*=|(?:href|src)\s*=\s*["']https?:/i);
  const readme = readFileSync("src/assets/brands/README.md", "utf8");
  expect(readme).toContain("`openkodo.svg`");
  expect(readme).toContain("5715880f44046e53730a78e3122f493897dff1469babc8f6b9c2937a697689d2");
});
