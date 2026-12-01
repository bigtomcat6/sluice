package privacy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestPrivacyKnownCompatibilityCapacity(t *testing.T) {
	p := privacyTestPolicy(t, func(s *Settings) { s.Secrets = true; s.Rules = []Rule{{Kind: "SYNTH_KEY", Prefix: "synth_"}} })
	store := mustTokenStore(t, testTokenKey, DefaultMemoryLimits())
	value := "synth_" + strings.Repeat("a", (2<<20)+1)
	body, _ := json.Marshal(map[string]string{"content": value})
	prep, err := NewEngine(store, nil).MaskJSON(context.Background(), p, Scope{SessionHMAC: "synthetic-capacity"}, body, RequestPriority)
	if prep != nil {
		defer prep.Close()
	}
	if err != nil || len(prep.Body()) == 0 || len(prep.Hits()) != 1 {
		t.Fatal("large valid custom secret rejected")
	}
	lease := mustBegin(t, store, Scope{SessionHMAC: "synthetic-capacity"}, p)
	defer lease.Close()
	out, err := lease.KnownContext(context.Background(), "harmless")
	if err != nil || len(out) != 0 {
		t.Fatal("large history rejected small text")
	}
}

func TestPrivacyKnownCompatibilityLargeHistorySmallText(t *testing.T) {
	p := privacyTestPolicy(t, func(s *Settings) { s.Secrets = true })
	store := mustTokenStore(t, testTokenKey, DefaultMemoryLimits())
	publishLease(t, store, p, "synthetic-history-capacity", "API_KEY", strings.Repeat("a", (2<<20)+1))
	lease := mustBegin(t, store, Scope{SessionHMAC: "synthetic-history-capacity"}, p)
	defer lease.Close()
	builds := 0
	store.partitions[lease.scope.SessionHMAC].known.onScan = func(int) { builds++ }
	out, err := lease.KnownContext(context.Background(), "harmless")
	if err != nil || len(out) != 0 || builds != 0 {
		t.Fatalf("failed=%t candidates=%d builds=%d", err != nil, len(out), builds)
	}
}

func TestPrivacyKnownCompatibilityBoundaryMisses(t *testing.T) {
	k := newKnownIndex()
	k.add("API_KEY", "abcdefgh")
	out, _, err := k.spansContext(context.Background(), strings.Repeat("xabcdefghx", 65537), nil)
	if err != nil || len(out) != 0 {
		t.Fatal("embedded boundary misses rejected")
	}
}

func TestPrivacyKnownCompatibilityBlockAfterBoundaryMisses(t *testing.T) {
	p := privacyTestPolicy(t, func(s *Settings) { s.Secrets = true; s.Actions = map[string]string{"API_KEY": blockAction} })
	store := mustTokenStore(t, testTokenKey, DefaultMemoryLimits())
	scope := Scope{SessionHMAC: "synthetic-boundary-block"}
	publishLease(t, store, p, scope.SessionHMAC, "API_KEY", "abcdefgh")
	body, _ := json.Marshal(map[string]string{"content": strings.Repeat("xabcdefghx", 65537) + " abcdefgh"})
	prep, err := NewEngine(store, nil).MaskJSON(context.Background(), p, scope, body, RequestPriority)
	if prep != nil {
		defer prep.Close()
	}
	var pe *Error
	if !errors.As(err, &pe) || pe.Code != CodeBlocked || len(prep.Body()) != 0 || len(prep.Hits()) != 1 || prep.Hits()[0].Count != 1 {
		t.Fatal("late block lost after boundary misses")
	}
}

