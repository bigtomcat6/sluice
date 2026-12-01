package quota

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"sluice/internal/configured"
	"sluice/internal/credentials"
)

const amdBindingBase = "https://developer.amd.com.cn/radeon/api/v1"

const amdBindingUsage = `{"daily_cost_used_usd":1,"daily_cost_limit_usd":5,"daily_cost_remaining_usd":4}`

const (
	amdBindingKeyOne = "synthetic-managed-one"
	amdBindingKeyTwo = "synthetic-managed-two"
)

type amdBindingAuthEntry struct {
	Type string `json:"type"`
	Key  string `json:"key"`
}

func amdBindingManagedSpec(path, providerID, digest string) configured.ProviderSpec {
	return configured.ProviderSpec{
		ID:               "account-one",
		BaseURL:          amdBindingBase,
		Credential:       credentials.Ref{Kind: credentials.KindManagedLocal, Path: path, ProviderID: providerID},
		CredentialDigest: digest,
	}
}

func amdBindingManagedDocument(providerID, key string) []byte {
	return []byte(fmt.Sprintf(`{"version":1,"models":[],"providers":[{"id":%q,"preset":"opencode-go","auth":{"type":"api","key":%q},"models":[]}],"links":[],"retired":{"providers":[]}}`, providerID, key))
}

func writeAMDBindingManaged(t *testing.T, path, providerID, key string) {
	t.Helper()
	if err := os.WriteFile(path, amdBindingManagedDocument(providerID, key), 0o600); err != nil {
		t.Fatal(err)
	}
}

func writeAMDBindingOpenCode(t *testing.T, path string, entries map[string]string) {
	t.Helper()
	doc := make(map[string]amdBindingAuthEntry, len(entries))
	for id, key := range entries {
		doc[id] = amdBindingAuthEntry{Type: "api", Key: key}
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

func assertAMDBindingFailClosed(t *testing.T, report Report) {
	t.Helper()
	assertAMDBindingEmpty(t, report, "auth_required", "credential_unavailable")
}

func assertAMDBindingEmpty(t *testing.T, report Report, status, code string) {
	t.Helper()
	if report.Provider != "account-one" || report.Vendor != "amd-radeon-cloud" ||
		report.Status != status || report.ErrorCode != code ||
		report.Plan != nil || len(report.Windows) != 0 || len(report.Balances) != 0 || report.UpdatedAt != nil {
		t.Fatalf("fail-closed report = %+v", report)
	}
}

func TestAMDRadeonManagedDigestRejectsReplacement(t *testing.T) {
	path := filepath.Join(t.TempDir(), "router.json")
	writeAMDBindingManaged(t, path, "managed-amd", amdBindingKeyTwo)
	var calls atomic.Int32
	s := serviceWith(func(*http.Request) (*http.Response, error) {
		calls.Add(1)
		return reply(200, amdBindingUsage), nil
	})
	report := s.Get(context.Background(), amdBindingManagedSpec(path, "managed-amd", credentials.CredentialDigest(amdBindingKeyOne)), "r1", false)
	assertAMDBindingEmpty(t, report, "unavailable", "identity_mismatch")
	if calls.Load() != 0 {
		t.Fatalf("replacement key reached the wire: %d calls", calls.Load())
	}
}

func TestAMDRadeonManagedDigestMissingFailsClosed(t *testing.T) {
	path := filepath.Join(t.TempDir(), "router.json")
	writeAMDBindingManaged(t, path, "managed-amd", amdBindingKeyOne)
	var calls atomic.Int32
	s := serviceWith(func(*http.Request) (*http.Response, error) {
		calls.Add(1)
		return reply(200, amdBindingUsage), nil
	})
	report := s.Get(context.Background(), amdBindingManagedSpec(path, "managed-amd", ""), "r1", false)
	assertAMDBindingFailClosed(t, report)
	if calls.Load() != 0 {
		t.Fatalf("unbound managed key reached the wire: %d calls", calls.Load())
	}
}

func TestAMDRadeonManagedDigestMatchSendsBoundKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "router.json")
	writeAMDBindingManaged(t, path, "managed-amd", amdBindingKeyOne)
	var calls atomic.Int32
	s := serviceWith(func(r *http.Request) (*http.Response, error) {
		calls.Add(1)
		if got := r.Header.Get("Authorization"); got != "Bearer "+amdBindingKeyOne {
			t.Errorf("authorization = %q", got)
		}
		return reply(200, amdBindingUsage), nil
	})
	report := s.Get(context.Background(), amdBindingManagedSpec(path, "managed-amd", credentials.CredentialDigest(amdBindingKeyOne)), "r1", false)
	if report.Status != "ready" || len(report.Windows) != 1 || calls.Load() != 1 {
		t.Fatalf("report = %+v calls=%d", report, calls.Load())
	}
}

