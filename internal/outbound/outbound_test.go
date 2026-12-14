package outbound_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"

	"sluice/internal/outbound"
	"sluice/internal/outbound/outboundtest"
)

// recordedRequest is one request an upstream server received from the
// outbound transport.
type recordedRequest struct {
	header     http.Header
	protoMajor int
}

type recorder struct {
	mu  sync.Mutex
	got []recordedRequest
}

func (rec *recorder) record(r *http.Request) {
	rec.mu.Lock()
	defer rec.mu.Unlock()
	rec.got = append(rec.got, recordedRequest{header: r.Header.Clone(), protoMajor: r.ProtoMajor})
}

func (rec *recorder) snapshot() []recordedRequest {
	rec.mu.Lock()
	defer rec.mu.Unlock()
	return append([]recordedRequest(nil), rec.got...)
}

func redirectingHandler(rec *recorder) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		rec.record(r)
		if r.URL.Path == "/a" {
			w.Header().Set("Location", "/b")
			w.WriteHeader(http.StatusFound)
			return
		}
		w.WriteHeader(http.StatusOK)
	}
}

func recordingHandler(rec *recorder) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		rec.record(r)
		w.WriteHeader(http.StatusOK)
	}
}

// newWireClient starts a local server speaking the requested protocol version
// and returns a client whose transport goes through outbound.Transport, plus
// the server's base URL.
func newWireClient(t *testing.T, proto int, handler http.Handler) (*http.Client, string) {
	t.Helper()
	var client *http.Client
	var baseURL string
	if proto == 2 {
		srv := httptest.NewUnstartedServer(handler)
		srv.EnableHTTP2 = true
		srv.StartTLS()
		t.Cleanup(srv.Close)
		client, baseURL = srv.Client(), srv.URL
	} else {
		srv := httptest.NewServer(handler)
		t.Cleanup(srv.Close)
		client, baseURL = srv.Client(), srv.URL
	}
	return &http.Client{Transport: outbound.Transport(client.Transport)}, baseURL
}

func TestTransportSuppressesUserAgentOnWire(t *testing.T) {
	for _, proto := range []int{1, 2} {
		t.Run(fmt.Sprintf("http/%d", proto), func(t *testing.T) {
			rec := &recorder{}
			client, baseURL := newWireClient(t, proto, recordingHandler(rec))
			req, err := http.NewRequest(http.MethodGet, baseURL+"/target", nil)
			if err != nil {
				t.Fatal(err)
			}
			resp, err := client.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			requests := rec.snapshot()
			if len(requests) != 1 {
				t.Fatalf("server received %d requests, want 1", len(requests))
			}
			if got := requests[0].header.Values("User-Agent"); len(got) != 0 {
				t.Errorf("server received User-Agent %q, want none", got)
			}
			if requests[0].protoMajor != proto {
				t.Errorf("request used HTTP/%d, want HTTP/%d", requests[0].protoMajor, proto)
			}
			outboundtest.AssertNoRouterIdentity(t, requests[0].header)
		})
	}
}

func TestTransportForwardsNeutralClientUserAgentOnWire(t *testing.T) {
	const want = "http-client/1.0"
	for _, proto := range []int{1, 2} {
		t.Run(fmt.Sprintf("http/%d", proto), func(t *testing.T) {
			rec := &recorder{}
			client, baseURL := newWireClient(t, proto, recordingHandler(rec))
			ctx := outbound.WithClientUserAgent(context.Background(), http.Header{"User-Agent": {want}})
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/target", nil)
			if err != nil {
				t.Fatal(err)
			}
			resp, err := client.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			requests := rec.snapshot()
			if len(requests) != 1 {
				t.Fatalf("server received %d requests, want 1", len(requests))
			}
			if got := requests[0].header.Values("User-Agent"); !reflect.DeepEqual(got, []string{want}) {
				t.Errorf("server received User-Agent %q, want [%q]", got, want)
			}
			if requests[0].protoMajor != proto {
				t.Errorf("request used HTTP/%d, want HTTP/%d", requests[0].protoMajor, proto)
			}
		})
	}
}

