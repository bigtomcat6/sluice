import { describe, expect, it } from "vitest";
import { AuthError, HttpError, type FetchSnapshotOptions } from "../../src/control/api/client";
import { DecodeError } from "../../src/control/api/decode";
import { decodeUsageValue } from "../../src/control/usage-value-decode";
import { readUsageValue } from "../../src/control/usage-value-client";
import { USAGE_VALUE_PATH } from "../../src/control/usage-value-types";

const responseBody = () => ({
  accounts: [
    {
      provider_id: "go-b",
      cumulative: { usd: 12.5, status: "complete" },
      last_30_days: { usd: 0.0042, status: "partial" },
    },
    {
      provider_id: "orphan",
      cumulative: { usd: 0, status: "complete" },
      last_30_days: { usd: null, status: "unavailable" },
    },
  ],
});

function raw(): Record<string, any> {
  return JSON.parse(JSON.stringify(responseBody()));
}

function options(fetch: FetchSnapshotOptions["fetch"]): FetchSnapshotOptions {
  return { baseUrl: "http://127.0.0.1:8788", token: "SYNTHETIC_ONLY", fetch, signal: new AbortController().signal };
}

describe("usage value decoder", () => {
  it("accepts complete, partial and unavailable amounts including zero", () => {
    expect(decodeUsageValue(responseBody())).toEqual(responseBody());
  });

  it("rejects unknown, missing and malformed members", () => {
    const reject = (change: (value: Record<string, any>) => void) => {
      const value = raw();
      change(value);
      expect(() => decodeUsageValue(value)).toThrow(DecodeError);
    };
    for (const value of [
      null,
      [],
      {},
      { accounts: null },
      { accounts: [], extra: true },
    ]) expect(() => decodeUsageValue(value)).toThrow(DecodeError);
    reject(value => { value.accounts[0].secret = "PRIVATE_SENTINEL"; });
    reject(value => { delete value.accounts[0].cumulative; });
    reject(value => { value.accounts[0].cumulative.status = "estimated"; });
    reject(value => { value.accounts[0].cumulative.usd = -1; });
    reject(value => { value.accounts[0].cumulative.usd = Number.POSITIVE_INFINITY; });
    reject(value => { value.accounts[0].cumulative.usd = 9_007_199_254_740_992; });
    reject(value => { value.accounts[0].provider_id = "GO-B"; });
    reject(value => { value.accounts[0].provider_id = "go/b"; });
    reject(value => { value.accounts[1].provider_id = "go-b"; });
    reject(value => { value.accounts[0].last_30_days = { usd: 1, status: "complete", extra: 1 }; });
  });
});

describe("usage value read", () => {
  it("reads the fixed GET path without a query and maps failures", async () => {
    const calls: { url: string; method: string; headers: Record<string, string> }[] = [];
    expect(await readUsageValue(options(async (url, init) => {
      calls.push({ url, method: init.method, headers: init.headers });
      return new Response(JSON.stringify(responseBody()));
    }))).toEqual(responseBody());
    expect(calls).toEqual([{
      url: `http://127.0.0.1:8788${USAGE_VALUE_PATH}`,
      method: "GET",
      headers: { authorization: "Bearer SYNTHETIC_ONLY", accept: "application/json" },
    }]);
    expect(USAGE_VALUE_PATH).toBe("/api/v3/usage/value");

    for (const [status, error] of [[401, AuthError], [403, AuthError], [404, HttpError], [503, HttpError]] as const) {
      await expect(readUsageValue(options(async () => new Response("PRIVATE_SENTINEL", { status })))).rejects.toBeInstanceOf(error);
    }
    await expect(readUsageValue(options(async () => new Response("not JSON PRIVATE_SENTINEL")))).rejects.toBeInstanceOf(DecodeError);
  });
});