func TestAMDRadeonManagedDigestMismatchDropsCachedData(t *testing.T) {
	path := filepath.Join(t.TempDir(), "router.json")
	writeAMDBindingManaged(t, path, "managed-amd", amdBindingKeyOne)
	var calls atomic.Int32
	s := serviceWith(func(r *http.Request) (*http.Response, error) {
		calls.Add(1)
		if got := r.Header.Get("Authorization"); got != "Bearer "+amdBindingKeyOne {
			t.Errorf("authorization = %q", got)
		}
		return reply(200, amdBindingUsage), nil
	})
	now := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return now }
	p := amdBindingManagedSpec(path, "managed-amd", credentials.CredentialDigest(amdBindingKeyOne))

	if first := s.Get(context.Background(), p, "r1", false); first.Status != "ready" || calls.Load() != 1 {
		t.Fatalf("initial = %+v calls=%d", first, calls.Load())
	}
	writeAMDBindingManaged(t, path, "managed-amd", amdBindingKeyTwo)
	assertAMDBindingEmpty(t, s.Get(context.Background(), p, "r1", false), "unavailable", "identity_mismatch")
	if calls.Load() != 1 {
		t.Fatalf("replacement key reached the wire: %d calls", calls.Load())
	}

	writeAMDBindingManaged(t, path, "managed-amd", amdBindingKeyOne)
	now = now.Add(time.Second)
	recovered := s.Get(context.Background(), p, "r1", false)
	if recovered.Status != "ready" || len(recovered.Windows) != 1 || calls.Load() != 2 {
		t.Fatalf("cached data survived invalidation: %+v calls=%d", recovered, calls.Load())
	}
}

// TestAMDRadeonCrossRevisionSharingNeedsSameCredential proves a config-only
// revision change does not prevent a queued AMD read from sharing the snapshot
// for the same credential, while a changed key does.
func TestAMDRadeonCrossRevisionSharingNeedsSameCredential(t *testing.T) {
	const env = "TEST_AMD_CROSS_REVISION"
	t.Setenv(env, amdBindingKeyOne)
	synctest.Test(t, func(t *testing.T) {
		entered, release := make(chan struct{}), make(chan struct{})
		finish := sync.OnceFunc(func() { close(release) })
		defer finish()
		var calls atomic.Int32
		s := serviceWith(func(r *http.Request) (*http.Response, error) {
			if got := r.Header.Get("Authorization"); got != "Bearer "+amdBindingKeyOne && got != "Bearer "+amdBindingKeyTwo {
				t.Errorf("unexpected authorization")
			}
			if calls.Add(1) == 1 {
				close(entered)
				<-release
			}
			return reply(200, amdBindingUsage), nil
		})
		p := configured.ProviderSpec{
			ID: "account-one", BaseURL: amdBindingBase, Credential: credentials.Ref{Kind: credentials.KindEnv, Env: env},
		}
		ctx := context.Background()
		first := make(chan Report, 1)
		go func() { first <- s.Get(ctx, p, "r1", false) }()
		<-entered

		// A cap-only edit publishes r2 without changing the credential. The
		// queued r2 caller waits for the vendor turn and then reuses the r1
		// snapshot rather than sending another query.
		capEdit := p
		capEdit.AmdDailyPtsLimit = 3
		joined := make(chan Report, 1)
		go func() { joined <- s.Get(ctx, capEdit, "r2", false) }()
		finish()
		if report := <-first; report.Status != "ready" || report.ConfigRevision != "r1" {
			t.Fatalf("r1 = %+v", report)
		}
		report := <-joined
		if report.Status != "ready" || report.ConfigRevision != "r2" || len(report.Windows) != 1 ||
			report.Windows[0].LimitSource != "local" || calls.Load() != 1 {
			t.Fatalf("cross-revision share = %+v calls=%d", report, calls.Load())
		}

		// A changed key is a different account: it starts its own query with the
		// new key instead of reusing or re-stamping the earlier snapshot.
		if err := os.Setenv(env, amdBindingKeyTwo); err != nil {
			t.Fatal(err)
		}
		replaced := s.Get(ctx, p, "r3", false)
		if replaced.Status != "ready" || replaced.ConfigRevision != "r3" || len(replaced.Windows) != 1 || calls.Load() != 2 {
			t.Fatalf("replacement key = %+v calls=%d", replaced, calls.Load())
		}
	})
}

