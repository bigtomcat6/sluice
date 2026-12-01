package store

import (
	"context"
	"database/sql"
)

// RouteStats contains additive counters, never averaged rates. Merge token and
// generation-time totals before calculating cache hit rate or output speed.
type RouteStats struct {
	EndpointID, ProviderID, ModelID                string
	Requests, UsageCompleteRequests                int64
	PromptTokens, CachedTokens                     int64
	SpeedRequests, SpeedOutputTokens, GenerationMS int64
	// Answer mean-rate totals stay separate from the legacy speed pair so the
	// answer-text metric never reuses a reasoning-inclusive numerator. A zero
	// request count means the totals are absent, not a measured zero rate.
	AnswerSpeedRequests, AnswerSpeedOutputTokens, AnswerGenerationMS int64
}

const maxRouteStats = 200

// Keep the time predicate on the existing started_at_ms index. CASE bounds all
// database-supplied strings before allocation, like the retained-day aggregate.
func routeStatsQuery(source string) string {
	return `WITH dispatch_rows AS (` + source + `), eligible AS (
	SELECT
		CASE WHEN typeof(endpoint_id)='text' AND length(CAST(endpoint_id AS BLOB))<=64 THEN endpoint_id ELSE NULL END AS endpoint,
		CASE WHEN typeof(provider_id)='text' AND length(CAST(provider_id AS BLOB))<=64 THEN provider_id ELSE NULL END AS provider,
		CASE WHEN typeof(model_id)='text' AND length(CAST(model_id AS BLOB))<=64 THEN model_id ELSE NULL END AS model,
		prompt_tokens,cached_tokens,output_tokens,duration_ms,ttft_ms,reasoning_tokens,answer_generation_ms,
		usage_state='complete' AND typeof(prompt_tokens)='integer' AND prompt_tokens>=0
			AND typeof(cached_tokens)='integer' AND cached_tokens>=0
			AND typeof(output_tokens)='integer' AND output_tokens>=0 AS complete,
		status='completed' AND usage_state='complete'
			AND typeof(prompt_tokens)='integer' AND prompt_tokens>=0
			AND typeof(cached_tokens)='integer' AND cached_tokens>=0
			AND typeof(output_tokens)='integer' AND output_tokens>0
			AND typeof(duration_ms)='integer' AND typeof(ttft_ms)='integer'
			AND duration_ms-ttft_ms>=200 AS speed,
		status='completed' AND usage_state='complete'
			AND typeof(prompt_tokens)='integer' AND prompt_tokens>=0
			AND typeof(cached_tokens)='integer' AND cached_tokens>=0
			AND typeof(output_tokens)='integer' AND output_tokens>0
			AND typeof(reasoning_tokens)='integer' AND reasoning_tokens>=0
			AND reasoning_tokens<=output_tokens AND output_tokens-reasoning_tokens>0
			AND typeof(answer_generation_ms)='integer' AND answer_generation_ms>=200
			AS answer_speed,
		CASE WHEN typeof(started_at_ms)='integer' AND started_at_ms>=0
			AND typeof(status)='text' AND status IN ('completed','failed','cancelled','interrupted')
			AND (finished_at_ms IS NULL OR (typeof(finished_at_ms)='integer' AND finished_at_ms>=0))
			AND (duration_ms IS NULL OR (typeof(duration_ms)='integer' AND duration_ms>=0))
			AND (ttft_ms IS NULL OR (typeof(ttft_ms)='integer' AND ttft_ms>=0))
			AND (usage_state IS NULL OR (typeof(usage_state)='text' AND usage_state IN ('complete','partial','missing','invalid')))
			AND (prompt_tokens IS NULL OR (typeof(prompt_tokens)='integer' AND prompt_tokens>=0))
			AND (cached_tokens IS NULL OR (typeof(cached_tokens)='integer' AND cached_tokens>=0))
			AND (output_tokens IS NULL OR (typeof(output_tokens)='integer' AND output_tokens>=0))
			AND (cached_tokens IS NULL OR prompt_tokens IS NULL OR cached_tokens<=prompt_tokens)
			THEN 0 ELSE 1 END AS invalid
	FROM dispatch_rows WHERE started_at_ms>=? AND started_at_ms<=? AND status<>'inflight'
)
SELECT endpoint,provider,model,COUNT(*),
	SUM(CASE WHEN complete THEN 1 ELSE 0 END),
	SUM(CASE WHEN complete THEN prompt_tokens ELSE 0 END),
	SUM(CASE WHEN complete THEN cached_tokens ELSE 0 END),
	SUM(CASE WHEN speed THEN 1 ELSE 0 END),
	SUM(CASE WHEN speed THEN output_tokens ELSE 0 END),
	SUM(CASE WHEN speed THEN duration_ms-ttft_ms ELSE 0 END),
	SUM(CASE WHEN answer_speed THEN 1 ELSE 0 END),
	SUM(CASE WHEN answer_speed THEN output_tokens-reasoning_tokens ELSE 0 END),
	SUM(CASE WHEN answer_speed THEN answer_generation_ms ELSE 0 END),
	MAX(invalid)
FROM eligible GROUP BY endpoint,provider,model ORDER BY endpoint,provider,model LIMIT 201`
}

