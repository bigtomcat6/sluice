package quota

import (
	"context"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// scriptedRand returns scripted values in order and counts every draw. The last
// value repeats so a test can pin one extreme for a whole sequence.
type scriptedRand struct {
	mu     sync.Mutex
	values []float64
	calls  int
}

func (f *scriptedRand) next() float64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	value := f.values[0]
	if len(f.values) > 1 {
		f.values = f.values[1:]
	}
	f.calls++
	return value
}

func (f *scriptedRand) samples() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

// spans records the virtual start and end of every upstream query plus the
// observed overlap.
type spans struct {
	mu           sync.Mutex
	start, ended []time.Time
	active, peak int
}

func (r *spans) enter() {
	r.mu.Lock()
	r.start = append(r.start, time.Now())
	r.active++
	if r.active > r.peak {
		r.peak = r.active
	}
	r.mu.Unlock()
}

func (r *spans) leave() {
	r.mu.Lock()
	r.ended = append(r.ended, time.Now())
	r.active--
	r.mu.Unlock()
}

func (r *spans) report() (sends, peak int, span time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.start) == 0 {
		return 0, r.peak, 0
	}
	first, last := r.start[0], r.ended[0]
	for _, at := range r.start {
		if at.Before(first) {
			first = at
		}
	}
	for _, at := range r.ended {
		if at.After(last) {
			last = at
		}
	}
	return len(r.start), r.peak, last.Sub(first)
}

func accountRequest(vendor string, account int, read func(context.Context) Report) ReadRequest {
	return ReadRequest{
		Provider:       "account-" + string(rune('a'+account)),
		ConfigRevision: "revision-1",
		BaseURL:        "https://example.invalid/v1",
		Vendor:         vendor,
		Identity:       [32]byte{byte(account + 1)},
		Read:           read,
	}
}

// cacheKeyOf mirrors the service's identity for one test request.
func cacheKeyOf(request ReadRequest) cacheKey {
	return cacheKey{
		provider: request.Provider,
		revision: request.ConfigRevision,
		base:     request.BaseURL,
		vendor:   request.Vendor,
		binding:  request.BindingRevision,
		identity: request.Identity,
	}
}

// settle blocks until every background read finishes. It waits on each shared
// completion channel captured under the service lock.
func settle(t *testing.T, s *Service, requests []ReadRequest) {
	t.Helper()
	for _, request := range requests {
		s.mu.Lock()
		entry := s.entries[cacheKeyOf(request)]
		var done chan struct{}
		if entry != nil {
			done = entry.done
		}
		s.mu.Unlock()
		if done != nil {
			<-done
		}
	}
}

// TestVendorDelayStaysWithinBounds proves the spacing sample is not a constant:
// across many draws it stays inside the documented [300ms,1s] range and moves.
func TestVendorDelayStaysWithinBounds(t *testing.T) {
	s := New()
	seen := map[time.Duration]struct{}{}
	for i := 0; i < 256; i++ {
		gap := s.vendorDelay()
		if gap < vendorGapMin || gap > vendorGapMax {
			t.Fatalf("gap %v outside [%v,%v]", gap, vendorGapMin, vendorGapMax)
		}
		seen[gap] = struct{}{}
	}
	if len(seen) < 100 {
		t.Fatalf("only %d distinct gaps in 256 draws; spacing is effectively fixed", len(seen))
	}
}

// TestVendorGateCoalescesAutoAndManualReads proves a queued account sends once
// for every joined caller, whether a caller came from the automatic poll or a
// manual refresh, and that later cycles still reuse the retained cache.
func TestVendorGateCoalescesAutoAndManualReads(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := New()
		s.gapMin, s.gapMax = 0, 0
		blocked := make(chan struct{})
		entered := make(chan struct{})
		var sends atomic.Int32
		first := accountRequest("opencode-go", 0, func(context.Context) Report {
			close(entered)
			<-blocked
			return Report{Status: "ready", Windows: []Window{{ID: "rolling"}}}
		})
		joined := accountRequest("opencode-go", 1, func(context.Context) Report {
			sends.Add(1)
			return Report{Status: "ready", Windows: []Window{{ID: "rolling"}}}
		})
		go s.GetPrepared(context.Background(), first, false)
		<-entered
		// One automatic poll and one manual refresh for the same queued account
		// join a single pending read.
		autoResult := make(chan Report, 1)
		manualResult := make(chan Report, 1)
		go func() { autoResult <- s.GetPrepared(context.Background(), joined, false) }()
		synctest.Wait()
		go func() { manualResult <- s.GetPrepared(context.Background(), joined, true) }()
		synctest.Wait()
		close(blocked)
		for _, result := range []<-chan Report{autoResult, manualResult} {
			report := <-result
			if report.Status != "ready" && report.ErrorCode != "queued" {
				t.Fatalf("joined report = %+v", report)
			}
		}
		settle(t, s, []ReadRequest{first, joined})
		if got := sends.Load(); got != 1 {
			t.Fatalf("joined account sent %d times, want one shared query", got)
		}
		// Both cache cycles still apply to the retained result.
		if report := s.GetPrepared(context.Background(), joined, false); report.Status != "ready" {
			t.Fatalf("automatic cycle = %+v", report)
		}
		if report := s.GetPrepared(context.Background(), joined, true); report.Status != "ready" {
			t.Fatalf("manual cycle = %+v", report)
		}
	})
}

