// Command verify is the T16 test-entry orchestrator. It is a thin, stdlib-only
// dispatcher over explicit, independent entries. It never hides a slow or paid
// path behind a generic "all": every entry is named, every command is printed
// with its elapsed duration, and the exit status is propagated.
//
// Entries:
//
//	fast         internal Go tests (internal/app and internal/supervisor sharded) plus the Bun (>= pkgbuild.MinimumBunVersion) pure TUI tests
//	integration  the unfiltered offline configured Core fault/security suite and compatibility corpus
//	race         internal packages plus the integration concurrency/lifecycle allowlist under the
//	             native race toolchain; --list-units/--unit expose the same coverage as
//	             independently runnable, already-go-listed selections
//	fuzz         named bounded SSE/identity/JSON fuzz campaigns (manual/nightly)
//	platform     platform/permission Go tests; native TUI packaging is T17
//	live         hard-gated paid probe; requires --allow-live AND ROUTER_ALLOW_LIVE=1
//
// No entry other than live can ever contact a provider, and live is never part
// of any CI/default path.
package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"sluice/scripts/pkgbuild"
)

const liveGateEnv = "ROUTER_ALLOW_LIVE"

// tests/integration, internal/app and internal/supervisor have no t.Parallel
// (many tests use t.Setenv), so their entries split top-level tests across this
// many concurrent test processes instead. Each environment variable overrides
// its default; 1 runs the original single-package or single-tree command for
// local diagnosis.
const (
	defaultIntegrationShards = 3
	integrationShardsEnv     = "ROUTER_INTEGRATION_SHARDS"
	// internal/app runs concurrently with every other ./internal/... package.
	// It owns the fast critical path, so it gets a separate override rather
	// than changing the integration suite's shard count as a side effect.
	defaultInternalAppShards = 3
	internalAppShardsEnv     = "ROUTER_INTERNAL_APP_SHARDS"
	// internal/supervisor also has no t.Parallel and launches real Core
	// subprocesses. It outgrew the former whole-package timeout in release
	// regression, so fast shards it like internal/app instead of leaving it in
	// the aggregate. Five shards stay for per-shard headroom, but they run as
	// their own sequential step after the app/aggregate group instead of beside
	// it: compared with the earlier three-shard profile's 903s, five shards in
	// that group raised the summed supervisor process time to 1,203s and
	// stretched real-process tests from 131s to 206s with a 309s shard maximum,
	// despite a predicted 231s maximum. Isolation can lengthen fast's total
	// wall time, but keeps every shard process inside the unchanged 10m
	// test-binary bound. The override is separate so either package can be
	// diagnosed without changing the other's shard count.
	defaultInternalSupervisorShards = 5
	internalSupervisorShardsEnv     = "ROUTER_INTERNAL_SUPERVISOR_SHARDS"
	// shardPortsEnv hands every shard process its own "lo-hi" loopback port
	// window (tests/integration/loopback_ports_test.go reads it). The windows
	// split [shardPortBase, shardPortBase+shardPortSpan), which sits below the
	// Linux (32768+) and macOS (49152+) ephemeral ranges, so a port one shard
	// probes and releases for its Core cannot be taken by another shard first.
	shardPortsEnv = "ROUTER_TEST_SHARD_PORTS"
	shardPortBase = 20000
	shardPortSpan = 8000
	// integrationShardTimeout bounds each integration shard's test process. The
	// outer integration job keeps its 30-minute limit; 20m leaves room for a
	// CPU-restricted host after the former 10m Go default expired mid-suite.
	integrationShardTimeout = "20m"
	// defaultGoTestTimeout is `go test`'s own default. The sharded internal/app
	// and internal/supervisor steps use it (or the GOFLAGS -timeout they inherit)
	// instead of the integration bound, so sharding does not silently relax or
	// shorten the former whole-package timeout.
	defaultGoTestTimeout = "10m"
	// fastGoGroup marks consecutive fast steps that must run concurrently. The
	// sharded internal/app processes and the aggregate run of every other
	// internal package overlap. The sharded internal/supervisor step stays out
	// of the group and runs as its own sequential step afterwards, so its
	// real-Core processes do not compete with them; the Bun step stays
	// sequential after every Go phase.
	fastGoGroup = "fast-go-internal"
)

// bunTestTimeoutEnv is an opt-in per-test timeout for the Bun TUI step, in
// milliseconds. Bun has no environment override for `bun test --timeout`, so
// the verifier forwards this value explicitly. Only CI's fast entry sets it
// (slow shared runners); local and release `fast` runs leave it empty and keep
// Bun's 5s default.
const bunTestTimeoutEnv = "ROUTER_BUN_TEST_TIMEOUT_MS"

// The capacity test is the only internal test that gets its own instrumented
// process in both the default race entry and the per-unit enumeration.
const capacityTest = "TestHotSnapshotProducerTruncatesToBounds"

const (
	raceCapacityUnitID     = "snapshot-capacity"
	raceCapacityPackage    = "./internal/app"
	raceInternalPattern    = "./internal/..."
	raceInternalTimeout    = "90m"
	raceIntegrationUnitID  = "tests/integration"
	raceIntegrationPackage = "./tests/integration"
	// The four-test integration allowlist measures about 10s locally under
	// -race; 20m is ample room for slower CI hosts while still bounding a hung
	// lifecycle wait far inside the nightly race step.
	raceIntegrationTimeout = "20m"
)

// raceIntegrationTests is the complete integration selection under race. It
// contains only focused tests that exercise a real concurrency or lifecycle
// path and whose every wait is a waitBudget guard: none asserts a fixed
// wall-clock budget or a real rate window under instrumentation. Cases with a
// non-scaled timing assertion and broad whole-suite cases stay in the ordinary
// integration entry. Renaming one of these tests must also update this list;
// the verifier unit tests check both the exact pattern and that every named
// test still exists.
var raceIntegrationTests = []string{
	"TestC2HTTPConcurrentPutAndModelConflict",
	"TestHistoryConcurrentReadersAndWriters",
	"TestHotConcurrentNewTurnsAndEndpointIsolation",
	"TestJoinWaitsForCoreBeforeRestoreAndUnlock",
}

// raceIntegrationPattern anchors the allowlist to exact top-level test names.
// Without both anchors a new or renamed test could match as a prefix or
// substring and silently join the race phase.
func raceIntegrationPattern() string {
	return "^(" + strings.Join(raceIntegrationTests, "|") + ")$"
}

type cliConfig struct {
	entry     string
	allowLive bool
	listUnits bool
	unit      string
	unitSet   bool
	help      bool
}