// TestAMDRadeonQueuedReadForDeletedAccountNeverSends proves a queued read whose
// account disappeared, whose key was unbound, or whose managed digest was
// dropped publishes the existing error and no data without a vendor request.
func TestAMDRadeonQueuedReadForDeletedAccountNeverSends(t *testing.T) {
	for _, tc := range []struct {
		name string
		// mutate runs while the second read waits for the vendor turn.
		mutate    func(t *testing.T, path string)
		status    string
		errorCode string
	}{
		{
			name: "credential removed",
			mutate: func(t *testing.T, path string) {
				writeAMDBindingOpenCode(t, path, map[string]string{"other": amdBindingKeyTwo})
			},
			status:    "auth_required",
			errorCode: "credential_unavailable",
		},
		{
			name: "credential replaced",
			mutate: func(t *testing.T, path string) {
				writeAMDBindingOpenCode(t, path, map[string]string{"opencode-amd": amdBindingKeyTwo})
			},
			status:    "unavailable",
			errorCode: "identity_mismatch",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "auth.json")
				writeAMDBindingOpenCode(t, path, map[string]string{"opencode-amd": amdBindingKeyOne})
				entered, release := make(chan struct{}), make(chan struct{})
				finish := sync.OnceFunc(func() { close(release) })
				defer finish()
				enterOnce := sync.OnceFunc(func() { close(entered) })
				var calls atomic.Int32
				var mu sync.Mutex
				var sent []string
				s := serviceWith(func(r *http.Request) (*http.Response, error) {
					mu.Lock()
					sent = append(sent, r.Header.Get("Authorization"))
					mu.Unlock()
					calls.Add(1)
					enterOnce()
					<-release
					return reply(200, amdBindingUsage), nil
				})
				p := configured.ProviderSpec{
					ID:         "account-one",
					BaseURL:    amdBindingBase,
					Credential: credentials.Ref{Kind: credentials.KindOpenCode, Path: path, ProviderID: "opencode-amd"},
				}
				ctx := context.Background()
				first := make(chan Report, 1)
				go func() { first <- s.Get(ctx, p, "r1", false) }()
				<-entered
				// The queued read is admitted under the captured key before the
				// source changes, so only its pre-send recheck can stop it.
				second := make(chan Report, 1)
				go func() { second <- s.Get(ctx, p, "r2", false) }()
				synctest.Wait()
				tc.mutate(t, path)
				finish()

				// The r1 send was already in flight; the mutation lands during it, so
				// its own post-response check fails closed too. The queued r2 read must
				// not send at all.
				assertAMDBindingEmpty(t, <-first, tc.status, tc.errorCode)
				assertAMDBindingEmpty(t, <-second, tc.status, tc.errorCode)
				if calls.Load() != 1 {
					t.Fatalf("queued account reached the wire: %d calls", calls.Load())
				}
				mu.Lock()
				seen := append([]string(nil), sent...)
				mu.Unlock()
				if len(seen) != 1 || seen[0] != "Bearer "+amdBindingKeyOne {
					t.Fatalf("authorizations = %q, want only the captured key", seen)
				}
			})
		})
	}
}

func TestAMDRadeonManagedRotationDuringReadIsNotPublished(t *testing.T) {
	path := filepath.Join(t.TempDir(), "router.json")
	writeAMDBindingManaged(t, path, "managed-amd", amdBindingKeyOne)
	entered := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	s := serviceWith(func(r *http.Request) (*http.Response, error) {
		if got := r.Header.Get("Authorization"); got != "Bearer "+amdBindingKeyOne {
			t.Errorf("authorization = %q", got)
		}
		if calls.Add(1) == 1 {
			close(entered)
			<-release
		}
		return reply(200, amdBindingUsage), nil
	})
	now := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return now }
	p := amdBindingManagedSpec(path, "managed-amd", credentials.CredentialDigest(amdBindingKeyOne))

	done := make(chan Report, 1)
	go func() { done <- s.Get(context.Background(), p, "r1", false) }()
	<-entered
	writeAMDBindingManaged(t, path, "managed-amd", amdBindingKeyTwo)
	close(release)
	assertAMDBindingEmpty(t, <-done, "unavailable", "identity_mismatch")
	if calls.Load() != 1 {
		t.Fatalf("rotation sent another request: %d calls", calls.Load())
	}

	// Restoring the original key must not revive the response fetched before the
	// rotation: the shared read cached only the fail-closed result under the
	// original identity.
	writeAMDBindingManaged(t, path, "managed-amd", amdBindingKeyOne)
	now = now.Add(time.Second)
	assertAMDBindingEmpty(t, s.Get(context.Background(), p, "r1", false), "unavailable", "identity_mismatch")
	if calls.Load() != 1 {
		t.Fatalf("unverified response was cached as current: %d calls", calls.Load())
	}

	// Once the fail-closed entry expires, a verified read is allowed again.
	now = now.Add(61 * time.Second)
	recovered := s.Get(context.Background(), p, "r1", false)
	if recovered.Status != "ready" || len(recovered.Windows) != 1 || calls.Load() != 2 {
		t.Fatalf("recovery = %+v calls=%d", recovered, calls.Load())
	}
}