// TestVendorGateFailureReleasesCapacityPromptly proves a timed-out send frees
// the global slot and records its completion time, so a different vendor can
// send immediately and the same vendor waits only its saved gap.
func TestVendorGateFailureReleasesCapacityPromptly(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := New()
		s.rand = (&scriptedRand{values: []float64{0}}).next
		s.gapMin, s.gapMax = vendorGapMin, vendorGapMax
		timeoutSend := func(ctx context.Context) Report {
			<-ctx.Done()
			return Report{Status: "unavailable", ErrorCode: "timeout"}
		}
		first := accountRequest("zro", 0, timeoutSend)
		go s.GetPrepared(context.Background(), first, false)
		synctest.Wait()
		// While the timed-out query is still inside its eight-second deadline,
		// the global budget must not be the thing another vendor waits on: give
		// it a fresh account and confirm it can enter the send path promptly.
		immediate := make(chan time.Time, 1)
		other := accountRequest("clinepass", 1, func(context.Context) Report {
			immediate <- time.Now()
			return Report{Status: "ready", Windows: []Window{}}
		})
		go s.GetPrepared(context.Background(), other, false)
		synctest.Wait()
		start := time.Now()
		settle(t, s, []ReadRequest{first})
		if sentAt := <-immediate; sentAt.Sub(start) > time.Second {
			t.Fatalf("another vendor waited %v behind a timed-out send", sentAt.Sub(start))
		}
		// The same vendor schedules its next send from the completion instant plus
		// one gap; that gap is the only wait the next account pays. The send only
		// completed when its eight-second deadline expired.
		s.mu.Lock()
		gate := s.gates["zro"]
		s.mu.Unlock()
		if gate == nil {
			t.Fatal("vendor gate was not created")
		}
		var notBefore time.Time
		select {
		case notBefore = <-gate.turn:
			gate.turn <- notBefore
		default:
			t.Fatal("completed send published no turn")
		}
		if notBefore.IsZero() {
			t.Fatal("a completed send recorded no next-at")
		}
		delta := notBefore.Sub(start)
		if delta < queryTimeout+vendorGapMin || delta > queryTimeout+vendorGapMax {
			t.Fatalf("next-at offset = %v, want completion (%v) plus one sampled gap", delta, queryTimeout)
		}
	})
}

// TestVendorGateDropsInvalidatedQueuedEntry proves a read whose provider was
// invalidated (deleted or rebound) while it queued never sends.
func TestVendorGateDropsInvalidatedQueuedEntry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := New()
		s.gapMin, s.gapMax = 0, 0
		blocked := make(chan struct{})
		var sends atomic.Int32
		first := accountRequest("opendesign", 0, func(ctx context.Context) Report {
			sends.Add(1)
			select {
			case <-blocked:
			case <-ctx.Done():
				return Report{Status: "unavailable", ErrorCode: "timeout"}
			}
			return Report{Status: "ready", Windows: []Window{{ID: "rolling"}}}
		})
		second := accountRequest("opendesign", 1, func(context.Context) Report {
			sends.Add(1)
			return Report{Status: "ready", Windows: []Window{{ID: "rolling"}}}
		})
		firstD := make(chan Report, 1)
		go func() { firstD <- s.GetPrepared(context.Background(), first, false) }()
		// The first account is inside its send and blocked; the second account is
		// queued behind the vendor turn with no upstream request yet.
		synctest.Wait()
		if got := sends.Load(); got != 1 {
			t.Fatalf("sends before invalidation = %d", got)
		}
		secondD := make(chan Report, 1)
		go func() { secondD <- s.GetPrepared(context.Background(), second, false) }()
		synctest.Wait()
		// Deleting the account drops both entries; the queued read must not send
		// and must publish nothing.
		s.Invalidate(second.Provider)
		close(blocked)
		for _, result := range []<-chan Report{firstD, secondD} {
			report := <-result
			if report.Status == "ready" {
				continue
			}
			if report.ErrorCode != "busy" && report.ErrorCode != "queued" {
				t.Fatalf("report = %+v", report)
			}
			if len(report.Windows) != 0 || len(report.Balances) != 0 || report.UpdatedAt != nil {
				t.Fatalf("failure carried data: %+v", report)
			}
		}
		if got := sends.Load(); got != 1 {
			t.Fatalf("invalidated queued read reached the vendor: %d sends", got)
		}
	})
}

