package quota

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sync/atomic"
	"testing"
	"time"
)

func preparedRequest(provider, vendor string, identity int, read func(context.Context) Report) ReadRequest {
	var digest [32]byte
	digest[0] = byte(identity)
	digest[1] = byte(identity >> 8)
	return ReadRequest{
		Provider:        provider,
		ConfigRevision:  "revision-1",
		BaseURL:         "https://example.invalid/v1",
		Vendor:          vendor,
		BindingRevision: "binding-1",
		Identity:        digest,
		Read:            read,
	}
}

func readyReport(windowID string) Report {
	return Report{Status: "ready", Windows: []Window{{ID: windowID}}, Balances: []Balance{}}
}

// testService is the external-path service without vendor spacing. Spacing and
// its bounds have their own simulated-clock tests; the rest would otherwise pay
// a real 300ms–1s wait per read.
func testService() *Service {
	s := New()
	s.gapMin, s.gapMax = 0, 0
	return s
}

func TestExternalCache(t *testing.T) {
	t.Run("sixty second expiry and forced cooldown", func(t *testing.T) {
		now := time.Date(2026, 10, 27, 0, 0, 0, 0, time.UTC)
		var calls atomic.Int32
		s := New()
		s.gapMin, s.gapMax = 0, 0
		s.now = func() time.Time { return now }
		request := preparedRequest("cache-provider", "opendesign", 1, func(context.Context) Report {
			calls.Add(1)
			return readyReport("rolling")
		})
		s.GetPrepared(context.Background(), request, false)
		now = now.Add(4 * time.Second)
		s.GetPrepared(context.Background(), request, true)
		if calls.Load() != 1 {
			t.Fatal("forced refresh ignored the five second cooldown")
		}
		now = now.Add(time.Second)
		s.GetPrepared(context.Background(), request, true)
		if calls.Load() != 2 {
			t.Fatal("forced refresh refused at five seconds")
		}
		now = now.Add(59 * time.Second)
		s.GetPrepared(context.Background(), request, false)
		if calls.Load() != 2 {
			t.Fatal("cache expired before sixty seconds")
		}
		now = now.Add(time.Second)
		s.GetPrepared(context.Background(), request, false)
		if calls.Load() != 3 {
			t.Fatal("cache did not expire at sixty seconds")
		}
	})

	t.Run("bounded to 256 entries", func(t *testing.T) {
		var calls atomic.Int32
		s := testService()
		for i := 0; i < maxEntries+20; i++ {
			request := preparedRequest(fmt.Sprintf("provider-%03d", i), "opendesign", i, func(context.Context) Report {
				calls.Add(1)
				return readyReport("rolling")
			})
			s.GetPrepared(context.Background(), request, false)
		}
		s.mu.Lock()
		size := len(s.entries)
		s.mu.Unlock()
		if size != maxEntries {
			t.Fatalf("cache size = %d, want %d", size, maxEntries)
		}
		before := calls.Load()
		last := preparedRequest(fmt.Sprintf("provider-%03d", maxEntries+19), "opendesign", maxEntries+19, func(context.Context) Report {
			calls.Add(1)
			return readyReport("rolling")
		})
		s.GetPrepared(context.Background(), last, false)
		if calls.Load() != before {
			t.Fatal("most recent entry was not retained")
		}
	})

	t.Run("canceled waiter does not cancel another", func(t *testing.T) {
		entered := make(chan struct{})
		release := make(chan struct{})
		var calls atomic.Int32
		s := testService()
		request := preparedRequest("cancel-provider", "opendesign", 2, func(context.Context) Report {
			calls.Add(1)
			close(entered)
			<-release
			return readyReport("rolling")
		})
		ctx, cancel := context.WithCancel(context.Background())
		first := make(chan Report, 1)
		second := make(chan Report, 1)
		go func() { first <- s.GetPrepared(ctx, request, false) }()
		<-entered
		go func() { second <- s.GetPrepared(context.Background(), request, false) }()
		cancel()
		if report := <-first; report.Status != "unavailable" || report.ErrorCode != "canceled" {
			t.Fatalf("canceled waiter = %+v", report)
		}
		close(release)
		if report := <-second; report.Status != "ready" {
			t.Fatalf("shared waiter = %+v", report)
		}
		if report := s.GetPrepared(context.Background(), request, false); report.Status != "ready" || calls.Load() != 1 {
			t.Fatal("canceled caller poisoned the cache")
		}
	})

	t.Run("identity and binding revision isolate entries", func(t *testing.T) {
		var calls atomic.Int32
		s := testService()
		read := func(context.Context) Report {
			calls.Add(1)
			return readyReport("rolling")
		}
		base := preparedRequest("identity-provider", "opendesign", 4, read)
		s.GetPrepared(context.Background(), base, false)
		s.GetPrepared(context.Background(), base, false)
		if calls.Load() != 1 {
			t.Fatal("identical identity did not reuse the cache")
		}
		changedIdentity := base
		changedIdentity.Identity[0] ^= 0xff
		s.GetPrepared(context.Background(), changedIdentity, false)
		changedBinding := base
		changedBinding.BindingRevision = "binding-2"
		s.GetPrepared(context.Background(), changedBinding, false)
		changedRevision := base
		changedRevision.ConfigRevision = "revision-2"
		s.GetPrepared(context.Background(), changedRevision, false)
		changedBase := base
		changedBase.BaseURL = "https://example.invalid/v2"
		s.GetPrepared(context.Background(), changedBase, false)
		if calls.Load() != 5 {
			t.Fatalf("identity scopes shared cached data: calls=%d", calls.Load())
		}
	})

	t.Run("caller mutation cannot change cached data", func(t *testing.T) {
		stamp := time.Date(2026, 10, 27, 1, 2, 3, 0, time.UTC)
		var calls atomic.Int32
		s := testService()
		s.gapMin, s.gapMax = 0, 0
		request := preparedRequest("mutation-provider", "opendesign", 3, func(context.Context) Report {
			calls.Add(1)
			duration := int64(18000)
			remaining := 1.5
			return Report{
				Status: "partial",
				Windows: []Window{{
					ID:              "rolling",
					Unit:            "credits",
					Remaining:       &remaining,
					DurationSeconds: &duration,
					ResetMode:       "anchored_recurring",
					UsedExact:       "9007199254740993",
					LimitExact:      "18014398509481986",
					RemainingExact:  "9007199254740993",
					UpdatedAt:       &stamp,
				}},
				Balances: []Balance{{
					ID:           "wallet",
					Unit:         "USD",
					Remaining:    &remaining,
					ExactDecimal: "0.00000001",
					UpdatedAt:    &stamp,
				}},
			}
		})
		first := s.GetPrepared(context.Background(), request, false)
		*first.Windows[0].Remaining = 99
		*first.Windows[0].DurationSeconds = 1
		first.Windows[0].ResetMode = "changed"
		first.Windows[0].UsedExact = "changed"
		*first.Windows[0].UpdatedAt = time.Time{}
		*first.Balances[0].Remaining = 99
		first.Balances[0].ExactDecimal = "changed"
		*first.Balances[0].UpdatedAt = time.Time{}

		second := s.GetPrepared(context.Background(), request, false)
		if calls.Load() != 1 {
			t.Fatal("mutation bypassed cache")
		}
		window := second.Windows[0]
		if window.Remaining == nil || *window.Remaining != 1.5 || window.DurationSeconds == nil || *window.DurationSeconds != 18000 ||
			window.ResetMode != "anchored_recurring" || window.UsedExact != "9007199254740993" || window.UpdatedAt == nil || window.UpdatedAt.IsZero() {
			t.Fatalf("window alias = %+v", window)
		}
		balance := second.Balances[0]
		if balance.Remaining == nil || *balance.Remaining != 1.5 || balance.ExactDecimal != "0.00000001" || balance.UpdatedAt == nil || balance.UpdatedAt.IsZero() {
			t.Fatalf("balance alias = %+v", balance)
		}
	})

	t.Run("reader update time is preserved", func(t *testing.T) {
		readerStamp := time.Date(2026, 10, 27, 1, 2, 3, 0, time.UTC)
		completedAt := time.Date(2026, 10, 27, 9, 8, 7, 0, time.UTC)
		s := testService()
		s.now = func() time.Time { return completedAt }
		request := preparedRequest("timestamp-provider", "opendesign", 5, func(context.Context) Report {
			return Report{Status: "ready", UpdatedAt: &readerStamp, Windows: []Window{{ID: "rolling"}}, Balances: []Balance{}}
		})
		first := s.GetPrepared(context.Background(), request, false)
		if first.UpdatedAt == nil || !first.UpdatedAt.Equal(readerStamp) {
			t.Fatalf("reader update time was replaced: %v", first.UpdatedAt)
		}
		cached := s.GetPrepared(context.Background(), request, false)
		if cached.UpdatedAt == nil || !cached.UpdatedAt.Equal(readerStamp) {
			t.Fatalf("cached reader update time was replaced: %v", cached.UpdatedAt)
		}

		legacy := preparedRequest("timestamp-legacy-provider", "opendesign", 6, func(context.Context) Report {
			return readyReport("rolling")
		})
		if report := s.GetPrepared(context.Background(), legacy, false); report.UpdatedAt == nil || !report.UpdatedAt.Equal(completedAt) {
			t.Fatalf("legacy update time = %v, want completion time %v", report.UpdatedAt, completedAt)
		}
	})

	t.Run("producer mutation cannot change cached data", func(t *testing.T) {
		wantStamp := time.Date(2026, 10, 27, 1, 2, 3, 0, time.UTC)
		stamp := wantStamp
		windowRemaining := 1.5
		walletRemaining := 2.5
		duration := int64(18000)
		var producer Report
		var calls atomic.Int32
		s := testService()
		request := preparedRequest("producer-provider", "opendesign", 3, func(context.Context) Report {
			calls.Add(1)
			producer = Report{
				Status: "partial",
				Plan:   &Plan{ID: "individual-test", ResetsAt: &stamp},
				Windows: []Window{{
					ID:              "rolling",
					Unit:            "credits",
					Remaining:       &windowRemaining,
					DurationSeconds: &duration,
					ResetMode:       "anchored_recurring",
					UsedExact:       "3",
					LimitExact:      "10",
					RemainingExact:  "7",
					UpdatedAt:       &stamp,
				}},
				Balances: []Balance{{
					ID:           "wallet",
					Unit:         "USD",
					Remaining:    &walletRemaining,
					ExactDecimal: "1.25",
					UpdatedAt:    &stamp,
				}},
			}
			return producer
		})
		s.GetPrepared(context.Background(), request, false)

		producer.Status = "auth_required"
		producer.Plan.ID = "changed"
		*producer.Plan.ResetsAt = time.Time{}
		producer.Windows[0].ID = "changed"
		producer.Windows[0].ResetMode = "changed"
		producer.Windows[0].UsedExact = "changed"
		*producer.Windows[0].Remaining = 99
		*producer.Windows[0].DurationSeconds = 1
		*producer.Windows[0].UpdatedAt = time.Time{}
		producer.Balances[0].ID = "changed"
		producer.Balances[0].ExactDecimal = "changed"
		*producer.Balances[0].Remaining = 99
		*producer.Balances[0].UpdatedAt = time.Time{}

		second := s.GetPrepared(context.Background(), request, false)
		if calls.Load() != 1 {
			t.Fatal("producer mutation bypassed cache")
		}
		if second.Status != "partial" || second.Plan == nil || second.Plan.ID != "individual-test" ||
			second.Plan.ResetsAt == nil || !second.Plan.ResetsAt.Equal(wantStamp) {
			t.Fatalf("producer mutated cached plan: %+v", second.Plan)
		}
		window := second.Windows[0]
		if window.ID != "rolling" || window.ResetMode != "anchored_recurring" || window.UsedExact != "3" ||
			window.Remaining == nil || *window.Remaining != 1.5 || window.DurationSeconds == nil || *window.DurationSeconds != 18000 ||
			window.UpdatedAt == nil || !window.UpdatedAt.Equal(wantStamp) {
			t.Fatalf("producer mutated cached window: %+v", window)
		}
		balance := second.Balances[0]
		if balance.ID != "wallet" || balance.ExactDecimal != "1.25" || balance.Remaining == nil || *balance.Remaining != 2.5 ||
			balance.UpdatedAt == nil || !balance.UpdatedAt.Equal(wantStamp) {
			t.Fatalf("producer mutated cached balance: %+v", balance)
		}
	})

	t.Run("all vendors share four provider slots", func(t *testing.T) {
		var active, maximum atomic.Int32
		started := make(chan struct{}, 8)
		release := make(chan struct{})
		s := testService()
		done := make(chan Report, 8)
		// Eight distinct vendors: the per-vendor gate cannot be what bounds them,
		// so the shared four provider slots are the only remaining limit.
		vendors := []string{"opendesign", "opencode-go", "commandcode", "clinepass", "zro", "amd-radeon-cloud", "opendesign-two", "opencode-two"}
		requests := make([]ReadRequest, 0, 8)
		for i := 0; i < 8; i++ {
			i := i
			request := preparedRequest(fmt.Sprintf("slot-provider-%d", i), vendors[i], i, func(rctx context.Context) Report {
				n := active.Add(1)
				for old := maximum.Load(); n > old && !maximum.CompareAndSwap(old, n); old = maximum.Load() {
				}
				started <- struct{}{}
				select {
				case <-release:
				case <-rctx.Done():
				}
				active.Add(-1)
				return readyReport("rolling")
			})
			requests = append(requests, request)
			go func() { done <- s.GetPrepared(context.Background(), request, false) }()
		}
		for i := 0; i < 4; i++ {
			<-started
		}
		select {
		case <-started:
			t.Error("more than four provider reads overlapped")
		case <-time.After(25 * time.Millisecond):
		}
		close(release)
		for i := 0; i < 8; i++ {
			report := <-done
			if report.Status != "ready" && report.ErrorCode != "queued" {
				t.Fatalf("slot read = %+v", report)
			}
		}
		settle(t, s, requests)
		if maximum.Load() > 4 {
			t.Fatalf("concurrent provider reads = %d", maximum.Load())
		}
	})
}

