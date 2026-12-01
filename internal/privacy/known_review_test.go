package privacy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestPrivacyKnownSingleOverlapWorkBounded(t *testing.T) {
	for _, n := range []int{4096, 8192, 16384, 32768} {
		k := newKnownIndex()
		k.add("API_KEY", strings.Repeat("a", n)+"b")
		k.onScan = func(work int) {
			if work > 16*n {
				t.Fatalf("construction n=%d work=%d", n, work)
			}
		}
		out, work := k.spansWork(strings.Repeat("a", 2*n), nil)
		t.Logf("n=%d scan_work=%d", n, work)
		if len(out) != 0 || work > 32*n {
			t.Fatalf("n=%d matches=%d work=%d", n, len(out), work)
		}
	}
}

func TestPrivacyKnownMiBEngineCancelAndClose(t *testing.T) {
	for _, cancelScan := range []bool{false, true} {
		t.Run(map[bool]string{false: "admitted", true: "cancel"}[cancelScan], func(t *testing.T) {
			p := privacyTestPolicy(t, func(s *Settings) { s.Secrets = true })
			store := mustTokenStore(t, testTokenKey, DefaultMemoryLimits())
			scope := Scope{SessionHMAC: "synthetic-long-known"}
			publishLease(t, store, p, scope.SessionHMAC, "API_KEY", strings.Repeat("a", 1<<20)+"b")
			other := mustBegin(t, store, scope, p)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			closed := make(chan struct{})
			concurrent := make(chan struct{})
			store.partitions[scope.SessionHMAC].known.onScan = func(build int) {
				if build > 16*(1<<20) {
					t.Errorf("build_work=%d", build)
				}
				if cancelScan {
					cancel()
				}
				go func() { other.Close(); close(closed) }()
				go func() {
					lease, err := store.Begin(Scope{SessionHMAC: "synthetic-concurrent"}, p)
					if err == nil {
						lease.Close()
					}
					close(concurrent)
				}()
			}
			body, _ := json.Marshal(map[string]string{"content": strings.Repeat("a", 2<<20)})
			prep, err := NewEngine(store, nil).MaskJSON(ctx, p, scope, body, RequestPriority)
			if cancelScan {
				var pe *Error
				if !errors.As(err, &pe) || pe.Code != CodeCanceled || len(prep.Body()) != 0 {
					t.Fatal("scan cancellation did not fail closed")
				}
			} else if err != nil || len(prep.Body()) == 0 {
				t.Fatal("admitted MiB scan failed")
			}
			if prep.Stats().Masking <= 0 {
				t.Fatal("missing measured stats")
			}
			prep.Close()
			for _, done := range []chan struct{}{closed, concurrent} {
				select {
				case <-done:
				case <-time.After(5 * time.Second):
					t.Fatal("concurrent lifecycle did not finish")
				}
			}
			store.mu.Lock()
			active := store.activeBytes
			store.mu.Unlock()
			if active != 0 {
				t.Fatalf("active_bytes=%d", active)
			}
		})
	}
}

// This context gives a deterministic cancellation during construction rather
// than depending on a scheduler or a machine-specific elapsed-time threshold.
type knownCancelContext struct {
	context.Context
	calls int
	err   error
}

func (c *knownCancelContext) Err() error {
	c.calls++
	if c.calls >= 8 {
		return c.err
	}
	return nil
}

func TestPrivacyKnownConstructionCancellationAndOutputCapacity(t *testing.T) {
	k := newKnownIndex()
	k.add("API_KEY", strings.Repeat("a", 32768)+"b")
	for _, cause := range []error{context.Canceled, context.DeadlineExceeded} {
		ctx := &knownCancelContext{Context: context.Background(), err: cause}
		out, _, err := k.spansContext(ctx, strings.Repeat("a", 65536), nil)
		var pe *Error
		want := CodeCanceled
		if cause == context.DeadlineExceeded {
			want = CodeTimeout
		}
		if len(out) != 0 || !errors.As(err, &pe) || pe.Code != want {
			t.Fatal("construction cancellation lost")
		}
	}
	overlapping := newKnownIndex()
	for n := 8; n <= 64; n++ {
		overlapping.add("API_KEY", strings.Repeat("!", n))
	}
	out, _, err := overlapping.spansContext(context.Background(), strings.Repeat("!", 4096), nil)
	expected := 0
	for n := 8; n <= 64; n++ {
		expected += 4096 - n + 1
	}
	if err != nil || len(out) != expected {
		t.Fatalf("overlap candidates=%d expected=%d failed=%t", len(out), expected, err != nil)
	}
	oversize := newKnownIndex()
	oversize.add("API_KEY", strings.Repeat("a", (2<<20)+1))
	out, _, err = oversize.spansContext(context.Background(), "synthetic text", nil)
	if len(out) != 0 || err != nil {
		t.Fatal("impossible-length value consumed search memory")
	}
	out, _, err = oversize.spansContext(context.Background(), "synthetic text", func(string, string) bool { return false })
	if len(out) != 0 || err != nil {
		t.Fatal("off or allowed value consumed index admission")
	}
}