// settleAll waits for every shared read that is still running.
func settleAll(t *testing.T, s *Service) {
	t.Helper()
	for {
		s.mu.Lock()
		var pending chan struct{}
		for _, e := range s.entries {
			if e.done != nil {
				pending = e.done
				break
			}
		}
		s.mu.Unlock()
		if pending == nil {
			return
		}
		<-pending
	}
}

// TestVendorGateSerializesAccountsWithExactSpan pins one account query per
// vendor at a time, a fresh [300ms,1s] gap drawn after each completion, a
// five-second caller bound, and the exact virtual span for both extremes.
func TestVendorGateSerializesAccountsWithExactSpan(t *testing.T) {
	for _, tc := range []struct {
		name string
		rand float64
		span time.Duration
	}{
		{name: "minimum gap", rand: 0, span: 35_700 * time.Millisecond},
		{name: "maximum gap", rand: 1, span: 49 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := New()
				random := &scriptedRand{values: []float64{tc.rand}}
				s.rand = random.next
				rec := &spans{}
				requests := make([]ReadRequest, 0, 20)
				read := func(context.Context) Report {
					rec.enter()
					time.Sleep(1500 * time.Millisecond)
					rec.leave()
					return Report{Status: "ready", Windows: []Window{}}
				}
				for i := 0; i < 20; i++ {
					requests = append(requests, accountRequest("opencode-go", i, read))
				}
				results := make(chan Report, len(requests))
				var callers sync.WaitGroup
				for _, request := range requests {
					callers.Add(1)
					go func() {
						defer callers.Done()
						results <- s.GetPrepared(context.Background(), request, false)
					}()
				}
				callers.Wait()
				close(results)
				queued := 0
				for result := range results {
					switch result.Status {
					case "ready":
					case "unavailable":
						if result.ErrorCode != "queued" || len(result.Windows) != 0 || len(result.Balances) != 0 || result.Plan != nil {
							t.Fatalf("queued report carried data: %+v", result)
						}
						queued++
					default:
						t.Fatalf("unexpected report: %+v", result)
					}
				}
				if queued == 0 {
					t.Fatal("serialized vendor never reported a queued caller")
				}
				settle(t, s, requests)
				sends, peak, span := rec.report()
				if sends != 20 || peak != 1 || span != tc.span {
					t.Fatalf("sends=%d peak=%d span=%v, want 20/1/%v", sends, peak, span, tc.span)
				}
				if random.samples() != sends {
					t.Fatalf("gap samples = %d, want one per completion (%d)", random.samples(), sends)
				}
				for i, request := range requests {
					probe := request
					probe.Read = func(context.Context) Report {
						t.Fatalf("account %d queried again instead of reusing its cache", i)
						return Report{}
					}
					if cached := s.GetPrepared(context.Background(), probe, false); cached.Status != "ready" {
						t.Fatalf("account %d cache = %+v", i, cached)
					}
				}
				if again, _, _ := rec.report(); again != 20 {
					t.Fatalf("cache reuse sent %d extra queries", again-20)
				}
			})
		})
	}
}

// TestVendorGateSamplesEachCompletionAndIdleIsImmediate proves each completion
// draws its own gap and that once the saved instant has passed the next send
// starts with no extra wait.
func TestVendorGateSamplesEachCompletionAndIdleIsImmediate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := New()
		random := &scriptedRand{values: []float64{0, 0.5, 0}}
		s.rand = random.next
		rec := &spans{}
		read := func(context.Context) Report {
			rec.enter()
			time.Sleep(400 * time.Millisecond)
			rec.leave()
			return Report{Status: "ready", Windows: []Window{}}
		}
		requests := make([]ReadRequest, 0, 3)
		for i := 0; i < 3; i++ {
			request := accountRequest("commandcode", i, read)
			requests = append(requests, request)
			if report := s.GetPrepared(context.Background(), request, false); report.Status != "ready" {
				t.Fatalf("account %d = %+v", i, report)
			}
		}
		if random.samples() != 3 {
			t.Fatalf("gap samples = %d, want 3", random.samples())
		}
		// 400+300, 400+650, 400: each account pays only its own gap.
		if sends, _, span := rec.report(); sends != 3 || span != 2150*time.Millisecond {
			t.Fatalf("sends=%d span=%v, want 3/2.15s", sends, span)
		}
		s.mu.Lock()
		gate := s.gates["commandcode"]
		s.mu.Unlock()
		var notBefore time.Time
		select {
		case notBefore = <-gate.turn:
			gate.turn <- notBefore
		default:
			t.Fatal("completed send published no turn")
		}
		time.Sleep(time.Until(notBefore))
		start := time.Now()
		request := accountRequest("commandcode", 3, func(context.Context) Report {
			return Report{Status: "ready", Windows: []Window{}}
		})
		if report := s.GetPrepared(context.Background(), request, false); report.Status != "ready" {
			t.Fatalf("idle account = %+v", report)
		}
		if elapsed := time.Since(start); elapsed != 0 {
			t.Fatalf("idle vendor still waited %v", elapsed)
		}
	})
}

