package modelcatalog

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"sluice/internal/lifecycle"
	"sluice/internal/outbound/outboundtest"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func reply(raw string) *http.Response {
	return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(raw))}
}
func TestCatalogSameHostRedirectFollowed(t *testing.T) {
	var calls, auths []string
	s := NewService(Dependencies{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls, auths = append(calls, r.URL.String()), append(auths, r.Header.Get("Authorization"))
		outboundtest.AssertBlankUserAgent(t, r.Header)
		outboundtest.AssertNoRouterIdentity(t, r.Header)
		switch r.URL.String() {
		case "https://p.invalid/v1/models":
			return &http.Response{StatusCode: 307, Header: http.Header{"Location": []string{"https://p.invalid/v1/models-all"}}, Body: io.NopCloser(strings.NewReader("MOVED"))}, nil
		case "https://p.invalid/v1/models-all":
			return reply(`{"data":[{"id":"x"}]}`), nil
		}
		t.Fatalf("unexpected call %s", r.URL)
		return nil, nil
	})})
	res, err := s.RefreshProvider(context.Background(), ProviderInput{Identity: "a", BaseURL: "https://p.invalid/v1", Credential: "SENTINEL"})
	if err != nil || res.Total != 1 {
		t.Fatal(err, res)
	}
	// AMD Radeon Cloud answers an intermittent 307; the follow keeps the key.
	if len(calls) != 2 || calls[1] != "https://p.invalid/v1/models-all" || auths[1] != "Bearer SENTINEL" {
		t.Fatalf("same-host redirect handling: %v %v", calls, auths)
	}
}

func TestCatalogCrossHostRedirectRefused(t *testing.T) {
	var hosts []string
	s := NewService(Dependencies{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		hosts = append(hosts, r.URL.Host)
		return &http.Response{StatusCode: 302, Header: http.Header{"Location": []string{"https://other.invalid/steal"}}, Body: io.NopCloser(strings.NewReader("SECRET"))}, nil
	})})
	p := ProviderInput{Identity: "a", BaseURL: "https://p.invalid/v1", Credential: "SENTINEL"}
	_, err := s.RefreshProvider(context.Background(), p)
	if err == nil || !errors.Is(err, ErrUnavailable) || !strings.Contains(err.Error(), "302") {
		t.Fatal(err)
	}
	// The bounce target is never contacted and the upstream body never surfaces.
	if len(hosts) != 1 || hosts[0] != "p.invalid" || strings.Contains(err.Error(), "SECRET") {
		t.Fatalf("cross-host redirect contacted or leaked: %v %v", hosts, err)
	}
	if strings.Contains(fmt.Sprintf("%+v %#v", p, p), "SENTINEL") {
		t.Fatal("formatter leaks key")
	}
}

func TestCatalogModelListURLCandidates(t *testing.T) {
	var seen []string
	s := NewService(Dependencies{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		seen = append(seen, r.URL.String())
		if r.URL.String() == "https://p.invalid/v1/models" {
			return reply(`{"data":[{"id":"x"}]}`), nil
		}
		return &http.Response{StatusCode: 404, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"error":"nope"}`))}, nil
	})})
	res, err := s.RefreshProvider(context.Background(), ProviderInput{Identity: "a", BaseURL: "https://p.invalid/api", Credential: "k"})
	if err != nil || res.Total != 1 {
		t.Fatal(err, res)
	}
	// base/models, base/v1/models, then the stripped-root spellings in order.
	want := []string{"https://p.invalid/api/models", "https://p.invalid/api/v1/models", "https://p.invalid/v1/models"}
	if strings.Join(seen, " ") != strings.Join(want, " ") {
		t.Fatalf("candidate order: %v", seen)
	}
}

func TestCatalogModelListVersionedBaseStaysAsWritten(t *testing.T) {
	var seen []string
	s := NewService(Dependencies{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		seen = append(seen, r.URL.String())
		return reply(`{"data":[{"id":"x"}]}`), nil
	})})
	if _, err := s.RefreshProvider(context.Background(), ProviderInput{Identity: "a", BaseURL: "https://p.invalid/api/coding/paas/v4", Credential: "k"}); err != nil {
		t.Fatal(err)
	}
	// A versioned base is asked only as written, never with /v1 appended.
	if len(seen) != 1 || seen[0] != "https://p.invalid/api/coding/paas/v4/models" {
		t.Fatalf("versioned base candidates: %v", seen)
	}
}

func TestCatalogModelListAuthFallback(t *testing.T) {
	var headers []string
	s := NewService(Dependencies{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		headers = append(headers, r.Header.Get("Authorization")+"|"+r.Header.Get("X-Api-Key"))
		if r.Header.Get("Authorization") != "" {
			return &http.Response{StatusCode: 401, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"error":"bearer refused"}`))}, nil
		}
		return reply(`{"data":[{"id":"x"}]}`), nil
	})})
	res, err := s.RefreshProvider(context.Background(), ProviderInput{Identity: "a", BaseURL: "https://p.invalid/v1", Credential: "SENTINEL"})
	if err != nil || res.Total != 1 {
		t.Fatal(err, res)
	}
	// Bearer first, then exactly one x-api-key retry on 401.
	if len(headers) != 2 || headers[0] != "Bearer SENTINEL|" || headers[1] != "|SENTINEL" {
		t.Fatalf("auth shapes: %v", headers)
	}
}

