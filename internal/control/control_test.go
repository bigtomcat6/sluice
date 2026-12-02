package control

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"sluice/internal/concurrency"
	"sluice/internal/credentials"
	"sluice/internal/health"
	"sluice/internal/managedselection"
	"sluice/internal/modelcatalog"
	"sluice/internal/opendesign"
	"sluice/internal/privacy"
	"sluice/internal/privacy/journal"
	"sluice/internal/quota"
	"sluice/internal/quotavalue"
	"sluice/internal/routepolicy"
	"sluice/internal/store"
	"sluice/internal/strictselection"
	"sluice/internal/targetgroup"
)

const (
	testToken   = "TEST_CONTROL_TOKEN"
	testHost    = "127.0.0.1:8788"
	testOrigin  = "http://127.0.0.1:8788"
	testBaseURL = "http://" + testHost
)

// staticSource is the control test file's in-memory SnapshotSource. It returns
// a legal snapshot with no requests, exactly as the plan requires for isolated
// handler tests. It never touches a database.
type staticSource struct {
	snap Snapshot
	err  error
}

func (s staticSource) Latest(context.Context) (Snapshot, error) {
	return s.snap, s.err
}

// mutableSource lets a test publish a newer snapshot at will.
type mutableSource struct {
	mu   sync.Mutex
	snap Snapshot
	err  error
}

func (m *mutableSource) Latest(context.Context) (Snapshot, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.snap, m.err
}

func (m *mutableSource) set(s Snapshot) {
	m.mu.Lock()
	m.snap = s
	m.mu.Unlock()
}

func staticSnapshot() Snapshot {
	var s Snapshot
	if err := json.Unmarshal([]byte(hotSnapshotJSON), &s); err != nil {
		panic(err)
	}
	s.RouteStats = []RouteStats{}
	s.RouteStatsWindowSeconds = 900
	for i := range s.Providers {
		s.Providers[i].CredentialState = "not_checked"
	}
	return s
}

func TestRegistrySnapshotWorstCaseFits512KiB(t *testing.T) {
	for _, text := range []string{strings.Repeat("<", 256), strings.Repeat("界", 85) + "a"} {
		snap := maxConfiguredSnapshot(t)
		snap.CoreBuild = CoreBuild{text, text}
		snap.Settings.ConfigPath = "/" + strings.Repeat("<", 4095)
		snap.ConfigRevision = strings.Repeat("f", 64)
		snap.Sequence = "9223372036854775807"
		snap.Status.InflightRequests = 9007199254740991
		snap.Settings.DataAddr = "127.0.0.1:65534"
		snap.Settings.ControlAddr = "127.0.0.1:65535"
		for i := range snap.Providers {
			snap.Providers[i].Name = text
		}
		for i := range snap.RecentRequests {
			snap.RecentRequests[i].UpstreamModel = text
		}
		snap.Counts = Counts{ptr(int64(9007199254740991)), ptr(int64(9007199254740991))}
		snap.Truncated = Truncated{Sessions: true, Requests: true, RouteStats: true}
		blob, err := marshalSnapshot(snap)
		t.Logf("UTF8 bytes=%d JSON bytes=%d", len(text), len(blob))
		if err != nil || len(blob) > MaxSnapshotBytes {
			t.Fatalf("legal maximum does not fit: size=%d err=%v", len(blob), err)
		}
		var decoded Snapshot
		if err := json.Unmarshal(blob, &decoded); err != nil {
			t.Fatal(err)
		}
		if _, err := DecodeSnapshot(blob, CoreBuild{"dev", "none"}); err != nil {
			t.Fatalf("maximum wire fixture invalid: %v", err)
		}
		if len(decoded.Sessions) != 100 || len(decoded.RecentRequests) != 50 || len(decoded.Providers) != 8 || len(decoded.Endpoints) != 16 {
			t.Fatal("dropped data")
		}
		if !reflect.DeepEqual(decoded, snap) {
			t.Fatal("whole JSON round-trip lost fields")
		}
	}
}

// authorized builds a same-origin control request with the given token.
func authorized(method, path, token string) *http.Request {
	request := httptest.NewRequest(method, testBaseURL+path, nil)
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	return request
}

// TestDataTokenCannotReadControl is the mandated RED test from the plan: the
// data-plane token must never authenticate against the control API.
func TestDataTokenCannotReadControl(t *testing.T) {
	handler := NewHandler(staticSource{snap: staticSnapshot()}, testToken, testHost)
	request := httptest.NewRequest("GET", testBaseURL+"/api/v3/snapshot", nil)
	request.Header.Set("Authorization", "Bearer TEST_DATA_TOKEN")
	result := httptest.NewRecorder()
	handler.ServeHTTP(result, request)
	if result.Code != http.StatusUnauthorized {
		t.Fatal("auth domains were merged")
	}
}

func TestControlAuthMatrix(t *testing.T) {
	handler := NewHandler(staticSource{snap: staticSnapshot()}, testToken, testHost)
	cases := []struct {
		name    string
		headers []string
		status  int
	}{
		{"valid", []string{"Bearer " + testToken}, http.StatusOK},
		{"missing", nil, http.StatusUnauthorized},
		{"empty bearer", []string{"Bearer "}, http.StatusUnauthorized},
		{"data token", []string{"Bearer TEST_DATA_TOKEN"}, http.StatusUnauthorized},
		{"wrong scheme", []string{"Basic " + testToken}, http.StatusUnauthorized},
		{"no scheme", []string{testToken}, http.StatusUnauthorized},
		{"lowercase bearer", []string{"bearer " + testToken}, http.StatusUnauthorized},
		{"duplicated", []string{"Bearer " + testToken, "Bearer " + testToken}, http.StatusUnauthorized},
		{"comma joined", []string{"Bearer " + testToken + ", Bearer " + testToken}, http.StatusUnauthorized},
		{"token with space", []string{"Bearer " + testToken + " x"}, http.StatusUnauthorized},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			request := httptest.NewRequest("GET", testBaseURL+"/api/v3/snapshot", nil)
			for _, value := range tc.headers {
				request.Header.Add("Authorization", value)
			}
			result := httptest.NewRecorder()
			handler.ServeHTTP(result, request)
			if result.Code != tc.status {
				t.Fatalf("status = %d, want %d (body %s)", result.Code, tc.status, result.Body.String())
			}
			if tc.name != "valid" {
				if strings.Contains(result.Body.String(), testToken) || strings.Contains(result.Body.String(), "TEST_DATA_TOKEN") {
					t.Fatal("an error body echoed a token")
				}
			}
		})
	}
}

func TestControlHostAndOrigin(t *testing.T) {
	handler := NewHandler(staticSource{snap: staticSnapshot()}, testToken, testHost)
	cases := []struct {
		name   string
		host   string
		origin *string
		status int
	}{
		{"exact host", testHost, nil, http.StatusOK},
		{"localhost", "localhost:8788", nil, http.StatusForbidden},
		{"wildcard host", "0.0.0.0:8788", nil, http.StatusForbidden},
		{"ipv6 host", "[::1]:8788", nil, http.StatusForbidden},
		{"missing port", "127.0.0.1", nil, http.StatusForbidden},
		{"same origin", testHost, ptr(testOrigin), http.StatusOK},
		{"foreign origin", testHost, ptr("http://evil.example"), http.StatusForbidden},
		{"null origin", testHost, ptr("null"), http.StatusForbidden},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			request := authorized("GET", "/api/v3/snapshot", testToken)
			request.Host = tc.host
			if tc.origin != nil {
				request.Header.Set("Origin", *tc.origin)
			}
			result := httptest.NewRecorder()
			handler.ServeHTTP(result, request)
			if result.Code != tc.status {
				t.Fatalf("status = %d, want %d (body %s)", result.Code, tc.status, result.Body.String())
			}
		})
	}
}

func TestControlRouting404And405(t *testing.T) {
	handler := NewHandler(staticSource{snap: staticSnapshot()}, testToken, testHost)
	paths := []string{snapshotPath, eventsPath}
	for _, path := range paths {
		for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodDelete, http.MethodPatch} {
			request := authorized(method, path, testToken)
			result := httptest.NewRecorder()
			handler.ServeHTTP(result, request)
			if result.Code != http.StatusMethodNotAllowed {
				t.Fatalf("%s %s: status = %d, want 405", method, path, result.Code)
			}
			if allow := result.Header().Get("Allow"); allow != http.MethodGet {
				t.Fatalf("%s %s: Allow = %q, want GET", method, path, allow)
			}
		}
	}
	for _, path := range []string{"/", "/api/v1/sessions", "/api/v1/snapshot/extra", "/api/v1/config"} {
		request := authorized("GET", path, testToken)
		result := httptest.NewRecorder()
		handler.ServeHTTP(result, request)
		if result.Code != http.StatusNotFound {
			t.Fatalf("GET %s: status = %d, want 404", path, result.Code)
		}
	}
}

func TestControlInvalidHostPortFailsClosed(t *testing.T) {
	for _, hostPort := range []string{"", "0.0.0.0:8788", "localhost:8788", "127.0.0.1:80", "127.0.0.1:notaport"} {
		handler := NewHandler(staticSource{snap: staticSnapshot()}, testToken, hostPort)
		result := httptest.NewRecorder()
		handler.ServeHTTP(result, authorized("GET", "/api/v3/snapshot", testToken))
		if result.Code != http.StatusInternalServerError {
			t.Fatalf("hostPort %q: status = %d, want 500", hostPort, result.Code)
		}
	}
}

func TestControlSnapshotUnavailableIs503(t *testing.T) {
	handler := NewHandler(staticSource{err: ErrSnapshotUnavailable}, testToken, testHost)
	result := httptest.NewRecorder()
	handler.ServeHTTP(result, authorized("GET", "/api/v3/snapshot", testToken))
	if result.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", result.Code)
	}
	if strings.Contains(result.Body.String(), "error") == false {
		t.Fatal("missing bounded error shape")
	}
}

