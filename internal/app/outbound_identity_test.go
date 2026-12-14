package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"sluice/internal/configured"
	"sluice/internal/outbound/outboundtest"
	"sluice/internal/upstream"
)

func TestDispatchForwardsClientUserAgent(t *testing.T) {
	const neutral = "http-client/1.0"
	var got http.Header
	d, _, q, _ := hotHarness(t, seams{roundTrip: hotRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		got = r.Header.Clone()
		return hotResponse(200, hotOK), nil
	})})
	w := httptest.NewRecorder()
	err := d.DispatchRequest(context.Background(), w, hotRC, http.Header{"X-Session-Id": {"synthetic-session"}, "User-Agent": {neutral}}, hotBody)
	hotShutdown(t, q, false)
	if err != nil || w.Code != 200 {
		t.Fatalf("dispatch failed: %d %v", w.Code, err)
	}
	if ua := got.Values("User-Agent"); !reflect.DeepEqual(ua, []string{neutral}) {
		t.Fatalf("upstream received User-Agent %q, want [%q]", ua, neutral)
	}
	outboundtest.AssertNoRouterIdentity(t, got)
}

func TestDispatchSuppressesIdentifyingClientUserAgent(t *testing.T) {
	var got http.Header
	d, _, q, _ := hotHarness(t, seams{roundTrip: hotRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		got = r.Header.Clone()
		return hotResponse(200, hotOK), nil
	})})
	w := httptest.NewRecorder()
	err := d.DispatchRequest(context.Background(), w, hotRC, http.Header{"X-Session-Id": {"synthetic-session"}, "User-Agent": {"opencode/2.2.5 ai-sdk/3"}}, hotBody)
	hotShutdown(t, q, false)
	if err != nil || w.Code != 200 {
		t.Fatalf("dispatch failed: %d %v", w.Code, err)
	}
	outboundtest.AssertBlankUserAgent(t, got)
	outboundtest.AssertNoRouterIdentity(t, got)
}

func TestDispatchDropsInvalidClientUserAgent(t *testing.T) {
	for _, tc := range []struct {
		name      string
		userAgent []string
		present   bool
	}{
		{"control byte", []string{"opencode\x01"}, true},
		{"too long", []string{strings.Repeat("a", 257)}, true},
		{"non-ascii", []string{"opencode ü"}, true},
		{"multiple values", []string{"a", "b"}, true},
		{"absent", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got http.Header
			d, _, q, _ := hotHarness(t, seams{roundTrip: hotRoundTripFunc(func(r *http.Request) (*http.Response, error) {
				got = r.Header.Clone()
				return hotResponse(200, hotOK), nil
			})})
			header := http.Header{"X-Session-Id": {"synthetic-session"}}
			if tc.present {
				header["User-Agent"] = tc.userAgent
			}
			w := httptest.NewRecorder()
			err := d.DispatchRequest(context.Background(), w, hotRC, header, hotBody)
			hotShutdown(t, q, false)
			if err != nil || w.Code != 200 {
				t.Fatalf("dispatch failed: %d %v", w.Code, err)
			}
			outboundtest.AssertBlankUserAgent(t, got)
			outboundtest.AssertNoRouterIdentity(t, got)
		})
	}
}

