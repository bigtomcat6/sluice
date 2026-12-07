/* Bounded legacy Chat edited-occurrence renderer. Additive to ffi.h. */
#ifndef SLUICE_CHAT_RESPONSE_RENDER_H
#define SLUICE_CHAT_RESPONSE_RENDER_H

#include <stddef.h>
#include <stdint.h>

#include "ffi.h"

#ifdef __cplusplus
extern "C" {
#endif

#define SLUICE_CHAT_RENDER_FORMAT_VERSION 2u
#define SLUICE_CHAT_RENDER_HEADER_BYTES 32u
#define SLUICE_CHAT_RENDER_RESULT_HEADER_BYTES 16u
#define SLUICE_CHAT_RENDER_MAX_OCCURRENCES SLUICE_CHAT_RESPONSE_MAX_OCCURRENCES
#define SLUICE_CHAT_RENDER_MAX_STRING_BYTES SLUICE_CHAT_RESPONSE_MAX_RETAINED_BYTES
#define SLUICE_CHAT_RENDER_MAX_FRAMES (1u * 1024u * 1024u)
#define SLUICE_CHAT_RENDER_MAX_REQUEST_BYTES \
    (SLUICE_CHAT_RENDER_HEADER_BYTES + \
     (SLUICE_CHAT_RENDER_MAX_OCCURRENCES * 64u) + \
     SLUICE_CHAT_RENDER_MAX_STRING_BYTES + \
     SLUICE_CHAT_RESPONSE_MAX_BODY_BYTES + \
     SLUICE_CHAT_RESPONSE_MAX_REASONING_FIELD_BYTES)
#define SLUICE_CHAT_RENDER_MAX_RESULT_BYTES \
    (SLUICE_CHAT_RENDER_RESULT_HEADER_BYTES + \
     (SLUICE_CHAT_RENDER_MAX_FRAMES * 4u) + \
     SLUICE_CHAT_RESPONSE_MAX_BODY_BYTES)

/* Stable render failure codes. They are independent of the projection code
 * vocabulary in ffi.h. */
#define SLUICE_CHAT_RENDER_ISSUE_NONE 0u
#define SLUICE_CHAT_RENDER_ISSUE_FOREIGN_ID 1u
#define SLUICE_CHAT_RENDER_ISSUE_DUPLICATE_ID 2u
#define SLUICE_CHAT_RENDER_ISSUE_STALE_ID 3u
#define SLUICE_CHAT_RENDER_ISSUE_MISSING_ID 4u
#define SLUICE_CHAT_RENDER_ISSUE_INVALID_BASE 5u
#define SLUICE_CHAT_RENDER_ISSUE_TOO_LARGE 6u

typedef struct SluiceChatRenderOutput {
    uint8_t *data;
    size_t len;
    uint32_t issue;
    uint32_t id_present;
    uint32_t id;
    uint32_t reserved;
} SluiceChatRenderOutput;

/* Byte-format version of the render request/result envelope. The Go wrapper
 * checks it before each render; it is independent of the decision ABI. */
uint32_t sluice_chat_render_format_v1(void);

/*
 * `request` is the fixed little-endian edit image: a 32-byte header, one
 * 64-byte occurrence record per edit in projection-record layout, the edited
 * field-name/value strings beginning with the 32-byte SHA-256 source scope, the
 * exact source body or SSE data payload, and the configured reasoning field.
 * The Rust renderer re-projects the exact source bytes, requires the carried
 * scope to match that payload, and rejects any edit id or non-value slot that
 * does not match the source occurrence image. A stream render is frame-local
 * and does not decide cross-frame policy or SSE framing.
 *
 * On STATUS_OK and issue == 0, data/len own a 16-byte result header, a u32
 * length table, and the body or stream data payloads. On issue != 0 no body is
 * owned and id_present/id carry the offending occurrence id for patch-specific
 * failures. Free any non-null data/len pair once with sluice_ffi_buffer_free.
 */
uint32_t sluice_chat_response_render_v1(
    const uint8_t *request, size_t request_len,
    SluiceChatRenderOutput *out);

#ifdef __cplusplus
}
#endif

#endif
