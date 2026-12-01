package app

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"sluice/internal/gateway"
	"sluice/internal/routepolicy"
	"sluice/internal/session"
	"sluice/internal/upstream"
)

// armQuotaFreezeBeforeFinalGate installs a pre-send seam on one chosen
// attempt. The stall watch runs after that attempt's candidate guard but
// before the final quota gate, so a hard freeze armed there proves the
// confirmation landed in the one window where a same-target resend is already
// durable but no transport call has started.
func armQuotaFreezeBeforeFinalGate(t *testing.T, d *Dispatcher, attempt int32) {
	t.Helper()
	var calls atomic.Int32
	d.quotaFreeze = newQuotaFreezeManager(quotaFreezeDeps{
		Now:      d.now,
		Evaluate: quotaFreezeExhaustionOf,
	})
	d.stallWatch = func(_ context.Context, sel *session.RequestSelection, _ session.StalledCommitGate, _ context.CancelCauseFunc) func() {
		if calls.Add(1) != attempt {
			return func() {}
		}
		if _, armed := d.quotaFreeze.reject(sel.Route, providerKey(sel.Route.ProviderID), http.StatusPaymentRequired, upstream.Failure{}, true, true, d.now()); !armed {
			t.Errorf("quota freeze was not armed for attempt %d on %s", attempt, sel.Route.ProviderID)
		}
		return func() {}
	}
}

// TestShort429RetryQuotaFreezeKeepsReal429 pins the optional-resend boundary: a
// freeze confirmed after the short-429 permit passed its candidate guard but
// before the final send gate blocks the resend without replacing the original
// real 429 or its Retry-After with a local quota_account_frozen terminal.
func TestShort429RetryQuotaFreezeKeepsReal429(t *testing.T) {
	var sends atomic.Int32
	d, st := attemptDispatcherWithProviders(t, 2, nil, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		sends.Add(1)
		if r.Header.Get("Authorization") != "Bearer C1_FAKE_SECRET" {
			t.Fatalf("unexpected target %s", r.Header.Get("Authorization"))
		}
		return short429Response("0"), nil
	}), allocationRealClock)
	armQuotaFreezeBeforeFinalGate(t, d, 2)

	w, err := failoverDispatch(d, context.Background(), false)
	if err == nil || w.Code != http.StatusTooManyRequests {
		t.Fatalf("terminal: status=%d retry=%q err=%v", w.Code, w.Header().Get("Retry-After"), err)
	}
	if got := w.Header().Get("Retry-After"); got != "0" {
		t.Fatalf("Retry-After = %q, want the original real 429 hint", got)
	}
	if got := sends.Load(); got != 1 {
		t.Fatalf("real sends = %d, want only the original 429 send", got)
	}
	waitCompletionIdle(t, d.queue)
	row, readErr := st.ReadHistoryDetail(context.Background(), "00000000000000000000000000000001")
	if readErr != nil {
		t.Fatal(readErr)
	}
	if row.Request.AttemptCount != 2 || len(row.Attempts) != 2 {
		t.Fatalf("attempt metadata: count=%d rows=%d", row.Request.AttemptCount, len(row.Attempts))
	}
	if row.Attempts[1].DispatchStarted == nil || *row.Attempts[1].DispatchStarted {
		t.Fatalf("blocked resend was recorded as dispatched: %+v", row.Attempts[1])
	}
}

