-- Migration 011: durable allocation-group journal, rule epochs, direct-member
-- bindings, continuations and per-request allocation observations.
--
-- This migration only appends tables. 001-010 stay byte-identical, no existing
-- binding is converted into an allocation binding, and the singleton journal is
-- the only new row created here. Parent cleanup is by the existing request and
-- session deletion transactions (T12); the foreign keys below only make that
-- relationship explicit and prevent silent orphans.
-- stage: publication_table
CREATE TABLE allocation_publication (
    singleton INTEGER NOT NULL CHECK(typeof(singleton)='integer' AND singleton=1),
    next_epoch INTEGER NOT NULL CHECK(typeof(next_epoch)='integer' AND next_epoch BETWEEN 1 AND 9223372036854775807),
    active_disk_revision TEXT CHECK(active_disk_revision IS NULL OR (typeof(active_disk_revision)='text' AND length(CAST(active_disk_revision AS BLOB))=64 AND active_disk_revision NOT GLOB '*[^0-9a-f]*' AND instr(active_disk_revision,char(0))=0)),
    pending_base_disk_revision TEXT CHECK(pending_base_disk_revision IS NULL OR (typeof(pending_base_disk_revision)='text' AND length(CAST(pending_base_disk_revision AS BLOB))=64 AND pending_base_disk_revision NOT GLOB '*[^0-9a-f]*' AND instr(pending_base_disk_revision,char(0))=0)),
    pending_candidate_disk_revision TEXT CHECK(pending_candidate_disk_revision IS NULL OR (typeof(pending_candidate_disk_revision)='text' AND length(CAST(pending_candidate_disk_revision AS BLOB))=64 AND pending_candidate_disk_revision NOT GLOB '*[^0-9a-f]*' AND instr(pending_candidate_disk_revision,char(0))=0)),
    pending_rules_json TEXT CHECK(pending_rules_json IS NULL OR (typeof(pending_rules_json)='text' AND length(CAST(pending_rules_json AS BLOB))<=65536 AND json_valid(pending_rules_json) AND json_type(pending_rules_json)='array' AND instr(pending_rules_json,char(0))=0)),
    PRIMARY KEY(singleton),
    CHECK((pending_base_disk_revision IS NULL AND pending_candidate_disk_revision IS NULL AND pending_rules_json IS NULL) OR (pending_base_disk_revision IS NOT NULL AND pending_candidate_disk_revision IS NOT NULL AND pending_rules_json IS NOT NULL))
);

-- stage: publication_singleton
INSERT INTO allocation_publication(singleton,next_epoch) VALUES(1,1);

-- stage: rule_epochs_table
CREATE TABLE allocation_rule_epochs (
    endpoint_id TEXT NOT NULL CHECK(typeof(endpoint_id)='text' AND length(CAST(endpoint_id AS BLOB)) BETWEEN 1 AND 64 AND endpoint_id GLOB '[a-z0-9]*' AND endpoint_id NOT GLOB '*[^a-z0-9._-]*' AND instr(endpoint_id,char(0))=0),
    group_id TEXT NOT NULL CHECK(typeof(group_id)='text' AND length(CAST(group_id AS BLOB)) BETWEEN 1 AND 64 AND group_id GLOB '[a-z0-9]*' AND group_id NOT GLOB '*[^a-z0-9._-]*' AND instr(group_id,char(0))=0),
    fingerprint TEXT NOT NULL CHECK(typeof(fingerprint)='text' AND length(CAST(fingerprint AS BLOB))=64 AND fingerprint NOT GLOB '*[^0-9a-f]*' AND instr(fingerprint,char(0))=0),
    epoch INTEGER NOT NULL CHECK(typeof(epoch)='integer' AND epoch>=1),
    PRIMARY KEY(endpoint_id,group_id)
);