// parseArgs accepts the entry anywhere among the flags so the documented
// `verify race --list-units` and `verify race --unit <id>` forms work without a
// second entry name. It is pure so the CLI contract stays testable.
func parseArgs(args []string) (cliConfig, error) {
	var cfg cliConfig
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "--allow-live" || arg == "-allow-live":
			cfg.allowLive = true
		case strings.HasPrefix(arg, "--allow-live=") || strings.HasPrefix(arg, "-allow-live="):
			value := arg[strings.Index(arg, "=")+1:]
			parsed, err := strconv.ParseBool(value)
			if err != nil {
				return cliConfig{}, fmt.Errorf("invalid --allow-live value %q", value)
			}
			cfg.allowLive = parsed
		case arg == "--list-units" || arg == "-list-units":
			cfg.listUnits = true
		case arg == "--unit" || arg == "-unit":
			if i+1 >= len(args) {
				return cliConfig{}, fmt.Errorf("--unit requires an id")
			}
			i++
			cfg.unit = args[i]
			cfg.unitSet = true
		case strings.HasPrefix(arg, "--unit=") || strings.HasPrefix(arg, "-unit="):
			cfg.unit = arg[strings.Index(arg, "=")+1:]
			cfg.unitSet = true
		case arg == "-h" || arg == "--help" || arg == "-help":
			cfg.help = true
		case strings.HasPrefix(arg, "-"):
			return cliConfig{}, fmt.Errorf("unknown flag %q", arg)
		default:
			if cfg.entry != "" {
				return cliConfig{}, fmt.Errorf("expected one entry, got %q and %q", cfg.entry, arg)
			}
			cfg.entry = arg
		}
	}
	if cfg.listUnits && cfg.unitSet {
		return cliConfig{}, fmt.Errorf("--list-units and --unit are mutually exclusive")
	}
	if cfg.unitSet && cfg.unit == "" {
		return cliConfig{}, fmt.Errorf("--unit requires a non-empty id")
	}
	if cfg.listUnits || cfg.unitSet {
		if cfg.entry == "" {
			cfg.entry = "race"
		}
		if cfg.entry != "race" {
			return cliConfig{}, fmt.Errorf("--list-units and --unit only apply to the race entry")
		}
	}
	return cfg, nil
}

// raceUnit is one independently runnable selection of the race entry. Its JSON
// form is the fixed Python-facing inventory: only id and package are exported.
type raceUnit struct {
	ID      string `json:"id"`
	Package string `json:"package"`
	args    []string
}

type step struct {
	name   string
	dir    string
	args   []string
	env    []string
	notRun string // non-empty prints NOT_RUN and skips the step
	// required marks a step whose absence must fail the whole entry. A required
	// NOT_RUN never yields entry success and never prints OK.
	required bool
	// shards > 1 runs a `go test <one package> <flags>` step as that many
	// concurrent test processes over disjoint sets of top-level tests.
	shards int
	// shardEnv is the environment variable that overrides shards. It is also
	// named in the validation error so a bad value points at the right knob.
	shardEnv string
	// shardTimeout bounds each shard's test binary. Empty means keep go test's
	// own default or the GOFLAGS -timeout the former package command used.
	shardTimeout string
	// shardPorts gives each shard its disjoint loopback window. Only packages
	// whose tests read ROUTER_TEST_SHARD_PORTS opt in; unused environment in
	// other packages is ambiguous and hides whether isolation is real.
	shardPorts bool
	// excludePackages removes module-relative packages from the package
	// pattern before running. It keeps the printed and executed command on one
	// explicit package list, so internal/app cannot also run in the aggregate.
	excludePackages []string
	// inheritGoFlags forwards GOFLAGS run-only flags (-shuffle, -failfast, -short,
	// -fullpath, -parallel, -v) to the shard binary. Only fast's sharded
	// internal/app step sets this; integration/race keep their original behavior
	// (no GOFLAGS passthrough, explicit timeout and port windows).
	inheritGoFlags bool
	// group joins consecutive runnable steps that must run at the same time.
	// Their output is buffered per step and printed with a heading afterwards;
	// the entry still fails if either fails.
	group string
}

func main() {
	cfg, err := parseArgs(os.Args[1:])
	if err != nil {
		fmt.Fprintf(os.Stderr, "verify: %v\n", err)
		usage()
		os.Exit(2)
	}
	if cfg.help {
		usage()
		return
	}
	if cfg.listUnits {
		os.Exit(listRaceUnits())
	}
	if cfg.unitSet {
		os.Exit(runRaceUnit(cfg.unit))
	}
	entry := cfg.entry
	if entry == "" {
		usage()
		os.Exit(2)
	}
	if entry == "selftest" {
		if err := selfCheck(); err != nil {
			fmt.Fprintf(os.Stderr, "verify: selftest failed: %v\n", err)
			os.Exit(1)
		}
		fmt.Println("selftest OK")
		return
	}
	steps, ok := stepsFor(entry, cfg.allowLive)
	if !ok {
		fmt.Fprintf(os.Stderr, "verify: unknown entry %q\n", entry)
		usage()
		os.Exit(2)
	}
	steps = fastSteps(steps)

	fmt.Printf("verify: entry=%s go=%s bun=%s\n", entry, runtime.Version(), bunBinary())

	// A required step that cannot run fails the entry closed before any step is
	// executed, so a mismatched runtime can never be hidden behind a green run.
	if reason, missing := requiredNotRun(steps); missing {
		for _, s := range steps {
			if s.notRun != "" {
				fmt.Printf("NOT_RUN %s: %s\n", s.name, s.notRun)
			}
		}
		fmt.Printf("verify: entry=%s NOT_RUN: required step unavailable: %s\n", entry, reason)
		os.Exit(1)
	}

	ranAny := false
	overall := 0
	for i := 0; i < len(steps); {
		s := steps[i]
		if s.notRun != "" {
			fmt.Printf("NOT_RUN %s: %s\n", s.name, s.notRun)
			i++
			continue
		}
		ranAny = true
		if s.group == "" {
			i++
			if err := executeStep(s); err != nil {
				overall = 1
				break
			}
			continue
		}
		// Consecutive steps in the same group (the sharded app and aggregate
		// fast Go steps) run concurrently. Stop selecting further steps only
		// after the whole group reports, so one failure does not hide its
		// sibling's result.
		end := i + 1
		for end < len(steps) && steps[end].group == s.group && steps[end].notRun == "" {
			end++
		}
		err := executeConcurrentGroup(os.Stdout, steps[i:end])
		i = end
		if err != nil {
			overall = 1
			break
		}
	}
	outcome := classifyEntry(ranAny, overall != 0)
	switch outcome {
	case entryFail:
		fmt.Printf("verify: entry=%s FAIL\n", entry)
	case entryOK:
		fmt.Printf("verify: entry=%s OK\n", entry)
	default:
		// Every step was an optional NOT_RUN; this is never a PASS and the
		// entry fails closed.
		fmt.Printf("verify: entry=%s NOT_RUN: no runnable steps\n", entry)
	}
	os.Exit(outcome.exitCode())
}

