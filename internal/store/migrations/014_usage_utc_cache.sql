-- Migration 013: durable UTC half-hour facts, monotonic per-bucket source
-- revisions, per-timezone daily derivation caches and a singleton UTC meta row.
-- It only installs structure and the revision triggers; it does not move legacy
-- local dates, backfill facts or precompute a cache.
-- stage: utc_groups
CREATE TABLE usage_utc_groups (
    bucket_start_ms INTEGER NOT NULL CHECK(typeof(bucket_start_ms)='integer' AND bucket_start_ms>=0 AND bucket_start_ms%1800000=0),
    fingerprint BLOB NOT NULL CHECK(typeof(fingerprint)='blob' AND length(fingerprint)=32),
    endpoint_id TEXT NOT NULL CHECK(typeof(endpoint_id)='text' AND length(CAST(endpoint_id AS BLOB)) BETWEEN 1 AND 64),
    status TEXT NOT NULL CHECK(typeof(status)='text' AND length(CAST(status AS BLOB)) BETWEEN 1 AND 64),
    error_code TEXT CHECK(error_code IS NULL OR (typeof(error_code)='text' AND length(CAST(error_code AS BLOB)) BETWEEN 1 AND 64)),
    session_hash TEXT NOT NULL CHECK(typeof(session_hash)='text' AND length(CAST(session_hash AS BLOB)) BETWEEN 1 AND 64),
    unit_signature TEXT NOT NULL CHECK(typeof(unit_signature)='text' AND length(CAST(unit_signature AS BLOB))<=1024 AND json_valid(unit_signature)),
    parent_stats TEXT NOT NULL CHECK(typeof(parent_stats)='text' AND length(CAST(parent_stats AS BLOB))<=8192 AND json_valid(parent_stats)),
    PRIMARY KEY(bucket_start_ms,fingerprint)
) WITHOUT ROWID;

-- stage: utc_units
CREATE TABLE usage_utc_units (
    bucket_start_ms INTEGER NOT NULL CHECK(typeof(bucket_start_ms)='integer' AND bucket_start_ms>=0 AND bucket_start_ms%1800000=0),
    fingerprint BLOB NOT NULL CHECK(typeof(fingerprint)='blob' AND length(fingerprint)=32),
    ordinal INTEGER NOT NULL CHECK(typeof(ordinal)='integer' AND ordinal BETWEEN 0 AND 3),
    provider_id TEXT CHECK(provider_id IS NULL OR (typeof(provider_id)='text' AND length(CAST(provider_id AS BLOB)) BETWEEN 1 AND 64)),
    model_id TEXT CHECK(model_id IS NULL OR (typeof(model_id)='text' AND length(CAST(model_id AS BLOB)) BETWEEN 1 AND 64)),
    unit_stats TEXT NOT NULL CHECK(typeof(unit_stats)='text' AND length(CAST(unit_stats AS BLOB))<=8192 AND json_valid(unit_stats)),
    PRIMARY KEY(bucket_start_ms,fingerprint,ordinal),
    FOREIGN KEY(bucket_start_ms,fingerprint) REFERENCES usage_utc_groups(bucket_start_ms,fingerprint) ON DELETE CASCADE
) WITHOUT ROWID;

-- stage: utc_versions
CREATE TABLE usage_source_versions (
    bucket_start_ms INTEGER NOT NULL CHECK(typeof(bucket_start_ms)='integer' AND bucket_start_ms>=0 AND bucket_start_ms%1800000=0),
    revision INTEGER NOT NULL CHECK(typeof(revision)='integer' AND revision BETWEEN 0 AND 9223372036854775807),
    PRIMARY KEY(bucket_start_ms)
) WITHOUT ROWID;

