package app

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"time"

	"sluice/internal/control"
	"sluice/internal/jsonstrict"
	"sluice/internal/store"
)

const usageCoverageUnknownEvidence = "utc_72h_detail_plus_1000d_facts"

// usageMatchingUnitsPreview is the bounded matching-unit preview of one usage
// list row. The wire contract (api/control.openapi.yaml) allows at most four.
// Row metrics still aggregate every matching unit, and request detail keeps
// every attempt; the preview cannot carry the omitted count because
// request.attempt_count counts all durable attempts, not the units that matched
// a provider/model filter.
const usageMatchingUnitsPreview = 4

type usageCursor struct {
	Epoch    string `json:"epoch"`
	Identity string `json:"identity"`
	UpperMS  int64  `json:"upper_ms"`
	TimeMS   int64  `json:"time_ms"`
	ID       string `json:"id"`
}

var usageCursorID = regexp.MustCompile(`^[0-9a-f]{32}$`)

func usageFailure(status int, code string) error {
	return &control.ConfigError{Status: status, Code: code}
}

func usageForControl(st *store.Store, epoch string, now func() time.Time, cacheService ...*usageCacheService) (control.UsageAPI, error) {
	var cache *usageCacheService
	if len(cacheService) > 0 {
		cache = cacheService[0]
	}
	var key [32]byte
	if _, err := rand.Read(key[:]); err != nil {
		return control.UsageAPI{}, err
	}
	sign := func(raw []byte) []byte {
		m := hmac.New(sha256.New, key[:])
		m.Write([]byte("modelrouter/usage-cursor/v1\x00"))
		m.Write(raw)
		return m.Sum(nil)
	}
	encode := func(c usageCursor) (string, error) {
		b, err := json.Marshal(c)
		if err != nil {
			return "", usageFailure(503, "usage_unavailable")
		}
		value := base64.RawURLEncoding.EncodeToString(b) + "." + base64.RawURLEncoding.EncodeToString(sign(b))
		if len(value) > 2048 {
			return "", usageFailure(503, "usage_unavailable")
		}
		return value, nil
	}
	decode := func(value string) (usageCursor, error) {
		var c usageCursor
		if len(value) > 2048 {
			return c, usageFailure(400, "invalid_cursor")
		}
		parts := strings.Split(value, ".")
		if len(parts) != 2 {
			return c, usageFailure(400, "invalid_cursor")
		}
		b, err := base64.RawURLEncoding.DecodeString(parts[0])
		if err != nil || jsonstrict.CheckNoDuplicateKeys(b) != nil || json.Unmarshal(b, &c) != nil {
			return c, usageFailure(400, "invalid_cursor")
		}
		// The epoch is checked before the signature so a genuine cursor from a
		// previous Core process maps to the explicit expired status.
		if c.Epoch != epoch {
			return c, usageFailure(409, "usage_cursor_expired")
		}
		signature, err := base64.RawURLEncoding.DecodeString(parts[1])
		if err != nil || !hmac.Equal(signature, sign(b)) {
			return c, usageFailure(400, "invalid_cursor")
		}
		if c.Identity == "" || !usageCursorID.MatchString(c.ID) {
			return c, usageFailure(400, "invalid_cursor")
		}
		return c, nil
	}
	summary := func(ctx context.Context, in store.UsageQuery) (control.UsageSummary, error) {
		readStarted := now().UTC()
		scope, err := store.ResolveUsageQuery(in, readStarted)
		if err != nil {
			return control.UsageSummary{}, usageQueryError(err)
		}
		identity, err := usageQueryIdentity(scope.Query)
		if err != nil {
			return control.UsageSummary{}, err
		}
		aggregate, err := st.ReadUsageSummary(ctx, scope)
		if err != nil {
			if errors.Is(err, store.ErrUsageCacheNotReady) {
				// The read itself never scans history. Name the exact day and
				// let the cache worker verify or rebuild it in the background.
				var notReady *store.UsageDayCacheNotReadyError
				if errors.As(err, &notReady) && cache != nil {
					cache.repairDay(notReady.Day, scope.Query.Time.Timezone)
				}
				return control.UsageSummary{}, usageFailure(409, "usage_cache_not_ready")
			}
			return control.UsageSummary{}, usageFailure(503, "usage_unavailable")
		}
		readFinished := now().UTC()
		meta := usageMetadata(epoch, identity, scope, readStarted, readFinished)
		return usageSummaryFromMeta(meta, aggregate, scope), nil
	}
	query := func(ctx context.Context, in control.UsagePageQuery) (control.UsageRequestPage, error) {
		if in.Limit == 0 {
			in.Limit = 50
		}
		if in.Limit < 1 || in.Limit > 100 {
			return control.UsageRequestPage{}, usageFailure(400, "invalid_request")
		}
		if len(in.Cursor) > 2048 {
			return control.UsageRequestPage{}, usageFailure(400, "invalid_cursor")
		}
		readStarted := now().UTC()
		scope, err := store.ResolveUsageQuery(in.Query, readStarted)
		if err != nil {
			return control.UsageRequestPage{}, usageQueryError(err)
		}
		identity, err := usageQueryIdentity(scope.Query)
		if err != nil {
			return control.UsageRequestPage{}, err
		}
		input := store.UsagePageInput{Scope: scope, Limit: in.Limit}
		if in.Cursor != "" {
			cursor, err := decode(in.Cursor)
			if err != nil {
				return control.UsageRequestPage{}, err
			}
			if cursor.Identity != identity || cursor.UpperMS != scope.ToMS || cursor.TimeMS < scope.FromMS || cursor.TimeMS >= scope.ToMS {
				return control.UsageRequestPage{}, usageFailure(400, "invalid_cursor")
			}
			input.AfterTimeMS = &cursor.TimeMS
			input.AfterID = cursor.ID
		}
		data, err := st.QueryUsageRequests(ctx, input)
		if err != nil {
			return control.UsageRequestPage{}, usageFailure(503, "usage_unavailable")
		}
		readFinished := now().UTC()
		meta := usageMetadata(epoch, identity, scope, readStarted, readFinished)
		page := usagePageFromMeta(meta, data)
		more := data.More
		setCursor := func() error {
			page.NextCursor = nil
			if !more || len(page.Items) == 0 {
				return nil
			}
			last := data.Items[len(page.Items)-1]
			value, err := encode(usageCursor{Epoch: epoch, Identity: identity, UpperMS: scope.ToMS, TimeMS: last.Request.StartedAtMS, ID: last.Request.RequestID})
			if err != nil {
				return err
			}
			page.NextCursor = &value
			return nil
		}
		if err := setCursor(); err != nil {
			return control.UsageRequestPage{}, err
		}
		for {
			blob, err := json.Marshal(page)
			if err != nil {
				return control.UsageRequestPage{}, usageFailure(503, "usage_unavailable")
			}
			if len(blob) <= control.MaxUsageResponseBytes {
				break
			}
			if len(page.Items) <= 1 {
				return control.UsageRequestPage{}, usageFailure(503, "usage_unavailable")
			}
			page.Items = page.Items[:len(page.Items)-1]
			more = true
			if err := setCursor(); err != nil {
				return control.UsageRequestPage{}, err
			}
		}
		return page, nil
	}
	api := control.UsageAPI{Summary: summary, Query: query, Calendar: calendarForControl(st, epoch, now)}
	if len(cacheService) > 0 && cacheService[0] != nil {
		api.Cache = cacheService[0].Cache
	}
	return api, nil
}

