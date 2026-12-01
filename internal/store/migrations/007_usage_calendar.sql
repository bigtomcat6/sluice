-- stage: calendar_tables
CREATE TABLE usage_calendar_meta (
singleton INTEGER NOT NULL CHECK(typeof(singleton)='integer' AND singleton BETWEEN 0 AND 1),
enabled_date TEXT NOT NULL CHECK(typeof(enabled_date)='text' AND length(enabled_date)=10 AND enabled_date GLOB '[0-9][0-9][0-9][0-9]-[0-9][0-9]-[0-9][0-9]'),
high_water_date TEXT NOT NULL CHECK(typeof(high_water_date)='text' AND length(high_water_date)=10 AND high_water_date GLOB '[0-9][0-9][0-9][0-9]-[0-9][0-9]-[0-9][0-9]'),
PRIMARY KEY(singleton)
) WITHOUT ROWID;

CREATE TABLE usage_calendar_request_days (
request_id TEXT NOT NULL CHECK(typeof(request_id)='text' AND length(CAST(request_id AS BLOB)) BETWEEN 1 AND 64),
date TEXT CHECK(date IS NULL OR (typeof(date)='text' AND length(date)=10 AND date GLOB '[0-9][0-9][0-9][0-9]-[0-9][0-9]-[0-9][0-9]')),
PRIMARY KEY(request_id),
FOREIGN KEY(request_id) REFERENCES request_records(request_id) ON DELETE CASCADE
) WITHOUT ROWID;

CREATE TABLE usage_calendar_days (
date TEXT NOT NULL CHECK(typeof(date)='text' AND length(date)=10 AND date GLOB '[0-9][0-9][0-9][0-9]-[0-9][0-9]-[0-9][0-9]'),
logical_requests INTEGER NOT NULL CHECK(typeof(logical_requests)='integer' AND logical_requests BETWEEN 0 AND 9223372036854775807),
filtered_pruned INTEGER NOT NULL CHECK(typeof(filtered_pruned)='integer' AND filtered_pruned BETWEEN 0 AND 1),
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
PRIMARY KEY(date)
) WITHOUT ROWID;

CREATE TABLE usage_calendar_groups (
date TEXT NOT NULL CHECK(typeof(date)='text' AND length(date)=10 AND date GLOB '[0-9][0-9][0-9][0-9]-[0-9][0-9]-[0-9][0-9]'),
fingerprint BLOB NOT NULL CHECK(typeof(fingerprint)='blob' AND length(fingerprint)=32),
endpoint_id TEXT NOT NULL CHECK(typeof(endpoint_id)='text' AND length(CAST(endpoint_id AS BLOB)) BETWEEN 1 AND 64),
status TEXT NOT NULL CHECK(typeof(status)='text' AND length(CAST(status AS BLOB)) BETWEEN 1 AND 64),
error_code TEXT CHECK(error_code IS NULL OR (typeof(error_code)='text' AND length(CAST(error_code AS BLOB)) BETWEEN 1 AND 64)),
session_hash TEXT NOT NULL CHECK(typeof(session_hash)='text' AND length(CAST(session_hash AS BLOB)) BETWEEN 1 AND 64),
unit_signature TEXT NOT NULL CHECK(typeof(unit_signature)='text' AND length(CAST(unit_signature AS BLOB))<=1024 AND json_valid(unit_signature)),
logical_requests INTEGER NOT NULL CHECK(typeof(logical_requests)='integer' AND logical_requests BETWEEN 0 AND 9223372036854775807),
PRIMARY KEY(date,fingerprint)
) WITHOUT ROWID;

CREATE TABLE usage_calendar_units (
date TEXT NOT NULL CHECK(typeof(date)='text' AND length(date)=10 AND date GLOB '[0-9][0-9][0-9][0-9]-[0-9][0-9]-[0-9][0-9]'),
fingerprint BLOB NOT NULL CHECK(typeof(fingerprint)='blob' AND length(fingerprint)=32),
ordinal INTEGER NOT NULL CHECK(typeof(ordinal)='integer' AND ordinal BETWEEN 0 AND 1),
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

CREATE INDEX idx_usage_calendar_request_date ON usage_calendar_request_days(date,request_id);
