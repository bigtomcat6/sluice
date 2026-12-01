package app

import (
	"context"
	"errors"
	"time"

	"sluice/internal/control"
	"sluice/internal/session"
	"sluice/internal/store"
)

// providerRecencyForControl captures one published view, reads bounded completed
// usage recency, and drops model/provider pairs that view no longer contains.
// Endpoint deletion alone does not remove a still-valid pair.
func providerRecencyForControl(st *store.Store, runtime *session.Runtime, limit int) func(context.Context) (control.ProviderRecency, error) {
	return func(ctx context.Context) (control.ProviderRecency, error) {
		view := runtime.Load()
		if view == nil || view.Graph() == nil {
			return control.ProviderRecency{}, errors.New("configuration is unavailable")
		}
		rows, oldestMS, storeTruncated, err := st.ProviderRecency(ctx, control.MaxProviderRecencyItems)
		if err != nil {
			return control.ProviderRecency{}, err
		}
		providers := make(map[string]map[string]struct{})
		for _, provider := range view.Graph().Providers() {
			models := make(map[string]struct{}, len(provider.Models))
			for model := range provider.Models {
				models[model] = struct{}{}
			}
			providers[provider.ID] = models
		}
		items := make([]control.ProviderRecencyItem, 0, len(rows))
		for _, row := range rows {
			models, ok := providers[row.Provider]
			if !ok {
				continue
			}
			if _, ok := models[row.Model]; !ok {
				continue
			}
			items = append(items, control.ProviderRecencyItem{
				Model: row.Model, Provider: row.Provider,
				LastUsedAt: time.UnixMilli(row.LastUsedMS).UTC().Format(time.RFC3339Nano),
			})
		}
		result := control.ProviderRecency{Items: items, Truncated: storeTruncated}
		responseLimit := limit
		if responseLimit < 1 {
			responseLimit = 1
		}
		if len(result.Items) > responseLimit {
			result.Items = result.Items[:responseLimit]
			result.Truncated = true
		}
		if oldestMS != nil {
			value := time.UnixMilli(*oldestMS).UTC().Format(time.RFC3339Nano)
			result.OldestRecordAt = &value
		}
		return result, nil
	}
}