// TestVendorGatesKeepGlobalCapAndStayIndependent proves one vendor's gap or
// blocked query delays neither another vendor nor the shared four-slot cap.
func TestVendorGatesKeepGlobalCapAndStayIndependent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := New()
		s.rand = (&scriptedRand{values: []float64{1}}).next
		release := make(chan struct{})
		var started, active, peak atomic.Int32
		read := func(ctx context.Context) Report {
			n := active.Add(1)
			for old := peak.Load(); n > old && !peak.CompareAndSwap(old, n); old = peak.Load() {
			}
			started.Add(1)
			select {
			case <-release:
			case <-ctx.Done():
			}
			active.Add(-1)
			return Report{Status: "ready", Windows: []Window{}}
		}
		names := []string{"opencode-go", "commandcode", "clinepass", "zro", "amd-radeon-cloud", "opendesign"}
		requests := make([]ReadRequest, 0, len(names))
		for i, vendor := range names {
			requests = append(requests, accountRequest(vendor, i, read))
		}
		results := make(chan Report, len(requests))
		for _, request := range requests {
			go func() { results <- s.GetPrepared(context.Background(), request, false) }()
		}
		synctest.Wait()
		if got := started.Load(); got != 4 {
			t.Fatalf("started sends = %d, want the global cap of 4", got)
		}
		if got := peak.Load(); got != 4 {
			t.Fatalf("global peak = %d, want 4", got)
		}
		close(release)
		for range requests {
			if report := <-results; report.Status != "ready" && report.ErrorCode != "queued" {
				t.Fatalf("report = %+v", report)
			}
		}
		settle(t, s, requests)
		if got := peak.Load(); got > 4 {
			t.Fatalf("global peak exceeded the cap: %d", got)
		}
		for _, request := range requests {
			if cached := s.GetPrepared(context.Background(), request, false); cached.Status != "ready" {
				t.Fatalf("%s = %+v", request.Vendor, cached)
			}
		}
		// The first vendor now owns a one-second gap. A vendor that has never
		// sent starts immediately; only the spaced vendor waits.
		start := time.Now()
		fresh := accountRequest("fresh-vendor", 20, func(context.Context) Report {
			return Report{Status: "ready", Windows: []Window{}}
		})
		if report := s.GetPrepared(context.Background(), fresh, false); report.Status != "ready" {
			t.Fatalf("independent vendor = %+v", report)
		}
		if elapsed := time.Since(start); elapsed != 0 {
			t.Fatalf("another vendor's gap delayed an independent send by %v", elapsed)
		}
		spaced := accountRequest("opencode-go", 21, func(context.Context) Report {
			return Report{Status: "ready", Windows: []Window{}}
		})
		if report := s.GetPrepared(context.Background(), spaced, false); report.Status != "ready" {
			t.Fatalf("spaced vendor = %+v", report)
		}
		if elapsed := time.Since(start); elapsed != time.Second {
			t.Fatalf("spaced vendor waited %v, want its saved one-second gap", elapsed)
		}
	})
}

// TestVendorGateContinuesAfterRateLimitAndTimeout proves a failed account does
// not stall the vendor: a 429 or an eight-second timeout only delays the next
// account by the normal gap, and a caller that left while queued still gets the
// terminal answer from the retained cache.
func TestVendorGateContinuesAfterRateLimitAndTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := New()
		s.rand = (&scriptedRand{values: []float64{0}}).next
		var sent atomic.Int32
		// Each account has its own fixed outcome, so the assertion does not
		// depend on which random account took the vendor's first turn.
		behavior := func(code string, hang bool) func(context.Context) Report {
			return func(ctx context.Context) Report {
				sent.Add(1)
				if hang {
					<-ctx.Done()
					return Report{Status: "unavailable", ErrorCode: "timeout"}
				}
				if code != "" {
					return Report{Status: "unavailable", ErrorCode: code}
				}
				return Report{Status: "ready", Windows: []Window{{ID: "rolling"}}}
			}
		}
		requests := []ReadRequest{
			accountRequest("zro", 0, behavior("rate_limited", false)),
			accountRequest("zro", 1, behavior("", true)),
			accountRequest("zro", 2, behavior("", false)),
		}
		results := make(chan Report, len(requests))
		for _, request := range requests {
			go func() { results <- s.GetPrepared(context.Background(), request, false) }()
		}
		// Every caller is bounded at five seconds; the ones behind the hung query
		// leave with the explicit queued answer while it keeps running.
		var queued bool
		for i := 0; i < len(requests); i++ {
			report := <-results
			if report.ErrorCode == "queued" {
				queued = true
				if report.Status != "unavailable" || len(report.Windows) != 0 || len(report.Balances) != 0 || report.Plan != nil {
					t.Fatalf("queued report carried data: %+v", report)
				}
			}
		}
		if !queued {
			t.Fatal("the five-second caller bound never produced a queued answer")
		}
		settle(t, s, requests)
		if got := sent.Load(); got != 3 {
			t.Fatalf("sends = %d, want all three accounts to run", got)
		}
		for _, tc := range []struct {
			request ReadRequest
			status  string
			code    string
		}{
			{requests[0], "unavailable", "rate_limited"},
			{requests[1], "unavailable", "timeout"},
			{requests[2], "ready", ""},
		} {
			report := s.GetPrepared(context.Background(), tc.request, false)
			if report.Status != tc.status || report.ErrorCode != tc.code {
				t.Fatalf("%s report = %+v, want %s/%s", tc.request.Provider, report, tc.status, tc.code)
			}
			if tc.status == "unavailable" && (len(report.Windows) != 0 || len(report.Balances) != 0 || report.UpdatedAt != nil) {
				t.Fatalf("%s failure revived data: %+v", tc.request.Provider, report)
			}
		}
	})
}

