-- Migration 016: durable quota sampling. It stores only content-free quota
-- observations: one read row per ready/partial report, per-sequence window
-- state/change rows, and endpoint-attributed token usage deltas. Provider
-- credentials, plans, balances and raw vendor payloads are never stored. The
-- attempt sequence stamp is nullable: an attempt written before this migration
-- (or without a known scope) is explicitly unclassified rather than guessed
-- across a later rotation.
-- stage: sampling_meta
CREATE TABLE quota_sampling_meta (
    singleton INTEGER NOT NULL CHECK(typeof(singleton)='integer' AND singleton=1),
    hmac_key BLOB NOT NULL CHECK(typeof(hmac_key)='blob' AND length(hmac_key)=32),
    PRIMARY KEY(singleton)
) WITHOUT ROWID;

-- stage: sequences
CREATE TABLE quota_sequences (
    sequence_id INTEGER PRIMARY KEY AUTOINCREMENT,
    provider_id TEXT NOT NULL CHECK(typeof(provider_id)='text' AND length(CAST(provider_id AS BLOB)) BETWEEN 1 AND 64 AND provider_id GLOB '[a-z0-9]*' AND provider_id NOT GLOB '*[^a-z0-9._-]*' AND instr(provider_id,char(0))=0),
    fingerprint BLOB NOT NULL CHECK(typeof(fingerprint)='blob' AND length(fingerprint)=32),
    incarnation INTEGER NOT NULL CHECK(typeof(incarnation)='integer' AND incarnation BETWEEN 1 AND 9223372036854775807),
    current INTEGER NOT NULL CHECK(typeof(current)='integer' AND current BETWEEN 0 AND 1),
    opened_at_ms INTEGER NOT NULL CHECK(typeof(opened_at_ms)='integer' AND opened_at_ms>=0),
    last_read_ms INTEGER CHECK(last_read_ms IS NULL OR (typeof(last_read_ms)='integer' AND last_read_ms>=0)),
    UNIQUE(provider_id,incarnation)
);

-- stage: reads
CREATE TABLE quota_reads (
    read_id INTEGER PRIMARY KEY AUTOINCREMENT,
    sequence_id INTEGER NOT NULL,
    provider_id TEXT NOT NULL CHECK(typeof(provider_id)='text' AND length(CAST(provider_id AS BLOB)) BETWEEN 1 AND 64 AND provider_id GLOB '[a-z0-9]*' AND provider_id NOT GLOB '*[^a-z0-9._-]*' AND instr(provider_id,char(0))=0),
    checked_at_ms INTEGER NOT NULL CHECK(typeof(checked_at_ms)='integer' AND checked_at_ms>=0),
    status TEXT NOT NULL CHECK(typeof(status)='text' AND status IN ('ready','partial')),
    vendor TEXT NOT NULL CHECK(typeof(vendor)='text' AND length(CAST(vendor AS BLOB))<=64 AND instr(vendor,char(0))=0),
    config_revision TEXT NOT NULL CHECK(typeof(config_revision)='text' AND length(CAST(config_revision AS BLOB))<=128 AND instr(config_revision,char(0))=0),
    binding_revision TEXT NOT NULL CHECK(typeof(binding_revision)='text' AND length(CAST(binding_revision AS BLOB))<=128 AND instr(binding_revision,char(0))=0),
    interval_from_ms INTEGER CHECK(interval_from_ms IS NULL OR (typeof(interval_from_ms)='integer' AND interval_from_ms>=0)),
    interval_incomplete INTEGER NOT NULL CHECK(typeof(interval_incomplete)='integer' AND interval_incomplete BETWEEN 0 AND 1),
    FOREIGN KEY(sequence_id) REFERENCES quota_sequences(sequence_id) ON DELETE CASCADE,
    CHECK(interval_from_ms IS NULL OR interval_from_ms<checked_at_ms)
);

