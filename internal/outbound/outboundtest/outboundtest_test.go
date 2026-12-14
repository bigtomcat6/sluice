package outboundtest

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// fakeTB records Errorf messages without failing a real test, so assertions
// can be exercised directly.
type fakeTB struct {
	testing.TB
	messages []string
}

func (f *fakeTB) Helper() {}

func (f *fakeTB) Errorf(format string, args ...any) {
	f.messages = append(f.messages, fmt.Sprintf(format, args...))
}

func TestAssertNoRouterIdentity(t *testing.T) {
	cases := []struct {
		name      string
		header    http.Header
		wantCount int
	}{
		{
			name:      "sluice header name",
			header:    http.Header{"X-Modelrouter-Profile": {"oss"}},
			wantCount: 1,
		},
		{
			name:      "go-http-client value",
			header:    http.Header{"X-Upstream": {"Go-http-client/1.1"}},
			wantCount: 1,
		},
		{
			// Concatenated so identity-scanning greps stay clean; the runtime
			// values are the exact banned agents this assertion must catch.
			name:      "sluice value",
			header:    http.Header{"User-Agent": {"sluice" + "/0.1"}},
			wantCount: 1,
		},
		{
			// The retired name stays banned so an old build or stored config
			// cannot leak it upstream.
			name:      "retired product value",
			header:    http.Header{"User-Agent": {"local-llm-router" + "/0.1"}},
			wantCount: 1,
		},
		{
			name:      "clean header",
			header:    http.Header{"Content-Type": {"application/json"}, "Accept": {"application/json"}},
			wantCount: 0,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake := &fakeTB{}
			AssertNoRouterIdentity(fake, tc.header)
			if len(fake.messages) != tc.wantCount {
				t.Errorf("AssertNoRouterIdentity reported %d times (%v), want %d", len(fake.messages), fake.messages, tc.wantCount)
			}
		})
	}
}

func TestAssertBlankUserAgent(t *testing.T) {
	cases := []struct {
		name      string
		header    http.Header
		wantCount int
	}{
		{name: "missing key", header: http.Header{}, wantCount: 1},
		{name: "real value", header: http.Header{"User-Agent": {"x"}}, wantCount: 1},
		{name: "two empty values", header: http.Header{"User-Agent": {"", ""}}, wantCount: 1},
		{name: "single empty value", header: http.Header{"User-Agent": {""}}, wantCount: 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake := &fakeTB{}
			AssertBlankUserAgent(fake, tc.header)
			if len(fake.messages) != tc.wantCount {
				t.Errorf("AssertBlankUserAgent reported %d times (%v), want %d", len(fake.messages), fake.messages, tc.wantCount)
			}
		})
	}
}

func TestCaptureWirePreservesBody(t *testing.T) {
	req, err := http.NewRequest(http.MethodPost, "https://vendor.invalid/v1/chat/completions", strings.NewReader(`{"model":"wire-model"}`))
	if err != nil {
		t.Fatal(err)
	}
	wire := CaptureWire(t, req)
	if wire.Method != http.MethodPost || wire.URL != "https://vendor.invalid/v1/chat/completions" {
		t.Fatalf("capture metadata = %s %s", wire.Method, wire.URL)
	}
	if string(wire.Body) != `{"model":"wire-model"}` {
		t.Fatalf("captured body = %q", wire.Body)
	}
	restored, err := io.ReadAll(req.Body)
	if err != nil || string(restored) != `{"model":"wire-model"}` {
		t.Fatalf("restored body = %q err=%v", restored, err)
	}
}

func TestCaptureWireReconstructsReceivedURL(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		wire := CaptureWire(t, r)
		want := "http://" + r.Host + "/v1/models?limit=2"
		if wire.URL != want {
			t.Errorf("received URL = %q, want %q", wire.URL, want)
		}
		_, _ = io.WriteString(w, "ok")
	}))
	t.Cleanup(srv.Close)
	resp, err := srv.Client().Get(srv.URL + "/v1/models?limit=2")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
}