// TestVendorGateSkipsRevalidatedQueuedAccounts proves a credential, binding or
// account-scope change detected after both gates prevents the send, records no
// gap, and never publishes the previous account's rows.
func TestVendorGateSkipsRevalidatedQueuedAccounts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := New()
		random := &scriptedRand{values: []float64{0}}
		s.rand = random.next
		rec := &spans{}
		var sent atomic.Int32
		read := func(context.Context) Report {
			sent.Add(1)
			rec.enter()
			time.Sleep(500 * time.Millisecond)
			rec.leave()
			return Report{Status: "ready", Windows: []Window{{ID: "rolling"}}}
		}
		// Only the queued account whose source moved is refused; the others keep
		// the credential they started with.
		first := accountRequest("opendesign", 0, read)
		skipped := accountRequest("opendesign", 1, read)
		skipped.Revalidate = func(context.Context) string { return "identity_mismatch" }
		third := accountRequest("opendesign", 2, read)
		results := make(chan Report, 3)
		for _, request := range []ReadRequest{first, skipped, third} {
			go func() { results <- s.GetPrepared(context.Background(), request, false) }()
		}
		for i := 0; i < 3; i++ {
			report := <-results
			if report.Status != "ready" && report.Status != "unavailable" {
				t.Fatalf("report = %+v", report)
			}
		}
		settle(t, s, []ReadRequest{first, skipped, third})
		// Two sends pay one gap each side of the skipped item: 500+300+500.
		if sends, _, span := rec.report(); sends != 2 || span != 1300*time.Millisecond {
			t.Fatalf("sends=%d span=%v, want 2/1.3s", sends, span)
		}
		if random.samples() != 2 {
			t.Fatalf("skipped item drew a gap: %d samples", random.samples())
		}
		if got := sent.Load(); got != 2 {
			t.Fatalf("skipped item reached the vendor: %d sends", got)
		}
		report := s.GetPrepared(context.Background(), skipped, false)
		if report.Status != "unavailable" || report.ErrorCode != "identity_mismatch" ||
			len(report.Windows) != 0 || len(report.Balances) != 0 || report.Plan != nil || report.UpdatedAt != nil {
			t.Fatalf("skipped report = %+v", report)
		}
	})
}

// TestVendorGateSavedGapCannotBeSkipped proves the saved not-before is published
// with the freed turn: a successor that takes the turn immediately after a
// completion still waits the full sampled gap instead of racing the write.
func TestVendorGateSavedGapCannotBeSkipped(t *testing.T) {
	for _, tc := range []struct {
		name string
		rand float64
	}{
		{name: "minimum gap", rand: 0},
		{name: "maximum gap", rand: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := New()
				random := &scriptedRand{values: []float64{tc.rand}}
				s.rand = random.next
				rec := &spans{}
				requests := make([]ReadRequest, 0, 3)
				read := func(context.Context) Report {
					rec.enter()
					time.Sleep(1500 * time.Millisecond)
					rec.leave()
					return Report{Status: "ready", Windows: []Window{}}
				}
				for i := 0; i < 3; i++ {
					requests = append(requests, accountRequest("opencode-go", i, read))
				}
				results := make(chan Report, len(requests))
				var callers sync.WaitGroup
				for _, request := range requests {
					callers.Add(1)
					go func() {
						defer callers.Done()
						results <- s.GetPrepared(context.Background(), request, false)
					}()
				}
				callers.Wait()
				close(results)
				for result := range results {
					if result.Status != "ready" && result.ErrorCode != "queued" {
						t.Fatalf("unexpected report: %+v", result)
					}
				}
				settle(t, s, requests)
				gap := time.Duration(float64(vendorGapMax-vendorGapMin)*tc.rand) + vendorGapMin
				// Two gaps only: every later send starts after its predecessor's
				// saved instant, so one missing write would shrink the span by a
				// whole gap and this test catches only that race.
				want := 3*1500*time.Millisecond + 2*gap
				sends, peak, span := rec.report()
				if sends != 3 || peak != 1 || span != want {
					t.Fatalf("sends=%d peak=%d span=%v, want 3/1/%v", sends, peak, span, want)
				}
				if random.samples() != sends {
					t.Fatalf("gap samples = %d, want one per completion (%d)", random.samples(), sends)
				}
			})
		})
	}
}

