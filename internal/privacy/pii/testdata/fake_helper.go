// Command fake_helper is a synthetic pf-serve used only by the Task 8 tests.
// It is compiled at test time with -ldflags "-X main.mode=..." into an
// isolated temporary directory and installed through a test-local installer
// archive. It speaks only the documented little-endian protocol, never reads a
// model, never opens a network connection and never ships in a release.
package main

import (
	"bufio"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// mode is chosen by the build's ldflags, never by the helper's environment or
// arguments: the production start path must pass only the model path.
var mode = "ok"

// entityTag is this process's own fixture identity, read once at startup from the
// control directory. Every later fixture overwrites that file, so reading it once
// keeps this process's counter and gate private to the test that started it.
var entityTag = ""

// startFixtureTag reads this process's fixture identity once, before any batch.
func startFixtureTag() {
	if controlDir == "" {
		return
	}
	raw, err := os.ReadFile(filepath.Join(controlDir, gateTagName))
	if err != nil {
		return
	}
	entityTag = strings.TrimSpace(string(raw))
}

// controlDir is also fixed by ldflags and exists only in the synthetic fixture.
// It is the test's own temporary directory, so the fixture never writes into an
// installer-owned cache or any user location.
var controlDir = ""

const (
	stderrSentinel = "SYNTHETIC_HELPER_STDERR_SENTINEL"
	// descendantArg marks the synthetic descendant this helper spawns itself. It
	// is never passed by the production start path, which supplies only the
	// model path.
	descendantArg = "--fake-stderr-descendant"
	// The descendant is controlled only through two files in the fixture's own
	// build-time control directory. A fixed marker file is created by the test
	// before the helper starts; the descendant runs while it exists and exits
	// when the test removes it. Each descendant also publishes its own pid under
	// a pid-derived name so the test can join exactly the processes it started.
	// None of this exists in a production start.
	descendantMarkerName = "descendants-alive"
	descendantPIDPrefix  = "fake-descendant-"
	descendantPIDSuffix  = ".pid"
	// descendantMaxLifetime bounds the descendant even if its marker is never
	// removed, so a failed test cannot leave a fixture process behind.
	descendantMaxLifetime = 30 * time.Second
	// descendantPollInterval is the fixture's own liveness poll. It is never on a
	// product path.
	descendantPollInterval = 10 * time.Millisecond

	// batchesName is the fixture's protocol counter. One line is appended per
	// classification batch and holds only counts and byte lengths, never a
	// text, so the test can prove how many inferences really happened. Each run
	// appends beside its own tag so another test's count is never read.
	batchesName = "batches.log"
	// gateTagName names the file holding the current fixture tag. A test writes
	// it before any process starts, so two gate runs never share a counter or a
	// release file.
	gateTagName = "gate-tag"
	// releasePrefix names this run's gate release file.
	releasePrefix = "release-"
	// gatePollInterval is the fixture's own release poll. It is never on a
	// product path.
	gatePollInterval = 2 * time.Millisecond
	// gateMaxLifetime bounds how long a gated batch waits for its release file,
	// so a failed test cannot leave a fixture process behind.
	gateMaxLifetime = 30 * time.Second
	// cpuFailMarkerName makes the CPU mode of gpuruntimecpufail end its first
	// batch while the marker exists, so a test can observe one failed CPU
	// helper and then let a later, fresh CPU helper answer.
	cpuFailMarkerName = "cpu-fail"
)

type foundSpan struct {
	start int
	end   int
	label string
}

func main() {
	if len(os.Args) > 1 && os.Args[1] == descendantArg {
		runDescendant()
		return
	}
	startFixtureTag()
	switch mode {
	case "matrixloading":
		awaitRelease()
	case "gpuonlyloadhangcpuhang":
		// The GPU helper never becomes ready and the CPU mode of the same binary
		// never becomes ready either. The GPU bound produces the one CPU attempt,
		// and only the Core lifecycle can end that CPU load.
		time.Sleep(time.Hour)
		return
	case "loadhang":
		time.Sleep(time.Hour)
		return
	case "loadfail":
		writeHello(map[string]string{"error": stderrSentinel})
		os.Exit(1)
	case "badhello":
		_, _ = os.Stdout.WriteString("{not-json\n")
		time.Sleep(time.Hour)
		return
	case "longhello":
		_, _ = os.Stdout.WriteString(strings.Repeat("a", 70<<10) + "\n")
		time.Sleep(time.Hour)
		return
	case "emptydevice":
		writeHello(map[string]any{"device": "", "gpu": false, "ms": 1})
		time.Sleep(time.Hour)
		return
	case "loaddescendant":
		// Never ready: the supervisor's load bound must reclaim the process even
		// while a descendant keeps the inherited stderr write end open.
		spawnDescendant()
		time.Sleep(time.Hour)
		return
	case "gpuonlyloadhang":
		// The GPU helper never becomes ready; the CPU mode of the same binary
		// loads at once. Task 9's Backend must join this process, then take a
		// fresh credential and start the CPU helper.
		if os.Getenv("PF_DEVICE") != "cpu" {
			// The invalidation test must observe this child in its load wait,
			// rather than merely observe the parent's process-start call.
			if controlDir != "" && entityTag != "" {
				if err := os.WriteFile(filepath.Join(controlDir, "loading-"+entityTag), nil, 0o600); err != nil {
					os.Exit(1)
				}
			}
			time.Sleep(time.Hour)
			return
		}
	case "gpuonlyloadfail":
		// The GPU helper never becomes ready and the CPU helper fails its own
		// handshake, so a Backend retry must reach the backoff without looping.
		if os.Getenv("PF_DEVICE") != "cpu" {
			time.Sleep(time.Hour)
			return
		}
		writeHello(map[string]string{"error": stderrSentinel})
		os.Exit(1)
	case "gpuhellofail":
		// A real immediate GPU startup/loading failure: the GPU helper reports
		// its own hello error and exits at once. It is neither a load timeout nor
		// a caller cancellation, so the Backend still owes exactly one CPU
		// attempt, whose mode of the same binary loads normally.
		if os.Getenv("PF_DEVICE") != "cpu" {
			writeHello(map[string]string{"error": stderrSentinel})
			os.Exit(1)
		}
	}

	device, gpu := "MTL0", true
	if os.Getenv("PF_DEVICE") == "cpu" {
		device, gpu = "CPU", false
	}
	writeHello(map[string]any{"device": device, "gpu": gpu, "ms": 7})

	if mode == "eof" {
		_ = os.Stdout.Close()
		time.Sleep(time.Hour)
		return
	}
	if mode == "closehang" {
		// Ignore stdin ending: the supervisor must fall back to a bounded kill.
		time.Sleep(time.Hour)
		return
	}
	if mode == "stderrflood" {
		for i := 0; i < 256; i++ {
			_, _ = os.Stderr.WriteString(stderrSentinel + " " + stderrSentinel + " " + stderrSentinel + " " + stderrSentinel + "\n")
		}
	}
	if mode == "readydescendant" {
		// Ready first, then hand the inherited stderr pipe to a descendant that
		// outlives this helper. A successful Close must not wait for that EOF.
		_, _ = os.Stderr.WriteString(stderrSentinel + "\n")
		spawnDescendant()
	}
	if mode == "closehangdescendant" {
		// Ignore stdin ending while a descendant holds stderr: only a bounded
		// kill plus an explicit stderr close can reclaim this helper.
		_, _ = os.Stderr.WriteString(stderrSentinel + "\n")
		spawnDescendant()
		time.Sleep(time.Hour)
		return
	}

	in := bufio.NewReader(os.Stdin)
	out := bufio.NewWriter(os.Stdout)
	served := 0
	missContext := false
	for {
		var word [4]byte
		if _, err := io.ReadFull(in, word[:]); err != nil {
			return
		}
		count := binary.LittleEndian.Uint32(word[:])
		texts := make([]string, count)
		for i := range texts {
			if _, err := io.ReadFull(in, word[:]); err != nil {
				return
			}
			length := binary.LittleEndian.Uint32(word[:])
			payload := make([]byte, length)
			if _, err := io.ReadFull(in, payload); err != nil {
				return
			}
			texts[i] = string(payload)
		}
		switch mode {
		case "crash":
			_, _ = os.Stderr.WriteString(stderrSentinel + "\n")
			os.Exit(3)
		case "crashsecond":
			// The first batch answers; every later batch ends the process, which
			// is how a running GPU helper fails and Task 9 must fall back.
			if served > 0 {
				_, _ = os.Stderr.WriteString(stderrSentinel + "\n")
				os.Exit(3)
			}
		case "crashsecondgpu":
			// The GPU helper fails its second batch while the CPU helper of the
			// same binary keeps answering, so a fallback can be observed to
			// succeed and to stay on CPU.
			if os.Getenv("PF_DEVICE") != "cpu" && served > 0 {
				_, _ = os.Stderr.WriteString(stderrSentinel + "\n")
				os.Exit(3)
			}
		case "gpuruntimecpufail":
			// The GPU helper answers once and then fails while running, and the
			// CPU helper of the same binary fails its own first batch while the
			// test's marker exists. That is the only way to reach "GPU runtime
			// failure, CPU inference failure, backoff expiry, fresh CPU success"
			// through the real Backend.
			if os.Getenv("PF_DEVICE") != "cpu" {
				if served > 0 {
					_, _ = os.Stderr.WriteString(stderrSentinel + "\n")
					os.Exit(3)
				}
			} else if cpuFailPending() {
				_, _ = os.Stderr.WriteString(stderrSentinel + "\n")
				os.Exit(3)
			}
		case "gpuruntimegatefail":
			// The GPU helper answers its first batch, then records and holds its
			// second one until this run's gate is released and only then fails. A
			// test can therefore cancel the caller while the GPU is really
			// inferring, and observe whether the Backend still starts a CPU helper
			// afterwards.
			if os.Getenv("PF_DEVICE") != "cpu" && served > 0 {
				recordBatch(texts)
				served++
				awaitRelease()
				_, _ = os.Stderr.WriteString(stderrSentinel + "\n")
				os.Exit(3)
			}
		case "hang":
			time.Sleep(time.Hour)
		case "slow":
			time.Sleep(5 * time.Second)
		}
		// The counter records what the helper really received. Mode gate also
		// holds the batch after recording it until the test releases that run's
		// gate, so queue ordering is observed by state, not elapsed time.
		recordBatch(texts)
		served++
		if strings.HasPrefix(mode, "matrix") && len(texts) > 0 && strings.HasPrefix(texts[0], "Synthetic cancel sample.") {
			time.Sleep(30 * time.Second)
		}
		if mode == "gate" {
			awaitRelease()
		}

		// This synthetic negative must remain a miss in both original and
		// secondary contexts so diagnostics still prove that misses stay visible.
		suppressContext := mode == "matrixpersonmiss" && missContext
		missContext = false
		if mode == "matrixpersonmiss" {
			for _, text := range texts {
				if strings.Contains(text, "TRIAL_SYNTHETIC_MARKER synthetic sample 1") {
					missContext = true
				}
			}
		}
		var body []byte
		if mode == "matrixbadframe" {
			_, _ = out.Write([]byte{0, 0})
			_ = out.Flush()
			return
		}
		if mode == "refuseonce" && served == 1 {
			// The separate explicit request-local refusal frame (status 2): the
			// process stays alive and answers the next batch normally. A helper
			// may send this only when it can prove the batch's input is
			// unreadable.
			body = appendU32(body, 2)
			reason := "synthetic refusal"
			body = appendU32(body, uint32(len(reason)))
			body = append(body, reason...)
			if _, err := out.Write(body); err != nil {
				return
			}
			if err := out.Flush(); err != nil {
				return
			}
			continue
		}
		if mode == "refusealways" {
			body = appendU32(body, 2)
			reason := "synthetic refusal"
			body = appendU32(body, uint32(len(reason)))
			body = append(body, reason...)
			if _, err := out.Write(body); err != nil {
				return
			}
			if err := out.Flush(); err != nil {
				return
			}
			continue
		}
		if mode == "errorframe" {
			// The legacy status-1 frame: any pf_classify failure, whose cause
			// may be the model, its context or the input. It keeps the old
			// ambiguous helper-failure and crash-backoff path.
			body = appendU32(body, 1)
			reason := "synthetic classify failure"
			body = appendU32(body, uint32(len(reason)))
			body = append(body, reason...)
			if _, err := out.Write(body); err != nil {
				return
			}
			if err := out.Flush(); err != nil {
				return
			}
			continue
		}
		body = appendU32(body, 0)
		for _, text := range texts {
			spans := append(findSpans(text, "Alice", "private_person"),
				findSpans(text, "bob@example.com", "private_email")...)
			if mode == "contextperson" && strings.Contains(text, "_") {
				spans = nil
			}
			if mode == "matrixpersonmiss" && (suppressContext || strings.Contains(text, "synthetic sample 1")) {
				spans = nil
			}
			if mode == "matrixbroadperson" && strings.Contains(text, "repeated history") {
				spans = findSpans(text, "Alice TRIAL_SYNTHETIC_MARKER", "private_person")
			}
			spans = append(spans, findSpans(text, "2026-01-02", "private_date")...)
			spans = append(spans, findSpans(text, "example.com", "private_url")...)
			sort.Slice(spans, func(i, j int) bool {
				if spans[i].start != spans[j].start {
					return spans[i].start < spans[j].start
				}
				return spans[i].end < spans[j].end
			})
			body = appendU32(body, uint32(len(spans)))
			for _, span := range spans {
				if mode == "matrixwrongspan" {
					span.start = 1
				} // middle of a Chinese UTF-8 rune
				if mode == "matrixunknownlabel" || (mode == "matrixconcurrentmiss" && strings.Contains(text, "concurrency 0")) {
					span.label = "unknown"
				}
				body = appendU32(body, uint32(int32(span.start)))
				body = appendU32(body, uint32(int32(span.end)))
				body = appendU32(body, math.Float32bits(0.97))
				body = append(body, byte(len(span.label)))
				body = append(body, span.label...)
			}
		}
		if _, err := out.Write(body); err != nil {
			return
		}
		if err := out.Flush(); err != nil {
			return
		}
	}
}

func writeHello(value any) {
	encoded, err := json.Marshal(value)
	if err != nil {
		os.Exit(1)
	}
	encoded = append(encoded, '\n')
	_, _ = os.Stdout.Write(encoded)
}

// cpuFailPending reports whether this run's cpu-fail marker exists, so the CPU
// mode of gpuruntimecpufail knows whether its first batch must fail.
func cpuFailPending() bool {
	if controlDir == "" || entityTag == "" {
		return false
	}
	_, err := os.Stat(filepath.Join(controlDir, cpuFailMarkerName+"-"+entityTag))
	return err == nil
}

// spawnDescendant starts one synthetic child that inherits stderr from this
// helper, which is the pipe the supervisor owns, then returns. The descendant
// is controlled only through the fixture's build-time control directory. Nothing
// about this path exists in the production start, which passes only model paths.
func spawnDescendant() {
	self, err := os.Executable()
	if err != nil {
		os.Exit(1)
	}
	cmd := exec.Command(self, descendantArg, controlDir)
	// Inherit the helper's stderr: this is the pipe write end whose lifetime the
	// supervisor must not wait on. The descendant holds no other helper pipe.
	cmd.Stderr = os.Stderr
	cmd.Stdin = nil
	cmd.Stdout = nil
	if err := cmd.Start(); err != nil {
		os.Exit(1)
	}
}

// runDescendant publishes its pid, then blocks until the test removes the
// fixture's marker file or the lifetime bound expires, and finally exits.
func runDescendant() {
	dir := controlDir
	if len(os.Args) > 2 && os.Args[2] != "" {
		dir = os.Args[2]
	}
	if dir == "" {
		// Nothing to report to: never write outside a test's own temp directory.
		return
	}
	pid := itoa(os.Getpid())
	pidPath := filepath.Join(dir, descendantPIDPrefix+pid+descendantPIDSuffix)
	if err := os.WriteFile(pidPath, []byte(pid), 0o600); err != nil {
		return
	}
	defer func() { _ = os.Remove(pidPath) }()
	markerPath := filepath.Join(dir, descendantMarkerName)
	deadline := time.Now().Add(descendantMaxLifetime)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(markerPath); err != nil {
			return
		}
		time.Sleep(descendantPollInterval)
	}
}