func TestPrivacyKnownCompatibilityBatchReuse(t *testing.T) {
	for _, tc := range []struct {
		name                          string
		size, units, textSize, builds int
	}{
		{"impossible", 1 << 20, 10000, 8, 0},
		{"short", 8, 10000, 8, 1},
		{"large", 1 << 20, 3, 2 << 20, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := privacyTestPolicy(t, func(s *Settings) { s.Secrets = true })
			store := mustTokenStore(t, testTokenKey, DefaultMemoryLimits())
			scope := Scope{SessionHMAC: "synthetic-batch"}
			publishLease(t, store, p, scope.SessionHMAC, "API_KEY", strings.Repeat("a", tc.size-1)+"b")
			if tc.name == "short" {
				publishLease(t, store, p, scope.SessionHMAC, "API_KEY", strings.Repeat("z", 1<<20))
			}
			builds := 0
			var allocation int64
			store.partitions[scope.SessionHMAC].known.onScan = func(int) { builds++ }
			store.partitions[scope.SessionHMAC].known.onBuild = func(s knownBuildStats) {
				allocation += s.AllocatedBytes
				if s.States > tc.size+1 || s.StateCapacity != tc.size+1 || s.QueueCapacity > s.States || s.Entries != 1 {
					t.Fatal("state or queue capacity mismatch")
				}
			}
			units := make([]string, tc.units)
			for i := range units {
				units[i] = strings.Repeat("a", tc.textSize)
			}
			body, _ := json.Marshal(map[string]any{"content": units})
			prep, err := NewEngine(store, nil).MaskJSON(context.Background(), p, scope, body, RequestPriority)
			if prep != nil {
				defer prep.Close()
			}
			if err != nil || len(prep.Body()) == 0 {
				t.Fatal("batch failed")
			}
			if builds != tc.builds {
				t.Fatalf("builds=%d expected=%d", builds, tc.builds)
			}
			if allocation > int64(tc.builds)*int64(28*(tc.size+1)+17+24*((tc.size+4096)/4096)) {
				t.Fatalf("machine_bytes=%d", allocation)
			}
			t.Logf("builds=%d cumulative_machine_bytes=%d", builds, allocation)
		})
	}
}

func TestPrivacyKnownCompatibilityRequestBatchReuse(t *testing.T) {
	p := privacyTestPolicy(t, func(s *Settings) { s.Secrets = true; s.Rules = []Rule{{Kind: "SYNTH_KEY", Prefix: "synth_"}} })
	store := mustTokenStore(t, testTokenKey, DefaultMemoryLimits())
	engine := NewEngine(store, nil)
	builds := 0
	engine.onRequestKnownScan = func(int) { builds++ }
	units := make([]string, 10000)
	for i := range units {
		units[i] = "abcdefgh"
	}
	units[9999] = "synth_abcdefgh"
	body, _ := json.Marshal(map[string]any{"content": units})
	prep, err := engine.MaskJSON(context.Background(), p, Scope{SessionHMAC: "synthetic-request-batch"}, body, RequestPriority)
	if prep != nil {
		defer prep.Close()
	}
	if err != nil || len(prep.Body()) == 0 || builds != 1 {
		t.Fatalf("failed=%t builds=%d", err != nil, builds)
	}
}

func TestPrivacyKnownCompatibilityCrossFieldAndMin(t *testing.T) {
	k := newKnownIndex()
	k.add("API_KEY", "abcdefgh")
	m, err := k.buildContext(context.Background(), 16, nil)
	if err != nil {
		t.Fatal("build failed")
	}
	for i, text := range []string{"abcd", "efgh", "abcdefg", "abcdefgh"} {
		out, work, err := m.scanContext(context.Background(), text)
		want := 0
		if i == 3 {
			want = 1
		}
		if err != nil || len(out) != want || i < 3 && work != 0 {
			t.Fatalf("case=%d failed=%t candidates=%d work=%d", i, err != nil, len(out), work)
		}
	}
	// Non-skipped units also reset the automaton (the second field would
	// otherwise complete the terminal suffix left by the first).
	for i, text := range []string{"!!!!abcd", "efgh!!!!"} {
		out, _, err := m.scanContext(context.Background(), text)
		if err != nil || len(out) != 0 {
			t.Fatalf("case=%d cross-field candidate", i)
		}
	}
}

func TestPrivacyKnownCompatibilityFrozenGateWork(t *testing.T) {
	k := newKnownIndex()
	k.add("API_KEY", "abcdefgh")
	k.add("PHONE", "abcdefgh")
	calls := 0
	m, err := k.buildContext(context.Background(), 1<<20, func(kind, value string) bool { calls++; return kind == "API_KEY" })
	if err != nil {
		t.Fatal("build failed")
	}
	builtCalls := calls
	out, _, err := m.scanContext(context.Background(), strings.Repeat("abcdefgh ", 10000))
	if err != nil || len(out) != 10000 || calls != builtCalls {
		t.Fatalf("failed=%t candidates=%d gate_calls=%d build_calls=%d", err != nil, len(out), calls, builtCalls)
	}
	for _, c := range out {
		if c.Kind != "API_KEY" {
			t.Fatal("disabled kind escaped frozen gate")
		}
	}
}