var routeStatsSQL = routeStatsQuery(dispatchRowsSQL)

func readRouteStats(ctx context.Context, tx *sql.Tx, nowMS int64, d *RoutingSnapshotData) error {
	source, e := dispatchRowsSource(ctx, tx)
	if e != nil {
		return routingAggregateError(e)
	}
	rows, err := tx.QueryContext(ctx, routeStatsQuery(source), nowMS-900_000, nowMS)
	if err != nil {
		return routingAggregateError(err)
	}
	defer rows.Close()
	for rows.Next() {
		var r RouteStats
		var endpoint, provider, model any
		var invalid int64
		if err := rows.Scan(&endpoint, &provider, &model, &r.Requests, &r.UsageCompleteRequests, &r.PromptTokens, &r.CachedTokens, &r.SpeedRequests, &r.SpeedOutputTokens, &r.GenerationMS, &r.AnswerSpeedRequests, &r.AnswerSpeedOutputTokens, &r.AnswerGenerationMS, &invalid); err != nil {
			return routingAggregateError(err)
		}
		if invalid != 0 || !validHotField("endpoint_id", endpoint) || !validHotField("provider_id", provider) || !validHotField("model_id", model) {
			return storeErr(CodeSchemaMalformed, "route aggregate metadata invalid")
		}
		if len(d.RouteStats) == maxRouteStats {
			d.RouteStatsTruncated = true
			continue
		}
		r.EndpointID, r.ProviderID, r.ModelID = endpoint.(string), provider.(string), model.(string)
		d.RouteStats = append(d.RouteStats, r)
	}
	return routingAggregateError(rows.Err())
}

// Logical request counts continue to use request_records. These rows are only
// provider dispatch and usage facts; pre-dispatch failures cost no provider call.
const dispatchRowsSQL = `SELECT endpoint_id,provider_id,model_id,started_at_ms,finished_at_ms,duration_ms,ttft_ms,status,prompt_tokens,cached_tokens,output_tokens,usage_state,reasoning_tokens,answer_generation_ms FROM request_records r WHERE attempt_count=0 AND failover_state='none' AND NOT EXISTS(SELECT 1 FROM request_attempts a WHERE a.request_id=r.request_id)
UNION ALL SELECT r.endpoint_id,a.provider_id,a.model_id,a.started_at_ms,a.finished_at_ms,CASE WHEN a.finished_at_ms>=a.started_at_ms THEN a.finished_at_ms-a.started_at_ms ELSE NULL END,a.ttft_ms,a.status,a.prompt_tokens,a.cached_tokens,a.output_tokens,a.usage_state,a.reasoning_tokens,a.answer_generation_ms FROM request_attempts a JOIN request_records r ON r.request_id=a.request_id`

// Avoid a UNION coroutine and per-row anti-lookup for the common all-legacy
// history. The existence check and aggregate share the same WAL snapshot, so
// concurrent attempts cannot fall between the check and source choice.
func dispatchRowsSource(ctx context.Context, tx *sql.Tx) (string, error) {
	var exists bool
	if e := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM request_attempts)").Scan(&exists); e != nil {
		return "", e
	}
	if exists {
		return dispatchRowsSQL, nil
	}
	return `SELECT endpoint_id,provider_id,model_id,started_at_ms,finished_at_ms,duration_ms,ttft_ms,status,prompt_tokens,cached_tokens,output_tokens,usage_state,reasoning_tokens,answer_generation_ms FROM request_records WHERE attempt_count=0 AND failover_state='none'`, nil
}
