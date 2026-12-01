package journal

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"sluice/internal/privacy"
)

// Synthetic sentinels. They exist only in tests and must never appear in a
// persisted file or a formatted value.
const (
	sentinelSecret    = "AKIA" + "0000000000000000"
	sentinelWord      = "synthetic-sentinel-word"
	sentinelBaseURL   = "https://synthetic.invalid/v1/secret-path?key=synthetic-query"
	sentinelHeader    = "Bearer synthetic-header-sentinel"
	sentinelSession   = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	sentinelRequestID = "req-synthetic-0001"
)

func testClock(at time.Time) func() time.Time {
	var mu sync.Mutex
	value := at
	return func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return value
	}
}

func mutableClock(at time.Time) (func() time.Time, func(time.Time)) {
	var mu sync.Mutex
	value := at
	return func() time.Time {
			mu.Lock()
			defer mu.Unlock()
			return value
		}, func(next time.Time) {
			mu.Lock()
			defer mu.Unlock()
			value = next
		}
}

// openTestJournal opens a real journal over a private temporary directory. The
// cleanup joins the writer even when a test forgets to Close, so a running
// writer cannot race the temporary directory removal.
func openTestJournal(t *testing.T, opts Options) (*Journal, string) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "masking")
	j, err := Open(context.Background(), dir, opts)
	if err != nil {
		t.Fatalf("case=journal-open-failed code=%s", codeOf(t, err))
	}
	if j == nil {
		t.Fatal("case=journal-open-nil")
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = j.Close(ctx)
	})
	return j, dir
}

func closeTestJournal(t *testing.T, j *Journal) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := j.Close(ctx); err != nil {
		t.Fatalf("case=journal-close-failed code=%s", codeOf(t, err))
	}
}

func codeOf(t *testing.T, err error) string {
	t.Helper()
	if err == nil {
		return ""
	}
	var journalErr *Error
	if errors.As(err, &journalErr) && journalErr != nil {
		return journalErr.Code
	}
	return "other"
}

// fakeDetector is a narrow ModelManager double for the one boundary the journal
// tests must control: the fixed artifact identity and a model failure. It never
// claims a real detector, process or artifact.
type fakeDetector struct {
	identity privacy.ModelIdentity
	findErr  error
	// cached holds the results this detector already read. An absent text is a
	// cache miss.
	cached  map[string][]privacy.Found
	chunked map[string]bool
}

func (m *fakeDetector) Find(ctx context.Context, texts []string, priority privacy.Priority, expected privacy.ModelIdentity) (privacy.FindResult, error) {
	return privacy.FindResult{
		Matches:       make([][]privacy.Found, len(texts)),
		ModelArtifact: m.identity,
	}, m.findErr
}

// FindCached is the narrow cache-only surface of this double.
func (m *fakeDetector) FindCached(_ context.Context, texts []string, expected privacy.ModelIdentity) (privacy.CachedFindResult, error) {
	result := privacy.CachedFindResult{
		Matches:       make([][]privacy.Found, len(texts)),
		Hits:          make([]bool, len(texts)),
		ModelArtifact: m.identity,
	}
	for index, text := range texts {
		spans, ok := m.cached[text]
		if !ok {
			continue
		}
		result.Matches[index] = spans
		result.Hits[index] = true
		if m.chunked[text] {
			if result.Chunked == nil {
				result.Chunked = make([]bool, len(texts))
			}
			result.Chunked[index] = true
		}
	}
	return result, nil
}

func (m *fakeDetector) ArtifactIdentity() privacy.ModelIdentity { return m.identity }
func (m *fakeDetector) Status() privacy.ModelStatus {
	return privacy.ModelStatus{Supported: true, Installed: true, Device: privacy.ModelDeviceUnknown}
}
func (m *fakeDetector) Verify(context.Context) error { return nil }
func (m *fakeDetector) StartDownload() (privacy.DownloadReceipt, error) {
	return privacy.DownloadReceipt{}, nil
}
func (m *fakeDetector) CancelDownload()                  {}
func (m *fakeDetector) Remove(context.Context) error     { return nil }
func (m *fakeDetector) ResetCache(context.Context) error { return nil }
func (m *fakeDetector) Close(context.Context) error      { return nil }

// pipeline is one real privacy repository/service pair so a Prepared value and
// its capture come from the production masking path, not a double.
type pipeline struct {
	repo    *privacy.Repository
	svc     *privacy.Service
	policy  privacy.Policy
	manager privacy.ModelManager
}

func newPipeline(t *testing.T, mutate func(*privacy.Settings)) *pipeline {
	t.Helper()
	return newPipelineWithDetector(t, mutate, nil)
}

func newPipelineWithDetector(t *testing.T, mutate func(*privacy.Settings), manager privacy.ModelManager) *pipeline {
	t.Helper()
	return newPipelineWithDetectors(t, mutate, manager, nil)
}