func TestAMDRadeonOpenCodeRotationDuringReadIsNotPublished(t *testing.T) {
	for _, tc := range []struct {
		name, status, code string
		mutate             func(t *testing.T, path string)
	}{
		{name: "rotation", status: "unavailable", code: "identity_mismatch", mutate: func(t *testing.T, path string) {
			writeAMDBindingOpenCode(t, path, map[string]string{"opencode-amd": amdBindingKeyTwo})
		}},
		{name: "removal", status: "auth_required", code: "credential_unavailable", mutate: func(t *testing.T, path string) {
			writeAMDBindingOpenCode(t, path, map[string]string{"other": amdBindingKeyTwo})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "auth.json")
			writeAMDBindingOpenCode(t, path, map[string]string{"opencode-amd": amdBindingKeyOne})
			p := configured.ProviderSpec{
				ID:         "account-one",
				BaseURL:    amdBindingBase,
				Credential: credentials.Ref{Kind: credentials.KindOpenCode, Path: path, ProviderID: "opencode-amd"},
			}
			entered := make(chan struct{})
			release := make(chan struct{})
			var oldCalls, newCalls atomic.Int32
			s := serviceWith(func(r *http.Request) (*http.Response, error) {
				if r.Header.Get("Authorization") == "Bearer "+amdBindingKeyTwo {
					newCalls.Add(1)
					return reply(200, `{"daily_cost_used_usd":2,"daily_cost_limit_usd":5,"daily_cost_remaining_usd":3}`), nil
				}
				if r.Header.Get("Authorization") != "Bearer "+amdBindingKeyOne {
					t.Error("unexpected authorization")
				}
				if oldCalls.Add(1) == 1 {
					close(entered)
					<-release
				}
				return reply(200, amdBindingUsage), nil
			})
			now := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
			s.now = func() time.Time { return now }

			done := make(chan Report, 1)
			go func() { done <- s.Get(context.Background(), p, "r1", false) }()
			<-entered
			tc.mutate(t, path)
			close(release)
			assertAMDBindingEmpty(t, <-done, tc.status, tc.code)
			if oldCalls.Load() != 1 || newCalls.Load() != 0 {
				t.Fatalf("unexpected calls before polling: old=%d new=%d", oldCalls.Load(), newCalls.Load())
			}
			if tc.name == "rotation" {
				// The next normal poll uses the new external key at the same config revision.
				fresh := s.Get(context.Background(), p, "r1", false)
				if fresh.Status != "ready" || len(fresh.Windows) != 1 || fresh.Windows[0].Used == nil || *fresh.Windows[0].Used != 2 || newCalls.Load() != 1 {
					t.Fatalf("fresh = %+v new calls=%d", fresh, newCalls.Load())
				}
			}

			writeAMDBindingOpenCode(t, path, map[string]string{"opencode-amd": amdBindingKeyOne})
			now = now.Add(time.Second)
			assertAMDBindingEmpty(t, s.Get(context.Background(), p, "r1", false), tc.status, tc.code)
			if oldCalls.Load() != 1 {
				t.Fatalf("unverified response was cached as current: %d calls", oldCalls.Load())
			}

			now = now.Add(61 * time.Second)
			recovered := s.Get(context.Background(), p, "r1", false)
			if recovered.Status != "ready" || len(recovered.Windows) != 1 || oldCalls.Load() != 2 {
				t.Fatalf("recovery = %+v calls=%d", recovered, oldCalls.Load())
			}
		})
	}
}

func TestAMDRadeonSlotTimeoutDoesNotPublishPriorAccountData(t *testing.T) {
	const env = "TEST_AMD_SLOT_CREDENTIAL"
	t.Setenv(env, amdBindingKeyOne)
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		s := serviceWith(func(*http.Request) (*http.Response, error) {
			if calls.Add(1) == 1 {
				return reply(200, amdBindingUsage), nil
			}
			return reply(500, `{}`), nil
		})
		p := configured.ProviderSpec{
			ID: "account-one", BaseURL: amdBindingBase, Credential: credentials.Ref{Kind: credentials.KindEnv, Env: env},
		}
		ctx := context.Background()
		if initial := s.Get(ctx, p, "r1", false); initial.Status != "ready" || len(initial.Windows) != 1 {
			t.Fatalf("initial = %+v", initial)
		}
		for range cap(s.slots) {
			s.slots <- struct{}{}
		}
		time.Sleep(6 * time.Second) // Simulated time: bypass the manual-refresh debounce.
		done := make(chan Report, 1)
		go func() { done <- s.Get(ctx, p, "r1", true) }()
		synctest.Wait() // The refresh captured key one and is blocked on capacity.
		if err := os.Setenv(env, amdBindingKeyTwo); err != nil {
			t.Fatal(err)
		}
		// A credential that changed while the caller waited is an authoritative
		// answer: the caller gets the existing identity error, not "queued", and
		// no data.
		assertAMDBindingEmpty(t, <-done, "unavailable", "identity_mismatch")
		if calls.Load() != 1 {
			t.Fatalf("queued refresh reached the wire: %d calls", calls.Load())
		}
		// Release capacity with the replacement key still installed: the queued
		// read rechecks the source before sending, publishes the fail-closed
		// answer and never reaches the wire with the new key.
		for range cap(s.slots) {
			<-s.slots
		}
		settleAll(t, s)
		if calls.Load() != 1 {
			t.Fatalf("unverified refresh reached the wire: %d calls", calls.Load())
		}
		// Even if the old key returns, a later failed refresh may not revive its
		// old rows: the queued read's failure cleared them.
		if err := os.Setenv(env, amdBindingKeyOne); err != nil {
			t.Fatal(err)
		}
		time.Sleep(61 * time.Second)
		assertAMDBindingEmpty(t, s.Get(ctx, p, "r1", true), "unavailable", "upstream_error")
		if calls.Load() != 2 {
			t.Fatalf("old-key refresh calls = %d, want 2", calls.Load())
		}
	})
}

