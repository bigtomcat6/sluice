-- Preserve all legacy metadata while adding the public model identity. Rebuild
-- under final table names, as in 002, so authored-DDL validation remains exact.
-- Only legacy rows receive the backfill; new admissions must supply model_id.

-- stage: bindings_rebuild
ALTER TABLE session_bindings RENAME TO session_bindings_old;
CREATE TABLE session_bindings (
    session_hash TEXT NOT NULL CHECK(typeof(session_hash)='text' AND length(CAST(session_hash AS BLOB))=64 AND session_hash NOT GLOB '*[^0-9a-f]*' AND instr(session_hash,char(0))=0),
    endpoint_id TEXT NOT NULL CHECK(typeof(endpoint_id)='text' AND length(CAST(endpoint_id AS BLOB)) BETWEEN 1 AND 64 AND endpoint_id GLOB '[a-z0-9]*' AND endpoint_id NOT GLOB '*[^a-z0-9._-]*' AND instr(endpoint_id,char(0))=0),
    provider_id TEXT NOT NULL CHECK(typeof(provider_id)='text' AND length(CAST(provider_id AS BLOB)) BETWEEN 1 AND 64 AND provider_id GLOB '[a-z0-9]*' AND provider_id NOT GLOB '*[^a-z0-9._-]*' AND instr(provider_id,char(0))=0),
    created_at_ms INTEGER NOT NULL CHECK(typeof(created_at_ms)='integer' AND created_at_ms>=0),
    last_activity_at_ms INTEGER NOT NULL CHECK(typeof(last_activity_at_ms)='integer' AND last_activity_at_ms>=0),
    model_id TEXT NOT NULL CHECK(typeof(model_id)='text' AND length(CAST(model_id AS BLOB)) BETWEEN 1 AND 64 AND model_id GLOB '[a-z0-9]*' AND model_id NOT GLOB '*[^a-z0-9._-]*' AND instr(model_id,char(0))=0),
    PRIMARY KEY (session_hash, endpoint_id)
);

-- stage: bindings_copy
INSERT INTO session_bindings (session_hash,endpoint_id,provider_id,created_at_ms,last_activity_at_ms,model_id) SELECT session_hash,endpoint_id,provider_id,created_at_ms,last_activity_at_ms,'deepseek-v4.1-flash' FROM session_bindings_old;
DROP TABLE session_bindings_old;