func usageQueryError(err error) error {
	var storeError *store.Error
	if errors.As(err, &storeError) && storeError.Code == store.CodeInvalidInput {
		return usageFailure(400, "invalid_request")
	}
	return usageFailure(503, "usage_unavailable")
}

func usageQueryIdentity(query store.UsageQuery) (string, error) {
	raw, err := json.Marshal(query)
	if err != nil {
		return "", usageFailure(503, "usage_unavailable")
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

func usageMetadata(epoch, identity string, scope store.UsageScope, readStarted, readFinished time.Time) control.UsageMeta {
	return control.UsageMeta{
		ServerEpoch:   epoch,
		QueryIdentity: identity,
		ResolvedFrom:  time.UnixMilli(scope.FromMS).UTC().Format(time.RFC3339Nano),
		ResolvedTo:    time.UnixMilli(scope.ToMS).UTC().Format(time.RFC3339Nano),
		Timezone:      scope.Query.Time.Timezone,
		ReadStarted:   readStarted.UTC().Format(time.RFC3339Nano),
		ReadFinished:  readFinished.UTC().Format(time.RFC3339Nano),
		ResolvedQuery: scope.Query,
		Coverage: control.UsageCoverage{
			DetailRetentionHours: 72,
			TerminalCap:          nil,
			HistoryRetentionDays: store.UsageHistoryRetentionDays,
			Live:                 true,
			Completeness:         "unknown",
			Evidence:             usageCoverageUnknownEvidence,
			DetailFromMS:         maxInt64(0, readStarted.UnixMilli()-int64(72*60*60*1000)),
			DetailToMS:           readStarted.UnixMilli(),
		},
	}
}

func usageSummaryFromMeta(meta control.UsageMeta, aggregate store.UsageAggregate, scope store.UsageScope) control.UsageSummary {
	series := aggregate.Series
	if series == nil {
		series = []store.UsageSeries{}
	}
	return control.UsageSummary{
		ServerEpoch: meta.ServerEpoch, QueryIdentity: meta.QueryIdentity,
		ResolvedFrom: meta.ResolvedFrom, ResolvedTo: meta.ResolvedTo, Timezone: meta.Timezone,
		ReadStarted: meta.ReadStarted, ReadFinished: meta.ReadFinished,
		ResolvedQuery: meta.ResolvedQuery, Coverage: meta.Coverage,
		Metrics: aggregate.Metrics, Series: series,
		Providers: usageNonNilRanking(aggregate.Providers),
		Models:    usageNonNilRanking(aggregate.Models),
		Endpoints: usageNonNilRanking(aggregate.Endpoints),
		Approx:    aggregate.Approx,
		Cache: control.UsageCacheInfo{
			Timezone: scope.Query.Time.Timezone, StatsVersion: 1, DataVersion: aggregate.DataVersion,
		},
	}
}

func usagePageFromMeta(meta control.UsageMeta, data store.UsagePage) control.UsageRequestPage {
	items := make([]control.UsageRequestRow, len(data.Items))
	for i, row := range data.Items {
		preview := make([]store.UsageUnitView, min(len(row.MatchingUnits), usageMatchingUnitsPreview))
		copy(preview, row.MatchingUnits)
		items[i] = control.UsageRequestRow{
			Request: routingRequest(row.Request), MatchingUnits: preview, Metrics: row.Metrics,
			LogicalElapsedMS: row.LogicalElapsedMS, LogicalElapsedAvailability: row.LogicalElapsedAvailability,
		}
	}
	return control.UsageRequestPage{
		ServerEpoch: meta.ServerEpoch, QueryIdentity: meta.QueryIdentity,
		ResolvedFrom: meta.ResolvedFrom, ResolvedTo: meta.ResolvedTo, Timezone: meta.Timezone,
		ReadStarted: meta.ReadStarted, ReadFinished: meta.ReadFinished,
		ResolvedQuery: meta.ResolvedQuery, Coverage: meta.Coverage, Items: items,
	}
}

func usageNonNilRanking(ranking store.UsageRanking) store.UsageRanking {
	if ranking.Items == nil {
		ranking.Items = []store.UsageRank{}
	}
	return ranking
}

func maxInt64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}