func TestAMDRadeonInvalidatedRefreshCannotServeJoinedRevisions(t *testing.T) {
	const env = "TEST_AMD_INVALIDATED_CREDENTIAL"
	t.Setenv(env, amdBindingKeyOne)
	synctest.Test(t, func(t *testing.T) {
		entered, release := make(chan struct{}), make(chan struct{})
		finish := sync.OnceFunc(func() { close(release) })
		defer finish()
		var calls atomic.Int32
		s := serviceWith(func(*http.Request) (*http.Response, error) {
			switch calls.Add(1) {
			case 1:
				return reply(200, amdBindingUsage), nil
			case 2:
				close(entered)
				<-release
				return reply(503, `{}`), nil
			default:
				return reply(200, amdRadeonLocalLimitUsage("2", "3")), nil
			}
		})
		p := configured.ProviderSpec{
			ID: "account-one", BaseURL: amdBindingBase, Credential: credentials.Ref{Kind: credentials.KindEnv, Env: env},
		}
		ctx := context.Background()
		if initial := s.Get(ctx, p, "r1", false); initial.Status != "ready" || len(initial.Windows) != 1 {
			t.Fatalf("initial = %+v", initial)
		}
		time.Sleep(6 * time.Second) // Simulated time: bypass the manual-refresh debounce.
		original := make(chan Report, 1)
		go func() { original <- s.Get(ctx, p, "r1", true) }()
		<-entered
		capEdit := p
		capEdit.AmdDailyPtsLimit = 3
		joined := make(chan Report, 1)
		go func() { joined <- s.Get(ctx, capEdit, "r2", false) }()
		synctest.Wait() // The r2 caller has joined the still-blocked r1 refresh.
		if calls.Load() != 2 {
			t.Fatal("cap-only read did not join the refresh")
		}

		if err := os.Setenv(env, ""); err != nil {
			t.Fatal(err)
		}
		assertAMDBindingFailClosed(t, s.Get(ctx, capEdit, "r2", false))
		if err := os.Setenv(env, amdBindingKeyOne); err != nil {
			t.Fatal(err)
		}
		// Install a replacement under the same cache identity before the old
		// refresh completes. Its waiters must not resurrect the old snapshot.
		// This caller spends the whole five-second budget queued behind the
		// blocked old read, so all three callers reach their own bound at the
		// same virtual instant.
		before := s.Get(ctx, capEdit, "r2", false)
		// Collect the attached waiters before the old read completes: their
		// five-second bound expires while it is still blocked, so their closing
		// identity check runs inside that budget and they report the verified
		// busy/queued answer. If completion and the deadline were ready together,
		// the wait could instead take the completion and fail closed as an
		// unverified timeout.
		for _, waiter := range []struct {
			revision string
			result   <-chan Report
		}{{"r2", joined}, {"r1", original}} {
			report := <-waiter.result
			// A waiter still attached to the detached read reports busy; one that
			// hit the five-second caller bound reports queued. Both are empty and
			// never the old account's rows.
			if (report.ErrorCode != "busy" && report.ErrorCode != "queued") || report.Status != "unavailable" {
				t.Fatalf("detached report = %+v", report)
			}
			assertAMDBindingEmpty(t, report, report.Status, report.ErrorCode)
			if report.ConfigRevision != waiter.revision {
				t.Fatalf("detached report revision = %q, want %q", report.ConfigRevision, waiter.revision)
			}
		}
		finish()
		// The replacement's own caller is bounded the same way: it either waited
		// for the detached read's terminal busy answer or returned queued, and
		// neither path publishes the old snapshot.
		if (before.ErrorCode != "busy" && before.ErrorCode != "queued") || before.Status != "unavailable" {
			t.Fatalf("bounded replacement report = %+v", before)
		}
		assertAMDBindingEmpty(t, before, before.Status, before.ErrorCode)
		// Once every background read has finished, the replacement is the only
		// published snapshot and the old failure never surfaced as data.
		settleAll(t, s)
		after := s.Get(ctx, capEdit, "r2", false)
		if after.ConfigRevision != "r2" || after.Status != "ready" || len(after.Windows) != 1 ||
			after.Windows[0].Used == nil || *after.Windows[0].Used != 2 || after.Windows[0].LimitSource != "local" {
			t.Fatalf("replacement = %+v", after)
		}
		if calls.Load() != 3 {
			t.Fatalf("outbound calls = %d, want 3", calls.Load())
		}
	})
}

