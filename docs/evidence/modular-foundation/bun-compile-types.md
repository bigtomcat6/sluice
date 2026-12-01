# Bun compile type API evidence — T0 dependency follow-up

Retrieved/inspected 2026-10-05. No private code uploaded; no Context7 CLI commands or global installs used.

## Published dependency versions

`npm view @types/bun@1.3.14 version dependencies --json` returned version `1.3.14`, dependency `bun-types: 1.3.14`.
`npm view bun-types@1.3.14 version dependencies peerDependencies --json` returned version `1.3.14`, dependency `@types/node: *`, no React peer. npm emitted the existing user-config warning `Unknown user config "home"`; no user configuration was changed.

## Official docs excerpt

Source: https://bun.com/docs/bundler/executables (live docs, not a version-pinned runtime verification).

```ts
await Bun.build({
  entrypoints: ["./cli.ts"],
  compile: {
    outfile: "./mycli",
  },
});
```

The API reference declares `compile: boolean | Bun.Build.CompileTarget | CompileBuildOptions` and `CompileBuildOptions.target?: Bun.Build.CompileTarget`.

## Installed version-pinned declarations

Source: installed `bun-types@1.3.14/bun.d.ts`, lines 2594–2606 and 3019–3026:

```ts
namespace Build {
  type Architecture = "x64" | "arm64" | "aarch64";
  type Libc = "glibc" | "musl";
  type SIMD = "baseline" | "modern";
  type CompileTarget =
    | `bun-darwin-${Architecture}`
    | `bun-darwin-${Architecture}-${SIMD}`
    | `bun-linux-${Architecture}`
    | `bun-linux-${Architecture}-${Libc}`
    | `bun-linux-${Architecture}-${SIMD}`
    | `bun-linux-${Architecture}-${SIMD}-${Libc}`
    | `bun-windows-${Architecture}`
    | `bun-windows-x64-${SIMD}`;
}
// BuildConfig member:
compile?: boolean | Bun.Build.CompileTarget | CompileBuildOptions;
interface CompileBuildOptions {
  target?: Bun.Build.CompileTarget;
  execArgv?: string[];
  executablePath?: string;
  outfile?: string;
}
```

These declarations support compile, but do not accept arbitrary strings as compile targets. This matches the fresh TS2322 diagnostic after the dependency update. A dependency-only GREEN is not established.
