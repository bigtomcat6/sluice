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
)

func TestDispatchForwardsClientUserAgent(t *testing.T) {
	var got http.Header
	d, _, q, _ := hotHarness(t, seams{roundTrip: hotRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		got = r.Header.Clone()
		return hotResponse(200, hotOK), nil
	})})
	w := httptest.NewRecorder()
	err := d.DispatchRequest(context.Background(), w, hotRC, http.Header{"X-Session-Id": {"synthetic-session"}, "User-Agent": {"opencode/2.2.5"}}, hotBody)
	hotShutdown(t, q, false)
	if err != nil || w.Code != 200 {
		t.Fatalf("dispatch failed: %d %v", w.Code, err)
	}
	if ua := got.Values("User-Agent"); !reflect.DeepEqual(ua, []string{"opencode/2.2.5"}) {
		t.Fatalf("upstream received User-Agent %q, want [opencode/2.2.5]", ua)
	}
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

func TestFailoverAttemptsShareClientUserAgent(t *testing.T) {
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
	err := d.DispatchRequest(context.Background(), w, configured.RequestContext{Resource: "chat"}, http.Header{"X-Session-Id": {"synthetic-failover-session"}, "User-Agent": {"opencode/2.2.5"}}, raw)
	if err != nil || w.Code != 200 {
		t.Fatalf("failover dispatch failed: %d %v", w.Code, err)
	}
	if len(attempts) != 2 {
		t.Fatalf("expected two attempts, got %d", len(attempts))
	}
	for i, header := range attempts {
		if ua := header.Values("User-Agent"); !reflect.DeepEqual(ua, []string{"opencode/2.2.5"}) {
			t.Fatalf("attempt %d received User-Agent %q, want [opencode/2.2.5]", i, ua)
		}
		outboundtest.AssertNoRouterIdentity(t, header)
	}
}