// TestAllocation429RetryQuotaFreezeKeepsReal429 pins the allocation boundary: a
// freeze confirmed after the bound 429 retry passed its candidate guard but
// before the final send gate never sends the frozen target. The bound target is
// not migrated, so the original real 429 and its Retry-After stay terminal.
func TestAllocation429RetryQuotaFreezeKeepsReal429(t *testing.T) {
	f := newAllocationAppFixture(t, allocationAppDocument([]routepolicy.Card{{Group: "pool"}}, allocationSequentialAB(), 2), time.Second, allocationRealClock)
	var aCalls atomic.Int32
	f.transport.set(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host != "a.invalid" {
			t.Fatalf("unexpected target %s", r.URL.Host)
		}
		if aCalls.Add(1) > 1 {
			t.Fatal("quota-frozen allocation retry reached the wire")
		}
		return allocation429Response("1", ""), nil
	})
	armQuotaFreezeBeforeFinalGate(t, f.d, 2)

	w, err := f.dispatch("allocation-quota-freeze")
	if err == nil || w.Code != http.StatusTooManyRequests {
		t.Fatalf("terminal: status=%d retry=%q err=%v", w.Code, w.Header().Get("Retry-After"), err)
	}
	if got := w.Header().Get("Retry-After"); got != "1" {
		t.Fatalf("Retry-After = %q, want the original real 429 hint", got)
	}
	if got := aCalls.Load(); got != 1 {
		t.Fatalf("real sends = %d, want only the original 429 send", got)
	}
	waitCompletionIdle(t, f.d.queue)
	record, id, ok := f.allocationRecord("allocation-quota-freeze")
	if !ok || len(record.Attempts) != 2 {
		t.Fatalf("allocation record: %+v", record)
	}
	detail, readErr := f.st.ReadHistoryDetail(context.Background(), id)
	if readErr != nil || len(detail.Attempts) != 2 {
		t.Fatalf("history detail: %+v err=%v", detail.Attempts, readErr)
	}
	if detail.Attempts[1].DispatchStarted == nil || *detail.Attempts[1].DispatchStarted {
		t.Fatalf("blocked retry was recorded as dispatched: %+v", detail.Attempts[1])
	}
}

// TestAllocation429RetryQuotaFreezeAdvancesToHealthyMember pins the quota-skip
// path: when the allocation budget still allows another send, the frozen bound
// retry target is skipped with the existing cooling-skip accounting and the
// next allocation member is used. The durable unsent retry row is settled
// without a transport call.
func TestAllocation429RetryQuotaFreezeAdvancesToHealthyMember(t *testing.T) {
	f := newAllocationAppFixture(t, allocationAppDocument([]routepolicy.Card{{Group: "pool"}}, allocationSequentialAB(), 3), time.Second, allocationRealClock)
	var aCalls atomic.Int32
	f.transport.set(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Host {
		case "a.invalid":
			if aCalls.Add(1) > 1 {
				t.Fatal("quota-frozen allocation retry reached the wire")
			}
			return allocation429Response("1", ""), nil
		case "b.invalid":
			return hotResponse(http.StatusOK, hotOK), nil
		default:
			t.Fatalf("unexpected target %s", r.URL.Host)
			return nil, nil
		}
	})
	armQuotaFreezeBeforeFinalGate(t, f.d, 2)

	w, err := f.dispatch("allocation-quota-advance")
	if err != nil || w.Code != http.StatusOK {
		t.Fatalf("terminal: status=%d err=%v", w.Code, err)
	}
	if got := aCalls.Load(); got != 1 {
		t.Fatalf("real sends to the frozen target = %d, want only the original 429", got)
	}
	if got := f.transport.count("b.invalid"); got != 1 {
		t.Fatalf("healthy member sends = %d, want 1", got)
	}
	waitCompletionIdle(t, f.d.queue)
	record, id, ok := f.allocationRecord("allocation-quota-advance")
	if !ok || len(record.Attempts) != 3 {
		t.Fatalf("allocation record: %+v", record)
	}
	detail, readErr := f.st.ReadHistoryDetail(context.Background(), id)
	if readErr != nil || len(detail.Attempts) != 3 {
		t.Fatalf("history detail: %+v err=%v", detail.Attempts, readErr)
	}
	if detail.Attempts[1].DispatchStarted == nil || *detail.Attempts[1].DispatchStarted {
		t.Fatalf("skipped retry was recorded as dispatched: %+v", detail.Attempts[1])
	}
	if detail.Attempts[2].Provider != "b" || detail.Attempts[2].DispatchStarted == nil || !*detail.Attempts[2].DispatchStarted {
		t.Fatalf("allocation advance attempt: %+v", detail.Attempts[2])
	}
	skips := parseSkips(t, detail.Request.FailoverSkips)
	if len(skips) != 1 || skips[0].Provider != "a" || skips[0].Reason != coolingSkipReason || skips[0].RetryAtMS == nil {
		t.Fatalf("quota-skip records: %+v", skips)
	}
}