func TestControlSnapshotSizeBound(t *testing.T) {
	big := staticSnapshot()
	hash := strings.Repeat("a", 256)
	for i := 0; i < 2500; i++ {
		big.Sessions = append(big.Sessions, RoutingSession{SessionHash: hash, Provider: "a"})
	}
	source := staticSource{snap: big}
	if _, err := marshalSnapshot(big); !errors.Is(err, ErrSnapshotTooLarge) {
		t.Fatalf("marshalSnapshot error = %v, want ErrSnapshotTooLarge", err)
	}
	handler := NewHandler(source, testToken, testHost)
	result := httptest.NewRecorder()
	handler.ServeHTTP(result, authorized("GET", "/api/v3/snapshot", testToken))
	if result.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500 for an oversized snapshot", result.Code)
	}
}

// Characterize the retained serializer boundary separately from the legal
// capacity fixture: this deliberately oversized old envelope field must not
// cause a partial SSE frame or a raw REST error.
func TestRegistrySnapshotWholeSizeUTF8Boundary(t *testing.T) {
	snap := staticSnapshot()
	snap.ConfigRevision = ""
	base, err := json.Marshal(snap)
	if err != nil {
		t.Fatal(err)
	}
	budget := MaxSnapshotBytes - len(base)
	snap.ConfigRevision = strings.Repeat("界", budget/3) + strings.Repeat("a", budget%3)
	blob, err := marshalSnapshot(snap)
	if err != nil || len(blob) != MaxSnapshotBytes {
		t.Fatalf("exact boundary size=%d err=%v", len(blob), err)
	}
	snap.ConfigRevision += "界"
	if _, err := marshalSnapshot(snap); !errors.Is(err, ErrSnapshotTooLarge) {
		t.Fatal("UTF8 bytes were not bounded")
	}
	h := NewHandler(staticSource{snap: snap}, testToken, testHost).(*Handler)
	rest := httptest.NewRecorder()
	h.ServeHTTP(rest, authorized(http.MethodGet, snapshotPath, testToken))
	if rest.Code != 500 || len(rest.Body.Bytes()) > 128 || strings.Contains(rest.Body.String(), "界") {
		t.Fatal("unsafe REST overflow error")
	}
	writer := newDeadlineWriter(false)
	h.serveEvents(writer, authorized(http.MethodGet, eventsPath, testToken))
	writes, flushes := writer.counts()
	if writes != 0 || flushes != 0 || h.subscribers.Load() != 0 {
		t.Fatal("oversized SSE emitted a partial frame")
	}
}

func TestControlNoLastEventReplay(t *testing.T) {
	source := &mutableSource{}
	source.set(staticSnapshot())
	server := startSSE(t, source, time.Hour, time.Second)

	request, err := http.NewRequest(http.MethodGet, server.URL+eventsPath, nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer "+testToken)
	request.Header.Set("Last-Event-ID", "999")
	response, err := server.Client().Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", response.StatusCode)
	}
	_, data := readEvent(t, bufio.NewReader(response.Body))
	if strings.Contains(data, "999") {
		t.Fatal("Last-Event-ID must not be used for replay")
	}
}

func ptr[T any](v T) *T { return &v }

// startSSE builds a real (unstarted→started) HTTP server with the given SSE
// timing so tests can exercise the streaming path with real connections.
func startSSE(t *testing.T, src SnapshotSource, poll, limit time.Duration) *httptest.Server {
	t.Helper()
	server := httptest.NewUnstartedServer(nil)
	handler := NewHandler(src, testToken, server.Listener.Addr().String()).(*Handler)
	handler.pollEvery = poll
	handler.writeLimit = limit
	server.Config.Handler = handler
	server.Start()
	t.Cleanup(server.Close)
	return server
}

func openEvents(t *testing.T, server *httptest.Server) *http.Response {
	t.Helper()
	request, err := http.NewRequest(http.MethodGet, server.URL+eventsPath, nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer "+testToken)
	response, err := server.Client().Do(request)
	if err != nil {
		t.Fatal(err)
	}
	return response
}

func readEvent(t *testing.T, reader *bufio.Reader) (string, string) {
	t.Helper()
	event, data := "", ""
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			t.Fatalf("read event: %v", err)
		}
		line = strings.TrimRight(line, "\n")
		if line == "" {
			return event, data
		}
		switch {
		case strings.HasPrefix(line, "event: "):
			event = strings.TrimPrefix(line, "event: ")
		case strings.HasPrefix(line, "data: "):
			data = strings.TrimPrefix(line, "data: ")
		}
	}
}

func TestSSEImmediateAndNewSnapshots(t *testing.T) {
	source := &mutableSource{}
	first := staticSnapshot()
	first.Sequence = "1"
	source.set(first)
	server := startSSE(t, source, 20*time.Millisecond, time.Second)

	response := openEvents(t, server)
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", response.StatusCode)
	}
	reader := bufio.NewReader(response.Body)

	event, data := readEvent(t, reader)
	if event != "snapshot" {
		t.Fatalf("event = %q, want snapshot", event)
	}
	var decoded Snapshot
	if err := json.Unmarshal([]byte(data), &decoded); err != nil {
		t.Fatalf("data is not a snapshot: %v", err)
	}
	if decoded.Sequence != "1" {
		t.Fatalf("first sequence = %q, want 1", decoded.Sequence)
	}

	second := staticSnapshot()
	second.Sequence = "2"
	source.set(second)
	if _, data = readEvent(t, reader); !strings.Contains(data, `"sequence":"2"`) {
		t.Fatalf("second event did not carry sequence 2: %q", data)
	}
}

func TestSSEMaxSubscribers(t *testing.T) {
	source := &mutableSource{}
	source.set(staticSnapshot())
	server := startSSE(t, source, time.Hour, time.Second)

	responses := make([]*http.Response, 0, maxSubscribers)
	for i := 0; i < maxSubscribers; i++ {
		response := openEvents(t, server)
		if response.StatusCode != http.StatusOK {
			t.Fatalf("subscriber %d status = %d", i, response.StatusCode)
		}
		reader := bufio.NewReader(response.Body)
		readEvent(t, reader)
		responses = append(responses, response)
	}

	fifth := openEvents(t, server)
	defer fifth.Body.Close()
	if fifth.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("fifth subscriber status = %d, want 429", fifth.StatusCode)
	}

	for _, response := range responses {
		response.Body.Close()
	}
}

// deadlineWriter models an OS socket with a real write deadline. SetWriteDeadline
// is honoured synchronously: a blocking write waits only until the deadline and
// then fails, exactly as a real network write does. No handler goroutine is
// needed and any write after the handler returns is recorded.
type deadlineWriter struct {
	mu          sync.Mutex
	header      http.Header
	status      int
	blockWrites bool
	deadline    time.Time
	deadlines   []time.Time
	writes      int
	flushes     int
	body        bytes.Buffer

	returned         atomic.Bool
	wroteAfterReturn bool
}

func newDeadlineWriter(blockWrites bool) *deadlineWriter {
	return &deadlineWriter{header: http.Header{}, blockWrites: blockWrites}
}

func (w *deadlineWriter) Header() http.Header { return w.header }

func (w *deadlineWriter) WriteHeader(status int) {
	w.mu.Lock()
	w.status = status
	w.mu.Unlock()
}

func (w *deadlineWriter) Flush() {
	if w.returned.Load() {
		w.markPostReturn()
		return
	}
	w.mu.Lock()
	w.flushes++
	w.mu.Unlock()
}

func (w *deadlineWriter) SetWriteDeadline(deadline time.Time) error {
	w.mu.Lock()
	w.deadline = deadline
	w.deadlines = append(w.deadlines, deadline)
	w.mu.Unlock()
	return nil
}

func (w *deadlineWriter) Write(p []byte) (int, error) {
	if w.returned.Load() {
		w.markPostReturn()
		return 0, os.ErrClosed
	}
	w.mu.Lock()
	block := w.blockWrites
	deadline := w.deadline
	w.mu.Unlock()
	if block {
		if deadline.IsZero() {
			return 0, errors.New("blocking write without a write deadline")
		}
		timer := time.NewTimer(time.Until(deadline))
		defer timer.Stop()
		<-timer.C
		return 0, os.ErrDeadlineExceeded
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.writes++
	return w.body.Write(p)
}

func (w *deadlineWriter) markPostReturn() {
	w.mu.Lock()
	w.wroteAfterReturn = true
	w.mu.Unlock()
}

func (w *deadlineWriter) counts() (writes, flushes int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.writes, w.flushes
}

func (w *deadlineWriter) deadlineCalls() []time.Time {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]time.Time(nil), w.deadlines...)
}

// TestSSEWriteDeadlineDropsSlowSubscriber proves the handler writes
// synchronously through the write deadline, drops the stalled subscriber, and
// never touches the ResponseWriter after returning.
func TestSSEWriteDeadlineDropsSlowSubscriber(t *testing.T) {
	handler := &Handler{
		source:     staticSource{snap: staticSnapshot()},
		token:      testToken,
		hostPort:   testHost,
		validHost:  true,
		writeLimit: 100 * time.Millisecond,
		pollEvery:  10 * time.Millisecond,
	}
	writer := newDeadlineWriter(true)
	request := authorized(http.MethodGet, eventsPath, testToken)

	started := time.Now()
	handler.serveEvents(writer, request)
	elapsed := time.Since(started)
	writer.returned.Store(true)

	if elapsed < 50*time.Millisecond {
		t.Fatalf("slow write was not bounded by the deadline: %v", elapsed)
	}
	if elapsed > time.Second {
		t.Fatalf("slow write delayed the handler too long: %v", elapsed)
	}
	if writes, _ := writer.counts(); writes != 0 {
		t.Fatalf("a blocked write must not complete: %d writes", writes)
	}
	if len(writer.deadlineCalls()) == 0 || writer.deadlineCalls()[0].IsZero() {
		t.Fatal("a write deadline must be set before the blocking write")
	}
	if handler.subscribers.Load() != 0 {
		t.Fatalf("subscriber slot was not released: %d", handler.subscribers.Load())
	}

	// Give any hypothetical detached writer a chance to run; none may exist.
	time.Sleep(50 * time.Millisecond)
	writer.mu.Lock()
	postReturn := writer.wroteAfterReturn
	writer.mu.Unlock()
	if postReturn {
		t.Fatal("ResponseWriter was touched after the handler returned")
	}
}

