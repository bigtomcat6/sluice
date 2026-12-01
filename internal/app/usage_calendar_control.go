package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sluice/internal/control"
	"sluice/internal/store"
	"time"
)

func calendarForControl(st *store.Store, epoch string, now func() time.Time) func(context.Context, store.UsageCalendarQuery) (control.UsageCalendar, error) {
	return func(ctx context.Context, in store.UsageCalendarQuery) (control.UsageCalendar, error) {
		var out control.UsageCalendar
		started := now().UTC()
		q, err := store.CanonicalUsageCalendarQuery(in)
		if err != nil {
			return out, usageQueryError(err)
		}
		raw, err := json.Marshal(q)
		if err != nil {
			return out, usageFailure(503, "usage_unavailable")
		}
		digest := sha256.Sum256(raw)
		data, err := st.ReadUsageCalendar(ctx, q, started)
		if err != nil {
			return out, usageFailure(503, "usage_unavailable")
		}
		out = control.UsageCalendar{ServerEpoch: epoch, QueryIdentity: hex.EncodeToString(digest[:]), ReadStarted: started.Format(time.RFC3339Nano), ReadFinished: now().UTC().Format(time.RFC3339Nano), ResolvedQuery: q, Today: data.Today, CoverageStarted: data.CoverageStarted, RetentionDays: data.RetentionDays, MaxFilterGroups: data.MaxFilterGroups, Source: data.Source, Timezone: data.Timezone, StatsVersion: data.StatsVersion, DataVersion: data.DataVersion, Days: data.Days}
		return out, nil
	}
}
