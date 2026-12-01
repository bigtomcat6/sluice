-- Migration 015: widen recorded attempt evidence to the frozen unlimited
-- plan (1 outside-plan start + 16 root candidates + 64 groups x 16 children).
-- The scalar bounds move from 4/1024 to 1041/141577; request_allocations keeps
-- its 64 KiB base record and gains one overflow row per attempt above the
-- legacy fourth send. Migrations 001-014 stay byte-identical.
--
-- request_records is never dropped or renamed: request_attempts, decisions,
-- allocations and calendar request days reference it, so attempt_count is
-- replaced in place through the add/copy/drop/re-add cycle. The copy UPDATE
-- must not invalidate the UTC revision of every existing request, so the
-- generic update trigger is removed for the rewrite and restored verbatim.
-- stage: records_triggers_drop
DROP TRIGGER usage_revision_request_update;

-- stage: records_attempt_count
ALTER TABLE request_records ADD COLUMN attempt_count_v15_old INTEGER;
UPDATE request_records SET attempt_count_v15_old = attempt_count;
ALTER TABLE request_records DROP COLUMN attempt_count;
ALTER TABLE request_records ADD COLUMN attempt_count INTEGER NOT NULL DEFAULT 0 CHECK(typeof(attempt_count)='integer' AND attempt_count BETWEEN 0 AND 1041);
UPDATE request_records SET attempt_count = attempt_count_v15_old;
ALTER TABLE request_records DROP COLUMN attempt_count_v15_old;

-- stage: records_triggers_restore
CREATE TRIGGER usage_revision_request_update AFTER UPDATE ON request_records
BEGIN
  INSERT INTO usage_source_versions(bucket_start_ms,revision)
  VALUES((OLD.started_at_ms/1800000)*1800000,1)
  ON CONFLICT(bucket_start_ms) DO UPDATE SET revision=usage_source_versions.revision+1;
END;

-- request_attempts is a child table, so the rename-aside rebuild keeps every
-- foreign key and row while widening attempt_no. The dropped table also drops
-- the three UTC attempt-revision triggers, which are recreated below.
-- stage: attempts_table
CREATE TABLE request_attempts_v15 (
    request_id TEXT NOT NULL CHECK(typeof(request_id)='text' AND length(CAST(request_id AS BLOB))=32 AND request_id NOT GLOB '*[^0-9a-f]*' AND instr(request_id,char(0))=0),
    attempt_no INTEGER NOT NULL CHECK(typeof(attempt_no)='integer' AND attempt_no BETWEEN 1 AND 1041),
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
    response_model TEXT CHECK(response_model IS NULL OR (typeof(response_model)='text' AND length(CAST(response_model AS BLOB))<=4096)), reasoning_tokens INTEGER CHECK(reasoning_tokens IS NULL OR (typeof(reasoning_tokens)='integer' AND reasoning_tokens>=0)), first_text_at_ms INTEGER CHECK(first_text_at_ms IS NULL OR (typeof(first_text_at_ms)='integer' AND first_text_at_ms>=0)), answer_generation_ms INTEGER CHECK(answer_generation_ms IS NULL OR (typeof(answer_generation_ms)='integer' AND answer_generation_ms>=0)),
    PRIMARY KEY(request_id,attempt_no),
    FOREIGN KEY(request_id) REFERENCES request_records(request_id) ON DELETE CASCADE,
    CHECK(cached_tokens IS NULL OR prompt_tokens IS NULL OR cached_tokens<=prompt_tokens)
);

-- stage: attempts_copy
INSERT INTO request_attempts_v15(request_id,attempt_no,provider_id,model_id,upstream_model,config_revision,reason,started_at_ms,finished_at_ms,recovered_at_ms,ttft_ms,upstream_status,status,error_code,downstream_commit_state,prompt_tokens,cached_tokens,output_tokens,usage_state,dispatch_started,response_model,reasoning_tokens,first_text_at_ms,answer_generation_ms)
SELECT request_id,attempt_no,provider_id,model_id,upstream_model,config_revision,reason,started_at_ms,finished_at_ms,recovered_at_ms,ttft_ms,upstream_status,status,error_code,downstream_commit_state,prompt_tokens,cached_tokens,output_tokens,usage_state,dispatch_started,response_model,reasoning_tokens,first_text_at_ms,answer_generation_ms FROM request_attempts;

-- stage: attempts_replace
DROP TABLE request_attempts;
ALTER TABLE request_attempts_v15 RENAME TO request_attempts;

-- stage: attempts_indexes
CREATE INDEX idx_request_attempts_provider_started ON request_attempts(provider_id,started_at_ms DESC,request_id,attempt_no);

