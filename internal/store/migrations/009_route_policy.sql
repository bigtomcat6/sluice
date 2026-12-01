-- Route policy migration: route pins table, widened attempt bounds, rebuilt
-- request_attempts with attempt_no 1..4. request_records is never dropped or
-- renamed: three child tables reference it, so both widened columns are
-- replaced in place through the add/copy/drop/re-add cycle.
-- stage: pins_table
CREATE TABLE route_pins (
    endpoint_id TEXT NOT NULL PRIMARY KEY CHECK(typeof(endpoint_id)='text' AND length(CAST(endpoint_id AS BLOB)) BETWEEN 1 AND 64 AND endpoint_id GLOB '[a-z0-9]*' AND endpoint_id NOT GLOB '*[^a-z0-9._-]*' AND instr(endpoint_id,char(0))=0),
    provider_id TEXT NOT NULL CHECK(typeof(provider_id)='text' AND length(CAST(provider_id AS BLOB)) BETWEEN 1 AND 64 AND provider_id GLOB '[a-z0-9]*' AND provider_id NOT GLOB '*[^a-z0-9._-]*' AND instr(provider_id,char(0))=0),
    pinned_at_ms INTEGER NOT NULL CHECK(typeof(pinned_at_ms)='integer' AND pinned_at_ms>=0),
    expires_at_ms INTEGER CHECK(expires_at_ms IS NULL OR (typeof(expires_at_ms)='integer' AND expires_at_ms>=0)),
    CHECK(expires_at_ms IS NULL OR expires_at_ms > pinned_at_ms)
);

-- stage: records_attempt_count
ALTER TABLE request_records ADD COLUMN attempt_count_v9_old INTEGER;
UPDATE request_records SET attempt_count_v9_old = attempt_count;
ALTER TABLE request_records DROP COLUMN attempt_count;
ALTER TABLE request_records ADD COLUMN attempt_count INTEGER NOT NULL DEFAULT 0 CHECK(typeof(attempt_count)='integer' AND attempt_count BETWEEN 0 AND 4);
UPDATE request_records SET attempt_count = attempt_count_v9_old;
ALTER TABLE request_records DROP COLUMN attempt_count_v9_old;

-- stage: records_failover_skips
ALTER TABLE request_records ADD COLUMN failover_skips_v9_old TEXT;
UPDATE request_records SET failover_skips_v9_old = failover_skips;
ALTER TABLE request_records DROP COLUMN failover_skips;
ALTER TABLE request_records ADD COLUMN failover_skips TEXT NOT NULL DEFAULT '[]' CHECK(typeof(failover_skips)='text' AND length(CAST(failover_skips AS BLOB))<=4096 AND json_valid(failover_skips) AND json_type(failover_skips)='array' AND json_array_length(failover_skips)<=16);
UPDATE request_records SET failover_skips = failover_skips_v9_old;
ALTER TABLE request_records DROP COLUMN failover_skips_v9_old;

-- stage: attempts_rebuild
CREATE TABLE request_attempts_v9 (
    request_id TEXT NOT NULL CHECK(typeof(request_id)='text' AND length(CAST(request_id AS BLOB))=32 AND request_id NOT GLOB '*[^0-9a-f]*' AND instr(request_id,char(0))=0),
    attempt_no INTEGER NOT NULL CHECK(typeof(attempt_no)='integer' AND attempt_no BETWEEN 1 AND 4),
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
    dispatch_started INTEGER CHECK(dispatch_started IS NULL OR (typeof(dispatch_started)='integer' AND dispatch_started IN (0,1))),
    response_model TEXT CHECK(response_model IS NULL OR (typeof(response_model)='text' AND length(CAST(response_model AS BLOB))<=4096)),
    PRIMARY KEY(request_id,attempt_no),
    FOREIGN KEY(request_id) REFERENCES request_records(request_id) ON DELETE CASCADE,
    CHECK(cached_tokens IS NULL OR prompt_tokens IS NULL OR cached_tokens<=prompt_tokens)
);
INSERT INTO request_attempts_v9(request_id,attempt_no,provider_id,model_id,upstream_model,config_revision,reason,started_at_ms,finished_at_ms,recovered_at_ms,ttft_ms,upstream_status,status,error_code,downstream_commit_state,prompt_tokens,cached_tokens,output_tokens,usage_state,dispatch_started,response_model)
SELECT request_id,attempt_no,provider_id,model_id,upstream_model,config_revision,reason,started_at_ms,finished_at_ms,recovered_at_ms,ttft_ms,upstream_status,status,error_code,downstream_commit_state,prompt_tokens,cached_tokens,output_tokens,usage_state,dispatch_started,response_model FROM request_attempts;
DROP TABLE request_attempts;
ALTER TABLE request_attempts_v9 RENAME TO request_attempts;

-- stage: attempts_indexes
CREATE INDEX idx_request_attempts_provider_started ON request_attempts(provider_id,started_at_ms DESC,request_id,attempt_no);

CREATE INDEX idx_request_attempts_started_at ON request_attempts(started_at_ms DESC,request_id,attempt_no);
