package integration

// F2b response differential harness (temporary, pre-cutover).
//
// This file is test-only. It adds no production toggle and does not change a
// normal test entry: a distinct-artifact verdict requires both prebuilt Core
// paths. It is the fixture-level half of the F2b Go/Rust
// differential required before the response/stream codecs move behind the Rust
// event codec.
//
// Selection is deliberately by exact fixture ID from the complete conformance
// inventory, not by either language's skip manifest. The conversation response
// and error corpus is replayed in both output modes, including upstream errors
// embedded in an HTTP 200 body or stream. Decision-family fixtures are outside
// this cutover: the F2b event codec only replaces conversation response and
// stream conversion, while the decision response path is already Rust.
//
// Opt-in command (build the FFI static archive and both test-entry Core
// wrappers first). The wrapper supplies the explicit synthetic privacy
// container; the production binary deliberately has no such test override.
//
//	go run ./scripts/build-ffi --target <host>
//	go build -trimpath -o /tmp/f2b-go-core ./tests/integration/strict_loop/routerwrapper
//	# Build the candidate wrapper from its own source tree. The current trial
//	# tag selects Rust for non-stream responses only; it cannot pass the full corpus.
//	go build -tags sluice_f2b_rust_response -trimpath -o /tmp/f2b-rust-core ./tests/integration/strict_loop/routerwrapper
//	SLUICE_F2B_GO_CORE=/tmp/f2b-go-core \
//	SLUICE_F2B_RUST_CORE=/tmp/f2b-rust-core \
//	go test ./tests/integration -run '^TestF2bResponseDifferential$' -count=1 -v
//
// With only SLUICE_F2B_GO_CORE set, the harness still runs the complete corpus
// baseline-vs-baseline and then reports the test as SKIPPED, never PASSED: it
// proves the fixture loader, process harness, normalization and diff report,
// not the Rust response cutover. Two distinct paths with the same SHA-256 are
// also self-parity only, even when one file was copied from the other.
//
// A candidate is a differential only when its test wrapper proves, per
// executed scenario, that the Rust operations actually ran. The wrapper receives
// SLUICE_F2B_RESPONSE_EVIDENCE naming a private JSONL file and must append one
// record for each operation that actually entered the Rust boundary, before the
// client response completes:
//
//	{"version":1,"nonce":"<X-Sluice-F2B-Evidence request header>",
//	 "operation":"response-events-decode"|"response-events-encode"|
//	             "stream-events-decode"|"stream-events-encode",
//	 "upstream":"<source protocol>","client":"<target protocol>","stream":true|false}
//
// A matching decode record is required; successful conversions also require
// a matching encode record and successful client output. Duplicate operation
// records are rejected. A startup banner, an inherited environment
// variable or a wrapper log is not evidence. The harness fails closed when the
// record is absent or does not match the scenario. Two paths are labeled
// explicitly instead of claiming Rust parity: the stateless same-protocol
// Responses exact-bytes passthrough (2xx response or committed 200 stream), and
// a non-2xx HTTP error classified before any response/stream codec is selected.
// Neither may claim a Rust response operation.
//
// A comma-separated SLUICE_F2B_CASES may name exact fixture IDs for a short
// exact-ID smoke run. There are no wildcard or prefix filters. Exact-ID runs
// and partial -run subtest selections are labeled SMOKE and skipped as verdicts.
//
// The stream comparison is exact apart from documented generated values at
// protocol envelope paths: runtime-generated identities and clock fields.
// Cross-frame identities remain consistent. Everything else is compared as
// exact JSON (native types, array order, lossless decimals, tool arguments,
// semantic tool IDs and numbers) or ordered complete client frames. The
// upstream write/flush partition schedule is varied per fixture; the Core's own
// TCP read boundaries remain nondeterministic here. The decoder-level
// generated-frame/read-partition check lives in f2b_stream_differential_test.go.

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"sluice/internal/credentials"
	"sluice/internal/platform"
	"sluice/internal/protocol"
)

const (
	f2bGoCoreEnv               = "SLUICE_F2B_GO_CORE"
	f2bRustCoreEnv             = "SLUICE_F2B_RUST_CORE"
	f2bCaseFilterEnv           = "SLUICE_F2B_CASES"
	f2bEvidenceEnv             = "SLUICE_F2B_RESPONSE_EVIDENCE"
	f2bEvidenceHeader          = "X-Sluice-F2B-Evidence"
	f2bEvidenceVersion         = 1
	f2bOperationResponseDecode = "response-events-decode"
	f2bOperationResponseEncode = "response-events-encode"
	f2bOperationStreamDecode   = "stream-events-decode"
	f2bOperationStreamEncode   = "stream-events-encode"
	f2bSessionID               = "F2B_RESPONSE_DIFFERENTIAL"
	f2bMaxResponseBytes        = 32 << 20
)

// f2bResponseCase is one conversation response or response-shaped error case
// selected from the fixture corpus. It contains only wire inputs the Core sees;
// the fixture expectation is not passed to either side.
type f2bResponseCase struct {
	id            string
	kind          string
	upstream      protocol.ID
	client        protocol.ID
	upstreamModel string
	stream        bool

	clientBody     []byte
	upstreamBody   []byte
	upstreamStatus int
	retryAfter     string
	// allowReadError is the fixture's explicit permission for a committed
	// stream to abort its client read. A differential never grants it by
	// default and never treats two identical read failures as parity.
	allowReadError bool
}

// rawResponsesPassthrough is the settled stateless exact-bytes Go path for a
// same-protocol Responses 2xx response or committed 200 stream. No Rust
// response or stream operation runs for it, so it is excluded from evidence.
// A non-2xx HTTP error is classified and re-encoded on the ordinary error path,
// not this bypass.
func (c f2bResponseCase) rawResponsesPassthrough() bool {
	if c.upstream != protocol.OpenAIResponses || c.client != protocol.OpenAIResponses {
		return false
	}
	return !c.httpErrorClassificationOnly()
}

// httpErrorClassificationOnly covers a non-2xx upstream reply. The relay
// classifies and re-encodes it before any response/stream codec is selected, so
// no Rust response operation exists for the wrapper to observe.
func (c f2bResponseCase) httpErrorClassificationOnly() bool {
	return c.kind == "error" && c.upstreamStatus != 0 && !f2bHTTPSuccess(c.upstreamStatus)
}

func f2bHTTPSuccess(status int) bool { return status >= 200 && status < 300 }

func (c f2bResponseCase) rustResponseRequired() bool {
	return !c.rawResponsesPassthrough() && !c.httpErrorClassificationOnly()
}

func (c f2bResponseCase) evidenceOperationAllowed(operation string) bool {
	decode, encode := c.evidenceOperations()
	return operation == decode || operation == encode
}

func (c f2bResponseCase) evidenceOperations() (decode, encode string) {
	if c.stream {
		return f2bOperationStreamDecode, f2bOperationStreamEncode
	}
	return f2bOperationResponseDecode, f2bOperationResponseEncode
}

type f2bSelectionSummary struct {
	total       int
	response    int
	err         int
	stream      int
	nonStream   int
	embedded200 int
	decision    int
}

// TestF2bResponseDifferentialFixtureSelection makes the inventory explicit
// without executing a differential. It proves the harness would not silently
// drop a conversation response, a response-shaped error, or one output mode.
func TestF2bResponseDifferentialFixtureSelection(t *testing.T) {
	cases, summary := f2bLoadResponseCases(t)
	if len(cases) != summary.total {
		t.Fatalf("selected %d cases but summary counted %d", len(cases), summary.total)
	}
	if summary.response == 0 || summary.err == 0 {
		t.Fatalf("response=%d error=%d; both corpus kinds are required", summary.response, summary.err)
	}
	if summary.stream == 0 || summary.nonStream == 0 {
		t.Fatalf("stream=%d non-stream=%d; both output modes are required", summary.stream, summary.nonStream)
	}
	if summary.embedded200 == 0 {
		t.Fatal("no conversation fixture embeds an upstream failure in a 200 response")
	}
	ids := make(map[string]bool, len(cases))
	for _, c := range cases {
		if ids[c.id] {
			t.Fatalf("duplicate fixture id %q", c.id)
		}
		ids[c.id] = true
		if protocol.IsDecision(c.upstream) || protocol.IsDecision(c.client) {
			t.Fatalf("%s selected a decision-family protocol", c.id)
		}
	}
	t.Logf("F2b response differential inventory: %d cases (%d response, %d error; %d stream, %d non-stream; %d embedded 200 errors); %d decision-family fixtures outside the cutover",
		summary.total, summary.response, summary.err, summary.stream, summary.nonStream, summary.embedded200, summary.decision)
}

