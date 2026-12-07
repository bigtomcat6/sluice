/* Seeded encode entry for the F2b non-stream response events pilot.
 *
 * Kept in a dedicated header so the shared FFI header and its registration can
 * be merged independently of the failure projection work. The ABI structure,
 * statuses and codec issue codes come from ffi.h. */
#ifndef SLUICE_RESPONSE_EVENTS_SEED_H
#define SLUICE_RESPONSE_EVENTS_SEED_H

#include <stddef.h>
#include <stdint.h>

#include "ffi.h"

#ifdef __cplusplus
extern "C" {
#endif

/*
 * Encode one fixed response event envelope with a fixed 128-bit seed for every
 * generated target identity. The caller owns per-response randomness; the Rust
 * codec never reads a random source or the system clock. The deterministic
 * sluice_response_events_encode_v1 export remains the fixture path.
 *
 * On success data/len own the encoded body. On a codec failure they own a fixed
 * UTF-8 diagnostic sentence and out->code carries the issue. Free the pair once
 * with sluice_ffi_buffer_free in either case. A null output pointer is rejected,
 * and out must not overlap either input range.
 */
uint32_t sluice_response_events_encode_seeded_v1(
    const uint8_t *target_id, size_t target_id_len,
    const uint8_t *events, size_t events_len,
    uint64_t seed_hi, uint64_t seed_lo,
    SluiceResponseEventsOutput *out);

#ifdef __cplusplus
}
#endif

#endif /* SLUICE_RESPONSE_EVENTS_SEED_H */
