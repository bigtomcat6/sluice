package quota

import (
	"context"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"sluice/internal/credentials"
)

// TestExhaustionConfirmationReadReachesMistral pins the narrow opt-in used by a
// 429 confirmation: the awaiting legacy freeze read stays unsupported, while a
// read that must explain a real rejection reaches the vendor reader.
func TestExhaustionConfirmationReadReachesMistral(t *testing.T) {
	f := &mistralFixture{replies: map[string]mistralResponse{
		mistralWhoamiPath:       {status: 200, body: `{"plan_type":"CHAT"}`},
		mistralBudgetPath:       {status: 200, body: `{"vibe_budget":{"usage_percentage":99.5,"initial_budget":100,"currency":"USD","reset_at":"2026-12-01T00:00:00Z","payg_enabled":false}}`},
		mistralSubscriptionPath: {status: 200, body: `{"plan_name":"FREE"}`},
	}}
	s := serviceWith(f.roundTrip)
	p := mistralProvider(t)
	legacy := s.Get(WithAwaitResult(context.Background()), p, "r1", true)
	if legacy.Status != "unsupported" || legacy.Vendor != "" || f.calls.Load() != 0 {
		t.Fatalf("legacy freeze read = %+v calls=%d", legacy, f.calls.Load())
	}
	report := s.Get(WithExhaustionConfirmation(WithAwaitResult(context.Background())), p, "r1", true)
	if report.Status != "ready" || report.Vendor != "mistral" || len(report.Windows) != 1 || report.Windows[0].ID != "monthly-vibe" {
		t.Fatalf("confirmation read = %+v calls=%d", report, f.calls.Load())
	}
	if f.calls.Load() != 3 {
		t.Fatalf("confirmation calls=%d, want 3", f.calls.Load())
	}
}

// TestExhaustionConfirmationDirectRequestReachesReader covers the direct
// cache-identity entry point that the OpenDesign coordinator uses.
func TestExhaustionConfirmationDirectRequestReachesReader(t *testing.T) {
	s := serviceWith(func(*http.Request) (*http.Response, error) {
		t.Fatal("direct confirmation read unexpectedly used the shared client")
		return nil, nil
	})
	var calls atomic.Int32
	request := ReadRequest{
		Provider: "account-one", ConfigRevision: "r1", BaseURL: mistralBase, Vendor: "mistral",
		Read: func(context.Context) Report {
			calls.Add(1)
			return Report{Status: "ready", Windows: []Window{{ID: "monthly-vibe"}}}
		},
	}
	legacy := s.GetPrepared(WithAwaitResult(context.Background()), request, true)
	if legacy.Status != "unsupported" || calls.Load() != 0 {
		t.Fatalf("legacy direct freeze read = %+v calls=%d", legacy, calls.Load())
	}
	report := s.GetPrepared(WithExhaustionConfirmation(WithAwaitResult(context.Background())), request, true)
	if report.Status != "ready" || len(report.Windows) != 1 || calls.Load() != 1 {
		t.Fatalf("direct confirmation read = %+v calls=%d", report, calls.Load())
	}
}

// TestExhaustionConfirmationRefreshesPreFenceCache proves a completed cached
// observation stamped at or before the triggering denial cannot answer a 429
// confirmation. Ordinary dashboard reads keep the cache; the confirmation
// starts one real vendor read and receives its post-fence start.
func TestExhaustionConfirmationRefreshesPreFenceCache(t *testing.T) {
	var calls atomic.Int32
	s := serviceWith(func(*http.Request) (*http.Response, error) {
		calls.Add(1)
		return reply(200, goUsage), nil
	})
	p := provider(t, "https://opencode.ai/zen/go/v1")
	if first := s.Get(context.Background(), p, "r1", false); first.Status != "ready" || calls.Load() != 1 {
		t.Fatalf("initial read = %+v calls=%d", first, calls.Load())
	}
	fence := CaptureReadFence()
	if cached := s.Get(context.Background(), p, "r1", false); cached.Status != "ready" || calls.Load() != 1 {
		t.Fatalf("ordinary cache = %+v calls=%d", cached, calls.Load())
	}
	confirmation := s.Get(WithExhaustionConfirmation(WithExhaustionConfirmationFence(context.Background(), fence)), p, "r1", true)
	if confirmation.Status != "ready" || calls.Load() != 2 {
		t.Fatalf("confirmation = %+v calls=%d, want one fresh vendor read", confirmation, calls.Load())
	}
	if confirmation.ReadStart == 0 || confirmation.ReadStart <= fence {
		t.Fatalf("confirmation read start=%d, want after fence %d", confirmation.ReadStart, fence)
	}
	if ordinary := s.Get(context.Background(), p, "r1", true); ordinary.Status != "ready" || calls.Load() != 2 {
		t.Fatalf("post-confirmation cache = %+v calls=%d", ordinary, calls.Load())
	}
}