// TestVendorGateSavedGapCannotBeSkippedAfterFailure proves the not-before is
// also published under the turn after a failed send, so a successor cannot slip
// in between the failure and its spacing write.
func TestVendorGateSavedGapCannotBeSkippedAfterFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := New()
		s.rand = (&scriptedRand{values: []float64{1}}).next
		entered, release := make(chan struct{}), make(chan struct{})
		finish := sync.OnceFunc(func() { close(release) })
		defer finish()
		var calls atomic.Int32
		first := accountRequest("zro", 0, func(context.Context) Report {
			calls.Add(1)
			close(entered)
			<-release
			return Report{Status: "unavailable", ErrorCode: "rate_limited"}
		})
		secondAt := make(chan time.Time, 1)
		second := accountRequest("zro", 1, func(context.Context) Report {
			calls.Add(1)
			secondAt <- time.Now()
			return Report{Status: "ready", Windows: []Window{}}
		})
		firstDone := make(chan Report, 1)
		go func() { firstDone <- s.GetPrepared(context.Background(), first, false) }()
		<-entered
		secondDone := make(chan Report, 1)
		go func() { secondDone <- s.GetPrepared(context.Background(), second, false) }()
		synctest.Wait()
		completedAt := time.Now()
		finish()
		if report := <-firstDone; report.ErrorCode != "rate_limited" {
			t.Fatalf("first = %+v", report)
		}
		if sentAt := <-secondAt; sentAt.Sub(completedAt) != vendorGapMax {
			t.Fatalf("successor waited %v after a failed completion, want %v", sentAt.Sub(completedAt), vendorGapMax)
		}
		if report := <-secondDone; report.Status != "ready" {
			t.Fatalf("second = %+v", report)
		}
		if calls.Load() != 2 {
			t.Fatalf("sends = %d, want 2", calls.Load())
		}
	})
}

// TestVendorGateUnsentItemAddsNoGap proves a skipped item publishes "no pending
// spacing", so dropping obsolete work never delays the next real account.
func TestVendorGateUnsentItemAddsNoGap(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := New()
		s.rand = (&scriptedRand{values: []float64{1}}).next
		entered, release := make(chan struct{}), make(chan struct{})
		finish := sync.OnceFunc(func() { close(release) })
		defer finish()
		first := accountRequest("opendesign", 0, func(context.Context) Report {
			close(entered)
			<-release
			return Report{Status: "ready", Windows: []Window{}}
		})
		firstDone := make(chan Report, 1)
		go func() { firstDone <- s.GetPrepared(context.Background(), first, false) }()
		<-entered
		skipped := accountRequest("opendesign", 1, func(context.Context) Report {
			t.Error("revalidated item reached the vendor")
			return Report{}
		})
		skipped.Revalidate = func(context.Context) string { return "identity_mismatch" }
		thirdAt := make(chan time.Time, 1)
		third := accountRequest("opendesign", 2, func(context.Context) Report {
			thirdAt <- time.Now()
			return Report{Status: "ready", Windows: []Window{}}
		})
		skippedDone := make(chan Report, 1)
		go func() { skippedDone <- s.GetPrepared(context.Background(), skipped, false) }()
		thirdDone := make(chan Report, 1)
		go func() { thirdDone <- s.GetPrepared(context.Background(), third, false) }()
		synctest.Wait()
		completedAt := time.Now()
		finish()
		if report := <-firstDone; report.Status != "ready" {
			t.Fatalf("first = %+v", report)
		}
		if report := <-skippedDone; report.ErrorCode != "identity_mismatch" {
			t.Fatalf("skipped = %+v", report)
		}
		if sentAt := <-thirdAt; sentAt.Sub(completedAt) != vendorGapMax {
			t.Fatalf("third waited %v, want only the previous completion's %v", sentAt.Sub(completedAt), vendorGapMax)
		}
		if report := <-thirdDone; report.Status != "ready" {
			t.Fatalf("third = %+v", report)
		}
	})
}