-- stage: bindings_table
CREATE TABLE allocation_bindings (
    session_hash TEXT NOT NULL CHECK(typeof(session_hash)='text' AND length(CAST(session_hash AS BLOB))=64 AND session_hash NOT GLOB '*[^0-9a-f]*' AND instr(session_hash,char(0))=0),
    endpoint_id TEXT NOT NULL CHECK(typeof(endpoint_id)='text' AND length(CAST(endpoint_id AS BLOB)) BETWEEN 1 AND 64 AND endpoint_id GLOB '[a-z0-9]*' AND endpoint_id NOT GLOB '*[^a-z0-9._-]*' AND instr(endpoint_id,char(0))=0),
    group_id TEXT NOT NULL CHECK(typeof(group_id)='text' AND length(CAST(group_id AS BLOB)) BETWEEN 1 AND 64 AND group_id GLOB '[a-z0-9]*' AND group_id NOT GLOB '*[^a-z0-9._-]*' AND instr(group_id,char(0))=0),
    member_kind TEXT NOT NULL CHECK(typeof(member_kind)='text' AND member_kind IN ('provider','group')),
    member_id TEXT NOT NULL CHECK(typeof(member_id)='text' AND length(CAST(member_id AS BLOB)) BETWEEN 1 AND 64 AND member_id GLOB '[a-z0-9]*' AND member_id NOT GLOB '*[^a-z0-9._-]*' AND instr(member_id,char(0))=0),
    rule_epoch INTEGER NOT NULL CHECK(typeof(rule_epoch)='integer' AND rule_epoch>=1),
    revision INTEGER NOT NULL CHECK(typeof(revision)='integer' AND revision>=1),
    PRIMARY KEY(session_hash,endpoint_id,group_id),
    FOREIGN KEY(session_hash,endpoint_id) REFERENCES session_bindings(session_hash,endpoint_id) ON DELETE CASCADE
);

-- stage: continuations_table
CREATE TABLE allocation_continuations (
    session_hash TEXT NOT NULL CHECK(typeof(session_hash)='text' AND length(CAST(session_hash AS BLOB))=64 AND session_hash NOT GLOB '*[^0-9a-f]*' AND instr(session_hash,char(0))=0),
    endpoint_id TEXT NOT NULL CHECK(typeof(endpoint_id)='text' AND length(CAST(endpoint_id AS BLOB)) BETWEEN 1 AND 64 AND endpoint_id GLOB '[a-z0-9]*' AND endpoint_id NOT GLOB '*[^a-z0-9._-]*' AND instr(endpoint_id,char(0))=0),
    provider_id TEXT NOT NULL CHECK(typeof(provider_id)='text' AND length(CAST(provider_id AS BLOB)) BETWEEN 1 AND 64 AND provider_id GLOB '[a-z0-9]*' AND provider_id NOT GLOB '*[^a-z0-9._-]*' AND instr(provider_id,char(0))=0),
    model_id TEXT NOT NULL CHECK(typeof(model_id)='text' AND length(CAST(model_id AS BLOB)) BETWEEN 1 AND 64 AND model_id GLOB '[a-z0-9]*' AND model_id NOT GLOB '*[^a-z0-9._-]*' AND instr(model_id,char(0))=0),
    head_request_id TEXT NOT NULL CHECK(typeof(head_request_id)='text' AND length(CAST(head_request_id AS BLOB))=32 AND head_request_id NOT GLOB '*[^0-9a-f]*' AND instr(head_request_id,char(0))=0),
    path_json TEXT NOT NULL CHECK(typeof(path_json)='text' AND length(CAST(path_json AS BLOB))<=65536 AND json_valid(path_json) AND json_type(path_json)='object' AND instr(path_json,char(0))=0),
    PRIMARY KEY(session_hash,endpoint_id),
    FOREIGN KEY(session_hash,endpoint_id) REFERENCES session_bindings(session_hash,endpoint_id) ON DELETE CASCADE
);

-- stage: request_allocations_table
CREATE TABLE request_allocations (
    request_id TEXT NOT NULL CHECK(typeof(request_id)='text' AND length(CAST(request_id AS BLOB))=32 AND request_id NOT GLOB '*[^0-9a-f]*' AND instr(request_id,char(0))=0),
    record_json TEXT NOT NULL CHECK(typeof(record_json)='text' AND length(CAST(record_json AS BLOB))<=65536 AND json_valid(record_json) AND json_type(record_json)='object' AND instr(record_json,char(0))=0),
    PRIMARY KEY(request_id),
    FOREIGN KEY(request_id) REFERENCES request_records(request_id) ON DELETE CASCADE
);
