package privacy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeModelManager is a narrow test double for the ModelManager boundary. It
// records only call counts, priorities and frozen identities; it never claims a
// real detector, artifact or download.
type fakeModelManager struct {
	mu       sync.Mutex
	identity ModelIdentity
	status   ModelStatus

	label string
	value string
	wait  time.Duration
	// sleep is real work inside Find, so the service's measured Masking phase
	// provably covers model inference time rather than only the reported wait.
	sleep time.Duration
	// artifactOverride replaces the identity a Find reports so a mismatch can
	// be simulated. Nil reports the manager's own identity.
	artifactOverride *ModelIdentity
	findErr          error
	findEnter        func(ctx context.Context)
	blockUntilDone   bool

	findCalls  int
	priorities []Priority
	expected   []ModelIdentity
	texts      [][]string

	findCachedCalls int
	cachedTexts     [][]string
	cached          map[string][]Found
	cachedChunked   map[string]bool
	cachedErr       error

	verifyCalls int
	resetCalls  int
	removeCalls int
	closeCalls  int
	cancelCalls int
	startCalls  int

	verifyErr  error
	verifyHook func(ctx context.Context)
	resetErr   error
	removeErr  error
	closeErr   error
	startErr   error

	receipt DownloadReceipt

	resetHook  func(ctx context.Context)
	removeHook func(ctx context.Context)
	// resetContexts keeps the exact context of every ResetCache call so a test
	// can assert the service passes the caller's context through.
	resetContexts []context.Context
}

func (m *fakeModelManager) Find(ctx context.Context, texts []string, priority Priority, expected ModelIdentity) (FindResult, error) {
	m.mu.Lock()
	m.findCalls++
	m.priorities = append(m.priorities, priority)
	m.expected = append(m.expected, expected)
	m.texts = append(m.texts, append([]string(nil), texts...))
	identity, label, value, wait, err, enter, block := m.identity, m.label, m.value, m.wait, m.findErr, m.findEnter, m.blockUntilDone
	sleep := m.sleep
	if m.artifactOverride != nil {
		identity = *m.artifactOverride
	}
	m.mu.Unlock()

	if enter != nil {
		enter(ctx)
	}
	if sleep > 0 {
		select {
		case <-time.After(sleep):
		case <-ctx.Done():
			return FindResult{Matches: make([][]Found, len(texts)), ModelArtifact: identity, Wait: wait}, ctx.Err()
		}
	}
	if block {
		<-ctx.Done()
		return FindResult{Matches: make([][]Found, len(texts)), ModelArtifact: identity, Wait: wait}, ctx.Err()
	}
	if err != nil {
		return FindResult{Matches: make([][]Found, len(texts)), ModelArtifact: identity, Wait: wait}, err
	}
	matches := make([][]Found, len(texts))
	for i, text := range texts {
		if label == "" || value == "" {
			continue
		}
		if at := strings.Index(text, value); at >= 0 {
			matches[i] = []Found{{Start: at, End: at + len(value), Label: label}}
		}
	}
	return FindResult{Matches: matches, ModelArtifact: identity, Wait: wait}, nil
}

// FindCached is the narrow cache-only surface of this double. It answers only
// configured stored texts; every other text is a miss.
func (m *fakeModelManager) FindCached(_ context.Context, texts []string, expected ModelIdentity) (CachedFindResult, error) {
	m.mu.Lock()
	m.findCachedCalls++
	m.cachedTexts = append(m.cachedTexts, append([]string(nil), texts...))
	identity, cached, chunked, err := m.identity, m.cached, m.cachedChunked, m.cachedErr
	m.mu.Unlock()
	result := CachedFindResult{
		Matches:       make([][]Found, len(texts)),
		Hits:          make([]bool, len(texts)),
		ModelArtifact: identity,
	}
	if expected != identity {
		return CachedFindResult{ModelArtifact: identity}, &Error{Code: CodeConfigurationUnavailable}
	}
	for index, text := range texts {
		spans, ok := cached[text]
		if !ok {
			continue
		}
		result.Matches[index] = spans
		result.Hits[index] = true
		if chunked[text] {
			if result.Chunked == nil {
				result.Chunked = make([]bool, len(texts))
			}
			result.Chunked[index] = true
		}
	}
	return result, err
}

func (m *fakeModelManager) findSnapshot() (int, [][]string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	texts := make([][]string, len(m.texts))
	for i := range m.texts {
		texts[i] = append([]string(nil), m.texts[i]...)
	}
	return m.findCalls, texts
}

func (m *fakeModelManager) snapshotCacheCalls() (int, [][]string) {	m.mu.Lock()
	defer m.mu.Unlock()
	texts := make([][]string, len(m.cachedTexts))
	for i := range m.cachedTexts {
		texts[i] = append([]string(nil), m.cachedTexts[i]...)
	}
	return m.findCachedCalls, texts
}

func (m *fakeModelManager) ArtifactIdentity() ModelIdentity {	m.mu.Lock()
	defer m.mu.Unlock()
	return m.identity
}

func (m *fakeModelManager) Status() ModelStatus {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.status
}

func (m *fakeModelManager) Verify(ctx context.Context) error {
	m.mu.Lock()
	m.verifyCalls++
	hook, err := m.verifyHook, m.verifyErr
	m.mu.Unlock()
	if hook != nil {
		hook(ctx)
	}
	return err
}

func (m *fakeModelManager) StartDownload() (DownloadReceipt, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.startCalls++
	if m.startErr != nil {
		return DownloadReceipt{}, m.startErr
	}
	return m.receipt, nil
}

func (m *fakeModelManager) CancelDownload() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.cancelCalls++
}

func (m *fakeModelManager) Remove(ctx context.Context) error {
	m.mu.Lock()
	m.removeCalls++
	hook := m.removeHook
	err := m.removeErr
	m.mu.Unlock()
	if hook != nil {
		hook(ctx)
	}
	return err
}

func (m *fakeModelManager) ResetCache(ctx context.Context) error {
	m.mu.Lock()
	m.resetCalls++
	hook := m.resetHook
	err := m.resetErr
	m.resetContexts = append(m.resetContexts, ctx)
	m.mu.Unlock()
	if hook != nil {
		hook(ctx)
	}
	return err
}

func (m *fakeModelManager) Close(ctx context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.closeCalls++
	return m.closeErr
}

func (m *fakeModelManager) snapshotCalls() (find, verify, reset, remove, close, cancel, start int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.findCalls, m.verifyCalls, m.resetCalls, m.removeCalls, m.closeCalls, m.cancelCalls, m.startCalls
}

func (m *fakeModelManager) lastPriorities() []Priority {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]Priority(nil), m.priorities...)
}

func (m *fakeModelManager) lastExpected() []ModelIdentity {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]ModelIdentity(nil), m.expected...)
}

// serviceFixture is one real repository, a service over it and the fake
// manager boundary.
type serviceFixture struct {
	repo    *Repository
	svc     *Service
	manager *fakeModelManager
	dir     string
}

func newServiceFixture(t *testing.T, mutate func(*Settings), model bool) *serviceFixture {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "state")
	repo := mustOpenPrivacy(t, dir)
	if mutate != nil {
		settings := repo.Inspect().Settings
		settings.Enabled = true
		mutate(&settings)
		updateWithSettings(t, repo, repo.Inspect().Revision, func(s *Settings) {
			*s = settings
		})
	}
	manager := &fakeModelManager{
		identity: testModelArtifact(),
		status: ModelStatus{
			Supported: true,
			Installed: model,
			Size:      1024,
			ModelID:   "synthetic-model",
			Device:    ModelDeviceUnknown,
		},
		label:   "private_person",
		value:   "Alice Example",
		receipt: DownloadReceipt{OperationID: "synthetic-op", State: "downloading"},
	}
	svc, err := NewService(context.Background(), repo, ServiceDeps{Guard: manager, MemoryLimits: testMemoryLimits(nil)})
	if err != nil {
		t.Fatalf("case=new-service-failed code=%s", privacyErrorCode(t, err))
	}
	if svc == nil {
		t.Fatal("case=new-service-nil")
	}
	return &serviceFixture{repo: repo, svc: svc, manager: manager, dir: dir}
}

func (f *serviceFixture) update(t *testing.T, mutate func(*Settings)) PrivacyDocument {
	t.Helper()
	doc := f.svc.Inspect()
	settings := doc.Settings
	if mutate != nil {
		mutate(&settings)
	}
	got, err := f.svc.Update(context.Background(), UpdateRequest{BaseRevision: doc.Revision, Settings: settings})
	if err != nil {
		t.Fatalf("case=service-update-failed code=%s", privacyErrorCode(t, err))
	}
	return got
}

func (s *Service) storePointer() *TokenStore {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.store
}

func (s *Service) admission() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.admissionOpen
}

func codeOf(err error) string {
	var pe *Error
	if errors.As(err, &pe) && pe != nil {
		return pe.Code
	}
	return ""
}

func preparedRestores(t *testing.T, prep *Prepared, text string) string {
	t.Helper()
	if prep == nil {
		t.Fatal("case=prepared-nil")
	}
	defer prep.Close()
	restorer := prep.Restorer()
	if restorer == nil {
		t.Fatal("case=prepared-restorer-missing")
	}
	result, err := restorer.RestoreText(text, PlainText)
	if err != nil {
		t.Fatalf("case=restore-failed code=%s", privacyErrorCode(t, err))
	}
	return result.Text
}

// preparedPlaceholder returns the one canonical placeholder this prepared
// request emitted for kind and requires the body to contain it. It fails when
// the hit is missing or ambiguous, so a test cannot silently assert against an
// empty or unrelated mapping.
func preparedPlaceholder(t *testing.T, id, kind string, prep *Prepared) string {
	t.Helper()
	if prep == nil {
		t.Fatalf("case=%s-prepared-missing", id)
	}
	placeholder := ""
	hits := prep.Hits()
	for _, hit := range hits {
		if hit.Kind != kind || hit.Action != maskAction || hit.Placeholder == "" {
			continue
		}
		if placeholder != "" && placeholder != hit.Placeholder {
			t.Fatalf("case=%s-placeholder-ambiguous hits=%d", id, len(hits))
		}
		placeholder = hit.Placeholder
	}
	if placeholder == "" {
		t.Fatalf("case=%s-placeholder-missing hits=%d", id, len(hits))
	}
	if body := prep.Body(); body == nil || !bytes.Contains(body, []byte(placeholder)) {
		t.Fatalf("case=%s-placeholder-not-in-body placeholder_len=%d", id, len(placeholder))
	}
	return placeholder
}

// preparedPlaceholderRestores feeds the request's actual emitted placeholder
// through its own restorer, requires the exact original and exactly one
// canonical restored count, and then proves the lease still owns only this
// request's mappings. An empty map or a restorer that returns its input
// unchanged cannot pass.
func preparedPlaceholderRestores(t *testing.T, id, kind, original string, prep *Prepared) string {
	t.Helper()
	placeholder := preparedPlaceholder(t, id, kind, prep)
	restorer := prep.Restorer()
	if restorer == nil {
		t.Fatalf("case=%s-restorer-missing", id)
	}
	result, err := restorer.RestoreText("value "+placeholder+" here", PlainText)
	if err != nil {
		t.Fatalf("case=%s-restore-failed code=%s", id, codeOf(err))
	}
	if result.Text != "value "+original+" here" || bytes.Contains([]byte(result.Text), []byte(placeholder)) {
		t.Fatalf("case=%s-restore-wrong length=%d", id, len(result.Text))
	}
	if len(result.Restored) != 1 || result.Restored[placeholder] != 1 {
		t.Fatalf("case=%s-restore-count count=%d", id, len(result.Restored))
	}

	prep.mu.Lock()
	lease := prep.lease
	prep.mu.Unlock()
	if lease == nil || lease.mappingLeaseState == nil {
		t.Fatalf("case=%s-lease-missing", id)
	}
	masked := make(map[string]bool)
	for _, hit := range prep.Hits() {
		if hit.Placeholder != "" {
			masked[hit.Placeholder] = true
		}
	}
	mappings := lease.snapshotMappings()
	if len(masked) == 0 || len(mappings) != len(masked) {
		t.Fatalf("case=%s-lease-mapping-count count=%d masked=%d", id, len(mappings), len(masked))
	}
	for replacement := range masked {
		if mappings[replacement] == "" {
			t.Fatalf("case=%s-lease-mapping-lost count=%d", id, len(mappings))
		}
	}
	if mappings[placeholder] != original {
		t.Fatalf("case=%s-lease-mapping-wrong count=%d", id, len(mappings))
	}
	return placeholder
}