// f2bLoadResponseCases inventories the whole corpus, strict-decodes every case
// with empty skip manifests, then selects conversation response and
// response-shaped error cases. The normalization on both sides is the same
// inventory the normal conformance replay uses.
func f2bLoadResponseCases(t testing.TB) ([]f2bResponseCase, f2bSelectionSummary) {
	t.Helper()
	inventory := loadConformanceInventory(t)
	all, err := prepareConformanceReplay(t, inventory, []byte("[]"), []byte("[]"))
	if err != nil {
		t.Fatalf("prepare F2b response inventory: %v", err)
	}
	var cases []f2bResponseCase
	var summary f2bSelectionSummary
	for _, c := range all {
		switch c.kind {
		case "response":
			if c.response == nil {
				t.Fatalf("%s: response case was not decoded", c.id)
			}
			if protocol.IsDecision(c.response.Upstream) || protocol.IsDecision(c.response.Client) {
				summary.decision++
				continue
			}
			cases = append(cases, f2bResponseCase{
				id:             c.id,
				kind:           c.kind,
				upstream:       c.response.Upstream,
				client:         c.response.Client,
				upstreamModel:  c.response.UpstreamModel,
				stream:         c.response.Stream,
				clientBody:     bytes.Clone(c.response.ClientBody),
				upstreamBody:   []byte(c.response.UpstreamBody),
				upstreamStatus: http.StatusOK,
			})
		case "error":
			if c.error == nil {
				t.Fatalf("%s: error case was not decoded", c.id)
			}
			if protocol.IsDecision(c.error.Upstream) || protocol.IsDecision(c.error.Client) {
				summary.decision++
				continue
			}
			if c.error.Format != 1 {
				// Format 2 is decision-only, already counted above.
				summary.decision++
				continue
			}
			if len(bytes.TrimSpace([]byte(c.error.UpstreamBody))) == 0 {
				t.Fatalf("%s: conversation error case has no upstream body", c.id)
			}
			cases = append(cases, f2bResponseCase{
				id:             c.id,
				kind:           c.kind,
				upstream:       c.error.Upstream,
				client:         c.error.Client,
				upstreamModel:  c.error.UpstreamModel,
				stream:         c.error.Stream,
				clientBody:     bytes.Clone(c.error.ClientBody),
				upstreamBody:   []byte(c.error.UpstreamBody),
				upstreamStatus: c.error.UpstreamStatus,
				retryAfter:     c.error.Expect.RetryAfter,
				allowReadError: c.error.Expect.AllowReadError,
			})
		}
	}
	sort.Slice(cases, func(i, j int) bool {
		if cases[i].upstreamModel != cases[j].upstreamModel {
			return cases[i].upstreamModel < cases[j].upstreamModel
		}
		if cases[i].upstream != cases[j].upstream {
			return cases[i].upstream < cases[j].upstream
		}
		return cases[i].id < cases[j].id
	})
	summary.total = len(cases)
	for _, c := range cases {
		if c.kind == "response" {
			summary.response++
		} else {
			summary.err++
		}
		if c.stream {
			summary.stream++
		} else {
			summary.nonStream++
		}
		if c.kind == "error" && c.upstreamStatus == http.StatusOK {
			summary.embedded200++
		}
	}
	return cases, summary
}

// f2bFilterCases applies the optional exact-ID smoke filter. The bool reports
// that the run is an exact-ID subset rather than the complete inventory, so a
// pass is labeled SMOKE instead of a full differential verdict.
func f2bFilterCases(t testing.TB, cases []f2bResponseCase) ([]f2bResponseCase, bool) {
	t.Helper()
	raw := strings.TrimSpace(os.Getenv(f2bCaseFilterEnv))
	if raw == "" {
		return cases, false
	}
	wanted := map[string]bool{}
	for _, id := range strings.Split(raw, ",") {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		wanted[id] = true
	}
	if len(wanted) == 0 {
		t.Fatalf("%s contains no fixture IDs", f2bCaseFilterEnv)
	}
	known := make(map[string]bool, len(cases))
	for _, c := range cases {
		known[c.id] = true
	}
	for id := range wanted {
		if !known[id] {
			t.Fatalf("%s names %q, which is not a selected conversation response fixture", f2bCaseFilterEnv, id)
		}
	}
	selected := make([]f2bResponseCase, 0, len(wanted))
	for _, c := range cases {
		if wanted[c.id] {
			selected = append(selected, c)
		}
	}
	return selected, true
}

// TestF2bResponseDifferential is the opt-in comparator. Both sides are real
// prebuilt Core binaries with isolated state and an owned loopback upstream.
// The same client request, upstream reply and write/flush partition are used
// for both.
func TestF2bResponseDifferential(t *testing.T) {
	baselinePath := strings.TrimSpace(os.Getenv(f2bGoCoreEnv))
	candidatePath := strings.TrimSpace(os.Getenv(f2bRustCoreEnv))
	if baselinePath == "" && candidatePath == "" {
		t.Skipf("NOT_RUN: set %s and %s to prebuilt Core binaries; %s (default) or %s (self-parity) may be omitted only when checking harness readiness", f2bGoCoreEnv, f2bRustCoreEnv, f2bRustCoreEnv, f2bGoCoreEnv)
	}
	if baselinePath == "" && candidatePath != "" {
		t.Fatalf("%s is set but %s is not; the frozen Go baseline is required", f2bRustCoreEnv, f2bGoCoreEnv)
	}
	baseline, err := f2bExecutable(baselinePath)
	if err != nil {
		t.Fatalf("%s: %v", f2bGoCoreEnv, err)
	}
	selfParity := candidatePath == ""
	if selfParity {
		candidatePath = baselinePath
	}
	candidate, err := f2bExecutable(candidatePath)
	if err != nil {
		t.Fatalf("%s: %v", f2bRustCoreEnv, err)
	}
	baselineSHA := f2bFileSHA(t, baseline)
	candidateSHA := f2bFileSHA(t, candidate)
	if baselineSHA == candidateSHA {
		selfParity = true
	}

	cases, smoke := f2bFilterCases(t, f2bLoadResponseCasesOnly(t))
	if len(cases) == 0 {
		t.Fatal("no F2b response cases selected")
	}
	t.Logf("F2b differential inputs: %s %s sha256=%s; %s %s sha256=%s; self-parity=%t",
		f2bGoCoreEnv, baseline, baselineSHA, f2bRustCoreEnv, candidate, candidateSHA, selfParity)
	if selfParity {
		t.Logf("SELF-PARITY ONLY: the candidate has the same SHA-256 as the baseline artifact (or no candidate was supplied); this run proves the loader, isolated Core launch, request/reply path and exact comparator, not a Rust response cutover")
	}
	if smoke {
		t.Logf("SMOKE: exact-ID subset selected %d of the complete fixture inventory; this is not a full-corpus verdict", len(cases))
	}
	runNonce := f2bRunNonce(t)
	var planned, matched, rustScenarios, rawResponses, httpErrors, mismatches int
	for _, c := range cases {
		c := c
		schedules := f2bWriteSchedules(c)
		for _, schedule := range schedules {
			schedule := schedule
			name := c.id + "/" + schedule.name
			planned++
			t.Run(f2bSubtestName(name), func(t *testing.T) {
				nonce := f2bEvidenceNonce(runNonce, &c, schedule)
				left := f2bStartCoreForCase(t, "baseline", baseline, &c, false)
				// The candidate always receives the evidence channel, including
				// both labeled exceptions: claiming a Rust operation there is
				// itself a contract failure.
				right := f2bStartCoreForCase(t, "candidate", candidate, &c, !selfParity)
				defer left.close(t)
				defer right.close(t)

				goOut := left.exchange(t, &c, schedule, nonce)
				rustOut := right.exchange(t, &c, schedule, nonce)
				if !selfParity {
					if c.rustResponseRequired() {
						right.requireEvidence(t, &c, nonce, c.stream && f2bStreamHasOutput(c.client, rustOut))
					} else {
						right.rejectEvidence(t)
					}
				}
				diffs := f2bCompareHTTPOutcomes(t, &c, goOut, rustOut)
				for _, diff := range diffs {
					t.Errorf("%s", diff)
				}
				if len(diffs) != 0 {
					mismatches += len(diffs)
					return
				}
				matched++
				if c.rawResponsesPassthrough() {
					rawResponses++
					t.Logf("%s: raw Responses exact-bytes passthrough (no Rust response operation)", c.id)
					return
				}
				if c.httpErrorClassificationOnly() {
					httpErrors++
					t.Logf("%s: HTTP error classification outside the response event cutover (no Rust response operation)", c.id)
					return
				}
				if !selfParity {
					rustScenarios++
				}
				if c.stream {
					t.Logf("%s: status=%d stream=%q terminal=%t frames=%d", c.id, goOut.status, goOut.contentType, goOut.terminal, goOut.frames)
				} else {
					t.Logf("%s: status=%d content-type=%q bytes=%d", c.id, goOut.status, goOut.contentType, len(goOut.body))
				}
			})
		}
	}
	if mismatches != 0 {
		t.Fatalf("F2b response differential reported %d mismatch(es); see the subtests above", mismatches)
	}
	if t.Failed() {
		// A subtest can fail closed on missing/mismatched operation evidence
		// without incrementing the byte-level mismatch count. Never print a
		// parity verdict after any scenario failed.
		t.Fatalf("F2b response differential did not complete; see the failed subtests above")
	}
	if selfParity {
		t.Skipf("SELF-PARITY ONLY: %d/%d selected scenarios matched baseline-vs-baseline; no distinct Rust candidate, not cutover evidence", matched, planned)
	}
	if matched != planned || smoke || rustScenarios == 0 {
		t.Skipf("SMOKE ONLY: %d/%d selected scenarios matched; %d proved Rust operations; %d raw Responses passthrough; %d HTTP error classification only; not full-corpus cutover evidence", matched, planned, rustScenarios, rawResponses, httpErrors)
	}
	t.Logf("F2b response differential: %d/%d scenarios matched; %d proved Rust operations; %d raw Responses passthrough and %d HTTP error classification only (neither is Rust evidence)", matched, planned, rustScenarios, rawResponses, httpErrors)
}