// TestSSEWriteFrameSetsAndClearsDeadline proves a successful frame sets a
// future deadline, writes synchronously, flushes and clears the deadline.
func TestSSEWriteFrameSetsAndClearsDeadline(t *testing.T) {
	handler := &Handler{
		source:     staticSource{snap: staticSnapshot()},
		token:      testToken,
		hostPort:   testHost,
		validHost:  true,
		writeLimit: time.Second,
		pollEvery:  10 * time.Millisecond,
	}
	writer := newDeadlineWriter(false)
	// A pre-cancelled request context still permits the immediate first frame,
	// then ends the poll loop synchronously.
	request := authorized(http.MethodGet, eventsPath, testToken)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	request = request.WithContext(ctx)
	handler.serveEvents(writer, request)
	writer.returned.Store(true)

	writes, flushes := writer.counts()
	if writes != 1 {
		t.Fatalf("writes = %d, want 1", writes)
	}
	if flushes < 1 {
		t.Fatalf("flushes = %d, want at least 1", flushes)
	}
	deadlines := writer.deadlineCalls()
	if len(deadlines) < 2 {
		t.Fatalf("deadline calls = %d, want a set and a clear", len(deadlines))
	}
	if deadlines[0].IsZero() {
		t.Fatal("the first deadline must be a future write deadline")
	}
	if !deadlines[len(deadlines)-1].IsZero() {
		t.Fatal("the write deadline must be cleared after a successful frame")
	}
	writer.mu.Lock()
	postReturn := writer.wroteAfterReturn
	writer.mu.Unlock()
	if postReturn {
		t.Fatal("ResponseWriter was touched after the handler returned")
	}
}

// TestSSEUnsupportedDeadlineFailsClosed proves a ResponseWriter without write
// deadline support is rejected with an ordinary error response before any SSE
// header, 200, flush or subscriber slot.
func TestSSEUnsupportedDeadlineFailsClosed(t *testing.T) {
	handler := &Handler{
		source:     staticSource{snap: staticSnapshot()},
		token:      testToken,
		hostPort:   testHost,
		validHost:  true,
		writeLimit: time.Second,
		pollEvery:  time.Hour,
	}
	recorder := httptest.NewRecorder()
	handler.serveEvents(recorder, authorized(http.MethodGet, eventsPath, testToken))

	if recorder.Code == http.StatusOK {
		t.Fatal("an unsupported writer must not claim 200")
	}
	if recorder.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", recorder.Code)
	}
	if contentType := recorder.Header().Get("Content-Type"); strings.Contains(contentType, "text/event-stream") {
		t.Fatalf("unsupported writer received an SSE content type %q", contentType)
	}
	if strings.Contains(recorder.Body.String(), "event: snapshot") {
		t.Fatal("a writer without deadline support must not receive a frame")
	}
	if handler.subscribers.Load() != 0 {
		t.Fatal("a subscriber slot was reserved before deadline support was proven")
	}
}

// flushGatedWriter models a writer whose initial Flush blocks until a write
// deadline has been set. The old implementation flushed headers before setting
// any deadline and would block forever.
type flushGatedWriter struct {
	mu          sync.Mutex
	header      http.Header
	status      int
	deadlineSet bool
	writes      int
	flushes     int
	blocked     chan struct{}
}

func newFlushGatedWriter() *flushGatedWriter {
	return &flushGatedWriter{header: http.Header{}, blocked: make(chan struct{})}
}

func (w *flushGatedWriter) Header() http.Header { return w.header }

func (w *flushGatedWriter) WriteHeader(status int) {
	w.mu.Lock()
	w.status = status
	w.mu.Unlock()
}

func (w *flushGatedWriter) SetWriteDeadline(deadline time.Time) error {
	w.mu.Lock()
	w.deadlineSet = !deadline.IsZero()
	w.mu.Unlock()
	return nil
}

func (w *flushGatedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	ready := w.deadlineSet
	w.mu.Unlock()
	if !ready {
		return 0, errors.New("write without a write deadline")
	}
	w.mu.Lock()
	w.writes++
	w.mu.Unlock()
	return len(p), nil
}

func (w *flushGatedWriter) Flush() {
	w.mu.Lock()
	ready := w.deadlineSet
	w.mu.Unlock()
	if !ready {
		// Unbounded flush until the test releases it.
		<-w.blocked
	}
	w.mu.Lock()
	w.flushes++
	w.mu.Unlock()
}

func TestSSEInitialFlushRequiresDeadline(t *testing.T) {
	handler := &Handler{
		source:     staticSource{snap: staticSnapshot()},
		token:      testToken,
		hostPort:   testHost,
		validHost:  true,
		writeLimit: 100 * time.Millisecond,
		pollEvery:  time.Hour,
	}
	writer := newFlushGatedWriter()
	request := authorized(http.MethodGet, eventsPath, testToken)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	request = request.WithContext(ctx)

	done := make(chan struct{})
	go func() {
		handler.serveEvents(writer, request)
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(500 * time.Millisecond):
		close(writer.blocked)
		t.Fatal("the initial flush blocked before a write deadline was set")
	}

	if handler.subscribers.Load() != 0 {
		t.Fatalf("subscriber slot was not released: %d", handler.subscribers.Load())
	}
	writer.mu.Lock()
	deadlineSet := writer.deadlineSet
	writes := writer.writes
	writer.mu.Unlock()
	if !deadlineSet && writes == 0 {
		t.Fatal("a frame must be committed through a deadline-bounded write and flush")
	}
}

// ---------------------------------------------------------------------------
// OpenAPI 3.1 → Go DTO → generated TypeScript
//
// api/control.openapi.yaml is the authored source of truth. The file is JSON
// (valid YAML 1.2), so it is parsed with the standard library and no schema
// dependency is added. TestOpenAPIMatchesDTO proves the handwritten Go DTO and
// the document agree field-for-field; TestGeneratedTypeScriptZeroDiff proves the
// committed declaration is exactly the generated artifact.
// ---------------------------------------------------------------------------

// updateSchema rewrites apps/tui/src/api/schema.d.ts from the OpenAPI document.
var updateSchema = flag.Bool("update-schema", false, "rewrite the generated TypeScript schema")

const (
	openAPIPath  = "../../api/control.openapi.yaml"
	schemaTSPath = "../../apps/tui/src/api/schema.d.ts"
)