-- stage: read_windows
CREATE TABLE quota_read_windows (
    read_id INTEGER NOT NULL,
    window_id TEXT NOT NULL CHECK(typeof(window_id)='text' AND length(CAST(window_id AS BLOB)) BETWEEN 1 AND 128 AND instr(window_id,char(0))=0),
    changed INTEGER NOT NULL CHECK(typeof(changed)='integer' AND changed BETWEEN 0 AND 1),
    PRIMARY KEY(read_id,window_id),
    FOREIGN KEY(read_id) REFERENCES quota_reads(read_id) ON DELETE CASCADE
) WITHOUT ROWID;

-- stage: window_state
CREATE TABLE quota_window_state (
    sequence_id INTEGER NOT NULL,
    window_id TEXT NOT NULL CHECK(typeof(window_id)='text' AND length(CAST(window_id AS BLOB)) BETWEEN 1 AND 128 AND instr(window_id,char(0))=0),
    unit TEXT NOT NULL CHECK(typeof(unit)='text' AND length(CAST(unit AS BLOB))<=64 AND instr(unit,char(0))=0),
    used REAL CHECK(used IS NULL OR typeof(used) IN ('integer','real')),
    window_limit REAL CHECK(window_limit IS NULL OR typeof(window_limit) IN ('integer','real')),
    remaining REAL CHECK(remaining IS NULL OR typeof(remaining) IN ('integer','real')),
    used_percent REAL CHECK(used_percent IS NULL OR typeof(used_percent) IN ('integer','real')),
    limited INTEGER CHECK(limited IS NULL OR (typeof(limited)='integer' AND limited BETWEEN 0 AND 1)),
    resets_at_ms INTEGER,
    currency TEXT CHECK(currency IS NULL OR (typeof(currency)='text' AND length(CAST(currency AS BLOB))<=8 AND instr(currency,char(0))=0)),
    last_checked_at_ms INTEGER NOT NULL CHECK(typeof(last_checked_at_ms)='integer' AND last_checked_at_ms>=0),
    PRIMARY KEY(sequence_id,window_id),
    FOREIGN KEY(sequence_id) REFERENCES quota_sequences(sequence_id) ON DELETE CASCADE
) WITHOUT ROWID;

-- stage: window_changes
CREATE TABLE quota_window_changes (
    read_id INTEGER NOT NULL,
    sequence_id INTEGER NOT NULL,
    window_id TEXT NOT NULL CHECK(typeof(window_id)='text' AND length(CAST(window_id AS BLOB)) BETWEEN 1 AND 128 AND instr(window_id,char(0))=0),
    unit TEXT NOT NULL CHECK(typeof(unit)='text' AND length(CAST(unit AS BLOB))<=64 AND instr(unit,char(0))=0),
    used REAL CHECK(used IS NULL OR typeof(used) IN ('integer','real')),
    window_limit REAL CHECK(window_limit IS NULL OR typeof(window_limit) IN ('integer','real')),
    remaining REAL CHECK(remaining IS NULL OR typeof(remaining) IN ('integer','real')),
    used_percent REAL CHECK(used_percent IS NULL OR typeof(used_percent) IN ('integer','real')),
    limited INTEGER CHECK(limited IS NULL OR (typeof(limited)='integer' AND limited BETWEEN 0 AND 1)),
    resets_at_ms INTEGER,
    currency TEXT CHECK(currency IS NULL OR (typeof(currency)='text' AND length(CAST(currency AS BLOB))<=8 AND instr(currency,char(0))=0)),
    PRIMARY KEY(read_id,window_id),
    FOREIGN KEY(read_id) REFERENCES quota_reads(read_id) ON DELETE CASCADE,
    FOREIGN KEY(sequence_id) REFERENCES quota_sequences(sequence_id) ON DELETE CASCADE
) WITHOUT ROWID;