// executeStep runs one step and prints its command, result and duration. The
// error is the command's own failure, not a formatting/setup error.
func executeStep(s step) error {
	return executeStepTo(os.Stdout, os.Stderr, s)
}

// executeStepTo is executeStep with explicit output destinations. A concurrent
// group passes one buffer for both, so its steps' output stays attributable;
// a sequential step keeps stdout and stderr separate exactly as before.
func executeStepTo(stdout, stderr io.Writer, s step) error {
	if len(s.excludePackages) > 0 {
		expanded, err := expandPackageExcludes(s)
		if err != nil {
			fmt.Fprintf(stdout, "FAIL %s: %v\n", s.name, err)
			return err
		}
		s = expanded
	}
	if s.shards > 0 {
		shards, err := shardCountFor(s.shards, s.shardEnv)
		if err != nil {
			fmt.Fprintf(stdout, "FAIL %s: %v\n", s.name, err)
			return err
		}
		if shards > 1 {
			return executeSharded(stdout, stderr, s, shards)
		}
	}
	start := time.Now()
	fmt.Fprintf(stdout, "RUN %s\n  $ %s\n", s.name, strings.Join(s.args, " "))
	cmd := exec.Command(s.args[0], s.args[1:]...)
	cmd.Dir = s.dir
	cmd.Env = append(os.Environ(), s.env...)
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	err := cmd.Run()
	elapsed := time.Since(start).Round(time.Millisecond)
	if err != nil {
		fmt.Fprintf(stdout, "FAIL %s (%s): %v\n", s.name, elapsed, err)
		return err
	}
	fmt.Fprintf(stdout, "PASS %s (%s)\n", s.name, elapsed)
	return nil
}

// stepNames joins the group's step names for the immediate group header line.
func stepNames(steps []step) string {
	names := make([]string, len(steps))
	for i, s := range steps {
		names[i] = s.name
	}
	return strings.Join(names, ", ")
}

// executeConcurrentGroup starts every step at the same time and buffers each
// step's output, printing it in declaration order once all have finished. This
// keeps output attributable without an interleaving writer and matches the
// sharded path's per-shard buffering. It then reports a single aggregate wall
// time covering every step in the group (the user's PR timing criterion for
// go-internal) and returns the first failure in declaration order.
func executeConcurrentGroup(w io.Writer, steps []step) error {
	start := time.Now()
	fmt.Fprintf(w, "RUN %s (concurrent: %s)\n", steps[0].group, stepNames(steps))
	bufs := make([]bytes.Buffer, len(steps))
	errs := make([]error, len(steps))
	var wg sync.WaitGroup
	for i := range steps {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			errs[i] = executeStepTo(&bufs[i], &bufs[i], steps[i])
		}(i)
	}
	wg.Wait()
	for i, s := range steps {
		fmt.Fprintf(w, "--- %s output\n", s.name)
		_, _ = w.Write(bufs[i].Bytes())
		if errs[i] != nil {
			fmt.Fprintf(w, "FAIL %s: %v\n", s.name, errs[i])
		}
	}
	fmt.Fprintf(w, "--- %s wall time: %s\n", steps[0].group, time.Since(start).Round(time.Millisecond))
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}

// entryOutcome is the three-state classification of one selected entry.
type entryOutcome int

const (
	// entryOK: at least one step ran and none failed. Optional NOT_RUN steps
	// (the T17 native TUI artifact) may coexist with this outcome.
	entryOK entryOutcome = iota
	// entryFail: a runnable step failed.
	entryFail
	// entryNotRun: the entry had zero runnable steps, so it fails closed.
	entryNotRun
)

func classifyEntry(ranAny, stepFailed bool) entryOutcome {
	switch {
	case stepFailed:
		return entryFail
	case ranAny:
		return entryOK
	default:
		return entryNotRun
	}
}

func (o entryOutcome) exitCode() int {
	if o == entryOK {
		return 0
	}
	return 1
}

// requiredNotRun reports the first required step that cannot run. Optional
// NOT_RUN steps (for example the T17 native TUI artifact) do not fail an entry.
func requiredNotRun(steps []step) (string, bool) {
	for _, s := range steps {
		if s.notRun != "" && s.required {
			return fmt.Sprintf("%s: %s", s.name, s.notRun), true
		}
	}
	return "", false
}

func usage() {
	fmt.Fprint(os.Stderr, `usage: go run ./scripts/verify [--allow-live] <entry>
       go run ./scripts/verify race --list-units
       go run ./scripts/verify race --unit <id>

entries:
  fast         go test ./internal/... + Bun pure API/state/key/render tests;
               internal/app runs as `+strconv.Itoa(defaultInternalAppShards)+` concurrent processes alongside the
               aggregate of every other internal package; internal/supervisor
               then runs as `+strconv.Itoa(defaultInternalSupervisorShards)+` concurrent processes in its own sequential
               step (`+internalAppShardsEnv+`=1 or
               `+internalSupervisorShardsEnv+`=1 restores the original single
               ./internal/... command for local diagnosis)
  integration  go test ./tests/integration (split across `+strconv.Itoa(defaultIntegrationShards)+` processes;
               `+integrationShardsEnv+`=1 runs it in one) + go test ./tests/compatibility
  race         go test -race ./internal/... plus the integration concurrency/
               lifecycle allowlist from raceIntegrationTests in
               scripts/verify/main.go; it is not the full integration suite
               --list-units prints the race inventory as a JSON array
               --unit <id> runs exactly one listed unit
  fuzz         bounded named fuzz campaigns (manual/nightly)
  platform     go test ./internal/platform ./tests/platform (+ T17 native TUI NOT_RUN)
  live         paid probe; requires --allow-live and `+liveGateEnv+`=1
  selftest     in-process check of the version/gate helpers (offline)

The live entry is never selected by CI or by any other entry.
`)
}