func TestExternalCacheBinding(t *testing.T) {
	t.Run("invalidation fences in-flight result", func(t *testing.T) {
		started := make(chan struct{})
		release := make(chan struct{})
		defer func() {
			select {
			case <-release:
			default:
				close(release)
			}
		}()
		var calls atomic.Int32
		s := testService()
		request := preparedRequest("binding-provider", "opendesign", 1, func(context.Context) Report {
			call := calls.Add(1)
			if call == 1 {
				close(started)
				<-release
				return readyReport("old")
			}
			return readyReport("new")
		})
		oldResult := make(chan Report, 1)
		go func() { oldResult <- s.GetPrepared(context.Background(), request, false) }()
		<-started

		// Invalidation drops the running entry. The replacement read cannot send
		// while the old one still owns the vendor turn, so it is bounded rather
		// than reusing the invalidated snapshot.
		s.Invalidate("binding-provider")
		newResult := make(chan Report, 1)
		go func() { newResult <- s.GetPrepared(context.Background(), request, false) }()
		select {
		case report := <-newResult:
			if report.Status != "unavailable" || report.ErrorCode != "queued" ||
				len(report.Windows) != 0 || len(report.Balances) != 0 {
				t.Fatalf("replacement read reused the invalidated entry: %+v", report)
			}
		case <-time.After(500 * time.Millisecond):
			// It is also correct for the replacement to wait behind the vendor
			// gate until the old send finishes.
		}

		close(release)
		select {
		case report := <-oldResult:
			if len(report.Windows) != 1 || report.Windows[0].ID != "old" {
				t.Fatalf("original waiter lost its result: %+v", report)
			}
		case <-time.After(500 * time.Millisecond):
			t.Fatal("original waiter did not complete")
		}
		select {
		case report := <-newResult:
			if report.Status != "ready" || len(report.Windows) != 1 || report.Windows[0].ID != "new" {
				t.Fatalf("replacement read never started its own send: %+v", report)
			}
		case <-time.After(500 * time.Millisecond):
			t.Fatal("replacement read did not start after the invalidated entry finished")
		}

		cached := s.GetPrepared(context.Background(), request, false)
		if len(cached.Windows) != 1 || cached.Windows[0].ID != "new" || calls.Load() != 2 {
			t.Fatalf("old result repopulated cache: %+v calls=%d", cached, calls.Load())
		}
	})

	t.Run("auth rejection clears good data", func(t *testing.T) {
		now := time.Date(2026, 10, 27, 0, 0, 0, 0, time.UTC)
		var step atomic.Int32
		s := testService()
		s.now = func() time.Time { return now }
		request := preparedRequest("auth-provider", "opendesign", 2, func(context.Context) Report {
			switch step.Add(1) {
			case 1, 4:
				return readyReport("rolling")
			case 2:
				return Report{Status: "auth_required", ErrorCode: "auth_required", Windows: []Window{{ID: "rolling"}}}
			case 3:
				return Report{Status: "unavailable", ErrorCode: "network_error"}
			case 5:
				return Report{Status: "unavailable", ErrorCode: "forbidden"}
			default:
				return Report{Status: "unavailable", ErrorCode: "rate_limited"}
			}
		})
		if report := s.GetPrepared(context.Background(), request, false); report.Status != "ready" || len(report.Windows) != 1 {
			t.Fatalf("initial = %+v", report)
		}
		now = now.Add(61 * time.Second)
		if report := s.GetPrepared(context.Background(), request, false); report.Status != "auth_required" || len(report.Windows) != 0 || report.UpdatedAt != nil {
			t.Fatalf("401 retained data: %+v", report)
		}
		now = now.Add(61 * time.Second)
		if report := s.GetPrepared(context.Background(), request, false); report.Status != "unavailable" || report.ErrorCode != "network_error" || len(report.Windows) != 0 || report.UpdatedAt != nil {
			t.Fatalf("network revived rejected data: %+v", report)
		}
		now = now.Add(61 * time.Second)
		if report := s.GetPrepared(context.Background(), request, false); report.Status != "ready" || len(report.Windows) != 1 {
			t.Fatalf("fresh success = %+v", report)
		}
		now = now.Add(61 * time.Second)
		if report := s.GetPrepared(context.Background(), request, false); report.ErrorCode != "forbidden" || len(report.Windows) != 0 || report.UpdatedAt != nil {
			t.Fatalf("403 retained data: %+v", report)
		}
		now = now.Add(61 * time.Second)
		if report := s.GetPrepared(context.Background(), request, false); report.ErrorCode != "rate_limited" || len(report.Windows) != 0 || report.UpdatedAt != nil {
			t.Fatalf("429 revived rejected data: %+v", report)
		}
	})

	t.Run("identity rejection is never revived", func(t *testing.T) {
		now := time.Date(2026, 10, 27, 0, 0, 0, 0, time.UTC)
		var step atomic.Int32
		s := testService()
		s.now = func() time.Time { return now }
		request := preparedRequest("identity-reject-provider", "opendesign", 4, func(context.Context) Report {
			switch step.Add(1) {
			case 1:
				return readyReport("rolling")
			case 2:
				return Report{Status: "unavailable", ErrorCode: "identity_mismatch", Windows: []Window{{ID: "rolling"}}}
			default:
				return Report{Status: "unavailable", ErrorCode: "network_error"}
			}
		})
		if report := s.GetPrepared(context.Background(), request, false); report.Status != "ready" || len(report.Windows) != 1 {
			t.Fatalf("initial = %+v", report)
		}
		now = now.Add(61 * time.Second)
		if report := s.GetPrepared(context.Background(), request, false); report.ErrorCode != "identity_mismatch" || len(report.Windows) != 0 || report.UpdatedAt != nil {
			t.Fatalf("identity rejection retained data: %+v", report)
		}
		now = now.Add(61 * time.Second)
		if report := s.GetPrepared(context.Background(), request, false); report.ErrorCode != "network_error" || len(report.Windows) != 0 || report.UpdatedAt != nil {
			t.Fatalf("network revived rejected identity data: %+v", report)
		}
	})

	t.Run("supplementary auth keeps verified workspace data", func(t *testing.T) {
		now := time.Date(2026, 10, 27, 0, 0, 0, 0, time.UTC)
		var step atomic.Int32
		s := testService()
		s.now = func() time.Time { return now }
		request := preparedRequest("summary-provider", "opendesign", 3, func(context.Context) Report {
			switch step.Add(1) {
			case 1, 2:
				return Report{Status: "partial", ErrorCode: "auth_required", Windows: []Window{{ID: "rolling"}}, Balances: []Balance{{ID: "wallet", Unit: "USD"}}}
			default:
				return Report{Status: "unavailable", ErrorCode: "network_error"}
			}
		})
		if report := s.GetPrepared(context.Background(), request, false); len(report.Windows) != 1 || len(report.Balances) != 1 {
			t.Fatalf("supplementary failure erased data: %+v", report)
		}
		now = now.Add(61 * time.Second)
		if report := s.GetPrepared(context.Background(), request, false); len(report.Windows) != 1 || len(report.Balances) != 1 {
			t.Fatalf("supplementary partial refresh lost data: %+v", report)
		}
		now = now.Add(61 * time.Second)
		report := s.GetPrepared(context.Background(), request, false)
		if report.Status != "stale" || report.ErrorCode != "network_error" || len(report.Windows) != 1 || len(report.Balances) != 1 {
			t.Fatalf("supplementary partial data was cleared: %+v", report)
		}
	})
}

