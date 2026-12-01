package app

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"sluice/internal/configured"
	"sluice/internal/credentials"
	"sluice/internal/quota"
	"sluice/internal/session"
	"sluice/internal/store"
	"sluice/internal/upstream"
)

type quotaSampleCall struct {
	provider    string
	fingerprint [32]byte
	sequence    int64
	report      quota.Report
}

type fakeQuotaSampleStore struct {
	mu      sync.Mutex
	key     [32]byte
	next    int64
	scopes  map[string][32]byte
	records []quotaSampleCall
	breaks  []string
	fail    bool
}

func (f *fakeQuotaSampleStore) QuotaSamplingKey(context.Context) ([32]byte, error) {
	return f.key, nil
}

func (f *fakeQuotaSampleStore) ObserveQuotaScope(_ context.Context, provider string, fingerprint [32]byte) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail {
		return 0, context.DeadlineExceeded
	}
	if f.scopes == nil {
		f.scopes = map[string][32]byte{}
	}
	if previous, ok := f.scopes[provider]; !ok || previous != fingerprint {
		f.next++
		f.scopes[provider] = fingerprint
	}
	return f.next, nil
}

func (f *fakeQuotaSampleStore) BreakQuotaScopes(_ context.Context, providers ...string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, provider := range providers {
		f.breaks = append(f.breaks, provider)
		delete(f.scopes, provider)
	}
	return nil
}

func (f *fakeQuotaSampleStore) RecordQuotaRead(_ context.Context, sequence int64, report quota.Report) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.records = append(f.records, quotaSampleCall{sequence: sequence, report: report})
	return nil
}

func samplingRuntime(t *testing.T, providers ...configured.ProviderSpec) *session.Runtime {
	t.Helper()
	graph, err := configured.CompileGraph(configured.GraphInput{
		DataAddr: "127.0.0.1:8787", ControlAddr: "127.0.0.1:8788", Schema4: true, Providers: providers,
	})
	if err != nil {
		t.Fatal(err)
	}
	view, err := configured.NewView(graph, nil, strings.Repeat("a", 64))
	if err != nil {
		t.Fatal(err)
	}
	return session.NewRuntime(view)
}

func samplingProvider(t *testing.T, id, base, env string) configured.ProviderSpec {
	t.Helper()
	t.Setenv(env, "synthetic-quota-sampling-key")
	return configured.ProviderSpec{
		ID: id, Name: id, API: "openai-compatible", BaseURL: base,
		Credential: credentials.Ref{Kind: credentials.KindEnv, Env: env},
		Models:     map[string]configured.ModelSpec{"m": {Limit: configured.Limit{Context: 1, Output: 1}}},
	}
}

func samplingCompletion(t *testing.T, provider configured.ProviderSpec) quota.Completion {
	t.Helper()
	key, err := credentials.Resolve(context.Background(), provider.Credential)
	if err != nil {
		t.Fatal(err)
	}
	return quota.Completion{
		Provider: provider.ID, ConfigRevision: strings.Repeat("b", 64), BaseURL: provider.BaseURL,
		Vendor: "commandcode", Credential: provider.Credential,
		ResolvedIdentity: sha256.Sum256([]byte(key)),
		Report:           quota.Report{Provider: provider.ID, Status: "ready", Windows: []quota.Window{{ID: "daily"}}, Balances: []quota.Balance{}},
	}
}