// fastSteps replaces the concurrent app/aggregate group and the separate
// supervisor step with the original single `go test ./internal/... -count=1`
// command when either per-package shard override is 1 or GOFLAGS cannot be
// safely used across shards. That fallback keeps -p=1 and an aggregate
// -coverprofile meaningful: one go test driver, exactly as before sharding.
// The Bun step is untouched.
func fastSteps(steps []step) []step {
	if len(steps) == 0 || steps[0].name != "go-internal-app" {
		return steps
	}
	fallback := goFlagsUnsupportedUnderShards()
	for _, s := range steps {
		if s.shardEnv == "" {
			continue
		}
		n, err := shardCountFor(s.shards, s.shardEnv)
		if err != nil {
			// An invalid override stays for executeStepTo to report as the
			// step's own FAIL, exactly like the integration shard knob.
			return steps
		}
		if n == 1 {
			fallback = true
		}
	}
	if !fallback {
		return steps
	}
	rest := make([]step, 0, len(steps))
	for _, s := range steps {
		// Drop the app/aggregate group and the separately sharded supervisor
		// step so the fallback runs each package exactly once.
		if s.group == fastGoGroup || s.shardEnv != "" {
			continue
		}
		rest = append(rest, s)
	}
	single := step{name: "go-internal", required: true, args: []string{"go", "test", "./internal/...", "-count=1"}}
	return append([]step{single}, rest...)
}

// stepsFor returns the ordered steps for one entry. The bool reports whether the
// entry name is known at all (including live, even when its gate is closed).
func stepsFor(entry string, allowLive bool) ([]step, bool) {
	switch entry {
	case "fast":
		steps := []step{
			// internal/app and internal/supervisor have no t.Parallel and wait
			// on real clocks and subprocesses, so both are sharded. internal/app
			// runs together with the aggregate of every other internal package.
			// internal/supervisor deliberately runs as its own sequential step
			// after that group instead of beside it: five real-Core shards mixed
			// with the app and aggregate raised summed supervisor process time
			// and individual deadlines. The Bun step follows every Go phase.
			{
				name:     "go-internal-app",
				required: true,
				args:     []string{"go", "test", "./internal/app", "-count=1"},
				shards:   defaultInternalAppShards,
				shardEnv: internalAppShardsEnv,
				// -shuffle=on etc. reach each app shard via GOFLAGS; output-writing
				// flags fall back to the single-process command instead of racing.
				inheritGoFlags: true,
				group:          fastGoGroup,
			},
			{
				name:            "go-internal-other",
				required:        true,
				args:            []string{"go", "test", "./internal/...", "-count=1"},
				excludePackages: []string{"./internal/app", "./internal/supervisor"},
				group:           fastGoGroup,
			},
			{
				// No group: this step starts only after the app/aggregate group
				// has finished, so its shards get the host to themselves.
				name:     "go-internal-supervisor",
				required: true,
				args:     []string{"go", "test", "./internal/supervisor", "-count=1"},
				shards:   defaultInternalSupervisorShards,
				shardEnv: internalSupervisorShardsEnv,
				// Keep the same GOFLAGS passthrough and output-flag fallback as
				// internal/app so the sharded supervisor preserves its former
				// whole-package go test semantics.
				inheritGoFlags: true,
			},
		}
		bun := bunBinary()
		switch {
		case bun == "":
			steps = append(steps, step{name: "bun-tui", required: true, notRun: fmt.Sprintf("no Bun executable found (set ROUTER_BUN or install Bun >= %s)", pkgbuild.MinimumBunVersion)})
		default:
			version, err := bunVersion(bun)
			if err != nil {
				steps = append(steps, step{name: "bun-tui", required: true, notRun: fmt.Sprintf("could not execute %s --version: %v", bun, err)})
				break
			}
			fmt.Printf("verify: bun --version = %s (%s)\n", version, bun)
			if !pkgbuild.BunVersionSupported(version) {
				steps = append(steps, step{
					name:     "bun-tui",
					required: true,
					notRun:   fmt.Sprintf("Bun %s at %s is older than the minimum %s; refusing to report PASS", version, bun, pkgbuild.MinimumBunVersion),
				})
				break
			}
			args, err := bunTUIStepArgs(bun)
			if err != nil {
				steps = append(steps, step{name: "bun-tui", required: true, notRun: err.Error()})
				break
			}
			steps = append(steps, step{
				name:     "bun-tui",
				required: true,
				args:     args,
			})
		}
		return steps, true
	case "integration":
		return []step{
			{
				name:         "go-integration",
				required:     true,
				args:         []string{"go", "test", "./tests/integration", "-count=1"},
				shards:       defaultIntegrationShards,
				shardEnv:     integrationShardsEnv,
				shardTimeout: integrationShardTimeout,
				shardPorts:   true,
			},
			{name: "go-compatibility", required: true, args: []string{"go", "test", "./tests/compatibility", "-count=1"}},
		}, true
	case "race":
		if !raceSupported() {
			return []step{{name: "go-race", required: true, notRun: "race toolchain is not supported on " + runtime.GOOS + "/" + runtime.GOARCH}}, true
		}
		return []step{
			// SQLite-heavy packages have real bounded read/shutdown oracles.
			// Trial three independent test binaries at a time under race;
			// each package's goroutine/parallel tests remain unchanged. The
			// measured serial peak formula plus its 0.5 GiB allowance projects
			// 3.8204 GiB, below the 4.5 GiB budget; 22 packages are not yet
			// measured and the actual three-slot peak is pending. The
			// integration phase runs only the anchored concurrency/lifecycle
			// allowlist: cases with a non-scaled timing assertion or a real
			// rate window under race stay out of this entry.
			// The capacity test proves all10000 bindings plus the unchanged500ms
			// deadline. Use a fresh instrumented process so the wall-clock gate
			// is not coupled to runtime state accumulated by unrelated cases.
			// It remains required, is not retried, and is excluded only from
			// the subsequent duplicate run; every internal test still runs.
			{name: "go-race-snapshot-capacity", required: true, args: raceCapacityUnit().args},
			// The expanded SQLite-heavy suite can exceed 30 minutes per package
			// on Cloud, so the internal aggregate keeps its 90m per-binary
			// budget; individual operation deadlines remain enforced by the
			// tests.
			{name: "go-race-internal", required: true, args: raceInternalArgs(raceInternalPattern)},
			{name: "go-race-integration", required: true, args: raceIntegrationUnit().args},
		}, true
	case "fuzz":
		// Explicit named, bounded campaigns. Seed-only runs happen in the normal
		// go test path; this entry is for a manual/nightly campaign.
		targets := []string{"FuzzParseSSEBounded", "FuzzSessionIdentifyBounded", "FuzzValidateChatRequestBounded"}
		steps := make([]step, 0, len(targets))
		for _, target := range targets {
			steps = append(steps, step{
				name:     "fuzz-" + target,
				required: true,
				args:     []string{"go", "test", "./tests/integration", "-run", "^$", "-fuzz", "^" + target + "$", "-fuzztime", "10s"},
			})
		}
		return steps, true
	case "platform":
		steps := []step{
			{name: "go-platform", required: true, args: []string{"go", "test", "./internal/platform", "./tests/platform", "-count=1"}},
		}
		if artifact := nativeTUIPackage(); artifact == "" {
			// Optional: the native TUI package is owned by T17, so its absence is
			// an explicit NOT_RUN that does not fail the platform entry.
			steps = append(steps, step{name: "native-tui-package", notRun: "native TUI packaging artifact absent (owned by T17)"})
		} else {
			steps = append(steps, step{name: "native-tui-package", required: true, args: []string{artifact, "--selftest"}})
		}
		return steps, true
	case "live":
		if !liveGateOpen(allowLive, os.Getenv(liveGateEnv)) {
			// Optional: the closed hard gate is the documented safe default.
			return []step{{name: "live", notRun: "hard gate closed: pass --allow-live and set " + liveGateEnv + "=1"}}, true
		}
		fmt.Println("WARNING: the live entry sends small synthetic requests to both configured upstreams and may incur cost.")
		fmt.Println("WARNING: this entry is never run by CI, by fast/integration/race/fuzz/platform, or by default.")
		return []step{
			{name: "doctor-live", required: true, args: []string{"go", "run", "./cmd/sluice", "doctor", "--live"}},
		}, true
	default:
		return nil, false
	}
}