-- stage: usage_deltas
CREATE TABLE quota_usage_deltas (
    read_id INTEGER NOT NULL,
    sequence_id INTEGER NOT NULL,
    model_id TEXT NOT NULL CHECK(typeof(model_id)='text' AND length(CAST(model_id AS BLOB)) BETWEEN 1 AND 64 AND model_id GLOB '[a-z0-9]*' AND model_id NOT GLOB '*[^a-z0-9._-]*' AND instr(model_id,char(0))=0),
    upstream_model TEXT NOT NULL CHECK(typeof(upstream_model)='text' AND length(CAST(upstream_model AS BLOB)) BETWEEN 1 AND 256 AND upstream_model NOT GLOB '*[^ -~]*' AND instr(upstream_model,char(0))=0),
    bucket_start_ms INTEGER NOT NULL CHECK(typeof(bucket_start_ms)='integer' AND bucket_start_ms>=0 AND bucket_start_ms%1800000=0),
    requests INTEGER NOT NULL CHECK(typeof(requests)='integer' AND requests>=1),
    prompt_tokens INTEGER CHECK(prompt_tokens IS NULL OR (typeof(prompt_tokens)='integer' AND prompt_tokens>=0)),
    cached_tokens INTEGER CHECK(cached_tokens IS NULL OR (typeof(cached_tokens)='integer' AND cached_tokens>=0)),
    output_tokens INTEGER CHECK(output_tokens IS NULL OR (typeof(output_tokens)='integer' AND output_tokens>=0)),
    cached_unknown_requests INTEGER NOT NULL CHECK(typeof(cached_unknown_requests)='integer' AND cached_unknown_requests>=0),
    incomplete_usage_requests INTEGER NOT NULL CHECK(typeof(incomplete_usage_requests)='integer' AND incomplete_usage_requests>=0),
    failed_requests INTEGER NOT NULL CHECK(typeof(failed_requests)='integer' AND failed_requests>=0),
    PRIMARY KEY(read_id,model_id,upstream_model,bucket_start_ms),
    FOREIGN KEY(read_id) REFERENCES quota_reads(read_id) ON DELETE CASCADE,
    FOREIGN KEY(sequence_id) REFERENCES quota_sequences(sequence_id) ON DELETE CASCADE,
    CHECK(cached_unknown_requests<=requests AND incomplete_usage_requests<=requests AND failed_requests<=requests)
) WITHOUT ROWID;

-- stage: attempt_attribution
CREATE TABLE quota_attempt_attributions (
    request_id TEXT NOT NULL CHECK(typeof(request_id)='text' AND length(CAST(request_id AS BLOB))=32 AND request_id NOT GLOB '*[^0-9a-f]*' AND instr(request_id,char(0))=0),
    attempt_no INTEGER NOT NULL CHECK(typeof(attempt_no)='integer' AND attempt_no BETWEEN 1 AND 1041),
    sequence_id INTEGER NOT NULL,
    read_id INTEGER NOT NULL,
    terminal_ms INTEGER NOT NULL CHECK(typeof(terminal_ms)='integer' AND terminal_ms>=0),
    PRIMARY KEY(request_id,attempt_no),
    FOREIGN KEY(request_id,attempt_no) REFERENCES request_attempts(request_id,attempt_no) ON DELETE CASCADE,
    FOREIGN KEY(read_id) REFERENCES quota_reads(read_id) ON DELETE CASCADE,
    FOREIGN KEY(sequence_id) REFERENCES quota_sequences(sequence_id) ON DELETE CASCADE
) WITHOUT ROWID;

-- stage: attempt_stamp
ALTER TABLE request_attempts ADD COLUMN quota_sequence_id INTEGER CHECK(quota_sequence_id IS NULL OR (typeof(quota_sequence_id)='integer' AND quota_sequence_id>=1));

-- stage: indexes
CREATE UNIQUE INDEX idx_quota_sequences_current ON quota_sequences(provider_id) WHERE current=1;
CREATE INDEX idx_quota_reads_checked ON quota_reads(checked_at_ms,read_id);
CREATE INDEX idx_quota_reads_sequence_checked ON quota_reads(sequence_id,checked_at_ms,read_id);
CREATE INDEX idx_quota_attempt_attributions_read ON quota_attempt_attributions(read_id);
CREATE INDEX idx_quota_window_changes_window ON quota_window_changes(sequence_id,window_id,read_id);
