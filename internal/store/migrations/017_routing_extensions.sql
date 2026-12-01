-- Migration 017: routing-extension request and attempt facts. Every column is
-- nullable and has no default; pre-existing rows stay byte-compatible and every
-- feature writes only its own fact when it is enabled. No SQLite object is
-- rebuilt and no index changes.
-- stage: request_extras
ALTER TABLE request_records ADD COLUMN patience_wait_ms INTEGER CHECK(patience_wait_ms IS NULL OR (typeof(patience_wait_ms)='integer' AND patience_wait_ms>=0));
ALTER TABLE request_records ADD COLUMN image_fallback TEXT CHECK(image_fallback IS NULL OR (typeof(image_fallback)='text' AND image_fallback IN ('note','describe')));
ALTER TABLE request_records ADD COLUMN images_described INTEGER CHECK(images_described IS NULL OR (typeof(images_described)='integer' AND images_described>=0));
ALTER TABLE request_records ADD COLUMN images_described_cached INTEGER CHECK(images_described_cached IS NULL OR (typeof(images_described_cached)='integer' AND images_described_cached>=0));
ALTER TABLE request_records ADD COLUMN describer_provider_id TEXT CHECK(describer_provider_id IS NULL OR (typeof(describer_provider_id)='text' AND length(CAST(describer_provider_id AS BLOB)) BETWEEN 1 AND 64 AND describer_provider_id GLOB '[a-z0-9]*' AND describer_provider_id NOT GLOB '*[^a-z0-9._-]*' AND instr(describer_provider_id,char(0))=0));
ALTER TABLE request_records ADD COLUMN describer_model_id TEXT CHECK(describer_model_id IS NULL OR (typeof(describer_model_id)='text' AND length(CAST(describer_model_id AS BLOB)) BETWEEN 1 AND 64 AND describer_model_id GLOB '[a-z0-9]*' AND describer_model_id NOT GLOB '*[^a-z0-9._-]*' AND instr(describer_model_id,char(0))=0));
ALTER TABLE request_records ADD COLUMN describer_prompt_tokens INTEGER CHECK(describer_prompt_tokens IS NULL OR (typeof(describer_prompt_tokens)='integer' AND describer_prompt_tokens>=0));
ALTER TABLE request_records ADD COLUMN describer_output_tokens INTEGER CHECK(describer_output_tokens IS NULL OR (typeof(describer_output_tokens)='integer' AND describer_output_tokens>=0));
ALTER TABLE request_records ADD COLUMN describer_ms INTEGER CHECK(describer_ms IS NULL OR (typeof(describer_ms)='integer' AND describer_ms>=0));
ALTER TABLE request_records ADD COLUMN ctx_system_tokens INTEGER CHECK(ctx_system_tokens IS NULL OR (typeof(ctx_system_tokens)='integer' AND ctx_system_tokens>=0));
ALTER TABLE request_records ADD COLUMN ctx_tools_tokens INTEGER CHECK(ctx_tools_tokens IS NULL OR (typeof(ctx_tools_tokens)='integer' AND ctx_tools_tokens>=0));
ALTER TABLE request_records ADD COLUMN ctx_read_tokens INTEGER CHECK(ctx_read_tokens IS NULL OR (typeof(ctx_read_tokens)='integer' AND ctx_read_tokens>=0));
ALTER TABLE request_records ADD COLUMN ctx_tool_result_tokens INTEGER CHECK(ctx_tool_result_tokens IS NULL OR (typeof(ctx_tool_result_tokens)='integer' AND ctx_tool_result_tokens>=0));
ALTER TABLE request_records ADD COLUMN ctx_conversation_tokens INTEGER CHECK(ctx_conversation_tokens IS NULL OR (typeof(ctx_conversation_tokens)='integer' AND ctx_conversation_tokens>=0));
ALTER TABLE request_records ADD COLUMN ctx_image_tokens INTEGER CHECK(ctx_image_tokens IS NULL OR (typeof(ctx_image_tokens)='integer' AND ctx_image_tokens>=0));

-- stage: attempt_extras
ALTER TABLE request_attempts ADD COLUMN first_token_deadline_ms INTEGER CHECK(first_token_deadline_ms IS NULL OR (typeof(first_token_deadline_ms)='integer' AND first_token_deadline_ms>=0));
ALTER TABLE request_attempts ADD COLUMN upstream_whole INTEGER CHECK(upstream_whole IS NULL OR (typeof(upstream_whole)='integer' AND upstream_whole BETWEEN 0 AND 1));
