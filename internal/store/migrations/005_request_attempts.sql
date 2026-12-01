-- Add columns in place: existing decision foreign keys keep their parent.
-- stage: binding_head
ALTER TABLE session_bindings ADD COLUMN head_request_id TEXT CHECK(head_request_id IS NULL OR (typeof(head_request_id)='text' AND length(CAST(head_request_id AS BLOB))=32 AND head_request_id NOT GLOB '*[^0-9a-f]*' AND instr(head_request_id,char(0))=0));

-- stage: logical_outcome
ALTER TABLE request_records ADD COLUMN effective_provider TEXT CHECK(effective_provider IS NULL OR (typeof(effective_provider)='text' AND length(CAST(effective_provider AS BLOB)) BETWEEN 1 AND 64 AND effective_provider GLOB '[a-z0-9]*' AND effective_provider NOT GLOB '*[^a-z0-9._-]*' AND instr(effective_provider,char(0))=0));
ALTER TABLE request_records ADD COLUMN effective_upstream TEXT CHECK(effective_upstream IS NULL OR (typeof(effective_upstream)='text' AND length(CAST(effective_upstream AS BLOB)) BETWEEN 1 AND 256 AND effective_upstream NOT GLOB '*[^ -~]*' AND instr(effective_upstream,char(0))=0));
ALTER TABLE request_records ADD COLUMN attempt_count INTEGER NOT NULL DEFAULT 0 CHECK(typeof(attempt_count)='integer' AND attempt_count BETWEEN 0 AND 2);
ALTER TABLE request_records ADD COLUMN failover_state TEXT NOT NULL DEFAULT 'none' CHECK(typeof(failover_state)='text' AND failover_state IN ('none','attempting','not_needed','used','failed','all_cooling'));
ALTER TABLE request_records ADD COLUMN finalization_hash TEXT CHECK(finalization_hash IS NULL OR (typeof(finalization_hash)='text' AND length(CAST(finalization_hash AS BLOB))=64 AND finalization_hash NOT GLOB '*[^0-9a-f]*' AND instr(finalization_hash,char(0))=0));
ALTER TABLE request_records ADD COLUMN failover_skips TEXT NOT NULL DEFAULT '[]' CHECK(typeof(failover_skips)='text' AND length(CAST(failover_skips AS BLOB))<=2048 AND json_valid(failover_skips) AND json_type(failover_skips)='array' AND json_array_length(failover_skips)<=4);

ALTER TABLE request_records ADD COLUMN active_provider TEXT CHECK(active_provider IS NULL OR (typeof(active_provider)='text' AND length(CAST(active_provider AS BLOB)) BETWEEN 1 AND 64 AND active_provider GLOB '[a-z0-9]*' AND active_provider NOT GLOB '*[^a-z0-9._-]*' AND instr(active_provider,char(0))=0));

-- stage: attempts_table
CREATE TABLE request_attempts (
    request_id TEXT NOT NULL CHECK(typeof(request_id)='text' AND length(CAST(request_id AS BLOB))=32 AND request_id NOT GLOB '*[^0-9a-f]*' AND instr(request_id,char(0))=0),
    attempt_no INTEGER NOT NULL CHECK(typeof(attempt_no)='integer' AND attempt_no IN (1,2)),
    provider_id TEXT NOT NULL CHECK(typeof(provider_id)='text' AND length(CAST(provider_id AS BLOB)) BETWEEN 1 AND 64 AND provider_id GLOB '[a-z0-9]*' AND provider_id NOT GLOB '*[^a-z0-9._-]*' AND instr(provider_id,char(0))=0),
    model_id TEXT NOT NULL CHECK(typeof(model_id)='text' AND length(CAST(model_id AS BLOB)) BETWEEN 1 AND 64 AND model_id GLOB '[a-z0-9]*' AND model_id NOT GLOB '*[^a-z0-9._-]*' AND instr(model_id,char(0))=0),
    upstream_model TEXT NOT NULL CHECK(typeof(upstream_model)='text' AND length(CAST(upstream_model AS BLOB)) BETWEEN 1 AND 256 AND upstream_model NOT GLOB '*[^ -~]*' AND instr(upstream_model,char(0))=0),
    config_revision TEXT NOT NULL CHECK(typeof(config_revision)='text' AND length(CAST(config_revision AS BLOB))=64 AND config_revision NOT GLOB '*[^0-9a-f]*' AND instr(config_revision,char(0))=0),
    reason TEXT NOT NULL CHECK(typeof(reason)='text' AND reason IN ('initial','cooling_skip','retryable_http')),
    started_at_ms INTEGER NOT NULL CHECK(typeof(started_at_ms)='integer' AND started_at_ms>=0),
    finished_at_ms INTEGER CHECK(finished_at_ms IS NULL OR (typeof(finished_at_ms)='integer' AND finished_at_ms>=0)),
    recovered_at_ms INTEGER CHECK(recovered_at_ms IS NULL OR (typeof(recovered_at_ms)='integer' AND recovered_at_ms>=0)),
    ttft_ms INTEGER CHECK(ttft_ms IS NULL OR (typeof(ttft_ms)='integer' AND ttft_ms>=0)),
    upstream_status INTEGER CHECK(upstream_status IS NULL OR (typeof(upstream_status)='integer' AND upstream_status>=0)),
    status TEXT NOT NULL CHECK(typeof(status)='text' AND status IN ('inflight','completed','failed','cancelled','interrupted')),
    error_code TEXT CHECK(error_code IS NULL OR (typeof(error_code)='text' AND length(CAST(error_code AS BLOB)) BETWEEN 1 AND 64 AND error_code NOT GLOB '*[^a-z0-9_]*' AND instr(error_code,char(0))=0)),
    downstream_commit_state TEXT NOT NULL CHECK(typeof(downstream_commit_state)='text' AND downstream_commit_state IN ('no','yes','unknown')),
    prompt_tokens INTEGER CHECK(prompt_tokens IS NULL OR (typeof(prompt_tokens)='integer' AND prompt_tokens>=0)),
    cached_tokens INTEGER CHECK(cached_tokens IS NULL OR (typeof(cached_tokens)='integer' AND cached_tokens>=0)),
    output_tokens INTEGER CHECK(output_tokens IS NULL OR (typeof(output_tokens)='integer' AND output_tokens>=0)),
    usage_state TEXT CHECK(usage_state IS NULL OR (typeof(usage_state)='text' AND usage_state IN ('complete','partial','missing','invalid'))),
    PRIMARY KEY(request_id,attempt_no),
    FOREIGN KEY(request_id) REFERENCES request_records(request_id) ON DELETE CASCADE,
    CHECK(cached_tokens IS NULL OR prompt_tokens IS NULL OR cached_tokens<=prompt_tokens)
);

-- stage: attempts_indexes
CREATE INDEX idx_request_attempts_provider_started ON request_attempts(provider_id,started_at_ms DESC,request_id,attempt_no);

CREATE INDEX idx_request_attempts_started_at ON request_attempts(started_at_ms DESC,request_id,attempt_no);