-- stage: utc_day_cache
CREATE TABLE usage_day_cache (
    cache_key TEXT NOT NULL CHECK(typeof(cache_key)='text' AND length(cache_key)=64 AND cache_key GLOB '[0-9a-f]*'),
    date TEXT NOT NULL CHECK(typeof(date)='text' AND length(date)=10 AND date GLOB '[0-9][0-9][0-9][0-9]-[0-9][0-9]-[0-9][0-9]'),
    timezone TEXT NOT NULL CHECK(typeof(timezone)='text' AND length(CAST(timezone AS BLOB)) BETWEEN 1 AND 255),
    stats_version INTEGER NOT NULL CHECK(typeof(stats_version)='integer' AND stats_version=1),
    source_versions TEXT NOT NULL CHECK(typeof(source_versions)='text' AND length(CAST(source_versions AS BLOB))<=65536 AND json_valid(source_versions)),
    utc_from_ms INTEGER NOT NULL CHECK(typeof(utc_from_ms)='integer' AND utc_from_ms>=0),
    utc_to_ms INTEGER NOT NULL CHECK(typeof(utc_to_ms)='integer' AND utc_to_ms>utc_from_ms),
    payload TEXT NOT NULL CHECK(typeof(payload)='text' AND json_valid(payload)),
    generated_at_ms INTEGER NOT NULL CHECK(typeof(generated_at_ms)='integer' AND generated_at_ms>=0),
    approximated INTEGER NOT NULL CHECK(typeof(approximated)='integer' AND approximated BETWEEN 0 AND 1),
    PRIMARY KEY(cache_key,date)
) WITHOUT ROWID;

-- stage: utc_meta
CREATE TABLE usage_utc_meta (
    singleton INTEGER NOT NULL CHECK(typeof(singleton)='integer' AND singleton=1),
    high_water_ms INTEGER NOT NULL CHECK(typeof(high_water_ms)='integer' AND high_water_ms>=0),
    evidence_from_ms INTEGER NOT NULL CHECK(typeof(evidence_from_ms)='integer' AND evidence_from_ms>=0),
    PRIMARY KEY(singleton)
) WITHOUT ROWID;
INSERT INTO usage_utc_meta(singleton,high_water_ms,evidence_from_ms)
VALUES(1, CAST(strftime('%s','now') AS INTEGER)*1000, CAST(strftime('%s','now') AS INTEGER)*1000);

-- stage: utc_indexes
CREATE INDEX idx_usage_utc_groups_endpoint ON usage_utc_groups(endpoint_id,bucket_start_ms);
CREATE INDEX idx_usage_utc_units_provider ON usage_utc_units(provider_id,bucket_start_ms);
CREATE INDEX idx_usage_utc_units_model ON usage_utc_units(model_id,bucket_start_ms);
CREATE INDEX idx_usage_day_cache_generated ON usage_day_cache(generated_at_ms);

-- stage: utc_triggers
CREATE TRIGGER usage_revision_request_insert AFTER INSERT ON request_records
BEGIN
  INSERT INTO usage_source_versions(bucket_start_ms,revision)
  VALUES((NEW.started_at_ms/1800000)*1800000,1)
  ON CONFLICT(bucket_start_ms) DO UPDATE SET revision=usage_source_versions.revision+1;
END;

CREATE TRIGGER usage_revision_request_update AFTER UPDATE ON request_records
BEGIN
  INSERT INTO usage_source_versions(bucket_start_ms,revision)
  VALUES((OLD.started_at_ms/1800000)*1800000,1)
  ON CONFLICT(bucket_start_ms) DO UPDATE SET revision=usage_source_versions.revision+1;
END;

CREATE TRIGGER usage_revision_request_move AFTER UPDATE OF started_at_ms ON request_records
WHEN (OLD.started_at_ms/1800000)<>(NEW.started_at_ms/1800000)
BEGIN
  INSERT INTO usage_source_versions(bucket_start_ms,revision)
  VALUES((NEW.started_at_ms/1800000)*1800000,1)
  ON CONFLICT(bucket_start_ms) DO UPDATE SET revision=usage_source_versions.revision+1;
END;

CREATE TRIGGER usage_revision_request_delete AFTER DELETE ON request_records
BEGIN
  INSERT INTO usage_source_versions(bucket_start_ms,revision)
  VALUES((OLD.started_at_ms/1800000)*1800000,1)
  ON CONFLICT(bucket_start_ms) DO UPDATE SET revision=usage_source_versions.revision+1;
END;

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
