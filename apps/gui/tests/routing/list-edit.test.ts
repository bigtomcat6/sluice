import { expect, it } from "vitest";
import { addCard, moveCard, notParticipating, pinChoices, removeCard } from "../../src/routing/list-edit";
import { configFixture } from "../config-fixture";

const a = { provider: "a" }, b = { provider: "b" }, c = { provider: "c" }, g = { group: "night" };
it("moves, removes and ignores out-of-range edits", () => {
  expect(moveCard([a, b, c], 0, 2)).toEqual([b, c, a]);
  expect(moveCard([a, b, c], 2, 0)).toEqual([c, a, b]);
  const list = [a, b];
  expect(moveCard(list, 0, 5)).toBe(list);
  expect(removeCard([a, b, c], 1)).toEqual([a, c]);
  expect(removeCard(list, 9)).toBe(list);
});
it("adds at a position and never duplicates a card", () => {
  expect(addCard([a, c], b, 1)).toEqual([a, b, c]);
  expect(addCard([a], g)).toEqual([a, g]);
  const list = [a, g];
  expect(addCard(list, { provider: "a" })).toBe(list);
  expect(addCard(list, { group: "night" }, 0)).toBe(list);
});
it("lists providers and groups that are not on the list and searches them", () => {
  const doc: any = configFixture();
  doc.providers[2].name = "Command Code";
  doc.groups = [{ id: "night", name: "夜间", kind: "failover", members: [{ provider: "b" }] }];
  expect(notParticipating(doc, [a], "")).toEqual([b, c, g]);
  expect(notParticipating(doc, [a], "command")).toEqual([c]);
  expect(notParticipating(doc, [a], "夜")).toEqual([g]);
  expect(notParticipating(doc, [a, b, c, g], "")).toEqual([]);
});
it("offers only providers that serve the model for a temporary switch", () => {
  const doc: any = configFixture();
  expect(pinChoices(doc, "big")).toEqual(["a"]);
  expect(pinChoices(doc, "small")).toEqual(["a", "b", "c"]);
});