func TestAllocation429RetryQuotaFreezeAttemptAccounting(t *testing.T) {
	for _, name := range []string{"Canceled", "ProbeSucceeded"} {
		t.Run(name, func(t *testing.T) {
			f := newAllocationAppFixture(t, allocationAppDocument([]routepolicy.Card{{Group: "pool"}}, allocationSequentialAB(), 3), time.Second, allocationRealClock)
			f.transport.set(func(r *http.Request) (*http.Response, error) {
				if r.URL.Host == "a.invalid" {
					return allocation429Response("1", ""), nil
				}
				return hotResponse(http.StatusOK, hotOK), nil
			})
			ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
			defer cancel()
			m := newQuotaFreezeManager(quotaFreezeDeps{Now: f.d.now, Evaluate: quotaFreezeExhaustionOf})
			f.d.quotaFreeze = m
			var attempts int
			f.d.stallWatch = func(_ context.Context, sel *session.RequestSelection, _ session.StalledCommitGate, _ context.CancelCauseFunc) func() {
				attempts++
				if attempts != 2 {
					return func() {}
				}
				key, now := providerKey(sel.Route.ProviderID), f.d.now()
				m.reject(sel.Route, key, http.StatusPaymentRequired, upstream.Failure{}, true, true, now.Add(-time.Hour))
				probe, blocked, _ := m.claim(sel.Route, key, now)
				if blocked || probe == nil {
					t.Fatal("fixture could not claim a concurrent probe")
				}
				// The final gate sees the probe in flight. Its refusal releases
				// the watch before writing the unsent attempt outcome.
				return func() {
					if name == "Canceled" {
						cancel()
					} else {
						m.succeed(probe)
					}
				}
			}

			w, err := f.dispatchContext(ctx, "allocation-quota-accounting")
			waitCompletionIdle(t, f.d.queue)
			detail := f.history("allocation-quota-accounting")
			if len(detail.Attempts) < 2 || detail.Attempts[1].DispatchStarted == nil || *detail.Attempts[1].DispatchStarted || detail.Attempts[1].FinishedAtMS == nil {
				t.Fatalf("retry not settled as unsent: %+v", detail.Attempts)
			}
			if name == "Canceled" {
				var localErr *Error
				if !errors.As(err, &localErr) || localErr.Code != gateway.CodeCancelled || f.d.queue.TelemetryDegraded() || f.transport.count("b.invalid") != 0 {
					t.Fatalf("cancellation: err=%v degraded=%t sends to b=%d", err, f.d.queue.TelemetryDegraded(), f.transport.count("b.invalid"))
				}
				return
			}
			if err != nil || w.Code != http.StatusOK || f.transport.count("b.invalid") != 1 {
				t.Fatalf("advance: status=%d err=%v sends to b=%d", w.Code, err, f.transport.count("b.invalid"))
			}
			skips := parseSkips(t, detail.Request.FailoverSkips)
			if len(skips) != 1 || skips[0].Provider != "a" || skips[0].Reason != coolingSkipReason || skips[0].RetryAtMS == nil {
				t.Fatalf("quota-skip records after probe success: %+v", skips)
			}
		})
	}
}

