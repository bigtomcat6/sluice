package ratelimit

import (
	"net/http"
	"testing"
	"time"
)

func TestRateLimitParseHeaders(t *testing.T) {
	observed := time.Date(2026, 11, 14, 10, 30, 0, 0, time.UTC)
	t.Run("windows", func(t *testing.T) {
		obs := Parse(http.Header{
			"x-ratelimit-limit-requests":           {"1000"},
			"X-RateLimit-Remaining-Requests":       {"0"},
			"x-ratelimit-reset-requests":           {"1s"},
			"x-ratelimit-limit-tokens":             {"200000"},
			"X-RATELIMIT-REMAINING-TOKENS":         {"150000"},
			"x-ratelimit-reset-tokens":             {"6m0s"},
			"x-ratelimit-limit-project-tokens":     {"300000"},
			"x-ratelimit-remaining-project-tokens": {"299999"},
			"x-ratelimit-reset-project-tokens":     {"1s6ms"},
		}, observed)
		if !obs.ObservedAt.Equal(observed) {
			t.Fatalf("observed at = %v", obs.ObservedAt)
		}
		assertWindow(t, "requests", obs.Requests, 1000, true, 0, true, observed.Add(time.Second))
		assertWindow(t, "tokens", obs.Tokens, 200000, true, 150000, true, observed.Add(6*time.Minute))
		assertWindow(t, "project tokens", obs.ProjectTokens, 300000, true, 299999, true, observed.Add(time.Second+6*time.Millisecond))
	})
	t.Run("zero reset", func(t *testing.T) {
		obs := Parse(http.Header{
			"x-ratelimit-limit-requests":     {"0"},
			"x-ratelimit-remaining-requests": {"0"},
			"x-ratelimit-reset-requests":     {"0"},
		}, observed)
		assertWindow(t, "requests", obs.Requests, 0, true, 0, true, observed)
	})
	t.Run("fractional duration one-sided", func(t *testing.T) {
		obs := Parse(http.Header{
			"x-ratelimit-reset-requests": {".5s"},
			"x-ratelimit-reset-tokens":   {"5.s"},
		}, observed)
		if !obs.Requests.ResetAt.Equal(observed.Add(500 * time.Millisecond)) {
			t.Fatalf("leading-dot reset = %v", obs.Requests.ResetAt)
		}
		if !obs.Tokens.ResetAt.Equal(observed.Add(5 * time.Second)) {
			t.Fatalf("trailing-dot reset = %v", obs.Tokens.ResetAt)
		}
	})
}

func TestRateLimitParseInvalid(t *testing.T) {
	observed := time.Date(2026, 11, 14, 10, 30, 0, 0, time.UTC)
	for _, tc := range []struct {
		name   string
		header http.Header
		window func(Observation) Window
	}{
		{"missing", http.Header{}, func(o Observation) Window { return o.Requests }},
		{"multi value", http.Header{"x-ratelimit-limit-requests": {"10", "20"}}, func(o Observation) Window { return o.Requests }},
		{"case duplicate", http.Header{"X-RateLimit-Limit-Requests": {"10"}, "x-ratelimit-limit-requests": {"20"}}, func(o Observation) Window { return o.Requests }},
		{"case duplicate empty", http.Header{"X-RateLimit-Limit-Requests": {"10"}, "x-ratelimit-limit-requests": nil}, func(o Observation) Window { return o.Requests }},
		{"comma list", http.Header{"x-ratelimit-limit-requests": {"10,20"}}, func(o Observation) Window { return o.Requests }},
		{"negative", http.Header{"x-ratelimit-remaining-requests": {"-1"}}, func(o Observation) Window { return o.Requests }},
		{"plus", http.Header{"x-ratelimit-remaining-requests": {"+1"}}, func(o Observation) Window { return o.Requests }},
		{"decimal", http.Header{"x-ratelimit-remaining-requests": {"1.5"}}, func(o Observation) Window { return o.Requests }},
		{"exponent", http.Header{"x-ratelimit-remaining-requests": {"1e3"}}, func(o Observation) Window { return o.Requests }},
		{"overflow", http.Header{"x-ratelimit-limit-requests": {"9223372036854775808"}}, func(o Observation) Window { return o.Requests }},
		{"reset negative", http.Header{"x-ratelimit-reset-tokens": {"-1s"}}, func(o Observation) Window { return o.Tokens }},
		{"reset plus", http.Header{"x-ratelimit-reset-tokens": {"+1s"}}, func(o Observation) Window { return o.Tokens }},
		{"reset overflow", http.Header{"x-ratelimit-reset-tokens": {"2562048h"}}, func(o Observation) Window { return o.Tokens }},
		{"reset fraction without digits", http.Header{"x-ratelimit-reset-tokens": {".s"}}, func(o Observation) Window { return o.Tokens }},
		{"reset repeated unit", http.Header{"x-ratelimit-reset-tokens": {"1s1s"}}, func(o Observation) Window { return o.Tokens }},
		{"reset equivalent unit repeat", http.Header{"x-ratelimit-reset-tokens": {"1us1µs"}}, func(o Observation) Window { return o.Tokens }},
		{"reset comma", http.Header{"x-ratelimit-reset-tokens": {"1s,2s"}}, func(o Observation) Window { return o.Tokens }},
		{"reset multi value", http.Header{"x-ratelimit-reset-tokens": {"1s", "2s"}}, func(o Observation) Window { return o.Tokens }},
		{"reset too long", http.Header{"x-ratelimit-reset-tokens": {string(make([]byte, 129))}}, func(o Observation) Window { return o.Tokens }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			window := tc.window(Parse(tc.header, observed))
			if window.Limit.Known || window.Remaining.Known || !window.ResetAt.IsZero() {
				t.Fatalf("invalid header produced a window: %+v", window)
			}
		})
	}
}

func TestRateLimitParseFailureIsPerField(t *testing.T) {
	observed := time.Date(2026, 11, 14, 10, 30, 0, 0, time.UTC)
	obs := Parse(http.Header{
		"x-ratelimit-limit-requests":     {"not-a-number"},
		"x-ratelimit-remaining-requests": {"2"},
		"x-ratelimit-reset-requests":     {"1s"},
		"x-ratelimit-limit-tokens":       {"9"},
		"x-ratelimit-remaining-tokens":   {"8"},
		"x-ratelimit-reset-tokens":       {"bad"},
	}, observed)
	assertWindow(t, "requests", obs.Requests, 0, false, 2, true, observed.Add(time.Second))
	assertWindow(t, "tokens", obs.Tokens, 9, true, 8, true, time.Time{})
}

func assertWindow(t *testing.T, name string, got Window, limit int64, limitKnown bool, remaining int64, remainingKnown bool, resetAt time.Time) {
	t.Helper()
	if got.Limit.Value != limit || got.Limit.Known != limitKnown || got.Remaining.Value != remaining || got.Remaining.Known != remainingKnown || !got.ResetAt.Equal(resetAt) {
		t.Fatalf("%s window = %+v, want limit=%d/%v remaining=%d/%v reset=%v", name, got, limit, limitKnown, remaining, remainingKnown, resetAt)
	}
}
