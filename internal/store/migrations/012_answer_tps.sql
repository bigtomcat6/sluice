-- Answer-text TPS facts for new records only. Each column is nullable with no
-- default and no backfill: a pre-012 row keeps NULL (unknown), never a
-- fabricated zero. reasoning_tokens is the provider-reported reasoning count;
-- first_text_at_ms is the first delivered answer-text moment; and
-- answer_generation_ms is the frozen delivery window. All are non-negative.
-- stage: records_answer_tps
ALTER TABLE request_records ADD COLUMN reasoning_tokens INTEGER CHECK(reasoning_tokens IS NULL OR (typeof(reasoning_tokens)='integer' AND reasoning_tokens>=0));
ALTER TABLE request_records ADD COLUMN first_text_at_ms INTEGER CHECK(first_text_at_ms IS NULL OR (typeof(first_text_at_ms)='integer' AND first_text_at_ms>=0));
ALTER TABLE request_records ADD COLUMN answer_generation_ms INTEGER CHECK(answer_generation_ms IS NULL OR (typeof(answer_generation_ms)='integer' AND answer_generation_ms>=0));

-- stage: attempts_answer_tps
ALTER TABLE request_attempts ADD COLUMN reasoning_tokens INTEGER CHECK(reasoning_tokens IS NULL OR (typeof(reasoning_tokens)='integer' AND reasoning_tokens>=0));
ALTER TABLE request_attempts ADD COLUMN first_text_at_ms INTEGER CHECK(first_text_at_ms IS NULL OR (typeof(first_text_at_ms)='integer' AND first_text_at_ms>=0));
ALTER TABLE request_attempts ADD COLUMN answer_generation_ms INTEGER CHECK(answer_generation_ms IS NULL OR (typeof(answer_generation_ms)='integer' AND answer_generation_ms>=0));