// TestOrdinaryQuotaFreezeSkipsUnsentCandidateAndFallsBack proves a freeze
// learned at the final pre-send gate on the initially selected candidate
// records that attempt as unsent and continues to the healthy frozen sibling,
// rather than returning the account freeze without trying the plan.
func TestOrdinaryQuotaFreezeSkipsUnsentCandidateAndFallsBack(t *testing.T) {
	var fake, backup atomic.Int32
	d, st := attemptDispatcherWithProviders(t, 1, []string{"b"}, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Host {
		case "fake.invalid":
			fake.Add(1)
		case "b.invalid":
			backup.Add(1)
		default:
			t.Fatalf("unexpected host %q", r.URL.Host)
		}
		return hotResponse(http.StatusOK, hotOK), nil
	}))
	armQuotaFreezeBeforeFinalGate(t, d, 1)
	w, err := failoverDispatch(d, context.Background(), false)
	if err != nil || w.Code != http.StatusOK {
		t.Fatalf("terminal: status=%d err=%v", w.Code, err)
	}
	if fake.Load() != 0 || backup.Load() != 1 {
		t.Fatalf("sends: fake=%d backup=%d, want 0 and 1", fake.Load(), backup.Load())
	}
	waitCompletionIdle(t, d.queue)
	detail, readErr := st.ReadHistoryDetail(context.Background(), "00000000000000000000000000000001")
	if readErr != nil {
		t.Fatal(readErr)
	}
	if len(detail.Attempts) != 2 {
		t.Fatalf("attempt rows=%d, want the unsent candidate and the backup send", len(detail.Attempts))
	}
	if row := detail.Attempts[0]; row.Provider != "fake" || row.DispatchStarted == nil || *row.DispatchStarted ||
		row.ErrorCode == nil || *row.ErrorCode != "quota_account_frozen" {
		t.Fatalf("frozen candidate row: %+v", row)
	}
	if row := detail.Attempts[1]; row.Provider != "b" || row.Reason != coolingSkipReason || row.DispatchStarted == nil || !*row.DispatchStarted {
		t.Fatalf("backup row: %+v", row)
	}
	skips := parseSkips(t, detail.Request.FailoverSkips)
	if len(skips) != 1 || skips[0].Provider != "fake" || skips[0].Reason != coolingSkipReason || skips[0].RetryAtMS == nil {
		t.Fatalf("quota-skip records: %+v", skips)
	}
}

func TestOrdinaryQuotaFreezeWithoutFallbackSendsNothing(t *testing.T) {
	var sends atomic.Int32
	d, st := attemptDispatcherWithProviders(t, 1, nil, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		sends.Add(1)
		return hotResponse(http.StatusOK, hotOK), nil
	}))
	armQuotaFreezeBeforeFinalGate(t, d, 1)
	w, err := failoverDispatch(d, context.Background(), false)
	if err == nil || w.Code != http.StatusServiceUnavailable || sends.Load() != 0 {
		t.Fatalf("terminal: status=%d err=%v sends=%d", w.Code, err, sends.Load())
	}
	var localErr *Error
	if !errors.As(err, &localErr) || localErr.Code != "quota_account_frozen" {
		t.Fatalf("error=%v, want quota_account_frozen", err)
	}
	if hint := w.Header().Get("Retry-After"); hint == "" || d.queue.TelemetryDegraded() {
		t.Fatalf("local quota hint=%q degraded=%t", hint, d.queue.TelemetryDegraded())
	}
	detail := thinkingHistory(t, st)
	if len(detail.Attempts) != 1 || detail.Attempts[0].DispatchStarted == nil || *detail.Attempts[0].DispatchStarted || detail.Request.UpstreamStatus != nil {
		t.Fatalf("unexpected wire metadata: %+v, attempts=%+v", detail.Request, detail.Attempts)
	}
}

