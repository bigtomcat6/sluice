export function probeRuntimeFeatures() {
  let source: string | undefined;
  const value = JSON.parse(
    '{"generation":9223372036854775807}',
    (key: string, value: unknown, context?: { source?: string }) => {
      if (key === "generation") {
        source = context?.source;
        return source === undefined ? value : BigInt(source).toString();
      }
      return value;
    },
  ) as { generation: unknown };
  return {
    contextSource: source === "9223372036854775807",
    int64Preserved: value.generation === "9223372036854775807",
    isWellFormed: typeof String.prototype.isWellFormed === "function",
    rejectsLoneSurrogate: "\ud800".isWellFormed?.() === false,
    acceptsSurrogatePair: "\ud83d\ude00".isWellFormed?.() === true,
  };
}
