# Release matrix — native pre-RC packages

**Current D24 Product Candidate C:** `171e34b1cd49f8283fa02cdad44920bd5b050926` (`integration/d24-pre-t18-closure`, version `0.1.0`).
**Docs Closure SHA:** the closure commit is identified in the review handoff / new draft PR body after the docs-only commit (a commit cannot contain its own SHA).
**Current state:** the three native `0.1.0` preview packages built from `C` passed the release-packages matrix — a **bounded native preview**, **not** a Release Candidate, released artifact or production-ready build. The historical package evidence is not included in this repository; the table below records the archive hashes and tested operating systems.

| Target | Channel | Maturity | Native status (exact tested OS) | Runtime required | Current inner archive SHA-256 |
| --- | --- | --- | --- | --- | --- |
| macOS arm64 | `primary` | `PASS` | `PASS` — macOS 14.8.9 (Build 23J631) | no | `c0d1b1216ce8956662f667551051b277949709b617a9fa041d2b9be54a9b7791` |
| Linux amd64 (glibc) | `preview` | `PASS` | `PASS` — Ubuntu 24.04.5 LTS / glibc 2.39 | no | `4fc6d36a233d15a327f3207c16d42a5ff350e49a5cddd5d7591bcf91842bc419` |
| Windows amd64 | `preview` | `PASS` | `PASS` — Windows Server 2025 Datacenter 10.0.26100 | no | `7e92ae2fd8210e35005a11911e1ce388801ee584854684d30efb2e3b86449cbc` |

The current packages come from release-packages run `36688454665` at the frozen candidate `C`. That workflow does **not** run the H4 Windows console/Job regressions; those were proven in the same-`C` push verify run `36687339392`. Download hashes and embedded manifest OS values are summarized in the table above.

## Historical pre-D24 matrix (retained)

**Historical Product Candidate SHA:** `84d33bbc70ce2214d6af19d8cb3eb53869476a92` (historical pre-D24 candidate).
**Historical state:** `READY_FOR_T18_AUTHORIZATION` for the historical `84d33bb` package only (not a Release Candidate, released artifact or production-ready build).

The three uploaded `0.1.0` packages in release-packages run `35816332507` passed the complete historical native matrix. The tested final archive hashes and exact OS builds are summarized in the table below. A workflow definition or cross-compile alone cannot establish native `PASS`.

| Target | Channel | Maturity | Native status | Runtime required | Final archive SHA-256 |
| --- | --- | --- | --- | --- | --- |
| macOS arm64 | `primary` | `PASS` | `PASS` — macOS 14.8.9 (Build 23J631) | no | `84afce362ed75cb4664fc7081d725f805601bff21e457acacb6876e8ceffbdb9` |
| Linux amd64 (glibc) | `preview` | `PASS` | `PASS` — Ubuntu 24.04.5 LTS / glibc 2.39 | no | `7f89800666ebfccc20a62088c0d81e74c79793534e7348b1b75c1741183b6811` |
| Windows amd64 | `preview` | `PASS` | `PASS` — Windows Server 2025 Datacenter 10.0.26100 | no | `d87c787686ba61feeb533c12d15c900ff1d5ebd1f6effd784d3b1ac1ae143e00` |

Windows full package frame/restoration: **PASS** on the provisional and rewritten final ZIP, including actual product frame, native OpenTUI load, zero TUI exit, private-console modes/main-buffer/cursor restoration, authenticated control connected, Core health after TUI exit, and clean Core shutdown. No older Windows version, Linux distro/glibc, or macOS version is asserted as tested. Musl is never built or supported.

Historical local macOS artifact `ff2c9bee36193ff619086e99d0fb6918c1d74eb8b87d29fc60042a0267e69415` is `SUPERSEDED_LOCAL_EVIDENCE`; failed run `35694155630` is `SUPERSEDED_FAILED_PACKAGE_RUN`. Neither qualifies as current matrix evidence.

The packages remain unsigned and unnotarized, without a service installer or auto-start; a modern terminal (80×24 minimum) is needed for the TUI. `q` never stops Core. Paid/live provider gates, T18 and the Human Pilot remain separate and incomplete.

## Cross-compile vs native

- `scripts/build` refuses any target whose OS/arch does not equal the host
  (`pkgbuild.RequireHostTarget`) and produces only a full native staging build.
  There is **no Core-only cross-compile command** in this MVP, so a host native
  library can never be silently embedded into another target's binary.
- The standalone TUI is only produced when the exact target native package
  (`@opentui/core-<suffix>`) is installed. `scripts/build-tui.ts` fails closed
  otherwise.
- `scripts/package` also refuses to package a staged build whose target does not
  equal the host, binds the staged Bun compile target, native package and native
  library name to the manifest target, and refuses a manifest whose `maturity`
  is `PASS` unless `tested_native` is true and the exact `tested_os` is recorded.
  No workflow, test or document may override this.
