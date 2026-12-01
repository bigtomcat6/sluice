package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"sluice/internal/control"
	"sluice/internal/platform"
	"sluice/internal/privacy"
	"sluice/internal/privacy/journal"
	"sluice/internal/privacy/pii"
)

func privacyHTTPFixture(t *testing.T, opts privacy.RepositoryOptions, model privacy.ModelManager) (*privacyControl, *privacy.Repository) {
	p, repo, _ := privacyHTTPFixtureState(t, opts, model)
	return p, repo
}
func privacyHTTPFixtureState(t *testing.T, opts privacy.RepositoryOptions, model privacy.ModelManager) (*privacyControl, *privacy.Repository, string) {
	t.Helper()
	containerPath := t.TempDir()
	if os.Chmod(containerPath, 0700) != nil {
		t.Fatal("private fixture")
	}
	container, err := os.OpenRoot(containerPath)
	if err != nil {
		t.Fatal("container fixture")
	}
	t.Cleanup(func() { _ = container.Close() })
	state := filepath.Join(containerPath, "state")
	if os.Mkdir(state, 0700) != nil {
		t.Fatal("state fixture")
	}
	opts.DurableAncestor = container
	repo, err := privacy.OpenRepository(state, opts)
	if err != nil {
		t.Fatal("repository fixture")
	}
	t.Cleanup(func() { _ = repo.Close() })
	svc, err := privacy.NewService(context.Background(), repo, privacy.ServiceDeps{Model: model})
	if err != nil {
		t.Fatal("service fixture")
	}
	t.Cleanup(func() { _ = svc.Close(context.Background()) })
	j, err := journal.Open(context.Background(), filepath.Join(state, "privacy", "masking"), journal.Options{})
	if err != nil {
		t.Fatal("journal fixture")
	}
	t.Cleanup(func() { _ = j.Close(context.Background()) })
	return newPrivacyControl(svc, j).(*privacyControl), repo, state
}

func privacyRequest(t *testing.T, h http.Handler, method, path string, body []byte) *httptest.ResponseRecorder {
	t.Helper()
	return privacyRequestHeaders(t, h, method, path, body, nil)
}
func privacyRequestHeaders(t *testing.T, h http.Handler, method, path string, body []byte, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(method, path, bytes.NewReader(body))
	r.Host = "127.0.0.1:8788"
	r.Header.Set("Authorization", "Bearer control")
	for name, value := range headers {
		r.Header.Set(name, value)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("missing no-store")
	}
	if w.Code >= 400 {
		if w.Header().Get("X-Request-ID") == "" {
			t.Fatal("missing safe correlation ID")
		}
		if bytes.Contains(w.Body.Bytes(), []byte("synthetic_sensitive")) {
			t.Fatal("unsafe error")
		}
	}
	return w
}

type privacyHTTPSource struct{}

func (privacyHTTPSource) Latest(context.Context) (control.Snapshot, error) {
	return control.Snapshot{}, nil
}
func privacyWrapped(p *privacyControl) http.Handler {
	return control.WithPrivacy(control.NewHandler(privacyHTTPSource{}, "control", "127.0.0.1:8788"), p)
}
func privacyPut(t *testing.T, p *privacyControl, in privacy.UpdateRequest) *httptest.ResponseRecorder {
	t.Helper()
	raw, err := json.Marshal(in)
	if err != nil {
		t.Fatal("encode fixture")
	}
	return privacyRequest(t, privacyWrapped(p), "PUT", "/api/v3/privacy", raw)
}
func privacyDocument(t *testing.T, w *httptest.ResponseRecorder) privacy.PrivacyDocument {
	t.Helper()
	var doc privacy.PrivacyDocument
	if json.Unmarshal(w.Body.Bytes(), &doc) != nil {
		t.Fatal("decode document")
	}
	return doc
}

func TestPrivacyControlStrictLimits(t *testing.T) {
	p, _ := privacyHTTPFixture(t, privacy.RepositoryOptions{}, nil)
	h := privacyWrapped(p)
	before := p.service.Inspect()
	for i, raw := range [][]byte{[]byte(`{"base_revision":"r","settings":{}}`), []byte(`{"base_revision":"r","base_revision":"x","settings":{}}`), []byte(`{"base_revision":"r","settings":null}`), []byte(strings.Repeat(" ", (256<<10)+1))} {
		w := privacyRequest(t, h, "PUT", "/api/v3/privacy", raw)
		if w.Code != 400 && w.Code != 413 {
			t.Errorf("case=%d status=%d", i, w.Code)
		}
	}
	if p.service.Inspect().Revision != before.Revision {
		t.Fatal("invalid write committed")
	}
	in := privacy.UpdateRequest{BaseRevision: before.Revision, Settings: before.Settings}
	w := privacyPut(t, p, in)
	if w.Code != 200 {
		t.Fatalf("valid status=%d", w.Code)
	}
	got := privacyDocument(t, w)
	if got.Revision == before.Revision || !got.Available || got.WarningCode != "" || got.ErrorCode != "" {
		t.Fatal("bad committed document")
	}
	if privacyPut(t, p, in).Code != 409 {
		t.Fatal("old base retried")
	}
	for _, count := range []int{16 << 10, (16 << 10) + 1} {
		raw, _ := json.Marshal(privacy.PreviewRequest{BaseRevision: got.Revision, Text: strings.Repeat("x", count)})
		w := privacyRequest(t, h, "POST", "/api/v3/privacy/preview", raw)
		want := 200
		if count > 16<<10 {
			want = 413
		}
		if w.Code != want {
			t.Errorf("text_len=%d status=%d", count, w.Code)
		}
	}
	draft := got.Settings
	draft.Personal = true
	draft.Enabled = true
	var text strings.Builder
	for i := range 540 {
		fmt.Fprintf(&text, "user%d@privacytest.com ", i)
	}
	raw, _ := json.Marshal(privacy.PreviewRequest{BaseRevision: got.Revision, Text: text.String(), Settings: &draft})
	preview := privacyRequest(t, h, "POST", "/api/v3/privacy/preview", raw)
	var result privacy.PreviewResult
	if preview.Code != 200 || json.Unmarshal(preview.Body.Bytes(), &result) != nil || len(result.Hits) != 512 || !result.Truncated || !result.Simulation || preview.Body.Len() > 1<<20 {
		t.Fatalf("preview status=%d hits=%d bytes=%d", preview.Code, len(result.Hits), preview.Body.Len())
	}
	if p.service.Inspect().Revision != got.Revision {
		t.Fatal("preview saved draft")
	}
	for _, query := range []string{"limit=201", "limit=0", "days=31", "days=0", "cursor=" + strings.Repeat("a", 257), "by=unknown", "action=unknown"} {
		w := privacyRequest(t, h, "GET", "/api/v3/privacy/masking/records?"+query, nil)
		if w.Code != 400 && w.Code != 404 {
			t.Errorf("invalid query status=%d", w.Code)
		}
	}
	// The successful privacy document response cap is exact. Padding with "x"
	// keeps the encoded size equal to the input size, without JSON escaping.
	atLimit := p.service.Inspect()
	atLimit.Settings.UnmaskedProviders = []string{""}
	base, marshalErr := json.Marshal(atLimit)
	if marshalErr != nil {
		t.Fatal("response budget fixture")
	}
	atLimit.Settings.UnmaskedProviders[0] = strings.Repeat("x", 264192-len(base))
	rawAtLimit, marshalErr := json.Marshal(atLimit)
	if marshalErr != nil || len(rawAtLimit) != 264192 {
		t.Fatalf("at-limit document: bytes=%d err=%v", len(rawAtLimit), marshalErr)
	}
	overLimit := atLimit
	overLimit.Settings.UnmaskedProviders = []string{atLimit.Settings.UnmaskedProviders[0] + "x"}
	// Encoded limits include escaping, and headers are not committed first.
	for _, tc := range []struct {
		budget int
		value  any
		want   int
	}{{256 << 10, strings.Repeat("<", 50000), 413}, {1 << 20, strings.Repeat("<", 180000), 413}, {8 << 20, control.PrivacyRevealResult{Value: strings.Repeat("<", 1500000)}, 413}, {8 << 20, control.PrivacyRevealResult{Value: strings.Repeat("x", 300000)}, 200}, {264192, atLimit, 200}, {264192, overLimit, 413}} {
		w := httptest.NewRecorder()
		privacyJSON(w, 200, tc.value, tc.budget)
		if w.Code != tc.want {
			t.Errorf("budget=%d status=%d", tc.budget, w.Code)
		}
	}
}

