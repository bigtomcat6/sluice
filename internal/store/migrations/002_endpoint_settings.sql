-- Migration 002 (M1 frozen): entry settings plus a compatible request_records
-- rebuild that extends the decision CHECK with follow_after_failure. The 001
-- bytes and checksum stay immutable; this is the single additional migration and
-- is frozen before the View work. No 003, no drop-and-recreate database, no
-- writable_schema / ignore / REPLACE and no disabled constraints.
--
-- The rebuilt table is authored under its final name and the original table is
-- renamed aside first, so the stored sqlite_master text equals the authored
-- statement exactly. Every original value, NULL, primary key and the four
-- request indexes are preserved; other old tables are untouched.

-- stage: settings
CREATE TABLE endpoint_settings (
    endpoint_id TEXT NOT NULL PRIMARY KEY CHECK(typeof(endpoint_id)='text' AND length(CAST(endpoint_id AS BLOB)) BETWEEN 1 AND 64 AND endpoint_id GLOB '[a-z0-9]*' AND endpoint_id NOT GLOB '*[^a-z0-9._-]*' AND instr(endpoint_id,char(0))=0),
    hundred_k INTEGER CHECK(hundred_k IS NULL OR (typeof(hundred_k)='integer' AND hundred_k BETWEEN 1 AND 10)),
    last_written_hash TEXT CHECK(last_written_hash IS NULL OR (typeof(last_written_hash)='text' AND length(CAST(last_written_hash AS BLOB))=64 AND last_written_hash NOT GLOB '*[^0-9a-f]*' AND instr(last_written_hash,char(0))=0))
);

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
    decision TEXT NOT NULL CHECK(typeof(decision)='text' AND decision IN ('new_session','same_provider','follow_selection','turn_continuation','forced_switch','follow_after_failure')),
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
    CHECK(cached_tokens IS NULL OR prompt_tokens IS NULL OR cached_tokens<=prompt_tokens)
);

-- stage: copy
INSERT INTO request_records (request_id,session_hash,endpoint_id,provider_id,upstream_model,config_revision,turn_kind,decision,selection_generation,started_at_ms,dispatch_at_ms,first_byte_at_ms,finished_at_ms,recovered_at_ms,duration_ms,ttft_ms,status,upstream_status,error_code,downstream_commit_state,prompt_tokens,cached_tokens,output_tokens,usage_state) SELECT request_id,session_hash,endpoint_id,provider_id,upstream_model,config_revision,turn_kind,decision,selection_generation,started_at_ms,dispatch_at_ms,first_byte_at_ms,finished_at_ms,recovered_at_ms,duration_ms,ttft_ms,status,upstream_status,error_code,downstream_commit_state,prompt_tokens,cached_tokens,output_tokens,usage_state FROM request_records_old;
DROP TABLE request_records_old;

-- stage: index
CREATE INDEX idx_request_records_finished_at ON request_records (finished_at_ms);
CREATE INDEX idx_request_records_started_at ON request_records (started_at_ms);
CREATE INDEX idx_request_records_session_endpoint ON request_records (session_hash, endpoint_id);
CREATE INDEX idx_request_records_provider_started ON request_records (provider_id, started_at_ms);