// storeOwnsPlaceholder reports whether store still retains replacement as an
// active mapping. It reads only the collision index under the store lock.
func storeOwnsPlaceholder(t *testing.T, id string, store *TokenStore, replacement string) bool {
	t.Helper()
	if store == nil || store.tokenStoreState == nil {
		t.Fatalf("case=%s-store-missing", id)
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	if store.destroyed {
		t.Fatalf("case=%s-store-destroyed", id)
	}
	_, ok := store.tokens[replacement]
	return ok
}

// preparedLeaseStore returns the store this prepared request froze, without
// taking the store lock, so a mutation can be checked against it.
func preparedLeaseStore(t *testing.T, id string, prep *Prepared) *TokenStore {
	t.Helper()
	if prep == nil {
		t.Fatalf("case=%s-prepared-missing", id)
	}
	prep.mu.Lock()
	lease := prep.lease
	prep.mu.Unlock()
	if lease == nil || lease.mappingLeaseState == nil || lease.store == nil {
		t.Fatalf("case=%s-lease-store-missing", id)
	}
	return lease.store
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("case=%s-timeout", what)
}

func mustPrivacyBody(t *testing.T, content string) []byte {
	t.Helper()
	body, err := json.Marshal(struct {
		Content string `json:"content"`
	}{Content: content})
	if err != nil {
		t.Fatalf("case=body-marshal-failed")
	}
	return body
}

// TestRequestMetaFormattingAndJSONStayPrivate keeps the full internal request
// metadata out of default formatting and out of JSON. A URL may carry
// credentials or a path, and the other fields identify one request; a log line
// or an accidental persistence call must not print or encode them.
func TestRequestMetaFormattingAndJSONStayPrivate(t *testing.T) {
	const (
		requestID = "synthetic-request-identifier"
		session   = "synthetic-session-hmac"
		link      = "synthetic-link-identifier"
		provider  = "synthetic-provider-identifier"
		model     = "synthetic-public-model"
		baseURL   = "https://user:synthetic-url-password@private.example/v1?token=synthetic-url-token"
		agent     = "synthetic-agent-identifier"
	)
	meta := RequestMeta{
		RequestID:   requestID,
		SessionHMAC: session,
		LinkID:      link,
		ProviderID:  provider,
		PublicModel: model,
		BaseURL:     baseURL,
		Agent:       agent,
		StartedAt:   time.Unix(1700000000, 0),
	}
	secrets := []string{requestID, session, link, provider, model, "synthetic-url-password", "synthetic-url-token", agent}

	formatted := []string{
		fmt.Sprint(meta),
		fmt.Sprintf("%v", meta),
		fmt.Sprintf("%+v", meta),
		fmt.Sprintf("%#v", meta),
		fmt.Sprint(&meta),
		fmt.Sprintf("%v", &meta),
		fmt.Sprintf("%+v", &meta),
		fmt.Sprintf("%#v", &meta),
	}
	for i, text := range formatted {
		if text == "" {
			t.Fatalf("case=request-meta-format-empty form=%d", i)
		}
		for _, secret := range secrets {
			if strings.Contains(text, secret) {
				t.Fatalf("case=request-meta-format-leak form=%d secret_len=%d", i, len(secret))
			}
		}
	}
	if !strings.Contains(formatted[0], "privacy.RequestMeta") {
		t.Fatalf("case=request-meta-format-opaque length=%d", len(formatted[0]))
	}

	// An accidental persistence or log encode of the full metadata is refused
	// and returns no data, directly and as a nested field.
	if raw, err := json.Marshal(meta); err == nil || len(raw) != 0 {
		t.Fatalf("case=request-meta-json-accepted bytes=%d", len(raw))
	}
	if raw, err := json.Marshal(&meta); err == nil || len(raw) != 0 {
		t.Fatalf("case=request-meta-json-pointer-accepted bytes=%d", len(raw))
	}
	if raw, err := json.Marshal(struct {
		Meta RequestMeta `json:"meta"`
	}{Meta: meta}); err == nil || len(raw) != 0 {
		t.Fatalf("case=request-meta-json-nested-accepted bytes=%d", len(raw))
	}
	// The refusal itself is a fixed message, never the rejected content.
	if _, err := json.Marshal(meta); err == nil {
		t.Fatalf("case=request-meta-json-refusal-missing")
	} else {
		for _, secret := range secrets {
			if strings.Contains(err.Error(), secret) {
				t.Fatalf("case=request-meta-json-error-leak secret_len=%d", len(secret))
			}
		}
	}

	// A future journal must still be able to persist an explicit allowed
	// subset by copying fields into its own type; refusing this whole value is
	// not a blanket ban on the permitted metadata.
	allowed, err := json.Marshal(struct {
		RequestID  string `json:"request_id"`
		ProviderID string `json:"provider_id"`
		Public     string `json:"public_model"`
		Agent      string `json:"known_agent"`
	}{meta.RequestID, meta.ProviderID, meta.PublicModel, meta.Agent})
	if err != nil || !bytes.Contains(allowed, []byte(requestID)) {
		t.Fatalf("case=request-meta-allowed-copy-refused bytes=%d", len(allowed))
	}
	for _, forbidden := range []string{"synthetic-url-password", session, link} {
		if bytes.Contains(allowed, []byte(forbidden)) {
			t.Fatalf("case=request-meta-allowed-copy-leak bytes=%d", len(allowed))
		}
	}
}

// TestPrivacyFrozenPolicyAndRemoveRace covers the instance-level coordination:
// frozen policy/store isolation, the close-before-remove order, the approved C
// projections through Inspect/Update, the repair key preparation seam and the
// callback lifecycle.
func TestPrivacyFrozenPolicyAndRemoveRace(t *testing.T) {
	t.Run("a frozen policy keeps its own words and store", func(t *testing.T) {
		fx := newServiceFixture(t, func(s *Settings) {
			s.Words = []string{"alpha-secret"}
		}, false)
		old := fx.svc.Freeze()
		if old.data == nil {
			t.Fatal("case=frozen-policy-unavailable")
		}
		body := mustPrivacyBody(t, "value alpha-secret here")
		oldPrep, err := fx.svc.Prepare(context.Background(), old, RequestMeta{SessionHMAC: "synthetic-frozen"}, body)
		if err != nil {
			t.Fatalf("case=old-prepare-failed code=%s", privacyErrorCode(t, err))
		}
		if bytes.Contains(oldPrep.Body(), []byte("alpha-secret")) {
			t.Fatal("case=old-policy-did-not-mask")
		}

		fx.update(t, func(s *Settings) {
			s.Words = []string{"beta-secret"}
		})
		// The old request keeps its own policy and store even after the save.
		if restored := preparedRestores(t, oldPrep, "value alpha-secret here"); restored != "value alpha-secret here" {
			t.Fatalf("case=old-restore-wrong length=%d", len(restored))
		}
		newPrep, err := fx.svc.Prepare(context.Background(), fx.svc.Freeze(), RequestMeta{SessionHMAC: "synthetic-new"}, body)
		if err != nil {
			t.Fatalf("case=new-prepare-failed code=%s", privacyErrorCode(t, err))
		}
		if !bytes.Contains(newPrep.Body(), []byte("alpha-secret")) {
			t.Fatal("case=new-policy-masked-a-retired-word")
		}
		if restored := preparedRestores(t, newPrep, "value beta-secret here"); restored != "value beta-secret here" {
			t.Fatalf("case=new-restore-wrong length=%d", len(restored))
		}
	})

	t.Run("remove publishes model=false before deleting and keeps the old lease", func(t *testing.T) {
		fx := newServiceFixture(t, func(s *Settings) {
			s.ModelEnabled = true
			s.Personal = true
			s.Words = []string{"alpha-secret"}
		}, true)
		old := fx.svc.Freeze()
		if old.ModelArtifact() != testModelArtifact() {
			t.Fatal("case=freeze-did-not-bind-identity")
		}
		storeBefore := fx.svc.storePointer()
		if storeBefore == nil {
			t.Fatal("case=remove-fixture-store-missing")
		}
		body := mustPrivacyBody(t, "Alice Example owns alpha-secret")
		// Fixture check before any mutation: this store really emits the
		// placeholders for both originals. Placeholders are derived from the
		// frozen key, so the same values must appear in the in-flight body.
		fixture, err := fx.svc.Prepare(context.Background(), old, RequestMeta{SessionHMAC: "synthetic-remove-fixture"}, body)
		if err != nil {
			t.Fatalf("case=remove-fixture-prepare-failed code=%s", privacyErrorCode(t, err))
		}
		personPlaceholder := preparedPlaceholder(t, "remove-fixture-person", "PERSON", fixture)
		termPlaceholder := preparedPlaceholder(t, "remove-fixture-term", "TERM", fixture)
		fixture.Close()
		started := make(chan struct{})
		release := make(chan struct{})
		var once sync.Once
		fx.manager.findEnter = func(ctx context.Context) {
			once.Do(func() { close(started) })
			<-release
		}
		type result struct {
			prep *Prepared
			err  error
		}
		prepared := make(chan result, 1)
		go func() {
			prep, err := fx.svc.Prepare(context.Background(), old, RequestMeta{SessionHMAC: "synthetic-remove"}, body)
			prepared <- result{prep: prep, err: err}
		}()
		<-started

		removeErr := make(chan error, 1)
		fx.manager.removeHook = func(ctx context.Context) {
			// The closing save must already be published when deletion starts.
			if fx.svc.Inspect().Settings.ModelEnabled {
				t.Error("case=remove-deleted-before-disable-commit")
			}
		}
		go func() {
			_, err := fx.svc.RemoveModel(context.Background(), ModelCommand{ModelID: ModelAstrLinkGuard})
			removeErr <- err
		}()
		waitFor(t, "model-disabled", func() bool { return !fx.svc.Inspect().Settings.ModelEnabled })
		close(release)
		got := <-prepared
		if err := <-removeErr; err != nil {
			t.Fatalf("case=remove-failed code=%s", privacyErrorCode(t, err))
		}
		if got.err != nil {
			t.Fatalf("case=inflight-request-failed code=%s", privacyErrorCode(t, got.err))
		}
		if got.prep == nil || got.prep.Body() == nil {
			t.Fatal("case=inflight-request-lost-body")
		}
		if bytes.Contains(got.prep.Body(), []byte("Alice Example")) {
			t.Fatal("case=inflight-request-unmasked")
		}
		// The pre-mutation fixture already proved these are the canonical
		// placeholders for this frozen key; the in-flight body must carry them.
		maskedBody := got.prep.Body()
		if !bytes.Contains(maskedBody, []byte(personPlaceholder)) || !bytes.Contains(maskedBody, []byte(termPlaceholder)) {
			t.Fatalf("case=inflight-remove-placeholder-changed person_len=%d term_len=%d",
				len(personPlaceholder), len(termPlaceholder))
		}
		// The request froze the pre-remove store, not an empty one created by
		// the closing save, and its own mapping still owns both originals.
		if preparedLeaseStore(t, "inflight-remove", got.prep) != storeBefore {
			t.Fatal("case=inflight-remove-lease-store-replaced")
		}
		if restored := preparedPlaceholderRestores(t, "inflight-remove", "PERSON", "Alice Example", got.prep); restored != personPlaceholder {
			t.Fatalf("case=inflight-remove-placeholder-mismatch length=%d", len(restored))
		}
		if restored := preparedPlaceholderRestores(t, "inflight-remove-term", "TERM", "alpha-secret", got.prep); restored != termPlaceholder {
			t.Fatalf("case=inflight-remove-term-placeholder-mismatch length=%d", len(restored))
		}
		if fx.svc.Inspect().Settings.ModelEnabled {
			t.Fatal("case=remove-left-model-enabled")
		}
		if _, _, _, remove, _, _, _ := fx.manager.snapshotCalls(); remove != 1 {
			t.Fatalf("case=remove-call-count count=%d", remove)
		}
	})

	t.Run("a finished download never enables the model", func(t *testing.T) {
		fx := newServiceFixture(t, nil, false)
		receipt, err := fx.svc.StartDownload(ModelCommand{ModelID: ModelAstrLinkGuard})
		if err != nil {
			t.Fatalf("case=start-download-failed code=%s", privacyErrorCode(t, err))
		}
		if receipt.OperationID != "synthetic-op" || receipt.State != "downloading" {
			t.Fatalf("case=receipt-unexpected id_len=%d state_len=%d", len(receipt.OperationID), len(receipt.State))
		}
		fx.manager.mu.Lock()
		fx.manager.status.Installed = true
		fx.manager.status.Downloading = false
		fx.manager.mu.Unlock()
		doc := fx.svc.Inspect()
		if doc.Settings.ModelEnabled {
			t.Fatal("case=download-enabled-model")
		}
		if !doc.Model.Installed {
			t.Fatal("case=status-not-projected")
		}
		_, _ = fx.svc.CancelDownload(ModelCommand{ModelID: ModelAstrLinkGuard})
		if _, _, _, _, _, cancel, _ := fx.manager.snapshotCalls(); cancel != 1 {
			t.Fatalf("case=cancel-call-count count=%d", cancel)
		}
	})

	t.Run("a pre-C failure keeps the old revision and an in-flight request's policy", func(t *testing.T) {
		fx := newServiceFixture(t, func(s *Settings) {
			s.Words = []string{"alpha-secret"}
			s.Personal = true
			s.ModelEnabled = true
		}, true)
		before := fx.svc.Inspect()

		// One request has already frozen its policy and is inside the detector
		// when the failing save starts.
		started := make(chan struct{})
		release := make(chan struct{})
		var once sync.Once
		fx.manager.findEnter = func(ctx context.Context) {
			gate := false
			once.Do(func() {
				gate = true
				close(started)
			})
			if gate {
				<-release
			}
		}
		frozen := fx.svc.Freeze()
		if frozen.data == nil || frozen.ModelArtifact() != fx.manager.ArtifactIdentity() {
			t.Fatal("case=pre-c-freeze-incomplete")
		}
		type outcome struct {
			prep *Prepared
			err  error
		}
		inflight := make(chan outcome, 1)
		go func() {
			prep, err := fx.svc.Prepare(context.Background(), frozen, RequestMeta{SessionHMAC: "synthetic-pre-c"},
				mustPrivacyBody(t, "Alice Example says alpha-secret"))
			inflight <- outcome{prep: prep, err: err}
		}()
		<-started

		injected := os.ErrPermission
		fx.repo.fs.rename = func(root *os.Root, oldName, newName string) error {
			if newName == privateSettingsName {
				return injected
			}
			return root.Rename(oldName, newName)
		}
		settings := before.Settings
		settings.Words = []string{"beta-secret"}
		got, err := fx.svc.Update(context.Background(), UpdateRequest{
			BaseRevision: before.Revision,
			Settings:     settings,
		})
		if err == nil || StatusCode(err) != 503 {
			t.Fatalf("case=pre-c-save-not-failed code=%s", codeOf(err))
		}
		if got.Revision != before.Revision || got.Available || got.ErrorCode == "" || got.WarningCode != "" {
			t.Fatalf("case=pre-c-projection revision_changed=%t available=%t error_len=%d warning_len=%d",
				got.Revision != before.Revision, got.Available, len(got.ErrorCode), len(got.WarningCode))
		}
		if live := fx.svc.Inspect(); live.Revision != before.Revision || live.Available {
			t.Fatal("case=pre-c-live-projection-changed")
		}
		// Nothing new may freeze or prepare from the failed state: unavailable
		// is never reinterpreted as disabled.
		if p := fx.svc.Freeze(); p.data != nil {
			t.Fatal("case=freeze-after-pre-c-reopened")
		}
		if prep, err := fx.svc.Prepare(context.Background(), frozen, RequestMeta{SessionHMAC: "synthetic-pre-c-new"},
			mustPrivacyBody(t, "value alpha-secret")); err == nil || StatusCode(err) != 503 {
			t.Fatalf("case=new-request-after-pre-c-code code=%s", codeOf(err))
		} else if prep == nil || prep.Body() != nil {
			t.Fatal("case=new-request-after-pre-c-exposed-body")
		}

		// The request that began before the failure finishes with the old policy,
		// its own store and its own restoration lease.
		close(release)
		completed := <-inflight
		if completed.err != nil {
			t.Fatalf("case=inflight-pre-c-failed code=%s", privacyErrorCode(t, completed.err))
		}
		if completed.prep == nil || completed.prep.Body() == nil || completed.prep.Restorer() == nil {
			t.Fatal("case=inflight-pre-c-lost-body")
		}
		if bytes.Contains(completed.prep.Body(), []byte("Alice Example")) ||
			bytes.Contains(completed.prep.Body(), []byte("alpha-secret")) {
			t.Fatal("case=inflight-pre-c-unmasked")
		}
		result, err := completed.prep.Restorer().RestoreText("Alice Example says alpha-secret", PlainText)
		if err != nil || result.Text != "Alice Example says alpha-secret" {
			t.Fatalf("case=inflight-pre-c-restore-failed length=%d code=%s", len(result.Text), codeOf(err))
		}
		completed.prep.Close()

		fx.repo.fs = defaultRepositoryFS()
		storeBeforeRecovery := fx.svc.storePointer()
		recovered, err := fx.svc.Update(context.Background(), UpdateRequest{
			BaseRevision: fx.svc.Inspect().Revision,
			Settings:     settings,
		})
		if err != nil || !recovered.Available || recovered.WarningCode != "" {
			t.Fatalf("case=pre-c-recovery avail=%t warning_len=%d code=%s",
				recovered.Available, len(recovered.WarningCode), codeOf(err))
		}
		// The retained key never changed, so recovery reused the same store
		// rather than rebuilding it.
		if fx.svc.storePointer() != storeBeforeRecovery {
			t.Fatal("case=pre-c-recovery-rebuilt-store")
		}
		recoveredBody := mustPrivacyBody(t, "value beta-secret")
		recoveredPrep, prepErr := fx.svc.Prepare(context.Background(), fx.svc.Freeze(),
			RequestMeta{SessionHMAC: "synthetic-pre-c-recovered"}, recoveredBody)
		if prepErr != nil {
			t.Fatalf("case=pre-c-recovered-prepare-failed code=%s", privacyErrorCode(t, prepErr))
		}
		if bytes.Contains(recoveredPrep.Body(), []byte("beta-secret")) || recoveredPrep.Restorer() == nil {
			t.Fatal("case=pre-c-recovered-prepare-not-masked")
		}
		preparedRestores(t, recoveredPrep, "beta-secret")
	})

	t.Run("a post-C cleanup fault projects the new revision with a warning", func(t *testing.T) {
		fx := newServiceFixture(t, func(s *Settings) {
			s.Words = []string{"alpha-secret"}
		}, false)
		old := fx.svc.Freeze()
		before := fx.svc.Inspect()
		defaultFS := defaultRepositoryFS()
		fx.repo.fs.remove = func(root *os.Root, name string) error {
			if name == privateRepairName {
				return os.ErrPermission
			}
			return defaultFS.remove(root, name)
		}
		settings := before.Settings
		settings.Words = []string{"beta-secret"}
		got, err := fx.svc.Update(context.Background(), UpdateRequest{
			BaseRevision: before.Revision,
			Settings:     settings,
		})
		if err != nil {
			t.Fatalf("case=post-c-fault-returned-save-error code=%s", codeOf(err))
		}
		if got.Revision == before.Revision || !got.Available || got.ErrorCode != "" ||
			got.WarningCode != WarningCleanupPending {
			t.Fatalf("case=post-c-projection revision_changed=%t available=%t error_len=%d warning_len=%d",
				got.Revision != before.Revision, got.Available, len(got.ErrorCode), len(got.WarningCode))
		}
		if live := fx.svc.Inspect(); live.Revision != got.Revision || live.WarningCode != WarningCleanupPending {
			t.Fatal("case=post-c-live-warning-lost")
		}
		// An available+warning policy still freezes and prepares.
		body := mustPrivacyBody(t, "value beta-secret")
		prep, prepErr := fx.svc.Prepare(context.Background(), fx.svc.Freeze(), RequestMeta{SessionHMAC: "synthetic-post-c"}, body)
		if prepErr != nil {
			t.Fatalf("case=warned-prepare-failed code=%s", privacyErrorCode(t, prepErr))
		}
		if bytes.Contains(prep.Body(), []byte("beta-secret")) {
			t.Fatal("case=warned-prepare-unmasked")
		}
		preparedRestores(t, prep, "beta-secret")
		// The pre-save frozen request keeps the old policy and its restore.
		oldPrep, err := fx.svc.Prepare(context.Background(), old, RequestMeta{SessionHMAC: "synthetic-post-c-old"}, body)
		if err != nil {
			t.Fatalf("case=old-prepare-after-post-c-failed code=%s", privacyErrorCode(t, err))
		}
		if bytes.Contains(oldPrep.Body(), []byte("alpha-secret")) {
			t.Fatal("case=old-policy-lost-its-word")
		}
		oldPrep.Close()
	})

	t.Run("a post-C cleanup sync fault projects the new revision with a warning", func(t *testing.T) {
		fx := newServiceFixture(t, func(s *Settings) {
			s.Words = []string{"alpha-secret"}
		}, false)
		before := fx.svc.Inspect()
		old := fx.svc.Freeze()
		body := mustPrivacyBody(t, "value gamma-secret")
		defaultFS := defaultRepositoryFS()
		markerRemoved := false
		fx.repo.fs.remove = func(root *os.Root, name string) error {
			err := defaultFS.remove(root, name)
			if err == nil && name == privateRepairName {
				markerRemoved = true
			}
			return err
		}
		fx.repo.fs.syncDir = func(root *os.Root) error {
			if markerRemoved {
				markerRemoved = false
				return os.ErrPermission
			}
			return defaultFS.syncDir(root)
		}
		settings := before.Settings
		settings.Words = []string{"beta-secret"}
		got, err := fx.svc.Update(context.Background(), UpdateRequest{
			BaseRevision: before.Revision,
			Settings:     settings,
		})
		if err != nil {
			t.Fatalf("case=cleanup-sync-fault-returned-save-error code=%s", codeOf(err))
		}
		if got.Revision == before.Revision || !got.Available || got.ErrorCode != "" ||
			got.WarningCode != WarningCleanupPending {
			t.Fatalf("case=cleanup-sync-projection revision_changed=%t available=%t error_len=%d warning_len=%d",
				got.Revision != before.Revision, got.Available, len(got.ErrorCode), len(got.WarningCode))
		}
		// The warning is not an error: the next save from the new revision
		// succeeds and clears it, and the pre-save frozen policy still works.
		nextSettings := got.Settings
		nextSettings.Words = []string{"gamma-secret"}
		fx.repo.fs = defaultRepositoryFS()
		next, err := fx.svc.Update(context.Background(), UpdateRequest{BaseRevision: got.Revision, Settings: nextSettings})
		if err != nil || !next.Available || next.WarningCode != "" {
			t.Fatalf("case=cleanup-warning-blocks-next-save avail=%t warning_len=%d code=%s",
				next.Available, len(next.WarningCode), codeOf(err))
		}
		if p := fx.svc.Freeze(); p.data == nil {
			t.Fatal("case=cleanup-warning-policy-unavailable")
		}
		prep, prepErr := fx.svc.Prepare(context.Background(), old, RequestMeta{SessionHMAC: "synthetic-cleanup-sync"}, body)
		if prepErr != nil {
			t.Fatalf("case=cleanup-sync-old-prepare-failed code=%s", privacyErrorCode(t, prepErr))
		}
		if bytes.Contains(prep.Body(), []byte("beta-secret")) {
			t.Fatal("case=cleanup-sync-old-policy-lost-its-word")
		}
		prep.Close()
	})

	t.Run("an explicit key repair prepares a real store after unavailable startup", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "state")
		repo := mustOpenPrivacy(t, dir)
		if err := os.Remove(filepath.Join(dir, privateKeyName)); err != nil {
			t.Fatalf("case=key-fixture-remove-failed")
		}
		repo = mustOpenPrivacy(t, dir)
		manager := &fakeModelManager{identity: testModelArtifact()}
		svc, err := NewService(context.Background(), repo, ServiceDeps{Guard: manager, MemoryLimits: testMemoryLimits(nil)})
		if err != nil {
			t.Fatalf("case=unavailable-construction-failed code=%s", privacyErrorCode(t, err))
		}
		if svc.storePointer() != nil || svc.admission() {
			t.Fatal("case=unavailable-construction-opened-admission")
		}
		// The fence happens before any candidate store exists and while the
		// repair gate is already closed.
		fenced := false
		manager.resetHook = func(context.Context) {
			if svc.storePointer() != nil {
				t.Error("case=reset-after-store-published")
			}
			if svc.admission() {
				t.Error("case=reset-with-admission-open")
			}
			fenced = true
		}
		doc := svc.Inspect()
		if doc.Available || doc.ErrorCode == "" || doc.Revision == "" {
			t.Fatal("case=unavailable-document-incomplete")
		}
		// Non-repair saves stay refused.
		if _, err := svc.Update(context.Background(), UpdateRequest{BaseRevision: doc.Revision, Settings: doc.Settings}); err == nil {
			t.Fatal("case=repair-key-not-required")
		}
		settings := doc.Settings
		settings.Enabled = true
		settings.Words = []string{"alpha-secret"}
		repaired, err := svc.Update(context.Background(), UpdateRequest{
			BaseRevision: doc.Revision,
			Settings:     settings,
			RepairKey:    true,
		})
		if err != nil {
			t.Fatalf("case=key-repair-failed code=%s", privacyErrorCode(t, err))
		}
		if !repaired.Available || repaired.Revision == doc.Revision {
			t.Fatal("case=key-repair-not-published")
		}
		if svc.storePointer() == nil || !svc.admission() {
			t.Fatal("case=key-repair-did-not-open-admission")
		}
		_, _, reset, _, _, _, _ := manager.snapshotCalls()
		if reset != 1 {
			t.Fatalf("case=repair-reset-count count=%d", reset)
		}
		manager.mu.Lock()
		resetContexts := append([]context.Context(nil), manager.resetContexts...)
		manager.mu.Unlock()
		if len(resetContexts) != 1 || resetContexts[0] == nil || resetContexts[0].Err() != nil {
			t.Fatal("case=repair-reset-context-not-caller")
		}
		if !fenced {
			t.Fatal("case=repair-never-fenced-the-cache")
		}
		body := mustPrivacyBody(t, "value alpha-secret")
		prep, prepErr := svc.Prepare(context.Background(), svc.Freeze(), RequestMeta{SessionHMAC: "synthetic-repaired"}, body)
		if prepErr != nil {
			t.Fatalf("case=repaired-prepare-failed code=%s", privacyErrorCode(t, prepErr))
		}
		if bytes.Contains(prep.Body(), []byte("alpha-secret")) {
			t.Fatal("case=repaired-prepare-unmasked")
		}
		preparedRestores(t, prep, "alpha-secret")
		// A later settings-only save must not rebuild the store.
		storeBefore := svc.storePointer()
		resetBefore := reset
		next := svc.Inspect()
		nextSettings := next.Settings
		nextSettings.Words = []string{"beta-secret"}
		if _, err := svc.Update(context.Background(), UpdateRequest{BaseRevision: next.Revision, Settings: nextSettings}); err != nil {
			t.Fatalf("case=settings-only-after-repair-failed code=%s", privacyErrorCode(t, err))
		}
		if svc.storePointer() != storeBefore {
			t.Fatal("case=healthy-settings-save-rebuilt-store")
		}
		if _, _, resetAfter, _, _, _, _ := manager.snapshotCalls(); resetAfter != resetBefore {
			t.Fatalf("case=healthy-settings-save-reset-cache count=%d", resetAfter-resetBefore)
		}
	})

	t.Run("an in-flight request keeps its own store across a store swap", func(t *testing.T) {
		fx := newServiceFixture(t, func(s *Settings) {
			s.Words = []string{"alpha-secret"}
			s.Personal = true
			s.ModelEnabled = true
		}, true)
		storeBefore := fx.svc.storePointer()
		frozen := fx.svc.Freeze()
		// Fixture check before any mutation: the store this request will use
		// really emits the canonical placeholders for both originals.
		fixture, err := fx.svc.Prepare(context.Background(), frozen, RequestMeta{SessionHMAC: "synthetic-inflight-swap-fixture"},
			mustPrivacyBody(t, "Alice Example says alpha-secret"))
		if err != nil {
			t.Fatalf("case=inflight-swap-fixture-failed code=%s", privacyErrorCode(t, err))
		}
		fixtureTerm := preparedPlaceholder(t, "inflight-swap-fixture-term", "TERM", fixture)
		fixturePerson := preparedPlaceholder(t, "inflight-swap-fixture-person", "PERSON", fixture)
		fixture.Close()
		started := make(chan struct{})
		release := make(chan struct{})
		var once sync.Once
		fx.manager.findEnter = func(ctx context.Context) {
			once.Do(func() { close(started) })
			<-release
		}
		type outcome struct {
			prep *Prepared
			err  error
		}
		inflight := make(chan outcome, 1)
		go func() {
			prep, err := fx.svc.Prepare(context.Background(), frozen, RequestMeta{SessionHMAC: "synthetic-inflight-swap"},
				mustPrivacyBody(t, "Alice Example says alpha-secret"))
			inflight <- outcome{prep: prep, err: err}
		}()
		<-started

		// Swap in a freshly prepared candidate store while the request is inside
		// the detector. Admission is closed until publish.
		key := bytes.Repeat([]byte{0x77}, 32)
		publish, abort, err := fx.svc.prepareKeyChange(context.Background(), key, true)
		if err != nil || publish == nil || abort == nil {
			t.Fatalf("case=inflight-swap-prepare-failed code=%s", codeOf(err))
		}
		if fx.svc.admission() {
			t.Fatal("case=inflight-swap-left-admission-open")
		}
		publish()
		swapped := fx.svc.storePointer()
		if swapped == storeBefore || !fx.svc.admission() {
			t.Fatal("case=inflight-swap-not-published")
		}
		close(release)
		got := <-inflight
		if got.err != nil {
			t.Fatalf("case=inflight-after-swap-failed code=%s", privacyErrorCode(t, got.err))
		}
		if got.prep == nil || got.prep.Body() == nil || got.prep.Restorer() == nil {
			t.Fatal("case=inflight-after-swap-lost-body")
		}
		if bytes.Contains(got.prep.Body(), []byte("Alice Example")) ||
			bytes.Contains(got.prep.Body(), []byte("alpha-secret")) {
			t.Fatal("case=inflight-after-swap-unmasked")
		}
		// The request is bound to the store it began with; the swap replaced the
		// service pointer only.
		if preparedLeaseStore(t, "inflight-swap", got.prep) != storeBefore {
			t.Fatal("case=inflight-swap-lease-store-replaced")
		}
		// Its own mapping lease resolves the exact placeholders it emitted for
		// both originals, with canonical counts, using the captured store.
		maskedPlaceholder := preparedPlaceholderRestores(t, "inflight-swap", "TERM", "alpha-secret", got.prep)
		personPlaceholder := preparedPlaceholderRestores(t, "inflight-swap-person", "PERSON", "Alice Example", got.prep)
		if maskedPlaceholder != fixtureTerm || personPlaceholder != fixturePerson {
			t.Fatalf("case=inflight-swap-placeholder-changed term_len=%d person_len=%d",
				len(maskedPlaceholder), len(personPlaceholder))
		}
		if maskedPlaceholder == personPlaceholder {
			t.Fatalf("case=inflight-swap-placeholders-identical placeholder_len=%d", len(maskedPlaceholder))
		}
		if !storeOwnsPlaceholder(t, "inflight-swap-old", storeBefore, maskedPlaceholder) ||
			!storeOwnsPlaceholder(t, "inflight-swap-old-person", storeBefore, personPlaceholder) {
			t.Fatal("case=inflight-swap-old-store-lost-mapping")
		}
		if storeOwnsPlaceholder(t, "inflight-swap-new", swapped, maskedPlaceholder) ||
			storeOwnsPlaceholder(t, "inflight-swap-new-person", swapped, personPlaceholder) {
			t.Fatal("case=inflight-swap-new-store-claims-old-mapping")
		}
		got.prep.Close()
		// Closing the request releases its own reservations, while its known
		// publication legitimately keeps the idle partition entry. The live
		// published store is still usable.
		if swapped == storeBefore || swapped.destroyed {
			t.Fatal("case=inflight-swap-published-store-destroyed")
		}
		// The swapped store is the live one for new requests.
		next, err := fx.svc.Prepare(context.Background(), fx.svc.Freeze(), RequestMeta{SessionHMAC: "synthetic-after-swap"},
			mustPrivacyBody(t, "value alpha-secret"))
		if err != nil {
			t.Fatalf("case=after-swap-prepare-failed code=%s", privacyErrorCode(t, err))
		}
		if restored := preparedRestores(t, next, "value alpha-secret"); restored != "value alpha-secret" {
			t.Fatalf("case=after-swap-restore-wrong length=%d", len(restored))
		}
	})

	t.Run("a reset failure keeps the service unavailable", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "state")
		repo := mustOpenPrivacy(t, dir)
		if err := os.Remove(filepath.Join(dir, privateKeyName)); err != nil {
			t.Fatalf("case=key-fixture-remove-failed")
		}
		repo = mustOpenPrivacy(t, dir)
		manager := &fakeModelManager{identity: testModelArtifact(), resetErr: os.ErrPermission}
		svc, err := NewService(context.Background(), repo, ServiceDeps{Guard: manager, MemoryLimits: testMemoryLimits(nil)})
		if err != nil {
			t.Fatalf("case=unavailable-construction-failed code=%s", privacyErrorCode(t, err))
		}
		doc := svc.Inspect()
		settings := doc.Settings
		settings.Enabled = true
		got, err := svc.Update(context.Background(), UpdateRequest{
			BaseRevision: doc.Revision,
			Settings:     settings,
			RepairKey:    true,
		})
		if err == nil || StatusCode(err) != 503 {
			t.Fatalf("case=reset-failure-not-refused code=%s", codeOf(err))
		}
		if got.Available || got.ErrorCode == "" {
			t.Fatal("case=reset-failure-projected-available")
		}
		if svc.storePointer() != nil || svc.admission() {
			t.Fatal("case=reset-failure-opened-admission")
		}
		if p := svc.Freeze(); p.data != nil {
			t.Fatal("case=reset-failure-froze-a-policy")
		}
		// The failed repair left the repository needing an explicit key repair;
		// until the fault clears and that repair succeeds the gate stays closed.
		manager.mu.Lock()
		manager.resetErr = nil
		manager.mu.Unlock()
		recovered, err := svc.Update(context.Background(), UpdateRequest{
			BaseRevision: svc.Inspect().Revision,
			Settings:     settings,
			RepairKey:    true,
		})
		if err != nil {
			t.Fatalf("case=reset-failure-recovery-failed code=%s", privacyErrorCode(t, err))
		}
		if !recovered.Available || svc.storePointer() == nil || !svc.admission() {
			t.Fatal("case=reset-failure-recovery-not-open")
		}
		if _, _, reset, _, _, _, _ := manager.snapshotCalls(); reset != 2 {
			t.Fatalf("case=reset-failure-recovery-reset-count count=%d", reset)
		}
	})

	t.Run("a store rebind failure keeps the service unavailable", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "state")
		repo := mustOpenPrivacy(t, dir)
		if err := os.Remove(filepath.Join(dir, privateKeyName)); err != nil {
			t.Fatalf("case=key-fixture-remove-failed")
		}
		repo = mustOpenPrivacy(t, dir)
		manager := &fakeModelManager{identity: testModelArtifact()}
		svc, err := NewService(context.Background(), repo, ServiceDeps{Guard: manager, MemoryLimits: testMemoryLimits(nil)})
		if err != nil {
			t.Fatalf("case=construction-failed code=%s", privacyErrorCode(t, err))
		}
		// The candidate store build is the one fallible rebind step after the
		// cache fence. It must fail closed and leave admission closed.
		var built *TokenStore
		svc.newStore = func(key []byte, limits MemoryLimits) (*TokenStore, error) {
			store, buildErr := NewTokenStore(key, limits)
			built = store
			if buildErr != nil {
				return nil, buildErr
			}
			return store, os.ErrPermission
		}
		doc := svc.Inspect()
		settings := doc.Settings
		settings.Enabled = true
		start := svc.Inspect().Revision
		got, err := svc.Update(context.Background(), UpdateRequest{
			BaseRevision: doc.Revision, Settings: settings, RepairKey: true,
		})
		if err == nil || StatusCode(err) != 503 {
			t.Fatalf("case=rebind-failure-code code=%s", codeOf(err))
		}
		if got.Available || got.Revision != start || got.ErrorCode == "" {
			t.Fatal("case=rebind-failure-published")
		}
		if svc.storePointer() != nil || svc.admission() {
			t.Fatal("case=rebind-failure-opened-admission")
		}
		if p := svc.Freeze(); p.data != nil {
			t.Fatal("case=rebind-failure-froze-a-policy")
		}
		if built == nil {
			t.Fatal("case=rebind-failure-never-had-a-candidate")
		}
		built.mu.Lock()
		builtKeyLen := len(built.key)
		builtDestroyed := built.destroyed
		built.mu.Unlock()
		if builtKeyLen != 0 || !builtDestroyed {
			t.Fatalf("case=rebind-failure-candidate-retained key_len=%d destroyed=%t", builtKeyLen, builtDestroyed)
		}
		if _, _, reset, _, _, _, _ := manager.snapshotCalls(); reset != 1 {
			t.Fatalf("case=rebind-failure-reset-count count=%d", reset)
		}

		// After the fault clears the same key binds and the service recovers.
		svc.newStore = nil
		recovered, err := svc.Update(context.Background(), UpdateRequest{
			BaseRevision: svc.Inspect().Revision, Settings: settings, RepairKey: true,
		})
		if err != nil {
			t.Fatalf("case=rebind-recovery-failed code=%s", privacyErrorCode(t, err))
		}
		if !recovered.Available || svc.storePointer() == nil || !svc.admission() {
			t.Fatal("case=rebind-recovery-not-open")
		}
	})

	t.Run("an unavailable startup with a retained key binds once on the first save", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "state")
		repo := mustOpenPrivacy(t, dir)
		keyBefore, err := repo.DeriveKey("tokens")
		if err != nil {
			t.Fatalf("case=derive-before-failed code=%s", privacyErrorCode(t, err))
		}
		if err := os.Remove(filepath.Join(dir, privateSettingsName)); err != nil {
			t.Fatalf("case=settings-fixture-remove-failed")
		}
		repo = mustOpenPrivacy(t, dir)
		manager := &fakeModelManager{identity: testModelArtifact()}
		svc, err := NewService(context.Background(), repo, ServiceDeps{Guard: manager, MemoryLimits: testMemoryLimits(nil)})
		if err != nil {
			t.Fatalf("case=retained-key-construction-failed code=%s", privacyErrorCode(t, err))
		}
		if svc.storePointer() != nil {
			t.Fatal("case=retained-key-startup-built-store")
		}
		doc := svc.Inspect()
		if doc.Available || doc.ErrorCode == "" {
			t.Fatal("case=retained-key-startup-available")
		}
		settings := doc.Settings
		settings.Enabled = true
		settings.Words = []string{"alpha-secret"}
		got, err := svc.Update(context.Background(), UpdateRequest{BaseRevision: doc.Revision, Settings: settings})
		if err != nil {
			t.Fatalf("case=settings-only-first-bind-failed code=%s", privacyErrorCode(t, err))
		}
		if !got.Available || svc.storePointer() == nil || !svc.admission() {
			t.Fatal("case=settings-only-first-bind-not-published")
		}
		if _, _, reset, _, _, _, _ := manager.snapshotCalls(); reset != 1 {
			t.Fatalf("case=first-bind-reset-count count=%d", reset)
		}
		keyAfter, err := repo.DeriveKey("tokens")
		if err != nil || !bytes.Equal(keyAfter, keyBefore) {
			t.Fatal("case=first-bind-rotated-key")
		}
		body := mustPrivacyBody(t, "value alpha-secret")
		prep, prepErr := svc.Prepare(context.Background(), svc.Freeze(), RequestMeta{SessionHMAC: "synthetic-first-bind"}, body)
		if prepErr != nil {
			t.Fatalf("case=first-bind-prepare-failed code=%s", privacyErrorCode(t, prepErr))
		}
		if bytes.Contains(prep.Body(), []byte("alpha-secret")) {
			t.Fatal("case=first-bind-prepare-unmasked")
		}
		preparedRestores(t, prep, "alpha-secret")
	})

	t.Run("an unavailable startup with a retained key verifies a model enable", func(t *testing.T) {
		// openRetainedKeyRecovery removes only the settings document and reopens,
		// producing exactly the supported recovery state: the durable root key is
		// retained but no policy is published, and no key repair is required.
		openRetainedKeyRecovery := func(t *testing.T) *Repository {
			t.Helper()
			dir := filepath.Join(t.TempDir(), "state")
			repo := mustOpenPrivacy(t, dir)
			if err := os.Remove(filepath.Join(dir, privateSettingsName)); err != nil {
				t.Fatalf("case=settings-fixture-remove-failed")
			}
			repo = mustOpenPrivacy(t, dir)
			if repo.Inspect().Available || repo.admissionOpen() {
				t.Fatal("case=retained-key-fixture-available")
			}
			return repo
		}

		t.Run("a successful verify publishes the enabled policy", func(t *testing.T) {
			repo := openRetainedKeyRecovery(t)
			manager := &fakeModelManager{identity: testModelArtifact()}
			svc, err := NewService(context.Background(), repo, ServiceDeps{Guard: manager, MemoryLimits: testMemoryLimits(nil)})
			if err != nil {
				t.Fatalf("case=retained-enable-construction-failed code=%s", privacyErrorCode(t, err))
			}
			doc := svc.Inspect()
			settings := doc.Settings
			settings.Personal = true
			settings.Words = []string{"alpha-secret"}
			settings.Enabled = true
			settings.ModelEnabled = true
			// This recovery needs no repair_key; requiring one here would be a
			// wrong gate, not a safety property.
			got, err := svc.Update(context.Background(), UpdateRequest{
				BaseRevision: doc.Revision,
				Settings:     settings,
			})
			if err != nil {
				t.Fatalf("case=retained-enable-failed code=%s", privacyErrorCode(t, err))
			}
			if _, verify, _, _, _, _, _ := manager.snapshotCalls(); verify != 1 {
				t.Fatalf("case=retained-enable-verify-count count=%d", verify)
			}
			if !got.Available || !got.Settings.ModelEnabled || got.Revision == doc.Revision {
				t.Fatal("case=retained-enable-not-published")
			}
			if svc.storePointer() == nil || !svc.admission() {
				t.Fatal("case=retained-enable-did-not-open-admission")
			}
			// Enabled settings can never be frozen with an unverified artifact.
			frozen := svc.Freeze()
			if frozen.data == nil || frozen.ModelArtifact() != manager.ArtifactIdentity() {
				t.Fatal("case=retained-enable-frozen-without-identity")
			}
			body := mustPrivacyBody(t, "value alpha-secret")
			prep, prepErr := svc.Prepare(context.Background(), frozen, RequestMeta{SessionHMAC: "synthetic-retained-enable"}, body)
			if prepErr != nil {
				t.Fatalf("case=retained-enable-prepare-failed code=%s", privacyErrorCode(t, prepErr))
			}
			if bytes.Contains(prep.Body(), []byte("alpha-secret")) {
				t.Fatal("case=retained-enable-prepare-unmasked")
			}
			preparedRestores(t, prep, "alpha-secret")
		})

		t.Run("a failed verify publishes nothing", func(t *testing.T) {
			repo := openRetainedKeyRecovery(t)
			manager := &fakeModelManager{identity: testModelArtifact(), verifyErr: os.ErrNotExist}
			svc, err := NewService(context.Background(), repo, ServiceDeps{Guard: manager, MemoryLimits: testMemoryLimits(nil)})
			if err != nil {
				t.Fatalf("case=retained-enable-construction-failed code=%s", privacyErrorCode(t, err))
			}
			doc := svc.Inspect()
			settings := doc.Settings
			settings.Personal = true
			settings.ModelEnabled = true
			got, err := svc.Update(context.Background(), UpdateRequest{
				BaseRevision: doc.Revision,
				Settings:     settings,
			})
			if err == nil || StatusCode(err) != 503 {
				t.Fatalf("case=retained-enable-verify-failure-code code=%s", codeOf(err))
			}
			if _, verify, _, _, _, _, _ := manager.snapshotCalls(); verify != 1 {
				t.Fatalf("case=retained-enable-failed-verify-count count=%d", verify)
			}
			if got.Available || got.Revision != doc.Revision || got.Settings.ModelEnabled {
				t.Fatal("case=retained-enable-verify-failure-published")
			}
			if svc.storePointer() != nil || svc.admission() {
				t.Fatal("case=retained-enable-verify-failure-opened-admission")
			}
			if p := svc.Freeze(); p.data != nil {
				t.Fatal("case=retained-enable-verify-failure-froze-policy")
			}
			// The durable state never enabled the model either: a reopen still
			// needs the same recovery.
			if reopened := mustOpenPrivacy(t, repo.stateDir); reopened.Inspect().Settings.ModelEnabled {
				t.Fatal("case=retained-enable-verify-failure-durable-enable")
			}
		})

		t.Run("a nil manager cannot publish an enabled policy", func(t *testing.T) {
			repo := openRetainedKeyRecovery(t)
			svc, err := NewService(context.Background(), repo, ServiceDeps{MemoryLimits: testMemoryLimits(nil)})
			if err != nil {
				t.Fatalf("case=retained-enable-construction-failed code=%s", privacyErrorCode(t, err))
			}
			doc := svc.Inspect()
			settings := doc.Settings
			settings.Personal = true
			settings.ModelEnabled = true
			got, err := svc.Update(context.Background(), UpdateRequest{
				BaseRevision: doc.Revision,
				Settings:     settings,
			})
			if err == nil || StatusCode(err) != 503 {
				t.Fatalf("case=retained-enable-nil-manager-code code=%s", codeOf(err))
			}
			if got.Available || got.Settings.ModelEnabled || svc.storePointer() != nil {
				t.Fatal("case=retained-enable-nil-manager-published")
			}
		})

		t.Run("a settings-only recovery that stays disabled needs no verify", func(t *testing.T) {
			repo := openRetainedKeyRecovery(t)
			manager := &fakeModelManager{identity: testModelArtifact()}
			svc, err := NewService(context.Background(), repo, ServiceDeps{Guard: manager, MemoryLimits: testMemoryLimits(nil)})
			if err != nil {
				t.Fatalf("case=retained-enable-construction-failed code=%s", privacyErrorCode(t, err))
			}
			doc := svc.Inspect()
			settings := doc.Settings
			settings.Enabled = true
			settings.Words = []string{"alpha-secret"}
			got, err := svc.Update(context.Background(), UpdateRequest{
				BaseRevision: doc.Revision,
				Settings:     settings,
			})
			if err != nil {
				t.Fatalf("case=retained-disabled-recovery-failed code=%s", privacyErrorCode(t, err))
			}
			if !got.Available || got.Settings.ModelEnabled {
				t.Fatal("case=retained-disabled-recovery-not-published")
			}
			if _, verify, _, _, _, _, _ := manager.snapshotCalls(); verify != 0 {
				t.Fatalf("case=retained-disabled-recovery-verified count=%d", verify)
			}
		})
	})

	t.Run("a pre-C cancel after preparation aborts without publishing", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "state")
		repo := mustOpenPrivacy(t, dir)
		keyBefore, err := repo.DeriveKey("tokens")
		if err != nil {
			t.Fatalf("case=derive-before-failed code=%s", privacyErrorCode(t, err))
		}
		if err := os.Remove(filepath.Join(dir, privateSettingsName)); err != nil {
			t.Fatalf("case=settings-fixture-remove-failed")
		}
		repo = mustOpenPrivacy(t, dir)
		manager := &fakeModelManager{identity: testModelArtifact()}
		svc, err := NewService(context.Background(), repo, ServiceDeps{Guard: manager, MemoryLimits: testMemoryLimits(nil)})
		if err != nil {
			t.Fatalf("case=construction-failed code=%s", privacyErrorCode(t, err))
		}
		before := svc.Inspect()
		ctx, cancel := context.WithCancel(context.Background())
		defaultFS := defaultRepositoryFS()
		// Cancel after the visible rename but before the final pre-C checkpoint,
		// so preparation has already produced a candidate TokenStore.
		repo.fs.rename = func(root *os.Root, oldName, newName string) error {
			err := defaultFS.rename(root, oldName, newName)
			if err == nil && newName == privateSettingsName {
				cancel()
			}
			return err
		}
		settings := before.Settings
		settings.Enabled = true
		settings.Words = []string{"alpha-secret"}
		got, err := svc.Update(ctx, UpdateRequest{BaseRevision: before.Revision, Settings: settings})
		if err == nil || codeOf(err) != CodeCanceled {
			t.Fatalf("case=post-prepare-cancel-code code=%s", codeOf(err))
		}
		if got.Revision != before.Revision || got.Available {
			t.Fatalf("case=post-prepare-cancel-published revision_changed=%t available=%t",
				got.Revision != before.Revision, got.Available)
		}
		if svc.storePointer() != nil || svc.admission() {
			t.Fatal("case=post-prepare-cancel-published-candidate")
		}
		if p := svc.Freeze(); p.data != nil {
			t.Fatal("case=post-prepare-cancel-froze-policy")
		}
		// The repository kept the retained key, so an explicit settings recovery
		// still binds and works.
		repo.fs = defaultRepositoryFS()
		recovered, err := svc.Update(context.Background(), UpdateRequest{
			BaseRevision: svc.Inspect().Revision,
			Settings:     settings,
		})
		if err != nil {
			t.Fatalf("case=post-prepare-cancel-recovery-failed code=%s", privacyErrorCode(t, err))
		}
		if !recovered.Available || svc.storePointer() == nil || !svc.admission() {
			t.Fatal("case=post-prepare-cancel-recovery-not-open")
		}
		keyAfter, err := repo.DeriveKey("tokens")
		if err != nil || !bytes.Equal(keyAfter, keyBefore) {
			t.Fatal("case=post-prepare-cancel-rotated-key")
		}
		prep, prepErr := svc.Prepare(context.Background(), svc.Freeze(), RequestMeta{SessionHMAC: "synthetic-cancel-recover"},
			mustPrivacyBody(t, "value alpha-secret"))
		if prepErr != nil {
			t.Fatalf("case=cancel-recovery-prepare-failed code=%s", privacyErrorCode(t, prepErr))
		}
		if bytes.Contains(prep.Body(), []byte("alpha-secret")) {
			t.Fatal("case=cancel-recovery-prepare-unmasked")
		}
		preparedRestores(t, prep, "alpha-secret")
	})

	t.Run("publish is single and abort discards only the candidate", func(t *testing.T) {
		fx := newServiceFixture(t, func(s *Settings) {
			s.Words = []string{"alpha-secret"}
		}, false)
		before := fx.svc.storePointer()
		if before == nil {
			t.Fatal("case=fixture-store-missing")
		}
		key := bytes.Repeat([]byte{0x5a}, 32)
		publish, abort, err := fx.svc.prepareKeyChange(context.Background(), key, true)
		if err != nil || publish == nil || abort == nil {
			t.Fatalf("case=prepare-callbacks-invalid code=%s", codeOf(err))
		}
		if fx.svc.admission() {
			t.Fatal("case=prepare-left-admission-open")
		}
		// While the gate is closed neither Freeze nor Prepare may use the old,
		// now-mismatched state.
		if gated := fx.svc.Freeze(); gated.data != nil {
			t.Fatal("case=gated-freeze-returned-policy")
		}
		if prep, err := fx.svc.Prepare(context.Background(), fx.svc.Freeze(), RequestMeta{SessionHMAC: "synthetic-gated"},
			mustPrivacyBody(t, "value alpha-secret")); err == nil || StatusCode(err) != 503 {
			t.Fatalf("case=gated-prepare-code code=%s", codeOf(err))
		} else if prep == nil || prep.Body() != nil {
			t.Fatal("case=gated-prepare-exposed-body")
		}
		publish()
		published := fx.svc.storePointer()
		if published == nil || published == before || !fx.svc.admission() {
			t.Fatal("case=publish-did-not-swap-store")
		}
		// A second publish and a late abort must both be no-ops.
		publish()
		abort()
		if fx.svc.storePointer() != published || !fx.svc.admission() {
			t.Fatal("case=second-publish-or-late-abort-changed-state")
		}
		// The published store really masks.
		body := mustPrivacyBody(t, "value alpha-secret")
		prep, prepErr := fx.svc.Prepare(context.Background(), fx.svc.Freeze(), RequestMeta{SessionHMAC: "synthetic-published"}, body)
		if prepErr != nil {
			t.Fatalf("case=published-store-prepare-failed code=%s", privacyErrorCode(t, prepErr))
		}
		preparedRestores(t, prep, "alpha-secret")

		var aborted *TokenStore
		fx.svc.newStore = func(key []byte, limits MemoryLimits) (*TokenStore, error) {
			store, err := NewTokenStore(key, limits)
			aborted = store
			return store, err
		}
		defer func() { fx.svc.newStore = nil }()
		publish2, abort2, err := fx.svc.prepareKeyChange(context.Background(), key, true)
		if err != nil || publish2 == nil || abort2 == nil {
			t.Fatalf("case=second-prepare-invalid code=%s", codeOf(err))
		}
		candidateOpen := fx.svc.admission()
		abort2()
		if candidateOpen || fx.svc.admission() {
			t.Fatal("case=abort-reopened-admission")
		}
		if fx.svc.storePointer() != published {
			t.Fatal("case=abort-destroyed-published-store")
		}
		// The aborted candidate is discarded: a later publish after it is a
		// no-op, so no stale candidate can be installed late.
		publish2()
		if fx.svc.storePointer() != published || fx.svc.admission() {
			t.Fatal("case=aborted-candidate-published-late")
		}
		if aborted == nil {
			t.Fatal("case=candidate-seam-missing")
		}
		aborted.mu.Lock()
		abortedKeyLen := len(aborted.key)
		abortedDestroyed := aborted.destroyed
		aborted.mu.Unlock()
		if abortedKeyLen != 0 || !abortedDestroyed {
			t.Fatalf("case=aborted-candidate-not-destroyed key_len=%d destroyed=%t", abortedKeyLen, abortedDestroyed)
		}
	})

	t.Run("destroying a candidate zeroes its key and drops its state", func(t *testing.T) {
		key := bytes.Repeat([]byte{0x33}, 32)
		store := mustTokenStore(t, key, testMemoryLimits(nil))
		p := privacyTestPolicy(t, func(s *Settings) {
			s.Words = []string{"alpha-secret"}
		})
		lease := mustBegin(t, store, Scope{SessionHMAC: "synthetic-destroy"}, p)
		mustReplace(t, lease, "TERM", "alpha-secret")
		store.destroy()
		store.mu.Lock()
		keyLen := len(store.key)
		keyZero := true
		for _, b := range store.key {
			if b != 0 {
				keyZero = false
			}
		}
		tokensDropped := store.tokens == nil && store.partitions == nil
		store.mu.Unlock()
		if keyLen != 0 || !keyZero || !tokensDropped {
			t.Fatalf("case=candidate-not-destroyed key_len=%d zero=%t dropped=%t", keyLen, keyZero, tokensDropped)
		}
		if _, err := lease.Replace("TERM", "beta-secret"); err == nil {
			t.Fatal("case=destroyed-store-still-replaces")
		}
		if _, err := store.Begin(Scope{SessionHMAC: "after-destroy"}, p); err == nil {
			t.Fatal("case=destroyed-store-still-begins")
		}
		// Idempotent.
		store.destroy()
	})

	t.Run("prepare callbacks never deadlock repository readers", func(t *testing.T) {
		fx := newServiceFixture(t, nil, false)
		done := make(chan struct{})
		fx.manager.resetHook = func(ctx context.Context) {
			go func() {
				defer close(done)
				fx.repo.Inspect()
				if _, err := fx.repo.DeriveKey("tokens"); err != nil {
					t.Errorf("case=derived-key-unavailable")
				}
				fx.svc.Freeze()
				fx.svc.Inspect()
			}()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Error("case=callback-reader-deadlock")
			}
		}
		key := bytes.Repeat([]byte{0x6b}, 32)
		publish, abort, err := fx.svc.prepareKeyChange(context.Background(), key, true)
		if err != nil || publish == nil || abort == nil {
			t.Fatalf("case=gated-prepare-invalid code=%s", codeOf(err))
		}
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("case=callback-reader-deadlock")
		}
		publish()
	})

	t.Run("a pre-C cancellation destroys the candidate", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "state")
		repo := mustOpenPrivacy(t, dir)
		if err := os.Remove(filepath.Join(dir, privateKeyName)); err != nil {
			t.Fatalf("case=key-fixture-remove-failed")
		}
		repo = mustOpenPrivacy(t, dir)
		manager := &fakeModelManager{identity: testModelArtifact()}
		svc, err := NewService(context.Background(), repo, ServiceDeps{Guard: manager, MemoryLimits: testMemoryLimits(nil)})
		if err != nil {
			t.Fatalf("case=construction-failed code=%s", privacyErrorCode(t, err))
		}
		ctx, cancel := context.WithCancel(context.Background())
		manager.resetHook = func(context.Context) { cancel() }
		settings := svc.Inspect().Settings
		got, err := svc.Update(ctx, UpdateRequest{
			BaseRevision: svc.Inspect().Revision,
			Settings:     settings,
			RepairKey:    true,
		})
		if err == nil || codeOf(err) != CodeCanceled {
			t.Fatalf("case=pre-c-cancel-code code=%s", codeOf(err))
		}
		if got.Available || svc.storePointer() != nil || svc.admission() {
			t.Fatal("case=pre-c-cancel-published-or-opened")
		}
	})

	t.Run("remove reports the delete error after the committed warning", func(t *testing.T) {
		fx := newServiceFixture(t, func(s *Settings) {
			s.ModelEnabled = true
			s.Personal = true
		}, true)
		defaultFS := defaultRepositoryFS()
		fx.repo.fs.remove = func(root *os.Root, name string) error {
			if name == privateRepairName {
				return os.ErrPermission
			}
			return defaultFS.remove(root, name)
		}
		fx.manager.removeErr = os.ErrPermission
		before := fx.svc.Inspect()
		_, err := fx.svc.RemoveModel(context.Background(), ModelCommand{ModelID: ModelAstrLinkGuard})
		if err == nil {
			t.Fatal("case=remove-delete-failure-not-reported")
		}
		if StatusCode(err) != 503 {
			t.Fatalf("case=remove-delete-failure-status code_len=%d", len(codeOf(err)))
		}
		after := fx.svc.Inspect()
		if after.Revision == before.Revision || !after.Available || after.Settings.ModelEnabled ||
			after.WarningCode != WarningCleanupPending {
			t.Fatalf("case=remove-rollback revision_changed=%t available=%t enabled=%t warning_len=%d",
				after.Revision != before.Revision, after.Available, after.Settings.ModelEnabled, len(after.WarningCode))
		}
		if !after.Model.Installed {
			t.Fatal("case=remove-claimed-artifacts-gone")
		}

		// With the delete succeeding, the committed cleanup warning still does
		// not cancel removal or clear the warning.
		fx.manager.mu.Lock()
		fx.manager.removeErr = nil
		fx.manager.mu.Unlock()
		if _, err := fx.svc.RemoveModel(context.Background(), ModelCommand{ModelID: ModelAstrLinkGuard}); err != nil {
			t.Fatalf("case=remove-after-warning-failed code=%s", privacyErrorCode(t, err))
		}
		final := fx.svc.Inspect()
		if final.Settings.ModelEnabled || final.WarningCode != WarningCleanupPending || !final.Available {
			t.Fatalf("case=remove-after-warning-changed enabled=%t warning_len=%d available=%t",
				final.Settings.ModelEnabled, len(final.WarningCode), final.Available)
		}
		if _, _, _, removeCalls, _, _, _ := fx.manager.snapshotCalls(); removeCalls != 2 {
			t.Fatalf("case=remove-after-warning-call-count count=%d", removeCalls)
		}
	})

	t.Run("prepare carries a bounded phase, measured stats and request priority", func(t *testing.T) {
		fx := newServiceFixture(t, func(s *Settings) {
			s.Personal = true
			s.ModelEnabled = true
		}, true)
		var (
			mu       sync.Mutex
			deadline time.Time
			had      bool
		)
		fx.manager.findEnter = func(ctx context.Context) {
			d, ok := ctx.Deadline()
			mu.Lock()
			deadline, had = d, ok
			mu.Unlock()
		}
		fx.manager.wait = 3 * time.Millisecond
		fx.manager.sleep = 5 * time.Millisecond
		start := time.Now()
		prep, err := fx.svc.Prepare(context.Background(), fx.svc.Freeze(), RequestMeta{SessionHMAC: "synthetic-stats"},
			mustPrivacyBody(t, "Alice Example"))
		if err != nil {
			t.Fatalf("case=stats-prepare-failed code=%s", privacyErrorCode(t, err))
		}
		defer prep.Close()
		mu.Lock()
		gotDeadline, gotHad := deadline, had
		mu.Unlock()
		if !gotHad {
			t.Fatal("case=prepare-phase-has-no-deadline")
		}
		remaining := gotDeadline.Sub(start)
		if remaining > maxPrepareDuration+time.Second || remaining <= 0 {
			t.Fatalf("case=prepare-phase-deadline-unexpected ms=%d", remaining.Milliseconds())
		}
		stats := prep.Stats()
		if stats.ModelArtifact != fx.manager.ArtifactIdentity() {
			t.Fatal("case=prepare-stats-identity-missing")
		}
		if stats.ModelWait != 3*time.Millisecond {
			t.Fatalf("case=prepare-stats-wait-ns=%d", stats.ModelWait.Nanoseconds())
		}
		if stats.Masking < fx.manager.sleep || stats.Masking < stats.ModelWait {
			t.Fatalf("case=prepare-stats-masking-ns=%d wait_ns=%d sleep_ns=%d",
				stats.Masking.Nanoseconds(), stats.ModelWait.Nanoseconds(), fx.manager.sleep.Nanoseconds())
		}
		if priorities := fx.manager.lastPriorities(); len(priorities) != 1 || priorities[0] != RequestPriority {
			t.Fatalf("case=prepare-priority-unexpected count=%d", len(priorities))
		}
	})

	t.Run("a model failure returns a non-dispatchable prepared value", func(t *testing.T) {
		fx := newServiceFixture(t, func(s *Settings) {
			s.Personal = true
			s.ModelEnabled = true
		}, true)
		fx.manager.findErr = context.DeadlineExceeded
		prep, err := fx.svc.Prepare(context.Background(), fx.svc.Freeze(), RequestMeta{SessionHMAC: "synthetic-model-fail"},
			mustPrivacyBody(t, "Alice Example"))
		if err == nil || StatusCode(err) != 504 {
			t.Fatalf("case=model-failure-status code=%s", codeOf(err))
		}
		if prep == nil || prep.Body() != nil || prep.Restorer() != nil {
			t.Fatal("case=model-failure-exposed-a-dispatchable-value")
		}
		if prep.Stats().ModelArtifact != fx.manager.ArtifactIdentity() {
			t.Fatal("case=model-failure-lost-frozen-identity")
		}
		prep.Close()
	})

	t.Run("enabling the model verifies outside the mutation lock", func(t *testing.T) {
		fx := newServiceFixture(t, nil, false)
		type locks struct{ op, service bool }
		locked := make(chan locks, 1)
		fx.manager.verifyHook = func(ctx context.Context) {
			held := locks{op: true, service: true}
			if fx.svc.opMu.TryLock() {
				held.op = false
				fx.svc.opMu.Unlock()
			}
			if fx.svc.mu.TryLock() {
				held.service = false
				fx.svc.mu.Unlock()
			}
			locked <- held
		}
		doc := fx.svc.Inspect()
		settings := doc.Settings
		settings.Enabled = true
		settings.Personal = true
		settings.ModelEnabled = true
		got, err := fx.svc.Update(context.Background(), UpdateRequest{BaseRevision: doc.Revision, Settings: settings})
		if err != nil {
			t.Fatalf("case=verified-enable-failed code=%s", privacyErrorCode(t, err))
		}
		if held := <-locked; held.op || held.service {
			t.Fatalf("case=verify-ran-under-a-service-lock op=%t service=%t", held.op, held.service)
		}
		if !got.Settings.ModelEnabled || !got.Available {
			t.Fatal("case=verified-enable-not-published")
		}
		if _, verify, _, _, _, _, _ := fx.manager.snapshotCalls(); verify != 1 {
			t.Fatalf("case=verify-call-count count=%d", verify)
		}
		// Disabling the model needs no verification.
		got, err = fx.svc.Update(context.Background(), UpdateRequest{BaseRevision: got.Revision, Settings: settings})
		if err != nil {
			t.Fatalf("case=noop-update-failed code=%s", privacyErrorCode(t, err))
		}
		disabled := got.Settings
		disabled.ModelEnabled = false
		if _, err := fx.svc.Update(context.Background(), UpdateRequest{BaseRevision: got.Revision, Settings: disabled}); err != nil {
			t.Fatalf("case=disable-failed code=%s", privacyErrorCode(t, err))
		}
		if _, verify, _, _, _, _, _ := fx.manager.snapshotCalls(); verify != 1 {
			t.Fatalf("case=disable-verified count=%d", verify)
		}
	})

	t.Run("an enable from unavailable state verifies first", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "state")
		repo := mustOpenPrivacy(t, dir)
		if err := os.Remove(filepath.Join(dir, privateKeyName)); err != nil {
			t.Fatalf("case=key-fixture-remove-failed")
		}
		repo = mustOpenPrivacy(t, dir)
		manager := &fakeModelManager{identity: testModelArtifact()}
		svc, err := NewService(context.Background(), repo, ServiceDeps{Guard: manager, MemoryLimits: testMemoryLimits(nil)})
		if err != nil {
			t.Fatalf("case=unavailable-construction-failed code=%s", privacyErrorCode(t, err))
		}
		doc := svc.Inspect()
		if doc.Available {
			t.Fatal("case=key-repair-fixture-available")
		}
		settings := doc.Settings
		settings.Personal = true
		settings.ModelEnabled = true
		// Without the explicit repair flag the repository refuses for the key,
		// before any artifact verification is attempted.
		if _, err := svc.Update(context.Background(), UpdateRequest{
			BaseRevision: doc.Revision,
			Settings:     settings,
		}); err == nil || codeOf(err) != CodeRepairKeyRequired {
			t.Fatalf("case=unavailable-enable-without-repair code=%s", codeOf(err))
		}
		if _, verify, _, _, _, _, _ := manager.snapshotCalls(); verify != 0 {
			t.Fatalf("case=refused-repair-verified count=%d", verify)
		}
		got, err := svc.Update(context.Background(), UpdateRequest{
			BaseRevision: doc.Revision,
			Settings:     settings,
			RepairKey:    true,
		})
		if err != nil {
			t.Fatalf("case=unavailable-enable-failed code=%s", privacyErrorCode(t, err))
		}
		if _, verify, _, _, _, _, _ := manager.snapshotCalls(); verify != 1 {
			t.Fatalf("case=unavailable-enable-verify-count count=%d", verify)
		}
		if !got.Available || !got.Settings.ModelEnabled || svc.Freeze().ModelArtifact() != manager.ArtifactIdentity() {
			t.Fatal("case=unavailable-enable-not-published")
		}
	})

	t.Run("a failed verify from unavailable state publishes nothing", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "state")
		repo := mustOpenPrivacy(t, dir)
		if err := os.Remove(filepath.Join(dir, privateKeyName)); err != nil {
			t.Fatalf("case=key-fixture-remove-failed")
		}
		repo = mustOpenPrivacy(t, dir)
		manager := &fakeModelManager{identity: testModelArtifact(), verifyErr: os.ErrNotExist}
		svc, err := NewService(context.Background(), repo, ServiceDeps{Guard: manager, MemoryLimits: testMemoryLimits(nil)})
		if err != nil {
			t.Fatalf("case=unavailable-construction-failed code=%s", privacyErrorCode(t, err))
		}
		doc := svc.Inspect()
		settings := doc.Settings
		settings.Personal = true
		settings.ModelEnabled = true
		got, err := svc.Update(context.Background(), UpdateRequest{
			BaseRevision: doc.Revision,
			Settings:     settings,
			RepairKey:    true,
		})
		if err == nil || StatusCode(err) != 503 {
			t.Fatalf("case=unavailable-verify-failure-code code=%s", codeOf(err))
		}
		if got.Available || got.Revision != doc.Revision {
			t.Fatal("case=unavailable-verify-failure-published")
		}
	})

	t.Run("a stale enable verification is refused", func(t *testing.T) {
		fx := newServiceFixture(t, nil, false)
		fx.manager.verifyHook = func(ctx context.Context) {
			// Another writer commits while verification runs. Its revision is
			// what the caller's base no longer matches.
			concurrent := fx.repo.Inspect()
			settings := concurrent.Settings
			settings.Words = []string{"concurrent-word"}
			if _, err := fx.repo.Update(context.Background(), UpdateRequest{
				BaseRevision: concurrent.Revision,
				Settings:     settings,
			}); err != nil {
				t.Errorf("case=concurrent-writer-failed")
			}
		}
		doc := fx.svc.Inspect()
		settings := doc.Settings
		settings.Personal = true
		settings.ModelEnabled = true
		if _, err := fx.svc.Update(context.Background(), UpdateRequest{
			BaseRevision: doc.Revision,
			Settings:     settings,
		}); err == nil || StatusCode(err) != 409 {
			t.Fatalf("case=stale-enable-code code=%s", codeOf(err))
		}
		if fx.svc.Inspect().Settings.ModelEnabled {
			t.Fatal("case=stale-enable-published")
		}
	})

	t.Run("a stale base enable is refused without artifact work", func(t *testing.T) {
		fx := newServiceFixture(t, nil, false)
		doc := fx.svc.Inspect()
		settings := doc.Settings
		settings.Personal = true
		settings.ModelEnabled = true
		// Another writer commits first, so this base revision can never commit.
		fx.update(t, func(s *Settings) {
			s.Words = []string{"concurrent-word"}
		})
		if _, err := fx.svc.Update(context.Background(), UpdateRequest{
			BaseRevision: doc.Revision,
			Settings:     settings,
		}); err == nil || StatusCode(err) != 409 {
			t.Fatalf("case=stale-base-enable-code code=%s", codeOf(err))
		}
		if _, verify, _, _, _, _, _ := fx.manager.snapshotCalls(); verify != 0 {
			t.Fatalf("case=stale-base-enable-verified count=%d", verify)
		}
		if fx.svc.Inspect().Settings.ModelEnabled {
			t.Fatal("case=stale-base-enable-published")
		}
	})

	t.Run("an invalid enable is refused without artifact work", func(t *testing.T) {
		fx := newServiceFixture(t, nil, false)
		doc := fx.svc.Inspect()
		settings := doc.Settings
		settings.ModelEnabled = true
		// A rule with both prefix and regex set is rejected before any artifact
		// work, so a verification attempt would only be wasted.
		settings.Rules = []Rule{{Kind: "TERM", Prefix: "alpha", Regex: "beta"}}
		if _, err := fx.svc.Update(context.Background(), UpdateRequest{
			BaseRevision: doc.Revision,
			Settings:     settings,
		}); err == nil || StatusCode(err) != 400 {
			t.Fatalf("case=invalid-enable-code code=%s", codeOf(err))
		}
		if _, verify, _, _, _, _, _ := fx.manager.snapshotCalls(); verify != 0 {
			t.Fatalf("case=invalid-enable-verified count=%d", verify)
		}
		if fx.svc.Inspect().Settings.ModelEnabled {
			t.Fatal("case=invalid-enable-published")
		}
	})

	t.Run("a healthy repair candidate is refused before artifact work", func(t *testing.T) {
		fx := newServiceFixture(t, nil, false)
		doc := fx.svc.Inspect()
		settings := doc.Settings
		settings.Personal = true
		settings.ModelEnabled = true
		if _, err := fx.svc.Update(context.Background(), UpdateRequest{
			BaseRevision: doc.Revision,
			Settings:     settings,
			RepairKey:    true,
		}); err == nil || codeOf(err) != CodeRepairKeyNotAllowed {
			t.Fatalf("case=healthy-repair-enable-code code=%s", codeOf(err))
		}
		if _, verify, _, _, _, _, _ := fx.manager.snapshotCalls(); verify != 0 {
			t.Fatalf("case=healthy-repair-enable-verified count=%d", verify)
		}
	})

	t.Run("a canceled enable is refused without artifact work", func(t *testing.T) {
		fx := newServiceFixture(t, nil, false)
		doc := fx.svc.Inspect()
		settings := doc.Settings
		settings.Personal = true
		settings.ModelEnabled = true
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err := fx.svc.Update(ctx, UpdateRequest{
			BaseRevision: doc.Revision,
			Settings:     settings,
		}); err == nil || codeOf(err) != CodeCanceled {
			t.Fatalf("case=canceled-enable-code code=%s", codeOf(err))
		}
		if _, verify, _, _, _, _, _ := fx.manager.snapshotCalls(); verify != 0 {
			t.Fatalf("case=canceled-enable-verified count=%d", verify)
		}
	})

	t.Run("a failed verify publishes nothing", func(t *testing.T) {
		fx := newServiceFixture(t, nil, false)
		fx.manager.verifyErr = os.ErrNotExist
		doc := fx.svc.Inspect()
		settings := doc.Settings
		settings.Personal = true
		settings.ModelEnabled = true
		got, err := fx.svc.Update(context.Background(), UpdateRequest{
			BaseRevision: doc.Revision,
			Settings:     settings,
		})
		if err == nil || StatusCode(err) != 503 {
			t.Fatalf("case=failed-verify-code code=%s", codeOf(err))
		}
		if got.Revision != doc.Revision || got.Settings.ModelEnabled {
			t.Fatal("case=failed-verify-published")
		}
		if fx.svc.Inspect().Revision != doc.Revision {
			t.Fatal("case=failed-verify-advanced-revision")
		}
	})

	t.Run("close refuses new work and stops the detector once", func(t *testing.T) {
		fx := newServiceFixture(t, func(s *Settings) {
			s.Words = []string{"alpha-secret"}
		}, false)
		frozen := fx.svc.Freeze()
		body := mustPrivacyBody(t, "value alpha-secret")
		// One request is admitted before Close; it keeps its own store and lease.
		inflight, err := fx.svc.Prepare(context.Background(), frozen, RequestMeta{SessionHMAC: "synthetic-before-close"}, body)
		if err != nil {
			t.Fatalf("case=prepare-before-close-failed code=%s", privacyErrorCode(t, err))
		}
		if bytes.Contains(inflight.Body(), []byte("alpha-secret")) {
			t.Fatal("case=prepare-before-close-unmasked")
		}
		if err := fx.svc.Close(context.Background()); err != nil {
			t.Fatalf("case=close-failed code=%s", privacyErrorCode(t, err))
		}
		if err := fx.svc.Close(context.Background()); err != nil {
			t.Fatalf("case=second-close-failed code=%s", privacyErrorCode(t, err))
		}
		if _, _, _, _, closeCalls, _, _ := fx.manager.snapshotCalls(); closeCalls != 1 {
			t.Fatalf("case=close-call-count count=%d", closeCalls)
		}
		// The already-admitted request still restores through its own lease.
		if restored := preparedRestores(t, inflight, "value alpha-secret"); restored != "value alpha-secret" {
			t.Fatalf("case=inflight-after-close-restore-wrong length=%d", len(restored))
		}
		// A closed service refuses new mutations and preparations.
		prep, err := fx.svc.Prepare(context.Background(), frozen, RequestMeta{SessionHMAC: "synthetic-closed"}, body)
		if err == nil || StatusCode(err) != 503 {
			t.Fatalf("case=closed-prepare-code code=%s", codeOf(err))
		}
		if prep == nil || prep.Body() != nil {
			t.Fatal("case=closed-prepare-exposed-body")
		}
		prep.Close()
		doc := fx.svc.Inspect()
		if _, err := fx.svc.Update(context.Background(), UpdateRequest{BaseRevision: doc.Revision, Settings: doc.Settings}); err == nil {
			t.Fatal("case=closed-update-accepted")
		}
		if p := fx.svc.Freeze(); p.data != nil {
			t.Fatal("case=closed-service-froze-policy")
		}
	})

	t.Run("a concurrent enable and repeat removal are refused during removal", func(t *testing.T) {
		fx := newServiceFixture(t, func(s *Settings) {
			s.ModelEnabled = true
		}, true)
		entered := make(chan struct{})
		release := make(chan struct{})
		fx.manager.removeHook = func(ctx context.Context) {
			close(entered)
			<-release
		}
		callerCtx, cancel := context.WithCancel(context.Background())
		defer cancel()
		removed := make(chan error, 1)
		cmd := ModelCommand{ModelID: ModelAstrLinkGuard}
		go func() {
			_, err := fx.svc.RemoveModel(callerCtx, cmd)
			removed <- err
		}()
		<-entered

		// Enabling the model is refused instead of blocking behind the delete.
		doc := fx.svc.Inspect()
		settings := doc.Settings
		settings.ModelEnabled = true
		enableDone := make(chan error, 1)
		go func() {
			_, err := fx.svc.Update(context.Background(), UpdateRequest{BaseRevision: doc.Revision, Settings: settings})
			enableDone <- err
		}()
		select {
		case err := <-enableDone:
			if err == nil || StatusCode(err) != 503 {
				t.Errorf("case=during-remove-enable-code code=%s", codeOf(err))
			}
		case <-time.After(5 * time.Second):
			t.Error("case=during-remove-enable-blocked")
		}
		// A second removal is also refused promptly rather than joining the same
		// delete behind its lock.
		doubleDone := make(chan error, 1)
		go func() {
			_, err := fx.svc.RemoveModel(context.Background(), cmd)
			doubleDone <- err
		}()
		select {
		case err := <-doubleDone:
			if err == nil {
				t.Error("case=double-remove-accepted")
			}
		case <-time.After(5 * time.Second):
			t.Error("case=during-remove-double-remove-blocked")
		}
		// Freeze and Inspect never wait for the mutation lock or model work.
		frozenDone := make(chan Policy, 1)
		go func() { frozenDone <- fx.svc.Freeze() }()
		select {
		case <-frozenDone:
		case <-time.After(5 * time.Second):
			t.Fatal("case=during-remove-freeze-blocked")
		}
		// A preview still runs: it only needs the published policy and has no
		// side effect on the deleting artifacts.
		previewDone := make(chan error, 1)
		go func() {
			_, err := fx.svc.Preview(context.Background(), PreviewRequest{
				BaseRevision: fx.svc.Inspect().Revision,
				Text:         "synthetic preview text",
			})
			previewDone <- err
		}()
		select {
		case err := <-previewDone:
			if err != nil {
				t.Errorf("case=during-remove-preview-code code=%s", codeOf(err))
			}
		case <-time.After(5 * time.Second):
			t.Error("case=during-remove-preview-blocked")
		}
		close(release)
		if err := <-removed; err != nil {
			t.Fatalf("case=remove-failed code=%s", privacyErrorCode(t, err))
		}
		// After removal a new enable is allowed to verify again.
		fx.manager.mu.Lock()
		fx.manager.removeHook = nil
		fx.manager.mu.Unlock()
		doc = fx.svc.Inspect()
		settings = doc.Settings
		settings.ModelEnabled = true
		if _, err := fx.svc.Update(context.Background(), UpdateRequest{BaseRevision: doc.Revision, Settings: settings}); err != nil {
			t.Fatalf("case=post-remove-enable-failed code=%s", privacyErrorCode(t, err))
		}
	})

	t.Run("a service without a detector states the capability explicitly", func(t *testing.T) {
		repo := mustOpenPrivacy(t, filepath.Join(t.TempDir(), "state"))
		svc, err := NewService(context.Background(), repo, ServiceDeps{MemoryLimits: testMemoryLimits(nil)})
		if err != nil {
			t.Fatalf("case=no-detector-construction-failed code=%s", privacyErrorCode(t, err))
		}
		doc := svc.Inspect()
		if doc.PrivacyVersion != PrivacyVersion || len(doc.Categories) != len(Categories()) {
			t.Fatal("case=no-detector-document-incomplete")
		}
		if doc.Model.Supported || doc.Model.Installed || doc.Model.Device != ModelDeviceUnknown {
			t.Fatal("case=no-detector-claimed-a-model")
		}
		// The nil detector projects as unavailable rather than an assembly
		// failure: the instance itself is valid, it simply has no model device.
		if _, err := svc.StartDownload(ModelCommand{}); err == nil || StatusCode(err) != 503 {
			t.Fatalf("case=no-detector-download-code code=%s", codeOf(err))
		}
		_, _ = svc.CancelDownload(ModelCommand{})
		if err := svc.Close(context.Background()); err != nil {
			t.Fatalf("case=no-detector-close-failed code=%s", privacyErrorCode(t, err))
		}
		// A nil ModelManager cannot enable model detection.
		settings := doc.Settings
		settings.Personal = true
		settings.ModelEnabled = true
		if _, err := svc.Update(context.Background(), UpdateRequest{BaseRevision: doc.Revision, Settings: settings}); err == nil {
			t.Fatal("case=no-detector-enable-accepted")
		}
	})

	t.Run("the document is a flat, complete copy without shared state", func(t *testing.T) {
		fx := newServiceFixture(t, func(s *Settings) {
			s.Words = []string{"alpha-secret"}
			s.Categories = map[string]bool{"ip": true}
		}, false)
		doc := fx.svc.Inspect()
		if doc.PrivacyVersion != PrivacyVersion {
			t.Fatalf("case=document-version value=%d", doc.PrivacyVersion)
		}
		raw, err := json.Marshal(doc)
		if err != nil {
			t.Fatalf("case=document-marshal-failed")
		}
		var wire map[string]json.RawMessage
		if err := json.Unmarshal(raw, &wire); err != nil {
			t.Fatalf("case=document-wire-decode-failed")
		}
		for _, name := range []string{"privacy_version", "revision", "available", "warning_code",
			"settings", "categories", "model"} {
			if _, ok := wire[name]; !ok {
				t.Fatalf("case=document-wire-field-missing len=%d", len(name))
			}
		}
		if string(wire["warning_code"]) != `""` {
			t.Fatalf("case=warning-not-required-string len=%d", len(wire["warning_code"]))
		}
		if string(wire["privacy_version"]) != "2" {
			t.Fatalf("case=privacy-version-wire len=%d", len(wire["privacy_version"]))
		}
		// Mutating the returned copies cannot reach the published policy or the
		// package category table.
		doc.Settings.Words[0] = "mutated"
		doc.Settings.Categories["ip"] = false
		doc.Categories[0].Kinds[0] = "MUTATED"
		doc.Model.Installed = !doc.Model.Installed
		fresh := fx.svc.Inspect()
		if fresh.Settings.Words[0] != "alpha-secret" || !fresh.Settings.Categories["ip"] {
			t.Fatal("case=document-settings-shared-state")
		}
		if fresh.Categories[0].Kinds[0] == "MUTATED" || Categories()[0].Kinds[0] == "MUTATED" {
			t.Fatal("case=document-categories-shared-state")
		}
		if fresh.Model.Installed != fx.manager.status.Installed {
			t.Fatal("case=document-model-shared-state")
		}
		// A real write of the same observed settings must not be affected by the
		// caller's mutation of the copy.
		next := fresh.Settings
		next.Words = []string{"beta-secret"}
		got, err := fx.svc.Update(context.Background(), UpdateRequest{BaseRevision: fresh.Revision, Settings: next})
		if err != nil {
			t.Fatalf("case=document-copy-update-failed code=%s", privacyErrorCode(t, err))
		}
		if got.Settings.Words[0] != "beta-secret" || !got.Available {
			t.Fatal("case=document-copy-update-not-published")
		}
	})

	t.Run("construction and update reject invalid assembly", func(t *testing.T) {
		if svc, err := NewService(context.Background(), nil, ServiceDeps{}); err == nil || svc != nil {
			t.Fatal("case=nil-repository-accepted")
		}
		canceled, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err := NewService(canceled, &Repository{}, ServiceDeps{}); err == nil {
			t.Fatal("case=canceled-context-accepted")
		}
		fx := newServiceFixture(t, nil, false)
		if _, err := fx.svc.Update(nil, UpdateRequest{}); err == nil {
			t.Fatal("case=nil-update-context-accepted")
		}
		// A healthy configuration edit never accepts repair_key.
		doc := fx.svc.Inspect()
		settings := doc.Settings
		settings.Words = []string{"alpha-secret"}
		if _, err := fx.svc.Update(context.Background(), UpdateRequest{
			BaseRevision: doc.Revision,
			Settings:     settings,
			RepairKey:    true,
		}); err == nil || codeOf(err) != CodeRepairKeyNotAllowed {
			t.Fatalf("case=healthy-repair-key-code code=%s", codeOf(err))
		}
	})

	t.Run("remove fails closed while the policy is unavailable", func(t *testing.T) {
		dir := t.TempDir()
		stateDir := filepath.Join(dir, "state")
		mustOpenPrivacy(t, stateDir)
		if err := corruptSettingsFixture(t, stateDir); err != nil {
			t.Fatalf("case=corrupt-fixture-failed")
		}
		repo := mustOpenPrivacy(t, stateDir)
		manager := &fakeModelManager{identity: testModelArtifact()}
		svc, err := NewService(context.Background(), repo, ServiceDeps{Model: manager, MemoryLimits: testMemoryLimits(nil)})
		if err != nil {
			t.Fatalf("case=unavailable-service-failed code=%s", privacyErrorCode(t, err))
		}
		if _, err := svc.RemoveModel(context.Background(), ModelCommand{}); err == nil || StatusCode(err) != 503 {
			t.Fatalf("case=unavailable-remove-code code=%s", codeOf(err))
		}
		if _, _, _, remove, _, _, _ := manager.snapshotCalls(); remove != 0 {
			t.Fatalf("case=unavailable-remove-deleted count=%d", remove)
		}
	})
}
