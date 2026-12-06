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

#ifdef __cplusplus
}
#endif

#endif