// dtoSchemas maps each OpenAPI component to its Go DTO type.
var dtoSchemas = map[string]reflect.Type{
	"PrivacyDocument":           reflect.TypeFor[privacy.PrivacyDocument](),
	"PrivacyUpdateRequest":      reflect.TypeFor[privacy.UpdateRequest](),
	"PrivacySettings":           reflect.TypeFor[privacy.Settings](),
	"PrivacyRule":               reflect.TypeFor[privacy.Rule](),
	"PrivacyCategoryDescriptor": reflect.TypeFor[privacy.CategoryDescriptor](),
	"PrivacyModelStatus":        reflect.TypeFor[privacy.ModelStatus](),
	"PrivacyModelCommand":       reflect.TypeFor[privacy.ModelCommand](),
	"PrivacyModelIdentity":      reflect.TypeFor[privacy.ModelIdentity](),
	"PrivacyDownloadReceipt":    reflect.TypeFor[privacy.DownloadReceipt](),
	"PrivacyPreviewRequest":     reflect.TypeFor[privacy.PreviewRequest](),
	"PrivacyPreviewResult":      reflect.TypeFor[privacy.PreviewResult](),
	"PrivacyHit":                reflect.TypeFor[privacy.Hit](),
	"PrivacyCounts":             reflect.TypeFor[journal.Counts](),
	"PrivacyRecord":             reflect.TypeFor[journal.Record](),
	"PrivacySummary":            reflect.TypeFor[journal.Summary](),
	"PrivacyPage":               reflect.TypeFor[journal.Page](),
	"PrivacyPayload":            reflect.TypeFor[journal.Payload](),
	"PrivacySnip":               reflect.TypeFor[journal.Snip](),
	"PrivacyRevealRequest":      reflect.TypeFor[PrivacyRevealRequest](),
	"PrivacyRevealResult":       reflect.TypeFor[PrivacyRevealResult](),
	"ProcessStatus":             reflect.TypeFor[ProcessStatus](),
	"ProcessMemory":             reflect.TypeFor[ProcessMemory](),
	"QuotaAuthState":            reflect.TypeFor[opendesign.AuthState](),
	"QuotaAuthAttempt":          reflect.TypeFor[opendesign.AuthAttempt](),
	"QuotaReport":               reflect.TypeFor[quota.Report](),
	"QuotaExhaustion":           reflect.TypeFor[quota.Exhaustion](),
	"QuotaPlan":                 reflect.TypeFor[quota.Plan](),
	"QuotaWindow":               reflect.TypeFor[quota.Window](),
	"ModelUsage":                reflect.TypeFor[quota.ModelUsage](),
	"QuotaBalance":              reflect.TypeFor[quota.Balance](),
	"QuotaValueResponse":        reflect.TypeFor[QuotaValueResponse](),
	"QuotaExpiringResponse":     reflect.TypeFor[QuotaExpiringResponse](),
	"QuotaExpiringWindow":       reflect.TypeFor[QuotaExpiringWindow](),
	"UsageValueResponse":        reflect.TypeFor[UsageValueResponse](),
	"UsageValueAccount":         reflect.TypeFor[UsageValueAccount](),
	"UsageValueAmount":          reflect.TypeFor[UsageValueAmount](),
	"QuotaValueChoice":          reflect.TypeFor[quotavalue.Choice](),
	"QuotaValueResult":          reflect.TypeFor[quotavalue.Result](),
	"QuotaValueWindowInfo":      reflect.TypeFor[quotavalue.WindowInfo](),
	"QuotaValueCurrent":         reflect.TypeFor[quotavalue.Current](),
	"QuotaValueCycle":           reflect.TypeFor[quotavalue.Cycle](),
	"QuotaValueTokenSplit":      reflect.TypeFor[quotavalue.TokenSplit](),
	"QuotaValueMoneySplit":      reflect.TypeFor[quotavalue.MoneySplit](),
	"QuotaValueCycleEstimate":   reflect.TypeFor[quotavalue.CycleEstimate](),
	"QuotaValueBand":            reflect.TypeFor[quotavalue.Band](),
	"QuotaValueTokenBand":       reflect.TypeFor[quotavalue.TokenBand](),
	"QuotaValueForecast":        reflect.TypeFor[quotavalue.Forecast](),
	"QuotaValueSpeed":           reflect.TypeFor[quotavalue.Speed](),
	"QuotaValueChartPoint":      reflect.TypeFor[quotavalue.ChartPoint](),
	"QuotaValueEstimateSummary": reflect.TypeFor[quotavalue.EstimateSummary](),
	"QuotaValueCombined":        reflect.TypeFor[quotavalue.Combined](),
	"QuotaValueFull":            reflect.TypeFor[quotavalue.Full](),
	"QuotaValueReference":       reflect.TypeFor[quotavalue.Reference](),
	"UsageConcurrencyResponse":  reflect.TypeFor[ConcurrencyResponse](),
	"UsageConcurrencyChoice":    reflect.TypeFor[concurrency.Choice](),
	"UsageConcurrencyDetail":    reflect.TypeFor[concurrency.Detail](),
	"UsageConcurrencyWindow":    reflect.TypeFor[concurrency.Window](),
	"UsageConcurrencyLevels":    reflect.TypeFor[concurrency.Levels](),
	"UsageConcurrencyToday":     reflect.TypeFor[concurrency.Today](),
	"UsageConcurrencyLevel":     reflect.TypeFor[concurrency.Level](),
	"UsageConcurrencySummary":   reflect.TypeFor[concurrency.Summary](),
	"UsageConcurrencyBucket":    reflect.TypeFor[concurrency.Bucket](),
	"UsageConcurrencyVerdict":   reflect.TypeFor[concurrency.Verdict](),
	"UsageConcurrencyExcluded":  reflect.TypeFor[concurrency.Excluded](),
	"FailoverCapabilities":      reflect.TypeFor[FailoverCapabilities](), "FailoverCapabilityLimits": reflect.TypeFor[FailoverCapabilityLimits](), "ProviderHealth": reflect.TypeFor[ProviderHealth](), "HealthObservation": reflect.TypeFor[health.Observation](), "FailoverSkip": reflect.TypeFor[store.FailoverSkip](), "AttemptUsageTotal": reflect.TypeFor[AttemptUsageTotal](),
	"AllocationCapabilities":   reflect.TypeFor[AllocationCapabilities](),
	"AllocationTreeWire":       reflect.TypeFor[AllocationTreeWire](),
	"AllocationNodeWire":       reflect.TypeFor[AllocationNodeWire](),
	"AllocationConditionWire":  reflect.TypeFor[AllocationConditionWire](),
	"AllocationDecisionWire":   reflect.TypeFor[AllocationDecisionWire](),
	"AllocationPreview":        reflect.TypeFor[AllocationPreview](),
	"AllocationLoad":           reflect.TypeFor[AllocationLoad](),
	"AllocationScopeLoad":      reflect.TypeFor[AllocationScopeLoad](),
	"AllocationMemberWire":     reflect.TypeFor[AllocationMemberWire](),
	"AllocationStepWire":       reflect.TypeFor[AllocationStepWire](),
	"AllocationPathWire":       reflect.TypeFor[AllocationPathWire](),
	"AllocationAttemptWire":    reflect.TypeFor[AllocationAttemptWire](),
	"AllocationWaitWire":       reflect.TypeFor[AllocationWaitWire](),
	"AllocationObservation":    reflect.TypeFor[AllocationObservation](),
	"AllocationWaiting":        reflect.TypeFor[AllocationWaiting](),
	"WaitingAllocation":        reflect.TypeFor[WaitingAllocation](),
	"RouterFailover":           reflect.TypeFor[credentials.RouterFailover](),
	"RouteCard":                reflect.TypeFor[routepolicy.Card](),
	"RoutePolicySchedule":      reflect.TypeFor[routepolicy.Schedule](),
	"RoutePolicyGroup":         reflect.TypeFor[routepolicy.Group](),
	"RoutePolicyRule":          reflect.TypeFor[routepolicy.Rule](),
	"ConversionReport":         reflect.TypeFor[credentials.ConversionReport](),
	"ScheduleOrigin":           reflect.TypeFor[credentials.ScheduleOrigin](),
	"ConvertedRoute":           reflect.TypeFor[credentials.ConvertedRoute](),
	"ClientActivity":           reflect.TypeFor[ClientActivity](),
	"ClientActivityReport":     reflect.TypeFor[ClientActivityReport](),
	"RuntimeImageRefusal":      reflect.TypeFor[RuntimeImageRefusal](),
	"RuntimeImageRefusals":     reflect.TypeFor[RuntimeImageRefusals](),
	"ModelCatalogPage":         reflect.TypeFor[ModelCatalogPage](),
	"ModelCatalogReceipt":      reflect.TypeFor[ModelCatalogReceipt](),
	"ModelPreviewRequest":      reflect.TypeFor[ModelPreviewRequest](),
	"ModelPreviewReceipt":      reflect.TypeFor[ModelPreviewReceipt](),
	"ModelPreviewCredential":   reflect.TypeFor[ModelPreviewCredential](),
	"CatalogMetadataReceipt":   reflect.TypeFor[modelcatalog.MetadataReceipt](),
	"CatalogItem":              reflect.TypeFor[modelcatalog.CatalogItem](),
	"ModelDescribeRequest":     reflect.TypeFor[ModelDescribeRequest](),
	"ModelDescribeItem":        reflect.TypeFor[ModelDescribeItem](),
	"ModelDescribeResponse":    reflect.TypeFor[ModelDescribeResponse](),
	"CatalogItemDetails":       reflect.TypeFor[modelcatalog.CatalogItemDetails](),
	"CatalogItemComparison":    reflect.TypeFor[modelcatalog.CatalogItemComparison](),
	"DeclaredCapabilities":     reflect.TypeFor[modelcatalog.DeclaredCapabilities](),
	"CatalogFieldSource":       reflect.TypeFor[modelcatalog.FieldSource](),
	"CatalogListPrice":         reflect.TypeFor[modelcatalog.ListPrice](),
	"CatalogReferenceProvider": reflect.TypeFor[modelcatalog.ProviderChoice](),

	"HistoryQuery":           reflect.TypeFor[HistoryQuery](),
	"HistoryCoverage":        reflect.TypeFor[HistoryCoverage](),
	"HistoryPage":            reflect.TypeFor[HistoryPage](),
	"HistoryResponseModel":   reflect.TypeFor[HistoryResponseModel](),
	"HistoryDetail":          reflect.TypeFor[HistoryDetail](),
	"HistoryAttempt":         reflect.TypeFor[HistoryAttempt](),
	"HistoryUpstreamError":   reflect.TypeFor[HistoryUpstreamError](),
	"HistoryDiagnostic":      reflect.TypeFor[HistoryDiagnostic](),
	"HistoryDiagnostics":     reflect.TypeFor[HistoryDiagnostics](),
	"HistoryRejection":       reflect.TypeFor[HistoryRejection](),
	"HistoryRejections":      reflect.TypeFor[HistoryRejections](),
	"UsageTimeSelection":     reflect.TypeFor[store.UsageTimeSelection](),
	"UsageSelector":          reflect.TypeFor[store.UsageSelector](),
	"UsageCalendarQuery":     reflect.TypeFor[store.UsageCalendarQuery](),
	"UsageCalendarDrill":     reflect.TypeFor[store.UsageCalendarDrill](),
	"UsageCalendarDay":       reflect.TypeFor[store.UsageCalendarDay](),
	"UsageCalendar":          reflect.TypeFor[UsageCalendar](),
	"UsageQuery":             reflect.TypeFor[store.UsageQuery](),
	"UsageBucket":            reflect.TypeFor[store.UsageBucket](),
	"UsageMetric":            reflect.TypeFor[store.UsageMetric](),
	"UsageMetrics":           reflect.TypeFor[store.UsageMetrics](),
	"UsageUnitView":          reflect.TypeFor[store.UsageUnitView](),
	"UsageTrendMetrics":      reflect.TypeFor[store.UsageTrendMetrics](),
	"UsageRankMetrics":       reflect.TypeFor[store.UsageRankMetrics](),
	"UsageSeries":            reflect.TypeFor[store.UsageSeries](),
	"UsageRank":              reflect.TypeFor[store.UsageRank](),
	"UsageRanking":           reflect.TypeFor[store.UsageRanking](),
	"UsageAggregate":         reflect.TypeFor[store.UsageAggregate](),
	"UsageCoverage":          reflect.TypeFor[UsageCoverage](),
	"UsageMeta":              reflect.TypeFor[UsageMeta](),
	"UsageSummary":           reflect.TypeFor[UsageSummary](),
	"UsageCacheInfo":         reflect.TypeFor[UsageCacheInfo](),
	"UsageCacheQuery":        reflect.TypeFor[UsageCacheQuery](),
	"UsageCacheFilters":      reflect.TypeFor[UsageCacheFilters](),
	"UsageCacheRange":        reflect.TypeFor[UsageCacheRange](),
	"UsageCacheDay":          reflect.TypeFor[UsageCacheDay](),
	"UsageCacheRanges":       reflect.TypeFor[UsageCacheRanges](),
	"UsageCacheProgress":     reflect.TypeFor[UsageCacheProgress](),
	"UsageCacheStorage":      reflect.TypeFor[UsageCacheStorage](),
	"UsageCacheStatus":       reflect.TypeFor[UsageCacheStatus](),
	"UsagePageQuery":         reflect.TypeFor[UsagePageQuery](),
	"UsageRequestRow":        reflect.TypeFor[UsageRequestRow](),
	"UsageRequestPage":       reflect.TypeFor[UsageRequestPage](),
	"ProviderRecency":        reflect.TypeFor[ProviderRecency](),
	"ProviderRecencyItem":    reflect.TypeFor[ProviderRecencyItem](),
	"DecisionTrace":          reflect.TypeFor[store.DecisionTrace](),
	"DecisionCondition":      reflect.TypeFor[store.DecisionCondition](),
	"ConfigDocument":         reflect.TypeFor[ConfigDocument](),
	"ScheduleCondition":      reflect.TypeFor[targetgroup.Condition](),
	"ScheduleTimeCondition":  reflect.TypeFor[targetgroup.TimeCondition](),
	"ScheduleDateCondition":  reflect.TypeFor[targetgroup.DateCondition](),
	"ScheduleConditionTrace": reflect.TypeFor[targetgroup.ConditionTrace](),
	"NextChangeWire":         reflect.TypeFor[NextChangeWire](),
	"SelectionRouting":       reflect.TypeFor[SelectionRouting](),
	"RoutingPin":             reflect.TypeFor[RoutingPin](),
	"RoutingPrimary":         reflect.TypeFor[RoutingPrimary](),
	"RoutingUnavailable":     reflect.TypeFor[RoutingUnavailable](),
	"RoutingPreviewRequest":  reflect.TypeFor[RoutingPreviewRequest](),
	"RoutingDraft":           reflect.TypeFor[RoutingDraft](),
	"RoutingDraftLink":       reflect.TypeFor[routingPreviewLink](),
	"PreviewSubject":         reflect.TypeFor[PreviewSubject](),
	"RoutingPreviewResult":   reflect.TypeFor[RoutingPreviewResult](),
	"RoutePreview":           reflect.TypeFor[RoutePreview](),
	"GroupPreview":           reflect.TypeFor[GroupPreview](),
	"SchedulePreview":        reflect.TypeFor[SchedulePreview](),
	"PreviewReason":          reflect.TypeFor[PreviewReason](),
	"CoolingWire":            reflect.TypeFor[CoolingWire](),
	"PlanItem":               reflect.TypeFor[routepolicy.PlanItem](),
	"PlanStep":               reflect.TypeFor[routepolicy.Step](),
	"ScheduleError":          reflect.TypeFor[routepolicy.ScheduleError](),
	"ConfigModel":            reflect.TypeFor[ConfigModel](),
	"ConfigSelectionResult":  reflect.TypeFor[ConfigSelectionResult](),
	"ConfigProvider":         reflect.TypeFor[ConfigProvider](),
	"ConfigAuth":             reflect.TypeFor[ConfigAuth](),
	"ConfigPreset":           reflect.TypeFor[ConfigPreset](),
	"PresetModel":            reflect.TypeFor[PresetModel](),
	"RouterModel":            reflect.TypeFor[configModelUpdate](),
	"RouterProviderModel":    reflect.TypeFor[credentials.RouterProviderModel](),
	"ConfigProviderModel":    reflect.TypeFor[ConfigProviderModel](),
	"RouterInstanceSpec":     reflect.TypeFor[credentials.RouterInstanceSpec](),
	"CapabilityValues":       reflect.TypeFor[credentials.CapabilityValues](),
	"EndpointCapabilities":   reflect.TypeFor[EndpointCapabilities](),
	"RouterLimits":           reflect.TypeFor[credentials.RouterLimits](),
	"RouterRate":             reflect.TypeFor[credentials.RouterRate](),
	"Capacity":               reflect.TypeFor[Capacity](),
	"CapacityScope":          reflect.TypeFor[CapacityScope](),
	"CapacityConcurrency":    reflect.TypeFor[CapacityConcurrency](),
	"CapacityRate":           reflect.TypeFor[CapacityRate](),
	"CapacityHold":           reflect.TypeFor[CapacityHold](),
	"RouterLink":             reflect.TypeFor[credentials.RouterLink](),
	"ConfigResult":           reflect.TypeFor[ConfigResult](),
	"ModelResult":            reflect.TypeFor[ModelResult](),
	"ConfigError":            reflect.TypeFor[ConfigError](),
	"RouteStats":             reflect.TypeOf(RouteStats{}),
	"SelectionResult":        reflect.TypeOf(SelectionResult{}),
	"SelectionPin":           reflect.TypeOf(SelectionPin{}),
	"SelectionError":         reflect.TypeOf(SelectionError{}),
	"ProviderConfig":         reflect.TypeOf(ProviderConfig{}),
	"ModelConfig":            reflect.TypeOf(ModelConfig{}),
	"ModelCapabilities":      reflect.TypeOf(ModelCapabilities{}),
	"EndpointConfig":         reflect.TypeOf(EndpointConfig{}),
	"OpenCodeLimit":          reflect.TypeOf(OpenCodeLimit{}),
	"UpstreamConfig":         reflect.TypeOf(UpstreamConfig{}),
	"SelectionSummary":       reflect.TypeOf(SelectionSummary{}),
	"ProviderStats":          reflect.TypeOf(ProviderStats{}),
	"CoreBuild":              reflect.TypeOf(CoreBuild{}),
	"CoreIdentity":           reflect.TypeOf(CoreIdentity{}),
	"ShutdownResult":         reflect.TypeOf(ShutdownResult{}),
	"LogResult":              reflect.TypeOf(LogResult{}),
	"Snapshot":               reflect.TypeOf(Snapshot{}),
	"Status":                 reflect.TypeOf(Status{}),
	"Settings":               reflect.TypeOf(Settings{}),
	"RoutingSession":         reflect.TypeOf(RoutingSession{}),
	"RoutingRequest":         reflect.TypeOf(RoutingRequest{}),
	"ClientSession":          reflect.TypeOf(ClientSession{}),
	"Usage":                  reflect.TypeOf(Usage{}),
	"Counts":                 reflect.TypeOf(Counts{}),
	"UsageToday":             reflect.TypeOf(UsageToday{}),
	"Truncated":              reflect.TypeOf(Truncated{}),
	"StrictScope":            reflect.TypeFor[strictselection.Scope](),
	"StrictScopeList":        reflect.TypeOf(StrictScopeList{}),
	"StrictSelection":        reflect.TypeFor[strictselection.Selection](),
	"StrictBinding":          reflect.TypeFor[strictselection.Binding](),
	"StrictCatalogEntry":     reflect.TypeFor[strictselection.CatalogEntry](),
	"StrictRegisterResult":   reflect.TypeFor[strictselection.ScopeRevision](),
	"StrictClaimResult":      reflect.TypeFor[strictselection.ClaimResult](),
	"StrictSelectionRead":    reflect.TypeOf(StrictSelectionRead{}),

	"ManagedTarget":                reflect.TypeFor[managedselection.Target](),
	"ManagedCapabilities":          reflect.TypeFor[managedselection.Capabilities](),
	"ManagedModel":                 reflect.TypeFor[managedselection.Model](),
	"ManagedCatalog":               reflect.TypeFor[managedselection.Catalog](),
	"ManagedPendingSelection":      reflect.TypeFor[managedselection.PendingSelection](),
	"ManagedCurrentBinding":        reflect.TypeFor[managedselection.CurrentBinding](),
	"ManagedScopeProjection":       reflect.TypeFor[managedselection.ScopeProjection](),
	"ManagedScopeList":             reflect.TypeFor[managedselection.ScopeList](),
	"ManagedPairRequest":           reflect.TypeFor[managedselection.PairRequest](),
	"ManagedPairResult":            reflect.TypeFor[managedselection.PairResult](),
	"ManagedSelectionRequest":      reflect.TypeFor[managedselection.SelectionRequest](),
	"ManagedRevokeResult":          reflect.TypeFor[managedselection.RevokeResult](),
	"ManagedCatalogPublishRequest": reflect.TypeFor[managedselection.CatalogPublishRequest](),
	"ManagedCatalogPublishResult":  reflect.TypeFor[managedselection.CatalogPublishResult](),
	"ManagedClaimRequest":          reflect.TypeFor[managedselection.ClaimRequest](),
	"ManagedClaimResponse":         reflect.TypeFor[managedselection.ClaimResponse](),
	"ManagedSendPermitRequest":     reflect.TypeFor[managedselection.SendPermitRequest](),
	"ManagedSendPermitResponse":    reflect.TypeFor[managedselection.SendPermitResponse](),
	"ManagedReleaseRequest":        reflect.TypeFor[managedselection.ReleaseRequest](),
	"ManagedReleaseResult":         reflect.TypeFor[managedselection.ReleaseResult](),
	"ManagedError":                 reflect.TypeFor[managedselection.ErrorBody](),
	"ManagedErrorResponse":         reflect.TypeFor[ManagedErrorResponse](),
}