// newPipelineWithDetectors binds both built-in detectors so a test can exercise
// the cache-only reuse path through the real service and engine.
func newPipelineWithDetectors(t *testing.T, mutate func(*privacy.Settings), guard, model privacy.ModelManager) *pipeline {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "state")
	parent := filepath.Dir(dir)
	if err := os.MkdirAll(parent, 0o700); err != nil {
		t.Fatalf("case=pipeline-parent-failed")
	}
	anchor, err := os.OpenRoot(parent)
	if err != nil {
		t.Fatalf("case=pipeline-anchor-failed")
	}
	t.Cleanup(func() { _ = anchor.Close() })
	repo, err := privacy.OpenRepository(dir, privacy.RepositoryOptions{DurableAncestor: anchor})
	if err != nil || repo == nil {
		t.Fatalf("case=pipeline-repository-failed code=%s", codeOf(t, err))
	}
	if mutate != nil {
		settings := repo.Inspect().Settings
		settings.Enabled = true
		mutate(&settings)
		if _, err := repo.Update(context.Background(), privacy.UpdateRequest{
			BaseRevision: repo.Inspect().Revision,
			Settings:     settings,
		}); err != nil {
			t.Fatalf("case=pipeline-update-failed code=%s", codeOf(t, err))
		}
	}
	svc, err := privacy.NewService(context.Background(), repo, privacy.ServiceDeps{
		Model:        model,
		Guard:        guard,
		MemoryLimits: privacy.DefaultMemoryLimits(),
	})
	if err != nil || svc == nil {
		t.Fatalf("case=pipeline-service-failed code=%s", codeOf(t, err))
	}
	return &pipeline{repo: repo, svc: svc, policy: svc.Freeze(), manager: guard}
}

func (p *pipeline) prepare(t *testing.T, meta privacy.RequestMeta, body string) (*privacy.Prepared, error) {
	t.Helper()
	if meta.StartedAt.IsZero() {
		meta.StartedAt = time.Now()
	}
	prep, err := p.svc.Prepare(context.Background(), p.policy, meta, json.RawMessage(body))
	if prep == nil {
		t.Fatal("case=prepare-nil")
	}
	return prep, err
}

// prepareMasked requires a successful masked body and returns it closed.
func (p *pipeline) prepareMasked(t *testing.T, meta privacy.RequestMeta, body string) *privacy.Prepared {
	t.Helper()
	prep, err := p.prepare(t, meta, body)
	if err != nil {
		prep.Close()
		t.Fatalf("case=prepare-failed code=%s", codeOf(t, err))
	}
	return prep
}

func chatBody(value string) string {
	return `{"model":"m","messages":[{"role":"user","content":"` + value + `"}]}`
}

func testMeta() privacy.RequestMeta {
	return privacy.RequestMeta{
		RequestID:   sentinelRequestID,
		SessionHMAC: sentinelSession,
		LinkID:      "link-1",
		ProviderID:  "provider-1",
		PublicModel: "public-model-1",
		BaseURL:     sentinelBaseURL,
		Agent:       sentinelHeader,
		StartedAt:   time.Date(2026, 10, 27, 10, 0, 0, 0, time.UTC),
	}
}

// fileWalk reads every regular file under dir. It is the real file walk used by
// the "no original on disk" assertion.
func fileWalk(t *testing.T, dir string) map[string][]byte {
	t.Helper()
	files := map[string][]byte{}
	err := filepath.WalkDir(dir, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		raw, readErr := os.ReadFile(path)
		if readErr != nil {
			return readErr
		}
		rel, relErr := filepath.Rel(dir, path)
		if relErr != nil {
			return relErr
		}
		files[rel] = raw
		return nil
	})
	if err != nil {
		t.Fatalf("case=file-walk-failed")
	}
	return files
}

func TestJournalDiskHasNoOriginal(t *testing.T) {
	// The default List window is the production retention window ending at the
	// journal clock. Pin that clock near the fixture's event time so calendar
	// time cannot move the record outside the window.
	meta := testMeta()
	j, dir := openTestJournal(t, Options{Now: testClock(meta.StartedAt.Add(2 * time.Second))})
	p := newPipeline(t, func(s *privacy.Settings) {
		s.Words = []string{sentinelWord}
	})
	prep := p.prepareMasked(t, meta, chatBody(sentinelSecret+" and "+sentinelWord))
	ticket := j.Begin(meta, p.policy)
	ticket.Prepared(prep)
	prep.Close()
	ticket.Dispatched()
	ticket.Finish(Outcome{
		FinishedAt:        meta.StartedAt.Add(time.Second),
		DispatchAttempted: true,
		UpstreamStatus:    statusPtr(200),
		DownstreamStatus:  statusPtr(200),
		Restored:          map[string]uint64{},
	})
	closeTestJournal(t, j)

	files := fileWalk(t, dir)
	if len(files) == 0 {
		t.Fatal("case=no-persisted-file")
	}
	forbidden := map[string]string{
		"original-secret": sentinelSecret,
		"original-word":   sentinelWord,
		"base-url":        sentinelBaseURL,
		"header":          sentinelHeader,
		"full-session":    sentinelSession,
	}
	for name, raw := range files {
		for label, value := range forbidden {
			if strings.Contains(string(raw), value) {
				t.Fatalf("case=persisted-original label=%s file_len=%d", label, len(name))
			}
		}
		if strings.Contains(string(raw), "\x00") {
			t.Fatalf("case=persisted-nul file_len=%d", len(name))
		}
	}
	// The record is on disk with only the allowlisted projection.
	record := firstRecord(t, j)
	if record.Session == "" || len(record.Session) != maxSessionBytes {
		t.Fatalf("case=session-projection-missing length=%d", len(record.Session))
	}
	if record.Agent != agentUnknown {
		t.Fatalf("case=agent-not-normalized length=%d", len(record.Agent))
	}
	if record.Provider != "provider-1" || record.Model != "public-model-1" || record.Link != "link-1" {
		t.Fatal("case=allowlisted-fields-missing")
	}
	if len(record.Values) == 0 || record.Counts.Masked == 0 {
		t.Fatalf("case=summary-values-missing values=%d masked=%d", len(record.Values), record.Counts.Masked)
	}
}

