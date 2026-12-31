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

/* Additive conversation request operation that also returns the exact
 * attempt-local alias table, including plain aliases for ordinary long
 * Messages tool names, and exact request-loss counts the conversion built. The
 * v1 struct and symbol above stay byte-compatible and unchanged. `names_count`
 * is the exact entry count; `names`/`names_len` own the fixed little-endian
 * table documented by SLUICE_TOOL_NAMES_MAX_BYTES. Every entry keeps the legacy
 * three-string byte layout; the high bit of each alias length is the
 * custom-tool flag (0 = ordinary, 1 = Responses custom tool), and an ordinary
 * entry with an empty namespace is a plain flat alias. A table over either
 * fixed bound returns the typed conversation TOO_LARGE outcome with no body,
 * field or names pair published. The trailing `*_losses` fields are exact
 * occurrence counts; zero means absent. Every non-null pair is freed once with
 * sluice_ffi_buffer_free. An empty table has count 0 and a null pair.
 *
 * Safety precondition, identical to v1: every non-null input pointer must
 * describe a readable range for this call, and `out` must be null or point to
 * a writable SluiceConversationOutputV2 that overlaps no input range. The
 * implementation borrows inputs and writes the output through the same
 * no-overlap contract; it does not add a new runtime overlap scan to v1. */
#define SLUICE_CONVERSATION_MAX_NAMES_BYTES (1024u * 1024u)
#define SLUICE_CONVERSATION_MAX_NAMES_ENTRIES 65536u

typedef struct SluiceConversationOutputV2 {
    uint8_t *data;
    size_t len;
    uint8_t *field;
    size_t field_len;
    uint16_t status;
    uint32_t code;
    uint32_t flags;
    uint32_t losses;
    uint8_t *names;
    size_t names_len;
    uint32_t names_count;
    uint32_t reserved;
    /* Exact occurrence counts for the fixed request-loss categories. The v1
     * struct never carried these; zero means absent. */
    uint32_t thinking_losses;
    uint32_t thinking_signature_losses;
    uint32_t hint_field_losses;
    uint32_t cache_control_losses;
    uint32_t tool_error_losses;
    uint32_t compaction_losses;
    uint32_t prompt_cache_options_losses;
    uint32_t prompt_cache_retention_losses;
} SluiceConversationOutputV2;

uint32_t sluice_conversation_request_v2(
    const uint8_t *source_id, size_t source_id_len,
    const uint8_t *target_id, size_t target_id_len,
    const uint8_t *options_json, size_t options_json_len,
    const uint8_t *carry_json, size_t carry_json_len,
    const uint8_t *body, size_t body_len,
    size_t hard_cap,
    SluiceConversationOutputV2 *out);


/* --- Bounded typed failure evidence (ordinary non-stream rejection support), independent of
 * ABI_VERSION ---
 *
 * The protocol and transport position are inputs; the payload can never select
 * them. The projection carries the finite typed evidence the existing Go
 * failure reader consumes, not health scope, fallback, cooldown or any
 * configured-provider rule.
 *
 * On STATUS_OK the scalar fields carry the typed projection. `message`/`len`
 * own an optional transient upstream message and `usage`/`usage_len` own the
 * optional raw top-level usage token of a non-2xx HTTP body, including an
 * explicit `null`. Both are independent owned copies: the caller copies what
 * it retains and frees each non-null pair once with sluice_ffi_buffer_free.
 * The message must never be persisted, logged or returned to a client without
 * the caller's existing sanitization and transient-sink rules.
 *
 * Flags are fixed bits. `chat_status_candidate` is meaningful only when
 * SLUICE_FAILURE_FLAG_CHAT_STATUS_CANDIDATE is set; `message_index` is
 * meaningful only when SLUICE_FAILURE_FLAG_UNKNOWN_MESSAGE_INDEX is set.
 * SLUICE_FAILURE_FLAG_INSUFFICIENT_CREDITS_SHAPE is payload-only: it proves the
 * exact request-shaped denial triple in one owning object, while the caller
 * keeps its official-provider, actual-status and veto/quota gates.
 * SLUICE_FAILURE_FLAG_REQUEST_BODY_TOO_LARGE is the exact structured
 * request-body-size marker, separate from the broader image-refusal veto; the
 * caller keeps it terminal and health-neutral.
 * Evidence id 3 is the native-protocol source; the Go wrapper maps it onto the
 * existing Go value 4.
 */