func itoa(value int) string {
	if value == 0 {
		return "0"
	}
	var digits []byte
	for value > 0 {
		digits = append([]byte{byte('0' + value%10)}, digits...)
		value /= 10
	}
	return string(digits)
}

func appendU32(buf []byte, value uint32) []byte {
	var word [4]byte
	binary.LittleEndian.PutUint32(word[:], value)
	return append(buf, word[:]...)
}

func findSpans(text, needle, label string) []foundSpan {
	var spans []foundSpan
	for offset := 0; ; {
		index := strings.Index(text[offset:], needle)
		if index < 0 {
			return spans
		}
		start := offset + index
		spans = append(spans, foundSpan{start: start, end: start + len(needle), label: label})
		offset = start + len(needle)
	}
}

// recordBatch appends one line per IPC batch to this run's own counter: how many
// joined chunks it held and their total byte length. It never writes a text, a
// span or a label, so the file cannot carry user content.
func recordBatch(texts []string) {
	if controlDir == "" || entityTag == "" {
		return
	}
	total := 0
	for _, text := range texts {
		total += len(text)
	}
	path := filepath.Join(controlDir, batchesName+"-"+entityTag)
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return
	}
	_, _ = f.WriteString(fmt.Sprintf("%d %d\n", len(texts), total))
	_ = f.Close()
}

// awaitRelease holds the batch until the test publishes this run's release file.
// It never uses a short timeout, so queue timing is decided by state; the fixed
// maximum lifetime is only a containment bound so a failed test cannot leave a
// fixture process behind.
func awaitRelease() {
	if controlDir == "" || entityTag == "" {
		return
	}
	release := filepath.Join(controlDir, releasePrefix+entityTag)
	deadline := time.Now().Add(gateMaxLifetime)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(release); err == nil {
			return
		}
		time.Sleep(gatePollInterval)
	}
}