// raceUnits returns the ordered, stable inventory of independently runnable
// race selections. Internal packages come from the go tool's own package list;
// the capacity test stays its own fresh-process unit and the narrowed
// integration allowlist stays last, exactly matching the default race entry's
// three phases.
func raceUnits() ([]raceUnit, error) {
	ids, err := listInternalPackageIDs(raceInternalPattern)
	if err != nil {
		return nil, err
	}
	return raceUnitsFor(ids), nil
}

// raceUnitsFor assembles the inventory from module-relative internal package
// IDs (for example "internal/app"). IDs are deduplicated and sorted so a
// consumer can address one stable unit per package. The final unit is the
// integration allowlist, not the whole integration suite.
func raceUnitsFor(internalIDs []string) []raceUnit {
	ids := append([]string(nil), internalIDs...)
	for i, id := range ids {
		ids[i] = strings.TrimPrefix(strings.TrimSpace(id), "./")
	}
	sort.Strings(ids)
	units := make([]raceUnit, 0, len(ids)+2)
	units = append(units, raceCapacityUnit())
	seen := map[string]bool{raceCapacityUnitID: true, raceIntegrationUnitID: true}
	for _, id := range ids {
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		units = append(units, raceInternalUnit(id))
	}
	return append(units, raceIntegrationUnit())
}

func raceCapacityUnit() raceUnit {
	return raceUnit{
		ID:      raceCapacityUnitID,
		Package: raceCapacityPackage,
		args:    []string{"go", "test", "-race", raceCapacityPackage, "-run", "^" + capacityTest + "$", "-count=1"},
	}
}

func raceInternalUnit(id string) raceUnit {
	pkg := "./" + id
	return raceUnit{
		ID:      id,
		Package: pkg,
		args:    raceInternalArgs(pkg),
	}
}

// raceInternalArgs is shared by the default aggregate internal step and every
// per-package unit so both select exactly the same tests and flags.
func raceInternalArgs(pkg string) []string {
	return []string{
		"go", "test", "-race", "-p=3", "-timeout=" + raceInternalTimeout,
		pkg, "-skip", "^" + capacityTest + "$", "-count=1",
	}
}

func raceIntegrationUnit() raceUnit {
	// The ID and package stay stable for inventory consumers that address the
	// integration selection by package; the -run pattern is the actual scope.
	return raceUnit{
		ID:      raceIntegrationUnitID,
		Package: raceIntegrationPackage,
		args: []string{
			"go", "test", "-race", raceIntegrationPackage,
			"-run", raceIntegrationPattern(),
			"-count=1", "-timeout=" + raceIntegrationTimeout,
		},
	}
}

// listInternalPackageIDs asks the go tool for a package pattern, then converts
// module import paths to module-relative IDs. The race inventory and fast's
// exclusion of internal/app share it.
func listInternalPackageIDs(pattern string) ([]string, error) {
	out, err := exec.Command("go", "list", "-f", "{{.Module.Path}}\t{{.ImportPath}}", pattern).Output()
	if err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok && len(exitErr.Stderr) > 0 {
			return nil, fmt.Errorf("go list %s: %w: %s", pattern, err, strings.TrimSpace(string(exitErr.Stderr)))
		}
		return nil, fmt.Errorf("go list %s: %w", pattern, err)
	}
	return parseInternalRaceIDs(string(out))
}

// parseInternalRaceIDs converts `go list` rows (`module\timport path`) into
// module-relative package IDs such as "internal/app".
func parseInternalRaceIDs(out string) ([]string, error) {
	var ids []string
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		modulePath, importPath, ok := strings.Cut(line, "\t")
		if !ok || modulePath == "" || importPath == "" {
			return nil, fmt.Errorf("unexpected go list line %q", line)
		}
		prefix := modulePath + "/"
		if !strings.HasPrefix(importPath, prefix) {
			return nil, fmt.Errorf("package %q is outside module %q", importPath, modulePath)
		}
		id := strings.TrimPrefix(importPath, prefix)
		if !strings.HasPrefix(id, "internal/") {
			return nil, fmt.Errorf("unexpected internal package id %q", id)
		}
		ids = append(ids, id)
	}
	if len(ids) == 0 {
		return nil, fmt.Errorf("go list returned no packages")
	}
	return ids, nil
}

func findRaceUnit(units []raceUnit, id string) (raceUnit, bool) {
	for _, unit := range units {
		if unit.ID == id {
			return unit, true
		}
	}
	return raceUnit{}, false
}

// listRaceUnits writes the Python-facing inventory as a JSON array on stdout.
// Diagnostics stay on stderr so a consumer can parse stdout unconditionally.
func listRaceUnits() int {
	units, err := raceUnits()
	if err != nil {
		fmt.Fprintf(os.Stderr, "verify: cannot enumerate race units: %v\n", err)
		return 1
	}
	if err := writeRaceUnits(os.Stdout, units); err != nil {
		fmt.Fprintf(os.Stderr, "verify: cannot encode race units: %v\n", err)
		return 1
	}
	// The fixed id/package contract cannot express scope, so name it here
	// rather than let `--list-units` imply the whole integration suite.
	fmt.Fprintf(os.Stderr, "verify: unit %s covers the integration concurrency/lifecycle allowlist, not the whole integration suite\n", raceIntegrationUnitID)
	return 0
}

func writeRaceUnits(w io.Writer, units []raceUnit) error {
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	return enc.Encode(units)
}

