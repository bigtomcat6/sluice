package app

import (
	"context"
	"errors"
	"time"

	"sluice/internal/concurrency"
	"sluice/internal/configured"
	"sluice/internal/control"
	"sluice/internal/session"
	"sluice/internal/store"
)

// concurrencyStore is the durable evidence surface the pure calculator needs.
// Keeping it local keeps the control wiring testable without SQLite.
type concurrencyStore interface {
	ReadConcurrencyEvidence(context.Context, string, int64, int64) ([]store.ConcurrencyEvidenceAttempt, error)
	ListConcurrencyProviders(context.Context, int64, int64) ([]store.ConcurrencyProviderCount, error)
}

// concurrencyForControl wires the read-only account curves. It never resolves a
// credential, contacts an upstream, writes state or touches the quota sampler.
func concurrencyForControl(st concurrencyStore, runtime *session.Runtime) control.ConcurrencyAPI {
	return control.ConcurrencyAPI{
		Choices: func(ctx context.Context) ([]concurrency.Choice, error) {
			nowMS := time.Now().UnixMilli()
			counts, err := st.ListConcurrencyProviders(ctx, nowMS-concurrency.WindowMS, nowMS)
			if err != nil {
				return nil, concurrencyFailure(err)
			}
			view := concurrencyView(runtime)
			choices := make([]concurrency.Choice, 0, len(counts))
			for _, count := range counts {
				choices = append(choices, concurrency.Choice{
					Provider: count.Provider,
					Vendor:   concurrencyVendorOf(view, count.Provider),
				})
			}
			return choices, nil
		},
		Detail: func(ctx context.Context, query control.ConcurrencyQuery) (concurrency.Detail, error) {
			nowMS := time.Now().UnixMilli()
			attempts, err := st.ReadConcurrencyEvidence(ctx, query.Provider, nowMS-concurrency.WindowMS, nowMS)
			if err != nil {
				return concurrency.Detail{}, concurrencyFailure(err)
			}
			view := concurrencyView(runtime)
			return concurrency.Build(
				query.Provider,
				concurrencyAttempts(attempts),
				nowMS,
				query.DayStartMS,
				concurrencyLimitOf(view, query.Provider),
			), nil
		},
	}
}

func concurrencyFailure(err error) error {
	var storeError *store.Error
	if errors.As(err, &storeError) && storeError.Code == store.CodeInvalidInput {
		return historyFailure(400, "invalid_request")
	}
	return historyFailure(503, "concurrency_unavailable")
}

func concurrencyAttempts(attempts []store.ConcurrencyEvidenceAttempt) []concurrency.Attempt {
	out := make([]concurrency.Attempt, len(attempts))
	for i, attempt := range attempts {
		out[i] = concurrency.Attempt{
			StartedAtMS:  attempt.StartedAtMS,
			FinishedAtMS: attempt.FinishedAtMS,
			Status:       attempt.Status,
			OutputTokens: attempt.OutputTokens,
			UsageState:   attempt.UsageState,
			TTFTMS:       attempt.TTFTMS,
		}
	}
	return out
}

func concurrencyView(runtime *session.Runtime) *configured.View {
	if runtime == nil {
		return nil
	}
	return runtime.Load()
}

// concurrencyLimitOf projects the current provider-scope cap. Zero means the
// configured "unlimited" state and is published as null, never as a cap of 0.
func concurrencyLimitOf(view *configured.View, provider string) *int {
	if view == nil || view.Graph() == nil {
		return nil
	}
	spec, ok := view.Graph().Provider(provider)
	if !ok || spec.Capacity.Concurrency <= 0 {
		return nil
	}
	limit := spec.Capacity.Concurrency
	return &limit
}

// concurrencyVendorOf reuses the quota account identity so the GUI can build the
// same vendor-labelled account label as the quota-value dropdown.
func concurrencyVendorOf(view *configured.View, provider string) string {
	if view == nil || view.Graph() == nil {
		return ""
	}
	spec, ok := view.Graph().Provider(provider)
	if !ok {
		return ""
	}
	return samplingAccount(spec).vendor
}