func TestPrivacyControlProjectedBudgetBeforeCommit(t *testing.T) {
	p, _ := privacyHTTPFixture(t, privacy.RepositoryOptions{}, nil)
	h := privacyWrapped(p)
	// A strict, valid PUT can fit while the complete GET document cannot.
	// Escaping counts as bytes, and the pre-commit projection reserves the
	// worst-case model progress, so the rejection boundary sits below the raw
	// request cap. Find the first rejection after a widened response.
	settingsAt := func(base privacy.Settings, escaped int) privacy.Settings {
		base.Words = nil
		base.Allow = nil
		remaining := escaped
		for i := range 400 {
			n := min(remaining, 250)
			remaining -= n
			word := fmt.Sprintf("%04d", i) + strings.Repeat("<", n) + strings.Repeat("x", 250-n)
			if i < 200 {
				base.Words = append(base.Words, word)
			} else {
				base.Allow = append(base.Allow, word)
			}
		}
		return base
	}
	widened := false
	for escaped := 31625; escaped < 33000; escaped += 25 {
		before := p.service.Inspect()
		raw, err := json.Marshal(privacy.UpdateRequest{BaseRevision: before.Revision, Settings: settingsAt(before.Settings, escaped)})
		if err != nil || len(raw) > 256<<10 {
			t.Fatalf("strict budget fixture: bytes=%d err=%v", len(raw), err)
		}
		if _, err := privacy.DecodeUpdateRequest(raw); err != nil {
			t.Fatal("strict budget fixture invalid")
		}
		w := privacyRequest(t, h, "PUT", "/api/v3/privacy", raw)
		switch w.Code {
		case 200:
			if w.Body.Len() > 264192 {
				t.Fatalf("accepted document exceeds cap: bytes=%d", w.Body.Len())
			}
			widened = w.Body.Len() > 256<<10
			if widened {
				get := privacyRequest(t, h, "GET", "/api/v3/privacy", nil)
				if get.Code != 200 || get.Body.Len() != w.Body.Len() {
					t.Fatalf("widened GET status=%d bytes=%d; want 200/%d", get.Code, get.Body.Len(), w.Body.Len())
				}
			}
		case 413:
			if !widened {
				t.Fatal("projection rejected before a widened document was accepted")
			}
			if p.service.Inspect().Revision != before.Revision || !p.service.Inspect().Available {
				t.Fatal("projection committed")
			}
			return
		default:
			t.Fatalf("projected budget status=%d", w.Code)
		}
	}
	t.Fatal("projected budget fixture not reached")
}

func TestPrivacyControlNormalizedProjectedBudget(t *testing.T) {
	p, _ := privacyHTTPFixture(t, privacy.RepositoryOptions{}, nil)
	before := p.service.Inspect()
	s := before.Settings
	s.Actions = map[string]string{}
	// Numeric kinds gain CUSTOM_ during canonicalization. Check the actual
	// candidate rather than assuming raw settings are the saved projection.
	for i := range 12500 {
		s.Actions[fmt.Sprintf("%05d", i)] = "mask"
	}
	w := privacyPut(t, p, privacy.UpdateRequest{BaseRevision: before.Revision, Settings: s})
	if w.Code != 413 || p.service.Inspect().Revision != before.Revision || !p.service.Inspect().Available {
		t.Fatalf("normalized projection status=%d", w.Code)
	}
}

func TestPrivacyControlEncodedUpdateOversize(t *testing.T) {
	p, _ := privacyHTTPFixture(t, privacy.RepositoryOptions{}, nil)
	before := p.service.Inspect()
	s := before.Settings
	for i := range 400 {
		word := fmt.Sprintf("%04d", i) + strings.Repeat("<", 250)
		if i < 200 {
			s.Words = append(s.Words, word)
		} else {
			s.Allow = append(s.Allow, word)
		}
	}
	var raw bytes.Buffer
	encoder := json.NewEncoder(&raw)
	encoder.SetEscapeHTML(false)
	if encoder.Encode(privacy.UpdateRequest{BaseRevision: before.Revision, Settings: s}) != nil || raw.Len() > 256<<10 {
		t.Fatal("encoded budget fixture")
	}
	w := privacyRequest(t, privacyWrapped(p), "PUT", "/api/v3/privacy", raw.Bytes())
	if w.Code != 413 || p.service.Inspect().Revision != before.Revision || !p.service.Inspect().Available {
		t.Fatalf("encoded update status=%d", w.Code)
	}
}

func TestPrivacyControlRecordScopeAndCoverage(t *testing.T) {
	p, _ := privacyHTTPFixture(t, privacy.RepositoryOptions{}, nil)
	h := privacyWrapped(p)
	doc := p.service.Inspect()
	s := doc.Settings
	s.Enabled = true
	s.Words = []string{"synthetic_sensitive"}
	if w := privacyPut(t, p, privacy.UpdateRequest{BaseRevision: doc.Revision, Settings: s}); w.Code != 200 {
		t.Fatal("enable fixture")
	}
	for _, id := range []string{"first", "second"} {
		policy := p.service.Freeze()
		meta := privacy.RequestMeta{RequestID: id, LinkID: "link", ProviderID: "provider", PublicModel: "model", StartedAt: time.Now()}
		ticket := p.journal.Begin(meta, policy)
		text := "synthetic_sensitive"
		if id == "second" {
			text = "safe text"
		}
		raw, _ := json.Marshal(map[string]string{"content": text})
		prepared, err := p.service.Prepare(context.Background(), policy, meta, raw)
		if err != nil {
			t.Fatal("prepare fixture")
		}
		ticket.Prepared(prepared)
		ticket.Dispatched()
		ticket.Finish(journal.Outcome{DispatchAttempted: true})
		prepared.Close()
	}
	for _, path := range []string{"/api/v3/privacy/masking/summary", "/api/v3/privacy/masking/records", "/api/v3/privacy/masking/records/first", "/api/v3/privacy/masking/records/first/payload"} {
		if w := privacyRequest(t, h, "GET", path, nil); w.Code != 200 {
			t.Fatalf("route status=%d", w.Code)
		}
	}
	record, err := p.journal.Get(context.Background(), "first")
	if err != nil || len(record.Values) == 0 {
		t.Fatal("record fixture")
	}
	raw, _ := json.Marshal(control.PrivacyRevealRequest{HitID: record.Values[0].ID})
	if w := privacyRequest(t, h, "POST", "/api/v3/privacy/masking/records/first/reveal", raw); w.Code != 200 {
		t.Fatal("owned reveal failed")
	}
	if w := privacyRequest(t, h, "POST", "/api/v3/privacy/masking/records/second/reveal", raw); w.Code != 410 {
		t.Fatalf("cross record status=%d", w.Code)
	}
	if w := privacyRequest(t, h, "POST", "/api/v3/privacy/masking/clear", nil); w.Code != 200 {
		t.Fatalf("clear status=%d", w.Code)
	}
	if w := privacyRequest(t, h, "GET", "/api/v3/privacy/masking/records/first/payload", nil); w.Code != 410 {
		t.Fatalf("evicted status=%d", w.Code)
	}
}

