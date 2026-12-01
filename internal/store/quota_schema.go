package store

import "context"

func quotaMalformed() error {
	return storeErr(CodeSchemaMalformed, "quota sample row invalid")
}

// validateQuotaRelations is the row-level half of the version-16 surface. The
// generic hot projection cannot describe BLOB fingerprints, nullable window
// observations or the random sampling key, so these set-based checks protect the
// relationships that keep intervals, dedupe and exactly-once attribution sound.
func validateQuotaRelations(ctx context.Context, q schemaQueryer) error {
	checks := []string{
		`SELECT 1 WHERE (SELECT COUNT(*) FROM quota_sampling_meta)>1`,
		`SELECT 1 FROM quota_sampling_meta WHERE singleton<>1 OR typeof(hmac_key)<>'blob' OR length(hmac_key)<>32 LIMIT 1`,
		`SELECT 1 FROM quota_sequences WHERE sequence_id<=0
		   OR typeof(provider_id)<>'text' OR length(CAST(provider_id AS BLOB)) NOT BETWEEN 1 AND 64
		   OR provider_id NOT GLOB '[a-z0-9]*' OR provider_id GLOB '*[^a-z0-9._-]*' OR instr(provider_id,char(0))<>0
		   OR typeof(fingerprint)<>'blob' OR length(fingerprint)<>32
		   OR typeof(incarnation)<>'integer' OR incarnation<1
		   OR typeof(current)<>'integer' OR current NOT IN (0,1)
		   OR typeof(opened_at_ms)<>'integer' OR opened_at_ms<0
		   OR (last_read_ms IS NOT NULL AND (typeof(last_read_ms)<>'integer' OR last_read_ms<0)) LIMIT 1`,
		`SELECT 1 FROM (SELECT provider_id FROM quota_sequences WHERE current=1 GROUP BY provider_id HAVING COUNT(*)>1) LIMIT 1`,
		`SELECT 1 FROM quota_sequences q
		 WHERE (q.last_read_ms IS NULL)<>(NOT EXISTS(SELECT 1 FROM quota_reads r WHERE r.sequence_id=q.sequence_id))
		    OR (q.last_read_ms IS NOT NULL AND q.last_read_ms<(SELECT MAX(r.checked_at_ms) FROM quota_reads r WHERE r.sequence_id=q.sequence_id)) LIMIT 1`,
		`SELECT 1 FROM quota_reads r LEFT JOIN quota_sequences s ON s.sequence_id=r.sequence_id
		 WHERE s.sequence_id IS NULL OR typeof(r.provider_id)<>'text' OR length(CAST(r.provider_id AS BLOB)) NOT BETWEEN 1 AND 64
		   OR r.provider_id NOT GLOB '[a-z0-9]*' OR r.provider_id GLOB '*[^a-z0-9._-]*' OR instr(r.provider_id,char(0))<>0
		   OR r.provider_id<>s.provider_id
		   OR r.read_id<=0 OR typeof(r.checked_at_ms)<>'integer' OR r.checked_at_ms<0
		   OR typeof(r.status)<>'text' OR r.status NOT IN ('ready','partial')
		   OR typeof(r.vendor)<>'text' OR length(CAST(r.vendor AS BLOB))>64 OR instr(r.vendor,char(0))<>0
		   OR typeof(r.config_revision)<>'text' OR length(CAST(r.config_revision AS BLOB))>128 OR instr(r.config_revision,char(0))<>0
		   OR typeof(r.binding_revision)<>'text' OR length(CAST(r.binding_revision AS BLOB))>128 OR instr(r.binding_revision,char(0))<>0
		   OR (r.interval_from_ms IS NOT NULL AND (typeof(r.interval_from_ms)<>'integer' OR r.interval_from_ms<0 OR r.interval_from_ms>=r.checked_at_ms))
		   OR typeof(r.interval_incomplete)<>'integer' OR r.interval_incomplete NOT IN (0,1) LIMIT 1`,
		`SELECT 1 FROM quota_read_windows w LEFT JOIN quota_reads r ON r.read_id=w.read_id
		 WHERE r.read_id IS NULL OR typeof(w.window_id)<>'text' OR length(CAST(w.window_id AS BLOB)) NOT BETWEEN 1 AND 128
		   OR instr(w.window_id,char(0))<>0 OR typeof(w.changed)<>'integer' OR w.changed NOT IN (0,1)
		   OR (w.changed=1)<>(EXISTS(SELECT 1 FROM quota_window_changes c WHERE c.read_id=w.read_id AND c.window_id=w.window_id)) LIMIT 1`,
		`SELECT 1 FROM quota_window_state s LEFT JOIN quota_sequences q ON q.sequence_id=s.sequence_id
		 WHERE q.sequence_id IS NULL OR typeof(s.window_id)<>'text' OR length(CAST(s.window_id AS BLOB)) NOT BETWEEN 1 AND 128
		   OR instr(s.window_id,char(0))<>0 OR typeof(s.unit)<>'text' OR length(CAST(s.unit AS BLOB))>64 OR instr(s.unit,char(0))<>0
		   OR (s.used IS NOT NULL AND typeof(s.used) NOT IN ('integer','real'))
		   OR (s.window_limit IS NOT NULL AND typeof(s.window_limit) NOT IN ('integer','real'))
		   OR (s.remaining IS NOT NULL AND typeof(s.remaining) NOT IN ('integer','real'))
		   OR (s.used_percent IS NOT NULL AND typeof(s.used_percent) NOT IN ('integer','real'))
		   OR (s.limited IS NOT NULL AND (typeof(s.limited)<>'integer' OR s.limited NOT IN (0,1)))
		   OR (s.currency IS NOT NULL AND (typeof(s.currency)<>'text' OR length(CAST(s.currency AS BLOB))>8 OR instr(s.currency,char(0))<>0))
		   OR typeof(s.last_checked_at_ms)<>'integer' OR s.last_checked_at_ms<0 LIMIT 1`,
		`SELECT 1 FROM quota_window_changes c LEFT JOIN quota_reads r ON r.read_id=c.read_id
		 WHERE r.read_id IS NULL OR typeof(c.sequence_id)<>'integer' OR c.sequence_id<>r.sequence_id
		   OR typeof(c.window_id)<>'text' OR length(CAST(c.window_id AS BLOB)) NOT BETWEEN 1 AND 128 OR instr(c.window_id,char(0))<>0
		   OR typeof(c.unit)<>'text' OR length(CAST(c.unit AS BLOB))>64 OR instr(c.unit,char(0))<>0
		   OR (c.used IS NOT NULL AND typeof(c.used) NOT IN ('integer','real'))
		   OR (c.window_limit IS NOT NULL AND typeof(c.window_limit) NOT IN ('integer','real'))
		   OR (c.remaining IS NOT NULL AND typeof(c.remaining) NOT IN ('integer','real'))
		   OR (c.used_percent IS NOT NULL AND typeof(c.used_percent) NOT IN ('integer','real'))
		   OR (c.limited IS NOT NULL AND (typeof(c.limited)<>'integer' OR c.limited NOT IN (0,1)))
		   OR (c.currency IS NOT NULL AND (typeof(c.currency)<>'text' OR length(CAST(c.currency AS BLOB))>8 OR instr(c.currency,char(0))<>0))
		   OR NOT EXISTS (SELECT 1 FROM quota_read_windows w WHERE w.read_id=c.read_id AND w.window_id=c.window_id) LIMIT 1`,
		`SELECT 1 FROM quota_usage_deltas d LEFT JOIN quota_reads r ON r.read_id=d.read_id
		 WHERE r.read_id IS NULL OR typeof(d.sequence_id)<>'integer' OR d.sequence_id<>r.sequence_id
		   OR typeof(d.model_id)<>'text' OR length(CAST(d.model_id AS BLOB)) NOT BETWEEN 1 AND 64
		   OR d.model_id NOT GLOB '[a-z0-9]*' OR d.model_id GLOB '*[^a-z0-9._-]*' OR instr(d.model_id,char(0))<>0
		   OR typeof(d.upstream_model)<>'text' OR length(CAST(d.upstream_model AS BLOB)) NOT BETWEEN 1 AND 256
		   OR d.upstream_model GLOB '*[^ -~]*' OR instr(d.upstream_model,char(0))<>0
		   OR typeof(d.bucket_start_ms)<>'integer' OR d.bucket_start_ms<0 OR d.bucket_start_ms%1800000<>0
		   OR typeof(d.requests)<>'integer' OR d.requests<1
		   OR (d.prompt_tokens IS NOT NULL AND (typeof(d.prompt_tokens)<>'integer' OR d.prompt_tokens<0))
		   OR (d.cached_tokens IS NOT NULL AND (typeof(d.cached_tokens)<>'integer' OR d.cached_tokens<0))
		   OR (d.output_tokens IS NOT NULL AND (typeof(d.output_tokens)<>'integer' OR d.output_tokens<0))
		   OR typeof(d.cached_unknown_requests)<>'integer' OR d.cached_unknown_requests<0 OR d.cached_unknown_requests>d.requests
		   OR typeof(d.incomplete_usage_requests)<>'integer' OR d.incomplete_usage_requests<0 OR d.incomplete_usage_requests>d.requests
		   OR typeof(d.failed_requests)<>'integer' OR d.failed_requests<0 OR d.failed_requests>d.requests LIMIT 1`,
		`SELECT 1 FROM quota_attempt_attributions a
		 LEFT JOIN quota_reads r ON r.read_id=a.read_id
		 LEFT JOIN request_attempts x ON x.request_id=a.request_id AND x.attempt_no=a.attempt_no
		 WHERE r.read_id IS NULL OR x.request_id IS NULL OR typeof(a.sequence_id)<>'integer' OR r.sequence_id<>a.sequence_id OR x.quota_sequence_id IS NULL OR x.quota_sequence_id<>a.sequence_id
		   OR typeof(a.request_id)<>'text' OR length(CAST(a.request_id AS BLOB))<>32 OR a.request_id GLOB '*[^0-9a-f]*' OR instr(a.request_id,char(0))<>0
		   OR typeof(a.attempt_no)<>'integer' OR a.attempt_no NOT BETWEEN 1 AND 1041
		   OR typeof(a.terminal_ms)<>'integer' OR a.terminal_ms<0
		   OR r.interval_from_ms IS NULL OR r.interval_from_ms>=a.terminal_ms OR r.checked_at_ms<a.terminal_ms LIMIT 1`,
	}
	for _, query := range checks {
		rows, err := q.QueryContext(ctx, query)
		if err != nil {
			return quotaMalformed()
		}
		bad := rows.Next()
		err = rows.Err()
		rows.Close()
		if bad || err != nil {
			return quotaMalformed()
		}
	}
	return nil
}