// TestTransportUserAgentEgressPolicy pins the vendor egress allowlist: only the
// exact neutral inbound User-Agent may travel; a printable product, a variant,
// an explicit or configured header, and a blank all become the canonical blank.
func TestTransportUserAgentEgressPolicy(t *testing.T) {
	const neutral = "http-client/1.0"
	cases := []struct {
		name     string
		inbound  string
		explicit http.Header
		want     []string
	}{
		{name: "neutral inbound", inbound: neutral, want: []string{neutral}},
		{name: "identifying product", inbound: "opencode/2.2.5"},
		{name: "identifying product with platform", inbound: "opencode/2.2.5 ai-sdk/3"},
		{name: "case variant", inbound: "HTTP-CLIENT/1.0"},
		{name: "version variant", inbound: "http-client/1.1"},
		{name: "surrounding whitespace", inbound: " http-client/1.0 "},
		{name: "go default", inbound: "Go-http-client/1.1"},
		{name: "blank inbound", inbound: ""},
		{name: "explicit product without inbound", explicit: http.Header{"User-Agent": {"custom/1"}}},
		{name: "explicit neutral without inbound", explicit: http.Header{"User-Agent": {neutral}}},
		{name: "explicit product cannot override neutral inbound", inbound: neutral, explicit: http.Header{"User-Agent": {"custom/1"}}, want: []string{neutral}},
		{name: "non-canonical product without inbound", explicit: http.Header{"user-agent": {"custom/1"}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := &recorder{}
			client, baseURL := newWireClient(t, 1, recordingHandler(rec))
			ctx := context.Background()
			if tc.inbound != "" {
				ctx = outbound.WithClientUserAgent(ctx, http.Header{"User-Agent": {tc.inbound}})
			}
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/target", nil)
			if err != nil {
				t.Fatal(err)
			}
			for name, values := range tc.explicit {
				req.Header[name] = append([]string(nil), values...)
			}
			resp, err := client.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			requests := rec.snapshot()
			if len(requests) != 1 {
				t.Fatalf("server received %d requests, want 1", len(requests))
			}
			if got := requests[0].header.Values("User-Agent"); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("server received User-Agent %q, want %q", got, tc.want)
			}
			outboundtest.AssertNoRouterIdentity(t, requests[0].header)
		})
	}
}

func TestTransportStripsSluiceHeaders(t *testing.T) {
	rec := &recorder{}
	client, baseURL := newWireClient(t, 1, recordingHandler(rec))
	req, err := http.NewRequest(http.MethodGet, baseURL+"/target", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header["X-ModelRouter-Client"] = []string{"opencode"}
	req.Header["x-modelrouter-profile"] = []string{"oss"}
	req.Header["X-MODELROUTER-ANY"] = []string{"yes"}
	req.Header.Set("X-Opencode-Session", "synthetic-session")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	requests := rec.snapshot()
	if len(requests) != 1 {
		t.Fatalf("server received %d requests, want 1", len(requests))
	}
	header := requests[0].header
	for _, name := range []string{"X-Modelrouter-Client", "X-Modelrouter-Profile", "X-Modelrouter-Any"} {
		if values, ok := header[http.CanonicalHeaderKey(name)]; ok {
			t.Errorf("server received header %s: %q, want none", name, values)
		}
	}
	if got := header.Get("X-Opencode-Session"); got != "synthetic-session" {
		t.Errorf("server received X-Opencode-Session %q, want synthetic-session", got)
	}
}

func TestTransportCanonicalizesUserAgentKey(t *testing.T) {
	// A non-canonically spelled key must not smuggle a product value or make
	// net/http add its default alongside the policy value.
	const neutral = "http-client/1.0"
	for _, tc := range []struct {
		name    string
		inbound string
		want    []string
	}{
		{name: "neutral inbound", inbound: neutral, want: []string{neutral}},
		{name: "no inbound"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := &recorder{}
			client, baseURL := newWireClient(t, 1, recordingHandler(rec))
			ctx := context.Background()
			if tc.inbound != "" {
				ctx = outbound.WithClientUserAgent(ctx, http.Header{"User-Agent": {tc.inbound}})
			}
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/target", nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header["user-agent"] = []string{"x/1"}
			resp, err := client.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			requests := rec.snapshot()
			if len(requests) != 1 {
				t.Fatalf("server received %d requests, want 1", len(requests))
			}
			if got := requests[0].header.Values("User-Agent"); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("server received User-Agent %q, want %q", got, tc.want)
			}
			outboundtest.AssertNoRouterIdentity(t, requests[0].header)
		})
	}
}