func TestAssertVendorWire(t *testing.T) {
	clean := http.Header{"User-Agent": {""}, "Accept": {"application/json"}}
	forwarded := http.Header{"User-Agent": {"opencode/2.2.5"}}
	protocol := []string{"Accept", "Authorization", "Content-Type", "User-Agent"}
	cases := []struct {
		name    string
		wire    WireRequest
		options []WireOptions
		want    bool
	}{
		{name: "blank user agent", wire: WireRequest{Header: clean}},
		{name: "receiver blank user agent absent", wire: WireRequest{Header: http.Header{"Accept": {"application/json"}}}, options: []WireOptions{{AtReceiver: true}}},
		{name: "receiver blank user agent empty", wire: WireRequest{Header: clean}, options: []WireOptions{{AtReceiver: true}}},
		{name: "receiver default go agent", wire: WireRequest{Header: http.Header{"User-Agent": {"Go-http-client/1.1"}}}, options: []WireOptions{{AtReceiver: true}}, want: true},
		{name: "trusted forwarded user agent", wire: WireRequest{Header: forwarded}, options: []WireOptions{{InboundUserAgent: "opencode/2.2.5"}}},
		{name: "any user agent", wire: WireRequest{Header: forwarded}, options: []WireOptions{{AcceptAnyUserAgent: true}}},
		{name: "missing user agent", wire: WireRequest{Header: http.Header{"Accept": {"application/json"}}}, want: true},
		{name: "default go agent", wire: WireRequest{Header: http.Header{"User-Agent": {"Go-http-client/1.1"}}}, want: true},
		{name: "synthesized product agent", wire: WireRequest{Header: http.Header{"User-Agent": {"Router/" + "0.1"}}}, want: true},
		{name: "session header", wire: WireRequest{Header: http.Header{"User-Agent": {""}, "X-Opencode-Session": {"canary"}}}, want: true},
		{name: "session id spelling", wire: WireRequest{Header: http.Header{"User-Agent": {""}, "X-Opencode-Session-Id": {"canary"}}}, want: true},
		{name: "origin", wire: WireRequest{Header: http.Header{"User-Agent": {""}, "Origin": {"https://client.invalid"}}}, want: true},
		{name: "forwarded", wire: WireRequest{Header: http.Header{"User-Agent": {""}, "X-Forwarded-For": {"192.0.2.10"}}}, want: true},
		{name: "body identity", wire: WireRequest{Header: clean, Body: []byte(`{"product":"sluice"}`)}, want: true},
		{
			name:    "protocol allowlist accepts listed headers",
			wire:    WireRequest{Header: http.Header{"User-Agent": {""}, "Accept": {"application/json"}, "Authorization": {"Bearer synthetic"}}},
			options: []WireOptions{{AllowedHeaders: protocol}},
		},
		{
			name:    "protocol allowlist accepts case-insensitive spelling",
			wire:    WireRequest{Header: http.Header{"User-Agent": {""}, "content-type": {"application/json"}}},
			options: []WireOptions{{AllowedHeaders: protocol}},
		},
		{
			name:    "protocol allowlist rejects arbitrary first-hop header",
			wire:    WireRequest{Header: http.Header{"User-Agent": {""}, "X-Synthetic-First-Hop": {"canary"}}},
			options: []WireOptions{{AllowedHeaders: protocol}},
			want:    true,
		},
		{
			name:    "protocol allowlist rejects unknown name with no banned prefix",
			wire:    WireRequest{Header: http.Header{"User-Agent": {""}, "X-Observation-Channel": {"canary"}}},
			options: []WireOptions{{AllowedHeaders: protocol}},
			want:    true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake := &fakeTB{}
			AssertVendorWire(fake, tc.wire, tc.options...)
			if got := len(fake.messages) > 0; got != tc.want {
				t.Fatalf("AssertVendorWire reported %v, want reported=%t", fake.messages, tc.want)
			}
		})
	}
}