// requestOnlySchemas are OpenAPI request projections that share a Go DTO with a
// response schema but intentionally relax presence of some fields.
var requestOnlySchemas = map[string]string{
	"PrivacySettingsInput": "PrivacySettings",
}

func readOpenAPI(t *testing.T) []byte {
	t.Helper()
	blob, err := os.ReadFile(filepath.Clean(openAPIPath))
	if err != nil {
		t.Fatalf("read OpenAPI document: %v", err)
	}
	return blob
}

func parseOpenAPISchemas(blob []byte) (map[string]map[string]any, error) {
	var document struct {
		Components struct {
			Schemas map[string]map[string]any `json:"schemas"`
		} `json:"components"`
	}
	if err := json.Unmarshal(blob, &document); err != nil {
		return nil, fmt.Errorf("OpenAPI document is not valid JSON/YAML: %w", err)
	}
	if len(document.Components.Schemas) == 0 {
		return nil, errors.New("OpenAPI document declares no schemas")
	}
	return document.Components.Schemas, nil
}

// ClientSession.id is one contract across SQL, Go, the OpenAPI document and the
// GUI decoder: 1..256 printable ASCII bytes (0x21..0x7e) without a comma. Check
// the document pattern against the owning Go predicate over every byte value and
// the boundaries, so a comma or a trailing newline cannot be accepted by only
// one side.
func TestOpenAPIClientSessionIDPattern(t *testing.T) {
	schemas, err := parseOpenAPISchemas(readOpenAPI(t))
	if err != nil {
		t.Fatal(err)
	}
	session, ok := schemas["ClientSession"]
	if !ok {
		t.Fatal("OpenAPI is missing ClientSession")
	}
	properties, ok := session["properties"].(map[string]any)
	if !ok {
		t.Fatal("ClientSession declares no properties")
	}
	idSchema, ok := properties["id"].(map[string]any)
	if !ok {
		t.Fatal("ClientSession is missing id")
	}
	pattern, ok := idSchema["pattern"].(string)
	if !ok || pattern == "" {
		t.Fatal("ClientSession.id declares no pattern")
	}
	if idSchema["minLength"] != float64(1) || idSchema["maxLength"] != float64(256) {
		t.Fatalf("ClientSession.id length bounds = %v/%v, want 1/256", idSchema["minLength"], idSchema["maxLength"])
	}
	minLength, maxLength := int(idSchema["minLength"].(float64)), int(idSchema["maxLength"].(float64))

	compiled, err := regexp.Compile(pattern)
	if err != nil {
		t.Fatalf("ClientSession.id pattern %q does not compile: %v", pattern, err)
	}
	cases := []string{
		"ses_01JABCDEFGHJKMNPQRSTVWXYZ",
		"ses_abc-123", "!", "~", "+", "-", ".", "0", "z",
		strings.Repeat("a", 256),
		strings.Repeat("a", 257),
		"ses_abc,def", "has space", "tab\there", "line\nbreak", "trailing\n",
		"\n", "ses_abc\x00tail", "\x00", "\x7f", "é", "OpenCode",
	}
	for b := 0; b <= 0xff; b++ {
		cases = append(cases, string(rune(b))) // one byte, including invalid UTF-8
	}
	for _, value := range cases {
		length := utf8.RuneCountInString(value)
		if got, want := compiled.MatchString(value) && length >= minLength && length <= maxLength, store.ValidClientSessionID(value); got != want {
			t.Errorf("ClientSession.id pattern %q match=%v for %q, Go predicate=%v", pattern, got, value, want)
		}
	}
}