func TestOrdinaryQuotaFreezeAfterReal503(t *testing.T) {
	for _, tc := range []struct {
		name     string
		cool     bool
		wantHint string
	}{
		{name: "healthy sibling", wantHint: "7"},
		{name: "cooling sibling", cool: true, wantHint: "7"},
		{name: "cooling sibling without upstream hint", cool: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var sends []string
			d, st := attemptDispatcherWithProviders(t, 2, []string{"b", "c"}, roundTripFunc(func(r *http.Request) (*http.Response, error) {
				target := r.Header.Get("Authorization")
				sends = append(sends, target)
				if target == "Bearer "+providerKey("fake") {
					resp := hotResponse(http.StatusServiceUnavailable, `{}`)
					resp.Header.Set("Retry-After", tc.wantHint)
					return resp, nil
				}
				return hotResponse(http.StatusOK, hotOK), nil
			}))
			armQuotaFreezeBeforeFinalGate(t, d, 2)
			if tc.cool {
				coolingProvider(t, d, "c", "large", providerKey("c"), "60")
			}
			w, err := failoverDispatch(d, context.Background(), false)
			waitCompletionIdle(t, d.queue)
			detail := thinkingHistory(t, st)
			wantSends, wantRows, wantSkips := []string{"Bearer " + providerKey("fake"), "Bearer " + providerKey("c")}, []string{"fake", "b", "c"}, []string{"b"}
			if tc.cool {
				wantSends, wantRows, wantSkips = wantSends[:1], wantRows[:2], []string{"b", "c"}
				var localErr *Error
				if !errors.As(err, &localErr) || localErr.Code != gateway.CodeUpstreamUnavailable || w.Code != http.StatusBadGateway || !strings.Contains(localErr.Message, "fake") || w.Header().Get("Retry-After") != tc.wantHint {
					t.Errorf("terminal=%v status=%d body=%q Retry-After=%q, want fake's real 503 mapping and hint %q", err, w.Code, w.Body, w.Header().Get("Retry-After"), tc.wantHint)
				}
				if detail.Request.UpstreamStatus == nil || *detail.Request.UpstreamStatus != 503 || detail.Request.Status != "failed" {
					t.Errorf("request lost the real 503 terminal: status=%s upstream=%v", detail.Request.Status, detail.Request.UpstreamStatus)
				}
			} else if err != nil || w.Code != http.StatusOK || w.Header().Get("Retry-After") != "" {
				t.Errorf("healthy fallback: status=%d err=%v Retry-After=%q", w.Code, err, w.Header().Get("Retry-After"))
			}
			if !slices.Equal(sends, wantSends) || d.queue.TelemetryDegraded() {
				t.Errorf("sends=%v, want %v; degraded=%t", sends, wantSends, d.queue.TelemetryDegraded())
			}
			if detail.Request.AttemptCount != int64(len(wantRows)) || len(detail.Attempts) != len(wantRows) {
				t.Fatalf("attempt rows=%+v, want %v", detail.Attempts, wantRows)
			}
			for i, row := range detail.Attempts {
				if row.Number != int64(i+1) || row.Provider != wantRows[i] || row.FinishedAtMS == nil || row.DispatchStarted == nil || *row.DispatchStarted != (i != 1) {
					t.Errorf("row %d not settled honestly: %+v", i+1, row)
				}
			}
			if a, b := detail.Attempts[0], detail.Attempts[1]; a.UpstreamStatus == nil || *a.UpstreamStatus != 503 || b.UpstreamStatus != nil || b.ErrorCode == nil || *b.ErrorCode != "quota_account_frozen" {
				t.Errorf("attempt attribution: first=%+v, second=%+v", a, b)
			}
			var skips []string
			for _, skip := range parseSkips(t, detail.Request.FailoverSkips) {
				if skip.Reason != coolingSkipReason || skip.RetryAtMS == nil {
					t.Errorf("unexpected skip: %+v", skip)
				}
				skips = append(skips, skip.Provider)
			}
			if !slices.Equal(skips, wantSkips) {
				t.Errorf("skips=%v, want %v", skips, wantSkips)
			}
		})
	}
}