// runRaceUnit executes exactly one enumerated selection and propagates its
// status. An unknown ID fails closed without running any test.
func runRaceUnit(id string) int {
	if !raceSupported() {
		fmt.Fprintf(os.Stderr, "verify: race unit %q NOT_RUN: race toolchain is not supported on %s/%s\n", id, runtime.GOOS, runtime.GOARCH)
		return 1
	}
	units, err := raceUnits()
	if err != nil {
		fmt.Fprintf(os.Stderr, "verify: cannot enumerate race units: %v\n", err)
		return 1
	}
	unit, ok := findRaceUnit(units, id)
	if !ok {
		fmt.Fprintf(os.Stderr, "verify: unknown race unit %q\n", id)
		return 2
	}
	fmt.Printf("verify: entry=race unit=%s package=%s go=%s\n", unit.ID, unit.Package, runtime.Version())
	if err := executeStep(step{name: "go-race-" + unit.ID, required: true, args: unit.args}); err != nil {
		return 1
	}
	return 0
}

// bunTUIStepArgs builds the Bun TUI command. The timeout is opt-in because the
// same `fast` entry runs locally and during releases, where Bun's 5s default is
// the accepted budget; only CI widens it for slow hosts.
func bunTUIStepArgs(bin string) ([]string, error) {
	args := []string{bin, "test"}
	raw := os.Getenv(bunTestTimeoutEnv)
	if raw != "" {
		ms, err := strconv.Atoi(raw)
		if err != nil || ms <= 0 {
			return nil, fmt.Errorf("%s=%q: want a positive integer number of milliseconds", bunTestTimeoutEnv, raw)
		}
		args = append(args, "--timeout="+strconv.Itoa(ms))
	}
	return append(args, "--preload", "@opentui/solid/preload", "apps/tui"), nil
}

// bunBinary resolves the Bun executable: an explicit ROUTER_BUN override, else
// whatever bun is on PATH. An absent runtime is reported NOT_RUN, never PASS.
func bunBinary() string {
	if override := os.Getenv("ROUTER_BUN"); override != "" {
		return override
	}
	path, err := exec.LookPath("bun")
	if err != nil {
		return ""
	}
	return path
}