// TestExhaustionConfirmationRejectsMismatchedCredential proves a confirmation
// read whose actual resolved credential no longer matches the denied account
// fails closed before cache admission or a vendor request.
func TestExhaustionConfirmationRejectsMismatchedCredential(t *testing.T) {
	var calls atomic.Int32
	s := serviceWith(func(*http.Request) (*http.Response, error) {
		calls.Add(1)
		return reply(200, goUsage), nil
	})
	p := provider(t, "https://opencode.ai/zen/go/v1")
	if first := s.Get(context.Background(), p, "r1", false); first.Status != "ready" || calls.Load() != 1 {
		t.Fatalf("initial read = %+v calls=%d", first, calls.Load())
	}
	wrong := credentials.CredentialDigest("a-different-account-key")
	report := s.Get(WithExpectedCredentialDigest(context.Background(), wrong), p, "r1", true)
	if report.Status != "unavailable" || report.ErrorCode != "identity_mismatch" || len(report.Windows) != 0 {
		t.Fatalf("mismatched confirmation = %+v", report)
	}
	if calls.Load() != 1 {
		t.Fatalf("mismatched confirmation reached the vendor: calls=%d", calls.Load())
	}
	right := credentials.CredentialDigest("synthetic-key")
	if report := s.Get(WithExpectedCredentialDigest(context.Background(), right), p, "r1", true); report.Status != "ready" {
		t.Fatalf("matching confirmation = %+v", report)
	}
}

// TestExhaustionConfirmationJoinsPostFenceRead proves an in-flight read that
// already started after the triggering denial is still shared rather than
// duplicated; only a pre-fence completed observation is refreshed.
func TestExhaustionConfirmationJoinsPostFenceRead(t *testing.T) {
	p := provider(t, "https://opencode.ai/zen/go/v1")
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		entered := make(chan struct{})
		release := make(chan struct{})
		s := serviceWith(func(*http.Request) (*http.Response, error) {
			if calls.Add(1) == 1 {
				close(entered)
				<-release
			}
			return reply(200, goUsage), nil
		})
		fence := CaptureReadFence()
		first := make(chan Report, 1)
		go func() { first <- s.Get(context.Background(), p, "r1", false) }()
		<-entered
		confirmation := make(chan Report, 1)
		go func() {
			confirmation <- s.Get(WithExhaustionConfirmation(WithExhaustionConfirmationFence(context.Background(), fence)), p, "r1", true)
		}()
		synctest.Wait()
		close(release)
		got := <-confirmation
		if calls.Load() != 1 {
			t.Fatalf("confirmation duplicated a post-fence read: calls=%d", calls.Load())
		}
		if got.Status != "ready" || got.ReadStart <= fence {
			t.Fatalf("joined confirmation = %+v, want the shared post-fence report", got)
		}
		if original := <-first; original.Status != "ready" {
			t.Fatalf("first caller lost its report: %+v", original)
		}
	})
}

