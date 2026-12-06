# Third-party notices

Task 17 offline acceptance tooling does not redistribute or download the
artifacts below. Synthetic fake-helper tests and rule-only benchmarks do not
verify the actual pinned archive's architecture, signature, permissions or
post-download runnability; these remain NOT_RUN, not release qualification.

This file covers source and modules incorporated into this project and the
protocol reference noted below.

## OpenCode managed provider companion

The GUI bundles a provider-only subset of the published `@opencode/ai@2.4.2`
and `@opencode/schema@2.4.2` packages. Their pinned tarball URLs and digests
are recorded in [`managed-provider-ai.json`](apps/gui/src-tauri/resources/opencode-managed-switch/managed-provider-ai.json).
The minified companion is generated with Bun 1.4.2 by
[`build-managed-provider-ai.mjs`](scripts/build-managed-provider-ai.mjs) and
uses OpenCode's Effect runtime rather than bundling another copy. Both packages
are MIT licensed; the [upstream license at v2.4.2](https://github.com/anomalyco/opencode/blob/v2.4.2/LICENSE)
is included verbatim as [`managed-provider-ai.LICENSE.txt`](apps/gui/src-tauri/resources/opencode-managed-switch/managed-provider-ai.LICENSE.txt).

## ModelRouter System One protocol reference

Reference repository: `github.com/bigtomcat6/model-router`

Reference commit: `52b8b4b3c2a40159547e4787de8442466c1c559b`

License: Apache-2.0, per the repository `LICENSE` at that commit. The native
System One wire facts and negative cases in `internal/protocol/system_one.go`
and `internal/protocol/system_one_test.go` were checked against the tracked
reference files `internal/protocol/systemone.go`,
`internal/protocol/systemone_test.go`, `internal/protocol/wirejson.go`,
`internal/protocol/usage.go`, `internal/protocol/protocol.go`,
`docs/protocol-conversion.md` and that repository's provider readiness note for
the decision protocol at that commit. No reference file is reproduced here:
this checkout implements a new strict native request and answer validator on
its existing `checkDocument` and raw JSON primitives. The reference's
gateway-variant/envelope conversions, confidence/likeliest helpers, variant
DTOs and streaming framework are not present. The synthetic fixtures use
neutral names and are not evidence of a live vendor, model or paid
compatibility check.

The reference commit's notices describe its System One wire facts as
cross-checked against Magpie (MIT) at commit
`14f6d10de086a4d0b74d4a82d16fa1fa6a30f543`, and state that no Magpie source
was copied. No Magpie System One source was consulted or copied for this
change; the Magpie entries below concern the separately incorporated privacy
implementation.

## Magpie

Reference repository: `github.com/yetone/magpie`

Reference commit: `4a33cf0a986e419b93d1bb10f161291faba4e134`

License: MIT. The complete license text is kept verbatim at
[`third_party/magpie/LICENSE`](third_party/magpie/LICENSE).

Per-file source mapping and local changes:

| Local file | Reference source | Local changes |
| --- | --- | --- |
| `internal/privacy/rules.go` | `internal/redact/redact.go`, `internal/redact/rules.go`, `internal/redact/ids.go` | Detection rules, validators, and identifier/decimal false-positive checks only. Results are `Candidate` byte spans under the immutable `Policy`; the value store, placeholders, masking/restore writer, plugin settings, Scrub caches, actions callbacks, and runtime state were not copied. Added deterministic source/overlap resolution and category descriptors. |
| `internal/privacy/personal.go` | `internal/redact/more.go`, `internal/redact/model.go`, `internal/redact/zhname.go` | Personal-data rules, model-result filters, and Chinese-name post-processing expressed as candidates under the immutable policy. No model runtime, global mappings, known-value store, or GUI code was copied. |
| `internal/privacy/custom.go` | `internal/redact/rules.go`, `internal/redact/redact.go` | User prefix/RE2 rules and words expressed as candidates. Compilation uses this package's already immutable, validated rules; no global rule/word cache or value store was copied. |
| `internal/privacy/known.go` | `internal/redact/known.go` | Standalone-boundary checks and a compact radix known-value index adapted to instance-scoped endpoint-session partitions and a frozen `Policy`. Removed process-global bucket/bit maps, the sent-known cache, global shape registry, and placeholder restoration. Returns every eligible overlapping `Candidate` span only. |
| `internal/privacy/json_walk.go` | `internal/redact/json.go` | Byte-range JSON string walker and string escaping adapted to decoded segmented paths, explicit path-scoped protocol protection, layered tool-argument JSON, and bounded final-output edits. The reference's global key exemption list, dot-joined paths, whole-body map pass, restore writer and response code were not copied. |
| `internal/privacy/shape.go` | `internal/redact/shape.go` | Deterministic form-preserving key generation with the reference's vendor heads, separators, length, and character classes. Uses the store's instance key and a separate `modelrouter/privacy-shape/v1` domain; rejects identical/colliding output and signals normal-placeholder fallback instead of touching a global value map. |
| `internal/privacy/restore.go` | `internal/redact/redact.go`, `internal/redact/shape.go`, `internal/redact/json.go` | Request-local placeholder and exact shape restoration only from the current `MappingLease`. Supports the reference's brace, case, and edge-space variants and inner arguments JSON escaping, bounded to the 32 MiB non-stream budget. Removed global value/kind/shape maps, session history, and arbitrary-text fuzzy matching. |
| `internal/privacy/restore_stream.go` | `internal/redact/writer.go` | Per-channel candidate-tail holding, finish-time release, and bounded chunked expansion for content, reasoning, and tool arguments. Removed the HTTP response wrapper, SSE event parsing, keepalive handling, and global placeholder counts; added the 128-channel, 256 KiB-tail, and per-channel inner-JSON state bounds. |
| `internal/privacy/pii/artifacts.go` | `internal/pii/pii.go` | Pinned model/helper URLs, sizes, checksums and the five-target table expressed as an immutable path-free assembly. Removed the global settings/cache/status state; added the parent DTO projection and explicit unsupported target behavior. |
| `internal/privacy/pii/fetch.go` | `internal/pii/fetch.go` | Range/resume, short-body replacement, stall handling and digest verification adapted to the private state directory. Added strict `Content-Range`, response-header deadline, a bounded HTTPS-only credential-free redirect chain, cookie/credential isolation and fixed error codes; no `appdir` or package-global download state. |
| `internal/privacy/pii/install.go` | `internal/pii/fetch.go`, `internal/pii/pii.go` | Ordered install, private ZIP extraction, atomic publication, full-byte verification and a generation-bound single-use launch credential. Removed old-tag upgrade and process supervision (Task 8 owns those); added the shared operation lock and archive-member-derived executable digest. |
| `internal/privacy/pii/protocol.go` | `internal/pii/serve.go`, `native/privacy-filter/pf-serve.cpp` | Little-endian batch/response reader and writer with the reference's hello line, restricted to non-streaming single-shot reads. Added the 64 KiB hello bound, 32 MiB response bound, 200,000-span bound, finite-score and known-label checks, UTF-8 rune-boundary validation, and a per-request error projection that discards helper wording. No cache, LRU, queue or settings state was copied. |
| `internal/privacy/pii/process.go`, `process_env_unix.go`, `process_env_windows.go` | `internal/pii/serve.go` | One supervised helper start per call, with an explicit environment allowlist and the fixed `GGML_METAL_NO_RESIDENCY=1`/CPU `PF_DEVICE=cpu` values, a bounded stderr tail and joined pipes/Wait. The reference's candidate list, GPU→CPU fallback, retry backoff, idle timer, request-turn serialization and global state are not copied; Task 9 owns fallback and scheduling. |
| `internal/privacy/pii/protocol_test.go`, `process_test.go`, `testdata/fake_helper.go` | `internal/pii/serve_test.go`, `internal/pii/main_test.go` | Synthetic protocol/lifecycle fixtures rebuilt from a compiled test-local fake helper speaking the documented protocol. The reference's path-override installer and package-global fake state were replaced by a real test-local installer archive and installer-issued credential. |
| `internal/privacy/pii/artifacts_test.go`, `fetch_test.go`, `install_test.go` | `internal/pii/fetch_test.go`, `internal/pii/main_test.go` | Synthetic local HTTP/archive fixtures adapted to explicit per-test installers, private temp state, credential/identity failures, disk-full and credential-leak assertions. |
| `internal/privacy/pii/scheduler.go` | `internal/pii/find.go`, `internal/pii/serve.go` | Explicit bounded request/preview queue with FIFO within one priority, request-before-preview selection, measured claim-time wait, the reference's 12 KiB joined-chunk plan and per-text span mapping, and the fixed idle unload/crash backoff. The reference's package-global turn channel, unbounded cache, and error text were not copied. |
| `internal/privacy/pii/cache.go` | `internal/pii/find.go`, `internal/pii/cache.go` | 20,000-entry / 32 MiB LRU of position and label only, keyed by an independent `modelrouter/privacy-cache/v1` HMAC over the derived key plus the artifact and detector identities. Added a generation fence with a single disk owner, in-memory and on-disk clearing under `ResetCache`, strict UTF-8/range fit checks, and a private 0600 atomic file. The reference's global plain-SHA keys, package-global cache, delayed timer write, and unchecked file reader were not copied. |
| `internal/privacy/pii/backend.go` | `internal/pii/serve.go`, `internal/pii/pii.go` | Single-owner model manager: one worker, one helper, the production GPU-to-CPU decision with one CPU retry, a fresh installer credential per start, fixed crash backoff, idle unload and joined shutdown. The reference's process-global state, text-bearing errors, candidate list and upgrade path were not copied; every failure is a fixed code. |
| `internal/privacy/pii/scheduler_test.go`, `cache_test.go`, `backend_test.go` | `internal/pii/turn_test.go`, `internal/pii/serve_test.go` | Fixtures rebuilt as state-driven synthetic helpers: a build-time gate file, a protocol counter of batch counts and byte lengths only, and a compiled fake helper installed through the real installer. The reference's package globals and path overrides were replaced by per-test fixtures; no assertion composes a fallback by hand. |

The reference repository's MIT license follows:

```text
MIT License

Copyright (c) 2026 yetone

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
```

## Privacy Filter artifacts and native build

The installer in `internal/privacy/pii` pins the following approved artifacts.
They are downloaded only after an explicit user operation and are not bundled
with this repository or its tests.

| Artifact | Fixed source | Size / digest | License | Local handling |
| --- | --- | --- | --- | --- |
| Privacy Filter q8 GGUF | [LocalAI revision `935d86882f4b5dc6e0eef05aae48ae5ba0a82a7a`](https://huggingface.co/LocalAI-io/privacy-filter-GGUF/tree/935d86882f4b5dc6e0eef05aae48ae5ba0a82a7a) | `1637572192` bytes, SHA-256 `80efc1803eda7c095a79741d2008c07e2e0a57b01bac8825fbeb448fd097998c` | Apache-2.0; model card [openai/privacy-filter](https://huggingface.co/openai/privacy-filter) | Downloaded to the private model cache, 0600, full SHA checked. Not redistributed here. |
| `pf-serve` helper archives | Magpie `pf-v2` release, target table in `internal/privacy/pii/artifacts.go` | Per-target SHA-256 in that table; compressed download bounded at 64 MiB | MIT (Magpie); the archive carries `LICENSE-privacy-filter.cpp` (Apache-2.0) and `LICENSE-ggml` (MIT) | Downloaded to the private model cache, 0600 archive; members extracted 0600, executables 0700. The license members are required. |

Native build materials under `native/privacy-filter/` are reproduced from Magpie
commit `4a33cf0a986e419b93d1bb10f161291faba4e134` (MIT, full license above).
They are source/build inputs only; this task did not fetch, patch or build the
upstream project.

| Local file | Reference source | Local changes |
| --- | --- | --- |
| `native/privacy-filter/CMakeLists.txt` | `native/privacy-filter/CMakeLists.txt` | Verbatim. |
| `native/privacy-filter/build.sh` | `native/privacy-filter/build.sh` | Verbatim. Pins `privacy-filter.cpp` commit `735a6c28607ee82afc3a670383f41b55266a3b9a`, Vulkan SDK `1.4.309`, SPIR-V `vulkan-sdk-1.4.309.0`, and the LunarG Linux SDK digest `616a25a9d8b33336e83957f97ca273b8e95461649723354300d02c26ae52a1f6`; it does not use a mutable `latest`. |
| `native/privacy-filter/pf-serve.cpp` | `native/privacy-filter/pf-serve.cpp` | Verbatim. The helper's stdin/stdout protocol is implemented in this project's Task 8, not copied from the reference runtime. |
| `native/privacy-filter/mingw.cmake` | `native/privacy-filter/mingw.cmake` | Verbatim. |
| `native/privacy-filter/patches/weights-once.patch` | same path | Verbatim. |
| `native/privacy-filter/patches/ner-cstdint.patch` | same path | Verbatim. |
| `native/privacy-filter/patches/ggml-mingw-throttling.patch` | same path | Verbatim. |

The pinned `privacy-filter.cpp` source is Apache-2.0 and its `ggml` submodule is
MIT; `build.sh` copies each upstream `LICENSE` into the produced archive, and
the installer requires both members. Vulkan-Headers and Vulkan-Loader are
Apache-2.0 and SPIR-V Headers is MIT; they are build-time inputs fetched at the
fixed tags above and are not redistributed by this repository.

## AstrLink Guard: Magpie port and model artifacts

Reference repository: `github.com/yetone/magpie`

Reference commit: `ef997d186c679d33bad487a29aceae96fc874c31`

License: MIT, the same text kept verbatim at
[`third_party/magpie/LICENSE`](third_party/magpie/LICENSE); that file was
unchanged between commit `4a33cf0a986e419b93d1bb10f161291faba4e134` and this
commit.

AstrLink Guard is the second local detector: a CPU-only int8 token classifier
run in this process by pure Go, with no cgo, no helper process and no GPU or
ANE path. The port removes the CoreML backend, the embeddings network and the
reference's application-level installers, state and turn/queue plumbing; this
project's existing installer, queue, cache and lifecycle own those concerns.

| Local file | Reference source | Local changes |
| --- | --- | --- |
| `internal/privacy/pii/guard/guard.go` | `internal/pii/guard/guard.go` | Model loading from verified bytes (`LoadBytes`), the BIO decoder, the token windows and their overlap, the `Cores` bound and panic carriage kept. Added `FindContext` cancellation between windows. Removed path-based production loading, the CoreML `logits` selection and the reference's `Backend` device reporting. |
| `internal/privacy/pii/guard/tokenizer.go` | `internal/pii/guard/tokenizer.go` | Verbatim tokenizer (SentencePiece precompiled normalization, Metaspace, Unigram Viterbi, special tokens, grapheme offsets) except for taking the tokenizer JSON as bytes from the caller instead of a path, so the parsed bytes are the verified ones. |
| `internal/privacy/pii/guard/bert.go` | `internal/pii/guard/bert.go` | The same CPU forward pass and weight layout; the network is built by `loadNetBytes(onnx, external)` from two byte slices. Added a sidecar byte-length check against the ONNX file's own external-data declaration. Removed the CoreML route and its fallback. |
| `internal/privacy/pii/guard/onnx.go` | `internal/pii/guard/onnx.go` | Initializer-only protobuf reader. Hardened: external data is never opened from a path — only the pinned `model_int8.onnx_data` name is accepted, and a `data_location=1` tensor without a location, any other location, a negative offset/length or an out-of-range span is refused. |
| `internal/privacy/pii/guard/kernel.go`, `kernel_amd64.go`, `kernel_amd64.s`, `kernel_arm64.go`, `kernel_arm64.s` | same paths | Verbatim kernels and their Go fallbacks, with the package-local names kept. No CoreML or cgo changes. |
| `internal/privacy/pii/guard/guard_test.go`, `kernel_test.go`, `testdata/tokens.json` | `internal/pii/guard/guard_test.go`, `tokenizer_test.go`, `kernel_test.go`, `testdata/tokens.json` | Reduced to the cases that need no model bytes (decoder, malformed-byte normalization, kernel parity against the Go fallback, `Cores`, malformed ONNX/sidecar refusal), plus `testdata/tokens.json` copied verbatim for the opt-in tokenizer check. |
| `internal/privacy/pii/guard/guard_assets_test.go` | `internal/pii/guard/guard_test.go`, `kernel_amd64_test.go` | Model-dependent tests behind an explicit `MODELROUTER_ASTRLINK_GUARD` directory: tokenizer against Hugging Face's output, synthetic span fixtures, malformed-byte text, window-equivalence and `FindContext` cancellation. |
| `internal/privacy/pii/guard_assets.go` | `internal/pii/astrlink.go` | The revision, base URL and the three pinned sizes/digests re-expressed as an immutable manifest with a deterministic all-file digest, path projection and a support gate. No folder-per-revision cache root, no `appdir`, no old-revision cleanup. |
| `internal/privacy/pii/guard_install.go` | `internal/pii/astrlink.go`, `internal/pii/fetch.go` | The reference's three-file fetch-and-digest loop adapted to this package's resumable `.part` transfer, platform-private files and generation-bound credential. Added full-set re-digest before publish, exact-size re-check after publish, and hashing of the exact bytes handed to the parser. |
| `internal/privacy/pii/guard_backend.go`, `guard_classify.go` | `internal/pii/astrlink.go` (label map, `MinScore`, idle/backoff state) | One manager in this package's existing shape: the shared bounded queue implementation, isolated detection cache, one in-process model, fixed crash backoff, idle unload, joined shutdown and label mapping. The raw `ip_address` label maps to the engine's `private_url` label. |

The model itself is not Magpie code and is not redistributed here.

### AstrLink Guard model

| Artifact | Fixed source | Size / digest | License | Local handling |
| --- | --- | --- | --- | --- |
| `model_int8.onnx` | [QuantumNous/astrlink-guard revision `7216b6a3b897ef903d4b1ba367ae6fb95b0fa5e4`](https://huggingface.co/QuantumNous/astrlink-guard/tree/7216b6a3b897ef903d4b1ba367ae6fb95b0fa5e4) `int8/model_int8.onnx` | `330781` bytes, SHA-256 `0a070d3113615e33ba3b84d6bd486f663a377c04c4b056e7381732179f51832a` | Apache-2.0 (publisher repository) | Downloaded only after an explicit user operation; private files (0600 on Unix, a private DACL on Windows), full SHA checked before parse. Not redistributed here. |
| `model_int8.onnx_data` | same revision, `int8/model_int8.onnx_data` | `37124608` bytes, SHA-256 `0ba34216ceead01e0ae2dfd8e46d52b67e7aee80b04f722d9b758613a91c0067` | Apache-2.0 | Same handling; supplied to the ONNX reader as bytes and never opened from a path. |
| `tokenizer.json` | same revision, `int8/tokenizer.json` | `1502881` bytes, SHA-256 `0cf3b235ef125658015a6c8026a5fe6f28088bf825101a990ec18a10200feef4` | Apache-2.0 | Same handling; parsed from the verified bytes. |

The manifest digest reported as the model identity is SHA-256 over the detector
version and each file's name, size and digest, so a policy bound to it changes
whenever any pinned byte or file-set entry changes.

## github.com/clipperhouse/uax29/v2

Module: `github.com/clipperhouse/uax29/v2 v2.5.0`

Used package: `github.com/clipperhouse/uax29/v2/graphemes` (the tokenizer's
grapheme iteration, with its indirect dependency `github.com/clipperhouse/stringish
v0.1.1`; both are MIT by the same author).

License: MIT. Both modules use the following text, with the copyright dates
shown below:

```text
MIT License

uax29: Copyright (c) 2020 Matt Sherman
stringish: Copyright (c) 2025 Matt Sherman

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
```

## golang.org/x/sys

Module: `golang.org/x/sys v0.47.0`

Used package: `golang.org/x/sys/cpu`, the CPU feature detection the guard's
assembly kernels select on. It is now a direct dependency of the guard package.

License: BSD 3-Clause, the same text as `golang.org/x/net` below
(`Copyright 2009 The Go Authors`); the complete license text there covers this
module too.

## golang.org/x/net

Module: `golang.org/x/net v0.56.0`

Used package: `golang.org/x/net/publicsuffix`

License: BSD 3-Clause. The module's complete license text follows:

```text
Copyright 2009 The Go Authors.

Redistribution and use in source and binary forms, with or without
modification, are permitted provided that the following conditions are
met:

   * Redistributions of source code must retain the above copyright
notice, this list of conditions and the following disclaimer.
   * Redistributions in binary form must reproduce the above
copyright notice, this list of conditions and the following disclaimer
in the documentation and/or other materials provided with the
distribution.
   * Neither the name of Google LLC nor the names of its
contributors may be used to endorse or promote products derived from
this software without specific prior written permission.

THIS SOFTWARE IS PROVIDED BY THE COPYRIGHT HOLDERS AND CONTRIBUTORS
"AS IS" AND ANY EXPRESS OR IMPLIED WARRANTIES, INCLUDING, BUT NOT
LIMITED TO, THE IMPLIED WARRANTIES OF MERCHANTABILITY AND FITNESS FOR
A PARTICULAR PURPOSE ARE DISCLAIMED. IN NO EVENT SHALL THE COPYRIGHT
OWNER OR CONTRIBUTORS BE LIABLE FOR ANY DIRECT, INDIRECT, INCIDENTAL,
SPECIAL, EXEMPLARY, OR CONSEQUENTIAL DAMAGES (INCLUDING, BUT NOT
LIMITED TO, PROCUREMENT OF SUBSTITUTE GOODS OR SERVICES; LOSS OF USE,
DATA, OR PROFITS; OR BUSINESS INTERRUPTION) HOWEVER CAUSED AND ON ANY
THEORY OF LIABILITY, WHETHER IN CONTRACT, STRICT LIABILITY, OR TORT
(INCLUDING NEGLIGENCE OR OTHERWISE) ARISING IN ANY WAY OUT OF THE USE
OF THIS SOFTWARE, EVEN IF ADVISED OF THE POSSIBILITY OF SUCH DAMAGE.
```

## Tabler Icons

Reference repository: `github.com/tabler/tabler-icons`

Version: `3.52.0` (`@tabler/icons`, outline set).

License: MIT. The path data in `apps/gui/src/components/LiveIcon.vue` for
`bolt`, `align-left`, `database`, `messages`, `eye`, `player-play`,
`player-pause`, `arrow-bar-to-up`, `box`, `hourglass` and `clock` is copied
verbatim from the corresponding `icons/outline/<name>.svg` files at that
version, fetched from `https://unpkg.com/@tabler/icons@3.52.0/`. The upstream
`stroke="none"` placeholder path is omitted; no other change was made.

The upstream complete license text follows:

```text
MIT License

Copyright (c) 2020-2026 Paweł Kuna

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
```