// TestOpenAPIMatchesDTO proves the Go DTO and the OpenAPI 3.1 document agree on
// every property name, required-ness, nullability and JSON type. A divergence
// fails before any generated artifact can drift.
func TestOpenAPIMatchesDTO(t *testing.T) {
	schemas, err := parseOpenAPISchemas(readOpenAPI(t))
	if err != nil {
		t.Fatal(err)
	}
	reverse := make(map[reflect.Type]string, len(dtoSchemas))
	for name, typ := range dtoSchemas {
		reverse[typ] = name
	}

	for name, goType := range dtoSchemas {
		schema, ok := schemas[name]
		if !ok {
			t.Fatalf("OpenAPI is missing schema %q", name)
		}
		if _, union := schema["oneOf"]; union {
			checkOneOfFieldCoverage(t, name, goType, schema)
			continue
		}
		checkStructure(t, name, goType, schema, reverse)
	}
	for name, base := range requestOnlySchemas {
		checkRequestProjection(t, name, base, schemas)
	}
	if len(schemas) != len(dtoSchemas)+len(requestOnlySchemas) {
		t.Fatalf("OpenAPI declares %d schemas, Go declares %d plus %d request projections; no divergent schema may exist",
			len(schemas), len(dtoSchemas), len(requestOnlySchemas))
	}
}

// checkRequestProjection verifies that a request projection is structurally
// identical to its response schema except that one optional field is no longer
// required. The response schema stays strict.
func checkRequestProjection(t *testing.T, name, baseName string, schemas map[string]map[string]any) {
	t.Helper()
	schema, base := schemas[name], schemas[baseName]
	if schema == nil || base == nil {
		t.Fatalf("request projection %q or base %q is missing", name, baseName)
	}
	if schema["type"] != "object" || schema["additionalProperties"] != false {
		t.Fatalf("%s must be a closed object", name)
	}
	properties, ok := schema["properties"].(map[string]any)
	if !ok {
		t.Fatalf("%s has no properties", name)
	}
	baseProperties, ok := base["properties"].(map[string]any)
	if !ok || len(properties) != len(baseProperties) {
		t.Fatalf("%s properties differ from %s", name, baseName)
	}
	for key, want := range baseProperties {
		inShape, outShape := propertyShape(properties[key]), propertyShape(want)
		if key == "model_engine_threads" {
			// Input accepts 0 as the legacy spelling for the default, while a
			// response always reports the normalized 2-4 value.
			if inShape["minimum"] == float64(0) && outShape["minimum"] == float64(1) {
				delete(inShape, "minimum")
				delete(outShape, "minimum")
			}
		}
		if !reflect.DeepEqual(inShape, outShape) {
			t.Fatalf("%s.%s differs from %s", name, key, baseName)
		}
	}
	required := schemaStrings(schema["required"])
	baseRequired := schemaStrings(base["required"])
	if !required["enabled"] || required["allow_opaque_media"] || required["model_id"] ||
		required["model_engine"] || required["model_engine_threads"] {
		t.Fatalf("%s required set = %v", name, required)
	}
	delete(baseRequired, "allow_opaque_media")
	delete(baseRequired, "model_id")
	delete(baseRequired, "model_engine")
	delete(baseRequired, "model_engine_threads")
	if !reflect.DeepEqual(required, baseRequired) {
		t.Fatalf("%s required set = %v, want %v", name, required, baseRequired)
	}
}

func schemaStrings(raw any) map[string]bool {
	values, _ := raw.([]any)
	out := make(map[string]bool, len(values))
	for _, value := range values {
		if name, ok := value.(string); ok {
			out[name] = true
		}
	}
	return out
}

// propertyShape drops descriptive metadata so a request projection may explain
// a stricter response-side presence rule without diverging structurally.
func propertyShape(raw any) map[string]any {
	property, _ := raw.(map[string]any)
	out := make(map[string]any, len(property))
	for key, value := range property {
		if key != "description" {
			out[key] = value
		}
	}
	return out
}

func checkOneOfFieldCoverage(t *testing.T, name string, goType reflect.Type, schema map[string]any) {
	t.Helper()
	fields := make(map[string]bool, goType.NumField())
	wireFields := 0
	for i := 0; i < goType.NumField(); i++ {
		jsonName := strings.Split(goType.Field(i).Tag.Get("json"), ",")[0]
		if jsonName != "-" {
			fields[jsonName] = true
			wireFields++
		}
	}
	seen := make(map[string]bool, wireFields)
	branches, ok := schema["oneOf"].([]any)
	if !ok || len(branches) == 0 {
		t.Fatalf("%s has no union branches", name)
	}
	for _, raw := range branches {
		branch, ok := raw.(map[string]any)
		if !ok || branch["type"] != "object" {
			t.Fatalf("%s has a non-object union branch", name)
		}
		if closed, present := branch["additionalProperties"]; present && closed != false {
			t.Fatalf("%s has an invalid union branch", name)
		}
		properties, ok := branch["properties"].(map[string]any)
		if !ok {
			t.Fatalf("%s union branch has no properties", name)
		}
		for key := range properties {
			if !fields[key] {
				t.Fatalf("%s union branch has unknown Go field %q", name, key)
			}
			seen[key] = true
		}
	}
	if len(seen) != wireFields {
		t.Fatalf("%s union covers %d of %d wire fields", name, len(seen), wireFields)
	}
}