// TestOutboundSlotWaitSurvivesMultipleWaves proves an unsent background read
// belongs to no caller: while the four shared slots are continuously occupied by
// other providers it keeps waiting across more than one eight-second window, and
// once a slot frees it sends under a fresh eight-second upstream deadline
// instead of inheriting an expired one.
func TestOutboundSlotWaitSurvivesMultipleWaves(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := New()
		s.gapMin, s.gapMax = 0, 0
		for range cap(s.slots) {
			s.slots <- struct{}{}
		}
		var sentAt atomic.Int64
		blocked := preparedRequest("slot-wave-provider", "zto-slow", 1, func(context.Context) Report {
			sentAt.Store(int64(time.Now().UnixNano()))
			return readyReport("rolling")
		})
		// The worker outlives the caller's cap so its slot wait is observable.
		// This exercises the shared worker, not the caller's cap: the caller
		// collects its queued answer early and the worker keeps running.
		done := make(chan Report, 1)
		go func() { done <- s.GetPrepared(context.Background(), blocked, false) }()

		// More than three independent eight-second windows pass with no slot
		// available. A worker that inherited one deadline would have timed out.
		time.Sleep(3*queryTimeout + time.Second)
		synctest.Wait()
		if report := <-done; report.ErrorCode != "queued" {
			t.Fatalf("caller answer = %+v, want queued while it waits", report)
		}
		if got := sentAt.Load(); got != 0 {
			t.Fatal("blocked read reached the vendor")
		}

		// Freeing one slot lets the still-running worker send. The send keeps its
		// own full window instead of the wait's expired one.
		<-s.slots
		synctest.Wait()
		if got := sentAt.Load(); got == 0 {
			t.Fatal("worker did not send after a slot freed")
		}
		settleAll(t, s)
		if cached := s.GetPrepared(context.Background(), blocked, false); cached.Status != "ready" {
			t.Fatalf("worker result = %+v", cached)
		}
	})
}

// TestOutboundSlotSendKeepsFullDeadline proves a send that starts after a long
// wait still receives the complete eight-second upstream deadline.
func TestOutboundSlotSendKeepsFullDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := New()
		s.gapMin, s.gapMax = 0, 0
		for range cap(s.slots) {
			s.slots <- struct{}{}
		}
		var budget atomic.Int64
		started := make(chan struct{})
		request := preparedRequest("deadline-provider", "opendesign", 9, func(ctx context.Context) Report {
			deadline, ok := ctx.Deadline()
			if !ok {
				t.Error("send had no deadline")
			}
			budget.Store(int64(time.Until(deadline)))
			close(started)
			time.Sleep(queryTimeout / 2)
			return readyReport("rolling")
		})
		// The worker is what this test measures; this caller collects its queued
		// answer at the ordinary cap while the shared read keeps running.
		go s.GetPrepared(context.Background(), request, false)
		// Let several slot windows pass, then free capacity.
		time.Sleep(queryTimeout + queryTimeout/2)
		synctest.Wait()
		for range cap(s.slots) {
			<-s.slots
		}
		<-started
		if got := time.Duration(budget.Load()); got < queryTimeout-time.Second {
			t.Fatalf("send budget = %v, want a fresh %v", got, queryTimeout)
		}
		settleAll(t, s)
		if cached := s.GetPrepared(context.Background(), request, false); cached.Status != "ready" {
			t.Fatalf("worker result = %+v", cached)
		}
	})
}

func TestQuotaCallerReceivesResultAfterFourSeconds(t *testing.T) {
	for _, upstream := range []time.Duration{4500 * time.Millisecond, 4950 * time.Millisecond, 6 * time.Second} {
		t.Run(upstream.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var calls atomic.Int32
				s := newService(roundTripFunc(func(*http.Request) (*http.Response, error) {
					calls.Add(1)
					time.Sleep(upstream)
					return reply(200, goUsage), nil
				}))
				start := time.Now()
				p := provider(t, "https://opencode.ai/zen/go/v1")
				report := s.Get(context.Background(), p, "r1", false)
				elapsed := time.Since(start)
				settleAll(t, s)
				if upstream <= CallerBudget {
					if report.Status != "ready" || elapsed != upstream {
						t.Errorf("after %v got %s/%s, want ready at %v", elapsed, report.Status, report.ErrorCode, upstream)
					}
				} else if elapsed != CallerBudget || report.ErrorCode != "queued" || len(report.Windows)+len(report.Balances) != 0 || report.Plan != nil {
					t.Errorf("after %v got %s/%s, want empty queued at 5s", elapsed, report.Status, report.ErrorCode)
				}
				if cached := s.Get(context.Background(), p, "r1", false); cached.Status != "ready" || calls.Load() != 1 {
					t.Fatalf("background result was not cached: %s/%s, %d calls", cached.Status, cached.ErrorCode, calls.Load())
				}
			})
		})
	}
}

