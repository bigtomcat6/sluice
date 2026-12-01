-- stage: decision_table
CREATE TABLE request_decisions (
    request_id TEXT NOT NULL PRIMARY KEY CHECK(typeof(request_id)='text' AND length(request_id)=32 AND request_id NOT GLOB '*[^0-9a-f]*'),
    trace_version INTEGER NOT NULL CHECK(typeof(trace_version)='integer' AND trace_version=1),
    trace_state TEXT NOT NULL CHECK(typeof(trace_state)='text' AND trace_state IN ('complete','truncated','unavailable')),
    admitted_provider TEXT NOT NULL CHECK(typeof(admitted_provider)='text' AND length(CAST(admitted_provider AS BLOB)) BETWEEN 1 AND 64 AND admitted_provider GLOB '[a-z0-9]*' AND admitted_provider NOT GLOB '*[^a-z0-9._-]*' AND instr(admitted_provider,char(0))=0),
    selected_provider TEXT NOT NULL CHECK(typeof(selected_provider)='text' AND length(CAST(selected_provider AS BLOB)) BETWEEN 1 AND 64 AND selected_provider GLOB '[a-z0-9]*' AND selected_provider NOT GLOB '*[^a-z0-9._-]*' AND instr(selected_provider,char(0))=0),
    config_revision TEXT NOT NULL CHECK(typeof(config_revision)='text' AND length(config_revision)=64 AND config_revision NOT GLOB '*[^0-9a-f]*'),
    selected_generation INTEGER NOT NULL CHECK(typeof(selected_generation)='integer' AND selected_generation>=1),
    source TEXT NOT NULL CHECK(typeof(source)='text' AND source IN ('manual','target_group','unknown')),
    group_id TEXT CHECK(group_id IS NULL OR (typeof(group_id)='text' AND length(CAST(group_id AS BLOB)) BETWEEN 1 AND 64 AND group_id GLOB '[a-z0-9]*' AND group_id NOT GLOB '*[^a-z0-9._-]*' AND instr(group_id,char(0))=0)),
    rule_id TEXT CHECK(rule_id IS NULL OR (typeof(rule_id)='text' AND length(CAST(rule_id AS BLOB)) BETWEEN 1 AND 64 AND rule_id GLOB '[a-z0-9]*' AND rule_id NOT GLOB '*[^a-z0-9._-]*' AND instr(rule_id,char(0))=0)),
    evaluated_at_ms INTEGER CHECK(evaluated_at_ms IS NULL OR (typeof(evaluated_at_ms)='integer' AND evaluated_at_ms>=0)),
    desired_provider TEXT CHECK(desired_provider IS NULL OR (typeof(desired_provider)='text' AND length(CAST(desired_provider AS BLOB)) BETWEEN 1 AND 64 AND desired_provider GLOB '[a-z0-9]*' AND desired_provider NOT GLOB '*[^a-z0-9._-]*' AND instr(desired_provider,char(0))=0)),
    group_state TEXT CHECK(group_state IS NULL OR (typeof(group_state)='text' AND group_state IN ('ready','pending','error','unknown'))),
    binding_provider TEXT CHECK(binding_provider IS NULL OR (typeof(binding_provider)='text' AND length(CAST(binding_provider AS BLOB)) BETWEEN 1 AND 64 AND binding_provider GLOB '[a-z0-9]*' AND binding_provider NOT GLOB '*[^a-z0-9._-]*' AND instr(binding_provider,char(0))=0)),
    binding_model TEXT CHECK(binding_model IS NULL OR (typeof(binding_model)='text' AND length(CAST(binding_model AS BLOB)) BETWEEN 1 AND 64 AND binding_model GLOB '[a-z0-9]*' AND binding_model NOT GLOB '*[^a-z0-9._-]*' AND instr(binding_model,char(0))=0)),
    cache_ttl_seconds INTEGER CHECK(cache_ttl_seconds IS NULL OR (typeof(cache_ttl_seconds)='integer' AND cache_ttl_seconds BETWEEN 0 AND 86400)),
    binding_last_activity_ms INTEGER CHECK(binding_last_activity_ms IS NULL OR (typeof(binding_last_activity_ms)='integer' AND binding_last_activity_ms>=0)),
    trace_json TEXT NOT NULL CHECK(typeof(trace_json)='text' AND length(CAST(trace_json AS BLOB))<=16384 AND json_valid(trace_json) AND json_type(trace_json)='array'),
    FOREIGN KEY(request_id) REFERENCES request_records(request_id) ON DELETE CASCADE
);

-- stage: history_indexes
CREATE INDEX idx_request_history_order ON request_records(started_at_ms DESC,request_id ASC);
CREATE INDEX idx_request_history_endpoint ON request_records(endpoint_id,started_at_ms DESC,request_id ASC);
CREATE INDEX idx_request_history_model ON request_records(model_id,started_at_ms DESC,request_id ASC);
CREATE INDEX idx_request_history_provider ON request_records(provider_id,started_at_ms DESC,request_id ASC);
