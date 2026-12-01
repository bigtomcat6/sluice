package app

import (
	"context"
	"errors"
	"testing"
	"time"

	"sluice/internal/configured"
	"sluice/internal/control"
	"sluice/internal/credentials"
)

func samplingCommitFixture(t *testing.T) (*quotaAuthFixture, *quotaSampling, *fakeQuotaSampleStore) {
	t.Helper()
	f := newQuotaAuthFixture(t, func(doc *credentials.RouterDocument) {
		doc.Providers[0].BaseURL = "https://api.commandcode.ai/provider/v1"
	})
	st := &fakeQuotaSampleStore{}
	s := newTestQuotaSampling(t, st, f.runtime)
	f.coordinator.sampling = s
	f.runtime.SetQuotaPublicationObserver(s.Publish)
	s.Seed(context.Background())
	return f, s, st
}

func TestQuotaSamplingFailedWritePreservesSequence(t *testing.T) {
	f, s, st := samplingCommitFixture(t)
	p, _ := f.spec(t)
	c := samplingCompletion(t, p)
	before := attemptScope(s, p.ID, p.BaseURL, p.Credential, c.ResolvedIdentity)
	_, err := f.coordinator.putConfiguration(context.Background(), f.update(func(doc *credentials.RouterDocument) {
		doc.Providers[0].Auth = credentials.RouterAuth{Type: credentials.AuthTypeEnv, Env: "TASK5_OD_KEY_NEW"}
	}), func(context.Context, control.ConfigUpdate) (control.ConfigResult, error) {
		return control.ConfigResult{}, errors.New("synthetic write failure")
	})
	if got := attemptScope(s, p.ID, p.BaseURL, p.Credential, c.ResolvedIdentity); err == nil || before == 0 || got != before || len(st.breaks) != 0 {
		t.Fatalf("failed write changed sequence %d to %d, breaks=%v err=%v", before, got, st.breaks, err)
	}
}

func TestQuotaSamplingNameEditPreservesSequence(t *testing.T) {
	f, s, _ := samplingCommitFixture(t)
	ctx := context.Background()
	p, _ := f.runtime.Load().Graph().Provider("od")
	c := samplingCompletion(t, p)
	before := attemptScope(s, p.ID, p.BaseURL, p.Credential, c.ResolvedIdentity)
	if _, err := f.wrapped.Put(ctx, f.update(func(doc *credentials.RouterDocument) {
		doc.Providers[0].Name = "New display name"
	})); err != nil {
		t.Fatal(err)
	}
	if got := attemptScope(s, p.ID, p.BaseURL, p.Credential, c.ResolvedIdentity); before == 0 || got != before {
		t.Fatalf("name-only edit replaced sequence %d with %d", before, got)
	}
}

func TestQuotaSamplingUnboundIntermediateCredentialRetiresOldAccount(t *testing.T) {
	f := newQuotaAuthFixture(t, nil)
	f.bind(t)
	s := newTestQuotaSampling(t, &fakeQuotaSampleStore{}, f.runtime)
	s.BindManager(f.manager)
	s.Seed(context.Background())
	p, _ := f.spec(t)
	keyA := samplingCompletion(t, p).ResolvedIdentity
	old := attemptScope(s, p.ID, p.BaseURL, p.Credential, keyA)
	t.Setenv("TASK5_OD_KEY", "UNBOUND-SYNTHETIC-B")
	keyB := samplingCompletion(t, p).ResolvedIdentity
	if got := attemptScope(s, p.ID, p.BaseURL, p.Credential, keyB); got != 0 {
		t.Fatalf("unbound credential was attributed to %d", got)
	}
	t.Setenv("TASK5_OD_KEY", "INFERENCE-KEY-ORIGINAL")
	if got := attemptScope(s, p.ID, p.BaseURL, p.Credential, keyA); old == 0 || got == 0 || got == old {
		t.Fatalf("restoring A after observed unbound B: old=%d restored=%d", old, got)
	}
}

func TestQuotaSamplingReplacementSurvivesPostPublicationPause(t *testing.T) {
	f, s, st := samplingCommitFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	p, _ := f.spec(t)
	old := samplingCompletion(t, p)
	old.SamplingGeneration = s.order()
	prior := attemptScope(s, p.ID, p.BaseURL, p.Credential, old.ResolvedIdentity)
	published, release, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	defer close(release)
	f.runtime.SetConfigPublicationObserver(func(*configured.View) {
		close(published)
		select {
		case <-release:
		case <-ctx.Done():
		}
	})
	// A different source resolving to the same content must still retire the
	// old account. Pause after actual publication, before the wrapper returns.
	t.Setenv("TASK5_OD_KEY_NEW", "INFERENCE-KEY-ORIGINAL")
	in := f.update(func(doc *credentials.RouterDocument) { doc.Providers[0].Auth.Env = "TASK5_OD_KEY_NEW" })
	go func() { _, err := f.wrapped.Put(ctx, in); done <- err }()
	select {
	case <-published:
	case err := <-done:
		t.Fatalf("did not publish: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	next, _ := f.spec(t)
	fresh := samplingCompletion(t, next)
	fresh.SamplingGeneration = s.order()
	s.record(ctx, fresh)
	s.record(ctx, old)
	replacement := attemptScope(s, next.ID, next.BaseURL, next.Credential, fresh.ResolvedIdentity)
	if replacement == 0 || replacement == prior || len(st.records) != 1 || st.records[0].sequence != replacement {
		t.Errorf("prior=%d replacement=%d records=%+v", prior, replacement, st.records)
	}
	// Release the post-publication observer without canceling the PUT.
	release <- struct{}{}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if got := attemptScope(s, next.ID, next.BaseURL, next.Credential, fresh.ResolvedIdentity); got != replacement || len(st.breaks) != 1 {
		t.Fatalf("post-publication cleanup retired new sequence %d, now %d; breaks=%v", replacement, got, st.breaks)
	}
}
