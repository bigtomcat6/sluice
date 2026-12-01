-- Diagnostic declarations only. Existing rows stay NULL (unobserved).
-- stage: request_response_model
ALTER TABLE request_records ADD COLUMN response_model TEXT CHECK(response_model IS NULL OR (typeof(response_model)='text' AND length(CAST(response_model AS BLOB))<=4096));

-- stage: attempt_response_model
ALTER TABLE request_attempts ADD COLUMN response_model TEXT CHECK(response_model IS NULL OR (typeof(response_model)='text' AND length(CAST(response_model AS BLOB))<=4096));