func statusPtr(v int) *int { return &v }

// firstRecord returns the newest record for an already-closed journal by reading
// the retained day file directly, which also proves the durable path.
func firstRecord(t *testing.T, j *Journal) Record {
	t.Helper()
	page, err := j.List(context.Background(), Query{Limit: 1})
	if err != nil {
		t.Fatalf("case=list-failed code=%s", codeOf(t, err))
	}
	if len(page.Records) == 0 {
		t.Fatal("case=record-missing")
	}
	return page.Records[0]
}

func TestJournalObservationContract(t *testing.T) {
	t.Run("frozen identity survives a later status", func(t *testing.T) {
		now := time.Date(2026, 10, 27, 9, 0, 0, 0, time.UTC)
		j, _ := openTestJournal(t, Options{Now: testClock(now)})
		detector := &fakeDetector{
			identity: privacy.ModelIdentity{
				ModelSHA256:         "synthetic-model-sha",
				HelperArchiveSHA256: "synthetic-helper-sha",
				Target:              "darwin-arm64",
				DetectorVersion:     "synthetic-detector-v1",
			},
			findErr: errors.New("synthetic detector failure"),
		}
		p := newPipelineWithDetector(t, func(s *privacy.Settings) {
			s.ModelEnabled = true
		}, detector)
		meta := testMeta()
		ticket := j.Begin(meta, p.policy)
		// A later status/identity change cannot rewrite the frozen expectation.
		detector.identity = privacy.ModelIdentity{
			ModelSHA256:         "synthetic-model-sha-later",
			HelperArchiveSHA256: "synthetic-helper-sha-later",
			Target:              "darwin-arm64",
			DetectorVersion:     "synthetic-detector-v2",
		}
		prep, prepErr := p.prepare(t, meta, chatBody(sentinelSecret))
		if prep == nil {
			t.Fatal("case=prepare-nil")
		}
		if prepErr == nil {
			t.Fatal("case=model-failure-not-observed")
		}
		ticket.Prepared(prep)
		prep.Close()
		ticket.Finish(Outcome{FinishedAt: now, ErrorCode: "privacy_configuration_unavailable"})
		closeTestJournal(t, j)

		record := firstRecord(t, j)
		if record.ModelArtifact == nil {
			t.Fatal("case=model-artifact-null")
		}
		if *record.ModelArtifact != p.policy.ModelArtifact() {
			t.Fatal("case=model-artifact-mutated")
		}
		if record.ModelArtifact.DetectorVersion == "synthetic-detector-v2" {
			t.Fatal("case=model-artifact-followed-later-status")
		}
		if record.ErrorCode != "privacy_configuration_unavailable" {
			t.Fatalf("case=error-code-unexpected code_len=%d", len(record.ErrorCode))
		}
		if record.Counts.Restored != 0 || record.Counts.Masked != 0 {
			// A model failure masks nothing and restores nothing; the record
			// still exists with the frozen expected identity.
			t.Fatalf("case=failure-counts masked=%d restored=%d", record.Counts.Masked, record.Counts.Restored)
		}
	})

	t.Run("an unselected model records null", func(t *testing.T) {
		now := time.Date(2026, 10, 27, 9, 0, 0, 0, time.UTC)
		j, _ := openTestJournal(t, Options{Now: testClock(now)})
		p := newPipeline(t, nil)
		meta := testMeta()
		ticket := j.Begin(meta, p.policy)
		ticket.Prepared(nil)
		ticket.Finish(Outcome{FinishedAt: now})
		closeTestJournal(t, j)
		record := firstRecord(t, j)
		if record.ModelArtifact != nil {
			t.Fatal("case=null-model-artifact-claimed")
		}
		if record.MaskingUS != nil || record.ModelWaitUS != nil {
			t.Fatalf("case=unprepared-times-not-null masking=%t wait=%t",
				record.MaskingUS != nil, record.ModelWaitUS != nil)
		}
		if record.UpstreamStatus != nil || record.DownstreamStatus != nil {
			t.Fatal("case=unexpected-status")
		}
		if record.DispatchAttempted {
			t.Fatal("case=dispatch-claimed")
		}
	})

	t.Run("a measured zero stays zero", func(t *testing.T) {
		now := time.Date(2026, 10, 27, 9, 0, 0, 0, time.UTC)
		j, _ := openTestJournal(t, Options{Now: testClock(now)})
		p := newPipeline(t, func(s *privacy.Settings) { s.Words = []string{sentinelWord} })
		meta := testMeta()
		ticket := j.Begin(meta, p.policy)
		prep := p.prepareMasked(t, meta, chatBody(sentinelWord))
		ticket.Prepared(prep)
		prep.Close()
		ticket.Finish(Outcome{FinishedAt: now})
		closeTestJournal(t, j)
		record := firstRecord(t, j)
		if record.MaskingUS == nil || record.ModelWaitUS == nil {
			t.Fatalf("case=prepared-times-null masking=%t wait=%t",
				record.MaskingUS == nil, record.ModelWaitUS == nil)
		}
		if *record.ModelWaitUS != 0 {
			t.Fatalf("case=model-wait-not-zero value=%d", *record.ModelWaitUS)
		}
		if *record.MaskingUS < 0 {
			t.Fatalf("case=masking-negative value=%d", *record.MaskingUS)
		}
	})

	t.Run("details survive Prepared.Close and only after dispatch", func(t *testing.T) {
		now := time.Date(2026, 10, 27, 9, 0, 0, 0, time.UTC)
		j, _ := openTestJournal(t, Options{Now: testClock(now)})
		p := newPipeline(t, func(s *privacy.Settings) { s.Words = []string{sentinelWord} })
		meta := testMeta()
		meta.RequestID = "req-close-order"
		ticket := j.Begin(meta, p.policy)
		prep := p.prepareMasked(t, meta, chatBody(sentinelWord))
		hits := prep.Hits()
		ticket.Prepared(prep)
		// No Dispatched: the attempt never happened, so no external body is
		// published even though the detail copy exists.
		prep.Close()
		ticket.Finish(Outcome{FinishedAt: now})
		if _, err := j.Payload(context.Background(), "req-close-order"); err == nil {
			t.Fatal("case=undispatched-payload-exposed")
		}
		// The detail store must not hold an external body at all for a request
		// that was never dispatched, not merely hide it.
		if _, _, bodies, _ := j.detailSnapshot(); bodies != 0 {
			t.Fatalf("case=undispatched-body-retained bodies=%d", bodies)
		}
		// A dispatched request keeps its detail, and the capture was cloned
		// before Close so reveal still works.
		meta.RequestID = "req-dispatched"
		ticket = j.Begin(meta, p.policy)
		prep = p.prepareMasked(t, meta, chatBody(sentinelWord))
		ticket.Prepared(prep)
		ticket.Dispatched()
		prep.Close()
		ticket.Finish(Outcome{FinishedAt: now, DispatchAttempted: true})
		payload, err := j.Payload(context.Background(), "req-dispatched")
		if err != nil {
			t.Fatalf("case=payload-failed code=%s", codeOf(t, err))
		}
		if payload.Body == "" || len(payload.Snips) == 0 {
			t.Fatalf("case=payload-empty body=%d snips=%d", len(payload.Body), len(payload.Snips))
		}
		if strings.Contains(payload.Body, sentinelWord) {
			t.Fatal("case=payload-contained-original")
		}
		if len(hits) == 0 || hits[0].ID == "" {
			t.Fatal("case=hits-missing")
		}
		value, err := j.Reveal(context.Background(), "req-dispatched", hits[0].ID)
		if err != nil {
			t.Fatalf("case=reveal-failed code=%s", codeOf(t, err))
		}
		if value != sentinelWord {
			t.Fatalf("case=reveal-wrong length=%d", len(value))
		}
		closeTestJournal(t, j)
	})

	t.Run("two independent actual statuses", func(t *testing.T) {
		cases := []struct {
			name       string
			outcome    Outcome
			upstream   *int
			downstream *int
			dispatched bool
		}{
			{
				name:    "no response at all",
				outcome: Outcome{ErrorCode: "privacy_canceled"},
			},
			{
				name: "connect failure after dispatch",
				outcome: Outcome{
					ErrorCode: "upstream_unavailable", DispatchAttempted: true,
				},
				dispatched: true,
			},
			{
				name: "upstream 429 with no downstream commit",
				outcome: Outcome{
					ErrorCode: "upstream_rate_limited", DispatchAttempted: true,
					UpstreamStatus: statusPtr(429),
				},
				upstream: statusPtr(429), dispatched: true,
			},
			{
				name: "committed 200 then stream failure",
				outcome: Outcome{
					ErrorCode: "stream_failed", DispatchAttempted: true,
					UpstreamStatus: statusPtr(200), DownstreamStatus: statusPtr(200),
				},
				upstream: statusPtr(200), downstream: statusPtr(200), dispatched: true,
			},
			{
				name: "client cancel before any RoundTrip",
				outcome: Outcome{
					ErrorCode: "privacy_canceled", DispatchAttempted: false,
				},
			},
		}
		for _, tc := range cases {
			tc := tc
			t.Run(tc.name, func(t *testing.T) {
				now := time.Date(2026, 10, 27, 11, 0, 0, 0, time.UTC)
				j, _ := openTestJournal(t, Options{Now: testClock(now)})
				p := newPipeline(t, func(s *privacy.Settings) { s.Words = []string{sentinelWord} })
				meta := testMeta()
				meta.RequestID = "req-status"
				ticket := j.Begin(meta, p.policy)
				prep := p.prepareMasked(t, meta, chatBody(sentinelWord))
				ticket.Prepared(prep)
				prep.Close()
				if tc.dispatched {
					ticket.Dispatched()
				}
				outcome := tc.outcome
				outcome.FinishedAt = now
				ticket.Finish(outcome)
				closeTestJournal(t, j)
				record := firstRecord(t, j)
				assertStatus(t, "upstream", record.UpstreamStatus, tc.upstream)
				assertStatus(t, "downstream", record.DownstreamStatus, tc.downstream)
				if record.DispatchAttempted != tc.dispatched {
					t.Fatalf("case=dispatch-flag-wrong got=%t", record.DispatchAttempted)
				}
				if record.ErrorCode != tc.outcome.ErrorCode && tc.outcome.ErrorCode != "" {
					t.Fatalf("case=error-code-wrong length=%d", len(record.ErrorCode))
				}
				if record.UpstreamStatus != nil && *record.UpstreamStatus == 499 {
					t.Fatal("case=internal-status-recorded")
				}
			})
		}
	})

	t.Run("a canceled queued request has no detail and no claimed status", func(t *testing.T) {
		now := time.Date(2026, 10, 27, 12, 0, 0, 0, time.UTC)
		j, _ := openTestJournal(t, Options{Now: testClock(now)})
		p := newPipeline(t, func(s *privacy.Settings) { s.Words = []string{sentinelWord} })
		meta := testMeta()
		meta.RequestID = "req-queued-cancel"
		ticket := j.Begin(meta, p.policy)
		// Canceled while queued: Prepare was never called, so nothing was
		// cloned and no attempt happened.
		ticket.Finish(Outcome{FinishedAt: now, ErrorCode: "privacy_canceled"})
		closeTestJournal(t, j)
		record := firstRecord(t, j)
		if record.MaskingUS != nil || record.ModelWaitUS != nil {
			t.Fatal("case=queued-cancel-claimed-timing")
		}
		if record.DispatchAttempted || record.UpstreamStatus != nil || record.DownstreamStatus != nil {
			t.Fatal("case=queued-cancel-claimed-dispatch")
		}
		if record.PayloadAvailable || len(record.Values) != 0 {
			t.Fatal("case=queued-cancel-stored-detail")
		}
		if record.Counts != (Counts{}) {
			t.Fatalf("case=queued-cancel-counts masked=%d restored=%d", record.Counts.Masked, record.Counts.Restored)
		}
	})

	t.Run("a masked request without hits keeps no request content", func(t *testing.T) {
		now := time.Date(2026, 10, 27, 12, 0, 0, 0, time.UTC)
		j, _ := openTestJournal(t, Options{Now: testClock(now)})
		p := newPipeline(t, func(s *privacy.Settings) { s.Words = []string{sentinelWord} })
		meta := testMeta()
		meta.RequestID = "req-no-hits"
		ticket := j.Begin(meta, p.policy)
		prep := p.prepareMasked(t, meta, chatBody("no synthetic sentinel here"))
		ticket.Prepared(prep)
		ticket.Dispatched()
		prep.Close()
		ticket.Finish(Outcome{FinishedAt: now, DispatchAttempted: true, DownstreamStatus: statusPtr(200)})
		record := firstRecord(t, j)
		if record.Counts != (Counts{}) {
			t.Fatalf("case=no-hit-counts masked=%d", record.Counts.Masked)
		}
		if record.PayloadAvailable {
			t.Fatal("case=no-hit-payload-kept")
		}
		if _, err := j.Payload(context.Background(), "req-no-hits"); err == nil {
			t.Fatal("case=no-hit-payload-readable")
		}
		if _, _, bodies, _ := j.detailSnapshot(); bodies != 0 {
			t.Fatalf("case=no-hit-body-retained bodies=%d", bodies)
		}
		closeTestJournal(t, j)
	})

	t.Run("finish is idempotent and close is repeatable", func(t *testing.T) {
		now := time.Date(2026, 10, 27, 12, 0, 0, 0, time.UTC)
		j, dir := openTestJournal(t, Options{Now: testClock(now)})
		p := newPipeline(t, func(s *privacy.Settings) { s.Words = []string{sentinelWord} })
		meta := testMeta()
		meta.RequestID = "req-once"
		ticket := j.Begin(meta, p.policy)
		prep := p.prepareMasked(t, meta, chatBody(sentinelWord))
		ticket.Prepared(prep)
		ticket.Dispatched()
		prep.Close()
		for i := 0; i < 3; i++ {
			ticket.Finish(Outcome{
				FinishedAt:        now,
				DispatchAttempted: true,
				DownstreamStatus:  statusPtr(200),
				Restored:          map[string]uint64{"{{TERM_abc}}": 2},
			})
		}
		closeTestJournal(t, j)
		closeTestJournal(t, j)

		records := 0
		for name, raw := range fileWalk(t, dir) {
			if !strings.HasSuffix(name, dayFileSuffix) {
				continue
			}
			records += strings.Count(string(raw), `"kind":"record"`)
		}
		if records != 1 {
			t.Fatalf("case=duplicate-finish-lines count=%d", records)
		}
		record := firstRecord(t, j)
		if record.Counts.Restored != 2 {
			t.Fatalf("case=restored-total-wrong value=%d", record.Counts.Restored)
		}
	})
}

