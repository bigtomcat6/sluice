package app

import (
	"context"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"sluice/internal/control"
	"sluice/internal/credentials"
	"sluice/internal/modelcatalog"
	"sluice/internal/quota"
	"sluice/internal/quotavalue"
	"sluice/internal/store"
)

const quotaValueAMDBase = "https://developer.amd.com.cn/radeon/v1"

func quotaValueSnapshotFixture(t *testing.T) (*quotaAuthFixture, *store.Store, *quotaSampling, control.QuotaValueQuery, time.Time) {
	t.Helper()
	f := newQuotaAuthFixture(t, func(doc *credentials.RouterDocument) {
		doc.Providers[0].BaseURL = quotaValueAMDBase
		doc.Models = append(doc.Models, credentials.RouterModel{ID: "small", ContextLimit: 1000, OutputLimit: 200})
		doc.Providers[0].Models = append(doc.Providers[0].Models, credentials.RouterProviderModel{Model: "small", Upstream: "design/small"})
	})
	st, err := store.Open(filepath.Join(t.TempDir(), "quota.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	sampler := newTestQuotaSampling(t, st, f.runtime)
	f.coordinator.sampling = sampler
	f.runtime.SetQuotaPublicationObserver(sampler.Publish)
	ctx := context.Background()
	sampler.Seed(ctx)
	provider, rev := f.spec(t)
	completion := samplingCompletion(t, provider)
	seq := attemptScope(sampler, provider.ID, provider.BaseURL, provider.Credential, completion.ResolvedIdentity)
	if seq == 0 {
		t.Fatal("sampler did not seed the account")
	}
	bucket := time.Now().UTC().Truncate(30 * time.Minute).Add(30 * time.Minute)
	reset := bucket.Add(4 * time.Hour)
	record := func(at time.Time, used float64) {
		t.Helper()
		err := st.RecordQuotaRead(ctx, seq, quota.Report{Provider: provider.ID, Vendor: "amd-radeon-cloud",
			ConfigRevision: rev, Status: "ready", CheckedAt: at, Windows: []quota.Window{{ID: "daily", Unit: "usd",
				Used: &used, UsedPercent: &used, Limit: quotaValueTestFloat(100), ResetsAt: &reset}}})
		if err != nil {
			t.Fatal(err)
		}
	}
	record(bucket.Add(-time.Minute), 5)
	for i, model := range []string{"large", "small"} {
		id, upstream := fmt.Sprintf("%032x", i+1), "design/"+model
		start := bucket.Add(time.Second).UnixMilli()
		if err := st.StartTurn(ctx, store.TurnStartInput{RequestID: id,
			Binding: store.TurnBinding{SessionHash: strings.Repeat("a", 64), EndpointID: "build", ProviderID: provider.ID,
				ModelID: model, CreatedAtMS: start, LastActivityAtMS: start},
			UpstreamModel: upstream, ConfigRevision: rev, TurnKind: "new_turn", Decision: "new_session", SelectionGeneration: 1, StartedAtMS: start}); err != nil {
			t.Fatal(err)
		}
		if err := st.StartAttempt(ctx, store.AttemptStart{RequestID: id, Number: 1, ProviderID: provider.ID, ModelID: model,
			UpstreamModel: upstream, ConfigRevision: rev, StartedAtMS: start, Reason: "initial", QuotaSequenceID: seq}); err != nil {
			t.Fatal(err)
		}
		if err := st.FinishAttempt(ctx, store.AttemptOutcome{RequestID: id, Number: 1, FinishedAtMS: start + 1, Status: "completed", CommitState: "yes",
			Usage: store.CompletionUsage{PromptTokens: quotaValueTestInt(1_000_000), CachedTokens: quotaValueTestInt(0), OutputTokens: quotaValueTestInt(0), State: quotaValueTestString("complete")}}); err != nil {
			t.Fatal(err)
		}
	}
	end := bucket.Add(time.Minute)
	record(end, 40)
	return f, st, sampler, control.QuotaValueQuery{Provider: provider.ID, Window: "daily", FromMS: bucket.Add(-time.Hour).UnixMilli(), ToMS: end.UnixMilli()}, bucket
}

type quotaValuePausedStore struct {
	*store.Store
	read    chan quotavalue.Evidence
	release chan struct{}
}

func (s quotaValuePausedStore) ReadQuotaEvidence(ctx context.Context, provider, window string, fromMS, toMS int64) (quotavalue.Evidence, error) {
	evidence, err := s.Store.ReadQuotaEvidence(ctx, provider, window, fromMS, toMS)
	s.read <- evidence
	select {
	case <-s.release:
	case <-ctx.Done():
		return evidence, ctx.Err()
	}
	return evidence, err
}

type quotaValueDetailResult struct {
	result quotavalue.Result
	err    error
}

func TestQuotaValuePublicationAcrossEvidenceRead(t *testing.T) {
	for _, change := range []string{"endpoint", "credential"} {
		t.Run(change, func(t *testing.T) {
			f, st, sampler, query, bucket := quotaValueSnapshotFixture(t)
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			price := modelcatalog.ListPrice{Currency: "USD", PerTokens: 1_000_000, Input: quotaValueTestString("7")}
			catalog := &fakeQuotaValueCatalog{history: []modelcatalog.DatedListPrice{{CapturedAtMS: bucket.UnixMilli(), Price: &price}}}
			live, err := quotaValueForControl(st, sampler, catalog).Detail(ctx, query)
			if err != nil || live.Current == nil || live.Current.Cycle.Provider.Value == nil || *live.Current.Cycle.Provider.Value != 14 {
				t.Fatalf("verified account lost its live price: current=%+v err=%v", live.Current, err)
			}
			paused := quotaValuePausedStore{Store: st, read: make(chan quotavalue.Evidence, 1), release: make(chan struct{})}
			api := quotaValueForControl(paused, sampler, catalog)
			done := make(chan quotaValueDetailResult, 1)
			go func() { r, err := api.Detail(ctx, query); done <- quotaValueDetailResult{r, err} }()
			select {
			case evidence := <-paused.read:
				if !evidence.Active {
					t.Fatal("the read did not snapshot the old sequence as current")
				}
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			if change == "endpoint" {
				if _, err := f.wrapped.Put(ctx, f.update(func(doc *credentials.RouterDocument) {
					doc.Providers[0].BaseURL = amdQuotaControlBase
				})); err != nil {
					t.Fatal(err)
				}
			} else {
				// No publication or new sample has yet observed this source change.
				t.Setenv("TASK5_OD_KEY", "synthetic-rotated-key")
			}
			close(paused.release)
			select {
			case got := <-done:
				if got.err != nil || got.result.Current != nil || len(got.result.Cycles) != 1 ||
					got.result.Cycles[0].Provider.Value != nil || !quotaValueHasLimitation(got.result, "provider_identity_unverified") {
					t.Fatalf("unverified account used live prices or lost history: %+v err=%v", got.result, got.err)
				}
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
		})
	}
}

type quotaValuePausedCatalog struct {
	*modelcatalog.Service
	once    sync.Once
	first   chan struct{}
	release <-chan struct{}
}

func (s *quotaValuePausedCatalog) CaptureListPriceHistory(base string) func(string) []modelcatalog.DatedListPrice {
	lookup := s.Service.CaptureListPriceHistory(base)
	return func(upstream string) []modelcatalog.DatedListPrice {
		history := lookup(upstream)
		s.once.Do(func() {
			close(s.first)
			<-s.release
		})
		return history
	}
}

func TestQuotaValueCatalogEvictionDuringEstimate(t *testing.T) {
	_, st, sampler, query, bucket := quotaValueSnapshotFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	now := bucket
	rate := 1
	svc := modelcatalog.NewService(modelcatalog.Dependencies{Now: func() time.Time { return now },
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.String() != modelcatalog.MetadataURL {
				return nil, fmt.Errorf("unexpected catalog destination: %s", req.URL)
			}
			return hotResponse(200, fmt.Sprintf(`{"amd":{"api":%q,"models":{"design/large":{"id":"design/large","cost":{"input":%d,"output":0,"cache_read":0}},"design/small":{"id":"design/small","cost":{"input":%d,"output":0,"cache_read":0}}}}}`, quotaValueAMDBase, rate, 2*rate)), nil
		})})
	t.Cleanup(svc.Close)
	refresh := func() {
		t.Helper()
		if _, err := svc.RefreshMetadata(ctx); err != nil {
			t.Fatal(err)
		}
		now = now.Add(61 * time.Second)
		rate++
	}
	for range 8 {
		refresh()
	}
	release := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	paused := &quotaValuePausedCatalog{Service: svc, first: make(chan struct{}), release: release}
	api := quotaValueForControl(st, sampler, paused)
	done := make(chan quotaValueDetailResult, 1)
	go func() { r, err := api.Detail(ctx, query); done <- quotaValueDetailResult{r, err} }()
	select {
	case <-paused.first:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	refresh() // The ninth capture evicts the only one effective at the usage bucket.
	unblock()
	select {
	case got := <-done:
		if got.err != nil || got.result.Current == nil || got.result.Current.Cycle.Provider.Value == nil ||
			*got.result.Current.Cycle.Provider.Value != 3 || !got.result.Current.Cycle.Provider.Complete ||
			quotaValueHasLimitation(got.result, "provider_price_history_limited") {
			t.Fatalf("in-flight estimate mixed catalog generations: current=%+v limitations=%v err=%v", got.result.Current, got.result.Limitations, got.err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	got, err := quotaValueForControl(st, sampler, svc).Detail(ctx, query)
	if err != nil || got.Current == nil || got.Current.Cycle.Provider.Value != nil || !quotaValueHasLimitation(got, "provider_price_history_limited") {
		t.Fatalf("subsequent estimate backdated newer prices: current=%+v limitations=%v err=%v", got.Current, got.Limitations, err)
	}
}