func TestPrivacyKnownChineseBoundariesAndPlaceholderBlock(t *testing.T) {
	p := privacyTestPolicy(t, func(s *Settings) { s.Secrets = true; s.Actions = map[string]string{"API_KEY": blockAction} })
	store := mustTokenStore(t, testTokenKey, DefaultMemoryLimits())
	value := "abcdefgh"
	scope := Scope{SessionHMAC: "synthetic-boundaries"}
	publishLease(t, store, p, scope.SessionHMAC, "API_KEY", value)
	lease := mustBegin(t, store, scope, p)
	defer lease.Close()
	for i, text := range []string{"中文" + value + "中文", "{{API_KEY_" + value + "}}"} {
		out, err := lease.KnownContext(context.Background(), text)
		if err != nil || len(out) != 1 || out[0].Action != blockAction {
			t.Fatalf("case=%d candidates=%d", i, len(out))
		}
	}
	if out, _ := lease.KnownContext(context.Background(), "x"+value+"x"); len(out) != 0 {
		t.Fatalf("embedded candidates=%d", len(out))
	}
	maskPolicy := privacyTestPolicy(t, func(s *Settings) { s.Secrets = true })
	maskLease := mustBegin(t, store, scope, maskPolicy)
	defer maskLease.Close()
	if out, err := maskLease.KnownContext(context.Background(), "{{API_KEY_"+value+"}}"); err != nil || len(out) != 0 {
		t.Fatal("mask placeholder guard changed")
	}
}

func TestPrivacyEngineRequestKnownScanCancellation(t *testing.T) {
	p := privacyTestPolicy(t, func(s *Settings) { s.Secrets = true; s.Rules = []Rule{{Kind: "SYNTH_KEY", Prefix: "synth_"}} })
	store := mustTokenStore(t, testTokenKey, DefaultMemoryLimits())
	engine := NewEngine(store, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	scanned := false
	engine.onRequestKnownScan = func(int) { scanned = true; cancel() }
	body, _ := json.Marshal(map[string]string{"content": "synth_" + strings.Repeat("a", 1<<20)})
	prep, err := engine.MaskJSON(ctx, p, Scope{SessionHMAC: "synthetic-request-local"}, body, RequestPriority)
	var pe *Error
	if !scanned || !errors.As(err, &pe) || pe.Code != CodeCanceled || len(prep.Body()) != 0 || prep.Stats().Masking <= 0 {
		t.Fatal("request-local cancellation did not fail closed")
	}
	prep.Close()
	store.mu.Lock()
	active := store.activeBytes
	store.mu.Unlock()
	if active != 0 {
		t.Fatalf("active_bytes=%d", active)
	}
}

func TestPrivacyEngineKnownScanActualDeadline(t *testing.T) {
	p := privacyTestPolicy(t, func(s *Settings) { s.Secrets = true })
	store := mustTokenStore(t, testTokenKey, DefaultMemoryLimits())
	scope := Scope{SessionHMAC: "synthetic-deadline"}
	publishLease(t, store, p, scope.SessionHMAC, "API_KEY", strings.Repeat("a", 32768)+"b")
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	scanned := false
	store.partitions[scope.SessionHMAC].known.onScan = func(int) { scanned = true; <-ctx.Done() }
	body, _ := json.Marshal(map[string]string{"content": strings.Repeat("a", 65536)})
	prep, err := NewEngine(store, nil).MaskJSON(ctx, p, scope, body, RequestPriority)
	var pe *Error
	if !scanned || !errors.Is(ctx.Err(), context.DeadlineExceeded) || !errors.As(err, &pe) || pe.Code != CodeTimeout || len(prep.Body()) != 0 || prep.Stats().Masking <= 0 {
		t.Fatal("actual deadline did not fail closed")
	}
	prep.Close()
	if store.activeBytes != 0 {
		t.Fatalf("active_bytes=%d", store.activeBytes)
	}
}

func TestPrivacyKnownAllEligibleOverlaps(t *testing.T) {
	k := newKnownIndex()
	for _, value := range []string{"!!!!!!!!", "!!!!!!!!!", "!!!!!!!!!!", "中文abcdefgh", "abcdefgh中文", "12345678", "123456789"} {
		for _, kind := range []string{"API_KEY", "PHONE"} {
			k.add(kind, value)
		}
	}
	text := "中文abcdefgh中文 " + strings.Repeat("!", 80) + " 123456789 12345678"
	out, _, err := k.spansContext(context.Background(), text, nil)
	if err != nil {
		t.Fatal("overlap scan failed")
	}
	expected := make(map[Candidate]bool)
	for _, entry := range k.values {
		for start := 0; start+len(entry.value) <= len(text); start++ {
			if text[start:start+len(entry.value)] != entry.value {
				continue
			}
			for _, kind := range entry.kinds {
				if standsAlone(kind, text, start, start+len(entry.value)) {
					expected[Candidate{Start: start, End: start + len(entry.value), Kind: kind, By: ByKnown}] = true
				}
			}
		}
	}
	if len(out) != len(expected) {
		t.Fatalf("actual=%d expected=%d", len(out), len(expected))
	}
	for _, c := range out {
		if !expected[c] {
			t.Fatal("unexpected or duplicate overlap")
		}
		delete(expected, c)
	}
}

func BenchmarkPrivacyKnownSingleMiss(b *testing.B) {
	for _, n := range []int{4096, 8192, 16384, 32768, 1 << 20} {
		b.Run(fmt.Sprintf("bytes-%d", n), func(b *testing.B) {
			k := newKnownIndex()
			k.add("API_KEY", strings.Repeat("a", n)+"b")
			text := strings.Repeat("a", 2*n)
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				out, _, err := k.spansContext(context.Background(), text, nil)
				if err != nil || len(out) != 0 {
					b.Fatal("bounded miss failed")
				}
			}
		})
	}
}
