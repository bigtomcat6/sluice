/* Sluice decision codec C ABI. Version 1. */
#ifndef SLUICE_FFI_H
#define SLUICE_FFI_H

#include <stddef.h>
#include <stdint.h>

#ifdef __cplusplus
extern "C" {
#endif

#define SLUICE_FFI_ABI_VERSION 1u
#define SLUICE_FFI_MAX_IO_BYTES (32u * 1024u * 1024u)

#define SLUICE_FFI_STATUS_OK 0u
#define SLUICE_FFI_STATUS_INVALID_ARGUMENT 1u
#define SLUICE_FFI_STATUS_TOO_LARGE 2u
#define SLUICE_FFI_STATUS_PANIC 3u

#define SLUICE_FFI_CODE_NONE 0u
#define SLUICE_FFI_CODE_INVALID_JSON 1u
#define SLUICE_FFI_CODE_INVALID_BODY 2u
#define SLUICE_FFI_CODE_UNSUPPORTED_FEATURE 3u
#define SLUICE_FFI_CODE_UPSTREAM_FAILED 4u
#define SLUICE_FFI_CODE_CONTENT_BLOCKED 5u
#define SLUICE_FFI_CODE_UPSTREAM_REJECTED 6u

#define SLUICE_FFI_FLAG_DANGER_ZONE_IMAGES 1u

#define SLUICE_FFI_CAP_IMAGES 1u
#define SLUICE_FFI_CAP_STRUCTURED 2u
#define SLUICE_FFI_CAP_BOXES 4u
#define SLUICE_FFI_CAP_EXACT_MODEL 8u

/* On status 200 data/len own the translated body. On a non-200 codec outcome
 * they own an optional UTF-8 diagnostic sentence naming the question, field and
 * limit or constraint. The caller copies and frees the pair in either case. */
typedef struct SluiceOutput {
    uint8_t *data;
    size_t len;
    uint16_t status;
    uint32_t code;
    uint16_t upstream_status;
    uint32_t flags;
    uint32_t usage_present;
    int64_t input_tokens;
    int64_t output_tokens;
    int64_t total_tokens;
    int64_t cached_tokens;
    int64_t cache_write_tokens;
    int64_t reasoning_tokens;
} SluiceOutput;

uint32_t sluice_ffi_abi_version(void);
void sluice_ffi_buffer_free(uint8_t *data, size_t len);

uint32_t sluice_decision_translate_request(
    const uint8_t *source_id, size_t source_id_len,
    const uint8_t *target_id, size_t target_id_len,
    const uint8_t *model, size_t model_len,
    const uint8_t *source_body, size_t source_body_len,
    uint32_t capability_bits,
    SluiceOutput *out);

uint32_t sluice_decision_translate_response(
    const uint8_t *upstream_id, size_t upstream_id_len,
    const uint8_t *client_id, size_t client_id_len,
    const uint8_t *model, size_t model_len,
    const uint8_t *client_body, size_t client_body_len,
    const uint8_t *upstream_body, size_t upstream_body_len,
    uint32_t capability_bits,
    SluiceOutput *out);

uint32_t sluice_decision_translate_error(
    const uint8_t *upstream_id, size_t upstream_id_len,
    const uint8_t *client_id, size_t client_id_len,
    uint16_t upstream_status,
    const uint8_t *upstream_body, size_t upstream_body_len,
    SluiceOutput *out);

/* Additive conversation request operation. It does not change the decision ABI
 * version, layout or 32 MiB bound. The input body and the serialized output are
 * independently bounded by the admitted hard_cap (at most 512 MiB). Options are
 * independently bounded to 1 MiB and carry metadata independently to 512 MiB;
 * the parts are never summed into an aggregate. On status 200 data/len own the
 * encoded request. On a non-200 codec outcome data/len own an optional fixed
 * diagnostic and field/field_len own an optional safe fixed field name. Every
 * non-null pair is freed once with sluice_ffi_buffer_free. */
#define SLUICE_CONVERSATION_MAX_IO_BYTES (512u * 1024u * 1024u)
#define SLUICE_CONVERSATION_MAX_OPTIONS_BYTES (1024u * 1024u)
#define SLUICE_CONVERSATION_MAX_CARRY_BYTES (512u * 1024u * 1024u)

#define SLUICE_CONVERSATION_CODE_NONE 0u
#define SLUICE_CONVERSATION_CODE_UNSUPPORTED_FEATURE 1u
#define SLUICE_CONVERSATION_CODE_INVALID_TOOL_CALL_ID 2u
#define SLUICE_CONVERSATION_CODE_MISSING_MAX_TOKENS 3u
#define SLUICE_CONVERSATION_CODE_INVALID_BODY 4u
#define SLUICE_CONVERSATION_CODE_TOO_LARGE 5u
#define SLUICE_CONVERSATION_CODE_CARRY_STATE 6u
#define SLUICE_CONVERSATION_CODE_STREAM_CHANGED 7u

#define SLUICE_CONVERSATION_FLAG_HINT_DROPPED 1u
#define SLUICE_CONVERSATION_FLAG_UNSUPPORTED_FIELD 2u

/* Fixed request-loss bits. On success they carry the completed restore and
 * encoder losses. On a post-restore bound/encode failure they carry only the
 * completed restore losses; a restore failure carries none. */
#define SLUICE_CONVERSATION_LOSS_THINKING 1u
#define SLUICE_CONVERSATION_LOSS_THINKING_SIGNATURE 2u

typedef struct SluiceConversationOutput {
    uint8_t *data;
    size_t len;
    uint8_t *field;
    size_t field_len;
    uint16_t status;
    uint32_t code;
    uint32_t flags;
    uint32_t losses;
} SluiceConversationOutput;

uint32_t sluice_conversation_request_v1(
    const uint8_t *source_id, size_t source_id_len,
    const uint8_t *target_id, size_t target_id_len,
    const uint8_t *options_json, size_t options_json_len,
    const uint8_t *carry_json, size_t carry_json_len,
    const uint8_t *body, size_t body_len,
    size_t hard_cap,
    SluiceConversationOutput *out);


/* --- F2b coupled event codec (inactive pilot), independent of ABI_VERSION ---
 *
 * This additive surface does not change the decision ABI version, the decision
 * output layout, or the conversation request schema.
 *
 * The stream handle is single-owner. The caller copies every record or frame it
 * retains: `data` points into Rust-owned memory that is valid only until the
 * next call writing the same arena, or until the handle is freed. Materialized
 * records and encode-step frames use a little-endian, versioned byte format.
 */
#define SLUICE_EVENT_CODEC_FORMAT_VERSION 1u
#define SLUICE_EVENT_CODEC_MAX_CHUNK_BYTES (8u * 1024u * 1024u)
#define SLUICE_EVENT_CODEC_MAX_RECORDS_BLOB_BYTES (8u * 1024u * 1024u)
#define SLUICE_EVENT_CODEC_MAX_STEP_BYTES (32u * 1024u * 1024u)

#define SLUICE_EVENT_DECODE_FRAME 1u
#define SLUICE_EVENT_DECODE_NEED_INPUT 2u
#define SLUICE_EVENT_DECODE_END 3u

#define SLUICE_EVENT_FLAG_SOURCE_TERMINAL 1u
#define SLUICE_EVENT_ENCODE_SEMANTIC 1u
#define SLUICE_EVENT_ENCODE_TERMINAL 2u

#define SLUICE_EVENT_CODE_NONE 0u
#define SLUICE_EVENT_CODE_MALFORMED 1u
#define SLUICE_EVENT_CODE_TRUNCATED 2u
#define SLUICE_EVENT_CODE_UNSUPPORTED_SOURCE 3u
#define SLUICE_EVENT_CODE_UNREPRESENTABLE 4u
#define SLUICE_EVENT_CODE_ORDER 5u
#define SLUICE_EVENT_CODE_STATE 6u
#define SLUICE_EVENT_CODE_BACKPRESSURE 7u
#define SLUICE_EVENT_CODE_TOO_LARGE 8u
#define SLUICE_EVENT_CODE_UPSTREAM_FAILED 9u

typedef struct SluiceEventStream SluiceEventStream;

typedef struct SluiceEventDecodeOutput {
    uint8_t *data;
    size_t len;
    uint64_t frame_index;
    size_t consumed;
    uint16_t state;
    uint16_t reserved;
    uint32_t code;
    uint32_t detail;
    uint32_t flags;
} SluiceEventDecodeOutput;

typedef struct SluiceEventEncodeOutput {
    uint8_t *data;
    size_t len;
    uint32_t flags;
    uint32_t code;
    uint32_t detail;
    uint32_t reserved;
} SluiceEventEncodeOutput;

/* Byte-format version, checked by startup Verify independently of the ABI. */
uint32_t sluice_event_codec_format_v1(void);

/* Source and target ids are the conversation protocol ids. The public model is
 * the client-visible model; response_id is the runtime's stable response id. */
uint32_t sluice_event_stream_new_v1(
    const uint8_t *source_id, size_t source_id_len,
    const uint8_t *target_id, size_t target_id_len,
    const uint8_t *public_model, size_t public_model_len,
    const uint8_t *response_id, size_t response_id_len,
    SluiceEventStream **out);

void sluice_event_stream_free_v1(SluiceEventStream *stream);

/* Feed one chunk. `eof` is 0/1. A non-zero code carries a fixed typed error. */
uint32_t sluice_event_decode_next_v1(
    SluiceEventStream *stream,
    const uint8_t *chunk, size_t chunk_len,
    uint32_t eof,
    SluiceEventDecodeOutput *out);

/* Pass records=NULL for the retained decoded record, or one versioned record
 * envelope to encode a materialized rewrite. */
uint32_t sluice_event_encode_one_v1(
    SluiceEventStream *stream,
    uint64_t index,
    const uint8_t *records, size_t records_len,
    SluiceEventEncodeOutput *out);

/* Flush the target terminal after a clean EOF. */
uint32_t sluice_event_end_output_v1(
    SluiceEventStream *stream,
    SluiceEventEncodeOutput *out);

#ifdef __cplusplus
}
#endif

#endif