type knownLockWaitContext struct {
	context.Context
	waiting chan struct{}
	once    sync.Once
}

func (c *knownLockWaitContext) Done() <-chan struct{} {
	c.once.Do(func() { close(c.waiting) })
	return c.Context.Done()
}

func TestPrivacyKnownCompatibilityLockCancellation(t *testing.T) {
	p := privacyTestPolicy(t, func(s *Settings) { s.Secrets = true })
	store := mustTokenStore(t, testTokenKey, DefaultMemoryLimits())
	lease := mustBegin(t, store, Scope{SessionHMAC: "synthetic-lock"}, p)
	defer lease.Close()
	for _, engine := range []bool{false, true} {
		for _, deadline := range []bool{false, true} {
			ctx, cancel := context.WithCancel(context.Background())
			if deadline {
				cancel()
				ctx, cancel = context.WithTimeout(context.Background(), 100*time.Millisecond)
			}
			waitCtx := &knownLockWaitContext{Context: ctx, waiting: make(chan struct{})}
			store.mu.Lock()
			started, done := make(chan struct{}), make(chan error, 1)
			go func() {
				close(started)
				if engine {
					prep, err := NewEngine(store, nil).MaskJSON(waitCtx, p, Scope{}, []byte(`{"content":"harmless"}`), RequestPriority)
					// A failed lock acquisition creates no lease, so Close cannot
					// itself need the still-held ownership lock.
					if prep != nil {
						prep.Close()
					}
					done <- err
				} else {
					out, err := lease.KnownContext(waitCtx, "harmless")
					if len(out) != 0 {
						done <- errors.New("partial result")
						return
					}
					done <- err
				}
			}()
			<-started
			select {
			case <-waitCtx.waiting:
			case <-time.After(2 * time.Second):
				store.mu.Unlock()
				cancel()
				<-done
				t.Fatal("scan did not reach ownership lock wait")
			}
			if !deadline {
				cancel()
			}
			var err error
			select {
			case err = <-done:
			case <-time.After(2 * time.Second):
				store.mu.Unlock()
				cancel()
				<-done
				t.Fatal("canceled lock waiter did not finish")
			}
			store.mu.Unlock()
			cancel()
			want := CodeCanceled
			if deadline {
				want = CodeTimeout
			}
			var pe *Error
			if !errors.As(err, &pe) || pe.Code != want {
				t.Fatal("lock wait cancellation code changed")
			}
		}
	}
	// Copies still share ownership and can operate normally after cancellation.
	copyStore := *store
	other := mustBegin(t, &copyStore, Scope{}, p)
	other.Close()
	if store.activeBytes != 0 {
		t.Fatalf("active_bytes=%d", store.activeBytes)
	}
}

func TestPrivacyKnownCompatibilityScanAndOutputCancellation(t *testing.T) {
	for _, outputs := range []bool{false, true} {
		k := newKnownIndex()
		text := strings.Repeat("a", 1<<20)
		if outputs {
			for n := 8; n <= 512; n++ {
				k.add("API_KEY", strings.Repeat("!", n))
			}
			text = strings.Repeat("!", 512)
		} else {
			k.add("API_KEY", strings.Repeat("a", 4096)+"b")
		}
		m, err := k.buildContext(context.Background(), len(text), nil)
		if err != nil {
			t.Fatal("build failed")
		}
		for _, cause := range []error{context.Canceled, context.DeadlineExceeded} {
			ctx := &knownCancelContext{Context: context.Background(), err: cause}
			out, work, err := m.scanContext(ctx, text)
			want := CodeCanceled
			if cause == context.DeadlineExceeded {
				want = CodeTimeout
			}
			var pe *Error
			if len(out) != 0 || !errors.As(err, &pe) || pe.Code != want || work > 8*1024 {
				t.Fatalf("outputs=%t candidates=%d work=%d", outputs, len(out), work)
			}
		}
	}
}