// TestExhaustionConfirmationSucceedsAfterDeniedPreFenceRead proves a
// confirmation that arrives while an already-started pre-denial read is on the
// wire must obtain a fresh vendor read, while concurrent denials coalesce into
// that single successor. The stale physical result is still delivered to its
// original caller and never becomes the confirmation.
func TestExhaustionConfirmationSucceedsAfterDeniedPreFenceRead(t *testing.T) {
	p := provider(t, "https://opencode.ai/zen/go/v1")
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		entered := make(chan struct{}, 8)
		release := make(chan struct{}, 8)
		s := serviceWith(func(*http.Request) (*http.Response, error) {
			calls.Add(1)
			entered <- struct{}{}
			<-release
			return reply(200, goUsage), nil
		})
		first := make(chan Report, 1)
		go func() { first <- s.Get(context.Background(), p, "r1", true) }()
		<-entered // The first read is genuinely on the wire before the denial.
		fence := CaptureReadFence()
		fresh := make(chan Report, 20)
		var wg sync.WaitGroup
		for range 20 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				ctx := WithExhaustionConfirmation(WithExhaustionConfirmationFence(context.Background(), fence))
				fresh <- s.Get(WithAwaitResult(ctx), p, "r1", true)
			}()
		}
		synctest.Wait()
		release <- struct{}{} // The stale pre-denial read completes.
		synctest.Wait()
		if got := calls.Load(); got == 2 {
			release <- struct{}{} // Its single fresh successor completes.
			synctest.Wait()
		}
		wg.Wait()
		if got := calls.Load(); got != 2 {
			t.Fatalf("confirmation burst started %d vendor reads, want one fresh successor (total 2)", got)
		}
		for range 20 {
			report := <-fresh
			if report.Status != "ready" || report.ReadStart <= fence {
				t.Fatalf("confirmation received a stale result: %+v fence=%d", report, fence)
			}
		}
		if original := <-first; original.Status != "ready" || original.ReadStart > fence {
			t.Fatalf("original caller lost its pre-denial result: %+v", original)
		}
	})
}

// TestExhaustionConfirmationReusesNotYetStartedRead proves a read that is
// queued but has not reached the vendor yet is still shared with a 429
// confirmation: its real start will be after the denial, so it is already the
// single post-denial read rather than a stale one.
func TestExhaustionConfirmationReusesNotYetStartedRead(t *testing.T) {
	p := provider(t, "https://opencode.ai/zen/go/v1")
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		s := serviceWith(func(*http.Request) (*http.Response, error) {
			calls.Add(1)
			return reply(200, goUsage), nil
		})
		// Hold every bounded send slot so the first read is durably queued
		// before it stamps a vendor start.
		for range cap(s.slots) {
			s.slots <- struct{}{}
		}
		first := make(chan Report, 1)
		go func() { first <- s.Get(WithAwaitResult(context.Background()), p, "r1", true) }()
		synctest.Wait()
		fence := CaptureReadFence()
		confirmation := make(chan Report, 1)
		go func() {
			ctx := WithExhaustionConfirmation(WithExhaustionConfirmationFence(context.Background(), fence))
			confirmation <- s.Get(WithAwaitResult(ctx), p, "r1", true)
		}()
		synctest.Wait()
		if got := calls.Load(); got != 0 {
			t.Fatalf("queued read reached the vendor before its slot: calls=%d", got)
		}
		for range cap(s.slots) {
			<-s.slots
		}
		got := <-confirmation
		original := <-first
		if calls.Load() != 1 {
			t.Fatalf("confirmation duplicated a not-yet-started read: calls=%d", calls.Load())
		}
		if got.Status != "ready" || got.ReadStart <= fence {
			t.Fatalf("reused queued read = %+v, want a start after fence %d", got, fence)
		}
		if original.Status != "ready" {
			t.Fatalf("original queued caller lost its report: %+v", original)
		}
	})
}

// TestQuotaSupported pins the built-in vendor detection used before a 429 may
// start a read. OpenDesign's canonical base is composed by the Core coordinator
// because it also needs the separate login binding.
func TestQuotaSupported(t *testing.T) {
	for _, base := range []string{
		"https://opencode.ai/zen/go/v1",
		"https://api.commandcode.ai/provider/v1",
		"https://api.cline.bot/api/v1",
		"https://zro.moonmath.ai/v1",
		"https://developer.amd.com.cn/radeon/api/v1",
		"https://api.mistral.ai/v1",
	} {
		if !Supported(base) {
			t.Fatalf("Supported(%q) = false", base)
		}
	}
	for _, base := range []string{
		"https://amr-link.open-design.ai/v1",
		"https://api.mistral.ai/v1/extra",
		"https://unknown.example.invalid/v1",
	} {
		if Supported(base) {
			t.Fatalf("Supported(%q) = true", base)
		}
	}
}