#define SLUICE_FAILURE_EVIDENCE_FORMAT_VERSION 3u
#define SLUICE_FAILURE_EVIDENCE_MAX_UNIT_BYTES (64u * 1024u)

#define SLUICE_FAILURE_ORIGIN_HTTP_RESPONSE 0u
#define SLUICE_FAILURE_ORIGIN_SUCCESS_BODY 1u
#define SLUICE_FAILURE_ORIGIN_STREAM_FRAME 2u

#define SLUICE_FAILURE_EVENT_NONE 0u
#define SLUICE_FAILURE_EVENT_ERROR 1u
#define SLUICE_FAILURE_EVENT_RESPONSE_FAILED 2u

#define SLUICE_FAILURE_FLAG_AMBIGUOUS_403 1u
#define SLUICE_FAILURE_FLAG_DECLARED 2u
#define SLUICE_FAILURE_FLAG_PROVISIONAL 4u
#define SLUICE_FAILURE_FLAG_CONTEXT_OVERFLOW 8u
#define SLUICE_FAILURE_FLAG_RATE_LIMIT_SIGNAL 16u
#define SLUICE_FAILURE_FLAG_QUOTA_SIGNAL 32u
#define SLUICE_FAILURE_FLAG_IMAGE_REFUSAL_VETO 64u
#define SLUICE_FAILURE_FLAG_INVALID_ENCRYPTED_CONTENT 128u
#define SLUICE_FAILURE_FLAG_CHAT_STATUS_CANDIDATE 256u
#define SLUICE_FAILURE_FLAG_UNKNOWN_MESSAGE_INDEX 512u
#define SLUICE_FAILURE_FLAG_INSUFFICIENT_CREDITS_SHAPE 1024u
#define SLUICE_FAILURE_FLAG_REQUEST_BODY_TOO_LARGE 2048u

#define SLUICE_FAILURE_CLASS_NONE 0u
#define SLUICE_FAILURE_CLASS_REQUEST 1u
#define SLUICE_FAILURE_CLASS_CONTEXT 2u
#define SLUICE_FAILURE_CLASS_CONTENT 3u
#define SLUICE_FAILURE_CLASS_UNKNOWN_401 4u
#define SLUICE_FAILURE_CLASS_UNKNOWN_402 5u
#define SLUICE_FAILURE_CLASS_UNKNOWN_403 6u
#define SLUICE_FAILURE_CLASS_UNKNOWN_404 7u
#define SLUICE_FAILURE_CLASS_TEMPORARY 8u
#define SLUICE_FAILURE_CLASS_RATE_LIMIT 9u
#define SLUICE_FAILURE_CLASS_MODEL 10u
#define SLUICE_FAILURE_CLASS_CAPABILITY 11u
#define SLUICE_FAILURE_CLASS_CREDENTIAL 12u
#define SLUICE_FAILURE_CLASS_ACCOUNT 13u
#define SLUICE_FAILURE_CLASS_QUOTA 14u

#define SLUICE_FAILURE_EVIDENCE_NONE 0u
#define SLUICE_FAILURE_EVIDENCE_HTTP_STATUS 1u
#define SLUICE_FAILURE_EVIDENCE_CHAT_PROTOCOL 2u
#define SLUICE_FAILURE_EVIDENCE_NATIVE_PROTOCOL 3u