func checkStructure(t *testing.T, name string, goType reflect.Type, schema map[string]any, reverse map[reflect.Type]string) {
	t.Helper()
	properties, ok := schema["properties"].(map[string]any)
	if !ok {
		t.Fatalf("%s: schema has no properties", name)
	}
	requiredList, _ := schema["required"].([]any)
	required := make(map[string]bool, len(requiredList))
	for _, item := range requiredList {
		required[item.(string)] = true
	}
	wireFields := 0
	for i := 0; i < goType.NumField(); i++ {
		if goType.Field(i).IsExported() && strings.Split(goType.Field(i).Tag.Get("json"), ",")[0] != "-" {
			wireFields++
		}
	}
	if len(properties) != wireFields {
		t.Fatalf("%s: OpenAPI has %d properties, Go has %d wire fields", name, len(properties), wireFields)
	}
	for i := 0; i < goType.NumField(); i++ {
		field := goType.Field(i)
		if !field.IsExported() {
			continue
		}
		jsonName := strings.Split(field.Tag.Get("json"), ",")[0]
		if jsonName == "-" {
			continue
		}
		if jsonName == "" {
			t.Fatalf("%s: field %s has no json tag", name, field.Name)
		}
		property, ok := properties[jsonName].(map[string]any)
		if !ok {
			t.Fatalf("%s: OpenAPI is missing property %q", name, jsonName)
		}
		optional := strings.Contains(field.Tag.Get("json"), "omitempty")
		if goType == reflect.TypeFor[privacy.Settings]() && jsonName == "model_id" {
			// Response settings are resolved. Only input and disk may omit it.
			optional = false
		}
		if required[jsonName] == optional {
			t.Fatalf("%s.%s required-ness differs from Go", name, jsonName)
		}
		wantNullable := field.Type.Kind() == reflect.Ptr && (!optional || goType == reflect.TypeOf(Snapshot{}) && jsonName == "core")
		// These additive response facts accept null as well as omission; they
		// are not presence-only request fields like optional draft settings.
		if goType == reflect.TypeFor[Usage]() && jsonName == "reasoning_tokens" ||
			goType == reflect.TypeFor[RoutingRequest]() && (jsonName == "first_text_at_ms" || jsonName == "answer_generation_ms") ||
			goType == reflect.TypeFor[HistoryAttempt]() && (jsonName == "reasoning_tokens" || jsonName == "first_text_at_ms" || jsonName == "answer_generation_ms") {
			wantNullable = true
		}
		base := field.Type
		if field.Type.Kind() == reflect.Ptr {
			base = base.Elem()
		}
		// Optional draft settings are pointer-backed for presence, but explicit
		// null is rejected by the strict request decoder.
		if goType == reflect.TypeFor[privacy.PreviewRequest]() && jsonName == "settings" {
			wantNullable = false
		}
		// The managed-core facts are pointer-backed only to distinguish legacy
		// omission from a negotiated zero (Privacy Filter 0/0). They are never
		// null on the wire when the request opts in.
		if goType == reflect.TypeFor[privacy.ModelStatus]() && (jsonName == "cores" || jsonName == "efficiency_cores") {
			wantNullable = false
		}
		// SelectionSummary's marshaler emits null for absent internal IDs.
		if goType == reflect.TypeOf(SelectionSummary{}) && (jsonName == "current" || jsonName == "default") {
			wantNullable = true
		}
		// Capability members are tri-state: optional for presence on PUT, but an
		// explicit null is the inherited value everywhere.
		if goType == reflect.TypeFor[credentials.CapabilityValues]() {
			wantNullable = true
		}
		if goType == reflect.TypeFor[credentials.RouterInstanceSpec]() && (jsonName == "reasoning" || jsonName == "images") {
			wantNullable = true
		}
		primitive, refName, nullable := describeProperty(property)
		// UsageCoverage.terminal_cap is a required output that this Core can only
		// emit as null; the pointer keeps the zero value explicit, but the wire
		// schema must not advertise an integer no producer can send.
		if goType == reflect.TypeFor[UsageCoverage]() && jsonName == "terminal_cap" {
			if primitive != "null" || nullable {
				t.Fatalf("%s.%s must be a null-only value, schema says %q nullable=%v", name, jsonName, primitive, nullable)
			}
			continue
		}
		if nullable != wantNullable {
			t.Fatalf("%s.%s nullable = %v, Go says %v", name, jsonName, nullable, wantNullable)
		}
		if base == reflect.TypeFor[time.Time]() {
			if primitive != "string" {
				t.Fatalf("%s.%s time type = %q", name, jsonName, primitive)
			}
			continue
		}
		if strings.Contains(field.Tag.Get("json"), ",string") {
			if primitive != "string" {
				t.Fatalf("%s.%s must use JSON string encoding", name, jsonName)
			}
			continue
		}
		switch base.Kind() {
		case reflect.Map:
			if primitive != "object" || base.Key().Kind() != reflect.String {
				t.Fatalf("%s.%s must be a string-keyed object", name, jsonName)
			}
			if goType == reflect.TypeFor[privacy.PrivacyDocument]() && jsonName == "models" {
				properties, _ := property["properties"].(map[string]any)
				required := schemaStrings(property["required"])
				if len(properties) != 2 || len(required) != 2 || property["additionalProperties"] != false {
					t.Fatal("PrivacyDocument.models must contain exactly both selections")
				}
				for _, id := range []string{privacy.ModelAstrLinkGuard, privacy.ModelPrivacyFilter} {
					entry, _ := properties[id].(map[string]any)
					_, ref, _ := describeProperty(entry)
					entryFields, _ := entry["properties"].(map[string]any)
					identity, _ := entryFields["model_id"].(map[string]any)
					if !required[id] || ref != reverse[base.Elem()] || identity["const"] != id {
						t.Fatalf("PrivacyDocument.models.%s must fix its model_id and require full status", id)
					}
				}
				continue
			}
			values, _ := property["additionalProperties"].(map[string]any)
			if base.Elem() == reflect.TypeFor[json.RawMessage]() {
				if property["additionalProperties"] != true {
					t.Fatal("body must retain arbitrary JSON values")
				}
				continue
			}
			valuePrimitive, valueRef, _ := describeProperty(values)
			if base.Elem().Kind() == reflect.Struct {
				if valueRef != reverse[base.Elem()] {
					t.Fatalf("%s.%s map value ref mismatch", name, jsonName)
				}
				continue
			}
			if valuePrimitive != jsonPrimitive(base.Elem().Kind()) {
				t.Fatalf("%s.%s map value type mismatch", name, jsonName)
			}
		case reflect.Struct:
			if base == reflect.TypeFor[time.Time]() {
				if primitive != "string" {
					t.Fatalf("%s.%s must be a time string", name, jsonName)
				}
				continue
			}
			wantRef := reverse[base]
			if base == reflect.TypeFor[privacy.Settings]() &&
				(goType == reflect.TypeFor[privacy.UpdateRequest]() || goType == reflect.TypeFor[privacy.PreviewRequest]()) {
				wantRef = "PrivacySettingsInput"
			}
			if refName != wantRef {
				t.Fatalf("%s.%s ref = %q, want %q", name, jsonName, refName, wantRef)
			}
		case reflect.Slice:
			if primitive != "array" {
				t.Fatalf("%s.%s is a Go slice but OpenAPI type is %q", name, jsonName, primitive)
			}
			items := schemaArrayItems(property)
			itemPrimitive, itemRef, _ := describeProperty(items)
			element := base.Elem()
			if element.Kind() == reflect.Struct {
				if goType == reflect.TypeFor[RoutingDraft]() && jsonName == "links" {
					// RouterLink is the callback representation; the strict wire
					// overlay is partial and excludes all retired link fields.
					if itemRef != "RoutingDraftLink" {
						t.Fatal("draft links must use the strict overlay schema")
					}
					continue
				}
				if itemRef != reverse[element] {
					t.Fatalf("%s.%s[] ref = %q, want %q", name, jsonName, itemRef, reverse[element])
				}
			} else if itemPrimitive != jsonPrimitive(element.Kind()) {
				t.Fatalf("%s.%s[] type = %q, want %q", name, jsonName, itemPrimitive, jsonPrimitive(element.Kind()))
			}
		default:
			if primitive != jsonPrimitive(base.Kind()) {
				t.Fatalf("%s.%s type = %q, want %q", name, jsonName, primitive, jsonPrimitive(base.Kind()))
			}
		}
	}
}

// schemaArrayItems returns the items schema of a plain or nullable array. A
// pointer-to-slice Go field is a required nullable array, whose array branch
// carries the item schema.
func schemaArrayItems(property map[string]any) map[string]any {
	if items, ok := property["items"].(map[string]any); ok {
		return items
	}
	anyOf, _ := property["anyOf"].([]any)
	for _, raw := range anyOf {
		branch, _ := raw.(map[string]any)
		if branch["type"] != "array" {
			continue
		}
		items, _ := branch["items"].(map[string]any)
		return items
	}
	return nil
}

// describeProperty resolves a property's JSON primitive type, referenced schema
// name and nullability, unwrapping anyOf/type-array null unions.
func describeProperty(property map[string]any) (primitive, refName string, nullable bool) {
	if property == nil {
		return "", "", false
	}
	if anyOf, ok := property["anyOf"].([]any); ok {
		var base map[string]any
		for _, item := range anyOf {
			candidate := item.(map[string]any)
			if candidate["type"] == "null" {
				nullable = true
				continue
			}
			base = candidate
		}
		primitive, refName, _ = describeProperty(base)
		return primitive, refName, nullable
	}
	if ref, ok := property["$ref"].(string); ok {
		return "object", ref[strings.LastIndex(ref, "/")+1:], nullable
	}
	switch value := property["type"].(type) {
	case string:
		if value == "array" {
			return "array", "", nullable
		}
		return value, "", nullable
	case []any:
		for _, item := range value {
			text := item.(string)
			if text == "null" {
				nullable = true
				continue
			}
			primitive = text
		}
		return primitive, "", nullable
	}
	return "", "", nullable
}

func jsonPrimitive(kind reflect.Kind) string {
	switch kind {
	case reflect.String:
		return "string"
	case reflect.Bool:
		return "boolean"
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		return "integer"
	case reflect.Float32, reflect.Float64:
		return "number"
	case reflect.Slice, reflect.Array:
		// Map values of slice type are ordinary JSON arrays on the wire.
		return "array"
	default:
		return kind.String()
	}
}