// A prepared request from any seam is rebuilt at the common dispatch boundary.
// The target keeps descriptor media, auth and fixed headers plus the selected
// preset's fixed compatibility option; injected credentials, sessions and
// forwarding metadata cannot reach the vendor.
func TestPrepareBodyRebuildsTrustedHeaderAllowlist(t *testing.T) {
	var got http.Header
	d, _, q, _ := hotHarness(t, seams{
		prepare: func(route configured.Route, body json.RawMessage, stream bool, key, hmac string) (upstream.PreparedRequest, error) {
			prepared, err := upstream.PrepareNativeRequest(route, body, stream, key, hmac)
			if err != nil {
				return prepared, err
			}
			prepared.Header.Set("Authorization", "Bearer injected-override")
			prepared.Header.Set("Cookie", "private=1")
			prepared.Header.Set("Origin", "https://client.invalid")
			prepared.Header.Set("X-Forwarded-For", "203.0.113.9")
			prepared.Header.Set("X-Opencode-Session", "session-canary")
			prepared.Header.Set("X-Rpc-Request-Id", "rpc-canary")
			prepared.Header.Set("X-ModelRouter-Client", "opencode")
			return prepared, nil
		},
		roundTrip: hotRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			got = r.Header.Clone()
			return hotResponse(200, hotOK), nil
		}),
	})
	w := httptest.NewRecorder()
	err := d.DispatchRequest(context.Background(), w, hotRC, http.Header{"X-Session-Id": {"synthetic-session"}}, hotBody)
	hotShutdown(t, q, false)
	if err != nil || w.Code != 200 {
		t.Fatalf("dispatch failed: %d %v", w.Code, err)
	}
	if auth := got.Get("Authorization"); auth != "Bearer synthetic-key" {
		t.Fatalf("target auth was rebuilt from the seam: %q", auth)
	}
	for _, name := range []string{"Cookie", "Origin", "X-Forwarded-For", "X-Opencode-Session", "X-Rpc-Request-Id", "X-ModelRouter-Client"} {
		if values, exists := got[http.CanonicalHeaderKey(name)]; exists {
			t.Fatalf("injected local header %s reached the vendor: %v", name, values)
		}
	}
	outboundtest.AssertNoRouterIdentity(t, got)
}

// The standalone doctor has the same egress allowlist even though it constructs
// its own HTTP client outside dispatch.
func TestDoctorProbeRebuildsTrustedHeaderAllowlist(t *testing.T) {
	var got http.Header
	deps := cliDeps{probeTransport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		got = r.Header.Clone()
		return hotResponse(200, `{"ok":true}`), nil
	})}
	route := configured.Route{
		API: "openai-compatible", BaseURL: "https://vendor-a.example.invalid/v1", UpstreamModel: "wire-model",
		TemplateID: "openscale",
		Headers: map[string]string{
			"X-Wait-For-Slot":      "true",
			"X-Static":             "keep",
			"Authorization":        "Bearer configured-override",
			"Cookie":               "private=1",
			"X-Forwarded-For":      "203.0.113.9",
			"x-session-id":         "session-canary",
			"X-ModelRouter-Client": "opencode",
		},
	}
	if err := probeRoute(context.Background(), deps, route, "synthetic-doctor-key"); err != nil {
		t.Fatalf("probeRoute: %v", err)
	}
	if auth := got.Get("Authorization"); auth != "Bearer synthetic-doctor-key" {
		t.Fatalf("doctor target auth = %q", auth)
	}
	if got.Get("X-Wait-For-Slot") != "false" {
		t.Fatalf("recognized preset header was dropped: %v", got)
	}
	for _, name := range []string{"X-Static", "Cookie", "X-Forwarded-For", "x-session-id", "X-ModelRouter-Client"} {
		if values, exists := got[http.CanonicalHeaderKey(name)]; exists {
			t.Fatalf("doctor local header %s reached the vendor: %v", name, values)
		}
	}
	outboundtest.AssertVendorWire(t, outboundtest.WireRequest{Header: got})
}

func TestFailoverAttemptsShareClientUserAgent(t *testing.T) {
	const neutral = "http-client/1.0"
	var attempts []http.Header
	rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		attempts = append(attempts, r.Header.Clone())
		if len(attempts) == 1 {
			return hotResponse(429, `{"error":"x"}`), nil
		}
		return hotResponse(200, hotOK), nil
	})
	d, _ := failoverDispatcher(t, true, rt)
	raw := json.RawMessage(`{"model":"build","messages":[{"role":"user","content":"FAILOVER_PRIVATE_PROMPT"}],"stream":false}`)
	w := httptest.NewRecorder()
	err := d.DispatchRequest(context.Background(), w, configured.RequestContext{Resource: "chat"}, http.Header{"X-Session-Id": {"synthetic-failover-session"}, "User-Agent": {neutral}}, raw)
	if err != nil || w.Code != 200 {
		t.Fatalf("failover dispatch failed: %d %v", w.Code, err)
	}
	if len(attempts) != 2 {
		t.Fatalf("expected two attempts, got %d", len(attempts))
	}
	for i, header := range attempts {
		if ua := header.Values("User-Agent"); !reflect.DeepEqual(ua, []string{neutral}) {
			t.Fatalf("attempt %d received User-Agent %q, want [%q]", i, ua, neutral)
		}
		outboundtest.AssertNoRouterIdentity(t, header)
	}
}
