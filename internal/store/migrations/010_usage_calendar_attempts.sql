-- Migration 010: widen usage_calendar_units.ordinal from 0..1 to 0..3 so
-- retention can archive requests that dispatched three or four attempts. The
-- table is a leaf with only its implicit primary-key index, so the
-- add/copy/drop/rename rebuild needs no explicit index carried over. 007 and 009
-- stay frozen; this migration only replaces the leaf table.
-- stage: units_table
CREATE TABLE usage_calendar_units_v10 (
    date TEXT NOT NULL CHECK(typeof(date)='text' AND length(date)=10 AND date GLOB '[0-9][0-9][0-9][0-9]-[0-9][0-9]-[0-9][0-9]'),
    fingerprint BLOB NOT NULL CHECK(typeof(fingerprint)='blob' AND length(fingerprint)=32),
    ordinal INTEGER NOT NULL CHECK(typeof(ordinal)='integer' AND ordinal BETWEEN 0 AND 3),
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

-- stage: units_copy
INSERT INTO usage_calendar_units_v10(date,fingerprint,ordinal,provider_id,model_id,input_sum,input_known,input_candidate,input_unknown,input_overflow,output_sum,output_known,output_candidate,output_unknown,output_overflow,both_known,tokens_unknown)
SELECT date,fingerprint,ordinal,provider_id,model_id,input_sum,input_known,input_candidate,input_unknown,input_overflow,output_sum,output_known,output_candidate,output_unknown,output_overflow,both_known,tokens_unknown FROM usage_calendar_units;

-- stage: units_replace
DROP TABLE usage_calendar_units;
ALTER TABLE usage_calendar_units_v10 RENAME TO usage_calendar_units;