func assertStatus(t *testing.T, label string, got, want *int) {
	t.Helper()
	if want == nil {
		if got != nil {
			t.Fatalf("case=%s-status-not-null value=%d", label, *got)
		}
		return
	}
	if got == nil {
		t.Fatalf("case=%s-status-null", label)
	}
	if *got != *want {
		t.Fatalf("case=%s-status-wrong value=%d", label, *got)
	}
}

func TestJournalClearGeneration(t *testing.T) {
	now := time.Date(2026, 10, 27, 13, 0, 0, 0, time.UTC)
	clock, setClock := mutableClock(now)
	j, dir := openTestJournal(t, Options{Now: clock})
	p := newPipeline(t, func(s *privacy.Settings) { s.Words = []string{sentinelWord} })

	// An in-flight request prepared before the clear keeps its own restore
	// lease; the journal detail is an independent copy.
	meta := testMeta()
	meta.RequestID = "req-before-clear"
	inFlight := j.Begin(meta, p.policy)
	prep := p.prepareMasked(t, meta, chatBody(sentinelWord))
	inFlight.Prepared(prep)
	inFlight.Dispatched()
	hits := prep.Hits()
	inFlight.Finish(Outcome{FinishedAt: now, DispatchAttempted: true})
	// The Prepared value is still open: the active request can restore.
	restorer := prep.Restorer()
	if restorer == nil {
		t.Fatal("case=active-restorer-missing")
	}
	if len(hits) == 0 {
		t.Fatal("case=active-hits-missing")
	}
	before, err := restorer.RestoreText("x "+hits[0].Placeholder+" y", privacy.PlainText)
	if err != nil || !strings.Contains(before.Text, sentinelWord) {
		t.Fatalf("case=active-restore-failed code=%s", codeOf(t, err))
	}

	// A callback that was already in flight when the clear started must not
	// resurrect its record.
	late := j.Begin(meta, p.policy)
	late.Prepared(prep)
	if err := j.Clear(context.Background()); err != nil {
		t.Fatalf("case=clear-failed code=%s", codeOf(t, err))
	}
	late.Finish(Outcome{FinishedAt: now, DispatchAttempted: true})

	page, err := j.List(context.Background(), Query{Limit: 50})
	if err != nil {
		t.Fatalf("case=list-after-clear-failed code=%s", codeOf(t, err))
	}
	lateRecordFound := false
	for _, record := range page.Records {
		if record.ID == "req-synthetic-0001" || record.ID == "req-before-clear" {
			lateRecordFound = true
		}
	}
	if lateRecordFound {
		t.Fatal("cleared record resurrected")
	}
	if files := fileWalk(t, dir); len(files) != 2 {
		// only run.open and cleared.json may remain
		for name := range files {
			if name != runMarkerName && name != clearMarkerName {
				t.Fatal("case=day-file-survived-clear")
			}
		}
	}
	// The still-open active Prepared can restore after the clear.
	after, err := restorer.RestoreText("x "+hits[0].Placeholder+" y", privacy.PlainText)
	if err != nil || !strings.Contains(after.Text, sentinelWord) {
		t.Fatalf("case=post-clear-active-restore-failed code=%s", codeOf(t, err))
	}
	if _, err := j.Payload(context.Background(), "req-before-clear"); err == nil {
		t.Fatal("case=cleared-payload-exposed")
	}
	clearedSummary, err := j.Summary(context.Background(), 7)
	if err != nil {
		t.Fatalf("case=cleared-summary-failed code=%s", codeOf(t, err))
	}
	if clearedSummary.RecordedRequests != 0 {
		t.Fatalf("case=cleared-summary-count count=%d", clearedSummary.RecordedRequests)
	}
	if clearedSummary.Coverage == CoverageUnavailable {
		// The clear boundary proves the empty range was deliberate.
		t.Fatalf("case=cleared-range-unavailable")
	}

	// New work after the clear is recorded under the new generation.
	setClock(now.Add(time.Minute))
	next := j.Begin(meta, p.policy)
	next.Prepared(prep)
	next.Dispatched()
	next.Finish(Outcome{FinishedAt: now.Add(time.Minute), DispatchAttempted: true})
	prep.Close()
	page, err = j.List(context.Background(), Query{Limit: 50})
	if err != nil {
		t.Fatalf("case=list-after-new-work-failed code=%s", codeOf(t, err))
	}
	if len(page.Records) != 1 {
		t.Fatalf("case=new-generation-record-count count=%d", len(page.Records))
	}
	closeTestJournal(t, j)
}