-- stage: rebuild
ALTER TABLE request_records RENAME TO request_records_old;
CREATE TABLE request_records (
    request_id TEXT NOT NULL PRIMARY KEY CHECK(typeof(request_id)='text' AND length(CAST(request_id AS BLOB))=32 AND request_id NOT GLOB '*[^0-9a-f]*' AND instr(request_id,char(0))=0),
    session_hash TEXT NOT NULL CHECK(typeof(session_hash)='text' AND length(CAST(session_hash AS BLOB))=64 AND session_hash NOT GLOB '*[^0-9a-f]*' AND instr(session_hash,char(0))=0),
    endpoint_id TEXT NOT NULL CHECK(typeof(endpoint_id)='text' AND length(CAST(endpoint_id AS BLOB)) BETWEEN 1 AND 64 AND endpoint_id GLOB '[a-z0-9]*' AND endpoint_id NOT GLOB '*[^a-z0-9._-]*' AND instr(endpoint_id,char(0))=0),
    provider_id TEXT NOT NULL CHECK(typeof(provider_id)='text' AND length(CAST(provider_id AS BLOB)) BETWEEN 1 AND 64 AND provider_id GLOB '[a-z0-9]*' AND provider_id NOT GLOB '*[^a-z0-9._-]*' AND instr(provider_id,char(0))=0),
    upstream_model TEXT NOT NULL CHECK(typeof(upstream_model)='text' AND length(CAST(upstream_model AS BLOB)) BETWEEN 1 AND 256 AND upstream_model NOT GLOB '*[^ -~]*' AND instr(upstream_model,char(0))=0),
    config_revision TEXT NOT NULL CHECK(typeof(config_revision)='text' AND length(CAST(config_revision AS BLOB))=64 AND config_revision NOT GLOB '*[^0-9a-f]*' AND instr(config_revision,char(0))=0),
    turn_kind TEXT NOT NULL CHECK(typeof(turn_kind)='text' AND turn_kind IN ('new_turn','continuation')),
    decision TEXT NOT NULL CHECK(typeof(decision)='text' AND decision IN ('new_session','same_provider','follow_selection','turn_continuation','forced_switch','follow_after_failure','cache_expired')),
    selection_generation INTEGER NOT NULL CHECK(typeof(selection_generation)='integer' AND selection_generation>=1),
    started_at_ms INTEGER NOT NULL CHECK(typeof(started_at_ms)='integer' AND started_at_ms>=0),
    dispatch_at_ms INTEGER CHECK(dispatch_at_ms IS NULL OR (typeof(dispatch_at_ms)='integer' AND dispatch_at_ms>=0)),
    first_byte_at_ms INTEGER CHECK(first_byte_at_ms IS NULL OR (typeof(first_byte_at_ms)='integer' AND first_byte_at_ms>=0)),
    finished_at_ms INTEGER CHECK(finished_at_ms IS NULL OR (typeof(finished_at_ms)='integer' AND finished_at_ms>=0)),
    recovered_at_ms INTEGER CHECK(recovered_at_ms IS NULL OR (typeof(recovered_at_ms)='integer' AND recovered_at_ms>=0)),
    duration_ms INTEGER CHECK(duration_ms IS NULL OR (typeof(duration_ms)='integer' AND duration_ms>=0)),
    ttft_ms INTEGER CHECK(ttft_ms IS NULL OR (typeof(ttft_ms)='integer' AND ttft_ms>=0)),
    status TEXT NOT NULL CHECK(typeof(status)='text' AND status IN ('inflight','completed','failed','cancelled','interrupted')),
    upstream_status INTEGER CHECK(upstream_status IS NULL OR (typeof(upstream_status)='integer' AND upstream_status>=0)),
    error_code TEXT CHECK(error_code IS NULL OR (typeof(error_code)='text' AND length(CAST(error_code AS BLOB)) BETWEEN 1 AND 64 AND error_code NOT GLOB '*[^a-z0-9_]*' AND instr(error_code,char(0))=0)),
    downstream_commit_state TEXT NOT NULL CHECK(typeof(downstream_commit_state)='text' AND downstream_commit_state IN ('no','yes','unknown')),
    prompt_tokens INTEGER CHECK(prompt_tokens IS NULL OR (typeof(prompt_tokens)='integer' AND prompt_tokens>=0)),
    cached_tokens INTEGER CHECK(cached_tokens IS NULL OR (typeof(cached_tokens)='integer' AND cached_tokens>=0)),
    output_tokens INTEGER CHECK(output_tokens IS NULL OR (typeof(output_tokens)='integer' AND output_tokens>=0)),
    usage_state TEXT CHECK(usage_state IS NULL OR (typeof(usage_state)='text' AND usage_state IN ('complete','partial','missing','invalid'))),
    model_id TEXT NOT NULL CHECK(typeof(model_id)='text' AND length(CAST(model_id AS BLOB)) BETWEEN 1 AND 64 AND model_id GLOB '[a-z0-9]*' AND model_id NOT GLOB '*[^a-z0-9._-]*' AND instr(model_id,char(0))=0),
    CHECK(cached_tokens IS NULL OR prompt_tokens IS NULL OR cached_tokens<=prompt_tokens)
);

-- stage: copy
INSERT INTO request_records (request_id,session_hash,endpoint_id,provider_id,upstream_model,config_revision,turn_kind,decision,selection_generation,started_at_ms,dispatch_at_ms,first_byte_at_ms,finished_at_ms,recovered_at_ms,duration_ms,ttft_ms,status,upstream_status,error_code,downstream_commit_state,prompt_tokens,cached_tokens,output_tokens,usage_state,model_id) SELECT request_id,session_hash,endpoint_id,provider_id,upstream_model,config_revision,turn_kind,decision,selection_generation,started_at_ms,dispatch_at_ms,first_byte_at_ms,finished_at_ms,recovered_at_ms,duration_ms,ttft_ms,status,upstream_status,error_code,downstream_commit_state,prompt_tokens,cached_tokens,output_tokens,usage_state,'deepseek-v4.1-flash' FROM request_records_old;
DROP TABLE request_records_old;

-- stage: index
CREATE INDEX idx_request_records_finished_at ON request_records (finished_at_ms);
CREATE INDEX idx_request_records_started_at ON request_records (started_at_ms);
CREATE INDEX idx_request_records_session_endpoint ON request_records (session_hash, endpoint_id);
CREATE INDEX idx_request_records_provider_started ON request_records (provider_id, started_at_ms);
CREATE INDEX idx_session_bindings_last_activity ON session_bindings (last_activity_at_ms);
