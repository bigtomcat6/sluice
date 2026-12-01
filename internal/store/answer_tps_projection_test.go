package store

import (
	"context"
	"math"
	"path/filepath"
	"testing"
)

// answerUnit builds one dispatched unit with an answer window and an
// independent same-observation reasoning count.
func answerUnit(status string, output, reasoning, answerMS *int64, dispatch *bool) usageUnit {
	u := usageUnitForTest(dispatch, status, CompletionUsage{
		PromptTokens: ptrI(1), CachedTokens: ptrI(0), OutputTokens: output, ReasoningTokens: reasoning, State: ptrStoreString("complete"),
	})
	u.AnswerGenerationMS = answerMS
	return u
}

func requireAnswerMetric(t *testing.T, m UsageMetric, value float64, known, candidate, unknown int64) {
	t.Helper()
	if m.Value == nil || math.Abs(*m.Value-value) > 1e-9 {
		t.Fatalf("answer throughput = %+v, want %v", m.Value, value)
	}
	requireUsageSamples(t, m, known, candidate, unknown)
}

func TestAnswerTPSThroughputMetric(t *testing.T) {
	t.Run("answer and legacy windows are aggregated independently", func(t *testing.T) {
		var acc usageAccumulator
		// Legacy speed stays reasoning-inclusive; the answer numerator is not.
		unit := answerUnit("completed", ptrI(1000), ptrI(900), ptrI(1000), boolPtr(true))
		unit.TTFTMS, unit.DurationMS = ptrI(100), ptrI(1100)
		if err := acc.addParent(usageParentForTest("completed", 1000, 3000), []usageUnit{unit}, []usageUnit{unit}); err != nil {
			t.Fatal(err)
		}
		m := acc.metrics()
		if m.Throughput.Value == nil || *m.Throughput.Value != 1000 {
			t.Fatalf("legacy throughput = %+v, want 1000", m.Throughput.Value)
		}
		requireUsageSamples(t, m.Throughput, 1, 1, 0)
		requireAnswerMetric(t, acc.answerThroughputMetric(), 100, 1, 1, 0)
		requireUsageAvailability(t, acc.answerThroughputMetric(), "available")
	})

	t.Run("windowing boundary 199 versus 200", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			answer  *int64
			value   float64
			known   int64
			unknown int64
		}{
			{"199ms unknown", ptrI(199), 0, 0, 1},
			{"200ms qualifies", ptrI(200), 500, 1, 0},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var acc usageAccumulator
				unit := answerUnit("completed", ptrI(100), ptrI(0), tc.answer, boolPtr(true))
				if err := acc.addParent(usageParentForTest("completed", 1000, 3000), []usageUnit{unit}, []usageUnit{unit}); err != nil {
					t.Fatal(err)
				}
				m := acc.metrics()
				requireUsageSamples(t, m.Throughput, 1, 1, 0)
				got := acc.answerThroughputMetric()
				if tc.known == 0 {
					if got.Value != nil || got.Availability != "unknown" {
						t.Fatalf("uncertified window = %+v", got)
					}
					requireUsageSamples(t, got, 0, 1, 1)
					return
				}
				requireAnswerMetric(t, got, tc.value, tc.known, 1, tc.unknown)
				requireUsageAvailability(t, got, "available")
			})
		}
	})

	t.Run("missing counts or window are unknown, never repaired", func(t *testing.T) {
		type variant struct {
			name   string
			out    *int64
			reas   *int64
			window *int64
			status string
		}
		for _, tc := range []variant{
			{"missing window", ptrI(100), ptrI(0), nil, "completed"},
			{"missing reasoning", ptrI(100), nil, ptrI(1000), "completed"},
			{"reasoning greater than output", ptrI(100), ptrI(101), ptrI(1000), "completed"},
			{"zero answer tokens", ptrI(100), ptrI(100), ptrI(1000), "completed"},
			{"failed attempt", ptrI(100), ptrI(0), ptrI(1000), "failed"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var acc usageAccumulator
				unit := answerUnit(tc.status, tc.out, tc.reas, tc.window, boolPtr(true))
				if err := acc.addParent(usageParentForTest("completed", 1000, 3000), []usageUnit{unit}, []usageUnit{unit}); err != nil {
					t.Fatal(err)
				}
				m := acc.answerThroughputMetric()
				if m.Value != nil || m.Availability != "unknown" {
					t.Fatalf("unqualified answer metric = %+v", m)
				}
				requireUsageSamples(t, m, 0, 1, 1)
			})
		}
	})

	t.Run("weighted sum uses both eligible units, not row ratios", func(t *testing.T) {
		var acc usageAccumulator
		first := answerUnit("completed", ptrI(100), ptrI(0), ptrI(1000), boolPtr(true))
		second := answerUnit("completed", ptrI(100), ptrI(0), ptrI(3000), boolPtr(true))
		// Keep the legacy windows distinct so a mistaken reuse is visible.
		second.TTFTMS = ptrI(0)
		second.DurationMS = ptrI(2400)
		first.TTFTMS = ptrI(0)
		first.DurationMS = ptrI(800)
		if err := acc.addParent(usageParentForTest("completed", 1000, 5000), []usageUnit{first, second}, []usageUnit{first, second}); err != nil {
			t.Fatal(err)
		}
		m := acc.answerThroughputMetric()
		requireAnswerMetric(t, m, 50, 2, 2, 0)
		requireUsageAvailability(t, m, "available")
		legacy := acc.metrics().Throughput
		if legacy.Value == nil || math.Abs(*legacy.Value-62.5) > 1e-9 {
			t.Fatalf("legacy throughput changed = %+v", legacy.Value)
		}
	})

	t.Run("safe integer and per-sum overflow stay unavailable", func(t *testing.T) {
		var acc usageAccumulator
		big := answerUnit("completed", ptrI(maxUsageSafeInteger), ptrI(0), ptrI(200), boolPtr(true))
		if err := acc.addParent(usageParentForTest("completed", 1000, 3000), []usageUnit{big, big}, []usageUnit{big, big}); err != nil {
			t.Fatal(err)
		}
		m := acc.answerThroughputMetric()
		if m.Value != nil || m.Availability != "numeric_unavailable" {
			t.Fatalf("answer overflow = %+v", m)
		}
		requireUsageSamples(t, m, 2, 2, 0)
	})

	t.Run("undispatched units are not answer candidates", func(t *testing.T) {
		var acc usageAccumulator
		unknown := answerUnit("completed", ptrI(100), ptrI(0), ptrI(1000), nil)
		falseUnit := answerUnit("completed", ptrI(100), ptrI(0), ptrI(1000), boolPtr(false))
		if err := acc.addParent(usageParentForTest("completed", 1000, 3000), []usageUnit{unknown, falseUnit}, []usageUnit{unknown, falseUnit}); err != nil {
			t.Fatal(err)
		}
		m := acc.answerThroughputMetric()
		sampleCount(t, m.CandidateSamples, 0)
		sampleCount(t, m.UnknownSamples, 0)
		if m.Availability != "empty" || m.Value != nil {
			t.Fatalf("undispatched answer metric = %+v", m)
		}
	})

	t.Run("no candidate is empty", func(t *testing.T) {
		m := (&usageAccumulator{}).answerThroughputMetric()
		if m.Availability != "empty" || m.Value != nil {
			t.Fatalf("empty answer metric = %+v", m)
		}
	})
}