// TestGeneratedTypeScriptZeroDiff regenerates schema.d.ts from the OpenAPI
// document and compares it byte-for-byte with the committed file.
func TestGeneratedTypeScriptZeroDiff(t *testing.T) {
	// C-D6 freezes the v2 TUI artifact; v3 is checked against Go above.
	frozen, err := os.ReadFile("../../api/control.v2.openapi.yaml")
	if err != nil {
		t.Fatal(err)
	}
	generated, err := generateSchemaTS(frozen)
	if err != nil {
		t.Fatal(err)
	}
	// One canonical final newline: no trailing blank line at EOF.
	if !bytes.HasSuffix(generated, []byte("\n")) || bytes.HasSuffix(generated, []byte("\n\n")) {
		t.Fatalf("generated schema must end in exactly one final newline: %q", generated[len(generated)-4:])
	}
	if *updateSchema {
		t.Fatal("C-D6: the v2 TUI artifact is frozen; do not regenerate it")
	}
	onDisk, err := os.ReadFile(filepath.Clean(schemaTSPath))
	if err != nil {
		t.Fatalf("generated schema missing; run go test ./internal/control -update-schema: %v", err)
	}
	if !bytes.Equal(onDisk, generated) {
		t.Fatalf("schema.d.ts is not the generated artifact; run go test ./internal/control -update-schema")
	}
}

// generateSchemaTS emits one TypeScript interface per OpenAPI component. Schema
// and property names are sorted so the output is deterministic.
func generateSchemaTS(openapi []byte) ([]byte, error) {
	schemas, err := parseOpenAPISchemas(openapi)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(schemas))
	for name := range schemas {
		names = append(names, name)
	}
	sort.Strings(names)

	var builder strings.Builder
	builder.WriteString("// Code generated from api/control.openapi.yaml. DO NOT EDIT.\n\n")
	interfaces := make([]string, 0, len(names))
	for _, name := range names {
		schema := schemas[name]
		properties, ok := schema["properties"].(map[string]any)
		if !ok {
			return nil, fmt.Errorf("schema %s has no properties", name)
		}
		propertyNames := make([]string, 0, len(properties))
		for property := range properties {
			propertyNames = append(propertyNames, property)
		}
		sort.Strings(propertyNames)
		var block strings.Builder
		block.WriteString("export interface " + name + " {\n")
		for _, property := range propertyNames {
			block.WriteString("  " + property + ": " + tsType(properties[property].(map[string]any)) + "\n")
		}
		block.WriteString("}\n")
		interfaces = append(interfaces, block.String())
	}
	// Exactly one blank line between interfaces and one canonical final newline.
	builder.WriteString(strings.Join(interfaces, "\n"))
	return []byte(builder.String()), nil
}

func tsType(schema map[string]any) string {
	if schema == nil {
		return "unknown"
	}
	if anyOf, ok := schema["anyOf"].([]any); ok {
		base := ""
		nullable := false
		for _, item := range anyOf {
			candidate := item.(map[string]any)
			if candidate["type"] == "null" {
				nullable = true
				continue
			}
			base = tsType(candidate)
		}
		if nullable {
			return base + " | null"
		}
		return base
	}
	if ref, ok := schema["$ref"].(string); ok {
		return ref[strings.LastIndex(ref, "/")+1:]
	}
	switch value := schema["type"].(type) {
	case string:
		return tsPrimitive(value, schema)
	case []any:
		base := ""
		nullable := false
		for _, item := range value {
			text := item.(string)
			if text == "null" {
				nullable = true
				continue
			}
			base = tsPrimitive(text, schema)
		}
		if nullable {
			return base + " | null"
		}
		return base
	}
	return "unknown"
}

func tsPrimitive(kind string, schema map[string]any) string {
	switch kind {
	case "string":
		return "string"
	case "integer", "number":
		return "number"
	case "boolean":
		return "boolean"
	case "array":
		items, _ := schema["items"].(map[string]any)
		return tsType(items) + "[]"
	case "object":
		if values, ok := schema["additionalProperties"].(map[string]any); ok {
			return "Record<string, " + tsType(values) + ">"
		}
		return "unknown"
	default:
		return "unknown"
	}
}

func TestRoutingPolicyOpenAPIUnionAndStateContracts(t *testing.T) {
	schemas, err := parseOpenAPISchemas(readOpenAPI(t))
	if err != nil {
		t.Fatal(err)
	}
	branches := func(name string) []map[string]any {
		t.Helper()
		schema, ok := schemas[name]
		if !ok {
			t.Fatalf("missing schema %s", name)
		}
		rows, ok := schema["oneOf"].([]any)
		if !ok || len(rows) == 0 {
			t.Fatalf("%s is not a closed union", name)
		}
		out := make([]map[string]any, len(rows))
		for i, row := range rows {
			out[i] = row.(map[string]any)
		}
		return out
	}
	accepts := func(branch map[string]any, sample map[string]any, allowOpen bool) bool {
		t.Helper()
		if branch["type"] != "object" {
			return false
		}
		if closed, ok := branch["additionalProperties"]; ok && closed != false {
			return false
		} else if !ok && !allowOpen {
			return false
		}
		if forbidden, ok := branch["not"].(map[string]any); ok {
			for _, raw := range forbidden["anyOf"].([]any) {
				required := raw.(map[string]any)["required"].([]any)
				if _, present := sample[required[0].(string)]; present {
					return false
				}
			}
		}
		props := branch["properties"].(map[string]any)
		required, _ := branch["required"].([]any)
		for _, key := range required {
			if _, ok := sample[key.(string)]; !ok {
				return false
			}
		}
		for key, value := range sample {
			property, ok := props[key].(map[string]any)
			if !ok {
				if allowOpen {
					continue
				}
				return false
			}
			if constant, ok := property["const"]; ok && constant != value {
				return false
			}
			if forbidden, ok := property["not"].(map[string]any); ok {
				if constant, ok := forbidden["const"]; ok && constant == value {
					return false
				}
			}
			if values, ok := value.([]any); ok {
				if minimum, ok := property["minItems"].(float64); ok && float64(len(values)) < minimum {
					return false
				}
				if maximum, ok := property["maxItems"].(float64); ok && float64(len(values)) > maximum {
					return false
				}
				if contains, ok := property["contains"].(map[string]any); ok {
					found := false
					for _, item := range values {
						found = found || item == contains["const"]
					}
					if !found {
						return false
					}
				}
			}
		}
		return true
	}
	match := func(union []map[string]any, sample map[string]any, allowOpen bool) bool {
		for _, branch := range union {
			if accepts(branch, sample, allowOpen) {
				return true
			}
		}
		return false
	}
	matches := func(union []map[string]any, sample map[string]any) bool { return match(union, sample, false) }
	condition := branches("ScheduleCondition")
	for _, key := range []string{"all", "any", "weekday", "time", "date"} {
		found := false
		for _, branch := range condition {
			required, _ := branch["required"].([]any)
			if len(required) == 1 && required[0] == key {
				found = true
				property := branch["properties"].(map[string]any)[key].(map[string]any)
				switch key {
				case "all", "any":
					if property["minItems"] != float64(1) || property["maxItems"] != float64(128) || property["items"].(map[string]any)["$ref"] != "#/components/schemas/ScheduleCondition" {
						t.Fatalf("condition %s count/ref missing", key)
					}
				case "weekday":
					if property["minItems"] != float64(1) || property["maxItems"] != float64(7) || property["uniqueItems"] != true {
						t.Fatal("weekday count missing")
					}
				case "time":
					if property["$ref"] != "#/components/schemas/ScheduleTimeCondition" {
						t.Fatal("time ref missing")
					}
				case "date":
					if property["$ref"] != "#/components/schemas/ScheduleDateCondition" {
						t.Fatal("date ref missing")
					}
				}
			}
		}
		if !found {
			t.Fatalf("condition branch %s missing or not single-key", key)
		}
	}
	if matches(condition, map[string]any{"all": []any{}, "weekday": []any{float64(1)}}) {
		t.Fatal("mixed condition matched a closed branch")
	}
	if matches(condition, map[string]any{"all": []any{}, "any": []any{map[string]any{"weekday": []any{float64(1)}}}}) {
		t.Fatal("empty all matched")
	}
	next := branches("NextChangeWire")
	if !matches(next, map[string]any{"state": "known", "at": "2026-10-26T10:00:00Z"}) {
		t.Fatal("known change must not require a target")
	}
	if matches(next, map[string]any{"state": "unavailable"}) {
		t.Fatal("unavailable without reason matched")
	}
	if !matches(next, map[string]any{"state": "none_until", "checked_until": "2027-10-26T10:00:00Z"}) {
		t.Fatal("none_until branch missing")
	}
	if schemas["ConfigDocument"]["properties"].(map[string]any)["groups"].(map[string]any)["maxItems"] != float64(64) ||
		schemas["ConfigDocument"]["properties"].(map[string]any)["schedules"].(map[string]any)["maxItems"] != float64(64) {
		t.Fatal("declaration count missing")
	}
	date := schemas["ScheduleDateCondition"]["properties"].(map[string]any)["values"].(map[string]any)
	if date["maxItems"] != float64(512) {
		t.Fatal("date value count missing")
	}
	selectionError, ok := schemas["SelectionError"]
	if !ok || selectionError["type"] != "object" {
		t.Fatal("selection error must be one object shape")
	}
	if _, union := selectionError["oneOf"]; union {
		t.Fatal("selection error must not be a union")
	}
	required, _ := selectionError["required"].([]any)
	if len(required) != 2 || required[0] != "code" || required[1] != "message" {
		t.Fatal("selection error must require exactly code and message")
	}
}