func TestCatalogModelListPaginationMerges(t *testing.T) {
	var seen []string
	s := NewService(Dependencies{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		seen = append(seen, r.URL.String())
		switch r.URL.String() {
		case "https://p.invalid/v1/models":
			return reply(`{"data":[{"id":"a"}],"has_more":true,"last_id":"a"}`), nil
		case "https://p.invalid/v1/models?limit=1000&after_id=a":
			return reply(`{"data":[{"id":"b"},{"id":"a"}],"has_more":false}`), nil
		}
		t.Fatalf("unexpected page %s", r.URL)
		return nil, nil
	})})
	res, err := s.RefreshProvider(context.Background(), ProviderInput{Identity: "a", BaseURL: "https://p.invalid/v1", Credential: "k"})
	if err != nil || res.Total != 2 {
		t.Fatal(err, res)
	}
	page, err := s.Read("a", PageQuery{})
	if err != nil || page.Total != 2 {
		t.Fatal(err, page)
	}
}

func TestCatalogModelListPaginationStallRejected(t *testing.T) {
	s := NewService(Dependencies{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return reply(`{"data":[{"id":"a"}],"has_more":true,"last_id":"a"}`), nil
	})})
	_, err := s.RefreshProvider(context.Background(), ProviderInput{Identity: "a", BaseURL: "https://p.invalid/v1", Credential: "k"})
	// A repeated cursor would truncate the list; refuse it instead.
	if err == nil || !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "stalled") {
		t.Fatal(err)
	}
}