func answerStatsCompletion(in TurnStartInput, output, reasoning, answerMS int64) Completion {
	c := statsCompletion(in)
	c.Usage.OutputTokens = int64Ptr(output)
	c.Usage.ReasoningTokens = int64Ptr(reasoning)
	c.AnswerGenerationMS = int64Ptr(answerMS)
	c.Usage.PromptTokens, c.Usage.CachedTokens = int64Ptr(10), int64Ptr(0)
	return c
}

func TestAnswerTPSRouteStats(t *testing.T) {
	const now = int64(86_400_000)
	for _, tc := range []struct {
		name     string
		attempts bool
	}{
		{"no_attempt_fast_path", false},
		{"attempt_union", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := openTestStore(t, filepath.Join(t.TempDir(), "router.db"))
			ctx := context.Background()
			compat := hotInput(1)
			compat.StartedAtMS = now - 5000
			if err := s.StartTurn(ctx, compat); err != nil {
				t.Fatal(err)
			}
			if err := s.Complete(ctx, answerStatsCompletion(compat, 1000, 900, 1000)); err != nil {
				t.Fatal(err)
			}
			failed := hotInput(2)
			failed.StartedAtMS = now - 4000
			if err := s.StartTurn(ctx, failed); err != nil {
				t.Fatal(err)
			}
			c := answerStatsCompletion(failed, 100, 0, 1000)
			c.Status = "failed"
			c.CommitState = "no"
			if err := s.Complete(ctx, c); err != nil {
				t.Fatal(err)
			}
			// An attempt-free uncertified parent contributes no answer samples.
			uncertified := hotInput(3)
			uncertified.StartedAtMS = now - 3000
			if err := s.StartTurn(ctx, uncertified); err != nil {
				t.Fatal(err)
			}
			u := answerStatsCompletion(uncertified, 100, 0, 1000)
			u.AnswerGenerationMS = nil
			if err := s.Complete(ctx, u); err != nil {
				t.Fatal(err)
			}
			if tc.attempts {
				in := usageStartInput(4, compat.Binding.EndpointID, compat.Binding.ProviderID, compat.Binding.ModelID, now-2000)
				if err := s.StartTurn(ctx, in); err != nil {
					t.Fatal(err)
				}
				usageAddAttempt(t, s, in, 1, compat.Binding.ProviderID, now-2000)
				out := AttemptOutcome{
					RequestID: in.RequestID, Number: 1, FinishedAtMS: now - 1000, Status: "completed", CommitState: "yes",
					UpstreamStatus: ptrI(200), TTFTMS: ptrI(100), DispatchStarted: boolPtr(true),
					Usage:             usageCompleteUsage(ptrI(10), ptrI(0), ptrI(500), "complete"),
					AnswerGenerationMS: ptrI(400),
				}
				out.Usage.ReasoningTokens = ptrI(0)
				if err := s.FinishAttempt(ctx, out); err != nil {
					t.Fatal(err)
				}
				if _, err := s.FinalizeFailover(ctx, FailoverFinalization{
					Completion: Completion{
						RequestID: in.RequestID, FinishedAtMS: ptrI(now), Status: "completed", CommitState: "yes",
						DispatchStarted: boolPtr(true), Usage: usageCompleteUsage(ptrI(10), ptrI(0), ptrI(500), "complete"),
					},
					FinalAttempt: &out, State: "not_needed",
				}); err != nil {
					t.Fatal(err)
				}
			}
			d, err := s.ReadRoutingSnapshot(ctx, now)
			if err != nil {
				t.Fatal(err)
			}
			if len(d.RouteStats) != 1 {
				t.Fatalf("route stats = %+v", d.RouteStats)
			}
			got := d.RouteStats[0]
			wantRequests, wantSpeed, wantAnswer := int64(3), int64(2), int64(1)
			wantAnswerOutput, wantAnswerMS := int64(100), int64(1000)
			if tc.attempts {
				wantRequests, wantSpeed, wantAnswer = 4, 3, 2
				wantAnswerOutput, wantAnswerMS = 600, 1400
			}
			if got.Requests != wantRequests || got.SpeedRequests != wantSpeed || got.AnswerSpeedRequests != wantAnswer || got.AnswerSpeedOutputTokens != wantAnswerOutput || got.AnswerGenerationMS != wantAnswerMS {
				t.Fatalf("answer totals = %+v, want requests=%d speed=%d answer=%d output=%d window=%d", got, wantRequests, wantSpeed, wantAnswer, wantAnswerOutput, wantAnswerMS)
			}
			// Legacy speed totals must not shrink when the answer metric exists.
			wantLegacyOutput, wantLegacyMS := int64(1100), int64(400)
			if tc.attempts {
				wantLegacyOutput, wantLegacyMS = 1600, 1300
			}
			if got.SpeedOutputTokens != wantLegacyOutput || got.GenerationMS != wantLegacyMS {
				t.Fatalf("legacy speed totals changed: %+v, want output=%d window=%d", got, wantLegacyOutput, wantLegacyMS)
			}
		})
	}
}

func TestAnswerTPSRouteStatsCorruptNewColumnsFailClosed(t *testing.T) {
	const now = int64(86_400_000)
	path := filepath.Join(t.TempDir(), "router.db")
	s := openTestStore(t, path)
	in := hotInput(1)
	in.StartedAtMS = now - 1000
	if err := s.StartTurn(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	if err := s.Complete(context.Background(), answerStatsCompletion(in, 100, 0, 1000)); err != nil {
		t.Fatal(err)
	}
	d, err := s.ReadRoutingSnapshot(context.Background(), now)
	if err != nil || len(d.RouteStats) != 1 || d.RouteStats[0].AnswerSpeedRequests != 1 {
		t.Fatalf("answer stats unavailable: %+v %v", d.RouteStats, err)
	}
	// New columns are CHECK-constrained; a texture-corrupted value must not qualify
	// silently. The old counters stay untouched by the storage-level constraint.
	if _, err := s.db.Exec(`UPDATE request_records SET reasoning_tokens=x'61' WHERE request_id=?`, in.RequestID); err == nil {
		t.Fatal("corrupt reasoning text was accepted")
	}
}