func TestTransportFollowsRedirectWithoutIdentity(t *testing.T) {
	rec := &recorder{}
	client, baseURL := newWireClient(t, 1, redirectingHandler(rec))
	req, err := http.NewRequest(http.MethodGet, baseURL+"/a", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	requests := rec.snapshot()
	if len(requests) != 2 {
		t.Fatalf("server received %d requests, want 2 (redirect hop and target)", len(requests))
	}
	for i, request := range requests {
		if got := request.header.Values("User-Agent"); len(got) != 0 {
			t.Errorf("hop %d sent User-Agent %q, want none", i, got)
		}
		outboundtest.AssertNoRouterIdentity(t, request.header)
	}
}

type capturingRoundTripper struct {
	got *http.Request
}

func (c *capturingRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) {
	c.got = r
	return &http.Response{
		StatusCode: http.StatusOK,
		Status:     "200 OK",
		Header:     http.Header{},
		Body:       http.NoBody,
		Request:    r,
	}, nil
}

func TestTransportDoesNotMutateRequest(t *testing.T) {
	base := &capturingRoundTripper{}
	req, err := http.NewRequest(http.MethodGet, "http://example.invalid/target", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-ModelRouter-Client", "opencode")
	resp, err := outbound.Transport(base).RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if base.got == req {
		t.Errorf("wrapper passed the original request to the base transport instead of a clone")
	}
	if got := req.Header.Get("X-ModelRouter-Client"); got != "opencode" {
		t.Errorf("original request lost X-ModelRouter-Client, got %q", got)
	}
	if _, ok := req.Header["User-Agent"]; ok {
		t.Errorf("wrapper added a User-Agent key to the original request")
	}
	outboundtest.AssertBlankUserAgent(t, base.got.Header)
}

func TestTransportIsIdempotent(t *testing.T) {
	wrapped := outbound.Transport(&capturingRoundTripper{})
	if again := outbound.Transport(wrapped); again != wrapped {
		t.Errorf("Transport(wrapped) returned a new wrapper %p instead of the wrapped value %p", again, wrapped)
	}
	if Transport := outbound.Transport(nil); Transport == nil {
		t.Errorf("Transport(nil) returned nil, want the default transport wrapped")
	}
}

func TestUnwrapReturnsWrappedBase(t *testing.T) {
	base := &capturingRoundTripper{}
	if got := outbound.Unwrap(outbound.Transport(base)); got != http.RoundTripper(base) {
		t.Errorf("Unwrap(Transport(base)) = %p, want the base %p", got, base)
	}
	if got := outbound.Unwrap(base); got != http.RoundTripper(base) {
		t.Errorf("Unwrap(base) = %p, want the unwrapped value unchanged %p", got, base)
	}
}

// A request built by hand may carry a nil Header. The wrapper must still send
// it without identity instead of panicking on the nil map.
func TestTransportAcceptsNilHeader(t *testing.T) {
	base := &capturingRoundTripper{}
	req, err := http.NewRequest(http.MethodGet, "http://example.invalid/target", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header = nil
	resp, err := outbound.Transport(base).RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	outboundtest.AssertBlankUserAgent(t, base.got.Header)
	if req.Header != nil {
		t.Errorf("wrapper gave the original request a header map")
	}
}

func TestWithClientUserAgentValidation(t *testing.T) {
	cases := []struct {
		name   string
		header http.Header
		want   string
	}{
		{"single value", http.Header{"User-Agent": {"a"}}, "a"},
		{"identifying product", http.Header{"User-Agent": {"opencode/2.2.5 ai-sdk/3"}}, "opencode/2.2.5 ai-sdk/3"},
		{"max length", http.Header{"User-Agent": {strings.Repeat("a", 256)}}, strings.Repeat("a", 256)},
		{"missing", http.Header{}, ""},
		{"empty", http.Header{"User-Agent": {""}}, ""},
		{"too long", http.Header{"User-Agent": {strings.Repeat("a", 257)}}, ""},
		{"tab", http.Header{"User-Agent": {"a\tb"}}, ""},
		{"del", http.Header{"User-Agent": {"a\x7f"}}, ""},
		{"non-ascii", http.Header{"User-Agent": {"opencode ü"}}, ""},
		{"multiple values", http.Header{"User-Agent": {"a", "b"}}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := outbound.WithClientUserAgent(context.Background(), tc.header)
			if got := outbound.ClientUserAgent(ctx); got != tc.want {
				t.Errorf("ClientUserAgent() = %q, want %q", got, tc.want)
			}
		})
	}
}
