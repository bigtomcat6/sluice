import "./env"
import { test } from "bun:test"
import { leafTrapCount, networkState, writeEvidence } from "./env"

/**
 * Branches that have no safe public FullHost trigger in this harness. They are
 * recorded explicitly instead of being simulated with a fake context, private
 * service call or synthetic event content.
 */
test("record branches that are not proven by this FullHost harness", () => {
  const items = [
    {
      target: "d8.aux-primary-slot",
      reason:
        "No public FullHost seam invokes a managed auxiliary/title/generate/compaction request without a private service or a fake provider context. The shipped source unit suite covers observer.beforeSend(kind!=='primary') refusal and the primary slot not being consumed.",
    },
    {
      target: "d8.compaction",
      reason:
        "No public FullHost seam triggers a managed compaction request through the fixed session runner in this harness; source unit coverage exists, FullHost NOTPROVEN.",
    },
    {
      target: "d8.kv-fail",
      reason:
        "No public storage fault-injection seam. The real ctx.storage is used, but forcing a KV write failure would require changing the host/plugin boundary; source unit coverage exists, FullHost NOTPROVEN.",
    },
    {
      target: "d8.reload-cross-epoch-open-intent",
      reason:
        "The lifecycle test proves a reload rejects the old binding/old Native RPC epoch with zero upstream. Recovery of a persisted open intent across a new bridge epoch is covered by source units, but this FullHost run does not force a crash with an open intent.",
    },
    {
      target: "d8.multi-root-steer",
      reason:
        "The harness records the real steer/queue delivery option but did not reproduce two roots in one context batch deterministically; no FIFO guess was substituted. Source unit coverage of turn_ambiguous exists, FullHost NOTPROVEN.",
    },
    {
      target: "native.rust-process",
      reason:
        "native-rpc.test.ts uses a live Bun HTTP client against the shipped plugin and the shared tests/fixtures/managed-switch-rpc.json vectors. It does not execute the Rust Native process or prove Rust/Bun interoperability in the packaged app.",
    },
    {
      target: "history.current-root-proof-corrupt",
      reason:
        "Corrupting the proof of the currently active root/intent would require touching live inflight/currentRoot private state. There is no safe public FullHost seam; the resource owner's source unit suite must cover the fail-closed branch. It is not simulated with a private Service or a fake context.",
    },
    {
      target: "history.opaque-only-context-unavailable",
      reason:
        "No safe public FullHost seam stores an assistant state whose plaintext cannot be obtained (opaque-only) without fabricating a stored message or a fake context. The resource owner's source unit suite must cover the context_unavailable branch; it is not fabricated here.",
    },
    {
      target: "history.account-replacement-same-ref",
      reason:
        "The 2.4.2 public credential surface cannot replace the secret value under the same native connection id (create with an existing id is rejected; update changes only the label). FullHost covers the real store-locked refresh generation under the same connection ref; true account replacement under the same ref is NOTPROVEN.",
    },
    {
      target: "native.epoch.cas",
      reason:
        "C1 monotonic epoch/CAS behavior is covered by Rust unit tests in apps/gui/src-tauri/src/opencode/managed.rs; this harness did not run cargo test, so packaged Native epoch acceptance is NOTPROVEN.",
    },
    {
      target: "real.builtin-oauth",
      reason:
        "The three fixed method IDs are exercised through the public connect/complete/resolve API with a synthetic issuer; the real OpenAI built-in OAuth implementation was not used.",
    },
    {
      target: "real.eligibility-quota",
      reason: "No real account, eligibility or quota request was made.",
    },
    {
      target: "physical.gui",
      reason: "No physical keyboard/menu GUI acceptance was run.",
    },
    {
      target: "official.binary",
      reason: "No signed/notarized official binary was built or installed.",
    },
  ]
  writeEvidence("90-notproven.json", {
    result: "NOTPROVEN",
    required: false,
    target: "notproven.matrix",
    items,
    leafTraps: leafTrapCount(),
    network: networkState(),
  })
})