func TestQuotaSendRechecksDeadlineAndAttachmentAfterVerification(t *testing.T) {
	for _, mode := range []string{"expired", "invalidated"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var sends atomic.Int32
				s := newService(roundTripFunc(func(*http.Request) (*http.Response, error) {
					sends.Add(1)
					return reply(200, goUsage), nil
				}))
				p := provider(t, "https://opencode.ai/zen/go/v1")
				samples := &scriptedRand{values: []float64{0}}
				s.rand = samples.next
				s.Get(context.Background(), p, "r1", false, func(ctx context.Context) string {
					deadline, _ := ctx.Deadline()
					if time.Until(deadline) <= CallerBudget { // This is the caller, not the worker.
						return ""
					}
					if mode == "expired" {
						<-ctx.Done()
					} else {
						s.Invalidate(p.ID)
					}
					return ""
				})
				time.Sleep(queryTimeout)
				synctest.Wait()
				if calls := sends.Load(); calls != 0 || samples.samples() != 0 {
					t.Fatalf("unverified work made %d upstream requests and scheduled %d gaps", calls, samples.samples())
				}
			})
		})
	}
}

// TestQuotaCallerBudgetCoversAdmissionAndFailsClosed proves one five-second
// budget spans admission, the shared wait and the closing identity check: a
// caller whose reserve runs out never reports queued, and an expired identity
// change reports its existing credential error with no data instead.
func TestQuotaCallerBudgetCoversAdmissionAndFailsClosed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := New()
		s.gapMin, s.gapMax = 0, 0
		entered, release := make(chan struct{}), make(chan struct{})
		finish := sync.OnceFunc(func() { close(release) })
		defer finish()
		blocked := preparedRequest("budget-provider", "opendesign", 1, func(context.Context) Report {
			close(entered)
			<-release
			return readyReport("rolling")
		})
		// This worker must outlive the caller's cap so it can be observed.
		go s.GetPrepared(context.Background(), blocked, false)
		<-entered

		// A queued caller spends its whole five-second budget waiting. It must
		// report the unverified budget instead of a queued marker that claims the
		// identity was checked.
		queued := preparedRequest("budget-provider-two", "opendesign", 2, func(context.Context) Report {
			return readyReport("rolling")
		})
		// Occupy the vendor gate under the same vendor so this second read waits.
		gateHolder := make(chan struct{})
		holder := preparedRequest("budget-holder", "opendesign", 3, func(context.Context) Report {
			<-gateHolder
			return readyReport("rolling")
		})
		go s.GetPrepared(context.Background(), holder, false)
		synctest.Wait()

		// An identity check that cannot complete inside the reserve fails closed.
		budget, cancel := context.WithTimeout(context.Background(), time.Millisecond)
		defer cancel()
		queued.Revalidate = func(ctx context.Context) string {
			<-ctx.Done()
			return ""
		}
		report := s.GetPrepared(budget, queued, false)
		if report.ErrorCode != "timeout" || len(report.Windows) != 0 || len(report.Balances) != 0 || report.UpdatedAt != nil {
			t.Fatalf("expired budget report = %+v, want a closed timeout with no data", report)
		}
		close(gateHolder)
		finish()
		settleAll(t, s)
	})
}

// TestQuotaBudgetCoversCoordinatorRevalidation proves the service budget also
// bounds the closing revalidation: a caller whose reserve cannot finish the
// check fails closed instead of presenting a stale projection, while a budget
// with time left keeps the authoritative credential answer.
func TestQuotaBudgetCoversCoordinatorRevalidation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := New()
		s.gapMin, s.gapMax = 0, 0
		var calls atomic.Int32
		s.client = &http.Client{Timeout: queryTimeout, Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			calls.Add(1)
			return reply(200, goUsage), nil
		})}
		short := preparedRequest("short-budget", "opencode-go", 7, func(context.Context) Report {
			return readyReport("rolling")
		})
		budget, cancel := context.WithTimeout(context.Background(), time.Millisecond)
		defer cancel()
		short.Revalidate = func(ctx context.Context) string {
			<-ctx.Done()
			return "identity_mismatch"
		}
		report := s.GetPrepared(budget, short, false)
		if report.ErrorCode != "timeout" || len(report.Windows) != 0 {
			t.Fatalf("short budget = %+v", report)
		}
		if calls.Load() != 0 {
			t.Fatalf("short budget reached the vendor: %d calls", calls.Load())
		}
		settleAll(t, s)
		// A check that runs out inside the send gate still never reaches the
		// vendor with unverified data.
		if calls.Load() != 0 {
			t.Fatalf("unverified send reached the vendor: %d calls", calls.Load())
		}
		full := preparedRequest("full-budget", "opencode-go", 8, func(context.Context) Report {
			return readyReport("rolling")
		})
		full.Revalidate = func(context.Context) string { return "identity_mismatch" }
		if report := s.GetPrepared(context.Background(), full, false); report.ErrorCode != "identity_mismatch" || len(report.Windows) != 0 {
			t.Fatalf("verified credential answer = %+v", report)
		}
		settleAll(t, s)
	})
}