// TestJournalTicketKeepsOnlyCopies proves the ticket and journal retain no
// masking-engine handle: only owned copies of the bounded facts survive
// Prepared.Close, so a closed lease or restorer cannot be reached again.
func TestJournalTicketKeepsOnlyCopies(t *testing.T) {
	now := time.Date(2026, 10, 27, 14, 0, 0, 0, time.UTC)
	j, _ := openTestJournal(t, Options{Now: testClock(now)})
	p := newPipeline(t, func(s *privacy.Settings) { s.Words = []string{sentinelWord} })
	meta := testMeta()
	meta.RequestID = "req-copies"
	ticket := j.Begin(meta, p.policy)
	prep := p.prepareMasked(t, meta, chatBody(sentinelWord))
	hits := prep.Hits()
	ticket.Prepared(prep)
	ticket.Dispatched()
	// Close the request first: every lease, restorer and store reference the
	// engine held is gone, and Prepared no longer yields a body, hits or
	// capture.
	prep.Close()
	if prep.Body() != nil || prep.Hits() != nil || prep.Restorer() != nil || prep.Capture().SizeBytes() != 0 {
		t.Fatal("case=prepared-not-closed")
	}
	ticket.Finish(Outcome{FinishedAt: now, DispatchAttempted: true})
	time.Sleep(20 * time.Millisecond)

	record := firstRecord(t, j)
	if len(record.Values) == 0 {
		t.Fatalf("case=copied-hits-missing hits=%d", len(hits))
	}
	payload, err := j.Payload(context.Background(), "req-copies")
	if err != nil {
		t.Fatalf("case=copied-payload-failed code=%s", codeOf(t, err))
	}
	if payload.Body == "" || len(payload.Snips) == 0 {
		t.Fatal("case=copied-payload-empty")
	}
	if _, err := j.Reveal(context.Background(), "req-copies", record.Values[0].ID); err != nil {
		t.Fatalf("case=copied-capture-failed code=%s", codeOf(t, err))
	}
	// Close drops the sensitive detail; the durable summary stays readable.
	closeTestJournal(t, j)
	if _, err := j.Payload(context.Background(), "req-copies"); err == nil {
		t.Fatal("case=closed-detail-survived")
	}
	if _, err := j.Reveal(context.Background(), "req-copies", record.Values[0].ID); err == nil {
		t.Fatal("case=closed-capture-survived")
	}
	// The journal must not hold a masking-engine type anywhere.
	assertNoEnginePointers(t, ticket)
	assertNoEnginePointers(t, j)
}