func TestPrivacyControlPageBudgetsAndNullability(t *testing.T) {
	p, _ := privacyHTTPFixture(t, privacy.RepositoryOptions{}, nil)
	h := privacyWrapped(p)
	for i := range 205 {
		id := fmt.Sprintf("record-%03d", i)
		ticket := p.journal.Begin(privacy.RequestMeta{RequestID: id, StartedAt: time.Now(), ProviderID: fmt.Sprintf("provider-%03d", i), LinkID: fmt.Sprintf("link-%03d", i)}, p.service.Freeze())
		ticket.Finish(journal.Outcome{})
	}
	for _, tc := range []struct {
		query string
		want  int
	}{{"", 50}, {"?limit=200", 200}} {
		w := privacyRequest(t, h, "GET", "/api/v3/privacy/masking/records"+tc.query, nil)
		var page journal.Page
		if w.Code != 200 || w.Body.Len() > 256<<10 || json.Unmarshal(w.Body.Bytes(), &page) != nil || len(page.Records) != tc.want || page.Coverage == "" || !page.Truncated || len(page.NextCursor) > 256 {
			t.Fatalf("page status=%d rows=%d bytes=%d", w.Code, len(page.Records), w.Body.Len())
		}
		if w := privacyRequest(t, h, "GET", "/api/v3/privacy/masking/records?cursor="+page.NextCursor, nil); w.Code != 200 {
			t.Fatal("bounded cursor refused")
		}
	}
	w := privacyRequest(t, h, "GET", "/api/v3/privacy/masking/records/record-000", nil)
	var obj map[string]json.RawMessage
	if json.Unmarshal(w.Body.Bytes(), &obj) != nil {
		t.Fatal("record wire")
	}
	for _, field := range []string{"model_artifact", "masking_us", "model_wait_us", "upstream_status", "downstream_status"} {
		if string(obj[field]) != "null" {
			t.Fatal("unknown record fact not null")
		}
	}
	w = privacyRequest(t, h, "GET", "/api/v3/privacy/masking/summary", nil)
	var summary journal.Summary
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &summary) != nil || len(summary.ByProvider) > 200 || len(summary.ByLink) > 200 || !summary.Truncated || summary.Coverage == "" || w.Body.Len() > 256<<10 {
		t.Fatal("summary bounds/coverage")
	}
}

func TestPrivacyControlPayloadEncodedLimit(t *testing.T) {
	p, _ := privacyHTTPFixture(t, privacy.RepositoryOptions{}, nil)
	before := p.service.Inspect()
	s := before.Settings
	s.Enabled = true
	s.Secrets = false
	s.Words = []string{"synthetic-sensitive"}
	s.Actions = map[string]string{"TERM": "warn"}
	if w := privacyPut(t, p, privacy.UpdateRequest{BaseRevision: before.Revision, Settings: s}); w.Code != 200 {
		t.Fatal("warn fixture")
	}
	policy := p.service.Freeze()
	meta := privacy.RequestMeta{RequestID: "encoded-large", StartedAt: time.Now()}
	ticket := p.journal.Begin(meta, policy)
	raw := []byte(`{"content":"synthetic-sensitive ` + strings.Repeat("<", 1500000) + `"}`)
	prepared, err := p.service.Prepare(context.Background(), policy, meta, raw)
	if err != nil {
		t.Fatal("large body fixture")
	}
	defer prepared.Close()
	ticket.Prepared(prepared)
	ticket.Dispatched()
	ticket.Finish(journal.Outcome{DispatchAttempted: true})
	w := privacyRequest(t, privacyWrapped(p), "GET", "/api/v3/privacy/masking/records/encoded-large/payload", nil)
	if w.Code != 413 || w.Body.Len() > 1024 {
		t.Fatalf("encoded payload status=%d bytes=%d", w.Code, w.Body.Len())
	}
	if w := privacyRequest(t, privacyWrapped(p), "GET", "/api/v3/privacy/masking/records/encoded-large", nil); w.Code != 200 || w.Body.Len() > 256<<10 {
		t.Fatal("detail widened summary")
	}
}

func TestPrivacyControlCommitWarnings(t *testing.T) {
	for _, repair := range []bool{false, true} {
		for _, failAt := range []int{1, 3, 4, 5} {
			t.Run(fmt.Sprintf("repair=%t/barrier=%d", repair, failAt), func(t *testing.T) {
				armed, count := false, 0
				opts := privacy.RepositoryOptions{BeforeBarrier: func(_ *os.Root, ancestor bool) error {
					if armed && !ancestor {
						count++
						if count == failAt {
							return errors.New("synthetic_sensitive")
						}
					}
					return nil
				}}
				opts.BeforeMarkerRemove = func() error {
					if armed && failAt == 5 {
						return errors.New("synthetic_sensitive")
					}
					return nil
				}
				p, repo, state := privacyHTTPFixtureState(t, opts, nil)
				if repair {
					// Reopen after key loss: explicit key repair qualification is real.
					_ = p.service.Close(context.Background())
					_ = repo.Close()
					if os.Remove(filepath.Join(state, "privacy.key")) != nil {
						t.Fatal("key loss fixture")
					}
					anchor, err := os.OpenRoot(filepath.Dir(state))
					if err != nil {
						t.Fatal("anchor fixture")
					}
					defer anchor.Close()
					opts.DurableAncestor = anchor
					repo, err = privacy.OpenRepository(state, opts)
					if err != nil {
						t.Fatal("reopen fixture")
					}
					defer repo.Close()
					p.service, err = privacy.NewService(context.Background(), repo, privacy.ServiceDeps{})
					if err != nil {
						t.Fatal("repair service")
					}
					defer p.service.Close(context.Background())
				}
				before := p.service.Inspect()
				armed = true
				// Settings-only barrier order: marker, retained key entry, data, cleanup.
				w := privacyPut(t, p, privacy.UpdateRequest{BaseRevision: before.Revision, Settings: before.Settings, RepairKey: repair})
				after := p.service.Inspect()
				if failAt < 4 {
					if w.Code != 503 || after.Available || after.Revision != before.Revision {
						t.Fatalf("pre-C status=%d count=%d", w.Code, count)
					}
				} else {
					if w.Code != 200 || !after.Available || after.Revision == before.Revision || after.WarningCode != privacy.WarningCleanupPending {
						t.Fatalf("post-C status=%d count=%d", w.Code, count)
					}
					got := privacyDocument(t, privacyRequest(t, privacyWrapped(p), "GET", "/api/v3/privacy", nil))
					if got.WarningCode != privacy.WarningCleanupPending {
						t.Fatal("GET dropped warning")
					}
					if privacyPut(t, p, privacy.UpdateRequest{BaseRevision: before.Revision, Settings: before.Settings}).Code != 409 {
						t.Fatal("old base accepted")
					}
				}
				armed = false
				_ = p.service.Close(context.Background())
				_ = repo.Close()
				anchor, err := os.OpenRoot(filepath.Dir(state))
				if err != nil {
					t.Fatal("restart anchor")
				}
				defer anchor.Close()
				opts.DurableAncestor = anchor
				reopened, err := privacy.OpenRepository(state, opts)
				if err != nil {
					t.Fatal("restart repository")
				}
				defer reopened.Close()
				restarted, err := privacy.NewService(context.Background(), reopened, privacy.ServiceDeps{})
				if err != nil {
					t.Fatal("restart service")
				}
				defer restarted.Close(context.Background())
				p.service = restarted
				now := p.service.Inspect()
				if failAt == 4 {
					if !now.Available || now.WarningCode != "" {
						t.Fatal("marker absent restart projection")
					}
				} else {
					if now.Available {
						t.Fatal("marker restart admitted")
					}
					if repair {
						if privacyPut(t, p, privacy.UpdateRequest{BaseRevision: now.Revision, Settings: before.Settings}).Code != 503 {
							t.Fatal("implicit key repair")
						}
					}
					if w := privacyPut(t, p, privacy.UpdateRequest{BaseRevision: now.Revision, Settings: before.Settings, RepairKey: repair}); w.Code != 200 {
						t.Fatalf("explicit repair status=%d", w.Code)
					}
				}
			})
		}
	}
}

