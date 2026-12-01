package app

import (
	"net/http"
	"strings"
	"testing"
	"time"
)

func retry429TestHeader(retryAfter, resetTokens []string) http.Header {
	headers := make(http.Header)
	for _, value := range retryAfter {
		headers.Add("Retry-After", value)
	}
	for _, value := range resetTokens {
		headers.Add("x-ratelimit-reset-tokens", value)
	}
	return headers
}

func retry429TestDate(received time.Time, offset time.Duration) string {
	return received.Add(offset).UTC().Format(http.TimeFormat)
}

func TestAllocation429HintsStrict(t *testing.T) {
	received := time.Date(2026, time.November, 13, 12, 0, 0, 0, time.UTC)
	maxDuration := time.Duration(1<<63 - 1)
	paddedReset := func(zeros int) string {
		return "0." + strings.Repeat("0", zeros) + "s"
	}

	for _, tc := range []struct {
		name       string
		retryAfter []string
		reset      []string
		want       time.Duration
		reliable   bool
	}{
		{"retry_after_seconds", []string{"7"}, nil, 7 * time.Second, true},
		{"retry_after_zero_is_reliable_immediate", []string{"0"}, nil, 0, true},
		{"retry_after_max_seconds", []string{"9223372036"}, nil, 9223372036 * time.Second, true},
		{"retry_after_128_bytes_at_bound", []string{strings.Repeat("0", 127) + "1"}, nil, time.Second, true},
		{"retry_after_http_date", []string{retry429TestDate(received, 10*time.Second)}, nil, 10 * time.Second, true},
		{"retry_after_http_date_at_received_is_reliable_immediate", []string{retry429TestDate(received, 0)}, nil, 0, true},
		{"retry_after_http_date_just_past_is_reliable_immediate", []string{retry429TestDate(received, -time.Second)}, nil, 0, true},
		{"retry_after_http_date_far_past_is_unreliable", []string{received.AddDate(-400, 0, 0).UTC().Format(http.TimeFormat)}, nil, 0, false},
		{"reset_milliseconds", nil, []string{"250ms"}, 250 * time.Millisecond, true},
		{"reset_seconds", nil, []string{"1s"}, time.Second, true},
		{"reset_minutes", nil, []string{"1m"}, time.Minute, true},
		{"reset_fractional_seconds", nil, []string{"1.5s"}, 1500 * time.Millisecond, true},
		{"reset_fractional_minutes", nil, []string{"1.5m"}, 90 * time.Second, true},
		{"reset_fractional_below_one", nil, []string{"0.5s"}, 500 * time.Millisecond, true},
		{"reset_zero_is_reliable_immediate", nil, []string{"0s"}, 0, true},
		{"reset_exact_max_duration", nil, []string{"9223372036.854775807s"}, maxDuration, true},
		{"reset_rounds_subnanosecond_up", nil, []string{"0.0000000001s"}, time.Nanosecond, true},
		{"reset_rounds_fractional_nanosecond_up", nil, []string{"1.0000000001s"}, time.Second + time.Nanosecond, true},
		{"reset_128_bytes_within_bound", nil, []string{paddedReset(125)}, 0, true},
		{"later_reset_wins", []string{"7"}, []string{"12s"}, 12 * time.Second, true},
		{"later_retry_after_wins", []string{"30"}, []string{"5s"}, 30 * time.Second, true},
		{"later_http_date_wins", []string{retry429TestDate(received, 20*time.Second)}, []string{"5s"}, 20 * time.Second, true},
		{"equal_classes_take_same", []string{"5"}, []string{"5s"}, 5 * time.Second, true},
		{"duplicate_retry_after_leaves_reset", []string{"7", "8"}, []string{"9s"}, 9 * time.Second, true},
		{"duplicate_reset_leaves_retry_after", []string{"7"}, []string{"9s", "10s"}, 7 * time.Second, true},
		{"invalid_retry_after_leaves_reset", []string{"-1"}, []string{"3s"}, 3 * time.Second, true},
		{"invalid_reset_leaves_retry_after", []string{"4"}, []string{"1e3s"}, 4 * time.Second, true},
		{"past_date_with_future_reset_takes_reset", []string{retry429TestDate(received, -10*time.Second)}, []string{"3s"}, 3 * time.Second, true},
		{"past_date_with_invalid_reset_stays_reliable", []string{retry429TestDate(received, -time.Second)}, []string{"1e3s"}, 0, true},
		{"overflow_retry_after_leaves_reset", []string{"9223372037"}, []string{"3s"}, 3 * time.Second, true},
		{"overflow_reset_leaves_retry_after", []string{"4"}, []string{"9223372036.854775808s"}, 4 * time.Second, true},
		{"reset_129_bytes_leaves_retry_after", []string{"5"}, []string{paddedReset(126)}, 5 * time.Second, true},
		{"retry_after_129_bytes_leaves_reset", []string{strings.Repeat("9", 129)}, []string{"3s"}, 3 * time.Second, true},
		{"no_hints", nil, nil, 0, false},
		{"empty_values", []string{""}, []string{""}, 0, false},
		{"both_duplicate", []string{"7", "8"}, []string{"9s", "10s"}, 0, false},
		{"past_date_alone_is_reliable_immediate", []string{retry429TestDate(received, -time.Second)}, nil, 0, true},
		{"comma_joined_retry_after", []string{"7, 8"}, nil, 0, false},
		{"comma_joined_reset", nil, []string{"1s, 2s"}, 0, false},
		{"reset_129_bytes_alone", nil, []string{paddedReset(126)}, 0, false},
		{"whitespace_retry_after", []string{" 7"}, nil, 0, false},
		{"whitespace_reset", nil, []string{" 1s"}, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, reliable := retry429Hint(retry429TestHeader(tc.retryAfter, tc.reset), received)
			if got != tc.want || reliable != tc.reliable {
				t.Fatalf("retry429Hint = (%s,%t), want (%s,%t)", got, reliable, tc.want, tc.reliable)
			}
		})
	}

	for _, tc := range []struct {
		name  string
		value string
	}{
		{"negative", "-1"},
		{"fractional_seconds", "1.5"},
		{"text", "abc"},
		{"plus_sign", "+7"},
		{"trailing_fraction_dot", "7."},
		{"comma_multi_value", "7, 8"},
		{"empty", ""},
		{"overflow", "9223372037"},
		{"huge_integer", strings.Repeat("9", 129)},
		{"overlong_leading_zero_integer", strings.Repeat("0", 128) + "1"},
		{"trailing_space", "7 "},
		{"far_past_http_date", received.AddDate(-400, 0, 0).UTC().Format(http.TimeFormat)},
		{"far_future_http_date", received.AddDate(300, 0, 0).UTC().Format(http.TimeFormat)},
		{"non_http_date", "2026-11-13T12:00:10Z"},
	} {
		t.Run("invalid_retry_after/"+tc.name, func(t *testing.T) {
			got, reliable := retry429Hint(retry429TestHeader([]string{tc.value}, nil), received)
			if got != 0 || reliable {
				t.Fatalf("retry429Hint(%q) = (%s,%t), want unreliable zero", tc.value, got, reliable)
			}
		})
	}

	for _, tc := range []struct {
		name  string
		value string
	}{
		{"bare_number", "10"},
		{"bare_fraction", "10.5"},
		{"epoch_bare", "1720000000"},
		{"negative", "-1s"},
		{"plus_sign", "+1s"},
		{"exponent", "1e3s"},
		{"unknown_hours", "2h"},
		{"unknown_days", "1d"},
		{"unknown_micro", "1µs"},
		{"uppercase_seconds", "1S"},
		{"uppercase_millis", "1MS"},
		{"composite", "2m30s"},
		{"double_fraction", "1..5s"},
		{"leading_fraction", ".5s"},
		{"trailing_fraction_dot", "1.s"},
		{"empty_fraction", ".s"},
		{"empty_number", "s"},
		{"missing_number", "ms"},
		{"inner_space", "1 s"},
		{"nan", "NaNms"},
		{"infinity", "Infms"},
		{"bare_decimal", "1.5"},
		{"hex", "0x10s"},
		{"grouped", "1,000s"},
		{"overflow_fraction", "9223372036.854775808s"},
		{"overflow_huge", strings.Repeat("9", 64) + "m"},
	} {
		t.Run("invalid_reset/"+tc.name, func(t *testing.T) {
			got, reliable := retry429Hint(retry429TestHeader(nil, []string{tc.value}), received)
			if got != 0 || reliable {
				t.Fatalf("retry429Hint(reset=%q) = (%s,%t), want unreliable zero", tc.value, got, reliable)
			}
		})
	}
}