CREATE INDEX idx_request_attempts_started_at ON request_attempts(started_at_ms DESC,request_id,attempt_no);

-- stage: attempts_triggers
CREATE TRIGGER usage_revision_attempt_insert AFTER INSERT ON request_attempts
BEGIN
  INSERT INTO usage_source_versions(bucket_start_ms,revision)
  SELECT (r.started_at_ms/1800000)*1800000,1 FROM request_records r WHERE r.request_id=NEW.request_id
  ON CONFLICT(bucket_start_ms) DO UPDATE SET revision=usage_source_versions.revision+1;
END;

CREATE TRIGGER usage_revision_attempt_update AFTER UPDATE ON request_attempts
BEGIN
  INSERT INTO usage_source_versions(bucket_start_ms,revision)
  SELECT (r.started_at_ms/1800000)*1800000,1 FROM request_records r WHERE r.request_id=OLD.request_id
  ON CONFLICT(bucket_start_ms) DO UPDATE SET revision=usage_source_versions.revision+1;
END;

CREATE TRIGGER usage_revision_attempt_delete AFTER DELETE ON request_attempts
BEGIN
  INSERT INTO usage_source_versions(bucket_start_ms,revision)
  SELECT (r.started_at_ms/1800000)*1800000,1 FROM request_records r WHERE r.request_id=OLD.request_id
  ON CONFLICT(bucket_start_ms) DO UPDATE SET revision=usage_source_versions.revision+1;
END;

-- Allocations above the legacy fourth send keep their own per-attempt
-- scope/path evidence and cumulative wait buckets. A row may exist before the
-- attempt starts (a capacity wait at N+1) with null scope/path, so the pair is
-- absent together, never one without the other. The parent FK is what lets a
-- pre-send wait row be durable without inventing an attempt.
-- stage: allocation_overflow
CREATE TABLE request_attempt_overflow (
    request_id TEXT NOT NULL CHECK(typeof(request_id)='text' AND length(CAST(request_id AS BLOB))=32 AND request_id NOT GLOB '*[^0-9a-f]*' AND instr(request_id,char(0))=0),
    attempt_no INTEGER NOT NULL CHECK(typeof(attempt_no)='integer' AND attempt_no BETWEEN 5 AND 1041),
    scope TEXT CHECK(scope IS NULL OR (typeof(scope)='text' AND scope IN ('legacy','allocation'))),
    path_json TEXT CHECK(path_json IS NULL OR (typeof(path_json)='text' AND length(CAST(path_json AS BLOB))<=65536 AND json_valid(path_json) AND json_type(path_json)='object' AND instr(path_json,char(0))=0)),
    capacity_wait_ms INTEGER CHECK(capacity_wait_ms IS NULL OR (typeof(capacity_wait_ms)='integer' AND capacity_wait_ms>=0)),
    upstream_429_wait_ms INTEGER CHECK(upstream_429_wait_ms IS NULL OR (typeof(upstream_429_wait_ms)='integer' AND upstream_429_wait_ms>=0)),
    PRIMARY KEY(request_id,attempt_no),
    FOREIGN KEY(request_id) REFERENCES request_records(request_id) ON DELETE CASCADE,
    CHECK((scope IS NULL AND path_json IS NULL) OR (scope='legacy' AND path_json IS NULL) OR (scope='allocation' AND path_json IS NOT NULL))
);

-- The signature carries one shape pair per recorded attempt; 1041 pairs of
-- 64-character provider/model ids serialize to exactly 141577 bytes.
-- The child tables are staged without a foreign key while both sides are
-- replaced, then rebuilt against the renamed parent, so no cascade can erase
-- copied facts and no rename rewrites a stored foreign key.
-- stage: calendar_groups_rebuild
CREATE TABLE usage_calendar_groups_v15 (
date TEXT NOT NULL CHECK(typeof(date)='text' AND length(date)=10 AND date GLOB '[0-9][0-9][0-9][0-9]-[0-9][0-9]-[0-9][0-9]'),
fingerprint BLOB NOT NULL CHECK(typeof(fingerprint)='blob' AND length(fingerprint)=32),
endpoint_id TEXT NOT NULL CHECK(typeof(endpoint_id)='text' AND length(CAST(endpoint_id AS BLOB)) BETWEEN 1 AND 64),
status TEXT NOT NULL CHECK(typeof(status)='text' AND length(CAST(status AS BLOB)) BETWEEN 1 AND 64),
error_code TEXT CHECK(error_code IS NULL OR (typeof(error_code)='text' AND length(CAST(error_code AS BLOB)) BETWEEN 1 AND 64)),
session_hash TEXT NOT NULL CHECK(typeof(session_hash)='text' AND length(CAST(session_hash AS BLOB)) BETWEEN 1 AND 64),
unit_signature TEXT NOT NULL CHECK(typeof(unit_signature)='text' AND length(CAST(unit_signature AS BLOB))<=141577 AND json_valid(unit_signature)),
logical_requests INTEGER NOT NULL CHECK(typeof(logical_requests)='integer' AND logical_requests BETWEEN 0 AND 9223372036854775807),
PRIMARY KEY(date,fingerprint)
) WITHOUT ROWID;
INSERT INTO usage_calendar_groups_v15(date,fingerprint,endpoint_id,status,error_code,session_hash,unit_signature,logical_requests)
SELECT date,fingerprint,endpoint_id,status,error_code,session_hash,unit_signature,logical_requests FROM usage_calendar_groups;

