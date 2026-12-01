package app

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"

	"sluice/internal/gateway"
	"sluice/internal/privacy"
)

type privacyTimingModel struct {
	privacyFailModel
	calls      int
	elapsed    time.Duration
	failSecond bool
	failFirst  bool
}

func (m *privacyTimingModel) Find(ctx context.Context, texts []string, _ privacy.Priority, identity privacy.ModelIdentity) (privacy.FindResult, error) {
	started := time.Now()
	defer func() { m.elapsed += time.Since(started) }()
	m.calls++
	timer := time.NewTimer(250 * time.Millisecond)
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-ctx.Done():
		return privacy.FindResult{}, ctx.Err()
	}
	if m.failFirst || m.failSecond && m.calls == 2 {
		return privacy.FindResult{}, errors.New("synthetic detector failure")
	}
	return privacy.FindResult{Matches: make([][]privacy.Found, len(texts)), ModelArtifact: identity}, nil
}

func TestPrivacyFailoverMetricsExcludePreparation(t *testing.T) {
	for _, mode := range []string{"first-success", "fallback-success", "second-prepare-failure", "first-prepare-failure"} {
		t.Run(mode, func(t *testing.T) {
			model := &privacyTimingModel{failSecond: mode == "second-prepare-failure", failFirst: mode == "first-prepare-failure"}
			calls := 0
			var firstDispatch time.Time
			var relay gateway.RelayResult
			d, st := failoverDispatcher(t, true, roundTripFunc(func(*http.Request) (*http.Response, error) {
				calls++
				if calls == 1 {
					firstDispatch = time.Now()
				}
				time.Sleep(70 * time.Millisecond)
				if mode != "first-success" && calls == 1 {
					return hotResponse(429, `{}`), nil
				}
				return hotResponse(200, hotOK), nil
			}), func(h *seams) {
				h.relay = func(ctx context.Context, w http.ResponseWriter, resp *http.Response, opt gateway.RelayOptions) (gateway.RelayResult, error) {
					result, err := gateway.Relay(ctx, w, resp, opt)
					relay = result
					return result, err
				}
			})
			_, j := privacyModelFixture(t, d, true, "", model)
			start := time.Now()
			_, dispatchErr := failoverDispatch(d, context.Background(), false)
			wall := time.Since(start)
			waitCompletionIdle(t, d.queue)
			id := fmt.Sprintf("%032x", 1)
			row, err := st.LoadTurnRequest(context.Background(), id)
			if mode == "first-prepare-failure" {
				if err != nil || dispatchErr == nil || calls != 0 || row.DurationMS != nil || row.TTFTMS != nil || row.DispatchAtMS != nil {
					t.Fatal("zero-send metrics became sampled", row, err, dispatchErr)
				}
				return
			}
			wantCalls := 1
			if mode == "fallback-success" {
				wantCalls = 2
			}
			if calls != wantCalls {
				t.Fatal("unexpected dispatch count", calls)
			}
			minimum := int64(60 * wantCalls)
			if err != nil || row.DurationMS == nil || row.DispatchAtMS == nil || row.FinishedAtMS == nil {
				t.Fatal("missing sent-request timing", err)
			}
			// This upper bound includes routing and finalization overhead as well
			// as every actual network interval. Preparation must not inflate either
			// projected metric, even though it remains in the actual wall timeline.
			upper := (wall - model.elapsed + 20*time.Millisecond).Milliseconds()
			if *row.DurationMS < minimum || *row.DurationMS > upper {
				t.Fatalf("duration includes preparation or lost prior network: duration=%d upper=%d model_ms=%d", *row.DurationMS, upper, model.elapsed.Milliseconds())
			}
			if firstDispatch.Sub(start) < 240*time.Millisecond || *row.DispatchAtMS < start.UnixMilli()+240 {
				t.Fatal("dispatch wall instant was fabricated")
			}
			if *row.FinishedAtMS-row.StartedAtMS < model.elapsed.Milliseconds() {
				t.Fatal("wall timeline lost local preparation")
			}
			attempts, err := st.ReadAttempts(context.Background(), id)
			if err != nil {
				t.Fatal(err)
			}
			if mode == "second-prepare-failure" {
				if dispatchErr == nil || calls != 1 || model.calls != 2 || len(attempts) != 2 || row.TTFTMS != nil {
					t.Fatal("failed second preparation sent or created TTFT", calls, dispatchErr)
				}
				record, err := j.Get(context.Background(), id)
				if err != nil || !record.DispatchAttempted || record.Counts.Restored != 0 {
					t.Fatal("logical prior-send outcome lost", err)
				}
				return
			}
			if dispatchErr != nil || row.TTFTMS == nil || *row.TTFTMS < minimum || *row.TTFTMS > upper {
				t.Fatalf("logical TTFT includes local preparation: ttft=%v upper=%d err=%v", row.TTFTMS, upper, dispatchErr)
			}
			last := attempts[len(attempts)-1]
			if last.TTFTMS == nil || relay.FirstSemanticAt == nil || *last.TTFTMS != relay.FirstSemanticAt.Sub(relay.StartedAt).Milliseconds() {
				t.Fatal("attempt TTFT ceased to be network-based")
			}
		})
	}
}
