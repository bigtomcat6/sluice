-- Request-scoped logical client session. Both columns are nullable and shared
-- by exactly one admitted request, retained and deleted with that request row;
-- they are never copied into the calendar, logs, diagnostics or aggregates.
-- NULL means unknown, which includes every pre-013 row. A present pair must be
-- complete: client 'opencode' plus a bounded printable-ASCII logical id, so a
-- half-written or foreign value is refused at the SQL boundary.
-- GLOB matching stops at an embedded NUL byte, so NUL is refused bytewise as
-- well; otherwise 'ses_a<NUL>tail' would hide a non-printable tail from GLOB.
-- stage: records_client_session
ALTER TABLE request_records ADD COLUMN client_session_client TEXT CHECK(client_session_client IS NULL OR client_session_client='opencode');
ALTER TABLE request_records ADD COLUMN client_session_id TEXT CHECK((client_session_id IS NULL AND client_session_client IS NULL) OR (client_session_id IS NOT NULL AND client_session_client IS 'opencode' AND typeof(client_session_id)='text' AND instr(client_session_id,char(0))=0 AND length(CAST(client_session_id AS BLOB)) BETWEEN 1 AND 256 AND client_session_id NOT GLOB '*[^!-~]*' AND instr(client_session_id,',')=0));