func TestAMDRadeonQueuedRotationThenRestoreNeverRevivesRows(t *testing.T) {
	const env = "TEST_AMD_QUEUED_ROTATION_RESTORE"
	t.Setenv(env, amdBindingKeyOne)
	synctest.Test(t, func(t *testing.T) {
		s := New()
		s.gapMin, s.gapMax = 0, 0
		var calls atomic.Int32
		s.client = &http.Client{Timeout: queryTimeout, Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.Header.Get("Authorization") != "Bearer "+amdBindingKeyOne {
				t.Error("unexpected authorization")
			}
			if calls.Add(1) == 1 {
				return reply(200, amdBindingUsage), nil
			}
			return reply(500, `{}`), nil
		})}
		p := configured.ProviderSpec{
			ID: "account-one", BaseURL: amdBindingBase, Credential: credentials.Ref{Kind: credentials.KindEnv, Env: env},
		}
		ctx := context.Background()
		if initial := s.Get(ctx, p, "r1", false); initial.Status != "ready" || len(initial.Windows) != 1 {
			t.Fatalf("initial = %+v", initial)
		}

		// The refresh is admitted but cannot reach the vendor, the credential
		// rotates, and the original is restored before capacity returns. The
		// observed mismatch must clear the rows fetched before the rotation, so a
		// later transient failure cannot revive them as stale data.
		for range cap(s.slots) {
			s.slots <- struct{}{}
		}
		time.Sleep(6 * time.Second) // Simulated: past the manual-refresh cooldown.
		done := make(chan Report, 1)
		go func() { done <- s.Get(ctx, p, "r1", true) }()
		synctest.Wait()
		if err := os.Setenv(env, amdBindingKeyTwo); err != nil {
			t.Fatal(err)
		}
		assertAMDBindingEmpty(t, <-done, "unavailable", "identity_mismatch")
		if calls.Load() != 1 {
			t.Fatalf("queued rotation reached the wire: %d calls", calls.Load())
		}
		if err := os.Setenv(env, amdBindingKeyOne); err != nil {
			t.Fatal(err)
		}
		for range cap(s.slots) {
			<-s.slots
		}
		settleAll(t, s)
		if calls.Load() != 1 {
			t.Fatalf("unverified refresh reached the wire: %d calls", calls.Load())
		}
		// The restored key may query again, but its failure must not resurrect
		// the rows fetched before the rotation.
		time.Sleep(61 * time.Second)
		failed := s.Get(ctx, p, "r1", true)
		if failed.Status != "unavailable" || failed.ErrorCode != "upstream_error" ||
			len(failed.Windows) != 0 || len(failed.Balances) != 0 || failed.UpdatedAt != nil {
			t.Fatalf("restored key revived stale rows: %+v", failed)
		}
		if calls.Load() != 2 {
			t.Fatalf("restored key calls = %d, want 2", calls.Load())
		}
	})
}

