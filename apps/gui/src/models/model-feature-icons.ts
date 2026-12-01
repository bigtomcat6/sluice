// One 16px stroke path per capability, shared by the compact feature squares
// and the capability popover so the two never draw a different glyph.
export type FeatureIconName = "text" | "image" | "reasoning" | "tools" | "unknown";
export const FEATURE_ICON_PATHS: Record<FeatureIconName, string> = {
  text: "M3 3.4h10M3 6.6h10M3 9.8h7",
  image: "M2 3.2h12a1 1 0 0 1 1 1v8.6a1 1 0 0 1-1 1H2a1 1 0 0 1-1-1V4.2a1 1 0 0 1 1-1zM2 10.8l3.2-3.2 3 3 3.4-3.4L14.8 11M10.4 5.2h.01",
  reasoning: "M8 2.2a3.9 3.9 0 0 0-2.3 7.1c.5.4.9 1 .9 1.8h2.8c0-.8.4-1.4.9-1.8A3.9 3.9 0 0 0 8 2.2zM6.5 13.1h3M8 13.1v1.2M3.4 6.3H1.8M14.2 6.3h-1.6M4.4 2.9l-1-1M11.6 2.9l1-1",
  tools: "M9.8 2.2a3.4 3.4 0 0 0-4.2 4.4L2 10.4a1.8 1.8 0 0 0 2.6 2.6l3.8-3.6a3.4 3.4 0 0 0 4.4-4.2l-2 2-1.4-1.4z",
  unknown: "M8 2.2a5.8 5.8 0 1 0 0 11.6 5.8 5.8 0 0 0 0-11.6zM6.1 6.2a2 2 0 0 1 3.9.6c0 1.2-1.4 1.3-1.4 2.4M8 11.8h.01",
};