-- stage: calendar_units_stage
CREATE TABLE usage_calendar_units_v15_data (
    date TEXT NOT NULL CHECK(typeof(date)='text' AND length(date)=10 AND date GLOB '[0-9][0-9][0-9][0-9]-[0-9][0-9]-[0-9][0-9]'),
    fingerprint BLOB NOT NULL CHECK(typeof(fingerprint)='blob' AND length(fingerprint)=32),
    ordinal INTEGER NOT NULL CHECK(typeof(ordinal)='integer' AND ordinal BETWEEN 0 AND 1040),
    provider_id TEXT CHECK(provider_id IS NULL OR (typeof(provider_id)='text' AND length(CAST(provider_id AS BLOB)) BETWEEN 1 AND 64)),
    model_id TEXT CHECK(model_id IS NULL OR (typeof(model_id)='text' AND length(CAST(model_id AS BLOB)) BETWEEN 1 AND 64)),
    input_sum INTEGER NOT NULL CHECK(typeof(input_sum)='integer' AND input_sum BETWEEN 0 AND 9223372036854775807),
    input_known INTEGER NOT NULL CHECK(typeof(input_known)='integer' AND input_known BETWEEN 0 AND 9223372036854775807),
    input_candidate INTEGER NOT NULL CHECK(typeof(input_candidate)='integer' AND input_candidate BETWEEN 0 AND 9223372036854775807),
    input_unknown INTEGER NOT NULL CHECK(typeof(input_unknown)='integer' AND input_unknown BETWEEN 0 AND 9223372036854775807),
    input_overflow INTEGER NOT NULL CHECK(typeof(input_overflow)='integer' AND input_overflow BETWEEN 0 AND 1),
    output_sum INTEGER NOT NULL CHECK(typeof(output_sum)='integer' AND output_sum BETWEEN 0 AND 9223372036854775807),
    output_known INTEGER NOT NULL CHECK(typeof(output_known)='integer' AND output_known BETWEEN 0 AND 9223372036854775807),
    output_candidate INTEGER NOT NULL CHECK(typeof(output_candidate)='integer' AND output_candidate BETWEEN 0 AND 9223372036854775807),
    output_unknown INTEGER NOT NULL CHECK(typeof(output_unknown)='integer' AND output_unknown BETWEEN 0 AND 9223372036854775807),
    output_overflow INTEGER NOT NULL CHECK(typeof(output_overflow)='integer' AND output_overflow BETWEEN 0 AND 1),
    both_known INTEGER NOT NULL CHECK(typeof(both_known)='integer' AND both_known BETWEEN 0 AND 9223372036854775807),
    tokens_unknown INTEGER NOT NULL CHECK(typeof(tokens_unknown)='integer' AND tokens_unknown BETWEEN 0 AND 9223372036854775807),
    PRIMARY KEY(date,fingerprint,ordinal)
) WITHOUT ROWID;
INSERT INTO usage_calendar_units_v15_data(date,fingerprint,ordinal,provider_id,model_id,input_sum,input_known,input_candidate,input_unknown,input_overflow,output_sum,output_known,output_candidate,output_unknown,output_overflow,both_known,tokens_unknown)
SELECT date,fingerprint,ordinal,provider_id,model_id,input_sum,input_known,input_candidate,input_unknown,input_overflow,output_sum,output_known,output_candidate,output_unknown,output_overflow,both_known,tokens_unknown FROM usage_calendar_units;

-- stage: calendar_replace
DROP TABLE usage_calendar_units;
DROP TABLE usage_calendar_groups;
ALTER TABLE usage_calendar_groups_v15 RENAME TO usage_calendar_groups;