#define SLUICE_FAILURE_UNKNOWN_FIELD_NONE 0u
#define SLUICE_FAILURE_UNKNOWN_FIELD_PROMPT_CACHE_KEY 1u
#define SLUICE_FAILURE_UNKNOWN_FIELD_SAFETY_IDENTIFIER 2u
#define SLUICE_FAILURE_UNKNOWN_FIELD_STORE 3u
#define SLUICE_FAILURE_UNKNOWN_FIELD_PROMPT_CACHE_RETENTION 4u
#define SLUICE_FAILURE_UNKNOWN_FIELD_STREAM_OPTIONS 5u
#define SLUICE_FAILURE_UNKNOWN_FIELD_THINKING 6u
#define SLUICE_FAILURE_UNKNOWN_FIELD_REASONING 7u
#define SLUICE_FAILURE_UNKNOWN_FIELD_REASONING_EFFORT 8u
#define SLUICE_FAILURE_UNKNOWN_FIELD_CHAT_TEMPLATE_KWARGS 9u
#define SLUICE_FAILURE_UNKNOWN_FIELD_ENABLE_THINKING 10u
#define SLUICE_FAILURE_UNKNOWN_FIELD_REASONING_CONTENT 11u
#define SLUICE_FAILURE_UNKNOWN_FIELD_REASONING_DETAILS 12u

#define SLUICE_FAILURE_UNKNOWN_LOCATION_NONE 0u
#define SLUICE_FAILURE_UNKNOWN_LOCATION_TOP_LEVEL 1u
#define SLUICE_FAILURE_UNKNOWN_LOCATION_ASSISTANT_MESSAGE 2u
#define SLUICE_FAILURE_UNKNOWN_LOCATION_BARE 3u

typedef struct SluiceFailureOutput {
    uint8_t *message;
    size_t message_len;
    uint8_t *usage;
    size_t usage_len;
    uint8_t failure_class;
    uint8_t evidence;
    uint8_t unknown_field;
    uint8_t unknown_location;
    uint16_t chat_status_candidate;
    uint32_t flags;
    uint64_t message_index;
    uint32_t reserved;
} SluiceFailureOutput;

/* Byte-format version, checked by startup independently. */
uint32_t sluice_failure_evidence_format_v1(void);

uint32_t sluice_failure_project_v1(
    const uint8_t *protocol_id, size_t protocol_id_len,
    uint32_t origin_kind,
    uint16_t upstream_status,
    uint32_t event_kind,
    uint32_t provisional,
    const uint8_t *body, size_t body_len,
    SluiceFailureOutput *out);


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
#define SLUICE_EVENT_CODEC_FORMAT_VERSION 3u
#define SLUICE_EVENT_CODEC_MAX_CHUNK_BYTES (8u * 1024u * 1024u)
#define SLUICE_EVENT_CODEC_MAX_RECORDS_BLOB_BYTES (8u * 1024u * 1024u)
#define SLUICE_EVENT_CODEC_MAX_STEP_BYTES (32u * 1024u * 1024u)
#define SLUICE_EVENT_CODEC_MAX_EDIT_BYTES (8u * 1024u * 1024u)
#define SLUICE_EVENT_CODEC_MAX_PHASE_RECORDS 4096u
#define SLUICE_EVENT_CODEC_MAX_TRANSFORMATIONS 4096u

#define SLUICE_EVENT_DECODE_FRAME 1u
#define SLUICE_EVENT_DECODE_NEED_INPUT 2u
#define SLUICE_EVENT_DECODE_END 3u

#define SLUICE_EVENT_FLAG_SOURCE_TERMINAL 1u
#define SLUICE_EVENT_ENCODE_SEMANTIC 1u
#define SLUICE_EVENT_ENCODE_TERMINAL 2u

/* Finite fields a session emission may replace. A set bit requires its value
 * in the edit envelope and a value without its bit is rejected before any
 * downstream byte is produced. The two CLEAR bits need no value and may not be
 * combined with their corresponding value bit. */
