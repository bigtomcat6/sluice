# Mechanical rename: ModelRouter / Model Router -> Sluice

Run from inside a Git work tree, normally at the repository root:

```sh
python3 -B -m scripts.rename
```

`-B` is optional; it only avoids an untracked `__pycache__` in the work tree.

There are no options and no dry-run mode. The tool reads the current checkout,
does not call `git add`, `git commit`, `git reset` or any remote command, and is
idempotent: a second run on the renamed tree changes no bytes.

## What it changes

Only Git-tracked regular files are considered. It updates:

- path components: `cmd/model-router/**` -> `cmd/sluice/**`,
  `ModelRouter.xcodeproj` -> `Sluice.xcodeproj`, the shared scheme, and the
  `-gui` executable names;
- normal source, tests and current documentation:
  `ModelRouter` / `Model Router` -> `Sluice`, `model-router` /
  `modelrouter` / `model_router` -> `sluice`, `MODEL_ROUTER` -> `SLUICE`,
  `mr-candidate` -> `sluice-candidate`, and the old repository slug in
  current source paths;
- Go module/import paths, `-X` linker module paths, package names and lockfile
  names, so the renamed tree still compiles.

Binary files, tracked `node_modules` content, symlinks and `.git` internals are
left alone. Untracked files are left alone. Existing old and new paths are never
merged: if a destination already exists, the run stops before writing anything.

## What it deliberately protects

Semantic protection wins over coverage. The tool keeps exact values that are
part of an existing on-disk or on-the-wire contract:

- all `X-ModelRouter-*` / `x-modelrouter-*` headers, including
  `X-ModelRouter-Client`;
- HMAC / AAD / domain-separation literals such as
  `modelrouter/privacy-cache/v1`,
  `model-router/router/key-protection/aes-256-gcm-v1` and
  `model-router/guard-ort/artifact/v1`;
- OpenCode managed/strict provider IDs and bridge headers;
- WebView `localStorage` keys under `model-router:*`;
- the old `local.modelrouter.*` namespace, except for the product/release files
  that intentionally carry the bundle identifier (`local.sluice.gui`);
- old GitHub Actions/commit/release links in current documentation, so the tool
  does not fabricate links for runs that only exist in the old repository;
- `THIRD_PARTY_NOTICES.md`, whose reference repository, commit and product
  spelling are true attribution and must not be rewritten mechanically.

Files that implement compatibility or migration are excluded from automatic
product renames and are printed as `protected` for manual follow-up. This
includes the Keychain tuple and updater, the old/current OS directory names,
directory migration, build-identity compatibility, the bootstrap migration
diagnostics, historical OpenCode provider readers, and the release
fixture/runtime-manifest compatibility matrices. Protected Go files still get
their imports and `-X` module paths updated, so the tree builds; their semantic
literals remain old for the manual change.

Any unrecognized schema-like literal (`something/.../vN` or an unknown
`model-router:<key>:` stored key) makes the run fail closed with a path and line
number. Nothing is written in that case.

## Exit codes

| Code | Meaning |
| --- | --- |
| 0 | applied, or already renamed |
| 2 | not inside a Git work tree, or unsupported arguments |
| 3 | path conflict / case-insensitive collision; nothing written |
| 4 | unrecognized protected-looking literal; nothing written |
| 5 | filesystem write/rename failure after preflight |

The report lists every protected file, every path rename and every file whose
remaining old literals are intentionally kept. Only paths and reasons are
printed; file contents are never printed.

## After a run

Path renames are working-tree operations only. Stage the result before running
repository tests that read the Git index (the naming-residue test opens tracked
paths); otherwise the index still names the old files:

```sh
git add -A
python3 -m unittest discover -s scripts/rename/tests -p 'test_*.py' -v
```

The bundle identifier, Keychain service, OS data-directory names, updater
identity, historical OpenCode provider and migration posture are a coordinated
manual change, not something this mechanical tool decides. Treat the printed
`protected` list as the hand-written follow-up list.