func f2bLoadResponseCasesOnly(t testing.TB) []f2bResponseCase {
	t.Helper()
	cases, _ := f2bLoadResponseCases(t)
	return cases
}

func f2bExecutable(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(abs)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0111 == 0 {
		return "", fmt.Errorf("%s is not an executable regular file", abs)
	}
	return abs, nil
}

func f2bFileSHA(t testing.TB, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func f2bRunNonce(t testing.TB) string {
	t.Helper()
	var raw [12]byte
	if _, err := rand.Read(raw[:]); err != nil {
		t.Fatalf("generate F2b evidence nonce: %v", err)
	}
	return hex.EncodeToString(raw[:])
}

func f2bEvidenceNonce(run string, c *f2bResponseCase, schedule f2bWriteSchedule) string {
	return run + ":" + c.id + ":" + schedule.name
}

// f2bWriteSchedule is one deterministic upstream write/flush partition. The
// Core's read boundaries are not controlled by the peer; equal output across
// these schedules is a peer-write invariant, not a decoder read-partition
// proof. The decoder-level proof is in f2b_stream_differential_test.go.
type f2bWriteSchedule struct {
	name string
	// whole sends the complete body in one write.
	whole bool
	// fixed sends at most fixed bytes per write.
	fixed int
	// seed selects 1..37-byte writes when fixed is zero and whole is false.
	seed int64
}

func (s f2bWriteSchedule) sizes(length int) []int {
	if length <= 0 {
		return nil
	}
	if s.whole {
		return []int{length}
	}
	var sizes []int
	random := newF2BRand(s.seed)
	for length > 0 {
		size := s.fixed
		if size <= 0 {
			size = 1 + random.intn(37)
		}
		if size > length {
			size = length
		}
		sizes = append(sizes, size)
		length -= size
	}
	return sizes
}

func f2bWriteSchedules(c f2bResponseCase) []f2bWriteSchedule {
	if !c.stream {
		return []f2bWriteSchedule{{name: "whole", whole: true}}
	}
	return []f2bWriteSchedule{
		{name: "fixed7", fixed: 7},
		{name: "random", seed: f2bSeed(c.id)},
	}
}

// newF2BRand is a tiny local deterministic source. It keeps the schedule
// independent of math/rand's versioned sequence and test ordering.
type f2bRand struct{ state uint64 }

func newF2BRand(seed int64) *f2bRand {
	return &f2bRand{state: uint64(seed)*6364136223846793005 + 1442695040888963407}
}

func (r *f2bRand) next() uint64 {
	r.state = r.state*6364136223846793005 + 1442695040888963407
	return r.state >> 33
}

func (r *f2bRand) intn(n int) int { return int(r.next() % uint64(n)) }

func f2bSeed(id string) int64 {
	var seed uint64 = 1469598103934665603
	for i := 0; i < len(id); i++ {
		seed ^= uint64(id[i])
		seed *= 1099511628211
	}
	return int64(seed)
}

func f2bSubtestName(name string) string {
	replacer := strings.NewReplacer("/", "_", " ", "_")
	return replacer.Replace(name)
}

// f2bCoreProcess owns one external Core and its owned loopback upstream.
type f2bCoreProcess struct {
	label  string
	binary string
	model  string
	out    protocol.ID

	root         string
	stateDir     string
	config       string
	dataAddr     string
	control      string
	upstream     *protocolFake
	client       *http.Client
	stdout       *syncBuffer
	stderr       *syncBuffer
	evidenceFile string
	cmd          *exec.Cmd
	cancel       context.CancelFunc
	done         chan error
	closeOnce    sync.Once
}

func f2bStartCoreForCase(t *testing.T, label, binary string, c *f2bResponseCase, evidence bool) *f2bCoreProcess {
	t.Helper()
	f := &f2bCoreProcess{
		label:  label,
		binary: binary,
		model:  c.upstreamModel,
		out:    c.upstream,
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("%s: resolve temporary root: %v", label, err)
	}
	if err := os.Chmod(root, 0700); err != nil {
		t.Fatalf("%s: private root: %v", label, err)
	}
	f.root = root
	f.stateDir = filepath.Join(root, "state")
	if err := platform.EnsurePrivateDir(f.stateDir); err != nil {
		t.Fatalf("%s: private state: %v", label, err)
	}
	f.config = filepath.Join(root, "config.toml")
	if evidence {
		f.evidenceFile = filepath.Join(root, "response-evidence.jsonl")
	}
	f.upstream = newProtocolFake(t)
	f.dataAddr, f.control = freeLoopbackPair(t)
	f.client = &http.Client{
		Transport:     noProxyTransport(http.DefaultTransport),
		Timeout:       waitBudget(15 * time.Second),
		CheckRedirect: f2bRejectRedirect,
	}
	f.stdout, f.stderr = &syncBuffer{}, &syncBuffer{}

	for name, value := range map[string]string{
		platform.SecretDataToken:      protocolDataToken,
		platform.SecretControlToken:   protocolControlToken,
		platform.SecretSessionHMACKey: t16HMACKey,
	} {
		if err := platform.WritePrivateFile(filepath.Join(f.stateDir, name), []byte(value)); err != nil {
			t.Fatalf("%s: write private state: %v", label, err)
		}
	}
	if _, err := credentials.WriteRouter(filepath.Join(f.stateDir, "router.json"),
		protocolRouterDocumentWithModel(c.upstream, protocolBaseURL(c.upstream, f.upstream.URL), c.upstreamModel)); err != nil {
		t.Fatalf("%s: write router document: %v", label, err)
	}
	configBody := fmt.Sprintf("schema_version = 4\n[server]\ndata_addr = %q\ncontrol_addr = %q\n", f.dataAddr, f.control)
	if err := os.WriteFile(f.config, []byte(configBody), 0600); err != nil {
		t.Fatalf("%s: write server config: %v", label, err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	f.cancel = cancel
	f.cmd = exec.CommandContext(ctx, binary, "--config", f.config, "--state-dir", f.stateDir, "serve")
	f.cmd.Env = f2bChildEnv(t, f.root, f.evidenceFile)
	f.cmd.Dir = f.root
	f.cmd.Stdout, f.cmd.Stderr = f.stdout, f.stderr
	f.done = make(chan error, 1)
	if err := f.cmd.Start(); err != nil {
		cancel()
		t.Fatalf("%s: start Core: %v", label, err)
	}
	t.Cleanup(func() { f.close(t) })
	go func() { f.done <- f.cmd.Wait() }()

	deadline := time.Now().Add(waitBudget(20 * time.Second))
	for time.Now().Before(deadline) {
		if strings.Contains(f.stdout.String(), "sluice serving") {
			return f
		}
		select {
		case err := <-f.done:
			f.done <- err
			t.Fatalf("%s: Core exited during startup: %v stderr=%s", label, err, f.stderr.String())
		default:
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	t.Fatalf("%s: Core start timeout; stderr=%s", label, f.stderr.String())
	return nil
}

func (f *f2bCoreProcess) close(t *testing.T) {
	t.Helper()
	f.closeOnce.Do(func() {
		if f.cmd == nil || f.cmd.Process == nil {
			return
		}
		_ = f.cmd.Process.Signal(os.Interrupt)
		select {
		case err := <-f.done:
			if err != nil && !errors.Is(err, os.ErrProcessDone) {
				t.Logf("%s: Core shutdown: %v stderr=%s", f.label, err, f.stderr.String())
			}
		case <-time.After(waitBudget(20 * time.Second)):
			_ = f.cmd.Process.Kill()
			<-f.done
			t.Errorf("%s: Core did not stop after interrupt", f.label)
		}
		if f.cancel != nil {
			f.cancel()
		}
		if f.upstream != nil {
			f.upstream.close()
		}
	})
}

// f2bChildEnv is a minimal allowlist. It never copies the caller's environment:
// an inherited HOME, provider key, proxy, credential path or router instance
// must not reach the Core under test. Only process-path variables a platform
// needs to launch, a private temporary root and the explicit synthetic test
// values are passed.
func f2bChildEnv(t testing.TB, root, evidenceFile string) []string {
	t.Helper()
	tmp := filepath.Join(root, "tmp")
	for _, dir := range []string{tmp, filepath.Join(root, "appdata"), filepath.Join(root, "localappdata"),
		filepath.Join(root, "data-home"), filepath.Join(root, "config-home"), filepath.Join(root, "state-home")} {
		if err := platform.EnsurePrivateDir(dir); err != nil {
			t.Fatalf("private child directory: %v", err)
		}
	}
	env := make([]string, 0, 24)
	for _, name := range []string{"PATH", "SYSTEMROOT", "WINDIR", "COMSPEC", "PATHEXT"} {
		if value, ok := os.LookupEnv(name); ok && value != "" {
			env = append(env, name+"="+value)
		}
	}
	env = append(env,
		"HOME="+root,
		"USERPROFILE="+root,
		"APPDATA="+filepath.Join(root, "appdata"),
		"LOCALAPPDATA="+filepath.Join(root, "localappdata"),
		"XDG_DATA_HOME="+filepath.Join(root, "data-home"),
		"XDG_CONFIG_HOME="+filepath.Join(root, "config-home"),
		"XDG_STATE_HOME="+filepath.Join(root, "state-home"),
		"TMPDIR="+tmp,
		"TMP="+tmp,
		"TEMP="+tmp,
		"LANG=C",
		"LC_ALL=C",
		"ROUTER_TEST_INSTANCE=1",
		"STRICT_LOOP_CONTAINER="+root,
		"PROTOCOL_FAKE_KEY="+protocolProviderKey,
	)
	if evidenceFile != "" {
		env = append(env, f2bEvidenceEnv+"="+evidenceFile)
	}
	return env
}

// f2bRejectRedirect never follows a redirect. A non-loopback target is an
// explicit error, and a loopback target is returned to the caller as the final
// response instead of being followed.
func f2bRejectRedirect(req *http.Request, _ []*http.Request) error {
	if !f2bLoopbackHost(req.URL.Host) {
		return fmt.Errorf("refusing non-loopback redirect to %s", req.URL.Redacted())
	}
	return http.ErrUseLastResponse
}

func f2bLoopbackHost(hostport string) bool {
	host := hostport
	if split, _, err := net.SplitHostPort(hostport); err == nil {
		host = split
	}
	host = strings.Trim(host, "[]")
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// f2bEvidenceRecord is the candidate wrapper's per-scenario proof that the
// configured Rust response operation ran. It is a test-only side channel, not
// a production setting: the Core must write it only after the actual operation
// returned for the request carrying the matching X-Sluice-F2B-Evidence header.
type f2bEvidenceRecord struct {
	Version   int    `json:"version"`
	Nonce     string `json:"nonce"`
	Operation string `json:"operation"`
	Upstream  string `json:"upstream"`
	Client    string `json:"client"`
	Stream    bool   `json:"stream"`
}

func f2bParseEvidence(raw []byte) ([]f2bEvidenceRecord, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	var records []f2bEvidenceRecord
	for {
		var record f2bEvidenceRecord
		err := decoder.Decode(&record)
		if errors.Is(err, io.EOF) {
			return records, nil
		}
		if err != nil {
			return nil, err
		}
		records = append(records, record)
	}
}

func f2bValidateEvidence(records []f2bEvidenceRecord, c *f2bResponseCase, nonce string, streamOutput bool) error {
	if len(records) == 0 {
		return errors.New("no response-operation evidence record")
	}
	scenario := "non-stream"
	if c.stream {
		scenario = "stream"
	}
	operations := map[string]bool{}
	for _, record := range records {
		switch {
		case record.Version != f2bEvidenceVersion:
			return fmt.Errorf("version=%d want %d", record.Version, f2bEvidenceVersion)
		case record.Nonce != nonce:
			return fmt.Errorf("nonce=%q want %q", record.Nonce, nonce)
		case !c.evidenceOperationAllowed(record.Operation):
			return fmt.Errorf("operation=%q is not allowed for this %s scenario", record.Operation, scenario)
		case record.Upstream != string(c.upstream):
			return fmt.Errorf("upstream=%q want %q", record.Upstream, c.upstream)
		case record.Client != string(c.client):
			return fmt.Errorf("client=%q want %q", record.Client, c.client)
		case record.Stream != c.stream:
			return fmt.Errorf("stream=%t want %t", record.Stream, c.stream)
		}
		if operations[record.Operation] {
			return fmt.Errorf("duplicate operation record %q", record.Operation)
		}
		operations[record.Operation] = true
	}
	decode, encode := c.evidenceOperations()
	if !operations[decode] {
		return fmt.Errorf("missing %s evidence", decode)
	}
	if (c.kind == "response" || streamOutput) && !operations[encode] {
		return fmt.Errorf("missing %s evidence for converted output", encode)
	}
	return nil
}

const f2bEvidenceContractHelp = "the candidate test wrapper must write one JSONL record per Rust operation actually entered; see the F2b response differential header"

func (f *f2bCoreProcess) requireEvidence(t *testing.T, c *f2bResponseCase, nonce string, streamOutput bool) {
	t.Helper()
	if f.evidenceFile == "" {
		t.Fatalf("%s: no evidence channel was configured; refusing to claim Rust parity. %s", c.id, f2bEvidenceContractHelp)
	}
	raw, err := os.ReadFile(f.evidenceFile)
	if err != nil {
		t.Fatalf("%s: candidate did not provide response-operation evidence (%v); refusing to claim Rust parity. %s", c.id, err, f2bEvidenceContractHelp)
	}
	records, err := f2bParseEvidence(raw)
	if err != nil {
		t.Fatalf("%s: malformed response-operation evidence at %s: %v; %s", c.id, f.evidenceFile, err, f2bEvidenceContractHelp)
	}
	if err := f2bValidateEvidence(records, c, nonce, streamOutput); err != nil {
		t.Fatalf("%s: response-operation evidence failed: %v; %s", c.id, err, f2bEvidenceContractHelp)
	}
}

func (f *f2bCoreProcess) rejectEvidence(t *testing.T) {
	t.Helper()
	if f.evidenceFile == "" {
		return
	}
	raw, err := os.ReadFile(f.evidenceFile)
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	if err != nil {
		t.Fatalf("%s: read raw Responses evidence: %v", f.label, err)
	}
	records, err := f2bParseEvidence(raw)
	if err != nil {
		t.Fatalf("%s: malformed raw Responses evidence: %v", f.label, err)
	}
	if len(records) != 0 {
		t.Fatalf("%s: this scenario is outside the Rust response operation and must not claim one, found %d record(s)", f.label, len(records))
	}
}

func f2bReply(c *f2bResponseCase, schedule f2bWriteSchedule) func(http.ResponseWriter, *http.Request) {
	return func(w http.ResponseWriter, _ *http.Request) {
		descriptor, _ := protocol.Lookup(c.upstream)
		contentType := "application/json"
		if c.stream {
			contentType = descriptor.StreamContentType
		}
		w.Header().Set("Content-Type", contentType)
		status := c.upstreamStatus
		if status == 0 {
			status = http.StatusOK
		}
		if status == http.StatusTooManyRequests && c.retryAfter != "" {
			w.Header().Set("Retry-After", c.retryAfter)
		}
		w.WriteHeader(status)
		flusher, _ := w.(http.Flusher)
		offset := 0
		for _, size := range schedule.sizes(len(c.upstreamBody)) {
			end := offset + size
			if end > len(c.upstreamBody) {
				end = len(c.upstreamBody)
			}
			_, _ = w.Write(c.upstreamBody[offset:end])
			if flusher != nil {
				flusher.Flush()
			}
			offset = end
		}
	}
}

type f2bHTTPOutcome struct {
	status      int
	contentType string
	retryAfter  string
	body        []byte
	readErr     error
	requestErr  error
	sends       int
	sendPath    string
	terminal    bool
	frames      int
}

func f2bStreamHasOutput(client protocol.ID, out f2bHTTPOutcome) bool {
	if out.status != http.StatusOK {
		return false
	}
	for _, frame := range f2bParseStreamFrames(client, out.body) {
		if !frame.partial && frame.jsonData && len(frame.dataJSON.object) != 0 {
			return true
		}
	}
	return false
}

func f2bHasSuccessfulOutput(c *f2bResponseCase, out f2bHTTPOutcome) bool {
	if !f2bHTTPSuccess(out.status) {
		return false
	}
	if c.stream {
		return out.terminal && f2bStreamHasOutput(c.client, out)
	}
	value, err := parseExactConformanceJSON(out.body)
	return err == nil && value.kind == exactJSONObject && len(value.object) != 0
}

func (f *f2bCoreProcess) exchange(t *testing.T, c *f2bResponseCase, schedule f2bWriteSchedule, nonce string) f2bHTTPOutcome {
	t.Helper()
	before := len(f.upstream.Sends())
	f.upstream.SetReply(f2bReply(c, schedule))
	status, header, raw, requestErr, readErr := f.doRaw(t, c, nonce)
	sends := f.upstream.Sends()[before:]
	out := f2bHTTPOutcome{
		status:      status,
		contentType: header.Get("Content-Type"),
		retryAfter:  header.Get("Retry-After"),
		body:        raw,
		requestErr:  requestErr,
		readErr:     readErr,
		sends:       len(sends),
		terminal:    c.stream && status == http.StatusOK && f2bClientTerminal(c.client, raw),
		frames:      len(f2bParseStreamFrames(c.client, raw)),
	}
	if len(sends) > 0 {
		out.sendPath = sends[0].URL
	}
	return out
}

func (f *f2bCoreProcess) doRaw(t *testing.T, c *f2bResponseCase, nonce string) (int, http.Header, []byte, error, error) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, "http://"+f.dataAddr+protocolRoutes(c.client, c.stream), bytes.NewReader(c.clientBody))
	if err != nil {
		return 0, nil, nil, err, nil
	}
	for name, values := range protocolHeaders(c.client, f2bSessionID) {
		for _, value := range values {
			req.Header.Add(name, value)
		}
	}
	req.Header.Set(f2bEvidenceHeader, nonce)
	resp, err := f.client.Do(req)
	if err != nil {
		return 0, nil, nil, err, nil
	}
	defer resp.Body.Close()
	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, f2bMaxResponseBytes+1))
	if readErr == nil && len(raw) > f2bMaxResponseBytes {
		readErr = fmt.Errorf("client response exceeded %d bytes", f2bMaxResponseBytes)
	}
	return resp.StatusCode, resp.Header.Clone(), raw, nil, readErr
}

// f2bCompareHTTPOutcomes is the exact differential comparator. It never returns
// nil on a real difference, and its forced-mismatch hook is what the negative
// self-test drives.
func f2bCompareHTTPOutcomes(t *testing.T, c *f2bResponseCase, baseline, candidate f2bHTTPOutcome) []string {
	t.Helper()
	if f2bForceMismatch != nil {
		f2bForceMismatch(&candidate)
	}
	var diffs []string
	diff := func(format string, args ...any) {
		diffs = append(diffs, fmt.Sprintf("%s: %s", c.id, fmt.Sprintf(format, args...)))
	}
	if (baseline.requestErr == nil) != (candidate.requestErr == nil) {
		diff("client request error presence differs: baseline=%v candidate=%v", baseline.requestErr, candidate.requestErr)
	} else if baseline.requestErr != nil {
		if baseline.requestErr.Error() != candidate.requestErr.Error() {
			diff("client request error=%v want %v", candidate.requestErr, baseline.requestErr)
		}
		// Equal connection failures are not a parity result: neither side
		// delivered the synthetic request to its owned upstream.
		diff("client request failed on both sides (%v); a differential requires a delivered request", baseline.requestErr)
	}
	if baseline.status != candidate.status {
		diff("client status=%d want %d", candidate.status, baseline.status)
	}
	if baseline.contentType != candidate.contentType {
		diff("client Content-Type=%q want %q", candidate.contentType, baseline.contentType)
	}
	if baseline.retryAfter != candidate.retryAfter {
		diff("client Retry-After=%q want %q", candidate.retryAfter, baseline.retryAfter)
	}
	if baseline.readErr != nil || candidate.readErr != nil {
		switch {
		case !c.allowReadError:
			diff("client read failed but the fixture does not allow_read_error: baseline=%v candidate=%v", baseline.readErr, candidate.readErr)
		case (baseline.readErr == nil) != (candidate.readErr == nil):
			diff("client read failure presence differs: baseline=%v candidate=%v", baseline.readErr, candidate.readErr)
		}
	}
	if baseline.sends != 1 || candidate.sends != 1 {
		diff("upstream sends baseline=%d candidate=%d; want exactly one fake upstream call on each side", baseline.sends, candidate.sends)
	}
	if baseline.sendPath != candidate.sendPath {
		diff("upstream path=%q want %q", candidate.sendPath, baseline.sendPath)
	}
	if c.stream && baseline.terminal != candidate.terminal {
		diff("client success terminal=%t want %t", candidate.terminal, baseline.terminal)
	}

	if c.rawResponsesPassthrough() {
		if !bytes.Equal(baseline.body, candidate.body) {
			diff("raw Responses passthrough bytes differ:\n baseline=%s\n candidate=%s", f2bClip(baseline.body), f2bClip(candidate.body))
		}
		return diffs
	}
	if c.kind == "response" && (!f2bHasSuccessfulOutput(c, baseline) || !f2bHasSuccessfulOutput(c, candidate)) {
		diff("successful conversion requires client output on both sides (status: baseline=%d candidate=%d)", baseline.status, candidate.status)
	}

	upstreamIDs := f2bUpstreamIDs(c)
	if c.stream && baseline.status == http.StatusOK && candidate.status == http.StatusOK {
		return append(diffs, f2bCompareClientStreams(t, c.client, baseline.body, candidate.body, upstreamIDs)...)
	}
	if diff := f2bCompareJSONBody(t, c, baseline.body, candidate.body, upstreamIDs); diff != "" {
		diffs = append(diffs, diff)
	}
	return diffs
}

var f2bForceMismatch func(*f2bHTTPOutcome)

// f2bCompareJSONBody compares two complete JSON bodies after the minimum
// documented normalization: runtime-generated identities and clock fields at
// protocol envelope paths. Everything else keeps native JSON types, array
// order, exact decimal value, tool arguments and semantic tool IDs.
func f2bCompareJSONBody(t *testing.T, c *f2bResponseCase, baseline, candidate []byte, upstreamIDs map[string]bool) string {
	t.Helper()
	if len(bytes.TrimSpace(baseline)) == 0 && len(bytes.TrimSpace(candidate)) == 0 {
		return ""
	}
	left, lerr := parseExactConformanceJSON(baseline)
	right, rerr := parseExactConformanceJSON(candidate)
	if lerr != nil || rerr != nil {
		if !bytes.Equal(baseline, candidate) {
			return fmt.Sprintf("body differs (not exact JSON: baseline=%v candidate=%v):\n baseline=%s\n candidate=%s", lerr, rerr, f2bClip(baseline), f2bClip(candidate))
		}
		return ""
	}
	if c.kind == "error" {
		left = f2bNormalizeErrorJSON(c.client, left)
		right = f2bNormalizeErrorJSON(c.client, right)
	} else {
		leftNormalizer := newF2bVolatileNormalizer()
		rightNormalizer := newF2bVolatileNormalizer()
		left = f2bNormalizeClientJSON(c.client, left, leftNormalizer, upstreamIDs)
		right = f2bNormalizeClientJSON(c.client, right, rightNormalizer, upstreamIDs)
	}
	diffs := exactJSONDifferences(left, right, "$")
	if len(diffs) == 0 {
		return ""
	}
	return fmt.Sprintf("body differs:\n %s\n baseline=%s\n candidate=%s", strings.Join(diffs, "\n "), f2bClip(baseline), f2bClip(candidate))
}

func f2bClip(raw []byte) string {
	const max = 4096
	if len(raw) <= max {
		return string(raw)
	}
	return string(raw[:max]) + fmt.Sprintf("... (%d bytes)", len(raw))
}

// f2bUpstreamIDs collects IDs carried by the fixture's own upstream body, so
// those values stay exact while only newly generated identities normalize.
func f2bUpstreamIDs(c *f2bResponseCase) map[string]bool {
	ids := map[string]bool{}
	collect := func(raw []byte) {
		value, err := parseExactConformanceJSON(raw)
		if err != nil {
			return
		}
		f2bCollectExactIDs(value, ids)
	}
	if c.stream {
		for _, frame := range f2bParseStreamFrames(c.upstream, c.upstreamBody) {
			if frame.dataJSON.kind == exactJSONObject || frame.dataJSON.kind == exactJSONArray {
				f2bCollectExactIDs(frame.dataJSON, ids)
			}
		}
		return ids
	}
	collect(c.upstreamBody)
	return ids
}

func f2bCollectExactIDs(value exactJSONValue, ids map[string]bool) {
	switch value.kind {
	case exactJSONObject:
		for key, member := range value.object {
			switch key {
			case "id", "item_id", "call_id", "tool_call_id", "responseId":
				if member.kind == exactJSONString && member.text != "" {
					ids[member.text] = true
				}
			}
			f2bCollectExactIDs(member, ids)
		}
	case exactJSONArray:
		for _, member := range value.array {
			f2bCollectExactIDs(member, ids)
		}
	}
}

// f2bVolatileNormalizer assigns stable placeholders to generated identities
// within one side of one comparison. The same original value maps to the same
// placeholder in every frame; two different generated values never collapse to
// one, so a changed cross-frame reference stays visible.
type f2bVolatileNormalizer struct {
	ids  map[string]string
	next int
}

func newF2bVolatileNormalizer() *f2bVolatileNormalizer {
	return &f2bVolatileNormalizer{ids: map[string]string{}}
}

func (n *f2bVolatileNormalizer) generated(value string) exactJSONValue {
	placeholder, ok := n.ids[value]
	if !ok {
		n.next++
		// Strict JSON parsing rejects invalid UTF-8, so no supplied ID can
		// collide with this comparison-only marker.
		placeholder = fmt.Sprintf("\xff<generated:%d>", n.next)
		n.ids[value] = placeholder
	}
	return exactJSONValue{kind: exactJSONString, text: placeholder}
}

// generatedEnvelopeID normalizes a non-empty string at a documented generated
// envelope path. The value itself is opaque and differs between the Go and Rust
// generators; the path and JSON type, not a guessed alphabet, decide what is
// volatile.
func (n *f2bVolatileNormalizer) generatedEnvelopeID(value exactJSONValue, upstreamIDs map[string]bool) exactJSONValue {
	if value.kind == exactJSONString && value.text != "" && !upstreamIDs[value.text] {
		return n.generated(value.text)
	}
	return value
}

// generatedToolID additionally preserves every tool ID carried by the fixture.
// A newly generated tool-call identity is volatile; a semantic upstream ID is
// payload and stays exact.
func (n *f2bVolatileNormalizer) generatedToolID(value exactJSONValue, upstreamIDs map[string]bool) exactJSONValue {
	if value.kind == exactJSONString && value.text != "" && !upstreamIDs[value.text] && f2bGeneratedToolIDShape(value.text) {
		return n.generated(value.text)
	}
	return value
}

func f2bNormalizeUnixClock(value exactJSONValue) exactJSONValue {
	// Canonical nonzero decimals have no trailing zero digits, so any
	// negative exponent is fractional and must remain exact.
	if value.kind == exactJSONNumber && value.number.exponent >= 0 {
		return exactJSONValue{kind: exactJSONNumber, number: exactNumber{digits: "0"}}
	}
	return value
}

// f2bNormalizeClientJSON normalizes only documented generated fields at each
// protocol's own envelope paths. Payload JSON, tool arguments, semantic tool
// IDs and numbers are never rewritten.
func f2bNormalizeClientJSON(client protocol.ID, value exactJSONValue, n *f2bVolatileNormalizer, upstreamIDs map[string]bool) exactJSONValue {
	switch client {
	case protocol.OpenAIChat:
		return f2bNormalizeChatJSON(value, n, upstreamIDs)
	case protocol.OpenAIResponses:
		return f2bNormalizeResponsesJSON(value, n, upstreamIDs)
	case protocol.AnthropicMessages:
		return f2bNormalizeAnthropicJSON(value, n, upstreamIDs)
	case protocol.Gemini:
		return f2bNormalizeGeminiJSON(value, n, upstreamIDs)
	case protocol.Ollama:
		return f2bNormalizeOllamaJSON(value, n, upstreamIDs)
	default:
		return value
	}
}

func f2bNormalizeChatJSON(value exactJSONValue, n *f2bVolatileNormalizer, upstreamIDs map[string]bool) exactJSONValue {
	if value.kind != exactJSONObject {
		return value
	}
	if id, ok := value.object["id"]; ok {
		if suffix, ok := strings.CutPrefix(id.text, "chatcmpl-"); ok && f2bHex24(suffix) {
			value.object["id"] = n.generatedEnvelopeID(id, upstreamIDs)
		}
	}
	if created, ok := value.object["created"]; ok {
		value.object["created"] = f2bNormalizeUnixClock(created)
	}
	choices, ok := value.object["choices"]
	if !ok || choices.kind != exactJSONArray {
		return value
	}
	for i := range choices.array {
		choice := choices.array[i]
		if choice.kind != exactJSONObject {
			continue
		}
		for _, holder := range []string{"message", "delta"} {
			message, ok := choice.object[holder]
			if ok {
				choice.object[holder] = f2bNormalizeChatMessage(message, n, upstreamIDs)
			}
		}
		choices.array[i] = choice
	}
	value.object["choices"] = choices
	return value
}

func f2bNormalizeChatMessage(value exactJSONValue, n *f2bVolatileNormalizer, upstreamIDs map[string]bool) exactJSONValue {
	if value.kind != exactJSONObject {
		return value
	}
	calls, ok := value.object["tool_calls"]
	if !ok || calls.kind != exactJSONArray {
		return value
	}
	for i := range calls.array {
		call := calls.array[i]
		if call.kind != exactJSONObject {
			continue
		}
		if id, ok := call.object["id"]; ok {
			call.object["id"] = n.generatedToolID(id, upstreamIDs)
		}
		calls.array[i] = call
	}
	value.object["tool_calls"] = calls
	return value
}

func f2bNormalizeResponsesJSON(value exactJSONValue, n *f2bVolatileNormalizer, upstreamIDs map[string]bool) exactJSONValue {
	if value.kind != exactJSONObject {
		return value
	}
	if response, ok := value.object["response"]; ok {
		value.object["response"] = f2bNormalizeResponsesEnvelope(response, n, upstreamIDs)
	}
	if item, ok := value.object["item"]; ok {
		value.object["item"] = f2bNormalizeResponsesItem(item, n, upstreamIDs)
	}
	if itemID, ok := value.object["item_id"]; ok {
		value.object["item_id"] = n.generatedEnvelopeID(itemID, upstreamIDs)
	}
	if object, ok := value.object["object"]; ok && object.kind == exactJSONString && object.text == "response" {
		value = f2bNormalizeResponsesEnvelope(value, n, upstreamIDs)
	}
	return value
}

func f2bNormalizeResponsesEnvelope(value exactJSONValue, n *f2bVolatileNormalizer, upstreamIDs map[string]bool) exactJSONValue {
	if value.kind != exactJSONObject {
		return value
	}
	if id, ok := value.object["id"]; ok {
		value.object["id"] = n.generatedEnvelopeID(id, upstreamIDs)
	}
	if created, ok := value.object["created_at"]; ok {
		value.object["created_at"] = f2bNormalizeUnixClock(created)
	}
	if output, ok := value.object["output"]; ok && output.kind == exactJSONArray {
		for i := range output.array {
			output.array[i] = f2bNormalizeResponsesItem(output.array[i], n, upstreamIDs)
		}
		value.object["output"] = output
	}
	return value
}

func f2bNormalizeResponsesItem(value exactJSONValue, n *f2bVolatileNormalizer, upstreamIDs map[string]bool) exactJSONValue {
	if value.kind != exactJSONObject {
		return value
	}
	kind, _ := f2bExactString(value.object["type"])
	switch kind {
	case "message", "reasoning", "function_call":
		if id, ok := value.object["id"]; ok {
			value.object["id"] = n.generatedEnvelopeID(id, upstreamIDs)
		}
	}
	if kind == "function_call" {
		if callID, ok := value.object["call_id"]; ok {
			value.object["call_id"] = n.generatedToolID(callID, upstreamIDs)
		}
	}
	return value
}

func f2bNormalizeAnthropicJSON(value exactJSONValue, n *f2bVolatileNormalizer, upstreamIDs map[string]bool) exactJSONValue {
	if value.kind != exactJSONObject {
		return value
	}
	kind, _ := f2bExactString(value.object["type"])
	switch kind {
	case "message":
		if id, ok := value.object["id"]; ok {
			value.object["id"] = n.generatedEnvelopeID(id, upstreamIDs)
		}
		if content, ok := value.object["content"]; ok {
			value.object["content"] = f2bNormalizeAnthropicContent(content, n, upstreamIDs)
		}
	case "message_start":
		if message, ok := value.object["message"]; ok {
			if message.kind == exactJSONObject {
				if id, ok := message.object["id"]; ok {
					message.object["id"] = n.generatedEnvelopeID(id, upstreamIDs)
				}
			}
		}
	case "content_block_start":
		if block, ok := value.object["content_block"]; ok {
			value.object["content_block"] = f2bNormalizeAnthropicContentBlock(block, n, upstreamIDs)
		}
	}
	return value
}

func f2bNormalizeAnthropicContent(value exactJSONValue, n *f2bVolatileNormalizer, upstreamIDs map[string]bool) exactJSONValue {
	if value.kind != exactJSONArray {
		return value
	}
	for i := range value.array {
		value.array[i] = f2bNormalizeAnthropicContentBlock(value.array[i], n, upstreamIDs)
	}
	return value
}

func f2bNormalizeAnthropicContentBlock(value exactJSONValue, n *f2bVolatileNormalizer, upstreamIDs map[string]bool) exactJSONValue {
	if value.kind != exactJSONObject {
		return value
	}
	kind, _ := f2bExactString(value.object["type"])
	if kind != "tool_use" {
		return value
	}
	if id, ok := value.object["id"]; ok {
		value.object["id"] = n.generatedToolID(id, upstreamIDs)
	}
	return value
}

func f2bNormalizeGeminiJSON(value exactJSONValue, n *f2bVolatileNormalizer, upstreamIDs map[string]bool) exactJSONValue {
	if value.kind != exactJSONObject {
		return value
	}
	if id, ok := value.object["responseId"]; ok {
		value.object["responseId"] = n.generatedEnvelopeID(id, upstreamIDs)
	}
	candidates, ok := value.object["candidates"]
	if !ok || candidates.kind != exactJSONArray {
		return value
	}
	for i := range candidates.array {
		candidate := candidates.array[i]
		if candidate.kind != exactJSONObject {
			continue
		}
		content, ok := candidate.object["content"]
		if !ok || content.kind != exactJSONObject {
			continue
		}
		parts, ok := content.object["parts"]
		if !ok || parts.kind != exactJSONArray {
			continue
		}
		for j := range parts.array {
			part := parts.array[j]
			if part.kind != exactJSONObject {
				continue
			}
			call, ok := part.object["functionCall"]
			if !ok || call.kind != exactJSONObject {
				continue
			}
			if id, ok := call.object["id"]; ok {
				call.object["id"] = n.generatedToolID(id, upstreamIDs)
			}
			part.object["functionCall"] = call
			parts.array[j] = part
		}
		content.object["parts"] = parts
		candidate.object["content"] = content
		candidates.array[i] = candidate
	}
	value.object["candidates"] = candidates
	return value
}

func f2bNormalizeOllamaJSON(value exactJSONValue, n *f2bVolatileNormalizer, upstreamIDs map[string]bool) exactJSONValue {
	if value.kind != exactJSONObject {
		return value
	}
	if created := value.object["created_at"]; created.kind == exactJSONString {
		value.object["created_at"] = exactJSONValue{kind: exactJSONString, text: "<clock>"}
	}
	message, ok := value.object["message"]
	if !ok || message.kind != exactJSONObject {
		return value
	}
	calls, ok := message.object["tool_calls"]
	if !ok || calls.kind != exactJSONArray {
		return value
	}
	for i := range calls.array {
		call := calls.array[i]
		if call.kind != exactJSONObject {
			continue
		}
		if id, ok := call.object["id"]; ok {
			call.object["id"] = n.generatedToolID(id, upstreamIDs)
		}
		calls.array[i] = call
	}
	message.object["tool_calls"] = calls
	value.object["message"] = message
	return value
}

// f2bNormalizeErrorJSON applies only the documented pre-commit correlation ID:
// Chat's local envelope carries request_id at the top level or inside error.
// Every other field and location stays exact.
func f2bNormalizeErrorJSON(client protocol.ID, value exactJSONValue) exactJSONValue {
	if client != protocol.OpenAIChat || value.kind != exactJSONObject {
		return value
	}
	normalize := func(object exactJSONValue) exactJSONValue {
		if object.kind != exactJSONObject {
			return object
		}
		if id, ok := object.object["request_id"]; ok && id.kind == exactJSONString && conformanceRequestIDRE.MatchString(id.text) {
			object.object["request_id"] = exactJSONValue{kind: exactJSONString, text: "<volatile>"}
		}
		return object
	}
	value = normalize(value)
	if errValue, ok := value.object["error"]; ok {
		value.object["error"] = normalize(errValue)
	}
	return value
}

func f2bExactString(value exactJSONValue) (string, bool) {
	if value.kind != exactJSONString {
		return "", false
	}
	return value.text, true
}

// f2bGeneratedToolIDShape recognizes a newly generated tool identity:
//   - Go's call_<24 hex>
//   - the stream codec's call_<ordinal>
//   - the response events codec's call_<seed>_<ordinal>
//
// Semantic upstream IDs are still preserved by the upstream-ID map. A plain
// call_a, call_x_ or call_1x payload value never matches.
func f2bGeneratedToolIDShape(value string) bool {
	suffix, ok := strings.CutPrefix(value, "call_")
	if !ok || suffix == "" {
		return false
	}
	if f2bAllDigits(suffix) || f2bHex24(suffix) {
		return true
	}
	index := strings.LastIndexByte(suffix, '_')
	return index > 0 && index < len(suffix)-1 && f2bAllDigits(suffix[index+1:])
}

func f2bAllDigits(value string) bool {
	for i := 0; i < len(value); i++ {
		if value[i] < '0' || value[i] > '9' {
			return false
		}
	}
	return true
}

func f2bHex24(value string) bool {
	if len(value) != 24 {
		return false
	}
	for i := 0; i < len(value); i++ {
		if !strings.ContainsRune("0123456789abcdef", rune(value[i])) {
			return false
		}
	}
	return true
}

// f2bStreamFrame is one ordered client frame. JSON data stays a parsed exact
// value so numbers and native types remain exact; non-JSON data stays text.
// A partial frame is a final block that never reached the SSE blank separator
// or the NDJSON newline; it is compared but is never a success terminal.
type f2bStreamFrame struct {
	event    string
	comments []string
	other    []string
	partial  bool
	hasData  bool
	dataJSON exactJSONValue
	dataText string
	jsonData bool
}

// f2bParseStreamFrames parses complete SSE or NDJSON frames strictly. A final
// unterminated block stays a partial frame instead of being dropped or treated
// as complete. No frame is coalesced or reordered, and comments/unknown fields
// are retained for comparison.
func f2bParseStreamFrames(client protocol.ID, raw []byte) []f2bStreamFrame {
	descriptor, _ := protocol.Lookup(client)
	if descriptor.StreamFraming == protocol.FramingNDJSON {
		return f2bParseNDJSONFrames(raw)
	}
	return f2bParseSSEFrames(raw)
}

func f2bParseNDJSONFrames(raw []byte) []f2bStreamFrame {
	var frames []f2bStreamFrame
	for len(raw) > 0 {
		index := bytes.IndexByte(raw, '\n')
		partial := index < 0
		line := raw
		if index >= 0 {
			line = raw[:index]
			raw = raw[index+1:]
		} else {
			raw = nil
		}
		line = bytes.TrimSuffix(line, []byte("\r"))
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		frame := f2bStreamFrame{partial: partial, hasData: true}
		if value, err := parseExactConformanceJSON(line); err == nil {
			frame.dataJSON, frame.jsonData = value, true
		} else {
			frame.dataText = string(line)
		}
		frames = append(frames, frame)
	}
	return frames
}

func f2bParseSSEFrames(raw []byte) []f2bStreamFrame {
	text := string(raw)
	var frames []f2bStreamFrame
	flush := func(lines []string, partial bool) {
		var frame f2bStreamFrame
		frame.partial = partial
		var data []string
		for _, line := range lines {
			switch {
			case line == "":
				continue
			case strings.HasPrefix(line, ":"):
				frame.comments = append(frame.comments, f2bSSEValue(line, ":"))
			case strings.HasPrefix(line, "event:"):
				frame.event = f2bSSEValue(line, "event:")
			case strings.HasPrefix(line, "data:"):
				frame.hasData = true
				data = append(data, f2bSSEValue(line, "data:"))
			default:
				frame.other = append(frame.other, line)
			}
		}
		if frame.event == "" && len(frame.comments) == 0 && !frame.hasData && len(frame.other) == 0 {
			return
		}
		if frame.hasData {
			joined := strings.Join(data, "\n")
			if value, err := parseExactConformanceJSON([]byte(joined)); err == nil {
				frame.dataJSON, frame.jsonData = value, true
			} else {
				frame.dataText = joined
			}
		}
		frames = append(frames, frame)
	}
	var block []string
	for len(text) > 0 {
		index := strings.IndexByte(text, '\n')
		if index < 0 {
			block = append(block, strings.TrimSuffix(text, "\r"))
			break
		}
		line := text[:index]
		text = text[index+1:]
		line = strings.TrimSuffix(line, "\r")
		if line == "" {
			flush(block, false)
			block = block[:0]
			continue
		}
		block = append(block, line)
	}
	if len(block) > 0 {
		flush(block, true)
	}
	return frames
}

// f2bSSEValue removes the field prefix and at most one leading space, exactly
// as SSE field parsing does. Trailing spaces stay significant.
func f2bSSEValue(line, prefix string) string {
	value := strings.TrimPrefix(line, prefix)
	if strings.HasPrefix(value, " ") {
		value = value[1:]
	}
	return value
}

// f2bClientTerminal reports a complete, protocol-native success terminal in the
// emitted bytes. An attached SSE comment does not invalidate a complete [DONE]
// data frame; a marker inside a comment or payload is not a terminal.
func f2bClientTerminal(client protocol.ID, raw []byte) bool {
	return f2bFramesTerminal(client, f2bParseStreamFrames(client, raw))
}

func f2bFramesTerminal(client protocol.ID, frames []f2bStreamFrame) bool {
	for _, frame := range frames {
		if frame.partial {
			continue
		}
		switch client {
		case protocol.OpenAIChat:
			if !frame.jsonData && frame.event == "" && len(frame.other) == 0 &&
				frame.hasData && frame.dataText == "[DONE]" {
				return true
			}
		case protocol.OpenAIResponses:
			if frame.event == "response.completed" && frame.jsonData &&
				f2bExactObjectString(frame.dataJSON, "type") == "response.completed" {
				return true
			}
		case protocol.AnthropicMessages:
			if frame.event == "message_stop" && frame.jsonData &&
				f2bExactObjectString(frame.dataJSON, "type") == "message_stop" {
				return true
			}
		case protocol.Gemini:
			if frame.jsonData && f2bGeminiFinished(frame.dataJSON) {
				return true
			}
		case protocol.Ollama:
			if frame.jsonData && f2bExactObjectBool(frame.dataJSON, "done") {
				return true
			}
		}
	}
	return false
}

func f2bExactObjectString(value exactJSONValue, key string) string {
	if value.kind != exactJSONObject {
		return ""
	}
	member, ok := value.object[key]
	if !ok {
		return ""
	}
	text, _ := f2bExactString(member)
	return text
}

func f2bExactObjectBool(value exactJSONValue, key string) bool {
	if value.kind != exactJSONObject {
		return false
	}
	member, ok := value.object[key]
	return ok && member.kind == exactJSONBool && member.boolean
}

func f2bGeminiFinished(value exactJSONValue) bool {
	if value.kind != exactJSONObject {
		return false
	}
	candidates, ok := value.object["candidates"]
	if !ok || candidates.kind != exactJSONArray {
		return false
	}
	for _, candidate := range candidates.array {
		if candidate.kind != exactJSONObject {
			continue
		}
		reason, ok := candidate.object["finishReason"]
		if ok && reason.kind == exactJSONString && reason.text != "" {
			return true
		}
	}
	return false
}

func f2bCompareClientStreams(t *testing.T, client protocol.ID, baseline, candidate []byte, upstreamIDs map[string]bool) []string {
	t.Helper()
	left := f2bParseStreamFrames(client, baseline)
	right := f2bParseStreamFrames(client, candidate)
	var diffs []string
	if len(left) != len(right) {
		diffs = append(diffs, fmt.Sprintf("client frame count=%d want %d", len(right), len(left)))
	}
	leftNormalizer := newF2bVolatileNormalizer()
	rightNormalizer := newF2bVolatileNormalizer()
	limit := len(left)
	if len(right) < limit {
		limit = len(right)
	}
	for i := 0; i < limit; i++ {
		if diff := f2bCompareStreamFrame(client, i, left[i], right[i], leftNormalizer, rightNormalizer, upstreamIDs); diff != "" {
			diffs = append(diffs, diff)
		}
	}
	return diffs
}

func f2bCompareStreamFrame(client protocol.ID, index int, want, got f2bStreamFrame, wantNormalizer, gotNormalizer *f2bVolatileNormalizer, upstreamIDs map[string]bool) string {
	if want.event != got.event {
		return fmt.Sprintf("client frame[%d] event=%q want %q", index, got.event, want.event)
	}
	if !slices.Equal(want.comments, got.comments) {
		return fmt.Sprintf("client frame[%d] comments=%q want %q", index, got.comments, want.comments)
	}
	if !slices.Equal(want.other, got.other) {
		return fmt.Sprintf("client frame[%d] unknown lines=%q want %q", index, got.other, want.other)
	}
	if want.partial != got.partial {
		return fmt.Sprintf("client frame[%d] partial=%t want %t", index, got.partial, want.partial)
	}
	if want.hasData != got.hasData {
		return fmt.Sprintf("client frame[%d] data presence=%t want %t", index, got.hasData, want.hasData)
	}
	if want.jsonData != got.jsonData {
		return fmt.Sprintf("client frame[%d] data is JSON=%t want %t; got=%q want=%q", index, got.jsonData, want.jsonData, f2bFrameText(got), f2bFrameText(want))
	}
	if !want.jsonData {
		if want.dataText != got.dataText {
			return fmt.Sprintf("client frame[%d] data=%q want %q", index, got.dataText, want.dataText)
		}
		return ""
	}
	wantJSON := f2bNormalizeClientJSON(client, want.dataJSON, wantNormalizer, upstreamIDs)
	gotJSON := f2bNormalizeClientJSON(client, got.dataJSON, gotNormalizer, upstreamIDs)
	jsonDiffs := exactJSONDifferences(wantJSON, gotJSON, "$")
	if len(jsonDiffs) == 0 {
		return ""
	}
	return fmt.Sprintf("client frame[%d] data differs:\n %s\n got=%s\n want=%s", index, strings.Join(jsonDiffs, "\n "), f2bFrameText(got), f2bFrameText(want))
}

func f2bFrameText(frame f2bStreamFrame) string {
	if frame.jsonData {
		return f2bExactJSONText(frame.dataJSON)
	}
	return frame.dataText
}

func f2bExactJSONText(value exactJSONValue) string {
	raw, err := marshalExactJSON(value)
	if err != nil {
		return "<exact-json-error>"
	}
	return string(raw)
}

// marshalExactJSON renders an exact value with sorted object keys and numbers
// in their canonical lossless form. It is for diagnostics, not comparison.
func marshalExactJSON(value exactJSONValue) ([]byte, error) {
	var buffer bytes.Buffer
	if err := writeExactJSON(&buffer, value); err != nil {
		return nil, err
	}
	return buffer.Bytes(), nil
}

func writeExactJSON(buffer *bytes.Buffer, value exactJSONValue) error {
	switch value.kind {
	case exactJSONNull:
		buffer.WriteString("null")
	case exactJSONBool:
		if value.boolean {
			buffer.WriteString("true")
		} else {
			buffer.WriteString("false")
		}
	case exactJSONNumber:
		buffer.WriteString(value.number.text())
	case exactJSONString:
		raw, err := jsonMarshalString(value.text)
		if err != nil {
			return err
		}
		buffer.Write(raw)
	case exactJSONArray:
		buffer.WriteByte('[')
		for i, item := range value.array {
			if i > 0 {
				buffer.WriteByte(',')
			}
			if err := writeExactJSON(buffer, item); err != nil {
				return err
			}
		}
		buffer.WriteByte(']')
	case exactJSONObject:
		keys := make([]string, 0, len(value.object))
		for key := range value.object {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		buffer.WriteByte('{')
		for i, key := range keys {
			if i > 0 {
				buffer.WriteByte(',')
			}
			raw, err := jsonMarshalString(key)
			if err != nil {
				return err
			}
			buffer.Write(raw)
			buffer.WriteByte(':')
			if err := writeExactJSON(buffer, value.object[key]); err != nil {
				return err
			}
		}
		buffer.WriteByte('}')
	default:
		return fmt.Errorf("unknown exact JSON kind %d", value.kind)
	}
	return nil
}

func jsonMarshalString(value string) ([]byte, error) {
	return json.Marshal(value)
}
