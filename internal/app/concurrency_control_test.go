package app

import (
	"context"
	"strings"
	"testing"
	"time"

	"sluice/internal/capacity"
	"sluice/internal/concurrency"
	"sluice/internal/configured"
	"sluice/internal/control"
	"sluice/internal/credentials"
	"sluice/internal/session"
	"sluice/internal/store"
)

type concurrencyFakeStore struct {
	attempts []store.ConcurrencyEvidenceAttempt
	counts   []store.ConcurrencyProviderCount
	from     int64
	to       int64
}

func (f *concurrencyFakeStore) ReadConcurrencyEvidence(_ context.Context, provider string, fromMS, toMS int64) ([]store.ConcurrencyEvidenceAttempt, error) {
	f.from, f.to = fromMS, toMS
	if provider != "acme" {
		return []store.ConcurrencyEvidenceAttempt{}, nil
	}
	return f.attempts, nil
}

func (f *concurrencyFakeStore) ListConcurrencyProviders(context.Context, int64, int64) ([]store.ConcurrencyProviderCount, error) {
	return f.counts, nil
}

func concurrencyTestView(t *testing.T) *configured.View {
	t.Helper()
	graph, err := configured.CompileGraph(configured.GraphInput{
		DataAddr:    "127.0.0.1:18001",
		ControlAddr: "127.0.0.1:18002",
		Schema4:     true,
		Providers: []configured.ProviderSpec{{
			ID:      "acme",
			Name:    "Acme",
			API:     "openai-compatible",
			BaseURL: "https://opencode.ai/zen/go/v1",
			Credential: credentials.Ref{
				Kind: credentials.KindEnv,
				Env:  "SYNTHETIC_ONLY",
			},
			Models: map[string]configured.ModelSpec{
				"m": {Limit: configured.Limit{Context: 1000, Output: 100}},
			},
			Capacity: capacity.Limits{Concurrency: 3},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	view, err := configured.NewView(graph, nil, strings.Repeat("a", 64))
	if err != nil {
		t.Fatal(err)
	}
	return view
}

func TestConcurrencyControlUsesCurrentGraphCapAndVendor(t *testing.T) {
	now := time.Now().UnixMilli()
	finished := now - int64(30*time.Minute/time.Millisecond)
	runtime := session.NewRuntime(concurrencyTestView(t))
	fake := &concurrencyFakeStore{
		counts: []store.ConcurrencyProviderCount{{Provider: "acme", Count: 2}, {Provider: "zeta", Count: 1}},
		attempts: []store.ConcurrencyEvidenceAttempt{{
			StartedAtMS:  now - int64(time.Hour/time.Millisecond),
			FinishedAtMS: &finished,
			Status:       "completed",
		}},
	}
	api := concurrencyForControl(fake, runtime)
	choices, err := api.Choices(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	wantChoices := []concurrency.Choice{
		{Provider: "acme", Vendor: "opencode-go"},
		{Provider: "zeta", Vendor: ""},
	}
	if len(choices) != len(wantChoices) {
		t.Fatalf("choices = %+v", choices)
	}
	for i := range wantChoices {
		if choices[i] != wantChoices[i] {
			t.Fatalf("choices[%d] = %+v, want %+v", i, choices[i], wantChoices[i])
		}
	}
	dayStart := now - int64(10*time.Hour/time.Millisecond)
	detail, err := api.Detail(context.Background(), control.ConcurrencyQuery{Provider: "acme", DayStartMS: dayStart})
	if err != nil {
		t.Fatal(err)
	}
	if detail.Provider != "acme" || detail.Day.FromMS != dayStart {
		t.Fatalf("detail headers = %+v", detail)
	}
	if detail.LimitConcurrency == nil || *detail.LimitConcurrency != 3 {
		t.Fatalf("limit = %v", detail.LimitConcurrency)
	}
	if detail.Window.ToMS-detail.Window.FromMS != concurrency.WindowMS {
		t.Fatalf("window = %+v", detail.Window)
	}
	if fake.to-fake.from != concurrency.WindowMS {
		t.Fatalf("store window = %d", fake.to-fake.from)
	}
}