func TestAllocation429MonotonicBudget(t *testing.T) {
	const limit = 60 * time.Second

	t.Run("charges_accumulate_to_the_shared_cap", func(t *testing.T) {
		budget := &retry429Budget{}
		if got := budget.remaining(); got != limit {
			t.Fatalf("fresh remaining = %s, want %s", got, limit)
		}
		for i := 0; i < 3; i++ {
			budget.charge(10 * time.Second)
			if got, want := budget.remaining(), limit-time.Duration(i+1)*10*time.Second; got != want {
				t.Fatalf("remaining after charge %d = %s, want %s", i+1, got, want)
			}
		}
		budget.charge(30 * time.Second)
		if got := budget.remaining(); got != 0 {
			t.Fatalf("exhausted remaining = %s, want 0", got)
		}
		budget.charge(10 * time.Second)
		if got := budget.remaining(); got != 0 {
			t.Fatalf("over-charged remaining = %s, want 0", got)
		}
	})

	t.Run("each_budget_has_its_own_window", func(t *testing.T) {
		first := &retry429Budget{}
		first.charge(limit)
		second := &retry429Budget{}
		if got := second.remaining(); got != limit {
			t.Fatalf("fresh budget inherited another request's use: %s", got)
		}
	})

	t.Run("negative_elapsed_never_restores", func(t *testing.T) {
		budget := &retry429Budget{}
		budget.charge(20 * time.Second)
		budget.charge(-time.Hour)
		if got := budget.remaining(); got != 40*time.Second {
			t.Fatalf("negative charge changed remaining = %s, want 40s", got)
		}
		exhausted := &retry429Budget{}
		exhausted.charge(limit)
		exhausted.charge(-limit)
		if got := exhausted.remaining(); got != 0 {
			t.Fatalf("negative charge restored an exhausted budget: %s", got)
		}
	})

	t.Run("overflow_elapsed_never_restores", func(t *testing.T) {
		budget := &retry429Budget{}
		budget.charge(time.Duration(1<<63 - 1))
		if got := budget.remaining(); got != 0 {
			t.Fatalf("overflow charge remaining = %s, want 0", got)
		}
		budget.charge(-time.Second)
		if got := budget.remaining(); got != 0 {
			t.Fatalf("charge after overflow restored budget: %s", got)
		}
	})

	t.Run("remaining_is_bounded", func(t *testing.T) {
		negative := &retry429Budget{used: -time.Second}
		if got := negative.remaining(); got != limit {
			t.Fatalf("negative used remaining = %s, want bounded %s", got, limit)
		}
		over := &retry429Budget{used: 2 * limit}
		if got := over.remaining(); got != 0 {
			t.Fatalf("over-used remaining = %s, want 0", got)
		}
	})

	t.Run("wall_clock_jump_does_not_refill", func(t *testing.T) {
		budget := &retry429Budget{}
		budget.charge(15 * time.Second)
		budget.charge(15 * time.Second)
		// A wall clock rollback is not an elapsed duration. The budget only
		// consumes caller-supplied monotonic elapsed time, so a negative value
		// cannot be credited back as remaining.
		budget.charge(-time.Minute)
		if got := budget.remaining(); got != 30*time.Second {
			t.Fatalf("wall-clock rollback changed remaining = %s, want 30s", got)
		}
		budget.charge(30 * time.Second)
		if got := budget.remaining(); got != 0 {
			t.Fatalf("remaining after second window = %s, want 0", got)
		}
	})

	t.Run("http_date_uses_received_instant", func(t *testing.T) {
		received := time.Date(2026, time.November, 13, 12, 0, 0, 0, time.UTC)
		headers := retry429TestHeader([]string{retry429TestDate(received, 10*time.Second)}, nil)
		for _, tc := range []struct {
			name     string
			at       time.Time
			want     time.Duration
			reliable bool
		}{
			{"before_date", received, 10 * time.Second, true},
			{"at_date", received.Add(10 * time.Second), 0, true},
			{"after_date", received.Add(11 * time.Second), 0, true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				got, reliable := retry429Hint(headers, tc.at)
				if got != tc.want || reliable != tc.reliable {
					t.Fatalf("retry429Hint at %s = (%s,%t), want (%s,%t)", tc.at, got, reliable, tc.want, tc.reliable)
				}
			})
		}
	})
}
