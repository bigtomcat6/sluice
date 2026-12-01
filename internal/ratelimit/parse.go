package ratelimit

import (
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Parse reads the official OpenAI rate-limit headers independently. A bad
// field only makes that field unknown; it never suppresses the other fields.
func Parse(header http.Header, observedAt time.Time) Observation {
	obs := Observation{ObservedAt: observedAt}
	obs.Requests = parseWindow(header, "requests", observedAt)
	obs.Tokens = parseWindow(header, "tokens", observedAt)
	obs.ProjectTokens = parseWindow(header, "project-tokens", observedAt)
	return obs
}

func parseWindow(header http.Header, suffix string, observedAt time.Time) Window {
	var window Window
	if value, ok := singleHeaderValue(header, "x-ratelimit-limit-"+suffix); ok {
		window.Limit = parseNumber(value)
	}
	if value, ok := singleHeaderValue(header, "x-ratelimit-remaining-"+suffix); ok {
		window.Remaining = parseNumber(value)
	}
	if value, ok := singleHeaderValue(header, "x-ratelimit-reset-"+suffix); ok {
		if duration, ok := parseReset(value); ok {
			window.ResetAt = observedAt.Add(duration)
		}
	}
	return window
}

// singleHeaderValue rejects every representation Header.Get would merge: a
// repeated field, a case-variant map key, or a comma list.
func singleHeaderValue(header http.Header, name string) (string, bool) {
	var values []string
	keys := 0
	for key, field := range header {
		if strings.EqualFold(key, name) {
			keys++
			values = append(values, field...)
		}
	}
	if keys != 1 || len(values) != 1 || values[0] == "" || strings.Contains(values[0], ",") {
		return "", false
	}
	return values[0], true
}

func parseNumber(value string) Number {
	if value == "" {
		return Number{}
	}
	for i := 0; i < len(value); i++ {
		if value[i] < '0' || value[i] > '9' {
			return Number{}
		}
	}
	n, err := strconv.ParseInt(value, 10, 64)
	if err != nil {
		return Number{}
	}
	return Number{Value: n, Known: true}
}

// parseReset accepts an unsigned Go duration or the bare zero. Unit spellings
// us, µs and μs are the same unit for duplicate detection.
func parseReset(value string) (time.Duration, bool) {
	if len(value) > 128 {
		return 0, false
	}
	if value == "0" {
		return 0, true
	}
	if value == "" || value[0] == '+' || value[0] == '-' || strings.ContainsAny(value, "+-,") {
		return 0, false
	}
	seen := map[string]bool{}
	for rest := value; rest != ""; {
		digits := 0
		for digits < len(rest) && rest[digits] >= '0' && rest[digits] <= '9' {
			digits++
		}
		rest = rest[digits:]
		fraction := 0
		if strings.HasPrefix(rest, ".") {
			rest = rest[1:]
			for fraction < len(rest) && rest[fraction] >= '0' && rest[fraction] <= '9' {
				fraction++
			}
			rest = rest[fraction:]
		}
		// Go durations allow a decimal point with digits on either side only.
		if digits+fraction == 0 {
			return 0, false
		}
		unit, suffix := resetUnit(rest)
		if unit == "" || seen[unit] {
			return 0, false
		}
		seen[unit] = true
		rest = rest[suffix:]
	}
	duration, err := time.ParseDuration(value)
	if err != nil || duration < 0 {
		return 0, false
	}
	return duration, true
}

func resetUnit(value string) (unit string, size int) {
	for _, candidate := range []struct {
		unit string
		text string
	}{
		{"ns", "ns"},
		{"us", "us"},
		{"us", "µs"},
		{"us", "μs"},
		{"ms", "ms"},
		{"s", "s"},
		{"m", "m"},
		{"h", "h"},
	} {
		if strings.HasPrefix(value, candidate.text) {
			return candidate.unit, len(candidate.text)
		}
	}
	return "", 0
}