func TestLegacyQuotaWire(t *testing.T) {
	fixed := time.Date(2026, 10, 27, 0, 0, 0, 0, time.UTC)

	t.Run("OpenCode", func(t *testing.T) {
		p := provider(t, "https://opencode.ai/zen/go/v1")
		s := serviceWith(func(*http.Request) (*http.Response, error) { return reply(200, goUsage), nil })
		s.now = func() time.Time { return fixed }
		report := s.Get(context.Background(), p, "r1", false)
		raw, err := json.Marshal(report)
		if err != nil {
			t.Fatal(err)
		}
		want := `{"provider":"account-one","vendor":"opencode-go","config_revision":"r1","status":"ready","checked_at":"2026-10-27T00:00:00Z","updated_at":"2026-10-27T00:00:00Z","plan":null,"windows":[{"id":"rolling","unit":"percent","used":0,"limit":100,"remaining":100,"used_percent":0,"limited":false,"resets_at":null},{"id":"weekly","unit":"percent","used":55,"limit":100,"remaining":45,"used_percent":55,"limited":true,"resets_at":"2026-11-01T12:00:00Z"}],"balances":[],"exhaustion":null}`
		if string(raw) != want {
			t.Fatalf("OpenCode wire changed:\n got %s\nwant %s", raw, want)
		}
	})

	t.Run("CommandCode", func(t *testing.T) {
		p := provider(t, "https://api.commandcode.ai/provider/v1")
		s := serviceWith(func(r *http.Request) (*http.Response, error) {
			if r.URL.Path == "/alpha/billing/subscriptions" {
				return reply(200, `{"data":{"planId":"individual-test","status":"active","currentPeriodEnd":"2027-01-01T00:00:00Z"}}`), nil
			}
			return reply(200, `{"credits":{"monthlyCredits":3,"purchasedCredits":"4.5","freeCredits":null},"windowLimits":{"fiveHour":{"used":"1","cap":"10","exceeded":false}}}`), nil
		})
		s.now = func() time.Time { return fixed }
		report := s.Get(context.Background(), p, "r1", false)
		raw, err := json.Marshal(report)
		if err != nil {
			t.Fatal(err)
		}
		want := `{"provider":"account-one","vendor":"commandcode","config_revision":"r1","status":"ready","checked_at":"2026-10-27T00:00:00Z","updated_at":"2026-10-27T00:00:00Z","plan":{"id":"individual-test","resets_at":"2027-01-01T00:00:00Z"},"windows":[{"id":"rolling","unit":"credits","used":1,"limit":10,"remaining":9,"used_percent":10,"limited":false,"resets_at":null}],"balances":[{"id":"monthly","unit":"credits","remaining":3},{"id":"purchased","unit":"credits","remaining":4.5}],"exhaustion":null}`
		if string(raw) != want {
			t.Fatalf("CommandCode wire changed:\n got %s\nwant %s", raw, want)
		}
	})
}
