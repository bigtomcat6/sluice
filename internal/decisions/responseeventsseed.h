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
 * sluice_response_events_encode_v1 export remains the fixture path; this
 * identity-only entry keeps the fixed fixture created_at.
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

/*
 * Encode one fixed response event envelope with the same identity seed plus the
 * caller's UTC encode instant. created_at must be the non-empty RFC 3339 UTC
 * timestamp produced by Go's time.Time.UTC().Format(time.RFC3339Nano); Rust
 * carries it verbatim into Ollama's created_at and never reads a clock. A clock
 * longer than 64 bytes is rejected with SLUICE_FFI_STATUS_TOO_LARGE; a null
 * address, invalid UTF-8 or empty is rejected with
 * SLUICE_FFI_STATUS_INVALID_ARGUMENT.
 *
 * Output ownership and overlap rules match sluice_response_events_encode_seeded_v1.
 */
uint32_t sluice_response_events_encode_seeded_clock_v1(
    const uint8_t *target_id, size_t target_id_len,
    const uint8_t *events, size_t events_len,
    uint64_t seed_hi, uint64_t seed_lo,
    const uint8_t *created_at, size_t created_at_len,
    SluiceResponseEventsOutput *out);

/*
 * Alias table carried by the additive request v2 and seeded response encode
 * exports. The table is one fixed little-endian record: a uint32 entry count
 * followed by three uint32 length + UTF-8 byte pairs per entry (alias,
 * namespace, original name). The high bit of the alias length is the
 * custom-tool flag (0 = ordinary, 1 = Responses custom tool); every other
 * length word keeps that bit clear. An ordinary entry with a non-empty
 * namespace is a namespaced function alias; an ordinary entry with an empty
 * namespace is a plain flat alias for an ordinary Messages tool name that had
 * no namespace. A custom top-level tool has an empty namespace; a namespace
 * custom child carries its namespace. Every entry uses the same layout as the
 * legacy format. The exact count is explicit; a truncated, duplicate,
 * empty-alias/original or reserved-bit table is rejected rather than inferred.
 * Older Rust and Go decoders reject the plain ordinary record, so producer and
 * decoder must be rebuilt and released together.
 */
#define SLUICE_TOOL_NAMES_MAX_BYTES (1024u * 1024u)
#define SLUICE_TOOL_NAMES_MAX_ENTRIES 65536u

/*
 * Encode one fixed response event envelope with the caller's identity seed,
 * UTC encode instant and the selected attempt's alias table. Namespace and
 * custom kinds are restored for a Responses target; ordinary plain aliases are
 * restored for Responses and Messages targets. An empty table keeps the
 * ordinary path. tool_names may be NULL only when tool_names_len is zero.
 * Output ownership and overlap rules match
 * sluice_response_events_encode_seeded_clock_v1; a malformed table is rejected
 * with SLUICE_FFI_STATUS_INVALID_ARGUMENT and one over either bound with
 * SLUICE_FFI_STATUS_TOO_LARGE.
 *
 * Safety precondition, identical to the other encode exports: `target_id`,
 * `events`, `created_at` and `tool_names` are readable for this call, `out` is
 * null or writable, and `out` overlaps no input range. The implementation
 * borrows inputs and never retains a pointer; it does not add an overlap scan
 * to the existing v1 exports.
 */
uint32_t sluice_response_events_encode_seeded_clock_names_v1(
    const uint8_t *target_id, size_t target_id_len,
    const uint8_t *events, size_t events_len,
    uint64_t seed_hi, uint64_t seed_lo,
    const uint8_t *created_at, size_t created_at_len,
    const uint8_t *tool_names, size_t tool_names_len,
    SluiceResponseEventsOutput *out);

#ifdef __cplusplus
}
#endif

#endif /* SLUICE_RESPONSE_EVENTS_SEED_H */