// TestAMDRadeonOldScopeFailureKeepsNewerCredentialEntry proves one scope's
// fail-closed answer never invalidates a different account entry for the same
// provider, so a concurrently published newer credential keeps its observation.
func TestAMDRadeonOldScopeFailureKeepsNewerCredentialEntry(t *testing.T) {
	const oldEnv, newEnv = "TEST_AMD_OLD_QUEUED", "TEST_AMD_NEW_CURRENT"
	t.Setenv(oldEnv, amdBindingKeyOne)
	t.Setenv(newEnv, amdBindingKeyTwo)
	synctest.Test(t, func(t *testing.T) {
		s := New()
		s.gapMin, s.gapMax = 0, 0
		var oldSends atomic.Int32
		var calls atomic.Int32
		s.client = &http.Client{Timeout: queryTimeout, Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			switch r.Header.Get("Authorization") {
			case "Bearer " + amdBindingKeyOne:
				oldSends.Add(1)
			case "Bearer " + amdBindingKeyTwo:
			default:
				t.Error("unexpected authorization")
			}
			calls.Add(1)
			return reply(200, amdBindingUsage), nil
		})}
		old := configured.ProviderSpec{ID: "account-one", BaseURL: amdBindingBase, Credential: credentials.Ref{Kind: credentials.KindEnv, Env: oldEnv}}
		fresh := old
		fresh.Credential.Env = newEnv
		ctx := context.Background()
		if initial := s.Get(ctx, old, "r1", false); initial.Status != "ready" || len(initial.Windows) != 1 {
			t.Fatalf("initial = %+v", initial)
		}

		// While the old scope cannot reach the vendor, the provider's saved source
		// moves to another account. That new scope reads and caches on its own.
		for range cap(s.slots) {
			s.slots <- struct{}{}
		}
		time.Sleep(6 * time.Second) // Simulated: past the manual-refresh cooldown.
		oldDone := make(chan Report, 1)
		go func() { oldDone <- s.Get(ctx, old, "r1", true) }()
		synctest.Wait()
		freshDone := make(chan Report, 1)
		go func() { freshDone <- s.Get(ctx, fresh, "r2", false) }()
		synctest.Wait()
		if err := os.Unsetenv(oldEnv); err != nil {
			t.Fatal(err)
		}
		if report := <-oldDone; report.ErrorCode != "credential_unavailable" || len(report.Windows) != 0 {
			t.Fatalf("old scope = %+v", report)
		}
		// The fresh caller's own budget is the same five seconds, so it collects
		// the queued marker while its shared read is still waiting for capacity.
		if report := <-freshDone; len(report.Windows) != 0 || len(report.Balances) != 0 {
			t.Fatalf("fresh queued answer carried data = %+v", report)
		}
		for range cap(s.slots) {
			<-s.slots
		}
		settleAll(t, s)
		// The old scope's failure must not invalidate the newer account's entry.
		if cached := s.Get(ctx, fresh, "r2", false); cached.Status != "ready" || len(cached.Windows) != 1 || calls.Load() != 2 {
			t.Fatalf("newer credential lost its entry: %+v calls=%d", cached, calls.Load())
		}
		if oldSends.Load() != 1 {
			t.Fatalf("old scope sent %d times, want only its initial read", oldSends.Load())
		}
		// An admission-time failure for the vanished old source invalidates only
		// that reference's own scopes, never the live account's observation.
		if report := s.Get(ctx, old, "r1", true); report.ErrorCode != "credential_unavailable" {
			t.Fatalf("vanished old source = %+v", report)
		}
		if cached := s.Get(ctx, fresh, "r2", false); cached.Status != "ready" || len(cached.Windows) != 1 || calls.Load() != 2 {
			t.Fatalf("admission-time invalidation wiped the live account: %+v calls=%d", cached, calls.Load())
		}
	})
}

func TestAMDRadeonReplacementRefIsolatedFromLocalAuthFailure(t *testing.T) {
	const oldEnv, newEnv = "TEST_AMD_OLD_REFERENCE", "TEST_AMD_NEW_REFERENCE"
	for _, order := range []string{"while_attached", "after_cached_failure"} {
		t.Run(order, func(t *testing.T) {
			t.Setenv(oldEnv, amdBindingKeyOne)
			t.Setenv(newEnv, amdBindingKeyOne)
			synctest.Test(t, func(t *testing.T) {
				entered, release := make(chan struct{}), make(chan struct{})
				finish := sync.OnceFunc(func() { close(release) })
				defer finish()
				var calls atomic.Int32
				s := serviceWith(func(r *http.Request) (*http.Response, error) {
					if r.Header.Get("Authorization") != "Bearer "+amdBindingKeyOne {
						t.Error("unexpected authorization")
					}
					if calls.Add(1) == 1 {
						close(entered)
						<-release
					}
					return reply(200, amdBindingUsage), nil
				})
				p := configured.ProviderSpec{
					ID: "account-one", BaseURL: amdBindingBase, Credential: credentials.Ref{Kind: credentials.KindEnv, Env: oldEnv},
				}
				replacement := p
				replacement.Credential.Env = newEnv
				ctx := context.Background()
				old, next := make(chan Report, 1), make(chan Report, 1)
				go func() { old <- s.Get(ctx, p, "r1", false) }()
				<-entered
				if err := os.Setenv(oldEnv, ""); err != nil {
					t.Fatal(err)
				}

				var oldReport Report
				if order == "after_cached_failure" {
					finish()
					oldReport = <-old
				}
				go func() { next <- s.Get(ctx, replacement, "r2", false) }()
				synctest.Wait()
				// Same vendor, so the replacement takes its turn only after the old
				// reference releases the vendor gate; it must still not inherit the
				// old reference's fail-closed cache entry.
				if order == "while_attached" && len(next) != 0 {
					t.Fatal("replacement bypassed the vendor gate")
				}
				if order == "while_attached" {
					finish()
					oldReport = <-old
				}
				assertAMDBindingFailClosed(t, oldReport)
				if oldReport.ConfigRevision != "r1" {
					t.Fatalf("old report revision = %q, want r1", oldReport.ConfigRevision)
				}
				fresh := <-next
				if fresh.ConfigRevision != "r2" || fresh.Status != "ready" || len(fresh.Windows) != 1 || calls.Load() != 2 {
					t.Fatalf("same-key replacement = %+v calls=%d", fresh, calls.Load())
				}
				replacement.AmdDailyPtsLimit = 3
				cached := s.Get(ctx, replacement, "r3", false)
				if cached.ConfigRevision != "r3" || cached.Status != "ready" || len(cached.Windows) != 1 ||
					cached.Windows[0].LimitSource != "local" || calls.Load() != 2 {
					t.Fatalf("replacement cap-only reuse = %+v calls=%d", cached, calls.Load())
				}
			})
		})
	}
}