// Offline manager controls only artifact operations; policy/repository/journal
// and HTTP are real. No provider/model download or helper is started.
type privacyHTTPModel struct {
	mu                           sync.Mutex
	installed, downloading       bool
	failureCount                 int
	backoffUntil                 int64
	failureCode                  string
	removeEntered, removeRelease chan struct{}
	removeError                  error
	closed                       bool
}

func (m *privacyHTTPModel) Find(context.Context, []string, privacy.Priority, privacy.ModelIdentity) (privacy.FindResult, error) {
	return privacy.FindResult{}, nil
}
func (m *privacyHTTPModel) ArtifactIdentity() privacy.ModelIdentity {
	return privacy.ModelIdentity{ModelSHA256: "fixed"}
}
func (m *privacyHTTPModel) Status() privacy.ModelStatus {
	m.mu.Lock()
	defer m.mu.Unlock()
	return privacy.ModelStatus{Supported: true, Installed: m.installed, Downloading: m.downloading, Device: "unknown",
		FailureCount: m.failureCount, BackoffUntilMS: m.backoffUntil, ErrorCode: m.failureCode}
}
func (m *privacyHTTPModel) Verify(context.Context) error { return nil }
func (m *privacyHTTPModel) StartDownload() (privacy.DownloadReceipt, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.downloading = true
	return privacy.DownloadReceipt{OperationID: "single", State: "downloading"}, nil
}
func (m *privacyHTTPModel) CancelDownload() { m.mu.Lock(); m.downloading = false; m.mu.Unlock() }
func (m *privacyHTTPModel) Remove(context.Context) error {
	if m.removeEntered != nil {
		close(m.removeEntered)
		<-m.removeRelease
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.removeError != nil {
		return m.removeError
	}
	m.installed = false
	return nil
}
func (m *privacyHTTPModel) ResetCache(context.Context) error { return nil }
func (m *privacyHTTPModel) Close(context.Context) error {
	m.mu.Lock()
	m.closed = true
	m.downloading = false
	m.mu.Unlock()
	return nil
}

func TestPrivacyHTTPModelSelection(t *testing.T) {
	m := &privacyHTTPModel{}
	p, _ := privacyHTTPFixture(t, privacy.RepositoryOptions{}, m)
	h := privacyWrapped(p)
	get := func() privacy.PrivacyDocument {
		return privacyDocument(t, privacyRequest(t, h, "GET", "/api/v3/privacy", nil))
	}
	before := get()
	if before.PrivacyVersion != 2 || before.Settings.ModelID != "astrlink-guard" || len(before.Models) != 2 || before.Model != before.Models["astrlink-guard"] {
		t.Fatal("first-run GET must project AstrLink Guard under privacy v2")
	}
	for _, bad := range []string{`{"model_id":""}`, `{"model_id":null}`, `{"model_id":"other"}`, `{"Model_id":"astrlink-guard"}`, `{"model_id":"astrlink-guard","model_id":"privacy-filter-q8"}`, `{"base_revision":null}`, `{"base_revision":""}`} {
		if w := privacyRequest(t, h, "POST", "/api/v3/privacy/model/download", []byte(bad)); w.Code != 400 {
			t.Errorf("accepted invalid command %s: HTTP %d", bad, w.Code)
		}
	}
	if w := privacyRequest(t, h, "POST", "/api/v3/privacy/model/download", []byte(`{"model_id":"privacy-filter-q8","base_revision":"old"}`)); w.Code != 409 || m.Status().Downloading {
		t.Fatalf("stale command: HTTP %d; downloading=%t", w.Code, m.Status().Downloading)
	}
	if w := privacyRequest(t, h, "POST", "/api/v3/privacy/model/download", nil); w.Code != 202 {
		t.Fatalf("legacy start: HTTP %d", w.Code)
	}
	for _, verb := range []string{"cancel", "remove"} {
		if w := privacyRequest(t, h, "POST", "/api/v3/privacy/model/"+verb, []byte(`{"base_revision":"old"}`)); w.Code != 409 || !m.Status().Downloading {
			t.Fatalf("stale %s: HTTP %d; downloading=%t", verb, w.Code, m.Status().Downloading)
		}
	}
	var status privacy.ModelStatus
	w := privacyRequest(t, h, "POST", "/api/v3/privacy/model/cancel", []byte(`{"model_id":"privacy-filter-q8","base_revision":"`+before.Revision+`"}`))
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &status) != nil || status.ModelID != "privacy-filter-q8" || status.Downloading {
		t.Fatalf("cancel must return target Q8 status; HTTP %d", w.Code)
	}
	if after := get(); after.Revision != before.Revision || after.Settings.ModelEnabled {
		t.Fatal("model commands changed the policy")
	}
}