func TestPrivacyKnownCompatibilityPlaceholderGrammarAndCancellation(t *testing.T) {
	rng := rand.New(rand.NewSource(17))
	alphabet := "{}ABZ_0189abc237!"
	for i := 0; i < 2000; i++ {
		var b strings.Builder
		for j := 0; j < 100; j++ {
			b.WriteByte(alphabet[rng.Intn(len(alphabet))])
		}
		for _, x := range []string{"{{A_abcdefgh}}", "{{API_KEY_22222222}}", "{{A_" + strings.Repeat("a", 26) + "}}", "{{A_abc{{B_abcdefgh}}"} {
			b.WriteString(x)
		}
		text := b.String()
		want := placeholderRe.FindAllStringIndex(text, -1)
		got, err := knownPlaceholderSpans(context.Background(), text)
		if err != nil || len(got) != len(want) {
			t.Fatalf("case=%d spans=%d expected=%d", i, len(got), len(want))
		}
		for j := range got {
			if got[j][0] != want[j][0] || got[j][1] != want[j][1] {
				t.Fatalf("case=%d span=%d", i, j)
			}
		}
	}
	ctx := &knownCancelContext{Context: context.Background(), err: context.Canceled}
	out, err := knownOutsidePlaceholders(ctx, "{{A"+strings.Repeat("A", 32768), []Candidate{{Start: 0, End: 8}})
	var pe *Error
	if len(out) != 0 || !errors.As(err, &pe) || pe.Code != CodeCanceled {
		t.Fatal("placeholder traversal cancellation lost")
	}
}

func TestPrivacyKnownCompatibilityPostprocessCancellation(t *testing.T) {
	in := make([]Candidate, 20000)
	for i := range in {
		in[i] = Candidate{Start: i, End: i + 1, Kind: "API_KEY", By: ByKnown}
	}
	for _, merge := range []bool{false, true} {
		ctx := &knownCancelContext{Context: context.Background(), err: context.Canceled}
		var out []Candidate
		var err error
		if merge {
			out, err = mergeRequestKnown(ctx, nil, in, nil)
		} else {
			out, err = dedupeKnownContext(ctx, in)
		}
		var pe *Error
		if len(out) != 0 || !errors.As(err, &pe) || pe.Code != CodeCanceled {
			t.Fatal("postprocessing cancellation lost")
		}
	}
}

// Synthetic allocation/work evidence, not actual P22 or a process-RSS claim.
// Leave 256 bytes per value for the existing entry/replacement charge, so the
// fixtures fit the unchanged 8/64 MiB payload budgets (not new limits).
func BenchmarkPrivacyKnownCompatibilitySyntheticCapacity(b *testing.B) {
	for _, historyMiB := range []int{8, 64} {
		b.Run(fmt.Sprintf("history-MiB-%d", historyMiB), func(b *testing.B) {
			k := newKnownIndex()
			for i := 0; i < historyMiB; i++ {
				k.add("API_KEY", strings.Repeat("a", (1<<20)-256-16)+fmt.Sprintf("%016d", i))
			}
			// Equal length admits every pattern; long common prefixes compress
			// actual states while the preflight reservation still accounts S.
			text := strings.Repeat("a", 1<<20)
			var stats knownBuildStats
			k.onBuild = func(s knownBuildStats) { stats = s }
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				m, err := k.buildContext(context.Background(), len(text), nil)
				if err != nil {
					b.Fatal("synthetic capacity build failed")
				}
				for j := 0; j < 3; j++ {
					out, _, err := m.scanContext(context.Background(), text)
					if err != nil || len(out) != 0 {
						b.Fatal("synthetic capacity scan failed")
					}
				}
			}
			b.ReportMetric(float64(stats.States), "states/build")
			b.ReportMetric(float64(stats.StateCapacity), "state-cap/build")
			b.ReportMetric(float64(stats.QueueCapacity), "queue-cap/build")
			b.ReportMetric(float64(stats.AllocatedBytes), "cumulative-array-bytes/build")
			b.ReportMetric(float64(stats.RetainedBytes), "retained-array-bytes/build")
			b.ReportMetric(float64(stats.Work), "steps/build")
		})
	}
}