-- stage: calendar_units
CREATE TABLE usage_calendar_units_v15 (
    date TEXT NOT NULL CHECK(typeof(date)='text' AND length(date)=10 AND date GLOB '[0-9][0-9][0-9][0-9]-[0-9][0-9]-[0-9][0-9]'),
    fingerprint BLOB NOT NULL CHECK(typeof(fingerprint)='blob' AND length(fingerprint)=32),
    ordinal INTEGER NOT NULL CHECK(typeof(ordinal)='integer' AND ordinal BETWEEN 0 AND 1040),
    provider_id TEXT CHECK(provider_id IS NULL OR (typeof(provider_id)='text' AND length(CAST(provider_id AS BLOB)) BETWEEN 1 AND 64)),
    model_id TEXT CHECK(model_id IS NULL OR (typeof(model_id)='text' AND length(CAST(model_id AS BLOB)) BETWEEN 1 AND 64)),
    input_sum INTEGER NOT NULL CHECK(typeof(input_sum)='integer' AND input_sum BETWEEN 0 AND 9223372036854775807),
    input_known INTEGER NOT NULL CHECK(typeof(input_known)='integer' AND input_known BETWEEN 0 AND 9223372036854775807),
    input_candidate INTEGER NOT NULL CHECK(typeof(input_candidate)='integer' AND input_candidate BETWEEN 0 AND 9223372036854775807),
    input_unknown INTEGER NOT NULL CHECK(typeof(input_unknown)='integer' AND input_unknown BETWEEN 0 AND 9223372036854775807),
    input_overflow INTEGER NOT NULL CHECK(typeof(input_overflow)='integer' AND input_overflow BETWEEN 0 AND 1),
    output_sum INTEGER NOT NULL CHECK(typeof(output_sum)='integer' AND output_sum BETWEEN 0 AND 9223372036854775807),
    output_known INTEGER NOT NULL CHECK(typeof(output_known)='integer' AND output_known BETWEEN 0 AND 9223372036854775807),
    output_candidate INTEGER NOT NULL CHECK(typeof(output_candidate)='integer' AND output_candidate BETWEEN 0 AND 9223372036854775807),
    output_unknown INTEGER NOT NULL CHECK(typeof(output_unknown)='integer' AND output_unknown BETWEEN 0 AND 9223372036854775807),
    output_overflow INTEGER NOT NULL CHECK(typeof(output_overflow)='integer' AND output_overflow BETWEEN 0 AND 1),
    both_known INTEGER NOT NULL CHECK(typeof(both_known)='integer' AND both_known BETWEEN 0 AND 9223372036854775807),
    tokens_unknown INTEGER NOT NULL CHECK(typeof(tokens_unknown)='integer' AND tokens_unknown BETWEEN 0 AND 9223372036854775807),
    PRIMARY KEY(date,fingerprint,ordinal),
    FOREIGN KEY(date,fingerprint) REFERENCES usage_calendar_groups(date,fingerprint) ON DELETE CASCADE
) WITHOUT ROWID;
INSERT INTO usage_calendar_units_v15(date,fingerprint,ordinal,provider_id,model_id,input_sum,input_known,input_candidate,input_unknown,input_overflow,output_sum,output_known,output_candidate,output_unknown,output_overflow,both_known,tokens_unknown)
SELECT date,fingerprint,ordinal,provider_id,model_id,input_sum,input_known,input_candidate,input_unknown,input_overflow,output_sum,output_known,output_candidate,output_unknown,output_overflow,both_known,tokens_unknown FROM usage_calendar_units_v15_data;
DROP TABLE usage_calendar_units_v15_data;
ALTER TABLE usage_calendar_units_v15 RENAME TO usage_calendar_units;

-- stage: utc_groups_rebuild
CREATE TABLE usage_utc_groups_v15 (
    bucket_start_ms INTEGER NOT NULL CHECK(typeof(bucket_start_ms)='integer' AND bucket_start_ms>=0 AND bucket_start_ms%1800000=0),
    fingerprint BLOB NOT NULL CHECK(typeof(fingerprint)='blob' AND length(fingerprint)=32),
    endpoint_id TEXT NOT NULL CHECK(typeof(endpoint_id)='text' AND length(CAST(endpoint_id AS BLOB)) BETWEEN 1 AND 64),
    status TEXT NOT NULL CHECK(typeof(status)='text' AND length(CAST(status AS BLOB)) BETWEEN 1 AND 64),
    error_code TEXT CHECK(error_code IS NULL OR (typeof(error_code)='text' AND length(CAST(error_code AS BLOB)) BETWEEN 1 AND 64)),
    session_hash TEXT NOT NULL CHECK(typeof(session_hash)='text' AND length(CAST(session_hash AS BLOB)) BETWEEN 1 AND 64),
    unit_signature TEXT NOT NULL CHECK(typeof(unit_signature)='text' AND length(CAST(unit_signature AS BLOB))<=141577 AND json_valid(unit_signature)),
    parent_stats TEXT NOT NULL CHECK(typeof(parent_stats)='text' AND length(CAST(parent_stats AS BLOB))<=8192 AND json_valid(parent_stats)),
    PRIMARY KEY(bucket_start_ms,fingerprint)
) WITHOUT ROWID;
INSERT INTO usage_utc_groups_v15(bucket_start_ms,fingerprint,endpoint_id,status,error_code,session_hash,unit_signature,parent_stats)
SELECT bucket_start_ms,fingerprint,endpoint_id,status,error_code,session_hash,unit_signature,parent_stats FROM usage_utc_groups;

