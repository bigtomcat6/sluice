// Package outboundtest provides assertions for verifying that HTTP requests
// leaving the router carry no Sluice identity. Test doubles that stand in
// for upstream servers call these on the received request headers.
package outboundtest

import (
	"net/http"
	"strings"
	"testing"
)

// bannedSubstrings are matched case-insensitively against header names and
// values: no request may carry or mention a router identity.
var bannedSubstrings = []string{"sluice", "local-llm-router", "sluice", "go-http-client"}

// AssertNoRouterIdentity reports via t.Errorf when h contains a header whose
// name starts with X-ModelRouter- (case-insensitive) or whose name or value
// contains a router identity substring. It never calls t.Fatal, so it is safe
// to call from goroutines other than the test's.
func AssertNoRouterIdentity(t testing.TB, h http.Header) {
	t.Helper()
	for name, values := range h {
		lower := strings.ToLower(name)
		if strings.HasPrefix(lower, "x-modelrouter-") {
			t.Errorf("header %s is a router identity header; outbound requests must not carry it", name)
			continue
		}
		if containsAny(lower) {
			t.Errorf("header name %s mentions the router identity", name)
			continue
		}
		for _, value := range values {
			if containsAny(strings.ToLower(value)) {
				t.Errorf("header %s value %q mentions the router identity", name, value)
			}
		}
	}
}

// AssertBlankUserAgent reports via t.Errorf unless h sends User-Agent as
// exactly one empty value, which keeps net/http from adding a default agent.
// It never calls t.Fatal, so it is safe to call from goroutines other than the
// test's.
func AssertBlankUserAgent(t testing.TB, h http.Header) {
	t.Helper()
	values, ok := h["User-Agent"]
	if !ok || len(values) != 1 || values[0] != "" {
		t.Errorf("User-Agent must be exactly one empty value, got %#v", values)
	}
}

func containsAny(lower string) bool {
	for _, banned := range bannedSubstrings {
		if strings.Contains(lower, banned) {
			return true
		}
	}
	return false
}