// TestAMDRadeonOpenCodeCapturedRefDoesNotFollowReplacement proves a quota read
// keeps the credential reference captured with the provider spec. A saved
// replacement that points at another OpenCode entry never supplies the key for
// this AMD request.
func TestAMDRadeonOpenCodeCapturedRefDoesNotFollowReplacement(t *testing.T) {
	path := filepath.Join(t.TempDir(), "auth.json")
	writeAMDBindingOpenCode(t, path, map[string]string{
		"old-ref": amdBindingKeyOne,
		"new-ref": amdBindingKeyTwo,
	})
	p := configured.ProviderSpec{
		ID:         "account-one",
		BaseURL:    amdBindingBase,
		Credential: credentials.Ref{Kind: credentials.KindOpenCode, Path: path, ProviderID: "old-ref"},
	}
	var calls atomic.Int32
	s := serviceWith(func(r *http.Request) (*http.Response, error) {
		calls.Add(1)
		if got := r.Header.Get("Authorization"); got != "Bearer "+amdBindingKeyOne {
			t.Errorf("captured reference resolved a replacement key: %q", got)
		}
		return reply(200, amdBindingUsage), nil
	})
	if report := s.Get(context.Background(), p, "r1", false); report.Status != "ready" || calls.Load() != 1 {
		t.Fatalf("initial = %+v calls=%d", report, calls.Load())
	}

	writeAMDBindingOpenCode(t, path, map[string]string{"new-ref": amdBindingKeyTwo})
	missing := serviceWith(func(*http.Request) (*http.Response, error) {
		t.Error("the replacement reference's key reached AMD")
		return reply(200, amdBindingUsage), nil
	})
	assertAMDBindingFailClosed(t, missing.Get(context.Background(), p, "r1", false))
}

func TestAMDRadeonCredentialBindingRace(t *testing.T) {
	path := filepath.Join(t.TempDir(), "router.json")
	writeAMDBindingManaged(t, path, "managed-amd", amdBindingKeyOne)
	var (
		mu      sync.Mutex
		headers []string
	)
	s := serviceWith(func(r *http.Request) (*http.Response, error) {
		mu.Lock()
		headers = append(headers, r.Header.Get("Authorization"))
		mu.Unlock()
		return reply(200, amdBindingUsage), nil
	})
	p := amdBindingManagedSpec(path, "managed-amd", credentials.CredentialDigest(amdBindingKeyOne))

	// One verified request establishes the cache and the bound identity before
	// concurrent writers and readers start.
	initial := s.Get(context.Background(), p, "initial", false)
	if initial.Status != "ready" || len(initial.Windows) != 1 {
		t.Fatalf("initial = %+v", initial)
	}

	stop := make(chan struct{})
	writeErr := make(chan error, 1)
	var writer sync.WaitGroup
	writer.Add(1)
	go func() {
		defer writer.Done()
		keys := []string{amdBindingKeyOne, amdBindingKeyTwo}
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			if err := os.WriteFile(path, amdBindingManagedDocument("managed-amd", keys[i%2]), 0o600); err != nil {
				writeErr <- err
				return
			}
			time.Sleep(time.Millisecond)
		}
	}()

	var readers sync.WaitGroup
	for i := 0; i < 8; i++ {
		readers.Add(1)
		go func(reader int) {
			defer readers.Done()
			for j := 0; j < 20; j++ {
				revision := fmt.Sprintf("race-%d-%d", reader, j)
				report := s.Get(context.Background(), p, revision, false)
				if report.Status == "ready" && len(report.Windows) != 1 {
					t.Errorf("ready report = %+v", report)
				}
			}
		}(i)
	}
	readers.Wait()
	close(stop)
	writer.Wait()
	select {
	case err := <-writeErr:
		t.Fatal(err)
	default:
	}

	mu.Lock()
	sent := append([]string(nil), headers...)
	mu.Unlock()
	if len(sent) == 0 {
		t.Fatal("no request was sent")
	}
	for _, got := range sent {
		if got != "Bearer "+amdBindingKeyOne {
			t.Fatalf("replacement key reached the wire: %q", got)
		}
	}
}