// bunVersion executes `<bin> --version` and returns the trimmed output.
func bunVersion(bin string) (string, error) {
	out, err := exec.Command(bin, "--version").Output()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// liveGateOpen is the pure live-entry gate: both the explicit flag and the
// environment opt-in are required.
func liveGateOpen(allowLive bool, env string) bool {
	return allowLive && env == "1"
}

// selfCheck validates the pure helpers behind the entry semantics so the
// verifier itself has an executable oracle. It never touches a provider.
func selfCheck() error {
	cases := []struct {
		version string
		want    bool
	}{
		{pkgbuild.MinimumBunVersion, true},
		{"1.3.14", true},
		{"1.4.2", true},
		{"1.2.20", false},
		{"", false},
		{"v1.4.2", false},
	}
	for _, tc := range cases {
		if got := pkgbuild.BunVersionSupported(tc.version); got != tc.want {
			return fmt.Errorf("BunVersionSupported(%q) = %v, want %v", tc.version, got, tc.want)
		}
	}
	gateCases := []struct {
		flag, env string
		want      bool
	}{
		{"true", "1", true},
		{"true", "0", false},
		{"false", "1", false},
		{"false", "0", false},
	}
	for _, tc := range gateCases {
		allow := tc.flag == "true"
		if got := liveGateOpen(allow, tc.env); got != tc.want {
			return fmt.Errorf("liveGateOpen(%v, %q) = %v, want %v", allow, tc.env, got, tc.want)
		}
	}

	// Required-step semantics: a required NOT_RUN fails the entry; an optional
	// NOT_RUN (the T17 artifact) and an all-runnable list do not.
	stepCases := []struct {
		name     string
		steps    []step
		wantFail bool
	}{
		{"required-missing", []step{{name: "a", notRun: "absent", required: true}}, true},
		{"optional-missing", []step{{name: "a", notRun: "absent"}}, false},
		{"mixed-missing", []step{{name: "a"}, {name: "b", notRun: "absent"}}, false},
		{"required-runnable", []step{{name: "a", required: true, args: []string{"go", "version"}}}, false},
	}
	for _, tc := range stepCases {
		_, got := requiredNotRun(tc.steps)
		if got != tc.wantFail {
			return fmt.Errorf("requiredNotRun(%s) = %v, want %v", tc.name, got, tc.wantFail)
		}
	}

	// Entry classification: an entry with zero runnable steps must exit
	// nonzero; an optional NOT_RUN beside a successful required step passes.
	outcomeCases := []struct {
		name       string
		ranAny     bool
		stepFailed bool
		want       entryOutcome
	}{
		{"ran-clean", true, false, entryOK},
		{"ran-failed", true, true, entryFail},
		{"zero-runnable", false, false, entryNotRun},
		{"zero-runnable-failed", false, true, entryFail},
	}
	for _, tc := range outcomeCases {
		if got := classifyEntry(tc.ranAny, tc.stepFailed); got != tc.want {
			return fmt.Errorf("classifyEntry(%s) = %v, want %v", tc.name, got, tc.want)
		}
	}
	if entryOK.exitCode() != 0 || entryFail.exitCode() == 0 || entryNotRun.exitCode() == 0 {
		return fmt.Errorf("entry exit codes must be 0 only for OK")
	}
	return nil
}

// raceSupported reports the native platforms whose Go toolchain provides the
// race detector. Other platforms must report NOT_RUN instead of a false PASS.
func raceSupported() bool {
	switch runtime.GOOS {
	case "linux", "darwin", "windows":
		return runtime.GOARCH == "amd64" || runtime.GOARCH == "arm64"
	default:
		return false
	}
}

// nativeTUIPackage returns an existing native TUI artifact path, or "" when T17
// has not produced one yet.
func nativeTUIPackage() string {
	candidates := []string{"dist/router-tui", "dist/router-tui.exe"}
	for _, candidate := range candidates {
		if info, err := os.Stat(filepath.Clean(candidate)); err == nil && !info.IsDir() {
			return candidate
		}
	}
	return ""
}

// shardCountFor applies envName's override to a step's default shard count.
func shardCountFor(def int, envName string) (int, error) {
	raw := os.Getenv(envName)
	if raw == "" {
		return def, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 || n > 16 {
		return 0, fmt.Errorf("%s=%q: want an integer from 1 to 16", envName, raw)
	}
	return n, nil
}

// goFlag is one parsed GOFLAGS entry. Go accepts one or two leading dashes,
// and go test accepts its test-binary flags with or without an explicit
// "test." prefix, so -timeout, --timeout, -test.timeout and --test.timeout
// all name the same setting.
type goFlag struct {
	name         string
	value        string
	hasValue     bool
	testPrefixed bool
}

// parseGoFlag splits one GOFLAGS entry into its canonical flag name and value.
// It returns false for a non-flag field or a malformed dash prefix.
func parseGoFlag(field string) (goFlag, bool) {
	rest, found := strings.CutPrefix(field, "-")
	if !found || rest == "" {
		return goFlag{}, false
	}
	if strings.HasPrefix(rest, "-") {
		rest = rest[1:]
		if rest == "" || strings.HasPrefix(rest, "-") {
			return goFlag{}, false
		}
	}
	name, value, hasValue := strings.Cut(rest, "=")
	flag := goFlag{name: name, value: value, hasValue: hasValue}
	if prefixed, ok := strings.CutPrefix(name, "test."); ok {
		flag.name = prefixed
		flag.testPrefixed = true
	}
	if flag.name == "" {
		return goFlag{}, false
	}
	return flag, true
}

// shardTimeout returns the per-process bound for a sharded step. An explicit
// step value wins (integration keeps its reviewed 20m). Otherwise the former
// whole-package `go test` timeout is preserved: the last GOFLAGS timeout in any
// accepted spelling when set (go's flag parsing keeps the last occurrence),
// else Go's 10m default. GOFLAGS entries carry their value with "=".
func shardTimeout(s step) string {
	if s.shardTimeout != "" {
		return s.shardTimeout
	}
	timeout := defaultGoTestTimeout
	for _, field := range strings.Fields(os.Getenv("GOFLAGS")) {
		flag, ok := parseGoFlag(field)
		if ok && flag.name == "timeout" && flag.value != "" {
			timeout = flag.value
		}
	}
	return timeout
}

// forwardedShardFlag reports whether a run-only go test flag can be forwarded
// to a directly started shard binary unchanged.
func forwardedShardFlag(name string) bool {
	switch name {
	case "shuffle", "failfast", "short", "fullpath", "parallel", "v":
		return true
	}
	return false
}

// inheritedShardFlags forwards the run-only go test flags GOFLAGS used to apply
// to the whole-package process of a step that opts in (inheritGoFlags). Shard
// binaries are started directly, so only -timeout would otherwise survive.
// -shuffle is the documented validation switch; the others keep the former
// GOFLAGS behavior for diagnosis. Both leading-dash and test-prefixed aliases
// are canonicalized to the test binary's -test.* form. Flags that write a fixed
// output path are not forwarded: concurrent shard processes would race on the
// same file, so a caller that sets one keeps the single-process command.
func inheritedShardFlags() []string {
	var flags []string
	for _, field := range strings.Fields(os.Getenv("GOFLAGS")) {
		flag, ok := parseGoFlag(field)
		if !ok || !forwardedShardFlag(flag.name) {
			continue
		}
		forwarded := "-test." + flag.name
		if flag.hasValue {
			forwarded += "=" + flag.value
		}
		flags = append(flags, forwarded)
	}
	return flags
}

// goFlagsUnsupportedUnderShards reports whether GOFLAGS needs the original
// single command for parsing, test selection, package concurrency, or output.
// Test-prefixed flags we do not forward fall back too: a direct shard binary
// would otherwise silently run with different selection or output settings.
// The timeout alias is supported by shardTimeout instead.
func goFlagsUnsupportedUnderShards() bool {
	raw := os.Getenv("GOFLAGS")
	// Go accepts quoted fields and only splits on space, tab, CR and LF.
	// Leave quotes and any other whitespace to Go rather than misreading them.
	if strings.ContainsFunc(raw, func(r rune) bool {
		return r == '\'' || r == '"' || (unicode.IsSpace(r) && !strings.ContainsRune(" \t\r\n", r))
	}) {
		return true
	}
	for _, field := range strings.Fields(raw) {
		flag, ok := parseGoFlag(field)
		if !ok {
			continue
		}
		if flag.testPrefixed && flag.name != "timeout" && !forwardedShardFlag(flag.name) {
			return true
		}
		switch flag.name {
		case "coverprofile", "cpuprofile", "memprofile", "blockprofile",
			"mutexprofile", "trace", "outputdir", "o", "json",
			"bench", "benchtime", "fuzz", "fuzztime", "run", "skip", "list", "p":
			return true
		}
	}
	return false
}

// shardableTestNames extracts the top-level names `-test.run` can select.
// Benchmarks do not run without -bench and the final `ok <package>` status line
// is not a test.
func shardableTestNames(listing string) []string {
	var names []string
	for _, line := range strings.Split(listing, "\n") {
		name := strings.TrimSpace(line)
		if strings.HasPrefix(name, "Test") || strings.HasPrefix(name, "Fuzz") || strings.HasPrefix(name, "Example") {
			names = append(names, name)
		}
	}
	return names
}

// excludePackages removes module-relative package IDs from a package pattern's
// listing. An exclusion must actually remove a listed package: a typo that
// silently matches nothing would run the supposedly excluded package twice.
func excludePackages(ids, exclude []string) ([]string, error) {
	excluded := make(map[string]bool, len(exclude))
	for _, id := range exclude {
		excluded[strings.TrimPrefix(strings.TrimSpace(id), "./")] = true
	}
	kept := make([]string, 0, len(ids))
	for _, id := range ids {
		if !excluded[id] {
			kept = append(kept, id)
		}
	}
	if len(kept) == 0 {
		return nil, fmt.Errorf("package exclusion left no packages")
	}
	matched := make(map[string]bool, len(exclude))
	for _, id := range ids {
		if excluded[id] {
			matched[id] = true
		}
	}
	for id := range excluded {
		if !matched[id] {
			return nil, fmt.Errorf("package exclusion %q matched no package", id)
		}
	}
	return kept, nil
}

// expandPackageExcludes resolves a `go test ./internal/...` step to one explicit
// package list without the excluded packages, then keeps every trailing flag.
func expandPackageExcludes(s step) (step, error) {
	if len(s.args) < 3 || s.args[0] != "go" || s.args[1] != "test" {
		return step{}, fmt.Errorf("cannot exclude packages from non-go test args %v", s.args)
	}
	kept, err := listInternalPackageIDs(s.args[2])
	if err != nil {
		return step{}, err
	}
	kept, err = excludePackages(kept, s.excludePackages)
	if err != nil {
		return step{}, err
	}
	args := []string{s.args[0], s.args[1]}
	for _, id := range kept {
		args = append(args, "./"+id)
	}
	args = append(args, s.args[3:]...)
	s.args = args
	s.excludePackages = nil
	return s, nil
}

// dealShards sorts names and deals them round-robin into at most n non-empty
// groups, so neighbouring names (TestMediaCore*, ...) land in different shards.
func dealShards(names []string, n int) [][]string {
	sorted := append([]string(nil), names...)
	sort.Strings(sorted)
	groups := make([][]string, 0, n)
	for i := 0; i < n && i < len(sorted); i++ {
		var group []string
		for j := i; j < len(sorted); j += n {
			group = append(group, sorted[j])
		}
		groups = append(groups, group)
	}
	return groups
}

// shardPortWindow returns shard i's (0-based) port window out of n.
func shardPortWindow(i, n int) (lo, hi int) {
	width := shardPortSpan / n
	lo = shardPortBase + i*width
	return lo, lo + width - 1
}

// shardRunPattern anchors -test.run to exactly one shard's top-level names, so
// a shard can never run a test dealt to another shard or a prefix match.
func shardRunPattern(group []string) string {
	quoted := make([]string, len(group))
	for k, name := range group {
		quoted[k] = regexp.QuoteMeta(name)
	}
	return "^(" + strings.Join(quoted, "|") + ")$"
}

// shardArgs builds one shard binary's argv. Only a step that opts in forwards
// GOFLAGS run-only flags; integration and any future sharded step keep their
// previous argv bytes.
func shardArgs(s step, group []string, timeout string, flags []string) []string {
	args := append([]string{"-test.run", shardRunPattern(group), "-test.paniconexit0", "-test.timeout=" + timeout}, flags...)
	if s.inheritGoFlags {
		args = append(args, inheritedShardFlags()...)
	}
	return args
}

// executeSharded compiles the step's package once, lists its tests, fuzz seed
// corpora and examples, deals them round-robin (sorted by name) into shards and
// runs every shard as its own test process at the same time. Each process has
// its own environment, so t.Setenv stays safe. `go test -c` still runs the
// whole-suite vet pass. Output is buffered per shard and printed in shard order.
// Any shard failure, or a package that lists nothing, fails the step; the
// failure names every failed shard and the tests that failed there.
func executeSharded(stdout, stderr io.Writer, s step, shards int) error {
	start := time.Now()
	fail := func(err error) error {
		fmt.Fprintf(stdout, "FAIL %s (%s): %v\n", s.name, time.Since(start).Round(time.Millisecond), err)
		return err
	}
	if len(s.args) < 3 || s.args[0] != "go" || s.args[1] != "test" || strings.HasPrefix(s.args[2], "-") || strings.Contains(s.args[2], "...") {
		return fail(fmt.Errorf("sharding needs `go test <package> [flags]`, got %v", s.args))
	}
	pkg := s.args[2]
	var flags []string
	for _, flag := range s.args[3:] {
		if !strings.HasPrefix(flag, "-") || strings.HasPrefix(flag, "-test.") {
			return fail(fmt.Errorf("sharding only translates single -flag=value go test flags, got %q", flag))
		}
		flags = append(flags, "-test."+strings.TrimPrefix(flag, "-"))
	}
	fmt.Fprintf(stdout, "RUN %s\n  $ %s (%d shards)\n", s.name, strings.Join(s.args, " "), shards)

	tmp, err := os.MkdirTemp("", "verify-shards-")
	if err != nil {
		return fail(err)
	}
	defer os.RemoveAll(tmp)
	binary := filepath.Join(tmp, "pkg.test")
	build := exec.Command("go", "test", "-c", "-o", binary, pkg)
	build.Dir = s.dir
	build.Env = append(os.Environ(), s.env...)
	build.Stdout = stdout
	build.Stderr = stderr
	if err := build.Run(); err != nil {
		return fail(fmt.Errorf("compile %s: %w", pkg, err))
	}
	// `go test` runs a package's test binary in the package directory.
	pkgDir := filepath.Join(s.dir, filepath.FromSlash(pkg))
	list := exec.Command(binary, "-test.list", ".")
	list.Dir = pkgDir
	list.Env = append(os.Environ(), s.env...)
	listed, err := list.Output()
	if err != nil {
		return fail(fmt.Errorf("list %s: %w", pkg, err))
	}
	names := shardableTestNames(string(listed))
	if len(names) == 0 {
		return fail(fmt.Errorf("%s lists no tests", pkg))
	}
	groups := dealShards(names, shards)
	timeout := shardTimeout(s)

	type result struct {
		out     bytes.Buffer
		err     error
		elapsed time.Duration
		maxRSS  string
	}
	results := make([]result, len(groups))
	var wg sync.WaitGroup
	for i, group := range groups {
		cmd := exec.Command(binary, shardArgs(s, group, timeout, flags)...)
		cmd.Dir = pkgDir
		env := append(os.Environ(), s.env...)
		if s.shardPorts {
			lo, hi := shardPortWindow(i, len(groups))
			env = append(env, fmt.Sprintf("%s=%d-%d", shardPortsEnv, lo, hi))
		}
		cmd.Env = env
		cmd.Stdout = &results[i].out
		cmd.Stderr = &results[i].out
		wg.Add(1)
		go func(r *result) {
			defer wg.Done()
			began := time.Now()
			r.err = cmd.Run()
			r.elapsed = time.Since(began).Round(time.Millisecond)
			r.maxRSS = maxRSS(cmd.ProcessState)
		}(&results[i])
	}
	wg.Wait()

	var failed []string
	for i := range results {
		r := &results[i]
		status := "ok"
		if r.err != nil {
			status = "FAIL: " + r.err.Error()
			names := failedTestNames(r.out.String())
			if len(names) > 0 {
				status += " [" + strings.Join(names, ", ") + "]"
			}
			failed = append(failed, fmt.Sprintf("%d (%s, failed tests: %s)", i+1, r.err, strings.Join(names, ", ")))
		}
		fmt.Fprintf(stdout, "--- shard %d/%d: %d tests, %s, max RSS %s, %s\n", i+1, len(groups), len(groups[i]), r.elapsed, r.maxRSS, status)
		_, _ = stdout.Write(r.out.Bytes())
	}
	elapsed := time.Since(start).Round(time.Millisecond)
	if len(failed) > 0 {
		err := fmt.Errorf("shard(s) %s failed", strings.Join(failed, ", "))
		fmt.Fprintf(stdout, "FAIL %s (%s): %v\n", s.name, elapsed, err)
		return err
	}
	fmt.Fprintf(stdout, "PASS %s (%s, %d tests in %d shards)\n", s.name, elapsed, len(names), len(groups))
	return nil
}

// failedTestNames extracts top-level and subtest failure lines so a shard's
// failure is attributable without reading the buffered output.
func failedTestNames(out string) []string {
	var names []string
	seen := make(map[string]bool)
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		name, ok := strings.CutPrefix(line, "--- FAIL: ")
		if !ok {
			continue
		}
		if index := strings.IndexByte(name, ' '); index >= 0 {
			name = name[:index]
		}
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		names = append(names, name)
	}
	return names
}