#define SLUICE_EVENT_EDIT_TEXT 1u
#define SLUICE_EVENT_EDIT_SIGNATURE 2u
#define SLUICE_EVENT_EDIT_SIGNATURE_CLEAR 4u
#define SLUICE_EVENT_EDIT_ID 8u
#define SLUICE_EVENT_EDIT_NAME 16u
#define SLUICE_EVENT_EDIT_STOP_SEQUENCE 32u
#define SLUICE_EVENT_EDIT_STOP_SEQUENCE_CLEAR 64u
#define SLUICE_EVENT_EDIT_ALL 127u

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

typedef struct SluiceEventFrameStatus {
    uint32_t code;
    uint32_t detail;
    uint32_t reserved;
} SluiceEventFrameStatus;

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

/* Session-mode decode: return at most one frame whose record indices are live
 * handle-local references. No second frame may be decoded until
 * sluice_event_finish_frame_v1 releases the current one. */
uint32_t sluice_event_decode_frame_v1(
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

/* Flush one bounded end step after a clean EOF. Only a step with
 * SLUICE_EVENT_ENCODE_TERMINAL completes the target; a non-terminal step is a
 * prefix and the caller must call again with the same handle. */
uint32_t sluice_event_end_output_v1(
    SluiceEventStream *stream,
    SluiceEventEncodeOutput *out);

/* Emit one live session reference with a finite edit set. `edits` is NULL only
 * when `edit_mask` is zero; otherwise it is one versioned edit envelope: a
 * 48-byte little-endian header (format_version, presence, reserved, then five
 * offset/length pairs for text, signature, id, name and stop sequence) followed
 * by the UTF-8 string section. The reference is not consumed. */
uint32_t sluice_event_emit_v1(
    SluiceEventStream *stream,
    uint64_t reference,
    uint32_t edit_mask,
    const uint8_t *edits, size_t edits_len,
    SluiceEventEncodeOutput *out);

/* Encode one caller-supplied record envelope with no source reference, for a
 * synthesized record or a detached tail after a clean EOF. */
uint32_t sluice_event_emit_value_v1(
    SluiceEventStream *stream,
    const uint8_t *records, size_t records_len,
    SluiceEventEncodeOutput *out);

/* Release the remaining refs of the live session frame without emitting. The
 * returned code is zero on success or one fixed typed error code. */
uint32_t sluice_event_finish_frame_v1(
    SluiceEventStream *stream,
    SluiceEventFrameStatus *out);


/* --- Non-stream response events (ordinary native backend), independent of both
 * the decision ABI version and the stream event format ---
 *
 * The decode call returns one fixed little-endian envelope containing the
 * owned response facts, the ordered mutable parts, and the raw Responses
 * bypass metadata. The encode call consumes that same envelope after the
 * caller has rewritten parts; it never receives an upstream response document
 * to parse. On success `data`/`len` own the envelope or encoded body. On a
 * codec failure they own a fixed UTF-8 diagnostic; free the pair once with
 * `sluice_ffi_buffer_free` in either case. A null output pointer is rejected.
 * `out` must not overlap either input range. Each call overwrites `*out` and
 * never reads or frees a previous pair; free any previous `data`/`len` before
 * reusing the same struct. The fixed byte layout is documented in
 * crates/sluice-protocol/docs/response-event-codec-format.md.
 *
 * Every string is UTF-8 and every usage counter must not exceed 2^63-1. The
 * input-transformation section is limited to 32 MiB and is checked before
 * either direction allocates it.
 */
#define SLUICE_RESPONSE_EVENTS_FORMAT_VERSION 1u
/* Additive response envelope version carrying the optional tool-call
 * namespace lane at part bytes 88..96. The v1 decode/encode exports above are
 * unchanged and never accept or emit this lane. */
#define SLUICE_RESPONSE_EVENTS_FORMAT_VERSION_V2 2u
#define SLUICE_RESPONSE_EVENTS_MAX_BODY_BYTES (32u * 1024u * 1024u)
#define SLUICE_RESPONSE_EVENTS_MAX_RETAINED_BYTES (64u * 1024u * 1024u)
#define SLUICE_RESPONSE_EVENTS_MAX_ENCODED_BYTES (32u * 1024u * 1024u)
#define SLUICE_RESPONSE_EVENTS_MAX_PARTS 4096u
#define SLUICE_RESPONSE_EVENTS_MAX_EVENTS_BYTES \
    (((64u + 32u + 32u) * 1024u * 1024u) + (4096u * 128u) + 112u)

#define SLUICE_RESPONSE_EVENTS_CODE_NONE 0u
#define SLUICE_RESPONSE_EVENTS_CODE_MALFORMED 1u
#define SLUICE_RESPONSE_EVENTS_CODE_DUPLICATE_KEY 2u
#define SLUICE_RESPONSE_EVENTS_CODE_TOO_LARGE 3u
#define SLUICE_RESPONSE_EVENTS_CODE_UNSUPPORTED 4u
#define SLUICE_RESPONSE_EVENTS_CODE_UPSTREAM_FAILED 5u
#define SLUICE_RESPONSE_EVENTS_CODE_UNMAPPED_FINISH 6u
#define SLUICE_RESPONSE_EVENTS_CODE_INVALID_TOOL_CALL_ID 7u
#define SLUICE_RESPONSE_EVENTS_CODE_UNREPRESENTABLE 8u
#define SLUICE_RESPONSE_EVENTS_CODE_VERSION 9u

typedef struct SluiceResponseEventsOutput {
    uint8_t *data;
    size_t len;
    uint32_t code;
    uint32_t reserved;
} SluiceResponseEventsOutput;

/* Byte-format version, checked by startup Verify independently. */
uint32_t sluice_response_events_format_v1(void);

/* Additive namespace-carrying envelope version, checked independently. */
uint32_t sluice_response_events_format_v2(void);

/* source_id is a conversation protocol id. */
uint32_t sluice_response_events_decode_v1(
    const uint8_t *source_id, size_t source_id_len,
    const uint8_t *body, size_t body_len,
    SluiceResponseEventsOutput *out);

/* Additive decode that accepts and emits the v2 namespace envelope. Inputs and
 * `out` follow the same no-overlap precondition as decode_v1. */
uint32_t sluice_response_events_decode_v2(
    const uint8_t *source_id, size_t source_id_len,
    const uint8_t *body, size_t body_len,
    SluiceResponseEventsOutput *out);

/* Strict decode with Chat output images for Chat-to-Responses/Messages only.
 * Same envelope and preconditions as decode_v2. */
uint32_t sluice_response_events_decode_cross_v2(
    const uint8_t *source_id, size_t source_id_len,
    const uint8_t *body, size_t body_len,
    SluiceResponseEventsOutput *out);

/* target_id is a conversation protocol id; events is the fixed envelope. */
uint32_t sluice_response_events_encode_v1(
    const uint8_t *target_id, size_t target_id_len,
    const uint8_t *events, size_t events_len,
    SluiceResponseEventsOutput *out);

/*
 * Legacy same-wire Chat projection (ordinary backend). `stream` is 0 (one whole
 * body) or 1 (one SSE data payload). A one-shot call validates one stream frame
 * in isolation; use the streaming handle below when cross-frame tool identity
 * must be preserved. `reasoning_field` is the configured upstream reasoning
 * member; empty selects canonical reasoning_content.
 *
 * On success data/len own the fixed projection envelope. On a codec failure
 * they own a fixed UTF-8 sentence, except SHAPE, which owns a 48-byte
 * diagnostic followed by its fixed protocol field name, and REASONING_COLLISION,
 * which owns a 12-byte diagnostic followed by the declared-model bytes returned
 * before the mapping failed. Free either pair once with
 * sluice_ffi_buffer_free. The sentence and shape
 * diagnostic carry no upstream value; the collision diagnostic carries only
 * the declared model fact.
 *
 * `out` must not overlap either input range. Each call overwrites *out and
 * never frees a previous pair; free any previous data/len before reusing the
 * same struct.
 *
 * The projection envelope carries model/usage/error facts, the legacy-observed
 * non-null top-level usage token, answer and tool-order facts, ordered occurrence facts
 * with immutable occurrence IDs, and either an unchanged-passthrough flag or
 * the Rust-encoded replacement data payload. Each string is UTF-8 and every
 * usage counter is at most 2^63-1.
 */
#define SLUICE_CHAT_RESPONSE_FORMAT_VERSION 3u
#define SLUICE_CHAT_RESPONSE_MAX_STREAM_BYTES (1u * 1024u * 1024u)
#define SLUICE_CHAT_RESPONSE_MAX_BODY_BYTES (32u * 1024u * 1024u)
#define SLUICE_CHAT_RESPONSE_MAX_REASONING_FIELD_BYTES 1024u
#define SLUICE_CHAT_RESPONSE_MAX_MODEL_BYTES 256u
#define SLUICE_CHAT_RESPONSE_MAX_OCCURRENCES 65536u
#define SLUICE_CHAT_RESPONSE_MAX_RETAINED_BYTES (64u * 1024u * 1024u)
#define SLUICE_CHAT_RESPONSE_MAX_REWRITTEN_BYTES (32u * 1024u * 1024u)
#define SLUICE_CHAT_RESPONSE_MAX_RAW_USAGE_BYTES (32u * 1024u * 1024u)
#define SLUICE_CHAT_RESPONSE_MAX_PROJECTION_BYTES \
    (((64u + 32u + 32u) * 1024u * 1024u) + (65536u * 64u) + 128u)
#define SLUICE_CHAT_RESPONSE_DIAGNOSTIC_BYTES 48u
#define SLUICE_CHAT_RESPONSE_MAX_FIELD_BYTES 64u
/* Reasoning-collision diagnostic: u32 format version, u8 model state (0 absent,
 * 1 declared, 2 invalid), three zero reserved bytes, u32 model length, model. */
#define SLUICE_CHAT_RESPONSE_COLLISION_BYTES 12u
#define SLUICE_CHAT_RESPONSE_MAX_COLLISION_BYTES \
    (SLUICE_CHAT_RESPONSE_COLLISION_BYTES + SLUICE_CHAT_RESPONSE_MAX_MODEL_BYTES)

#define SLUICE_CHAT_RESPONSE_CODE_NONE 0u
#define SLUICE_CHAT_RESPONSE_CODE_MALFORMED 1u
#define SLUICE_CHAT_RESPONSE_CODE_VERSION 2u
#define SLUICE_CHAT_RESPONSE_CODE_TOO_LARGE 3u
#define SLUICE_CHAT_RESPONSE_CODE_SHAPE 4u
#define SLUICE_CHAT_RESPONSE_CODE_REASONING_COLLISION 5u

typedef struct SluiceChatResponseOutput {
    uint8_t *data;
    size_t len;
    uint32_t code;
    uint32_t reserved;
} SluiceChatResponseOutput;

/* Byte-format version, checked by startup Verify independently. */
uint32_t sluice_chat_response_format_v1(void);

uint32_t sluice_chat_response_project_v1(
    uint32_t stream,
    const uint8_t *reasoning_field, size_t reasoning_field_len,
    const uint8_t *data, size_t data_len,
    SluiceChatResponseOutput *out);

/*
 * One single-owner streaming projector. It preserves the cross-frame tool
 * identity state, so frames must be projected in order and the handle freed
 * exactly once. A null handle is rejected by project and ignored by free.
 */
typedef struct SluiceChatResponseStream SluiceChatResponseStream;

uint32_t sluice_chat_response_stream_new_v1(
    const uint8_t *reasoning_field, size_t reasoning_field_len,
    SluiceChatResponseStream **out);

uint32_t sluice_chat_response_stream_project_v1(
    SluiceChatResponseStream *handle,
    const uint8_t *data, size_t data_len,
    SluiceChatResponseOutput *out);

void sluice_chat_response_stream_free_v1(SluiceChatResponseStream *handle);

#ifdef __cplusplus
}
#endif

#endif
