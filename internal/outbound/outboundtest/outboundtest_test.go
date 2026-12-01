package outboundtest

import (
	"fmt"
	"net/http"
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