func TestPrivacyModelHTTPNoAutoEnable(t *testing.T) {
	m := &privacyHTTPModel{installed: true, removeEntered: make(chan struct{}), removeRelease: make(chan struct{}), removeError: errors.New("synthetic_sensitive")}
	armed, count := false, 0
	p, _ := privacyHTTPFixture(t, privacy.RepositoryOptions{BeforeBarrier: func(_ *os.Root, ancestor bool) error {
		if armed && !ancestor {
			count++
			if count == 4 {
				return errors.New("synthetic_sensitive")
			}
		}
		return nil
	}}, m)
	h := privacyWrapped(p)
	var first string
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(m.removeRelease) }) }
	t.Cleanup(release)
	for range 2 {
		w := privacyRequest(t, h, "POST", "/api/v3/privacy/model/download", nil)
		if w.Code != 202 {
			t.Fatal("download failed")
		}
		if first != "" && first != w.Body.String() {
			t.Fatal("not idempotent")
		}
		first = w.Body.String()
	}
	if p.service.Inspect().Settings.ModelEnabled {
		t.Fatal("download enabled policy")
	}
	if w := privacyRequest(t, h, "POST", "/api/v3/privacy/model/cancel", nil); w.Code != 200 || m.Status().Downloading {
		t.Fatal("cancel failed")
	}
	before := p.service.Inspect()
	s := before.Settings
	s.ModelEnabled = true
	s.ModelID = privacy.ModelPrivacyFilter
	if w := privacyPut(t, p, privacy.UpdateRequest{BaseRevision: before.Revision, Settings: s}); w.Code != 200 {
		t.Fatal("explicit enable failed")
	}
	before = p.service.Inspect()
	armed = true
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- privacyRequest(t, h, "POST", "/api/v3/privacy/model/remove", nil) }()
	<-m.removeEntered
	select {
	case <-done:
		t.Fatal("nonterminal remove response")
	default:
	}
	during := p.service.Inspect()
	if during.Settings.ModelEnabled || during.Revision == before.Revision || during.WarningCode != privacy.WarningCleanupPending {
		t.Fatal("closing policy/warning not committed")
	}
	p.beginDrain()
	if w := privacyRequest(t, h, "GET", "/api/v3/privacy", nil); w.Code != 200 {
		t.Fatal("ordinary drain refused status")
	}
	drained := make(chan struct{})
	go func() { p.drain(); close(drained) }()
	select {
	case <-drained:
		t.Fatal("active remove not joined")
	default:
	}
	if w := privacyRequest(t, h, "POST", "/api/v3/privacy/model/download", nil); w.Code != 503 {
		t.Fatal("drain admitted new job")
	}
	release()
	w := <-done
	if w.Code != 503 {
		t.Fatal("delete failure hidden")
	}
	select {
	case <-drained:
	case <-time.After(time.Second):
		t.Fatal("remove drain did not join")
	}
	after := p.service.Inspect()
	if after.Settings.ModelEnabled || after.Revision != during.Revision || after.WarningCode != privacy.WarningCleanupPending || !after.Model.Installed {
		t.Fatal("operation error rolled back or hid artifacts")
	}
	p.beginDrain()
	for _, path := range []string{"/api/v3/privacy/preview", "/api/v3/privacy/model/download", "/api/v3/privacy/model/cancel", "/api/v3/privacy/model/remove", "/api/v3/privacy/masking/clear"} {
		if w := privacyRequest(t, h, "POST", path, nil); w.Code != 503 {
			t.Fatal("drain admitted work")
		}
	}
	if w := privacyRequest(t, h, "PUT", "/api/v3/privacy", nil); w.Code != 503 {
		t.Fatal("drain admitted update")
	}
	if w := privacyRequest(t, h, "GET", "/api/v3/privacy", nil); w.Code != 503 {
		t.Fatal("final join admitted status")
	}
}

func TestPrivacyModelHTTPCoreLifetimeAndJoin(t *testing.T) {
	containerPath := t.TempDir()
	if os.Chmod(containerPath, 0700) != nil {
		t.Fatal("private container")
	}
	container, err := os.OpenRoot(containerPath)
	if err != nil {
		t.Fatal("container pin")
	}
	defer container.Close()
	state := filepath.Join(containerPath, "state")
	anchor, err := provisionPrivacyInContainer(container, state)
	if err != nil {
		t.Fatal("ancestor fixture")
	}
	defer anchor.Close()
	bootstrap, err := privacy.OpenRepository(state, privacy.RepositoryOptions{DurableAncestor: anchor})
	if err != nil || !bootstrap.Inspect().Available {
		t.Fatal("policy fixture")
	}
	_ = bootstrap.Close()
	started, canceled := make(chan struct{}), make(chan struct{})
	var once sync.Once
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		once.Do(func() { close(started) })
		<-r.Context().Done()
		close(canceled)
	}))
	defer srv.Close()
	sum := sha256.Sum256([]byte("synthetic"))
	digest := hex.EncodeToString(sum[:])
	target := runtime.GOOS + "-" + runtime.GOARCH
	installer, err := pii.NewInstaller(context.Background(), state, pii.Manifest{Model: pii.Artifact{ID: "privacy-filter-q8", URL: srv.URL + "/model", SHA256: digest, Size: 9}, Helpers: map[string]pii.Artifact{target: {ID: "pf-serve", URL: srv.URL + "/helper", SHA256: digest, Target: target}}}, pii.InstallDeps{Client: srv.Client()})
	if err != nil {
		t.Fatal("synthetic installer")
	}
	owned, err := assemblePrivacyRuntimeWithDeps(context.Background(), state, anchor, privacyAssemblyDeps{backend: pii.BackendDeps{Installer: installer}})
	if err != nil {
		t.Fatal("runtime fixture")
	}
	defer owned.Close(context.Background())
	p := newPrivacyControl(owned.service, owned.journal).(*privacyControl)
	ctx, cancel := context.WithCancel(context.Background())
	r := httptest.NewRequest("POST", "/api/v3/privacy/model/download", nil).WithContext(ctx)
	w := httptest.NewRecorder()
	p.ServePrivacy(w, r)
	if w.Code != 202 {
		t.Fatalf("download status=%d", w.Code)
	}
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("synthetic download did not start")
	}
	cancel()
	if !owned.service.Inspect().Models[privacy.ModelPrivacyFilter].Downloading || owned.service.Inspect().Settings.ModelEnabled {
		t.Fatal("request cancellation owned installation or enabled policy")
	}
	p.beginDrain()
	if w := privacyRequest(t, privacyWrapped(p), "POST", "/api/v3/privacy/model/download", nil); w.Code != 503 {
		t.Fatal("drain admitted installation")
	}
	if err := owned.Close(context.Background()); err != nil {
		t.Fatal("runtime join")
	}
	select {
	case <-canceled:
	case <-time.After(5 * time.Second):
		t.Fatal("owned download not canceled/joined")
	}
	if installer.Status().Downloading {
		t.Fatal("download survived runtime join")
	}
}

func TestPrivacyControlReadAdmissionPhases(t *testing.T) {
	p, _ := privacyHTTPFixture(t, privacy.RepositoryOptions{}, nil)
	h := privacyWrapped(p)
	p.beginDrain()
	for _, route := range []struct {
		path string
		code int
	}{
		{"/api/v3/privacy", 200},
		{"/api/v3/privacy/masking/summary", 200},
		{"/api/v3/privacy/masking/records", 200},
		{"/api/v3/privacy/masking/records/absent", 410},
		{"/api/v3/privacy/masking/records/absent/payload", 410},
	} {
		if w := privacyRequest(t, h, "GET", route.path, nil); w.Code != route.code {
			t.Fatalf("case=ordinary-read code=%d", w.Code)
		}
	}
	p.drain()
	if w := privacyRequest(t, h, "GET", "/api/v3/privacy", nil); w.Code != 503 {
		t.Fatalf("case=closed-read code=%d", w.Code)
	}
}

func TestPrivacyControlAdmissionAtFinalJoin(t *testing.T) {
	p, _ := privacyHTTPFixture(t, privacy.RepositoryOptions{}, nil)
	for round := 0; round < 20; round++ {
		p := newPrivacyControl(p.service, p.journal).(*privacyControl)
		p.beginDrain()
		var callers sync.WaitGroup
		start := make(chan struct{})
		callers.Add(33)
		go func() { defer callers.Done(); <-start; p.drain() }()
		for i := 0; i < 32; i++ {
			go func() {
				defer callers.Done()
				<-start
				w := privacyRequest(t, privacyWrapped(p), "GET", "/api/v3/privacy", nil)
				if w.Code != 200 && w.Code != 503 {
					t.Errorf("case=gate code=%d", w.Code)
				}
			}()
		}
		close(start)
		callers.Wait()
		if w := privacyRequest(t, privacyWrapped(p), "GET", "/api/v3/privacy", nil); w.Code != 503 {
			t.Fatalf("case=joined-gate code=%d", w.Code)
		}
	}
}