-- stage: utc_units_stage
CREATE TABLE usage_utc_units_v15_data (
    bucket_start_ms INTEGER NOT NULL CHECK(typeof(bucket_start_ms)='integer' AND bucket_start_ms>=0 AND bucket_start_ms%1800000=0),
    fingerprint BLOB NOT NULL CHECK(typeof(fingerprint)='blob' AND length(fingerprint)=32),
    ordinal INTEGER NOT NULL CHECK(typeof(ordinal)='integer' AND ordinal BETWEEN 0 AND 1040),
    provider_id TEXT CHECK(provider_id IS NULL OR (typeof(provider_id)='text' AND length(CAST(provider_id AS BLOB)) BETWEEN 1 AND 64)),
    model_id TEXT CHECK(model_id IS NULL OR (typeof(model_id)='text' AND length(CAST(model_id AS BLOB)) BETWEEN 1 AND 64)),
    unit_stats TEXT NOT NULL CHECK(typeof(unit_stats)='text' AND length(CAST(unit_stats AS BLOB))<=8192 AND json_valid(unit_stats)),
    PRIMARY KEY(bucket_start_ms,fingerprint,ordinal)
) WITHOUT ROWID;
INSERT INTO usage_utc_units_v15_data(bucket_start_ms,fingerprint,ordinal,provider_id,model_id,unit_stats)
SELECT bucket_start_ms,fingerprint,ordinal,provider_id,model_id,unit_stats FROM usage_utc_units;

-- stage: utc_replace
DROP TABLE usage_utc_units;
DROP TABLE usage_utc_groups;
ALTER TABLE usage_utc_groups_v15 RENAME TO usage_utc_groups;

-- stage: utc_units
CREATE TABLE usage_utc_units_v15 (
    bucket_start_ms INTEGER NOT NULL CHECK(typeof(bucket_start_ms)='integer' AND bucket_start_ms>=0 AND bucket_start_ms%1800000=0),
    fingerprint BLOB NOT NULL CHECK(typeof(fingerprint)='blob' AND length(fingerprint)=32),
    ordinal INTEGER NOT NULL CHECK(typeof(ordinal)='integer' AND ordinal BETWEEN 0 AND 1040),
    provider_id TEXT CHECK(provider_id IS NULL OR (typeof(provider_id)='text' AND length(CAST(provider_id AS BLOB)) BETWEEN 1 AND 64)),
    model_id TEXT CHECK(model_id IS NULL OR (typeof(model_id)='text' AND length(CAST(model_id AS BLOB)) BETWEEN 1 AND 64)),
    unit_stats TEXT NOT NULL CHECK(typeof(unit_stats)='text' AND length(CAST(unit_stats AS BLOB))<=8192 AND json_valid(unit_stats)),
    PRIMARY KEY(bucket_start_ms,fingerprint,ordinal),
    FOREIGN KEY(bucket_start_ms,fingerprint) REFERENCES usage_utc_groups(bucket_start_ms,fingerprint) ON DELETE CASCADE
) WITHOUT ROWID;
INSERT INTO usage_utc_units_v15(bucket_start_ms,fingerprint,ordinal,provider_id,model_id,unit_stats)
SELECT bucket_start_ms,fingerprint,ordinal,provider_id,model_id,unit_stats FROM usage_utc_units_v15_data;
DROP TABLE usage_utc_units_v15_data;
ALTER TABLE usage_utc_units_v15 RENAME TO usage_utc_units;

-- stage: utc_indexes
CREATE INDEX idx_usage_utc_groups_endpoint ON usage_utc_groups(endpoint_id,bucket_start_ms);
CREATE INDEX idx_usage_utc_units_provider ON usage_utc_units(provider_id,bucket_start_ms);
CREATE INDEX idx_usage_utc_units_model ON usage_utc_units(model_id,bucket_start_ms);