func newTestQuotaSampling(t *testing.T, store quotaSampleStore, runtime *session.Runtime) *quotaSampling {
	t.Helper()
	sampler, err := newQuotaSampling(context.Background(), store, runtime, nil, 10*time.Minute, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	return sampler
}

func attemptScope(s *quotaSampling, provider, base string, ref credentials.Ref, digest [32]byte) int64 {
	return s.SequenceForAttempt(context.Background(), configured.Route{ProviderID: provider, BaseURL: base, Credential: ref}, digest, s.order())
}

func TestQuotaScopeFingerprintCoversOnlyAccountIdentity(t *testing.T) {
	key := [32]byte{1}
	provider := samplingProvider(t, "account", "https://api.commandcode.ai/provider/v1", "FINGERPRINT_KEY")
	completion := samplingCompletion(t, provider)
	base := quotaScopeFingerprint(key, completion)
	changedRevision := completion
	changedRevision.ConfigRevision = strings.Repeat("c", 64)
	if quotaScopeFingerprint(key, changedRevision) != base {
		t.Fatal("config revision changed the persisted account scope")
	}
	for name, mutate := range map[string]func(*quota.Completion){
		"provider":          func(c *quota.Completion) { c.Provider = "other" },
		"vendor":            func(c *quota.Completion) { c.Vendor = "opendesign" },
		"base":              func(c *quota.Completion) { c.BaseURL += "/other" },
		"credential ref":    func(c *quota.Completion) { c.Credential.Env = "OTHER_KEY" },
		"resolved identity": func(c *quota.Completion) { c.ResolvedIdentity = [32]byte{2} },
		"binding":           func(c *quota.Completion) { c.BindingRevision = "binding-2" },
	} {
		t.Run(name, func(t *testing.T) {
			changed := completion
			mutate(&changed)
			if quotaScopeFingerprint(key, changed) == base {
				t.Fatal("identity change did not change the fingerprint")
			}
		})
	}
	if quotaScopeFingerprint([32]byte{2}, completion) == base {
		t.Fatal("a different private HMAC key produced the same fingerprint")
	}
}

func TestQuotaSamplingSeedRestoresSequenceBeforeFirstRead(t *testing.T) {
	provider := samplingProvider(t, "account", "https://api.commandcode.ai/provider/v1", "SEED_KEY")
	runtime := samplingRuntime(t, provider)
	st, err := store.Open(filepath.Join(t.TempDir(), "router.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	first, err := newQuotaSampling(context.Background(), st, runtime, nil, 10*time.Minute, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	completion := samplingCompletion(t, provider)
	completion.Report.CheckedAt = time.Now().UTC()
	first.Observe(completion)
	first.processQueue(context.Background())
	persisted := attemptScope(first, provider.ID, provider.BaseURL, provider.Credential, completion.ResolvedIdentity)
	if persisted == 0 {
		t.Fatal("recorded read did not establish attempt evidence")
	}

	// Restart: the new sampler has no in-memory sequence until it seeds from
	// the published identity, and must recover the same persisted sequence
	// before any new quota read succeeds.
	restarted, err := newQuotaSampling(context.Background(), st, runtime, nil, 10*time.Minute, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	restarted.Seed(context.Background())
	if got := attemptScope(restarted, provider.ID, provider.BaseURL, provider.Credential, completion.ResolvedIdentity); got != persisted {
		t.Fatalf("seeded sequence = %d, persisted = %d", got, persisted)
	}

	// A rotated credential seeds a new incarnation instead of reusing the old
	// one, even before its first sampling read.
	t.Setenv("SEED_KEY", "rotated-seed-key")
	rotatedKey, err := credentials.Resolve(context.Background(), provider.Credential)
	if err != nil {
		t.Fatal(err)
	}
	rotatedDigest := sha256.Sum256([]byte(rotatedKey))
	rotated, err := newQuotaSampling(context.Background(), st, runtime, nil, 10*time.Minute, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	rotated.Seed(context.Background())
	next := attemptScope(rotated, provider.ID, provider.BaseURL, provider.Credential, rotatedDigest)
	if next == 0 || next == persisted {
		t.Fatalf("rotated seeded sequence = %d, old = %d", next, persisted)
	}

	// A delete/re-add of the same key must not resume the retired incarnation.
	t.Setenv("SEED_KEY", "synthetic-quota-sampling-key")
	reused, err := newQuotaSampling(context.Background(), st, runtime, nil, 10*time.Minute, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	reused.breakScopes(provider.ID)
	reused.Seed(context.Background())
	readded := attemptScope(reused, provider.ID, provider.BaseURL, provider.Credential, completion.ResolvedIdentity)
	if readded == 0 || readded == persisted {
		t.Fatalf("re-added same-key sequence = %d, old = %d", readded, persisted)
	}
}

func TestQuotaSamplingLearnsRotatedFileBeforeFirstRead(t *testing.T) {
	ctx := context.Background()
	provider := samplingProvider(t, "account", "https://api.commandcode.ai/provider/v1", "LIVE_ROTATION_KEY")
	path := filepath.Join(t.TempDir(), "key")
	provider.Credential = credentials.Ref{Kind: credentials.KindFile, Path: path}
	write := func(key string) {
		t.Helper()
		if err := os.WriteFile(path+".new", []byte(key), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(path+".new", path); err != nil {
			t.Fatal(err)
		}
	}
	write("old-synthetic")
	sampler := newTestQuotaSampling(t, &fakeQuotaSampleStore{}, samplingRuntime(t, provider))
	sampler.Seed(ctx)
	old := samplingCompletion(t, provider)
	oldSeq := attemptScope(sampler, provider.ID, provider.BaseURL, provider.Credential, old.ResolvedIdentity)
	old.SamplingGeneration = sampler.order()
	write("new-synthetic")
	newKey := samplingCompletion(t, provider)
	newKey.SamplingGeneration = sampler.order() // quota worker admitted before the first dispatch
	newSeq := attemptScope(sampler, provider.ID, provider.BaseURL, provider.Credential, newKey.ResolvedIdentity)
	if oldSeq == 0 || newSeq == 0 || newSeq == oldSeq {
		t.Fatalf("before the first new read: old=%d new=%d", oldSeq, newSeq)
	}
	sampler.record(ctx, newKey)
	if records := sampler.store.(*fakeQuotaSampleStore).records; len(records) != 1 || records[0].sequence != newSeq {
		t.Fatalf("the first new worker did not record in the dispatch sequence: %+v", records)
	}
	if got := attemptScope(sampler, provider.ID, provider.BaseURL, provider.Credential, newKey.ResolvedIdentity); got != newSeq {
		t.Fatalf("first new read changed the attempt sequence: got %d want %d", got, newSeq)
	}
	write("old-synthetic")
	restored := attemptScope(sampler, provider.ID, provider.BaseURL, provider.Credential, old.ResolvedIdentity)
	if restored == 0 || restored == oldSeq || restored == newSeq {
		t.Fatalf("A→B→A revived a retired incarnation: %d, prior %d/%d", restored, oldSeq, newSeq)
	}
	sampler.record(ctx, old)
	if got := sampler.SequenceForAttempt(ctx, configured.Route{ProviderID: provider.ID, BaseURL: provider.BaseURL, Credential: provider.Credential}, old.ResolvedIdentity, old.SamplingGeneration); got != 0 {
		t.Fatalf("previously resolved A was stamped with %d after reactivation", got)
	}
}

func TestQuotaSamplingLiveFileRotationAttributesAttemptAcrossFirstRead(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	started := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	var clock atomic.Int64
	clock.Store(started.UnixMilli())
	now := func() time.Time { return time.UnixMilli(clock.Load()).UTC() }
	entered, release := make(chan string, 1), make(chan struct{})
	defer close(release)
	d, runtime, cfg, path, _ := c2MutationCompositionFull(t, func(h *seams) {
		h.now = now
		h.roundTrip = roundTripFunc(func(req *http.Request) (*http.Response, error) {
			entered <- req.Header.Get("Authorization")
			select {
			case <-release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(hotOK))}, nil
		})
	})
	write := func(key string) {
		t.Helper()
		tmp := cfg.OpenCodeAuthFile + ".new"
		if err := os.WriteFile(tmp, []byte(`{"quota-test":{"type":"api","key":"`+key+`"}}`), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(tmp, cfg.OpenCodeAuthFile); err != nil {
			t.Fatal(err)
		}
	}
	write("old-synthetic")
	doc, err := credentials.ReadRouter(path)
	if err != nil {
		t.Fatal(err)
	}
	doc.Providers[0].BaseURL = "https://api.commandcode.ai/provider/v1"
	doc.Providers[0].Auth = credentials.RouterAuth{Type: credentials.AuthTypeOpenCode, Ref: "quota-test"}
	if _, err := d.router.PutConfig(ctx, session.ConfigUpdate{BaseRevision: runtime.Load().Revision(), Models: doc.Models, Providers: doc.Providers, Links: doc.Links}); err != nil {
		t.Fatal(err)
	}
	s := newTestQuotaSampling(t, d.store, runtime)
	s.order = d.router.QuotaEvidenceOrder
	d.router.SetQuotaSequence(s.SequenceForAttempt)
	s.Seed(ctx)
	p, _ := runtime.Load().Graph().Provider(doc.Providers[0].ID)
	record := func(at time.Time) {
		c := samplingCompletion(t, p)
		c.SamplingGeneration = s.order()
		c.Report.CheckedAt = at
		s.record(ctx, c)
	}
	record(started.Add(-time.Minute))
	write("rotated-synthetic")
	done := make(chan error, 1)
	go func() {
		done <- d.DispatchRequest(ctx, httptest.NewRecorder(), configured.RequestContext{EndpointID: "build"}, http.Header{"X-Session-Id": {"QUOTA_ROTATION"}}, []byte(`{"model":"build","messages":[{"role":"user","content":"x"}]}`))
	}()
	select {
	case header := <-entered:
		if header != "Bearer rotated-synthetic" {
			t.Fatalf("dispatch did not use the rotated credential")
		}
	case err := <-done:
		t.Fatalf("dispatch did not reach upstream: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	record(started.Add(time.Minute)) // first B sample while the attempt is in flight
	clock.Store(started.Add(2 * time.Minute).UnixMilli())
	release <- struct{}{}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if err := d.queue.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	record(started.Add(3 * time.Minute))
	db, err := sql.Open("sqlite", "file:"+filepath.Join(filepath.Dir(path), "test.db")+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var requests, prompt, incomplete int
	err = db.QueryRowContext(ctx, `SELECT d.requests,d.prompt_tokens,r.interval_incomplete FROM quota_usage_deltas d JOIN quota_reads r USING(read_id) WHERE r.checked_at_ms=?`, started.Add(3*time.Minute).UnixMilli()).Scan(&requests, &prompt, &incomplete)
	if err != nil || requests != 1 || prompt != 10 || incomplete != 0 {
		t.Fatalf("next B interval: requests=%d prompt=%d incomplete=%d err=%v", requests, prompt, incomplete, err)
	}
}

func TestQuotaSamplingRoundsStopKeepsRecorderAndCloseDrains(t *testing.T) {
	provider := samplingProvider(t, "account", "https://api.commandcode.ai/provider/v1", "STOP_KEY")
	runtime := samplingRuntime(t, provider)
	store := &fakeQuotaSampleStore{key: [32]byte{8}}
	sampler := newTestQuotaSampling(t, store, runtime)
	sampler.Start(context.Background())
	sampler.StopRounds()
	completion := samplingCompletion(t, provider)
	for i := 0; i < 3; i++ {
		sampler.Observe(completion)
	}
	sampler.Close()
	store.mu.Lock()
	defer store.mu.Unlock()
	if len(store.records) != 3 {
		t.Fatalf("recorder lost completions after rounds stopped: %+v", store.records)
	}
}

func TestQuotaSampleRoundAppliesFiniteFailureBackoff(t *testing.T) {
	now := time.Date(2026, 11, 25, 0, 0, 0, 0, time.UTC)
	command := samplingProvider(t, "command", "https://api.commandcode.ai/provider/v1", "BACKOFF_COMMAND")
	mistral := samplingProvider(t, "mistral", "https://api.mistral.ai/v1", "BACKOFF_MISTRAL")
	design := samplingProvider(t, "design", "https://amr-link.open-design.ai/v1", "BACKOFF_DESIGN")
	runtime := samplingRuntime(t, command, mistral, design)
	store := &fakeQuotaSampleStore{key: [32]byte{9}}
	sampler, err := newQuotaSampling(context.Background(), store, runtime, nil, 10*time.Minute, func() time.Time { return now }, nil)
	if err != nil {
		t.Fatal(err)
	}
	reports := map[string]quota.Report{
		"command": {Status: "partial", ErrorCode: "rate_limited"},
		"mistral": {Status: "auth_required", ErrorCode: "auth_required"},
		"design":  {Status: "no_subscription", ErrorCode: "no_subscription"},
	}
	var calls int
	sampler.BindQuery(func(_ context.Context, provider configured.ProviderSpec, _ string, _ bool, _ ...func(context.Context) string) quota.Report {
		calls++
		return reports[provider.ID]
	})
	sampler.sampleRound(context.Background())
	if calls != 3 {
		t.Fatalf("initial round calls = %d", calls)
	}
	sampler.sampleRound(context.Background())
	if calls != 3 {
		t.Fatalf("failure backoff repeated calls: %d", calls)
	}
	now = now.Add(quotaFreezePoll + time.Second)
	sampler.sampleRound(context.Background())
	if calls != 6 {
		t.Fatalf("backoff did not expire: %d", calls)
	}
}

func TestQuotaSampleRoundIncludesFreezeManagedAccounts(t *testing.T) {
	command := samplingProvider(t, "command", "https://api.mistral.ai/v1", "FREEZE_COMMAND")
	other := samplingProvider(t, "other", "https://api.cline.bot/api/v1", "FREEZE_OTHER")
	runtime := samplingRuntime(t, command, other)
	store := &fakeQuotaSampleStore{key: [32]byte{10}}
	sampler := newTestQuotaSampling(t, store, runtime)
	var calls, freezeReads atomic.Int32
	query := func(ctx context.Context, provider configured.ProviderSpec, _ string, _ bool, _ ...func(context.Context) string) quota.Report {
		if quota.AwaitsResult(ctx) {
			freezeReads.Add(1)
			return quota.Report{Status: "unsupported"}
		}
		calls.Add(1)
		return quota.Report{Status: "ready"}
	}
	sampler.BindQuery(query)
	ctx := context.Background()
	freeze := quotaFreezeWiring(runtime, query, time.Now, ctx, nil)
	defer freeze.Close()
	route := configured.Route{ProviderID: command.ID, BaseURL: command.BaseURL}
	key, err := credentials.Resolve(ctx, command.Credential)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := freeze.reject(route, key, http.StatusPaymentRequired, upstream.Failure{}, true, true, time.Now()); !ok {
		t.Fatal("fixture did not create a freeze entry")
	}
	sampler.sampleRound(context.Background())
	if calls.Load() != 2 {
		t.Fatalf("freeze membership suppressed passive sampling: %d", calls.Load())
	}
}

func TestQuotaSamplingSharedFailuresSetBackoffBeforeRecording(t *testing.T) {
	for _, awaiting := range []bool{false, true} {
		t.Run(map[bool]string{false: "GUI", true: "freeze"}[awaiting], func(t *testing.T) {
			p := samplingProvider(t, "account", "https://api.commandcode.ai/provider/v1", "SHARED_QUOTA_BACKOFF")
			legacy := quota.New()
			s := newTestQuotaSampling(t, &fakeQuotaSampleStore{}, samplingRuntime(t, p))
			legacy.SetCompletionObserver(s.Observe)
			var rounds int
			s.BindQuery(func(context.Context, configured.ProviderSpec, string, bool, ...func(context.Context) string) quota.Report {
				rounds++
				return quota.Report{Status: "ready"}
			})
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			caller := ctx
			if awaiting {
				caller = quota.WithAwaitResult(caller)
			}
			c := samplingCompletion(t, p)
			r := legacy.GetPrepared(caller, quota.ReadRequest{
				Provider: p.ID, BaseURL: p.BaseURL, Vendor: "commandcode", Credential: p.Credential,
				ResolvedIdentity: c.ResolvedIdentity, SamplingGeneration: s.order(),
				Read: func(context.Context) quota.Report { return quota.Report{Status: "partial", ErrorCode: "rate_limited"} },
			}, true)
			if r.ErrorCode != "rate_limited" {
				t.Fatalf("local shared read = %+v", r)
			}
			if err := legacy.Wait(ctx); err != nil {
				t.Fatal(err)
			}
			// No recorder goroutine has started: background must already back off.
			s.sampleRound(ctx)
			if rounds != 0 {
				t.Fatal("background read despite a shared partial/rate_limited completion")
			}
		})
	}
}

func TestQuotaSamplingPersistsWithRealStoreAndPurgesOldReads(t *testing.T) {
	provider := samplingProvider(t, "account", "https://api.commandcode.ai/provider/v1", "STORE_RECORD_KEY")
	runtime := samplingRuntime(t, provider)
	st, err := store.Open(filepath.Join(t.TempDir(), "router.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	sampler, err := newQuotaSampling(context.Background(), st, runtime, nil, 10*time.Minute, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	old := samplingCompletion(t, provider)
	old.Report.CheckedAt = time.Now().UTC().Add(-2 * time.Hour)
	fresh := samplingCompletion(t, provider)
	fresh.Report.CheckedAt = time.Now().UTC()
	sampler.Observe(old)
	sampler.Observe(fresh)
	sampler.processQueue(context.Background())

	sequence := attemptScope(sampler, provider.ID, provider.BaseURL, provider.Credential, fresh.ResolvedIdentity)
	if sequence == 0 {
		t.Fatal("attempt evidence was not established")
	}
	// The persisted current scope is the same one observed by the attempt hook.
	fingerprint := quotaScopeFingerprint(sampler.key, fresh)
	persisted, err := st.ObserveQuotaScope(context.Background(), provider.ID, fingerprint)
	if err != nil {
		t.Fatal(err)
	}
	if persisted != sequence {
		t.Fatalf("persisted sequence = %d, attempt evidence = %d", persisted, sequence)
	}
	// The newest read of a sequence remains as the durable interval anchor, but
	// older reads inside the 1000-day window can be purged in bounded batches.
	removed, err := st.PurgeQuotaSamplesBefore(context.Background(), time.Now().UTC().Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if removed == 0 {
		t.Fatal("old quota read was not purged")
	}
}

func TestQuotaSamplingRecordsFreshCompletionAndEnablesAttemptEvidence(t *testing.T) {
	provider := samplingProvider(t, "account", "https://api.commandcode.ai/provider/v1", "RECORD_KEY")
	runtime := samplingRuntime(t, provider)
	store := &fakeQuotaSampleStore{key: [32]byte{3}}
	sampler := newTestQuotaSampling(t, store, runtime)
	completion := samplingCompletion(t, provider)
	sampler.Observe(completion)
	sampler.processQueue(context.Background())

	store.mu.Lock()
	if len(store.records) != 1 || store.records[0].sequence != 1 || store.records[0].report.Status != "ready" {
		store.mu.Unlock()
		t.Fatalf("records = %+v", store.records)
	}
	store.mu.Unlock()
	if got := attemptScope(sampler, provider.ID, provider.BaseURL, provider.Credential, completion.ResolvedIdentity); got != 1 {
		t.Fatalf("matching attempt sequence = %d", got)
	}
	if got := attemptScope(sampler, provider.ID, provider.BaseURL, provider.Credential, [32]byte{9}); got != 0 {
		t.Fatalf("rotated attempt sequence = %d", got)
	}
	if got := attemptScope(sampler, provider.ID, provider.BaseURL+"-other", provider.Credential, completion.ResolvedIdentity); got != 0 {
		t.Fatalf("changed base attempt sequence = %d", got)
	}
	otherRef := provider.Credential
	otherRef.Env = "OTHER_KEY"
	if got := attemptScope(sampler, provider.ID, provider.BaseURL, otherRef, completion.ResolvedIdentity); got != 0 {
		t.Fatalf("changed reference attempt sequence = %d", got)
	}
	if got := attemptScope(sampler, "other", provider.BaseURL, provider.Credential, completion.ResolvedIdentity); got != 0 {
		t.Fatalf("other provider sequence = %d", got)
	}
}

func TestQuotaSamplingRejectsStaleGenerationAndCredential(t *testing.T) {
	provider := samplingProvider(t, "account", "https://api.commandcode.ai/provider/v1", "STALE_KEY")
	runtime := samplingRuntime(t, provider)
	store := &fakeQuotaSampleStore{key: [32]byte{4}}
	sampler := newTestQuotaSampling(t, store, runtime)
	completion := samplingCompletion(t, provider)

	sampler.breakScopes(provider.ID)
	sampler.Observe(completion)
	sampler.processQueue(context.Background())
	if len(store.records) != 0 {
		t.Fatalf("stale generation was recorded: %+v", store.records)
	}
	if sampler.SequenceForAttempt(context.Background(), configured.Route{ProviderID: provider.ID, BaseURL: provider.BaseURL, Credential: provider.Credential}, completion.ResolvedIdentity, 0) != 0 {
		t.Fatal("break did not clear attempt evidence")
	}

	// A fresh generation with a now-different resolved credential is also
	// rejected before the store sees it.
	completion.SamplingGeneration = sampler.order()
	sampler.Observe(completion)
	t.Setenv("STALE_KEY", "rotated-synthetic-key")
	sampler.processQueue(context.Background())
	if len(store.records) != 0 {
		t.Fatalf("stale credential completion was recorded: %+v", store.records)
	}
}

func TestQuotaSamplingCloseStopsNewCompletions(t *testing.T) {
	provider := samplingProvider(t, "account", "https://api.commandcode.ai/provider/v1", "CLOSE_KEY")
	runtime := samplingRuntime(t, provider)
	store := &fakeQuotaSampleStore{key: [32]byte{7}}
	sampler := newTestQuotaSampling(t, store, runtime)
	sampler.Start(context.Background())
	sampler.Close()
	sampler.Close()
	sampler.Observe(samplingCompletion(t, provider))
	store.mu.Lock()
	defer store.mu.Unlock()
	if len(store.records) != 0 {
		t.Fatalf("closed sampler recorded a completion: %+v", store.records)
	}
}

func TestQuotaSamplingBreakRetiresPersistedScope(t *testing.T) {
	store := &fakeQuotaSampleStore{key: [32]byte{5}}
	sampler := newTestQuotaSampling(t, store, nil)
	sampler.breakScopes("account")
	store.mu.Lock()
	defer store.mu.Unlock()
	if len(store.breaks) != 1 || store.breaks[0] != "account" {
		t.Fatalf("breaks = %v", store.breaks)
	}
}

func TestQuotaSampleRoundEnumeratesSupportedProvidersOnce(t *testing.T) {
	command := samplingProvider(t, "command", "https://api.commandcode.ai/provider/v1", "ROUND_COMMAND")
	mistral := samplingProvider(t, "mistral", "https://api.mistral.ai/v1", "ROUND_MISTRAL")
	unsupported := samplingProvider(t, "other", "https://example.invalid/v1", "ROUND_OTHER")
	openDesign := samplingProvider(t, "design", "https://amr-link.open-design.ai/v1", "ROUND_DESIGN")
	runtime := samplingRuntime(t, command, mistral, unsupported, openDesign)
	store := &fakeQuotaSampleStore{key: [32]byte{6}}
	sampler := newTestQuotaSampling(t, store, runtime)
	var calls []string
	sampler.BindQuery(func(_ context.Context, provider configured.ProviderSpec, _ string, refresh bool, _ ...func(context.Context) string) quota.Report {
		if refresh {
			t.Errorf("background round used a forced refresh for %s", provider.ID)
		}
		calls = append(calls, provider.ID)
		return quota.Report{Status: "auth_required"}
	})
	sampler.sampleRound(context.Background())
	want := map[string]bool{"command": true, "mistral": true, "design": true}
	if len(calls) != len(want) {
		t.Fatalf("round calls = %v", calls)
	}
	for _, id := range calls {
		if !want[id] {
			t.Fatalf("unsupported or duplicate provider was read: %v", calls)
		}
		delete(want, id)
	}
	if len(want) != 0 {
		t.Fatalf("missing providers: %v", want)
	}
}

func managedSamplingFixture(t *testing.T, provider configured.ProviderSpec, syntheticKey string) configured.ProviderSpec {
	t.Helper()
	path := filepath.Join(t.TempDir(), "managed-fixture.json")
	provider.Credential = credentials.Ref{Kind: credentials.KindManagedLocal, Path: path, ProviderID: provider.ID}
	provider.CredentialDigest = credentials.CredentialDigest(syntheticKey)
	doc := credentials.EmptyRouter()
	doc.Providers = []credentials.RouterProvider{{ID: provider.ID, Protocol: "openai-chat", BaseURL: provider.BaseURL,
		Auth: credentials.RouterAuth{Type: credentials.AuthTypeAPI, Key: syntheticKey}, Models: []credentials.RouterProviderModel{}}}
	if _, err := credentials.WriteRouter(path, doc); err != nil {
		t.Fatal(err)
	}
	return provider
}

func TestTrustedIdentitiesRequireThePublishedManagedKey(t *testing.T) {
	const syntheticKey = "synthetic-published-key"
	provider := managedSamplingFixture(t, quotaExpiringProvider("p1", "Alpha", "https://api.commandcode.ai/provider/v1", ""), syntheticKey)
	runtime := samplingRuntime(t, provider)
	store := &fakeQuotaSampleStore{key: [32]byte{1}}
	sampler := newTestQuotaSampling(t, store, runtime)
	sampler.SeedProvider(context.Background(), "p1")
	view := runtime.Load()
	identity, ok := sampler.trustedIdentities(context.Background(), view)["p1"]
	if !ok {
		t.Fatal("seeded provider has no trusted identity")
	}
	want := sha256.Sum256([]byte(syntheticKey))
	if identity.digest != want || identity.binding != "" || identity.sequence != 1 {
		t.Fatalf("identity=%+v want digest=%x sequence=1", identity, want)
	}
	unlock := sampler.lockScope(context.Background(), "p1")
	sampler.breakScopes("p1")
	unlock()
	if got := sampler.trustedIdentities(context.Background(), view); len(got) != 0 {
		t.Fatal("retired scope returned an identity")
	}
}