func TestCatalogFailureCarriesSanitizedDetail(t *testing.T) {
	s := NewService(Dependencies{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 403, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"error":"upstream prose with   bodies"}`))}, nil
	})})
	_, err := s.RefreshProvider(context.Background(), ProviderInput{Identity: "a", BaseURL: "https://p.invalid/v1", Credential: "k"})
	if err == nil || !errors.Is(err, ErrUnavailable) {
		t.Fatal(err)
	}
	// The control message names the status, never the upstream body.
	if !strings.Contains(err.Error(), "HTTP 403") || strings.Contains(err.Error(), "upstream prose") {
		t.Fatal(err)
	}
	var de *DetailError
	if !errors.As(err, &de) || de.Detail == "" || len(de.Detail) > 256 {
		t.Fatalf("detail: %q", de)
	}
}

func TestCatalogClientKeepsBothHTTPVersions(t *testing.T) {
	tr := boundedCatalogTransport(http.DefaultTransport).(*http.Transport)
	if !tr.DisableKeepAlives {
		t.Fatal("keep-alives must stay disabled")
	}
	// The pre-fix transport forced HTTP/1.1 and every strict gateway closed the
	// connection; both versions must stay negotiable.
	if tr.Protocols != nil && (!tr.Protocols.HTTP1() || !tr.Protocols.HTTP2()) {
		t.Fatalf("protocols: %+v", tr.Protocols)
	}
}
func TestCatalogRefreshBoundsAndFalse200(t *testing.T) {
	for _, body := range []string{`{"error":"SECRET"}`, strings.Repeat(" ", ProviderMaxBytes+1), `{"data":[{"id":42}]}`} {
		s := NewService(Dependencies{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) { return reply(body), nil })})
		if _, e := s.RefreshProvider(context.Background(), ProviderInput{Identity: "a", BaseURL: "http://localhost:123/v1", Credential: "key"}); e == nil || strings.Contains(e.Error(), "SECRET") {
			t.Fatal(e)
		}
	}
}
func TestCatalogRefreshThrottle(t *testing.T) {
	now := time.Unix(100, 0)
	var calls int
	s := NewService(Dependencies{Now: func() time.Time { return now }, Transport: roundTripFunc(func(*http.Request) (*http.Response, error) { calls++; return reply(`{"data":[{"id":"x"}]}`), nil })})
	p := ProviderInput{Identity: "a", BaseURL: "https://p.invalid", Credential: "a"}
	if _, e := s.RefreshProvider(context.Background(), p); e != nil {
		t.Fatal(e)
	}
	if _, e := s.RefreshProvider(context.Background(), p); e != ErrThrottled {
		t.Fatal(e)
	}
	now = now.Add(5 * time.Second)
	if _, e := s.RefreshProvider(context.Background(), p); e != nil || calls != 2 {
		t.Fatal(e, calls)
	}
}
func TestCatalogCacheKeyRotationAndLRUBytes(t *testing.T) {
	now := time.Unix(100, 0)
	s := NewService(Dependencies{Now: func() time.Time { return now }, Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		id := "old"
		if r.Header.Get("Authorization") == "Bearer new" {
			id = "new"
		}
		return reply(`{"data":[{"id":"` + id + `"}]}`), nil
	})})
	p := ProviderInput{Identity: "a", BaseURL: "https://p.invalid", Credential: "old"}
	page, e := s.Read("a", PageQuery{})
	if e != nil || page.Status != "not_loaded" {
		t.Fatal(page, e)
	}
	s.RefreshProvider(context.Background(), p)
	page, _ = s.Read("a", PageQuery{})
	if page.Items[0].UpstreamID != "old" {
		t.Fatal(page)
	}
	p.Credential = "new"
	if _, e := s.RefreshProvider(context.Background(), p); e != nil {
		t.Fatal(e)
	}
	page, _ = s.Read("a", PageQuery{})
	if page.Items[0].UpstreamID != "new" {
		t.Fatal(page)
	}
	for i := 0; i < 130; i++ {
		p.Identity = fmt.Sprint(i)
		s.RefreshProvider(context.Background(), p)
	}
	if len(s.cache) > 128 || s.cacheBytes > 16<<20 {
		t.Fatal("unbounded")
	}
	now = now.Add(11 * time.Minute)
	page, _ = s.Read(p.Identity, PageQuery{})
	if len(page.Items) != 0 || page.Status != "expired" {
		t.Fatal(page)
	}
}
func TestCatalogCoalescedRefreshCancellation(t *testing.T) {
	writing, release := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	var calls, acquired, ended atomic.Int32
	gate := lifecycle.NewGate(time.Now, nil, lifecycle.Startup{})
	raw := `{"p":{"api":"https://p.invalid","models":{"x":{"id":"x"}}}}`
	var flightContext context.Context
	root := filepath.Join(t.TempDir(), "catalog")
	s := NewService(Dependencies{
		CacheDir: root,
		AcquireMutation: func() (func(), error) {
			lease, err := gate.Enter(lifecycle.Mutation)
			if err != nil {
				return nil, err
			}
			acquired.Add(1)
			return func() { ended.Add(1); lease.End() }, nil
		},
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			calls.Add(1)
			flightContext = r.Context()
			return reply(raw), nil
		}),
	})
	s.commitMetadata = func(from, to string) error {
		close(writing)
		<-release
		return os.Rename(from, to)
	}
	defer func() {
		releaseOnce.Do(func() { close(release) })
		_ = s.Shutdown(context.Background())
	}()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	other, cancelOther := context.WithCancel(context.Background())
	defer cancelOther()
	a, b := make(chan error, 1), make(chan error, 1)
	go func() { _, err := s.RefreshMetadata(ctx); a <- err }()
	select {
	case <-writing:
	case <-time.After(5 * time.Second):
		t.Fatal("metadata flight did not reach durable commit")
	}
	go func() { _, err := s.RefreshMetadata(other); b <- err }()
	deadline := time.Now().Add(time.Second)
	for {
		s.mu.Lock()
		n := s.flights["public-metadata"].waiters
		s.mu.Unlock()
		if n == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("subscriber not attached")
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	if <-a != context.Canceled || flightContext.Err() != nil {
		t.Fatal("one canceled waiter stopped the shared flight")
	}
	if _, err := s.Read("a", PageQuery{}); err != nil || acquired.Load() != 1 || gate.Snapshot().ActiveMutations != 1 {
		t.Fatal("duplicate waiter/cache observation changed flight activity")
	}
	cancelOther()
	if <-b != context.Canceled || flightContext.Err() != context.Canceled {
		t.Fatal("last waiter did not cancel the shared flight")
	}
	expired, cancelExpired := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancelExpired()
	if err := s.Shutdown(expired); err != context.DeadlineExceeded || ended.Load() != 0 || gate.Snapshot().ActiveMutations != 1 {
		t.Fatal("shutdown claimed completion while the canceled metadata writer was active")
	}
	releaseOnce.Do(func() { close(release) })
	joined, cancelJoined := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelJoined()
	if err := s.Shutdown(joined); err != nil {
		t.Fatal("catalog shutdown did not affirmatively join the writer", err)
	}
	if calls.Load() != 1 || acquired.Load() != 1 || ended.Load() != 1 || gate.Snapshot().ActiveMutations != 0 {
		t.Fatal("catalog flight did not own exactly one complete lifecycle lease")
	}
	persisted, err := os.ReadFile(filepath.Join(root, "metadata.json"))
	if err != nil || string(persisted) != raw || MatchMetadata("https://p.invalid", "x", s.metadata).Item == nil {
		t.Fatal("caller cancellation changed already-started durable publication semantics")
	}
	if _, err := s.RefreshMetadata(context.Background()); err != ErrUnavailable || acquired.Load() != 1 {
		t.Fatal("closed catalog admitted a new refresh flight")
	}
}

func TestCatalogLastSubscriberCancellation(t *testing.T) {
	started := make(chan struct{})
	ended := make(chan struct{})
	s := NewService(Dependencies{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		close(started)
		<-r.Context().Done()
		close(ended)
		return nil, r.Context().Err()
	})})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, e := s.RefreshProvider(ctx, ProviderInput{Identity: "a", BaseURL: "https://p.invalid", Credential: "key"})
		done <- e
	}()
	<-started
	cancel()
	<-done
	select {
	case <-ended:
	case <-time.After(time.Second):
		t.Fatal("orphaned flight")
	}
}
func TestCatalogLastGoodAtomicPersistence(t *testing.T) {
	root := filepath.Join(t.TempDir(), "catalog")
	now := time.Unix(100, 0)
	fail := false
	s := NewService(Dependencies{CacheDir: root, Now: func() time.Time { return now }, Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		if fail {
			return reply(`{"broken":`), nil
		}
		return reply(`{"p":{"api":"https://p.invalid","models":{"x":{"id":"x"}}}}`), nil
	})})
	if _, e := s.RefreshMetadata(context.Background()); e != nil {
		t.Fatal(e)
	}
	raw, e := os.ReadFile(filepath.Join(root, "metadata.json"))
	if e != nil {
		t.Fatal(e)
	}
	info, _ := os.Stat(filepath.Join(root, "metadata.json"))
	if info.Mode().Perm() != 0600 {
		t.Fatal(info.Mode())
	}
	fail = true
	now = now.Add(time.Minute)
	if _, e = s.RefreshMetadata(context.Background()); e == nil {
		t.Fatal("bad refresh accepted")
	}
	after, _ := os.ReadFile(filepath.Join(root, "metadata.json"))
	if string(after) != string(raw) || !s.metadataStale || MatchMetadata("https://p.invalid", "x", s.metadata).Item == nil {
		t.Fatal("last good lost")
	}
	loaded := NewService(Dependencies{CacheDir: root})
	if MatchMetadata("https://p.invalid", "x", loaded.metadata).Item == nil {
		t.Fatal("cache not loaded")
	}
}
func TestCatalogLocalURLPolicy(t *testing.T) {
	s := NewService(Dependencies{})
	for _, u := range []string{"http://evil.invalid", "https://user:pass@p.invalid", "https://p.invalid/?x=1"} {
		if _, e := s.RefreshProvider(context.Background(), ProviderInput{Identity: "a", BaseURL: u}); e == nil {
			t.Fatal("URL accepted")
		}
	}
}
func TestCatalogRotatedCredentialRejectsLateResult(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	s := NewService(Dependencies{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("Authorization") == "Bearer old" {
			close(started)
			<-release
			return reply(`{"data":[{"id":"old"}]}`), nil
		}
		return reply(`{"data":[{"id":"new"}]}`), nil
	})})
	p := ProviderInput{Identity: "a", BaseURL: "https://p.invalid", Credential: "old"}
	done := make(chan error, 1)
	go func() { _, e := s.RefreshProvider(context.Background(), p); done <- e }()
	<-started
	p.Credential = "new"
	if _, e := s.RefreshProvider(context.Background(), p); e != nil {
		t.Fatal(e)
	}
	close(release)
	<-done
	page, _ := s.Read("a", PageQuery{})
	if len(page.Items) != 1 || page.Items[0].UpstreamID != "new" {
		t.Fatal("late credential result replaced new cache")
	}
}
func TestCatalogMetadataAcceptsVerifiedPublicRowCount(t *testing.T) {
	// The models.dev api.json captured on 2026-11-25 held 10,194 model rows
	// across 326 providers. The parser must accept that real document while the
	// hard bound above it still rejects an oversized one.
	var rows strings.Builder
	rows.WriteString(`{"opencode-go":{"api":"https://opencode.ai/inference/go/openai/v1","models":{`)
	for i := 0; i < 10194; i++ {
		if i > 0 {
			rows.WriteByte(',')
		}
		fmt.Fprintf(&rows, `"%d":{"id":"%d"}`, i, i)
	}
	rows.WriteString(`}}}`)
	if _, e := ParseMetadata(strings.NewReader(rows.String())); e != nil {
		t.Fatalf("verified public row count rejected: %v", e)
	}
}

func TestCatalogMetadataAndProviderCountBounds(t *testing.T) {
	var rows strings.Builder
	rows.WriteString(`{"data":[`)
	for i := 0; i < ProviderMaxModels+1; i++ {
		if i > 0 {
			rows.WriteByte(',')
		}
		fmt.Fprintf(&rows, `{"id":"%d"}`, i)
	}
	rows.WriteString(`]}`)
	if _, e := ParseProvider(strings.NewReader(rows.String())); e == nil {
		t.Fatal("provider count")
	}
	rows.Reset()
	rows.WriteString(`{"p":{"api":"https://p.invalid","models":{`)
	for i := 0; i < MetadataMaxModels+1; i++ {
		if i > 0 {
			rows.WriteByte(',')
		}
		fmt.Fprintf(&rows, `"%d":{"id":"%d"}`, i, i)
	}
	rows.WriteString(`}}}`)
	if _, e := ParseMetadata(strings.NewReader(rows.String())); e == nil {
		t.Fatal("metadata count")
	}
	if _, e := ParseMetadata(strings.NewReader(strings.Repeat(" ", MetadataMaxBytes+1))); e == nil {
		t.Fatal("metadata bytes")
	}
}
func TestCatalogPrivateCacheFailure(t *testing.T) {
	root := filepath.Join(t.TempDir(), "catalog")
	if e := os.Mkdir(root, 0700); e != nil {
		t.Fatal(e)
	}
	path := filepath.Join(root, "metadata.json")
	if e := os.WriteFile(path, []byte(`{"broken":`), 0600); e != nil {
		t.Fatal(e)
	}
	s := NewService(Dependencies{CacheDir: root, Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return reply(`{"p":{"api":"https://p.invalid","models":{"x":{"id":"x"}}}}`), nil
	})})
	if len(s.metadata.index) != 0 {
		t.Fatal("corrupt cache trusted")
	}
	if _, e := s.RefreshMetadata(context.Background()); e != nil {
		t.Fatal("bad old cache prevented valid replacement", e)
	}
	before, e := os.ReadFile(path)
	if e != nil {
		t.Fatal(e)
	}
	s.attempts = map[string]time.Time{}
	s.commitMetadata = func(string, string) error { return io.ErrUnexpectedEOF }
	if _, e := s.RefreshMetadata(context.Background()); e == nil {
		t.Fatal("interrupted replacement accepted")
	}
	after, e := os.ReadFile(path)
	if e != nil || string(after) != string(before) || MatchMetadata("https://p.invalid", "x", s.metadata).Item == nil {
		t.Fatal("last-good lost on interrupted write")
	}
	entries, _ := os.ReadDir(root)
	if len(entries) != 1 {
		t.Fatal("staging file left behind")
	}
}
func TestCatalogCacheAggregateByteBudget(t *testing.T) {
	var body strings.Builder
	body.WriteString(`{"data":[`)
	for i := 0; i < 2000; i++ {
		if i > 0 {
			body.WriteByte(',')
		}
		fmt.Fprintf(&body, `{"id":"%04d-%s"}`, i, strings.Repeat("a", 400))
	}
	body.WriteString(`]}`)
	s := NewService(Dependencies{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) { return reply(body.String()), nil })})
	for i := 0; i < 20; i++ {
		if _, e := s.RefreshProvider(context.Background(), ProviderInput{Identity: fmt.Sprint(i), BaseURL: "https://p.invalid", Credential: "key"}); e != nil {
			t.Fatal(e)
		}
	}
	if len(s.cache) >= 20 || s.cacheBytes > 16<<20 {
		t.Fatal("aggregate byte budget bypassed")
	}
}

func TestCatalogModelListPaginationThreePages(t *testing.T) {
	pages := map[string]string{
		"https://p.invalid/v1/models":                       `{"data":[{"id":"a"}],"has_more":true,"last_id":"a"}`,
		"https://p.invalid/v1/models?limit=1000&after_id=a": `{"data":[{"id":"b"}],"has_more":true,"last_id":"b"}`,
		"https://p.invalid/v1/models?limit=1000&after_id=b": `{"data":[{"id":"c"}],"has_more":false}`,
	}
	s := NewService(Dependencies{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if raw, ok := pages[r.URL.String()]; ok {
			return reply(raw), nil
		}
		t.Fatalf("unexpected page %s", r.URL)
		return nil, nil
	})})
	// Each cursor is applied to the original list URL, never appended to the
	// previous page's query.
	res, err := s.RefreshProvider(context.Background(), ProviderInput{Identity: "a", BaseURL: "https://p.invalid/v1", Credential: "k"})
	if err != nil || res.Total != 3 {
		t.Fatal(err, res)
	}
}

func TestCatalogRedirectChainBounded(t *testing.T) {
	var calls int
	s := NewService(Dependencies{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		return &http.Response{StatusCode: 307, Header: http.Header{"Location": []string{fmt.Sprintf("https://p.invalid/v1/models-%d", calls)}}, Body: io.NopCloser(strings.NewReader("MOVED"))}, nil
	})})
	_, err := s.RefreshProvider(context.Background(), ProviderInput{Identity: "a", BaseURL: "https://p.invalid/v1", Credential: "k"})
	if err == nil || !errors.Is(err, ErrUnavailable) || !strings.Contains(err.Error(), "307") {
		t.Fatal(err)
	}
	if calls != maxCatalogRedirects+1 {
		t.Fatalf("redirect hops = %d, want %d", calls, maxCatalogRedirects+1)
	}
}

func TestCatalogSchemeDowngradeRedirectRefused(t *testing.T) {
	var urls []string
	s := NewService(Dependencies{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		urls = append(urls, r.URL.String())
		return &http.Response{StatusCode: 301, Header: http.Header{"Location": []string{"http://p.invalid/v1/models"}}, Body: io.NopCloser(strings.NewReader(""))}, nil
	})})
	_, err := s.RefreshProvider(context.Background(), ProviderInput{Identity: "a", BaseURL: "https://p.invalid/v1", Credential: "SENTINEL"})
	// The Bearer key would survive a same-host https→http hop; never take it.
	if err == nil || len(urls) != 1 || !strings.HasPrefix(urls[0], "https://") {
		t.Fatalf("downgrade followed: %v %v", urls, err)
	}
}

func TestCatalogModelListCandidatesBounded(t *testing.T) {
	var seen []string
	s := NewService(Dependencies{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		seen = append(seen, r.URL.String())
		return &http.Response{StatusCode: 404, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(""))}, nil
	})})
	if _, err := s.RefreshProvider(context.Background(), ProviderInput{Identity: "a", BaseURL: "https://p.invalid/api", Credential: "k"}); err == nil {
		t.Fatal("all candidates failed but refresh succeeded")
	}
	if len(seen) != maxModelListURLs {
		t.Fatalf("candidates = %v, want %d", seen, maxModelListURLs)
	}
}