func TestPrivacyControlTimedOutReadJoin(t *testing.T) {
	p, _ := privacyHTTPFixture(t, privacy.RepositoryOptions{}, nil)
	ctx, cancel := context.WithDeadline(context.Background(), time.Unix(1, 0))
	defer cancel()
	for _, route := range []string{"/api/v3/privacy/masking/summary", "/api/v3/privacy/masking/records"} {
		r := httptest.NewRequest("GET", route, nil).WithContext(ctx)
		w := httptest.NewRecorder()
		p.ServePrivacy(w, r)
		if w.Code != 504 || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("case=timed-out-read code=%d", w.Code)
		}
	}
	p.drain()
}

func TestPrivacyControlForcedCloseSettlesBody(t *testing.T) {
	p, _ := privacyHTTPFixture(t, privacy.RepositoryOptions{}, nil)
	entered, returned := make(chan context.Context, 1), make(chan struct{})
	p.observe = func(event string, r *http.Request) {
		if event == "admitted" {
			entered <- r.Context()
		}
		if event == "returned" {
			close(returned)
		}
	}
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal("case=listen")
	}
	srv := newControlHTTPServer(context.Background(), http.HandlerFunc(p.ServePrivacy))
	served := make(chan error, 1)
	go func() { served <- srv.Serve(ln) }()
	defer func() { _ = srv.Close(); <-served }()
	conn, err := net.Dial("tcp4", ln.Addr().String())
	if err != nil {
		t.Fatal("case=dial")
	}
	defer conn.Close()
	// Incomplete body keeps the real HTTP operation inside ReadPrivacyBody;
	// canceling its context alone cannot unblock that network read.
	if _, err := io.WriteString(conn, "PUT /api/v3/privacy HTTP/1.1\r\nHost: 127.0.0.1\r\nContent-Length: 10\r\n\r\n{"); err != nil {
		t.Fatal("case=write")
	}
	var requestCtx context.Context
	select {
	case requestCtx = <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("case=body-entry")
	}
	p.beginDrain()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := srv.Shutdown(ctx); !errors.Is(err, context.Canceled) {
		t.Fatal("case=expired-shutdown")
	}
	_ = srv.Close()
	joined := make(chan struct{})
	go func() { p.drain(); close(joined) }()
	select {
	case <-joined:
	case <-time.After(5 * time.Second):
		t.Fatal("case=body-join")
	}
	select {
	case <-returned:
	default:
		t.Fatal("case=body-not-returned")
	}
	if requestCtx.Err() == nil {
		t.Fatal("case=body-context-not-canceled")
	}
}

