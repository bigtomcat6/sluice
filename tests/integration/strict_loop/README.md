# Strict selection closed loop

Offline, repeatable proof that the shipped `opencode-strict-switch` plugin drives
the real Router Core and the real fixed OpenCode 2.2.5 session runner without an
installed OpenCode, real account, OAuth or paid traffic.

## Inputs

- `OPENCODE_PROBE_ROOT`: read-only probe tree containing `node_modules/`,
  `probe/`, `probe-v3/` and `probe-v4/preload.ts`. The fixed OpenCode source is
  linked by that tree's `node_modules`; nothing is copied into the product.
- `STRICT_LOOP_ORDERS` (optional): default `reverse forward`; `refusal` is also
  supported.
- `STRICT_LOOP_TMP` (optional): parent for the private temporary run root.
- `ROUTER_BIN` (optional): prebuilt wrapper binary. Otherwise `run.sh` builds
  `tests/integration/strict_loop/routerwrapper`, which supplies the synthetic
  privacy container and calls `app.RunWithPrivacyContainer`.

## Run

```sh
OPENCODE_PROBE_ROOT=/path/to/read-only-opencode-probe \
  sh tests/integration/strict_loop/run.sh
```

The script prints its run root. Each order writes `trace-<order>.json` with the
plugin-observed public events and the fake upstream wire. The trace includes
synthetic prompt bodies only; request headers are recorded as booleans and no
credential, capability or data token is written.

## What is real

- Real Go Router `serve` composition: data/control listeners, private temporary
  state, SQLite, strict authority, control pairing/selection/claim.
- Real OpenCode `PluginModule.load` and `Host.resolve` with the shipped plugin,
  real `PluginHooks` and the official Promise adapter.
- Real `SessionRunnerLLM`, `SessionExecution`, `SessionInbox`, SQLite,
  projector, tool loop and public prompt/context/http hooks.
- Fake loopback upstreams A/B and fake loopback client HTTP only.

## What it proves

- U1 tool turn freezes A; a queued U2 is admitted while A is paused; changing
  the pending selection to B does not retarget U1.
- Both orders produce upstream wire `A,A,B`; the U1 continuation reuses its
  handle and U2 claims a new one (two bindings, one released/one active).
- The real request body carries `include: []`/no prompt-cache key and the real
  assistant/tool replay shape.
- Missing selection refuses before any upstream send.
- The Router still requires the data client token and the plugin capability is
  never in a URL/body.

## Not proved

Installed OpenCode loader acceptance, the OpenCode desktop/CLI product UX,
subscription/OAuth runtime binding, paid traffic, and real cancellation/retry
behavior are separate layers.