// TestJournalInertRequestsKeepNoContent covers the approved "no detail needed"
// cases: disabled policy, local provider exception and a block decision keep a
// safe summary without the request body, and a failure keeps only its stage
// code.
func TestJournalInertRequestsKeepNoContent(t *testing.T) {
	now := time.Date(2026, 10, 27, 15, 0, 0, 0, time.UTC)

	t.Run("a disabled policy records only the metadata", func(t *testing.T) {
		j, _ := openTestJournal(t, Options{Now: testClock(now)})
		p := newPipeline(t, nil)
		meta := testMeta()
		meta.RequestID = "req-disabled"
		ticket := j.Begin(meta, p.policy)
		prep := p.prepareMasked(t, meta, chatBody(sentinelWord))
		ticket.Prepared(prep)
		ticket.Dispatched()
		prep.Close()
		ticket.Finish(Outcome{FinishedAt: now, DispatchAttempted: true, DownstreamStatus: statusPtr(200)})
		closeTestJournal(t, j)
		record := firstRecord(t, j)
		if record.Counts != (Counts{}) || len(record.Values) != 0 {
			t.Fatalf("case=disabled-recorded-hits masked=%d values=%d", record.Counts.Masked, len(record.Values))
		}
		if record.PayloadAvailable {
			t.Fatal("case=disabled-payload-kept")
		}
		if record.Provider != "provider-1" || record.Model != "public-model-1" {
			t.Fatal("case=disabled-lost-metadata")
		}
	})

	t.Run("a block decision keeps its fixed stage and no body", func(t *testing.T) {
		j, _ := openTestJournal(t, Options{Now: testClock(now)})
		p := newPipeline(t, func(s *privacy.Settings) {
			s.Actions = map[string]string{"API_KEY": "block"}
		})
		meta := testMeta()
		meta.RequestID = "req-blocked"
		ticket := j.Begin(meta, p.policy)
		prep, err := p.prepare(t, meta, chatBody(sentinelSecret))
		if prep == nil {
			t.Fatal("case=block-prepare-nil")
		}
		if err == nil {
			prep.Close()
			t.Fatal("case=block-not-observed")
		}
		ticket.Prepared(prep)
		prep.Close()
		// The provider was never called, so nothing was dispatched.
		ticket.Finish(Outcome{FinishedAt: now, ErrorCode: "privacy_blocked"})
		closeTestJournal(t, j)
		record := firstRecord(t, j)
		if record.ErrorCode != "privacy_blocked" {
			t.Fatalf("case=block-code-wrong length=%d", len(record.ErrorCode))
		}
		if record.DispatchAttempted || record.UpstreamStatus != nil {
			t.Fatal("case=block-claimed-dispatch")
		}
		if record.PayloadAvailable {
			t.Fatal("case=block-stored-body")
		}
		if record.Counts.Blocked == 0 {
			t.Fatal("case=block-total-missing")
		}
	})

	t.Run("a masking failure keeps only its safe code", func(t *testing.T) {
		j, _ := openTestJournal(t, Options{Now: testClock(now)})
		// An unavailable repository cannot prepare, so the request fails before
		// any external body exists.
		dir := filepath.Join(t.TempDir(), "state")
		parent := filepath.Dir(dir)
		if err := os.MkdirAll(parent, 0o700); err != nil {
			t.Fatalf("case=fixture-parent-failed")
		}
		anchor, err := os.OpenRoot(parent)
		if err != nil {
			t.Fatalf("case=fixture-anchor-failed")
		}
		t.Cleanup(func() { _ = anchor.Close() })
		repo, openErr := privacy.OpenRepository(dir, privacy.RepositoryOptions{DurableAncestor: anchor})
		if openErr != nil || repo == nil {
			t.Fatalf("case=fixture-repository-failed")
		}
		svc, svcErr := privacy.NewService(context.Background(), repo, privacy.ServiceDeps{})
		if svcErr != nil || svc == nil {
			t.Fatalf("case=fixture-service-failed")
		}
		// An unavailable policy is the documented "cannot mask" stage; it fails
		// before any body or dispatch exists.
		policy := privacy.Policy{}
		meta := testMeta()
		meta.RequestID = "req-failure"
		ticket := j.Begin(meta, policy)
		prep, prepErr := svc.Prepare(context.Background(), policy, meta,
			json.RawMessage(chatBody(sentinelSecret)))
		if prep == nil {
			t.Fatal("case=failure-prepare-nil")
		}
		if prepErr == nil {
			prep.Close()
			t.Fatal("case=failure-not-observed")
		}
		ticket.Prepared(prep)
		prep.Close()
		ticket.Finish(Outcome{FinishedAt: now, ErrorCode: codeOf(t, prepErr)})
		closeTestJournal(t, j)
		record := firstRecord(t, j)
		if record.ErrorCode == "" {
			t.Fatal("case=failure-code-missing")
		}
		if record.PayloadAvailable {
			t.Fatal("case=failure-stored-body")
		}
		if record.UpstreamStatus != nil || record.DownstreamStatus != nil {
			t.Fatal("case=failure-claimed-status")
		}
	})

	t.Run("an unsafe request ID is replaced by a fixed token", func(t *testing.T) {
		j, _ := openTestJournal(t, Options{Now: testClock(now)})
		p := newPipeline(t, func(s *privacy.Settings) { s.Words = []string{sentinelWord} })
		for _, raw := range []string{"../../etc/passwd", strings.Repeat("a", 400), "bad id with spaces"} {
			meta := testMeta()
			meta.RequestID = raw
			ticket := j.Begin(meta, p.policy)
			prep := p.prepareMasked(t, meta, chatBody(sentinelWord))
			ticket.Prepared(prep)
			prep.Close()
			ticket.Finish(Outcome{FinishedAt: now})
		}
		closeTestJournal(t, j)
		page, err := j.List(context.Background(), Query{Limit: 10})
		if err != nil {
			t.Fatalf("case=list-failed code=%s", codeOf(t, err))
		}
		if len(page.Records) != 3 {
			t.Fatalf("case=unsafe-id-record-count count=%d", len(page.Records))
		}
		for _, record := range page.Records {
			if len(record.ID) > maxRecordIDBytes || !safeToken(record.ID) {
				t.Fatalf("case=unsafe-id-kept length=%d", len(record.ID))
			}
			if strings.ContainsAny(record.ID, "/\\") {
				t.Fatal("case=id-looks-like-path")
			}
		}
	})
}

// assertNoEnginePointers fails when any exported or unexported field of v holds
// a masking-engine handle. The journal is meant to keep plain copies only.
func assertNoEnginePointers(t *testing.T, v any) {
	t.Helper()
	if v == nil {
		return
	}
	value := reflect.ValueOf(v)
	if value.Kind() == reflect.Pointer {
		if value.IsNil() {
			return
		}
		value = value.Elem()
	}
	if value.Kind() != reflect.Struct {
		return
	}
	forbidden := []reflect.Type{
		reflect.TypeOf((*privacy.Prepared)(nil)),
		reflect.TypeOf((*privacy.MappingLease)(nil)),
		reflect.TypeOf((*privacy.Restorer)(nil)),
		reflect.TypeOf((*privacy.TokenStore)(nil)),
	}
	typ := value.Type()
	for i := 0; i < typ.NumField(); i++ {
		field := typ.Field(i)
		for _, banned := range forbidden {
			if field.Type == banned {
				t.Fatalf("case=engine-pointer-retained field=%s", field.Name)
			}
		}
	}
}