func TestPrivacyControlForcedCloseJoinsGET(t *testing.T) {
	t.Setenv("ROUTER_TEST_INSTANCE", "1")
	for _, route := range []string{"/api/v3/privacy", "/api/v3/privacy/masking/summary"} {
		t.Run(strings.TrimPrefix(route, "/api/v3/"), func(t *testing.T) {
			path, state := prepareTestRouterConfig(t, t.TempDir())
			writeSecret(t, state, platform.SecretControlToken, testControlTokenSentinel)
			writeConfig(t, path, testConfigTOML(freeLoopbackPair(t)))
			cfg, err := loadRoutingConfig(path)
			if err != nil {
				t.Fatal("case=config")
			}
			container, err := os.OpenRoot(filepath.Dir(state))
			if err != nil {
				t.Fatal("case=container")
			}
			defer container.Close()
			anchor, err := provisionPrivacyInContainer(container, state)
			if err != nil {
				t.Fatal("case=anchor")
			}
			defer anchor.Close()
			entered, canceled, returned := make(chan struct{}), make(chan struct{}), make(chan struct{})
			closed, runtimeClosed, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
			var releaseOnce sync.Once
			unblock := func() { releaseOnce.Do(func() { close(release) }) }
			defer unblock()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			r := &serveRuntime{loaded: cfg, configPath: path, stateDir: state, stdout: io.Discard, stderr: io.Discard, grace: time.Nanosecond, newRoutingDispatcher: offlineDispatcherFactory(&recordingTransport{})}
			r.newPrivacyRuntime = func(ctx context.Context, state string) (*privacyRuntime, error) {
				return assemblePrivacyRuntime(ctx, state, anchor)
			}
			var bound http.Handler
			r.privacyControlBound = func(h http.Handler) { bound = h }
			r.privacyControlObserve = func(event string, req *http.Request) {
				switch event {
				case "closed":
					close(closed)
				case "admitted":
					close(entered)
					<-req.Context().Done()
					close(canceled)
					<-release
				case "returned":
					close(returned)
				case "runtime_close":
					select {
					case <-returned:
					default:
						t.Error("case=runtime-before-handler-return")
					}
					select {
					case <-closed:
					default:
						t.Error("case=runtime-before-read-gate")
					}
					close(runtimeClosed)
				}
			}
			done := make(chan int, 1)
			go func() { done <- r.run(ctx) }()
			joined := false
			t.Cleanup(func() {
				unblock()
				cancel()
				if !joined {
					<-done
				}
			})
			waitForHealth(t, cfg.Server.DataAddr)
			client := newOwnedHTTPClient(5 * time.Second)
			defer client.CloseIdleConnections()
			requestDone := make(chan error, 1)
			go func() {
				req, _ := http.NewRequest("GET", "http://"+cfg.Server.ControlAddr+route, nil)
				req.Header.Set("Authorization", "Bearer "+testControlTokenSentinel)
				resp, err := client.Do(req)
				if resp != nil {
					_ = resp.Body.Close()
				}
				requestDone <- err
			}()
			select {
			case <-entered:
			case <-time.After(5 * time.Second):
				t.Fatal("case=read-entry")
			}
			cancel()
			select {
			case <-canceled:
			case <-time.After(5 * time.Second):
				t.Fatal("case=forced-context-cancel")
			}
			select {
			case <-closed:
			case <-runtimeClosed:
				t.Fatal("case=runtime-close-before-read-join")
			case <-time.After(5 * time.Second):
				t.Fatal("case=read-gate-close")
			}
			// A request arriving at the final gate must never increment the join
			// counter, even while another canceled handler is still settling.
			for _, method := range []string{"GET", "PUT"} {
				req := httptest.NewRequest(method, "/api/v3/privacy", nil)
				req.Host = cfg.Server.ControlAddr
				req.Header.Set("Authorization", "Bearer "+testControlTokenSentinel)
				w := httptest.NewRecorder()
				bound.ServeHTTP(w, req)
				if w.Code != 503 || w.Header().Get("Cache-Control") != "no-store" {
					t.Fatalf("case=final-gate code=%d", w.Code)
				}
			}
			select {
			case <-runtimeClosed:
				t.Fatal("case=cancellation-not-join")
			default:
			}
			select {
			case err := <-requestDone:
				if err == nil {
					t.Fatal("case=forced-http-close")
				}
			case <-time.After(5 * time.Second):
				t.Fatal("case=client-close")
			}
			unblock()
			select {
			case code := <-done:
				joined = true
				if code != ExitUnavailable {
					t.Fatalf("case=expired-exit code=%d", code)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("case=shutdown-join")
			}
			select {
			case <-returned:
			default:
				t.Fatal("case=handler-not-returned")
			}
			select {
			case <-runtimeClosed:
			default:
				t.Fatal("case=runtime-not-closed")
			}
		})
	}
}

func TestPrivacyControlServeBindingBeforeListen(t *testing.T) {
	t.Setenv("ROUTER_TEST_INSTANCE", "1")
	path, state := prepareTestRouterConfig(t, t.TempDir())
	writeSecret(t, state, platform.SecretControlToken, testControlTokenSentinel)
	writeConfig(t, path, testConfigTOML(freeLoopbackPair(t)))
	cfg, err := loadRoutingConfig(path)
	if err != nil {
		t.Fatal("config fixture")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r := &serveRuntime{loaded: cfg, configPath: path, stateDir: state, stdout: io.Discard, stderr: io.Discard, grace: time.Second, newRoutingDispatcher: offlineDispatcherFactory(&recordingTransport{})}
	container, err := os.OpenRoot(filepath.Dir(state))
	if err != nil {
		t.Fatal("container fixture")
	}
	defer container.Close()
	anchor, err := provisionPrivacyInContainer(container, state)
	if err != nil {
		t.Fatal("anchor fixture")
	}
	defer anchor.Close()
	r.newPrivacyRuntime = func(ctx context.Context, state string) (*privacyRuntime, error) {
		count := 0
		armed := true
		owned, err := assemblePrivacyRuntimeWithDeps(ctx, state, anchor, privacyAssemblyDeps{repository: privacy.RepositoryOptions{BeforeBarrier: func(_ *os.Root, ancestor bool) error {
			if armed && !ancestor {
				count++
				if count == 3 {
					return errors.New("synthetic_sensitive")
				}
			}
			return nil
		}}})
		armed = false
		return owned, err
	}
	bound := false
	r.privacyControlBound = func(h http.Handler) {
		req := httptest.NewRequest("GET", "/api/v3/privacy", nil)
		req.Host = cfg.Server.ControlAddr
		req.Header.Set("Authorization", "Bearer "+testControlTokenSentinel)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != 200 {
			t.Errorf("binding status=%d", w.Code)
		}
		bound = true
	}
	r.listen = func(network, addr string) (net.Listener, error) {
		if !bound {
			t.Error("listen before binding")
		}
		return net.Listen(network, addr)
	}
	done := make(chan int, 1)
	go func() { done <- r.run(ctx) }()
	joined := false
	t.Cleanup(func() {
		cancel()
		if !joined {
			<-done
		}
	})
	waitForHealth(t, cfg.Server.DataAddr)
	client := newOwnedHTTPClient(5 * time.Second)
	defer client.CloseIdleConnections()
	for _, token := range []string{testControlTokenSentinel, testDataTokenSentinel} {
		req, _ := http.NewRequest("GET", "http://"+cfg.Server.ControlAddr+"/api/v3/privacy", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal("control request")
		}
		raw, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		want := 200
		if token == testDataTokenSentinel {
			want = 401
		}
		if resp.StatusCode != want {
			t.Errorf("control status=%d", resp.StatusCode)
		}
		if want == 200 {
			var doc privacy.PrivacyDocument
			if json.Unmarshal(raw, &doc) != nil || doc.Available || doc.Revision == "" {
				t.Fatal("unavailable repair document lost")
			}
		}
	}
	resp, err := postChatWithClient(client, cfg.Server.DataAddr, testDataTokenSentinel)
	if err != nil {
		t.Fatal("data request")
	}
	_ = resp.Body.Close()
	if resp.StatusCode != 503 {
		t.Fatal("data not fail closed")
	}
	// The same real authenticated listener can explicitly repair the durable
	// key-repair marker; unavailable is not a missing control capability.
	get, _ := http.NewRequest("GET", "http://"+cfg.Server.ControlAddr+"/api/v3/privacy", nil)
	get.Header.Set("Authorization", "Bearer "+testControlTokenSentinel)
	observed, err := client.Do(get)
	if err != nil {
		t.Fatal("repair observation")
	}
	var doc privacy.PrivacyDocument
	decodeErr := json.NewDecoder(observed.Body).Decode(&doc)
	_ = observed.Body.Close()
	if decodeErr != nil {
		t.Fatal("repair document")
	}
	raw, _ := json.Marshal(privacy.UpdateRequest{BaseRevision: doc.Revision, Settings: doc.Settings, RepairKey: true})
	put, _ := http.NewRequest("PUT", "http://"+cfg.Server.ControlAddr+"/api/v3/privacy", bytes.NewReader(raw))
	put.Header.Set("Authorization", "Bearer "+testControlTokenSentinel)
	repaired, err := client.Do(put)
	if err != nil {
		t.Fatal("repair request")
	}
	_ = repaired.Body.Close()
	if repaired.StatusCode != 200 {
		t.Fatalf("repair status=%d", repaired.StatusCode)
	}
	cancel()
	if code := <-done; code != ExitSuccess {
		t.Fatalf("join code=%d", code)
	}
	joined = true
}

// Detector failure details and the newer engine/actual-identity shape are
// separate opt-ins. The baseline native client already sends the fixed details
// header, so only the distinct versioned wire header may add settings or actual
// engine facts. An older strict v2 decoder must never see them.
func TestPrivacyDetectorDetailsAndWireAreOptIn(t *testing.T) {
	manager := &privacyHTTPModel{
		installed: true, failureCount: 2, backoffUntil: 1_700_000_060_000,
		failureCode: "privacy_model_helper_failed",
	}
	p, _ := privacyHTTPFixture(t, privacy.RepositoryOptions{}, manager)
	p.ortSupported = func() bool { return true }
	request := func(method, path string, body []byte, details, wire []string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, bytes.NewReader(body))
		r.Host = "127.0.0.1:8788"
		r.Header.Set("Authorization", "Bearer control")
		for _, value := range details {
			r.Header.Add(control.PrivacyDetailsHeader, value)
		}
		for _, value := range wire {
			r.Header.Add(control.PrivacyWireHeader, value)
		}
		w := httptest.NewRecorder()
		privacyWrapped(p).ServeHTTP(w, r)
		return w
	}
	status := func(w *httptest.ResponseRecorder) map[string]any {
		t.Helper()
		if w.Code != http.StatusOK {
			t.Fatalf("case=status-status code=%d", w.Code)
		}
		var body map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatalf("case=status-decode")
		}
		models, _ := body["models"].(map[string]any)
		entry, _ := models["privacy-filter-q8"].(map[string]any)
		selected, _ := body["model"].(map[string]any)
		selectedID, _ := selected["model_id"].(string)
		if entry == nil || selectedID == "" || !reflect.DeepEqual(selected, models[selectedID]) {
			t.Fatalf("case=status-models-shape")
		}
		return entry
	}
	assertLegacy := func(legacy map[string]any) {
		t.Helper()
		for _, name := range []string{"failure_count", "backoff_until_ms"} {
			if _, present := legacy[name]; present {
				t.Fatalf("case=legacy-document-leaked-detail name=%s", name)
			}
		}
		if legacy["error_code"] != "privacy_model_helper_failed" || len(legacy) != 15 {
			t.Fatalf("case=legacy-status fields=%d", len(legacy))
		}
	}
	assertBaselineDocument := func(document map[string]any) {
		t.Helper()
		for _, name := range []string{"model_engine_ort_supported", "privacy_wire_version"} {
			if _, present := document[name]; present {
				t.Fatalf("case=baseline-document-leaked name=%s", name)
			}
		}
		settings, _ := document["settings"].(map[string]any)
		for _, name := range []string{"model_engine", "model_engine_threads"} {
			if _, present := settings[name]; present {
				t.Fatalf("case=baseline-settings-leaked name=%s", name)
			}
		}
	}
	observed := request("GET", "/api/v3/privacy", nil, nil, nil)
	assertLegacy(status(observed))
	var observedDocument map[string]any
	if err := json.Unmarshal(observed.Body.Bytes(), &observedDocument); err != nil {
		t.Fatalf("case=document-decode")
	}
	assertBaselineDocument(observedDocument)

	// The baseline details opt-in still reveals failure/reuse facts, but it is
	// not the newer wire opt-in: engine settings and capability stay absent.
	detailedDocument := request("GET", "/api/v3/privacy", nil, []string{control.PrivacyDetailsValue}, nil)
	var detailedMap map[string]any
	if err := json.Unmarshal(detailedDocument.Body.Bytes(), &detailedMap); err != nil {
		t.Fatalf("case=detailed-document-decode")
	}
	assertBaselineDocument(detailedMap)
	detailed := status(detailedDocument)
	if detailed["failure_count"] != float64(2) || detailed["backoff_until_ms"] != float64(1_700_000_060_000) {
		t.Fatalf("case=opt-in-document-details failures=%v until=%v", detailed["failure_count"], detailed["backoff_until_ms"])
	}

	// The exact versioned wire opt-in reveals engine settings plus the verified
	// capability, and acknowledges the shape for a new GUI.
	wired := request("GET", "/api/v3/privacy", nil, []string{control.PrivacyDetailsValue}, []string{control.PrivacyWireValue})
	var wiredMap map[string]any
	if err := json.Unmarshal(wired.Body.Bytes(), &wiredMap); err != nil {
		t.Fatalf("case=wired-document-decode")
	}
	if wiredMap["model_engine_ort_supported"] != true || wiredMap["privacy_wire_version"] != float64(privacy.PrivacyWireVersion) {
		t.Fatalf("case=wired-capability document=%v", wiredMap)
	}
	wiredSettings, _ := wiredMap["settings"].(map[string]any)
	if wiredSettings["model_engine"] != privacy.DefaultModelEngine ||
		wiredSettings["model_engine_threads"] != float64(privacy.DefaultModelEngineThreads) {
		t.Fatalf("case=wired-settings settings=%v", wiredSettings)
	}

	// Save with the wire opt-in, then a legacy partial Save under the same
	// revision must keep the persisted preference.
	doc := privacyDocument(t, observed)
	doc.Settings.ModelID = privacy.ModelPrivacyFilter
	doc.Settings.ModelEngine = privacy.ModelEngineORT
	doc.Settings.ModelEngineThreads = 4
	rawSave, err := json.Marshal(privacy.UpdateRequest{BaseRevision: doc.Revision, Settings: doc.Settings})
	if err != nil {
		t.Fatalf("case=save-encode")
	}
	saved := request("PUT", "/api/v3/privacy", rawSave, []string{control.PrivacyDetailsValue}, []string{control.PrivacyWireValue})
	if saved.Code != http.StatusOK {
		t.Fatalf("case=save-status code=%d", saved.Code)
	}
	var savedDocument map[string]any
	if err := json.Unmarshal(saved.Body.Bytes(), &savedDocument); err != nil {
		t.Fatalf("case=save-decode")
	}
	savedSettings, _ := savedDocument["settings"].(map[string]any)
	if savedSettings["model_engine"] != privacy.ModelEngineORT || savedSettings["model_engine_threads"] != float64(4) {
		t.Fatalf("case=save-engine settings=%v", savedSettings)
	}
	// A baseline client performs a legacy partial Save without either field.
	legacySave, err := json.Marshal(savedSettings)
	if err != nil {
		t.Fatalf("case=legacy-save-encode")
	}
	var legacyFields map[string]json.RawMessage
	if err := json.Unmarshal(legacySave, &legacyFields); err != nil {
		t.Fatalf("case=legacy-save-fields")
	}
	delete(legacyFields, "model_engine")
	delete(legacyFields, "model_engine_threads")
	legacySettings, err := json.Marshal(legacyFields)
	if err != nil {
		t.Fatalf("case=legacy-save-settings")
	}
	legacyBody, err := json.Marshal(struct {
		BaseRevision string          `json:"base_revision"`
		Settings     json.RawMessage `json:"settings"`
	}{BaseRevision: savedDocument["revision"].(string), Settings: legacySettings})
	if err != nil {
		t.Fatalf("case=legacy-body-map")
	}
	preserved := request("PUT", "/api/v3/privacy", legacyBody, nil, []string{control.PrivacyWireValue})
	if preserved.Code != http.StatusOK {
		t.Fatalf("case=legacy-save-status code=%d", preserved.Code)
	}
	var preservedDocument map[string]any
	if err := json.Unmarshal(preserved.Body.Bytes(), &preservedDocument); err != nil {
		t.Fatalf("case=legacy-save-decode")
	}
	preservedSettings, _ := preservedDocument["settings"].(map[string]any)
	if preservedSettings["model_engine"] != privacy.ModelEngineORT || preservedSettings["model_engine_threads"] != float64(4) {
		t.Fatalf("case=legacy-save-reset settings=%v", preservedSettings)
	}

	// A baseline Save response never grows the new fields, even when the same
	// stored policy holds an opt-in preference.
	baselineBody, err := json.Marshal(struct {
		BaseRevision string          `json:"base_revision"`
		Settings     json.RawMessage `json:"settings"`
	}{BaseRevision: preservedDocument["revision"].(string), Settings: legacySettings})
	if err != nil {
		t.Fatalf("case=baseline-body")
	}
	baselineSave := request("PUT", "/api/v3/privacy", baselineBody, nil, nil)
	if baselineSave.Code != http.StatusOK {
		t.Fatalf("case=baseline-save-status code=%d", baselineSave.Code)
	}
	var baselineDocument map[string]any
	if err := json.Unmarshal(baselineSave.Body.Bytes(), &baselineDocument); err != nil {
		t.Fatalf("case=baseline-save-decode")
	}
	assertBaselineDocument(baselineDocument)

	if detailed := status(request("GET", "/api/v3/privacy", nil, []string{control.PrivacyDetailsValue}, nil)); detailed["failure_count"] != float64(2) {
		t.Fatalf("case=opt-in-document-details value=%v", detailed["failure_count"])
	}
	// Only one exact value opts in. A duplicate or differently valued header
	// keeps the legacy shape for both dimensions.
	for _, values := range [][]string{{"0"}, {"1", "1"}, {""}} {
		entry := status(request("GET", "/api/v3/privacy", nil, values, values))
		for _, name := range []string{"failure_count", "backoff_until_ms"} {
			if _, present := entry[name]; present {
				t.Fatalf("case=non-opt-in-leaked-detail values=%d name=%s", len(values), name)
			}
		}
	}
	// A model operation response is a bare PrivacyModelStatus and follows the
	// existing details opt-in only.
	var bare map[string]any
	if err := json.Unmarshal(request("POST", "/api/v3/privacy/model/cancel", nil, nil, nil).Body.Bytes(), &bare); err != nil {
		t.Fatalf("case=cancel-legacy-decode")
	}
	for _, name := range []string{"failure_count", "backoff_until_ms"} {
		if _, present := bare[name]; present {
			t.Fatalf("case=cancel-legacy-leaked-detail name=%s", name)
		}
	}
	if err := json.Unmarshal(request("POST", "/api/v3/privacy/model/cancel", nil, []string{control.PrivacyDetailsValue}, nil).Body.Bytes(), &bare); err != nil {
		t.Fatalf("case=cancel-detailed-decode")
	}
	if bare["failure_count"] != float64(2) {
		t.Fatalf("case=cancel-detail-failures value=%v", bare["failure_count"])
	}
}
